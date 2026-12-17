package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Re-exec the real command so each invocation resolves the current host files.
func TestAvailableLiveEditsHelper(t *testing.T) {
	if os.Getenv("HERDR_TEST_AVAILABLE_HELPER") != "1" {
		return
	}
	id, err := os.ReadFile(os.Getenv("HERDR_TEST_SPACE_ID_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_POOL_SPACE_ID", strings.TrimSpace(string(id)))
	space := os.Getenv("HERDR_POOL_SPACE")
	os.Args = []string{"herdr-pool", "available", "--cwd", space, "--space", space, "--full"}
	main()
}

func TestAvailableReexecReadsAtomicSpaceEditsInOrchestratorContext(t *testing.T) {
	root := t.TempDir()
	config, data, home := filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "home")
	for key, value := range map[string]string{
		"HOME": home, "HERDR_POOL_CONFIG_DIR": config, "HERDR_POOL_DATA_DIR": data,
	} {
		t.Setenv(key, value)
	}
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(root, "same-folder")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"developer", "reviewer"} {
		dir := p.ProfileDir("opencode", profile)
		if err := saveProfileMeta(dir, ProfileMeta{Harness: "opencode", Name: profile, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	const model = "openrouter/vendor/free:free"
	free := true
	if err := saveWorkerAPICatalog(p, openRouterKeys, []ModelInfoSnap{{ID: model, IsFree: &free}}); err != nil {
		t.Fatal(err)
	}
	key := func(id string) APIKeyEntry {
		return APIKeyEntry{ID: id, APIKey: "synthetic-" + id, Enabled: true, AllowHerdr: true, EnabledModels: []string{model}}
	}
	writeKeys := func(keys ...APIKeyEntry) {
		t.Helper()
		if err := saveAPIKeyConfig(p, openRouterKeys, APIKeyConfig{Keys: keys}); err != nil {
			t.Fatal(err)
		}
	}
	writeKeys(key("or-one"))
	reg := defaultRegistry()
	reg.Accounts = []Account{{ID: "oauth-one", Harness: "codex", ShowUsage: true, AllowHerdr: true}}
	spaceA := defaultSpacePolicy("a")
	spaceA.JevAutoSelect = "true"
	spaceA.UseDefaultProfiles, spaceA.AllowedProfiles = false, []string{"opencode/developer"}
	spaceA.UseDefaultAccounts, spaceA.AllowedAccounts = false, []string{"oauth-one", "or-one"}
	reg.Spaces[spaceIDPolicyKey("space-a")] = spaceA
	spaceB := defaultSpacePolicy("b")
	spaceB.JevAutoSelect = "false"
	spaceB.UseDefaultProfiles, spaceB.AllowedProfiles = false, []string{"opencode/reviewer"}
	spaceB.UseDefaultAccounts, spaceB.AllowedAccounts = false, []string{"or-two"}
	reg.Spaces[spaceIDPolicyKey("space-b")] = spaceB
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	// Avoid inspecting or contacting any host Podman service.
	fakeBin := filepath.Join(root, "bin")
	if err := os.MkdirAll(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeBin, "podman"), []byte("#!/bin/sh\ncase \"$1\" in ps) echo '[]';; *) exit 1;; esac\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	idFile := filepath.Join(root, "space-id")
	setID := func(id string) {
		t.Helper()
		tmp := idFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, idFile); err != nil {
			t.Fatal(err)
		}
	}
	setID("space-a")

	query := func() map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAvailableLiveEditsHelper$")
		cmd.Env = []string{
			"HOME=" + home, "PATH=" + fakeBin, "HERDR_POOL_CONFIG_DIR=" + config,
			"HERDR_POOL_DATA_DIR=" + data, "HERDR_POOL_ORCHESTRATOR=1",
			"HERDR_POOL_SPACE=" + folder, "HERDR_POOL_SPACE_ID=space-a",
			"HERDR_TEST_SPACE_ID_FILE=" + idFile, "HERDR_TEST_AVAILABLE_HELPER=1",
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("available command: %v: %s", err, stderr.String())
		}
		var got map[string]any
		if err := json.NewDecoder(&stdout).Decode(&got); err != nil {
			t.Fatalf("decode available output %q: %v", stdout.String(), err)
		}
		return got
	}
	accountIDs := func(got map[string]any) []any {
		return got["policy"].(map[string]any)["allowed_accounts"].([]any)
	}
	currentPolicy := func() ResolvedSpacePolicy {
		t.Helper()
		fresh, err := loadRegistry(p)
		if err != nil {
			t.Fatal(err)
		}
		return resolveWorkspacePolicy(fresh, listProfiles(p), WorkspaceResolution{
			SpaceKey: canonicalPath(folder), SpaceID: "space-a", explicitSpace: true,
		})
	}
	initial := query()
	if initial["mode"] != "jev" || initial["has_capacity"] != true {
		t.Fatalf("initial catalog = %#v", initial)
	}

	// A Space-local provider toggle takes effect while the caller remains alive.
	spaceA.APIPoolHerdrEnabled = map[string]bool{openRouterKeys.ID: false}
	reg.Spaces[spaceIDPolicyKey("space-a")] = spaceA
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	providerOff := query()
	policy := currentPolicy()
	if providerOff["has_capacity"] != false || len(policy.AllowedAccounts) != 1 || policy.AllowedAccounts[0] != "oauth-one" {
		t.Fatalf("provider-local disable was not applied independently: %#v", providerOff)
	}

	// Restoring the provider and clearing only the Space profile list yields zero
	// profiles while preserving the account list and JEV setting.
	spaceA.APIPoolHerdrEnabled = nil
	spaceA.AllowedProfiles = []string{}
	reg.Spaces[spaceIDPolicyKey("space-a")] = spaceA
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	profilesOff := query()
	policy = currentPolicy()
	if profilesOff["has_capacity"] != false || len(policy.AllowedProfiles) != 0 || len(policy.AllowedAccounts) != 2 || policy.EffectiveAPIKeyModes["or-one"] != "pool" {
		t.Fatalf("profile-local disable was not applied independently: %#v", profilesOff)
	}

	// Manual mode reads the same fresh Space policy. Removing the listed OAuth
	// and API accounts and adding replacements must not widen the custom list.
	spaceA.JevAutoSelect = "false"
	spaceA.AllowedProfiles = []string{"opencode/developer"}
	reg.Spaces[spaceIDPolicyKey("space-a")] = spaceA
	reg.Accounts = []Account{{ID: "oauth-two", Harness: "codex", ShowUsage: true, AllowHerdr: true}}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	writeKeys(key("or-two"))
	manual := query()
	if manual["jev_auto_select"] != false || len(accountIDs(manual)) != 0 ||
		len(manual["models_by_harness"].(map[string]any)) != 0 {
		t.Fatalf("manual catalog widened a custom account list after account changes: %#v", manual)
	}
	policy = currentPolicy()
	if err := validateJevRunPolicy(policy, JevRunPolicyCheck{
		ManualOverride: true, Profile: "opencode/developer", Account: "auto", Task: "manual",
	}); err != nil {
		t.Fatalf("manual launch after JEV was locally disabled was rejected: %v", err)
	}

	// Restore Space A and prove the same folder plus matching orchestrator ID
	// resolves A again; the sibling ID continues to use its own catalog.
	reg, err = loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	spaceA.JevAutoSelect = "true"
	spaceA.AllowedProfiles = []string{"opencode/developer"}
	reg.Spaces[spaceIDPolicyKey("space-a")] = spaceA
	reg.Accounts = append(reg.Accounts, Account{ID: "oauth-one", Harness: "codex", ShowUsage: true, AllowHerdr: true})
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	writeKeys(key("or-one"), key("or-two"))
	setID("space-a")
	if restored := query(); restored["mode"] != "jev" || restored["has_capacity"] != true {
		t.Fatalf("restored catalog = %#v", restored)
	}
	policy = currentPolicy()
	if err := validateJevRunPolicy(policy, JevRunPolicyCheck{
		ManualOverride: true, Profile: "opencode/developer", Account: "auto", Task: "manual",
	}); err == nil {
		t.Fatal("restored JEV policy allowed a manual child launch")
	}
	if err := validateJevRunPolicy(policy, JevRunPolicyCheck{
		Resume: true, ResumeSessionValid: true, Profile: "opencode/developer", Account: "auto", Task: "continue",
	}); err != nil {
		t.Fatalf("valid resume under restored JEV policy was rejected: %v", err)
	}
	setID("space-b")
	if sibling := query(); sibling["jev_auto_select"] != false || len(accountIDs(sibling)) != 1 || accountIDs(sibling)[0] != "or-two" {
		t.Fatalf("same-folder sibling ID did not resolve its own policy: %#v", sibling)
	}
}
