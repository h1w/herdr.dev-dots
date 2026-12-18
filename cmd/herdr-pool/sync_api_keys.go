package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"herdr-pool/internal/hindroute"
)

const jevOpencodeKeySyncID = "jev-opencode-key"

type syncAPIKeyItem struct {
	Kind            string `json:"kind"`
	Provider        string `json:"provider,omitempty"`
	ProviderLabel   string `json:"provider_label,omitempty"`
	Harness         string `json:"harness,omitempty"`
	AuthProvider    string `json:"auth_provider,omitempty"`
	ID              string `json:"id"`
	Label           string `json:"label"`
	Override        bool   `json:"override,omitempty"`
	HasKey          bool   `json:"has_key"`
	Pending         bool   `json:"pending"`
	IsOAuth         bool   `json:"is_oauth,omitempty"`
	NeedsContainers bool   `json:"needs_containers,omitempty"`
	AllowHerdr      bool   `json:"allow_herdr,omitempty"`
	HerdrPaused     bool   `json:"herdr_paused,omitempty"`
}

type syncAPIKeyPayload struct {
	Kind         string `json:"kind"`
	Provider     string `json:"provider,omitempty"`
	Harness      string `json:"harness,omitempty"`
	AuthProvider string `json:"auth_provider,omitempty"`
	ID           string `json:"id"`
	Override     bool   `json:"override,omitempty"`
	APIKey       string `json:"api_key"`
	BaseURL      string `json:"base_url,omitempty"`
	HerdrPaused  *bool  `json:"herdr_paused,omitempty"`
}

func isAPIKeySyncHarness(harness string) bool {
	switch harness {
	case "zcode", "opencode", "kimi":
		return true
	default:
		return false
	}
}

func providerAllowsOverride(providerID string) bool {
	return providerID == openRouterKeys.ID || providerID == typesafeKeys.ID
}

func validSyncBaseURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil
}

func effectiveZcodeBaseURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultZcodeAnthropicURL
	}
	return s
}

func syncAllAPIKeyProviders(configDir string) ([]apiKeyProvider, error) {
	providers := []apiKeyProvider{openRouterKeys, googleStudioKeys, typesafeKeys}
	seen := map[string]bool{
		openRouterKeys.ID:   true,
		googleStudioKeys.ID: true,
		typesafeKeys.ID:     true,
	}
	registered, err := hindroute.Providers(configDir)
	if err != nil {
		return nil, err
	}
	for _, pr := range registered {
		if seen[pr.ID] {
			continue
		}
		seen[pr.ID] = true
		providers = append(providers, registeredAPIKeyProviderFrom(pr))
	}
	return providers, nil
}

// inspectAccountAPIKey strictly classifies a harness vault as either a pure API key,
// an empty/pending slot, or OAuth/non-API-key credentials. OAuth accounts (agy, codex)
// and vaults containing OAuth or multi-provider credentials are never classified as API keys.
func inspectAccountAPIKey(vaultPath, harness string) (apiKey string, baseURL string, isOAuth bool, pending bool) {
	return inspectAccountAPIKeyWithProvider(vaultPath, harness, "")
}

// inspectAccountAPIKeyWithProvider routes vault inspection by auth provider.
// A Command Code account only ever reads .commandcode/auth.json, so it can
// never be selected as a source for OpenCode Go/Zen credentials.
func inspectAccountAPIKeyWithProvider(vaultPath, harness, authProvider string) (apiKey string, baseURL string, isOAuth bool, pending bool) {
	if isCommandCodeAuthProvider(authProvider) {
		return inspectCommandCodeAPIKey(vaultPath)
	}
	switch harness {
	case "zcode":
		return inspectZcodeAPIKey(vaultPath)
	case "opencode":
		return inspectOpencodeAPIKey(vaultPath)
	case "kimi":
		return inspectKimiAPIKey(vaultPath)
	default:
		return "", "", true, false
	}
}

