package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"herdr-pool/internal/hindroute"
)

type manualAPIModels struct {
	Providers map[string][]hindroute.Model `json:"providers"`
}

var providerSlug = regexp.MustCompile(`[^a-z0-9]+`)

func cmdAddAPIProvider(p Paths, args []string) {
	fs := flag.NewFlagSet("api-keys add-provider", flag.ExitOnError)
	label := fs.String("label", "", "provider display name")
	syncID := fs.String("sync-id", "", "preserve a custom provider ID when copying settings")
	baseURL := fs.String("base-url", "", "OpenAI-compatible API base URL")
	filename := fs.String("file", "", "optionally add the first API key from a file")
	stdin := fs.Bool("stdin", false, "optionally add the first API key from stdin")
	var poolMode string
	registerPoolMode(fs, &poolMode)
	_ = fs.Parse(args)
	if fs.NArg() != 0 || strings.TrimSpace(*label) == "" {
		fatal("usage: herdr-pool api-keys add-provider --label=<name> --base-url=<url> [--file=<private-key-file>|--stdin]")
	}
	baseURLValue, err := canonicalAPIBaseURL(*baseURL)
	if err != nil {
		fatal("invalid --base-url: %v", err)
	}
	if *stdin && *filename != "" {
		fatal("use only one API key source, --file or --stdin")
	}
	if poolMode != "" && !*stdin && *filename == "" {
		fatal("--pool-mode requires a first key via --stdin or --file")
	}
	if *syncID != "" && (*stdin || *filename != "") {
		fatal("provider sync only accepts configuration")
	}
	var keyBytes []byte
	switch {
	case *stdin:
		keyBytes, err = io.ReadAll(os.Stdin)
	case *filename != "":
		keyBytes, err = os.ReadFile(*filename)
	}
	if err != nil {
		fatal("read API key: %v", err)
	}
	key := strings.TrimSpace(string(keyBytes))
	if (*stdin || *filename != "") && !validAPIKey(key) {
		fatal("a valid API key is required")
	}
	labelValue := strings.TrimSpace(*label)
	var result struct {
		Provider hindroute.APIProvider `json:"provider"`
		Config   APIKeyConfigView      `json:"config"`
	}
	err = p.withLock(func() error {
		providers, err := hindroute.Providers(p.ConfigDir)
		if err != nil {
			return err
		}
		var provider hindroute.APIProvider
		if *syncID != "" {
			provider, err = syncedProvider(p.ConfigDir, providers, *syncID, labelValue, baseURLValue)
		} else {
			provider, err = newCustomAPIProvider(p.ConfigDir, providers, labelValue, baseURLValue)
		}
		if err != nil {
			return err
		}
		keyProvider := registeredAPIKeyProviderFrom(provider)
		cfg := APIKeyConfig{Keys: []APIKeyEntry{}}
		keyPath := filepath.Join(p.ConfigDir, provider.ID+".json")
		var added *APIKeyAccountsView
		if key != "" {
			cfg.add(keyProvider, false, key, "", "")
			if poolMode != "" {
				transitionAPIKeyMode(&cfg.Keys[0], poolMode, cfg.poolHerdrEnabled(), nil)
			}
			if err := saveAPIKeyConfig(p, keyProvider, cfg); err != nil {
				return err
			}
			view := sharedAPIKeyAccountView(cfg.Keys[0], nil)
			added = &view
		}
		providers = append(providers, provider)
		if err := saveAPIProviders(p.ConfigDir, providers); err != nil {
			if added == nil {
				return err
			}
			rollbackErr := os.Remove(keyPath)
			if errors.Is(rollbackErr, os.ErrNotExist) {
				rollbackErr = nil
			}
			return errors.Join(err, rollbackErr)
		}
		result.Provider = provider
		result.Config = APIKeyConfigView{
			Keys: sharedAPIKeyAccountViews(cfg.Keys, nil), OverrideKeys: []APIKeyAccountsView{},
			SupportsPoolModes: true, SupportsBulkPoolModes: true, PoolHerdrEnabled: boolPtr(cfg.poolHerdrEnabled()), ShareModels: boolPtr(true), Added: added, Path: keyPath,
		}
		return nil
	})
	if err != nil {
		fatal("add API provider: %v", err)
	}
	printJSON(result)
}

