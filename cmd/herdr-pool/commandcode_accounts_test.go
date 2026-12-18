package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"herdr-pool/shared/commandcode"
)

func TestCommandCodeCommandHelper(t *testing.T) {
	if os.Getenv("HERDR_POOL_TEST_COMMANDCODE_HELPER") != "1" {
		return
	}
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range os.Args {
		if arg != "--" {
			continue
		}
		args := os.Args[i+1:]
		switch args[0] {
		case "add":
			cmdAdd(p, args[1:])
		case "import":
			cmdImport(p, args[1:])
		case "set-auth":
			cmdSetAuth(p, args[1:])
		case "sync-account":
			cmdSyncAccount(p, args[1:])
		default:
			t.Fatalf("unexpected helper command %q", args[0])
		}
		os.Exit(0)
	}
	t.Fatal("missing helper args")
}

func runCommandCodeHelper(t *testing.T, configDir, dataDir, stdin string, env []string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestCommandCodeCommandHelper$", "--"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = append(os.Environ(),
		"HERDR_POOL_CONFIG_DIR="+configDir,
		"HERDR_POOL_DATA_DIR="+dataDir,
		"HERDR_POOL_TEST_COMMANDCODE_HELPER=1",
	)
	cmd.Env = append(cmd.Env, env...)
	return cmd.CombinedOutput()
}

// installFakePodman satisfies reconcile's image/ps probes without starting a
// container. Tests using it keep every account inactive.
func installFakePodman(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in\n  image) echo sha256:fixture-image ;;\n  ps) exit 0 ;;\n  *) exit 0 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func commandCodePaths(configDir, dataDir string) Paths {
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

func decodeOutput(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("invalid JSON output: %v: %s", err, raw)
	}
	return out
}

func TestCommandCodeAddUsesOpencodeHarnessAndIndependentNumbering(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	p := commandCodePaths(configDir, dataDir)

	run := func(args ...string) map[string]any {
		t.Helper()
		out, err := runCommandCodeHelper(t, configDir, dataDir, "", nil, args...)
		if err != nil {
			t.Fatalf("%v failed: %v: %s", args, err, out)
		}
		return decodeOutput(t, out)
	}

	run("add", "opencode", "--no-reconcile", "--show-usage=false", "--allow-herdr=false")
	out := run("add", "commandcode", "--no-reconcile", "--show-usage=false", "--allow-herdr=false")
	added, _ := out["added"].(map[string]any)
	if added["id"] != "commandcode-1" || added["harness"] != "opencode" || added["auth_provider"] != "commandcode" || added["provider"] != nil {
		t.Fatalf("unexpected added account: %v", added)
	}
	out = run("add", "commandcode", "--no-reconcile", "--show-usage=false", "--allow-herdr=false")
	added, _ = out["added"].(map[string]any)
	if added["id"] != "commandcode-2" {
		t.Fatalf("Command Code numbering consumed OpenCode numbers: %v", added)
	}
	out = run("add", "opencode", "--no-reconcile", "--show-usage=false", "--allow-herdr=false")
	added, _ = out["added"].(map[string]any)
	if added["id"] != "opencode-2" {
		t.Fatalf("Command Code accounts consumed OpenCode numbers: %v", added)
	}

	reg, err := loadRegistry(p)
	if err != nil || len(reg.Accounts) != 4 {
		t.Fatalf("registry accounts: %+v, %v", reg.Accounts, err)
	}
	for _, acc := range reg.Accounts {
		if strings.HasPrefix(acc.ID, "commandcode-") {
			if acc.Harness != "opencode" || acc.AuthProvider != commandCodeAuthProvider || acc.Provider != "" {
				t.Fatalf("Command Code account metadata changed: %+v", acc)
			}
		}
	}
}

