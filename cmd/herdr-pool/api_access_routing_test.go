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

func TestSharedProviderPoolHerdrCLIAndRouting(t *testing.T) {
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
	const customID = "custom-access-fixture"
	if err := os.WriteFile(filepath.Join(configDir, hindroute.ProvidersFile), []byte(`{"providers":[{"id":"`+customID+`","label":"Fixture API","base_url":"https://api.fixture.test/v1","models":[{"id":"vendor/model:free"}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	providers := []string{googleStudioKeys.ID, openRouterKeys.ID, customID}
	keys := map[string]string{}
	run := func(stdin string, args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		return cmd.CombinedOutput()
	}
	for i, provider := range providers {
		secret := "fixture-access-key-" + provider
		var args []string
		args = []string{provider, "add", "--stdin"}
		if out, err := run(secret, args...); err != nil {
			t.Fatalf("seed %s: %v: %s", provider, err, out)
		}
		keys[provider] = secret
		out, err := run("", provider, "list")
		if err != nil {
			t.Fatalf("list %s: %v: %s", provider, err, out)
		}
		var wire map[string]any
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatalf("decode %s list: %v: %s", provider, err, out)
		}
		poolHerdrEnabled, ok := wire["pool_herdr_enabled"].(bool)
		if !ok || !poolHerdrEnabled {
			t.Fatalf("%s must expose pool_herdr_enabled=true as a supported-config capability: %s", provider, out)
		}
		if i == 0 {
			var view APIKeyConfigView
			if err := json.Unmarshal(out, &view); err != nil || len(view.Keys) != 1 {
				t.Fatalf("unexpected %s list: %v: %s", provider, err, out)
			}
			// The per-key selector remains independent from the provider checkbox.
			if view.Keys[0].ManualOnly || !view.Keys[0].AllowHerdr || !view.Keys[0].Enabled {
				t.Fatalf("new key did not join the default Pool: %+v", view.Keys[0])
			}
		}
	}

	// Per-key Separate preference is only editable while the key is Separate.
	google := googleStudioKeys.ID
	list, err := run("", google, "list")
	if err != nil {
		t.Fatal(err)
	}
	var listed APIKeyConfigView
	if err := json.Unmarshal(list, &listed); err != nil || len(listed.Keys) != 1 {
		t.Fatalf("decode Google list: %v: %s", err, list)
	}
	id := listed.Keys[0].ID
	for _, cmd := range [][]string{{google, "set", id, "--separate-herdr=true"}, {google, "pool-herdr", "--enabled=false"}} {
		if out, err := run("", cmd...); err != nil {
			t.Fatalf("set provider pool preference %v: %v: %s", cmd, err, out)
		}
	}
	if out, err := run("", google, "set", id, "--separate-herdr=true"); err == nil {
		t.Fatalf("accepted stale Separate preference while key is in Pool: %s", out)
	}
	out, err := run("", google, "set", id, "--pool-mode=separate", "--separate-herdr=false")
	if err != nil {
		t.Fatalf("atomic Separate mode update: %v: %s", err, out)
	}
	if out, err := run("", google, "set", id, "--separate-herdr=true"); err != nil {
		t.Fatalf("set Separate preference: %v: %s", err, out)
	}
	if out, err := run("", google, "set", id, "--note=retained note"); err != nil {
		t.Fatalf("ordinary edit: %v: %s", err, out)
	}
	if out, err := run("", google, "pool-herdr", "--enabled=false"); err != nil {
		t.Fatalf("pause Google pool: %v: %s", err, out)
	}
	var updated map[string]any
	if err := json.Unmarshal(out, &updated); err != nil || updated["pool_herdr_enabled"] != false {
		t.Fatalf("provider pause did not persist: %v: %s", err, out)
	}
	keyRows, ok := updated["keys"].([]any)
	if !ok || len(keyRows) != 1 {
		t.Fatalf("Google key missing from config view: %s", out)
	}
	key := keyRows[0].(map[string]any)
	if key["pool_mode"] != "separate" || key["separate_herdr_enabled"] != true || key["allow_herdr"] != false || key["manual_only"] != true || key["enabled"] != true {
		t.Fatalf("Separate preference and effective access were not represented independently: %s", out)
	}
	for _, provider := range providers[1:] {
		out, err := run("", provider, "list")
		if err != nil {
			t.Fatalf("list isolated provider %s: %v: %s", provider, err, out)
		}
		var isolated map[string]any
		if err := json.Unmarshal(out, &isolated); err != nil || isolated["pool_herdr_enabled"] != true {
			t.Fatalf("pausing Google changed %s provider preference: %v: %s", provider, err, out)
		}
	}
	if _, err := run("", google, "set", id, "--pool-mode=off"); err != nil {
		t.Fatal(err)
	}
	if out, err := run("", google, "set", id, "--separate-herdr=false"); err == nil {
		t.Fatalf("accepted stale Separate preference while key is Off: %s", out)
	}
	if _, err := run("", google, "set", id, "--pool-mode=separate"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("", google, "set", id, "--note="); err != nil {
		t.Fatal(err)
	}
	list, err = run("", google, "list")
	if err != nil || json.Unmarshal(list, &updated) != nil {
		t.Fatalf("read restored key config: %v: %s", err, list)
	}
	keyRows = updated["keys"].([]any)
	key = keyRows[0].(map[string]any)
	if key["pool_mode"] != "separate" || key["separate_herdr_enabled"] != true || key["allow_herdr"] != false || key["enabled"] != true || updated["pool_herdr_enabled"] != false {
		t.Fatalf("paused pool or saved Separate preference was lost: %s", list)
	}

	// A running OpenCode route must re-read effective settings before each
	// request, so a separate Space override cannot escape a paused provider pool.
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	provider, err := registeredAPIKeyProvider(p, google)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := loadAPIKeyConfig(p, provider, "")
	if err != nil {
		t.Fatal(err)
	}
	reg.setOpenCodeAPIAccounts(provider, cfg)
	ws := WorkspaceResolution{SpaceKey: canonicalPath(t.TempDir()), explicitSpace: true}
	sp := defaultSpacePolicy("paused-pool")
	sp.APIKeyModes = map[string]string{id: "separate"}
	reg.Spaces[ws.SpaceKey] = sp
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	if apiKeyModeAllows(policy, id, true, true, true) {
		t.Fatal("Space Separate override elevated a key above its paused provider pool")
	}
	pausedRoute := newAPIRoute(p, ws, reg, policy, provider, id, true, nil,
		ModelInfoSnap{ID: google + "/vendor/model:free"}, "")
	if ids, _, err := pausedRoute.credentials(); err != nil || len(ids) != 0 {
		t.Fatalf("running route retained a key after provider pool pause: ids=%v err=%v", ids, err)
	}
	// Re-enable at the provider level; Separate is eligible only when pinned.
	if out, err := run("", google, "pool-herdr", "--enabled=true"); err != nil {
		t.Fatalf("re-enable Google pool: %v: %s", err, out)
	}
	reg, err = loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = loadAPIKeyConfig(p, provider, "")
	if err != nil {
		t.Fatal(err)
	}
	reg.setOpenCodeAPIAccounts(provider, cfg)
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	policy = resolveWorkspacePolicy(reg, nil, ws)
	if !apiKeyModeAllows(policy, id, true, true, true) || apiKeyModeAllows(policy, id, false, true, true) {
		t.Fatal("Separate key must be pinned-only after restoring provider pool access")
	}
	pinnedRoute := newAPIRoute(p, ws, reg, policy, provider, id, true, nil,
		ModelInfoSnap{ID: google + "/vendor/model:free"}, "")
	if ids, credentials, err := pinnedRoute.credentials(); err != nil || len(ids) != 1 || credentials[id].secret != keys[google] {
		t.Fatalf("running pinned route did not restore the separately enabled key: ids=%v err=%v", ids, err)
	}
}
