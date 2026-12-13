package main

import (
	"os"
	"path/filepath"
	"testing"

	"herdr-pool/internal/hindroute"
)

func TestSyncedProviderPreservesIDAndRejectsConflicts(t *testing.T) {
	dir := t.TempDir()
	const id = "custom-example-aa123abc"
	const base = "https://example.test/v1"
	pr, err := syncedProvider(dir, nil, id, "Example", base)
	if err != nil || pr.ID != id || pr.BaseURL != base {
		t.Fatalf("unexpected result %+v %v", pr, err)
	}
	for _, bad := range []string{"../other", "openrouter", "custom-not-valid"} {
		if _, err := syncedProvider(dir, nil, bad, "Example", base); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if _, err := syncedProvider(dir, []hindroute.APIProvider{pr}, id, "Example", base); err == nil {
		t.Fatal("overwrote provider")
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := syncedProvider(dir, nil, id, "Example", base); err == nil {
		t.Fatal("adopted existing store")
	}
}

func TestPendingAccountExcludedFromSpaceRouting(t *testing.T) {
	reg := defaultRegistry()
	reg.Accounts = []Account{{ID: "kimi-3", Harness: "kimi", Number: 3, Pending: true, AllowHerdr: true, ShowUsage: true}}
	if reg.Accounts[0].IsActive() {
		t.Fatal("pending slots must not run a streamer")
	}
	for _, useDefault := range []bool{false, true} {
		reg.Spaces = map[string]SpacePolicy{"/repo": {UseDefaultAccounts: useDefault, AllowedAccounts: []string{"kimi-3"}}}
		if got := resolveSpacePolicy(reg, nil, "/repo").AllowedAccounts; len(got) != 0 {
			t.Fatalf("pending account routed: %v", got)
		}
	}
}