func isBuiltinAPIProvider(id string) bool {
	switch id {
	case openRouterKeys.ID, googleStudioKeys.ID, typesafeKeys.ID, "go", "zen", "commandcode", "zcode":
		return true
	}
	return false
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) || r > 127 {
			return false
		}
	}
	return true
}

func cmdSetAPIProvider(p Paths, args []string) {
	if len(args) < 1 || strings.HasPrefix(args[0], "-") {
		fatal("usage: herdr-pool api-keys set-provider <provider-id> [--label=<name>] [--base-url=<url>]")
	}
	providerID := strings.TrimSpace(args[0])
	if isBuiltinAPIProvider(providerID) {
		fatal("built-in provider %q cannot be edited", providerID)
	}
	fs := flag.NewFlagSet("api-keys set-provider", flag.ExitOnError)
	var labelValue, baseURLValue string
	var labelSet, baseURLSet bool
	fs.Func("label", "provider display name", func(v string) error {
		labelValue, labelSet = strings.TrimSpace(v), true
		return nil
	})
	fs.Func("base-url", "OpenAI-compatible API base URL", func(v string) error {
		baseURLValue, baseURLSet = strings.TrimSpace(v), true
		return nil
	})
	_ = fs.Parse(args[1:])
	if fs.NArg() != 0 || (!labelSet && !baseURLSet) {
		fatal("usage: herdr-pool api-keys set-provider <provider-id> [--label=<name>] [--base-url=<url>]")
	}
	if labelSet && labelValue == "" {
		fatal("invalid --label: provider name is required")
	}
	if baseURLSet {
		canonical, err := canonicalAPIBaseURL(baseURLValue)
		if err != nil {
			fatal("invalid --base-url: %v", err)
		}
		baseURLValue = canonical
	}
	var result struct {
		Provider hindroute.APIProvider `json:"provider"`
		Config   APIKeyConfigView      `json:"config"`
	}
	err := p.withLock(func() error {
		providers, err := hindroute.Providers(p.ConfigDir)
		if err != nil {
			return err
		}
		idx := slices.IndexFunc(providers, func(pr hindroute.APIProvider) bool { return pr.ID == providerID })
		if idx < 0 {
			return fmt.Errorf("unknown custom API provider %q", providerID)
		}
		oldLabel := providers[idx].Label
		oldBaseURL := providers[idx].BaseURL
		if labelSet {
			providers[idx].Label = labelValue
		}
		if baseURLSet {
			providers[idx].BaseURL = baseURLValue
		}
		if providers[idx].Models == nil {
			providers[idx].Models = []hindroute.Model{}
		}
		if err := saveAPIProviders(p.ConfigDir, providers); err != nil {
			return err
		}
		if providers[idx].BaseURL != oldBaseURL {
			if rmErr := os.Remove(registeredProviderCatalogPath(p, providerID)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return rmErr
			}
		}
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		keyProvider := registeredAPIKeyProviderFrom(providers[idx])
		cfg, err := loadAPIKeyConfig(p, keyProvider, "")
		if err != nil {
			return err
		}
		if providers[idx].Label != oldLabel && len(cfg.Keys) > 0 {
			keysChanged := false
			for i := range cfg.Keys {
				if suffix, ok := strings.CutPrefix(cfg.Keys[i].Label, oldLabel+" "); ok && isASCIIDigits(suffix) {
					cfg.Keys[i].Label = providers[idx].Label + " " + suffix
					keysChanged = true
				}
			}
			if keysChanged {
				if err := saveAPIKeyConfig(p, keyProvider, cfg); err != nil {
					return err
				}
			}
		}
		result.Provider = providers[idx]
		result.Config = APIKeyConfigView{
			Keys:                  sharedAPIKeyAccountViews(cfg.Keys, reg.Proxies),
			OverrideKeys:          apiKeyAccountViews(cfg.OverrideKeys, reg.Proxies),
			OverrideEnabled:       cfg.OverrideEnabled,
			SupportsPoolModes:     true,
			SupportsBulkPoolModes: true,
			PoolHerdrEnabled:      boolPtr(cfg.poolHerdrEnabled()),
			ShareModels:           boolPtr(boolDefaultTrue(cfg.ShareModels)),
			Path:                  filepath.Join(p.ConfigDir, providerID+".json"),
		}
		return nil
	})
	if err != nil {
		fatal("update API provider: %v", err)
	}
	printJSON(result)
}

