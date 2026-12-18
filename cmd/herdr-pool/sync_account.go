package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"herdr-pool/internal/hindroute"
)

type syncedAccount struct {
	ID                   string              `json:"id"`
	Harness              string              `json:"harness"`
	AuthProvider         string              `json:"auth_provider,omitempty"`
	Number               int                 `json:"number"`
	Label                string              `json:"label"`
	ShowUsage            bool                `json:"show_usage"`
	AllowHerdr           bool                `json:"allow_herdr"`
	ManualOnly           bool                `json:"manual_only,omitempty"`
	PoolMode             string              `json:"pool_mode,omitempty"`
	SeparateHerdrEnabled *bool               `json:"separate_herdr_enabled,omitempty"`
	EnabledModels        []string            `json:"enabled_models"`
	DisabledEfforts      map[string][]string `json:"disabled_efforts"`
	Provider             string              `json:"provider,omitempty"`
	Enabled              *bool               `json:"enabled,omitempty"`
	Note                 string              `json:"note,omitempty"`
	Override             *bool               `json:"override,omitempty"`
	ShareModels          *bool               `json:"share_models,omitempty"`
}

var syncAccountID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

func decodeSyncedAccount(configDir, raw string) (syncedAccount, error) {
	var a syncedAccount
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&a); err != nil {
		return a, fmt.Errorf("invalid --json object: %w", err)
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return a, errors.New("--json must contain exactly one JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return a, err
	}
	for _, key := range []string{"id", "harness", "number", "label", "show_usage", "allow_herdr", "enabled_models", "disabled_efforts"} {
		if _, ok := fields[key]; !ok {
			return a, fmt.Errorf("missing required field %q", key)
		}
	}
	if a.ID == "" || !syncAccountID.MatchString(a.ID) {
		return a, errors.New("invalid account id")
	}
	meta, _, ok := findHarness(strings.ToLower(strings.TrimSpace(a.Harness)))
	if !ok || strings.TrimSpace(a.Harness) != meta.ID {
		return a, fmt.Errorf("unsupported harness %q", a.Harness)
	}
	if a.Number < 1 {
		return a, errors.New("number must be positive")
	}
	authProvider, err := normalizeAuthProvider(a.AuthProvider)
	if err != nil {
		return a, err
	}
	a.AuthProvider = authProvider
	if strings.TrimSpace(a.Label) == "" || strings.ContainsAny(a.Label, "\r\n") {
		return a, errors.New("label must be non-empty and single-line")
	}
	a.EnabledModels = cleanModelIDList(a.EnabledModels)
	a.DisabledEfforts = cleanEffortMap(a.DisabledEfforts)
	if a.AuthProvider != "" {
		if a.Provider != "" {
			return a, errors.New("auth_provider cannot be combined with provider")
		}
		if a.Harness != "opencode" {
			return a, errors.New("auth_provider requires harness opencode")
		}
	}
	if a.Provider == "" {
		for _, key := range []string{"enabled", "note", "override", "share_models", "manual_only", "pool_mode", "separate_herdr_enabled"} {
			if _, ok := fields[key]; ok {
				return a, fmt.Errorf("%q is only valid for a registered API provider", key)
			}
		}
		if a.ID != fmt.Sprintf("%s-%d", accountKindFor(a.Harness, a.AuthProvider), a.Number) {
			return a, errors.New("id must match account kind and number")
		}
		return a, nil
	}
	if a.Harness != "opencode" {
		return a, errors.New("provider accounts require harness opencode")
	}
	provider, err := syncAPIKeyProvider(configDir, a.Provider)
	if err != nil {
		return a, err
	}
	if a.Number < 1 || a.ID != fmt.Sprintf("%s-%d", provider.Prefix, a.Number) {
		return a, errors.New("provider id must match provider prefix and number")
	}
	if a.Enabled == nil || a.Override == nil {
		return a, errors.New("provider accounts require enabled and override")
	}
	for _, key := range []string{"manual_only", "pool_mode", "separate_herdr_enabled"} {
		if _, set := fields[key]; set && (!provider.OpenCode || *a.Override) {
			return a, fmt.Errorf("%s requires a shared OpenCode key", key)
		}
	}
	if a.PoolMode != "" && a.PoolMode != "pool" && a.PoolMode != "separate" && a.PoolMode != "off" {
		return a, errors.New("pool_mode must be pool, separate, or off")
	}
	return a, nil
}

func registeredAPIKeyProviderForPath(configDir, id string) (apiKeyProvider, error) {
	providers, err := hindroute.Providers(configDir)
	if err != nil {
		return apiKeyProvider{}, err
	}
	for _, p := range providers {
		if p.ID == id {
			return registeredAPIKeyProviderFrom(p), nil
		}
	}
	return apiKeyProvider{}, fmt.Errorf("unknown registered API provider %q", id)
}

func syncAPIKeyProvider(configDir, id string) (apiKeyProvider, error) {
	switch id {
	case openRouterKeys.ID:
		return openRouterKeys, nil
	case googleStudioKeys.ID:
		return googleStudioKeys, nil
	case typesafeKeys.ID:
		return typesafeKeys, nil
	default:
		return registeredAPIKeyProviderForPath(configDir, id)
	}
}

