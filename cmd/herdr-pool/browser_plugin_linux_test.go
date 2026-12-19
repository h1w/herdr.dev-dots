//go:build linux

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

func TestPrepareBrowserPluginCreatesPrivatePerSpaceConfig(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "bp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	a, err := prepareBrowserPlugin(home, "space one")
	if err != nil {
		t.Fatal(err)
	}
	b, err := prepareBrowserPlugin(home, "space two")
	if err != nil {
		t.Fatal(err)
	}
	if a.dir == b.dir || len(filepath.Base(a.dir)) != 16 {
		t.Fatalf("expected isolated short state directories, got %q and %q", a.dir, b.dir)
	}
	if !filepath.IsAbs(a.exe) || !strings.HasSuffix(a.exe, "/plugin/target/release/herdr-web-browser") {
		t.Fatalf("unexpected plugin executable: %q", a.exe)
	}
	if !reflect.DeepEqual(a.env, []string{
		"HERDR_PLUGIN_ROOT=" + filepath.Join(home, ".local/share/herdr-pool-browser/plugin"),
		"HERDR_PLUGIN_CONFIG_DIR=" + filepath.Join(a.dir, "config"),
		"HERDR_PLUGIN_STATE_DIR=" + a.dir,
	}) {
		t.Fatalf("unexpected plugin environment: %#v", a.env)
	}
	configPath := filepath.Join(a.dir, "config", "config.toml")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal(config, &parsed); err != nil {
		t.Fatalf("config is invalid TOML: %v", err)
	}
	for key, expected := range map[string]any{"control": "pipe", "install_agents": false, "home_page": "about:blank", "stop_when_idle": true} {
		if parsed[key] != expected {
			t.Errorf("config %s = %#v, want %#v", key, parsed[key], expected)
		}
	}
	if parsed["chrome_path"] != filepath.Join(home, ".local/share/herdr-pool-browser/runtime/chrome-for-testing/chrome-linux64/chrome") {
		t.Fatalf("chrome_path = %#v", parsed["chrome_path"])
	}
	before, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepareBrowserPlugin(home, "space one"); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("identical config was rewritten")
	}
}

func TestPrepareBrowserPluginRejectsLongAndSymlinkPaths(t *testing.T) {
	longHome := filepath.Join("/tmp", strings.Repeat("x", 90))
	if _, err := prepareBrowserPlugin(longHome, "space"); err == nil || !strings.Contains(err.Error(), "socket") {
		t.Fatalf("expected socket path error, got %v", err)
	}

	home, err := os.MkdirTemp("/tmp", "bp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	paths := browserPaths(home)
	sum := sha256.Sum256([]byte("space"))
	dir := filepath.Join(paths.state, hex.EncodeToString(sum[:8]))
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.Chmod(target, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareBrowserPlugin(home, "space"); err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("expected state symlink rejection, got %v", err)
	}
	if mode, err := os.Stat(target); err != nil || mode.Mode().Perm() != 0755 {
		t.Fatalf("symlink target permissions changed: mode=%v err=%v", mode, err)
	}
}

func TestPrepareBrowserPluginRejectsConfigSymlinks(t *testing.T) {
	for _, kind := range []string{"directory", "file"} {
		t.Run(kind, func(t *testing.T) {
			home, err := os.MkdirTemp("/tmp", "bp-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(home) })
			paths := browserPaths(home)
			sum := sha256.Sum256([]byte("space"))
			dir := filepath.Join(paths.state, hex.EncodeToString(sum[:8]))
			configDir := filepath.Join(dir, "config")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			target := t.TempDir()
			if kind == "directory" {
				if err := os.Symlink(target, configDir); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(configDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(target, "private.toml"), filepath.Join(configDir, "config.toml")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := prepareBrowserPlugin(home, "space"); err == nil {
				t.Fatal("expected symlink rejection")
			}
		})
	}
}

func TestBrowserInstalledRequiresBothExecutables(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "bp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("HOME", home)
	paths := browserPaths(home)
	if browserInstalled() {
		t.Fatal("unexpected installed browser")
	}
	for _, path := range []string{paths.exe, paths.chrome} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if !browserInstalled() {
		t.Fatal("expected browser install to be detected")
	}
	if err := os.Chmod(paths.chrome, 0600); err != nil {
		t.Fatal(err)
	}
	if browserInstalled() {
		t.Fatal("non-executable Chrome should not be installed")
	}
}

func TestBrowserPluginRunUsesArgvAndBoundsOutput(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "fake-plugin")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\"; printf '%s' \"$HERDR_PLUGIN_STATE_DIR\"; printf '%s' \"$HERDR_PLUGIN_CLICKED_URL\""
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	b := browserPlugin{exe: exe, env: []string{"HERDR_PLUGIN_STATE_DIR=/private/state"}}
	t.Setenv("HERDR_PLUGIN_CLICKED_URL", "inherited-private-url")
	out, err := b.run(context.Background(), "t7", "open", "https://example.test/a b")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(out), "--owner\nt7\nopen\nhttps://example.test/a b\n/private/state"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}

	var bounded boundedBuffer
	written, err := io.Copy(&bounded, strings.NewReader(strings.Repeat("x", browserPluginOutputLimit+1)))
	if err != nil || written != browserPluginOutputLimit+1 || bounded.Len() != browserPluginOutputLimit || !bounded.overflow {
		t.Fatalf("bounded output write = (%d, %v), len=%d overflow=%v", written, err, bounded.Len(), bounded.overflow)
	}
}

func TestBrowserPluginRunDoesNotEchoArgumentsOrPaths(t *testing.T) {
	b := browserPlugin{exe: filepath.Join(t.TempDir(), "missing-private-executable")}
	_, err := b.run(context.Background(), "private-owner", "type", "private-form-value")
	if err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("expected generic actionable error, got %v", err)
	}
}

func TestBrowserPluginRunReturnsContextualFailureWithoutOutput(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "fake-plugin")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s' private-form-value; exit 7"), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := (browserPlugin{exe: exe}).run(context.Background(), "owner", "open", "private-url")
	if err == nil || !strings.Contains(err.Error(), "browser plugin action failed") || !strings.Contains(err.Error(), "exit code 7") || strings.Contains(err.Error(), "private") {
		t.Fatalf("unexpected plugin failure: %v", err)
	}
}

func TestBrowserPluginEnvironmentDropsInheritedPluginVariables(t *testing.T) {
	got := browserPluginEnvironment([]string{"PATH=/bin", "HOME=/host", "HERDR_PLUGIN_CLICKED_URL=https://private", "HERDR_OTHER=x"}, []string{"HERDR_PLUGIN_ROOT=/plugin"})
	want := []string{"PATH=/bin", "HOME=/host", "HERDR_OTHER=x", "HERDR_PLUGIN_ROOT=/plugin"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("environment = %#v, want %#v", got, want)
	}
}
