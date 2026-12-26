package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"herdr-pool/internal/hindroute"
)

func TestRegisteredProviderUsesOwnAccountsKeyFile(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir()}
	registration := `{"providers":[{"id":"test-api","label":"Test API","base_url":"https://example.test/v1","models":[]}]}`
	if err := os.WriteFile(filepath.Join(p.ConfigDir, hindroute.ProvidersFile), []byte(registration), 0600); err != nil {
		t.Fatal(err)
	}
	provider, err := registeredAPIKeyProvider(p, "test-api")
	if err != nil || provider.Prefix != "api-test-api" {
		t.Fatalf("provider=%+v err=%v", provider, err)
	}
	if _, err := registeredAPIKeyProvider(p, "not-registered"); err == nil {
		t.Fatal("an unregistered provider must not get a key store")
	}
	cfg := APIKeyConfig{Keys: []APIKeyEntry{{ID: "api-test-api-7", APIKey: "test-secret", Enabled: true}}}
	pub := cfg.add(provider, false, "another-test-secret", "", "")
	if pub.ID != "api-test-api-8" {
		t.Fatalf("ambiguous or recycled ID: %q", pub.ID)
	}
	if err := saveAPIKeyConfig(p, provider, cfg); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.Stat(filepath.Join(p.ConfigDir, "test-api.json"))
	if err != nil || onDisk.Mode().Perm() != 0600 {
		t.Fatalf("test-api.json info=%v err=%v", onDisk, err)
	}
	loaded, err := loadAPIKeyConfig(p, provider, "")
	if err != nil || len(loaded.Keys) != 2 || loaded.Keys[1].ID != pub.ID {
		t.Fatalf("failed to load registered provider key set: len=%d err=%v", len(loaded.Keys), err)
	}
}