func cmdSyncAccount(p Paths, args []string) {
	fs := flag.NewFlagSet("sync-account", flag.ExitOnError)
	raw := fs.String("json", "", "account JSON object")
	_ = fs.Parse(args)
	if fs.NArg() != 0 || strings.TrimSpace(*raw) == "" {
		fatal("usage: herdr-pool sync-account --json=<object>")
	}
	a, err := decodeSyncedAccount(p.ConfigDir, *raw)
	if err != nil {
		fatal("%v", err)
	}
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		for _, old := range reg.Accounts {
			if old.ID == a.ID {
				return fmt.Errorf("account %q already exists", a.ID)
			}
		}
		for _, old := range reg.OpenCodeAPIAccounts {
			if old.ID == a.ID {
				return fmt.Errorf("account %q already exists", a.ID)
			}
		}
		if a.Provider == "" {
			kind := accountKindFor(a.Harness, a.AuthProvider)
			for _, old := range reg.Accounts {
				if accountKind(old) == kind && old.Number == a.Number {
					return fmt.Errorf("%s account number %d already exists", kind, a.Number)
				}
			}
			pending := a.Harness == "zcode" || a.Harness == "opencode" || a.Harness == "kimi"
			reg.Accounts = append(reg.Accounts, Account{ID: a.ID, Harness: a.Harness, AuthProvider: a.AuthProvider, Number: a.Number, Label: a.Label, ShowUsage: a.ShowUsage, AllowHerdr: a.AllowHerdr, EnabledModels: a.EnabledModels, DisabledEfforts: a.DisabledEfforts, Pending: pending, CreatedAt: time.Now().UTC().Format(time.RFC3339)})
			return saveRegistry(p, reg)
		}
		provider, err := syncAPIKeyProvider(p.ConfigDir, a.Provider)
		if err != nil {
			return err
		}
		for _, model := range a.EnabledModels {
			valid := hindroute.ValidModelID(model)
			if provider.ID == typesafeKeys.ID {
				valid = valid && !strings.Contains(model, "://")
			} else {
				valid = workerAPIModelID(provider, model) != ""
			}
			if !valid {
				return fmt.Errorf("model %q is not a %s model ID", model, provider.Label)
			}
		}
		cfg, err := loadAPIKeyConfig(p, provider, "")
		if err != nil {
			return err
		}
		for _, key := range cfg.Keys {
			if key.ID == a.ID {
				return fmt.Errorf("account %q already exists", a.ID)
			}
		}
		for _, key := range cfg.OverrideKeys {
			if key.ID == a.ID {
				return fmt.Errorf("account %q already exists", a.ID)
			}
		}
		for _, key := range append(append([]APIKeyEntry{}, cfg.Keys...), cfg.OverrideKeys...) {
			n, ok := strings.CutPrefix(key.ID, provider.Prefix+"-")
			if !ok {
				continue
			}
			if existingNumber, e := strconv.Atoi(n); e == nil && existingNumber == a.Number {
				return fmt.Errorf("%s account number %d already exists", provider.ID, a.Number)
			}
		}
		if a.ShareModels != nil && len(cfg.Keys) == 0 && len(cfg.OverrideKeys) == 0 {
			cfg.ShareModels = a.ShareModels
			models := append([]string{}, a.EnabledModels...)
			cfg.SharedModels = &models
		}
		keys := &cfg.Keys
		if *a.Override {
			keys = &cfg.OverrideKeys
		}
		entry := APIKeyEntry{
			ID: a.ID, Label: a.Label, Enabled: *a.Enabled, CreatedAt: time.Now().UTC().Format(time.RFC3339),
			AllowHerdr: a.AllowHerdr, ManualOnly: a.ManualOnly, EnabledModels: a.EnabledModels,
			DisabledEfforts: a.DisabledEfforts, Note: a.Note,
		}
		if provider.OpenCode && !*a.Override {
			mode := a.PoolMode
			if mode == "" {
				switch {
				case a.AllowHerdr && a.ManualOnly:
					mode = "separate"
				case a.AllowHerdr:
					mode = "pool"
				default:
					mode = "off"
				}
			}
			if mode == "pool" && !a.AllowHerdr && cfg.poolHerdrEnabled() {
				return errors.New("paused Pool account cannot be synced while destination Pool access is enabled")
			}
			if mode == "off" && a.AllowHerdr {
				return errors.New("Off account cannot have allow_herdr enabled")
			}
			if mode == "separate" && a.SeparateHerdrEnabled != nil && *a.SeparateHerdrEnabled != a.AllowHerdr {
				return errors.New("Separate account access must match separate_herdr_enabled")
			}
			if mode == "separate" && a.SeparateHerdrEnabled == nil {
				entry.SeparateHerdrEnabled = boolPtr(a.AllowHerdr)
			} else if a.SeparateHerdrEnabled != nil {
				entry.SeparateHerdrEnabled = cloneBool(a.SeparateHerdrEnabled)
			}
			transitionAPIKeyMode(&entry, mode, cfg.poolHerdrEnabled(), entry.SeparateHerdrEnabled)
		}
		*keys = append(*keys, entry)
		return saveAPIKeyConfig(p, provider, cfg)
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{"id": a.ID, "created": true})
}
