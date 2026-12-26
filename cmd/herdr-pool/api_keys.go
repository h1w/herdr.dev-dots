package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
)

type apiKeyProvider struct {
	ID, Label, Prefix, Env string
	BaseURL                string
	ReasoningFormat        string
	Models                 []hindroute.Model
	OpenCode               bool
}

var (
	openRouterKeys   = apiKeyProvider{ID: "openrouter", Label: "OpenRouter", Prefix: "or", Env: "OPENROUTER_API_KEY", BaseURL: "https://openrouter.ai/api/v1", OpenCode: true}
	googleStudioKeys = apiKeyProvider{ID: hindroute.GoogleAIStudioID, Label: hindroute.GoogleAIStudioLabel, Prefix: "gai", Env: "GOOGLE_GENERATIVE_AI_API_KEY", BaseURL: hindroute.GoogleGeminiBaseURL, OpenCode: true}
	typesafeKeys     = apiKeyProvider{ID: "typesafe", Label: "TypeSafe", Prefix: "ts", Env: "TYPESAFE_API_KEY"}
)

type APIKeyEntry struct {
	ID                   string              `json:"id"`
	Label                string              `json:"label,omitempty"`
	Note                 string              `json:"note,omitempty"` // Accounts display only.
	QuotaProject         string              `json:"quota_project,omitempty"`
	APIKey               string              `json:"api_key"`
	ProxyID              string              `json:"proxy_id,omitempty"`
	Enabled              bool                `json:"enabled"`
	CreatedAt            string              `json:"created_at,omitempty"`
	AllowHerdr           bool                `json:"allow_herdr,omitempty"`
	ManualOnly           bool                `json:"manual_only,omitempty"` // Explicit Herdr account selection only.
	PoolMode             string              `json:"pool_mode,omitempty"`
	SeparateHerdrEnabled *bool               `json:"separate_herdr_enabled,omitempty"`
	EnabledModels        []string            `json:"enabled_models,omitempty"`
	DisabledEfforts      map[string][]string `json:"disabled_efforts,omitempty"`
}

type APIKeyConfig struct {
	Keys             []APIKeyEntry `json:"keys"`
	OverrideKeys     []APIKeyEntry `json:"override_keys,omitempty"`
	OverrideEnabled  bool          `json:"override_enabled,omitempty"`
	ShareModels      *bool         `json:"share_models,omitempty"`  // nil defaults to shared.
	SharedModels     *[]string     `json:"shared_models,omitempty"` // nil seeds from the existing key lists.
	NextID           int           `json:"next_id,omitempty"`
	LegacyImported   bool          `json:"legacy_imported,omitempty"`
	PoolHerdrEnabled *bool         `json:"pool_herdr_enabled,omitempty"`
}

type APIKeyView struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	KeyMasked  string `json:"key_masked"`
	ProxyID    string `json:"proxy_id,omitempty"`
	ProxyHost  string `json:"proxy_host,omitempty"`
	Enabled    bool   `json:"enabled"`
	CreatedAt  string `json:"created_at,omitempty"`
	AllowHerdr bool   `json:"allow_herdr,omitempty"`
	ManualOnly bool   `json:"manual_only,omitempty"`
	Pending    bool   `json:"pending,omitempty"`
}

type APIKeyConfigView struct {
	SupportsPoolModes     bool                 `json:"supports_pool_modes,omitempty"`
	SupportsBulkPoolModes bool                 `json:"supports_bulk_pool_modes,omitempty"`
	PoolHerdrEnabled      *bool                `json:"pool_herdr_enabled,omitempty"`
	Keys                  []APIKeyAccountsView `json:"keys"`
	OverrideKeys          []APIKeyAccountsView `json:"override_keys"`
	OverrideEnabled       bool                 `json:"override_enabled"`
	ShareModels           *bool                `json:"share_models,omitempty"`
	Added                 *APIKeyAccountsView  `json:"added,omitempty"`
	Path                  string               `json:"path,omitempty"`
}

// Keep personal notes out of the key views used by routing status and JEV.
type APIKeyAccountsView struct {
	APIKeyView
	Note                 string `json:"note,omitempty"`
	QuotaProject         string `json:"quota_project,omitempty"`
	PoolMode             string `json:"pool_mode,omitempty"`
	SeparateHerdrEnabled *bool  `json:"separate_herdr_enabled,omitempty"`
}

