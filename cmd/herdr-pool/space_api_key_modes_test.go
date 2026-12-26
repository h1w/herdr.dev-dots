package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"herdr-pool/internal/hindroute"
)

func TestSpaceAPIKeyModesResolveAndBoundGlobalPolicy(t *testing.T) {
	reg := defaultRegistry()
	reg.setOpenCodeAPIAccounts(googleStudioKeys, APIKeyConfig{Keys: []APIKeyEntry{
		{ID: "gai-pool", APIKey: "fixture-gai-pool", AllowHerdr: true},
		{ID: "gai-separate", APIKey: "fixture-gai-separate", AllowHerdr: true, ManualOnly: true},
		{ID: "gai-off", APIKey: "fixture-gai-off", AllowHerdr: false},
	}})
	reg.setOpenCodeAPIAccounts(openRouterKeys, APIKeyConfig{Keys: []APIKeyEntry{{ID: "or-pool", APIKey: "fixture-or", AllowHerdr: true}}})
	customProvider := apiKeyProvider{ID: "fixture-compatible", Label: "Fixture Compatible", Prefix: "fix", OpenCode: true}
	reg.setOpenCodeAPIAccounts(customProvider, APIKeyConfig{Keys: []APIKeyEntry{{ID: "fix-pool", APIKey: "fixture-custom", AllowHerdr: true}}})
	space := canonicalPath(t.TempDir())
	sp := defaultSpacePolicy("fixture")
	sp.APIKeyModes = map[string]string{"gai-pool": "separate", "gai-separate": "off", "gai-off": "separate", "or-pool": "off"}
	reg.Spaces[space] = sp
	policy := resolveSpacePolicyExact(reg, nil, space)
	want := map[string]string{"gai-pool": "separate", "gai-separate": "off", "gai-off": "off", "or-pool": "off", "fix-pool": "pool"}
	if !equalStringMap(policy.EffectiveAPIKeyModes, want) {
		t.Fatalf("effective modes = %#v, want %#v", policy.EffectiveAPIKeyModes, want)
	}
	if !policy.HasOverrides {
		t.Fatal("an API key mode must count as a Space override")
	}
	sp.UseDefaultAccounts = false
	sp.AllowedAccounts = []string{"gai-pool", "gai-separate", "gai-off"}
	reg.Spaces[space] = sp
	policy = resolveSpacePolicyExact(reg, nil, space)
	if policy.EffectiveAPIKeyModes["fix-pool"] != "off" || slices.Contains(policy.AllowedAccounts, "fix-pool") ||
		policy.EffectiveAPIKeyModes["gai-pool"] != "separate" || !slices.Contains(policy.AllowedAccounts, "gai-pool") {
		t.Fatalf("custom-list exclusions must bound effective modes: modes=%v accounts=%v", policy.EffectiveAPIKeyModes, policy.AllowedAccounts)
	}
	sp.APIKeyModes["gai-separate"] = "pool" // Promoting a globally Separate key to Pool in this Space is allowed.
	reg.Spaces[space] = sp
	policy = resolveSpacePolicyExact(reg, nil, space)
	if policy.EffectiveAPIKeyModes["gai-separate"] != "pool" || !slices.Contains(policy.AllowedAccounts, "gai-separate") {
		t.Fatalf("Space Pool promotion of a global Separate key failed: modes=%v accounts=%v", policy.EffectiveAPIKeyModes, policy.AllowedAccounts)
	}
	sp.APIKeyModes["gai-pool"] = "broken" // Malformed persisted mode must fail closed.
	reg.Spaces[space] = sp
	policy = resolveSpacePolicyExact(reg, nil, space)
	if policy.EffectiveAPIKeyModes["gai-pool"] != "off" || slices.Contains(policy.AllowedAccounts, "gai-pool") {
		t.Fatalf("malformed persisted mode must fail closed: modes=%v accounts=%v", policy.EffectiveAPIKeyModes, policy.AllowedAccounts)
	}
	var wire map[string]any
	raw, err := json.Marshal(policy)
	if err != nil || json.Unmarshal(raw, &wire) != nil {
		t.Fatalf("marshal resolved policy: %s (%v)", raw, err)
	}
	if _, ok := wire["effective_api_key_modes"]; !ok {
		t.Fatalf("resolved policy omitted capability signal: %s", raw)
	}
	if _, ok := wire["configured_api_key_modes"]; !ok {
		t.Fatalf("resolved policy omitted configured mode state: %s", raw)
	}
}

func TestConfiguredSpaceAPIKeyModeIncludesMembershipAndRestrictions(t *testing.T) {
	provider := apiKeyProvider{ID: "fixture", OpenCode: true}
	reg := defaultRegistry()
	reg.APIKeyProviders = map[string]apiKeyProvider{"fixture": provider}
	accounts := []Account{
		{ID: "global-pool", Provider: "fixture", Harness: "opencode", AllowHerdr: true},
		{ID: "global-separate", Provider: "fixture", Harness: "opencode", AllowHerdr: true, ManualOnly: true},
		{ID: "global-off", Provider: "fixture", Harness: "opencode"},
		{ID: "pending", Provider: "fixture", Harness: "opencode", Pending: true, AllowHerdr: true},
	}
	reg.OpenCodeAPIAccounts = accounts
	sp := defaultSpacePolicy("fixture")
	sp.APIKeyModes = map[string]string{"global-pool": "off", "global-separate": "off", "global-off": "separate", "pending": "separate"}
	want := map[string]string{"global-pool": "off", "global-separate": "off", "global-off": "off", "pending": "off"}
	for _, account := range accounts {
		if got := configuredSpaceAPIKeyMode(sp, account); got != want[account.ID] {
			t.Errorf("configured mode for %s = %q, want %q", account.ID, got, want[account.ID])
		}
	}
	sp.APIKeyModes = map[string]string{"global-pool": "separate"}
	if got := configuredSpaceAPIKeyMode(sp, accounts[0]); got != "separate" {
		t.Fatalf("local Separate should narrow a global Pool key, got %q", got)
	}
	sp.UseDefaultAccounts = false
	sp.AllowedAccounts = []string{"global-pool"}
	if got := configuredSpaceAPIKeyMode(sp, accounts[1]); got != "off" {
		t.Fatalf("custom base membership exclusion should force Off, got %q", got)
	}
	sp.AllowedAccounts = []string{"global-pool", "global-separate"}
	sp.APIKeyModes = map[string]string{"global-separate": "off"}
	if got := configuredSpaceAPIKeyMode(sp, accounts[1]); got != "off" {
		t.Fatalf("local Off should bound a globally Separate key, got %q", got)
	}
	if err := reg.setSpaceAPISeparateHerdr(&sp, "global-separate=false"); err == nil {
		t.Fatal("Separate Herdr checkbox accepted a key with a local Off restriction")
	}
	sp.APIKeyModes = nil
	if err := reg.setSpaceAPISeparateHerdr(&sp, "global-separate=false"); err != nil {
		t.Fatalf("globally Separate key should accept a local checkbox: %v", err)
	}
	if err := reg.setSpaceAPISeparateHerdr(&sp, "global-off=false"); err == nil {
		t.Fatal("Separate Herdr checkbox accepted a globally Off key")
	}
	if err := reg.setSpaceAPISeparateHerdr(&sp, "pending=false"); err == nil {
		t.Fatal("Separate Herdr checkbox accepted a pending key")
	}
}

