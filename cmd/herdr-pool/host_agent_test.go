package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOrchestratorProfileStateRootIsDistinct(t *testing.T) {
	p := Paths{DataDir: t.TempDir()}
	base := orchestratorStateRoot(p, "space-a", "/repo", "opencode")
	dev := orchestratorProfileStateRoot(p, "space-a", "/repo", "opencode", "developer")
	reviewer := orchestratorProfileStateRoot(p, "space-a", "/repo", "opencode", "reviewer")
	if dev == base || reviewer == base || dev == reviewer {
		t.Fatalf("profile state roots must be independent: base=%q dev=%q reviewer=%q", base, dev, reviewer)
	}
	if filepath.Base(dev) != "opencode" {
		t.Fatalf("profile state root harness mismatch: %q", dev)
	}
	if got := orchestratorProfileStateRoot(p, "space-a", "/other-repo", "opencode", "developer"); got != dev {
		t.Fatalf("profile state root did not follow Space ID: %q != %q", got, dev)
	}
	if got := orchestratorProfileStateRoot(p, "space-b", "/repo", "opencode", "developer"); got == dev {
		t.Fatalf("profile state root collided across Spaces: %q", got)
	}
	if got := orchestratorProfileStateRoot(p, "", "/repo", "codex", "developer"); got == orchestratorStateRoot(p, "", "/repo", "codex") {
		t.Fatalf("path-keyed profile state root collided with built-in orchestrator: %q", got)
	}
}

func TestArtifactDirHostProfileIsDistinct(t *testing.T) {
	p := Paths{DataDir: t.TempDir(), SessionsDir: filepath.Join(t.TempDir(), "sessions")}
	builtin := artifactDir(p, SessionMeta{
		RunID: "r1", SpaceID: "space-a", SpaceKey: "/repo",
		Harness: "opencode", Profile: "orchestrator/opencode", Orchestrator: true,
	})
	hostProf := artifactDir(p, SessionMeta{
		RunID: "r2", SpaceID: "space-a", SpaceKey: "/repo",
		Harness: "opencode", Profile: "opencode/developer", Orchestrator: true,
	})
	worker := artifactDir(p, SessionMeta{
		RunID: "r3", SpaceID: "space-a", SpaceKey: "/repo",
		Harness: "opencode", Profile: "opencode/developer", Orchestrator: false,
	})
	wantBuiltin := filepath.Join(orchestratorStateRoot(p, "space-a", "/repo", "opencode"), "artifacts")
	wantHostProf := filepath.Join(orchestratorProfileStateRoot(p, "space-a", "/repo", "opencode", "developer"), "artifacts")
	wantWorker := filepath.Join(p.SessionDir("r3"), "artifacts")
	if builtin != wantBuiltin {
		t.Fatalf("builtin orchestrator artifactDir = %q, want %q", builtin, wantBuiltin)
	}
	if hostProf != wantHostProf {
		t.Fatalf("host profile artifactDir = %q, want %q", hostProf, wantHostProf)
	}
	if hostProf == builtin {
		t.Fatalf("host profile artifacts collided with built-in orchestrator: %q", hostProf)
	}
	if worker != wantWorker {
		t.Fatalf("worker artifactDir = %q, want %q", worker, wantWorker)
	}
}

