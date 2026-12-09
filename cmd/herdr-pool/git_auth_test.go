package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOrchestratorGitAuthIsolation(t *testing.T) {
	root := t.TempDir()
	home, gh, xdg := filepath.Join(root, "home"), filepath.Join(root, "gh"), filepath.Join(root, "xdg")
	for _, file := range []string{
		filepath.Join(home, ".ssh", "known_hosts"), filepath.Join(home, ".ssh", "id_ed25519"),
		filepath.Join(home, ".ssh", "id_ed25519.pub"), filepath.Join(home, ".git-credentials"),
		filepath.Join(home, ".config", "git", "credentials"), filepath.Join(xdg, "git", "credentials"),
		filepath.Join(gh, "hosts.yml"), filepath.Join(gh, "other-secret"),
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sock := filepath.Join(root, "ssh.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	env := map[string]string{"SSH_AUTH_SOCK": sock, "GH_CONFIG_DIR": gh, "XDG_CONFIG_HOME": xdg}
	auth := collectOrchestratorGitAuth(home, func(k string) string { return env[k] })
	ws := WorkspaceResolution{Cwd: home}
	orch := strings.Join(buildBwrapArgs(home, Paths{}, ws, NetModeHost,
		&SandboxLayout{Mounts: auth.Mounts, IsOrchestrator: true}, nil, nil, auth.Env, []string{"/bin/true"}), " ")
	worker := strings.Join(buildBwrapArgs(home, Paths{}, ws, NetModeHost,
		&SandboxLayout{}, nil, nil, nil, []string{"/bin/true"}), " ")
	for _, name := range []string{"known_hosts", "id_ed25519.pub", "hosts.yml", ".git-credentials", "git/credentials", sock, "SSH_AUTH_SOCK"} {
		if !strings.Contains(orch, name) || strings.Contains(worker, name) {
			t.Errorf("%s must only be available to the orchestrator", name)
		}
	}
	for _, name := range []string{filepath.Join(home, ".ssh", "id_ed25519") + " ", "other-secret"} {
		if strings.Contains(orch, name) {
			t.Errorf("orchestrator exposed %s", name)
		}
	}
}

func TestPrivateGitHubTokenReachesBwrap(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap unavailable")
	}
	root := t.TempDir()
	const token = "fixture-secret"
	tokens := orchestratorGHTokens(func(string) string { return "" }, func() string { return token })
	path, err := privateBwrapEnv(tokens)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	home := filepath.Join(root, "home")
	workspace := filepath.Join(home, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.https://github.com.helper",
		"GIT_CONFIG_VALUE_0=!gh auth git-credential"}
	script := `test -n "$GH_TOKEN" || exit 91
if command -v git >/dev/null && command -v gh >/dev/null; then
    result=$(printf 'protocol=https\nhost=github.com\n\n' | git credential fill) || exit 92
    printf '%s\n' "$result" | grep -Fxq "password=$GH_TOKEN" || exit 93
fi`
	args := buildBwrapArgs(home, Paths{}, WorkspaceResolution{Cwd: workspace, SpaceKey: workspace}, NetModeHost,
		&SandboxLayout{IsOrchestrator: true, PrivateEnvFD: true}, nil, nil, env, []string{"/usr/bin/sh", "-c", script})
	launcher := bwrapLauncher(path, args)
	if strings.Contains(strings.Join(launcher, "\n"), token) {
		t.Fatal("token leaked into launcher arguments")
	}
	cmd := exec.Command(launcher[0], launcher[1:]...)
	cmd.Env = withoutGHTokens(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil && (strings.Contains(string(out), "Operation not permitted") || strings.Contains(string(out), "No permissions to create")) {
		t.Skipf("bwrap blocked by the test environment: %s", out)
	}
	if err != nil {
		t.Fatalf("private GitHub credential did not work: %v\n%s\n%q", err, out, args)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("private argument file was not removed: %v", err)
	}
}
