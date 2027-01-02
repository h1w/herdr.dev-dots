package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"herdr-pool/internal/modelcards"
)

func zcodeOpencodeTestSnapshot(account string) AccountQuotaSnap {
	return AccountQuotaSnap{
		AccountID: account,
		Harness:   "zcode",
		Provider:  "zai-glm",
		Status:    "ok",
		PlanType:  "max",
		Limits: AccountQuotaLimitsSnap{
			Primary: &QuotaGroupSnap{
				FiveHour: &QuotaBucketSnap{RemainingPercent: 80},
				Weekly:   &QuotaBucketSnap{RemainingPercent: 70, ResetTime: "2026-12-31T00:00:00Z"},
			},
		},
		Models: []ModelInfoSnap{
			{ID: "GLM-5.4", Name: "GLM-5.4", ReasoningLevels: []string{"low", "high", "max"}},
			{ID: "GLM-5.3", Name: "GLM-5.3", ReasoningLevels: []string{"low", "high", "max"}},
			{ID: "GLM-5.3-Flash", Name: "GLM-5.3-Flash", ReasoningLevels: []string{"low", "high", "max"}},
			{ID: "GLM-5.2", Name: "GLM-5.2", ReasoningLevels: []string{"disabled", "high", "max"}},
			{ID: "GLM-4.5", Name: "GLM-4.5"},
		},
	}
}

func TestZcodeOpencodeAccountFallbackAndIsolation(t *testing.T) {
	if !isZcodeOpencodeAccount("zcode", "", "") || isZcodeOpencodeAccount("zcode", "commandcode", "") ||
		isZcodeOpencodeAccount("opencode", "zcode", "") || isZcodeOpencodeAccount("zcode", "", "commandcode") {
		t.Fatal("zcode opencode account/credential isolation mismatch")
	}
	if !accountSupportsHarness("zcode", "", "", "opencode") || !accountSupportsHarness("zcode", "", "", "zcode") ||
		accountSupportsHarness("opencode", "commandcode", "", "zcode") || accountSupportsHarness("codex", "", "", "opencode") {
		t.Fatal("accountSupportsHarness mismatch")
	}
	if canUseUnrankedAccountFallback("zcode", true, false) || canUseUnrankedAccountFallback("opencode", true, false) {
		t.Fatal("zcode-capable orchestrators can fall back to unranked accounts")
	}
	zcodeAcc := AccountStatus{ID: "zcode-1", Harness: "zcode", AllowHerdr: true}
	if canUseUnrankedAccountFallbackFor("opencode", true, false, zcodeAcc) || !canUseUnrankedAccountFallbackFor("opencode", false, true, zcodeAcc) {
		t.Fatal("zcode account unranked fallback must require profile editing")
	}
	if canUseUnrankedAccountFallbackFor("opencode", true, false, AccountStatus{ID: "opencode-1", Harness: "opencode"}) {
		t.Fatal("opencode orchestrator unexpectedly retained unranked fallback")
	}
}

func TestZcodeOpencodeQuotaSelectionPickerAndJevCatalog(t *testing.T) {
	const account = "zcode-1"
	snap := zcodeOpencodeTestSnapshot(account)
	profileOC := ProfileInfo{ID: "opencode/developer", Harness: "opencode", Name: "developer", Enabled: true}
	profileZC := ProfileInfo{ID: "zcode/developer", Harness: "zcode", Name: "developer", Enabled: true}
	st := PoolStatus{
		Profiles: []ProfileInfo{profileOC, profileZC},
		Accounts: []AccountStatus{{ID: account, Harness: "zcode", AllowHerdr: true, Active: true}},
	}
	snaps := map[string]AccountQuotaSnap{account: snap}
	policy := ResolvedSpacePolicy{
		JevAutoSelect:   true,
		AllowedProfiles: []string{profileZC.ID, profileOC.ID},
		AllowedAccounts: []string{account},
		MinQuotaPct:     2,
		EffectiveEnabledModels: map[string][]string{
			account: {"glm-5.4", "glm-5.3", "glm-5.3-flash"},
		},
	}
	// Native zcode keeps its canonical IDs and Coding Plan gate.
	native := extractUsableModelsForAccount("zcode", account, snap, policy, false)
	if !slices.Equal(native, []string{"GLM-5.4", "GLM-5.3", "GLM-5.3-Flash"}) {
		t.Fatalf("native usable models = %v", native)
	}
	opencode := extractUsableModelsForAccount("opencode", account, snap, policy, false)
	wantOC := []string{"zcode/GLM-5.4", "zcode/GLM-5.3", "zcode/GLM-5.3-Flash"}
	if !slices.Equal(opencode, wantOC) {
		t.Fatalf("opencode usable models = %v, want %v", opencode, wantOC)
	}

	for _, requested := range []string{"zcode/GLM-5.3", "GLM-5.3", "zai/GLM-5.3", "bigmodel/GLM-5.3", "ZCODE/glm-5.3"} {
		info, canonical, ok := matchAccountModel("opencode", snap, requested)
		if !ok || canonical != "zcode/GLM-5.3" || info.ID != "GLM-5.3" ||
			!slices.Equal(info.ReasoningLevels, []string{"low", "high", "max"}) {
			t.Fatalf("matchAccountModel(%q) = %+v, %q, %v", requested, info, canonical, ok)
		}
	}
	info, canonical, ok := matchAccountModel("opencode", snap, "zai/glm-5.2")
	if !ok || canonical != "zcode/GLM-5.2" || !slices.Equal(info.ReasoningLevels, []string{"disabled", "high", "max"}) {
		t.Fatalf("GLM-5.2 canonical effort levels: %+v, %q, %v", info, canonical, ok)
	}

	ranked, _, _ := rankCandidatesForModelWithEffort(Registry{}, st, snaps, policy, "opencode", "", "zcode/GLM-5.3-Flash", "low", nil, nil)
	if len(ranked) != 1 || ranked[0].AccountID != account || ranked[0].Harness != "opencode" || ranked[0].ResolvedModel != "zcode/GLM-5.3-Flash" {
		t.Fatalf("opencode zcode selection = %+v", ranked)
	}
	// Native zcode remains selectable alongside opencode using the same account.
	nativeRanked, _, _ := rankCandidatesForModelWithEffort(Registry{}, st, snaps, policy, "zcode", "", "zai/GLM-5.3-Flash", "max", nil, nil)
	if len(nativeRanked) != 1 || nativeRanked[0].Harness != "zcode" || nativeRanked[0].ResolvedModel != "GLM-5.3-Flash" {
		t.Fatalf("native zcode selection = %+v", nativeRanked)
	}
	// Cross-harness role/model routing keeps native behavior for bare/zai IDs.
	cross, _, _ := rankCandidatesForModelWithEffort(Registry{}, st, snaps, policy, "", "developer", "zai/GLM-5.4", "", nil, nil)
	if len(cross) != 1 || cross[0].Harness != "zcode" || cross[0].ResolvedModel != "GLM-5.4" {
		t.Fatalf("cross-harness native selection = %+v", cross)
	}
	crossOC, _, _ := rankCandidatesForModelWithEffort(Registry{}, st, snaps, policy, "", "developer", "zcode/GLM-5.4", "", nil, nil)
	if len(crossOC) != 1 || crossOC[0].Harness != "opencode" || crossOC[0].ResolvedModel != "zcode/GLM-5.4" {
		t.Fatalf("cross-harness opencode selection = %+v", crossOC)
	}

	cat := buildOrchestratorCatalog(Registry{}, st, snaps, policy, "", "", nil, nil)
	if got := modelIDs(cat.ModelsByHarness["zcode"]); !slices.Contains(got, "GLM-5.3") || slices.Contains(got, "zcode/GLM-5.3") {
		t.Fatalf("native zcode JEV models = %v", got)
	}
	if got := modelIDs(cat.ModelsByHarness["opencode"]); !slices.Contains(got, "zcode/GLM-5.3") || slices.Contains(got, "zcode/GLM-5.2") {
		t.Fatalf("opencode JEV models = %v", got)
	}
	if _, options := buildJevModelOptions(cat); options["opencode::zcode/GLM-5.3@low"].harness != "opencode" {
		t.Fatalf("JEV options did not expose opencode zcode route: %+v", options)
	}
	models := buildModelsByHarness(st, snaps, policy, "opencode", nil)["opencode"]
	if !slices.Contains(models.Paid, "zcode/GLM-5.3") || slices.Contains(models.Paid, "zcode/GLM-5.2") {
		t.Fatalf("buildModelsByHarness opencode = %+v", models)
	}

	// JEV card enrollment emits opencode::zcode routes only for allowed profiles.
	ocPolicy := policy
	ocPolicy.AllowedProfiles = []string{profileOC.ID}
	ocPolicy.JevAutoSelect = true
	st.Spaces = map[string]ResolvedSpacePolicy{"space": ocPolicy}
	routes := enabledCardRoutes(st, snaps)
	if want := []modelcards.Route{
		{Harness: "opencode", Model: "zcode/GLM-5.3", Levels: []string{"high", "low", "max"}},
		{Harness: "opencode", Model: "zcode/GLM-5.3-Flash", Levels: []string{"high", "low", "max"}},
		{Harness: "opencode", Model: "zcode/GLM-5.4", Levels: []string{"high", "low", "max"}},
	}; !reflect.DeepEqual(routes, want) {
		t.Fatalf("enabled opencode zcode card route = %+v, want %+v", routes, want)
	}
	both := ocPolicy
	both.AllowedProfiles = []string{profileZC.ID, profileOC.ID}
	st.Spaces = map[string]ResolvedSpacePolicy{"space": both}
	routes = enabledCardRoutes(st, snaps)
	hasRoute := func(harness, model string) bool {
		return slices.ContainsFunc(routes, func(r modelcards.Route) bool { return r.Harness == harness && r.Model == model })
	}
	if !hasRoute("zcode", "GLM-5.3") || !hasRoute("opencode", "zcode/GLM-5.3") {
		t.Fatalf("enabled native/opencode zcode routes = %+v", routes)
	}
}

