package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func testLeasePaths(t *testing.T) Paths {
	t.Helper()
	root := t.TempDir()
	return Paths{LeasesDir: filepath.Join(root, "leases"), SessionsDir: filepath.Join(root, "sessions")}
}

func TestPruneAndListLeasesKeepsLockedLeaseRegardlessOfPID(t *testing.T) {
	t.Setenv("HERDR_POOL_ORCHESTRATOR", "")
	p := testLeasePaths(t)
	lease, err := writeLease(p, LeaseEntry{RunID: "current", PID: 2147483647, AccountID: "acct"})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	raw, err := os.ReadFile(p.LeasePath("current"))
	if err != nil {
		t.Fatal(err)
	}
	var disk leaseFileEntry
	if err := json.Unmarshal(raw, &disk); err != nil || !disk.LeaseLock {
		t.Fatalf("lease file marker = %v, unmarshal error = %v", disk.LeaseLock, err)
	}

	got := pruneAndListLeases(p)
	if len(got) != 1 || got[0].RunID != "current" {
		t.Fatalf("pruneAndListLeases() = %#v, want the locked lease", got)
	}
	raw, err = json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "lease_lock") {
		t.Fatalf("lease lock marker leaked into CLI lease JSON: %s", raw)
	}
}

func TestPruneAndListLeasesRemovesUnlockedLeaseEvenWhenPIDIsAlive(t *testing.T) {
	p := testLeasePaths(t)
	t.Setenv("HERDR_POOL_ORCHESTRATOR", "1")
	lease, err := writeLease(p, LeaseEntry{RunID: "stale", PID: os.Getpid(), AccountID: "acct"})
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}

	if got := pruneAndListLeases(p); len(got) != 0 {
		t.Fatalf("pruneAndListLeases() = %#v, want stale lease removed", got)
	}
	if _, err := os.Stat(p.LeasePath("stale")); !os.IsNotExist(err) {
		t.Fatalf("stale lease still exists: %v", err)
	}
}

func TestLeasePruneDuringResume(t *testing.T) {
	p := testLeasePaths(t)
	entry := LeaseEntry{RunID: "resumed", PID: os.Getpid(), AccountID: "acct"}
	for range 20 {
		old, err := writeLease(p, entry)
		if err != nil {
			t.Fatal(err)
		}
		old.Close() // Simulate exit without unlinking the lease.
		done := make(chan struct{})
		go func() {
			defer close(done)
			pruneAndListLeases(p)
		}()
		current, err := writeLease(p, entry)
		<-done
		if err != nil {
			t.Fatal(err)
		}
		got := countLeasesByAccount(pruneAndListLeases(p))
		current.Close()
		if got[entry.AccountID] != 1 {
			t.Fatalf("newly published lease lost during pruning: %v", got)
		}
	}
}

func TestPruneAndListLeasesPreservesLegacyLease(t *testing.T) {
	t.Setenv("HERDR_POOL_ORCHESTRATOR", "")
	p := testLeasePaths(t)
	if err := os.MkdirAll(p.LeasesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := []byte(`{"run_id":"legacy","pid":` + strconv.Itoa(os.Getpid()) + `,"account_id":"acct","started_at":"2026-01-01T00:00:00Z"}`)
	if err := os.WriteFile(p.LeasePath("legacy"), legacy, 0o600); err != nil {
		t.Fatal(err)
	}

	got := pruneAndListLeases(p)
	if len(got) != 1 || got[0].RunID != "legacy" {
		t.Fatalf("pruneAndListLeases() = %#v, want legacy lease preserved", got)
	}
}

func TestPruneAndListLeasesRemovesStaleLegacyLeaseOnHost(t *testing.T) {
	t.Setenv("HERDR_POOL_ORCHESTRATOR", "")
	p := testLeasePaths(t)
	if err := os.MkdirAll(p.LeasesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := []byte(`{"run_id":"legacy-stale","pid":2147483647,"account_id":"acct","started_at":"2026-01-01T00:00:00Z"}`)
	if err := os.WriteFile(p.LeasePath("legacy-stale"), legacy, 0o600); err != nil {
		t.Fatal(err)
	}

	if got := pruneAndListLeases(p); len(got) != 0 {
		t.Fatalf("pruneAndListLeases() = %#v, want stale legacy lease pruned", got)
	}
	if _, err := os.Stat(p.LeasePath("legacy-stale")); !os.IsNotExist(err) {
		t.Fatalf("stale legacy lease still exists: %v", err)
	}
}

func TestPruneAndListLeasesPreservesLegacyLeaseInOrchestratorSandbox(t *testing.T) {
	t.Setenv("HERDR_POOL_ORCHESTRATOR", "1")
	p := testLeasePaths(t)
	if err := os.MkdirAll(p.LeasesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := []byte(`{"run_id":"legacy-invisible","pid":2147483647,"account_id":"acct","started_at":"2026-01-01T00:00:00Z"}`)
	if err := os.WriteFile(p.LeasePath("legacy-invisible"), legacy, 0o600); err != nil {
		t.Fatal(err)
	}

	got := pruneAndListLeases(p)
	if len(got) != 1 || got[0].RunID != "legacy-invisible" {
		t.Fatalf("pruneAndListLeases() = %#v, want sandbox legacy lease preserved", got)
	}
}