func TestSpaceAPIKeyModesBoundPickerAndLegacyPolicies(t *testing.T) {
	reg, status, policy, snaps := googlePickerFixture()
	policy.EffectiveAPIKeyModes = map[string]string{"gai-1": "off", "gai-2": "separate", "or-1": "pool"}
	for i := range status.Accounts {
		if isOpencodeAPIAccount(status.Accounts[i].Harness, status.Accounts[i].Provider) {
			// The policy map is authoritative even when older status objects omit
			// the global UI capability flag.
			status.Accounts[i].SupportsPoolModes = false
		}
	}
	ranked, exhausted, reset := rankAccountsForHarness(reg, status, snaps, policy, "opencode", nil, nil)
	if len(ranked) != 1 || ranked[0].AccountID != "or-1" || len(exhausted) != 0 || reset != "" {
		t.Fatalf("auto rank must contain only Pool keys: ranked=%v exhausted=%v reset=%q", ranked, exhausted, reset)
	}
	models := buildModelsByHarness(status, snaps, policy, "opencode", nil)["opencode"]
	if len(models.Paid) != 0 || !slices.Equal(models.Free, []string{orFree}) {
		t.Fatalf("availability leaked a Separate/Off key: %+v", models)
	}
	catalog := buildOrchestratorCatalog(reg, status, snaps, policy, "opencode", "", nil, nil)
	if got := catalog.ModelsByHarness["opencode"]; len(got) != 1 || got[0].ID != orFree {
		t.Fatalf("JEV catalog included a Separate/Off key: %+v", got)
	}
	legacy := ResolvedSpacePolicy{AllowedAccounts: []string{"gai-1"}}
	if !apiKeyModeAllows(legacy, "gai-1", false, true, false) || apiKeyModeAllows(legacy, "gai-1", false, true, true) {
		t.Fatal("legacy policies should retain global Pool/Separate semantics")
	}
	if !apiKeyModeAllows(legacy, "gai-1", true, true, true) {
		t.Fatal("global manual-only keys should remain selectable when pinned")
	}
	modern := ResolvedSpacePolicy{EffectiveAPIKeyModes: map[string]string{"gai-1": "pool"}}
	if !apiKeyModeAllows(modern, "gai-1", false, true, true) || !apiKeyModeAllows(modern, "gai-1", true, true, true) {
		t.Fatal("a modern Space Pool override must allow automatic and pinned routing for a globally Separate key")
	}
	if apiKeyModeAllows(modern, "gai-1", false, false, true) || apiKeyModeAllows(modern, "gai-1", true, false, true) {
		t.Fatal("a globally paused/disabled key must still be blocked even if EffectiveAPIKeyModes says pool")
	}
	// End-to-end picker & JEV catalog check: global Separate promoted to Space Pool enters auto pool & JEV catalog.
	promotedStatus := status
	promotedStatus.Accounts = slices.Clone(status.Accounts)
	for i := range promotedStatus.Accounts {
		if promotedStatus.Accounts[i].ID == "gai-2" {
			promotedStatus.Accounts[i].ManualOnly = true
			promotedStatus.Accounts[i].AllowHerdr = true
		}
	}
	promotedPolicy := policy
	promotedPolicy.EffectiveAPIKeyModes = map[string]string{"gai-1": "off", "gai-2": "pool", "or-1": "off"}
	promotedPolicy.AllowedAccounts = []string{"gai-2"}
	promotedRanked, _, _ := rankAccountsForHarness(reg, promotedStatus, snaps, promotedPolicy, "opencode", nil, nil)
	if len(promotedRanked) != 1 || promotedRanked[0].AccountID != "gai-2" {
		t.Fatalf("Space-promoted Separate key missing from auto rank: %+v", promotedRanked)
	}
	promotedCatalog := buildOrchestratorCatalog(reg, promotedStatus, snaps, promotedPolicy, "opencode", "", nil, nil)
	if got := promotedCatalog.ModelsByHarness["opencode"]; len(got) == 0 {
		t.Fatalf("Space-promoted Separate key missing from JEV catalog: %+v", promotedCatalog.ModelsByHarness)
	}
	modern.EffectiveAPIKeyModes["gai-1"] = "separate"
	if apiKeyModeAllows(modern, "gai-1", false, true, true) || !apiKeyModeAllows(modern, "gai-1", true, true, true) {
		t.Fatal("modern Separate should require a pinned account and preserve global manual-only")
	}
	if apiKeyModeAllows(ResolvedSpacePolicy{EffectiveAPIKeyModes: map[string]string{}}, "gai-1", true, true, false) ||
		apiKeyModeAllows(ResolvedSpacePolicy{EffectiveAPIKeyModes: map[string]string{"gai-1": "broken"}}, "gai-1", true, true, false) {
		t.Fatal("missing or malformed modern modes must fail closed")
	}
}

