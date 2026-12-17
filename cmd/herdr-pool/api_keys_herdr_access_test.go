package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAPIKeyHerdrAccessPersistence(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	t.Setenv("OPENROUTER_API_KEY", "")
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.ConfigDir, "openrouter.json"), []byte(`{"keys":[{"id":"or-1","api_key":"fixture-secret-123456","enabled":true,"allow_herdr":true},{"id":"or-2","api_key":"","enabled":true,"allow_herdr":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		return cmd.CombinedOutput()
	}
	run := func(args ...string) APIKeyConfigView {
		t.Helper()
		raw, err := call(args...)
		if err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
		var got APIKeyConfigView
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("decode response: %v: %s", err, raw)
		}
		return got
	}
	catalog, err := call("providers")
	var catalogView map[string]any
	if err != nil || json.Unmarshal(catalog, &catalogView) != nil || catalogView["supports_herdr_switches"] != true {
		t.Fatalf("provider catalog did not advertise Herdr switches: %v: %s", err, catalog)
	}
	beforeList := mustReadFile(t, filepath.Join(p.ConfigDir, "openrouter.json"))
	view := run("openrouter", "list")
	if afterList := mustReadFile(t, filepath.Join(p.ConfigDir, "openrouter.json")); string(afterList) != string(beforeList) {
		t.Fatal("listing legacy keys performed a schema migration write")
	}
	if view.PoolHerdrEnabled == nil || !*view.PoolHerdrEnabled || view.Keys[0].PoolMode != "pool" {
		t.Fatalf("default Pool state missing: %+v", view)
	}
	view = run("openrouter", "add", "fixture-override-secret-987654", "--override")
	overrideID := view.OverrideKeys[0].ID
	if _, err := call("openrouter", "set", overrideID, "--override", "--separate-herdr=true"); err == nil {
		t.Fatal("accepted Separate preference edit on an override key")
	}
	if raw, err := call("account-set", "or-1", "--allow-herdr=false"); err != nil {
		t.Fatalf("legacy account-set could not revoke Pool access: %v: %s", err, raw)
	}
	view = run("openrouter", "list")
	if view.Keys[0].PoolMode != "off" || view.Keys[0].AllowHerdr {
		t.Fatalf("legacy revocation did not turn Pool into Off: %+v", view.Keys[0])
	}
	view = run("openrouter", "set", "or-1", "--pool-mode=pool")
	if !view.Keys[0].AllowHerdr {
		t.Fatalf("could not restore Pool access before provider pause: %+v", view.Keys[0])
	}
	run("openrouter", "pool-herdr", "--enabled=false")
	view = run("openrouter", "list")
	if view.PoolHerdrEnabled == nil || *view.PoolHerdrEnabled || view.Keys[0].AllowHerdr || view.Keys[0].PoolMode != "pool" {
		t.Fatalf("paused Pool membership was not preserved: %+v", view.Keys[0])
	}
	view = run("openrouter", "add", "fixture-new-secret-987654", "--pool-mode=pool")
	if view.Added == nil || view.Added.AllowHerdr || view.Added.PoolMode != "pool" {
		t.Fatalf("paused Pool add payload is inconsistent: %+v", view.Added)
	}
	listed := run("openrouter", "list")
	if listed.Keys[2].AllowHerdr || listed.Keys[2].PoolMode != view.Added.PoolMode {
		t.Fatalf("paused Pool added account changed on list: added=%+v listed=%+v", view.Added, listed.Keys[2])
	}
	view = run("openrouter", "add", "fixture-separate-secret-123456", "--pool-mode=separate")
	if view.Added == nil || !view.Added.AllowHerdr || view.Added.PoolMode != "separate" || view.Added.SeparateHerdrEnabled == nil || !*view.Added.SeparateHerdrEnabled {
		t.Fatalf("direct Separate add did not default enabled: %+v", view.Added)
	}
	if _, err := call("openrouter", "set", "or-1", "--separate-herdr=true"); err == nil {
		t.Fatal("accepted stale Separate-only edit for paused Pool key")
	}
	view = run("openrouter", "set", "or-1", "--pool-mode=separate", "--separate-herdr=false")
	if view.Keys[0].AllowHerdr || !view.Keys[0].ManualOnly || view.Keys[0].PoolMode != "separate" || view.Keys[0].SeparateHerdrEnabled == nil || *view.Keys[0].SeparateHerdrEnabled {
		t.Fatalf("Separate preference was not saved as effective access: %+v", view.Keys[0])
	}
	view = run("openrouter", "set", "or-1", "--label=Renamed")
	if view.Keys[0].AllowHerdr || view.Keys[0].PoolMode != "separate" || view.Keys[0].SeparateHerdrEnabled == nil || *view.Keys[0].SeparateHerdrEnabled {
		t.Fatalf("ordinary edit lost Separate preference: %+v", view.Keys[0])
	}
	if raw, err := call("account-set", "or-1", "--allow-herdr=true"); err != nil {
		t.Fatalf("legacy account-set could not enable Separate: %v: %s", err, raw)
	}
	view = run("openrouter", "set", "or-1", "--pool-mode=pool")
	if view.Keys[0].SeparateHerdrEnabled == nil || !*view.Keys[0].SeparateHerdrEnabled {
		t.Fatalf("active legacy Separate preference was not remembered: %+v", view.Keys[0])
	}
	view = run("openrouter", "set", "or-1", "--pool-mode=separate")
	if !view.Keys[0].AllowHerdr || view.Keys[0].SeparateHerdrEnabled == nil || !*view.Keys[0].SeparateHerdrEnabled {
		t.Fatalf("remembered Separate setting was not restored: %+v", view.Keys[0])
	}
	view = run("openrouter", "set", "or-1", "--pool-mode=pool")
	if raw, err := call("account-set", "or-1", "--allow-herdr=true"); err == nil {
		t.Fatalf("legacy account-set bypassed a paused provider Pool setting: %s", raw)
	}
	view = run("openrouter", "set", "or-1", "--pool-mode=off")
	if raw, err := call("account-set", "or-1", "--allow-herdr=true"); err != nil {
		t.Fatalf("legacy account-set could not restore Pool membership: %v: %s", err, raw)
	}
	view = run("openrouter", "list")
	if view.Keys[0].AllowHerdr || view.Keys[0].PoolMode != "pool" {
		t.Fatalf("legacy account-set bypassed disabled provider Pool preference: %+v", view.Keys[0])
	}
	if err := json.Unmarshal(mustReadFile(t, filepath.Join(p.ConfigDir, "openrouter.json")), new(any)); err != nil {
		t.Fatal(err)
	}
}

func TestAPIKeyHerdrPreferenceAppliesOnLoadWithoutWriting(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"keys":[{"id":"or-1","api_key":"fixture-secret-123456","enabled":true,"allow_herdr":true}],"pool_herdr_enabled":false}`)
	path := filepath.Join(p.ConfigDir, "openrouter.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.OpenCodeAPIAccounts) != 1 || reg.OpenCodeAPIAccounts[0].AllowHerdr || !reg.OpenCodeAPIAccounts[0].HerdrPaused {
		t.Fatalf("disabled Pool preference was not effective at runtime: %+v", reg.OpenCodeAPIAccounts)
	}
	after := mustReadFile(t, path)
	if string(after) != string(raw) {
		t.Fatal("loading a preference rewrote the API key config")
	}
}

