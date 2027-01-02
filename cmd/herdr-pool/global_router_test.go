package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/hindroute"
	"herdr-pool/internal/modelcards"
)

func globalRouterTestPaths(t *testing.T) Paths {
	t.Helper()
	configDir, dataDir := t.TempDir(), t.TempDir()
	p := commandCodePaths(configDir, dataDir)
	return p
}

func execCommandTest(t *testing.T, configDir, dataDir string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestGlobalRouterCLICommandHelper$", "--"}, args...)...)
	cmd.Env = append(os.Environ(),
		"HERDR_POOL_CONFIG_DIR="+configDir,
		"HERDR_POOL_DATA_DIR="+dataDir,
		"HERDR_POOL_TEST_GLOBAL_ROUTER_HELPER=1",
	)
	return cmd
}

func TestGlobalRouterConfigSavePolicyAndMasterToggle(t *testing.T) {
	p := globalRouterTestPaths(t)
	cfg, err := loadGlobalRouterConfig(p)
	if err != nil || cfg.Version != 1 || cfg.Revision != 0 || cfg.StrictJEV || len(cfg.Models) != 0 {
		t.Fatalf("default config = %+v, %v", cfg, err)
	}
	cfg.StrictJEV = true
	cfg.Models = []GlobalRouterModel{{
		ID: "virtual-one", Name: "Virtual One", Kind: "api_pool", Enabled: true,
		Strategy: "largest_first", Tier: "auto", Note: "keep this",
		CardModel: "openrouter/vendor/model", ReasoningLevels: []string{"high"},
		Routes: []GlobalRouterRoute{{Provider: "openrouter", Model: "vendor/model", Enabled: true}},
	}}
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p.GlobalRouterFile())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("config permissions = %v, %v", info, err)
	}
	loaded, err := loadGlobalRouterConfig(p)
	if err != nil || !loaded.StrictJEV || len(loaded.Models) != 1 || loaded.Models[0].Note != "keep this" {
		t.Fatalf("loaded = %+v, %v", loaded, err)
	}

	var revision int64 = loaded.Revision
	updated, err := updateGlobalRouterConfig(p, &revision, func(cfg *GlobalRouterConfig) error {
		idx := 0
		cfg.Models[idx].Enabled = false
		return nil
	})
	if err != nil || updated.Revision != revision+1 || updated.Models[0].Enabled {
		t.Fatalf("toggle update = %+v, %v", updated, err)
	}
	if _, err := updateGlobalRouterConfig(p, &revision, func(*GlobalRouterConfig) error { return nil }); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("stale revision accepted: %v", err)
	}
	still, err := loadGlobalRouterConfig(p)
	if err != nil || len(still.Models) != 1 || still.Models[0].Enabled || len(still.Models[0].Routes) != 1 {
		t.Fatalf("disabled model or routes were not preserved: %+v, %v", still, err)
	}

	invalid := []GlobalRouterModel{
		{ID: "Bad_ID", Name: "bad", Kind: "api_pool"},
		{ID: "ok-id", Name: "bad kind", Kind: "other"},
		{ID: "ok-id", Name: "bad strategy", Kind: "native", Strategy: "random"},
		{ID: "ok-id", Name: "bad route", Kind: "api_pool", Routes: []GlobalRouterRoute{{Provider: "openrouter", Model: "x", Harness: "codex"}}},
		{ID: "ok-id", Name: "bad native harness", Kind: "native", Routes: []GlobalRouterRoute{{Harness: "opencode", Model: "x"}}},
	}
	for _, model := range invalid {
		bad := GlobalRouterConfig{Version: 1, Models: []GlobalRouterModel{model}}
		if err := validateGlobalRouterConfig(&bad); err == nil {
			t.Fatalf("accepted invalid model %+v", model)
		}
	}
}