func maskSecretKey(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) <= 8 {
		if len(s) <= 2 {
			return "••••"
		}
		return s[:2] + "••••"
	}
	pref := s[:6]
	if strings.HasPrefix(s, "sk-or-v1-") && len(s) > 13 {
		pref = "sk-or-v1-"
	}
	return pref + "••••" + s[len(s)-4:]
}

func loadAPIKeyConfig(p Paths, provider apiKeyProvider, legacy string) (APIKeyConfig, error) {
	fileName := provider.ID + ".json"
	raw, err := os.ReadFile(filepath.Join(p.ConfigDir, fileName))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return APIKeyConfig{}, err
	}
	var cfg APIKeyConfig
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return APIKeyConfig{}, fmt.Errorf("parse %s: %w", fileName, err)
		}
	}
	// Keep routing without a write on reads. The first Accounts read/edit persists
	// this import under the registry lock and clears the old location.
	if legacy = strings.TrimSpace(legacy); provider.ID == typesafeKeys.ID && legacy != "" && !cfg.LegacyImported {
		if !slices.ContainsFunc(cfg.Keys, func(k APIKeyEntry) bool { return k.APIKey == legacy }) {
			newKey := cfg.add(provider, false, legacy, "", "")
			cfg.Keys = append([]APIKeyEntry{newKey}, cfg.Keys[:len(cfg.Keys)-1]...)
		}
		cfg.LegacyImported = true
	}
	return normalizeSharedAPIKeyConfig(provider, cfg), nil
}

