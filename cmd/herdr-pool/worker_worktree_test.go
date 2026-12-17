package main

import (
	"os"
	"path/filepath"
	"testing"
)

func workerWorktreeFixture(t *testing.T, branch, name string) (repo, tree string, ws WorkspaceResolution) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HERDR_APP_HOME", "")
	repo = filepath.Join(home, "project")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "--allow-empty", "-qm", "root")
	runGit(t, repo, "branch", branch)
	rootWS, err := resolveWorkspace(repo, repo)
	if err != nil {
		t.Fatal(err)
	}
	tree = filepath.Join(rootWS.WorktreesDir, name)
	if err := os.MkdirAll(filepath.Dir(tree), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "worktree", "add", tree, branch)
	ws, err = resolveWorkspace(tree, repo)
	if err != nil {
		t.Fatal(err)
	}
	return repo, tree, ws
}

func TestCaptureAndEnsureWorkerWorktreeUsesActualNestedBranch(t *testing.T) {
	repo, tree, ws := workerWorktreeFixture(t, "feature/nested", "human-readable-name")
	runGit(t, repo, "tag", "feature/nested") // A same-named tag makes --short ambiguous.
	gotRepo, gotBranch, gotIdentity := captureWorkerWorktree(ws)
	if gotRepo != repo || gotBranch != "feature/nested" || gotIdentity == "" {
		t.Fatalf("captured repo/branch/identity = %q/%q/%q", gotRepo, gotBranch, gotIdentity)
	}
	meta := SessionMeta{Cwd: tree, SpaceKey: repo, WorkerWorktreeRepo: gotRepo, WorkerWorktreeBranch: gotBranch, WorkerWorktreeIdentity: gotIdentity}
	runGit(t, repo, "worktree", "remove", tree)
	if status, branch := workerWorktreeStatus(meta); status != "restorable" || branch != "feature/nested" {
		t.Fatalf("status/branch = %q/%q", status, branch)
	}
	if _, err := os.Stat(tree); !os.IsNotExist(err) {
		t.Fatalf("status check mutated target: %v", err)
	}
	if err := ensureWorkerWorktree(meta); err != nil {
		t.Fatal(err)
	}
	if status, branch := workerWorktreeStatus(meta); status != "present" || branch != "feature/nested" {
		t.Fatalf("restored status/branch = %q/%q", status, branch)
	}
	if top, err := workerGit(tree, "rev-parse", "--show-toplevel"); err != nil || top != tree {
		t.Fatalf("restored top level = %q (%v)", top, err)
	}
	if branch, err := localBranchAtHead(tree); err != nil || branch != "feature/nested" {
		t.Fatalf("restored branch = %q (%v)", branch, err)
	}
}

func TestEnsureWorkerWorktreeSupportsDirectChildManagedPath(t *testing.T) {
	repo, tree, ws := workerWorktreeFixture(t, "single", "nested-placeholder")
	workRepo, branch, identity := captureWorkerWorktree(ws)
	runGit(t, repo, "worktree", "remove", tree)
	target := filepath.Join(ws.WorktreesDir, "single-component")
	meta := SessionMeta{Cwd: target, SpaceKey: repo, WorkerWorktreeRepo: workRepo,
		WorkerWorktreeBranch: branch, WorkerWorktreeIdentity: identity}
	if err := ensureWorkerWorktree(meta); err != nil {
		t.Fatal(err)
	}
	if st, got := workerWorktreeStatus(meta); st != "present" || got != "single" {
		t.Fatalf("direct child status/branch = %q/%q", st, got)
	}
}