func modelIDs(models []OrchestratorModel) []string {
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.ID)
	}
	return out
}

func TestZcodeOpencodePolicyMatchingAndCodingPlanGate(t *testing.T) {
	const account = "zcode-1"
	snap := zcodeOpencodeTestSnapshot(account)
	m53 := ModelInfoSnap{ID: "GLM-5.3", Name: "GLM-5.3"}
	m52 := ModelInfoSnap{ID: "GLM-5.2", Name: "GLM-5.2"}

	policy := ResolvedSpacePolicy{
		EffectiveEnabledModels:   map[string][]string{account: {"glm-5.3"}},
		EffectiveDisabledModels:  map[string][]string{account: {"zai/glm-5.4"}},
		EffectiveDisabledEfforts: map[string]map[string][]string{account: {"glm-5.2": {"off"}}},
	}
	if isModelIDDisabledOnAccount(policy, account, "opencode", "zcode/GLM-5.3", "GLM-5.3") {
		t.Fatal("native lowercase enabled model rejected under opencode")
	}
	if !isModelIDDisabledOnAccount(policy, account, "opencode", "zcode/GLM-5.4", "GLM-5.4") {
		t.Fatal("enabled allowlist did not reject non-enabled zcode model")
	}
	if !isModelIDDisabledOnAccount(policy, account, "opencode", "zcode/GLM-5.4", "GLM-5.4") ||
		!isModelIDDisabledOnAccount(ResolvedSpacePolicy{EffectiveDisabledModels: map[string][]string{account: {"glm-5.3"}}}, account, "opencode", "zcode/GLM-5.3", "GLM-5.3") {
		t.Fatal("disabled model policy did not match native bare zcode ID")
	}
	policy.EffectiveDisabledModels = map[string][]string{account: {"glm-5.3-flash"}}
	if !isModelIDDisabledOnAccount(policy, account, "opencode", "zcode/GLM-5.3-Flash", "GLM-5.3-Flash") {
		t.Fatal("bare disabled model did not match zcode-prefixed formatted ID")
	}
	policy.EffectiveDisabledModels = map[string][]string{account: {"zcode/GLM-5.3-Flash"}}
	if !isModelIDDisabledOnAccount(policy, account, "opencode", "zcode/GLM-5.3-Flash", "GLM-5.3-Flash") {
		t.Fatal("prefixed disabled model did not match zcode formatted ID")
	}

	levels, disabled := allowedReasoningLevelsForAccount(policy, account, "opencode", "zcode/GLM-5.2", m52)
	if disabled || !slices.Equal(levels, []string{"high", "max"}) {
		t.Fatalf("normalized disabled effort policy levels = %v, disabled=%v", levels, disabled)
	}
	policy.EffectiveDisabledEfforts = map[string]map[string][]string{account: {"zcode/GLM-5.3": {"low"}}}
	levels, disabled = allowedReasoningLevelsForAccount(policy, account, "opencode", "zcode/GLM-5.3", m53)
	if disabled || !slices.Equal(levels, []string{"high", "max"}) {
		t.Fatalf("prefixed disabled effort policy levels = %v, disabled=%v", levels, disabled)
	}
	if !isEffortDisabledOnAccount(policy, account, "opencode", "zcode/GLM-5.3", "GLM-5.3", "low") {
		t.Fatal("effort policy keyed by zcode/ ID did not apply")
	}

	// Non-APIKey subscription accounts are gated to the Coding Plan models.
	if skipModelInCatalogForAccount("opencode", account, snap, ModelInfoSnap{ID: "GLM-5.2"}) != true ||
		skipModelInCatalogForAccount("opencode", account, snap, ModelInfoSnap{ID: "GLM-4.5"}) != true ||
		skipModelInCatalogForAccount("opencode", account, snap, ModelInfoSnap{ID: "GLM-5.3-Flash"}) != false {
		t.Fatal("opencode zcode Coding Plan gate mismatch")
	}
	apiSnap := snap
	apiSnap.APIKeyAccount = true
	if skipModelInCatalogForAccount("opencode", account, apiSnap, ModelInfoSnap{ID: "GLM-4.5"}) != false ||
		skipModelInCatalogForAccount("opencode", account, apiSnap, ModelInfoSnap{ID: "GLM-5.2"}) != false {
		t.Fatal("opencode zcode API key account did not use the native GLM catalog gate")
	}

	// Model notes stored under native ZCode keys resolve for opencode routes.
	notePolicy := ResolvedSpacePolicy{
		JevAutoSelect:   false,
		AllowedProfiles: []string{"opencode/developer"},
		AllowedAccounts: []string{account},
		MinQuotaPct:     2,
		EffectiveModelNotes: map[string]string{
			"zcode:zai/glm-5.3": "Native ZCode note",
		},
	}
	st := PoolStatus{
		Profiles: []ProfileInfo{{ID: "opencode/developer", Harness: "opencode", Name: "developer", Enabled: true}},
		Accounts: []AccountStatus{{ID: account, Harness: "zcode", AllowHerdr: true, Active: true}},
	}
	cat := buildOrchestratorCatalog(Registry{}, st, map[string]AccountQuotaSnap{account: snap}, notePolicy, "opencode", "", nil, nil)
	var note string
	for _, m := range cat.ModelsByHarness["opencode"] {
		if m.ID == "zcode/GLM-5.3" {
			note = m.Note
		}
	}
	if note != "Native ZCode note" {
		t.Fatalf("native zcode model note was not resolved for opencode route: %q", note)
	}
}

