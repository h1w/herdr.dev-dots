package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
	"herdr-pool/internal/modelcards"
	"herdr-pool/shared/commandcode"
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
	if strings.Join(m.ReasoningLevels, ",") != "low,high,max" {
		t.Fatalf("union reasoning levels = %v, want [low high max]", m.ReasoningLevels)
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
		"codex-1": {
			AccountID: "codex-1", Harness: "codex", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 80}, Weekly: &QuotaBucketSnap{RemainingPercent: 90}}},
			Models: []ModelInfoSnap{{ID: "gpt-5", Name: "GPT 5", ReasoningLevels: []string{"low", "high"}}},
		},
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

func TestGlobalRouterNativeAgyEffortVariantsCatalogAndLaunch(t *testing.T) {
	p := globalRouterTestPaths(t)
	ws := WorkspaceResolution{SpaceKey: filepath.Join(p.ConfigDir, "space"), explicitSpace: true}
	reg := defaultRegistry()
	reg.paths = p
	reg.Accounts = []Account{{
		ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true, ShowUsage: true,
	}}
	policy := ResolvedSpacePolicy{
		SpaceKey: ws.SpaceKey, JevAutoSelect: true, NetworkMode: NetModeHost,
		AllowedProfiles:        []string{"agy/developer"},
		AllowedAccounts:        []string{"agy-1"},
		EffectiveEnabledModels: map[string][]string{"agy-1": {"other-model"}},
	}
	st := PoolStatus{
		Profiles: []ProfileInfo{{ID: "agy/developer", Harness: "agy", Name: "developer", Enabled: true}},
		Accounts: []AccountStatus{{ID: "agy-1", Harness: "agy", AllowHerdr: true, Active: true}},
		Spaces:   map[string]ResolvedSpacePolicy{},
	}
	snaps := map[string]AccountQuotaSnap{
		"agy-1": {
			AccountID: "agy-1", Harness: "agy", Status: "ok",
			Limits: AccountQuotaLimitsSnap{
				Primary:    &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 85}, Weekly: &QuotaBucketSnap{RemainingPercent: 90}},
				Gemini:     &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 85}, Weekly: &QuotaBucketSnap{RemainingPercent: 90}},
				ThirdParty: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 75}, Weekly: &QuotaBucketSnap{RemainingPercent: 80}},
			},
			Models: []ModelInfoSnap{
				{ID: "claude-sonnet-5-5-high", Name: "Claude Sonnet 5.5 High", ContextWindow: 200000, MaxOutputTokens: 16000},
				{ID: "claude-sonnet-5-5-medium", Name: "Claude Sonnet 5.5 Medium", ContextWindow: 200000, MaxOutputTokens: 16000},
				{ID: "claude-sonnet-5-5-low", Name: "Claude Sonnet 5.5 Low", ContextWindow: 200000, MaxOutputTokens: 16000},
			},
		},
	}
	cfg := GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{{
		ID: "claude-sonnet-5.5", Name: "Claude Sonnet 5.5", Kind: "native", Enabled: true,
		Strategy: StrategyLargestFirst,
		Routes: []GlobalRouterRoute{
			{Harness: "agy", Model: "claude-sonnet-5-5-high", Enabled: true},
			{Harness: "agy", Model: "claude-sonnet-5-5-low", Enabled: true},
			{Harness: "agy", Model: "claude-sonnet-5-5-medium", Enabled: true},
		},
	}}}
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}

	// Catalog exposes ONE unified model with efforts [low, medium, high].
	cat := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	agyModels := cat.ModelsByHarness["agy"]
	if len(agyModels) != 1 {
		t.Fatalf("expected 1 unified agy model, got %+v", agyModels)
	}
	if agyModels[0].ID != "claude-sonnet-5.5" || strings.Join(agyModels[0].ReasoningLevels, ",") != "low,medium,high" {
		t.Fatalf("unified agy model = %+v", agyModels[0])
	}

	// Launch resolution maps effort -> suffixed AGY model and clears effort flag.
	h, m, eff, rp, ok, err := resolveGlobalRouterNativeLaunch(p, "agy", "claude-sonnet-5.5", "medium", policy)
	if err != nil || !ok || h != "agy" || m != "claude-sonnet-5-5-medium" || eff != "" {
		t.Fatalf("resolve medium = (%q, %q, %q, ok=%v, err=%v)", h, m, eff, ok, err)
	}
	if rp.AccountStrategy != StrategyLargestFirst || rp.EffectiveEnabledModels != nil {
		t.Fatalf("resolved policy did not apply strategy / strict override: %+v", rp)
	}

	// No effort uses #1 enabled route in priority order (high).
	h, m, eff, _, ok, err = resolveGlobalRouterNativeLaunch(p, "", "claude-sonnet-5.5", "", policy)
	if err != nil || !ok || h != "agy" || m != "claude-sonnet-5-5-high" || eff != "" {
		t.Fatalf("resolve default = (%q, %q, %q, ok=%v, err=%v)", h, m, eff, ok, err)
	}

	// Out-of-range effort (xhigh) clamps cleanly to nearest enabled route (high).
	h, m, eff, _, ok, err = resolveGlobalRouterNativeLaunch(p, "agy", "claude-sonnet-5.5", "xhigh", policy)
	if err != nil || !ok || h != "agy" || m != "claude-sonnet-5-5-high" || eff != "" {
		t.Fatalf("resolve clamped xhigh = (%q, %q, %q, ok=%v, err=%v)", h, m, eff, ok, err)
	}

	// Disabling the low route removes it from catalog and clamps low -> medium.
	cfg.Models[0].Routes[1].Enabled = false
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	cat = buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	if len(cat.ModelsByHarness["agy"]) != 1 || strings.Join(cat.ModelsByHarness["agy"][0].ReasoningLevels, ",") != "medium,high" {
		t.Fatalf("after disabling low, agy catalog = %+v", cat.ModelsByHarness["agy"])
	}
	_, m, _, _, ok, err = resolveGlobalRouterNativeLaunch(p, "agy", "claude-sonnet-5.5", "low", policy)
	if err != nil || !ok || m != "claude-sonnet-5-5-medium" {
		t.Fatalf("clamped low after disable = (%q, ok=%v, err=%v)", m, ok, err)
	}

	// Disabled model rejects launch cleanly.
	cfg.Models[0].Enabled = false
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, _, err := resolveGlobalRouterNativeLaunch(p, "agy", "claude-sonnet-5.5", "high", policy); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected disabled error, got %v", err)
	}
}

