package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// codexBinaryFixture creates the standalone Codex install layout:
//
//	<home>/.local/bin/codex -> <home>/.codex/packages/standalone/current/bin/codex
//	<home>/.codex/packages/standalone/current -> <home>/.codex/packages/standalone/<version>
//
// and returns the home dir, the bin path and the fully resolved binary path.
func codexBinaryFixture(t *testing.T) (home, binPath, resolved string) {
	t.Helper()
	home = t.TempDir()
	const version = "0.174.0"
	versionBin := filepath.Join(home, ".codex", "packages", "standalone", version, "bin")
	if err := os.MkdirAll(versionBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho CODEX_RAN\n"
	resolved = filepath.Join(versionBin, "codex")
	if err := os.WriteFile(resolved, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(version, filepath.Join(home, ".codex", "packages", "standalone", "current")); err != nil {
		t.Fatal(err)
	}
	binPath = filepath.Join(home, ".local", "bin", "codex")
	if err := os.Symlink(filepath.Join(home, ".codex", "packages", "standalone", "current", "bin", "codex"), binPath); err != nil {
		t.Fatal(err)
	}
	return home, binPath, resolved
}

func TestLaunchBinaryPathResolvesCodexSymlinkChain(t *testing.T) {
	_, binPath, resolved := codexBinaryFixture(t)
	if got := launchBinaryPath(binPath); got != resolved {
		t.Fatalf("launchBinaryPath(%q) = %q, want %q", binPath, got, resolved)
	}
}

func TestCodexResolvedBinaryRunsInsideBwrap(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap unavailable")
	}
	home, binPath, resolved := codexBinaryFixture(t)
	state := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}

	layout := &SandboxLayout{
		Mounts: []SandboxMount{{
			Src: state,
			Dst: filepath.Join(home, ".codex"),
		}},
	}
	layout.Mounts = mountBinaryAndResolvedTarget(layout.Mounts, binPath, home)
	launch := launchBinaryPath(binPath)
	if launch != resolved {
		t.Fatalf("launch path = %q, want %q", launch, resolved)
	}

	args := buildBwrapArgs(
		home,
		Paths{},
		WorkspaceResolution{Cwd: home, SpaceKey: home},
		NetModeHost,
		layout,
		nil,
		nil,
		[]string{"HOME=" + home},
		[]string{launch},
	)
	// A nested test sandbox can have /etc/ld.so.cache bind-mounted from a host
	// file that was since replaced ("//deleted"), which cannot be re-bound.
	// It is unrelated to the Codex symlink chain under test.
	filtered := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--ro-bind-try" && i+2 < len(args) && args[i+1] == "/etc/ld.so.cache" {
			i += 2
			continue
		}
		filtered = append(filtered, args[i])
	}

	cmd := exec.Command("bwrap", filtered...)
	out, err := cmd.CombinedOutput()
	if err != nil && (strings.Contains(string(out), "Operation not permitted") || strings.Contains(string(out), "No permissions to create")) {
		t.Skipf("bwrap blocked by the test environment: %s", out)
	}
	if err != nil {
		t.Fatalf("resolved codex binary did not run inside bwrap: %v\n%s\nargs: %s", err, out, strings.Join(filtered, " "))
	}
	if got := strings.TrimSpace(string(out)); got != "CODEX_RAN" {
		t.Fatalf("unexpected output %q", got)
	}
}