func TestSpaceAPIKeyModeCommandPersistenceAndValidation(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	paths, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	reg := defaultRegistry()
	reg.Accounts = []Account{{ID: "oauth-1", Harness: "opencode", Number: 1, Label: "OAuth", AllowHerdr: true}}
	if err := saveRegistry(paths, reg); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(paths, googleStudioKeys, APIKeyConfig{Keys: []APIKeyEntry{
		{ID: "gai-off", APIKey: "fixture-gai-off", Enabled: true, AllowHerdr: false},
		{ID: "gai-separate", APIKey: "fixture-gai-separate", Enabled: true, AllowHerdr: true, ManualOnly: true},
	}}); err != nil {
		t.Fatal(err)
	}
	run := func(stdin string, args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		return cmd.CombinedOutput()
	}
	for _, key := range []string{"fixture-or-1", "fixture-or-2"} {
		if out, err := run(key, "openrouter", "add", "--stdin"); err != nil {
			t.Fatalf("seed OpenRouter key: %v: %s", err, out)
		}
	}
	space := t.TempDir()
	if out, err := run("", "space", "set", space, "--use-default-accounts=false", "--allowed-accounts=or-2", "--api-key-mode=or-1=separate"); err != nil {
		t.Fatalf("set mode: %v: %s", err, out)
	}
	read := func() ResolvedSpacePolicy {
		t.Helper()
		out, err := run("", "space", "get", space)
		if err != nil {
			t.Fatalf("get policy: %v: %s", err, out)
		}
		var result struct{ Policy ResolvedSpacePolicy }
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatalf("decode policy: %v: %s", err, out)
		}
		return result.Policy
	}
	policy := read()
	if policy.EffectiveAPIKeyModes["or-1"] != "separate" || !slices.Contains(policy.AllowedAccounts, "or-1") || !slices.Contains(policy.AllowedAccounts, "or-2") {
		t.Fatalf("separate must append to custom base list and preserve membership: modes=%v accounts=%v", policy.EffectiveAPIKeyModes, policy.AllowedAccounts)
	}
	if out, err := run("", "space", "set", space, "--allowed-accounts=or-2"); err != nil {
		t.Fatalf("change custom base list: %v: %s", err, out)
	}
	policy = read()
	if policy.RawPolicy.APIKeyModes["or-1"] != "separate" || policy.EffectiveAPIKeyModes["or-1"] != "off" || slices.Contains(policy.AllowedAccounts, "or-1") {
		t.Fatalf("base-list exclusion must preserve the restriction and bound effective access: raw=%v modes=%v accounts=%v", policy.RawPolicy.APIKeyModes, policy.EffectiveAPIKeyModes, policy.AllowedAccounts)
	}
	if out, err := run("", "space", "set", space, "--allowed-accounts=or-2,or-1"); err != nil {
		t.Fatalf("restore custom membership: %v: %s", err, out)
	}
	policy = read()
	if policy.EffectiveAPIKeyModes["or-1"] != "separate" || !slices.Contains(policy.AllowedAccounts, "or-1") {
		t.Fatalf("restoring base membership should restore the saved restriction: modes=%v accounts=%v", policy.EffectiveAPIKeyModes, policy.AllowedAccounts)
	}
	if out, err := run("", "space", "set", space, "--api-key-mode=or-1=off"); err != nil {
		t.Fatalf("set off: %v: %s", err, out)
	}
	policy = read()
	if policy.EffectiveAPIKeyModes["or-1"] != "off" || slices.Contains(policy.AllowedAccounts, "or-1") || !slices.Contains(policy.RawPolicy.AllowedAccounts, "or-1") {
		t.Fatalf("off must preserve raw membership while excluding effective access: mode=%q accounts=%v raw=%v", policy.EffectiveAPIKeyModes["or-1"], policy.AllowedAccounts, policy.RawPolicy.AllowedAccounts)
	}
	if out, err := run("", "space", "set", space, "--api-key-mode=or-1=inherit"); err != nil {
		t.Fatalf("inherit: %v: %s", err, out)
	}
	policy = read()
	if policy.EffectiveAPIKeyModes["or-1"] != "pool" || !slices.Contains(policy.AllowedAccounts, "or-1") {
		t.Fatalf("inherit must restore global mode without editing membership: mode=%q accounts=%v", policy.EffectiveAPIKeyModes["or-1"], policy.AllowedAccounts)
	}
	if out, err := run("", "space", "set", space, "--api-key-mode=or-1=pool"); err != nil {
		t.Fatalf("pool on a globally pooled key should succeed: %v: %s", err, out)
	}
	if out, err := run("", "space", "set", space, "--api-key-mode=gai-separate=pool"); err != nil {
		t.Fatalf("promoting a globally Separate key to Pool in a Space should succeed: %v: %s", err, out)
	}
	policy = read()
	if policy.RawPolicy.APIKeyModes["gai-separate"] != "pool" || policy.EffectiveAPIKeyModes["gai-separate"] != "pool" || !slices.Contains(policy.AllowedAccounts, "gai-separate") {
		t.Fatalf("Space Pool promotion did not persist or resolve: raw=%v modes=%v accounts=%v", policy.RawPolicy.APIKeyModes, policy.EffectiveAPIKeyModes, policy.AllowedAccounts)
	}
	if out, err := run("", "space", "set", space, "--api-key-mode=gai-separate=inherit"); err != nil {
		t.Fatalf("inherit on promoted Separate key should restore Separate: %v: %s", err, out)
	}
	policy = read()
	if policy.EffectiveAPIKeyModes["gai-separate"] != "separate" || policy.RawPolicy.APIKeyModes["gai-separate"] != "" {
		t.Fatalf("inherit did not restore global Separate: raw=%v modes=%v", policy.RawPolicy.APIKeyModes, policy.EffectiveAPIKeyModes)
	}
	registryBefore, err := os.ReadFile(paths.RegistryFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []string{"", "missing=off", "oauth-1=off", "gai-off=separate", "gai-off=pool"} {
		out, err := run("", "space", "set", space, "--api-key-mode="+item)
		if err == nil {
			t.Fatalf("invalid or forbidden API mode %q succeeded: %s", item, out)
		}
		registryAfter, readErr := os.ReadFile(paths.RegistryFile)
		if readErr != nil || !slices.Equal(registryBefore, registryAfter) {
			t.Fatalf("rejected mode %q edited registry: read error=%v", item, readErr)
		}
	}
	if out, err := run("", "space", "reset", space); err != nil {
		t.Fatalf("reset: %v: %s", err, out)
	}
	policy = read()
	if policy.HasOverrides || policy.EffectiveAPIKeyModes["or-1"] != "pool" {
		t.Fatalf("reset retained local API mode: %+v", policy)
	}
}

