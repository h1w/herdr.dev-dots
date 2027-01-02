package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"herdr-pool/shared/zcodecatalog"
)

func isUnderHostSysRoot(p string) bool {
	for _, sysRoot := range []string{"/usr/", "/bin/", "/sbin/", "/lib/", "/lib64/", "/opt/"} {
		if strings.HasPrefix(p, sysRoot) {
			return true
		}
	}
	return false
}

// mountBinaryAndResolvedTarget ensures the harness binary and its symlink target are accessible
// inside bwrap without ever mounting onto a symlink destination (which bwrap rejects with
// "Can't mount on symlink destination") or redundantly binding files already under RO OS roots.
func mountBinaryAndResolvedTarget(mounts []SandboxMount, binPath, realHome string) []SandboxMount {
	binPath = strings.TrimSpace(binPath)
	if binPath == "" {
		return mounts
	}
	isSymlink := false
	if info, err := os.Lstat(binPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		isSymlink = true
	}
	if !isUnderHostSysRoot(binPath) && !isSymlink {
		mounts = append(mounts, SandboxMount{
			Src:      binPath,
			Dst:      binPath,
			ReadOnly: true,
		})
	}
	resolved, err := filepath.EvalSymlinks(binPath)
	if err != nil || resolved == "" || resolved == binPath {
		return mounts
	}
	// If resolved target already lives under a standard host system root, it's already mounted RO
	if isUnderHostSysRoot(resolved) {
		return mounts
	}
	dir := filepath.Dir(resolved)
	cleanHome := filepath.Clean(realHome)
	// Mount the resolved file's directory (so sibling .cjs/.wasm/node_modules chunks load),
	// unless it's directly $HOME or /.
	if dir != "/" && dir != cleanHome && dir != filepath.Join(cleanHome, ".local", "bin") {
		mounts = append(mounts, SandboxMount{
			Src:      dir,
			Dst:      dir,
			ReadOnly: true,
			Try:      true,
		})
	} else {
		mounts = append(mounts, SandboxMount{
			Src:      resolved,
			Dst:      resolved,
			ReadOnly: true,
			Try:      true,
		})
	}
	return mounts
}

// --- ZCODE (Z.AI GLM Coding Plan native harness) ---

const (
	defaultZcodeAnthropicURL    = "https://api.z.ai/api/anthropic"
	defaultBigModelAnthropicURL = "https://open.bigmodel.cn/api/anthropic"
	zcodeTemplateZaiID          = "zai-api"
	zcodeTemplateBigModelID     = "bigmodel-api"
	defaultZcodeModelID         = "GLM-5.3"
)

func zcodeTemplateIDForBaseURL(baseURL string) string {
	if strings.Contains(strings.ToLower(baseURL), "bigmodel.cn") {
		return zcodeTemplateBigModelID
	}
	return zcodeTemplateZaiID
}

func isZcodeV2CredentialsMap(obj map[string]any) bool {
	for k := range obj {
		if strings.HasPrefix(k, "account-provider:") || strings.HasPrefix(k, "oauth:") {
			return true
		}
	}
	return false
}

func extractZcodeKeyFromMap(obj map[string]any) (apiKey string, baseURL string, email string) {
	if obj == nil {
		return "", "", ""
	}
	if e, ok := obj["email"].(string); ok {
		email = strings.TrimSpace(e)
	}
	if provs, ok := obj["provider"].(map[string]any); ok {
		for _, pref := range []string{"zai", "glm", "bigmodel"} {
			if pm, ok := provs[pref].(map[string]any); ok {
				if opts, ok := pm["options"].(map[string]any); ok {
					if k, ok := opts["apiKey"].(string); ok && strings.TrimSpace(k) != "" {
						apiKey = strings.TrimSpace(k)
					}
					if u, ok := opts["baseURL"].(string); ok && strings.TrimSpace(u) != "" {
						baseURL = strings.TrimSpace(u)
					} else if apiKey != "" && pref == "bigmodel" {
						baseURL = defaultBigModelAnthropicURL
					}
				}
				if apiKey != "" {
					break
				}
			}
		}
		if apiKey == "" {
			for _, pv := range provs {
				pm, ok := pv.(map[string]any)
				if !ok {
					continue
				}
				if opts, ok := pm["options"].(map[string]any); ok {
					if k, ok := opts["apiKey"].(string); ok && strings.TrimSpace(k) != "" {
						apiKey = strings.TrimSpace(k)
						if u, ok := opts["baseURL"].(string); ok && strings.TrimSpace(u) != "" {
							baseURL = strings.TrimSpace(u)
						}
						break
					}
				}
			}
		}
	}
	if apiKey == "" {
		for _, k := range []string{
			"api_key", "apiKey", "ZAI_API_KEY", "GLM_API_KEY",
			"zcodejwttoken", "access_token", "token",
			"oauth:zai:access_token", "oauth:bigmodel:access_token", "oauth:zai_cn:access_token",
		} {
			if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
				apiKey = strings.TrimSpace(v)
				if baseURL == "" && strings.Contains(k, "bigmodel") {
					baseURL = defaultBigModelAnthropicURL
				}
				break
			}
		}
	}
	// ZCode v0.18+ standalone manual API key entries in v2/credentials.json
	if apiKey == "" {
		for k, v := range obj {
			if strings.HasPrefix(k, "account-provider:coding-plan:") && strings.HasSuffix(k, ":api-key") {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					apiKey = strings.TrimSpace(s)
					if baseURL == "" && strings.Contains(strings.ToLower(k), "bigmodel") {
						baseURL = defaultBigModelAnthropicURL
					}
					break
				}
			}
		}
	}
	if baseURL == "" {
		for _, k := range []string{"base_url", "baseURL"} {
			if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
				baseURL = strings.TrimSpace(v)
				break
			}
		}
	}
	return apiKey, baseURL, email
}

func normalizeZcodeOAuth(raw []byte) ([]byte, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, "", errors.New("ZCode credentials/API key content is empty")
	}
	// Accept raw API key string (not JSON)
	if trimmed[0] != '{' {
		key := strings.TrimSpace(string(trimmed))
		if strings.ContainsAny(key, "\r\n ") {
			return nil, "", errors.New("invalid Z.AI API key: expected single-line API key or JSON object")
		}
		wrapped := map[string]any{
			"provider": map[string]any{
				"zai": map[string]any{
					"name": "Z.AI Coding Plan",
					"kind": "anthropic",
					"options": map[string]any{
						"baseURL": defaultZcodeAnthropicURL,
						"apiKey":  key,
					},
				},
			},
		}
		out, err := json.MarshalIndent(wrapped, "", "  ")
		if err != nil {
			return nil, "", err
		}
		return append(out, '\n'), "", nil
	}

	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, "", errors.New("ZCode content must be a valid JSON object or raw API key")
	}
	apiKey, baseURL, email := extractZcodeKeyFromMap(obj)
	if apiKey == "" {
		return nil, "", errors.New("invalid ZCode JSON: expected provider.zai.options.apiKey or \"api_key\"")
	}
	if _, hasProv := obj["provider"]; hasProv {
		return append(trimmed, '\n'), email, nil
	}
	if isZcodeV2CredentialsMap(obj) {
		return append(trimmed, '\n'), email, nil
	}
	if baseURL == "" {
		baseURL = defaultZcodeAnthropicURL
	}
	wrapped := map[string]any{
		"provider": map[string]any{
			"zai": map[string]any{
				"name": "Z.AI Coding Plan",
				"kind": "anthropic",
				"options": map[string]any{
					"baseURL": baseURL,
					"apiKey":  apiKey,
				},
			},
		},
	}
	if email != "" {
		wrapped["email"] = email
	}
	out, err := json.MarshalIndent(wrapped, "", "  ")
	if err != nil {
		return nil, "", err
	}
	return append(out, '\n'), email, nil
}

func readZcodeProfileModel(profileDir string) (string, string) {
	// The v2 picker stores model and reasoning level together. Keep the
	// profile preference distinct from the active model in the session.
	selection := readZcodeProviderSelection(filepath.Join(profileDir, "provider_config.json"))
	if selection.ModelID != "" {
		if selection.ProviderID == "" {
			selection.ProviderID = zcodeTemplateZaiID
		}
		return selection.model(), zcodecatalog.NormalizeEffort(selection.effort())
	}
	raw, err := os.ReadFile(filepath.Join(profileDir, "config.json"))
	if err != nil {
		return "", ""
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return "", ""
	}
	switch mv := obj["model"].(type) {
	case string:
		return strings.TrimSpace(mv), ""
	case map[string]any:
		if m, ok := mv["main"].(string); ok && strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m), ""
		}
		if m, ok := mv["default"].(string); ok && strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m), ""
		}
	}
	return "", ""
}

func normalizeZcodeModelID(modelID string) string {
	s := strings.TrimSpace(modelID)
	if s == "" {
		return defaultZcodeModelID
	}
	id, _, _ := zcodecatalog.Apply(s, "", nil, "")
	return id
}

