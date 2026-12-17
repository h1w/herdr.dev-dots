package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestAvailableReexecReadsAtomicSpaceEditsInOrchestratorContext(t *testing.T) {
	// Each 'available' invocation uses the same mounted directories and Space
	// environment as the previous one, with fresh files written by the host.
	if os.Getenv("HERDR_TEST_AVAILABLE_HELPER") == "1" {
		folder := os.Getenv("HERDR_POOL_SPACE")
		os.Args = []string{"herdr-pool", "available", "--cwd", folder, "--space", folder, "--full"}
		main()
		os.Exit(0)
	}

	p, _ := testOrchestratorPaths(t)
	folder, bin := t.TempDir(), t.TempDir()
	// Keep the test independent of the host Podman service.
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\ncase \"$1\" in ps) echo '[]';; *) exit 1;; esac\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"developer", "reviewer"} {
		if err := saveProfileMeta(p.ProfileDir("opencode", profile), ProfileMeta{Harness: "opencode", Name: profile, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	const model = "openrouter/vendor/free:free"
	if err := saveWorkerAPICatalog(p, openRouterKeys, []ModelInfoSnap{{ID: model, IsFree: boolPtr(true)}}); err != nil {
		t.Fatal(err)
	}
	writeKeys := func(ids ...string) {
		t.Helper()
		var cfg APIKeyConfig
		for _, id := range ids {
			cfg.Keys = append(cfg.Keys, APIKeyEntry{ID: id, APIKey: "synthetic-" + id, Enabled: true, AllowHerdr: true, EnabledModels: []string{model}})
		}
		if err := saveAPIKeyConfig(p, openRouterKeys, cfg); err != nil {
			t.Fatal(err)
		}
	}
	writeKeys("or-one")
	reg := defaultRegistry()
	reg.Accounts = []Account{{ID: "oauth-one", Harness: "codex", ShowUsage: true, AllowHerdr: true}}
	a, b := defaultSpacePolicy("a"), defaultSpacePolicy("b")
	a.JevAutoSelect, b.JevAutoSelect = "true", "false"
	a.UseDefaultProfiles, a.AllowedProfiles = false, []string{"opencode/developer"}
	a.UseDefaultAccounts, a.AllowedAccounts = false, []string{"oauth-one", "or-one"}
	b.UseDefaultProfiles, b.AllowedProfiles = false, []string{"opencode/reviewer"}
	b.UseDefaultAccounts, b.AllowedAccounts = false, []string{"or-two"}
	reg.Spaces[spaceIDPolicyKey("space-b")] = b
	save := func() {
		t.Helper()
		reg.Spaces[spaceIDPolicyKey("space-a")] = a
		if err := saveRegistry(p, reg); err != nil {
			t.Fatal(err)
		}
	}
	type result struct {
		OrchestratorCatalog
		Mode           string               `json:"mode"`
		HasCapacity    *bool                `json:"has_capacity"`
		AvailableRoles []string             `json:"available_roles"`
		Policy         *ResolvedSpacePolicy `json:"policy"`
	}
	query := func(id string) result {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAvailableReexecReadsAtomicSpaceEditsInOrchestratorContext$")
		cmd.Env = []string{
			"HOME=" + folder, "PATH=" + bin, "HERDR_POOL_CONFIG_DIR=" + p.ConfigDir,
			"HERDR_POOL_DATA_DIR=" + p.DataDir, "HERDR_POOL_ORCHESTRATOR=1",
			"HERDR_POOL_SPACE=" + folder, "HERDR_POOL_SPACE_ID=" + id,
			"HERDR_TEST_AVAILABLE_HELPER=1", disableHindsightEnv + "=1", "GORACE=atexit_sleep_ms=0",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("available for %s: %v: %s", id, err, out)
		}
		var got result
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("decode available for %s: %v", id, err)
		}
		return got
	}
	checkJEV := func(why string, capacity bool, roles ...string) {
		t.Helper()
		save()
		got := query("space-a")
		if got.Mode != "jev" || !got.JevAutoSelect || got.Policy != nil || got.HasCapacity == nil ||
			*got.HasCapacity != capacity || !slices.Equal(got.AvailableRoles, roles) {
			t.Fatalf("%s: wrong JEV catalog %+v, want capacity %v and roles %v", why, got, capacity, roles)
		}
	}

	checkJEV("initial", true, "developer")
	a.APIPoolHerdrEnabled = map[string]bool{openRouterKeys.ID: false}
	checkJEV("provider paused", false)
	a.APIPoolHerdrEnabled = nil
	checkJEV("provider restored", true, "developer")
	a.AllowedProfiles = []string{}
	checkJEV("profiles cleared", false)
	a.AllowedProfiles = []string{"opencode/reviewer"}
	checkJEV("changed profile", true, "reviewer")

	// Replacing both accounts globally must not widen a Space's custom list.
	a.JevAutoSelect = "false"
	reg.Accounts[0].ID = "oauth-two"
	writeKeys("or-two")
	save()
	manual := query("space-a")
	if manual.JevAutoSelect || manual.Policy == nil || len(manual.Policy.AllowedAccounts) != 0 || len(manual.ModelsByHarness) != 0 {
		t.Fatalf("custom list acquired new global accounts: %+v", manual)
	}
	sibling := query("space-b")
	if sibling.JevAutoSelect || sibling.Policy == nil || !slices.Equal(sibling.Policy.AllowedAccounts, []string{"or-two"}) ||
		!containsCatalogModel(sibling.ModelsByHarness["opencode"], model) {
		t.Fatalf("same-folder sibling lost its own policy: %+v", sibling)
	}
	a.AllowedAccounts = []string{"oauth-two", "or-two"}
	save()
	manual = query("space-a")
	if manual.Policy == nil || !slices.Equal(manual.Policy.AllowedAccounts, a.AllowedAccounts) ||
		!containsCatalogModel(manual.ModelsByHarness["opencode"], model) {
		t.Fatalf("manual catalog did not pick up listed replacements: %+v", manual)
	}
	a.JevAutoSelect = "true"
	checkJEV("JEV restored", true, "reviewer")
}