func cmdRemoveAPIProvider(p Paths, args []string) {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		fatal("usage: herdr-pool api-keys remove-provider <provider-id>")
	}
	providerID := strings.TrimSpace(args[0])
	if isBuiltinAPIProvider(providerID) {
		fatal("built-in provider %q cannot be removed", providerID)
	}
	err := p.withLock(func() error {
		providers, err := hindroute.Providers(p.ConfigDir)
		if err != nil {
			return err
		}
		idx := slices.IndexFunc(providers, func(pr hindroute.APIProvider) bool { return pr.ID == providerID })
		if idx < 0 {
			return fmt.Errorf("unknown custom API provider %q", providerID)
		}
		providers = slices.Delete(providers, idx, idx+1)
		if providers == nil {
			providers = []hindroute.APIProvider{}
		}
		if err := saveAPIProviders(p.ConfigDir, providers); err != nil {
			return err
		}
		for _, path := range []string{
			filepath.Join(p.ConfigDir, providerID+".json"),
			registeredProviderCatalogPath(p, providerID),
		} {
			if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return rmErr
			}
		}
		if prio, present, err := hindroute.ReadPriority(p.ConfigDir); err == nil && present {
			kept := make([]hindroute.Entry, 0, len(prio.Entries))
			for _, entry := range prio.Entries {
				if entry.Provider != providerID {
					kept = append(kept, entry)
				}
			}
			if len(kept) != len(prio.Entries) {
				prio.Entries = kept
				prio.Revision++
				if err := saveRouterPriority(p.ConfigDir, prio); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		fatal("remove API provider: %v", err)
	}
	printJSON(map[string]any{"removed": providerID})
}

func syncedProvider(dir string, existing []hindroute.APIProvider, id, label, base string) (hindroute.APIProvider, error) {
	var empty hindroute.APIProvider
	if !regexp.MustCompile(`^custom-[a-z0-9-]{1,24}-[0-9a-f]{8}$`).MatchString(id) {
		return empty, errors.New("invalid custom provider ID")
	}
	for _, pr := range existing {
		if pr.ID == id || pr.BaseURL == base {
			return empty, errors.New("provider ID or endpoint already configured")
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, id+".json")); !errors.Is(err, os.ErrNotExist) {
		return empty, errors.New("provider settings path unavailable")
	}
	return hindroute.APIProvider{ID: id, Label: label, BaseURL: base, Models: []hindroute.Model{}}, nil
}

func newCustomAPIProvider(configDir string, existing []hindroute.APIProvider, label, baseURL string) (hindroute.APIProvider, error) {
	slug := strings.Trim(providerSlug.ReplaceAllString(strings.ToLower(label), "-"), "-")
	if slug == "" {
		slug = "provider"
	}
	if len(slug) > 24 {
		slug = strings.TrimRight(slug[:24], "-")
	}
	used := map[string]bool{}
	for _, provider := range existing {
		used[provider.ID] = true
	}
	for tries := 0; tries < 8; tries++ {
		suffix := make([]byte, 4)
		if _, err := rand.Read(suffix); err != nil {
			return hindroute.APIProvider{}, err
		}
		id := "custom-" + slug + "-" + hex.EncodeToString(suffix)
		if used[id] {
			continue
		}
		path := filepath.Join(configDir, id+".json")
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return hindroute.APIProvider{}, err
		}
		return hindroute.APIProvider{ID: id, Label: label, BaseURL: baseURL, Models: []hindroute.Model{}}, nil
	}
	return hindroute.APIProvider{}, fmt.Errorf("could not allocate a collision-free provider ID")
}

func canonicalAPIBaseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("expected an http(s) URL without credentials, query, or fragment")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func saveAPIProviders(configDir string, providers []hindroute.APIProvider) error {
	data, err := json.MarshalIndent(struct {
		Providers []hindroute.APIProvider `json:"providers"`
	}{providers}, "", "  ")
	if err != nil {
		return err
	}
	return writeSettingsFile(configDir, hindroute.ProvidersFile, data)
}

