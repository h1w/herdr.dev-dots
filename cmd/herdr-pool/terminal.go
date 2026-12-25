package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// SystemTerminalInfo describes the detected OS default terminal and installed alternatives.
type SystemTerminalInfo struct {
	Default   string   `json:"default"`
	Available []string `json:"available"`
}

var knownTerminalCandidates = []string{
	"ptyxis",
	"kgx",
	"gnome-terminal",
	"konsole",
	"xfce4-terminal",
	"ghostty",
	"kitty",
	"alacritty",
	"wezterm",
	"foot",
	"xterm",
}

// normalizeDefaultTerminal trims a default-terminal setting, clears reset/default sentinels to "",
// and rejects control characters, NUL bytes, and newlines.
func normalizeDefaultTerminal(raw string) (string, error) {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("default terminal contains invalid control character")
		}
	}
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "", "default", "os", "os_default", "reset", "none":
		return "", nil
	default:
		return trimmed, nil
	}
}

// splitTerminalSpec splits a terminal command specification into tokens, honoring simple
// single/double quotes and backslash escapes.
func splitTerminalSpec(spec string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inToken := false
	var quote rune
	escaped := false

	for _, r := range strings.TrimSpace(spec) {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			inToken = true
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			inToken = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			inToken = true
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			inToken = true
			continue
		}
		if r == ' ' || r == '\t' {
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteRune(r)
		inToken = true
	}
	if escaped {
		return nil, errors.New("terminal command ends with dangling escape")
	}
	if quote != 0 {
		return nil, errors.New("terminal command has unclosed quote")
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

// detectInstalledTerminals returns known terminal emulators available on PATH.
func detectInstalledTerminals(lookPath func(string) (string, error)) []string {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	out := make([]string, 0, len(knownTerminalCandidates))
	for _, cand := range knownTerminalCandidates {
		if p, err := lookPath(cand); err == nil && strings.TrimSpace(p) != "" {
			out = append(out, cand)
		}
	}
	return out
}

func firstInstalledToken(spec string, lookPath func(string) (string, error)) string {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return ""
	}
	parts, err := splitTerminalSpec(trimmed)
	if err != nil || len(parts) == 0 {
		return ""
	}
	if p, err := lookPath(parts[0]); err == nil && strings.TrimSpace(p) != "" {
		return trimmed
	}
	return ""
}

// detectSystemDefaultTerminal resolves the OS default terminal emulator, verifying via lookPath
// that the chosen executable is actually installed.
func detectSystemDefaultTerminal(
	lookPath func(string) (string, error),
	getenv func(string) string,
	runCmd func(name string, args ...string) ([]byte, error),
) string {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if runCmd == nil {
		runCmd = func(name string, args ...string) ([]byte, error) {
			return exec.Command(name, args...).Output()
		}
	}

	if envTerm := firstInstalledToken(getenv("TERMINAL"), lookPath); envTerm != "" {
		return envTerm
	}
	if p, err := lookPath("xdg-terminal-exec"); err == nil && strings.TrimSpace(p) != "" {
		return "xdg-terminal-exec"
	}
	if out, err := runCmd("gsettings", "get", "org.gnome.desktop.default-applications.terminal", "exec"); err == nil {
		gTerm := strings.TrimSpace(string(out))
		gTerm = strings.Trim(gTerm, "'\"")
		if resolved := firstInstalledToken(gTerm, lookPath); resolved != "" {
			return resolved
		}
	}
	if p, err := lookPath("x-terminal-emulator"); err == nil && strings.TrimSpace(p) != "" {
		return "x-terminal-emulator"
	}
	if installed := detectInstalledTerminals(lookPath); len(installed) > 0 {
		return installed[0]
	}
	return ""
}

func detectSystemTerminalInfo() SystemTerminalInfo {
	runCmd := func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).Output()
	}
	return SystemTerminalInfo{
		Default:   detectSystemDefaultTerminal(exec.LookPath, os.Getenv, runCmd),
		Available: detectInstalledTerminals(exec.LookPath),
	}
}

// buildTerminalLaunchCmd constructs the executable path and CLI arguments to launch an external
// terminal emulator in cwd with an optional title and command argv.
func buildTerminalLaunchCmd(termSpec, cwd, title string, argv []string) (string, []string, error) {
	return buildTerminalLaunchCmdWithLookPath(termSpec, cwd, title, argv, exec.LookPath)
}

