//go:build linux

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// The index contains only opaque fingerprints and run IDs or Space hashes.
// A worker never mounts or executes another worker's plugin files. Native
// downloads, versions and permissions stay local to each runtime directory.
const (
	cacheIndexFile     = ".asset-index.json"
	maxCacheReferences = 8192
	// Keep the automatic pass bounded even if a harness writes a huge cache.
	maxExitBytes = 128 << 20
)

var errCacheBudget = errors.New("automatic cache scan budget reached")

type cacheReport struct {
	Stores        int   `json:"stores"`
	Files         int   `json:"files"`
	Bytes         int64 `json:"bytes"`
	Matches       int   `json:"matching_files"`
	MatchingBytes int64 `json:"matching_bytes"`
	SharedBytes   int64 `json:"kernel_matched_bytes"`
	Errors        int   `json:"errors"`
}

type cachePass struct {
	paths     Paths
	apply     bool
	refs      map[string]string
	changed   bool
	scratch   []byte
	reports   map[string]*cacheReport
	busy      int
	byteLimit int64
}

func newCachePass(p Paths, apply bool) *cachePass {
	return &cachePass{paths: p, apply: apply, refs: make(map[string]string), scratch: make([]byte, 128<<10),
		reports: map[string]*cacheReport{"codex": {}, "agy": {}, "zcode": {}}}
}

// Derive every source from Pool paths. Never use a filesystem path from a
// cache index. An @ prefix cannot be part of a worker run ID.
func cacheLocation(p Paths, id, harness string) (dir, root string) {
	if validRunID(id) {
		dir = p.SessionDir(id)
		return dir, filepath.Join(dir, "state")
	}
	if name, ok := strings.CutPrefix(id, "@"); ok && len(name) == 64 {
		if _, err := hex.DecodeString(name); err == nil && validCacheHarness(harness) {
			dir = filepath.Join(p.DataDir, "orchestrator-state", name, harness)
			return dir, dir
		}
	}
	return "", ""
}

func (c *cachePass) loadIndex() {
	f, err := os.OpenFile(filepath.Join(c.paths.DataDir, cacheIndexFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() > 2<<20 {
		return
	}
	var refs map[string]string
	if json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(&refs) == nil && refs != nil && len(refs) <= maxCacheReferences {
		c.refs = refs
	}
}

func (c *cachePass) saveIndex() error {
	tmp, err := os.CreateTemp(c.paths.DataDir, ".asset-index-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(c.refs)
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), filepath.Join(c.paths.DataDir, cacheIndexFile))
}

// Lock only the cache index. Never delay a launch or hold the registry lock
// during a cache scan. If another pass is active, exiting workers can still
// use the last published index without replacing it.
func lockCacheIndex(p Paths) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(p.DataDir, ".asset-index.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (c *cachePass) asset(id, harness, rel string, file *os.File, size int64) error {
	report := c.reports[harness]
	if c.byteLimit > 0 && report.Bytes+size > c.byteLimit {
		return errCacheBudget
	}
	report.Files++
	report.Bytes += size
	hash := sha256.New()
	io.WriteString(hash, rel+"\x00")
	n, err := io.CopyBuffer(hash, io.LimitReader(file, size), c.scratch)
	if err != nil || n != size {
		report.Errors++
		return nil
	}
	key := hex.EncodeToString(hash.Sum(nil))
	donor := c.refs[key]
	if donor == id {
		return nil
	}
	srcDir, srcRoot := cacheLocation(c.paths, donor, harness)
	if srcRoot != "" {
		if !c.apply {
			report.Matches++
			report.MatchingBytes += size
			return nil
		}
		shared, err := shareFromStore(srcDir, srcRoot, rel, file, size)
		if err != nil {
			report.Errors++
			if errors.Is(err, syscall.ENOTTY) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS) {
				return fmt.Errorf("filesystem cannot share cache blocks: %w", err)
			}
			return nil
		}
		if shared > 0 {
			report.Matches++
			report.MatchingBytes += size
			report.SharedBytes += shared
			return nil
		}
	}
	// All entries are replaceable hints. A full index must still learn
	// fingerprints for newly installed versions.
	if donor == "" && len(c.refs) >= maxCacheReferences {
		for old := range c.refs {
			delete(c.refs, old)
			break
		}
	}
	c.refs[key] = id
	c.changed = true
	return nil
}

