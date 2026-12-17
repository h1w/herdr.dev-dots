//go:build linux

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const sampleCodexAsset = "codex/plugins/cache/openai-curated-remote/pages/v1/assets/example.pptx"
const sampleZcodeAsset = "zcode/cli/plugins/cache/zcode-plugins-official/feature/v1.2.3/assets/feature.js"

// Exercise all registered layouts, including those without a native install.
// The shared tools come from the profile or Pool, never from a previous run.
func TestCacheMountsAcrossHarnesses(t *testing.T) {
	for _, h := range []string{"agy", "codex", "opencode", "kimi", "zcode"} {
		t.Run(h, func(t *testing.T) {
			p, _ := testOrchestratorPaths(t)
			home, cwd := t.TempDir(), t.TempDir()
			ws := WorkspaceResolution{SpaceKey: cwd, Cwd: cwd, MainRepo: cwd}
			spec, _, ok := findHarnessSpec(h)
			if !ok {
				t.Fatal("missing harness")
			}
			profile := p.ProfileDir(h, "test")
			skills := profileSkillsDir(h, profile)
			if err := os.MkdirAll(skills, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(skills, "sample.md"), []byte("test skill"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, run := range []string{"one", "two"} {
				sess := p.SessionDir(run)
				layout, err := spec.BuildSandboxLayout(SandboxBuildCtx{
					RealHome: home, ProfileDir: profile, VaultPath: p.VaultPath(h + "-1"),
					SessionDir: sess, BinPath: "/bin/true",
				})
				if err != nil {
					t.Fatal(err)
				}
				if filepath.Dir(layout.StateDir) != filepath.Join(sess, "state") {
					t.Fatalf("unexpected runtime location %s", layout.StateDir)
				}
				args := buildBwrapArgs(home, p, ws, NetModeHost, layout, nil, nil, nil, []string{"/bin/true"})
				joined := strings.Join(args, "\x00") + "\x00"
				for _, mount := range []string{
					"--tmpfs\x00" + home, "--ro-bind\x00" + skills,
					"--ro-bind-try\x00" + p.SharedSkillsDir + "\x00" + p.SharedSkillsDir,
					"--ro-bind-try\x00" + p.MCPDir + "\x00" + p.MCPDir,
					"--bind\x00" + layout.StateDir,
				} {
					if !strings.Contains(joined, mount+"\x00") {
						t.Errorf("missing mount %q", mount)
					}
				}
				if run == "two" && strings.Contains(joined, p.SessionDir("one")+"/") {
					t.Fatal("a previous worker was mounted")
				}
				if h == "kimi" && strings.Count(joined, "--bind\x00"+layout.StateDir+"\x00") != 2 {
					t.Fatal("Kimi's legacy and current home must use the same runtime directory")
				}
			}
		})
	}
}

func cacheFixture(t *testing.T, p Paths, id, rel string, data []byte) string {
	t.Helper()
	h := "codex"
	if strings.HasPrefix(rel, "agy-cli/") {
		h = "agy"
	} else if strings.HasPrefix(rel, "zcode/") {
		h = "zcode"
	}
	dir, root := cacheLocation(p, id, h)
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{path: data, filepath.Join(dir, ".lock"): nil} {
		if err := os.WriteFile(name, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestCachePreviewSkipsBusyAndPrivateFiles(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	blob := bytes.Repeat([]byte("X"), 8195)
	for _, id := range []string{"worker-a", "worker-b", "active", "@" + strings.Repeat("a", 64)} {
		cacheFixture(t, p, id, sampleCodexAsset, blob)
		cacheFixture(t, p, id, sampleZcodeAsset, blob)
		cacheFixture(t, p, id, "zcode/cache/runtime_tools/linux-x64/ripgrep/14.1.0-"+strings.Repeat("a", 64)+"/rg", blob)
		cacheFixture(t, p, id, "agy-cli/builtin/plugins/widget/app.js", blob)
		for _, path := range []string{
			"codex/sessions/log.jsonl", "codex/auth.json", "codex/plugins/cache/custom/plugin.js",
			"agy-cli/conversations/id.pb", "agy-cli/cache/conversation_metadata.json",
			"opencode-data/opencode.db", "opencode-data/shell/task.out", "opencode-data/snapshot/something",
			"kimi-code/sessions/wire.jsonl", "zcode/v2/credentials.json",
		} {
			cacheFixture(t, p, id, path, blob)
		}
	}
	cacheFixture(t, p, "different", sampleCodexAsset, bytes.Repeat([]byte("Y"), len(blob)))
	lock, err := lockWorkerSession(p.SessionDir("active"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	c := newCachePass(p, false)
	if err := c.scan(); err != nil {
		t.Fatal(err)
	}
	if c.busy != 1 {
		t.Fatalf("busy = %d", c.busy)
	}
	for _, h := range []string{"agy", "codex", "zcode"} {
		r := c.reports[h]
		wantFiles := 3
		if h == "codex" {
			wantFiles = 4
		} else if h == "zcode" {
			wantFiles = 6
		}
		wantStores, wantMatches := wantFiles, 2
		if h == "zcode" {
			wantStores, wantMatches = 3, 4
		}
		if r.Stores != wantStores || r.Files != wantFiles || r.Matches != wantMatches || r.MatchingBytes != int64(wantMatches*len(blob)) || r.SharedBytes != 0 || r.Errors != 0 {
			t.Fatalf("%s report = %+v", h, r)
		}
	}
	for _, name := range []string{cacheIndexFile, ".asset-index.lock"} {
		if _, err := os.Lstat(filepath.Join(p.DataDir, name)); !os.IsNotExist(err) {
			t.Fatalf("preview touched %s", name)
		}
	}
}

func TestZcodeCacheAssetAllowlist(t *testing.T) {
	root := t.TempDir()
	good := []string{
		sampleZcodeAsset,
		"zcode/cli/plugins/cache/zcode-plugins-official/plugin-a/0.1.2/plugin.js",
		"zcode/cli/plugins/cache/zcode-plugins-official/plugin-b/0.8.0/plugin.js",
		"zcode/cache/runtime_tools/linux-x64/ripgrep/14.1.0-rc.1-" + strings.Repeat("a", 64) + "/rg",
		"zcode/cache/runtime_tools/linux-x64/ugrep/7.5.0-" + strings.Repeat("b", 64) + "/ugrep",
		"zcode/cache/runtime_tools/linux-x64/bfs/4.0-" + strings.Repeat("c", 64) + "/bfs",
		"zcode/cli/bundled-skills/" + strings.Repeat("d", 64) + "/skill/SKILL.md",
	}
	bad := []string{
		"zcode/cli/plugins/cache/community/plugin/1.0/file.js",
		"zcode/cli/plugins/cache/zcode-plugins-official/plugin/file.js",
		"zcode/cli/plugins/cache/zcode-plugins-official/plugin/data/file.js",
		"zcode/cli/plugins/cache/zcode-plugins-official/plugin/junk/file.js",
		"zcode/cli/plugins/cache/zcode-plugins-official/plugin/1.0/settings.json",
		"zcode/cli/plugins/cache/zcode-plugins-official/plugin/1.0/transcripts/chat.jsonl",
		"zcode/cache/runtime_tools/linux-arm64/ripgrep/14.1.0-" + strings.Repeat("a", 64) + "/rg",
		"zcode/cache/runtime_tools/linux-x64/other/1.0-" + strings.Repeat("a", 64) + "/other",
		"zcode/cache/runtime_tools/linux-x64/ripgrep/14.1.0/rg",
		"zcode/cache/runtime_tools/linux-x64/ripgrep/14.1.0-" + strings.Repeat("a", 64) + "/other",
		"zcode/cli/bundled-skills/profile-name/SKILL.md",
		"zcode/cli/skills/profile/skill.md",
		"zcode/cli/config.json",
		"zcode/cli/plugins/cache/zcode-plugins-official/plugin/1.0/credentials.pem",
		"zcode/cache/runtime_tools/linux-x64/ripgrep/14.1.0-" + strings.Repeat("a", 64) + "/rg/../settings.json",
	}
	for _, rel := range good {
		name := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, make([]byte, 4096), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range bad {
		name := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, make([]byte, 4096), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	if err := walkCacheAssets(root, "zcode", false, func(rel string, _ *os.File, _ int64) error {
		got = append(got, rel)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	sort.Strings(good)
	if strings.Join(got, "\n") != strings.Join(good, "\n") {
		t.Fatalf("eligible ZCode assets = %v; want %v", got, good)
	}
	for _, rel := range good {
		f, err := openCacheAsset(root, rel)
		if err != nil {
			t.Errorf("openCacheAsset(%q): %v", rel, err)
			continue
		}
		f.Close()
	}
	for _, rel := range bad {
		if f, err := openCacheAsset(root, rel); err == nil {
			f.Close()
			t.Errorf("openCacheAsset unexpectedly allowed %q", rel)
		}
	}
}

func TestZcodeOnExitIndexesWorkerAndOrchestratorAssets(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	workerData := bytes.Repeat([]byte("worker-zcode"), 600)
	cacheFixture(t, p, "zcode-worker", sampleZcodeAsset, workerData)
	shareCacheOnExit(p, SessionMeta{Harness: "zcode", RunID: "zcode-worker"}, "")

	space := strings.Repeat("e", 64)
	orchestratorID := "@" + space
	orchestratorData := bytes.Repeat([]byte("orchestrator-zcode"), 500)
	cacheFixture(t, p, orchestratorID, sampleZcodeAsset, orchestratorData)
	_, orchestratorRoot := cacheLocation(p, orchestratorID, "zcode")
	shareCacheOnExit(p, SessionMeta{Harness: "zcode", Orchestrator: true, RunID: "orchestrator"}, orchestratorRoot)

	c := newCachePass(p, false)
	c.loadIndex()
	if len(c.refs) != 2 {
		t.Fatalf("ZCode index refs = %v; want worker and orchestrator entries", c.refs)
	}
	seen := map[string]bool{}
	for _, id := range c.refs {
		seen[id] = true
	}
	if !seen["zcode-worker"] || !seen[orchestratorID] {
		t.Fatalf("ZCode index donors = %v", seen)
	}
	for key := range c.refs {
		if strings.Contains(key, "zcode") || strings.Contains(key, "/") {
			t.Fatalf("cache index exposed a path in key %q", key)
		}
	}
}

func TestCacheIndexIsOnlyAHint(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	blob := bytes.Repeat([]byte("private sample asset"), 350)
	src := cacheFixture(t, p, "worker-a", sampleCodexAsset, blob)
	shareCacheOnExit(p, SessionMeta{Harness: "codex", RunID: "worker-a"}, "")
	index := filepath.Join(p.DataDir, cacheIndexFile)
	info, err := os.Stat(index)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("index permissions: %v, %v", info, err)
	}
	raw, err := os.ReadFile(index)
	if err != nil || !bytes.Contains(raw, []byte("worker-a")) || bytes.Contains(raw, []byte("pages")) || bytes.Contains(raw, []byte("sample")) {
		t.Fatalf("unexpected cache index %q (%v)", raw, err)
	}
	// A previously indexed asset was changed while its worker was resumed.
	// Even a same-size replacement must never be copied over fresh content.
	edited := bytes.Repeat([]byte("E"), len(blob))
	if err := os.WriteFile(src, edited, 0600); err != nil {
		t.Fatal(err)
	}
	dst := cacheFixture(t, p, "worker-b", sampleCodexAsset, blob)
	shareCacheOnExit(p, SessionMeta{Harness: "codex", RunID: "worker-b"}, "")
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, blob) {
		t.Fatalf("stale donor modified destination: %v", err)
	}
	if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, edited) {
		t.Fatalf("edits in donor were lost: %v", err)
	}
	// Recover a missing donor and tolerate a corrupt or hostile index.
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(index, raw, 0600); err != nil {
		t.Fatal(err)
	}
	shareCacheOnExit(p, SessionMeta{Harness: "codex", RunID: "worker-b"}, "")
	refs := newCachePass(p, true)
	refs.loadIndex()
	if len(refs.refs) != 1 {
		t.Fatalf("unexpected refs %+v", refs.refs)
	}
	for k, v := range refs.refs {
		if v != "worker-b" {
			t.Fatalf("stale donor = %s", v)
		}
		refs.refs[k] = "../../elsewhere"
	}
	if err := refs.saveIndex(); err != nil {
		t.Fatal(err)
	}
	shareCacheOnExit(p, SessionMeta{Harness: "codex", RunID: "worker-b"}, "")
	if err := os.WriteFile(index, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	shareCacheOnExit(p, SessionMeta{Harness: "codex", RunID: "worker-b"}, "")
	refs = newCachePass(p, true)
	refs.loadIndex()
	if len(refs.refs) != 1 {
		t.Fatal("corrupt index was not rebuilt")
	}
	for _, id := range []string{"../../elsewhere", "@../home", "@" + strings.Repeat("x", 64), "", "/absolute"} {
		if _, root := cacheLocation(p, id, "codex"); root != "" {
			t.Fatalf("accepted donor %q", id)
		}
	}
}

func TestCacheCoWAcrossLaunches(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	a := bytes.Repeat([]byte("test-asset"), 1041)
	x := cacheFixture(t, p, "worker-x", sampleCodexAsset, a)
	orchID := "@" + strings.Repeat("f", 64)
	y := cacheFixture(t, p, orchID, sampleCodexAsset, a)
	_, orchRoot := cacheLocation(p, orchID, "codex")
	shareCacheOnExit(p, SessionMeta{Harness: "codex", Orchestrator: true, RunID: "orchestrator-run"}, orchRoot)
	c := newCachePass(p, true)
	c.loadIndex()
	before, _ := os.Stat(x)
	err := c.process("worker-x", "codex")
	if isDedupeUnsupported(err) {
		t.Skip("requires extent sharing")
	}
	if err != nil {
		t.Fatal(err)
	}
	if r := c.reports["codex"]; r.Matches != 1 || r.Errors != 0 {
		t.Fatalf("CoW pairing failed: %+v", r)
	}
	f, err := os.Open(y)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	checkDedupeLength(t, f, c.reports["codex"].SharedBytes, int64(len(a)))
	after, _ := os.Stat(x)
	if !os.SameFile(before, after) || before.Mode() != after.Mode() || before.ModTime() != after.ModTime() {
		t.Fatal("deduplication replaced a file or modified metadata")
	}
	if err := os.WriteFile(y, []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(x); err != nil || !bytes.Equal(got, a) {
		t.Fatal("source edit changed another worker")
	}
}

func TestCacheNonTargetExitAndLockContention(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	for _, h := range []string{"opencode", "kimi"} {
		shareCacheOnExit(p, SessionMeta{Harness: h, RunID: "worker"}, "")
	}
	if _, err := os.Lstat(filepath.Join(p.DataDir, ".asset-index.lock")); !os.IsNotExist(err) {
		t.Fatal("unsupported harness created an index lock")
	}
	lock, err := lockCacheIndex(p)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	cacheFixture(t, p, "worker", sampleCodexAsset, bytes.Repeat([]byte("A"), 8192))
	shareCacheOnExit(p, SessionMeta{Harness: "codex", RunID: "worker"}, "")
	if _, err := os.Lstat(filepath.Join(p.DataDir, cacheIndexFile)); !os.IsNotExist(err) {
		t.Fatal("concurrent pass replaced the index")
	}
}

func TestCacheBusyDonorAndExitBudget(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	data := bytes.Repeat([]byte("X"), 8192)
	for _, id := range []string{"worker-a", "worker-b"} {
		cacheFixture(t, p, id, sampleCodexAsset, data)
	}
	shareCacheOnExit(p, SessionMeta{Harness: "codex", RunID: "worker-a"}, "")
	lock, err := lockWorkerSession(p.SessionDir("worker-a"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	c := newCachePass(p, true)
	c.loadIndex()
	if err := c.process("worker-b", "codex"); err != nil {
		t.Fatal(err)
	}
	if !c.changed || c.reports["codex"].Matches != 0 || c.reports["codex"].Errors != 0 {
		t.Fatalf("active donor used: %+v", c.reports["codex"])
	}
	for _, id := range c.refs {
		if id != "worker-b" {
			t.Fatalf("failed to choose a new donor: %q", id)
		}
	}
	cacheFixture(t, p, "worker-b", sampleCodexAsset+".other", data)
	c = newCachePass(p, false)
	c.byteLimit = int64(len(data))
	if err := c.process("worker-b", "codex"); !errors.Is(err, errCacheBudget) || c.reports["codex"].Files != 1 {
		t.Fatalf("expected a bounded scan: %+v, %v", c.reports["codex"], err)
	}
}

func TestCacheFullIndexLearnsNewVersions(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	c := newCachePass(p, false)
	for i := 0; i < maxCacheReferences; i++ {
		c.refs[strconv.Itoa(i)] = "old"
	}
	for _, id := range []string{"new-a", "new-b"} {
		cacheFixture(t, p, id, sampleCodexAsset, bytes.Repeat([]byte("X"), 4096))
		if err := c.process(id, "codex"); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.refs) != maxCacheReferences || c.reports["codex"].Matches != 1 {
		t.Fatalf("index has %d references, report %+v", len(c.refs), c.reports["codex"])
	}
}