func parseZcodeModelSelection(rawModel, defaultProviderID string) (providerID, modelID string) {
	if strings.TrimSpace(defaultProviderID) == "" {
		defaultProviderID = zcodeTemplateZaiID
	}
	s := strings.TrimSpace(rawModel)
	if s == "" {
		return defaultProviderID, defaultZcodeModelID
	}
	if idx := strings.IndexByte(s, '/'); idx > 0 {
		p := strings.TrimSpace(s[:idx])
		m := strings.TrimSpace(s[idx+1:])
		if m == "" {
			m = defaultZcodeModelID
		}
		m = normalizeZcodeModelID(m)
		switch strings.ToLower(p) {
		case "zai", "zai-api", "glm", "account:zai-individual-coding-plan":
			return defaultProviderID, m
		case "bigmodel", "bigmodel-api", "account:bigmodel-individual-coding-plan":
			return zcodeTemplateBigModelID, m
		default:
			return p, m
		}
	}
	return defaultProviderID, normalizeZcodeModelID(s)
}

// stripZcodeProviderConfigSecrets removes any apiKey fields before syncing v2/provider_config.json back to a profile.
func stripZcodeProviderConfigSecrets(raw []byte) ([]byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw, err
	}
	if cfg, ok := obj["config"].(map[string]any); ok {
		if pcr, ok := cfg["providerConfigRules"].(map[string]any); ok {
			if rules, ok := pcr["providerRules"].([]any); ok {
				for _, item := range rules {
					rm, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if rc, ok := rm["config"].(map[string]any); ok {
						if acc, ok := rc["access"].(map[string]any); ok {
							delete(acc, "apiKey")
							delete(acc, "api_key")
							delete(acc, "token")
						}
					}
				}
			}
		}
	}
	out, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// ensureZcodeCredentialSecret ensures a vault-local 64-char hex secret file exists so
// ZCode v0.18+ can read/write v2/credentials.json inside bwrap without a D-Bus OS keyring.
func ensureZcodeCredentialSecret(vaultSecretPath, runSecretPath string) error {
	if _, err := os.Stat(vaultSecretPath); err != nil {
		if err := os.MkdirAll(filepath.Dir(vaultSecretPath), 0o700); err != nil {
			return err
		}
		buf := make([]byte, 32)
		if _, rerr := rand.Read(buf); rerr != nil {
			return rerr
		}
		if err := os.WriteFile(vaultSecretPath, []byte(hex.EncodeToString(buf)), 0o600); err != nil {
			return err
		}
	}
	_, _, err := copyFileWithMode(vaultSecretPath, runSecretPath, 0o600)
	return err
}

