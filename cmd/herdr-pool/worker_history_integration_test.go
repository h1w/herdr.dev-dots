package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual CLI and Git across processes. Only bwrap and the
// account catalog are fixtures, so this test never contacts a model.
func TestWorkerHistoryRoundTrip(t *testing.T) {
	if os.Getenv("HERDR_TEST_WORKER_ROUNDTRIP") == "1" {
		os.Args = append([]string{"herdr-pool"}, os.Args[3:]...)
		main()
		os.Exit(0)
	}
	p, _ := testOrchestratorPaths(t)
	home, space, repo := t.TempDir(), t.TempDir(), t.TempDir()
	const runID = "round-trip"
	const branch = "dev/saved-worker"
	const task = "Check the CLI"
	tree := filepath.Join(home, ".herdr", "worktrees", filepath.Base(repo), "saved-worker")
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "root", "--allow-empty")
	runGit(t, repo, "worktree", "add", "-b", branch, tree)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(git, filepath.Join(home, "git")); err != nil {
		t.Fatal(err)
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, "bwrap"), "#!/bin/sh\nprintf '%s\\0' \"$@\"\n")
	if err := initCodexProfileDir(p.ProfileDir("codex", "developer")); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/usage" {
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		const snap = `{"status":"ok","harness":"codex","models":[{"id":"fixture","is_free":true}]}`
		_, _ = w.Write([]byte(`{"accounts":{"codex-1":` + snap + `,"codex-2":` + snap + `}}`))
	}))
	defer server.Close()
	port := strings.TrimPrefix(server.URL, "http://127.0.0.1:")
	const account = `{"id":"codex-1","harness":"codex","number":1,"allow_herdr":true,"enabled_models":["fixture"]}`
	config := `{"version":2,"base_port":` + port + `,"codex_bin":"/bin/true",
 "defaults":{"jev_auto_select":false,"keep_free_model_accounts":true},
 "accounts":[` + account + `]}`
	write(p.RegistryFile, config)
	cli := func(wantErr bool, args ...string) string {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestWorkerHistoryRoundTrip$", "--"}, args...)...)
		cmd.Env = []string{"HERDR_TEST_WORKER_ROUNDTRIP=1", "HOME=" + home, "PATH=" + home,
			"HERDR_POOL_CONFIG_DIR=" + p.ConfigDir, "HERDR_POOL_DATA_DIR=" + p.DataDir,
			disableHindsightEnv + "=1"}
		out, err := cmd.CombinedOutput()
		if (err != nil) != wantErr {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		return string(out)
	}
	cli(false, "run", "--profile", "codex/developer", "--session-id", runID, "--account", "codex-1", "--model", "fixture",
		"--space", space, "--space-id", "alpha", "--cwd", tree, "--task", task)
	saved, err := loadSessionMeta(p.SessionDir(runID))
	if err != nil || saved.WorkerWorktreeBranch != branch || saved.WorkerWorktreeRepo != repo {
		t.Fatalf("initial worktree metadata: %+v (%v)", saved, err)
	}
	state := filepath.Join(p.SessionDir(runID), "state", "codex")
	logDir := filepath.Join(state, "sessions", "2026")
	if err := os.MkdirAll(logDir, 0700); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(logDir, "rollout.jsonl")
	write(logFile, `{"type":"response_item","payload":{"role":"assistant","type":"message","content":[{"text":"Saved result"}]}}`)
	// Model an installed plugin in the worker's private CODEX_HOME. A real
	// run/resume should index the asset only after the child has exited.
	asset := filepath.Join(p.SessionDir(runID), "state", sampleCodexAsset)
	if err := os.MkdirAll(filepath.Dir(asset), 0700); err != nil {
		t.Fatal(err)
	}
	write(asset, strings.Repeat("X", 8192))
	runGit(t, repo, "worktree", "remove", tree)
	write(p.RegistryFile, strings.Replace(config, `"jev_auto_select":false`, `"jev_auto_select":true`, 1))
	history := cli(false, "history", "--space", space, "--space-id", "alpha", "--profile", "codex/developer")
	var view workerHistoryCatalog
	if err := json.Unmarshal([]byte(history), &view); err != nil || len(view.Sessions) != 1 || view.Sessions[0].RunID != runID ||
		view.Sessions[0].Worktree != "restorable" || view.Sessions[0].Branch != branch || !view.Sessions[0].CanResume {
		t.Fatalf("history after cleanup: %s (%v)", history, err)
	}
	if s := cli(false, "history", "--space", space, "--space-id", "alpha", "--session-id", runID); !strings.Contains(s, "Saved result") {
		t.Fatalf("details: %s", s)
	}
	cli(true, "history", "--space", space, "--space-id", "alpha", "--unassigned", "--session-id", runID)
	cli(true, "history", "--space", space, "--space-id", "beta", "--session-id", runID)
	cli(true, "run", "--session-id", runID, "--no-prompt")
	cli(true, "run", "--resume", "--no-prompt")
	cli(true, "run", "--resume", "--session-id", runID, "--no-prompt", "--", "--other")
	cli(true, "run", "--resume", "--session-id", runID, "--space", space, "--space-id", "beta")
	cli(true, "run", "--resume", "--session-id", runID, "--no-prompt", "--task", "conflict")
	cli(true, "run", "--resume", "--session-id", runID, "--model", "fixture")
	cli(true, "run", "--resume", "--session-id", runID, "--exclude-account", "codex-1")
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Fatalf("reading history or a refused launch recreated the worktree: %v", err)
	}
	out := cli(false, "run", "--resume", "--session-id", runID, "--space", space, "--space-id", "alpha", "--account", "auto", "--autonomous", "--no-prompt")
	if !strings.Contains(out, "\x00--chdir\x00"+tree+"\x00") || !strings.Contains(out, "\x00--bind\x00"+state+"\x00"+filepath.Join(home, ".codex")+"\x00") ||
		!strings.HasSuffix(out, "\x00resume\x00--last\x00") {
		t.Fatalf("expected original checkout and state, without sending a prompt: %q", out)
	}
	if _, err := os.Stat(logFile); err != nil {
		t.Fatal(err)
	}
	pass := newCachePass(p, false)
	pass.loadIndex()
	if len(pass.refs) != 1 {
		t.Fatalf("exit did not index the plugin: %v", pass.refs)
	}
	for _, owner := range pass.refs {
		if owner != runID {
			t.Fatalf("unexpected plugin owner %q", owner)
		}
	}
	var preview struct {
		Applied   bool                   `json:"applied"`
		Harnesses map[string]cacheReport `json:"harnesses"`
	}
	if err := json.Unmarshal([]byte(cli(false, "dedupe-cache")), &preview); err != nil || preview.Applied || preview.Harnesses["codex"].Files != 1 {
		t.Fatalf("cache preview: %+v (%v)", preview, err)
	}
	if err := json.Unmarshal([]byte(cli(false, "dedupe-cache", "--apply")), &preview); err != nil || !preview.Applied || preview.Harnesses["codex"].Matches != 0 {
		t.Fatalf("cache apply: %+v (%v)", preview, err)
	}
	meta, err := loadSessionMeta(p.SessionDir(runID))
	if err != nil || meta.Task != task || meta.Cwd != tree || meta.SpaceID != "alpha" || meta.AccountID != "codex-1" {
		t.Fatalf("reopened metadata: %+v (%v)", meta, err)
	}
	if s := cli(false, "run", "--resume", "--session-id", runID, "--task", "Check again"); !strings.HasSuffix(s, "\x00resume\x00--last\x00Check again\x00") {
		t.Fatalf("explicit continuation lost its prompt: %q", s)
	}

	// A second account can take over a quota handoff but must never receive
	// the original chat just because the user clicked Resume.
	runGit(t, repo, "worktree", "remove", tree)
	const other = `{"id":"codex-2","harness":"codex","number":2,"allow_herdr":true,"enabled_models":["fixture"]}`
	write(p.RegistryFile, strings.Replace(config, account, other+","+account, 1))
	if s := cli(true, "run", "--resume", "--session-id", runID, "--no-prompt", "--exclude-account", "codex-1"); !strings.Contains(s, "another account") {
		t.Fatalf("missing original account was not rejected: %s", s)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Fatalf("account mismatch recreated the checkout: %v", err)
	}
	const nextID = "handoff"
	out = cli(false, "run", "--handoff-from", runID, "--session-id", nextID, "--profile", "codex/developer", "--model", "fixture", "--task", "Inspect earlier work")
	if !strings.Contains(out, "\x00--chdir\x00"+tree+"\x00") || !strings.Contains(out, "Saved result") || !strings.Contains(out, "Inspect earlier work") {
		t.Fatalf("handoff lost history, instructions or checkout: %q", out)
	}
	next, err := loadSessionMeta(p.SessionDir(nextID))
	if err != nil || next.ParentRunID != runID || next.Task != task || next.SpaceID != "alpha" || next.AccountID != "codex-2" || next.WorkerWorktreeBranch != branch {
		t.Fatalf("handoff metadata: %+v (%v)", next, err)
	}
	if _, err := os.Stat(logFile); err != nil {
		t.Fatal(err)
	}

	// Older runs have no Space ID. Neither of the Spaces sharing the
	// folder should list their titles or transcripts without opting in.
	next.SpaceID = ""
	if err := saveSessionMeta(p.SessionDir(nextID), next); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"alpha", "beta"} {
		history = cli(false, "history", "--space", space, "--space-id", id)
		if err := json.Unmarshal([]byte(history), &view); err != nil || view.UnassignedTotal != 1 || strings.Contains(history, nextID) {
			t.Fatalf("unassigned history in %s: %s (%v)", id, history, err)
		}
		cli(true, "history", "--space", space, "--space-id", id, "--session-id", nextID)
	}
	history = cli(false, "history", "--space", space, "--space-id", "alpha", "--unassigned")
	if err := json.Unmarshal([]byte(history), &view); err != nil || view.Total != 1 || len(view.Sessions) != 1 || view.Sessions[0].RunID != nextID {
		t.Fatalf("unassigned view: %s (%v)", history, err)
	}
	cli(false, "history", "--space", space, "--space-id", "alpha", "--unassigned", "--session-id", nextID)
	cli(false, "run", "--resume", "--session-id", nextID, "--space", space, "--space-id", "alpha", "--no-prompt")
	cli(true, "history", "--space", space, "--space-id", "alpha", "--unassigned", "--session-id", nextID)
	cli(false, "history", "--space", space, "--space-id", "alpha", "--session-id", nextID)
	cli(true, "history", "--space", space, "--space-id", "beta", "--session-id", nextID)
}