func inspectZcodeAPIKey(vaultPath string) (string, string, bool, bool) {
	v2Path := filepath.Join(vaultPath, ".zcode", "v2", "credentials.json")
	if rawV2, err := os.ReadFile(v2Path); err == nil && len(bytes.TrimSpace(rawV2)) > 0 {
		var v2 map[string]any
		if json.Unmarshal(bytes.TrimSpace(rawV2), &v2) != nil || v2 == nil {
			return "", "", true, false
		}
		if len(v2) > 0 {
			// Any populated v2/credentials.json (OAuth sessions or v2 credential store)
			// is treated as non-API-key so OAuth is never exported and never overwritten.
			return "", "", true, false
		}
	}

	cfgPath := filepath.Join(vaultPath, ".zcode", "cli", "config.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", false, true
		}
		return "", "", true, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", "", false, true
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return "", "", true, false
	}
	if len(obj) == 0 {
		return "", "", false, true
	}
	if isZcodeV2CredentialsMap(obj) {
		return "", "", true, false
	}
	for _, oauthField := range []string{"zcodejwttoken", "access_token", "refresh_token", "id_token", "token"} {
		if v, ok := obj[oauthField].(string); ok && strings.TrimSpace(v) != "" {
			return "", "", true, false
		}
	}

	var key, baseURL string
	if provs, ok := obj["provider"].(map[string]any); ok {
		for _, pref := range []string{"zai", "glm", "bigmodel"} {
			if pm, ok := provs[pref].(map[string]any); ok {
				if opts, ok := pm["options"].(map[string]any); ok {
					if k, ok := opts["apiKey"].(string); ok && strings.TrimSpace(k) != "" {
						key = strings.TrimSpace(k)
						if u, ok := opts["baseURL"].(string); ok && strings.TrimSpace(u) != "" {
							baseURL = strings.TrimSpace(u)
						}
						break
					}
				}
			}
		}
		if key == "" {
			for _, pv := range provs {
				pm, ok := pv.(map[string]any)
				if !ok {
					continue
				}
				if opts, ok := pm["options"].(map[string]any); ok {
					if k, ok := opts["apiKey"].(string); ok && strings.TrimSpace(k) != "" {
						key = strings.TrimSpace(k)
						if u, ok := opts["baseURL"].(string); ok && strings.TrimSpace(u) != "" {
							baseURL = strings.TrimSpace(u)
						}
						break
					}
				}
			}
		}
	}
	if key == "" {
		for _, k := range []string{"api_key", "apiKey", "ZAI_API_KEY", "GLM_API_KEY"} {
			if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
				key = strings.TrimSpace(v)
				break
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
	if key == "" {
		return "", "", true, false
	}
	if !validAPIKey(key) || !validSyncBaseURL(baseURL) {
		return "", "", true, false
	}
	return key, baseURL, false, false
}

func inspectOpencodeAPIKey(vaultPath string) (string, string, bool, bool) {
	if commandCodeVaultHasAuth(vaultPath) {
		// Never treat a Command Code credential as an OpenCode Go/Zen key.
		return "", "", true, false
	}
	authPath := filepath.Join(vaultPath, ".local", "share", "opencode", "auth.json")
	raw, err := os.ReadFile(authPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", false, true
		}
		return "", "", true, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", "", false, true
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return "", "", true, false
	}
	if len(obj) == 0 {
		return "", "", false, true
	}
	// Accept shorthand {"api_key": "..."} (optionally with "email") only when no other fields exist.
	if k, ok := obj["api_key"].(string); ok {
		onlyShorthand := true
		for field := range obj {
			if field != "api_key" && field != "email" {
				onlyShorthand = false
				break
			}
		}
		k = strings.TrimSpace(k)
		if onlyShorthand && validAPIKey(k) {
			return k, "", false, false
		}
		return "", "", true, false
	}

	var matchedKey string
	for providerName, val := range obj {
		if providerName != "opencode" && providerName != "opencode-go" {
			return "", "", true, false
		}
		entry, ok := val.(map[string]any)
		if !ok {
			return "", "", true, false
		}
		for field := range entry {
			if field != "type" && field != "key" {
				return "", "", true, false
			}
		}
		typ, _ := entry["type"].(string)
		k, _ := entry["key"].(string)
		k = strings.TrimSpace(k)
		if typ != "api" || !validAPIKey(k) {
			return "", "", true, false
		}
		if matchedKey == "" {
			matchedKey = k
		} else if matchedKey != k {
			return "", "", true, false
		}
	}
	if matchedKey == "" {
		return "", "", true, false
	}
	return matchedKey, "", false, false
}

