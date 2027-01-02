package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func artifactFixture(t *testing.T) (Paths, SessionMeta, artifactQuery) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	p := Paths{DataDir: root, SessionsDir: filepath.Join(root, "sessions")}
	stamp := time.Date(2026, 12, 18, 12, 30, 0, 0, time.UTC)
	meta := SessionMeta{RunID: "run-one", TerminalID: "t5", Harness: "codex", SpaceID: "space-a",
		SpaceKey: "/project", StartedAt: stamp.Format(time.RFC3339)}
	q := artifactQuery{ID: meta.TerminalID, SpaceID: meta.SpaceID, CreatedMS: stamp.UnixMilli() + 150, Raw: "/mnt/data/catalog.json"}
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	return p, meta, q
}

func TestArtifactLinkParsing(t *testing.T) {
	for raw, rel := range map[string]string{
		"/mnt/data/catalog.json":                         "catalog.json",
		"sandbox:/mnt/data/a/файл%20v1.json":             "a/файл v1.json",
		"file:///mnt/data/test%23a%25+b.html#anchor":     "test#a%+b.html",
		"file://localhost/mnt/data/page.html?mode=large": "page.html",
		"/mnt/data/%2520.txt":                            "%20.txt",
	} {
		if got, ok := artifactRelativePath(raw); !ok || got != rel {
			t.Errorf("%s resolved to %q, valid=%v", raw, got, ok)
		}
	}
	for _, raw := range []string{
		"/etc/passwd", "/mnt/data", "/mnt/data/", "/mnt/data-other/file", "sandbox:/secret",
		"https://example.org/mnt/data/file", "file://elsewhere/mnt/data/a", "file://user@localhost/mnt/data/a",
		"/mnt/data//etc/passwd", "/mnt/data/.", "/mnt/data/a/../b", "/mnt/data/%2E%2e/foo",
		"/mnt/data/dir%2f..%2fsecret", "/mnt/data/%00a", "/mnt/data/%0dtest", "/mnt/data/%5cfoo", "/mnt/data/%ZZ",
	} {
		if rel, ok := artifactRelativePath(raw); ok {
			t.Errorf("accepted %q as %q", raw, rel)
		}
	}
}

func TestArtifactMountFollowsChatAndRespectsWorkspace(t *testing.T) {
	p, meta, query := artifactFixture(t)
	if usesExternalDataMount(WorkspaceResolution{Cwd: "/home/user/repo"}, []string{"/opt/tools"}, []string{"/mnt/data-backup"}) {
		t.Fatal("unrelated directory blocked artifact mount")
	}
	mount := func(m SessionMeta) string {
		t.Helper()
		var layout SandboxLayout
		if err := mountArtifacts(p, m, &layout); err != nil {
			t.Fatal(err)
		}
		if len(layout.Mounts) != 1 || layout.Mounts[0] != (SandboxMount{Src: artifactDir(p, m), Dst: "/mnt/data"}) {
			t.Fatalf("unexpected mounts %+v", layout.Mounts)
		}
		dir := layout.Mounts[0].Src
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("artifact directory %q: %v, %v", dir, info, err)
		}
		return dir
	}
	one := mount(meta)
	if one != mount(meta) || one != filepath.Join(p.SessionDir(meta.RunID), "artifacts") {
		t.Fatal("worker resume lost its files")
	}
	meta.RunID = "another"
	if mount(meta) == one {
		t.Fatal("worker runs share files")
	}
	meta.Orchestrator = true
	chat := mount(meta)
	meta.RunID, meta.AccountID = "reopen", "another-account"
	if chat == one || mount(meta) != chat {
		t.Fatal("reopening an orchestrator should reuse only its chat's files")
	}
	meta.SpaceID = "space-b"
	if mount(meta) == chat {
		t.Fatal("two Spaces share files")
	}
	meta.SpaceID, meta.Harness = "space-a", "opencode"
	if mount(meta) == chat {
		t.Fatal("two harnesses share files")
	}
	for _, tc := range []struct {
		cwd    string
		ro, rw []string
		edit   bool
	}{
		{cwd: "/mnt/data/project"}, {cwd: "/mnt"}, {ro: []string{"/mnt/data"}},
		{rw: []string{"/mnt/data/files"}}, {edit: true},
	} {
		meta.EditProfile = tc.edit
		var layout SandboxLayout
		meta.ExternalDataMount = usesExternalDataMount(WorkspaceResolution{Cwd: tc.cwd}, tc.ro, tc.rw)
		err := mountArtifacts(p, meta, &layout)
		if err != nil || len(layout.Mounts) != 0 {
			t.Fatalf("unexpected artifact mount for %+v: %v, %v", tc, layout.Mounts, err)
		}
		meta.RunID = "run-one"
		if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
			t.Fatal(err)
		}
		if result := sessionArtifact(p, query); result.State != "pass" {
			t.Errorf("intercepted a native link for %+v: %+v", tc, result)
		}
	}
}

