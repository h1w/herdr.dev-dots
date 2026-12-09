package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func hostUserDir(home, override, fallback string) string {
	if filepath.IsAbs(override) {
		return filepath.Clean(override)
	}
	return filepath.Join(home, fallback)
}

func collectOrchestratorGitAuth(home string, getenv func(string) string) displayClipboardSpec {
	var spec displayClipboardSpec
	add := func(src, dst string, socket bool) bool {
		if !filepath.IsAbs(src) {
			return false
		}
		info, err := os.Stat(src)
		if err != nil || (socket && info.Mode()&os.ModeSocket == 0) || (!socket && !info.Mode().IsRegular()) {
			return false
		}
		spec.Mounts = append(spec.Mounts, SandboxMount{Src: src, Dst: dst, ReadOnly: true})
		return true
	}

	hostConfig := hostUserDir(home, getenv("XDG_CONFIG_HOME"), ".config")
	sandboxConfig := filepath.Join(home, ".config")
	hostGH := hostUserDir(hostConfig, getenv("GH_CONFIG_DIR"), "gh")
	for _, file := range []string{"config.yml", "hosts.yml"} {
		add(filepath.Join(hostGH, file), filepath.Join(sandboxConfig, "gh", file), false)
	}
	for _, file := range []string{"config", "ignore", "attributes", "credentials"} {
		if hostConfig != sandboxConfig || file == "credentials" {
			add(filepath.Join(hostConfig, "git", file), filepath.Join(sandboxConfig, "git", file), false)
		}
	}
	store := filepath.Join(home, ".git-credentials")
	add(store, store, false)
	cache := filepath.Join(hostUserDir(home, getenv("XDG_CACHE_HOME"), ".cache"), "git", "credential", "socket")
	add(cache, filepath.Join(home, ".cache", "git", "credential", "socket"), true)
	legacyCache := filepath.Join(home, ".git-credential-cache", "socket")
	add(legacyCache, legacyCache, true)

	if sock := getenv("SSH_AUTH_SOCK"); add(sock, "/run/herdr-pool/ssh-agent.sock", true) {
		spec.Env = append(spec.Env, "SSH_AUTH_SOCK=/run/herdr-pool/ssh-agent.sock")
	}
	sshDir := filepath.Join(home, ".ssh")
	entries, _ := os.ReadDir(sshDir)
	for _, entry := range entries {
		name := entry.Name()
		if name == "config" || name == "known_hosts" || name == "known_hosts2" || strings.HasSuffix(name, ".pub") {
			file := filepath.Join(sshDir, name)
			add(file, file, false)
		}
	}
	if host := getenv("GH_HOST"); host != "" {
		spec.Env = append(spec.Env, "GH_HOST="+host)
	}
	return spec
}

var ghTokenVars = []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

func orchestratorGHTokens(getenv func(string) string, hostToken func() string) []string {
	var env []string
	githubToken := false
	for _, key := range ghTokenVars {
		if token := getenv(key); token != "" {
			env = append(env, key+"="+token)
			githubToken = githubToken || key == "GH_TOKEN" || key == "GITHUB_TOKEN"
		}
	}
	if !githubToken {
		if token := hostToken(); token != "" {
			env = append(env, "GH_TOKEN="+token)
		}
	}
	return env
}

func hostGitHubToken() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Resolve the active account before entering the sandbox, including tokens
	// backed by the host keyring, without exposing D-Bus or logging token output.
	out, err := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com").Output()
	if err != nil || strings.ContainsRune(string(out), 0) {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// privateBwrapEnv writes NUL-separated bwrap arguments, never shell source.
// The launcher opens then unlinks the 0600 file before execing bwrap. Using a
// launcher inside pasta also works with versions that close inherited FDs.
func privateBwrapEnv(env []string) (string, error) {
	if len(env) == 0 {
		return "", nil
	}
	f, err := os.CreateTemp("", "herdr-pool-private-env-*")
	if err != nil {
		return "", err
	}
	var args strings.Builder
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			args.WriteString("--setenv\x00" + key + "\x00" + value + "\x00")
		}
	}
	_, writeErr := f.WriteString(args.String())
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(f.Name())
		if writeErr != nil {
			return "", writeErr
		}
		return "", closeErr
	}
	return f.Name(), nil
}

func bwrapLauncher(privateEnv string, args []string) []string {
	if privateEnv == "" {
		return append([]string{"bwrap"}, args...)
	}
	const script = `exec 3<"$1" || exit 1
rm -- "$1" || exit 1
shift
exec bwrap "$@"`
	return append([]string{"/bin/sh", "-c", script, "herdr-pool-private-env", privateEnv}, args...)
}

func withoutGHTokens(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		keep := true
		for _, secret := range ghTokenVars {
			if key == secret {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, entry)
		}
	}
	return out
}
