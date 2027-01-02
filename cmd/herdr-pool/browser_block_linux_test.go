//go:build linux

package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeFileInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

func TestExternalBrowserBlockStage(t *testing.T) {
	b, err := stageExternalBrowserBlock()
	if err != nil {
		t.Fatalf("stageExternalBrowserBlock: %v", err)
	}
	t.Cleanup(b.Cleanup)

	if b.binDir != filepath.Join(b.dir, "bin") {
		t.Fatalf("unexpected binDir: %s", b.binDir)
	}
	if !strings.HasPrefix(filepath.Base(b.dir), "hpb-nobrowser-") {
		t.Fatalf("expected private temp dir, got %s", b.dir)
	}
	for _, p := range []string{b.blockerScript, b.gioWrapperPath} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("expected executable permissions on %s, got %v", p, fi.Mode().Perm())
		}
	}

	for _, name := range blockedBrowserNames {
		shimPath := filepath.Join(b.binDir, name)
		fi, err := os.Stat(shimPath)
		if err != nil {
			t.Fatalf("missing shim %s: %v", name, err)
		}
		if fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("shim %s is not executable: %v", name, fi.Mode().Perm())
		}
	}

	cmd := exec.Command(filepath.Join(b.binDir, "xdg-open"), "https://example.com")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		t.Fatalf("expected shim to exit non-zero")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != noBrowserExitCode {
		t.Fatalf("expected exit code %d, got %v (stderr=%q)", noBrowserExitCode, err, stderr.String())
	}
	if !strings.Contains(stderr.String(), noBrowserBlockMsg) {
		t.Fatalf("expected stderr to contain blocker message, got %q", stderr.String())
	}

	// Cleanup must remove the staged temp directory completely.
	dir := b.dir
	b.Cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("expected Cleanup to remove %s, stat err=%v", dir, err)
	}
}

func TestExternalBrowserBlockPatchEnv(t *testing.T) {
	b, err := stageExternalBrowserBlock()
	if err != nil {
		t.Fatalf("stageExternalBrowserBlock: %v", err)
	}
	t.Cleanup(b.Cleanup)

	orig := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"BROWSER=/usr/bin/firefox",
		"PLAYWRIGHT_MCP_HEADLESS=false",
		"WAYLAND_DISPLAY=wayland-0",
		"DISPLAY=:0",
	}
	got := b.patchEnv(orig)
	env := envSliceToMap(got)

	if want := noBrowserBinDir + ":/usr/local/bin:/usr/bin:/bin"; env["PATH"] != want {
		t.Fatalf("PATH = %q, want %q", env["PATH"], want)
	}
	if want := noBrowserBinDir + "/xdg-open"; env["BROWSER"] != want {
		t.Fatalf("BROWSER = %q, want %q", env["BROWSER"], want)
	}
	if env["PLAYWRIGHT_MCP_HEADLESS"] != "true" {
		t.Fatalf("PLAYWRIGHT_MCP_HEADLESS = %q, want true", env["PLAYWRIGHT_MCP_HEADLESS"])
	}
	if env["WAYLAND_DISPLAY"] != "wayland-0" {
		t.Fatalf("WAYLAND_DISPLAY = %q, want wayland-0", env["WAYLAND_DISPLAY"])
	}
	if env["DISPLAY"] != ":0" {
		t.Fatalf("DISPLAY = %q, want :0", env["DISPLAY"])
	}

	// Ensure original slice was not mutated.
	if orig[1] != "BROWSER=/usr/bin/firefox" {
		t.Fatalf("patchEnv mutated input slice: %v", orig)
	}

	// When workerBrowserBinDir is first in PATH, preserve it first.
	withBridge := []string{
		"PATH=" + workerBrowserBinDir + ":/usr/bin:" + noBrowserBinDir,
	}
	env2 := envSliceToMap(b.patchEnv(withBridge))
	if want := workerBrowserBinDir + ":" + noBrowserBinDir + ":/usr/bin"; env2["PATH"] != want {
		t.Fatalf("PATH with bridge = %q, want %q", env2["PATH"], want)
	}
}