func buildTerminalLaunchCmdWithLookPath(
	termSpec, cwd, title string,
	argv []string,
	lookPath func(string) (string, error),
) (string, []string, error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	cleaned, err := normalizeDefaultTerminal(termSpec)
	if err != nil {
		return "", nil, err
	}
	if cleaned == "" {
		return "", nil, errors.New("no terminal emulator configured or detected")
	}
	parts, err := splitTerminalSpec(cleaned)
	if err != nil || len(parts) == 0 {
		if err != nil {
			return "", nil, err
		}
		return "", nil, errors.New("no terminal emulator specified")
	}
	bin, err := lookPath(parts[0])
	if err != nil || strings.TrimSpace(bin) == "" {
		return "", nil, fmt.Errorf("terminal executable %q not found", parts[0])
	}

	args := append([]string(nil), parts[1:]...)
	base := strings.ToLower(filepath.Base(parts[0]))
	cwd = strings.TrimSpace(cwd)
	title = strings.TrimSpace(title)

	switch base {
	case "kitty":
		if cwd != "" {
			args = append(args, "--directory", cwd)
		}
		if title != "" {
			args = append(args, "--title", title)
		}
		if len(argv) > 0 {
			args = append(args, "--")
			args = append(args, argv...)
		}
	case "alacritty":
		if cwd != "" {
			args = append(args, "--working-directory", cwd)
		}
		if title != "" {
			args = append(args, "--title", title)
		}
		if len(argv) > 0 {
			args = append(args, "-e")
			args = append(args, argv...)
		}
	case "ghostty":
		if cwd != "" {
			args = append(args, "--working-directory="+cwd)
		}
		if title != "" {
			args = append(args, "--title="+title)
		}
		if len(argv) > 0 {
			args = append(args, "-e")
			args = append(args, argv...)
		}
	case "ptyxis":
		args = append(args, "--new-window")
		if cwd != "" {
			args = append(args, "--working-directory="+cwd)
		}
		if title != "" {
			args = append(args, "--title="+title)
		}
		if len(argv) > 0 {
			args = append(args, "--")
			args = append(args, argv...)
		}
	case "gnome-terminal", "kgx":
		if cwd != "" {
			args = append(args, "--working-directory="+cwd)
		}
		if title != "" {
			args = append(args, "--title="+title)
		}
		if len(argv) > 0 {
			args = append(args, "--")
			args = append(args, argv...)
		}
	case "konsole":
		if cwd != "" {
			args = append(args, "--workdir", cwd)
		}
		if title != "" {
			args = append(args, "-p", "tabtitle="+title)
		}
		if len(argv) > 0 {
			args = append(args, "-e")
			args = append(args, argv...)
		}
	case "xfce4-terminal":
		if cwd != "" {
			args = append(args, "--working-directory="+cwd)
		}
		if title != "" {
			args = append(args, "--title="+title)
		}
		if len(argv) > 0 {
			args = append(args, "-x")
			args = append(args, argv...)
		}
	case "wezterm":
		args = append(args, "start")
		if cwd != "" {
			args = append(args, "--cwd", cwd)
		}
		if len(argv) > 0 {
			args = append(args, "--")
			args = append(args, argv...)
		}
	case "foot":
		if cwd != "" {
			args = append(args, "-D", cwd)
		}
		if title != "" {
			args = append(args, "-T", title)
		}
		if len(argv) > 0 {
			args = append(args, argv...)
		}
	case "xterm":
		if title != "" {
			args = append(args, "-title", title)
		}
		if len(argv) > 0 {
			args = append(args, "-e")
			args = append(args, argv...)
		}
	default:
		if len(argv) > 0 {
			args = append(args, "-e")
			args = append(args, argv...)
		}
	}

	return bin, args, nil
}

// cmdOpenTerminal launches a detached external terminal window using --terminal,
// the configured GlobalDefaults.DefaultTerminal, or the detected OS default.
func cmdOpenTerminal(p Paths, args []string) {
	fs := flag.NewFlagSet("open-terminal", flag.ExitOnError)
	cwdFlag := fs.String("cwd", "", "working directory for the terminal")
	titleFlag := fs.String("title", "", "window title for the terminal")
	termFlag := fs.String("terminal", "", "override terminal emulator command")
	_ = fs.Parse(args)
	argv := fs.Args()

	termSpec := ""
	if raw := strings.TrimSpace(*termFlag); raw != "" {
		norm, err := normalizeDefaultTerminal(raw)
		if err != nil {
			fatal("%v", err)
		}
		termSpec = norm
	}
	if termSpec == "" {
		if reg, err := loadRegistry(p); err == nil {
			if norm, err := normalizeDefaultTerminal(reg.Defaults.DefaultTerminal); err == nil {
				termSpec = norm
			}
		}
	}
	if termSpec == "" {
		termSpec = detectSystemTerminalInfo().Default
	}

	cwd := strings.TrimSpace(*cwdFlag)
	bin, launchArgs, err := buildTerminalLaunchCmd(termSpec, cwd, *titleFlag, argv)
	if err != nil {
		fatal("%v", err)
	}

	cmd := exec.Command(bin, launchArgs...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		fatal("launch terminal %q: %v", termSpec, err)
	}
	_ = cmd.Process.Release()

	printJSON(map[string]any{
		"launched": true,
		"terminal": termSpec,
		"bin":      bin,
	})
}