// stageZcodeV2ProviderConfig writes ~/.zcode/v2/provider_config.json (schemaVersion 1)
// using ZCode v0.18+'s built-in "zai-api" / "bigmodel-api" Coding Plan template so ZCode
// boots authenticated with GLM-5.3 / GLM-5.3-Flash without requiring an OS keyring or /login.
func stageZcodeV2ProviderConfig(profProviderCfgPath, profileDir, runProviderCfgPath, apiKey, baseURL, modelOverride, effortOverride string, allowedModels []string, restrictModels bool, previous zcodeModelPreference) error {
	tmplID := zcodeTemplateIDForBaseURL(baseURL)
	var doc map[string]any

	if raw, err := os.ReadFile(profProviderCfgPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var parsed map[string]any
		if json.Unmarshal(raw, &parsed) == nil && parsed != nil {
			if sv, ok := parsed["schemaVersion"].(float64); ok && int(sv) == 1 {
				doc = parsed
			}
		}
	}
	if doc == nil {
		doc = map[string]any{
			"schemaVersion": 1,
			"config": map[string]any{
				"providerConfigRules": map[string]any{
					"providerRules": []any{},
				},
				"modelConfigRules": map[string]any{
					"providerModelRules":       []any{},
					"manualProviderModelRules": []any{},
				},
			},
		}
	}

	cfg, _ := doc["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
		doc["config"] = cfg
	}
	pcr, _ := cfg["providerConfigRules"].(map[string]any)
	if pcr == nil {
		pcr = map[string]any{}
		cfg["providerConfigRules"] = pcr
	}
	rules, _ := pcr["providerRules"].([]any)
	if rules == nil {
		rules = []any{}
	}
	modelConfigRules, _ := cfg["modelConfigRules"].(map[string]any)
	if modelConfigRules == nil {
		modelConfigRules = map[string]any{}
		cfg["modelConfigRules"] = modelConfigRules
	}
	if _, ok := modelConfigRules["providerModelRules"].([]any); !ok {
		modelConfigRules["providerModelRules"] = []any{}
	}
	if _, ok := modelConfigRules["manualProviderModelRules"].([]any); !ok {
		modelConfigRules["manualProviderModelRules"] = []any{}
	}

	// Upsert the built-in Coding Plan template rule with the vault's API key
	if strings.TrimSpace(apiKey) != "" {
		ruleCfg := map[string]any{
			"group": "standard-personal",
			"access": map[string]any{
				"type":   "zhipu-coding-plan-api-key",
				"apiKey": strings.TrimSpace(apiKey),
			},
		}
		trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
		defaultBase := defaultZcodeAnthropicURL
		if tmplID == zcodeTemplateBigModelID {
			defaultBase = defaultBigModelAnthropicURL
		}
		if trimmedBase != "" && !strings.EqualFold(trimmedBase, defaultBase) {
			ruleCfg["api"] = map[string]any{
				"type":    "anthropic-messages",
				"baseUrl": trimmedBase,
			}
		}
		newRule := map[string]any{
			"providerId": tmplID,
			"templateId": tmplID,
			"config":     ruleCfg,
		}
		replaced := false
		for i, item := range rules {
			if rm, ok := item.(map[string]any); ok {
				if pid, _ := rm["providerId"].(string); pid == tmplID {
					rules[i] = newRule
					replaced = true
					break
				}
			}
		}
		if !replaced {
			rules = append([]any{newRule}, rules...)
		}
		pcr["providerRules"] = rules
	}

	// Determine effective defaultModelSelection
	if strings.TrimSpace(modelOverride) != "" {
		provID, modID := parseZcodeModelSelection(modelOverride, tmplID)
		cfg["defaultModelSelection"] = map[string]any{
			"providerId": provID,
			"modelId":    modID,
		}
	} else if previous.ModelID != "" {
		provID, modID := parseZcodeModelSelection(previous.model(), tmplID)
		cfg["defaultModelSelection"] = map[string]any{
			"providerId": provID,
			"modelId":    modID,
		}
	} else {
		sel, _ := cfg["defaultModelSelection"].(map[string]any)
		curProv, _ := sel["providerId"].(string)
		curMod, _ := sel["modelId"].(string)
		normProv := strings.ToLower(strings.TrimSpace(curProv))
		if normProv == "" || strings.TrimSpace(curMod) == "" || normProv == "zai" || normProv == "account:zai-individual-coding-plan" || normProv == "account:bigmodel-individual-coding-plan" {
			profModel, _ := readZcodeProfileModel(profileDir)
			if strings.TrimSpace(profModel) == "" {
				return fmt.Errorf("ZCode profile has no configured model; refusing to launch with a native fallback")
			}
			provID, modID := parseZcodeModelSelection(profModel, tmplID)
			cfg["defaultModelSelection"] = map[string]any{
				"providerId": provID,
				"modelId":    modID,
			}
		}
	}
	sel, _ := cfg["defaultModelSelection"].(map[string]any)
	if sel == nil {
		return fmt.Errorf("ZCode native model selection is unavailable; refusing to launch with an implicit model")
	}
	modelID, _ := sel["modelId"].(string)
	providerID, _ := sel["providerId"].(string)
	if strings.TrimSpace(providerID) == "" || strings.TrimSpace(modelID) == "" {
		return fmt.Errorf("ZCode native model selection is incomplete; refusing to launch with an implicit model")
	}
	modelID = normalizeZcodeModelID(modelID)
	codingPlanProvider := strings.EqualFold(providerID, zcodeTemplateZaiID) || strings.EqualFold(providerID, zcodeTemplateBigModelID)
	if strings.HasPrefix(strings.ToLower(modelID), "glm-") {
		if codingPlanProvider && !zcodecatalog.IsCodingPlanModel(modelID) {
			return fmt.Errorf("GLM model %q is unavailable in the native ZCode Coding Plan catalog (supported: GLM-5.4, GLM-5.3, GLM-5.3-Flash)", modelID)
		}
		if !codingPlanProvider && !zcodecatalog.IsNativeGLM(modelID) {
			return fmt.Errorf("GLM model %q is unavailable in the native ZCode model catalog", modelID)
		}
	}
	sel["modelId"] = modelID
	if codingPlanProvider && restrictModels {
		allowed := make(map[string]bool, len(allowedModels))
		for _, model := range allowedModels {
			modelID, _, _ := zcodecatalog.Apply(model, "", nil, "")
			if zcodecatalog.IsCodingPlanModel(modelID) {
				allowed[strings.ToLower(modelID)] = true
			}
		}
		if len(allowed) == 0 {
			return fmt.Errorf("no native ZCode Coding Plan models are enabled for this account and Space")
		}
		if !allowed[strings.ToLower(modelID)] {
			return fmt.Errorf("native ZCode model %q is not enabled for this account and Space", modelID)
		}
		modelConfigRules, _ := cfg["modelConfigRules"].(map[string]any)
		if modelConfigRules == nil {
			modelConfigRules = map[string]any{}
			cfg["modelConfigRules"] = modelConfigRules
		}
		providerModelRules, _ := modelConfigRules["providerModelRules"].([]any)
		modelConfigRules["providerModelRules"] = mergeZcodeCodingPlanProviderRules(providerModelRules, providerID, allowed)
	}
	_, nativeLevels, nativeDefault := zcodecatalog.Apply(modelID, "", nil, "")
	selectedEffort := strings.TrimSpace(effortOverride)
	if selectedEffort == "" {
		if options, ok := sel["options"].(map[string]any); ok {
			selectedEffort, _ = options["reasoningLevel"].(string)
		}
	}
	selectedEffort = zcodecatalog.NormalizeEffort(selectedEffort)
	if selectedEffort != "" {
		valid := false
		for _, level := range nativeLevels {
			if level == selectedEffort {
				valid = true
				break
			}
		}
		if !valid {
			return fmt.Errorf("reasoning effort %q is unsupported for native ZCode model %q", selectedEffort, modelID)
		}
	} else {
		if previous.ModelID != "" {
			savedProvider, savedModel := parseZcodeModelSelection(previous.model(), tmplID)
			if savedProvider == providerID && strings.EqualFold(savedModel, modelID) {
				candidate := zcodecatalog.NormalizeEffort(previous.effort())
				for _, level := range nativeLevels {
					if candidate != "" && candidate == level {
						selectedEffort = candidate
						break
					}
				}
			}
		}
		if selectedEffort == "" {
			selectedEffort = nativeDefault
		}
	}
	if selectedEffort != "" {
		sel["options"] = map[string]any{"reasoningLevel": selectedEffort}
	} else {
		delete(sel, "options")
	}

	if err := os.MkdirAll(filepath.Dir(runProviderCfgPath), 0o700); err != nil {
		return err
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeTextFileAtomic(runProviderCfgPath, string(out)+"\n", 0o600)
}

func mergeZcodeCodingPlanProviderRules(existingRules []any, providerID string, allowed map[string]bool) []any {
	codingPlanModels := zcodecatalog.CodingPlanModels()
	canonicalModel := func(id string) string {
		for _, model := range codingPlanModels {
			if strings.EqualFold(strings.TrimSpace(id), model) {
				return model
			}
		}
		return ""
	}
	merged := make(map[string]map[string]any, len(codingPlanModels))
	mergedConfig := make(map[string]map[string]any, len(codingPlanModels))
	otherRules := make([]any, 0, len(existingRules)+len(codingPlanModels))
	for _, item := range existingRules {
		existing, ok := item.(map[string]any)
		if !ok {
			otherRules = append(otherRules, item)
			continue
		}
		existingProvider, _ := existing["providerId"].(string)
		existingModel, _ := existing["modelId"].(string)
		canonical := canonicalModel(existingModel)
		if !strings.EqualFold(existingProvider, providerID) || canonical == "" {
			otherRules = append(otherRules, item)
			continue
		}
		if merged[canonical] == nil {
			merged[canonical] = make(map[string]any, len(existing)+1)
			for key, value := range existing {
				merged[canonical][key] = value
			}
			mergedConfig[canonical] = make(map[string]any)
		}
		for key, value := range existing {
			if _, present := merged[canonical][key]; !present {
				merged[canonical][key] = value
			}
		}
		if config, ok := existing["config"].(map[string]any); ok {
			for key, value := range config {
				if _, present := mergedConfig[canonical][key]; !present {
					mergedConfig[canonical][key] = value
				}
			}
		}
	}
	for _, model := range codingPlanModels {
		rule := merged[model]
		if rule == nil {
			rule = map[string]any{}
		}
		rule["providerId"] = providerID
		rule["modelId"] = model
		config := mergedConfig[model]
		if config == nil {
			config = map[string]any{}
		}
		config["enabled"] = allowed[strings.ToLower(model)]
		rule["config"] = config
		otherRules = append(otherRules, rule)
	}
	return otherRules
}

// stripZcodeSecrets removes any apiKey / token fields before syncing config.json back to a profile.
func stripZcodeSecrets(raw []byte) ([]byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw, err
	}
	for _, k := range []string{"api_key", "apiKey", "ZAI_API_KEY", "GLM_API_KEY", "token", "access_token", "zcodejwttoken"} {
		delete(obj, k)
	}
	if provs, ok := obj["provider"].(map[string]any); ok {
		for _, pv := range provs {
			if pm, ok := pv.(map[string]any); ok {
				if opts, ok := pm["options"].(map[string]any); ok {
					delete(opts, "apiKey")
					delete(opts, "api_key")
					delete(opts, "token")
				}
			}
		}
	}
	out, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func mergeZcodeConfigWithVault(profCfgPath, vaultCfgPath, vaultCredsPath, dstCfgPath, modelOverride string, pinWorker bool) (apiKey string, baseURL string, err error) {
	merged := map[string]any{}
	if raw, rerr := os.ReadFile(profCfgPath); rerr == nil && len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &merged)
	}
	if merged == nil {
		merged = map[string]any{}
	}

	var vaultObj map[string]any
	if raw, rerr := os.ReadFile(vaultCfgPath); rerr == nil && len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &vaultObj)
	}
	apiKey, baseURL, _ = extractZcodeKeyFromMap(vaultObj)
	if apiKey == "" {
		var credsObj map[string]any
		if raw, rerr := os.ReadFile(vaultCredsPath); rerr == nil && len(bytes.TrimSpace(raw)) > 0 {
			_ = json.Unmarshal(raw, &credsObj)
		}
		apiKey, baseURL, _ = extractZcodeKeyFromMap(credsObj)
	}

	if apiKey != "" {
		if baseURL == "" {
			baseURL = defaultZcodeAnthropicURL
		}
		provs, _ := merged["provider"].(map[string]any)
		if provs == nil {
			provs = map[string]any{}
		}
		zaiProv, _ := provs["zai"].(map[string]any)
		if zaiProv == nil {
			zaiProv = map[string]any{
				"name": "Z.AI Coding Plan",
				"kind": "anthropic",
			}
		}
		opts, _ := zaiProv["options"].(map[string]any)
		if opts == nil {
			opts = map[string]any{}
		}
		opts["baseURL"] = baseURL
		opts["apiKey"] = apiKey
		zaiProv["options"] = opts
		provs["zai"] = zaiProv
		merged["provider"] = provs
	}

	// Keep cli/config.json model.main synchronized with explicit model override (ZCode v0.18
	// prioritizes cli/config.json model.main over v2/provider_config.json defaultModelSelection).
	if strings.TrimSpace(modelOverride) != "" {
		tmplID := zcodeTemplateIDForBaseURL(baseURL)
		provID, modID := parseZcodeModelSelection(modelOverride, tmplID)
		cliProv := "zai"
		switch provID {
		case zcodeTemplateZaiID:
		case zcodeTemplateBigModelID:
			cliProv = "bigmodel"
		default:
			cliProv = provID
		}
		modMap, _ := merged["model"].(map[string]any)
		if modMap == nil {
			modMap = map[string]any{}
		}
		modMap["main"] = cliProv + "/" + modID
		if pinWorker {
			modMap["lite"] = modMap["main"]
		}
		merged["model"] = modMap
	}

	if err := os.MkdirAll(filepath.Dir(dstCfgPath), 0o700); err != nil {
		return apiKey, baseURL, err
	}
	b, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return apiKey, baseURL, err
	}
	if err := os.WriteFile(dstCfgPath, append(b, '\n'), 0o600); err != nil {
		return apiKey, baseURL, err
	}
	return apiKey, baseURL, nil
}

