package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestNormalizeDefaultTerminal(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"   ", "", false},
		{"default", "", false},
		{"DEFAULT", "", false},
		{"os", "", false},
		{"os_default", "", false},
		{"reset", "", false},
		{"none", "", false},
		{"  ghostty  ", "ghostty", false},
		{"alacritty --config-file /tmp/a.toml", "alacritty --config-file /tmp/a.toml", false},
		{"ghostty\nrm -rf /", "", true},
		{"kitty\x00", "", true},
		{"xterm\t", "", true},
		{"xterm\r", "", true},
		{"xterm\x7f", "", true},
	}

	for _, tc := range cases {
		got, err := normalizeDefaultTerminal(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("normalizeDefaultTerminal(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeDefaultTerminal(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestGlobalDefaultsDefaultTerminalNormalization(t *testing.T) {
	d := defaultGlobalDefaults()
	d.DefaultTerminal = "  kitty  "
	norm := normalizeGlobalDefaults(d, nil)
	if norm.DefaultTerminal != "kitty" {
		t.Fatalf("normalizeGlobalDefaults = %q, want kitty", norm.DefaultTerminal)
	}
	pub := sanitizeGlobalDefaultsForPublic(norm)
	if pub.DefaultTerminal != "kitty" {
		t.Fatalf("sanitizeGlobalDefaultsForPublic = %q, want kitty", pub.DefaultTerminal)
	}

	d.DefaultTerminal = "reset"
	if got := normalizeGlobalDefaults(d, nil).DefaultTerminal; got != "" {
		t.Fatalf("expected reset sentinel to clear, got %q", got)
	}

	d.DefaultTerminal = "bad\nterminal"
	if got := normalizeGlobalDefaults(d, nil).DefaultTerminal; got != "" {
		t.Fatalf("expected control char value to be cleared, got %q", got)
	}
}

func TestConfigSetDefaultTerminalPersistence(t *testing.T) {
	dir := t.TempDir()
	p := Paths{
		ConfigDir:            dir,
		RegistryFile:         filepath.Join(dir, "accounts.json"),
		LockFile:             filepath.Join(dir, ".lock"),
		HarnessesDir:         filepath.Join(dir, "harnesses"),
		OrchestratorsDir:     filepath.Join(dir, "orchestrators"),
		OrchestratorSkillDir: filepath.Join(dir, "orchestrator-skill"),
		SharedSkillsDir:      filepath.Join(dir, "shared-skills"),
		DataDir:              filepath.Join(dir, "data"),
		VaultsDir:            filepath.Join(dir, "data", "vaults"),
		MCPDir:               filepath.Join(dir, "data", "mcp"),
		LeasesDir:            filepath.Join(dir, "data", "leases"),
		SessionsDir:          filepath.Join(dir, "data", "sessions"),
	}
	for _, d := range []string{p.ConfigDir, p.HarnessesDir, p.OrchestratorsDir, p.SharedSkillsDir, p.DataDir, p.VaultsDir, p.MCPDir, p.LeasesDir, p.SessionsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Capture stdout to avoid noisy JSON during test runs.
	origStdout := os.Stdout
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = devNull
	defer func() {
		os.Stdout = origStdout
		_ = devNull.Close()
	}()

	cmdConfigSet(p, []string{"--default-terminal=ghostty"})
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Defaults.DefaultTerminal != "ghostty" {
		t.Fatalf("after set: DefaultTerminal=%q, want ghostty", reg.Defaults.DefaultTerminal)
	}

	cmdConfigSet(p, []string{"--default-terminal=default"})
	reg, err = loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Defaults.DefaultTerminal != "" {
		t.Fatalf("after default reset: DefaultTerminal=%q, want empty", reg.Defaults.DefaultTerminal)
	}

	cmdConfigSet(p, []string{"--default-terminal=alacritty"})
	cmdConfigSet(p, []string{"--default-terminal="})
	reg, err = loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Defaults.DefaultTerminal != "" {
		t.Fatalf("after empty reset: DefaultTerminal=%q, want empty", reg.Defaults.DefaultTerminal)
	}
}

func TestDetectSystemDefaultTerminalSkipsUninstalled(t *testing.T) {
	installed := map[string]string{
		"ptyxis":    "/usr/bin/ptyxis",
		"alacritty": "/usr/bin/alacritty",
	}
	lookPath := func(name string) (string, error) {
		if p, ok := installed[name]; ok {
			return p, nil
		}
		return "", errors.New("not found")
	}
	getenv := func(key string) string {
		if key == "TERMINAL" {
			return "nonexistent-term"
		}
		return ""
	}
	runCmd := func(name string, args ...string) ([]byte, error) {
		return []byte("'gnome-terminal'\n"), nil
	}

	// $TERMINAL and gsettings both point to uninstalled binaries; should pick installed candidate.
	got := detectSystemDefaultTerminal(lookPath, getenv, runCmd)
	if got != "ptyxis" {
		t.Fatalf("detectSystemDefaultTerminal = %q, want ptyxis", got)
	}

	// When gsettings points to an installed binary, it should be preferred over candidate fallback.
	runCmdInstalled := func(name string, args ...string) ([]byte, error) {
		return []byte("'alacritty'\n"), nil
	}
	if got := detectSystemDefaultTerminal(lookPath, getenv, runCmdInstalled); got != "alacritty" {
		t.Fatalf("detectSystemDefaultTerminal with installed gsettings = %q, want alacritty", got)
	}
}

func TestBuildTerminalLaunchCmd(t *testing.T) {
	lookPath := func(name string) (string, error) {
		if name == "missing-term" {
			return "", errors.New("not found")
		}
		return "/usr/bin/" + name, nil
	}

	cases := []struct {
		name     string
		termSpec string
		cwd      string
		title    string
		argv     []string
		wantBin  string
		wantArgs []string
		wantErr  bool
	}{
		{
			name:     "kitty shell",
			termSpec: "kitty",
			cwd:      "/work",
			title:    "Dev",
			wantBin:  "/usr/bin/kitty",
			wantArgs: []string{"--directory", "/work", "--title", "Dev"},
		},
		{
			name:     "kitty exec",
			termSpec: "kitty",
			cwd:      "/work",
			title:    "Run",
			argv:     []string{"herdr-pool", "run"},
			wantBin:  "/usr/bin/kitty",
			wantArgs: []string{"--directory", "/work", "--title", "Run", "--", "herdr-pool", "run"},
		},
		{
			name:     "alacritty exec",
			termSpec: "alacritty",
			cwd:      "/work",
			title:    "Run",
			argv:     []string{"echo", "hi"},
			wantBin:  "/usr/bin/alacritty",
			wantArgs: []string{"--working-directory", "/work", "--title", "Run", "-e", "echo", "hi"},
		},
		{
			name:     "ghostty exec",
			termSpec: "ghostty",
			cwd:      "/work",
			title:    "Run",
			argv:     []string{"bash", "-l"},
			wantBin:  "/usr/bin/ghostty",
			wantArgs: []string{"--working-directory=/work", "--title=Run", "-e", "bash", "-l"},
		},
		{
			name:     "ptyxis exec",
			termSpec: "ptyxis",
			cwd:      "/work",
			title:    "Pty",
			argv:     []string{"htop"},
			wantBin:  "/usr/bin/ptyxis",
			wantArgs: []string{"--new-window", "--working-directory=/work", "--title=Pty", "--", "htop"},
		},
		{
			name:     "gnome-terminal exec",
			termSpec: "gnome-terminal",
			cwd:      "/work",
			title:    "GT",
			argv:     []string{"ls"},
			wantBin:  "/usr/bin/gnome-terminal",
			wantArgs: []string{"--working-directory=/work", "--title=GT", "--", "ls"},
		},
		{
			name:     "konsole exec",
			termSpec: "konsole",
			cwd:      "/work",
			title:    "Kon",
			argv:     []string{"zsh"},
			wantBin:  "/usr/bin/konsole",
			wantArgs: []string{"--workdir", "/work", "-p", "tabtitle=Kon", "-e", "zsh"},
		},
		{
			name:     "wezterm exec",
			termSpec: "wezterm",
			cwd:      "/work",
			title:    "Ignored",
			argv:     []string{"fish"},
			wantBin:  "/usr/bin/wezterm",
			wantArgs: []string{"start", "--cwd", "/work", "--", "fish"},
		},
		{
			name:     "custom binary fallback",
			termSpec: "myterm --flag",
			cwd:      "/work",
			title:    "Custom",
			argv:     []string{"vim"},
			wantBin:  "/usr/bin/myterm",
			wantArgs: []string{"--flag", "-e", "vim"},
		},
		{
			name:     "missing binary rejected",
			termSpec: "missing-term",
			cwd:      "/work",
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin, args, err := buildTerminalLaunchCmdWithLookPath(tc.termSpec, tc.cwd, tc.title, tc.argv, lookPath)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if bin != tc.wantBin {
				t.Errorf("bin=%q want %q", bin, tc.wantBin)
			}
			if !reflect.DeepEqual(args, tc.wantArgs) {
				t.Errorf("args=%v want %v", args, tc.wantArgs)
			}
		})
	}
}