func inspectKimiAPIKey(vaultPath string) (string, string, bool, bool) {
	credsPath := filepath.Join(vaultPath, ".kimi-code", "credentials", "kimi-code.json")
	raw, err := os.ReadFile(credsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", false, true
		}
		return "", "", true, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", "", false, true
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return "", "", true, false
	}
	if len(obj) == 0 {
		return "", "", false, true
	}
	for _, oauthField := range []string{"access_token", "refresh_token", "id_token", "token"} {
		if s, ok := obj[oauthField].(string); ok && strings.TrimSpace(s) != "" {
			return "", "", true, false
		}
	}
	for _, field := range []string{"api_key", "apiKey"} {
		if s, ok := obj[field].(string); ok && strings.TrimSpace(s) != "" {
			key := strings.TrimSpace(s)
			if !validAPIKey(key) {
				return "", "", true, false
			}
			return key, "", false, false
		}
	}
	return "", "", true, false
}

func listSyncAPIKeys(p Paths) ([]syncAPIKeyItem, error) {
	reg, err := loadRegistry(p)
	if err != nil {
		return nil, err
	}
	providers, err := syncAllAPIKeyProviders(p.ConfigDir)
	if err != nil {
		return nil, err
	}
	items := make([]syncAPIKeyItem, 0)
	for _, provider := range providers {
		// Pass empty legacy string so comparison never migrates or writes legacy TypeSafe storage.
		cfg, err := loadAPIKeyConfig(p, provider, "")
		if err != nil {
			return nil, err
		}
		appendKeys := func(keys []APIKeyEntry, override bool) {
			for _, k := range keys {
				label := strings.TrimSpace(k.Label)
				if label == "" {
					label = strings.ToUpper(k.ID)
				}
				hasKey := strings.TrimSpace(k.APIKey) != ""
				item := syncAPIKeyItem{
					Kind:          "provider",
					Provider:      provider.ID,
					ProviderLabel: provider.Label,
					ID:            k.ID,
					Label:         label,
					Override:      override,
					HasKey:        hasKey,
					Pending:       !hasKey,
				}
				if provider.OpenCode && !override {
					item.AllowHerdr = k.AllowHerdr
					item.HerdrPaused = k.herdrPaused()
				}
				items = append(items, item)
			}
		}
		appendKeys(cfg.Keys, false)
		appendKeys(cfg.OverrideKeys, true)
	}

	for _, acc := range reg.Accounts {
		if !isAPIKeySyncHarness(acc.Harness) {
			continue
		}
		key, _, isOAuth, pending := inspectAccountAPIKeyWithProvider(p.VaultPath(acc.ID), acc.Harness, acc.AuthProvider)
		hasKey := !isOAuth && key != ""
		if !hasKey && !isOAuth {
			pending = true
		}
		label := strings.TrimSpace(acc.Label)
		if label == "" {
			label = acc.ID
		}
		items = append(items, syncAPIKeyItem{
			Kind:            "account",
			Harness:         acc.Harness,
			AuthProvider:    acc.AuthProvider,
			ID:              acc.ID,
			Label:           label,
			HasKey:          hasKey,
			Pending:         pending,
			IsOAuth:         isOAuth,
			NeedsContainers: acc.ShowUsage || acc.AllowHerdr,
		})
	}

	hasJevOpencode := strings.TrimSpace(reg.Defaults.JevConfig.OpencodeKey) != ""
	items = append(items, syncAPIKeyItem{
		Kind:    "jev_opencode",
		ID:      jevOpencodeKeySyncID,
		Label:   "JEV OpenCode API key",
		HasKey:  hasJevOpencode,
		Pending: !hasJevOpencode,
	})
	return items, nil
}

