package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
)

const artifactMount = "/mnt/data"

// Keep files with the history containing their links. A new orchestrator
// launch can continue the same Space chat. Worker resumes reuse the run ID.
func artifactDir(p Paths, meta SessionMeta) string {
	root := p.SessionDir(meta.RunID)
	if meta.Orchestrator {
		if meta.Profile != "" && meta.Profile != "orchestrator/"+meta.Harness {
			if h, name, err := parseProfileID(meta.Profile); err == nil && h == meta.Harness {
				return filepath.Join(orchestratorProfileStateRoot(p, meta.SpaceID, meta.SpaceKey, h, name), "artifacts")
			}
		}
		root = orchestratorStateRoot(p, meta.SpaceID, meta.SpaceKey, meta.Harness)
	}
	return filepath.Join(root, "artifacts")
}

func usesExternalDataMount(ws WorkspaceResolution, extraRO, extraRW []string) bool {
	// A user's workspace or explicit mount takes precedence. In particular,
	// never create a bwrap mount point inside an existing host /mnt bind.
	for _, paths := range [][]string{{ws.MainRepo, ws.SpaceKey, ws.WorktreesDir, ws.Cwd}, extraRO, extraRW} {
		for _, path := range cleanPathList(paths) {
			if path == artifactMount || isChildPath(path, artifactMount) || isChildPath(artifactMount, path) {
				return true
			}
		}
	}
	return false
}

func mountArtifacts(p Paths, meta SessionMeta, layout *SandboxLayout) error {
	if meta.EditProfile || meta.ExternalDataMount {
		return nil
	}
	dir := artifactDir(p, meta)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	layout.Mounts = append(layout.Mounts, SandboxMount{Src: dir, Dst: artifactMount})
	return nil
}

type artifactQuery struct {
	ID        string `json:"id"`
	CreatedMS int64  `json:"created_ms"`
	SpaceID   string `json:"space_id"`
	Raw       string `json:"raw"`
}

type artifactResult struct {
	State string `json:"state"`
	Path  string `json:"path,omitempty"`
}

// Terminal IDs can be reused after a Core restart. Match the launch before
// looking at the filename, even when the file is absent in this session.
func artifactSession(p Paths, q artifactQuery) (SessionMeta, error) {
	var match SessionMeta
	entries, err := os.ReadDir(p.SessionsDir)
	if err != nil {
		return match, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !validRunID(entry.Name()) {
			continue
		}
		meta, err := loadSessionMeta(p.SessionDir(entry.Name()))
		if err != nil || meta.RunID != entry.Name() || meta.TerminalID != q.ID || meta.SpaceID != q.SpaceID ||
			sidebarLaunchDelay(meta, sidebarTerminal{CreatedMS: q.CreatedMS}) < 0 {
			continue
		}
		if meta.StartedAt > match.StartedAt {
			match = meta
		}
	}
	return match, nil
}

func artifactRelativePath(raw string) (string, bool) {
	// Herdr normally detects just the path within a printed sandbox: link.
	// file: links preserve the URI in link.raw, even if link.path is null.
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "" && u.Scheme != "sandbox" && u.Scheme != "file") ||
		u.User != nil || (u.Host != "" && !(u.Scheme == "file" && u.Host == "localhost")) {
		return "", false
	}
	rel, ok := strings.CutPrefix(u.Path, artifactMount+"/")
	return rel, ok && rel != "." && fs.ValidPath(rel) && !strings.Contains(rel, "\\") && strings.IndexFunc(rel, unicode.IsControl) < 0
}

func sessionArtifact(p Paths, q artifactQuery) artifactResult {
	meta, err := artifactSession(p, q)
	if err != nil {
		return artifactResult{State: "unavailable"}
	}
	if meta.RunID == "" || meta.EditProfile || meta.ExternalDataMount {
		return artifactResult{State: "pass"}
	}
	rel, ok := artifactRelativePath(q.Raw)
	if _, _, known := findHarness(meta.Harness); !known || !ok {
		return artifactResult{State: "invalid"}
	}
	root := artifactDir(p, meta)
	path, err := previewArtifact(root, rel)
	// Herdr includes a sentence-ending dot or exclamation mark in a bare
	// path. Prefer a literal filename, and revalidate the shorter link.
	if errors.Is(err, os.ErrNotExist) && strings.HasPrefix(q.Raw, artifactMount+"/") {
		if trimmed := strings.TrimRight(q.Raw, ".!…"); trimmed != q.Raw {
			if shorter, ok := artifactRelativePath(trimmed); ok {
				path, err = previewArtifact(root, shorter)
			}
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return artifactResult{State: "missing"}
	}
	if err != nil {
		return artifactResult{State: "unavailable"}
	}
	return artifactResult{State: "ready", Path: path}
}

// Hand the desktop a read-only copy. Opening the sandbox path directly would
// let its writer replace the file with a symlink after validation. Keep one
// preview per source path, with the original filename for MIME detection.
func previewArtifact(root, rel string) (string, error) {
	f, err := openFileNoFollow(root, rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return "", os.ErrPermission
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	key := sha256.Sum256([]byte(filepath.Join(root, rel)))
	dir := filepath.Join(cache, "herdr-pool", "previews", fmt.Sprintf("%x", key))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".preview-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = io.CopyN(tmp, f, info.Size())
	if err == nil {
		err = tmp.Chmod(0o400)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	dst := filepath.Join(dir, filepath.Base(rel))
	return dst, os.Rename(tmp.Name(), dst)
}
