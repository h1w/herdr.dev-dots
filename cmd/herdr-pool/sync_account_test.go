package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyncAccountCommandHelper(t *testing.T) {
	if os.Getenv("HERDR_POOL_TEST_SYNC_HELPER") != "1" {
		return
	}
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range os.Args {
		if arg == "--" {
			cmdSyncAccount(p, os.Args[i+1:])
			os.Exit(0)
		}
	}
	t.Fatal("missing sync-account args")
}

func TestSyncAccountCreatesPendingAccountsWithoutCredentials(t *testing.T) {
	config, data := t.TempDir(), t.TempDir()
	cmd := func(args ...string) ([]byte, error) {
		c := exec.Command(os.Args[0], append([]string{"-test.run=^TestSyncAccountCommandHelper$", "--"}, args...)...)
		c.Env = append(os.Environ(), "HERDR_POOL_CONFIG_DIR="+config, "HERDR_POOL_DATA_DIR="+data, "HERDR_POOL_TEST_SYNC_HELPER=1")
		return c.CombinedOutput()
	}
	ordinary := `{"id":"zcode-7","harness":"zcode","number":7,"label":"Zed","show_usage":true,"allow_herdr":true,"enabled_models":[],"disabled_efforts":{}}`
	raw, err := cmd("--json=" + ordinary)
	var created map[string]any
	if err != nil || json.Unmarshal(raw, &created) != nil || created["created"] != true || created["id"] != "zcode-7" {
		t.Fatalf("sync ordinary: %v: %s", err, raw)
	}
	p := Paths{ConfigDir: config, RegistryFile: filepath.Join(config, "accounts.json"), LockFile: filepath.Join(config, ".lock")}
	reg, err := loadRegistry(p)
	if err != nil || len(reg.Accounts) != 1 || !reg.Accounts[0].Pending {
		t.Fatalf("pending account: %+v, %v", reg.Accounts, err)
	}
	if _, err := os.Stat(p.VaultPath("zcode-7")); !os.IsNotExist(err) {
		t.Fatalf("sync created a vault: %v", err)
	}
	if _, err := cmd("--json=" + ordinary); err == nil {
		t.Fatal("duplicate account accepted")
	}
	bad := strings.Replace(ordinary, `"disabled_efforts":{}`, `"disabled_efforts":{},"secret":"x"`, 1)
	if _, err := cmd("--json=" + bad); err == nil {
		t.Fatal("unknown JSON field accepted")
	}
	if _, err := decodeSyncedAccount(config, strings.Replace(ordinary, `"zcode-7"`, `"zcode-7","manual_only":true`, 1)); err == nil {
		t.Fatal("manual_only accepted on an ordinary account")
	}
}

func TestSyncAccountAPIKeyPendingAndBinding(t *testing.T) {
	config, data := t.TempDir(), t.TempDir()
	cmd := func(stdin string, args ...string) ([]byte, error) {
		c := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		c.Stdin = strings.NewReader(stdin)
		c.Env = append(os.Environ(), "HERDR_POOL_CONFIG_DIR="+config, "HERDR_POOL_DATA_DIR="+data, "HERDR_POOL_TEST_API_KEYS_HELPER=1")
		return c.CombinedOutput()
	}
	obj := `{"id":"or-3","harness":"opencode","number":3,"label":"Pending","show_usage":false,"allow_herdr":true,"manual_only":true,"enabled_models":["openrouter/vendor/model"],"disabled_efforts":{},"provider":"openrouter","enabled":true,"note":"later","override":false,"share_models":false}`
	if _, err := decodeSyncedAccount(config, strings.Replace(obj, `"override":false`, `"override":true`, 1)); err == nil {
		t.Fatal("manual_only accepted on service override")
	}
	raw, err := cmd("", "sync-account", "--json="+obj)
	if err != nil {
		t.Fatalf("sync API account: %v: %s", err, raw)
	}
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil || result["id"] != "or-3" || result["created"] != true {
		t.Fatalf("result: %s", raw)
	}
	p := Paths{ConfigDir: config, RegistryFile: filepath.Join(config, "accounts.json"), LockFile: filepath.Join(config, ".lock")}
	cfg, err := loadAPIKeyConfig(p, openRouterKeys, "")
	if err != nil || len(cfg.Keys) != 1 || cfg.Keys[0].APIKey != "" || cfg.Keys[0].Note != "later" || cfg.SharedModels == nil || len(*cfg.SharedModels) != 1 || cfg.OverrideEnabled {
		t.Fatalf("pending config: %+v, %v", cfg, err)
	}
	reg, err := loadRegistry(p)
	if err != nil || len(reg.routingAccounts()) != 0 {
		t.Fatalf("pending key routed: %+v, %v", reg.routingAccounts(), err)
	}
	views := apiKeyAccountViews(cfg.Keys, nil)
	if len(views) != 1 || !views[0].Pending || !views[0].ManualOnly {
		t.Fatalf("pending view: %+v", views)
	}
	secret := "local-only-secret-abcdefgh"
	raw, err = cmd(secret, "openrouter", "add", "--stdin", "--pending-id=or-3")
	if err != nil || strings.Contains(string(raw), secret) {
		t.Fatalf("bind key disclosed or failed: %v: %s", err, raw)
	}
	cfg, err = loadAPIKeyConfig(p, openRouterKeys, "")
	if err != nil || cfg.Keys[0].APIKey != secret || cfg.Keys[0].Note != "later" || !cfg.Keys[0].ManualOnly || !cfg.Keys[0].AllowHerdr {
		t.Fatalf("key not bound preserving settings: %+v, %v", cfg, err)
	}

	google := `{"id":"gai-4","harness":"opencode","number":4,"label":"Reserved","show_usage":false,"allow_herdr":true,"manual_only":true,"enabled_models":["google/gemini-text"],"disabled_efforts":{},"provider":"google-ai-studio","enabled":false,"override":false}`
	if out, err := cmd("", "sync-account", "--json="+google); err != nil {
		t.Fatalf("create separate key: %v: %s", err, out)
	}
	if _, err := cmd(secret, "google-ai-studio", "add", "--stdin", "--pending-id=gai-4", "--pool-mode=pool"); err == nil {
		t.Fatal("pending key's mode could be changed while binding the credential")
	}
	if _, err := cmd(secret, "google-ai-studio", "add", "--stdin", "--pending-id=gai-4"); err != nil {
		t.Fatalf("bind Google key: %v", err)
	}
	cfg, err = loadAPIKeyConfig(p, googleStudioKeys, "")
	if err != nil || len(cfg.Keys) != 1 || !cfg.Keys[0].ManualOnly || !cfg.Keys[0].AllowHerdr || cfg.Keys[0].Enabled {
		t.Fatal("binding the Google key changed its Herdr or Hindsight permissions")
	}
}

