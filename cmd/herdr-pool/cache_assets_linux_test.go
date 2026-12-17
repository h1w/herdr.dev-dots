//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
)

func TestWalkCacheAssetsScopeAndFileRules(t *testing.T) {
	root := t.TempDir()
	put := func(rel string, size int) string {
		t.Helper()
		name := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, make([]byte, size), 0600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	put("codex/plugins/cache/openai-curated-remote/ok.bin", 4096)
	put("codex/plugins/cache/openai-curated-remote/small", 4095)
	put("codex/plugins/cache/openai-curated-remote/large", (16<<20)+1)
	put("codex/plugins/cache/other/not-allowed", 5000)
	put("agy-cli/builtin/tool", 4096)
	put("agy-cli/cache/marketplaces/pkg/file", 8192)
	put("agy-cli/mcp/hindsight/create_page.json", 4096)
	put("agy-cli/mcp/hindsight/auth.json", 4096)
	put("agy-cli/mcp/hindsight/config.json", 4096)
	put("agy-cli/mcp/hindsight/state.db", 4096)
	put("agy-cli/mcp/hindsight/nested/schema.json", 4096)
	put("codex/plugins/cache/openai-curated-remote/credentials.json", 4096)
	put("agy-cli/builtin/cache.db", 4096)
	put("agy-cli/settings.json", 4096)
	put("other/cache/file", 4096)
	hard := put("codex/plugins/cache/openai-curated-remote/hardlink", 5000)
	if err := os.Link(hard, filepath.Join(root, "codex/plugins/cache/openai-curated-remote/hardlink2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ok.bin", filepath.Join(root, "codex/plugins/cache/openai-curated-remote/leaf-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "codex/plugins/cache/openai-curated-remote"), filepath.Join(root, "codex/plugins/cache/openai-curated-remote/linkdir")); err != nil {
		t.Fatal(err)
	}

	var got []string
	err := walkCacheAssets(root, "agy", false, func(rel string, f *os.File, size int64) error {
		if f == nil || size < 4096 || size > 16<<20 {
			t.Fatalf("bad callback file %q %d", rel, size)
		}
		got = append(got, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	want := []string{"agy-cli/builtin/tool", "agy-cli/cache/marketplaces/pkg/file", "agy-cli/mcp/hindsight/create_page.json"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got %v, want %v", got, want)
	}

	got = nil
	if err := walkCacheAssets(root, "codex", false, func(rel string, _ *os.File, _ int64) error { got = append(got, rel); return nil }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "\n") != "codex/plugins/cache/openai-curated-remote/ok.bin" {
		t.Fatalf("codex got %v", got)
	}
	if err := walkCacheAssets(root, "unknown", false, func(string, *os.File, int64) error { t.Fatal("visited unknown harness"); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestWalkCacheAssetsModesErrorsAndMissingRoot(t *testing.T) {
	root := t.TempDir()
	name := filepath.Join(root, "agy-cli/builtin/file")
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if err := walkCacheAssets(filepath.Join(root, "missing"), "agy", false, func(string, *os.File, int64) error { t.Fatal("visited missing root"); return nil }); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop")
	if err := walkCacheAssets(root, "agy", true, func(_ string, f *os.File, _ int64) error {
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFL, 0)
		if errno != 0 {
			t.Fatal(errno)
		}
		if int(flags)&syscall.O_ACCMODE != syscall.O_RDWR {
			t.Fatalf("writable walker flags %#x", flags)
		}
		return stop
	}); !errors.Is(err, stop) {
		t.Fatalf("got %v, want visitor error", err)
	}
	if f, err := openCacheAsset(root, "agy-cli/builtin/file"); err != nil {
		t.Fatal(err)
	} else if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"../secret", "/etc/passwd", "agy-cli/settings.json", "agy-cli/mcp/config.json", "codex/plugins/cache/other/file"} {
		if f, err := openCacheAsset(root, rel); err == nil {
			f.Close()
			t.Errorf("opened out-of-scope %q", rel)
		}
	}
}

func TestWalkCacheAssetsDepthBoundAndSpecialFiles(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "agy-cli/builtin")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "visible"), make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "transcript.json"), make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(base, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	deepPath := base
	for i := 0; i < cacheAssetMaxDepth+1; i++ {
		name := fmt.Sprintf("d%02d", i)
		deepPath = filepath.Join(deepPath, name)
	}
	if err := os.MkdirAll(deepPath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deepPath, "hidden"), make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := walkCacheAssets(root, "agy", false, func(rel string, _ *os.File, _ int64) error {
		got = append(got, rel)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "agy-cli/builtin/visible" {
		t.Fatalf("got %v; want only visible shallow asset", got)
	}
}

func TestOpenCacheAssetRejectsLinksAndHardlinks(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "codex/plugins/cache/openai-curated-remote")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "target"), make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "single"), make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(base, "target"), filepath.Join(base, "hard")); err != nil {
		t.Fatal(err)
	}
	if f, err := openCacheAsset(root, "codex/plugins/cache/openai-curated-remote/single"); err != nil {
		t.Fatal(err)
	} else {
		f.Close()
	}
	for _, rel := range []string{"codex/plugins/cache/openai-curated-remote/link", "codex/plugins/cache/openai-curated-remote/hard"} {
		if f, err := openCacheAsset(root, rel); err == nil {
			f.Close()
			t.Errorf("opened unsafe file %q", rel)
		}
	}
	parent := filepath.Join(root, "codex/plugins/cache")
	if err := os.RemoveAll(filepath.Join(root, "codex/plugins/cache/openai-curated-remote")); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(root, "external")
	if err := os.Mkdir(external, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(external, "target"), make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(parent, "openai-curated-remote")); err != nil {
		t.Fatal(err)
	}
	if f, err := openCacheAsset(root, "codex/plugins/cache/openai-curated-remote/target"); err == nil {
		f.Close()
		t.Fatal("opened through parent symlink")
	}
	linkedRoot := filepath.Join(root, "root-link")
	if err := os.Symlink(external, linkedRoot); err != nil {
		t.Fatal(err)
	}
	if err := walkCacheAssets(linkedRoot, "agy", false, func(string, *os.File, int64) error { t.Fatal("walked symlinked root"); return nil }); err != nil {
		t.Fatalf("symlink root should be skipped: %v", err)
	}
}
