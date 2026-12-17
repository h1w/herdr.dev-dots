package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"herdr-pool/internal/hindroute"
)

func TestSyncAPIKeysCommandHelper(t *testing.T) {
	if os.Getenv("HERDR_POOL_TEST_SYNC_API_KEYS_HELPER") != "1" {
		return
	}
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range os.Args {
		if arg == "--" {
			args := os.Args[i+1:]
			switch args[0] {
			case "sync-account":
				cmdSyncAccount(p, args[1:])
			case "sync-api-keys":
				cmdSyncAPIKeys(p, args[1:])
			default:
				t.Fatalf("unexpected helper cmd %q", args[0])
			}
			os.Exit(0)
		}
	}
	t.Fatal("missing helper args")
}

func runSyncAPIKeysHelper(t *testing.T, configDir, dataDir, stdin string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestSyncAPIKeysCommandHelper$", "--"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = append(os.Environ(),
		"HERDR_POOL_CONFIG_DIR="+configDir,
		"HERDR_POOL_DATA_DIR="+dataDir,
		"HERDR_POOL_TEST_SYNC_API_KEYS_HELPER=1",
	)
	return cmd.CombinedOutput()
}

func testSyncPaths(configDir, dataDir string) Paths {
	return Paths{
		ConfigDir:    configDir,
		DataDir:      dataDir,
		RegistryFile: filepath.Join(configDir, "accounts.json"),
		LockFile:     filepath.Join(configDir, ".lock"),
		VaultsDir:    filepath.Join(dataDir, "vaults"),
	}
}