func TestZcodeOpencodeResolveWorkerLaunchModel(t *testing.T) {
	const account = "zcode-1"
	snap := zcodeOpencodeTestSnapshot(account)
	policy := ResolvedSpacePolicy{
		EffectiveEnabledModels:   map[string][]string{account: {"glm-5.3-flash"}},
		EffectiveDisabledEfforts: map[string]map[string][]string{account: {"GLM-5.3-Flash": {"low"}}},
	}
	model, effort, err := resolveWorkerLaunchModel(ProfileInfo{Harness: "opencode"}, account, snap, nil, policy, "", "")
	if err != nil || model != "zcode/GLM-5.3-Flash" || effort != "max" {
		t.Fatalf("resolved opencode zcode model = %q, %q, %v", model, effort, err)
	}
	if _, _, err := resolveWorkerLaunchModel(ProfileInfo{Harness: "opencode"}, account, snap, nil, policy, "GLM-5.3-Flash", "low"); err == nil {
		t.Fatal("accepted disabled native-keyed effort")
	}
	model, effort, err = resolveWorkerLaunchModel(ProfileInfo{Harness: "opencode"}, account, snap, nil, policy, "zai/glm-5.3-flash", "high")
	if err != nil || model != "zcode/GLM-5.3-Flash" || effort != "high" {
		t.Fatalf("explicit opencode zcode model = %q, %q, %v", model, effort, err)
	}
	if _, _, err := resolveWorkerLaunchModel(ProfileInfo{Harness: "opencode"}, account, snap, nil, ResolvedSpacePolicy{}, "GLM-5.2", ""); err == nil ||
		!strings.Contains(err.Error(), "native ZCode Coding Plan catalog") {
		t.Fatalf("unsupported opencode zcode model error = %v", err)
	}
	agent, effort, err := resolveWorkerLaunchModel(ProfileInfo{Harness: "opencode"}, account, snap, nil, ResolvedSpacePolicy{}, "GLM-5.3", "off")
	if err == nil || agent != "" || effort != "" {
		t.Fatalf("accepted disabled effort unsupported by GLM-5.3: %q %q %v", agent, effort, err)
	}
	agent, effort, err = resolveWorkerLaunchModel(ProfileInfo{Harness: "opencode"}, "zcode-api", func() AccountQuotaSnap {
		s := snap
		s.APIKeyAccount = true
		return s
	}(), nil, ResolvedSpacePolicy{}, "GLM-4.5", "")
	if err != nil || agent != "zcode/GLM-4.5" || effort != "" {
		t.Fatalf("API key zcode account native model = %q, %q, %v", agent, effort, err)
	}
}

func zcodeCredentialTestPaths(t *testing.T) Paths {
	t.Helper()
	configDir, dataDir := t.TempDir(), t.TempDir()
	return Paths{
		ConfigDir:            configDir,
		RegistryFile:         filepath.Join(configDir, "accounts.json"),
		LockFile:             filepath.Join(configDir, ".lock"),
		HarnessesDir:         filepath.Join(configDir, "harnesses"),
		OrchestratorsDir:     filepath.Join(configDir, "orchestrators"),
		OrchestratorSkillDir: filepath.Join(configDir, "orchestrator-skill"),
		SharedSkillsDir:      filepath.Join(configDir, "shared-skills"),
		DataDir:              dataDir,
		VaultsDir:            filepath.Join(dataDir, "vaults"),
		MCPDir:               filepath.Join(dataDir, "mcp"),
		LeasesDir:            filepath.Join(dataDir, "leases"),
		SessionsDir:          filepath.Join(dataDir, "sessions"),
	}
}

func TestZcodeCredentialRechecksPolicy(t *testing.T) {
	const id = "zcode-1"
	const fixtureKey = "zcode-fixture-key-0123456789"
	m := ModelInfoSnap{ID: "GLM-5.3", ReasoningLevels: []string{"low", "high", "max"}}
	p := zcodeCredentialTestPaths(t)
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), SpaceID: "zcode-opencode-test", explicitSpace: true}
	reg := defaultRegistry()
	reg.Accounts = []Account{{ID: id, Number: 1, Harness: "zcode",
		AllowHerdr: true, ShowUsage: true, EnabledModels: []string{"GLM-5.3"}}}
	reg.Proxies = []ProxyEntry{
		{ID: "proxy-good", URL: "socks5://user:pass@127.0.0.1:1080"},
		{ID: "proxy-bad", URL: "http://127.0.0.1:8080"},
	}
	cfg := `{"provider":{"zai":{"options":{"apiKey":"` + fixtureKey + `","baseURL":"https://example.invalid/api/anthropic"}}}}`
	if err := writeTextFileAtomic(filepath.Join(p.VaultPath(id), ".zcode", "cli", "config.json"), cfg, 0600); err != nil {
		t.Fatal(err)
	}
	check := func(effort string, want bool) {
		t.Helper()
		if err := saveRegistry(p, reg); err != nil {
			t.Fatal(err)
		}
		cred, err := zcodeCredential(p, ws, id, m, effort)
		if (err == nil) != want || (cred.secret == fixtureKey) != want {
			t.Fatalf("effort %q, want access %v, error %v", effort, want, err)
		}
		if err != nil && strings.Contains(err.Error(), fixtureKey) {
			t.Fatalf("credential error leaked key: %v", err)
		}
	}
	check("max", true)
	a := &reg.Accounts[0]
	a.DisabledEfforts = map[string][]string{"GLM-5.3": {"off"}}
	check("disabled", false)
	check("high", true)
	a.DisabledEfforts = map[string][]string{"zcode/GLM-5.3": {"max"}}
	check("max", false)
	a.DisabledEfforts = nil
	a.ProxyID = "missing"
	check("low", false)
	a.ProxyID = "proxy-bad"
	check("low", false)
	a.ProxyID = "proxy-good"
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	cred, err := zcodeCredential(p, ws, id, m, "low")
	if err != nil || cred.proxy == nil || cred.proxy.Host != "127.0.0.1:1080" {
		t.Fatalf("valid socks5 proxy not returned: %+v, %v", cred, err)
	}
	a.ProxyID = ""
	check("low", true)
	reg.Spaces[spaceIDPolicyKey(ws.SpaceID)] = SpacePolicy{
		Label: "zcode-policy", UseDefaultProfiles: true, UseDefaultAccounts: true,
		AccountModelOverrides: map[string]AccountModelPolicy{
			id: {DisabledModels: []string{"zcode/GLM-5.3"}},
		},
	}
	check("low", false)
	delete(reg.Spaces, spaceIDPolicyKey(ws.SpaceID))
	a.EnabledModels = []string{"glm-5.3-flash"}
	check("low", false)
	a.EnabledModels = []string{"glm-5.3"}
	check("low", true)
	a.AllowHerdr = false
	check("low", false)
	a.AllowHerdr = true
	reg.Defaults.NetworkMode = NetModeOffline
	check("low", false)
}