func TestSyncAccountPreservesDormantSeparatePreference(t *testing.T) {
	config, data := t.TempDir(), t.TempDir()
	cmd := func(args ...string) ([]byte, error) {
		c := exec.Command(os.Args[0], append([]string{"-test.run=^TestSyncAccountCommandHelper$", "--"}, args...)...)
		c.Env = append(os.Environ(), "HERDR_POOL_CONFIG_DIR="+config, "HERDR_POOL_DATA_DIR="+data, "HERDR_POOL_TEST_SYNC_HELPER=1")
		return c.CombinedOutput()
	}
	p := Paths{ConfigDir: config, RegistryFile: filepath.Join(config, "accounts.json"), LockFile: filepath.Join(config, ".lock")}
	if err := saveAPIKeyConfig(p, openRouterKeys, APIKeyConfig{Keys: []APIKeyEntry{}, PoolHerdrEnabled: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	base := `"harness":"opencode","show_usage":false,"enabled_models":[],"disabled_efforts":{},"provider":"openrouter","enabled":true,"override":false`
	pool := `{"id":"or-3","number":3,"label":"Pool","allow_herdr":false,"pool_mode":"pool","separate_herdr_enabled":false,` + base + `}`
	if _, err := cmd("--json=" + pool); err != nil {
		t.Fatalf("sync paused Pool with dormant Separate preference: %v", err)
	}
	off := `{"id":"or-4","number":4,"label":"Off","allow_herdr":false,"pool_mode":"off","separate_herdr_enabled":true,` + base + `}`
	if _, err := cmd("--json=" + off); err != nil {
		t.Fatalf("sync Off with dormant Separate preference: %v", err)
	}
	inconsistent := `{"id":"or-5","number":5,"label":"Separate","allow_herdr":false,"pool_mode":"separate","separate_herdr_enabled":true,` + base + `}`
	if _, err := cmd("--json=" + inconsistent); err == nil {
		t.Fatal("sync accepted Separate access enabled while source allow_herdr was false")
	}
	cfg, err := loadAPIKeyConfig(p, openRouterKeys, "")
	if err != nil || len(cfg.Keys) != 2 || cfg.Keys[0].PoolMode != "pool" || cfg.Keys[0].SeparateHerdrEnabled == nil || *cfg.Keys[0].SeparateHerdrEnabled || cfg.Keys[1].PoolMode != "" || cfg.Keys[1].SeparateHerdrEnabled == nil || !*cfg.Keys[1].SeparateHerdrEnabled {
		t.Fatalf("dormant Separate preferences were lost: %+v, %v", cfg, err)
	}
	cfg.PoolHerdrEnabled = boolPtr(true)
	if err := saveAPIKeyConfig(p, openRouterKeys, cfg); err != nil {
		t.Fatal(err)
	}
	pausedSource := strings.Replace(pool, `"id":"or-3"`, `"id":"or-6"`, 1)
	pausedSource = strings.Replace(pausedSource, `"number":3`, `"number":6`, 1)
	if _, err := cmd("--json=" + pausedSource); err == nil {
		t.Fatal("sync promoted a paused source Pool key into an active destination Pool")
	}
}
