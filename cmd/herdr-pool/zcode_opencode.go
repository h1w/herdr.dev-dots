package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"herdr-pool/shared/zcodecatalog"
)

const (
	zcodeOpencodeProvider = "zcode"
	zcodeOpencodeLabel    = "ZCode (Z.AI GLM)"
	zcodeTokenEnv         = "HERDR_ZCODE_TOKEN"
)

// Existing zcode-* accounts keep their native "zcode" harness identity, and
// are also eligible to run through the OpenCode harness. They are never mixed
// with OpenCode Go/Zen, Command Code, or registered API providers.
func isZcodeOpencodeAccount(harness, provider, authProvider string) bool {
	return strings.EqualFold(strings.TrimSpace(harness), "zcode") &&
		strings.TrimSpace(provider) == "" && strings.TrimSpace(authProvider) == ""
}

func isZcodeAccountID(id string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(id)), "zcode-")
}

// accountSupportsHarness reports whether an account can serve a target harness.
// Native OpenCode accounts serve only opencode; zcode accounts serve both their
// native zcode harness and opencode.
func accountSupportsHarness(harness, provider, authProvider, target string) bool {
	target = strings.ToLower(strings.TrimSpace(target))
	if target == "" || strings.EqualFold(strings.TrimSpace(harness), target) {
		return true
	}
	return target == "opencode" && isZcodeOpencodeAccount(harness, provider, authProvider)
}

func accountSupportsHarnessStatus(acc AccountStatus, target string) bool {
	return accountSupportsHarness(acc.Harness, acc.Provider, acc.AuthProvider, target)
}

func accountSupportsHarnessRegistry(acc Account, target string) bool {
	return accountSupportsHarness(acc.Harness, acc.Provider, acc.AuthProvider, target)
}

func isZcodeAccountStatus(acc AccountStatus) bool {
	return isZcodeOpencodeAccount(acc.Harness, acc.Provider, acc.AuthProvider)
}

func isZcodeOpencodeLaunch(harness string, acc AccountStatus) bool {
	return strings.EqualFold(strings.TrimSpace(harness), "opencode") && isZcodeAccountStatus(acc)
}

func stripZcodeProviderPrefix(id string) string {
	s := strings.TrimSpace(id)
	lower := strings.ToLower(s)
	for _, pref := range []string{"zcode/", "zai/", "bigmodel/"} {
		if strings.HasPrefix(lower, pref) {
			return strings.TrimSpace(s[len(pref):])
		}
	}
	return s
}

func hasZcodeModelPrefix(id string) bool {
	lower := strings.ToLower(strings.TrimSpace(id))
	return strings.HasPrefix(lower, "zcode/") ||
		strings.HasPrefix(lower, "zai/") ||
		strings.HasPrefix(lower, "bigmodel/")
}

func normalizeZcodeModel(m ModelInfoSnap) ModelInfoSnap {
	base := stripZcodeProviderPrefix(m.ID)
	id, levels, defaultLevel := zcodecatalog.Apply(base, m.Name, m.ReasoningLevels, m.ReasoningDefault)
	m.ID = id
	m.ReasoningLevels = levels
	m.ReasoningDefault = defaultLevel
	return m
}

func formatZcodeOpencodeModelID(m ModelInfoSnap) string {
	n := normalizeZcodeModel(m)
	if n.ID == "" {
		return ""
	}
	return zcodeOpencodeProvider + "/" + n.ID
}

func isZcodePolicyContext(harness, accID string) bool {
	h := strings.ToLower(strings.TrimSpace(harness))
	return h == "zcode" || (h == "opencode" && isZcodeAccountID(accID))
}

func isZcodePolicyIDContext(harness, accID, formattedID string) bool {
	if isZcodePolicyContext(harness, accID) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(harness), "opencode") &&
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(formattedID)), zcodeOpencodeProvider+"/")
}

