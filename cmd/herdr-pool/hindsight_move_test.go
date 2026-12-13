package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestHindsightBankHelper runs the public command in an isolated process so
// fatal() behaves exactly as it does for herdr-pool.
func TestHindsightBankHelper(t *testing.T) {
	if os.Getenv("HERDR_HINDSIGHT_BANK_HELPER") != "1" {
		return
	}
	cmdHindsight(Paths{}, os.Args[3:])
	os.Exit(0)
}

func runHindsightCLI(args ...string) ([]byte, error) {
	cmdArgs := append([]string{"-test.run=^TestHindsightBankHelper$", "--"}, args...)
	cmd := exec.Command(os.Args[0], cmdArgs...)
	cmd.Env = append(os.Environ(), "HERDR_HINDSIGHT_BANK_HELPER=1")
	return cmd.CombinedOutput()
}

func hindsightBank(t *testing.T, cwd string, extra ...string) string {
	t.Helper()
	args := append([]string{"bank", "--cwd", cwd}, extra...)
	out, err := runHindsightCLI(args...)
	if err != nil {
		t.Fatalf("hindsight bank --cwd %q: %v: %s", cwd, err, out)
	}
	var result struct {
		BankID string `json:"bank_id"`
	}
	if err := json.Unmarshal(out, &result); err != nil || result.BankID == "" {
		t.Fatalf("decode bank output %q: %v", out, err)
	}
	return result.BankID
}

func TestHindsightBankGitIdentity(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "project")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "--allow-empty", "-qm", "fixture")
	base := hindsightBank(t, repo)
	if id, err := readHindsightBankFile(filepath.Join(repo, ".git", "herdr-hindsight-bank")); err != nil || id != base {
		t.Fatalf("expected a Git-local identity: %q, %v", id, err)
	}
	if err := os.Mkdir(filepath.Join(repo, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := hindsightBank(t, filepath.Join(repo, "subdir")); got != base {
		t.Errorf("subdirectory bank %q != repo bank %q", got, base)
	}
	if got := hindsightBank(t, repo, "--space", filepath.Join(root, "other-space")); got != base {
		t.Errorf("--space changed bank: %q != %q", got, base)
	}
	clone := filepath.Join(root, "clone")
	runGit(t, root, "clone", "-q", repo, clone)
	if got := hindsightBank(t, clone); got == base {
		t.Errorf("fresh clone reused bank %q", base)
	}
	worktree := filepath.Join(root, "linked-worktree")
	runGit(t, repo, "worktree", "add", "--detach", worktree)
	if got := hindsightBank(t, worktree); got != base {
		t.Errorf("linked worktree bank %q != main repo bank %q", got, base)
	}

	moved := filepath.Join(root, "renamed-project")
	if err := os.Rename(repo, moved); err != nil {
		t.Fatal(err)
	}
	if got := hindsightBank(t, moved); got != base {
		t.Errorf("moved repo bank %q != original %q", got, base)
	}
	runGit(t, moved, "worktree", "repair")
	if got := hindsightBank(t, worktree); got != base {
		t.Errorf("repaired worktree bank %q != original %q", got, base)
	}
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "-q")
	t.Setenv("GIT_DIR", filepath.Join(moved, ".git"))
	t.Setenv("GIT_COMMON_DIR", filepath.Join(moved, ".git"))
	t.Setenv("GIT_WORK_TREE", moved)
	if got := hindsightBank(t, repo); got == base {
		t.Errorf("new repo at old path reused original bank %q", base)
	}
}

func TestHindsightSimultaneousFirstLaunch(t *testing.T) {
	ws := WorkspaceResolution{Cwd: t.TempDir()}
	start := make(chan struct{})
	var wg sync.WaitGroup
	ids := make([]string, 32)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			id, err := ws.resolveHindsightBank("")
			if err != nil {
				t.Error(err)
			}
			ids[i] = id
		}()
	}
	close(start)
	wg.Wait()
	stored, err := readHindsightBankFile(ws.hindsightBankFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id != stored {
			t.Errorf("concurrent launch selected %q, stored %q", id, stored)
		}
	}
	if files, err := os.ReadDir(ws.Cwd); err != nil || len(files) != 1 {
		t.Errorf("expected only the bank file: %v, %v", files, err)
	}
}