func TestExternalBrowserBlockBwrapArgsSymlinkSafety(t *testing.T) {
	b, err := stageExternalBrowserBlock()
	if err != nil {
		t.Fatalf("stageExternalBrowserBlock: %v", err)
	}
	t.Cleanup(b.Cleanup)

	home := t.TempDir()
	t.Setenv("HOME", home)
	localBin := filepath.Join(home, ".local", "bin")
	localBrowser := filepath.Join(localBin, "zen-browser")
	unmountedHomeBrowser := filepath.Join(home, "waterfox")

	fakeStats := map[string]fs.FileMode{
		"/usr/bin":                     fs.ModeDir | 0o755,
		"/usr/local/bin":               fs.ModeDir | 0o755,
		"/bin":                         fs.ModeSymlink | 0o777, // Fedora/Debian merged /usr
		localBin:                       fs.ModeDir | 0o755,
		"/opt/google/chrome":           fs.ModeDir | 0o755,
		"/opt/brave.com":               fs.ModeSymlink | 0o777, // symlink dir must be skipped
		"/usr/lib64/firefox":           fs.ModeDir | 0o755,
		"/usr/bin/xdg-open":            0o755,
		"/usr/bin/firefox":             0o755,
		"/usr/local/bin/gtk-launch":    0o755,
		localBrowser:                   0o755,
		"/usr/bin/google-chrome":       fs.ModeSymlink | 0o777,
		"/usr/bin/chromium":            fs.ModeSymlink | 0o777,
		"/usr/libexec/chromium/chrome": 0o755,
		"/usr/bin/brave":               fs.ModeSymlink | 0o777,
		"/usr/bin/gio":                 0o755,
		"/usr/bin/waterfox":            fs.ModeSymlink | 0o777,
		unmountedHomeBrowser:           0o755,
	}
	fakeTargets := map[string]string{
		"/usr/bin/google-chrome": "/opt/google/chrome/google-chrome", // inside masked dir
		"/usr/bin/chromium":      "/usr/libexec/chromium/chrome",     // outside masked dir, real file
		"/usr/bin/brave":         "/usr/bin/firefox",                 // already masked directly
		"/usr/bin/waterfox":      unmountedHomeBrowser,
	}

	lstatFn := func(path string) (os.FileInfo, error) {
		mode, ok := fakeStats[path]
		if !ok {
			return nil, os.ErrNotExist
		}
		return fakeFileInfo{name: filepath.Base(path), mode: mode}, nil
	}
	evalFn := func(path string) (string, error) {
		target, ok := fakeTargets[path]
		if !ok {
			return "", os.ErrNotExist
		}
		return target, nil
	}

	args := b.bwrapArgsFor(lstatFn, evalFn)

	// Verify mount target safety: never mount onto a symlink.
	mountTargets := collectBwrapMountTargets(args)
	for _, dst := range mountTargets {
		if mode, ok := fakeStats[dst]; ok && mode&fs.ModeSymlink != 0 {
			t.Fatalf("bwrapArgs mounted onto symlink %s", dst)
		}
		if strings.HasPrefix(dst, "/bin/") {
			t.Fatalf("bwrapArgs mounted under symlinked /bin: %s", dst)
		}
	}

	assertContainsPair(t, args, "--ro-bind", b.binDir, noBrowserBinDir)
	assertContainsPair(t, args, "--tmpfs", "/opt/google/chrome")
	assertNotContains(t, args, "/opt/brave.com")
	assertContainsPair(t, args, "--tmpfs", "/usr/lib64/firefox")
	assertContainsPair(t, args, "--ro-bind", b.blockerScript, "/usr/bin/xdg-open")
	assertContainsPair(t, args, "--ro-bind", b.blockerScript, "/usr/bin/firefox")
	assertContainsPair(t, args, "--ro-bind", b.blockerScript, "/usr/local/bin/gtk-launch")
	assertContainsPair(t, args, "--ro-bind", b.blockerScript, localBrowser)
	assertContainsPair(t, args, "--ro-bind", b.blockerScript, "/usr/libexec/chromium/chrome")
	assertNotContains(t, args, "/opt/google/chrome/google-chrome")
	assertNotContains(t, args, unmountedHomeBrowser)

	// /usr/bin/gio real-gio bind MUST precede overwriting /usr/bin/gio.
	realGioIdx := findTriple(args, "--ro-bind", "/usr/bin/gio", noBrowserRealGio)
	wrapGioIdx := findTriple(args, "--ro-bind", b.gioWrapperPath, "/usr/bin/gio")
	if realGioIdx < 0 || wrapGioIdx < 0 || realGioIdx >= wrapGioIdx {
		t.Fatalf("expected real-gio bind (%d) before gio wrapper bind (%d) in %v", realGioIdx, wrapGioIdx, args)
	}
}