// A donor may have been resumed, changed or removed since it was indexed.
// Use an idle store only. The kernel rechecks bytes atomically, so a stale
// or forged index cannot overwrite the destination.
func shareFromStore(dir, root, rel string, dst *os.File, size int64) (int64, error) {
	lock, err := lockIdleStore(dir)
	if err != nil {
		return 0, nil
	}
	defer lock.Close()
	src, err := openCacheAsset(root, rel)
	if err != nil {
		return 0, nil
	}
	defer src.Close()
	if info, err := src.Stat(); err != nil || info.Size() != size {
		return 0, nil
	}
	return dedupeFilePair(src, dst, size)
}

func (c *cachePass) process(id, harness string) error {
	_, root := cacheLocation(c.paths, id, harness)
	r := c.reports[harness]
	if root == "" || r == nil {
		return nil
	}
	previous := r.Files
	err := walkCacheAssets(root, harness, c.apply, func(rel string, f *os.File, size int64) error {
		return c.asset(id, harness, rel, f, size)
	})
	if r.Files != previous {
		r.Stores++
	}
	return err
}

// Called after the harness exits, while its own exclusive lock is held.
// A missing cache or an unsupported filesystem cannot change the exit status.
func shareCacheOnExit(p Paths, meta SessionMeta, orchestratorRoot string) {
	if !validCacheHarness(meta.Harness) {
		return
	}
	id := meta.RunID
	if orchestratorRoot != "" {
		id = "@" + filepath.Base(filepath.Dir(orchestratorRoot))
	}
	lock, err := lockCacheIndex(p)
	if err == nil {
		defer lock.Close()
	}
	c := newCachePass(p, true)
	c.byteLimit = maxExitBytes
	c.loadIndex()
	err = c.process(id, meta.Harness)
	if (err == nil || errors.Is(err, errCacheBudget)) && c.changed && lock != nil {
		_ = c.saveIndex()
	}
}

// Do not create locks for unrelated or incomplete stores. Open each path
// component without following links just as we do for the asset itself.
func lockIdleStore(dir string) (*os.File, error) {
	fd, err := openDirPath(dir)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(fd)
	n, err := syscall.Openat(fd, ".lock", syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(n), ".lock")
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, syscall.EINVAL
	}
	if err := syscall.Flock(n, syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (c *cachePass) scanIdle(id, harness string) error {
	dir, root := cacheLocation(c.paths, id, harness)
	if root == "" {
		return nil
	}
	lock, err := lockIdleStore(dir)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			c.busy++
		}
		return nil
	}
	defer lock.Close()
	if dir != root {
		// Workers and profile editors have a per-run state subdirectory.
		for _, name := range []string{"codex", "agy", "zcode"} {
			if err := c.process(id, name); err != nil {
				return err
			}
		}
		return nil
	}
	return c.process(id, harness)
}

func (c *cachePass) scan() error {
	entries, err := os.ReadDir(c.paths.SessionsDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() && validRunID(entry.Name()) {
			if err := c.scanIdle(entry.Name(), ""); err != nil {
				return err
			}
		}
	}
	spaces, err := os.ReadDir(filepath.Join(c.paths.DataDir, "orchestrator-state"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, space := range spaces {
		if !space.IsDir() {
			continue
		}
		for _, name := range []string{"codex", "agy", "zcode"} {
			if err := c.scanIdle("@"+space.Name(), name); err != nil {
				return err
			}
		}
	}
	return nil
}

func cmdDedupeCache(p Paths, args []string) {
	fs := flag.NewFlagSet("dedupe-cache", flag.ExitOnError)
	apply := fs.Bool("apply", false, "share equal file extents on a supported filesystem (default: report only)")
	_ = fs.Parse(args)
	if fs.NArg() != 0 {
		fatal("usage: herdr-pool dedupe-cache [--apply]")
	}
	c := newCachePass(p, *apply)
	if *apply {
		lock, err := lockCacheIndex(p)
		if err != nil {
			fatal("lock cache index: %v", err)
		}
		defer lock.Close()
	}
	if err := c.scan(); err != nil {
		fatal("scan cache assets: %v", err)
	}
	if *apply {
		if err := c.saveIndex(); err != nil {
			fatal("save cache index: %v", err)
		}
	}
	printJSON(map[string]any{"applied": *apply, "busy_stores": c.busy, "harnesses": c.reports})
}
