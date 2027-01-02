//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	noBrowserMountDir = "/run/herdr-pool-no-browser"
	noBrowserBinDir   = "/run/herdr-pool-no-browser/bin"
	noBrowserRealGio  = "/run/herdr-pool-no-browser/real-gio"
	noBrowserBlockMsg = "herdr-pool: external browsers are disabled in this sandbox; use the built-in Herdr Pool browser instead"
	noBrowserExitCode = 126
)

var blockedBrowserNames = []string{
	// Desktop URL openers
	"xdg-open",
	"sensible-browser",
	"x-www-browser",
	"www-browser",
	"gnome-open",
	"kde-open",
	"kde-open5",
	"kde-open6",
	"exo-open",
	"gtk-launch",
	"kioclient",
	"kioclient5",
	"mimeopen",
	// Desktop browsers
	"google-chrome",
	"google-chrome-stable",
	"google-chrome-beta",
	"google-chrome-unstable",
	"google-chrome-canary",
	"chromium",
	"chromium-browser",
	"chromium-freeworld",
	"ungoogled-chromium",
	"thorium-browser",
	"firefox",
	"firefox-esr",
	"firefox-developer-edition",
	"firefox-nightly",
	"brave",
	"brave-browser",
	"brave-browser-stable",
	"brave-browser-beta",
	"brave-browser-nightly",
	"microsoft-edge",
	"microsoft-edge-stable",
	"microsoft-edge-beta",
	"microsoft-edge-dev",
	"vivaldi",
	"vivaldi-stable",
	"vivaldi-snapshot",
	"opera",
	"opera-beta",
	"opera-developer",
	"epiphany",
	"falkon",
	"midori",
	"qutebrowser",
	"zen",
	"zen-browser",
	"librewolf",
	"waterfox",
	"floorp",
	"tor-browser",
}

var blockedBrowserDirs = []string{
	"/opt/google/chrome",
	"/opt/google/chrome-beta",
	"/opt/google/chrome-unstable",
	"/opt/brave.com",
	"/opt/microsoft/msedge",
	"/opt/microsoft/msedge-beta",
	"/opt/microsoft/msedge-dev",
	"/opt/vivaldi",
	"/opt/opera",
	"/opt/zen",
	"/opt/zen-browser-bin",
	"/opt/waterfox",
	"/opt/Dolphin Anty",
	"/usr/lib64/firefox",
	"/usr/lib/firefox",
	"/usr/lib64/firefox-esr",
	"/usr/lib/firefox-esr",
	"/usr/lib64/firefox-developer-edition",
	"/usr/lib/firefox-developer-edition",
	"/usr/lib64/chromium-browser",
	"/usr/lib/chromium-browser",
	"/usr/lib64/chromium-freeworld",
	"/usr/lib/chromium-freeworld",
	"/usr/lib64/chromium",
	"/usr/lib/chromium",
	"/usr/lib64/librewolf",
	"/usr/lib/librewolf",
	"/usr/lib64/waterfox",
	"/usr/lib/waterfox",
}

var blockedBrowserScript = fmt.Sprintf(`#!/bin/sh
echo %q >&2
exit %d
`, noBrowserBlockMsg, noBrowserExitCode)

var gioWrapperScript = fmt.Sprintf(`#!/bin/sh
after_dd=0
for arg in "$@"; do
	if [ "$after_dd" -eq 1 ]; then
		case "$arg" in
			open|launch)
				echo %q >&2
				exit %d
				;;
		esac
		break
	fi
	case "$arg" in
		--)
			after_dd=1
			;;
		-*)
			continue
			;;
		open|launch)
			echo %q >&2
			exit %d
			;;
		*)
			break
			;;
	esac
done
exec %s "$@"
`, noBrowserBlockMsg, noBrowserExitCode, noBrowserBlockMsg, noBrowserExitCode, noBrowserRealGio)

type externalBrowserBlock struct {
	dir            string
	binDir         string
	blockerScript  string
	gioWrapperPath string
}