func TestExternalBrowserBlockNestedRealGio(t *testing.T) {
	b, err := stageExternalBrowserBlock()
	if err != nil {
		t.Fatalf("stageExternalBrowserBlock: %v", err)
	}
	t.Cleanup(b.Cleanup)

	t.Run("already-wrapped regular file reuses real-gio", func(t *testing.T) {
		fakeStats := map[string]fs.FileMode{
			"/usr/bin":       fs.ModeDir | 0o755,
			"/usr/bin/gio":   0o755,
			noBrowserRealGio: 0o755,
		}
		lstatFn := func(path string) (os.FileInfo, error) {
			mode, ok := fakeStats[path]
			if !ok {
				return nil, os.ErrNotExist
			}
			return fakeFileInfo{name: filepath.Base(path), mode: mode}, nil
		}
		args := b.bwrapArgsFor(lstatFn, func(string) (string, error) { return "", os.ErrNotExist })
		realGioIdx := findTriple(args, "--ro-bind", noBrowserRealGio, noBrowserRealGio)
		wrapGioIdx := findTriple(args, "--ro-bind", b.gioWrapperPath, "/usr/bin/gio")
		if realGioIdx < 0 || wrapGioIdx < 0 || realGioIdx >= wrapGioIdx {
			t.Fatalf("expected nested real-gio self-bind (%d) before wrapper bind (%d) in %v", realGioIdx, wrapGioIdx, args)
		}
		if findTriple(args, "--ro-bind", "/usr/bin/gio", noBrowserRealGio) >= 0 {
			t.Fatalf("nested sandbox must not rebind wrapper /usr/bin/gio onto %s: %v", noBrowserRealGio, args)
		}
	})

	t.Run("symlink real-gio falls back to gioTarget", func(t *testing.T) {
		fakeStats := map[string]fs.FileMode{
			"/usr/bin":       fs.ModeDir | 0o755,
			"/usr/bin/gio":   0o755,
			noBrowserRealGio: fs.ModeSymlink | 0o777,
		}
		lstatFn := func(path string) (os.FileInfo, error) {
			mode, ok := fakeStats[path]
			if !ok {
				return nil, os.ErrNotExist
			}
			return fakeFileInfo{name: filepath.Base(path), mode: mode}, nil
		}
		args := b.bwrapArgsFor(lstatFn, func(string) (string, error) { return "", os.ErrNotExist })
		if findTriple(args, "--ro-bind", "/usr/bin/gio", noBrowserRealGio) < 0 {
			t.Fatalf("expected symlinked %s to be ignored in favor of /usr/bin/gio: %v", noBrowserRealGio, args)
		}
	})
}