func isZcodeOpencodeSnapshot(harness, accID string, snap AccountQuotaSnap) bool {
	if !strings.EqualFold(strings.TrimSpace(harness), "opencode") {
		return false
	}
	if isZcodeAccountID(accID) || isZcodeAccountID(snap.AccountID) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(snap.Harness), "zcode") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(snap.Provider)) {
	case "zai-glm", "zcode", "zai", "bigmodel":
		return true
	}
	// Explicit provider-backed OpenCode accounts (including OpenCode Go/Zen
	// and Command Code) are never reinterpreted as ZCode snapshots.
	if strings.TrimSpace(snap.Provider) != "" {
		return false
	}
	if h := strings.TrimSpace(snap.Harness); h != "" && !strings.EqualFold(h, "opencode") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(snap.Harness), "opencode") && strings.TrimSpace(snap.AccountID) != "" && !isZcodeAccountID(snap.AccountID) {
		return false
	}
	// Bare snapshots without identity fields (or an OpenCode view without an
	// account ID) are recognized only by native ZCode GLM IDs (never by
	// other providers' prefixed IDs like opencode-go/glm-5.3-flash).
	for _, m := range snap.Models {
		grp := strings.ToLower(strings.TrimSpace(m.Group))
		if strings.Contains(grp, "opencode") || strings.Contains(grp, "openrouter") || strings.Contains(grp, "google") || strings.Contains(grp, "command code") {
			continue
		}
		base := stripZcodeProviderPrefix(m.ID)
		if !strings.Contains(base, "/") && zcodecatalog.IsNativeGLM(base) {
			return true
		}
	}
	return false
}

func isZcodeOpencodeSnapshotFor(harness, accID string, snap AccountQuotaSnap, requested string) bool {
	if isZcodeOpencodeSnapshot(harness, accID, snap) {
		return true
	}
	if !strings.EqualFold(strings.TrimSpace(harness), "opencode") {
		return false
	}
	if strings.TrimSpace(snap.Harness) != "" || strings.TrimSpace(snap.Provider) != "" || strings.TrimSpace(snap.AccountID) != "" || isZcodeAccountID(accID) {
		return false
	}
	if hasZcodeModelPrefix(requested) {
		return true
	}
	return false
}

func zcodePolicyCandidates(formattedID, rawID string) map[string]bool {
	set := map[string]bool{}
	add := func(id string) {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" {
			return
		}
		set[id] = true
		base := stripZcodeProviderPrefix(id)
		if base != "" {
			set[base] = true
			set[zcodeOpencodeProvider+"/"+base] = true
			set["zai/"+base] = true
			set["bigmodel/"+base] = true
		}
	}
	add(formattedID)
	add(rawID)
	return set
}

func modelIDAllowedByZcodePolicy(enabled []string, formattedID, rawID string) bool {
	if enabled == nil {
		return true
	}
	candidates := zcodePolicyCandidates(formattedID, rawID)
	for _, id := range enabled {
		if candidates[strings.ToLower(strings.TrimSpace(id))] {
			return true
		}
	}
	return false
}

func normalizeCatalogModelForPolicy(harness, accID, formattedID string, m ModelInfoSnap) ModelInfoSnap {
	if isZcodePolicyIDContext(harness, accID, formattedID) {
		return normalizeZcodeModel(m)
	}
	return normalizeCatalogModel(harness, m)
}

func normalizeCatalogModelForAccount(harness, accID string, snap AccountQuotaSnap, m ModelInfoSnap) ModelInfoSnap {
	if isZcodeOpencodeSnapshot(harness, accID, snap) {
		return normalizeZcodeModel(m)
	}
	return normalizeCatalogModel(harness, m)
}

func formatAccountModelIDForAccount(harness, accID string, snap AccountQuotaSnap, m ModelInfoSnap) string {
	if isZcodeOpencodeSnapshot(harness, accID, snap) {
		return formatZcodeOpencodeModelID(m)
	}
	return formatAccountModelID(harness, m)
}

func skipModelInCatalogForAccount(harness, accID string, snap AccountQuotaSnap, m ModelInfoSnap) bool {
	if isDecisionOnlyModel(m) {
		return true
	}
	if isZcodeOpencodeSnapshot(harness, accID, snap) {
		base := stripZcodeProviderPrefix(m.ID)
		if strings.HasPrefix(strings.ToLower(base), "glm-") {
			if snap.APIKeyAccount {
				if !zcodecatalog.IsNativeGLM(base) {
					return true
				}
			} else if !zcodecatalog.IsCodingPlanModel(base) {
				return true
			}
		}
		return false
	}
	if strings.EqualFold(strings.TrimSpace(harness), "zcode") && strings.HasPrefix(strings.ToLower(strings.TrimSpace(m.ID)), "glm-") {
		if snap.APIKeyAccount {
			if !zcodecatalog.IsNativeGLM(m.ID) {
				return true
			}
		} else if !zcodecatalog.IsCodingPlanModel(m.ID) {
			return true
		}
	}
	return false
}

