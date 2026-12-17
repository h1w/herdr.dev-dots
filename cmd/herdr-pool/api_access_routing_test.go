package main

import (
	"os"
	"os/exec"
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

	run := func(args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		return cmd.CombinedOutput()
	}
	const google = "google-ai-studio"
	model := ModelInfoSnap{ID: googleTestModel}
	separate := APIKeyEntry{ID: "gai-separate", APIKey: "fixture-google-separate-123456", Enabled: true,
		AllowHerdr: true, ManualOnly: true, PoolMode: "separate", SeparateHerdrEnabled: boolPtr(true), EnabledModels: []string{model.ID}}
	pooled := APIKeyEntry{ID: "gai-pool", APIKey: "fixture-google-pool-123456", Enabled: true,
		AllowHerdr: true, PoolMode: "pool", EnabledModels: []string{model.ID}}
	off := APIKeyEntry{ID: "gai-off", APIKey: "fixture-google-off-123456", Enabled: true, PoolMode: "off"}
	googleConfig := APIKeyConfig{PoolHerdrEnabled: boolPtr(true), Keys: []APIKeyEntry{separate, pooled, off}}
	orKey := APIKeyEntry{ID: "or-pool", APIKey: "fixture-openrouter-pool-123456", Enabled: true, AllowHerdr: true, PoolMode: "pool"}
	orConfig := APIKeyConfig{PoolHerdrEnabled: boolPtr(true), Keys: []APIKeyEntry{orKey}}
	if err := saveAPIKeyConfig(p, googleStudioKeys, googleConfig); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, openRouterKeys, orConfig); err != nil {
		t.Fatal(err)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	reg.setOpenCodeAPIAccounts(googleStudioKeys, googleConfig)
	reg.setOpenCodeAPIAccounts(openRouterKeys, orConfig)
	ws := WorkspaceResolution{SpaceKey: canonicalPath(t.TempDir()), explicitSpace: true}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	newRoute := func(id string, pinned bool, policy ResolvedSpacePolicy) apiRoute {
		t.Helper()
		return newAPIRoute(p, ws, reg, policy, googleStudioKeys, id, pinned, nil, model, "")
	}

	// Automatic selection admits only the global Pool member. Pinned routing
	// admits a globally Separate member, while Off remains ineligible.
	auto := newRoute("", false, policy)
	if len(auto.allowed) != 1 || auto.allowed[0] != pooled.ID {
		t.Fatalf("automatic route should contain only the global Pool key: route=%v allowed=%v modes=%v", auto.allowed, policy.AllowedAccounts, policy.EffectiveAPIKeyModes)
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
	if out, err := run(google, "pool-herdr", "--enabled=false"); err != nil {
		t.Fatalf("pause Google Pool: %v: %s", err, out)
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
	if !apiKeyModeAllows(pausedPolicy, orKey.ID, false, true, false) {
		t.Fatal("pausing Google changed OpenRouter's effective Pool access")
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
	pausedConfig := mustLoadAPIKeys(t, p, googleStudioKeys)
	if pausedConfig.PoolHerdrEnabled == nil || *pausedConfig.PoolHerdrEnabled {
		t.Fatal("Google Pool pause was not persisted in its provider config")
	}
	for _, key := range pausedConfig.Keys {
		if !key.Enabled {
			t.Errorf("pool pause changed independent key enabled state for %s", key.ID)
		}
	}

	if out, err := run(google, "pool-herdr", "--enabled=true"); err != nil {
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