func buildZcodeSandboxLayout(ctx SandboxBuildCtx) (*SandboxLayout, error) {
	if err := initZcodeProfileDir(ctx.ProfileDir); err != nil {
		return nil, err
	}
	previous := readZcodeRuntimeModel(ctx.OrchestratorStateRoot)
	stateDir, err := ctx.runtimeStateDir("zcode", "cli/config.json", "v2/credential-secret", "v2/credentials.json", "v2/provider_config.json", "AGENTS.md")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "cli"), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "v2"), 0o700); err != nil {
		return nil, err
	}
	zcodeHome := filepath.Join(ctx.RealHome, ".zcode")

	layout := &SandboxLayout{
		LaunchBin: ctx.BinPath,
		StateDir:  stateDir,
	}

	profCfg := filepath.Join(ctx.ProfileDir, "config.json")
	vaultCfg := filepath.Join(ctx.VaultPath, ".zcode", "cli", "config.json")
	vaultCreds := filepath.Join(ctx.VaultPath, ".zcode", "v2", "credentials.json")
	runCfg := filepath.Join(stateDir, "cli", "config.json")

	model := ctx.Model
	if model == "" {
		model = previous.model()
	}
	apiKey, baseURL, err := mergeZcodeConfigWithVault(profCfg, vaultCfg, vaultCreds, runCfg, model, ctx.OrchestratorStateRoot == "" && !ctx.EditProfile)
	if err != nil {
		return nil, fmt.Errorf("stage zcode config: %w", err)
	}
	if err := ctx.stageMCPConfig("zcode", runCfg); err != nil {
		return nil, err
	}
	if apiKey != "" {
		layout.ExtraEnv = append(layout.ExtraEnv,
			"ZAI_API_KEY="+apiKey,
			"GLM_API_KEY="+apiKey,
		)
	}
	if baseURL != "" {
		layout.ExtraEnv = append(layout.ExtraEnv, "ZAI_BASE_URL="+baseURL)
	}

	if ctx.EditProfile {
		if hash, modNano, ok := fileSHA256AndMod(runCfg); ok {
			layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
				SandboxPath:         runCfg,
				TargetPath:          profCfg,
				Mode:                0o600,
				OrigHash:            hash,
				OrigModNano:         modNano,
				TransformBeforeSync: stripZcodeSecrets,
			})
		}
	}

	// Provide a file-backed credential secret so ZCode v0.18+ can use v2/credentials.json
	// inside bwrap without requiring a D-Bus OS keyring (fixes /login in sandbox).
	vaultSecret := filepath.Join(ctx.VaultPath, ".zcode", "v2", "credential-secret")
	runSecret := filepath.Join(stateDir, "v2", "credential-secret")
	if err := ensureZcodeCredentialSecret(vaultSecret, runSecret); err == nil {
		layout.ExtraEnv = append(layout.ExtraEnv, "ZCODE_CREDENTIAL_SECRET_FILE="+filepath.Join(zcodeHome, "v2", "credential-secret"))
	}

	// Stage optional v2/credentials.json (for zcode /login OAuth sessions) with sync-back to vault
	runCreds := filepath.Join(stateDir, "v2", "credentials.json")
	if _, err := os.Stat(vaultCreds); err == nil {
		if hash, modNano, cerr := copyFileWithMode(vaultCreds, runCreds, 0o600); cerr == nil {
			layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
				SandboxPath: runCreds,
				TargetPath:  vaultCreds,
				Mode:        0o600,
				IsOAuth:     true,
				Harness:     "zcode",
				OrigHash:    hash,
				OrigModNano: modNano,
			})
		}
	} else if ctx.EditProfile {
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runCreds,
			TargetPath:  vaultCreds,
			Mode:        0o600,
			IsOAuth:     true,
			Harness:     "zcode",
		})
	}

	// Stage v2/provider_config.json (schemaVersion 1) for ZCode v0.18+ Coding Plan API key & model selection
	profProviderCfg := filepath.Join(ctx.ProfileDir, "provider_config.json")
	runProviderCfg := filepath.Join(stateDir, "v2", "provider_config.json")
	if err := stageZcodeV2ProviderConfig(profProviderCfg, ctx.ProfileDir, runProviderCfg, apiKey, baseURL, ctx.Model, ctx.Effort, ctx.AllowedModels, !ctx.EditProfile && len(ctx.AllowedModels) > 0, previous); err != nil {
		return nil, fmt.Errorf("stage zcode v2 provider config: %w", err)
	}
	if ctx.EditProfile {
		if hash, modNano, ok := fileSHA256AndMod(runProviderCfg); ok {
			layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
				SandboxPath:         runProviderCfg,
				TargetPath:          profProviderCfg,
				Mode:                0o600,
				OrigHash:            hash,
				OrigModNano:         modNano,
				TransformBeforeSync: stripZcodeProviderConfigSecrets,
			})
		}
	}

	// Optional AGENTS.md + profile system prompt injection
	profAgents := filepath.Join(ctx.ProfileDir, "AGENTS.md")
	runAgents := filepath.Join(stateDir, "AGENTS.md")
	if sf, err := stageAgentsPromptFile(profAgents, runAgents, ctx.SystemPrompt, ctx.EditProfile); err != nil {
		return nil, fmt.Errorf("stage zcode system prompt: %w", err)
	} else if sf != nil {
		layout.SyncFiles = append(layout.SyncFiles, *sf)
	}

	layout.Mounts = append(layout.Mounts,
		SandboxMount{
			Src:      stateDir,
			Dst:      zcodeHome,
			ReadOnly: false,
		},
		SandboxMount{
			Src:      filepath.Join(ctx.ProfileDir, "skills"),
			Dst:      filepath.Join(zcodeHome, "skills"),
			ReadOnly: !ctx.EditProfile,
		},
	)
	layout.Mounts = mountBinaryAndResolvedTarget(layout.Mounts, ctx.BinPath, ctx.RealHome)
	return layout, nil
}

func buildZcodeLaunchArgs(opts LaunchOpts) []string {
	args := []string{opts.BinPath}
	if opts.Autonomous {
		args = append(args, "--mode", "yolo")
	}
	if opts.Resume {
		args = append(args, "--continue")
	}
	if strings.TrimSpace(opts.Task) != "" {
		args = append(args, "--prompt", opts.Task)
	}
	args = append(args, opts.ExtraArgs...)
	return args
}

func extractZcodeHandoffSummary(sessionStateDir string, maxChars int) (string, error) {
	if maxChars <= 0 {
		maxChars = 4000
	}
	// The Agent CLI persists its canonical transcript in cli/db/db.sqlite. Its
	// portable handoff evidence is the per-session model_io stream under debug
	// (development) or rollout (production), not arbitrary JSONL under ~/.zcode.
	root := filepath.Join(sessionStateDir, "zcode", "cli")
	var newestPath string
	var newestMod int64
	for _, dir := range []string{"debug", "rollout"} {
		modelIODir := filepath.Join(root, dir)
		if err := requireNoSymlinkDirs(sessionStateDir, modelIODir); err != nil {
			continue
		}
		entries, err := os.ReadDir(modelIODir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "model-io-") || !strings.HasSuffix(strings.ToLower(name), ".jsonl") {
				continue
			}
			path := filepath.Join(modelIODir, name)
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if mod := info.ModTime().UnixNano(); mod > newestMod {
				newestMod, newestPath = mod, path
			}
		}
	}
	if newestPath == "" {
		return "", nil
	}
	tail := readZcodeModelIOTailSummary(newestPath, 20, maxChars)
	const heading = "### Recent ZCode session\n"
	// Preserve the final words even if the history viewer also enforces
	// maxChars. A heading is optional when the conversation fills the budget.
	if tail == "" || utf8.RuneCountInString(tail)+len(heading) > maxChars {
		return tail, nil
	}
	return heading + tail, nil
}

const zcodeModelIORecordLimit = 8 << 20
const zcodeModelIOScanLimit = 32 << 20

