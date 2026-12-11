package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"herdr-pool/internal/hindroute"
)

func TestRegisteredProviderStagesNamespacedOpenCodeModel(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir()}
	registration := `{"providers":[{"id":"fixture-api","label":"Fixture API","base_url":"https://api.example.test/v1","models":[{"id":"vendor/Model:manual","name":"Manual model"}]}]}`
	if err := os.WriteFile(filepath.Join(p.ConfigDir, hindroute.ProvidersFile), []byte(registration), 0600); err != nil {
		t.Fatal(err)
	}
	provider, err := registeredAPIKeyProvider(p, "fixture-api")
	if err != nil {
		t.Fatal(err)
	}
	wantID := "fixture-api/vendor/Model:manual"
	if got := workerAPIModelID(provider, wantID); got != "vendor/Model:manual" {
		t.Fatalf("worker model ID = %q, want raw upstream ID", got)
	}

	dir := t.TempDir()
	profile := filepath.Join(dir, "profile")
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, "opencode.json"), []byte(`{"model":"opencode/old","providers":{"fixture-api":{"package":"@other/adapter","settings":{"apiKey":"{env:OPENAI_API_KEY}","baseURL":"https://wrong.example/v1","customOption":"wrong"}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	layout, err := buildOpencodeSandboxLayout(SandboxBuildCtx{
		RealHome: filepath.Join(dir, "home"), ProfileDir: profile,
		SessionDir: filepath.Join(dir, "session"), Model: wantID,
		OpencodeAPIProvider: provider,
		OpencodeAPIModel:    ModelInfoSnap{ID: wantID, Name: "Manual model"},
	})
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(dir, "session", "state", "opencode-cfg", "opencode.json")
	cfg, err := readJSONMapFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	providers := cfg["providers"].(map[string]any)
	entry := providers["fixture-api"].(map[string]any)
	if entry["package"] != "@opencode/ai/providers/openai-compatible" {
		t.Fatalf("provider package = %v", entry["package"])
	}
	settings := entry["settings"].(map[string]any)
	if !reflect.DeepEqual(settings, map[string]any{"baseURL": "https://api.example.test/v1", "apiKey": "{env:" + apiKeyEnvironmentName("fixture-api") + "}"}) {
		t.Fatalf("provider settings = %#v", settings)
	}
	models := entry["models"].(map[string]any)
	if _, ok := models["vendor/Model:manual"]; !ok {
		t.Fatalf("raw namespaced model missing from staged config: %#v", models)
	}
	if cfg["model"] != wantID {
		t.Fatalf("staged selected model = %v, want qualified model %q", cfg["model"], wantID)
	}
	if _, err := os.Stat(layout.StateDir); err != nil {
		t.Fatal(err)
	}
	var sessionCall []string
	call := func(_ context.Context, args ...string) ([]byte, error) {
		sessionCall = append(sessionCall, args...)
		if args[0] == "GET" {
			return []byte(`{"data":[{"providerID":"fixture-api","id":"vendor/Model:manual","enabled":true}]}`), nil
		}
		return []byte(`{"data":{"id":"ses_fixture","model":{"providerID":"fixture-api","id":"vendor/Model:manual"}}}`), nil
	}
	if _, err := prepareOpencodeSession(context.Background(), call, dir, wantID, "", ""); err != nil {
		t.Fatal(err)
	}
	var request map[string]any
	if err := json.Unmarshal([]byte(sessionCall[len(sessionCall)-1]), &request); err != nil {
		t.Fatal(err)
	}
	model := request["model"].(map[string]any)
	if !reflect.DeepEqual(model, map[string]any{"providerID": "fixture-api", "id": "vendor/Model:manual"}) {
		t.Fatalf("session model ref = %#v", model)
	}
}

func TestRegisteredProviderSessionCatalogUsesQualifiedRawModelID(t *testing.T) {
	provider := apiKeyProvider{ID: "fixture-api", Label: "Fixture API", OpenCode: true, Models: []hindroute.Model{{ID: "vendor/Model:manual", Name: "Manual model"}}}
	models := opencodeAPIModelCatalog(Paths{}, provider)
	if len(models) != 1 || models[0].ID != "fixture-api/vendor/Model:manual" || models[0].Name != "Manual model" {
		t.Fatalf("OpenCode session catalog models = %+v", models)
	}
	if raw := workerAPIModelID(provider, models[0].ID); raw != "vendor/Model:manual" {
		t.Fatalf("qualified model did not parse back to raw ID: %q", raw)
	}
}

func TestRegisteredProviderSupportsSharedAndPerKeyModels(t *testing.T) {
	const providerID = "fixture-api"
	const modelA = providerID + "/vendor/A:manual"
	const modelB = providerID + "/vendor/B:manual"
	provider := apiKeyProvider{ID: providerID, Label: "Fixture API", Prefix: "api-fixture-api", OpenCode: true}
	reg := Registry{}
	reg.setOpenCodeAPIAccounts(provider, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{
		{ID: "api-fixture-api-1", APIKey: "one", EnabledModels: []string{modelA}},
		{ID: "api-fixture-api-2", APIKey: "two", EnabledModels: []string{modelB}},
	}})
	if reg.sharesAPIModels(providerID) {
		t.Fatal("custom provider ignored per-key model selection")
	}
	space := SpacePolicy{}
	if err := reg.setSpaceAPIModelSharing(&space, providerID+"=shared"); err != nil {
		t.Fatal(err)
	}
	if !reg.sharesAPIModelsInSpace(space, providerID) {
		t.Fatal("custom provider Space sharing override was not applied")
	}
	if err := reg.setSpaceAPIModelSharing(&space, providerID+"=separate"); err != nil {
		t.Fatal(err)
	}
	if reg.sharesAPIModelsInSpace(space, providerID) {
		t.Fatal("custom provider Space per-key override was not applied")
	}
}

func TestRegisteredProviderKeyLookupUsesExactAccountID(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir()}
	registration := `{"providers":[{"id":"foo","label":"Foo","base_url":"https://foo.example/v1","models":[]},{"id":"foo-1","label":"Foo 1","base_url":"https://foo1.example/v1","models":[]}]}`
	if err := os.WriteFile(filepath.Join(p.ConfigDir, hindroute.ProvidersFile), []byte(registration), 0600); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"foo.json":   `{"keys":[{"id":"api-foo-1","api_key":"foo-secret","enabled":true}]}`,
		"foo-1.json": `{"keys":[{"id":"api-foo-1-2","api_key":"foo-one-secret","enabled":true}]}`,
	} {
		if err := os.WriteFile(filepath.Join(p.ConfigDir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	assertLookup := func() {
		t.Helper()
		reg, err := loadRegistry(p)
		if err != nil {
			t.Fatal(err)
		}
		provider, cfg, index, found, err := findAPIKeyAccount(p, reg, "api-foo-1-2")
		if err != nil || !found || len(cfg.Keys) != 1 || provider.ID != "foo-1" || cfg.Keys[index].APIKey != "foo-one-secret" {
			t.Fatalf("provider=%q key found=%t err=%v", provider.ID, found, err)
		}
	}
	assertLookup()
	routerTestFile(t, filepath.Join(p.ConfigDir, "foo.json"), "{")
	assertLookup()
}

func TestRegisteredProviderCatalogAndProxyAreIndependentFromHerdrFlag(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir(), VaultsDir: t.TempDir()}
	p.RegistryFile = filepath.Join(p.ConfigDir, "registry.json")
	registration := `{"providers":[{"id":"fixture-api","label":"Fixture API","base_url":"https://api.example.test/v1","reasoning_format":"openai","models":[{"id":"vendor/Model:manual","name":"Manual model","reasoning_levels":["low"]}]}]}`
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile), registration)
	routerTestFile(t, filepath.Join(p.ConfigDir, "fixture-api.json"), `{"keys":[{"id":"api-fixture-api-1","api_key":"fixture-secret","proxy_id":"proxy-1","enabled":true,"allow_herdr":false,"enabled_models":["fixture-api/vendor/Model:manual"],"note":"personal"}]}`)
	routerTestFile(t, p.RouterSettingsFile(), `{"enable_opencode_go":false,"enable_opencode_zen":false,"enable_openrouter":false}`)
	reg := Registry{Proxies: []ProxyEntry{{ID: "proxy-1", URL: "socks5h://127.0.0.1:8080", Host: "127.0.0.1", Port: 8080}}}
	routerTestFile(t, p.RegistryFile, `{"proxies":[{"id":"proxy-1","url":"socks5h://127.0.0.1:8080","host":"127.0.0.1","port":8080}],"accounts":[]}`)
	var err error
	reg, err = loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.OpenCodeAPIAccounts) != 1 || reg.OpenCodeAPIAccounts[0].AllowHerdr || reg.OpenCodeAPIAccounts[0].ProxyID != "proxy-1" {
		t.Fatalf("custom Herdr account state = %+v", reg.OpenCodeAPIAccounts)
	}
	priority := hindroute.Priority{Revision: 1, Entries: []hindroute.Entry{{ID: "manual", Provider: "fixture-api", Model: "vendor/Model:manual", Enabled: true}}}
	providers, err := buildRouterCatalog(p, reg, map[string]string{}, priority, nil)
	if err != nil {
		t.Fatal(err)
	}
	var found *routerModelProvider
	for i := range providers {
		if providers[i].ID == "fixture-api" {
			found = &providers[i]
		}
	}
	if found == nil || !found.Available || len(found.Models) != 1 || found.Models[0].ID != "vendor/Model:manual" {
		t.Fatalf("custom Hindsight catalog = %+v", providers)
	}
	keyCfg, err := loadAPIKeyConfig(p, reg.APIKeyProviders["fixture-api"], "")
	if err != nil || keyCfg.Keys[0].ProxyID != "proxy-1" || keyCfg.Keys[0].Note != "personal" {
		t.Fatalf("custom key fields were not retained: %+v, %v", keyCfg, err)
	}
}

func TestOAuthGoPlanStillRequiresQuotaForPaidModel(t *testing.T) {
	snap := AccountQuotaSnap{Harness: "opencode", PlanType: "go", Models: []ModelInfoSnap{{ID: "paid-model"}}}
	if got := extractUsableModelsForAccount("opencode", "oauth-1", snap, ResolvedSpacePolicy{}, false); len(got) != 0 {
		t.Fatalf("OAuth plan bypassed quota availability: %v", got)
	}
	snap.APIKeyAccount = true
	if got := extractUsableModelsForAccount("opencode", "api-1", snap, ResolvedSpacePolicy{}, false); !reflect.DeepEqual(got, []string{"opencode/paid-model"}) {
		t.Fatalf("API-key catalog unexpectedly required an OAuth quota: %v", got)
	}
}

func TestMalformedOptionalCustomInputsDoNotBlockBuiltInRuntime(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir(), VaultsDir: t.TempDir()}
	p.RegistryFile = filepath.Join(p.ConfigDir, "registry.json")
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile), `{"providers":[`)
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatalf("malformed optional manifest blocked Pool registry: %v", err)
	}
	if _, ok := reg.apiKeyProvider("openrouter"); !ok {
		t.Fatal("built-in provider registry missing after invalid custom manifest")
	}

	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile), `{"providers":[{"id":"fixture-api","label":"Fixture API","base_url":"https://api.example.test/v1","models":[{"id":"vendor/model"}]}]}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "fixture-api.json"), `{"keys":[`)
	reg, err = loadRegistry(p)
	if err != nil {
		t.Fatalf("malformed optional key file blocked Pool registry: %v", err)
	}
	providers, err := buildRouterCatalog(p, reg, map[string]string{}, hindroute.Priority{}, nil)
	if err != nil {
		t.Fatalf("malformed custom key file blocked Hindsight catalog: %v", err)
	}
	if len(providers) == 0 || providers[0].ID != "go" {
		t.Fatalf("built-in Hindsight sources missing: %+v", providers)
	}
}

