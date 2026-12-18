package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestJevAccountCommandHelper(t *testing.T) {
	if os.Getenv("HERDR_POOL_TEST_JEV_ACCOUNT_HELPER") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg != "--" {
			continue
		}
		p, err := resolvePaths()
		if err != nil {
			t.Fatal(err)
		}
		args := os.Args[i+1:]
		if len(args) == 0 || args[0] != "set" {
			t.Fatal("unexpected helper command")
		}
		cmdSet(p, args[1:])
		os.Exit(0)
	}
	t.Fatal("missing helper args")
}

func runJevAccountSet(t *testing.T, configDir, dataDir, fakeBin string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestJevAccountCommandHelper$", "--"}, args...)...)
	cmd.Env = append(os.Environ(),
		"HERDR_POOL_CONFIG_DIR="+configDir,
		"HERDR_POOL_DATA_DIR="+dataDir,
		"HERDR_POOL_TEST_JEV_ACCOUNT_HELPER=1",
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	return cmd.CombinedOutput()
}

func writeJevVaultAuth(t *testing.T, p Paths, id string) {
	t.Helper()
	path := filepath.Join(p.VaultPath(id), ".local", "share", "opencode", "auth.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"opencode-go":{"type":"api","key":"fixture-key-`+id+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAccountCanUseJev(t *testing.T) {
	disabled := false
	enabled := true
	for _, tc := range []struct {
		name string
		acc  Account
		want bool
	}{
		{"legacy native OpenCode defaults on", Account{ID: "oc-legacy", Harness: "opencode"}, true},
		{"explicit true", Account{ID: "oc-true", Harness: "opencode", AllowJev: &enabled}, true},
		{"explicit false", Account{ID: "oc-false", Harness: "opencode", AllowJev: &disabled}, false},
		{"pending native OpenCode", Account{ID: "oc-pending", Harness: "opencode", Pending: true}, false},
		{"pending with explicit true", Account{ID: "oc-pending-true", Harness: "opencode", Pending: true, AllowJev: &enabled}, false},
		{"Command Code is not native OpenCode", Account{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode"}, false},
		{"OpenCode API key provider", Account{ID: "or-1", Harness: "opencode", Provider: "openrouter"}, false},
		{"other harness", Account{ID: "codex-1", Harness: "codex"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.acc.canUseJev(); got != tc.want {
				t.Fatalf("canUseJev() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFindOpencodeAccountForJevHonorsAllowJev(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	p := commandCodePaths(configDir, dataDir)
	disabled := false
	first := Account{ID: "opencode-1", Harness: "opencode", Number: 1, AllowJev: &disabled}
	legacy := Account{ID: "opencode-2", Harness: "opencode", Number: 2}
	pending := Account{ID: "opencode-3", Harness: "opencode", Number: 3, Pending: true}
	commandCode := Account{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode", Number: 1}
	for _, a := range []Account{first, legacy, pending, commandCode} {
		writeJevVaultAuth(t, p, a.ID)
	}

	reg := defaultRegistry()
	reg.Accounts = []Account{first, legacy, pending, commandCode}
	if _, _, ok := findOpencodeAccountForJev(p, reg, "opencode-1", true); ok {
		t.Fatal("pinned JEV lookup used an account with allow_jev=false")
	}
	if acc, _, ok := findOpencodeAccountForJev(p, reg, "opencode-2", true); !ok || acc.ID != "opencode-2" {
		t.Fatalf("pinned JEV lookup did not allow legacy account: %+v, %v", acc, ok)
	}
	if _, _, ok := findOpencodeAccountForJev(p, reg, "opencode-3", true); ok {
		t.Fatal("pinned JEV lookup used a pending account")
	}
	if _, _, ok := findOpencodeAccountForJev(p, reg, "commandcode-1", true); ok {
		t.Fatal("pinned JEV lookup used a Command Code account")
	}
	if acc, _, ok := findOpencodeAccountForJev(p, reg, "", true); !ok || acc.ID != "opencode-2" {
		t.Fatalf("automatic JEV lookup did not skip disabled/pending/Command Code accounts: %+v, %v", acc, ok)
	}

	// Explicitly enabling the first account makes it eligible again.
	first.AllowJev = boolPtr(true)
	reg.Accounts = []Account{first, legacy}
	if acc, _, ok := findOpencodeAccountForJev(p, reg, "", true); !ok || acc.ID != "opencode-1" {
		t.Fatalf("automatic JEV lookup ignored enabled first account: %+v, %v", acc, ok)
	}
	if acc, _, ok := findOpencodeAccountForJev(p, reg, "opencode-1", true); !ok || acc.ID != "opencode-1" {
		t.Fatalf("pinned JEV lookup ignored enabled account: %+v, %v", acc, ok)
	}
}

func TestSetAllowJevPersistsIndependentlyAndValidatesAccountType(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	p := commandCodePaths(configDir, dataDir)
	if err := os.MkdirAll(filepath.Dir(p.RegistryFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeBin := t.TempDir()
	actionsPath := filepath.Join(fakeBin, "actions")
	podman := `#!/bin/sh
case "$1" in
  image) echo test-image ;;
  ps) echo '[]' ;;
  *) printf '%s\n' "$*" >> "` + actionsPath + `"; exit 0 ;;
