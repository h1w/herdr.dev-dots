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
	if _, ok := managedWorktreeRelative(ws.WorktreesDir, ws.Cwd); !ok || pathHasSymlink(ws.WorktreesDir, ws.Cwd) {
		return "", "", ""
	}
	top, topErr := workerGit(ws.Cwd, "rev-parse", "--show-toplevel")
	branch, branchErr := localBranchAtHead(ws.Cwd)
	common, commonErr := workerGit(ws.Cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	identity, identityErr := gitRepositoryIdentity(ws.MainRepo)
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

func gitRepositoryIdentity(repo string) (string, error) {
	common, err := workerGit(repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	common = canonicalPath(common)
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

// pathHasSymlink checks existing components and never resolves through a
// symlink. Missing components are safe to create later, after validation.
func pathHasSymlink(root, path string) bool {
	root, path = filepath.Clean(root), filepath.Clean(path)
	if root != path {
		if _, ok := managedWorktreeRelative(root, path); !ok {
			return true
		}
	}
	if hasSymlinkComponent(root) || hasSymlinkComponent(path) {
		return true
	}
	return false
}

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
	repo   string
	branch string
	path   string
	root   string
}

func workerWorktreeRestorePlan(meta SessionMeta) (workerWorktreeRestore, bool) {
	if meta.Cwd == "" || !filepath.IsAbs(meta.Cwd) {
		return workerWorktreeRestore{}, false
	}
	fi, statErr := os.Lstat(meta.Cwd)
	exists := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		return workerWorktreeRestore{}, false
	}
	repo, branch := strings.TrimSpace(meta.WorkerWorktreeRepo), strings.TrimSpace(meta.WorkerWorktreeBranch)
	if (repo == "") != (branch == "") {
		return workerWorktreeRestore{}, false
	}
	var ws WorkspaceResolution
	if repo == "" {
		// Legacy sessions are eligible only when their original Hindsight
		// directory is the main checkout and its marker still matches.
		if !projectBankIDPattern.MatchString(meta.HindsightBank) || canonicalPath(meta.HindsightDir) == "" {
			return workerWorktreeRestore{}, false
		}
		var err error
		ws, err = resolveWorkspace(meta.HindsightDir, meta.SpaceKey)
		if err != nil || !ws.IsGit || ws.IsWorktree || canonicalPath(meta.HindsightDir) != canonicalPath(ws.MainRepo) {
			return workerWorktreeRestore{}, false
		}
		repo = ws.MainRepo
		branch = ""
	} else {
		if !filepath.IsAbs(repo) || filepath.Clean(repo) != repo || canonicalPath(repo) != repo {
			return workerWorktreeRestore{}, false
		}
		var err error
		ws, err = resolveWorkspace(repo, meta.SpaceKey)
		if err != nil || !ws.IsGit || ws.IsWorktree || canonicalPath(ws.MainRepo) != repo {
			return workerWorktreeRestore{}, false
		}
	}
	root := filepath.Clean(ws.WorktreesDir)
	rel, managed := managedWorktreeRelative(root, meta.Cwd)
	if !managed || pathHasSymlink(root, meta.Cwd) {
		return workerWorktreeRestore{}, false
	}
	if branch == "" {
		branch = filepath.ToSlash(rel)
	}
	if meta.HindsightBank != "" {
		if !projectBankIDPattern.MatchString(meta.HindsightBank) {
			return workerWorktreeRestore{}, false
		}
		marker, err := ws.readHindsightBank()
		if err != nil || marker != meta.HindsightBank {
			return workerWorktreeRestore{}, false
		}
	} else {
		identity, err := gitRepositoryIdentity(repo)
		if err != nil || identity != meta.WorkerWorktreeIdentity {
			return workerWorktreeRestore{}, false
		}
	}
	if !validLocalBranch(repo, branch) || workerBranchInUse(repo, branch, meta.Cwd, exists) {
		return workerWorktreeRestore{}, false
	}
	if exists {
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 || pathHasSymlink(root, meta.Cwd) {
			return workerWorktreeRestore{}, false
		}
		actualWS, err := resolveWorkspace(meta.Cwd, "")
		actualBranch, branchErr := localBranchAtHead(meta.Cwd)
		if err != nil || !actualWS.IsWorktree || canonicalPath(actualWS.MainRepo) != repo || filepath.Clean(actualWS.Cwd) != filepath.Clean(meta.Cwd) || branchErr != nil || actualBranch != branch {
			return workerWorktreeRestore{}, false
		}
	}
	return workerWorktreeRestore{repo: repo, branch: branch, path: meta.Cwd, root: root}, true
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
	_, statErr := os.Lstat(meta.Cwd)
	exists := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		return statErr
	}
	plan, ok := workerWorktreeRestorePlan(meta)
	if exists && ok {
		return nil
	}
	if exists {
		if strings.TrimSpace(meta.WorkerWorktreeRepo) == "" && strings.TrimSpace(meta.WorkerWorktreeBranch) == "" && !legacyManagedPath(meta) {
			if plainExistingWorkerPathValid(meta.Cwd) {
				return nil
			}
		}
		return fmt.Errorf("worker worktree path exists but does not match its saved repository and branch: %s", meta.Cwd)
	}
	if !ok {
		return fmt.Errorf("worker worktree %s is missing and cannot be safely restored", meta.Cwd)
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
	ws, err := resolveWorkspace(plan.path, "")
	if err != nil || !ws.IsWorktree || canonicalPath(ws.MainRepo) != plan.repo || filepath.Clean(ws.Cwd) != filepath.Clean(plan.path) {
		return fmt.Errorf("restored worktree failed identity verification at %s", plan.path)
	}
	branch, err := localBranchAtHead(plan.path)
	if err != nil || strings.TrimSpace(branch) != plan.branch {
		return fmt.Errorf("restored worktree branch verification failed at %s", plan.path)
	}
	return nil
}

func plainExistingWorkerPathValid(path string) bool {
	if !filepath.IsAbs(path) || hasSymlinkComponent(path) {
		return false
	}
	fi, err := os.Lstat(path)
	return err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0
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
	if pathHasSymlink(root, parent) {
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
	if ok {
		if _, err := os.Lstat(meta.Cwd); err == nil {
			return "present", plan.branch
		}
		return "restorable", plan.branch
	}
	if _, err := os.Lstat(meta.Cwd); err == nil {
		if strings.TrimSpace(meta.WorkerWorktreeRepo) != "" || strings.TrimSpace(meta.WorkerWorktreeBranch) != "" || legacyManagedPath(meta) {
			return "missing", ""
		}
		if plainExistingWorkerPathValid(meta.Cwd) {
			return "present", ""
		}
	}
	return "missing", ""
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