func TestLoadWorkerForContinuationIsReadOnlyAndEnsureRestores(t *testing.T) {
	repo, tree, ws := workerWorktreeFixture(t, "continue/me", "named-worker")
	workRepo, branch, identity := captureWorkerWorktree(ws)
	p := Paths{SessionsDir: filepath.Join(t.TempDir(), "sessions"), LeasesDir: filepath.Join(t.TempDir(), "leases")}
	meta := SessionMeta{RunID: "run-previous", Harness: "codex", Cwd: tree, SpaceKey: repo,
		WorkerWorktreeRepo: workRepo, WorkerWorktreeBranch: branch, WorkerWorktreeIdentity: identity}
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "worktree", "remove", tree)
	loaded, err := loadWorkerForContinuation(p, meta.RunID, tree, repo)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := workerWorktreeStatus(loaded); status != "restorable" {
		t.Fatalf("loadWorkerForContinuation should not restore; status=%s", status)
	}
	if err := ensureWorkerWorktree(loaded); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyRestoreRequiresMatchingHindsightMarkerAndExactPathBranch(t *testing.T) {
	repo, tree, ws := workerWorktreeFixture(t, "legacy/nested", "legacy/nested")
	bank := "project-0123456789abcdef01234567"
	if err := os.WriteFile(filepath.Join(ws.gitCommonDir, "herdr-hindsight-bank"), []byte(bank+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	meta := SessionMeta{Cwd: tree, SpaceKey: repo, HindsightDir: repo, HindsightBank: bank}
	runGit(t, repo, "worktree", "remove", tree)
	if status, branch := workerWorktreeStatus(meta); status != "restorable" || branch != "legacy/nested" {
		t.Fatalf("legacy status/branch = %q/%q", status, branch)
	}
	if err := ensureWorkerWorktree(meta); err != nil {
		t.Fatal(err)
	}

	bad := meta
	bad.HindsightBank = "different-0123456789abcdef01234567"
	if status, _ := workerWorktreeStatus(bad); status != "missing" {
		t.Fatalf("wrong marker status = %q", status)
	}
}

func TestWorkerWorktreeRestoreRefusesReusedPathAndWrongRepoIdentity(t *testing.T) {
	repo, tree, ws := workerWorktreeFixture(t, "safe/branch", "named")
	workRepo, branch, identity := captureWorkerWorktree(ws)
	meta := SessionMeta{Cwd: tree, SpaceKey: repo, WorkerWorktreeRepo: workRepo, WorkerWorktreeBranch: branch, WorkerWorktreeIdentity: identity}
	runGit(t, repo, "worktree", "remove", tree)
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tree, "keep.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureWorkerWorktree(meta); err == nil {
		t.Fatal("existing unrelated path must be rejected")
	}
	if raw, err := os.ReadFile(marker); err != nil || string(raw) != "keep" {
		t.Fatalf("existing file changed: %q (%v)", raw, err)
	}
	if status, _ := workerWorktreeStatus(meta); status != "missing" {
		t.Fatalf("reused path status = %q", status)
	}
	if err := os.RemoveAll(tree); err != nil {
		t.Fatal(err)
	}
	wrong := meta
	wrong.WorkerWorktreeIdentity = "wrong"
	if status, _ := workerWorktreeStatus(wrong); status != "missing" {
		t.Fatalf("wrong repo identity status = %q", status)
	}
	if err := ensureWorkerWorktree(wrong); err == nil {
		t.Fatal("wrong repo identity was restored")
	}
}

func TestWorkerWorktreeRejectsWrongExistingCheckoutAndBranchInUse(t *testing.T) {
	repo, tree, ws := workerWorktreeFixture(t, "expected/branch", "named")
	workRepo, branch, identity := captureWorkerWorktree(ws)
	meta := SessionMeta{Cwd: tree, SpaceKey: repo, WorkerWorktreeRepo: workRepo,
		WorkerWorktreeBranch: branch, WorkerWorktreeIdentity: identity}
	runGit(t, repo, "branch", "other")
	runGit(t, tree, "switch", "other")
	if status, _ := workerWorktreeStatus(meta); status != "missing" {
		t.Fatalf("wrong existing checkout status = %q", status)
	}
	if err := ensureWorkerWorktree(meta); err == nil {
		t.Fatal("wrong existing checkout was accepted")
	}
	// Remove the bad checkout, then prove a different checkout holding the
	// saved branch prevents the missing target from being called restorable.
	runGit(t, repo, "worktree", "remove", tree)
	external := filepath.Join(t.TempDir(), "external")
	runGit(t, repo, "worktree", "add", external, branch)
	if status, _ := workerWorktreeStatus(meta); status != "missing" {
		t.Fatalf("branch-in-use status = %q", status)
	}
}

func TestWorkerWorktreeRejectsReplacementRepoSharingProjectBank(t *testing.T) {
	repo, tree, ws := workerWorktreeFixture(t, "feature/work", "worker")
	const bank = "project-0123456789abcdef01234567"
	marker := filepath.Join(ws.gitCommonDir, "herdr-hindsight-bank")
	if err := os.WriteFile(marker, []byte(bank), 0600); err != nil {
		t.Fatal(err)
	}
	meta := SessionMeta{Cwd: tree, SpaceKey: repo, HindsightDir: repo, HindsightBank: bank}
	meta.WorkerWorktreeRepo, meta.WorkerWorktreeBranch, meta.WorkerWorktreeIdentity = captureWorkerWorktree(ws)
	runGit(t, repo, "worktree", "remove", tree)
	if status, _ := workerWorktreeStatus(meta); status != "restorable" {
		t.Fatalf("original repository status = %q", status)
	}
	if err := os.Rename(repo, repo+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(repo, 0755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "--allow-empty", "-qm", "replacement")
	runGit(t, repo, "branch", "feature/work")
	if err := os.WriteFile(marker, []byte(bank), 0600); err != nil {
		t.Fatal(err)
	}
	if status, _ := workerWorktreeStatus(meta); status != "missing" {
		t.Fatalf("second checkout sharing project bank status = %q", status)
	}
	if err := ensureWorkerWorktree(meta); err == nil {
		t.Fatal("restored a worktree from another checkout sharing a project bank")
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Fatalf("unexpected worktree left behind: %v", err)
	}
}

func TestWorkerGitIgnoresAmbientGitRepositoryVariables(t *testing.T) {
	repo, _, ws := workerWorktreeFixture(t, "feature", "worker")
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "wrong-git-dir"))
	if gotRepo, gotBranch, _ := captureWorkerWorktree(ws); gotRepo != repo || gotBranch != "feature" {
		t.Fatalf("ambient Git variables changed capture: %q %q", gotRepo, gotBranch)
	}
	t.Setenv("GIT_DIR", "")
}