func TestSpaceLocalAPIHerdrFlagsPersistAndResolve(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	paths, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	provider := hindroute.APIProvider{ID: "fixture-compatible", Label: "Fixture", BaseURL: "https://fixture.invalid/v1"}
	emptyProvider := hindroute.APIProvider{ID: "fixture-empty", Label: "Empty Fixture", BaseURL: "https://empty.fixture.invalid/v1"}
	if err := saveAPIProviders(paths.ConfigDir, []hindroute.APIProvider{provider, emptyProvider}); err != nil {
		t.Fatal(err)
	}
	reg := defaultRegistry()
	reg.Accounts = []Account{{ID: "oauth-1", Harness: "opencode", Number: 1, Label: "OAuth", AllowHerdr: true}}
	if err := saveRegistry(paths, reg); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(paths, registeredAPIKeyProviderFrom(provider), APIKeyConfig{Keys: []APIKeyEntry{
		{ID: "api-fixture-compatible-1", APIKey: "fixture-secret-compatible", Enabled: true, AllowHerdr: true},
		{ID: "api-fixture-compatible-2", APIKey: "fixture-secret-compatible-two", Enabled: true, AllowHerdr: true},
		{ID: "api-fixture-compatible-3", APIKey: "fixture-secret-compatible-three", Enabled: true, AllowHerdr: true, ManualOnly: true},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(paths, openRouterKeys, APIKeyConfig{
		Keys:             []APIKeyEntry{{ID: "or-global-pause", APIKey: "fixture-secret-global", Enabled: true, AllowHerdr: false, PoolMode: "pool"}},
		PoolHerdrEnabled: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}
	legacySpaceID := "space-herdr-legacy"
	legacyPolicy := defaultSpacePolicy("legacy")
	legacyPolicy.APIKeyModes = map[string]string{"api-fixture-compatible-1": "separate"}
	reg.Spaces[spaceIDPolicyKey(legacySpaceID)] = legacyPolicy
	if err := saveRegistry(paths, reg); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--", "space"}, args...)...)
		return cmd.CombinedOutput()
	}
	globalSet := func(args ...string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("global API key set %v: %v: %s", args, err, out)
		}
	}
	fallback := t.TempDir()
	const spaceID = "space-herdr-local"
	set := func(args ...string) {
		t.Helper()
		out, err := call(append([]string{"set", fallback, "--space-id=" + spaceID}, args...)...)
		if err != nil {
			t.Fatalf("space set %v: %v: %s", args, err, out)
		}
		var response map[string]json.RawMessage
		if err := json.Unmarshal(out, &response); err != nil {
			t.Fatalf("decode space set response: %v: %s", err, out)
		}
		if _, ok := response["accounts"]; !ok {
			t.Fatalf("space set response omitted current account status: %s", out)
		}
	}
	get := func(id string) ResolvedSpacePolicy {
		t.Helper()
		out, err := call("get", fallback, "--space-id="+id)
		if err != nil {
			t.Fatalf("space get %s: %v: %s", id, err, out)
		}
		var result struct{ Policy ResolvedSpacePolicy }
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatalf("decode policy: %v: %s", err, out)
		}
		return result.Policy
	}
	set("--api-pool-herdr=fixture-compatible=false", "--api-model-sharing=fixture-compatible=separate")
	policy := get(spaceID)
	if policy.RawPolicy.APIPoolHerdrEnabled["fixture-compatible"] || policy.ConfiguredAPIKeyModes["api-fixture-compatible-1"] != "pool" ||
		policy.EffectiveAPIKeyModes["api-fixture-compatible-1"] != "off" {
		t.Fatalf("local provider pause should preserve configured Pool while disabling effective access: %+v", policy)
	}
	if !policy.RawPolicy.UseDefaultAccounts || policy.EffectiveAPIKeyModes["api-fixture-compatible-1"] != "off" {
		t.Fatal("checkbox change must preserve base membership while effective accounts honor the pause")
	}
	if policy.ConfiguredAPIKeyModes["or-global-pause"] != "pool" || policy.EffectiveAPIKeyModes["or-global-pause"] != "off" {
		t.Fatalf("global Pool pause should retain configured mode and disable effective access: configured=%v effective=%v", policy.ConfiguredAPIKeyModes, policy.EffectiveAPIKeyModes)
	}
	if policy.RawPolicy.APIModelSharing["fixture-compatible"] {
		t.Fatalf("Herdr checkbox changes must preserve model-sharing policy: %v", policy.RawPolicy.APIModelSharing)
	}
	set("--api-key-mode=api-fixture-compatible-3=inherit")
	policy = get(spaceID)
	if _, exists := policy.RawPolicy.APISeparateHerdrEnabled["api-fixture-compatible-3"]; exists {
		t.Fatalf("no-op inherit on a globally Separate key should not create a preference: %v", policy.RawPolicy.APISeparateHerdrEnabled)
	}
	legacy := get(legacySpaceID)
	if legacy.ConfiguredAPIKeyModes["api-fixture-compatible-1"] != "separate" || legacy.EffectiveAPIKeyModes["api-fixture-compatible-1"] != "separate" ||
		legacy.RawPolicy.APIPoolHerdrEnabled != nil || legacy.RawPolicy.APISeparateHerdrEnabled != nil {
		t.Fatalf("legacy Space config without Herdr maps should preserve behavior: %+v", legacy)
	}
	set("--api-key-mode=api-fixture-compatible-1=separate")
	policy = get(spaceID)
	if policy.ConfiguredAPIKeyModes["api-fixture-compatible-1"] != "separate" || policy.EffectiveAPIKeyModes["api-fixture-compatible-1"] != "off" ||
		policy.RawPolicy.APISeparateHerdrEnabled["api-fixture-compatible-1"] {
		t.Fatalf("Pool to Separate under a local provider pause should start unchecked: raw=%+v configured=%v effective=%v", policy.RawPolicy, policy.ConfiguredAPIKeyModes, policy.EffectiveAPIKeyModes)
	}
	set("--api-pool-herdr=fixture-compatible=inherit", "--api-separate-herdr=api-fixture-compatible-1=true")
	policy = get(spaceID)
	if policy.EffectiveAPIKeyModes["api-fixture-compatible-1"] != "separate" || !policy.RawPolicy.APISeparateHerdrEnabled["api-fixture-compatible-1"] {
		t.Fatalf("explicit Separate choice should enable and persist: raw=%+v effective=%v", policy.RawPolicy, policy.EffectiveAPIKeyModes)
	}
	set("--api-pool-herdr=fixture-compatible=inherit", "--api-key-mode=api-fixture-compatible-2=separate")
	policy = get(spaceID)
	if _, exists := policy.RawPolicy.APISeparateHerdrEnabled["api-fixture-compatible-2"]; exists {
		t.Fatal("a first Separate transition with an active provider should retain the implicit enabled default")
	}
	set("--api-key-mode=api-fixture-compatible-2=pool")
	set("--api-pool-herdr=fixture-compatible=false")
	set("--api-key-mode=api-fixture-compatible-2=separate")
	policy = get(spaceID)
	if !policy.RawPolicy.APISeparateHerdrEnabled["api-fixture-compatible-2"] || policy.EffectiveAPIKeyModes["api-fixture-compatible-2"] != "separate" {
		t.Fatalf("implicit enabled Separate preference should be snapshotted across mode changes: raw=%v effective=%v", policy.RawPolicy.APISeparateHerdrEnabled, policy.EffectiveAPIKeyModes)
	}
	set("--api-key-mode=api-fixture-compatible-1=off")
	set("--api-key-mode=api-fixture-compatible-1=separate")
	policy = get(spaceID)
	if policy.EffectiveAPIKeyModes["api-fixture-compatible-1"] != "separate" || !policy.RawPolicy.APISeparateHerdrEnabled["api-fixture-compatible-1"] {
		t.Fatalf("mode changes should preserve explicit Separate enablement: raw=%+v effective=%v", policy.RawPolicy, policy.EffectiveAPIKeyModes)
	}
	otherSpace := get("another-space")
	if _, exists := otherSpace.RawPolicy.APIPoolHerdrEnabled["fixture-compatible"]; exists || otherSpace.EffectiveAPIKeyModes["api-fixture-compatible-1"] != "pool" {
		t.Fatalf("local provider preference leaked across Space IDs: raw=%v effective=%v", otherSpace.RawPolicy.APIPoolHerdrEnabled, otherSpace.EffectiveAPIKeyModes)
	}
	legacyFolder := t.TempDir()
	if out, err := call("set", legacyFolder, "--api-pool-herdr=fixture-compatible=false", "--api-key-mode=api-fixture-compatible-1=separate"); err != nil {
		t.Fatalf("seed folder policy for adoption: %v: %s", err, out)
	}
	if out, err := call("set", legacyFolder, "--space-id=adopted-space", "--adopt-folder-policy", "--api-pool-herdr=fixture-compatible=inherit", "--api-key-mode=api-fixture-compatible-1=off"); err != nil {
		t.Fatalf("adopt and clear cloned provider preference: %v: %s", err, out)
	}
	pathPolicy := func() ResolvedSpacePolicy {
		t.Helper()
		out, err := call("get", legacyFolder)
		if err != nil {
			t.Fatalf("read folder policy: %v: %s", err, out)
		}
		var result struct{ Policy ResolvedSpacePolicy }
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatalf("decode folder policy: %v: %s", err, out)
		}
		return result.Policy
	}
	adoptSourcePolicy := pathPolicy()
	if paused, exists := adoptSourcePolicy.RawPolicy.APIPoolHerdrEnabled["fixture-compatible"]; !exists || paused != false || adoptSourcePolicy.RawPolicy.APIKeyModes["api-fixture-compatible-1"] != "separate" {
		t.Fatal("adopting a Space policy and editing its cloned maps mutated the source folder policy")
	}
	defaultID := "space-herdr-default"
	out, err := call("set", fallback, "--space-id="+defaultID, "--api-pool-herdr=fixture-empty=false")
	if err != nil {
		t.Fatalf("pause provider with no current keys: %v: %s", err, out)
	}
	emptyProviderPolicy := get(defaultID)
	if paused, exists := emptyProviderPolicy.RawPolicy.APIPoolHerdrEnabled["fixture-empty"]; !exists || paused != false {
		t.Fatalf("provider pause should persist even before it has keys: %v", emptyProviderPolicy.RawPolicy.APIPoolHerdrEnabled)
	}
	if out, err := call("set", fallback, "--space-id="+defaultID, "--api-pool-herdr=fixture-empty=true"); err != nil {
		t.Fatalf("clear empty provider pause: %v: %s", err, out)
	}
	for _, value := range []string{"false", "true"} {
		out, err := call("set", fallback, "--space-id="+defaultID, "--api-pool-herdr=fixture-compatible="+value)
		if err != nil {
			t.Fatalf("set Pool preference %s: %v: %s", value, err, out)
		}
	}
	if policy := get(defaultID); policy.HasOverrides || len(policy.RawPolicy.APIPoolHerdrEnabled) != 0 {
		t.Fatalf("Pool true should clear the local override for an otherwise default Space: %+v", policy)
	}
	pausedID := "space-herdr-globally-paused"
	globalSet("fixture-compatible", "pool-herdr", "--enabled=false")
	globalConfigPath := filepath.Join(paths.ConfigDir, "fixture-compatible.json")
	globalConfigBeforeSpaceChange, err := os.ReadFile(globalConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	out, err = call("set", fallback, "--space-id="+pausedID, "--api-key-mode=api-fixture-compatible-1=separate")
	if err != nil {
		t.Fatalf("prepare Separate mode while global Pool is paused: %v: %s", err, out)
	}
	pausedPolicy := get(pausedID)
	pausedSeparateChoice, hasPausedSeparateChoice := pausedPolicy.RawPolicy.APISeparateHerdrEnabled["api-fixture-compatible-1"]
	if pausedPolicy.ConfiguredAPIKeyModes["api-fixture-compatible-1"] != "separate" || pausedPolicy.EffectiveAPIKeyModes["api-fixture-compatible-1"] != "off" ||
		!hasPausedSeparateChoice || pausedSeparateChoice {
		t.Fatalf("globally paused Pool to Separate should remain inaccessible and start unchecked: configured=%v effective=%v prefs=%v", pausedPolicy.ConfiguredAPIKeyModes, pausedPolicy.EffectiveAPIKeyModes, pausedPolicy.RawPolicy.APISeparateHerdrEnabled)
	}
	globalConfigAfterSpaceChange, err := os.ReadFile(globalConfigPath)
	if err != nil || !slices.Equal(globalConfigBeforeSpaceChange, globalConfigAfterSpaceChange) {
		t.Fatalf("Space mode change edited global provider config: read error=%v", err)
	}
	globalSet("fixture-compatible", "set", "api-fixture-compatible-3", "--pool-mode=separate", "--separate-herdr=false")
	globalConfigBeforeManualChange, err := os.ReadFile(globalConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	out, err = call("set", fallback, "--space-id="+pausedID, "--api-key-mode=api-fixture-compatible-3=separate")
	if err != nil {
		t.Fatalf("prepare Separate mode while global manual access is paused: %v: %s", err, out)
	}
	pausedPolicy = get(pausedID)
	if pausedPolicy.ConfiguredAPIKeyModes["api-fixture-compatible-3"] != "separate" || pausedPolicy.EffectiveAPIKeyModes["api-fixture-compatible-3"] != "off" {
		t.Fatalf("globally paused manual key should accept local Separate without granting access: configured=%v effective=%v", pausedPolicy.ConfiguredAPIKeyModes, pausedPolicy.EffectiveAPIKeyModes)
	}
	globalConfigAfterManualSpaceChange, err := os.ReadFile(globalConfigPath)
	if err != nil || !slices.Equal(globalConfigBeforeManualChange, globalConfigAfterManualSpaceChange) {
		t.Fatalf("Space Separate change edited global manual config: read error=%v", err)
	}
	globalSet("fixture-compatible", "pool-herdr", "--enabled=true")
	globalSet("fixture-compatible", "set", "api-fixture-compatible-3", "--pool-mode=separate", "--separate-herdr=true")
	pausedPolicy = get(pausedID)
	if pausedPolicy.EffectiveAPIKeyModes["api-fixture-compatible-1"] != "off" || pausedPolicy.EffectiveAPIKeyModes["api-fixture-compatible-3"] != "separate" {
		t.Fatalf("local mode choices should persist after global access is restored: modes=%v", pausedPolicy.EffectiveAPIKeyModes)
	}
	for _, args := range [][]string{{"--api-pool-herdr=missing-provider=false"}, {"--api-separate-herdr=missing-account=false"}, {"--api-separate-herdr=api-fixture-compatible-2=nope"}} {
		if out, err := call(append([]string{"set", fallback, "--space-id=" + spaceID}, args...)...); err == nil {
			t.Fatalf("invalid local Herdr flag %v succeeded: %s", args, out)
		}
	}
	cleanID := "space-herdr-clean-inherit"
	cleanSet := func(args ...string) {
		t.Helper()
		out, err := call(append([]string{"set", fallback, "--space-id=" + cleanID}, args...)...)
		if err != nil {
			t.Fatalf("clean Space set %v: %v: %s", args, err, out)
		}
	}
	cleanSet("--api-key-mode=api-fixture-compatible-1=separate")
	cleanSet("--api-pool-herdr=fixture-compatible=false")
	cleanSet("--api-separate-herdr=api-fixture-compatible-1=false")
	cleanSet("--api-pool-herdr=fixture-compatible=inherit", "--api-separate-herdr=api-fixture-compatible-1=inherit")
	cleanSet("--api-key-mode=api-fixture-compatible-1=inherit")
	cleanPolicy := get(cleanID)
	if cleanPolicy.HasOverrides || len(cleanPolicy.RawPolicy.APIKeyModes) != 0 || len(cleanPolicy.RawPolicy.APIPoolHerdrEnabled) != 0 || len(cleanPolicy.RawPolicy.APISeparateHerdrEnabled) != 0 {
		t.Fatalf("inherit should cleanly remove all local overrides: %+v", cleanPolicy)
	}
	cleanSet("--api-key-mode=api-fixture-compatible-1=separate")
	cleanSet("--api-separate-herdr=api-fixture-compatible-1=false")
	cleanSet("--api-key-mode=api-fixture-compatible-1=off")
	cleanSet("--api-key-mode=api-fixture-compatible-1=separate")
	cleanPolicy = get(cleanID)
	if enabled, exists := cleanPolicy.RawPolicy.APISeparateHerdrEnabled["api-fixture-compatible-1"]; !exists || enabled || cleanPolicy.EffectiveAPIKeyModes["api-fixture-compatible-1"] != "off" {
		t.Fatalf("explicit false Separate preference should survive deliberate mode changes: raw=%v effective=%v", cleanPolicy.RawPolicy.APISeparateHerdrEnabled, cleanPolicy.EffectiveAPIKeyModes)
	}
	out, err = call("reset", fallback, "--space-id="+spaceID)
	if err != nil {
		t.Fatalf("reset local Herdr policy: %v: %s", err, out)
	}
	var resetResponse map[string]json.RawMessage
	if err := json.Unmarshal(out, &resetResponse); err != nil {
		t.Fatalf("decode space reset response: %v: %s", err, out)
	}
	if _, ok := resetResponse["accounts"]; !ok {
		t.Fatalf("space reset response omitted current account status: %s", out)
	}
	if policy := get(spaceID); policy.HasOverrides || len(policy.RawPolicy.APIPoolHerdrEnabled) != 0 || len(policy.RawPolicy.APISeparateHerdrEnabled) != 0 {
		t.Fatalf("Space reset retained local Herdr preferences: %+v", policy)
	}
}

func TestSpaceIDPolicyUsesEffectiveFolderWithoutChangingPathPolicies(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	run := func(args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--", "space"}, args...)...)
		return cmd.CombinedOutput()
	}
	decode := func(out []byte) map[string]any {
		t.Helper()
		var result map[string]any
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatalf("decode Pool result: %v: %s", err, out)
		}
		return result
	}

	fallback := t.TempDir()
	effective := t.TempDir()
	if out, err := run("set", fallback, "--use-default-profiles=false", "--allowed-profiles=codex/developer"); err != nil {
		t.Fatalf("seed exact path policy: %v: %s", err, out)
	}
	out, err := run("set", fallback, "--space-id=space-a", "--folder="+effective,
		"--use-default-profiles=false", "--allowed-profiles=codex/reviewer")
	if err != nil {
		t.Fatalf("set ID-scoped policy and folder: %v: %s", err, out)
	}
	set := decode(out)
	workspace := set["workspace"].(map[string]any)
	policy := set["policy"].(map[string]any)
	if workspace["space_key"] != effective || workspace["space_id"] != "space-a" || policy["space_key"] != effective || policy["space_id"] != "space-a" || policy["folder"] != effective {
		t.Fatalf("ID policy paths must stay real and disclose the folder override: workspace=%v policy=%v", workspace, policy)
	}

	out, err = run("get", fallback, "--space-id=space-a")
	if err != nil {
		t.Fatalf("get ID policy with fallback folder: %v: %s", err, out)
	}
	got := decode(out)["policy"].(map[string]any)
	raw := got["raw_policy"].(map[string]any)
	if got["space_key"] != effective || got["space_id"] != "space-a" || raw["folder"] != effective || raw["allowed_profiles"].([]any)[0] != "codex/reviewer" {
		t.Fatalf("get must resolve the ID policy, not the legacy path policy: %v", got)
	}

	out, err = run("get", fallback)
	if err != nil {
		t.Fatalf("get path policy without ID: %v: %s", err, out)
	}
	pathPolicy := decode(out)["policy"].(map[string]any)
	pathRaw := pathPolicy["raw_policy"].(map[string]any)
	if pathPolicy["space_key"] != fallback || pathPolicy["space_id"] != nil || pathRaw["allowed_profiles"].([]any)[0] != "codex/developer" {
		t.Fatalf("no-ID CLI policy must remain exact-path scoped: %v", pathPolicy)
	}

	out, err = run("get", fallback, "--space-id=space-b")
	if err != nil {
		t.Fatalf("get unconfigured ID policy: %v: %s", err, out)
	}
	if decode(out)["policy"].(map[string]any)["legacy_policy_available"] != true {
		t.Fatalf("exact legacy policy should be offered explicitly for adoption: %s", out)
	}
	if out, err = run("set", fallback, "--space-id=space-b", "--adopt-folder-policy"); err != nil {
		t.Fatalf("explicit adoption: %v: %s", err, out)
	}
	if out, err = run("set", fallback, "--space-id=space-b", "--adopt-folder-policy"); err == nil {
		t.Fatalf("second adoption must refuse to overwrite existing ID policy: %s", out)
	}
	adopted := decode(mustRunSpace(t, run, "get", fallback, "--space-id=space-b"))["policy"].(map[string]any)
	if adopted["raw_policy"].(map[string]any)["allowed_profiles"].([]any)[0] != "codex/developer" {
		t.Fatalf("adopted policy did not retain the exact legacy restriction: %v", adopted)
	}
	other := decode(mustRunSpace(t, run, "get", fallback, "--space-id=space-c"))["policy"].(map[string]any)
	if other["raw_policy"].(map[string]any)["allowed_profiles"] != nil {
		t.Fatalf("another ID must not inherit adopted or legacy policy: %v", other)
	}

	out, err = run("set", fallback, "--space-id=space-a", "--folder=")
	if err != nil {
		t.Fatalf("clear only the folder override: %v: %s", err, out)
	}
	cleared := decode(out)
	clearedWorkspace := cleared["workspace"].(map[string]any)
	clearedPolicy := cleared["policy"].(map[string]any)
	clearedRaw := clearedPolicy["raw_policy"].(map[string]any)
	if clearedWorkspace["space_key"] != fallback || clearedPolicy["folder"] != nil || clearedRaw["allowed_profiles"].([]any)[0] != "codex/reviewer" {
		t.Fatalf("clearing folder must preserve policy and restore fallback path: workspace=%v policy=%v", clearedWorkspace, clearedPolicy)
	}
	if out, err = run("reset", fallback, "--space-id=space-a"); err != nil {
		t.Fatalf("reset ID policy: %v: %s", err, out)
	}
}

func mustRunSpace(t *testing.T, run func(...string) ([]byte, error), args ...string) []byte {
	t.Helper()
	out, err := run(args...)
	if err != nil {
		t.Fatalf("space command %v: %v: %s", args, err, out)
	}
	return out
}

func equalStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range b {
		if a[key] != value {
			return false
		}
	}
	return true
}