func readZcodeModelIOTailSummary(path string, maxRecords, maxChars int) string {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	start := info.Size() - zcodeModelIOScanLimit
	if start < 0 {
		start = 0
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	if maxRecords <= 0 {
		maxRecords = 20
	}
	var excerpts []string
	reader := bufio.NewReaderSize(io.LimitReader(file, zcodeModelIOScanLimit), 64*1024)
	if start > 0 {
		for {
			_, more, readErr := reader.ReadLine()
			if readErr != nil || !more {
				break
			}
		}
	}
	for {
		var line []byte
		oversized := false
		for {
			fragment, more, readErr := reader.ReadLine()
			if readErr != nil {
				return zcodeHandoffExcerptText(excerpts, maxChars)
			}
			if !oversized {
				if len(line)+len(fragment) > zcodeModelIORecordLimit {
					oversized = true
					line = nil
				} else {
					line = append(line, fragment...)
				}
			}
			if !more {
				break
			}
		}
		if oversized {
			continue
		}
		var record map[string]any
		if json.Unmarshal(line, &record) != nil || record["type"] != "model_io" {
			continue
		}
		if source, _ := record["querySource"].(string); source != "" && source != "main_turn" {
			continue
		}
		request, _ := record["request"].(map[string]any)
		messages, _ := request["messages"].([]any)
		var recordExcerpts []string
		// Only user/assistant text and response.text are handoff content. Request
		// headers/bodies and non-text message parts (including tools and thinking)
		// are deliberately excluded.
		for _, rawMessage := range messages {
			message, _ := rawMessage.(map[string]any)
			role, _ := message["role"].(string)
			if role != "user" && role != "assistant" {
				continue
			}
			content := stripZcodeSystemReminders(zcodeModelMessageText(message["content"]))
			appendZcodeHandoffExcerpt(&recordExcerpts, role, content, maxRecords, maxChars)
		}
		response, _ := record["response"].(map[string]any)
		responseText, _ := response["text"].(string)
		appendZcodeHandoffExcerpt(&recordExcerpts, "assistant", responseText, maxRecords, maxChars)
		if request["messagesKind"] == "full" {
			excerpts = recordExcerpts
		} else {
			mergeZcodeHandoffExcerpts(&excerpts, recordExcerpts, maxRecords)
		}
	}
}

func zcodeHandoffExcerptText(excerpts []string, maxChars int) string {
	if len(excerpts) == 0 {
		return ""
	}
	return historyTailDetailText(strings.Join(excerpts, "\n"), maxChars)
}

func zcodeModelMessageText(content any) string {
	if text, ok := content.(string); ok {
		return strings.TrimSpace(text)
	}
	parts, _ := content.([]any)
	var textParts []string
	for _, rawPart := range parts {
		part, _ := rawPart.(map[string]any)
		if part["type"] == "text" {
			if text, ok := part["text"].(string); ok && strings.TrimSpace(text) != "" {
				textParts = append(textParts, strings.TrimSpace(text))
			}
		}
	}
	return strings.Join(textParts, " ")
}

func appendZcodeHandoffExcerpt(excerpts *[]string, role, text string, maxRecords, maxChars int) {
	text = historyTailDetailText(text, maxChars)
	if text == "" {
		return
	}
	appendZcodeHandoffEntry(excerpts, strings.ToUpper(role[:1])+role[1:]+": "+text, maxRecords)
}

func appendZcodeHandoffEntry(excerpts *[]string, entry string, maxRecords int) {
	if entry == "" {
		return
	}
	if len(*excerpts) > 0 && (*excerpts)[len(*excerpts)-1] == entry {
		return
	}
	if maxRecords > 0 && len(*excerpts) >= maxRecords {
		copy(*excerpts, (*excerpts)[1:])
		(*excerpts) = (*excerpts)[:len(*excerpts)-1]
	}
	*excerpts = append(*excerpts, entry)
}

func stripZcodeSystemReminders(text string) string {
	const startTag, endTag = "<system-reminder>", "</system-reminder>"
	for {
		start := strings.Index(text, startTag)
		if start < 0 {
			return strings.TrimSpace(text)
		}
		end := strings.Index(text[start+len(startTag):], endTag)
		if end < 0 {
			return strings.TrimSpace(text[:start])
		}
		end += start + len(startTag) + len(endTag)
		text = text[:start] + text[end:]
	}
}

func mergeZcodeHandoffExcerpts(existing *[]string, incoming []string, maxRecords int) {
	maxOverlap := min(len(*existing), len(incoming))
	overlap := 0
	for candidate := maxOverlap; candidate > 0; candidate-- {
		match := true
		for i := 0; i < candidate; i++ {
			if (*existing)[len(*existing)-candidate+i] != incoming[i] {
				match = false
				break
			}
		}
		if match {
			overlap = candidate
			break
		}
	}
	for _, entry := range incoming[overlap:] {
		appendZcodeHandoffEntry(existing, entry, maxRecords)
	}
}

func historyTailDetailText(value string, maxChars int) string {
	value = strings.ToValidUTF8(value, "")
	runes := []rune(value)
	if maxChars > 0 && len(runes) > maxChars {
		runes = runes[len(runes)-maxChars:]
	}
	return historyDetailText(string(runes), maxChars)
}

// --- OPENCODE (anomalyco/opencode — OpenCode Go / Zen / BYOK) ---

func normalizeOpencodeOAuth(raw []byte) ([]byte, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, "", errors.New("OpenCode credentials/API key content is empty")
	}
	if trimmed[0] != '{' {
		key := strings.TrimSpace(string(trimmed))
		if strings.ContainsAny(key, "\r\n ") {
			return nil, "", errors.New("invalid OpenCode API key: expected single-line API key or auth.json object")
		}
		wrapped := map[string]any{
			"opencode-go": map[string]any{"type": "api", "key": key},
			"opencode":    map[string]any{"type": "api", "key": key},
		}
		out, err := json.MarshalIndent(wrapped, "", "  ")
		if err != nil {
			return nil, "", err
		}
		return append(out, '\n'), "", nil
	}

	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || len(obj) == 0 {
		return nil, "", errors.New("OpenCode content must be a valid auth.json object or raw API key")
	}
	// Accept shorthand {"api_key": "..."}
	if k, ok := obj["api_key"].(string); ok && strings.TrimSpace(k) != "" && len(obj) <= 2 {
		wrapped := map[string]any{
			"opencode-go": map[string]any{"type": "api", "key": strings.TrimSpace(k)},
			"opencode":    map[string]any{"type": "api", "key": strings.TrimSpace(k)},
		}
		out, err := json.MarshalIndent(wrapped, "", "  ")
		if err != nil {
			return nil, "", err
		}
		return append(out, '\n'), "", nil
	}
	// Verify at least one provider entry has a credential
	valid := false
	for _, v := range obj {
		switch tv := v.(type) {
		case map[string]any:
			for _, f := range []string{"key", "access", "access_token", "token", "apiKey", "api_key"} {
				if s, ok := tv[f].(string); ok && strings.TrimSpace(s) != "" {
					valid = true
					break
				}
			}
		case string:
			if strings.TrimSpace(tv) != "" {
				valid = true
			}
		}
		if valid {
			break
		}
	}
	if !valid {
		return nil, "", errors.New("invalid OpenCode auth.json: no provider entry with a non-empty key/token found")
	}
	return append(trimmed, '\n'), "", nil
}

func readOpencodeProfileModel(profileDir string) (string, string) {
	raw, err := os.ReadFile(filepath.Join(profileDir, "opencode.json"))
	if err != nil {
		return "", ""
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return "", ""
	}
	switch model := obj["model"].(type) {
	case string:
		id, variant, _ := strings.Cut(strings.TrimSpace(model), "#")
		return id, variant
	case map[string]any:
		provider, id := stringValue(model, "providerID"), stringValue(model, "model")
		if provider != "" && id != "" {
			return provider + "/" + id, stringValue(model, "variant")
		}
	}
	return "", ""
}

func extractOpencodeKeysFromFile(path string) (goKey string, zenKey string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return "", ""
	}
	readKey := func(name string) string {
		if m, ok := obj[name].(map[string]any); ok {
			if k, ok := m["key"].(string); ok {
				return strings.TrimSpace(k)
			}
		}
		return ""
	}
	goKey = readKey("opencode-go")
	zenKey = readKey("opencode")
	if zenKey == "" {
		zenKey = goKey
	}
	return goKey, zenKey
}

func formatOpencodeModelWithEffort(model, effort string) string {
	m := strings.TrimSpace(model)
	e := strings.TrimSpace(effort)
	if m == "" || e == "" || strings.Contains(m, "#") {
		return m
	}
	return m + "#" + e
}

func stageOpencodeConfig(profCfgPath, runCfgPath, modelOverride string, editProfile bool) (string, int64, error) {
	hash, modNano, err := copyFileWithMode(profCfgPath, runCfgPath, 0o600)
	if err != nil {
		return "", 0, err
	}
	modelOverride = strings.TrimSpace(modelOverride)
	if editProfile {
		return hash, modNano, nil
	}
	raw, err := os.ReadFile(runCfgPath)
	if err != nil {
		return hash, modNano, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		obj = map[string]any{}
	}
	changed := false
	// Enable OpenCode's multi-provider web search ("random" = Exa, Firecrawl,
	// Parallel, Tavily, TinyFish) by default so agents do not block on the
	// first-use Web Search consent prompt. Respect explicit profile overrides
	// (including `"websearch": false` or a pinned provider).
	if _, hasWebSearch := obj["websearch"]; !hasWebSearch {
		obj["websearch"] = map[string]any{"provider": "random"}
		changed = true
	}
	if modelOverride != "" {
		obj["model"] = modelOverride
		// The CLI --model flag accepts provider/model#variant. The v2 TUI
		// reads model variants from an object in opencode.json.
		id, variant, _ := strings.Cut(modelOverride, "#")
		provider, model, _ := strings.Cut(id, "/")
		if provider != "" && model != "" && variant != "" {
			obj["model"] = map[string]string{"providerID": provider, "model": model, "variant": variant}
		}
		changed = true
	}
	if !changed {
		return hash, modNano, nil
	}
	out, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return hash, modNano, err
	}
	if err := os.WriteFile(runCfgPath, append(out, '\n'), 0o600); err != nil {
		return hash, modNano, err
	}
	return hash, modNano, nil
}

// Configure the selected native OpenCode provider in the staged config without
// modifying the source profile or OpenCode's persistent credential store.
func stageOpencodeAPIConfig(path string, keyProvider apiKeyProvider, model ModelInfoSnap) error {
	modelID := workerAPIModelID(keyProvider, model.ID)
	if modelID == "" {
		return fmt.Errorf("invalid %s model", keyProvider.Label)
	}
	cfg, err := readJSONMapFile(path)
	if err != nil {
		return err
	}
	object := func(parent map[string]any, key string) map[string]any {
		o, _ := parent[key].(map[string]any)
		if o == nil {
			o = map[string]any{}
			parent[key] = o
		}
		return o
	}
	nativeProvider, _, _ := strings.Cut(model.ID, "/")
	registeredProvider := keyProvider.ID != googleStudioKeys.ID && keyProvider.ID != openRouterKeys.ID
	providers := object(cfg, "providers")
	provider := map[string]any{}
	if registeredProvider {
		providers[nativeProvider] = provider
		provider["name"] = keyProvider.Label
		// Registered providers use OpenCode's built-in OpenAI Chat Completions
		// adapter. Replace same-ID profile entries so stale options, headers,
		// models, or credentials cannot cross to the registered base URL.
		provider["package"] = "@opencode/ai/providers/openai-compatible"
		provider["settings"] = map[string]any{}
		provider["models"] = map[string]any{}
	} else {
		provider = object(providers, nativeProvider)
	}
	// OpenCode v2 imports legacy auth.json only on the first database
	// migration. Take the key from the private environment for every launch
	// so it works with both fresh and previously migrated databases.
	settings := map[string]any{}
	if registeredProvider {
		settings = provider["settings"].(map[string]any)
	} else {
		settings = object(provider, "settings")
	}
	switch keyProvider.ID {
	case googleStudioKeys.ID:
		provider["package"] = "@opencode/ai/providers/google"
	case openRouterKeys.ID:
		provider["package"] = "@opencode/ai/providers/openrouter"
		clearOpenRouterRouteOverrides(provider)
	}
	settings["apiKey"] = "{env:" + keyProvider.Env + "}"
	settings["baseURL"] = keyProvider.BaseURL
	models := object(provider, "models")
	if registeredProvider || models[modelID] == nil {
		modelCfg := map[string]any{"name": model.Name}
		if model.Name == "" {
			modelCfg["name"] = modelID
		}
		if model.ContextWindow > 0 {
			modelCfg["limit"] = map[string]int64{"context": model.ContextWindow}
		}
		models[modelID] = modelCfg
	}
	if keyProvider.ID == openRouterKeys.ID {
		selected := object(models, modelID)
		// Profile aliases may otherwise cause the native adapter to send a
		// different upstream model than the one the gateway has authorized.
		selected["modelID"] = modelID
		delete(selected, "package")
		clearOpenRouterRouteOverrides(selected)
		variants, _ := selected["variants"].([]any)
		for _, raw := range variants {
			variant, _ := raw.(map[string]any)
			clearOpenRouterRouteOverrides(variant)
		}
	}
	return writeJSONMapFileAtomic(path, cfg, 0o600)
}