func TestRegisteredProviderAPIKeyActionsKeepProviderFlagsAndNotes(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HERDR_POOL_CONFIG_DIR", configDir)
	t.Setenv("HERDR_POOL_DATA_DIR", dataDir)
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile), `{"providers":[{"id":"fixture-api","label":"Fixture API","base_url":"https://api.example.test/v1","models":[{"id":"vendor/Model:manual","name":"Manual model"}]}]}`)
	reg := defaultRegistry()
	reg.Proxies = []ProxyEntry{{ID: "proxy-1", Label: "Fixture proxy", URL: "socks5h://127.0.0.1:8080", Host: "127.0.0.1", Port: 8080}}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		return cmd.CombinedOutput()
	}
	raw, err := call("fixture-api", "add", "fixture-secret-value", "--proxy=proxy-1", "--label=Fixture")
	if err != nil {
		t.Fatalf("add custom key: %v: %s", err, raw)
	}
	var added APIKeyConfigView
	if err := json.Unmarshal(raw, &added); err != nil || added.Added == nil || added.Added.ProxyID != "proxy-1" {
		t.Fatalf("custom key add view=%+v err=%v", added, err)
	}
	id := added.Added.ID
	raw, err = call("fixture-api", "set", id, "--note=Personal note")
	if err != nil {
		t.Fatalf("set custom key note: %v: %s", err, raw)
	}
	var edited APIKeyConfigView
	if err := json.Unmarshal(raw, &edited); err != nil || len(edited.Keys) != 1 || edited.Keys[0].Note != "Personal note" || edited.Keys[0].Enabled != true {
		t.Fatalf("custom key note changed provider state: view=%+v err=%v", edited, err)
	}
	raw, err = call("account-set", id, "--allow-herdr=true")
	if err != nil {
		t.Fatalf("enable custom key for Herdr: %v: %s", err, raw)
	}
	var status PoolStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	for _, account := range status.Accounts {
		if account.ID == id {
			if !account.AllowHerdr || account.ProxyID != "proxy-1" {
				t.Fatalf("Herdr account flags/proxy = %+v", account)
			}
			return
		}
	}
	t.Fatalf("custom API key missing from status: %+v", status.Accounts)
}