func TestSpaceAccountListRestoresProviderPauses(t *testing.T) {
	paused := func(providerFlags map[string]bool) bool {
		enabled, ok := providerFlags["openrouter"]
		return ok && !enabled
	}
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	paths, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(paths, openRouterKeys, APIKeyConfig{Keys: []APIKeyEntry{
		{ID: "or-1", APIKey: "fixture-or-1", Enabled: true, AllowHerdr: true},
		{ID: "or-2", APIKey: "fixture-or-2", Enabled: true, AllowHerdr: true},
	}}); err != nil {
		t.Fatal(err)
	}
	space := t.TempDir()
	run := func(args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		return cmd.CombinedOutput()
	}
	set := func(args ...string) {
		t.Helper()
		out, err := run(append([]string{"space", "set", space, "--space-id=space-transition"}, args...)...)
		if err != nil {
			t.Fatalf("space set %v: %v: %s", args, err, out)
		}
	}
	get := func() ResolvedSpacePolicy {
		t.Helper()
		out, err := run("space", "get", space, "--space-id=space-transition")
		if err != nil {
			t.Fatalf("space get: %v: %s", err, out)
		}
		var result struct{ Policy ResolvedSpacePolicy }
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatalf("decode policy: %v: %s", err, out)
		}
		return result.Policy
	}

	set("--use-default-accounts=false", "--allowed-accounts=or-1,or-2", "--api-pool-herdr=openrouter=false")
	policy := get()
	if policy.RawPolicy.UseDefaultAccounts || !paused(policy.RawPolicy.APIPoolHerdrEnabled) ||
		len(policy.RawPolicy.DormantAPIPoolHerdrEnabled) != 0 || policy.EffectiveAPIKeyModes["or-1"] != "off" {
		t.Fatalf("custom list should own its Pool pause: raw=%+v effective=%v", policy.RawPolicy, policy.EffectiveAPIKeyModes)
	}

	set("--use-default-accounts=true")
	policy = get()
	if !policy.RawPolicy.UseDefaultAccounts || len(policy.RawPolicy.APIPoolHerdrEnabled) != 0 ||
		!paused(policy.RawPolicy.DormantAPIPoolHerdrEnabled) || policy.EffectiveAPIKeyModes["or-1"] != "pool" {
		t.Fatalf("global list should suspend the saved pause: raw=%+v effective=%v", policy.RawPolicy, policy.EffectiveAPIKeyModes)
	}

	// An explicit pause chosen while global must stay active and effective.
	set("--api-pool-herdr=openrouter=false")
	policy = get()
	if !paused(policy.RawPolicy.APIPoolHerdrEnabled) ||
		!paused(policy.RawPolicy.DormantAPIPoolHerdrEnabled) || policy.EffectiveAPIKeyModes["or-1"] != "off" {
		t.Fatalf("explicit global-list pause was not effective: raw=%+v effective=%v", policy.RawPolicy, policy.EffectiveAPIKeyModes)
	}

	// Clearing the active switch leaves the dormant local preference alone.
	set("--api-pool-herdr=openrouter=inherit")
	policy = get()
	if _, exists := policy.RawPolicy.APIPoolHerdrEnabled["openrouter"]; exists ||
		!paused(policy.RawPolicy.DormantAPIPoolHerdrEnabled) || policy.EffectiveAPIKeyModes["or-1"] != "pool" {
		t.Fatalf("inheriting global access should keep the dormant pause: raw=%+v effective=%v", policy.RawPolicy, policy.EffectiveAPIKeyModes)
	}

	set("--use-default-accounts=false")
	policy = get()
	if policy.RawPolicy.UseDefaultAccounts || !paused(policy.RawPolicy.APIPoolHerdrEnabled) ||
		len(policy.RawPolicy.DormantAPIPoolHerdrEnabled) != 0 || policy.EffectiveAPIKeyModes["or-1"] != "off" {
		t.Fatalf("custom list should restore the saved pause: raw=%+v effective=%v", policy.RawPolicy, policy.EffectiveAPIKeyModes)
	}

	// The empty list has no JSON array or other overrides to keep its
	// Space policy alive. It still needs to survive a round trip.
	set("--api-pool-herdr=openrouter=true", "--allowed-accounts=none")
	set("--use-default-accounts=true")
	policy = get()
	if !policy.RawPolicy.HasSavedAccountList || len(policy.RawPolicy.AllowedAccounts) != 0 ||
		len(policy.RawPolicy.DormantAPIPoolHerdrEnabled) != 0 || policy.EffectiveAPIKeyModes["or-1"] != "pool" {
		t.Fatalf("empty membership was not preserved: %+v", policy.RawPolicy)
	}
	set("--use-default-accounts=false")
	policy = get()
	if policy.RawPolicy.HasSavedAccountList || len(policy.AllowedAccounts) != 0 || policy.EffectiveAPIKeyModes["or-1"] != "off" {
		t.Fatalf("empty custom list restored as %+v", policy)
	}
}

func TestDormantPoolPauseKeepsPathPolicyOverride(t *testing.T) {
	root := canonicalPath(t.TempDir())
	child := filepath.Join(root, "child")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	reg := defaultRegistry()
	reg.Spaces[root] = SpacePolicy{
		Label: "parent", UseDefaultProfiles: true, UseDefaultAccounts: false,
		AllowedAccounts: []string{"parent-account"},
	}
	reg.Spaces[child] = SpacePolicy{
		UseDefaultProfiles: true, UseDefaultAccounts: true,
		DormantAPIPoolHerdrEnabled: map[string]bool{"fixture-provider": false},
	}
	if !spacePolicyHasOverrides(reg.Spaces[child]) {
		t.Fatal("a dormant Pool pause must keep the path policy from being dropped")
	}
	policy := resolveSpacePolicy(reg, nil, child)
	enabled, ok := policy.RawPolicy.DormantAPIPoolHerdrEnabled["fixture-provider"]
	if policy.InheritedFrom != "" || !policy.RawPolicy.UseDefaultAccounts || !ok || enabled {
		t.Fatalf("path policy fell back to its ancestor instead of keeping the dormant pause: %+v", policy)
	}
}