// Keep profile tuning and reasoning variants while the session gateway
// controls the endpoint, bearer token and model selection.
func clearOpenRouterRouteOverrides(config map[string]any) {
	settings, _ := config["settings"].(map[string]any)
	delete(settings, "apiKey")
	delete(settings, "baseURL")
	headers, _ := config["headers"].(map[string]any)
	for name := range headers {
		if strings.EqualFold(name, "authorization") {
			delete(headers, name)
		}
	}
	body, _ := config["body"].(map[string]any)
	for name := range body {
		switch strings.ToLower(name) {
		case "model", "models", "route", "preset":
			delete(body, name)
		}
	}
}

func clearOpencodeDBCredentials(dbPath string) error {
	if !isSQLiteFile(dbPath) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := runSQLite(ctx, dbPath, "SELECT name FROM sqlite_master WHERE type='table';")
	if err != nil {
		return fmt.Errorf("inspect opencode.db tables: %w", err)
	}
	present := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name != "" {
			present[name] = true
		}
	}
	for _, table := range []string{"credential", "account_state", "account", "control_account"} {
		if !present[table] {
			continue
		}
		if _, err := runSQLite(ctx, dbPath, "DELETE FROM "+table+";"); err != nil {
			return fmt.Errorf("clear opencode.db table %s: %w", table, err)
		}
	}
	return nil
}

func buildOpencodeSandboxLayout(ctx SandboxBuildCtx) (*SandboxLayout, error) {
	if err := initOpencodeProfileDir(ctx.ProfileDir); err != nil {
		return nil, err
	}
	dataStateDir, err := ctx.runtimeStateDir("opencode-data", "auth.json")
	if err != nil {
		return nil, err
	}
	cfgStateDir := filepath.Join(ctx.SessionDir, "state", "opencode-cfg")
	if err := os.MkdirAll(dataStateDir, 0o700); err != nil {
		return nil, err
	}
	if ctx.OrchestratorStateRoot != "" || ctx.ProfileStateRoot != "" {
		if err := clearOpencodeDBCredentials(filepath.Join(dataStateDir, "opencode.db")); err != nil {
			return nil, fmt.Errorf("clear opencode cached db credentials: %w", err)
		}
	}
	if err := os.MkdirAll(cfgStateDir, 0o700); err != nil {
		return nil, err
	}

	ocConfigDst := filepath.Join(ctx.RealHome, ".config", "opencode")
	ocDataDst := filepath.Join(ctx.RealHome, ".local", "share", "opencode")

	layout := &SandboxLayout{
		LaunchBin: ctx.BinPath,
		StateDir:  dataStateDir,
		ExtraEnv: []string{
			"OPENCODE_CONFIG_DIR=" + ocConfigDst,
			"OPENCODE_DISABLE_AUTOUPDATE=1",
		},
	}
	if ctx.Autonomous {
		layout.ExtraEnv = append(layout.ExtraEnv, `OPENCODE_PERMISSION={"*":"allow"}`)
	}

	// Copy opencode.json into writable cfgStateDir (avoid EBUSY on atomic rename)
	// and stage effective model override for TUI & headless runs without mutating the profile.
	profCfg := filepath.Join(ctx.ProfileDir, "opencode.json")
	runCfg := filepath.Join(cfgStateDir, "opencode.json")
	model, effort := ctx.Model, ctx.Effort
	if ctx.OrchestratorStateRoot != "" {
		uiState := filepath.Join(ctx.OrchestratorStateRoot, opencodeTUIState)
		if err := os.MkdirAll(uiState, 0o700); err != nil {
			return nil, err
		}
		layout.Mounts = append(layout.Mounts, SandboxMount{
			Src: uiState, Dst: filepath.Join(ctx.RealHome, ".local", "state", "opencode"),
		})
		if model == "" {
			var savedEffort string
			model, savedEffort = readOpencodeRuntimeModel(ctx.OrchestratorStateRoot)
			if effort == "" {
				effort = savedEffort
			}
		}
	}
	stagedModel := formatOpencodeModelWithEffort(model, effort)
	zcodeStage := ctx.Zcode != nil && len(ctx.Zcode.models) > 0
	var origProfRaw []byte
	if ctx.EditProfile && zcodeStage {
		origProfRaw, _ = os.ReadFile(profCfg)
	}
	if hash, modNano, err := stageOpencodeConfig(profCfg, runCfg, stagedModel, ctx.EditProfile && !zcodeStage); err != nil {
		return nil, fmt.Errorf("stage opencode config: %w", err)
	} else {
		if ctx.EditProfile && !zcodeStage {
			layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
				SandboxPath: runCfg,
				TargetPath:  profCfg,
				Mode:        0o600,
				OrigHash:    hash,
				OrigModNano: modNano,
			})
		} else if !ctx.EditProfile {
			if err := ctx.stageMCPConfig("opencode", runCfg); err != nil {
				return nil, err
			}
		}
	}

	if ctx.CommandCode != nil && !ctx.EditProfile {
		if err := ctx.CommandCode.stage(runCfg, layout, ocConfigDst); err != nil {
			return nil, fmt.Errorf("stage Command Code config: %w", err)
		}
	} else if zcodeStage {
		if err := ctx.Zcode.stage(runCfg, layout, ocConfigDst); err != nil {
			return nil, fmt.Errorf("stage ZCode config: %w", err)
		}
		if ctx.EditProfile {
			if hash, modNano, ok := fileSHA256AndMod(runCfg); ok {
				layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
					SandboxPath:         runCfg,
					TargetPath:          profCfg,
					Mode:                0o600,
					OrigHash:            hash,
					OrigModNano:         modNano,
					TransformBeforeSync: stripEphemeralZcodeOpencodeConfig(origProfRaw),
				})
			}
		}
	} else if ctx.OpencodeAPIModel.ID != "" {
		if ctx.OpencodeAPIProvider.ID == globalRouterProviderID {
			if err := stageGlobalRouterOpencodeProvider(runCfg, ctx.OpencodeAPIProvider, ctx.OpencodeAPIModel, dataStateDir, filepath.Join(ocConfigDst, "herdr-models.json"), layout); err != nil {
				return nil, fmt.Errorf("stage %s config: %w", ctx.OpencodeAPIProvider.Label, err)
			}
		} else if err := stageOpencodeAPIConfig(runCfg, ctx.OpencodeAPIProvider, ctx.OpencodeAPIModel); err != nil {
			return nil, fmt.Errorf("stage %s config: %w", ctx.OpencodeAPIProvider.Label, err)
		}
	}

	// Optional AGENTS.md + profile system prompt injection
	profAgents := filepath.Join(ctx.ProfileDir, "AGENTS.md")
	runAgents := filepath.Join(cfgStateDir, "AGENTS.md")
	if sf, err := stageAgentsPromptFile(profAgents, runAgents, ctx.SystemPrompt, ctx.EditProfile); err != nil {
		return nil, fmt.Errorf("stage opencode system prompt: %w", err)
	} else if sf != nil {
		layout.SyncFiles = append(layout.SyncFiles, *sf)
	}

	// Only OAuth accounts stage or sync auth.json. API keys use the
	// per-launch provider setting without importing into persistent SQLite.
	if ctx.OpencodeAPIModel.ID == "" && ctx.CommandCode == nil && ctx.Zcode == nil {
		// Stage single account auth.json into writable dataStateDir + vault sync-back
		vaultAuth := filepath.Join(ctx.VaultPath, ".local", "share", "opencode", "auth.json")
		runAuth := filepath.Join(dataStateDir, "auth.json")
		if _, err := os.Stat(vaultAuth); err == nil {
			hash, modNano, err := copyFileWithMode(vaultAuth, runAuth, 0o600)
			if err != nil {
				return nil, fmt.Errorf("stage opencode auth.json: %w", err)
			}
			layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
				SandboxPath: runAuth,
				TargetPath:  vaultAuth,
				Mode:        0o600,
				IsOAuth:     true,
				Harness:     "opencode",
				OrigHash:    hash,
				OrigModNano: modNano,
			})
			goKey, zenKey := extractOpencodeKeysFromFile(runAuth)
			if goKey != "" {
				layout.ExtraEnv = append(layout.ExtraEnv, "OPENCODE_GO_API_KEY="+goKey)
			}
			if zenKey != "" {
				layout.ExtraEnv = append(layout.ExtraEnv, "OPENCODE_API_KEY="+zenKey)
			}
		} else {
			layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
				SandboxPath: runAuth,
				TargetPath:  vaultAuth,
				Mode:        0o600,
				IsOAuth:     true,
				Harness:     "opencode",
			})
		}
	}

	layout.Mounts = append(layout.Mounts,
		SandboxMount{Src: dataStateDir, Dst: ocDataDst, ReadOnly: false},
		SandboxMount{Src: cfgStateDir, Dst: ocConfigDst, ReadOnly: false},
		SandboxMount{Src: filepath.Join(ctx.ProfileDir, "skills"), Dst: filepath.Join(ocConfigDst, "skills"), ReadOnly: !ctx.EditProfile},
		SandboxMount{Src: filepath.Join(ctx.ProfileDir, "agents"), Dst: filepath.Join(ocConfigDst, "agents"), ReadOnly: !ctx.EditProfile},
		SandboxMount{Src: filepath.Join(ctx.ProfileDir, "commands"), Dst: filepath.Join(ocConfigDst, "commands"), ReadOnly: !ctx.EditProfile},
	)
	layout.Mounts = mountBinaryAndResolvedTarget(layout.Mounts, ctx.BinPath, ctx.RealHome)
	return layout, nil
}