func resolvePolicyModelNote(notes map[string]string, harness, accID, formattedID, rawID string) string {
	if len(notes) == 0 {
		return ""
	}
	if note := resolveModelNote(notes, harness, formattedID, rawID); note != "" {
		return note
	}
	if !isZcodePolicyIDContext(harness, accID, formattedID) {
		return ""
	}
	base := stripZcodeProviderPrefix(rawID)
	if base == "" {
		base = stripZcodeProviderPrefix(formattedID)
	}
	if base == "" {
		return ""
	}
	for _, candidate := range []string{
		base,
		zcodeOpencodeProvider + "/" + base,
		"zai/" + base,
		"bigmodel/" + base,
	} {
		if note := resolveModelNote(notes, "zcode", candidate, base); note != "" {
			return note
		}
		if note := resolveModelNote(notes, "", candidate, base); note != "" {
			return note
		}
	}
	return ""
}

// zcodeRuntime is the fixed per-launch view exposed to the private gateway.
// The provider credential itself never enters the sandbox.
type zcodeRuntime struct {
	baseURL string
	models  map[string]ModelInfoSnap
}

func zcodeModels(account string, snap AccountQuotaSnap, policy ResolvedSpacePolicy, freeOnly bool) map[string]ModelInfoSnap {
	models := make(map[string]ModelInfoSnap)
	if snap.Status != "ok" || !isZcodeOpencodeSnapshot("opencode", account, withZcodeSnapshotAccount(account, snap)) ||
		!slices.Contains(policy.AllowedAccounts, account) {
		return models
	}
	snap = withZcodeSnapshotAccount(account, snap)
	allowed := extractUsableModelsForAccount("opencode", account, snap, policy, freeOnly)
	for _, raw := range snap.Models {
		m := normalizeCatalogModelForAccount("opencode", account, snap, raw)
		if skipModelInCatalogForAccount("opencode", account, snap, m) {
			continue
		}
		fid := formatAccountModelIDForAccount("opencode", account, snap, m)
		if fid == "" || !slices.Contains(allowed, fid) {
			continue
		}
		levels, allDisabled := allowedReasoningLevelsForAccount(policy, account, "opencode", fid, m)
		if allDisabled {
			continue
		}
		out := raw
		out.ID = fid
		out.ReasoningLevels = levels
		out.ReasoningDefault = m.ReasoningDefault
		models[m.ID] = out
	}
	return models
}

func withZcodeSnapshotAccount(account string, snap AccountQuotaSnap) AccountQuotaSnap {
	if snap.AccountID == "" {
		snap.AccountID = account
	}
	if snap.Harness == "" && isZcodeAccountID(account) {
		snap.Harness = "zcode"
	}
	return snap
}

func zcodeEffortBody(effort string) map[string]any {
	e := zcodecatalog.NormalizeEffort(effort)
	if e == "" || e == "disabled" {
		return map[string]any{"thinking": map[string]string{"type": "disabled"}}
	}
	return map[string]any{
		"thinking":      map[string]string{"type": "adaptive"},
		"output_config": map[string]string{"effort": e},
	}
}