func TestCommandCodeImportSetAuthAndPreserveOtherAccounts(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	p := commandCodePaths(configDir, dataDir)
	fakePodman := installFakePodman(t)
	env := []string{"PATH=" + fakePodman + string(os.PathListSeparator) + os.Getenv("PATH")}
	const (
		firstKey  = "cmd_first_fixture_key_0001"
		secondKey = "cmd_second_fixture_key_0002"
		ocKey     = "oc_fixture_key_0003"
	)

	out, err := runCommandCodeHelper(t, configDir, dataDir, firstKey, env,
		"import", "commandcode", "--stdin", "--show-usage=false", "--allow-herdr=false")
	if err != nil {
		t.Fatalf("import commandcode: %v: %s", err, out)
	}
	if bytes.Contains(out, []byte(firstKey)) {
		t.Fatalf("import output leaked the key: %s", out)
	}
	imported := decodeOutput(t, out)
	added, _ := imported["added"].(map[string]any)
	if added["id"] != "commandcode-1" || added["harness"] != "opencode" || added["auth_provider"] != "commandcode" {
		t.Fatalf("unexpected imported account: %v", added)
	}

	vault := p.VaultPath("commandcode-1")
	authPath := filepath.Join(vault, commandcode.AuthPath)
	raw, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatalf("read vault auth: %v", err)
	}
	var stored map[string]string
	if err := json.Unmarshal(raw, &stored); err != nil || stored["apiKey"] != firstKey || len(stored) != 1 {
		t.Fatalf("vault auth = %s (%v)", raw, err)
	}
	if _, err := os.Stat(filepath.Join(vault, ".local", "share", "opencode", "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("Command Code import wrote an OpenCode auth file: %v", err)
	}

	out, err = runCommandCodeHelper(t, configDir, dataDir, secondKey, env, "set-auth", "commandcode-1", "--stdin")
	if err != nil || bytes.Contains(out, []byte(secondKey)) {
		t.Fatalf("set-auth commandcode: %v: %s", err, out)
	}
	key, err := commandcode.ReadKey(vault)
	if err != nil || key != secondKey {
		t.Fatalf("set-auth did not replace the vault key: %q, %v", key, err)
	}

	// An unrelated OpenCode account keeps its own vault and number.
	out, err = runCommandCodeHelper(t, configDir, dataDir, ocKey, env,
		"import", "opencode", "--stdin", "--show-usage=false", "--allow-herdr=false")
	if err != nil {
		t.Fatalf("import opencode: %v: %s", err, out)
	}
	if key, err := commandcode.ReadKey(vault); err != nil || key != secondKey {
		t.Fatalf("OpenCode import changed the Command Code vault: %q, %v", key, err)
	}
	reg, err := loadRegistry(p)
	if err != nil || len(reg.Accounts) != 2 || reg.Accounts[0].ID != "opencode-1" || reg.Accounts[1].ID != "commandcode-1" {
		t.Fatalf("accounts after imports: %+v, %v", reg.Accounts, err)
	}

	// Mixed secrets fail closed and leave the existing vault untouched.
	out, err = runCommandCodeHelper(t, configDir, dataDir, `{"access_token":"oauth-secret"}`, env, "set-auth", "commandcode-1", "--stdin")
	if err == nil {
		t.Fatalf("mixed Command Code auth accepted: %s", out)
	}
	if key, err := commandcode.ReadKey(vault); err != nil || key != secondKey {
		t.Fatalf("failed set-auth modified the vault: %q, %v", key, err)
	}

	// A stale, nonempty directory for a new ID must survive a failed import.
	other := filepath.Join(p.VaultPath("commandcode-2"), ".local", "share", "opencode", "auth.json")
	if err := writeTextFileAtomic(other, "unrelated-fixture", 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCommandCodeHelper(t, configDir, dataDir, firstKey, env,
		"import", "commandcode", "--stdin", "--show-usage=false", "--allow-herdr=false"); err == nil {
		t.Fatal("expected import to reject an existing Go/Zen credential")
	}
	if raw, err := os.ReadFile(other); err != nil || string(raw) != "unrelated-fixture" {
		t.Fatal("import removed an existing vault")
	}
}

func TestCommandCodeStatusMetadataAndSlotOrdering(t *testing.T) {
	p := commandCodePaths(t.TempDir(), t.TempDir())
	reg := defaultRegistry()
	reg.Accounts = []Account{
		{ID: "commandcode-1", Harness: "opencode", AuthProvider: commandCodeAuthProvider, Number: 1, Label: "COMMAND CODE 1", ShowUsage: true, AllowHerdr: true, EnabledModels: []string{}},
		{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OPENCODE 1", ShowUsage: true, AllowHerdr: true, EnabledModels: []string{}},
	}

	st := assemblePoolStatus(p, reg, nil, nil, nil)
	if len(st.Harnesses) != len(harnessSpecs) {
		t.Fatalf("status harness list changed: %+v", st.Harnesses)
	}
	var opencodeMeta *HarnessMeta
	for i := range st.Harnesses {
		if st.Harnesses[i].ID == "opencode" {
			opencodeMeta = &st.Harnesses[i]
		} else if len(st.Harnesses[i].AccountProviders) != 0 {
			t.Fatalf("unexpected account providers on %s: %+v", st.Harnesses[i].ID, st.Harnesses[i].AccountProviders)
		}
	}
	if opencodeMeta == nil || len(opencodeMeta.AccountProviders) != 1 {
		t.Fatalf("opencode metadata missing account providers: %+v", opencodeMeta)
	}
	want := HarnessAccountProvider{ID: "commandcode", Label: "Command Code", Prefix: "COMMAND CODE", InputKind: "api_key"}
	if opencodeMeta.AccountProviders[0] != want {
		t.Fatalf("account provider = %+v, want %+v", opencodeMeta.AccountProviders[0], want)
	}
	if len(st.Accounts) != 2 || st.Accounts[0].ID != "opencode-1" || st.Accounts[1].ID != "commandcode-1" {
		t.Fatalf("plain OpenCode account did not stay first: %+v", st.Accounts)
	}
	if st.Accounts[0].AuthProvider != "" || st.Accounts[1].AuthProvider != commandCodeAuthProvider {
		t.Fatalf("status auth providers = %+v", st.Accounts)
	}

	plans, _ := computePlans(p, reg, "fixture-image")
	if len(plans) != 2 {
		t.Fatalf("plans = %+v", plans)
	}
	if plans[0].Slots[0].ID != "opencode-1" || plans[0].Slots[0].AuthProvider != "" {
		t.Fatalf("existing OpenCode slot changed: %+v", plans[0].Slots)
	}
	if plans[1].Slots[0].ID != "commandcode-1" || plans[1].Slots[0].AuthProvider != commandCodeAuthProvider {
		t.Fatalf("Command Code slot metadata = %+v", plans[1].Slots)
	}
	if strings.Contains(plans[0].SlotsJSON, "auth_provider") {
		t.Fatalf("existing slot JSON gained a new field: %s", plans[0].SlotsJSON)
	}
	if !strings.Contains(plans[1].SlotsJSON, `"auth_provider":"commandcode"`) {
		t.Fatalf("Command Code slot JSON missing auth provider: %s", plans[1].SlotsJSON)
	}
}

func TestCommandCodeIsNotAnOpencodeGoZenSource(t *testing.T) {
	p := commandCodePaths(t.TempDir(), t.TempDir())
	writeAuth := func(id string) {
		t.Helper()
		path := filepath.Join(p.VaultPath(id), ".local", "share", "opencode", "auth.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"opencode-go":{"type":"api","key":"oc-fixture-key"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cc := Account{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode", Number: 1}
	oc := Account{ID: "opencode-1", Harness: "opencode", Number: 1}
	writeAuth(cc.ID)
	writeAuth(oc.ID)

	if isRouterOpencodeAccount(cc) || !isRouterOpencodeAccount(oc) {
		t.Fatalf("router classification: commandcode=%v opencode=%v", isRouterOpencodeAccount(cc), isRouterOpencodeAccount(oc))
	}

	reg := defaultRegistry()
	reg.Accounts = []Account{cc}
	if _, _, ok := findOpencodeAccountForJev(p, reg, "commandcode-1", true); ok {
		t.Fatal("JEV selected a Command Code account by id")
	}
	if _, _, ok := findOpencodeAccountForJev(p, reg, "", true); ok {
		t.Fatal("JEV selected a Command Code account automatically")
	}
	if n := countAuthorizedOpencodeAccounts(p, reg); n != 0 {
		t.Fatalf("router counted %d Command Code accounts as OpenCode Go/Zen", n)
	}

	reg.Accounts = []Account{cc, oc}
	if acc, _, ok := findOpencodeAccountForJev(p, reg, "", true); !ok || acc.ID != oc.ID {
		t.Fatalf("JEV did not fall through to the OpenCode account: %+v, %v", acc, ok)
	}
	if n := countAuthorizedOpencodeAccounts(p, reg); n != 1 {
		t.Fatalf("router authorized account count = %d, want 1", n)
	}
}

func TestSyncAccountCommandCode(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	p := commandCodePaths(configDir, dataDir)
	base := `"harness":"opencode","auth_provider":"commandcode","label":"CC","show_usage":false,"allow_herdr":false,"enabled_models":[],"disabled_efforts":{}`
	good := `{"id":"commandcode-3","number":3,` + base + `}`
	out, err := runCommandCodeHelper(t, configDir, dataDir, "", nil, "sync-account", "--json="+good)
	if err != nil {
		t.Fatalf("sync-account commandcode: %v: %s", err, out)
	}
	if bytes.Contains(out, []byte("api_key")) {
		t.Fatalf("sync output exposed key material: %s", out)
	}
	reg, err := loadRegistry(p)
	if err != nil || len(reg.Accounts) != 1 {
		t.Fatalf("registry: %+v, %v", reg.Accounts, err)
	}
	acc := reg.Accounts[0]
	if acc.ID != "commandcode-3" || acc.Harness != "opencode" || acc.AuthProvider != "commandcode" || acc.Provider != "" || !acc.Pending {
		t.Fatalf("synced account = %+v", acc)
	}

	if _, err := runCommandCodeHelper(t, configDir, dataDir, "", nil, "sync-account", "--json="+good); err == nil {
		t.Fatal("duplicate Command Code number accepted")
	}
	opencodeSameNumber := `{"id":"opencode-3","number":3,"harness":"opencode","label":"OC","show_usage":false,"allow_herdr":false,"enabled_models":[],"disabled_efforts":{}}`
	if _, err := runCommandCodeHelper(t, configDir, dataDir, "", nil, "sync-account", "--json="+opencodeSameNumber); err != nil {
		t.Fatalf("OpenCode number collided with Command Code namespace: %v", err)
	}

	for _, bad := range []string{
		`{"id":"commandcode-4","number":4,"harness":"codex","auth_provider":"commandcode","label":"CC","show_usage":false,"allow_herdr":false,"enabled_models":[],"disabled_efforts":{}}`,
		`{"id":"commandcode-4","number":4,"harness":"opencode","auth_provider":"commandcode","provider":"openrouter","label":"CC","show_usage":false,"allow_herdr":false,"enabled_models":[],"disabled_efforts":{}}`,
		`{"id":"opencode-4","number":4,"harness":"opencode","auth_provider":"commandcode","label":"CC","show_usage":false,"allow_herdr":false,"enabled_models":[],"disabled_efforts":{}}`,
		`{"id":"commandcode-4","number":4,"harness":"opencode","auth_provider":"other","label":"CC","show_usage":false,"allow_herdr":false,"enabled_models":[],"disabled_efforts":{}}`,
		`{"id":"commandcode-4","number":4,"harness":"opencode","auth_provider":"commandcode","enabled":true,"label":"CC","show_usage":false,"allow_herdr":false,"enabled_models":[],"disabled_efforts":{}}`,
	} {
		if _, err := decodeSyncedAccount(configDir, bad); err == nil {
			t.Fatalf("accepted invalid synced account: %s", bad)
		}
	}
}

func TestSyncAPIKeysCommandCodeMetadataAndVaultRouting(t *testing.T) {
	cfgDir, dataDir := t.TempDir(), t.TempDir()
	p := testSyncPaths(cfgDir, dataDir)
	const (
		ccKey        = "cmd_sync_fixture_key_1001"
		ccMixedKey   = "cmd_sync_mixed_key_1002"
		ocKey        = "oc_sync_fixture_key_1003"
		orphanCCKey  = "cmd_sync_orphan_key_1004"
		dstCommandCC = "cmd_sync_destination_key_1005"
	)
	reg := defaultRegistry()
	reg.Accounts = []Account{
		{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode", Number: 1, Label: "CC 1", AllowHerdr: true},
		{ID: "commandcode-2", Harness: "opencode", AuthProvider: "commandcode", Number: 2, Label: "CC Mixed", AllowHerdr: true},
		{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OC 1", AllowHerdr: true},
		{ID: "opencode-2", Harness: "opencode", Number: 2, Label: "OC Orphan", AllowHerdr: true},
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	writeVault := func(rel, content string) {
		t.Helper()
		full := filepath.Join(p.VaultsDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeVault("commandcode-1/"+commandcode.AuthPath, `{"apiKey":"`+ccKey+`"}`)
	writeVault("commandcode-2/"+commandcode.AuthPath, `{"apiKey":"`+ccMixedKey+`"}`)
	writeVault("commandcode-2/.local/share/opencode/auth.json", `{"opencode-go":{"type":"api","key":"`+ocKey+`"}}`)
	writeVault("opencode-1/.local/share/opencode/auth.json", `{"opencode-go":{"type":"api","key":"`+ocKey+`"}}`)
	writeVault("opencode-2/"+commandcode.AuthPath, `{"apiKey":"`+orphanCCKey+`"}`)

	raw, err := runSyncAPIKeysHelper(t, cfgDir, dataDir, "", "sync-api-keys", "list")
	if err != nil {
		t.Fatalf("list: %v: %s", err, raw)
	}
	for _, secret := range []string{ccKey, ccMixedKey, ocKey, orphanCCKey} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("list leaked %q: %s", secret, raw)
		}
	}
	var listed struct {
		Items []syncAPIKeyItem `json:"items"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatal(err)
	}
	byID := map[string]syncAPIKeyItem{}
	for _, item := range listed.Items {
		byID[item.ID] = item
	}
	if item := byID["commandcode-1"]; item.Harness != "opencode" || item.AuthProvider != "commandcode" || !item.HasKey || item.IsOAuth || item.Pending {
		t.Fatalf("commandcode-1 item = %+v", item)
	}
	if item := byID["commandcode-2"]; item.AuthProvider != "commandcode" || !item.IsOAuth {
		t.Fatalf("mixed commandcode vault should fail closed: %+v", item)
	}
	if item := byID["opencode-1"]; item.AuthProvider != "" || !item.HasKey || item.IsOAuth {
		t.Fatalf("opencode-1 item = %+v", item)
	}
	if item := byID["opencode-2"]; item.AuthProvider != "" || item.HasKey || !item.IsOAuth {
		t.Fatalf("Command Code key was selected as an OpenCode key: %+v", item)
	}

	export := func(id string) (syncAPIKeyPayload, error) {
		raw, err := runSyncAPIKeysHelper(t, cfgDir, dataDir, "", "sync-api-keys", "export", "--kind=account", "--id="+id)
		if err != nil {
			return syncAPIKeyPayload{}, err
		}
		var payload syncAPIKeyPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		return payload, nil
	}
	ccPayload, err := export("commandcode-1")
	if err != nil || ccPayload.Harness != "opencode" || ccPayload.AuthProvider != "commandcode" || ccPayload.APIKey != ccKey {
		t.Fatalf("Command Code export = %+v, %v", ccPayload, err)
	}
	if _, err := export("commandcode-2"); err == nil {
		t.Fatal("mixed Command Code vault exported")
	}
	ocPayload, err := export("opencode-1")
	if err != nil || ocPayload.Harness != "opencode" || ocPayload.AuthProvider != "" || ocPayload.APIKey != ocKey {
		t.Fatalf("OpenCode export = %+v, %v", ocPayload, err)
	}
	if _, err := export("opencode-2"); err == nil {
		t.Fatal("orphan Command Code key was exported as an OpenCode Go/Zen credential")
	}

	// Import into an existing Command Code account keeps harness:opencode and
	// writes only the Command Code vault file.
	destCfg, destData := t.TempDir(), t.TempDir()
	dest := testSyncPaths(destCfg, destData)
	destReg := defaultRegistry()
	destReg.Accounts = []Account{
		{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode", Number: 1, Label: "CC 1", Pending: true},
		{ID: "commandcode-9", Harness: "opencode", Number: 9, Label: "Wrong Provider"},
	}
	if err := saveRegistry(dest, destReg); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(syncAPIKeyPayload{
		Kind: "account", Harness: "opencode", AuthProvider: "commandcode", ID: "commandcode-1", APIKey: dstCommandCC,
	})
	out, err := runSyncAPIKeysHelper(t, destCfg, destData, string(payload), "sync-api-keys", "import", "--stdin")
	if err != nil || bytes.Contains(out, []byte(dstCommandCC)) {
		t.Fatalf("import Command Code payload: %v: %s", err, out)
	}
	key, err := commandcode.ReadKey(dest.VaultPath("commandcode-1"))
	if err != nil || key != dstCommandCC {
		t.Fatalf("destination Command Code key = %q, %v", key, err)
	}
	if _, err := os.Stat(filepath.Join(dest.VaultPath("commandcode-1"), ".local", "share", "opencode", "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("import wrote an OpenCode auth file: %v", err)
	}
	mismatch, _ := json.Marshal(syncAPIKeyPayload{
		Kind: "account", Harness: "opencode", AuthProvider: "commandcode", ID: "commandcode-9", APIKey: dstCommandCC,
	})
	if out, err := runSyncAPIKeysHelper(t, destCfg, destData, string(mismatch), "sync-api-keys", "import", "--stdin"); err == nil {
		t.Fatalf("mismatched auth provider imported: %s", out)
	}

	for _, bad := range []string{
		`{"kind":"account","harness":"zcode","auth_provider":"commandcode","id":"commandcode-1","api_key":"` + dstCommandCC + `"}`,
		`{"kind":"account","harness":"opencode","auth_provider":"commandcode","id":"commandcode-1","base_url":"https://example.test","api_key":"` + dstCommandCC + `"}`,
		`{"kind":"account","harness":"opencode","auth_provider":"commandcode","id":"opencode-1","api_key":"` + dstCommandCC + `"}`,
		`{"kind":"provider","provider":"openrouter","auth_provider":"commandcode","id":"or-1","api_key":"` + dstCommandCC + `"}`,
	} {
		if _, err := decodeSyncAPIKeyPayload(destCfg, []byte(bad)); err == nil {
			t.Fatalf("accepted invalid sync payload: %s", bad)
		}
	}
}