func TestBuildBwrapArgsIncludesExternalBrowserBlock(t *testing.T) {
	block, err := stageExternalBrowserBlock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(block.Cleanup)
	ws := WorkspaceResolution{Cwd: t.TempDir(), SpaceKey: t.TempDir()}
	layout := &SandboxLayout{ExternalBrowserBlock: block}
	args := buildBwrapArgs(
		t.TempDir(), Paths{}, ws, NetModeHost, layout, nil, nil,
		[]string{"PATH=/usr/bin:/bin", "BROWSER=/usr/bin/firefox"},
		[]string{"/bin/true"},
	)
	joined := strings.Join(args, "\x00")
	if !strings.Contains(joined, "--ro-bind\x00"+block.binDir+"\x00"+noBrowserBinDir) {
		t.Fatalf("bwrap args missing no-browser bin mount: %v", args)
	}
	var gotPath, gotBrowser, gotHeadless string
	for i := 0; i+2 < len(args); i++ {
		if args[i] != "--setenv" {
			continue
		}
		switch args[i+1] {
		case "PATH":
			gotPath = args[i+2]
		case "BROWSER":
			gotBrowser = args[i+2]
		case "PLAYWRIGHT_MCP_HEADLESS":
			gotHeadless = args[i+2]
		}
	}
	if !strings.HasPrefix(gotPath, noBrowserBinDir+":") {
		t.Fatalf("PATH = %q, want prefix %q", gotPath, noBrowserBinDir+":")
	}
	if gotBrowser != filepath.Join(noBrowserBinDir, "xdg-open") {
		t.Fatalf("BROWSER = %q, want blocked xdg-open shim", gotBrowser)
	}
	if gotHeadless != "true" {
		t.Fatalf("PLAYWRIGHT_MCP_HEADLESS = %q, want true", gotHeadless)
	}
}

func TestIsValidOrchestratorProfile(t *testing.T) {
	for _, tc := range []struct {
		harness, profile string
		want             bool
	}{
		{"opencode", "orchestrator/opencode", true},
		{"opencode", "opencode/developer", true},
		{"codex", "codex/reviewer-2", true},
		{"opencode", "codex/developer", false},
		{"opencode", "opencode/", false},
		{"opencode", "opencode", false},
		{"opencode", "opencode/Bad Name", false},
		{"opencode", "unknown/developer", false},
		{"opencode", "", false},
		{"", "orchestrator/opencode", false},
		{"", "opencode/developer", false},
	} {
		if got := isValidOrchestratorProfile(tc.harness, tc.profile); got != tc.want {
			t.Errorf("isValidOrchestratorProfile(%q, %q) = %v, want %v", tc.harness, tc.profile, got, tc.want)
		}
	}
}