// stageExternalBrowserBlock creates blocker scripts in a private host-only temp
// directory outside p.DataDir so even orchestrator sandboxes (which mount
// p.DataDir read-write) cannot tamper with them, and nothing persists in
// session history after Cleanup.
func stageExternalBrowserBlock() (*externalBrowserBlock, error) {
	dir, err := os.MkdirTemp("", "hpb-nobrowser-")
	if err != nil {
		return nil, fmt.Errorf("create external browser block dir: %w", err)
	}
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("create external browser block bin dir: %w", err)
	}

	blockerPath := filepath.Join(binDir, "blocked-browser")
	if err := os.WriteFile(blockerPath, []byte(blockedBrowserScript), 0o755); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("write blocker script: %w", err)
	}

	for _, name := range blockedBrowserNames {
		shimPath := filepath.Join(binDir, name)
		_ = os.Remove(shimPath)
		if err := os.Link(blockerPath, shimPath); err != nil {
			if writeErr := os.WriteFile(shimPath, []byte(blockedBrowserScript), 0o755); writeErr != nil {
				_ = os.RemoveAll(dir)
				return nil, fmt.Errorf("write browser shim %s: %w", name, writeErr)
			}
		}
	}

	gioWrapperPath := filepath.Join(dir, "gio-wrapper")
	if err := os.WriteFile(gioWrapperPath, []byte(gioWrapperScript), 0o755); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("write gio wrapper script: %w", err)
	}

	return &externalBrowserBlock{
		dir:            dir,
		binDir:         binDir,
		blockerScript:  blockerPath,
		gioWrapperPath: gioWrapperPath,
	}, nil
}

func (b *externalBrowserBlock) Cleanup() {
	if b == nil || b.dir == "" {
		return
	}
	_ = os.RemoveAll(b.dir)
}

func (b *externalBrowserBlock) bwrapArgs() []string {
	return b.bwrapArgsFor(os.Lstat, filepath.EvalSymlinks)
}

func (b *externalBrowserBlock) bwrapArgsFor(
	lstatFn func(string) (os.FileInfo, error),
	evalSymlinksFn func(string) (string, error),
) []string {
	if b == nil {
		return nil
	}
	if lstatFn == nil {
		lstatFn = os.Lstat
	}
	if evalSymlinksFn == nil {
		evalSymlinksFn = filepath.EvalSymlinks
	}

	var args []string
	args = append(args, "--ro-bind", b.binDir, noBrowserBinDir)

	var maskedDirs []string
	for _, dir := range blockedBrowserDirs {
		fi, err := lstatFn(dir)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			continue
		}
		if hasSymlinkAncestor(dir, lstatFn) {
			continue
		}
		args = append(args, "--tmpfs", dir)
		maskedDirs = append(maskedDirs, dir)
	}

	homeDir := strings.TrimSpace(os.Getenv("HOME"))
	var localBinDir string
	if homeDir != "" {
		homeDir = filepath.Clean(homeDir)
		localBinDir = filepath.Join(homeDir, ".local", "bin")
	}

	searchDirs := []string{"/usr/bin", "/usr/local/bin"}
	if fi, err := lstatFn("/bin"); err == nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
		searchDirs = append(searchDirs, "/bin")
	}
	if localBinDir != "" {
		if fi, err := lstatFn(localBinDir); err == nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() && !hasSymlinkAncestor(localBinDir, lstatFn) {
			searchDirs = append(searchDirs, localBinDir)
		}
	}

	isHomeUnmounted := func(path string) bool {
		if homeDir == "" {
			return false
		}
		if path != homeDir && !strings.HasPrefix(path, homeDir+string(os.PathSeparator)) {
			return false
		}
		// ~/.local/bin is mounted read-only into every sandbox, so targets there are reachable.
		if localBinDir != "" && strings.HasPrefix(path, localBinDir+string(os.PathSeparator)) {
			return false
		}
		return true
	}

	maskedFiles := make(map[string]bool)
	for _, base := range searchDirs {
		if fi, err := lstatFn(base); err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || hasSymlinkAncestor(base, lstatFn) {
			continue
		}
		for _, name := range blockedBrowserNames {
			path := filepath.Join(base, name)
			fi, err := lstatFn(path)
			if err != nil {
				continue
			}
			if fi.Mode().IsRegular() {
				if isUnderAnyDir(path, maskedDirs) || hasSymlinkAncestor(path, lstatFn) || maskedFiles[path] {
					continue
				}
				args = append(args, "--ro-bind", b.blockerScript, path)
				maskedFiles[path] = true
				continue
			}
			if fi.Mode()&os.ModeSymlink == 0 {
				continue
			}
			resolved, err := evalSymlinksFn(path)
			if err != nil {
				continue
			}
			resolved = filepath.Clean(resolved)
			if !filepath.IsAbs(resolved) || isUnderAnyDir(resolved, maskedDirs) || maskedFiles[resolved] {
				continue
			}
			if isHomeUnmounted(resolved) {
				continue
			}
			if hasSymlinkAncestor(resolved, lstatFn) {
				continue
			}
			rfi, err := lstatFn(resolved)
			if err != nil || !rfi.Mode().IsRegular() {
				continue
			}
			args = append(args, "--ro-bind", b.blockerScript, resolved)
			maskedFiles[resolved] = true
		}
	}

	gioTarget := ""
	for _, cand := range []string{"/usr/bin/gio", "/usr/local/bin/gio"} {
		fi, err := lstatFn(cand)
		if err != nil {
			continue
		}
		if fi.Mode().IsRegular() && !hasSymlinkAncestor(cand, lstatFn) {
			gioTarget = cand
			break
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			resolved, err := evalSymlinksFn(cand)
			if err != nil {
				continue
			}
			resolved = filepath.Clean(resolved)
			if filepath.IsAbs(resolved) && !isHomeUnmounted(resolved) && !hasSymlinkAncestor(resolved, lstatFn) {
				if rfi, err := lstatFn(resolved); err == nil && rfi.Mode().IsRegular() {
					gioTarget = resolved
					break
				}
			}
		}
	}
	if gioTarget != "" {
		realGioSrc := gioTarget
		if fi, err := lstatFn(noBrowserRealGio); err == nil && fi.Mode().IsRegular() && !hasSymlinkAncestor(noBrowserRealGio, lstatFn) {
			realGioSrc = noBrowserRealGio
		}
		args = append(args,
			"--ro-bind", realGioSrc, noBrowserRealGio,
			"--ro-bind", b.gioWrapperPath, gioTarget,
		)
	}

	return args
}

