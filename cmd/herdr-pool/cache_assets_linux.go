//go:build linux

package main

import (
	"errors"
	"io"
	"os"
	"path"
	"strings"
	"syscall"
)

const (
	cacheAssetMinSize    = 4096
	cacheAssetMaxSize    = 16 << 20
	cacheAssetMaxEntries = 16 << 10
	cacheAssetMaxDepth   = 32
	cacheAssetReadBatch  = 128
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
	remaining := cacheAssetMaxEntries

	var roots []string
	switch harness {
	case "codex":
		roots = []string{"codex/plugins/cache/openai-curated-remote"}
	case "agy":
		roots = []string{"agy-cli/builtin", "agy-cli/cache/marketplaces", "agy-cli/mcp"}
	case "zcode":
		roots = []string{
			"zcode/cli/plugins/cache/zcode-plugins-official",
			"zcode/cache/runtime_tools/linux-x64",
			"zcode/cli/bundled-skills",
		}
	}
	for _, rel := range roots {
		if remaining == 0 {
			break
		}
		fd, err := openDirAtPath(rootFD, rel)
		if err != nil {
			continue
		}
		if err := walkAssetDir(fd, rel, 0, harness, writable, &remaining, visit); err != nil {
			return err
		}
	}
	return nil
}

func openCacheAsset(root, rel string) (*os.File, error) {
	if !allowedCacheAssetRel(rel, "codex") && !allowedCacheAssetRel(rel, "agy") && !allowedCacheAssetRel(rel, "zcode") {
		return nil, syscall.EPERM
	}
	f, err := openFileNoFollow(root, rel)
	if err != nil {
		return nil, err
	}
	if _, ok := cacheAssetSize(int(f.Fd())); !ok {
		f.Close()
		return nil, syscall.EPERM
	}
	return f, nil
}

// Pin each path component before opening the next one. Callers must also
// check the type of the opened file before reading any data from it.
func openFileNoFollow(root, rel string) (*os.File, error) {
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
	return os.NewFile(uintptr(fileFD), rel), nil
}

func walkAssetDir(fd int, rel string, depth int, harness string, writable bool, remaining *int, visit func(string, *os.File, int64) error) error {
	dir := os.NewFile(uintptr(fd), rel)
	defer dir.Close()
	if depth >= cacheAssetMaxDepth || *remaining == 0 {
		return nil
	}
	for *remaining > 0 {
		names, err := dir.Readdirnames(min(*remaining, cacheAssetReadBatch))
		*remaining -= len(names)
		for _, name := range names {
			if name == "." || name == ".." || strings.Contains(name, "/") {
				continue
			}
			childRel := rel + "/" + name
			flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
			childFD, e := syscall.Openat(fd, name, flags|syscall.O_DIRECTORY, 0)
			if e == nil {
				if e := walkAssetDir(childFD, childRel, depth+1, harness, writable, remaining, visit); e != nil {
					return e
				}
				if *remaining == 0 {
					return nil
				}
				continue
			}
			if !errors.Is(e, syscall.ENOTDIR) || !allowedCacheAssetRel(childRel, harness) {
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
			size, ok := cacheAssetSize(fileFD)
			if !ok {
				syscall.Close(fileFD)
				continue
			}
			f := os.NewFile(uintptr(fileFD), childRel)
			e = func() error {
				defer f.Close()
				return visit(childRel, f, size)
			}()
			if e != nil {
				return e
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func cacheAssetSize(fd int) (int64, bool) {
	var st syscall.Stat_t
	if syscall.Fstat(fd, &st) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 || st.Size < cacheAssetMinSize || st.Size > cacheAssetMaxSize {
		return 0, false
	}
	return st.Size, true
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
	cur, err := syscall.Openat(fd, ".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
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

func validCacheHarness(harness string) bool {
	return harness == "codex" || harness == "agy" || harness == "zcode"
}

func allowedCacheAssetRel(rel, harness string) bool {
	if !validCacheHarness(harness) || path.IsAbs(rel) || strings.Contains(rel, "\\") {
		return false
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	lower := strings.ToLower(rel)
	for _, forbidden := range []string{
		"auth", "credential", "token", "password", "secret", "database", "config", "settings",
		"transcript", "chatlog", "chat-log", "chat_log", ".db", ".sql", ".log", ".jsonl", ".env", ".pem",
	} {
		if strings.Contains(lower, forbidden) {
			return false
		}
	}
	switch harness {
	case "codex":
		return strings.HasPrefix(rel, "codex/plugins/cache/openai-curated-remote/")
	case "agy":
		if strings.HasPrefix(rel, "agy-cli/builtin/") || strings.HasPrefix(rel, "agy-cli/cache/marketplaces/") {
			return true
		}
		return len(parts) == 4 && parts[0] == "agy-cli" && parts[1] == "mcp" && strings.HasSuffix(rel, ".json")
	case "zcode":
		return allowedZcodeCacheAsset(parts)
	}
	return false
}

func allowedZcodeCacheAsset(parts []string) bool {
	if len(parts) >= 8 && strings.Join(parts[:5], "/") == "zcode/cli/plugins/cache/zcode-plugins-official" {
		// Official extensions are versioned independently. Only files within a
		// plugin/version tree are eligible; directories and neighboring caches
		// are never treated as official assets.
		return parts[5] != "" && isZcodePluginVersion(parts[6])
	}
	if len(parts) == 7 && strings.Join(parts[:4], "/") == "zcode/cache/runtime_tools/linux-x64" {
		tool, version, binary := parts[4], parts[5], parts[6]
		if !isSHA256Version(version) {
			return false
		}
		switch tool {
		case "ripgrep":
			return binary == "rg"
		case "ugrep":
			return binary == "ugrep"
		case "bfs":
			return binary == "bfs"
		}
		return false
	}
	if len(parts) >= 6 && strings.Join(parts[:3], "/") == "zcode/cli/bundled-skills" {
		return isSHA256(parts[3])
	}
	return false
}

func isZcodePluginVersion(version string) bool {
	version = strings.TrimPrefix(version, "v")
	components := strings.Split(version, ".")
	if len(components) != 3 {
		return false
	}
	for _, component := range components {
		if component == "" {
			return false
		}
		for _, r := range component {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func isSHA256Version(version string) bool {
	separator := strings.LastIndexByte(version, '-')
	return separator > 0 && isSHA256(version[separator+1:])
}

func isSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}