func saveAPIKeyConfig(p Paths, provider apiKeyProvider, cfg APIKeyConfig) error {
	cfg = normalizeSharedAPIKeyConfig(provider, cfg)
	if cfg.Keys == nil {
		cfg.Keys = []APIKeyEntry{}
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	dst := filepath.Join(p.ConfigDir, provider.ID+".json")
	f, err := os.CreateTemp(p.ConfigDir, "."+provider.ID+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(append(b, '\n'))
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(f.Name(), dst)
}

func (cfg APIKeyConfig) effective(provider apiKeyProvider) ([]APIKeyEntry, string) {
	keys, source := cfg.Keys, "shared"
	if cfg.OverrideEnabled {
		keys, source = cfg.OverrideKeys, "override"
	}
	active := make([]APIKeyEntry, 0, len(keys))
	for _, k := range keys {
		if k.Enabled && strings.TrimSpace(k.APIKey) != "" {
			active = append(active, k)
		}
	}
	// An explicit JEV opt-out in Accounts also wins over a process
	// environment variable containing the same (or another) TypeSafe key.
	if len(active) == 0 && !cfg.OverrideEnabled && (provider.ID != typesafeKeys.ID || len(keys) == 0) {
		if key := strings.TrimSpace(os.Getenv(provider.Env)); key != "" {
			return []APIKeyEntry{{ID: provider.Prefix + "-env", Label: provider.Env, APIKey: key, Enabled: true}}, "env"
		}
	}
	return active, source
}

func apiKeyViews(keys []APIKeyEntry, proxies []ProxyEntry) []APIKeyView {
	out := make([]APIKeyView, 0, len(keys))
	for _, k := range keys {
		out = append(out, apiKeyView(k, proxies))
	}
	return out
}

func apiKeyView(k APIKeyEntry, proxies []ProxyEntry) APIKeyView {
	label := strings.TrimSpace(k.Label)
	if label == "" {
		label = strings.ToUpper(k.ID)
	}
	var host string
	if proxy, _, ok := findProxyByID(proxies, k.ProxyID); ok {
		host = fmt.Sprintf("%s:%d", proxy.Host, proxy.Port)
	}
	return APIKeyView{
		ID: k.ID, Label: label, KeyMasked: maskSecretKey(k.APIKey), ProxyID: k.ProxyID, ProxyHost: host,
		Enabled: k.Enabled, CreatedAt: k.CreatedAt, AllowHerdr: k.AllowHerdr, ManualOnly: k.ManualOnly,
		Pending: strings.TrimSpace(k.APIKey) == "",
	}
}

func apiKeyAccountViews(keys []APIKeyEntry, proxies []ProxyEntry) []APIKeyAccountsView {
	out := make([]APIKeyAccountsView, 0, len(keys))
	for _, k := range keys {
		out = append(out, APIKeyAccountsView{APIKeyView: apiKeyView(k, proxies), Note: k.Note, QuotaProject: k.QuotaProject})
	}
	return out
}

func sharedAPIKeyAccountView(k APIKeyEntry, proxies []ProxyEntry) APIKeyAccountsView {
	view := APIKeyAccountsView{APIKeyView: apiKeyView(k, proxies), Note: k.Note, QuotaProject: k.QuotaProject}
	view.PoolMode = k.configuredPoolMode()
	view.SeparateHerdrEnabled = cloneBool(k.SeparateHerdrEnabled)
	if view.PoolMode == "separate" && view.SeparateHerdrEnabled == nil && k.AllowHerdr {
		view.SeparateHerdrEnabled = boolPtr(true)
	}
	return view
}

func (cfg APIKeyConfig) effectiveSharedKey(key APIKeyEntry) APIKeyEntry {
	switch key.configuredPoolMode() {
	case "pool":
		key.AllowHerdr = cfg.poolHerdrEnabled()
		if key.AllowHerdr {
			key.PoolMode = ""
		} else {
			key.PoolMode = "pool"
		}
	case "separate":
		if key.SeparateHerdrEnabled != nil {
			key.AllowHerdr = *key.SeparateHerdrEnabled
		}
		key.ManualOnly = true
		if key.AllowHerdr {
			key.PoolMode = ""
		} else {
			key.PoolMode = "separate"
		}
	case "off":
		if key.PoolMode == "off" {
			key.AllowHerdr, key.ManualOnly = false, false
		}
	}
	return key
}

func normalizeSharedAPIKeyConfig(provider apiKeyProvider, cfg APIKeyConfig) APIKeyConfig {
	if !provider.OpenCode {
		return cfg
	}
	cfg.Keys = slices.Clone(cfg.Keys)
	for i := range cfg.Keys {
		cfg.Keys[i] = cfg.effectiveSharedKey(cfg.Keys[i])
	}
	return cfg
}

func sharedAPIKeyAccountViews(keys []APIKeyEntry, proxies []ProxyEntry) []APIKeyAccountsView {
	out := make([]APIKeyAccountsView, 0, len(keys))
	for _, key := range keys {
		out = append(out, sharedAPIKeyAccountView(key, proxies))
	}
	return out
}

func cloneBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func (k APIKeyEntry) configuredPoolMode() string {
	switch k.PoolMode {
	case "pool", "separate", "off":
		return k.PoolMode
	}
	if k.AllowHerdr {
		if k.ManualOnly {
			return "separate"
		}
		return "pool"
	}
	return "off"
}

func (cfg APIKeyConfig) poolHerdrEnabled() bool { return boolDefaultTrue(cfg.PoolHerdrEnabled) }

func (k APIKeyEntry) herdrPaused() bool {
	return !k.AllowHerdr && k.configuredPoolMode() != "off"
}

func transitionAPIKeyMode(k *APIKeyEntry, mode string, poolEnabled bool, separateEnabled *bool) {
	mode = strings.TrimSpace(mode)
	previousMode, previousAccess := k.configuredPoolMode(), k.AllowHerdr
	if previousMode == "separate" && k.SeparateHerdrEnabled == nil {
		k.SeparateHerdrEnabled = boolPtr(previousAccess)
	}
	switch mode {
	case "pool":
		k.ManualOnly = false
		k.AllowHerdr = poolEnabled
		if poolEnabled {
			k.PoolMode = ""
		} else {
			k.PoolMode = "pool"
		}
	case "separate":
		k.ManualOnly = true
		if separateEnabled != nil {
			k.SeparateHerdrEnabled = cloneBool(separateEnabled)
		}
		if separateEnabled == nil && k.SeparateHerdrEnabled == nil {
			pref := !(previousMode == "pool" && !previousAccess)
			k.SeparateHerdrEnabled = boolPtr(pref)
		}
		enabled := k.SeparateHerdrEnabled == nil || *k.SeparateHerdrEnabled
		k.AllowHerdr = enabled
		if enabled {
			k.PoolMode = ""
		} else {
			k.PoolMode = "separate"
		}
	case "off":
		k.AllowHerdr, k.ManualOnly, k.PoolMode = false, false, ""
	}
}

func (cfg *APIKeyConfig) add(provider apiKeyProvider, override bool, raw, label, proxy string) APIKeyEntry {
	// Never recycle an account ID used by the router's cooldowns and statistics.
	id := max(cfg.NextID, 1)
	for _, keys := range [][]APIKeyEntry{cfg.Keys, cfg.OverrideKeys} {
		for _, k := range keys {
			n, matches := strings.CutPrefix(k.ID, provider.Prefix+"-")
			if num, err := strconv.Atoi(n); matches && err == nil {
				id = max(id, num+1)
			}
		}
	}
	cfg.NextID = id + 1
	if label == "" {
		label = fmt.Sprintf("%s %d", provider.Label, id)
	}
	key := APIKeyEntry{
		ID: fmt.Sprintf("%s-%d", provider.Prefix, id), Label: label, APIKey: raw,
		ProxyID: proxy, Enabled: true, CreatedAt: time.Now().UTC().Format(time.RFC3339),
		AllowHerdr: provider.OpenCode && !override,
	}
	if provider.OpenCode && !override {
		key.PoolMode = "pool"
	}
	if override {
		cfg.OverrideKeys = append(cfg.OverrideKeys, key)
	} else {
		cfg.Keys = append(cfg.Keys, key)
	}
	return key
}

func registerPoolMode(fs *flag.FlagSet, mode *string) {
	fs.Func("pool-mode", "Herdr access: pool, separate or off", func(value string) error {
		switch value {
		case "pool", "separate", "off":
			*mode = value
			return nil
		default:
			return errors.New("expected pool, separate or off")
		}
	})
}

func validAPIKey(raw string) bool {
	return raw != "" && !strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

func clearLegacyTypesafeKey(p Paths, reg *Registry, provider apiKeyProvider) error {
	if provider.ID != typesafeKeys.ID || reg.Defaults.JevConfig.TypesafeKey == "" {
		return nil
	}
	reg.Defaults.JevConfig.TypesafeKey = ""
	return saveRegistry(p, *reg)
}

func applyAPIKeyProxy(reg Registry, flagValue string) (string, error) {
	value := strings.TrimSpace(flagValue)
	switch value {
	case "", "none", "direct", "-":
		return "", nil
	}
	if _, _, ok := findProxyByID(reg.Proxies, value); !ok {
		return "", fmt.Errorf("proxy %q not found in pool", value)
	}
	return value, nil
}

func cmdAPIKeys(p Paths, args []string) {
	if len(args) > 0 && args[0] == "add-provider" && (len(args) == 1 || strings.HasPrefix(args[1], "-")) {
		cmdAddAPIProvider(p, args[1:])
		return
	}
	if len(args) > 0 && args[0] == "set-provider" {
		cmdSetAPIProvider(p, args[1:])
		return
	}
	if len(args) > 0 && (args[0] == "remove-provider" || args[0] == "rm-provider" || args[0] == "delete-provider") {
		cmdRemoveAPIProvider(p, args[1:])
		return
	}
	if len(args) > 1 && args[1] == "add-model" {
		fs := flag.NewFlagSet("api-keys "+args[0]+" add-model", flag.ExitOnError)
		modelID := fs.String("id", "", "raw provider model ID")
		_ = fs.Parse(args[2:])
		if fs.NArg() != 0 || !hindroute.ValidModelID(*modelID) {
			fatal("usage: herdr-pool api-keys <provider> add-model --id=<raw-model-id>")
		}
		if err := cmdAPIAddModel(p, args[0], *modelID); err != nil {
			fatal("add API model: %v", err)
		}
		printJSON(map[string]any{"provider": args[0], "model": hindroute.Model{ID: *modelID, Name: *modelID}})
		return
	}
	if len(args) == 1 && args[0] == "providers" {
		providers, err := hindroute.ChatAPIProviders(p.ConfigDir)
		views := make([]map[string]any, 0, len(providers))
		for _, pr := range providers {
			views = append(views, map[string]any{
				"id":       pr.ID,
				"label":    pr.Label,
				"base_url": pr.BaseURL,
				"editable": pr.ID != hindroute.GoogleAIStudioID,
			})
		}
		// Sync needs to know whether a new provider on this machine can
		// preserve Separate keys before its own key list exists.
		result := map[string]any{
			"providers":               views,
			"custom_model_discovery":  true,
			"supports_pool_modes":     true,
			"supports_herdr_switches": true,
			"supports_provider_edit":  true,
		}
		if err != nil {
			result["warning"] = fmt.Sprintf("Could not load custom API providers: %v", err)
		}
		printJSON(result)
		return
	}
	if len(args) < 2 {
		fatal("usage: herdr-pool api-keys providers | add-provider ... | set-provider ... | remove-provider <id> | <provider> <list|add|set|remove|override|reveal|share-models|add-model> ...")
	}
	provider := openRouterKeys
	sharedOnly := false
	switch args[0] {
	case "openrouter":
	case hindroute.GoogleAIStudioID:
		provider, sharedOnly = googleStudioKeys, true
	case "typesafe":
		provider = typesafeKeys
	default:
		var err error
		provider, err = registeredAPIKeyProvider(p, args[0])
		if err != nil {
			fatal("%v", err)
		}
		sharedOnly = true
	}
	action, rest := args[1], args[2:]
	if provider.ID == googleStudioKeys.ID && action == "quotas" {
		cmdGoogleQuotas(p, rest)
		return
	}
	if provider.ID == googleStudioKeys.ID && action == "models" {
		if len(rest) > 1 {
			fatal("usage: herdr-pool api-keys google-ai-studio models [key-id]")
		}
		cmdRefreshGoogleStudioCatalog(p, rest)
		return
	}
	if provider.ID == openRouterKeys.ID && action == "models" {
		if len(rest) != 0 {
			fatal("usage: herdr-pool api-keys openrouter models")
		}
		cmdRefreshOpenRouterCatalog(p)
		return
	}
	if provider.ID != openRouterKeys.ID && provider.ID != googleStudioKeys.ID && provider.ID != typesafeKeys.ID && action == "models" {
		cmdRefreshRegisteredProviderCatalog(p, provider, rest)
		return
	}
	bulkMode := action == "set-all"
	if bulkMode {
		if !provider.OpenCode {
			fatal("usage: herdr-pool api-keys <provider> set-all --pool-mode=pool|separate|off (OpenCode providers only)")
		}
		var err error
		rest, err = validateBulkPoolModeArgs(rest)
		if err != nil {
			fatal("usage: herdr-pool api-keys <provider> set-all --pool-mode=pool|separate|off")
		}
	}
	if action == "pool-herdr" && !provider.OpenCode {
		fatal("usage: herdr-pool api-keys <provider> pool-herdr --enabled=true|false (OpenCode providers only)")
	}
	switch action {
	case "ls":
		action = "list"
	case "rm", "delete":
		action = "remove"
	case "list", "add", "set", "set-all", "pool-herdr", "remove", "override", "reveal":
	case "share-models":
		if !provider.OpenCode {
			fatal("%s has no OpenCode model selection to share", provider.Label)
		}
	default:
		fatal("unknown API key action %q", action)
	}

	fs := flag.NewFlagSet("api-keys "+provider.ID+" "+action, flag.ExitOnError)
	var id, raw, label, proxy, enabled, filename, pendingID string
	var override, stdin bool
	var note, quotaProject *string
	var poolMode, separateHerdr, expectPoolMode string
	var separateHerdrSet bool
	var expectPoolModeSet bool
	var separateHerdrValue, poolHerdrValue *bool
	switch action {
	case "set", "remove", "reveal":
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			fatal("API key ID is required")
		}
		id, rest = rest[0], rest[1:]
		fs.BoolVar(&override, "override", false, "target the service override keys instead of Accounts keys")
	}
	switch action {
	case "add":
		// Preserve the original 'router openrouter add <key> [flags]' form.
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			raw, rest = rest[0], rest[1:]
		}
		fs.BoolVar(&override, "override", false, "add and enable a key in the service override")
		fs.BoolVar(&stdin, "stdin", false, "read the key from stdin")
		fs.StringVar(&filename, "file", "", "read the key from a file")
		fs.StringVar(&pendingID, "pending-id", "", "fill an existing pending account")
	case "set", "override", "share-models", "pool-herdr":
		fs.StringVar(&enabled, "enabled", "", "true or false")
	}
	if action == "add" || action == "set" {
		fs.StringVar(&label, "label", "", "display label")
		fs.StringVar(&proxy, "proxy", "", "proxy ID or 'none'")
	}
	if (action == "add" || action == "set" || action == "set-all") && provider.OpenCode {
		registerPoolMode(fs, &poolMode)
	}
	if action == "set" && provider.OpenCode {
		fs.Func("separate-herdr", "enable Herdr access while in Separate mode", func(value string) error {
			separateHerdr, separateHerdrSet = value, true
			return nil
		})
		fs.Func("expect-pool-mode", "require the key to still have this Herdr mode", func(value string) error {
			expectPoolMode, expectPoolModeSet = value, true
			return nil
		})
	}
	if action == "set" && (provider.OpenCode || provider.ID == typesafeKeys.ID) {
		fs.Func("note", "personal Accounts note (empty to clear)", func(value string) error {
			trimmed := strings.TrimSpace(value)
			note = &trimmed
			return nil
		})
	}
	quotaProjectValue := ""
	quotaProjectSet := false
	if action == "set" || action == "add" {
		fs.Func("quota-project", "Google AI Studio project alias (empty to clear)", func(value string) error {
			quotaProjectValue, quotaProjectSet = value, true
			return nil
		})
	}
	_ = fs.Parse(rest)
	if action == "pool-herdr" && enabled != "" {
		v, err := strconv.ParseBool(enabled)
		if err != nil {
			fatal("pool-herdr requires --enabled=true or --enabled=false")
		}
		poolHerdrValue = boolPtr(v)
	}
	if separateHerdrSet {
		v, err := strconv.ParseBool(separateHerdr)
		if err != nil {
			fatal("--separate-herdr requires true or false")
		}
		separateHerdrValue = boolPtr(v)
	}
	if override && poolMode != "" {
		fatal("--pool-mode is only valid for shared OpenCode keys")
	}
	if pendingID != "" && poolMode != "" {
		fatal("--pending-id keeps the existing routing mode; use set to change it")
	}
	if action == "pool-herdr" {
		if poolHerdrValue == nil {
			fatal("pool-herdr requires --enabled=true or --enabled=false")
		}
	}
	if separateHerdrSet && action != "set" {
		fatal("--separate-herdr is only valid for a shared key set")
	}
	if separateHerdrSet && override {
		fatal("--separate-herdr is only valid for a shared key set")
	}
	if separateHerdrSet && poolMode != "" && poolMode != "separate" {
		fatal("--separate-herdr requires --pool-mode=separate")
	}
	if expectPoolModeSet {
		if expectPoolMode != "pool" && expectPoolMode != "separate" && expectPoolMode != "off" {
			fatal("--expect-pool-mode requires pool, separate, or off")
		}
		if action != "set" || poolMode == "" {
			fatal("--expect-pool-mode requires set with --pool-mode")
		}
		if override {
			fatal("--expect-pool-mode is only valid for a shared key")
		}
	}
	if quotaProjectSet {
		if provider.ID != googleStudioKeys.ID {
			fatal("--quota-project is only valid for Google AI Studio keys")
		}
		quotaProjectValue = strings.TrimSpace(quotaProjectValue)
		if !geminiquota.ValidProject(quotaProjectValue) {
			fatal("invalid --quota-project; use a lowercase project alias")
		}
		quotaProject = &quotaProjectValue
	}
	if fs.NArg() != 0 {
		fatal("unexpected API key arguments")
	}
	if sharedOnly && (override || action == "override") {
		fatal("%s uses the shared Accounts key set", provider.Label)
	}
	if action == "reveal" {
		key, err := readSavedAPIKey(p, provider, id, override)
		if err != nil {
			fatal("%v", err)
		}
		// Only an explicit reveal may return a secret, for example to the app's clipboard action.
		printJSON(map[string]string{"api_key": key})
		return
	}
	if action == "add" {
		var data []byte
		var err error
		switch {
		case stdin && (filename != "" || raw != ""), filename != "" && raw != "":
			fatal("supply exactly one API key source")
		case stdin:
			data, err = io.ReadAll(os.Stdin)
		case filename != "":
			data, err = os.ReadFile(filename)
		}
		if err != nil {
			fatal("read API key: %v", err)
		}
		if stdin || filename != "" {
			raw = string(data)
		}
		raw = strings.TrimSpace(raw)
		if !validAPIKey(raw) {
			fatal("a valid %s API key is required", provider.Label)
		}
	}

	var view APIKeyConfigView
	var addedID string
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		legacy := reg.Defaults.JevConfig.TypesafeKey
		cfg, err := loadAPIKeyConfig(p, provider, legacy)
		if err != nil {
			return err
		}
		keys := &cfg.Keys
		if override {
			keys = &cfg.OverrideKeys
		}
		changed := false
		switch action {
		case "add":
			if slices.ContainsFunc(*keys, func(k APIKeyEntry) bool { return k.APIKey == raw }) {
				return fmt.Errorf("this %s API key is already in this set", provider.Label)
			}
			if pendingID != "" {
				i := slices.IndexFunc(*keys, func(k APIKeyEntry) bool { return k.ID == pendingID })
				if i < 0 {
					return fmt.Errorf("%s pending API key %q not found in this set", provider.Label, pendingID)
				}
				if strings.TrimSpace((*keys)[i].APIKey) != "" {
					return fmt.Errorf("%s API key %q is already occupied", provider.Label, pendingID)
				}
				(*keys)[i].APIKey = raw
				if provider.OpenCode && !override && (*keys)[i].configuredPoolMode() == "pool" {
					transitionAPIKeyMode(&(*keys)[i], "pool", cfg.poolHerdrEnabled(), nil)
				}
				if quotaProject != nil {
					(*keys)[i].QuotaProject = *quotaProject
				}
				addedID = (*keys)[i].ID
				break
			}
			proxyID, err := applyAPIKeyProxy(reg, proxy)
			if err != nil {
				return err
			}
			cfg.add(provider, override, raw, strings.TrimSpace(label), proxyID)
			newKey := &(*keys)[len(*keys)-1]
			if provider.OpenCode && !override {
				mode := poolMode
				if mode == "" {
					mode = "pool"
				}
				transitionAPIKeyMode(newKey, mode, cfg.poolHerdrEnabled(), nil)
			}
			if quotaProject != nil {
				newKey.QuotaProject = *quotaProject
			}
			if override {
				cfg.OverrideEnabled = true
			}
			addedID = newKey.ID
		case "set", "remove":
			i := slices.IndexFunc(*keys, func(k APIKeyEntry) bool { return k.ID == id })
			if i < 0 {
				return fmt.Errorf("%s API key %q not found in this set", provider.Label, id)
			}
			if action == "remove" {
				if !override && cfg.SharedModels == nil && reg.sharesAPIModels(provider.ID) {
					models := reg.sharedAPIModels(provider.ID)
					cfg.SharedModels = &models
				}
				*keys = slices.Delete(*keys, i, i+1)
				break
			}
			k := &(*keys)[i]
			oldMode := k.configuredPoolMode()
			if expectPoolModeSet && oldMode != expectPoolMode {
				return fmt.Errorf("Herdr mode changed (expected %s, current %s). Refresh and try again.", expectPoolMode, oldMode)
			}
			if separateHerdrSet && poolMode == "" && oldMode != "separate" {
				return fmt.Errorf("API key %q is no longer in Separate mode; refresh and retry with --pool-mode=separate", id)
			}
			if poolMode != "" {
				transitionAPIKeyMode(k, poolMode, cfg.poolHerdrEnabled(), separateHerdrValue)
			} else if separateHerdrSet {
				transitionAPIKeyMode(k, "separate", cfg.poolHerdrEnabled(), separateHerdrValue)
			} else if oldMode == "pool" {
				transitionAPIKeyMode(k, "pool", cfg.poolHerdrEnabled(), nil)
			}
			if quotaProject != nil {
				k.QuotaProject = *quotaProject
			}
			if note != nil {
				k.Note = *note
			}
			if v := strings.TrimSpace(label); v != "" {
				k.Label = v
			}
			if proxy != "" {
				k.ProxyID, err = applyAPIKeyProxy(reg, proxy)
				if err != nil {
					return err
				}
			}
			if enabled != "" {
				k.Enabled, err = strconv.ParseBool(enabled)
				if err != nil {
					return fmt.Errorf("invalid --enabled: %w", err)
				}
			}
		case "set-all":
			for i := range cfg.Keys {
				key := &cfg.Keys[i]
				if key.configuredPoolMode() != poolMode || (poolMode == "pool" && key.AllowHerdr != cfg.poolHerdrEnabled()) {
					transitionAPIKeyMode(key, poolMode, cfg.poolHerdrEnabled(), nil)
					changed = true
				}
			}
		case "pool-herdr":
			v := *poolHerdrValue
			if cfg.poolHerdrEnabled() != v {
				cfg.PoolHerdrEnabled = &v
				changed = true
			}
			for i := range cfg.Keys {
				key := &cfg.Keys[i]
				if key.configuredPoolMode() == "pool" && (key.AllowHerdr != v || (v && key.PoolMode != "") || (!v && key.PoolMode != "pool")) {
					transitionAPIKeyMode(key, "pool", v, nil)
					changed = true
				}
			}
		case "override":
			cfg.OverrideEnabled, err = strconv.ParseBool(enabled)
			if err != nil {
				return errors.New("override requires --enabled=true or --enabled=false")
			}
		case "share-models":
			share, err := strconv.ParseBool(enabled)
			if err != nil {
				return errors.New("share-models requires --enabled=true or --enabled=false")
			}
			cfg.ShareModels = boolPtr(share)
		}
		shouldSave := action != "list" || (provider.ID == typesafeKeys.ID && legacy != "")
		if bulkMode {
			shouldSave = changed
		}
		if action == "pool-herdr" {
			shouldSave = changed
		}
		if shouldSave {
			if err := saveAPIKeyConfig(p, provider, cfg); err != nil {
				return err
			}
			if err := clearLegacyTypesafeKey(p, &reg, provider); err != nil {
				return err
			}
		}
		view.Keys = apiKeyAccountViews(cfg.Keys, reg.Proxies)
		if provider.OpenCode {
			view.Keys = sharedAPIKeyAccountViews(cfg.Keys, reg.Proxies)
		}
		view.SupportsPoolModes = provider.OpenCode
		view.SupportsBulkPoolModes = provider.OpenCode
		if provider.OpenCode {
			view.PoolHerdrEnabled = boolPtr(cfg.poolHerdrEnabled())
		}
		view.OverrideKeys = apiKeyAccountViews(cfg.OverrideKeys, reg.Proxies)
		view.OverrideEnabled = cfg.OverrideEnabled
		if addedID != "" {
			addedKeys := cfg.Keys
			if override {
				addedKeys = cfg.OverrideKeys
			}
			if i := slices.IndexFunc(addedKeys, func(key APIKeyEntry) bool { return key.ID == addedID }); i >= 0 {
				entry := addedKeys[i]
				added := APIKeyAccountsView{APIKeyView: apiKeyView(entry, reg.Proxies), Note: entry.Note, QuotaProject: entry.QuotaProject}
				if provider.OpenCode && !override {
					added = sharedAPIKeyAccountView(entry, reg.Proxies)
				}
				view.Added = &added
			}
		}
		if provider.OpenCode {
			view.ShareModels = boolPtr(boolDefaultTrue(cfg.ShareModels))
		}
		view.Path = filepath.Join(p.ConfigDir, provider.ID+".json")
		return nil
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(view)
}

func validateBulkPoolModeArgs(args []string) ([]string, error) {
	var mode string
	switch {
	case len(args) == 1 && strings.HasPrefix(args[0], "--pool-mode="):
		mode = strings.TrimPrefix(args[0], "--pool-mode=")
	case len(args) == 2 && args[0] == "--pool-mode":
		mode = args[1]
	default:
		return nil, errors.New("invalid options")
	}
	switch mode {
	case "pool", "separate", "off":
		return []string{"--pool-mode=" + mode}, nil
	default:
		return nil, errors.New("invalid mode")
	}
}

func registeredAPIKeyProvider(p Paths, id string) (apiKeyProvider, error) {
	providers, err := hindroute.Providers(p.ConfigDir)
	if err != nil {
		return apiKeyProvider{}, err
	}
	for _, pr := range providers {
		if pr.ID == id {
			return registeredAPIKeyProviderFrom(pr), nil
		}
	}
	return apiKeyProvider{}, fmt.Errorf("unknown API key provider %q", id)
}

func registeredAPIKeyProviderFrom(pr hindroute.APIProvider) apiKeyProvider {
	return apiKeyProvider{ID: pr.ID, Label: pr.Label, Prefix: "api-" + pr.ID,
		Env: apiKeyEnvironmentName(pr.ID), BaseURL: pr.BaseURL, ReasoningFormat: pr.ReasoningFormat,
		Models: slices.Clone(pr.Models), OpenCode: true}
}

func apiKeyEnvironmentName(id string) string {
	var b strings.Builder
	b.WriteString("HERDR_API_KEY_")
	for _, r := range strings.ToUpper(id) {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func findAPIKeyAccount(p Paths, reg Registry, id string) (apiKeyProvider, APIKeyConfig, int, bool, error) {
	for _, account := range reg.OpenCodeAPIAccounts {
		if account.ID != id {
			continue
		}
		provider, ok := reg.apiKeyProvider(account.Provider)
		if !ok {
			continue
		}
		cfg, err := loadAPIKeyConfig(p, provider, "")
		if err != nil {
			return apiKeyProvider{}, APIKeyConfig{}, -1, false, err
		}
		if i := slices.IndexFunc(cfg.Keys, func(key APIKeyEntry) bool { return key.ID == id }); i >= 0 {
			return provider, cfg, i, true, nil
		}
	}
	return apiKeyProvider{}, APIKeyConfig{}, -1, false, nil
}

func readSavedAPIKey(p Paths, provider apiKeyProvider, id string, override bool) (string, error) {
	reg, err := loadRegistry(p)
	if err != nil {
		return "", err
	}
	cfg, err := loadAPIKeyConfig(p, provider, reg.Defaults.JevConfig.TypesafeKey)
	if err != nil {
		return "", err
	}
	keys := cfg.Keys
	if override {
		keys = cfg.OverrideKeys
	}
	for _, k := range keys {
		if k.ID == id && k.APIKey != "" {
			return k.APIKey, nil
		}
	}
	return "", fmt.Errorf("%s API key %q not found in this set", provider.Label, id)
}