func TestAPIKeysCustomProviderCommands(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	cmd := func(stdin string, args ...string) ([]byte, error) {
		c := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		c.Stdin = strings.NewReader(stdin)
		return c.CombinedOutput()
	}
	secret := "private-provider-secret-123456"
	raw, err := cmd(secret, "add-provider", "--label=My Example", "--base-url=https://api.example.test/v1", "--stdin")
	if err != nil {
		t.Fatalf("add-provider: %v: %s", err, raw)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatal("provider result disclosed API key")
	}
	var result struct {
		Provider hindroute.APIProvider `json:"provider"`
		Config   APIKeyConfigView      `json:"config"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decode result: %v: %s", err, raw)
	}
	if !strings.HasPrefix(result.Provider.ID, "custom-") || result.Provider.Label != "My Example" || result.Provider.BaseURL != "https://api.example.test/v1" || result.Config.Added == nil || result.Config.Added.KeyMasked == secret {
		t.Fatalf("unexpected provider result: %+v", result)
	}
	if !result.Config.SupportsPoolModes || !result.Config.SupportsBulkPoolModes || result.Config.PoolHerdrEnabled == nil || !*result.Config.PoolHerdrEnabled || !result.Config.Added.AllowHerdr || result.Config.Added.ManualOnly || !result.Config.Added.Enabled {
		t.Fatal("first registered key did not default to Pool")
	}
	if result.Config.ShareModels == nil || !*result.Config.ShareModels {
		t.Fatal("new provider config did not return the default shared-model state")
	}
	keyPath := filepath.Join(p.ConfigDir, result.Provider.ID+".json")
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("provider key file missing: %v", err)
	}
	manifest, err := os.ReadFile(filepath.Join(p.ConfigDir, hindroute.ProvidersFile))
	if err != nil || strings.Contains(string(manifest), secret) {
		t.Fatalf("manifest contains secret or is missing: %v", err)
	}
	keyConfig, err := loadAPIKeyConfig(p, apiKeyProvider{ID: result.Provider.ID}, "")
	if err != nil || len(keyConfig.Keys) != 1 || keyConfig.Keys[0].APIKey != secret {
		t.Fatalf("key was not stored in the separate provider key file: %+v, %v", keyConfig, err)
	}
	raw, err = cmd("", "providers")
	if err != nil || !strings.Contains(string(raw), `"base_url": "https://api.example.test/v1"`) ||
		!strings.Contains(string(raw), `"supports_pool_modes": true`) {
		t.Fatalf("providers listing omitted base_url or pool capability: %v: %s", err, raw)
	}

	raw, err = cmd("", result.Provider.ID, "add-model", "--id=vendor/model:latest")
	if err != nil {
		t.Fatalf("custom add-model: %v: %s", err, raw)
	}
	providers, err := hindroute.Providers(p.ConfigDir)
	if err != nil || len(providers) != 1 || len(providers[0].Models) != 1 || providers[0].Models[0].ID != "vendor/model:latest" {
		t.Fatalf("custom model was not persisted losslessly: %+v, %v", providers, err)
	}
	for _, id := range []string{"ambiguous,model", "variant#thinking", strings.Repeat("x", 257)} {
		if _, err := cmd("", result.Provider.ID, "add-model", "--id="+id); err == nil {
			t.Fatalf("accepted unrouteable model id %q", id)
		}
	}
	raw, err = cmd("", result.Provider.ID, "set", result.Config.Added.ID, "--pool-mode=separate", "--enabled=false")
	var view APIKeyConfigView
	if err != nil || json.Unmarshal(raw, &view) != nil || !view.SupportsPoolModes || len(view.Keys) != 1 ||
		!view.Keys[0].AllowHerdr || !view.Keys[0].ManualOnly || view.Keys[0].Enabled {
		t.Fatal("registered key mode or Hindsight flag not saved")
	}
	raw, err = cmd("second-fixture", result.Provider.ID, "add", "--stdin", "--pool-mode=off")
	if err != nil || json.Unmarshal(raw, &view) != nil || view.Added == nil || view.Added.AllowHerdr || !view.Added.Enabled || !view.Keys[0].ManualOnly {
		t.Fatal("adding an off key changed existing registered provider permissions")
	}
	if _, err := cmd("", "add-provider", "--label=No Key", "--base-url=https://missing.test/v1", "--pool-mode=off"); err == nil {
		t.Fatal("accepted a routing mode for an absent first key")
	}
	raw, err = cmd("first-fixture", "add-provider", "--label=Reserved", "--base-url=https://reserved.test/v1", "--stdin", "--pool-mode=separate")
	if err != nil || json.Unmarshal(raw, &result) != nil || result.Config.Added == nil || !result.Config.Added.ManualOnly || !result.Config.Keys[0].ManualOnly {
		t.Fatal("explicit first key mode missing")
	}
	raw, err = cmd("", "add-provider", "--label=Empty Provider", "--base-url=https://empty.example.test/v1")
	var empty struct {
		Provider hindroute.APIProvider `json:"provider"`
		Config   APIKeyConfigView      `json:"config"`
	}
	if err != nil || json.Unmarshal(raw, &empty) != nil || empty.Provider.ID == "" ||
		!empty.Config.SupportsPoolModes || empty.Config.PoolHerdrEnabled == nil || !*empty.Config.PoolHerdrEnabled || empty.Config.Keys == nil || len(empty.Config.Keys) != 0 || empty.Config.Added != nil {
		t.Fatalf("keyless registration must return an empty card: %v: %s", err, raw)
	}
	emptyPath := filepath.Join(p.ConfigDir, empty.Provider.ID+".json")
	if _, err := os.Stat(emptyPath); !os.IsNotExist(err) {
		t.Fatalf("default keyless registration unexpectedly created a key file: %v", err)
	}
	if raw, err = cmd("", empty.Provider.ID, "pool-herdr", "--enabled=false"); err != nil {
		t.Fatalf("could not pause a keyless provider: %v: %s", err, raw)
	}
	var paused APIKeyConfig
	if raw, err := os.ReadFile(emptyPath); err != nil || json.Unmarshal(raw, &paused) != nil ||
		paused.Keys == nil || len(paused.Keys) != 0 || paused.poolHerdrEnabled() {
		t.Fatalf("keyless provider did not persist an explicit pause: %v: %s", err, raw)
	}
	if raw, err = cmd("", empty.Provider.ID, "list"); err != nil || !strings.Contains(string(raw), `"keys": []`) {
		t.Fatalf("new provider could not be listed without a key: %v: %s", err, raw)
	}
	if raw, err = cmd("later-key-fixture", empty.Provider.ID, "add", "--stdin"); err != nil ||
		strings.Contains(string(raw), "later-key-fixture") || !strings.Contains(string(raw), `"added":`) {
		t.Fatalf("could not add the first key later: %v: %s", err, raw)
	}
	var added APIKeyConfigView
	if json.Unmarshal(raw, &added) != nil || added.PoolHerdrEnabled == nil || *added.PoolHerdrEnabled || added.Added == nil || added.Added.AllowHerdr || added.Added.PoolMode != "pool" {
		t.Fatalf("new key did not follow the saved zero-member Pool preference: %s", raw)
	}
	if err := os.WriteFile(filepath.Join(p.ConfigDir, hindroute.ProvidersFile), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err = cmd("", "providers")
	var fallback struct {
		Providers []hindroute.APIProvider `json:"providers"`
		Warning   string                  `json:"warning"`
	}
	if err != nil || json.Unmarshal(raw, &fallback) != nil || fallback.Warning == "" ||
		len(fallback.Providers) != 1 || fallback.Providers[0].ID != hindroute.GoogleAIStudioID {
		t.Fatalf("provider discovery must retain Google AI Studio and report the malformed custom manifest: %v: %s", err, raw)
	}
}

func TestAPIKeysSetAndRemoveProvider(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	cmd := func(stdin string, args ...string) ([]byte, error) {
		c := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		c.Stdin = strings.NewReader(stdin)
		return c.CombinedOutput()
	}

	raw, err := cmd("secret-one-123456", "add-provider", "--label=Original Provider", "--base-url=https://old.example.test/v1/", "--stdin")
	if err != nil {
		t.Fatalf("add-provider: %v: %s", err, raw)
	}
	var created struct {
		Provider hindroute.APIProvider `json:"provider"`
		Config   APIKeyConfigView      `json:"config"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode add-provider: %v", err)
	}
	pid := created.Provider.ID
	if _, err := cmd("secret-two-123456", pid, "add", "--stdin", "--label=Custom Label"); err != nil {
		t.Fatalf("add second key: %v", err)
	}
	if _, err := cmd("", "add-provider", "--label=Other Provider", "--base-url=https://other.example.test/v1"); err != nil {
		t.Fatalf("add second provider: %v", err)
	}

	// Seed a cached model catalog and a Hindsight priority entry for this provider.
	if err := saveRegisteredProviderCatalog(p, registeredAPIKeyProviderFrom(created.Provider), []ModelInfoSnap{{ID: pid + "/m1", Name: "M1"}}); err != nil {
		t.Fatal(err)
	}
	if err := saveRouterPriority(p.ConfigDir, hindroute.Priority{
		Revision: 3,
		Entries: []hindroute.Entry{
			{ID: "e1", Provider: pid, Model: "m1", Enabled: true},
			{ID: "e2", Provider: "openrouter", Model: "openai/gpt-4o-mini", Enabled: true},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Verify providers capability & editable flags.
	raw, err = cmd("", "providers")
	if err != nil {
		t.Fatalf("providers: %v: %s", err, raw)
	}
	var listed struct {
		SupportsProviderEdit bool `json:"supports_provider_edit"`
		Providers            []struct {
			ID       string `json:"id"`
			Label    string `json:"label"`
			BaseURL  string `json:"base_url"`
			Editable bool   `json:"editable"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil || !listed.SupportsProviderEdit {
		t.Fatalf("providers missing supports_provider_edit: %v: %s", err, raw)
	}
	for _, pr := range listed.Providers {
		if pr.ID == hindroute.GoogleAIStudioID && pr.Editable {
			t.Fatal("google-ai-studio must not be editable")
		}
		if pr.ID == pid && !pr.Editable {
			t.Fatal("custom provider must be editable")
		}
	}

	// Validation errors.
	for _, badArgs := range [][]string{
		{"set-provider"},
		{"set-provider", pid},
		{"set-provider", pid, "--label=   "},
		{"set-provider", pid, "--base-url=ftp://invalid.test"},
		{"set-provider", "google-ai-studio", "--label=Nope"},
		{"set-provider", "openrouter", "--label=Nope"},
		{"set-provider", "custom-does-not-exist", "--label=Nope"},
		{"remove-provider"},
		{"remove-provider", "google-ai-studio"},
		{"remove-provider", "openrouter"},
		{"remove-provider", "custom-does-not-exist"},
	} {
		if out, err := cmd("", badArgs...); err == nil {
			t.Fatalf("expected error for %v, got: %s", badArgs, out)
		}
	}

	// Rename & change base URL.
	raw, err = cmd("", "set-provider", pid, "--label=Renamed Provider", "--base-url=https://new.example.test/v2/")
	if err != nil {
		t.Fatalf("set-provider: %v: %s", err, raw)
	}
	if strings.Contains(string(raw), "secret-one-123456") || strings.Contains(string(raw), "secret-two-123456") {
		t.Fatal("set-provider leaked API key")
	}
	var updated struct {
		Provider hindroute.APIProvider `json:"provider"`
		Config   APIKeyConfigView      `json:"config"`
	}
	if err := json.Unmarshal(raw, &updated); err != nil {
		t.Fatalf("decode set-provider: %v", err)
	}
	if updated.Provider.Label != "Renamed Provider" || updated.Provider.BaseURL != "https://new.example.test/v2" {
		t.Fatalf("unexpected updated provider: %+v", updated.Provider)
	}
	if len(updated.Config.Keys) != 2 || updated.Config.Keys[0].Label != "Renamed Provider 1" || updated.Config.Keys[1].Label != "Custom Label" {
		t.Fatalf("expected default key label updated and custom label preserved: %+v", updated.Config.Keys)
	}
	if _, err := os.Stat(registeredProviderCatalogPath(p, pid)); !os.IsNotExist(err) {
		t.Fatalf("expected stale model catalog cache to be removed on base URL change, err=%v", err)
	}

	// Remove provider cleans manifest, keys file, catalog cache, and Hindsight priority entries.
	if err := saveRegisteredProviderCatalog(p, registeredAPIKeyProviderFrom(updated.Provider), []ModelInfoSnap{{ID: pid + "/m2", Name: "M2"}}); err != nil {
		t.Fatal(err)
	}
	raw, err = cmd("", "remove-provider", pid)
	if err != nil {
		t.Fatalf("remove-provider: %v: %s", err, raw)
	}
	if !strings.Contains(string(raw), pid) {
		t.Fatalf("remove-provider output missing ID: %s", raw)
	}
	if _, err := os.Stat(filepath.Join(p.ConfigDir, pid+".json")); !os.IsNotExist(err) {
		t.Fatalf("expected key file to be removed, err=%v", err)
	}
	if _, err := os.Stat(registeredProviderCatalogPath(p, pid)); !os.IsNotExist(err) {
		t.Fatalf("expected catalog cache to be removed, err=%v", err)
	}
	providers, err := hindroute.Providers(p.ConfigDir)
	if err != nil || len(providers) != 1 || providers[0].Label != "Other Provider" {
		t.Fatalf("expected only Other Provider to remain: providers=%+v err=%v", providers, err)
	}
	prio, present, err := hindroute.ReadPriority(p.ConfigDir)
	if err != nil || !present || prio.Revision != 4 || len(prio.Entries) != 1 || prio.Entries[0].Provider != "openrouter" {
		t.Fatalf("expected priority entry for removed provider to be pruned: prio=%+v present=%v err=%v", prio, present, err)
	}
}

func TestManualAPIModelsSurviveAndMergeRouterCatalog(t *testing.T) {
	p := routerTestPaths(t)
	if err := addManualAPIModel(p, "google-ai-studio", "gemini/custom:latest"); err != nil {
		t.Fatal(err)
	}
	models := loadManualAPIModels(p, "google-ai-studio")
	if len(models) != 1 || models[0].ID != "gemini/custom:latest" {
		t.Fatalf("manual models=%+v", models)
	}
	providers, err := buildRouterCatalog(p, Registry{}, nil, hindroute.Priority{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range providers {
		if provider.ID == "google-ai-studio" {
			for _, model := range provider.Models {
				if model.ID == "gemini/custom:latest" {
					return
				}
			}
		}
	}
	t.Fatal("manual model missing from router catalog")
}