func TestExternalBrowserBlockRealBwrap(t *testing.T) {
	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap not installed")
	}

	// Probe whether unprivileged user namespaces work in this environment.
	probe := exec.Command(bwrapPath, "--ro-bind", "/usr", "/usr", "--ro-bind-try", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64", "--ro-bind-try", "/bin", "/bin", "--", "/bin/true")
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("unprivileged bwrap unavailable: %v (%s)", err, string(out))
	}

	b, err := stageExternalBrowserBlock()
	if err != nil {
		t.Fatalf("stageExternalBrowserBlock: %v", err)
	}
	t.Cleanup(b.Cleanup)

	baseArgs := []string{
		"--die-with-parent",
		"--unshare-pid",
		"--unshare-net",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
	}
	for _, sysDir := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/opt"} {
		if _, err := os.Lstat(sysDir); err == nil {
			baseArgs = append(baseArgs, "--ro-bind-try", sysDir, sysDir)
		}
	}
	for _, etc := range []string{"/etc/alternatives", "/etc/ld.so.cache", "/etc/passwd", "/etc/group"} {
		baseArgs = append(baseArgs, "--ro-bind-try", etc, etc)
	}
	baseArgs = append(baseArgs, b.bwrapArgs()...)

	env := b.patchEnv([]string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=/tmp",
		"WAYLAND_DISPLAY=wayland-0",
		"DISPLAY=:0",
	})

	runInSandbox := func(argv ...string) (int, string, string) {
		t.Helper()
		fullArgs := append(slices.Clone(baseArgs), "--")
		fullArgs = append(fullArgs, argv...)
		cmd := exec.Command(bwrapPath, fullArgs...)
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				t.Fatalf("run %v: %v", argv, err)
			}
		}
		return code, stdout.String(), stderr.String()
	}

	// 1. xdg-open via PATH
	code, _, stderr := runInSandbox("xdg-open", "https://example.com")
	if code != noBrowserExitCode || !strings.Contains(stderr, noBrowserBlockMsg) {
		t.Fatalf("xdg-open: code=%d stderr=%q", code, stderr)
	}

	// 2. /usr/bin/xdg-open directly
	if _, err := os.Lstat("/usr/bin/xdg-open"); err == nil {
		code, _, stderr = runInSandbox("/usr/bin/xdg-open", "https://example.com")
		if code != noBrowserExitCode || !strings.Contains(stderr, noBrowserBlockMsg) {
			t.Fatalf("/usr/bin/xdg-open: code=%d stderr=%q", code, stderr)
		}
	}

	// 3. gio open and gio launch blocked, gio --version allowed
	if _, err := os.Lstat("/usr/bin/gio"); err == nil {
		code, _, stderr = runInSandbox("gio", "open", "https://example.com")
		if code != noBrowserExitCode || !strings.Contains(stderr, noBrowserBlockMsg) {
			t.Fatalf("gio open: code=%d stderr=%q", code, stderr)
		}
		code, _, stderr = runInSandbox("gio", "launch", "/usr/share/applications/google-chrome.desktop")
		if code != noBrowserExitCode || !strings.Contains(stderr, noBrowserBlockMsg) {
			t.Fatalf("gio launch: code=%d stderr=%q", code, stderr)
		}
		code, _, stderr = runInSandbox("gio", "--version")
		if code != 0 {
			t.Fatalf("gio --version failed: code=%d stderr=%q", code, stderr)
		}
	}

	// 4. Desktop browser binaries fail to run inside sandbox
	for _, argv := range [][]string{
		{"google-chrome", "--version"},
		{"/usr/bin/google-chrome", "--version"},
		{"/opt/google/chrome/chrome", "--version"},
		{"firefox", "--version"},
		{"/usr/bin/firefox", "--version"},
	} {
		code, stdout, stderr := runInSandbox(argv...)
		if code == 0 {
			t.Fatalf("expected %v to be blocked, got exit 0 (stdout=%q stderr=%q)", argv, stdout, stderr)
		}
	}

	// 5. $BROWSER and PLAYWRIGHT_MCP_HEADLESS
	code, stdout, stderr := runInSandbox("sh", "-c", `printf '%s|%s\n' "$BROWSER" "$PLAYWRIGHT_MCP_HEADLESS"`)
	if code != 0 {
		t.Fatalf("env check failed: code=%d stderr=%q", code, stderr)
	}
	wantEnv := noBrowserBinDir + "/xdg-open|true\n"
	if stdout != wantEnv {
		t.Fatalf("env output = %q, want %q", stdout, wantEnv)
	}

	code, _, stderr = runInSandbox("sh", "-c", `"$BROWSER" https://example.com`)
	if code != noBrowserExitCode || !strings.Contains(stderr, noBrowserBlockMsg) {
		t.Fatalf("$BROWSER invocation: code=%d stderr=%q", code, stderr)
	}
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok {
			m[k] = v
		}
	}
	return m
}

func collectBwrapMountTargets(args []string) []string {
	var targets []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--ro-bind", "--ro-bind-try", "--bind", "--bind-try":
			if i+2 < len(args) {
				targets = append(targets, args[i+2])
				i += 2
			}
		case "--tmpfs":
			if i+1 < len(args) {
				targets = append(targets, args[i+1])
				i++
			}
		}
	}
	return targets
}

func assertContainsPair(t *testing.T, args []string, seq ...string) {
	t.Helper()
	for i := 0; i+len(seq) <= len(args); i++ {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return
		}
	}
	t.Fatalf("expected sequence %v in args %v", seq, args)
}

func assertNotContains(t *testing.T, args []string, val string) {
	t.Helper()
	if slices.Contains(args, val) {
		t.Fatalf("did not expect %q in args %v", val, args)
	}
}

func findTriple(args []string, a, b, c string) int {
	for i := 0; i+2 < len(args); i++ {
		if args[i] == a && args[i+1] == b && args[i+2] == c {
			return i
		}
	}
	return -1
}
