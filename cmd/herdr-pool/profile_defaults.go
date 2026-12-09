package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"herdr-pool/harnesses-default-dots"
)

func initProfileDirFromDefaults(harness, profileDir string, extraDirs ...string) error {
	defaults, err := harnessdefaults.For(harness)
	if err != nil {
		return fmt.Errorf("load %s profile defaults: %w", harness, err)
	}
	// Go embeds files, not empty directories. These directories are mount points.
	for _, dir := range extraDirs {
		if err := os.MkdirAll(filepath.Join(profileDir, dir), 0o700); err != nil {
			return err
		}
	}
	return fs.WalkDir(defaults, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dst := filepath.Join(profileDir, filepath.FromSlash(path))
		if entry.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		content, err := fs.ReadFile(defaults, path)
		if err != nil {
			return err
		}
		return writeIfMissing(dst, content, 0o600)
	})
}

func initAgyProfileDir(profileDir string) error {
	return initProfileDirFromDefaults("agy", profileDir, filepath.Join("config", "skills"))
}

func initCodexProfileDir(profileDir string) error {
	return initProfileDirFromDefaults("codex", profileDir, "skills")
}

func initKimiProfileDir(profileDir string) error {
	return initProfileDirFromDefaults("kimi", profileDir, "skills")
}

func initOpencodeProfileDir(profileDir string) error {
	return initProfileDirFromDefaults("opencode", profileDir, "skills", "agents", "commands")
}

func initZcodeProfileDir(profileDir string) error {
	return initProfileDirFromDefaults("zcode", profileDir, "skills")
}
