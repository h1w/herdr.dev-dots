package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestSharedAPIKeyModesAndProviderPoolRouting(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HERDR_POOL_CONFIG_DIR", configDir)
	t.Setenv("HERDR_POOL_DATA_DIR", dataDir)
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("GOOGLE_GENERATIVE_AI_API_KEY", "")
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveRegistry(p, defaultRegistry()); err != nil {
		t.Fatal(err)
	}

	run := func(stdin string, args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		return cmd.CombinedOutput()
	}
	add := func(provider, secret string) APIKeyAccountsView {
		t.Helper()
		out, err := run(secret, provider, "add", "--stdin")
		if err != nil {
			t.Fatalf("add %s key: %v: %s", provider, err, out)
		}
		var result APIKeyConfigView
		if err := json.Unmarshal(out, &result); err != nil || result.Added == nil {
			t.Fatalf("decode added %s key: %v: %s", provider, err, out)
		}
		return *result.Added
	}
	const google = "google-ai-studio"
	const openrouter = "openrouter"
	separate := add(google, "fixture-google-separate-123456")
	pooled := add(google, "fixture-google-pool-123456")
	off := add(google, "fixture-google-off-123456")
	orKey := add(openrouter, "fixture-openrouter-pool-123456")
	if out, err := run("", google, "set", pooled.ID, "--separate-herdr=true"); err == nil {
		t.Fatalf("accepted stale Separate preference while key is Pool: %s", out)
	}
	for _, tc := range []struct {
		id   string
		args []string
	}{{separate.ID, []string{"--pool-mode=separate", "--separate-herdr=true"}}, {off.ID, []string{"--pool-mode=off"}}} {
		out, err := run("", append([]string{google, "set", tc.id}, tc.args...)...)
		if err != nil {
			t.Fatalf("set routing mode for %s: %v: %s", tc.id, err, out)
		}
	}

	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	reg.setOpenCodeAPIAccounts(googleStudioKeys, mustLoadAPIKeys(t, p, googleStudioKeys))
	reg.setOpenCodeAPIAccounts(openRouterKeys, mustLoadAPIKeys(t, p, openRouterKeys))
	ws := WorkspaceResolution{SpaceKey: canonicalPath(t.TempDir()), explicitSpace: true}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	model := ModelInfoSnap{ID: google + "/fixture/model"}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	newRoute := func(id string, pinned bool, policy ResolvedSpacePolicy) apiRoute {
		t.Helper()
		return newAPIRoute(p, ws, reg, policy, googleStudioKeys, id, pinned, nil, model, "")
	}

	// Automatic selection admits only the global Pool member. Pinned routing
	// admits a globally Separate member, while Off remains ineligible.
	auto := newRoute("", false, policy)
	if len(auto.allowed) != 1 || auto.allowed[0] != pooled.ID {
		t.Fatalf("automatic route should contain only the global Pool key: %v", auto.allowed)
	}
	separateRoute := newRoute(separate.ID, true, policy)
	if len(separateRoute.allowed) != 1 || separateRoute.allowed[0] != separate.ID {
		t.Fatalf("pinned route omitted globally Separate key: %v", separateRoute.allowed)
	}
	if got := newRoute(off.ID, true, policy); len(got.allowed) != 0 {
		t.Fatalf("Off key entered pinned route: %v", got.allowed)
	}
	offRoute := newRoute(off.ID, true, policy)

	// A Space may limit a Pool key to Separate. That local rule cannot elevate
	// it above the provider-wide Pool checkbox when the latter is paused.
	sp := defaultSpacePolicy("routing fixture")
	sp.APIKeyModes = map[string]string{pooled.ID: "separate"}
	reg.Spaces[ws.SpaceKey] = sp
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	policy = resolveWorkspacePolicy(reg, nil, ws)
	spaceLimitedRoute := newRoute(pooled.ID, true, policy)
	if len(spaceLimitedRoute.allowed) != 1 || spaceLimitedRoute.allowed[0] != pooled.ID {
		t.Fatalf("Space Separate restriction should allow an explicit Pool key before pause: %v", spaceLimitedRoute.allowed)
	}

	// Keep these route snapshots alive across CLI changes. credentials() must
	// re-read effective settings for each request/retry.
	for _, args := range [][]string{{google, "pool-herdr", "--enabled=false"}} {
		if out, err := run("", args...); err != nil {
			t.Fatalf("pause Google Pool: %v: %s", err, out)
		}
	}
	pausedRegistry, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	pausedRegistry.setOpenCodeAPIAccounts(googleStudioKeys, mustLoadAPIKeys(t, p, googleStudioKeys))
	pausedRegistry.setOpenCodeAPIAccounts(openRouterKeys, mustLoadAPIKeys(t, p, openRouterKeys))
	pausedPolicy := resolveWorkspacePolicy(pausedRegistry, nil, ws)
	if !apiKeyModeAllows(pausedPolicy, separate.ID, true, true, true) {
		t.Fatal("pausing the provider Pool disabled a globally Separate key with its own checkbox on")
	}
	if apiKeyModeAllows(pausedPolicy, pooled.ID, true, true, false) {
		t.Fatal("Space Separate override elevated a globally Pool key above the paused provider Pool")
	}
	if ids, credentials, err := separateRoute.credentials(); err != nil || len(ids) != 1 || credentials[separate.ID].secret != "fixture-google-separate-123456" {
		t.Fatalf("running Separate route lost its key after Pool pause: ids=%v err=%v", ids, err)
	}
	if ids, _, err := spaceLimitedRoute.credentials(); err != nil || len(ids) != 0 {
		t.Fatalf("running Space override route retained Pool key after pause: ids=%v err=%v", ids, err)
	}
	if ids, _, err := auto.credentials(); err != nil || len(ids) != 0 {
		t.Fatalf("running automatic route retained Pool key after pause: ids=%v err=%v", ids, err)
	}
	googleList, err := run("", google, "list")
	if err != nil {
		t.Fatalf("list Google config after pause: %v: %s", err, googleList)
	}
	var googleView APIKeyConfigView
	if err := json.Unmarshal(googleList, &googleView); err != nil || len(googleView.Keys) != 3 {
		t.Fatalf("decode Google config after pause: %v: %s", err, googleList)
	}
	for _, key := range googleView.Keys {
		if !key.Enabled {
			t.Errorf("pool pause changed independent key enabled/Hindsight state for %s", key.ID)
		}
	}
	if out, err := run("", openrouter, "list"); err != nil {
		t.Fatalf("list isolated OpenRouter config: %v: %s", err, out)
	} else {
		var view map[string]any
		if err := json.Unmarshal(out, &view); err != nil || view["pool_herdr_enabled"] != true {
			t.Fatalf("pausing Google changed OpenRouter Pool preference: %v: %s", err, out)
		}
		rows, ok := view["keys"].([]any)
		if !ok || len(rows) != 1 || rows[0].(map[string]any)["id"] != orKey.ID || rows[0].(map[string]any)["pool_mode"] != "pool" {
			t.Fatalf("pausing Google changed OpenRouter membership: %s", out)
		}
	}

	if out, err := run("", google, "pool-herdr", "--enabled=true"); err != nil {
		t.Fatalf("resume Google Pool: %v: %s", err, out)
	}
	if ids, credentials, err := spaceLimitedRoute.credentials(); err != nil || len(ids) != 1 || credentials[pooled.ID].secret != "fixture-google-pool-123456" {
		t.Fatalf("running Space route did not restore Pool key after re-enable: ids=%v err=%v", ids, err)
	}
	if ids, _, err := offRoute.credentials(); err != nil || len(ids) != 0 {
		t.Fatalf("Off key became eligible after re-enable: ids=%v err=%v", ids, err)
	}
}

func mustLoadAPIKeys(t *testing.T, p Paths, provider apiKeyProvider) APIKeyConfig {
	t.Helper()
	cfg, err := loadAPIKeyConfig(p, provider, "")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