func TestAPIKeyLegacyAccountSetRestoresManualOnlySeparate(t *testing.T) {
	config, data := t.TempDir(), t.TempDir()
	t.Setenv("HERDR_POOL_CONFIG_DIR", config)
	t.Setenv("HERDR_POOL_DATA_DIR", data)
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(p.ConfigDir, "openrouter.json")
	legacy := `{"keys":[{"id":"or-1","api_key":"fixture-secret-123456","enabled":true,"manual_only":true}]}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestAPIKeysCommandHelper$", "--", "account-set", "or-1", "--allow-herdr=true")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("legacy Separate could not be restored: %v: %s", err, out)
	}
	cfg, err := loadAPIKeyConfig(p, openRouterKeys, "")
	if err != nil || len(cfg.Keys) != 1 || !cfg.Keys[0].AllowHerdr || !cfg.Keys[0].ManualOnly || cfg.Keys[0].configuredPoolMode() != "separate" {
		t.Fatalf("legacy account-set did not restore Separate: %+v, %v", cfg, err)
	}
}

func TestAPIKeyHerdrPausedLegacyModeMarker(t *testing.T) {
	var key APIKeyEntry
	if err := json.Unmarshal([]byte(`{"id":"or-1","api_key":"fixture","enabled":true,"allow_herdr":false,"manual_only":true}`), &key); err != nil {
		t.Fatal(err)
	}
	if mode := key.configuredPoolMode(); mode != "off" {
		t.Fatalf("legacy manual_only without allow_herdr must remain Off, got %q", mode)
	}
	key.PoolMode = "separate"
	if mode := key.configuredPoolMode(); mode != "separate" {
		t.Fatalf("explicit paused Separate marker was lost: %q", mode)
	}
}

func TestAPIKeyHerdrLegacySeparatePreferenceIsRemembered(t *testing.T) {
	key := APIKeyEntry{ID: "or-1", AllowHerdr: true, ManualOnly: true}
	if view := sharedAPIKeyAccountView(key, nil); view.SeparateHerdrEnabled == nil || !*view.SeparateHerdrEnabled {
		t.Fatalf("legacy active Separate preference was not inferred: %+v", view)
	}
	transitionAPIKeyMode(&key, "pool", true, nil)
	if key.SeparateHerdrEnabled == nil || !*key.SeparateHerdrEnabled {
		t.Fatalf("leaving legacy Separate did not remember its enabled preference: %+v", key)
	}
	transitionAPIKeyMode(&key, "off", true, nil)
	transitionAPIKeyMode(&key, "separate", true, nil)
	if !key.AllowHerdr || key.SeparateHerdrEnabled == nil || !*key.SeparateHerdrEnabled {
		t.Fatalf("remembered legacy Separate preference was not restored: %+v", key)
	}
}

func TestAPIKeyHerdrCLIRejectsInvalidCombinations(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	for _, args := range [][]string{
		{"typesafe", "pool-herdr", "--enabled=true"},
		{"openrouter", "pool-herdr"},
		{"openrouter", "pool-herdr", "--enabled=maybe"},
		{"openrouter", "set-all", "--pool-mode=pool", "--separate-herdr=false"},
		{"openrouter", "set", "or-1", "--separate-herdr="},
	} {
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("accepted invalid command %q", strings.Join(args, " "))
		}
		if strings.Contains(string(out), "fixture-secret") {
			t.Fatal("CLI error disclosed a credential")
		}
	}
}

func TestAPIKeySetExpectedPoolModeGuard(t *testing.T) {
	config, data := t.TempDir(), t.TempDir()
	t.Setenv("HERDR_POOL_CONFIG_DIR", config)
	t.Setenv("HERDR_POOL_DATA_DIR", data)
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	t.Setenv("OPENROUTER_API_KEY", "")
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(p.ConfigDir, "openrouter.json")
	if err := os.WriteFile(path, []byte(`{"keys":[{"id":"or-1","api_key":"fixture-secret-123456","enabled":true,"allow_herdr":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		return cmd.CombinedOutput()
	}
	assertNoWrite := func(args ...string) {
		t.Helper()
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		contents := mustReadFile(t, path)
		out, err := call(args...)
		if err == nil || !strings.Contains(string(out), "Herdr mode changed") || !strings.Contains(string(out), "Refresh") {
			t.Fatalf("expected a refresh error, got %v: %s", err, out)
		}
		after, statErr := os.Stat(path)
		if statErr != nil || !os.SameFile(before, after) || string(mustReadFile(t, path)) != string(contents) {
			t.Fatalf("stale mode action wrote config: %v", statErr)
		}
	}
	assertNoWrite("openrouter", "set", "or-1", "--pool-mode=separate", "--expect-pool-mode=off")
	raw, err := call("openrouter", "set", "or-1", "--pool-mode=separate", "--expect-pool-mode=pool")
	if err != nil {
		t.Fatalf("guarded mode update failed: %v: %s", err, raw)
	}
	var view APIKeyConfigView
	if err := json.Unmarshal(raw, &view); err != nil || view.Keys[0].PoolMode != "separate" {
		t.Fatalf("guarded mode update returned wrong mode: %v: %s", err, raw)
	}
	assertNoWrite("openrouter", "set", "or-1", "--pool-mode=off", "--expect-pool-mode=pool")
}

func TestAPIKeySetExpectedPoolModeRejectsInvalidCombinations(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	for _, args := range [][]string{
		{"openrouter", "set", "or-1", "--pool-mode=off", "--expect-pool-mode="},
		{"openrouter", "set", "or-1", "--pool-mode=off", "--expect-pool-mode=typo"},
		{"openrouter", "set", "or-1", "--expect-pool-mode=pool"},
		{"openrouter", "set", "or-1", "--override", "--pool-mode=off", "--expect-pool-mode=pool"},
	} {
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("accepted invalid command %q: %s", strings.Join(args, " "), out)
		}
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
