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

func TestExtraMountPathRejectsSensitiveAncestorsAndSymlinks(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		filepath.Join(home, ".local", "share", "herdr-pool", "mcp"),
		filepath.Join(home, ".local", "share", "herdr-pool", "vaults", "acct"),
		filepath.Join(home, ".config", "herdr-pool", "shared-skills"),
		filepath.Join(home, ".cache", "rea"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	aliasToSSH := filepath.Join(root, "alias-ssh")
	if err := os.Symlink(filepath.Join(home, ".ssh"), aliasToSSH); err != nil {
		t.Fatal(err)
	}
	aliasToSafe := filepath.Join(root, "alias-safe")
	if err := os.Symlink(filepath.Join(home, ".cache", "rea"), aliasToSafe); err != nil {
		t.Fatal(err)
	}
	paths := Paths{
		ConfigDir:       filepath.Join(home, ".config", "herdr-pool"),
		DataDir:         filepath.Join(home, ".local", "share", "herdr-pool"),
		VaultsDir:       filepath.Join(home, ".local", "share", "herdr-pool", "vaults"),
		LeasesDir:       filepath.Join(home, ".local", "share", "herdr-pool", "leases"),
		SessionsDir:     filepath.Join(home, ".local", "share", "herdr-pool", "sessions"),
		MCPDir:          filepath.Join(home, ".local", "share", "herdr-pool", "mcp"),
		SharedSkillsDir: filepath.Join(home, ".config", "herdr-pool", "shared-skills"),
	}

	for _, denied := range []string{
		home,
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".ssh", "config"),
		filepath.Join(home, ".ssh", "missing-child"),
		filepath.Join(home, ".config"),
		filepath.Join(home, ".config", "herdr-pool", "accounts.json"),
		filepath.Join(home, ".local"),
		filepath.Join(home, ".local", "share", "herdr-pool", "vaults", "acct"),
		filepath.Join(home, ".local", "share", "herdr-pool", "leases", "x.json"),
		filepath.Join(home, ".local", "share", "herdr-pool", "sessions", "run"),
		filepath.Join(aliasToSSH, "missing"),
		filepath.Join(aliasToSSH, "config"),
	} {
		if isSafeExtraMountPath(home, paths, denied, true) || isSafeExtraMountPath(home, paths, denied, false) {
			t.Errorf("sensitive extra mount path was allowed: %s", denied)
		}
	}
	if !isSafeExtraMountPath(home, paths, filepath.Join(home, ".cache", "rea"), false) {
		t.Error("safe cache path was rejected")
	}
	if !isSafeExtraMountPath(home, paths, filepath.Join(aliasToSafe, "missing"), false) {
		t.Error("safe symlinked path was rejected")
	}
	// Pool-mounted read-only MCP path is redundant and allowed for extraRO only.
	if !isSafeExtraMountPath(home, paths, paths.MCPDir, true) {
		t.Error("Pool-mounted MCP dir must remain allowed for extraRO")
	}
	if isSafeExtraMountPath(home, paths, paths.MCPDir, false) {
		t.Error("Pool-mounted MCP dir must not be writable via extraRW")
	}
	if !isSafeExtraROPath(home, filepath.Join(home, ".local", "share", "herdr-pool", "mcp")) {
		t.Error("default Pool MCP dir must remain allowed for extraRO")
	}
	if isSafeExtraROPath(home, filepath.Join(home, ".local", "share", "herdr-pool", "vaults", "acct")) {
		t.Error("vault path allowed for extraRO")
	}

	ws := filepath.Join(root, "workspace")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	args := buildBwrapArgs(home, paths, WorkspaceResolution{SpaceKey: ws, Cwd: ws}, NetModeHost,
		&SandboxLayout{}, []string{filepath.Join(aliasToSSH, "missing"), filepath.Join(home, ".ssh")},
		[]string{filepath.Join(aliasToSSH, "missing"), filepath.Join(home, ".cache", "rea")},
		[]string{"HOME=" + home}, []string{"/bin/true"})
	joined := strings.Join(args, "\x00")
	if strings.Contains(joined, ".ssh") {
		t.Fatalf("sensitive path reached bwrap args: %v", args)
	}
	if !strings.Contains(joined, "--ro-bind-try\x00"+filepath.Join(home, ".cache", "rea")+"\x00") &&
		!strings.Contains(joined, "--bind\x00"+filepath.Join(home, ".cache", "rea")+"\x00") {
		t.Fatalf("safe extra path missing from bwrap args: %v", args)
	}
}

func TestSyncSandboxFilesUsesUniqueAtomicTemp(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "sandbox.toml")
	target := filepath.Join(root, "target", "config.toml")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("model = \"new\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A stale fixed .tmp symlink must never be followed or overwritten.
	if err := os.Symlink(victim, target+".tmp"); err != nil {
		t.Fatal(err)
	}
	p := Paths{
		ConfigDir: filepath.Join(root, "cfg"),
		LockFile:  filepath.Join(root, "cfg", ".lock"),
	}
	if err := os.MkdirAll(p.ConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	specs := []SyncFileSpec{{
		SandboxPath: src,
		TargetPath:  target,
		Mode:        0o640,
	}}
	syncSandboxFiles(p, specs)
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "model = \"new\"\n" {
		t.Fatalf("target content = %q, err=%v", got, err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("target mode = %v, err=%v", info.Mode(), err)
	}
	if raw, err := os.ReadFile(victim); err != nil || string(raw) != "untouched" {
		t.Fatalf("fixed .tmp symlink victim was modified: %q, %v", raw, err)
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "config.toml" && entry.Name() != "config.toml.tmp" {
			t.Fatalf("unexpected temporary file left behind: %s", entry.Name())
		}
	}
	if specs[0].OrigHash == "" || specs[0].OrigModNano == 0 {
		t.Fatalf("sync did not record source hash/mod: %+v", specs[0])
	}
}
