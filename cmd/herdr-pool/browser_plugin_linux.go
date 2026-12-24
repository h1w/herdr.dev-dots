//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const browserPluginOutputLimit = 1 << 20

type browserPlugin struct {
	dir string
	exe string
	env []string
}

type browserPluginPaths struct {
	plugin string
	exe    string
	chrome string
	state  string
}

func browserPaths(home string) browserPluginPaths {
	root := filepath.Join(home, ".local", "share", "herdr-pool-browser")
	return browserPluginPaths{
		plugin: filepath.Join(root, "plugin"),
		exe:    filepath.Join(root, "plugin", "target", "release", "herdr-web-browser"),
		chrome: filepath.Join(root, "runtime", "chrome-for-testing", "chrome-linux64", "chrome"),
		state:  filepath.Join(home, ".local", "state", "herdr-pool-browser"),
	}
}

func browserInstalled() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	paths := browserPaths(home)
	return isExecutableRegularFile(paths.exe) && isExecutableRegularFile(paths.chrome)
}

func isExecutableRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0
}

func prepareBrowserPlugin(home, spaceID string) (browserPlugin, error) {
	if !filepath.IsAbs(home) || strings.TrimSpace(spaceID) == "" {
		return browserPlugin{}, errors.New("browser plugin setup requires an absolute home and a Space ID")
	}
	return prepareBrowserPluginByKey(home, spaceID)
}

func prepareBrowserPluginForSession(home string, m SessionMeta) (browserPlugin, error) {
	if !filepath.IsAbs(home) || strings.TrimSpace(m.SpaceID) == "" {
		return browserPlugin{}, errors.New("browser plugin setup requires an absolute home and a Space ID")
	}
	if m.Orchestrator {
		return prepareBrowserPluginByKey(home, m.SpaceID)
	}
	if strings.TrimSpace(m.Profile) == "" {
		return browserPlugin{}, errors.New("browser plugin setup for a worker requires a profile ID")
	}
	return prepareBrowserPluginByKey(home, "profile\x00"+m.SpaceID+"\x00"+m.Profile)
}

func browserStateDirForSession(home string, m SessionMeta) (string, bool) {
	if !filepath.IsAbs(home) || strings.TrimSpace(m.SpaceID) == "" {
		return "", false
	}
	var key string
	if m.Orchestrator {
		key = m.SpaceID
	} else {
		if strings.TrimSpace(m.Profile) == "" {
			return "", false
		}
		key = "profile\x00" + m.SpaceID + "\x00" + m.Profile
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(browserPaths(home).state, hex.EncodeToString(sum[:8])), true
}

func prepareBrowserPluginByKey(home, key string) (browserPlugin, error) {
	paths := browserPaths(home)
	sum := sha256.Sum256([]byte(key))
	dir := filepath.Join(paths.state, hex.EncodeToString(sum[:8]))
	configDir := filepath.Join(dir, "config")
	if len(filepath.Join(dir, "cdp.sock")) > 107 {
		return browserPlugin{}, errors.New("browser plugin state path is too long for its Unix socket")
	}

	binDir := filepath.Join(dir, "bin")
	for _, path := range []string{paths.state, dir, configDir, binDir} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return browserPlugin{}, errors.New("browser plugin private state is unavailable")
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return browserPlugin{}, errors.New("browser plugin private state directory is unsafe")
		}
		if err := os.Chmod(path, 0700); err != nil {
			return browserPlugin{}, errors.New("browser plugin private state is unavailable")
		}
	}
	config, err := toml.Marshal(map[string]any{
		"control":        "pipe",
		"chrome_path":    paths.chrome,
		"install_agents": false,
		"stop_when_idle": true,
		"home_page":      "about:blank",
	})
	if err != nil || writeFileIfChanged(filepath.Join(configDir, "config.toml"), config, 0600) != nil ||
		writeFileIfChanged(filepath.Join(binDir, "hc"), []byte(browserCoreAdapter), 0700) != nil ||
		writeFileIfChanged(filepath.Join(binDir, "herdr-app"), []byte(browserAppAdapter), 0700) != nil {
		return browserPlugin{}, errors.New("browser plugin configuration is unavailable")
	}
	return browserPlugin{
		dir: dir,
		exe: paths.exe,
		env: []string{
			"HERDR_PLUGIN_ROOT=" + paths.plugin,
			"HERDR_PLUGIN_CONFIG_DIR=" + configDir,
			"HERDR_PLUGIN_STATE_DIR=" + dir,
		},
	}, nil
}

func (b browserPlugin) run(ctx context.Context, owner string, args ...string) ([]byte, error) {
	return b.runWithInput(ctx, owner, nil, args...)
}

func (b browserPlugin) runWithInput(ctx context.Context, owner string, stdin []byte, args ...string) ([]byte, error) {
	if b.exe == "" || owner == "" {
		return nil, errors.New("browser command is not configured")
	}
	cmd := exec.CommandContext(ctx, b.exe, append([]string{"--owner", owner}, args...)...)
	cmd.Dir = b.dir
	cmd.Env = b.environment(owner, "")
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var output boundedBuffer
	cmd.Stdout, cmd.Stderr = &output, io.Discard
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("browser command was canceled")
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			hint := "Check the visible browser pane."
			if len(args) > 0 {
				switch args[0] {
				case "click", "type":
					hint = "Run herdr-pool browser snapshot again and use a current control ID or CSS selector."
				case "wait":
					hint = "Check that the selector is visible in the current page."
				case "back", "forward":
					hint = "Check the current page and navigation history."
				}
			}
			return nil, fmt.Errorf("browser plugin action failed with exit code %d. %s", exitErr.ExitCode(), hint)
		}
		return nil, errors.New("browser plugin action could not start. Check that the browser is installed")
	}
	if output.overflow {
		return nil, errors.New("browser command output exceeded the limit")
	}
	return bytes.TrimSpace(output.Bytes()), nil
}

func browserPluginEnvironment(inherited, explicit []string) []string {
	env := make([]string, 0, len(inherited)+len(explicit))
	for _, item := range inherited {
		key, _, ok := strings.Cut(item, "=")
		if ok && (strings.HasPrefix(key, "HERDR_PLUGIN_") || strings.HasPrefix(key, "POOL_BROWSER_") || key == "HERDR_PANE_ID" || key == "HERDR_BIN_PATH") {
			continue
		}
		env = append(env, item)
	}
	return append(env, explicit...)
}

type boundedBuffer struct {
	buffer   bytes.Buffer
	overflow bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := browserPluginOutputLimit - b.buffer.Len()
	_, _ = b.buffer.Write(p[:min(n, remaining)])
	if len(p) > remaining {
		b.overflow = true
	}
	return n, nil
}

func (b *boundedBuffer) Bytes() []byte { return b.buffer.Bytes() }
func (b *boundedBuffer) Len() int      { return b.buffer.Len() }

func writeFileIfChanged(path string, contents []byte, mode os.FileMode) error {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("browser configuration must be a regular file")
		}
		if info.Size() == int64(len(contents)) && info.Mode().Perm() == mode {
			if data, err := os.ReadFile(path); err == nil && bytes.Equal(data, contents) {
				return nil
			}
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".browser-config-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(contents); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
