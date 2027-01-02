package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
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

type artifactChoice struct {
	Name string `json:"name"`
	Raw  string `json:"raw"`
}

type artifactResult struct {
	State   string           `json:"state"`
	Path    string           `json:"path,omitempty"`
	Choices []artifactChoice `json:"choices,omitempty"`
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

// artifactWorkspaceTarget resolves a sandbox:/abs/path link pointing directly
// into the session's workspace (meta.Cwd or meta.SpaceKey) when it is not
// under /mnt/data/. It never exposes host files outside the session workspace.
func artifactWorkspaceTarget(raw string, meta SessionMeta) (root, rel, prefix string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "sandbox" || u.User != nil || u.Host != "" {
		return "", "", "", false
	}
	cleanPath := u.Path
	if !strings.HasPrefix(cleanPath, "/") || strings.Contains(cleanPath, "\\") || strings.IndexFunc(cleanPath, unicode.IsControl) >= 0 {
		return "", "", "", false
	}
	for _, candidateRoot := range []string{meta.Cwd, meta.SpaceKey} {
		candidateRoot = filepath.Clean(strings.TrimSpace(candidateRoot))
		if candidateRoot == "" || candidateRoot == "." || candidateRoot == "/" || !filepath.IsAbs(candidateRoot) {
			continue
		}
		basePrefix := strings.TrimRight(candidateRoot, "/") + "/"
		trimmed, matched := strings.CutPrefix(cleanPath, basePrefix)
		if !matched || trimmed == "" || trimmed == "." || !fs.ValidPath(trimmed) {
			continue
		}
		return candidateRoot, trimmed, "sandbox:" + basePrefix, true
	}
	return "", "", "", false
}

func trimArtifactPunctuation(raw string) string {
	// Only trim literal trailing punctuation (never percent-encoded %2E etc.).
	return strings.TrimRight(raw, ".!…,;:)]}>\"'`")
}

// findArtifactPrefixMatches finds regular files in the same directory inside
// root whose filename starts with leaf (e.g. a wrapped Codex side-chat link
// truncated to "TestSim-33-"). Never follows symlinks.
func findArtifactPrefixMatches(root, rel string) []string {
	parent, leaf := path.Split(rel)
	if len(leaf) < 3 || leaf == "." || leaf == ".." {
		return nil
	}
	rootFD, err := openDirPath(root)
	if err != nil {
		return nil
	}
	defer syscall.Close(rootFD)
	parentClean := strings.TrimSuffix(parent, "/")
	dirFD, err := openDirAtPath(rootFD, parentClean)
	if err != nil {
		return nil
	}
	dirFile := os.NewFile(uintptr(dirFD), parentClean)
	defer dirFile.Close()
	entries, err := dirFile.ReadDir(512)
	if err != nil {
		return nil
	}
	var matches []string
	for _, ent := range entries {
		name := ent.Name()
		if name == leaf || !strings.HasPrefix(name, leaf) {
			continue
		}
		if !ent.Type().IsRegular() {
			continue
		}
		matchedRel := name
		if parentClean != "" {
			matchedRel = parentClean + "/" + name
		}
		if !fs.ValidPath(matchedRel) {
			continue
		}
		matches = append(matches, matchedRel)
	}
	sort.Strings(matches)
	if len(matches) > 12 {
		matches = matches[:12]
	}
	return matches
}

func resolveArtifactTarget(p Paths, meta SessionMeta, raw string) (root, rel, uriPrefix string, ok bool) {
	if rel, valid := artifactRelativePath(raw); valid {
		return artifactDir(p, meta), rel, "sandbox:" + artifactMount + "/", true
	}
	return artifactWorkspaceTarget(raw, meta)
}

func sessionArtifact(p Paths, q artifactQuery) artifactResult {
	meta, err := artifactSession(p, q)
	if err != nil {
		return artifactResult{State: "unavailable"}
	}
	if meta.RunID == "" || meta.EditProfile || meta.ExternalDataMount {
		return artifactResult{State: "pass"}
	}
	if _, _, known := findHarness(meta.Harness); !known {
		return artifactResult{State: "invalid"}
	}
	root, rel, uriPrefix, ok := resolveArtifactTarget(p, meta, q.Raw)
	if !ok {
		if trimmed := trimArtifactPunctuation(q.Raw); trimmed != q.Raw {
			root, rel, uriPrefix, ok = resolveArtifactTarget(p, meta, trimmed)
		}
	}
	if !ok {
		return artifactResult{State: "invalid"}
	}
	previewPath, err := previewArtifact(root, rel)
	// Herdr can include trailing punctuation (or closing parenthesis/bracket)
	// in a detected link. Prefer a literal filename, then revalidate trimmed.
	if errors.Is(err, os.ErrNotExist) {
		if trimmed := trimArtifactPunctuation(q.Raw); trimmed != q.Raw {
			if tRoot, tRel, tPrefix, tOK := resolveArtifactTarget(p, meta, trimmed); tOK {
				if pPath, pErr := previewArtifact(tRoot, tRel); pErr == nil {
					return artifactResult{State: "ready", Path: pPath}
				} else if !errors.Is(pErr, os.ErrNotExist) {
					return artifactResult{State: "unavailable"}
				} else {
					root, rel, uriPrefix = tRoot, tRel, tPrefix
				}
			}
		}
	}
	// Wrapped links in narrow panes (such as Codex side chat) arrive truncated
	// mid-filename (e.g. "sandbox:/mnt/data/TestSim-33-"). Resolve safely by
	// prefix within the same directory: open directly if unique, or offer a
	// compact chooser when multiple files share the prefix.
	if errors.Is(err, os.ErrNotExist) {
		matches := findArtifactPrefixMatches(root, rel)
		if len(matches) == 1 {
			if pPath, pErr := previewArtifact(root, matches[0]); pErr == nil {
				return artifactResult{State: "ready", Path: pPath}
			}
		} else if len(matches) > 1 {
			choices := make([]artifactChoice, 0, len(matches))
			for _, m := range matches {
				choices = append(choices, artifactChoice{
					Name: path.Base(m),
					Raw:  uriPrefix + m,
				})
			}
			return artifactResult{State: "choices", Choices: choices}
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return artifactResult{State: "missing"}
	}
	if err != nil {
		return artifactResult{State: "unavailable"}
	}
	return artifactResult{State: "ready", Path: previewPath}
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
