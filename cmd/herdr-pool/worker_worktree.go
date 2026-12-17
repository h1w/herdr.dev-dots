package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// captureWorkerWorktree records enough information to recreate only linked
// worktrees deliberately placed below Herdr's configured worktrees directory.
func captureWorkerWorktree(ws WorkspaceResolution) (repo, branch, identity string) {
	if !ws.IsGit || !ws.IsWorktree || ws.MainRepo == "" || ws.WorktreesDir == "" {
		return "", "", ""
	}
	if _, ok := managedWorktreeRelative(ws.WorktreesDir, ws.Cwd); !ok || hasSymlinkComponent(ws.Cwd) {
		return "", "", ""
	}
	top, topErr := workerGit(ws.Cwd, "rev-parse", "--show-toplevel")
	branch, branchErr := localBranchAtHead(ws.Cwd)
	common, commonErr := workerGit(ws.Cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	identity, identityErr := gitDirectoryIdentity(ws.gitCommonDir)
	if topErr != nil || branchErr != nil || commonErr != nil || identityErr != nil || canonicalPath(top) != canonicalPath(ws.Cwd) || canonicalPath(common) != canonicalPath(ws.gitCommonDir) || !validLocalBranch(ws.MainRepo, branch) {
		return "", "", ""
	}
	return canonicalPath(ws.MainRepo), strings.TrimSpace(branch), identity
}

func localBranchAtHead(repo string) (string, error) {
	ref, err := workerGit(repo, "symbolic-ref", "HEAD")
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(ref, "refs/heads/") {
		return "", fmt.Errorf("HEAD is not attached to a local branch")
	}
	return strings.TrimPrefix(ref, "refs/heads/"), nil
}

func gitDirectoryIdentity(common string) (string, error) {
	fi, err := os.Stat(common)
	if err != nil {
		return "", err
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("filesystem does not expose a stable Git directory identity")
	}
	return fmt.Sprintf("%s:%d:%d", common, stat.Dev, stat.Ino), nil
}

func workerGit(repo string, args ...string) (string, error) {
	argv := append([]string{"-C", repo}, args...)
	cmd := exec.Command("git", argv...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(key, "GIT_")
	})
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func validLocalBranch(repo, branch string) bool {
	if branch == "" || strings.HasPrefix(branch, "-") {
		return false
	}
	if _, err := workerGit(repo, "check-ref-format", "refs/heads/"+branch); err != nil {
		return false
	}
	_, err := workerGit(repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func managedWorktreeRelative(root, path string) (string, bool) {
	root, path = filepath.Clean(root), filepath.Clean(path)
	if !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return "", false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

// Reject symlinks in existing components before considering missing paths.
func hasSymlinkComponent(path string) bool {
	cur := string(filepath.Separator)
	for _, part := range strings.Split(strings.TrimPrefix(filepath.Clean(path), cur), string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return true
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

type workerWorktreeRestore struct {
	repo    string
	branch  string
	path    string
	root    string
	present bool
}

// Use the same read-only checks when listing a page and immediately before
// launch. A plain directory is eligible only while it still exists.
func workerWorktreeRestorePlan(meta SessionMeta) (workerWorktreeRestore, bool) {
	path := meta.Cwd
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || hasSymlinkComponent(path) {
		return workerWorktreeRestore{}, false
	}
	fi, statErr := os.Lstat(path)
	exists := statErr == nil
	if exists && !fi.IsDir() || statErr != nil && !os.IsNotExist(statErr) {
		return workerWorktreeRestore{}, false
	}
	repo, branch := meta.WorkerWorktreeRepo, meta.WorkerWorktreeBranch
	if (repo == "") != (branch == "") {
		return workerWorktreeRestore{}, false
	}
	legacy := repo == ""
	if legacy {
		if exists && !legacyManagedPath(meta) {
			return workerWorktreeRestore{path: path, present: true}, true
		}
		// Old runs only recorded the project marker and main checkout.
		if meta.HindsightBank == "" {
			return workerWorktreeRestore{}, false
		}
		repo = meta.HindsightDir
	}
	if !filepath.IsAbs(repo) || canonicalPath(repo) != repo {
		return workerWorktreeRestore{}, false
	}
	ws, err := resolveWorkspace(repo, meta.SpaceKey)
	if err != nil || !ws.IsGit || ws.IsWorktree || ws.MainRepo != repo {
		return workerWorktreeRestore{}, false
	}
	rel, managed := managedWorktreeRelative(ws.WorktreesDir, path)
	if !managed {
		return workerWorktreeRestore{}, false
	}
	if meta.HindsightBank != "" {
		marker, err := ws.readHindsightBank()
		if err != nil || marker != meta.HindsightBank || !projectBankIDPattern.MatchString(marker) {
			return workerWorktreeRestore{}, false
		}
	}
	if legacy {
		branch = filepath.ToSlash(rel)
	} else {
		// Two checkouts can deliberately share a Hindsight bank. Also
		// verify the original Git directory whenever we recorded it.
		identity, err := gitDirectoryIdentity(ws.gitCommonDir)
		if err != nil || identity != meta.WorkerWorktreeIdentity {
			return workerWorktreeRestore{}, false
		}
	}
	if !validLocalBranch(repo, branch) || workerBranchInUse(repo, branch, path, exists) {
		return workerWorktreeRestore{}, false
	}
	if exists && !workerCheckoutMatches(path, ws.gitCommonDir, branch) {
		return workerWorktreeRestore{}, false
	}
	return workerWorktreeRestore{repo: repo, branch: branch, path: path, root: ws.WorktreesDir, present: exists}, true
}

func workerCheckoutMatches(path, common, branch string) bool {
	actual, err := localBranchAtHead(path)
	return err == nil && actual == branch &&
		workspaceGitPath(path, "--show-toplevel") == path &&
		workspaceGitPath(path, "--git-common-dir") == common
}

func workerBranchInUse(repo, branch, target string, targetExists bool) bool {
	list, err := workerGit(repo, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return true
	}
	var path string
	for _, field := range strings.Split(list, "\x00") {
		if strings.HasPrefix(field, "worktree ") {
			path = strings.TrimPrefix(field, "worktree ")
			continue
		}
		if field == "branch refs/heads/"+branch {
			if filepath.Clean(path) != filepath.Clean(target) || !targetExists {
				return true
			}
		}
	}
	return false
}

func ensureWorkerWorktree(meta SessionMeta) error {
	plan, ok := workerWorktreeRestorePlan(meta)
	if !ok {
		return fmt.Errorf("cannot verify or safely restore the original worker directory %s", meta.Cwd)
	}
	if plan.present {
		return nil
	}
	return applyWorkerWorktreeRestore(plan)
}

func applyWorkerWorktreeRestore(plan workerWorktreeRestore) error {
	// Recheck immediately before the Git operation. Git itself also refuses an
	// occupied target path and serializes checkout of the same branch.
	if _, err := os.Lstat(plan.path); err == nil {
		return fmt.Errorf("worker worktree path already exists: %s", plan.path)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := mkdirParentsNoSymlinks(plan.root, filepath.Dir(plan.path)); err != nil {
		return err
	}
	if _, err := workerGit(plan.repo, "-c", "core.hooksPath=/dev/null", "worktree", "add", "--no-guess-remote", plan.path, plan.branch); err != nil {
		return fmt.Errorf("restore worker worktree: %w", err)
	}
	if !workerCheckoutMatches(plan.path, workspaceGitPath(plan.repo, "--git-common-dir"), plan.branch) {
		return fmt.Errorf("restored worktree failed identity verification at %s", plan.path)
	}
	return nil
}

func mkdirParentsNoSymlinks(root, parent string) error {
	root = filepath.Clean(root)
	parent = filepath.Clean(parent)
	if parent != root {
		if _, ok := managedWorktreeRelative(root, parent); !ok {
			return fmt.Errorf("worktree parent escapes managed root")
		}
	}
	if hasSymlinkComponent(root) {
		return fmt.Errorf("worktree root contains a symlink")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	if hasSymlinkComponent(parent) {
		return fmt.Errorf("worktree path contains a symlink")
	}
	rel, _ := filepath.Rel(root, parent)
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		if err := os.Mkdir(cur, 0o755); err != nil && !os.IsExist(err) {
			return err
		}
		fi, err := os.Lstat(cur)
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("unsafe worktree parent %s", cur)
		}
	}
	return nil
}

// workerWorktreeStatus is intentionally read-only for history/catalog callers.
func workerWorktreeStatus(meta SessionMeta) (status, branch string) {
	plan, ok := workerWorktreeRestorePlan(meta)
	if !ok {
		return "missing", ""
	}
	if plan.present {
		return "present", plan.branch
	}
	return "restorable", plan.branch
}

func legacyManagedPath(meta SessionMeta) bool {
	if meta.HindsightDir == "" {
		return false
	}
	ws, err := resolveWorkspace(meta.HindsightDir, meta.SpaceKey)
	if err != nil || !ws.IsGit || ws.IsWorktree || canonicalPath(meta.HindsightDir) != canonicalPath(ws.MainRepo) {
		return false
	}
	_, ok := managedWorktreeRelative(ws.WorktreesDir, meta.Cwd)
	return ok
}
