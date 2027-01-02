package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// profileEditStateRoot returns the persistent per-(Space, profile) runtime state
// root for interactive --edit-profile tabs so native /resume survives reboots.
func profileEditStateRoot(p Paths, spaceID, spaceKey, harness, profName string) string {
	if strings.TrimSpace(p.DataDir) == "" {
		return ""
	}
	identity := "id:" + strings.TrimSpace(spaceID)
	if strings.TrimSpace(spaceID) == "" {
		identity = "path:" + canonicalPath(spaceKey)
	}
	identity += "|profile:" + strings.ToLower(strings.TrimSpace(harness)) + "/" + strings.TrimSpace(profName)
	return filepath.Join(p.DataDir, "profile-state", fmt.Sprintf("%x", sha256.Sum256([]byte(identity))), strings.ToLower(strings.TrimSpace(harness)))
}

// lockProfileEditState acquires an exclusive non-blocking lock on root.
// If another tab for the same Space and profile already holds the lock, it returns locked=false, nil
// so the caller can cleanly fall back to a per-run SessionDir.
func lockProfileEditState(root string) (*os.File, bool, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return f, true, nil
}

func harnessRuntimeStateSubdir(harness string) string {
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "codex":
		return "codex"
	case "agy":
		return "agy-cli"
	case "zcode":
		return "zcode"
	case "opencode":
		return "opencode-data"
	case "kimi":
		return "kimi-code"
	default:
		return ""
	}
}

func dirHasMatchingRegularFile(dir, suffix string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if suffix != "" && !strings.HasSuffix(strings.ToLower(d.Name()), suffix) {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Size() > 0 {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func hasNonEmptyRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func hasNonEmptyDirEntries(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}

func hasHarnessSessionData(stateDir, harness string) bool {
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "codex":
		return dirHasMatchingRegularFile(filepath.Join(stateDir, "sessions"), ".jsonl") ||
			hasNonEmptyRegularFile(filepath.Join(stateDir, "history.jsonl"))
	case "agy":
		return hasNonEmptyDirEntries(filepath.Join(stateDir, "brain"))
	case "zcode":
		return hasNonEmptyDirEntries(filepath.Join(stateDir, "cli", "rollout")) ||
			hasNonEmptyRegularFile(filepath.Join(stateDir, "cli", "db", "db.sqlite"))
	case "opencode":
		return hasNonEmptyRegularFile(filepath.Join(stateDir, "opencode.db"))
	case "kimi":
		return hasNonEmptyDirEntries(filepath.Join(stateDir, "sessions"))
	default:
		return false
	}
}

// seedProfileEditStateIfEmpty migrates the newest stopped --edit-profile session
// with actual conversation history for the same Space and profile into profileRoot
// when profileRoot is initialized for the first time.
func seedProfileEditStateIfEmpty(p Paths, profileRoot, spaceID, spaceKey, harness, profName string) {
	stateName := harnessRuntimeStateSubdir(harness)
	if stateName == "" || strings.TrimSpace(p.SessionsDir) == "" {
		return
	}
	dst := filepath.Join(profileRoot, stateName)
	if _, err := os.Lstat(dst); err == nil {
		return
	}
	entries, err := os.ReadDir(p.SessionsDir)
	if err != nil {
		return
	}
	wantProfile := strings.ToLower(strings.TrimSpace(harness)) + "/" + strings.TrimSpace(profName)
	canonSpace := canonicalPath(spaceKey)
	type candidate struct {
		meta SessionMeta
		src  string
	}
	var candidates []candidate
	for _, entry := range entries {
		if !entry.IsDir() || !validRunID(entry.Name()) {
			continue
		}
		sessDir := filepath.Join(p.SessionsDir, entry.Name())
		meta, err := loadSessionMeta(sessDir)
		if err != nil || meta.RunID != entry.Name() || meta.Orchestrator || !meta.EditProfile {
			continue
		}
		if !strings.EqualFold(meta.Harness, harness) || !strings.EqualFold(meta.Profile, wantProfile) {
			continue
		}
		spaceMatch := false
		if strings.TrimSpace(spaceID) != "" && meta.SpaceID == spaceID {
			spaceMatch = true
		} else if meta.SpaceID == "" && canonSpace != "" && canonicalPath(meta.SpaceKey) == canonSpace {
			spaceMatch = true
		}
		if !spaceMatch {
			continue
		}
		src := filepath.Join(sessDir, "state", stateName)
		if info, err := os.Lstat(src); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if workerHistoryActive(sessDir) {
			continue
		}
		if !hasHarnessSessionData(src, harness) {
			continue
		}
		candidates = append(candidates, candidate{meta: meta, src: src})
	}
	if len(candidates) == 0 {
		return
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].meta.StartedAt == candidates[j].meta.StartedAt {
			return candidates[i].meta.RunID > candidates[j].meta.RunID
		}
		return candidates[i].meta.StartedAt > candidates[j].meta.StartedAt
	})
	_ = copyDirNonSymlinkSeed(candidates[0].src, profileRoot, dst)
}

func profileSeedSkipRelPath(rel string) bool {
	name := filepath.Base(rel)
	if name == ".lock" || name == "auth.json" || strings.HasPrefix(name, "antigravity-oauth-token") {
		return true
	}
	slashRel := filepath.ToSlash(rel)
	for _, skip := range []string{
		"v2/credentials.json",
		"v2/credential-secret",
		"v2/provider_config.json",
		"cli/config.json",
		"credentials/kimi-code.json",
	} {
		if slashRel == skip || strings.HasSuffix(slashRel, "/"+skip) {
			return true
		}
	}
	return false
}

func copyDirNonSymlinkSeed(src, parentDir, dst string) error {
	tmpDir, err := os.MkdirTemp(parentDir, ".seed-tmp-*")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return err
	}
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == "tmp" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(tmpDir, rel), 0o700)
		}
		if !d.Type().IsRegular() || profileSeedSkipRelPath(rel) {
			return nil
		}
		return copySeedRegularFile(path, filepath.Join(tmpDir, rel))
	})
	if err != nil {
		return err
	}
	if err := os.Rename(tmpDir, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func copySeedRegularFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}
