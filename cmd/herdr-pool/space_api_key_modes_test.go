package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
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
	sp.APIKeyModes["gai-pool"] = "pool" // Not a legal persisted restriction.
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
	if apiKeyModeAllows(modern, "gai-1", false, true, true) || apiKeyModeAllows(modern, "gai-1", true, true, true) {
		t.Fatal("a modern Pool mode must not override global manual-only")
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
	registryBefore, err := os.ReadFile(paths.RegistryFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []string{"", "missing=off", "oauth-1=off", "gai-off=separate", "gai-separate=pool"} {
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