func TestSyncAPIKeysListClassifiesOnlyPureAPIKeysAndSkipsLegacyMigration(t *testing.T) {
	cfgDir, dataDir := t.TempDir(), t.TempDir()
	p := testSyncPaths(cfgDir, dataDir)

	if err := saveAPIProviders(cfgDir, []hindroute.APIProvider{{
		ID:      "custom-acme-12345678",
		Label:   "Acme",
		BaseURL: "https://api.acme.test/v1",
	}}); err != nil {
		t.Fatal(err)
	}

	const (
		secretOR     = "sk-or-v1-secret-openrouter-0001"
		secretOROver = "sk-or-v1-secret-override-0002"
		secretGAI    = "AIzaSySecretGoogleKey0003"
		secretCustom = "sk-acme-secret-key-0004"
		secretLegacy = "ts-legacy-unmigrated-0005"
		secretZcode  = "zcode-secret-api-key-0006"
		secretOC     = "oc-secret-api-key-0007"
		secretKimi   = "sk-kimi-secret-api-key-0008"
		secretJevOC  = "oc-jev-direct-secret-0009"
		oauthToken   = "oauth-access-token-never-export"
	)

	reg := defaultRegistry()
	reg.Defaults.JevConfig.TypesafeKey = secretLegacy
	reg.Defaults.JevConfig.OpencodeKey = secretJevOC
	reg.Accounts = []Account{
		{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", ShowUsage: true, AllowHerdr: true},
		{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", ShowUsage: true, AllowHerdr: true},
		{ID: "zcode-1", Harness: "zcode", Number: 1, Label: "ZCODE API", ShowUsage: true, AllowHerdr: true},
		{ID: "zcode-2", Harness: "zcode", Number: 2, Label: "ZCODE OAuth", ShowUsage: true, AllowHerdr: true},
		{ID: "zcode-3", Harness: "zcode", Number: 3, Label: "ZCODE Empty", Pending: true, AllowHerdr: true},
		{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OC API", AllowHerdr: true},
		{ID: "opencode-2", Harness: "opencode", Number: 2, Label: "OC BYOK", AllowHerdr: true},
		{ID: "kimi-1", Harness: "kimi", Number: 1, Label: "KIMI API", AllowHerdr: true},
		{ID: "kimi-2", Harness: "kimi", Number: 2, Label: "KIMI OAuth", AllowHerdr: true},
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}

	if err := saveAPIKeyConfig(p, openRouterKeys, APIKeyConfig{
		Keys: []APIKeyEntry{
			{ID: "or-1", Label: "OpenRouter 1", APIKey: secretOR, Enabled: true},
			{ID: "or-2", Label: "OpenRouter Pending", APIKey: "", Enabled: true},
		},
		OverrideKeys: []APIKeyEntry{
			{ID: "or-3", Label: "OpenRouter Override", APIKey: secretOROver, Enabled: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, googleStudioKeys, APIKeyConfig{
		Keys: []APIKeyEntry{{ID: "gai-1", Label: "Google 1", APIKey: secretGAI, Enabled: true}},
	}); err != nil {
		t.Fatal(err)
	}
	customProv, err := registeredAPIKeyProvider(p, "custom-acme-12345678")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, customProv, APIKeyConfig{
		Keys: []APIKeyEntry{{ID: "api-custom-acme-12345678-1", Label: "Acme 1", APIKey: secretCustom, Enabled: true}},
	}); err != nil {
		t.Fatal(err)
	}

	// Write vaults
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(p.VaultsDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("agy-1/.gemini/antigravity-cli/antigravity-oauth-token", `{"access_token":"`+oauthToken+`"}`)
	mustWrite("codex-1/.codex/auth.json", `{"tokens":{"access_token":"`+oauthToken+`"}}`)
	mustWrite("zcode-1/.zcode/cli/config.json", `{"provider":{"zai":{"options":{"baseURL":"https://open.bigmodel.cn/api/anthropic","apiKey":"`+secretZcode+`"}}}}`)
	mustWrite("zcode-2/.zcode/v2/credentials.json", `{"oauth:zai:access_token":"`+oauthToken+`"}`)
	mustWrite("opencode-1/.local/share/opencode/auth.json", `{"opencode":{"type":"api","key":"`+secretOC+`"},"opencode-go":{"type":"api","key":"`+secretOC+`"}}`)
	mustWrite("opencode-2/.local/share/opencode/auth.json", `{"anthropic":{"type":"oauth","access":"`+oauthToken+`"},"opencode":{"type":"api","key":"`+secretOC+`"}}`)
	mustWrite("kimi-1/.kimi-code/credentials/kimi-code.json", `{"api_key":"`+secretKimi+`"}`)
	mustWrite("kimi-2/.kimi-code/credentials/kimi-code.json", `{"access_token":"`+oauthToken+`","refresh_token":"ref"}`)

	raw, err := runSyncAPIKeysHelper(t, cfgDir, dataDir, "", "sync-api-keys", "list")
	if err != nil {
		t.Fatalf("list failed: %v: %s", err, raw)
	}
	for _, secret := range []string{secretOR, secretOROver, secretGAI, secretCustom, secretLegacy, secretZcode, secretOC, secretKimi, secretJevOC, oauthToken} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("list leaked secret %q in output: %s", secret, raw)
		}
	}
	// Verify legacy TypeSafe storage was NOT migrated or written to typesafe.json
	if _, err := os.Stat(filepath.Join(cfgDir, "typesafe.json")); !os.IsNotExist(err) {
		t.Fatalf("list unexpectedly created typesafe.json: %v", err)
	}
	reloaded, err := loadRegistry(p)
	if err != nil || reloaded.Defaults.JevConfig.TypesafeKey != secretLegacy {
		t.Fatalf("list modified legacy typesafe key: %v", err)
	}

	var resp struct {
		Items []syncAPIKeyItem `json:"items"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal list: %v: %s", err, raw)
	}
	byID := map[string]syncAPIKeyItem{}
	for _, item := range resp.Items {
		byID[item.Kind+":"+item.ID] = item
	}

	if _, ok := byID["account:agy-1"]; ok {
		t.Fatal("agy-1 should never appear in sync-api-keys list")
	}
	if _, ok := byID["account:codex-1"]; ok {
		t.Fatal("codex-1 should never appear in sync-api-keys list")
	}
	assertItem := func(key string, hasKey, pending, isOAuth bool) {
		t.Helper()
		item, ok := byID[key]
		if !ok {
			t.Fatalf("missing item %q in %+v", key, byID)
		}
		if item.HasKey != hasKey || item.Pending != pending || item.IsOAuth != isOAuth {
			t.Fatalf("item %q = %+v; want has_key=%v pending=%v is_oauth=%v", key, item, hasKey, pending, isOAuth)
		}
	}
	assertItem("provider:or-1", true, false, false)
	assertItem("provider:or-2", false, true, false)
	assertItem("provider:or-3", true, false, false)
	if !byID["provider:or-3"].Override {
		t.Fatal("or-3 should have override=true")
	}
	assertItem("provider:gai-1", true, false, false)
	assertItem("provider:api-custom-acme-12345678-1", true, false, false)
	assertItem("account:zcode-1", true, false, false)
	assertItem("account:zcode-2", false, false, true)
	assertItem("account:zcode-3", false, true, false)
	assertItem("account:opencode-1", true, false, false)
	assertItem("account:opencode-2", false, false, true)
	assertItem("account:kimi-1", true, false, false)
	assertItem("account:kimi-2", false, false, true)
	assertItem("jev_opencode:jev-opencode-key", true, false, false)
}

func TestSyncAPIKeysExportImportAndRefusals(t *testing.T) {
	srcCfg, srcData := t.TempDir(), t.TempDir()
	dstCfg, dstData := t.TempDir(), t.TempDir()
	src := testSyncPaths(srcCfg, srcData)
	dst := testSyncPaths(dstCfg, dstData)

	customDef := []hindroute.APIProvider{{
		ID:      "custom-acme-12345678",
		Label:   "Acme",
		BaseURL: "https://api.acme.test/v1",
	}}
	if err := saveAPIProviders(srcCfg, customDef); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIProviders(dstCfg, customDef); err != nil {
		t.Fatal(err)
	}

	const (
		secretOR     = "sk-or-v1-sync-0001"
		secretOROver = "sk-or-v1-override-0002"
		secretCustom = "sk-acme-sync-0003"
		secretZcode  = "zcode-sync-0004"
		secretOC     = "oc-sync-0005"
		secretKimi   = "sk-kimi-sync-0006"
		secretJevOC  = "oc-jev-sync-0007"
		existingDst  = "sk-or-v1-existing-dst-9999"
	)

	// Seed source
	srcReg := defaultRegistry()
	srcReg.Defaults.JevConfig.OpencodeKey = secretJevOC
	srcReg.Accounts = []Account{
		{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1"},
		{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1"},
		{ID: "zcode-1", Harness: "zcode", Number: 1, Label: "ZCODE 1", AllowHerdr: true},
		{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OC 1", AllowHerdr: true},
		{ID: "kimi-1", Harness: "kimi", Number: 1, Label: "KIMI 1", AllowHerdr: true},
		{ID: "kimi-2", Harness: "kimi", Number: 2, Label: "KIMI OAuth", AllowHerdr: true},
	}
	if err := saveRegistry(src, srcReg); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(src, openRouterKeys, APIKeyConfig{
		Keys: []APIKeyEntry{
			{ID: "or-1", Label: "OR 1", APIKey: secretOR, Enabled: true},
			{ID: "or-2", Label: "OR 2", APIKey: "sk-or-v1-other-0008", Enabled: true},
		},
		OverrideKeys: []APIKeyEntry{
			{ID: "or-3", Label: "OR Over", APIKey: secretOROver, Enabled: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	srcCustom, _ := registeredAPIKeyProvider(src, "custom-acme-12345678")
	if err := saveAPIKeyConfig(src, srcCustom, APIKeyConfig{
		Keys: []APIKeyEntry{{ID: "api-custom-acme-12345678-1", Label: "Acme 1", APIKey: secretCustom, Enabled: true}},
	}); err != nil {
		t.Fatal(err)
	}

	writeFile := func(base, rel, content string) {
		t.Helper()
		full := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(src.VaultsDir, "agy-1/.gemini/antigravity-cli/antigravity-oauth-token", `{"access_token":"tok"}`)
	writeFile(src.VaultsDir, "codex-1/.codex/auth.json", `{"tokens":{"access_token":"tok"}}`)
	writeFile(src.VaultsDir, "zcode-1/.zcode/cli/config.json", `{"provider":{"zai":{"options":{"baseURL":"https://open.bigmodel.cn/api/anthropic","apiKey":"`+secretZcode+`"}}}}`)
	writeFile(src.VaultsDir, "opencode-1/.local/share/opencode/auth.json", `{"opencode":{"type":"api","key":"`+secretOC+`"},"opencode-go":{"type":"api","key":"`+secretOC+`"}}`)
	writeFile(src.VaultsDir, "kimi-1/.kimi-code/credentials/kimi-code.json", `{"api_key":"`+secretKimi+`"}`)
	writeFile(src.VaultsDir, "kimi-2/.kimi-code/credentials/kimi-code.json", `{"access_token":"oauth-tok"}`)

	// Seed destination with pending slots + one already-filled slot (or-2) + one OAuth account (kimi-2)
	dstReg := defaultRegistry()
	dstReg.Accounts = []Account{
		{ID: "zcode-1", Harness: "zcode", Number: 1, Label: "ZCODE 1", Pending: true, AllowHerdr: true},
		{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OC 1", AllowHerdr: true}, // added normally without Pending flag, empty vault
		{ID: "kimi-1", Harness: "kimi", Number: 1, Label: "KIMI 1", Pending: true, AllowHerdr: true},
		{ID: "kimi-2", Harness: "kimi", Number: 2, Label: "KIMI OAuth", AllowHerdr: true},
	}
	if err := saveRegistry(dst, dstReg); err != nil {
		t.Fatal(err)
	}
	writeFile(dst.VaultsDir, "kimi-2/.kimi-code/credentials/kimi-code.json", `{"access_token":"dst-oauth"}`)
	if err := saveAPIKeyConfig(dst, openRouterKeys, APIKeyConfig{
		Keys: []APIKeyEntry{
			{ID: "or-1", Label: "OR 1", APIKey: "", Enabled: true, Note: "keep-note"},
			{ID: "or-2", Label: "OR 2", APIKey: existingDst, Enabled: true},
		},
		OverrideKeys: []APIKeyEntry{
			{ID: "or-3", Label: "OR Over", APIKey: "", Enabled: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	dstCustom, _ := registeredAPIKeyProvider(dst, "custom-acme-12345678")
	if err := saveAPIKeyConfig(dst, dstCustom, APIKeyConfig{
		Keys: []APIKeyEntry{{ID: "api-custom-acme-12345678-1", Label: "Acme 1", APIKey: "", Enabled: true}},
	}); err != nil {
		t.Fatal(err)
	}

	pipe := func(exportArgs ...string) ([]byte, error) {
		t.Helper()
		exported, err := runSyncAPIKeysHelper(t, srcCfg, srcData, "", append([]string{"sync-api-keys", "export"}, exportArgs...)...)
		if err != nil {
			return exported, err
		}
		return runSyncAPIKeysHelper(t, dstCfg, dstData, string(exported), "sync-api-keys", "import", "--stdin")
	}

	// 1. OAuth exports are unconditionally refused
	for _, bad := range [][]string{
		{"--kind=account", "--id=agy-1"},
		{"--kind=account", "--id=codex-1"},
		{"--kind=account", "--id=kimi-2"},
	} {
		if out, err := runSyncAPIKeysHelper(t, srcCfg, srcData, "", append([]string{"sync-api-keys", "export"}, bad...)...); err == nil {
			t.Fatalf("expected OAuth export %v to fail, got: %s", bad, out)
		}
	}

	// 2. Successful transfers: provider shared, provider override, custom provider, zcode, opencode, kimi, jev_opencode
	transfers := []struct {
		args   []string
		wantID string
		secret string
	}{
		{[]string{"--kind=provider", "--provider=openrouter", "--id=or-1"}, "or-1", secretOR},
		{[]string{"--kind=provider", "--provider=openrouter", "--id=or-3", "--override"}, "or-3", secretOROver},
		{[]string{"--kind=provider", "--provider=custom-acme-12345678", "--id=api-custom-acme-12345678-1"}, "api-custom-acme-12345678-1", secretCustom},
		{[]string{"--kind=account", "--id=zcode-1"}, "zcode-1", secretZcode},
		{[]string{"--kind=account", "--id=opencode-1"}, "opencode-1", secretOC},
		{[]string{"--kind=account", "--id=kimi-1"}, "kimi-1", secretKimi},
		{[]string{"--kind=jev_opencode"}, "jev-opencode-key", secretJevOC},
	}
	for _, tc := range transfers {
		out, err := pipe(tc.args...)
		if err != nil {
			t.Fatalf("transfer %v failed: %v: %s", tc.args, err, out)
		}
		if bytes.Contains(out, []byte(tc.secret)) {
			t.Fatalf("import output leaked secret for %v: %s", tc.args, out)
		}
		var res map[string]any
		if err := json.Unmarshal(out, &res); err != nil || res["id"] != tc.wantID || res["updated"] != true {
			t.Fatalf("unexpected import result for %v: %s", tc.args, out)
		}
	}

	// 3. Re-running identical transfer is idempotent (already_set: true)
	out, err := pipe("--kind=provider", "--provider=openrouter", "--id=or-1")
	if err != nil {
		t.Fatalf("idempotent re-import failed: %v: %s", err, out)
	}
	var idem map[string]any
	if err := json.Unmarshal(out, &idem); err != nil || idem["already_set"] != true || idem["updated"] != false {
		t.Fatalf("expected already_set=true, got: %s", out)
	}

	// 4. Destination already has a different key -> refused and preserved!
	if out, err := pipe("--kind=provider", "--provider=openrouter", "--id=or-2"); err == nil {
		t.Fatalf("expected overwrite of or-2 to fail, got: %s", out)
	}
	orDst, err := loadAPIKeyConfig(dst, openRouterKeys, "")
	if err != nil || orDst.Keys[0].APIKey != secretOR || orDst.Keys[0].Note != "keep-note" || orDst.Keys[1].APIKey != existingDst || orDst.OverrideKeys[0].APIKey != secretOROver {
		t.Fatalf("unexpected destination openrouter config: %+v, %v", orDst, err)
	}

	// 5. Verify zcode preserved baseURL and cleared Pending, opencode & kimi vaults have valid keys
	zKey, zBase, zOAuth, zPend := inspectAccountAPIKey(dst.VaultPath("zcode-1"), "zcode")
	if zKey != secretZcode || zBase != "https://open.bigmodel.cn/api/anthropic" || zOAuth || zPend {
		t.Fatalf("zcode-1 vault mismatch: key=%q base=%q oauth=%v pend=%v", zKey, zBase, zOAuth, zPend)
	}
	ocKey, _, ocOAuth, ocPend := inspectAccountAPIKey(dst.VaultPath("opencode-1"), "opencode")
	if ocKey != secretOC || ocOAuth || ocPend {
		t.Fatalf("opencode-1 vault mismatch: key=%q oauth=%v pend=%v", ocKey, ocOAuth, ocPend)
	}
	kKey, _, kOAuth, kPend := inspectAccountAPIKey(dst.VaultPath("kimi-1"), "kimi")
	if kKey != secretKimi || kOAuth || kPend {
		t.Fatalf("kimi-1 vault mismatch: key=%q oauth=%v pend=%v", kKey, kOAuth, kPend)
	}
	dstRegAfter, err := loadRegistry(dst)
	if err != nil || dstRegAfter.Defaults.JevConfig.OpencodeKey != secretJevOC {
		t.Fatalf("destination JEV opencode key mismatch: %v", err)
	}
	for _, acc := range dstRegAfter.Accounts {
		if acc.Pending {
			t.Fatalf("expected Pending cleared for %s", acc.ID)
		}
	}

	// 6. Direct import attempts targeting OAuth harnesses, existing OAuth vault, or unknown JSON fields are refused
	for _, badPayload := range []string{
		`{"kind":"account","harness":"codex","id":"codex-1","api_key":"sk-bad"}`,
		`{"kind":"account","harness":"agy","id":"agy-1","api_key":"sk-bad"}`,
		`{"kind":"account","harness":"kimi","id":"kimi-2","api_key":"sk-kimi-overwrite"}`,
		`{"kind":"account","harness":"zcode","id":"zcode-1","api_key":"zcode-different"}`,
		`{"kind":"jev_opencode","id":"jev-opencode-key","api_key":"oc-different"}`,
		`{"kind":"provider","provider":"google-ai-studio","id":"gai-1","override":true,"api_key":"sk-bad"}`,
		`{"kind":"provider","provider":"openrouter","id":"or-1","api_key":"sk-bad","extra":true}`,
	} {
		if out, err := runSyncAPIKeysHelper(t, dstCfg, dstData, badPayload, "sync-api-keys", "import", "--stdin"); err == nil {
			t.Fatalf("expected bad import %s to fail, got: %s", badPayload, out)
		}
	}
}

func TestSyncAPIKeysHerdrPausedSyncSignalAndImportGuard(t *testing.T) {
	cfgDir, dataDir := t.TempDir(), t.TempDir()
	p := testSyncPaths(cfgDir, dataDir)
	if err := saveAPIProviders(cfgDir, []hindroute.APIProvider{{
		ID: "custom-acme-12345678", Label: "Acme", BaseURL: "https://api.acme.test/v1",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := saveRegistry(p, defaultRegistry()); err != nil {
		t.Fatal(err)
	}
	provider, err := registeredAPIKeyProvider(p, "custom-acme-12345678")
	if err != nil {
		t.Fatal(err)
	}
	const secret = "sk-or-v1-sync-paused-1234"
	if err := saveAPIKeyConfig(p, openRouterKeys, APIKeyConfig{
		PoolHerdrEnabled: boolPtr(false),
		Keys: []APIKeyEntry{
			{ID: "or-paused", APIKey: secret, PoolMode: "pool"},
			{ID: "or-off", APIKey: "sk-or-v1-sync-off-1234"},
			{ID: "or-enabled", APIKey: "sk-or-v1-sync-enabled-1234", AllowHerdr: true, ManualOnly: true, PoolMode: "separate", SeparateHerdrEnabled: boolPtr(true)},
		},
		OverrideKeys: []APIKeyEntry{{ID: "or-override", APIKey: "sk-or-v1-sync-override-1234", PoolMode: "pool"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, provider, APIKeyConfig{
		PoolHerdrEnabled: boolPtr(false),
		Keys:             []APIKeyEntry{{ID: "api-custom-acme-12345678-1", APIKey: "sk-acme-paused-1234", PoolMode: "separate", ManualOnly: true}},
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := runSyncAPIKeysHelper(t, cfgDir, dataDir, "", "sync-api-keys", "list")
	if err != nil {
		t.Fatalf("list failed: %v: %s", err, raw)
	}
	var response struct {
		Supports bool              `json:"supports_herdr_switches"`
		Items    []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if !response.Supports {
		t.Fatalf("list omitted supports_herdr_switches: %s", raw)
	}
	byID := map[string]map[string]any{}
	for _, encoded := range response.Items {
		var item map[string]any
		if err := json.Unmarshal(encoded, &item); err != nil {
			t.Fatal(err)
		}
		byID[item["id"].(string)] = item
	}
	if byID["or-paused"]["herdr_paused"] != true {
		t.Fatalf("paused pool key missing pause signal: %v", byID["or-paused"])
	}
	if byID["api-custom-acme-12345678-1"]["herdr_paused"] != true {
		t.Fatalf("paused custom Separate key missing pause signal: %v", byID["api-custom-acme-12345678-1"])
	}
	if byID["or-enabled"]["allow_herdr"] != true {
		t.Fatalf("enabled key missing effective allow_herdr: %v", byID["or-enabled"])
	}
	for _, id := range []string{"or-off", "or-override"} {
		if _, ok := byID[id]["herdr_paused"]; ok {
			t.Fatalf("%s should not expose herdr_paused: %v", id, byID[id])
		}
	}

	exported, err := exportSyncAPIKey(p, "provider", openRouterKeys.ID, "or-paused", false)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(exported)
	if err != nil || !bytes.Contains(encoded, []byte(`"herdr_paused":true`)) {
		t.Fatalf("paused export omitted signal: %s (%v)", encoded, err)
	}
	exported, err = exportSyncAPIKey(p, "provider", openRouterKeys.ID, "or-off", false)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(exported)
	if err != nil || bytes.Contains(encoded, []byte("herdr_paused")) {
		t.Fatalf("Off export included pause signal: %s (%v)", encoded, err)
	}

	pausedPayload := `{"kind":"provider","provider":"openrouter","id":"or-slot","api_key":"sk-or-v1-import-paused-1234","herdr_paused":true}`
	if err := saveAPIKeyConfig(p, openRouterKeys, APIKeyConfig{Keys: []APIKeyEntry{{ID: "or-slot", PoolMode: "pool", AllowHerdr: true}}}); err != nil {
		t.Fatal(err)
	}
	raw, err = runSyncAPIKeysHelper(t, cfgDir, dataDir, pausedPayload, "sync-api-keys", "import", "--stdin")
	if err == nil || !strings.Contains(string(raw), "pause the destination slot first") {
		t.Fatalf("active destination should refuse paused import with guidance: err=%v output=%s", err, raw)
	}
	cfg, err := loadAPIKeyConfig(p, openRouterKeys, "")
	if err != nil || cfg.Keys[0].APIKey != "" {
		t.Fatalf("refused import modified destination: cfg=%+v err=%v", cfg, err)
	}
	if err := saveAPIKeyConfig(p, openRouterKeys, APIKeyConfig{Keys: []APIKeyEntry{{ID: "or-slot", PoolMode: "off"}}}); err != nil {
		t.Fatal(err)
	}
	raw, err = runSyncAPIKeysHelper(t, cfgDir, dataDir, pausedPayload, "sync-api-keys", "import", "--stdin")
	if err != nil {
		t.Fatalf("Off destination should accept paused payload: %v: %s", err, raw)
	}
	cfg, err = loadAPIKeyConfig(p, openRouterKeys, "")
	if err != nil || cfg.Keys[0].APIKey != "sk-or-v1-import-paused-1234" {
		t.Fatalf("Off destination import not saved: cfg=%+v err=%v", cfg, err)
	}
}

func TestSyncAPIKeysRejectsHerdrPausedOutsideSharedOpenCodeProvider(t *testing.T) {
	cfgDir := t.TempDir()
	if err := saveAPIProviders(cfgDir, []hindroute.APIProvider{{
		ID: "custom-acme-12345678", Label: "Acme", BaseURL: "https://api.acme.test/v1",
	}}); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"kind":"account","harness":"opencode","id":"oc-1","api_key":"oc-secret-key-1234","herdr_paused":true}`,
		`{"kind":"jev_opencode","id":"jev-opencode-key","api_key":"oc-secret-key-1234","herdr_paused":false}`,
		`{"kind":"provider","provider":"typesafe","id":"ts-1","api_key":"ts-secret-key-1234","herdr_paused":true}`,
		`{"kind":"provider","provider":"openrouter","id":"or-1","override":true,"api_key":"sk-or-v1-secret-key-1234","herdr_paused":false}`,
	} {
		if _, err := decodeSyncAPIKeyPayload(cfgDir, []byte(raw)); err == nil {
			t.Fatalf("accepted invalid herdr_paused payload %s", raw)
		}
	}
}