func buildOpencodeLaunchArgs(opts LaunchOpts) []string {
	// Each launch needs its own private server to avoid collisions on
	// managed service port 49374 in host network mode.
	//
	// OpenCode v2.x CLI split:
	// - Interactive TTY runs (Herdr tabs, `hc run --bg` PTY workers, `--edit-profile`, or
	//   no `--task`): launch the full native interactive TUI,
	//   which natively emits Herdr OSC 7501 status reports (`working`/`idle`) and remains
	//   watchable, steerable via `hc send`, and available for follow-up turns.
	//   Root `opencode` does not accept `--model`. For routed workers Pool
	//   creates a session pinned to that model and attaches it via --session.
	//   Registered OpenAI-compatible providers use the warm launcher below so the
	//   TUI's own server already lists the pinned model before its startup prompt.
	// - Non-TTY piped runs with `--task`: fall back to headless `opencode run --model ...`
	//   so non-interactive scripts without a PTY also work cleanly.
	task := strings.TrimSpace(opts.Task)
	if !opts.InteractiveTTY && !opts.EditProfile && task != "" {
		args := []string{opts.BinPath, "run", "--standalone"}
		if opts.Autonomous {
			args = append(args, "--auto")
		}
		if m := formatOpencodeModelWithEffort(opts.Model, opts.Effort); m != "" {
			args = append(args, "--model", m)
		}
		if opts.NativeSession != "" {
			args = append(args, "--session", opts.NativeSession)
		} else if opts.Resume {
			args = append(args, "--continue")
		}
		args = append(args, opts.ExtraArgs...)
		args = append(args, "--", task)
		return args
	}

	args := []string{opts.BinPath, "--standalone"}
	if opts.OpencodeWarm && opts.InteractiveTTY && !opts.EditProfile &&
		task != "" && opts.NativeSession != "" && strings.TrimSpace(opts.Model) != "" {
		args = opencodeWarmArgs(opts.BinPath, formatOpencodeModelWithEffort(opts.Model, opts.Effort))
	}
	if opts.Autonomous {
		args = append(args, "--auto")
	}
	if opts.NativeSession != "" {
		args = append(args, "--session", opts.NativeSession)
	} else if opts.Resume {
		args = append(args, "--continue")
	}
	if task != "" {
		args = append(args, "--prompt", task)
	}
	return append(args, opts.ExtraArgs...)
}

func extractOpencodeHandoffSummary(sessionStateDir string, maxChars int) (string, error) {
	if maxChars <= 0 {
		maxChars = 4000
	}
	root := filepath.Join(sessionStateDir, "opencode-data")
	if tail := readOpencodeSQLiteSummary(root, maxChars); tail != "" {
		return "### Recent OpenCode session\n" + tail, nil
	}
	newestPath := findNewestMatchingFile(root, ".jsonl")
	if newestPath == "" {
		return "", nil
	}
	tail := readJSONLTailSummary(newestPath, 20, maxChars)
	if tail == "" {
		return "", nil
	}
	return "### Recent OpenCode session\n" + tail, nil
}

// OpenCode stores transcripts in SQLite. Read only visible text from the
// newest root session, never credentials, system instructions, or tool output.
func readOpencodeSQLiteSummary(root string, maxChars int) string {
	sqlite, _ := exec.LookPath("sqlite3")
	dbs, _ := filepath.Glob(filepath.Join(root, "opencode*.db"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, db := range dbs {
		for _, query := range []string{
			`SELECT substr(json_extract(part.data, '$.text'), 1, 1200) AS text FROM session_part AS part
			JOIN session_message AS msg ON part.message_id = msg.id
			WHERE part.type = 'text' AND msg.type = 'assistant'
			AND part.session_id = (SELECT id FROM session_v2 WHERE parent_id IS NULL ORDER BY time_updated DESC LIMIT 1)
			ORDER BY msg.seq DESC, part.ordinal DESC LIMIT 20`,
			`SELECT substr(json_extract(part.data, '$.text'), 1, 1200) AS text FROM part
			JOIN message ON part.message_id = message.id
			WHERE json_extract(part.data, '$.type') = 'text' AND json_extract(message.data, '$.role') = 'assistant'
			AND part.session_id = (SELECT id FROM session WHERE parent_id IS NULL ORDER BY time_updated DESC LIMIT 1)
			ORDER BY message.time_created DESC, part.id DESC LIMIT 20`,
		} {
			var cmd *exec.Cmd
			if sqlite != "" {
				cmd = exec.CommandContext(ctx, sqlite, "-batch", "-readonly", "-json", db, query)
			} else {
				// Minimal Fedora installations may have SQLite libraries but
				// no CLI. Use the same read-only query via Python's stdlib.
				const readRows = `import json, pathlib, sqlite3, sys
uri = pathlib.Path(sys.argv[1]).absolute().as_uri() + "?mode=ro"
db = sqlite3.connect(uri, uri=True, timeout=1)
print(json.dumps([{"text": text} for text, in db.execute(sys.argv[2])]))`
				cmd = exec.CommandContext(ctx, opencodePython, "-I", "-c", readRows, db, query)
			}
			raw, err := cmd.Output()
			if err != nil {
				continue
			}
			var rows []struct{ Text string }
			if err := json.Unmarshal(raw, &rows); err != nil || len(rows) == 0 {
				continue
			}
			var lines []string
			for i := len(rows) - 1; i >= 0; i-- {
				if line := summarizeTranscriptObj(map[string]any{"role": "assistant", "text": rows[i].Text}); line != "" {
					lines = append(lines, line)
				}
			}
			for len(lines) > 1 && len(strings.Join(lines, "\n")) > maxChars {
				lines = lines[1:]
			}
			if len(lines) > 0 {
				return truncateRunes(strings.Join(lines, "\n"), maxChars)
			}
		}
	}
	return ""
}

// --- KIMI CODE (Moonshot AI native CLI) ---

func normalizeKimiOAuth(raw []byte) ([]byte, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, "", errors.New("Kimi Code credentials content is empty")
	}
	if trimmed[0] != '{' {
		key := strings.TrimSpace(string(trimmed))
		if strings.ContainsAny(key, "\r\n ") {
			return nil, "", errors.New("invalid Kimi API key: expected single-line API key or kimi-code.json")
		}
		wrapped := map[string]any{"api_key": key}
		out, err := json.MarshalIndent(wrapped, "", "  ")
		if err != nil {
			return nil, "", err
		}
		return append(out, '\n'), "", nil
	}

	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, "", errors.New("Kimi credentials must be a valid JSON object or API key")
	}
	email, _ := obj["email"].(string)
	hasCred := false
	for _, k := range []string{"access_token", "refresh_token", "api_key", "apiKey"} {
		if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
			hasCred = true
			break
		}
	}
	if !hasCred {
		return nil, "", errors.New("invalid Kimi credentials JSON: expected access_token, refresh_token, or api_key")
	}
	// Normalize apiKey -> api_key
	if k, ok := obj["apiKey"].(string); ok && strings.TrimSpace(k) != "" {
		if _, has := obj["api_key"]; !has {
			obj["api_key"] = strings.TrimSpace(k)
			delete(obj, "apiKey")
			out, err := json.MarshalIndent(obj, "", "  ")
			if err != nil {
				return nil, "", err
			}
			return append(out, '\n'), strings.TrimSpace(email), nil
		}
	}
	return append(trimmed, '\n'), strings.TrimSpace(email), nil
}

func readKimiProfileModel(profileDir string) (string, string) {
	raw, err := os.ReadFile(filepath.Join(profileDir, "config.toml"))
	if err != nil {
		return "", ""
	}
	inSection := false
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "[") {
			inSection = true
			continue
		}
		if inSection {
			continue
		}
		eq := strings.IndexByte(t, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(t[:eq])
		val := strings.TrimSpace(t[eq+1:])
		if idx := strings.Index(val, " #"); idx >= 0 {
			val = strings.TrimSpace(val[:idx])
		}
		val = strings.Trim(val, `"'`)
		if key == "default_model" || key == "model" {
			return val, ""
		}
	}
	return "", ""
}

func ensureKimiFileOAuthConfig(configPath string) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return
	}
	content := string(raw)
	const header = `[providers."managed:kimi-code".oauth]`
	const storageLine = `storage = "file"`
	if strings.Contains(content, header) && strings.Contains(content, storageLine) {
		return
	}
	if len(content) > 0 && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	content += "\n" + header + "\n" + storageLine + "\nkey = \"oauth/kimi-code\"\n"
	_ = os.WriteFile(configPath, []byte(content), 0o600)
}

