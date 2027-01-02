package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestParseGCMaxAge(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"", 14 * 24 * time.Hour, false},
		{"14d", 14 * 24 * time.Hour, false},
		{"2w", 14 * 24 * time.Hour, false},
		{"48h", 48 * time.Hour, false},
		{"30m", 30 * time.Minute, false},
		{"-1d", 0, true},
		{"bogus", 0, true},
	}
	for _, tt := range tests {
		got, err := parseGCMaxAge(tt.in)
		if (err != nil) != tt.wantErr {
			t.Errorf("parseGCMaxAge(%q) err = %v, wantErr %t", tt.in, err, tt.wantErr)
			continue
		}
		if !tt.wantErr && got != tt.want {
			t.Errorf("parseGCMaxAge(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func gcTestPaths(t *testing.T) Paths {
	t.Helper()
	dir := t.TempDir()
	p := Paths{
		DataDir:     dir,
		SessionsDir: filepath.Join(dir, "sessions"),
		LeasesDir:   filepath.Join(dir, "leases"),
		VaultsDir:   filepath.Join(dir, "vaults"),
	}
	for _, d := range []string{p.SessionsDir, p.LeasesDir, p.VaultsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func gcCreateSession(t *testing.T, p Paths, meta SessionMeta, stateBytes, artifactBytes int) string {
	t.Helper()
	dir := p.SessionDir(meta.RunID)
	if err := saveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	if stateBytes > 0 {
		sd := filepath.Join(dir, "state")
		if err := os.MkdirAll(sd, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sd, "data.bin"), make([]byte, stateBytes), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if artifactBytes > 0 {
		ad := filepath.Join(dir, "artifacts")
		if err := os.MkdirAll(ad, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ad, "out.bin"), make([]byte, artifactBytes), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestGCDryRunAndApply(t *testing.T) {
	p := gcTestPaths(t)
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	old := now.Add(-20 * 24 * time.Hour).Format(time.RFC3339)
	recent := now.Add(-2 * 24 * time.Hour).Format(time.RFC3339)

	// Protected top-level directory under DataDir must never be touched.
	vaultMarker := filepath.Join(p.VaultsDir, "codex-1", "auth.json")
	if err := os.MkdirAll(filepath.Dir(vaultMarker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vaultMarker, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	expiredDir := gcCreateSession(t, p, SessionMeta{
		RunID: "expired-run", Harness: "codex", Profile: "codex/developer",
		StartedAt: old, EndedAt: old,
	}, 1024, 512)
	recentDir := gcCreateSession(t, p, SessionMeta{
		RunID: "recent-run", Harness: "codex", Profile: "codex/developer",
		StartedAt: recent, EndedAt: recent,
	}, 256, 0)
	unendedRecentDir := gcCreateSession(t, p, SessionMeta{
		RunID: "unended-recent", Harness: "codex", Profile: "codex/developer",
		StartedAt: recent,
	}, 128, 0)
	unendedOldDir := gcCreateSession(t, p, SessionMeta{
		RunID: "unended-old", Harness: "codex", Profile: "codex/developer",
		StartedAt: old,
	}, 64, 0)

	// Dry-run must preserve everything and report exact eligible counts.
	dry, err := runGC(p, gcOptions{MaxAge: 14 * 24 * time.Hour, Apply: false, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Applied || dry.Scanned != 4 || dry.Eligible != 2 || dry.Removed != 0 {
		t.Fatalf("dry-run report = %+v", dry)
	}
	if dry.ReclaimedBytes <= 0 {
		t.Fatalf("expected positive dry-run reclaimed bytes, got %d", dry.ReclaimedBytes)
	}
	for _, d := range []string{expiredDir, recentDir, unendedRecentDir, unendedOldDir} {
		if _, err := os.Stat(d); err != nil {
			t.Fatalf("dry-run removed %s: %v", d, err)
		}
	}

	// Apply removes only expired + unended-old, keeping recent + vaults.
	applied, err := runGC(p, gcOptions{MaxAge: 14 * 24 * time.Hour, Apply: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if !applied.Applied || applied.Removed != 2 || applied.Eligible != 2 {
		t.Fatalf("apply report = %+v", applied)
	}
	if _, err := os.Stat(expiredDir); !os.IsNotExist(err) {
		t.Errorf("expected %s to be removed", expiredDir)
	}
	if _, err := os.Stat(unendedOldDir); !os.IsNotExist(err) {
		t.Errorf("expected %s to be removed", unendedOldDir)
	}
	if _, err := os.Stat(recentDir); err != nil {
		t.Errorf("expected %s to remain: %v", recentDir, err)
	}
	if _, err := os.Stat(unendedRecentDir); err != nil {
		t.Errorf("expected %s to remain: %v", unendedRecentDir, err)
	}
	if _, err := os.Stat(vaultMarker); err != nil {
		t.Errorf("vault marker touched: %v", err)
	}
}

func TestGCSkipsActiveLeaseAndLockedSessions(t *testing.T) {
	p := gcTestPaths(t)
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	old := now.Add(-30 * 24 * time.Hour).Format(time.RFC3339)

	leasedDir := gcCreateSession(t, p, SessionMeta{
		RunID: "leased-old", Harness: "codex", Profile: "codex/developer",
		StartedAt: old, EndedAt: old,
	}, 512, 0)
	lease, err := writeLease(p, LeaseEntry{
		RunID: "leased-old", PID: os.Getpid(), AccountID: "codex-1",
		Harness: "codex", Profile: "codex/developer", SpaceKey: "/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })

	rootLockedDir := gcCreateSession(t, p, SessionMeta{
		RunID: "root-locked-old", Harness: "codex", Profile: "codex/developer",
		StartedAt: old, EndedAt: old,
	}, 512, 0)
	rootLock, err := os.OpenFile(filepath.Join(rootLockedDir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(rootLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rootLock.Close() })

	stateLockedDir := gcCreateSession(t, p, SessionMeta{
		RunID: "state-locked-old", Harness: "codex", Profile: "codex/developer",
		StartedAt: old, EndedAt: old,
	}, 512, 0)
	stateLock, err := os.OpenFile(filepath.Join(stateLockedDir, "state", ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(stateLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stateLock.Close() })

	report, err := runGC(p, gcOptions{MaxAge: 14 * 24 * time.Hour, Apply: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if report.Scanned != 3 || report.SkippedActive != 3 || report.Eligible != 0 || report.Removed != 0 {
		t.Fatalf("report = %+v, want all 3 skipped as active", report)
	}
	for _, d := range []string{leasedDir, rootLockedDir, stateLockedDir} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("active session %s was removed: %v", d, err)
		}
	}
}

func TestGCKeepMetaAndEditProfilePreservation(t *testing.T) {
	p := gcTestPaths(t)
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	older := now.Add(-40 * 24 * time.Hour).Format(time.RFC3339)
	old := now.Add(-20 * 24 * time.Hour).Format(time.RFC3339)

	// Keep-meta prunes state/ and artifacts/ but keeps meta.json.
	kmDir := gcCreateSession(t, p, SessionMeta{
		RunID: "keep-meta-run", Harness: "codex", Profile: "codex/developer",
		StartedAt: old, EndedAt: old,
	}, 1024, 256)

	// Two stopped --edit-profile sessions for an unseeded profile-state root.
	// The newest one must be preserved; the older one can be pruned.
	oldEditDir := gcCreateSession(t, p, SessionMeta{
		RunID: "edit-older", Harness: "codex", Profile: "codex/reviewer",
		EditProfile: true, SpaceID: "space-1", SpaceKey: "/repo",
		StartedAt: older, EndedAt: older,
	}, 256, 0)
	newEditDir := gcCreateSession(t, p, SessionMeta{
		RunID: "edit-newer", Harness: "codex", Profile: "codex/reviewer",
		EditProfile: true, SpaceID: "space-1", SpaceKey: "/repo",
		StartedAt: old, EndedAt: old,
	}, 256, 0)

	report, err := runGC(p, gcOptions{MaxAge: 14 * 24 * time.Hour, KeepMeta: true, Apply: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if report.SkippedProtected != 1 || report.Removed != 2 || report.ReclaimedBytes != 1024+256+256 {
		t.Fatalf("report = %+v", report)
	}
	if _, err := os.Stat(filepath.Join(kmDir, "meta.json")); err != nil {
		t.Errorf("expected meta.json to remain: %v", err)
	}
	if _, err := os.Stat(filepath.Join(kmDir, "state")); !os.IsNotExist(err) {
		t.Errorf("expected state/ to be removed")
	}
	if _, err := os.Stat(filepath.Join(kmDir, "artifacts")); !os.IsNotExist(err) {
		t.Errorf("expected artifacts/ to be removed")
	}
	if _, err := os.Stat(filepath.Join(oldEditDir, "state")); !os.IsNotExist(err) {
		t.Errorf("expected older edit-profile state/ to be pruned")
	}
	if _, err := os.Stat(filepath.Join(newEditDir, "state")); err != nil {
		t.Errorf("expected newest unseeded edit-profile state/ to be preserved: %v", err)
	}
}