func TestBrowserSessionEligibleHostProfile(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	if err := saveProfileMeta(p.ProfileDir("opencode", "developer"), ProfileMeta{
		Harness: "opencode", Name: "developer", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	host := SessionMeta{
		RunID: "run-host-profile", TerminalID: "t1", SpaceID: "space-a", SpaceKey: "/repo",
		Harness: "opencode", Profile: "opencode/developer", Orchestrator: true, NetworkMode: NetModeHost,
	}
	if !browserSessionEligible(p, host, "space-a") {
		t.Fatal("host-mode profile session was rejected")
	}
	builtin := host
	builtin.Profile = "orchestrator/opencode"
	if !browserSessionEligible(p, builtin, "space-a") {
		t.Fatal("built-in orchestrator session was rejected")
	}
	for name, mutate := range map[string]func(*SessionMeta){
		"isolated":          func(m *SessionMeta) { m.NetworkMode = NetModeIsolated },
		"offline":           func(m *SessionMeta) { m.NetworkMode = NetModeOffline },
		"mismatched":        func(m *SessionMeta) { m.Harness = "codex" },
		"malformed profile": func(m *SessionMeta) { m.Profile = "opencode/" },
		"missing profile":   func(m *SessionMeta) { m.Profile = "opencode/reviewer" },
		"edit profile":      func(m *SessionMeta) { m.EditProfile = true },
		"ended":             func(m *SessionMeta) { m.EndedAt = "2026-12-31T00:00:00Z" },
		"wrong space":       func(m *SessionMeta) { m.SpaceID = "space-b" },
		"bad terminal":      func(m *SessionMeta) { m.TerminalID = "remote/t1" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := host
			mutate(&bad)
			if browserSessionEligible(p, bad, "space-a") {
				t.Fatalf("ineligible host-profile session accepted: %+v", bad)
			}
		})
	}
}

func TestCollectSidebarSessionsHostProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	paths := browserPaths(home)
	for _, path := range []string{paths.exe, paths.chrome} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	p := Paths{
		DataDir: dir, ConfigDir: filepath.Join(dir, "config"),
		HarnessesDir: filepath.Join(dir, "config", "harnesses"),
		SessionsDir:  filepath.Join(dir, "sessions"), LeasesDir: filepath.Join(dir, "leases"),
		RegistryFile: filepath.Join(dir, "config", "accounts.json"),
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(p.RegistryFile, `{"accounts":[{"id":"opencode-1","label":"OPENCODE 1","harness":"opencode"}]}`)
	if err := saveProfileMeta(p.ProfileDir("opencode", "developer"), ProfileMeta{
		Harness: "opencode", Name: "developer", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	const savedModel = `{"recent":[{"providerID":"opencode-go","modelID":"glm-5.3"}],"variant":{"opencode-go/glm-5.3":"high"}}`
	write(filepath.Join(orchestratorProfileStateRoot(p, "space-a", "/repo", "opencode", "developer"), opencodeTUIState, "model.json"), savedModel)
	write(filepath.Join(orchestratorStateRoot(p, "space-a", "/repo", "opencode"), opencodeTUIState, "model.json"),
		`{"recent":[{"providerID":"wrong","modelID":"wrong"}],"variant":{"wrong/wrong":"low"}}`)

	stamp := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	meta := SessionMeta{
		RunID: "host-profile-sidebar", TerminalID: "t1", Harness: "opencode",
		Profile: "opencode/developer", Orchestrator: true, AccountID: "opencode-1",
		SpaceID: "space-a", SpaceKey: "/repo", Cwd: "/repo", NetworkMode: NetModeHost,
		StartedAt: stamp.Add(2 * time.Second).Format(time.RFC3339),
	}
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	lease, err := writeLease(p, LeaseEntry{
		RunID: meta.RunID, PID: os.Getpid(), AccountID: meta.AccountID, Harness: meta.Harness,
		Profile: meta.Profile, SpaceKey: meta.SpaceKey, StartedAt: meta.StartedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })

	details := collectSidebarSessions(p, []sidebarTerminal{{ID: "t1", CreatedMS: stamp.UnixMilli(), SpaceID: "space-a"}})
	row, ok := details["t1"]
	if !ok {
		t.Fatal("host-profile sidebar row missing")
	}
	if row.Harness != "opencode" || row.Profile != "developer" || row.Account != "OPENCODE 1" ||
		row.Model != "opencode-go/glm-5.3" || row.Effort != "high" || !row.Browser || row.Activity != nil {
		t.Fatalf("unexpected host-profile sidebar row: %+v", row)
	}
}

func TestQuestionParentAcceptsHostProfileOrchestrator(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	stamp := time.Unix(1700000000, 0).UTC().Format(time.RFC3339)
	parent := SessionMeta{
		RunID: "host-profile-parent", TerminalID: "t5", Harness: "opencode",
		Profile: "opencode/developer", Orchestrator: true, AccountID: "opencode-1",
		SpaceID: "space-a", SpaceKey: "/repo", NetworkMode: NetModeHost, StartedAt: stamp,
	}
	if err := saveSessionMeta(p.SessionDir(parent.RunID), parent); err != nil {
		t.Fatal(err)
	}
	lease, err := writeLease(p, LeaseEntry{
		RunID: parent.RunID, PID: os.Getpid(), AccountID: parent.AccountID, Harness: parent.Harness,
		Profile: parent.Profile, SpaceKey: parent.SpaceKey, StartedAt: parent.StartedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })

	worker := SessionMeta{
		Harness: "codex", TerminalID: "t8", SpaceID: "space-a", SpaceKey: "/repo", StartedAt: stamp,
	}
	term := coreTerminal{Address: "t5", State: "live", CreatedMS: 1700000000123}
	term.Status.App = "opencode"
	if !questionParent(p, worker, term) {
		t.Fatal("host-profile orchestrator was not recognized as a question parent")
	}
	wrongApp := term
	wrongApp.Status.App = "codex"
	if questionParent(p, worker, wrongApp) {
		t.Fatal("worker question routed to a different harness terminal")
	}
	wrongSpace := worker
	wrongSpace.SpaceID = "space-b"
	if questionParent(p, wrongSpace, term) {
		t.Fatal("worker question routed across Spaces")
	}
}

func TestValidateAsOrchestratorLaunch(t *testing.T) {
	valid := func() error {
		return validateAsOrchestratorLaunch("opencode/developer", "", "", "", "", "", false, false, false, false)
	}
	if err := valid(); err != nil {
		t.Fatalf("valid --as-orchestrator launch rejected: %v", err)
	}
	if err := validateAsOrchestratorLaunch("opencode/developer", "", "", "", "", "", false, false, true, false); err != nil {
		t.Fatalf("native resume without session ID should be allowed: %v", err)
	}
	for name, check := range map[string]func() error{
		"missing profile": func() error {
			return validateAsOrchestratorLaunch("", "", "", "", "", "", false, false, false, false)
		},
		"auto profile": func() error {
			return validateAsOrchestratorLaunch("auto", "", "", "", "", "", false, false, false, false)
		},
		"auto flag": func() error {
			return validateAsOrchestratorLaunch("opencode/developer", "", "", "", "", "", true, false, false, false)
		},
		"orchestrator flag": func() error {
			return validateAsOrchestratorLaunch("opencode/developer", "opencode", "", "", "", "", false, false, false, false)
		},
		"role flag": func() error {
			return validateAsOrchestratorLaunch("opencode/developer", "", "developer", "", "", "", false, false, false, false)
		},
		"harness flag": func() error {
			return validateAsOrchestratorLaunch("opencode/developer", "", "", "opencode", "", "", false, false, false, false)
		},
		"edit profile": func() error {
			return validateAsOrchestratorLaunch("opencode/developer", "", "", "", "", "", false, true, false, false)
		},
		"handoff": func() error {
			return validateAsOrchestratorLaunch("opencode/developer", "", "", "", "run-old", "", false, false, false, false)
		},
		"resume session id": func() error {
			return validateAsOrchestratorLaunch("opencode/developer", "", "", "", "", "run-old", false, false, true, false)
		},
		"orchestrator env": func() error {
			return validateAsOrchestratorLaunch("opencode/developer", "", "", "", "", "", false, false, false, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := check(); err == nil {
				t.Fatal("invalid --as-orchestrator launch was accepted")
			}
		})
	}
}

// TestAsOrchestratorHostProfileLaunch also serves as the child test runner for
// cmdRun so the real launch pipeline is exercised up to a stub bwrap.
func TestAsOrchestratorHostProfileLaunch(t *testing.T) {
	if os.Getenv("HERDR_TEST_HOST_AGENT_LAUNCH") == "1" {
		p, err := resolvePaths()
		if err != nil {
			t.Fatal(err)
		}
		cmdRun(p, os.Args[3:])
		return
	}

	p, _ := testOrchestratorPaths(t)
	home := t.TempDir()
	bin := home
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "bwrap"), "#!/bin/sh\nprintf '%s\\0' \"$@\"\n", 0o700)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/usage" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"accounts":{"codex-1":{"status":"ok","harness":"codex","models":[{"id":"fixture","is_free":true}]}}}`))
	}))
	defer server.Close()
	port := strings.TrimPrefix(server.URL, "http://127.0.0.1:")
	write(p.RegistryFile, `{"version":2,"codex_bin":"/bin/true","base_port":`+port+`,
		"defaults":{"jev_auto_select":false},
		"accounts":[{"id":"codex-1","harness":"codex","number":1,"allow_herdr":true,"enabled_models":["fixture"]}]}`, 0o600)

	profileDir := p.ProfileDir("codex", "developer")
	if err := initCodexProfileDir(profileDir); err != nil {
		t.Fatal(err)
	}
	const prompt = "Profile-only host agent prompt. Keep only my workflow."
	if err := saveProfileMeta(profileDir, ProfileMeta{
		Harness: "codex", Name: "developer", SystemPrompt: prompt, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	profileJSONBefore, err := os.ReadFile(filepath.Join(profileDir, "profile.json"))
	if err != nil {
		t.Fatal(err)
	}
	const profileConfig = "[mcp_servers.docs]\nurl = 'https://docs.test/mcp/'\n"
	write(filepath.Join(profileDir, "config.toml"), profileConfig, 0o600)
	write(filepath.Join(profileSkillsDir("codex", profileDir), "custom", "SKILL.md"), "---\nname: custom\n---\n# Custom\n", 0o600)

	space := t.TempDir()
	cwd := filepath.Join(space, "project")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	runChild := func(sessionID string, extraEnv ...string) (string, error) {
		args := []string{"-test.run=^TestAsOrchestratorHostProfileLaunch$", "--",
			"--as-orchestrator", "--profile", "codex/developer", "--account", "codex-1",
			"--space", space, "--space-id", "space-host-profile", "--cwd", cwd,
			"--session-id", sessionID, "--task", "Verify the profile launch"}
		cmd := exec.Command(os.Args[0], args...)
		cmd.Env = []string{
			"HOME=" + home, "PATH=" + bin, "HERDR_TEST_HOST_AGENT_LAUNCH=1",
			"HERDR_POOL_CONFIG_DIR=" + p.ConfigDir, "HERDR_POOL_DATA_DIR=" + p.DataDir,
			"HC_TERMINAL_ID=t1",
		}
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := runChild("host-profile-run")
	if err != nil {
		t.Fatalf("host-profile launch failed: %v: %s", err, out)
	}
	parts := strings.Split(out, "\x00")
	sep := -1
	for i, part := range parts {
		if part == "--" {
			sep = i
			break
		}
	}
	if sep < 0 {
		t.Fatalf("stub bwrap did not receive launch arguments: %q", out)
	}
	if got := deliveryCodexInstructions(t, parts[sep+1:]); got != prompt {
		t.Fatalf("launched system prompt = %q, want exact profile prompt %q", got, prompt)
	}
	if strings.Contains(out, "herdr-pool-orchestrator") || strings.Contains(out, "Herdr Pool orchestrator policy") {
		t.Fatalf("orchestrator routing prompt leaked into profile launch: %q", out)
	}

	if raw, err := os.ReadFile(filepath.Join(profileDir, "config.toml")); err != nil || string(raw) != profileConfig {
		t.Fatalf("profile MCP config changed during launch: %q (%v)", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(profileDir, "profile.json")); err != nil || string(raw) != string(profileJSONBefore) {
		t.Fatalf("profile metadata changed during launch: %q (%v)", raw, err)
	}
	skills := profileSkillsDir("codex", profileDir)
	if _, err := os.Lstat(filepath.Join(skills, orchestratorSkillName)); !os.IsNotExist(err) {
		t.Fatalf("orchestrator skill was linked into the profile directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(skills, "custom", "SKILL.md")); err != nil {
		t.Fatalf("profile skill disappeared: %v", err)
	}

	meta, err := loadSessionMeta(p.SessionDir("host-profile-run"))
	if err != nil {
		t.Fatal(err)
	}
	if !meta.Orchestrator || meta.Profile != "codex/developer" || meta.Harness != "codex" ||
		meta.NetworkMode != NetModeHost || meta.SpaceID != "space-host-profile" {
		t.Fatalf("unexpected host-profile session metadata: %+v", meta)
	}
	profileState := orchestratorProfileStateRoot(p, meta.SpaceID, meta.SpaceKey, meta.Harness, "developer")
	if info, err := os.Stat(filepath.Join(profileState, "codex")); err != nil || !info.IsDir() {
		t.Fatalf("host-profile runtime state missing at %q: %v", profileState, err)
	}
	if info, err := os.Stat(filepath.Join(profileState, ".lock")); err != nil || info.IsDir() {
		t.Fatalf("host-profile state lock missing at %q: %v", profileState, err)
	}

	rejectedOut, rejectErr := runChild("host-profile-rejected", "HERDR_POOL_ORCHESTRATOR=1")
	if rejectErr == nil {
		t.Fatalf("--as-orchestrator inside an orchestrator environment was accepted: %s", rejectedOut)
	}
	if !strings.Contains(rejectedOut, "not allowed inside another orchestrator") {
		t.Fatalf("unexpected inside-orchestrator rejection: %v: %s", rejectErr, rejectedOut)
	}
	if _, err := os.Stat(p.SessionDir("host-profile-rejected")); !os.IsNotExist(err) {
		t.Fatalf("rejected launch created a session directory: %v", err)
	}
}

func TestProxyEnvIsPassedPrivatelyNotInBwrapArgv(t *testing.T) {
	if os.Getenv("HERDR_TEST_PROXY_ENV_LAUNCH") == "1" {
		p, err := resolvePaths()
		if err != nil {
			t.Fatal(err)
		}
		if err := runCmd(p, os.Args[3:]); err != nil {
			t.Fatal(err)
		}
		return
	}
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stub := `#!/bin/sh
printf 'ARGS\0'
for a in "$@"; do printf '%s\0' "$a"; done
if [ -e /proc/self/fd/3 ]; then
  printf '\nPRIVATE\0'
  cat <&3
fi
`
	if err := os.WriteFile(filepath.Join(binDir, "bwrap"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("HERDR_POOL_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("HERDR_POOL_DATA_DIR", filepath.Join(root, "data"))
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.RegistryFile, []byte(`{
		"version": 2,
		"agy_bin": "/bin/true",
		"base_port": 18731,
		"poll_interval": "10s",
		"defaults": {"jev_auto_select": false},
		"proxies": [{"id": "px", "label": "Fixture", "url": "socks5://alice:secretpass@127.0.0.1:1080"}],
		"accounts": [{"id": "agy-1", "harness": "agy", "number": 1, "allow_herdr": true, "show_usage": true, "proxy_id": "px"}]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	profileDir := p.ProfileDir("agy", "developer")
	if err := initAgyProfileDir(profileDir); err != nil {
		t.Fatal(err)
	}
	if err := saveProfileMeta(profileDir, ProfileMeta{Harness: "agy", Name: "developer", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	space := filepath.Join(root, "space")
	cwd := filepath.Join(space, "project")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	// Hold the profile-state lock so this run falls back to its per-run state dir.
	profileRoot := profileEditStateRoot(p, "space-proxy", space, "agy", "developer")
	profileLock, locked, err := lockProfileEditState(profileRoot)
	if err != nil || !locked {
		t.Fatalf("lock profile state: locked=%t err=%v", locked, err)
	}
	defer profileLock.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestProxyEnvIsPassedPrivatelyNotInBwrapArgv$", "--",
		"--edit-profile", "--profile", "agy/developer", "--account", "agy-1",
		"--space", space, "--space-id", "space-proxy", "--cwd", cwd, "--session-id", "proxy-env-run")
	cmd.Env = []string{
		"HOME=" + root, "PATH=" + binDir + ":/usr/bin:/bin", "HERDR_TEST_PROXY_ENV_LAUNCH=1",
		"HERDR_POOL_CONFIG_DIR=" + p.ConfigDir, "HERDR_POOL_DATA_DIR=" + p.DataDir,
		disableHindsightEnv + "=1",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("proxy env launch failed: %v: %s", err, out)
	}
	visible, private, ok := strings.Cut(string(out), "\nPRIVATE\x00")
	if !ok {
		t.Fatalf("private bwrap arguments were not supplied on fd 3: %q", out)
	}
	_ = visible
	for _, secret := range []string{"secretpass", "alice:", "socks5://"} {
		if strings.Contains(visible, secret) {
			t.Fatalf("proxy secret %q appeared in visible bwrap argv: %q", secret, visible)
		}
	}
	if !strings.Contains(private, "--setenv\x00HTTP_PROXY\x00socks5://alice:secretpass@") {
		t.Fatalf("proxy env missing from private bwrap arguments: %q", private)
	}
}