func readKimiCredsKind(path string) (isOAuth bool, apiKey string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, ""
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return false, ""
	}
	if s, ok := obj["access_token"].(string); ok && strings.TrimSpace(s) != "" {
		return true, ""
	}
	if s, ok := obj["refresh_token"].(string); ok && strings.TrimSpace(s) != "" {
		return true, ""
	}
	if s, ok := obj["api_key"].(string); ok && strings.TrimSpace(s) != "" {
		return false, strings.TrimSpace(s)
	}
	return false, ""
}

func buildKimiSandboxLayout(ctx SandboxBuildCtx) (*SandboxLayout, error) {
	if err := initKimiProfileDir(ctx.ProfileDir); err != nil {
		return nil, err
	}
	previousConfig := readOrchestratorConfig(ctx.OrchestratorStateRoot, "kimi")
	stateDir, err := ctx.runtimeStateDir("kimi-code", "credentials/kimi-code.json", "mcp.json", "AGENTS.md", "SYSTEM.md")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "credentials"), 0o700); err != nil {
		return nil, err
	}
	kimiHome := filepath.Join(ctx.RealHome, ".kimi-code")
	legacyKimiHome := filepath.Join(ctx.RealHome, ".kimi")

	layout := &SandboxLayout{
		LaunchBin: ctx.BinPath,
		StateDir:  stateDir,
		ExtraEnv: []string{
			"KIMI_CODE_HOME=" + kimiHome,
			"KIMI_SHARE_DIR=" + kimiHome,
		},
	}

	// Stage single account credentials/kimi-code.json
	vaultAuth := filepath.Join(ctx.VaultPath, ".kimi-code", "credentials", "kimi-code.json")
	if _, err := os.Stat(vaultAuth); err != nil {
		legacyVault := filepath.Join(ctx.VaultPath, ".kimi", "credentials", "kimi-code.json")
		if _, lerr := os.Stat(legacyVault); lerr == nil {
			vaultAuth = legacyVault
		}
	}
	runAuth := filepath.Join(stateDir, "credentials", "kimi-code.json")
	isOAuth := false
	apiKey := ""
	if _, err := os.Stat(vaultAuth); err == nil {
		hash, modNano, cerr := copyFileWithMode(vaultAuth, runAuth, 0o600)
		if cerr != nil {
			return nil, fmt.Errorf("stage kimi credentials: %w", cerr)
		}
		isOAuth, apiKey = readKimiCredsKind(runAuth)
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runAuth,
			TargetPath:  filepath.Join(ctx.VaultPath, ".kimi-code", "credentials", "kimi-code.json"),
			Mode:        0o600,
			IsOAuth:     true,
			Harness:     "kimi",
			OrigHash:    hash,
			OrigModNano: modNano,
		})
	} else {
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runAuth,
			TargetPath:  filepath.Join(ctx.VaultPath, ".kimi-code", "credentials", "kimi-code.json"),
			Mode:        0o600,
			IsOAuth:     true,
			Harness:     "kimi",
		})
	}
	if apiKey != "" {
		layout.ExtraEnv = append(layout.ExtraEnv, "KIMI_API_KEY="+apiKey)
	}

	// Copy config.toml & mcp.json into writable stateDir
	profCfg := filepath.Join(ctx.ProfileDir, "config.toml")
	runCfg := filepath.Join(stateDir, "config.toml")
	if ctx.Model != "" {
		if previousConfig == nil {
			previousConfig = map[string]any{}
		}
		setConfigValue(previousConfig, "default_model", ctx.Model)
	}
	if ctx.Effort != "" {
		if previousConfig == nil {
			previousConfig = map[string]any{}
		}
		setConfigValue(previousConfig, "thinking.enabled", ctx.Effort != "none" && ctx.Effort != "off")
		if ctx.Effort != "none" && ctx.Effort != "off" {
			setConfigValue(previousConfig, "thinking.effort", ctx.Effort)
		}
	}
	if hash, modNano, err := stageModelConfig(profCfg, runCfg, "kimi", previousConfig); err != nil {
		return nil, fmt.Errorf("stage kimi config: %w", err)
	} else {
		if isOAuth {
			// Force file-backed OAuth inside bwrap (no D-Bus keyring available),
			// including sandboxed --edit-profile sessions.
			ensureKimiFileOAuthConfig(runCfg)
			if updatedHash, updatedMod, ok := fileSHA256AndMod(runCfg); ok {
				hash, modNano = updatedHash, updatedMod
			}
		}
		if ctx.EditProfile {
			layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
				SandboxPath: runCfg,
				TargetPath:  profCfg,
				Mode:        0o600,
				OrigHash:    hash,
				OrigModNano: modNano,
			})
		}
	}

	profMCP := filepath.Join(ctx.ProfileDir, "mcp.json")
	runMCP := filepath.Join(stateDir, "mcp.json")
	if hash, modNano, err := copyFileWithMode(profMCP, runMCP, 0o600); err == nil {
		if ctx.EditProfile {
			layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
				SandboxPath: runMCP,
				TargetPath:  profMCP,
				Mode:        0o600,
				OrigHash:    hash,
				OrigModNano: modNano,
			})
		} else if err := ctx.stageMCPConfig("kimi", runMCP); err != nil {
			return nil, err
		}
	} else {
		return nil, fmt.Errorf("stage kimi MCP config: %w", err)
	}

	// Keep AGENTS.md as workspace guidance. Kimi loads SYSTEM.md into the
	// main agent's system prompt, including for new sessions in the same TUI.
	profAgents := filepath.Join(ctx.ProfileDir, "AGENTS.md")
	runAgents := filepath.Join(stateDir, "AGENTS.md")
	if sf, err := stageAgentsPromptFile(profAgents, runAgents, "", ctx.EditProfile); err != nil {
		return nil, fmt.Errorf("stage kimi AGENTS.md: %w", err)
	} else if sf != nil {
		layout.SyncFiles = append(layout.SyncFiles, *sf)
	}
	profSystem := filepath.Join(ctx.ProfileDir, "SYSTEM.md")
	runSystem := filepath.Join(stateDir, "SYSTEM.md")
	prompt := strings.TrimSpace(ctx.SystemPrompt)
	if prompt != "" {
		if raw, err := os.ReadFile(profSystem); (err == nil || os.IsNotExist(err)) && len(bytes.TrimSpace(raw)) == 0 {
			prompt += "\n\n${base_prompt}"
		}
	}
	if sf, err := stageAgentsPromptFile(profSystem, runSystem, prompt, ctx.EditProfile); err != nil {
		return nil, fmt.Errorf("stage kimi system prompt: %w", err)
	} else if sf != nil {
		layout.SyncFiles = append(layout.SyncFiles, *sf)
	}

	layout.Mounts = append(layout.Mounts,
		SandboxMount{Src: stateDir, Dst: kimiHome, ReadOnly: false},
		// Also bind at legacy ~/.kimi so both new and older Kimi CLI builds see identical state
		SandboxMount{Src: stateDir, Dst: legacyKimiHome, ReadOnly: false},
		SandboxMount{Src: filepath.Join(ctx.ProfileDir, "skills"), Dst: filepath.Join(kimiHome, "skills"), ReadOnly: !ctx.EditProfile},
	)
	layout.Mounts = mountBinaryAndResolvedTarget(layout.Mounts, ctx.BinPath, ctx.RealHome)
	return layout, nil
}

func buildKimiLaunchArgs(opts LaunchOpts) []string {
	args := []string{opts.BinPath}
	task := strings.TrimSpace(opts.Task)
	// Kimi Code's interactive TUI asks for questions and plans in --yolo mode
	// while still auto-approving routine tool calls. --auto is "Never Ask" and
	// --prompt is one-shot print mode, so neither fits an interactive worker.
	interactive := opts.InteractiveTTY && !opts.EditProfile
	if opts.Autonomous {
		if interactive {
			args = append(args, "--yolo")
		} else if task == "" {
			args = append(args, "--auto")
		}
	}
	if m := strings.TrimSpace(opts.Model); m != "" {
		args = append(args, "--model", m)
	}
	if opts.Resume {
		args = append(args, "--continue")
	}
	args = append(args, opts.ExtraArgs...)
	if task != "" && !interactive {
		// Native print mode uses auto approvals itself and rejects --auto.
		args = append(args, "--prompt", opts.Task)
	}
	return args
}

func extractKimiHandoffSummary(sessionStateDir string, maxChars int) (string, error) {
	if maxChars <= 0 {
		maxChars = 4000
	}
	root := filepath.Join(sessionStateDir, "kimi-code")
	newestPath := findNewestMatchingFile(root, "wire.jsonl")
	if newestPath == "" {
		newestPath = findNewestMatchingFile(root, ".jsonl")
	}
	if newestPath == "" {
		return "", nil
	}
	tail := readJSONLTailSummary(newestPath, 20, maxChars)
	if tail == "" {
		return "", nil
	}
	return "### Recent Kimi Code session\n" + tail, nil
}

func findNewestMatchingFile(root, suffix string) string {
	var newestPath string
	var newestMod int64
	suffix = strings.ToLower(suffix)
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(info.Name()), suffix) {
			if info.ModTime().UnixNano() > newestMod {
				newestMod = info.ModTime().UnixNano()
				newestPath = path
			}
		}
		return nil
	})
	return newestPath
}
