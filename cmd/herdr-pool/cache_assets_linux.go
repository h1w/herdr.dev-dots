//go:build linux

package main

import (
	"errors"
	"os"
	"path"
	"strings"
	"syscall"
)

const (
	cacheAssetMinSize = 4096
	cacheAssetMaxSize = 16 << 20
)

func walkCacheAssets(root, harness string, writable bool, visit func(rel string, f *os.File, size int64) error) error {
	if visit == nil || !validCacheHarness(harness) {
		return nil
	}
	rootFD, err := openDirPath(root)
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return err
	}
	defer syscall.Close(rootFD)

	var roots []string
	switch harness {
	case "codex":
		roots = []string{"codex/plugins/cache/openai-curated-remote"}
	case "agy":
		roots = []string{"agy-cli/builtin", "agy-cli/cache/marketplaces", "agy-cli/mcp"}
	}
	for _, rel := range roots {
		fd, err := openDirAtPath(rootFD, rel)
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
			continue
		}
		if err != nil {
			continue
		}
		if err := walkAssetDir(fd, rel, harness, writable, visit); err != nil {
			return err
		}
	}
	return nil
}

func openCacheAsset(root, rel string) (*os.File, error) {
	if !allowedCacheAssetRel(rel, "codex") && !allowedCacheAssetRel(rel, "agy") {
		return nil, syscall.EPERM
	}
	rootFD, err := openDirPath(root)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(rootFD)
	parent, leaf := path.Split(rel)
	fd, err := openDirAtPath(rootFD, strings.TrimSuffix(parent, "/"))
	if err != nil {
		return nil, err
	}
	defer syscall.Close(fd)
	fileFD, err := syscall.Openat(fd, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if !validAssetFD(fileFD) {
		syscall.Close(fileFD)
		return nil, syscall.EPERM
	}
	return os.NewFile(uintptr(fileFD), rel), nil
}

func walkAssetDir(fd int, rel, harness string, writable bool, visit func(string, *os.File, int64) error) error {
	dir := os.NewFile(uintptr(fd), rel)
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		if name == "." || name == ".." || strings.Contains(name, "/") {
			continue
		}
		childRel := rel + "/" + name
		flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
		childFD, e := syscall.Openat(fd, name, flags|syscall.O_DIRECTORY, 0)
		if e == nil {
			e = walkAssetDir(childFD, childRel, harness, writable, visit)
			if e != nil {
				return e
			}
			continue
		}
		if !errors.Is(e, syscall.ENOTDIR) {
			continue
		}
		if !allowedCacheAssetRel(childRel, harness) {
			continue
		}
		fileFlags := syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
		if writable {
			fileFlags |= syscall.O_RDWR
		} else {
			fileFlags |= syscall.O_RDONLY
		}
		fileFD, e := syscall.Openat(fd, name, fileFlags, 0)
		if e != nil {
			continue
		}
		var st syscall.Stat_t
		if syscall.Fstat(fileFD, &st) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 || st.Size < cacheAssetMinSize || st.Size > cacheAssetMaxSize {
			syscall.Close(fileFD)
			continue
		}
		f := os.NewFile(uintptr(fileFD), childRel)
		e = func() error {
			defer f.Close()
			return visit(childRel, f, st.Size)
		}()
		if e != nil {
			return e
		}
	}
	return nil
}

func validAssetFD(fd int) bool {
	var st syscall.Stat_t
	return syscall.Fstat(fd, &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFREG && st.Nlink == 1 && st.Size >= cacheAssetMinSize && st.Size <= cacheAssetMaxSize
}

func openDirPath(p string) (int, error) {
	if !path.IsAbs(p) {
		return -1, syscall.EINVAL
	}
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for _, part := range strings.Split(strings.TrimPrefix(path.Clean(p), "/"), "/") {
		if part == "" {
			continue
		}
		next, e := syscall.Openat(fd, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		syscall.Close(fd)
		if e != nil {
			return -1, e
		}
		fd = next
	}
	return fd, nil
}

func openDirAtPath(fd int, rel string) (int, error) {
	cur, err := syscall.Dup(fd)
	if err != nil {
		return -1, err
	}
	syscall.CloseOnExec(cur)
	for _, part := range strings.Split(rel, "/") {
		if part == "" {
			continue
		}
		if part == "." || part == ".." {
			syscall.Close(cur)
			return -1, syscall.EPERM
		}
		next, e := syscall.Openat(cur, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		syscall.Close(cur)
		if e != nil {
			return -1, e
		}
		cur = next
	}
	return cur, nil
}

func validCacheHarness(harness string) bool { return harness == "codex" || harness == "agy" }

func allowedCacheAssetRel(rel, harness string) bool {
	if !validCacheHarness(harness) || path.IsAbs(rel) || strings.Contains(rel, "\\") {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	lower := strings.ToLower(rel)
	for _, forbidden := range []string{"auth", "credential", "token", "password", "secret", "database", "config", "settings", ".db", ".sqlite", ".sql"} {
		for _, part := range strings.Split(lower, "/") {
			if strings.Contains(part, forbidden) || strings.HasSuffix(part, ".sqlite3") {
				return false
			}
		}
	}
	switch harness {
	case "codex":
		return strings.HasPrefix(rel, "codex/plugins/cache/openai-curated-remote/")
	case "agy":
		if strings.HasPrefix(rel, "agy-cli/builtin/") || strings.HasPrefix(rel, "agy-cli/cache/marketplaces/") {
			return true
		}
		parts := strings.Split(rel, "/")
		if len(parts) != 4 || parts[0] != "agy-cli" || parts[1] != "mcp" || !strings.HasSuffix(rel, ".json") {
			return false
		}
		return true
	}
	return false
}