func writeSettingsFile(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, ".settings-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	_, writeErr := f.Write(append(data, '\n'))
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

func cmdAPIAddModel(p Paths, providerID, rawID string) error {
	if !hindroute.ValidModelID(rawID) {
		return fmt.Errorf("invalid model ID")
	}
	if providerID == googleStudioKeys.ID && googleStudioModelID(googleOpencodeProvider+"/"+rawID) == "" {
		return fmt.Errorf("use an unprefixed Gemini or Gemma chat model ID, for example gemini-2.5-flash")
	}
	return p.withLock(func() error {
		if providerID == "go" || providerID == "zen" || providerID == "openrouter" || providerID == hindroute.GoogleAIStudioID {
			return addManualAPIModel(p, providerID, rawID)
		}
		providers, err := hindroute.Providers(p.ConfigDir)
		if err != nil {
			return err
		}
		for i := range providers {
			if providers[i].ID != providerID {
				continue
			}
			for _, model := range providers[i].Models {
				if model.ID == rawID {
					return nil
				}
			}
			providers[i].Models = append(providers[i].Models, hindroute.Model{ID: rawID, Name: rawID})
			return saveAPIProviders(p.ConfigDir, providers)
		}
		return fmt.Errorf("unknown API key provider %q", providerID)
	})
}

func addManualAPIModel(p Paths, provider, id string) error {
	if !hindroute.ValidModelID(id) {
		return fmt.Errorf("invalid model ID")
	}
	data, err := readManualAPIModels(p.ConfigDir)
	if err != nil {
		return err
	}
	if data.Providers == nil {
		data.Providers = map[string][]hindroute.Model{}
	}
	models := data.Providers[provider]
	for _, model := range models {
		if model.ID == id {
			return nil
		}
	}
	data.Providers[provider] = append(models, hindroute.Model{ID: id, Name: id})
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return writeSettingsFile(p.ConfigDir, hindroute.ManualModelsFile, raw)
}

func readManualAPIModels(configDir string) (manualAPIModels, error) {
	data := manualAPIModels{Providers: map[string][]hindroute.Model{}}
	raw, err := os.ReadFile(filepath.Join(configDir, hindroute.ManualModelsFile))
	if errors.Is(err, os.ErrNotExist) {
		return data, nil
	}
	if err != nil {
		return data, err
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return data, fmt.Errorf("parse %s: %w", hindroute.ManualModelsFile, err)
	}
	if data.Providers == nil {
		data.Providers = map[string][]hindroute.Model{}
	}
	for provider, models := range data.Providers {
		if !manualModelProvider(provider) {
			return data, fmt.Errorf("%s: unsupported provider %q", hindroute.ManualModelsFile, provider)
		}
		seen := map[string]bool{}
		for _, model := range models {
			if !hindroute.ValidModelID(model.ID) || seen[model.ID] {
				return data, fmt.Errorf("%s: invalid or duplicate model for %s", hindroute.ManualModelsFile, provider)
			}
			seen[model.ID] = true
		}
	}
	return data, nil
}

func manualModelProvider(provider string) bool {
	switch provider {
	case "go", "zen", "openrouter", hindroute.GoogleAIStudioID:
		return true
	}
	return false
}

// loadManualAPIModels reads user-authored model additions for first-party routes.
// A malformed settings file contributes no models; mutations report the error.
func loadManualAPIModels(p Paths, provider string) []hindroute.Model {
	if !manualModelProvider(provider) {
		return nil
	}
	data, err := readManualAPIModels(p.ConfigDir)
	if err != nil {
		return nil
	}
	return append([]hindroute.Model(nil), data.Providers[provider]...)
}

// Keep manual entries separate from the downloaded cache so refreshing a
// provider can't remove them or overwrite the metadata of a discovered model.
func loadWorkerAPICatalogWithManual(p Paths, provider apiKeyProvider) []ModelInfoSnap {
	models := loadWorkerAPICatalog(p, provider)
	prefix := provider.ID
	if provider.ID == googleStudioKeys.ID {
		prefix = googleOpencodeProvider
	}
	seen := make(map[string]bool, len(models))
	for _, model := range models {
		seen[model.ID] = true
	}
	for _, model := range loadManualAPIModels(p, provider.ID) {
		id := prefix + "/" + model.ID
		if !seen[id] && workerAPIModelID(provider, id) != "" {
			models = append(models, ModelInfoSnap{ID: id, Name: model.Name, Group: provider.Label})
			seen[id] = true
		}
	}
	return models
}
