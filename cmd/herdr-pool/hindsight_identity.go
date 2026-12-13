package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// Keep compatibility with explicitly adopted project IDs. The older 8-hex
// Space IDs may contain memories from several projects and are never adopted.
var projectBankIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,35}-[a-f0-9]{24}$`)

func (ws WorkspaceResolution) hindsightProjectDir() string {
	if ws.MainRepo != "" {
		return ws.MainRepo
	}
	return ws.Cwd
}

func (ws WorkspaceResolution) hindsightBankFile() string {
	// Git supplies the common metadata directory even in linked worktrees,
	// submodules, bare repositories and checkouts with a separate Git dir.
	if ws.gitCommonDir != "" {
		return filepath.Join(ws.gitCommonDir, "herdr-hindsight-bank")
	}
	return filepath.Join(ws.Cwd, ".herdr-hindsight-bank")
}

// The slug is just a label at creation. Persist the entire ID so a rename
// keeps it, and an unrelated project at a reused path gets fresh randomness.
func newHindsightBankID(projectDir string) (string, error) {
	var suffix [12]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	parts := strings.FieldsFunc(strings.ToLower(filepath.Base(projectDir)), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
	slug := strings.Join(parts, "-")
	if len(slug) > 36 {
		slug = strings.TrimRight(slug[:36], "-")
	}
	if slug == "" {
		slug = "workspace"
	}
	return slug + "-" + hex.EncodeToString(suffix[:]), nil
}

func readHindsightBankFile(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("expected a regular Hindsight bank file at %s", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, 128))
	if err != nil {
		return "", err
	}
	id := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if !projectBankIDPattern.MatchString(id) {
		return "", fmt.Errorf("invalid Hindsight project ID in %s, restore the original bank file", path)
	}
	return id, nil
}

// Publish a complete file without replacing an ID another launch just saved.
// Creating the final name with O_EXCL and then writing exposes an empty file.
func publishHindsightBankFile(path, id string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".herdr-hindsight-bank-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.WriteString(id + "\n"); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Link(tmp.Name(), path)
}

func (ws WorkspaceResolution) readHindsightBank() (string, error) {
	if ws.gitCommonDir == "" {
		// Moving a main checkout can leave a linked worktree's .git file
		// pointing at the old location. Do not fork its memory as a plain folder.
		for dir := ws.Cwd; ; dir = filepath.Dir(dir) {
			if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
				return "", fmt.Errorf("cannot resolve Git metadata for %s, check Git or run git worktree repair after a move", dir)
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			if dir == filepath.Dir(dir) {
				break
			}
		}
	}
	return readHindsightBankFile(ws.hindsightBankFile())
}

// Only an explicit bind may reuse an ID from before the local file existed.
// Looking up an old bank by path here would reconnect an unrelated checkout.
func (ws WorkspaceResolution) resolveHindsightBank(bindID string) (string, error) {
	if bindID != "" && !projectBankIDPattern.MatchString(bindID) {
		return "", errors.New("expected a project bank ID with a 24-hex suffix")
	}
	path := ws.hindsightBankFile()
	id, err := ws.readHindsightBank()
	if errors.Is(err, os.ErrNotExist) {
		id = bindID
		if id == "" {
			id, err = newHindsightBankID(ws.hindsightProjectDir())
			if err != nil {
				return "", err
			}
		}
		err = publishHindsightBankFile(path, id)
		if errors.Is(err, os.ErrExist) {
			id, err = readHindsightBankFile(path)
		}
	}
	if err != nil {
		return "", fmt.Errorf("access project bank file %s: %w", path, err)
	}
	if bindID != "" && id != bindID {
		return "", fmt.Errorf("%s already binds this project to %s, refusing to replace it", path, id)
	}
	return id, nil
}