func TestPlainExistingWorkerPathValidation(t *testing.T) {
	root := t.TempDir()
	validDir := filepath.Join(root, "valid directory")
	if err := os.Mkdir(validDir, 0o755); err != nil {
		t.Fatal(err)
	}
	plainFile := filepath.Join(root, "ordinary-file")
	if err := os.WriteFile(plainFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	directLink := filepath.Join(root, "direct-link")
	if err := os.Symlink(validDir, directLink); err != nil {
		t.Fatal(err)
	}
	linkParent := filepath.Join(root, "linked-parent")
	if err := os.Symlink(root, linkParent); err != nil {
		t.Fatal(err)
	}
	throughAncestor := filepath.Join(linkParent, "valid directory")

	cases := []struct {
		name string
		path string
		want string
	}{
		{"file", plainFile, "missing"},
		{"direct symlink", directLink, "missing"},
		{"symlink ancestor", throughAncestor, "missing"},
		{"plain directory", validDir, "present"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := SessionMeta{Cwd: tc.path}
			status, branch := workerWorktreeStatus(meta)
			if status != tc.want || branch != "" {
				t.Fatalf("status/branch = %q/%q; want %q/empty", status, branch, tc.want)
			}
			err := ensureWorkerWorktree(meta)
			if tc.want == "present" && err != nil {
				t.Fatalf("valid plain directory rejected: %v", err)
			}
			if tc.want == "missing" && err == nil {
				t.Fatal("invalid plain path accepted")
			}
		})
	}
}

func TestWorkerBranchInUseSupportsSpacesAndUnicodePaths(t *testing.T) {
	repo, tree, _ := workerWorktreeFixture(t, "feature/雪", "worker")
	runGit(t, repo, "worktree", "remove", tree)
	external := filepath.Join(t.TempDir(), "checkout with spaces – 雪")
	runGit(t, repo, "worktree", "add", external, "feature/雪")
	if !workerBranchInUse(repo, "feature/雪", filepath.Join(t.TempDir(), "target"), false) {
		t.Fatal("branch checked out at a spaced Unicode path was reported available")
	}
}

func TestResolveWorkspaceIgnoresAmbientGitDirAndWorkTree(t *testing.T) {
	repo, tree, _ := workerWorktreeFixture(t, "feature", "worker")
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "wrong-git-dir"))
	t.Setenv("GIT_WORK_TREE", filepath.Join(t.TempDir(), "wrong-work-tree"))
	t.Setenv("GIT_COMMON_DIR", filepath.Join(t.TempDir(), "wrong-common-dir"))
	ws, err := resolveWorkspace(tree, repo)
	if err != nil || !ws.IsWorktree || ws.Cwd != tree || ws.MainRepo != repo {
		t.Fatalf("ambient Git variables changed workspace resolution: %+v (%v)", ws, err)
	}
}

func TestWorkerWorktreeDoesNotCaptureExternalOrOrdinaryPaths(t *testing.T) {
	repo, _, ws := workerWorktreeFixture(t, "feature", "worker")
	ws.Cwd = filepath.Join(t.TempDir(), "external")
	if err := os.Mkdir(ws.Cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	if r, b, id := captureWorkerWorktree(ws); r != "" || b != "" || id != "" {
		t.Fatalf("captured external path: %q %q %q", r, b, id)
	}
	meta := SessionMeta{Cwd: ws.Cwd, SpaceKey: repo}
	if status, branch := workerWorktreeStatus(meta); status != "present" || branch != "" {
		t.Fatalf("ordinary path status/branch = %q/%q", status, branch)
	}
}
