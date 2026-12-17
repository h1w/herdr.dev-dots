package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCollectWorkerHistoryScopesSortsAndKeepsProfiles(t *testing.T) {
	root := t.TempDir()
	space := filepath.Join(root, "space")
	if err := os.MkdirAll(space, 0o700); err != nil {
		t.Fatal(err)
	}
	p := Paths{SessionsDir: filepath.Join(root, "sessions")}
	save := func(id, stamp, profile, spaceID string, meta SessionMeta) {
		t.Helper()
		meta.RunID, meta.StartedAt, meta.Profile, meta.SpaceID = id, stamp, profile, spaceID
		meta.SpaceKey, meta.Cwd, meta.Harness, meta.Task = space, space, "codex", "Do the thing\nwith care"
		if err := saveSessionMeta(p.SessionDir(id), meta); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(p.SessionDir(id), "state"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stamp := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	save("legacy", stamp, "codex/old", "", SessionMeta{})
	save("developer", stamp, "codex/developer", "space-a", SessionMeta{})
	save("same-space", stamp, "codex/reviewer", "space-a", SessionMeta{})
	save("wrong-space-id", stamp, "codex/secret", "space-b", SessionMeta{})
	save("orchestrator", stamp, "orchestrator/codex", "space-a", SessionMeta{Orchestrator: true})
	if err := os.Mkdir(filepath.Join(p.SessionsDir, "not-a-session"), 0o700); err != nil {
		t.Fatal(err)
	}
	got := collectWorkerHistory(p, canonicalPath(space), "space-a", "codex/developer", "")
	if len(got.Sessions) != 1 || got.Sessions[0].RunID != "developer" || got.UnassignedTotal != 1 {
		t.Fatalf("profile filter or unassigned count failed: %+v", got)
	}
	if len(got.Profiles) != 2 || got.Profiles[0] != "codex/developer" || got.Profiles[1] != "codex/reviewer" {
		t.Fatalf("profile filter narrowed available profiles: %v", got.Profiles)
	}
	got = collectWorkerHistory(p, canonicalPath(space), "space-a", "", "")
	if len(got.Sessions) != 2 || got.Sessions[0].RunID != "developer" || got.Sessions[1].RunID != "same-space" {
		t.Fatalf("unexpected scoped sessions: %+v", got.Sessions)
	}
	if len(got.Profiles) != 2 || got.Profiles[0] != "codex/developer" || got.Profiles[1] != "codex/reviewer" {
		t.Fatalf("profiles = %v", got.Profiles)
	}
	pathOnly := collectWorkerHistory(p, canonicalPath(space), "", "", "")
	if len(pathOnly.Sessions) != 1 || pathOnly.Sessions[0].RunID != "legacy" {
		t.Fatalf("SpaceID-less listing included ID-scoped entries: %+v", pathOnly.Sessions)
	}
	if _, _, err := loadWorkerHistoryDetailsMeta(p, "legacy", canonicalPath(space), "space-a"); err == nil {
		t.Fatal("an unassigned transcript was available through a Space ID")
	}
}

func TestWorkerHistoryFollowsSpaceIDAcrossFolderChanges(t *testing.T) {
	root := t.TempDir()
	oldFolder, currentFolder := filepath.Join(root, "old-space"), filepath.Join(root, "current-space")
	for _, folder := range []string{oldFolder, currentFolder} {
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p := Paths{SessionsDir: filepath.Join(root, "sessions")}
	write := func(id, spaceKey, spaceID string) {
		t.Helper()
		meta := SessionMeta{RunID: id, StartedAt: time.Now().UTC().Format(time.RFC3339), Profile: "codex/developer", Harness: "codex",
			SpaceKey: spaceKey, SpaceID: spaceID, Cwd: currentFolder, Task: id}
		if err := saveSessionMeta(p.SessionDir(id), meta); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(p.SessionDir(id), "state"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("same-id-old-folder", oldFolder, "space-stable")
	write("different-id-old-folder", oldFolder, "space-other")
	write("unassigned-current-folder", currentFolder, "")

	byID := collectWorkerHistory(p, canonicalPath(currentFolder), "space-stable", "", "")
	if len(byID.Sessions) != 1 || byID.Sessions[0].RunID != "same-id-old-folder" {
		t.Fatalf("ID history should survive folder changes and exclude other IDs: %+v", byID.Sessions)
	}
	if _, _, err := loadWorkerHistoryDetailsMeta(p, "same-id-old-folder", canonicalPath(currentFolder), "space-stable"); err != nil {
		t.Fatalf("ID history details should accept a prior folder for the same ID: %v", err)
	}
	if _, _, err := loadWorkerHistoryDetailsMeta(p, "different-id-old-folder", canonicalPath(currentFolder), "space-stable"); err == nil {
		t.Fatal("history details crossed Space IDs")
	}
	byPath := collectWorkerHistory(p, canonicalPath(currentFolder), "", "", "")
	if len(byPath.Sessions) != 1 || byPath.Sessions[0].RunID != "unassigned-current-folder" {
		t.Fatalf("path-only history must remain exact-path and unassigned: %+v", byPath.Sessions)
	}
}

func TestWorkerHistoryResumeReasonsAndLock(t *testing.T) {
	root := t.TempDir()
	space := filepath.Join(root, "space")
	if err := os.Mkdir(space, 0o700); err != nil {
		t.Fatal(err)
	}
	p := Paths{SessionsDir: filepath.Join(root, "sessions")}
	makeMeta := func(id, harness string) SessionMeta {
		return SessionMeta{RunID: id, Harness: harness, Profile: harness + "/developer", SpaceKey: space, Cwd: space,
			StartedAt: time.Now().UTC().Format(time.RFC3339), Task: "task", NativeSessionID: "native"}
	}
	for _, h := range []string{"codex", "agy", "zcode", "opencode"} {
		m := makeMeta("run-"+h, h)
		if h == "zcode" {
			m.NativeSessionID = "sess_123e4567-e89b-12d3-a456-426614174000"
			m.NativeSessionVerified = true
			m.Model, m.Effort, m.JevSelected = "GLM-5.3-Flash", "high", true
		}
		if h == "opencode" {
			m.NativeSessionID = ""
		}
		if err := saveSessionMeta(p.SessionDir(m.RunID), m); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(p.SessionDir(m.RunID), "state"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	got := collectWorkerHistory(p, canonicalPath(space), "", "", "")
	byID := map[string]SessionMeta{}
	for _, meta := range got.Sessions {
		byID[meta.RunID] = meta
	}
	codex := makeWorkerHistoryEntry(p.SessionDir("run-codex"), byID["run-codex"], historyTestInspector)
	if !codex.CanResume {
		t.Fatalf("codex should resume: %+v", codex)
	}
	zcode := makeWorkerHistoryEntry(p.SessionDir("run-zcode"), byID["run-zcode"], historyTestInspector)
	if !zcode.CanResume || zcode.Effort != "high" || zcode.Model != "GLM-5.3-Flash" || !zcode.JevSelected {
		t.Fatalf("verified ZCode session should resume: %+v", zcode)
	}
	for id, reason := range map[string]string{"run-opencode": "native session ID"} {
		entry := makeWorkerHistoryEntry(p.SessionDir(id), byID[id], historyTestInspector)
		if entry.CanResume || !strings.Contains(entry.Reason, reason) {
			t.Errorf("%s eligibility = %+v", id, entry)
		}
	}
	unverified := makeMeta("run-zcode-unverified", "zcode")
	unverified.NativeSessionID = "sess_123e4567-e89b-12d3-a456-426614174000"
	if err := saveSessionMeta(p.SessionDir(unverified.RunID), unverified); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p.SessionDir(unverified.RunID), "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	entry := makeWorkerHistoryEntry(p.SessionDir(unverified.RunID), unverified, historyTestInspector)
	if entry.CanResume || !strings.Contains(entry.Reason, "unverified") {
		t.Fatalf("unverified ZCode session eligibility = %+v", entry)
	}
	lock, err := lockWorkerSession(p.SessionDir("run-codex"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if !workerHistoryActive(p.SessionDir("run-codex")) {
		t.Fatal("held advisory lock was not detected")
	}
}

func TestWorkerHistoryInspectsOnlyPagedMetadata(t *testing.T) {
	root := t.TempDir()
	space := filepath.Join(root, "space")
	if err := os.Mkdir(space, 0o700); err != nil {
		t.Fatal(err)
	}
	p := Paths{SessionsDir: filepath.Join(root, "sessions")}
	for _, id := range []string{"run-a", "run-b"} {
		meta := SessionMeta{RunID: id, Harness: "codex", Profile: "codex/developer", SpaceKey: space, Cwd: space, StartedAt: time.Now().UTC().Format(time.RFC3339), Task: "one\nline"}
		if err := saveSessionMeta(p.SessionDir(id), meta); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(p.SessionDir(id), "state"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	seen := []string{}
	cmdWorkerHistory(p, []string{"--space", space, "--limit", "1", "--offset", "1"}, func(meta SessionMeta) (string, string) {
		if meta.RunID == "" || meta.Cwd != space {
			t.Errorf("inspector received incomplete metadata: %+v", meta)
		}
		seen = append(seen, meta.RunID)
		return "restorable", "feature-a"
	})
	_ = w.Close()
	os.Stdout = old
	raw, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0] != "run-b" {
		t.Fatalf("inspected %v, want only paged run-b", seen)
	}
	var got workerHistoryCatalog
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode history output: %v (%s)", err, raw)
	}
	if got.Total != 2 || len(got.Sessions) != 1 || got.Sessions[0].RunID != "run-b" || got.Sessions[0].Worktree != "restorable" || got.Sessions[0].Branch != "feature-a" || !got.Sessions[0].CanResume {
		t.Fatalf("unexpected paged history: %+v", got)
	}
	if got.Sessions[0].Title != "one line" {
		t.Fatalf("title = %q", got.Sessions[0].Title)
	}
}

func TestWorkerHistoryRejectsMalformedMetadataAndSanitizesText(t *testing.T) {
	root := t.TempDir()
	p := Paths{SessionsDir: filepath.Join(root, "sessions")}
	if err := os.MkdirAll(p.SessionDir("run-bad"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.SessionDir("run-bad"), "meta.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := collectWorkerHistory(p, canonicalPath(root), "", "", "")
	if len(got.Sessions) != 0 {
		t.Fatalf("malformed metadata appeared: %+v", got)
	}
	if text := historyPlainText("token\x00\x01value", 100); text != "token value" {
		t.Fatalf("sanitized text = %q", text)
	}
}

func TestWorkerHistoryEligibilityAndScope(t *testing.T) {
	meta := SessionMeta{RunID: "run-a", Harness: "codex", Profile: "codex/developer", SpaceKey: "/space", Cwd: "/gone", StartedAt: time.Now().UTC().Format(time.RFC3339)}
	if ok, reason := historyResumeEligibility(meta, false, "restorable", true); !ok || reason != "" {
		t.Fatalf("restorable session eligibility = %t, %q", ok, reason)
	}
	meta.Harness = "agy"
	if ok, _ := historyResumeEligibility(meta, false, "present", true); !ok {
		t.Fatal("AGY --continue should be eligible")
	}
	meta.Profile = "opencode/developer"
	if validHistoryMeta("run-a", meta) {
		t.Fatal("profile/harness mismatch accepted")
	}
	meta.Profile = "codex/developer"
	meta.Harness = "codex"
	if !historyMetaInFolder("run-a", meta, canonicalPath("/space")) {
		t.Fatal("legacy path scoped record was rejected in its own folder")
	}
	if historyMetaInFolder("run-a", meta, canonicalPath("/elsewhere")) {
		t.Fatal("different canonical SpaceKey was accepted")
	}
}

func TestWorkerHistoryDetailsRejectsSessionDirectorySymlink(t *testing.T) {
	root := t.TempDir()
	p := Paths{SessionsDir: filepath.Join(root, "sessions")}
	space := filepath.Join(root, "space")
	if err := os.MkdirAll(space, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := SessionMeta{RunID: "real-run", Harness: "codex", Profile: "codex/developer", SpaceKey: space, Cwd: space, StartedAt: time.Now().UTC().Format(time.RFC3339)}
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(p.SessionDir(meta.RunID), p.SessionDir("linked-run")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadWorkerHistoryDetailsMeta(p, "linked-run", canonicalPath(space), ""); err == nil {
		t.Fatal("symlinked session directory was accepted")
	}
}

func historyTestInspector(meta SessionMeta) (string, string) {
	if meta.RunID == "" || meta.Cwd == "" {
		return "missing", ""
	}
	return "present", "test-branch"
}

func TestWorkerHistoryDetailsPreserveMultilineRussianText(t *testing.T) {
	task := "Исправить каталог\nи сохранить историю"
	summary := "Проверено чтение\nСессия восстановлена"
	gotTask, gotSummary := historyDetailText(task, 100), historyDetailText(summary, 100)
	if gotTask != task || gotSummary != summary {
		t.Fatalf("details changed line formatting: task=%q summary=%q", gotTask, gotSummary)
	}
	if title := historyPlainText(task, 160); title != "Исправить каталог и сохранить историю" {
		t.Fatalf("title is not single-line: %q", title)
	}
	if got := historyDetailText("я界", 1); got != "я" {
		t.Fatalf("rune limit split UTF-8 text: %q", got)
	}
}