func exportSyncAPIKey(p Paths, kind, providerID, id string, override bool) (syncAPIKeyPayload, error) {
	reg, err := loadRegistry(p)
	if err != nil {
		return syncAPIKeyPayload{}, err
	}
	switch kind {
	case "provider":
		if strings.TrimSpace(providerID) == "" || !syncAccountID.MatchString(id) {
			return syncAPIKeyPayload{}, errors.New("provider and valid id are required")
		}
		if override && !providerAllowsOverride(providerID) {
			return syncAPIKeyPayload{}, fmt.Errorf("provider %q does not support override keys", providerID)
		}
		provider, err := syncAPIKeyProvider(p.ConfigDir, providerID)
		if err != nil {
			return syncAPIKeyPayload{}, err
		}
		cfg, err := loadAPIKeyConfig(p, provider, "")
		if err != nil {
			return syncAPIKeyPayload{}, err
		}
		keys := cfg.Keys
		if override {
			keys = cfg.OverrideKeys
		}
		for _, k := range keys {
			if k.ID != id {
				continue
			}
			raw := strings.TrimSpace(k.APIKey)
			if raw == "" {
				return syncAPIKeyPayload{}, fmt.Errorf("%s API key %q is empty", provider.Label, id)
			}
			if !validAPIKey(raw) {
				return syncAPIKeyPayload{}, fmt.Errorf("%s API key %q is invalid", provider.Label, id)
			}
			payload := syncAPIKeyPayload{
				Kind:     "provider",
				Provider: provider.ID,
				ID:       id,
				Override: override,
				APIKey:   raw,
			}
			if !override && provider.OpenCode && k.herdrPaused() {
				payload.HerdrPaused = boolPtr(true)
			}
			return payload, nil
		}
		return syncAPIKeyPayload{}, fmt.Errorf("%s API key %q not found", provider.Label, id)

	case "account":
		if !syncAccountID.MatchString(id) {
			return syncAPIKeyPayload{}, errors.New("valid account id is required")
		}
		var found *Account
		for i := range reg.Accounts {
			if reg.Accounts[i].ID == id {
				found = &reg.Accounts[i]
				break
			}
		}
		if found == nil {
			return syncAPIKeyPayload{}, fmt.Errorf("account %q not found", id)
		}
		if !isAPIKeySyncHarness(found.Harness) {
			return syncAPIKeyPayload{}, fmt.Errorf("OAuth account %q (%s) cannot be exported as an API key", found.ID, found.Harness)
		}
		key, baseURL, isOAuth, pending := inspectAccountAPIKeyWithProvider(p.VaultPath(found.ID), found.Harness, found.AuthProvider)
		if isOAuth {
			return syncAPIKeyPayload{}, fmt.Errorf("account %q uses OAuth or non-API-key credentials and cannot be exported", found.ID)
		}
		if pending || key == "" {
			return syncAPIKeyPayload{}, fmt.Errorf("account %q has no API key configured", found.ID)
		}
		out := syncAPIKeyPayload{
			Kind:         "account",
			Harness:      found.Harness,
			AuthProvider: found.AuthProvider,
			ID:           found.ID,
			APIKey:       key,
		}
		if found.Harness == "zcode" && baseURL != "" {
			out.BaseURL = baseURL
		}
		return out, nil

	case "jev_opencode":
		if id != "" && id != jevOpencodeKeySyncID {
			return syncAPIKeyPayload{}, fmt.Errorf("invalid jev_opencode id %q", id)
		}
		raw := strings.TrimSpace(reg.Defaults.JevConfig.OpencodeKey)
		if raw == "" {
			return syncAPIKeyPayload{}, errors.New("JEV OpenCode API key is not configured")
		}
		if !validAPIKey(raw) {
			return syncAPIKeyPayload{}, errors.New("JEV OpenCode API key is invalid")
		}
		return syncAPIKeyPayload{
			Kind:   "jev_opencode",
			ID:     jevOpencodeKeySyncID,
			APIKey: raw,
		}, nil

	default:
		return syncAPIKeyPayload{}, fmt.Errorf("unsupported sync-api-keys kind %q", kind)
	}
}