func zcodeNativeModel(rawID string, m ModelInfoSnap) (map[string]any, error) {
	input := []string{"text"}
	for _, mode := range m.InputModalities {
		if mode == "file" {
			mode = "pdf"
		}
		if (mode == "image" || mode == "pdf") && !slices.Contains(input, mode) {
			input = append(input, mode)
		}
	}
	variants := make([]map[string]any, 0, len(m.ReasoningLevels))
	seen := map[string]bool{}
	for _, rawLevel := range m.ReasoningLevels {
		level := zcodecatalog.NormalizeEffort(rawLevel)
		switch level {
		case "disabled", "low", "high", "max":
		default:
			return nil, fmt.Errorf("unknown ZCode reasoning effort on %s", m.ID)
		}
		if seen[level] {
			continue
		}
		seen[level] = true
		variants = append(variants, map[string]any{"id": level, "body": zcodeEffortBody(level)})
	}
	name := m.Name
	if name == "" {
		name = rawID
	}
	cfg := map[string]any{
		"name": name, "modelID": rawID, "package": "@opencode/ai/providers/anthropic-compatible",
		"capabilities": map[string]any{
			"tools": true, "input": input, "output": []string{"text"},
			// Suppress the adapter's inferred variants. Use only verified
			// native ZCode reasoning levels.
			"reasoning": map[string]bool{"supported": len(variants) > 0},
		},
		"variants": variants,
	}
	// Give OpenCode's unlabelled default the model's canonical default effort
	// when enabled, falling back to the first allowed variant otherwise.
	if len(variants) > 0 {
		defaultBody := variants[0]["body"]
		if def := zcodecatalog.NormalizeEffort(m.ReasoningDefault); def != "" {
			for _, v := range variants {
				if id, _ := v["id"].(string); id == def {
					defaultBody = v["body"]
					break
				}
			}
		}
		cfg["body"] = defaultBody
	}
	if m.ContextWindow > 0 {
		limit := map[string]int64{"context": m.ContextWindow}
		if m.MaxOutputTokens > 0 {
			limit["output"] = m.MaxOutputTokens
		}
		cfg["limit"] = limit
	}
	if m.InputPricePer1M != nil && m.OutputPricePer1M != nil {
		cfg["cost"] = map[string]any{"input": *m.InputPricePer1M, "output": *m.OutputPricePer1M}
	}
	return cfg, nil
}

func (runtime *zcodeRuntime) stage(path string, layout *SandboxLayout, configDir string) error {
	if runtime.baseURL == "" || len(runtime.models) == 0 {
		return errors.New("no authorized ZCode models")
	}
	cfg, err := readJSONMapFile(path)
	if err != nil {
		return err
	}
	models := make(map[string]any, len(runtime.models))
	for rawID, m := range runtime.models {
		native, err := zcodeNativeModel(rawID, m)
		if err != nil {
			return err
		}
		models[rawID] = native
	}
	const emptyCatalog = "herdr-models.json"
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), emptyCatalog), []byte("{}\n"), 0o600); err != nil {
		return err
	}
	layout.ExtraEnv = append(layout.ExtraEnv,
		"OPENCODE_MODELS_PATH="+filepath.Join(configDir, emptyCatalog),
		"OPENCODE_DISABLE_MODELS_FETCH=1",
	)
	delete(cfg, "provider")
	delete(cfg, "enabled_providers")
	delete(cfg, "disabled_providers")
	delete(cfg, "small_model")
	cfg["providers"] = map[string]any{zcodeOpencodeProvider: map[string]any{
		"name": zcodeOpencodeLabel, "package": "@opencode/ai/providers/anthropic-compatible",
		"settings": map[string]string{"baseURL": runtime.baseURL, "apiKey": "{env:" + zcodeTokenEnv + "}"},
		"models":   models,
	}}
	policies, _ := cfg["policies"].([]any)
	cfg["policies"] = append(policies,
		map[string]string{"action": "provider.use", "resource": "*", "effect": "deny"},
		map[string]string{"action": "provider.use", "resource": zcodeOpencodeProvider, "effect": "allow"},
	)
	return writeJSONMapFileAtomic(path, cfg, 0o600)
}

func zcodeEditProfileModels(account string, snap AccountQuotaSnap, policy ResolvedSpacePolicy) map[string]ModelInfoSnap {
	editPolicy := policy
	if !slices.Contains(editPolicy.AllowedAccounts, account) {
		editPolicy.AllowedAccounts = append(append([]string(nil), editPolicy.AllowedAccounts...), account)
	}
	if snap.Status != "ok" || len(snap.Models) == 0 {
		bundled := zcodecatalog.CodingPlanModels()
		models := make([]ModelInfoSnap, 0, len(bundled))
		for _, id := range bundled {
			models = append(models, ModelInfoSnap{ID: id, Name: id})
		}
		snap = AccountQuotaSnap{
			AccountID: account,
			Harness:   "zcode",
			Provider:  "zai-glm",
			Status:    "ok",
			Limits: AccountQuotaLimitsSnap{
				Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 100}},
			},
			Models: models,
		}
	}
	return zcodeModels(account, snap, editPolicy, false)
}