func TestZcodeCredentialIgnoresMixingAndAllowsExplicitSpace(t *testing.T) {
	const id = "zcode-1"
	const fixtureKey = "zcode-fixture-key-other"
	m := ModelInfoSnap{ID: "GLM-5.3", ReasoningLevels: []string{"low", "high", "max"}}
	p := zcodeCredentialTestPaths(t)
	ws := WorkspaceResolution{SpaceKey: "/tmp/zcode-space", SpaceID: "zcode-space", explicitSpace: true}
	reg := defaultRegistry()
	reg.Accounts = []Account{{ID: id, Number: 1, Harness: "zcode", AllowHerdr: true, ShowUsage: true,
		DisabledModels: []string{"GLM-5.3"}}}
	if err := writeTextFileAtomic(filepath.Join(p.VaultPath(id), ".zcode", "cli", "config.json"), fixtureKey, 0600); err != nil {
		t.Fatal(err)
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	if _, err := zcodeCredential(p, ws, id, m, "low"); err == nil {
		t.Fatal("disabled model passed credential recheck")
	}
	// Command Code / OpenCode provider accounts cannot be used as ZCode vaults.
	reg.Accounts[0].AuthProvider = "commandcode"
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	if _, err := zcodeCredential(p, ws, id, m, "low"); err == nil {
		t.Fatal("non-zcode account passed zcodeCredential")
	}
}

func TestZcodeOpencodeLayoutIsolationAndEditProfile(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "profile")
	vault := filepath.Join(root, "vault")
	if err := initOpencodeProfileDir(profile); err != nil {
		t.Fatal(err)
	}
	source := []byte(`{"model":"opencode/other","provider":{"zcode":{"api":"https://unused.invalid"}},"enabled_providers":["other"],"disabled_providers":["zcode"],"small_model":"other/small","providers":{"other":{},"zcode":{"settings":{"apiKey":"stale"}}},"mcp":{"servers":{}}}`)
	path := filepath.Join(profile, "opencode.json")
	if err := os.WriteFile(path, source, 0600); err != nil {
		t.Fatal(err)
	}
	secret := "zcode-vault-fixture-secret"
	if err := writeTextFileAtomic(filepath.Join(vault, ".zcode", "cli", "config.json"),
		`{"provider":{"zai":{"options":{"apiKey":"`+secret+`"}}}}`, 0600); err != nil {
		t.Fatal(err)
	}
	ctx := SandboxBuildCtx{
		RealHome: filepath.Join(root, "home"), ProfileDir: profile, SessionDir: filepath.Join(root, "session"),
		VaultPath: vault, BinPath: "/usr/bin/test", Model: "zcode/GLM-5.3", Effort: "low",
		Zcode: &zcodeRuntime{baseURL: "http://127.0.0.1:1234/v1", models: map[string]ModelInfoSnap{
			"GLM-5.3": {ID: "GLM-5.3", Name: "GLM-5.3", ReasoningLevels: []string{"low", "high", "max"}, ContextWindow: 200000},
		}},
	}
	layout, err := buildOpencodeSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(ctx.SessionDir, "state/opencode-cfg/opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	staged := string(raw)
	for _, unwanted := range []string{"stale", "unused.invalid", secret, "opencode/other", "other/small"} {
		if strings.Contains(staged, unwanted) || strings.Contains(strings.Join(layout.ExtraEnv, "\n"), unwanted) {
			t.Fatalf("unexpected value %q in staged configuration or env", unwanted)
		}
	}
	if !strings.Contains(staged, "{env:"+zcodeTokenEnv+"}") ||
		!strings.Contains(staged, "ZCode (Z.AI GLM)") ||
		!strings.Contains(staged, "@opencode/ai/providers/anthropic-compatible") ||
		!strings.Contains(staged, `"resource": "zcode"`) ||
		!strings.Contains(staged, `"resource": "*"`) ||
		!strings.Contains(staged, `"thinking"`) ||
		!strings.Contains(staged, `"output_config"`) {
		t.Fatalf("missing ZCode provider staging: %s", staged)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"provider", "enabled_providers", "disabled_providers", "small_model"} {
		if _, exists := cfg[field]; exists {
			t.Fatalf("stale top-level field %q remained in staged config: %s", field, staged)
		}
	}
	providers := cfg["providers"].(map[string]any)
	zprov := providers["zcode"].(map[string]any)
	if zprov["name"] != "ZCode (Z.AI GLM)" || zprov["package"] != "@opencode/ai/providers/anthropic-compatible" {
		t.Fatalf("unexpected zcode provider: %#v", zprov)
	}
	modelCfg := zprov["models"].(map[string]any)["GLM-5.3"].(map[string]any)
	if modelCfg["modelID"] != "GLM-5.3" || modelCfg["package"] != "@opencode/ai/providers/anthropic-compatible" {
		t.Fatalf("unexpected staged model: %#v", modelCfg)
	}
	body, _ := json.Marshal(modelCfg["body"])
	variantBody, _ := json.Marshal(modelCfg["variants"].([]any)[0].(map[string]any)["body"])
	if string(body) != string(variantBody) || !strings.Contains(string(body), `"adaptive"`) || !strings.Contains(string(body), `"low"`) {
		t.Fatalf("default body does not match exact effort variant body: body=%s variant=%s", body, variantBody)
	}
	if empty, err := os.ReadFile(filepath.Join(ctx.SessionDir, "state/opencode-cfg/herdr-models.json")); err != nil || string(empty) != "{}\n" {
		t.Fatalf("empty models catalog = %q, %v", empty, err)
	}
	envText := strings.Join(layout.ExtraEnv, "\n")
	if !strings.Contains(envText, "OPENCODE_MODELS_PATH=") || !strings.Contains(envText, "OPENCODE_DISABLE_MODELS_FETCH=1") {
		t.Fatalf("missing model catalog env: %s", envText)
	}
	for _, s := range layout.SyncFiles {
		if strings.HasPrefix(s.TargetPath, vault) || s.IsOAuth {
			t.Fatal("unexpected credential sync for zcode opencode worker")
		}
	}
	if data, _ := os.ReadFile(path); string(data) != string(source) {
		t.Fatal("profile mutated")
	}

	// Editing an OpenCode profile with a zcode account must never stage or
	// sync OpenCode auth.json into the zcode vault.
	ctx.EditProfile = true
	ctx.Zcode = &zcodeRuntime{}
	ctx.SessionDir = filepath.Join(root, "editing")
	layout, err = buildOpencodeSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range layout.SyncFiles {
		if strings.HasPrefix(spec.TargetPath, vault) || spec.IsOAuth {
			t.Fatal("editing the profile must never create an OpenCode auth.json credential")
		}
	}
	if !slices.ContainsFunc(layout.SyncFiles, func(s SyncFileSpec) bool { return s.TargetPath == path }) {
		t.Fatal("profile editing no longer syncs the profile")
	}
	if _, err := os.Stat(filepath.Join(vault, ".local", "share", "opencode", "auth.json")); !os.IsNotExist(err) {
		t.Fatal("edit-profile wrote auth.json into the zcode vault")
	}
}

func TestZcodeRuntimeStageEffortBodiesAndPolicies(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")
	if err := os.WriteFile(path, []byte(`{"provider":{"old":{}},"enabled_providers":["old"],"disabled_providers":["x"],"small_model":"old/small","model":{"providerID":"zcode","model":"GLM-5.2","variant":"disabled"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	runtime := &zcodeRuntime{baseURL: "http://127.0.0.1:9999/v1", models: map[string]ModelInfoSnap{
		"GLM-5.2": {ID: "GLM-5.2", Name: "GLM-5.2", ReasoningLevels: []string{"disabled", "high", "max"}},
	}}
	layout := &SandboxLayout{}
	if err := runtime.stage(path, layout, "/sandbox/config/opencode"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"type": "disabled"`) {
		t.Fatalf("GLM-5.2 stage missing disabled effort shape: %s", raw)
	}
	env := strings.Join(layout.ExtraEnv, "\n")
	if !strings.Contains(env, "OPENCODE_MODELS_PATH=/sandbox/config/opencode/herdr-models.json") || !strings.Contains(env, "OPENCODE_DISABLE_MODELS_FETCH=1") {
		t.Fatalf("stage env = %s", env)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	zprov := cfg["providers"].(map[string]any)["zcode"].(map[string]any)
	modelCfg := zprov["models"].(map[string]any)["GLM-5.2"].(map[string]any)
	variants := modelCfg["variants"].([]any)
	if len(variants) != 3 {
		t.Fatalf("variants = %#v", variants)
	}
	for _, rawVariant := range variants {
		v := rawVariant.(map[string]any)
		body := v["body"].(map[string]any)
		bodyJSON, _ := json.Marshal(body)
		switch v["id"] {
		case "disabled":
			wantJSON, _ := json.Marshal(zcodeEffortBody("off"))
			if string(bodyJSON) != string(wantJSON) {
				t.Fatalf("disabled variant body = %#v", body)
			}
		case "high", "max":
			wantJSON, _ := json.Marshal(zcodeEffortBody(v["id"].(string)))
			if string(bodyJSON) != string(wantJSON) ||
				!reflect.DeepEqual(body["output_config"], map[string]any{"effort": v["id"].(string)}) {
				t.Fatalf("%v variant body = %#v", v["id"], body)
			}
		default:
			t.Fatalf("unexpected variant %v", v)
		}
	}
	policies := cfg["policies"].([]any)
	deny, allow := false, false
	for _, rawPolicy := range policies {
		p := rawPolicy.(map[string]any)
		if p["action"] == "provider.use" && p["effect"] == "deny" && p["resource"] == "*" {
			deny = true
		}
		if p["action"] == "provider.use" && p["effect"] == "allow" && p["resource"] == "zcode" {
			allow = true
		}
	}
	if !deny || !allow {
		t.Fatalf("policies = %#v", policies)
	}
}

func TestZcodeVaultCredentialReadFallbackAndDefaultBaseURL(t *testing.T) {
	vault := t.TempDir()
	if err := os.MkdirAll(filepath.Join(vault, ".zcode", "v2"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, ".zcode", "v2", "credentials.json"),
		[]byte(`{"account-provider:coding-plan:account:bigmodel-individual-coding-plan:account:1:api-key":"v2-key"}`), 0600); err != nil {
		t.Fatal(err)
	}
	key, base, err := readZcodeVaultCredential(vault)
	if err != nil || key != "v2-key" || base != defaultBigModelAnthropicURL {
		t.Fatalf("v2 fallback credential = %q, %q, %v", key, base, err)
	}
	if err := os.MkdirAll(filepath.Join(vault, ".zcode", "cli"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, ".zcode", "cli", "config.json"),
		[]byte(`{"provider":{"zai":{"options":{"apiKey":"cli-key","baseURL":"https://custom.example/anthropic"}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	key, base, err = readZcodeVaultCredential(vault)
	if err != nil || key != "cli-key" || base != "https://custom.example/anthropic" {
		t.Fatalf("cli credential = %q, %q, %v", key, base, err)
	}
	if got, err := zcodeUpstreamMessagesURL(""); err != nil || got != defaultZcodeAnthropicURL+"/v1/messages" {
		t.Fatalf("default upstream URL = %q, %v", got, err)
	}
	if got, err := zcodeUpstreamMessagesURL("https://api.z.ai/api/anthropic/v1"); err != nil || got != "https://api.z.ai/api/anthropic/v1/messages" {
		t.Fatalf("v1 upstream URL = %q, %v", got, err)
	}
	if got, err := zcodeUpstreamMessagesURL("file:///etc/passwd"); err == nil {
		t.Fatalf("expected invalid scheme to fail, got %q", got)
	}
}

func startTestSocks5(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func(c net.Conn) {
				defer c.Close()
				greeting := make([]byte, 2)
				if _, err := io.ReadFull(c, greeting); err != nil || greeting[0] != 5 {
					return
				}
				methods := make([]byte, int(greeting[1]))
				if _, err := io.ReadFull(c, methods); err != nil {
					return
				}
				if _, err := c.Write([]byte{5, 0}); err != nil {
					return
				}
				hdr := make([]byte, 4)
				if _, err := io.ReadFull(c, hdr); err != nil || hdr[0] != 5 || hdr[1] != 1 {
					return
				}
				var host string
				switch hdr[3] {
				case 1:
					ip := make([]byte, 4)
					if _, err := io.ReadFull(c, ip); err != nil {
						return
					}
					host = net.IP(ip).String()
				case 3:
					l := make([]byte, 1)
					if _, err := io.ReadFull(c, l); err != nil {
						return
					}
					name := make([]byte, int(l[0]))
					if _, err := io.ReadFull(c, name); err != nil {
						return
					}
					host = string(name)
				case 4:
					ip := make([]byte, 16)
					if _, err := io.ReadFull(c, ip); err != nil {
						return
					}
					host = net.IP(ip).String()
				default:
					return
				}
				portBytes := make([]byte, 2)
				if _, err := io.ReadFull(c, portBytes); err != nil {
					return
				}
				port := binary.BigEndian.Uint16(portBytes)
				dest, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
				if err != nil {
					_, _ = c.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0})
					return
				}
				defer dest.Close()
				if _, err := c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
					return
				}
				done := make(chan struct{})
				go func() {
					_, _ = io.Copy(dest, c)
					close(done)
				}()
				_, _ = io.Copy(c, dest)
				<-done
			}(conn)
		}
	}()
	return "socks5://" + ln.Addr().String(), &accepted
}

func TestZcodeGatewayValidationEffortProxyAndRedaction(t *testing.T) {
	const token = "local-zcode-token"
	const secret = "zcode-vault-secret"
	var received []string
	var lastPayload map[string]any
	var lastHeaders http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastHeaders = r.Header.Clone()
		if r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("x-api-key") != secret ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Error("wrong credential or content type at ZCode upstream")
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		lastPayload = payload
		received = append(received, r.URL.Path)
		if payload["model"] == "error" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(secret))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: zcode reply\n\n"))
	}))
	defer upstream.Close()

	makeGateway := func(credProxy *url.URL, client *http.Client) *zcodeGateway {
		if client == nil {
			client = upstream.Client()
		}
		return &zcodeGateway{
			token: token, baseURL: upstream.URL + "/api/anthropic", client: client,
			models: map[string]ModelInfoSnap{
				"GLM-5.3": {ID: "GLM-5.3", ReasoningLevels: []string{"low", "high", "max"}},
				"GLM-5.2": {ID: "GLM-5.2", ReasoningLevels: []string{"disabled", "high", "max"}},
				"error":   {ID: "error", ReasoningLevels: []string{"low"}},
			},
			credential: func(m ModelInfoSnap, effort string) (apiCredential, error) {
				return apiCredential{secret: secret, proxy: credProxy}, nil
			},
		}
	}
	g := makeGateway(nil, nil)
	do := func(method, path, body, tok string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if tok != "" {
			req.Header.Set("X-Api-Key", tok)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		return w
	}
	for _, tt := range []struct {
		name, method, path, body, token string
		headers                         map[string]string
		want                            int
	}{
		{"adaptive high", http.MethodPost, "/v1/messages", `{"model":"GLM-5.3","output_config":{"effort":"high"}}`, token, map[string]string{"Accept": "text/event-stream", "Anthropic-Beta": "interleaved-thinking-2025-05-14"}, 200},
		{"thinking disabled", http.MethodPost, "/v1/messages", `{"model":"GLM-5.2","thinking":{"type":"disabled"}}`, token, nil, 200},
		{"off normalized", http.MethodPost, "/v1/messages", `{"model":"GLM-5.2","output_config":{"effort":"off"}}`, token, nil, 200},
		{"prefixed model accepted", http.MethodPost, "/v1/messages", `{"model":"zcode/GLM-5.3","output_config":{"effort":"max"}}`, token, nil, 200},
		{"bad token", http.MethodPost, "/v1/messages", `{"model":"GLM-5.3","output_config":{"effort":"high"}}`, "other", nil, 401},
		{"wrong path", http.MethodPost, "/v1/models", `{"model":"GLM-5.3","output_config":{"effort":"high"}}`, token, nil, 403},
		{"wrong method", http.MethodGet, "/v1/messages", ``, token, nil, 403},
		{"query string", http.MethodPost, "/v1/messages?x=1", `{"model":"GLM-5.3","output_config":{"effort":"high"}}`, token, nil, 403},
		{"duplicate model", http.MethodPost, "/v1/messages", `{"model":"GLM-5.3","model":"GLM-5.3","output_config":{"effort":"high"}}`, token, nil, 400},
		{"missing model", http.MethodPost, "/v1/messages", `{}`, token, nil, 400},
		{"unknown model", http.MethodPost, "/v1/messages", `{"model":"other","output_config":{"effort":"high"}}`, token, nil, 403},
		{"missing effort", http.MethodPost, "/v1/messages", `{"model":"GLM-5.3"}`, token, nil, 403},
		{"unsupported effort", http.MethodPost, "/v1/messages", `{"model":"GLM-5.3","output_config":{"effort":"disabled"}}`, token, nil, 403},
		{"reasoning_effort conflict", http.MethodPost, "/v1/messages", `{"model":"GLM-5.3","reasoning_effort":"high","output_config":{"effort":"high"}}`, token, nil, 403},
		{"reasoning.effort conflict", http.MethodPost, "/v1/messages", `{"model":"GLM-5.3","reasoning":{"effort":"high"},"output_config":{"effort":"high"}}`, token, nil, 403},
		{"disabled + non-disabled effort conflict", http.MethodPost, "/v1/messages", `{"model":"GLM-5.2","thinking":{"type":"disabled"},"output_config":{"effort":"high"}}`, token, nil, 403},
		{"upstream error redacted", http.MethodPost, "/v1/messages", `{"model":"error","output_config":{"effort":"low"}}`, token, nil, 401},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := do(tt.method, tt.path, tt.body, tt.token, tt.headers)
			if w.Code != tt.want || strings.Contains(w.Body.String(), secret) {
				t.Fatalf("status=%d want=%d body=%q", w.Code, tt.want, w.Body.String())
			}
			if w.Code == 200 && w.Body.String() != "data: zcode reply\n\n" {
				t.Fatalf("unexpected response body: %q", w.Body.String())
			}
		})
	}
	// Verify the exact wire shapes reached the upstream.
	w := do(http.MethodPost, "/v1/messages", `{"model":"GLM-5.3","output_config":{"effort":"high"}}`, token,
		map[string]string{"Accept": "text/event-stream", "Anthropic-Beta": "beta-test"})
	if w.Code != 200 {
		t.Fatalf("adaptive request status = %d body=%s", w.Code, w.Body.String())
	}
	if lastPayload["model"] != "GLM-5.3" {
		t.Fatalf("upstream model = %#v", lastPayload["model"])
	}
	if lastHeaders.Get("Anthropic-Version") != "2023-06-01" {
		t.Fatalf("default Anthropic-Version = %q", lastHeaders.Get("Anthropic-Version"))
	}
	if !reflect.DeepEqual(lastPayload["thinking"], map[string]any{"type": "adaptive"}) ||
		!reflect.DeepEqual(lastPayload["output_config"], map[string]any{"effort": "high"}) {
		t.Fatalf("upstream adaptive effort body = %#v", lastPayload)
	}
	if lastHeaders.Get("Accept") != "text/event-stream" || lastHeaders.Get("Anthropic-Beta") != "beta-test" {
		t.Fatalf("forwarded headers = %#v", lastHeaders)
	}
	w = do(http.MethodPost, "/v1/messages", `{"model":"GLM-5.2","output_config":{"effort":"off"}}`, token, nil)
	if w.Code != 200 {
		t.Fatalf("off request status = %d body=%s", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(lastPayload["thinking"], map[string]any{"type": "disabled"}) {
		t.Fatalf("upstream disabled effort body = %#v", lastPayload)
	}
	if _, exists := lastPayload["output_config"]; exists {
		t.Fatalf("disabled effort should not retain output_config: %#v", lastPayload)
	}
	if !slices.Contains(received, "/api/anthropic/v1/messages") {
		t.Fatalf("upstream paths = %v", received)
	}

	// Redirects are never followed and never leak the credential.
	var followed atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Add(1)
	}))
	defer second.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL, http.StatusFound)
	}))
	defer redirect.Close()
	rg := &zcodeGateway{
		token: token, baseURL: redirect.URL, client: redirect.Client(),
		models: map[string]ModelInfoSnap{"GLM-5.3": {ID: "GLM-5.3", ReasoningLevels: []string{"high"}}},
		credential: func(ModelInfoSnap, string) (apiCredential, error) {
			return apiCredential{secret: secret}, nil
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"GLM-5.3","output_config":{"effort":"high"}}`))
	req.Header.Set("X-Api-Key", token)
	rw := httptest.NewRecorder()
	rg.ServeHTTP(rw, req)
	if rw.Code != http.StatusBadGateway || followed.Load() != 0 || strings.Contains(rw.Body.String(), secret) {
		t.Fatalf("redirect handling status=%d followed=%d body=%q", rw.Code, followed.Load(), rw.Body.String())
	}

	// Requests are always routed through the account's SOCKS5 proxy.
	proxyURL, connections := startTestSocks5(t)
	parsedProxy, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	proxyClient := upstream.Client()
	proxyTransport := proxyClient.Transport.(*http.Transport).Clone()
	proxyTransport.Proxy = func(req *http.Request) (*url.URL, error) {
		proxy, _ := req.Context().Value(apiProxyContextKey{}).(*url.URL)
		return proxy, nil
	}
	defer proxyTransport.CloseIdleConnections()
	proxyClient.Transport = proxyTransport
	pg := makeGateway(parsedProxy, proxyClient)
	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"GLM-5.3","output_config":{"effort":"high"}}`))
	req.Header.Set("X-Api-Key", token)
	pw := httptest.NewRecorder()
	pg.ServeHTTP(pw, req)
	if pw.Code != 200 || connections.Load() == 0 {
		t.Fatalf("proxied request status=%d connections=%d body=%q", pw.Code, connections.Load(), pw.Body.String())
	}
}

func TestZcodeGatewayUsesVaultBaseURLAndRechecksEveryRequest(t *testing.T) {
	const id = "zcode-1"
	const token = "fixture-key"
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/custom/anthropic/v1/messages" ||
			r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("x-api-key") != token {
			t.Errorf("unexpected upstream request path=%s headers=%v", r.URL.Path, r.Header)
		}
		_, _ = w.Write([]byte("data: ok\n\n"))
	}))
	defer upstream.Close()
	p := zcodeCredentialTestPaths(t)
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	reg := defaultRegistry()
	reg.Accounts = []Account{{ID: id, Number: 1, Harness: "zcode", AllowHerdr: true, ShowUsage: true,
		EnabledModels: []string{"GLM-5.3"}}}
	vaultCfg := `{"provider":{"zai":{"options":{"apiKey":"` + token + `","baseURL":"` + upstream.URL + `/custom/anthropic"}}}}`
	if err := writeTextFileAtomic(filepath.Join(p.VaultPath(id), ".zcode", "cli", "config.json"), vaultCfg, 0600); err != nil {
		t.Fatal(err)
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	runtime := &zcodeRuntime{models: map[string]ModelInfoSnap{
		"GLM-5.3": {ID: "zcode/GLM-5.3", ReasoningLevels: []string{"low", "high", "max"}},
	}}
	gatewayToken, closeGateway, err := startZcodeGateway(p, ws, NetModeHost, id, runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()
	if !strings.HasPrefix(runtime.baseURL, "http://127.0.0.1:") || !strings.HasSuffix(runtime.baseURL, "/v1") || gatewayToken == "" || gatewayToken == token {
		t.Fatalf("gateway baseURL/token = %q / %q", runtime.baseURL, gatewayToken)
	}
	post := func() int {
		req, err := http.NewRequest(http.MethodPost, runtime.baseURL+"/messages",
			strings.NewReader(`{"model":"GLM-5.3","output_config":{"effort":"high"}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Api-Key", gatewayToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if status := post(); status != 200 || hits.Load() != 1 {
		t.Fatalf("initial gateway request status=%d hits=%d", status, hits.Load())
	}
	reg.Accounts[0].DisabledEfforts = map[string][]string{"GLM-5.3": {"high"}}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	if status := post(); status != 403 || hits.Load() != 1 {
		t.Fatalf("policy change was not rechecked: status=%d hits=%d", status, hits.Load())
	}
	// Isolated mode advertises the pasta-mapped loopback address.
	isolatedRuntime := &zcodeRuntime{models: runtime.models}
	if _, closeIsolated, err := startZcodeGateway(p, ws, NetModeIsolated, id, isolatedRuntime); err != nil {
		t.Fatal(err)
	} else {
		defer closeIsolated()
	}
	if !strings.HasPrefix(isolatedRuntime.baseURL, "http://169.254.1.2:") {
		t.Fatalf("isolated gateway baseURL = %q", isolatedRuntime.baseURL)
	}
}

func TestZcodeOpencodeModelCardReferenceMatchesNativeZcode(t *testing.T) {
	now := time.Now().UTC()
	store := modelcards.Store{Dir: t.TempDir()}
	raw, err := json.Marshal(map[string]any{
		"version": 1,
		"active": []map[string]any{{
			"harness": "opencode", "model": "zcode/GLM-5.3", "levels": []string{"high"},
		}},
		"references": map[string]any{
			"zai-coding-plan/glm-5.3": map[string]any{
				"checked": now.Format(time.RFC3339), "hash": "ok",
				"canonical": "zhipuai/glm-5.3", "release": "2026-08-14",
				"tools": true, "json": true,
			},
		},
		"benchlm": map[string]any{},
		"aa":      map[string]any{},
		"sources": map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.Dir, "cards.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Aliases()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row.From != "opencode::zcode/GLM-5.3" {
			continue
		}
		found = true
		if row.Status != "full" || row.To != "zai-coding-plan/glm-5.3" {
			t.Fatalf("opencode zcode route did not reuse native zcode reference: %+v", row)
		}
	}
	if !found {
		t.Fatalf("missing opencode zcode alias row: %+v", rows)
	}
}

func TestZcodeOpencodeBareSnapshotDoesNotMisclassifyOtherProviders(t *testing.T) {
	goSnap := AccountQuotaSnap{
		Status: "ok",
		Models: []ModelInfoSnap{{ID: "opencode-go/glm-5.3-flash", Group: "OpenCode Go"}},
	}
	if isZcodeOpencodeSnapshot("opencode", "", goSnap) {
		t.Fatal("opencode-go/glm-5.3-flash bare snapshot was misclassified as ZCode")
	}
	barePrefixed := AccountQuotaSnap{
		Status: "ok",
		Models: []ModelInfoSnap{{ID: "opencode/glm-5.3-flash"}},
	}
	if isZcodeOpencodeSnapshot("opencode", "", barePrefixed) {
		t.Fatal("opencode/glm-5.3-flash bare snapshot was misclassified as ZCode")
	}
	bareNative := AccountQuotaSnap{
		Status: "ok",
		Models: []ModelInfoSnap{{ID: "GLM-5.3-Flash"}},
	}
	if !isZcodeOpencodeSnapshot("opencode", "", bareNative) {
		t.Fatal("native GLM-5.3-Flash bare snapshot was not recognized as ZCode")
	}
}

func TestZcodeOpencodeInspectModelCard(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir(), DataDir: t.TempDir()}
	reg := defaultRegistry()
	acc := AccountStatus{ID: "zcode-1", Harness: "zcode", AllowHerdr: true, Active: true}
	st := PoolStatus{
		Accounts: []AccountStatus{acc},
		Profiles: []ProfileInfo{{ID: "opencode/developer", Harness: "opencode", Name: "developer", Enabled: true}},
	}
	quota := &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 90}}
	snaps := map[string]AccountQuotaSnap{
		"zcode-1": {
			AccountID: "zcode-1", Harness: "zcode", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: quota},
			Models: []ModelInfoSnap{{ID: "GLM-5.3-Flash", Name: "GLM-5.3-Flash"}},
		},
	}
	policy := ResolvedSpacePolicy{
		AllowedAccounts:        []string{"zcode-1"},
		AllowedProfiles:        []string{"opencode/developer"},
		EffectiveEnabledModels: map[string][]string{"zcode-1": {"GLM-5.3-Flash"}},
		JevAutoSelect:          true,
		MinQuotaPct:            2,
	}
	view, err := inspectModelCard(p, reg, st, snaps, policy, "opencode", "zcode/GLM-5.3-Flash", "zcode-1", "global")
	if err != nil {
		t.Fatalf("inspectModelCard failed for opencode zcode route: %v", err)
	}
	if view.Harness != "opencode" || view.Model != "zcode/GLM-5.3-Flash" || view.Provider != "zcode" || !view.Enabled || !view.Available {
		t.Fatalf("unexpected model card view: %+v", view)
	}
}