esac
`
	if err := os.WriteFile(filepath.Join(fakeBin, "podman"), []byte(podman), 0o700); err != nil {
		t.Fatal(err)
	}

	reg := defaultRegistry()
	reg.Accounts = []Account{
		{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OC 1", ShowUsage: true, AllowHerdr: true, EnabledModels: []string{}},
		{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode", Number: 1, Label: "CC 1", ShowUsage: true, AllowHerdr: true, EnabledModels: []string{}},
		{ID: "codex-1", Harness: "codex", Number: 1, Label: "Codex 1", ShowUsage: true, AllowHerdr: true, EnabledModels: []string{}},
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}

	statusJSON := func(raw []byte) map[string]map[string]any {
		t.Helper()
		var out struct {
			Accounts []map[string]any `json:"accounts"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("invalid status JSON: %v: %s", err, raw)
		}
		byID := make(map[string]map[string]any, len(out.Accounts))
		for _, account := range out.Accounts {
			id, _ := account["id"].(string)
			byID[id] = account
		}
		return byID
	}

	// Legacy accounts without the field are shown as enabled only for eligible
	// native OpenCode accounts; other account types omit allow_jev entirely.
	status, err := computeCurrentStatus(p, reg)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	byID := statusJSON(raw)
	if v, ok := byID["opencode-1"]["allow_jev"].(bool); !ok || !v {
		t.Fatalf("legacy OpenCode status allow_jev = %#v, want true", byID["opencode-1"]["allow_jev"])
	}
	for _, id := range []string{"commandcode-1", "codex-1"} {
		if _, present := byID[id]["allow_jev"]; present {
			t.Fatalf("%s status unexpectedly included allow_jev: %v", id, byID[id])
		}
	}

	out, err := runJevAccountSet(t, configDir, dataDir, fakeBin, "set", "opencode-1", "--allow-jev=false")
	if err != nil {
		t.Fatalf("set --allow-jev=false: %v: %s", err, out)
	}
	byID = statusJSON(out)
	if v, ok := byID["opencode-1"]["allow_jev"].(bool); !ok || v {
		t.Fatalf("OpenCode status allow_jev = %#v, want false", byID["opencode-1"]["allow_jev"])
	}
	updated, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	var oc, cc, codex *Account
	for i := range updated.Accounts {
		switch updated.Accounts[i].ID {
		case "opencode-1":
			oc = &updated.Accounts[i]
		case "commandcode-1":
			cc = &updated.Accounts[i]
		case "codex-1":
			codex = &updated.Accounts[i]
		}
	}
	if oc == nil || oc.AllowJev == nil || *oc.AllowJev || !oc.AllowHerdr || !oc.ShowUsage {
		t.Fatalf("persisted OpenCode account mismatch: %+v", oc)
	}
	if cc == nil || cc.AllowJev != nil || !cc.AllowHerdr || !cc.ShowUsage {
		t.Fatalf("Command Code account changed unexpectedly: %+v", cc)
	}
	if codex == nil || codex.AllowJev != nil || !codex.AllowHerdr || !codex.ShowUsage {
		t.Fatalf("Codex account changed unexpectedly: %+v", codex)
	}
	registryRaw, err := os.ReadFile(p.RegistryFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(registryRaw, []byte(`"allow_jev": false`)) {
		t.Fatalf("registry did not persist explicit false: %s", registryRaw)
	}

	if out, err := runJevAccountSet(t, configDir, dataDir, fakeBin, "set", "opencode-1", "--allow-jev=true"); err != nil {
		t.Fatalf("set --allow-jev=true: %v: %s", err, out)
	} else if byID = statusJSON(out); byID["opencode-1"]["allow_jev"] != true {
		t.Fatalf("OpenCode status allow_jev after true = %#v", byID["opencode-1"]["allow_jev"])
	}
	updated, err = loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range updated.Accounts {
		if a.ID == "opencode-1" && (a.AllowJev == nil || !*a.AllowJev) {
			t.Fatalf("explicit true not persisted: %+v", a)
		}
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"invalid bool", []string{"set", "opencode-1", "--allow-jev=maybe"}},
		{"Command Code rejected", []string{"set", "commandcode-1", "--allow-jev=false", "--allow-herdr=false"}},
		{"Codex rejected", []string{"set", "codex-1", "--allow-jev=false", "--allow-herdr=false"}},
	} {
		if out, err := runJevAccountSet(t, configDir, dataDir, fakeBin, tc.args...); err == nil {
			t.Fatalf("%s: expected error, got %s", tc.name, out)
		}
	}
	finalReg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range finalReg.Accounts {
		switch a.ID {
		case "opencode-1":
			if a.AllowJev == nil || !*a.AllowJev {
				t.Fatalf("invalid --allow-jev changed OpenCode account: %+v", a)
			}
		case "commandcode-1", "codex-1":
			if a.AllowJev != nil || !a.AllowHerdr || !a.ShowUsage {
				t.Fatalf("rejected --allow-jev changed %s: %+v", a.ID, a)
			}
		}
	}

	if actions, err := os.ReadFile(actionsPath); err == nil && strings.TrimSpace(string(actions)) != "" {
		t.Fatalf("set --allow-jev invoked podman: %s", actions)
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