func selectZcodeEditProfileModel(models map[string]ModelInfoSnap, requestedModel, requestedEffort string) (string, ModelInfoSnap, string, bool) {
	if len(models) == 0 {
		return "", ModelInfoSnap{}, "", false
	}
	pickEffort := func(m ModelInfoSnap, req string) string {
		norm := zcodecatalog.NormalizeEffort(req)
		if norm != "" && slices.Contains(m.ReasoningLevels, norm) {
			return norm
		}
		if def := zcodecatalog.NormalizeEffort(m.ReasoningDefault); def != "" && slices.Contains(m.ReasoningLevels, def) {
			return def
		}
		if len(m.ReasoningLevels) > 0 {
			return m.ReasoningLevels[0]
		}
		return ""
	}
	if raw := stripZcodeProviderPrefix(requestedModel); raw != "" {
		for k, m := range models {
			if strings.EqualFold(k, raw) || strings.EqualFold(m.ID, requestedModel) {
				return m.ID, m, pickEffort(m, requestedEffort), true
			}
		}
	}
	for _, preferred := range zcodecatalog.CodingPlanModels() {
		if m, ok := models[preferred]; ok {
			return m.ID, m, pickEffort(m, requestedEffort), true
		}
	}
	keys := make([]string, 0, len(models))
	for k := range models {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	m := models[keys[0]]
	return m.ID, m, pickEffort(m, requestedEffort), true
}

// stripEphemeralZcodeOpencodeConfig strips the launch-only ZCode gateway
// provider and provider.use policies before syncing an --edit-profile
// opencode.json back to the persistent profile.
func stripEphemeralZcodeOpencodeConfig(origProfRaw []byte) func([]byte) ([]byte, error) {
	var orig map[string]any
	_ = json.Unmarshal(origProfRaw, &orig)
	return func(raw []byte) ([]byte, error) {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			return raw, err
		}
		if providers, ok := obj["providers"].(map[string]any); ok {
			delete(providers, zcodeOpencodeProvider)
			if len(providers) == 0 {
				delete(obj, "providers")
			}
		}
		if orig != nil {
			for _, key := range []string{"provider", "providers", "enabled_providers", "disabled_providers", "small_model"} {
				if val, exists := orig[key]; exists {
					if _, present := obj[key]; !present {
						obj[key] = val
					}
				}
			}
		}
		if policies, ok := obj["policies"].([]any); ok {
			filtered := make([]any, 0, len(policies))
			for _, item := range policies {
				m, _ := item.(map[string]any)
				if m != nil && m["action"] == "provider.use" &&
					((m["resource"] == "*" && m["effect"] == "deny") ||
						(m["resource"] == zcodeOpencodeProvider && m["effect"] == "allow")) {
					continue
				}
				filtered = append(filtered, item)
			}
			if len(filtered) == 0 {
				delete(obj, "policies")
			} else {
				obj["policies"] = filtered
			}
		}
		// Never persist a launch-only zcode/* model selection into a shared
		// OpenCode profile unless the profile originally pointed to zcode/*.
		isZcodeModel := func(v any) bool {
			switch mv := v.(type) {
			case string:
				return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mv)), zcodeOpencodeProvider+"/")
			case map[string]any:
				p, _ := mv["providerID"].(string)
				return strings.EqualFold(strings.TrimSpace(p), zcodeOpencodeProvider)
			}
			return false
		}
		if isZcodeModel(obj["model"]) && (orig == nil || !isZcodeModel(orig["model"])) {
			if orig != nil {
				if prev, ok := orig["model"]; ok {
					obj["model"] = prev
				} else {
					delete(obj, "model")
				}
			} else {
				delete(obj, "model")
			}
		}
		out, err := json.MarshalIndent(obj, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(out, '\n'), nil
	}
}