func decodeSyncAPIKeyPayload(configDir string, raw []byte) (syncAPIKeyPayload, error) {
	var payload syncAPIKeyPayload
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&payload); err != nil {
		return payload, errors.New("invalid sync-api-keys payload JSON")
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return payload, errors.New("sync-api-keys payload must contain exactly one JSON object")
	}
	payload.APIKey = strings.TrimSpace(payload.APIKey)
	payload.BaseURL = strings.TrimSpace(payload.BaseURL)
	if !validAPIKey(payload.APIKey) {
		return payload, errors.New("payload requires a valid non-empty api_key")
	}
	authProvider, err := normalizeAuthProvider(payload.AuthProvider)
	if err != nil {
		return payload, err
	}
	payload.AuthProvider = authProvider
	switch payload.Kind {
	case "provider":
		if strings.TrimSpace(payload.Provider) == "" || !syncAccountID.MatchString(payload.ID) {
			return payload, errors.New("provider payload requires provider and valid id")
		}
		if payload.Harness != "" || payload.AuthProvider != "" || payload.BaseURL != "" {
			return payload, errors.New("provider payload cannot set harness, auth_provider or base_url")
		}
		if payload.Override && !providerAllowsOverride(payload.Provider) {
			return payload, fmt.Errorf("provider %q does not support override keys", payload.Provider)
		}
		if payload.HerdrPaused != nil {
			provider, err := syncAPIKeyProvider(configDir, payload.Provider)
			if err != nil {
				return payload, err
			}
			if !provider.OpenCode || payload.Override {
				return payload, errors.New("herdr_paused requires a shared OpenCode provider key")
			}
		}
	case "account":
		if payload.HerdrPaused != nil {
			return payload, errors.New("herdr_paused is only valid for shared OpenCode provider keys")
		}
		if !isAPIKeySyncHarness(payload.Harness) {
			return payload, fmt.Errorf("OAuth or unsupported harness %q cannot be imported as an API key", payload.Harness)
		}
		if !syncAccountID.MatchString(payload.ID) {
			return payload, errors.New("account payload requires valid id")
		}
		if payload.Provider != "" || payload.Override {
			return payload, errors.New("account payload cannot set provider or override")
		}
		if payload.AuthProvider != "" {
			if payload.Harness != "opencode" {
				return payload, errors.New("auth_provider requires harness opencode")
			}
			if !strings.HasPrefix(payload.ID, payload.AuthProvider+"-") {
				return payload, errors.New("account id must match auth_provider")
			}
			if payload.BaseURL != "" {
				return payload, errors.New("auth_provider account payload cannot set base_url")
			}
		} else if payload.BaseURL != "" && (payload.Harness != "zcode" || !validSyncBaseURL(payload.BaseURL)) {
			return payload, errors.New("invalid base_url for account payload")
		}
	case "jev_opencode":
		if payload.AuthProvider != "" {
			return payload, errors.New("jev_opencode payload cannot set auth_provider")
		}
		if payload.HerdrPaused != nil {
			return payload, errors.New("herdr_paused is only valid for shared OpenCode provider keys")
		}
		if payload.ID == "" {
			payload.ID = jevOpencodeKeySyncID
		}
		if payload.ID != jevOpencodeKeySyncID || payload.Provider != "" || payload.Harness != "" || payload.Override || payload.BaseURL != "" {
			return payload, errors.New("invalid jev_opencode payload fields")
		}
	default:
		return payload, fmt.Errorf("unsupported sync-api-keys kind %q", payload.Kind)
	}
	return payload, nil
}