func TestHindsightExplicitBinding(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "-q")
	const bank = "old-name-0123456789abcdef01234567"
	bind := func(id string) error {
		_, err := runHindsightCLI("bind", "--cwd", repo, "--bank-id", id)
		return err
	}
	for _, invalid := range []string{"", "old-space-01234567", "../" + bank} {
		if err := bind(invalid); err == nil {
			t.Errorf("accepted invalid ID %q", invalid)
		}
	}
	for range 2 {
		if err := bind(bank); err != nil {
			t.Fatal(err)
		}
	}
	if err := bind("other-0123456789abcdef01234567"); err == nil {
		t.Error("overwrote a different project ID")
	}
	if got := hindsightBank(t, repo); got != bank {
		t.Fatalf("bound ID = %q, want %q", got, bank)
	}
}

func TestHindsightInvalidIdentityNeverFallsBack(t *testing.T) {
	dir := t.TempDir()
	ws := WorkspaceResolution{Cwd: dir}
	path := ws.hindsightBankFile()
	for _, contents := range []string{"", "mixed-12345678", "broken\nid", strings.Repeat("x", 256)} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ws.resolveHindsightBank(""); err == nil {
			t.Errorf("accepted invalid bank file %q", contents)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != contents {
			t.Fatalf("overwrote invalid bank file: %q, %v", raw, err)
		}
	}
	other := WorkspaceResolution{Cwd: t.TempDir()}
	if _, err := other.resolveHindsightBank(""); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other.hindsightBankFile(), path); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.resolveHindsightBank(""); err == nil {
		t.Fatal("followed another project's symlink")
	}
}

func TestHindsightBrokenGitLink(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: ../missing/worktrees/broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runHindsightCLI("bank", "--cwd", sub); err == nil {
		t.Fatal("a broken worktree was treated as a new project")
	}
	if _, err := os.Stat(filepath.Join(sub, ".herdr-hindsight-bank")); !os.IsNotExist(err) {
		t.Fatalf("created an unrelated identity: %v", err)
	}
}

func TestHindsightContinuationRejectsReusedPath(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	root := t.TempDir()
	cwd := filepath.Join(root, "original")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit(t, cwd, "init", "-q")
	meta := SessionMeta{RunID: "previous", Cwd: cwd, SpaceKey: root, HindsightBank: hindsightBank(t, cwd)}
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	if _, err := loadWorkerForContinuation(p, meta.RunID, cwd, root); err != nil {
		t.Fatalf("same checkout should resume: %v", err)
	}
	if err := os.Rename(cwd, filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "init", "-q", cwd)
	if _, err := loadWorkerForContinuation(p, meta.RunID, cwd, root); err == nil {
		t.Error("accepted a replacement checkout without a bank")
	}
	if _, err := os.Stat(filepath.Join(cwd, ".git", "herdr-hindsight-bank")); !os.IsNotExist(err) {
		t.Fatalf("checking a continuation must not initialize a new bank: %v", err)
	}
	if other := hindsightBank(t, cwd); other == meta.HindsightBank {
		t.Fatal("replacement repository inherited the previous ID")
	}
	if _, err := loadWorkerForContinuation(p, meta.RunID, cwd, root); err == nil {
		t.Error("accepted another project's bank for a previous worker")
	}
}

func TestHindsightBankNonGitMove(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "notes")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	first := hindsightBank(t, dir)
	moved := filepath.Join(root, "moved-notes")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if got := hindsightBank(t, moved); got != first {
		t.Errorf("moved non-Git bank %q != original %q", got, first)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := hindsightBank(t, dir); got == first {
		t.Errorf("new non-Git directory at old path reused original bank %q", first)
	}
}