func globalRouterStrictFixture(t *testing.T) (Paths, Registry, PoolStatus, map[string]AccountQuotaSnap, ResolvedSpacePolicy) {
	t.Helper()
	p := globalRouterTestPaths(t)
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile), `{"providers":[
		{"id":"fixture-a","label":"Fixture A","base_url":"https://a.example/v1","reasoning_format":"openai","models":[{"id":"vendor/m","name":"A"}]},
		{"id":"fixture-b","label":"Fixture B","base_url":"https://b.example/v1","reasoning_format":"openrouter","models":[{"id":"vendor/m","name":"B"}]}
	]}`)
	providerA, _ := registeredAPIKeyProvider(p, "fixture-a")
	providerB, _ := registeredAPIKeyProvider(p, "fixture-b")
	cfgA := APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{
		ID: "api-fixture-a-1", APIKey: "key-a", Enabled: true, AllowHerdr: true, EnabledModels: []string{"fixture-a/vendor/m"},
	}}}
	cfgB := APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{
		ID: "api-fixture-b-1", APIKey: "key-b", Enabled: true, AllowHerdr: true, EnabledModels: []string{"fixture-b/vendor/m"},
	}}}
	if err := saveAPIKeyConfig(p, providerA, cfgA); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, providerB, cfgB); err != nil {
		t.Fatal(err)
	}
	if err := saveRegisteredProviderCatalog(p, providerA, []ModelInfoSnap{{
		ID: "fixture-a/vendor/m", Name: "A", ContextWindow: 128000, MaxOutputTokens: 16000,
		InputModalities: []string{"text", "image"}, ReasoningLevels: []string{"low", "high"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := saveRegisteredProviderCatalog(p, providerB, []ModelInfoSnap{{
		ID: "fixture-b/vendor/m", Name: "B", ContextWindow: 64000, MaxOutputTokens: 8000,
		InputModalities: []string{"text"}, ReasoningLevels: []string{"high", "max"},
	}}); err != nil {
		t.Fatal(err)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	ws := WorkspaceResolution{SpaceKey: filepath.Join(p.ConfigDir, "space"), explicitSpace: true}
	pol := defaultSpacePolicy("test")
	reg.Spaces[ws.SpaceKey] = pol
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	reg, err = loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	st := PoolStatus{
		Profiles: []ProfileInfo{{ID: "opencode/developer", Harness: "opencode", Name: "developer", Enabled: true}},
		Accounts: []AccountStatus{
			{ID: "api-fixture-a-1", Harness: "opencode", Provider: "fixture-a", AllowHerdr: true, Active: true},
			{ID: "api-fixture-b-1", Harness: "opencode", Provider: "fixture-b", AllowHerdr: true, Active: true},
		},
		Spaces: map[string]ResolvedSpacePolicy{},
	}
	snaps := map[string]AccountQuotaSnap{
		"api-fixture-a-1": {AccountID: "api-fixture-a-1", Harness: "opencode", Provider: "fixture-a", Status: "ok", APIKeyAccount: true,
			Models: []ModelInfoSnap{{ID: "fixture-a/vendor/m", IsFree: boolPtr(true), ContextWindow: 128000, MaxOutputTokens: 16000, InputModalities: []string{"text", "image"}, ReasoningLevels: []string{"low", "high"}}}},
		"api-fixture-b-1": {AccountID: "api-fixture-b-1", Harness: "opencode", Provider: "fixture-b", Status: "ok", APIKeyAccount: true,
			Models: []ModelInfoSnap{{ID: "fixture-b/vendor/m", IsFree: boolPtr(true), ContextWindow: 64000, MaxOutputTokens: 8000, InputModalities: []string{"text"}, ReasoningLevels: []string{"high", "max"}}}},
	}
	policy := resolveWorkspacePolicy(reg, st.Profiles, ws)
	return p, reg, st, snaps, policy
}

func TestGlobalRouterStrictJevVirtualModelCatalog(t *testing.T) {
	p, reg, st, snaps, policy := globalRouterStrictFixture(t)
	cfg := GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{{
		ID: "virtual-model", Name: "Virtual Model", Kind: "api_pool", Enabled: true, Tier: "auto", Note: "prefer this",
		CardModel: "openrouter/vendor/m",
		Routes: []GlobalRouterRoute{
			{Provider: "fixture-a", Model: "vendor/m", Enabled: true},
			{Provider: "fixture-b", Model: "vendor/m", Enabled: true},
		},
	}}}
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	cat := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	models := cat.ModelsByHarness["opencode"]
	if len(models) != 1 {
		t.Fatalf("strict opencode models = %+v, want only virtual", models)
	}
	m := models[0]
	if m.ID != "herdr-pool/virtual-model" || m.Note != "prefer this" || !m.Free {
		t.Fatalf("virtual model = %+v", m)
	}
	if strings.Join(m.ReasoningLevels, ",") != "high" {
		t.Fatalf("intersection reasoning levels = %v", m.ReasoningLevels)
	}
	facts := m.localFacts["high"]
	if facts.ctx != 64000 || facts.out != 8000 || facts.image != "0" {
		t.Fatalf("intersection facts = %+v", facts)
	}
	if m.CardCriteria["high"] == "" {
		t.Fatalf("card criteria missing from direct catalog build: %+v", m.CardCriteria)
	}

	// A disabled master hides the model even though routes and credentials remain.
	cfg.Models[0].Enabled = false
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	cat = buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	if len(cat.ModelsByHarness["opencode"]) != 0 {
		t.Fatalf("disabled master leaked into strict catalog: %+v", cat.ModelsByHarness)
	}

	// Re-enabling makes it available immediately; blocking one route narrows
	// the reported facts to the remaining healthy route.
	cfg.Models[0].Enabled = true
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	store := apipool.Store{DataDir: p.DataDir}
	if _, err := store.Observe("fixture-b", "api-fixture-b-1", "vendor/m", time.Now(), 429, nil); err != nil {
		t.Fatal(err)
	}
	cat = buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	models = cat.ModelsByHarness["opencode"]
	if len(models) != 1 || strings.Join(models[0].ReasoningLevels, ",") != "low,high" {
		t.Fatalf("blocked route still participated in capability intersection: %+v", models)
	}
	if facts := models[0].localFacts["high"]; facts.ctx != 128000 || facts.out != 16000 || facts.image != "1" {
		t.Fatalf("remaining route facts = %+v", facts)
	}

	// Strict off preserves the legacy per-account catalog.
	cfg.StrictJEV = false
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	cat = buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	legacy := cat.ModelsByHarness["opencode"]
	if len(legacy) != 2 || legacy[0].ID != "fixture-a/vendor/m" || legacy[1].ID != "fixture-b/vendor/m" {
		t.Fatalf("non-strict catalog changed: %+v", legacy)
	}
}

func TestGlobalRouterStrictJevNativeModelCatalog(t *testing.T) {
	p := globalRouterTestPaths(t)
	ws := WorkspaceResolution{SpaceKey: filepath.Join(p.ConfigDir, "space"), explicitSpace: true}
	reg := defaultRegistry()
	reg.paths = p
	reg.Accounts = []Account{{
		ID: "codex-1", Harness: "codex", Number: 1, Label: "Codex", AllowHerdr: true, ShowUsage: true,
	}}
	policy := ResolvedSpacePolicy{
		SpaceKey: ws.SpaceKey, JevAutoSelect: true, NetworkMode: NetModeHost,
		AllowedProfiles: []string{"codex/developer"}, AllowedAccounts: []string{"codex-1"},
	}
	st := PoolStatus{
		Profiles: []ProfileInfo{{ID: "codex/developer", Harness: "codex", Name: "developer", Enabled: true}},
		Accounts: []AccountStatus{{ID: "codex-1", Harness: "codex", AllowHerdr: true, Active: true}},
		Spaces:   map[string]ResolvedSpacePolicy{},
	}
	snaps := map[string]AccountQuotaSnap{
		"codex-1": {AccountID: "codex-1", Harness: "codex", Status: "ok", Models: []ModelInfoSnap{{ID: "gpt-5", Name: "GPT 5", ReasoningLevels: []string{"low", "high"}}}},
	}
	cfg := GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{{
		ID: "native-codex", Name: "Native Codex", Kind: "native", Enabled: true,
		Strategy: "largest_first", Note: "native note", ReasoningLevels: []string{"high"},
		Routes: []GlobalRouterRoute{{Harness: "codex", Model: "gpt-5", Enabled: true}},
	}}}
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	cat := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	models := cat.ModelsByHarness["codex"]
	if len(models) != 1 || models[0].ID != "gpt-5" || models[0].Note != "native note" || strings.Join(models[0].ReasoningLevels, ",") != "high" {
		t.Fatalf("native strict model = %+v", models)
	}
	cfg.Models[0].Enabled = false
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	cat = buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	if len(cat.ModelsByHarness["codex"]) != 0 {
		t.Fatalf("disabled native model leaked: %+v", cat.ModelsByHarness)
	}
}

func TestGlobalRouterCardModelFactsMatch(t *testing.T) {
	p, reg, st, snaps, policy := globalRouterStrictFixture(t)
	cfg := GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{{
		ID: "virtual-card", Name: "Virtual Card", Kind: "api_pool", Enabled: true, Tier: "auto",
		CardModel: "openrouter/vendor/m",
		Routes:    []GlobalRouterRoute{{Provider: "fixture-a", Model: "vendor/m", Enabled: true}},
	}}}
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	seed, err := json.Marshal(map[string]any{
		"version": 1,
		"active":  []modelcards.Route{{Harness: "opencode", Model: "openrouter/vendor/m", Levels: []string{"low"}}},
		"references": map[string]any{
			"openrouter/vendor/m": map[string]any{"checked": now, "hash": "h", "canonical": "vendor/m", "release": "2026-01-01", "tools": true},
		},
		"benchlm": map[string]any{"vendor/m@2026-01-01": map[string]any{"checked": now, "base": map[string]any{"code": map[string]any{"value": 88}}}},
		"aa":      map[string]any{}, "sources": map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	store := cardStore(p)
	if err := os.MkdirAll(store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.Dir, "cards.json"), seed, 0o600); err != nil {
		t.Fatal(err)
	}
	cat := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	attachModelCards(p, cat)
	models := cat.ModelsByHarness["opencode"]
	if len(models) != 1 || models[0].ID != "herdr-pool/virtual-card" {
		t.Fatalf("catalog = %+v", models)
	}
	criteria := models[0].CardCriteria
	if !strings.Contains(criteria["low"], "tools=1") || !strings.Contains(criteria["low"], "code=88") {
		t.Fatalf("card model facts not applied: %+v", criteria)
	}
}

func TestGlobalRouterCLICommandHelper(t *testing.T) {
	if os.Getenv("HERDR_POOL_TEST_GLOBAL_ROUTER_HELPER") != "1" {
		return
	}
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	cmdGlobalRouter(p, os.Args[3:])
	os.Exit(0)
}

func TestGlobalRouterCLIStatusAndMutations(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	run := func(args ...string) []byte {
		t.Helper()
		cmd := execCommandTest(t, configDir, dataDir, args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("global-router %v failed: %v: %s", args, err, out)
		}
		return out
	}
	decode := func(raw []byte) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("invalid CLI JSON: %v: %s", err, raw)
		}
		for _, key := range []string{"config", "model_status", "sources"} {
			if _, ok := out[key]; !ok {
				t.Fatalf("CLI JSON missing %q: %s", key, raw)
			}
		}
		sources := out["sources"].(map[string]any)
		if _, ok := sources["api_providers"].([]any); !ok {
			t.Fatalf("api_providers missing: %s", raw)
		}
		if _, ok := sources["native_harnesses"].([]any); !ok {
			t.Fatalf("native_harnesses missing: %s", raw)
		}
		return out
	}
	decode(run("status"))
	cfg := `{"version":1,"strict_jev":true,"models":[{"id":"vm","name":"Virtual","kind":"api_pool","enabled":true,"routes":[{"provider":"openrouter","model":"vendor/model","enabled":true}]}]}`
	status := decode(run("save", "--revision=0", "--config-json="+cfg))
	config := status["config"].(map[string]any)
	if config["revision"].(float64) != 1 || config["strict_jev"] != true {
		t.Fatalf("saved config = %#v", config)
	}
	status = decode(run("toggle", "--id=vm", "--enabled=false", "--revision=1"))
	models := status["config"].(map[string]any)["models"].([]any)
	if len(models) != 1 || models[0].(map[string]any)["enabled"] != false {
		t.Fatalf("toggled models = %#v", models)
	}
	status = decode(run("set-strict", "--enabled=false", "--revision=2"))
	if status["config"].(map[string]any)["strict_jev"] != false {
		t.Fatalf("strict not disabled: %#v", status["config"])
	}
	cmd := execCommandTest(t, configDir, dataDir, "save", "--revision=0", "--config-json="+cfg)
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("stale save accepted: %s", out)
	}
	status = decode(run("remove", "--id=vm", "--revision=3"))
	if len(status["config"].(map[string]any)["models"].([]any)) != 0 {
		t.Fatalf("remove failed: %#v", status["config"])
	}
}