func importSyncAPIKey(p Paths, payload syncAPIKeyPayload) (map[string]any, error) {
	var result map[string]any
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		switch payload.Kind {
		case "provider":
			provider, err := syncAPIKeyProvider(p.ConfigDir, payload.Provider)
			if err != nil {
				return err
			}
			cfg, err := loadAPIKeyConfig(p, provider, "")
			if err != nil {
				return err
			}
			keys := &cfg.Keys
			if payload.Override {
				keys = &cfg.OverrideKeys
			}
			idx := slices.IndexFunc(*keys, func(k APIKeyEntry) bool { return k.ID == payload.ID })
			if idx < 0 {
				return fmt.Errorf("%s pending API key slot %q not found", provider.Label, payload.ID)
			}
			existing := strings.TrimSpace((*keys)[idx].APIKey)
			if existing != "" {
				if existing == payload.APIKey {
					result = map[string]any{"id": payload.ID, "updated": false, "already_set": true}
					return nil
				}
				return fmt.Errorf("API key slot %q already has a key on destination; refusing to overwrite", payload.ID)
			}
			if payload.HerdrPaused != nil && *payload.HerdrPaused && provider.OpenCode && !payload.Override && (*keys)[idx].AllowHerdr {
				return fmt.Errorf("API key slot %q allows Herdr on this destination; pause the destination slot first, then retry the import", payload.ID)
			}
			for _, other := range *keys {
				if other.ID != payload.ID && strings.TrimSpace(other.APIKey) == payload.APIKey {
					return fmt.Errorf("this %s API key already exists in slot %q", provider.Label, other.ID)
				}
			}
			(*keys)[idx].APIKey = payload.APIKey
			if err := saveAPIKeyConfig(p, provider, cfg); err != nil {
				return err
			}
			result = map[string]any{"id": payload.ID, "updated": true}
			return nil

		case "account":
			idx := slices.IndexFunc(reg.Accounts, func(a Account) bool {
				return a.ID == payload.ID && a.Harness == payload.Harness
			})
			if idx < 0 {
				return fmt.Errorf("account %q (%s) not found on destination", payload.ID, payload.Harness)
			}
			if reg.Accounts[idx].AuthProvider != payload.AuthProvider {
				return fmt.Errorf("account %q auth provider does not match payload", payload.ID)
			}
			vault := p.VaultPath(payload.ID)
			existingKey, existingBaseURL, isOAuth, pending := inspectAccountAPIKeyWithProvider(vault, payload.Harness, payload.AuthProvider)
			if isOAuth {
				return fmt.Errorf("account %q already has local OAuth or custom credentials; refusing to overwrite", payload.ID)
			}
			if !pending && existingKey != "" {
				sameBaseURL := payload.Harness != "zcode" ||
					effectiveZcodeBaseURL(existingBaseURL) == effectiveZcodeBaseURL(payload.BaseURL)
				if existingKey == payload.APIKey && sameBaseURL {
					if reg.Accounts[idx].Pending {
						reg.Accounts[idx].Pending = false
						if err := saveRegistry(p, reg); err != nil {
							return err
						}
					}
					result = map[string]any{"id": payload.ID, "updated": false, "already_set": true}
					return nil
				}
				return fmt.Errorf("account %q already has a local API key; refusing to overwrite", payload.ID)
			}

			var rawInput []byte
			switch payload.Harness {
			case "zcode":
				if payload.BaseURL != "" {
					b, err := json.Marshal(map[string]any{"api_key": payload.APIKey, "base_url": payload.BaseURL})
					if err != nil {
						return err
					}
					rawInput = b
				} else {
					rawInput = []byte(payload.APIKey)
				}
			case "opencode", "kimi":
				rawInput = []byte(payload.APIKey)
			default:
				return fmt.Errorf("unsupported harness %q", payload.Harness)
			}
			normalized, _, err := normalizeAccountAuth(payload.Harness, payload.AuthProvider, rawInput)
			if err != nil {
				return fmt.Errorf("normalize %s API key: %v", payload.Harness, err)
			}
			if err := os.MkdirAll(vault, 0o700); err != nil {
				return err
			}
			if err := writeAccountVaultAuth(vault, payload.Harness, payload.AuthProvider, normalized); err != nil {
				return err
			}
			if reg.Accounts[idx].Pending {
				reg.Accounts[idx].Pending = false
				if err := saveRegistry(p, reg); err != nil {
					return err
				}
			}
			result = map[string]any{"id": payload.ID, "updated": true}
			return nil

		case "jev_opencode":
			existing := strings.TrimSpace(reg.Defaults.JevConfig.OpencodeKey)
			if existing != "" {
				if existing == payload.APIKey {
					result = map[string]any{"id": jevOpencodeKeySyncID, "updated": false, "already_set": true}
					return nil
				}
				return errors.New("JEV OpenCode API key is already configured on destination; refusing to overwrite")
			}
			reg.Defaults.JevConfig.OpencodeKey = payload.APIKey
			if err := saveRegistry(p, reg); err != nil {
				return err
			}
			result = map[string]any{"id": jevOpencodeKeySyncID, "updated": true}
			return nil
		default:
			return fmt.Errorf("unsupported sync-api-keys kind %q", payload.Kind)
		}
	})
	return result, err
}