func (b *externalBrowserBlock) patchEnv(envVars []string) []string {
	if b == nil {
		return envVars
	}
	out := make([]string, 0, len(envVars)+3)
	foundPath := false
	foundBrowser := false
	foundHeadless := false

	for _, entry := range envVars {
		switch {
		case strings.HasPrefix(entry, "PATH="):
			foundPath = true
			out = append(out, "PATH="+prependNoBrowserPath(strings.TrimPrefix(entry, "PATH=")))
		case strings.HasPrefix(entry, "BROWSER="):
			foundBrowser = true
			out = append(out, "BROWSER="+filepath.Join(noBrowserBinDir, "xdg-open"))
		case strings.HasPrefix(entry, "PLAYWRIGHT_MCP_HEADLESS="):
			foundHeadless = true
			out = append(out, "PLAYWRIGHT_MCP_HEADLESS=true")
		default:
			out = append(out, entry)
		}
	}

	if !foundPath {
		out = append(out, "PATH="+prependNoBrowserPath(""))
	}
	if !foundBrowser {
		out = append(out, "BROWSER="+filepath.Join(noBrowserBinDir, "xdg-open"))
	}
	if !foundHeadless {
		out = append(out, "PLAYWRIGHT_MCP_HEADLESS=true")
	}
	return out
}

func prependNoBrowserPath(rawPath string) string {
	var parts []string
	for _, p := range strings.Split(rawPath, ":") {
		if p == "" || p == noBrowserBinDir {
			continue
		}
		parts = append(parts, p)
	}
	if len(parts) > 0 && parts[0] == workerBrowserBinDir {
		result := make([]string, 0, len(parts)+1)
		result = append(result, workerBrowserBinDir, noBrowserBinDir)
		result = append(result, parts[1:]...)
		return strings.Join(result, ":")
	}
	result := make([]string, 0, len(parts)+1)
	result = append(result, noBrowserBinDir)
	result = append(result, parts...)
	return strings.Join(result, ":")
}

func isUnderAnyDir(path string, dirs []string) bool {
	clean := filepath.Clean(path)
	for _, d := range dirs {
		cd := filepath.Clean(d)
		if clean == cd || strings.HasPrefix(clean, cd+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func hasSymlinkAncestor(path string, lstatFn func(string) (os.FileInfo, error)) bool {
	cur := filepath.Dir(filepath.Clean(path))
	for cur != "/" && cur != "." {
		fi, err := lstatFn(cur)
		if err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return true
		}
		next := filepath.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	return false
}