func TestArtifactPreviewUsesOnlyClickedSession(t *testing.T) {
	p, meta, q := artifactFixture(t)
	save := func(m SessionMeta, body string) string {
		t.Helper()
		if err := saveSessionMeta(p.SessionDir(m.RunID), m); err != nil {
			t.Fatal(err)
		}
		if err := mountArtifacts(p, m, &SandboxLayout{}); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(artifactDir(p, m), "catalog.json")
		if err := os.WriteFile(file, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return file
	}
	other := meta
	other.RunID, other.TerminalID = "run-two", "t6"
	save(other, "wrong terminal")
	other.RunID, other.TerminalID, other.SpaceID = "run-three", q.ID, "space-b"
	save(other, "wrong Space")
	other.RunID, other.SpaceID, other.StartedAt = "run-four", q.SpaceID, "2026-12-18T12:29:59Z"
	save(other, "reused ID")
	if got := sessionArtifact(p, q); got.State != "missing" || got.Path != "" {
		t.Fatalf("fell back to a different session: %+v", got)
	}
	meta.Orchestrator, meta.EndedAt = true, "2026-12-18T12:31:00Z"
	src := save(meta, "right file")
	got := sessionArtifact(p, q)
	if got.State != "ready" || filepath.Base(got.Path) != "catalog.json" || !isChildPath(os.Getenv("XDG_CACHE_HOME"), got.Path) {
		t.Fatalf("preview = %+v", got)
	}
	if info, err := os.Stat(got.Path); err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("preview permissions: %v, %v", info, err)
	}
	if err := os.WriteFile(src, []byte("updated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(got.Path); err != nil || string(b) != "right file" {
		t.Fatalf("preview followed changing source: %q, %v", b, err)
	}
	if next := sessionArtifact(p, q); next.State != got.State || next.Path != got.Path {
		t.Fatalf("reopened as %+v", next)
	}
	if b, err := os.ReadFile(got.Path); err != nil || string(b) != "updated" {
		t.Fatalf("preview not refreshed: %q, %v", b, err)
	}
	q.CreatedMS += 1000
	if got := sessionArtifact(p, q); got.State != "pass" {
		t.Fatalf("terminal ID matched stale session: %+v", got)
	}
}

func TestArtifactPreviewHandlesSentencePunctuation(t *testing.T) {
	p, meta, q := artifactFixture(t)
	if err := mountArtifacts(p, meta, &SandboxLayout{}); err != nil {
		t.Fatal(err)
	}
	dir := artifactDir(p, meta)
	for _, name := range []string{"catalog.json", "catalog.json!"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for raw, want := range map[string]string{
		"/mnt/data/catalog.json.":   "catalog.json",
		"/mnt/data/catalog.json!":   "catalog.json!",
		"/mnt/data/catalog.json…":   "catalog.json",
		"/mnt/data/catalog.json%2E": "",
		"/mnt/data/..!!":            "",
	} {
		q.Raw = raw
		got := sessionArtifact(p, q)
		if want == "" && got.Path == "" {
			continue
		}
		if got.State != "ready" || filepath.Base(got.Path) != want {
			t.Errorf("%s resolved as %+v, want %q", raw, got, want)
		}
	}
}

func TestArtifactPreviewRejectsSpecialFilesAndSymlinks(t *testing.T) {
	p, meta, q := artifactFixture(t)
	dir := artifactDir(p, meta)
	outside := filepath.Join(p.DataDir, "other")
	for _, err := range []error{
		os.Mkdir(dir, 0o700),
		os.WriteFile(outside, []byte("outside"), 0o600),
		os.Symlink(outside, filepath.Join(dir, "leaf")),
		os.Symlink(p.DataDir, filepath.Join(dir, "parent")),
		os.Link(outside, filepath.Join(dir, "hard")),
		os.Mkdir(filepath.Join(dir, "folder"), 0o700),
		syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{"leaf", "parent/other", "hard", "folder", "pipe", "%2e%2e/other"} {
		q.Raw = "/mnt/data/" + rel
		if got := sessionArtifact(p, q); got.Path != "" || (got.State != "invalid" && got.State != "unavailable") {
			t.Errorf("%q resolved as %+v", rel, got)
		}
	}
	meta.RunID = "bad-root"
	if err := os.Mkdir(p.SessionDir(meta.RunID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(p.DataDir, artifactDir(p, meta)); err != nil {
		t.Fatal(err)
	}
	if err := mountArtifacts(p, meta, &SandboxLayout{}); err == nil {
		t.Fatal("mounted a symlink as the artifact root")
	}
}

func TestArtifactBwrapWritesSurviveExit(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap unavailable")
	}
	p, meta, q := artifactFixture(t)
	home := t.TempDir()
	ws := WorkspaceResolution{Cwd: home, SpaceKey: home}
	var layout SandboxLayout
	if err := mountArtifacts(p, meta, &layout); err != nil {
		t.Fatal(err)
	}
	args := buildBwrapArgs(home, p, ws, NetModeOffline, &layout, nil, nil, []string{"HOME=" + home},
		[]string{"/bin/sh", "-ec", `test ! -e "$1" && printf saved > /mnt/data/catalog.json`, "sh", p.SessionDir(meta.RunID)})
	out, err := exec.Command("bwrap", args...).CombinedOutput()
	if err != nil && (strings.Contains(string(out), "Operation not permitted") || strings.Contains(string(out), "No permissions to create")) {
		t.Skipf("bwrap blocked by the test environment: %s", out)
	}
	if err != nil {
		t.Fatalf("sandbox write failed: %v: %s", err, out)
	}
	got := sessionArtifact(p, q)
	if data, err := os.ReadFile(got.Path); err != nil || string(data) != "saved" {
		t.Fatalf("after exit got %+v: %q, %v", got, data, err)
	}
}

func TestArtifactPreviewWrappedPrefixPunctuationAndWorkspace(t *testing.T) {
	p, meta, q := artifactFixture(t)
	wsDir := t.TempDir()
	meta.Cwd = wsDir
	meta.SpaceKey = wsDir
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	if err := mountArtifacts(p, meta, &SandboxLayout{}); err != nil {
		t.Fatal(err)
	}
	dir := artifactDir(p, meta)
	for _, name := range []string{
		"TestSim-33-BankShoulder.mp4",
		"TestSim-33-SideBySide.mp4",
		"TestSim-34-LoadedLip.mp4",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Symlink matching the prefix must never appear in choices.
	if err := os.Symlink("/etc/hostname", filepath.Join(dir, "TestSim-33-Symlink.mp4")); err != nil {
		t.Fatal(err)
	}

	// 1. Trailing parenthesis / punctuation on sandbox: URI resolves cleanly.
	q.Raw = "sandbox:/mnt/data/TestSim-34-LoadedLip.mp4)"
	if got := sessionArtifact(p, q); got.State != "ready" || filepath.Base(got.Path) != "TestSim-34-LoadedLip.mp4" {
		t.Fatalf("trailing paren sandbox URI = %+v", got)
	}

	// 2. Unique wrapped prefix resolves immediately to ready.
	q.Raw = "sandbox:/mnt/data/TestSim-34-"
	if got := sessionArtifact(p, q); got.State != "ready" || filepath.Base(got.Path) != "TestSim-34-LoadedLip.mp4" {
		t.Fatalf("unique wrapped prefix = %+v", got)
	}

	// 3. Ambiguous wrapped prefix returns regular-file choices (excluding symlinks).
	q.Raw = "sandbox:/mnt/data/TestSim-33-"
	got := sessionArtifact(p, q)
	if got.State != "choices" || len(got.Choices) != 2 ||
		got.Choices[0].Name != "TestSim-33-BankShoulder.mp4" ||
		got.Choices[1].Name != "TestSim-33-SideBySide.mp4" ||
		got.Choices[0].Raw != "sandbox:/mnt/data/TestSim-33-BankShoulder.mp4" {
		t.Fatalf("ambiguous wrapped prefix = %+v", got)
	}

	// 4. sandbox:/<workspace-path> resolves files inside the session workspace, never outside.
	if err := os.MkdirAll(filepath.Join(wsDir, "renders"), 0o700); err != nil {
		t.Fatal(err)
	}
	wsFile := filepath.Join(wsDir, "renders", "clip.mp4")
	if err := os.WriteFile(wsFile, []byte("clip"), 0o600); err != nil {
		t.Fatal(err)
	}
	q.Raw = "sandbox:" + wsFile
	if wsGot := sessionArtifact(p, q); wsGot.State != "ready" || filepath.Base(wsGot.Path) != "clip.mp4" {
		t.Fatalf("workspace sandbox URI = %+v", wsGot)
	}
	q.Raw = "sandbox:/etc/passwd"
	if outside := sessionArtifact(p, q); outside.State != "invalid" || outside.Path != "" {
		t.Fatalf("outside workspace sandbox URI = %+v, want invalid", outside)
	}
}