func TestZcodeReviewHardening(t *testing.T) {
	// 1. BigModel provider entry without explicit baseURL defaults to BigModel CN Anthropic endpoint.
	bmVault := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bmVault, ".zcode", "cli"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bmVault, ".zcode", "cli", "config.json"),
		[]byte(`{"provider":{"bigmodel":{"options":{"apiKey":"bm-key"}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	key, base, err := readZcodeVaultCredential(bmVault)
	if err != nil || key != "bm-key" || base != defaultBigModelAnthropicURL {
		t.Fatalf("bigmodel default credential = %q, %q, %v", key, base, err)
	}

	// 2. zcodeNativeModel default body uses model's ReasoningDefault when allowed.
	native, err := zcodeNativeModel("GLM-5.3", ModelInfoSnap{
		ID:               "zcode/GLM-5.3",
		Name:             "GLM-5.3",
		ReasoningLevels:  []string{"low", "high", "max"},
		ReasoningDefault: "max",
	})
	if err != nil {
		t.Fatal(err)
	}
	bodyMap, _ := native["body"].(map[string]any)
	outCfg, _ := bodyMap["output_config"].(map[string]string)
	if outCfg["effort"] != "max" {
		t.Fatalf("expected default body effort max, got %+v", bodyMap)
	}

	// 3. Invalid vault baseURL fails fast in zcodeCredential.
	p := commandCodePaths(t.TempDir(), t.TempDir())
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), SpaceID: "zcode-bad-url", explicitSpace: true}
	reg := defaultRegistry()
	reg.Accounts = []Account{{
		ID: "zcode-1", Number: 1, Harness: "zcode", AllowHerdr: true, ShowUsage: true,
		EnabledModels: []string{"GLM-5.3"},
	}}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	badVault := filepath.Join(p.VaultPath("zcode-1"), ".zcode", "cli")
	if err := os.MkdirAll(badVault, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badVault, "config.json"),
		[]byte(`{"provider":{"zai":{"options":{"apiKey":"key","baseURL":"file:///etc/passwd"}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := zcodeCredential(p, ws, "zcode-1", ModelInfoSnap{ID: "zcode/GLM-5.3", ReasoningLevels: []string{"low", "high", "max"}}, "high"); err == nil {
		t.Fatal("expected invalid vault baseURL to fail in zcodeCredential")
	}

	// 4. Proxy routing is carried on the request context for the reused client
	// transport (no per-request transport clone).
	pxURL, _ := url.Parse("socks5://127.0.0.1:1080")
	var sawProxy *url.URL
	gw := &zcodeGateway{
		token:   "tok",
		baseURL: "http://127.0.0.1:1/anthropic",
		client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sawProxy, _ = req.Context().Value(apiProxyContextKey{}).(*url.URL)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("data: ok\n\n")),
				Request:    req,
			}, nil
		})},
		models: map[string]ModelInfoSnap{"GLM-5.3": {ID: "zcode/GLM-5.3", ReasoningLevels: []string{"high"}}},
		credential: func(ModelInfoSnap, string) (apiCredential, error) {
			return apiCredential{secret: "k", proxy: pxURL}, nil
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"GLM-5.3","output_config":{"effort":"high"}}`))
	req.Header.Set("X-Api-Key", "tok")
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, req)
	if w.Code != http.StatusOK || sawProxy == nil || sawProxy.String() != pxURL.String() {
		t.Fatalf("expected proxy context %v on reused client, status=%d proxy=%v", pxURL, w.Code, sawProxy)
	}
}

func TestZcodeEditProfileStagesGatewayAndStripsOnSync(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "profile")
	vault := filepath.Join(root, "vault")
	if err := initOpencodeProfileDir(profile); err != nil {
		t.Fatal(err)
	}
	orig := "{\n  \"$schema\": \"https://opencode.ai/config.json\",\n  \"autoupdate\": false,\n  \"permission\": {\n    \"*\": \"allow\"\n  }\n}\n"
	profPath := filepath.Join(profile, "opencode.json")
	if err := os.WriteFile(profPath, []byte(orig), 0600); err != nil {
		t.Fatal(err)
	}
	policy := ResolvedSpacePolicy{
		EffectiveEnabledModels:   map[string][]string{"zcode-1": {"glm-5.3-flash"}},
		EffectiveDisabledEfforts: map[string]map[string][]string{"zcode-1": {"glm-5.3-flash": {"max"}}},
	}
	models := zcodeEditProfileModels("zcode-1", AccountQuotaSnap{}, policy)
	if len(models) != 1 {
		t.Fatalf("expected 1 enabled fallback model in edit-profile, got %+v", models)
	}
	selModel, _, selEffort, ok := selectZcodeEditProfileModel(models, "", "")
	if !ok || selModel != "zcode/GLM-5.3-Flash" || selEffort != "low" {
		t.Fatalf("selected edit-profile model = %q, %q, %v", selModel, selEffort, ok)
	}
	ctx := SandboxBuildCtx{
		RealHome:    filepath.Join(root, "home"),
		ProfileDir:  profile,
		SessionDir:  filepath.Join(root, "session"),
		VaultPath:   vault,
		BinPath:     "/usr/bin/test",
		EditProfile: true,
		Model:       selModel,
		Effort:      selEffort,
		Zcode:       &zcodeRuntime{baseURL: "http://127.0.0.1:43210/v1", models: models},
	}
	layout, err := buildOpencodeSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runCfg := filepath.Join(ctx.SessionDir, "state", "opencode-cfg", "opencode.json")
	stagedRaw, err := os.ReadFile(runCfg)
	if err != nil {
		t.Fatal(err)
	}
	staged := string(stagedRaw)
	for _, want := range []string{`"zcode"`, `"GLM-5.3-Flash"`, `http://127.0.0.1:43210/v1`, `{env:` + zcodeTokenEnv + `}`} {
		if !strings.Contains(staged, want) {
			t.Fatalf("staged --edit-profile opencode.json missing %q:\n%s", want, staged)
		}
	}
	var cfgSync *SyncFileSpec
	for i := range layout.SyncFiles {
		s := &layout.SyncFiles[i]
		if strings.HasPrefix(s.TargetPath, vault) || s.IsOAuth {
			t.Fatalf("unexpected vault/oauth sync in --edit-profile: %+v", s)
		}
		if s.TargetPath == profPath {
			cfgSync = s
		}
	}
	if cfgSync == nil || cfgSync.TransformBeforeSync == nil {
		t.Fatal("missing TransformBeforeSync for ZCode --edit-profile opencode.json")
	}
	// Simulate user adding a custom permission while running --edit-profile and syncing back.
	var edited map[string]any
	if err := json.Unmarshal(stagedRaw, &edited); err != nil {
		t.Fatal(err)
	}
	edited["theme"] = "dark"
	editedBytes, _ := json.MarshalIndent(edited, "", "  ")
	cleaned, err := cfgSync.TransformBeforeSync(editedBytes)
	if err != nil {
		t.Fatal(err)
	}
	cleanedStr := string(cleaned)
	for _, forbidden := range []string{"127.0.0.1:43210", zcodeTokenEnv, "provider.use", "zcode/GLM-5.3-Flash"} {
		if strings.Contains(cleanedStr, forbidden) {
			t.Fatalf("synced profile config leaked ephemeral ZCode field %q:\n%s", forbidden, cleanedStr)
		}
	}
	if !strings.Contains(cleanedStr, `"theme": "dark"`) {
		t.Fatalf("synced profile config lost user edit:\n%s", cleanedStr)
	}
}