func TestGlobalRouterNativeExcludesExhaustedQuotaGroupFromJEV(t *testing.T) {
	p := globalRouterTestPaths(t)
	reg := defaultRegistry()
	reg.paths = p
	reg.Accounts = []Account{{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true}}
	policy := ResolvedSpacePolicy{
		AllowedProfiles:         []string{"agy/developer"},
		AllowedAccounts:         []string{"agy-1"},
		MinQuotaPct:             1,
		EffectiveDisabledModels: map[string][]string{"agy-1": {"gemini-helium-low", "gemini-helium-medium", "gemini-helium-high"}},
	}
	st := PoolStatus{
		Profiles: []ProfileInfo{{ID: "agy/developer", Harness: "agy", Name: "developer", Enabled: true}},
		Accounts: []AccountStatus{{ID: "agy-1", Harness: "agy", AllowHerdr: true, Active: true}},
		Spaces:   map[string]ResolvedSpacePolicy{},
	}
	// Gemini quota is healthy (80%), but ThirdParty (Claude) weekly quota is 0%!
	snaps := map[string]AccountQuotaSnap{
		"agy-1": {
			AccountID: "agy-1", Harness: "agy", Status: "ok",
			Limits: AccountQuotaLimitsSnap{
				Primary:    &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 80}, Weekly: &QuotaBucketSnap{RemainingPercent: 80}},
				Gemini:     &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 80}, Weekly: &QuotaBucketSnap{RemainingPercent: 80}},
				ThirdParty: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 100}, Weekly: &QuotaBucketSnap{RemainingPercent: 0, ResetTime: "2027-01-05T08:00:00Z"}},
			},
			Models: []ModelInfoSnap{
				{ID: "claude-opus-5-5-high", Name: "Claude Opus 5.5 High"},
				{ID: "claude-sonnet-5-5-high", Name: "Claude Sonnet 5.5 High"},
				{ID: "gemini-helium-low", Name: "Gemini Helium Low"},
				{ID: "gemini-helium-medium", Name: "Gemini Helium Medium"},
				{ID: "gemini-helium-high", Name: "Gemini Helium High"},
			},
		},
	}
	cfg := GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{
		{
			ID: "claude-opus-5-5", Name: "Claude Opus 5.5", Kind: "native", Enabled: true,
			Routes: []GlobalRouterRoute{{Harness: "agy", Model: "claude-opus-5-5-high", Enabled: true}},
		},
		{
			ID: "claude-sonnet-5.5", Name: "Claude Sonnet 5.5", Kind: "native", Enabled: true,
			Routes: []GlobalRouterRoute{{Harness: "agy", Model: "claude-sonnet-5-5-high", Enabled: true}},
		},
		{
			ID: "gemini-4-helium", Name: "Gemini 4 Helium", Kind: "native", Enabled: true,
			Routes: []GlobalRouterRoute{
				{Harness: "agy", Model: "gemini-helium-low", Enabled: true},
				{Harness: "agy", Model: "gemini-helium-medium", Enabled: true},
				{Harness: "agy", Model: "gemini-helium-high", Enabled: true},
			},
		},
	}}
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	cat := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	models := cat.ModelsByHarness["agy"]
	if len(models) != 1 || models[0].ID != "gemini-4-helium" {
		t.Fatalf("expected only gemini-4-helium when Claude third_party weekly quota=0%%, got %+v", models)
	}
	// Launch resolution for gemini-4-helium also clears EffectiveDisabledModels in strict JEV mode.
	_, resolvedModel, _, resolvedPolicy, ok, err := resolveGlobalRouterNativeLaunch(p, "agy", "gemini-4-helium", "high", policy)
	if err != nil || !ok || resolvedModel != "gemini-helium-high" || resolvedPolicy.EffectiveDisabledModels != nil {
		t.Fatalf("resolve launch = model=%q ok=%v err=%v disabled=%v", resolvedModel, ok, err, resolvedPolicy.EffectiveDisabledModels)
	}
}