func cmdSyncAPIKeys(p Paths, args []string) {
	if len(args) == 0 {
		fatal("usage: herdr-pool sync-api-keys <list|export|import> ...")
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("sync-api-keys list", flag.ExitOnError)
		_ = fs.Parse(args[1:])
		if fs.NArg() != 0 {
			fatal("usage: herdr-pool sync-api-keys list")
		}
		items, err := listSyncAPIKeys(p)
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{"items": items, "supports_herdr_switches": true})

	case "export":
		fs := flag.NewFlagSet("sync-api-keys export", flag.ExitOnError)
		kind := fs.String("kind", "", "provider | account | jev_opencode")
		provider := fs.String("provider", "", "API key provider ID")
		id := fs.String("id", "", "slot or account ID")
		override := fs.Bool("override", false, "export from override_keys")
		_ = fs.Parse(args[1:])
		if fs.NArg() != 0 || strings.TrimSpace(*kind) == "" {
			fatal("usage: herdr-pool sync-api-keys export --kind=<provider|account|jev_opencode> [--provider=<id>] [--id=<id>] [--override]")
		}
		payload, err := exportSyncAPIKey(p, strings.TrimSpace(*kind), strings.TrimSpace(*provider), strings.TrimSpace(*id), *override)
		if err != nil {
			fatal("%v", err)
		}
		b, err := json.Marshal(payload)
		if err != nil {
			fatal("%v", err)
		}
		fmt.Println(string(b))

	case "import":
		fs := flag.NewFlagSet("sync-api-keys import", flag.ExitOnError)
		stdin := fs.Bool("stdin", false, "read JSON payload from stdin")
		file := fs.String("file", "", "read JSON payload from file")
		_ = fs.Parse(args[1:])
		if fs.NArg() != 0 || (*stdin == (*file != "")) {
			fatal("usage: herdr-pool sync-api-keys import (--stdin | --file <path>)")
		}
		var raw []byte
		var err error
		if *stdin {
			raw, err = io.ReadAll(io.LimitReader(os.Stdin, 64*1024))
		} else {
			raw, err = os.ReadFile(*file)
		}
		if err != nil {
			fatal("read payload: %v", err)
		}
		payload, err := decodeSyncAPIKeyPayload(p.ConfigDir, raw)
		if err != nil {
			fatal("%v", err)
		}
		res, err := importSyncAPIKey(p, payload)
		if err != nil {
			fatal("%v", err)
		}
		printJSON(res)

	default:
		fatal("unknown sync-api-keys action %q", args[0])
	}
}
