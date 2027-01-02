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

func TestGCStorageSummaryAndExtraScopesCleanup(t *testing.T) {
	p := gcTestPaths(t)
	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)

	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	d20 := now.Add(-20 * 24 * time.Hour)
	d5 := now.Add(-5 * 24 * time.Hour)
	d2 := now.Add(-2 * 24 * time.Hour)
	h6 := now.Add(-6 * time.Hour)

	// Worker sessions at different ages: 20d, 5d, 2d, 6h (and one active lease).
	gcCreateSession(t, p, SessionMeta{
		RunID: "w-20d", Harness: "opencode", Profile: "opencode/developer",
		SpaceID: "sp-a", SpaceKey: "/repo/alpha", StartedAt: d20.Format(time.RFC3339), EndedAt: d20.Format(time.RFC3339),
	}, 4000, 1000)
	gcCreateSession(t, p, SessionMeta{
		RunID: "w-5d", Harness: "opencode", Profile: "opencode/developer",
		SpaceID: "sp-a", SpaceKey: "/repo/alpha", StartedAt: d5.Format(time.RFC3339), EndedAt: d5.Format(time.RFC3339),
	}, 2000, 0)
	gcCreateSession(t, p, SessionMeta{
		RunID: "w-2d", Harness: "codex", Profile: "codex/developer",
		SpaceID: "sp-b", SpaceKey: "/repo/beta", StartedAt: d2.Format(time.RFC3339), EndedAt: d2.Format(time.RFC3339),
	}, 1000, 0)
	gcCreateSession(t, p, SessionMeta{
		RunID: "w-active", Harness: "codex", Profile: "orchestrator/codex", Orchestrator: true,
		SpaceID: "sp-a", SpaceKey: "/repo/alpha", StartedAt: h6.Format(time.RFC3339),
	}, 500, 0)
	lease, err := writeLease(p, LeaseEntry{
		RunID: "w-active", PID: os.Getpid(), AccountID: "codex-1",
		Harness: "codex", Profile: "orchestrator/codex", SpaceKey: "/repo/alpha",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })

	// Active orchestrator root with both old (20d) and recent (6h) artifacts.
	activeOrch := orchestratorStateRoot(p, "sp-a", "/repo/alpha", "codex")
	if err := os.MkdirAll(filepath.Join(activeOrch, "artifacts"), 0o700); err != nil {
		t.Fatal(err)
	}
	oldArt := filepath.Join(activeOrch, "artifacts", "old-video.mp4")
	newArt := filepath.Join(activeOrch, "artifacts", "new-video.mp4")
	chatFile := filepath.Join(activeOrch, "chat.jsonl")
	for _, f := range []struct {
		path string
		size int
		mt   time.Time
	}{
		{oldArt, 8000, d20},
		{newArt, 3000, h6},
		{chatFile, 1500, h6},
	} {
		if err := os.WriteFile(f.path, make([]byte, f.size), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(f.path, f.mt, f.mt)
	}

	// Inactive old orchestrator root (20d old).
	oldOrch := orchestratorStateRoot(p, "sp-old", "/repo/old", "codex")
	if err := os.MkdirAll(filepath.Join(oldOrch, "artifacts"), 0o700); err != nil {
		t.Fatal(err)
	}
	oldOrchChat := filepath.Join(oldOrch, "chat.jsonl")
	oldOrchArt := filepath.Join(oldOrch, "artifacts", "old-clip.mp4")
	for _, f := range []struct {
		path string
		size int
	}{{oldOrchChat, 6000}, {oldOrchArt, 4000}} {
		if err := os.WriteFile(f.path, make([]byte, f.size), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(f.path, d20, d20)
	}
	_ = os.Chtimes(filepath.Join(oldOrch, "artifacts"), d20, d20)
	_ = os.Chtimes(oldOrch, d20, d20)

	// Old preview cache entry.
	prevDir := filepath.Join(cacheDir, "herdr-pool", "previews", "abc123")
	if err := os.MkdirAll(prevDir, 0o700); err != nil {
		t.Fatal(err)
	}
	prevFile := filepath.Join(prevDir, "video.mp4")
	if err := os.WriteFile(prevFile, make([]byte, 2500), 0o400); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(prevFile, d20, d20)
	_ = os.Chtimes(prevDir, d20, d20)

	summary, err := collectGCStorageSummary(p, now)
	if err != nil {
		t.Fatalf("collectGCStorageSummary: %v", err)
	}
	if summary.WorkerSessions.Count != 4 || summary.WorkerSessions.ActiveCount != 1 {
		t.Fatalf("worker stats = %+v", summary.WorkerSessions)
	}
	if summary.OrchestratorState.Count != 2 || summary.OrchestratorState.ActiveCount != 1 {
		t.Fatalf("orch stats = %+v", summary.OrchestratorState)
	}
	if summary.OrchestratorState.ArtifactsBytes != 8000+3000+4000 {
		t.Fatalf("orch artifacts bytes = %d, want 15000", summary.OrchestratorState.ArtifactsBytes)
	}
	if summary.PreviewCache.Count != 1 || summary.PreviewCache.Bytes != 2500 {
		t.Fatalf("preview stats = %+v", summary.PreviewCache)
	}
	// Check 7d bucket: w-20d (eligible), oldArt (8000) + oldOrchArt (4000), oldOrch (10000), prevFile (2500).
	var b7 *gcRetentionBucket
	for i := range summary.Buckets {
		if summary.Buckets[i].Days == 7 {
			b7 = &summary.Buckets[i]
		}
	}
	if b7 == nil || b7.WorkerEligible != 1 || b7.OrchArtifactsBytes != 12000 ||
		b7.OrchArtifactsInKeptSpacesBytes != 8000 || b7.OrchSpacesEligible != 1 ||
		b7.OrchSpacesBytes != 10000 || b7.PreviewBytes != 2500 {
		t.Fatalf("7d bucket = %+v", b7)
	}

	// Apply cleanup for 3d with workers + artifacts + orchestrators + previews.
	workersOn := true
	report, err := runGC(p, gcOptions{
		MaxAge:               3 * 24 * time.Hour,
		Apply:                true,
		Now:                  now,
		IncludeWorkers:       &workersOn,
		IncludeArtifacts:     true,
		IncludeOrchestrators: true,
		IncludePreviews:      true,
	})
	if err != nil {
		t.Fatalf("runGC apply: %v", err)
	}
	// w-20d and w-5d removed; w-2d and w-active kept.
	if report.Removed != 2 || report.OrchSpacesRemoved != 1 || report.OrchArtifactsRemoved != 1 || report.PreviewsRemoved != 1 {
		t.Fatalf("apply report = %+v", report)
	}
	if _, err := os.Stat(oldArt); !os.IsNotExist(err) {
		t.Errorf("expected old artifact in active space to be removed")
	}
	if _, err := os.Stat(newArt); err != nil {
		t.Errorf("expected recent artifact in active space to remain: %v", err)
	}
	if _, err := os.Stat(chatFile); err != nil {
		t.Errorf("expected active orchestrator chat to remain: %v", err)
	}
	if _, err := os.Stat(oldOrch); !os.IsNotExist(err) {
		t.Errorf("expected inactive old orchestrator dir to be removed")
	}
	if _, err := os.Stat(prevDir); !os.IsNotExist(err) {
		t.Errorf("expected old preview cache dir to be removed")
	}
}