func TestGlobalRouterPerSpaceStrictOverrideForJEVAndManualOrchestrator(t *testing.T) {
	p, reg, st, snaps, policy := globalRouterStrictFixture(t)
	// Global StrictJEV = true with one virtual Global Router model ("model-gr").
	cfg := GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{{
		ID: "model-gr", Name: "Model GR", Kind: "api_pool", Enabled: true,
		Routes: []GlobalRouterRoute{{Provider: "fixture-a", Model: "vendor/m", Enabled: true}},
	}}}
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}

	// 1. Global Strict ON + Space inherit + JEV OFF (manual orchestrator): sees ONLY Global Router model.
	manualInherit := policy
	manualInherit.JevAutoSelect = false
	manualInherit.StrictGlobalRouter = "inherit"
	cat := buildOrchestratorCatalog(reg, st, snaps, manualInherit, "", "", nil, nil)
	if len(cat.ModelsByHarness["opencode"]) != 1 || cat.ModelsByHarness["opencode"][0].ID != "herdr-pool/model-gr" {
		t.Fatalf("inherit strict (JEV off) should expose only Global Router model, got %+v", cat.ModelsByHarness["opencode"])
	}

	// 2. Global Strict ON + Space override OFF: falls back to legacy per-account models (NOT herdr-pool/model-gr).
	spaceOff := policy
	spaceOff.JevAutoSelect = false
	spaceOff.StrictGlobalRouter = "false"
	catOff := buildOrchestratorCatalog(reg, st, snaps, spaceOff, "", "", nil, nil)
	for _, m := range catOff.ModelsByHarness["opencode"] {
		if m.ID == "herdr-pool/model-gr" {
			t.Fatalf("Space strict=false leaked Global Router virtual model: %+v", catOff.ModelsByHarness["opencode"])
		}
	}
	if len(catOff.ModelsByHarness["opencode"]) == 0 {
		t.Fatalf("Space strict=false expected legacy opencode models, got empty catalog")
	}

	// 3. Global Strict OFF + Space override ON: enforces Global Router strictly for this Space alone!
	cfg.StrictJEV = false
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	spaceOn := policy
	spaceOn.JevAutoSelect = true
	spaceOn.StrictGlobalRouter = "true"
	catOn := buildOrchestratorCatalog(reg, st, snaps, spaceOn, "", "", nil, nil)
	if len(catOn.ModelsByHarness["opencode"]) != 1 || catOn.ModelsByHarness["opencode"][0].ID != "herdr-pool/model-gr" {
		t.Fatalf("Space strict=true (with global strict=false) should expose only Global Router model, got %+v", catOn.ModelsByHarness["opencode"])
	}

	// 4. SpacePolicy persistence & override detection via resolveSpacePolicyExact.
	reg.Spaces = map[string]SpacePolicy{
		"id:space-off": {StrictGlobalRouter: "false", UseDefaultProfiles: true, UseDefaultAccounts: true},
	}
	if !spacePolicyHasOverrides(reg.Spaces["id:space-off"]) {
		t.Fatal("expected strict_global_router=false to count as a Space policy override")
	}
	resolved := resolveWorkspacePolicy(reg, st.Profiles, WorkspaceResolution{SpaceKey: "/tmp/space-off", SpaceID: "space-off", explicitSpace: true})
	if resolved.StrictGlobalRouter != "false" {
		t.Fatalf("resolved StrictGlobalRouter = %q, want false", resolved.StrictGlobalRouter)
	}
}

func TestGlobalRouterSpacePolicyOverridesModelInfoScopeAndMissingCatalog(t *testing.T) {
	p, reg, st, snaps, policy := globalRouterStrictFixture(t)
	cfg := GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{
		{
			ID: "model-on", Name: "Model On", Kind: "api_pool", Enabled: true,
			Routes: []GlobalRouterRoute{
				{Provider: "fixture-a", Model: "vendor/m", Enabled: true},
				{Provider: "fixture-b", Model: "vendor/removed-model", Enabled: true},
			},
		},
		{
			ID: "model-off", Name: "Model Off", Kind: "api_pool", Enabled: false,
			Routes: []GlobalRouterRoute{{Provider: "fixture-b", Model: "vendor/m", Enabled: true}},
		},
	}}
	if err := saveGlobalRouterConfig(p, cfg); err != nil {
		t.Fatal(err)
	}

	// Per-Space override disables model-on and enables model-off in this Space.
	spacePol := policy
	spacePol.EffectiveGlobalRouterOverrides = map[string]bool{
		"model-on":  false,
		"model-off": true,
	}
	cat := buildOrchestratorCatalog(reg, st, snaps, spacePol, "", "", nil, nil)
	if len(cat.ModelsByHarness["opencode"]) != 1 || cat.ModelsByHarness["opencode"][0].ID != "herdr-pool/model-off" {
		t.Fatalf("space override catalog = %+v, want only herdr-pool/model-off", cat.ModelsByHarness["opencode"])
	}

	// Status detects missing route ("vendor/removed-model" not in fixture-b catalog).
	ws := WorkspaceResolution{SpaceKey: policy.SpaceKey, explicitSpace: true}
	status, err := buildGlobalRouterStatus(p, ws)
	if err != nil {
		t.Fatal(err)
	}
	ms := status.ModelStatus["model-on"]
	if ms.MissingRoutes != 1 || len(ms.RouteStatus) != 2 || ms.RouteStatus[0].Missing || !ms.RouteStatus[1].Missing {
		t.Fatalf("expected 1 missing route in status, got %+v", ms)
	}

	// Model Info card discovery in Strict JEV mode scopes strictly to Global Router models
	// (including models enabled via Space overrides), ignoring unrelated legacy models.
	reg.Spaces[policy.SpaceKey] = SpacePolicy{
		Label:                      "override-space",
		UseDefaultProfiles:         true,
		UseDefaultAccounts:         true,
		GlobalRouterModelOverrides: map[string]bool{"model-off": true},
	}
	cardRoutes, strict := globalRouterCardRoutes(p, reg, st, snaps, policy)
	if !strict || len(cardRoutes) != 2 {
		t.Fatalf("strict globalRouterCardRoutes = %+v strict=%v, want 2 routes", cardRoutes, strict)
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

func TestGlobalRouterProtocolValidationAllowsCoveredProviders(t *testing.T) {
	valid := []GlobalRouterModel{
		{ID: "openai-mix", Name: "OpenAI mix", Kind: "api_pool", Strategy: StrategySmallestFirst, Routes: []GlobalRouterRoute{
			{Provider: "go", Model: "vendor/m", Enabled: true},
			{Provider: "zen", Model: "vendor/m", Enabled: true},
			{Provider: "openrouter", Model: "vendor/m", Enabled: true},
			{Provider: "fixture-a", Model: "vendor/m", Enabled: true},
		}},
		{ID: "openai-with-commandcode-zcode", Name: "Mixed Chat", Kind: "api_pool", Strategy: StrategySmallestFirst, Routes: []GlobalRouterRoute{
			{Provider: "go", Model: "deepseek-v4.1-flash", Enabled: true},
			{Provider: "commandcode", Model: "deepseek/deepseek-v4.1-flash", Enabled: true},
			{Provider: "zcode", Model: "GLM-5.3", Enabled: true},
			{Provider: "fixture-a", Model: "deepseek/deepseek-v4.1-flash-1214", Enabled: true},
		}},
		{ID: "google-only", Name: "Google", Kind: "api_pool", Routes: []GlobalRouterRoute{{Provider: googleStudioKeys.ID, Model: "gemini-2.5-flash", Enabled: true}}},
		{ID: "zcode-only", Name: "ZCode", Kind: "api_pool", Routes: []GlobalRouterRoute{{Provider: "zcode", Model: "GLM-5.3", Enabled: true}}},
		{ID: "commandcode-only", Name: "Command Code", Kind: "api_pool", Routes: []GlobalRouterRoute{{Provider: "commandcode", Model: "vendor/model", Enabled: true}}},
		{ID: "commandcode-claude-only", Name: "Command Code Claude", Kind: "api_pool", Routes: []GlobalRouterRoute{{Provider: "commandcode", Model: "claude-sonnet-5-5", Enabled: true}}},
	}
	for _, model := range valid {
		cfg := GlobalRouterConfig{Version: 1, Models: []GlobalRouterModel{model}}
		if err := validateGlobalRouterConfig(&cfg); err != nil {
			t.Fatalf("valid model %s rejected: %v", model.ID, err)
		}
	}
	if got := globalRouterModelProtocol(valid[1]); got != globalRouterProtocolOpenAI {
		t.Fatalf("mixed go+commandcode+zcode protocol = %s, want %s", got, globalRouterProtocolOpenAI)
	}
	if got := globalRouterModelProtocol(valid[3]); got != globalRouterProtocolAnthropic {
		t.Fatalf("pure zcode protocol = %s, want %s", got, globalRouterProtocolAnthropic)
	}
	if got := globalRouterModelProtocol(valid[4]); got != globalRouterProtocolAnthropic {
		t.Fatalf("pure commandcode protocol = %s, want %s", got, globalRouterProtocolAnthropic)
	}

	mixed := []GlobalRouterModel{
		{ID: "google-mixed", Name: "Google mixed", Kind: "api_pool", Routes: []GlobalRouterRoute{
			{Provider: googleStudioKeys.ID, Model: "gemini-2.5-flash", Enabled: true},
			{Provider: "openrouter", Model: "vendor/m", Enabled: true},
		}},
		{ID: "google-mixed-zcode", Name: "Google mixed zcode", Kind: "api_pool", Routes: []GlobalRouterRoute{
			{Provider: "zcode", Model: "GLM-5.3", Enabled: true},
			{Provider: googleStudioKeys.ID, Model: "gemini-2.5-flash", Enabled: true},
		}},
		{ID: "commandcode-claude-mixed", Name: "Command Code Claude mixed", Kind: "api_pool", Routes: []GlobalRouterRoute{
			{Provider: "commandcode", Model: "claude-sonnet-5-5", Enabled: true},
			{Provider: "openrouter", Model: "anthropic/claude-sonnet-5-5", Enabled: true},
		}},
	}
	for _, model := range mixed {
		cfg := GlobalRouterConfig{Version: 1, Models: []GlobalRouterModel{model}}
		err := validateGlobalRouterConfig(&cfg)
		if err == nil {
			t.Fatalf("mixed protocol model %s accepted", model.ID)
		}
		if strings.Contains(model.ID, "google") {
			if !strings.Contains(err.Error(), "gai-*") || !strings.Contains(err.Error(), "auto-rotate") {
				t.Fatalf("google mixing error lacks auto-rotate guidance: %v", err)
			}
		}
	}
}

func setupGlobalRouterGoogleFixture(t *testing.T) (Paths, Registry, ResolvedSpacePolicy) {
	t.Helper()
	p := globalRouterTestPaths(t)
	if err := saveWorkerAPICatalog(p, googleStudioKeys, []ModelInfoSnap{{
		ID: "google/gemini-2.5-flash", Name: "Gemini 2.5 Flash",
		ContextWindow: 1000000, MaxOutputTokens: 8192, ReasoningLevels: []string{"high"},
	}}); err != nil {
		t.Fatal(err)
	}
	cfg := APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{
		{ID: "gai-1", Label: "Google One", APIKey: "google-secret-1", Enabled: true, AllowHerdr: false, ManualOnly: true, PoolMode: "off", EnabledModels: []string{"google/other"}, QuotaProject: "project-a"},
		{ID: "gai-2", Label: "Google Two", APIKey: "google-secret-2", Enabled: false, AllowHerdr: true, EnabledModels: []string{}, QuotaProject: "project-b"},
		{ID: "gai-off", Label: "Google Off", APIKey: "google-secret-off", Enabled: false, AllowHerdr: false, PoolMode: "off"},
	}}
	if err := saveAPIKeyConfig(p, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	reg := defaultRegistry()
	reg.Spaces = map[string]SpacePolicy{}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	return p, reg, policy
}

func TestGlobalRouterGoogleSourceReadinessAndLegacyFlags(t *testing.T) {
	p, reg, policy := setupGlobalRouterGoogleFixture(t)
	model := GlobalRouterModel{
		ID: "gemini-flash", Name: "Gemini Flash", Kind: "api_pool", Enabled: true, Strategy: StrategySmallestFirst,
		Routes: []GlobalRouterRoute{{Provider: googleStudioKeys.ID, Model: "gemini-2.5-flash", Enabled: true}},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	status, err := buildGlobalRouterStatus(p, ws)
	if err != nil {
		t.Fatal(err)
	}
	var googleSource *globalRouterAPIProviderSource
	for i := range status.Sources.APIProviders {
		if status.Sources.APIProviders[i].ID == googleStudioKeys.ID {
			googleSource = &status.Sources.APIProviders[i]
		}
	}
	if googleSource == nil || len(googleSource.Models) != 1 || googleSource.Models[0].ID != "gemini-2.5-flash" {
		t.Fatalf("google source = %+v", status.Sources.APIProviders)
	}
	if ms := status.ModelStatus[model.ID]; !ms.Ready || ms.HealthyRoutes != 1 {
		t.Fatalf("google model status = %+v", ms)
	}

	target, err := resolveGlobalRouterRouteTarget(p, reg, policy, model, model.Routes[0], 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(target.CredentialIDs) != 2 || !slicesContainsString(target.CredentialIDs, "gai-1") || !slicesContainsString(target.CredentialIDs, "gai-2") {
		t.Fatalf("google credentials ignored legacy flags/checkboxes incorrectly: %v", target.CredentialIDs)
	}
	if target.Credentials["gai-1"].project != "project-a" || target.Credentials["gai-2"].project != "project-b" {
		t.Fatalf("google quota_project missing from credentials: %+v", target.Credentials)
	}

	// Blocking both keys in geminiquota makes the route unavailable.
	store := geminiquota.Store{DataDir: p.DataDir}
	until := time.Now().Add(time.Hour)
	for _, id := range []string{"gai-1", "gai-2"} {
		project := target.Credentials[id].project
		if err := store.Observe(geminiquota.Key{ID: id, Project: project}, "gemini-2.5-flash", time.Now(), []geminiquota.Violation{{Window: "rpm", Limit: 5, Until: until}}); err != nil {
			t.Fatal(err)
		}
	}
	status, err = buildGlobalRouterStatus(p, ws)
	if err != nil {
		t.Fatal(err)
	}
	if ms := status.ModelStatus[model.ID]; ms.Ready || ms.HealthyRoutes != 0 {
		t.Fatalf("quota-blocked google model reported ready: %+v", ms)
	}

	// A Google routing pause also fails readiness closed.
	p2, _, _ := setupGlobalRouterGoogleFixture(t)
	if err := saveGlobalRouterConfig(p2, GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	if _, err := (geminiquota.Store{DataDir: p2.DataDir}).ObserveRoutingFailure("gemini-2.5-flash", time.Now(), []geminiquota.Key{{ID: "gai-1", Project: "project-a"}, {ID: "gai-2", Project: "project-b"}}); err != nil {
		t.Fatal(err)
	}
	status2, err := buildGlobalRouterStatus(p2, ws)
	if err != nil {
		t.Fatal(err)
	}
	if ms := status2.ModelStatus[model.ID]; ms.Ready {
		t.Fatalf("routing-paused google model reported ready: %+v", ms)
	}
}

func TestGlobalRouterGoogleGatewayIgnoresLegacyFlagsAndUsesQuotaProject(t *testing.T) {
	p, _, _ := setupGlobalRouterGoogleFixture(t)
	model := GlobalRouterModel{
		ID: "gemini-gateway", Name: "Gemini Gateway", Kind: "api_pool", Enabled: true,
		Routes: []GlobalRouterRoute{{Provider: googleStudioKeys.ID, Model: "gemini-2.5-flash", Enabled: true}},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var keys []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("x-goog-api-key"))
		first := len(keys) == 1
		mu.Unlock()
		if first {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.URL.Path != "/models/gemini-2.5-flash:generateContent" {
			t.Errorf("unexpected google upstream path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
	}))
	defer upstream.Close()
	oldBase := globalRouterGoogleUpstreamBase
	globalRouterGoogleUpstreamBase = upstream.URL
	defer func() { globalRouterGoogleUpstreamBase = oldBase }()
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	base, token, closeGateway, err := startGlobalRouterGoogleGateway(p, ws, model.ID, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()
	do := func(tok, path string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(`{"contents":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("x-goog-api-key", tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	if status, _ := do("wrong", "/models/gemini-2.5-flash:generateContent"); status != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d", status)
	}
	if status, _ := do(token, "/models/gemini-2.5-flash:generateContent"); status != http.StatusOK {
		t.Fatalf("gateway request status = %d", status)
	}
	mu.Lock()
	gotKeys := append([]string(nil), keys...)
	mu.Unlock()
	if len(gotKeys) != 2 || gotKeys[0] != "google-secret-1" || gotKeys[1] != "google-secret-2" {
		t.Fatalf("google gateway keys = %v, want both legacy-excluded keys", gotKeys)
	}
	state, err := (geminiquota.Store{DataDir: p.DataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	blocked := state.Blocked(geminiquota.Key{ID: "gai-1", Project: "project-a"}, "gemini-2.5-flash", time.Now())
	if blocked.Until.IsZero() {
		t.Fatal("google 429 was not recorded under the key's quota_project")
	}
}

func setupGlobalRouterZcodeAccounts(t *testing.T) (Paths, Registry, PoolStatus, ResolvedSpacePolicy) {
	t.Helper()
	p := globalRouterTestPaths(t)
	reg := defaultRegistry()
	reg.Spaces = map[string]SpacePolicy{}
	reg.Accounts = []Account{
		{ID: "zcode-1", Harness: "zcode", Number: 1, Label: "ZCode 1", AllowHerdr: true, ShowUsage: true, EnabledModels: []string{"GLM-4.5"}, ManualOnly: true},
		{ID: "zcode-2", Harness: "zcode", Number: 2, Label: "ZCode 2", AllowHerdr: false, ShowUsage: true, EnabledModels: []string{}},
	}
	for _, item := range []struct{ id, key string }{{"zcode-1", "zcode-key-1"}, {"zcode-2", "zcode-key-2"}} {
		cfg := `{"provider":{"zai":{"options":{"apiKey":"` + item.key + `"}}}}`
		if err := writeTextFileAtomic(filepath.Join(p.VaultPath(item.id), ".zcode", "cli", "config.json"), cfg, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	st := PoolStatus{Accounts: []AccountStatus{
		{ID: "zcode-1", Harness: "zcode", AllowHerdr: true, Active: true, ManualOnly: true},
		{ID: "zcode-2", Harness: "zcode", AllowHerdr: false, Active: true},
	}}
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	return p, reg, st, policy
}

func TestGlobalRouterZcodeReadinessStrategyAndLaunch(t *testing.T) {
	p, reg, st, policy := setupGlobalRouterZcodeAccounts(t)
	zcodeSnap := func(id string, pct int) AccountQuotaSnap {
		return AccountQuotaSnap{
			AccountID: id, Harness: "zcode", Provider: "zai-glm", Status: "ok", PlanType: "max",
			Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{
				FiveHour: &QuotaBucketSnap{RemainingPercent: pct},
				Weekly:   &QuotaBucketSnap{RemainingPercent: pct},
			}},
			Models: []ModelInfoSnap{{ID: "GLM-5.3", Name: "GLM-5.3", ReasoningLevels: []string{"low", "high", "max"}}},
		}
	}
	snaps := map[string]AccountQuotaSnap{"zcode-1": zcodeSnap("zcode-1", 25), "zcode-2": zcodeSnap("zcode-2", 85)}
	model := GlobalRouterModel{
		ID: "zcode-glm", Name: "ZCode GLM", Kind: "api_pool", Enabled: true, Strategy: StrategySmallestFirst,
		Routes: []GlobalRouterRoute{{Provider: "zcode", Model: "GLM-5.3", Enabled: true}},
	}
	apiSnapshot, _ := (apipool.Store{DataDir: p.DataDir}).Load()
	small, err := selectGlobalRouterAnthropicCandidate(p, reg, st, snaps, policy, model, nil, apiSnapshot, nil, time.Now())
	if err != nil || small.AccountID != "zcode-1" || small.StagedModel != "zcode/GLM-5.3" || small.ModelRaw != "GLM-5.3" {
		t.Fatalf("smallest_first zcode selection = %+v, %v", small, err)
	}
	model.Strategy = StrategyLargestFirst
	large, err := selectGlobalRouterAnthropicCandidate(p, reg, st, snaps, policy, model, nil, apiSnapshot, nil, time.Now())
	if err != nil || large.AccountID != "zcode-2" {
		t.Fatalf("largest_first zcode selection = %+v, %v", large, err)
	}

	// Strict catalog readiness uses account snapshots and quota health.
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	strict, ok := buildGlobalRouterStrictModels(reg, st, snaps, policy, "opencode", nil)
	if !ok || len(strict["opencode"]) != 1 || strict["opencode"][0].ID != "herdr-pool/zcode-glm" {
		t.Fatalf("zcode strict catalog = %+v, ok=%v", strict, ok)
	}
	exhausted := map[string]AccountQuotaSnap{}
	for id, snap := range snaps {
		snap.Limits.Primary = &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 0}, Weekly: &QuotaBucketSnap{RemainingPercent: 0}}
		exhausted[id] = snap
	}
	if strict, ok := buildGlobalRouterStrictModels(reg, st, exhausted, policy, "opencode", nil); !ok || len(strict["opencode"]) != 0 {
		t.Fatalf("quota-exhausted zcode model leaked into strict catalog: %+v ok=%v", strict, ok)
	}

	// Custom Space restrictions are still honored.
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	reg.Spaces[ws.SpaceKey] = SpacePolicy{Label: "restricted", UseDefaultAccounts: false, AllowedAccounts: []string{"zcode-2"}}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	reg2, _ := loadRegistry(p)
	policy2 := resolveWorkspacePolicy(reg2, nil, ws)
	model.Strategy = StrategySmallestFirst
	restricted, err := selectGlobalRouterAnthropicCandidate(p, reg2, st, snaps, policy2, model, nil, apiSnapshot, nil, time.Now())
	if err != nil || restricted.AccountID != "zcode-2" {
		t.Fatalf("custom Space restriction not honored: %+v, %v", restricted, err)
	}

	// Launching the ZCode gateway stages through the Anthropic protocol while
	// ignoring legacy AllowHerdr/model checkbox flags.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "zcode-key-1" && r.Header.Get("Authorization") != "Bearer zcode-key-1" {
			t.Errorf("unexpected zcode upstream request path=%s headers=%v", r.URL.Path, r.Header)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: ok\n\n"))
	}))
	defer upstream.Close()
	p3, reg3, st3, policy3 := setupGlobalRouterZcodeAccounts(t)
	_ = policy3
	_ = st3
	for _, id := range []string{"zcode-1", "zcode-2"} {
		if err := writeTextFileAtomic(filepath.Join(p3.VaultPath(id), ".zcode", "cli", "config.json"),
			`{"provider":{"zai":{"options":{"apiKey":"zcode-key-`+strings.TrimPrefix(id, "zcode-")+`","baseURL":"`+upstream.URL+`"}}}}`, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = reg3
	ws3 := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	runtime := &zcodeRuntime{models: map[string]ModelInfoSnap{
		"GLM-5.3": {ID: "zcode/GLM-5.3", Name: "GLM-5.3", ReasoningLevels: []string{"low", "high", "max"}},
	}}
	gatewayToken, closeGateway, err := startGlobalRouterZcodeGateway(p3, ws3, NetModeHost, "zcode-1", runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()
	req, _ := http.NewRequest(http.MethodPost, runtime.baseURL+"/messages", strings.NewReader(`{"model":"GLM-5.3","output_config":{"effort":"high"}}`))
	req.Header.Set("X-Api-Key", gatewayToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(raw) != "data: ok\n\n" {
		t.Fatalf("zcode global router gateway = %d %q", resp.StatusCode, raw)
	}
}

func TestGlobalRouterCommandCodeReadinessAndLaunch(t *testing.T) {
	p := globalRouterTestPaths(t)
	reg := defaultRegistry()
	reg.Spaces = map[string]SpacePolicy{}
	reg.Accounts = []Account{
		{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode", Number: 1, Label: "CC 1", AllowHerdr: false, ManualOnly: true, ShowUsage: true, EnabledModels: []string{"commandcode/other/model"}},
		{ID: "commandcode-2", Harness: "opencode", AuthProvider: "commandcode", Number: 2, Label: "CC 2", AllowHerdr: true, ShowUsage: true},
	}
	for _, id := range []string{"commandcode-1", "commandcode-2"} {
		if err := writeTextFileAtomic(filepath.Join(p.VaultPath(id), commandcode.AuthPath), "cc-key-"+strings.TrimSuffix(id, "-1")+strings.TrimPrefix(id, "commandcode-"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	st := PoolStatus{Accounts: []AccountStatus{
		{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode", AllowHerdr: false, Active: true, ManualOnly: true},
		{ID: "commandcode-2", Harness: "opencode", AuthProvider: "commandcode", AllowHerdr: true, Active: true},
	}}
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	ccSnap := func(id string) AccountQuotaSnap {
		return AccountQuotaSnap{AccountID: id, Harness: "opencode", Provider: "commandcode", Status: "ok",
			Models: []ModelInfoSnap{{ID: "commandcode/vendor/Model", Name: "Model", ReasoningLevels: []string{"low", "high"}, SupportedEndpoints: []string{commandcode.Chat}}}}
	}
	snaps := map[string]AccountQuotaSnap{"commandcode-1": ccSnap("commandcode-1"), "commandcode-2": ccSnap("commandcode-2")}
	model := GlobalRouterModel{
		ID: "cc-model", Name: "Command Code Model", Kind: "api_pool", Enabled: true, Strategy: StrategySmallestFirst,
		Routes: []GlobalRouterRoute{{Provider: "commandcode", Model: "vendor/Model", Enabled: true}},
	}
	apiSnapshot, _ := (apipool.Store{DataDir: p.DataDir}).Load()
	selection, err := selectGlobalRouterAnthropicCandidate(p, reg, st, snaps, policy, model, nil, apiSnapshot, nil, time.Now())
	if err != nil || selection.ProviderID != "commandcode" || selection.StagedModel != "commandcode/vendor/Model" || selection.AccountID == "" {
		t.Fatalf("commandcode selection = %+v, %v", selection, err)
	}
	if len(selection.Model.SupportedEndpoints) == 0 || selection.Model.SupportedEndpoints[0] != commandcode.Chat {
		t.Fatalf("commandcode runtime endpoints = %+v", selection.Model)
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	strict, ok := buildGlobalRouterStrictModels(reg, st, snaps, policy, "opencode", nil)
	if !ok || len(strict["opencode"]) != 1 || strict["opencode"][0].ID != "herdr-pool/cc-model" {
		t.Fatalf("commandcode strict catalog = %+v, ok=%v", strict, ok)
	}
	selection2, err := selectGlobalRouterAnthropicLaunch(p, ws, model, nil)
	if err != nil || selection2.ProviderID != "commandcode" || selection2.ModelRaw != "vendor/Model" {
		t.Logf("launch selection without live snapshots fell back: %+v, %v", selection2, err)
	}

	// Staged OpenCode config for the Command Code virtual route uses the
	// Anthropic/OpenAI-compatible provider with its private gateway token.
	runtime := &commandCodeRuntime{baseURL: "http://127.0.0.1:4321/v1", models: map[string]ModelInfoSnap{
		"vendor/Model": selection.Model,
	}}
	root := t.TempDir()
	profile := filepath.Join(root, "profile")
	if err := initOpencodeProfileDir(profile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, "opencode.json"), []byte(`{"model":"opencode/old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	layout, err := buildOpencodeSandboxLayout(SandboxBuildCtx{
		RealHome: filepath.Join(root, "home"), ProfileDir: profile, SessionDir: filepath.Join(root, "session"),
		VaultPath: p.VaultPath(selection.AccountID), BinPath: "/usr/bin/test",
		Model: selection.StagedModel, Effort: "low", CommandCode: runtime,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "session", "state", "opencode-cfg", "opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	staged := string(raw)
	if !strings.Contains(staged, `"commandcode"`) || !strings.Contains(staged, commandCodeTokenEnv) || !strings.Contains(staged, `"vendor/Model"`) {
		t.Fatalf("staged commandcode config = %s env=%v", staged, layout.ExtraEnv)
	}
}

func TestGlobalRouterSeedCLIAndSaveStrictDefault(t *testing.T) {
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
		return out
	}
	p := commandCodePaths(configDir, dataDir)
	if err := saveWorkerAPICatalog(p, googleStudioKeys, []ModelInfoSnap{{ID: "google/gemini-2.5-flash", Name: "Gemini Flash"}}); err != nil {
		t.Fatal(err)
	}
	if err := writeTextFileAtomic(filepath.Join(p.ConfigDir, hindroute.ProvidersFile), `{"providers":[{"id":"fixture-a","label":"Fixture A","base_url":"https://a.example/v1","models":[{"id":"vendor/shared","name":"Shared A"}]}]}`, 0o600); err != nil {
		t.Fatal(err)
	}
	providerA, err := registeredAPIKeyProvider(p, "fixture-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, providerA, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{ID: "api-fixture-a-1", APIKey: "key-a", Enabled: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, openRouterKeys, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{ID: "or-1", APIKey: "key-or", Enabled: true, EnabledModels: []string{"openrouter/vendor/shared"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, googleStudioKeys, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{ID: "gai-1", APIKey: "key-g", Enabled: true}}}); err != nil {
		t.Fatal(err)
	}
	reg := defaultRegistry()
	reg.Spaces = map[string]SpacePolicy{}
	reg.Accounts = []Account{
		{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OpenCode 1", AllowHerdr: true, ShowUsage: true,
			EnabledModels: []string{"opencode-go/vendor/shared", "opencode/vendor/shared"}},
		{ID: "zcode-1", Harness: "zcode", Number: 1, Label: "ZCode 1", AllowHerdr: true, ShowUsage: true, EnabledModels: []string{"GLM-5.3"}},
		{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode", Number: 1, Label: "CC 1", AllowHerdr: true, ShowUsage: true, EnabledModels: []string{"commandcode/vendor/cc"}},
		{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true, ShowUsage: true, EnabledModels: []string{"gemini-3-pro"}},
		{ID: "codex-1", Harness: "codex", Number: 1, Label: "Codex 1", AllowHerdr: true, ShowUsage: true, EnabledModels: []string{"gpt-5"}},
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}

	preview := decode(run("seed"))
	previewCfg := preview["config"].(map[string]any)
	if previewCfg["strict_jev"] != true {
		t.Fatalf("seed preview strict_jev = %#v", previewCfg["strict_jev"])
	}
	if _, err := os.Stat(p.GlobalRouterFile()); !os.IsNotExist(err) {
		t.Fatalf("seed preview wrote global-router.json: %v", err)
	}
	findModel := func(models []any, match func(map[string]any) bool) map[string]any {
		for _, raw := range models {
			m := raw.(map[string]any)
			if match(m) {
				return m
			}
		}
		return nil
	}
	models := previewCfg["models"].([]any)
	grouped := findModel(models, func(m map[string]any) bool {
		providers := map[string]bool{}
		for _, raw := range m["routes"].([]any) {
			route := raw.(map[string]any)
			if route["model"] == "vendor/shared" {
				providers[route["provider"].(string)] = true
			}
		}
		return providers["go"] && providers["zen"] && providers["openrouter"] && providers["fixture-a"]
	})
	if grouped == nil {
		t.Fatalf("seed did not group identical openai-compatible model IDs: %#v", models)
	}
	if grouped["strategy"] != StrategySmallestFirst || grouped["kind"] != "api_pool" {
		t.Fatalf("seed grouped model = %#v", grouped)
	}
	if findModel(models, func(m map[string]any) bool {
		for _, raw := range m["routes"].([]any) {
			r := raw.(map[string]any)
			if r["provider"] == googleStudioKeys.ID && r["model"] == "gemini-2.5-flash" {
				return true
			}
		}
		return false
	}) == nil {
		t.Fatalf("seed missing google-ai-studio model: %#v", models)
	}
	for _, want := range []struct{ key, value string }{{"zcode", "zcode"}, {"commandcode", "commandcode"}, {"agy", "agy"}, {"codex", "codex"}} {
		foundModel := findModel(models, func(m map[string]any) bool {
			for _, raw := range m["routes"].([]any) {
				r := raw.(map[string]any)
				if want.key == "zcode" && r["provider"] == "zcode" {
					return true
				}
				if want.key == "commandcode" && r["provider"] == "commandcode" {
					return true
				}
				if (want.key == "agy" || want.key == "codex") && m["kind"] == "native" && r["harness"] == want.key {
					return true
				}
			}
			return false
		})
		if foundModel == nil {
			t.Fatalf("seed missing %s route: %#v", want.value, models)
		}
	}

	applied := decode(run("seed", "--apply"))
	appliedCfg := applied["config"].(map[string]any)
	if appliedCfg["revision"].(float64) != 1 || appliedCfg["strict_jev"] != true {
		t.Fatalf("seed apply config = %#v", appliedCfg)
	}
	appliedModels := appliedCfg["models"].([]any)
	if len(appliedModels) != len(models) {
		t.Fatalf("seed apply model count = %d, want %d", len(appliedModels), len(models))
	}
	second := decode(run("seed", "--apply"))
	if got := len(second["config"].(map[string]any)["models"].([]any)); got != len(models) {
		t.Fatalf("seed apply duplicated models: %d vs %d", got, len(models))
	}

	// Saving a non-empty config without strict_jev defaults Strict JEV on,
	// while an explicit false is preserved.
	saved := decode(run("save", "--revision=2", "--config-json="+`{"version":1,"models":[{"id":"manual-one","name":"Manual","kind":"api_pool","enabled":true,"routes":[{"provider":"openrouter","model":"vendor/one","enabled":true}]}]}`))
	if saved["config"].(map[string]any)["strict_jev"] != true {
		t.Fatalf("save omitted strict_jev did not default true: %#v", saved["config"])
	}
	saved = decode(run("save", "--revision=3", "--config-json="+`{"version":1,"strict_jev":false,"models":[{"id":"manual-one","name":"Manual","kind":"api_pool","enabled":true,"routes":[{"provider":"openrouter","model":"vendor/one","enabled":true}]}]}`))
	if saved["config"].(map[string]any)["strict_jev"] != false {
		t.Fatalf("save explicit strict_jev=false was not preserved: %#v", saved["config"])
	}
}

func slicesContainsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
