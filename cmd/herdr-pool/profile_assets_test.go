package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexMCPTomlRoundTripPreservesOtherSections(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	initial := `model = "gpt-5.3-codex"
model_reasoning_effort = "high"

[tui]
screen_reader_detection_done = true

[projects."/home/user/demo"]
trust_level = "trusted"
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	reaCfg := map[string]any{
		"command": "/usr/bin/node",
		"args":    []any{"/opt/rea/bin/rea", "mcp"},
		"env": map[string]any{
			"GHIDRA_INSTALL_DIR": "/opt/ghidra",
			"JAVA_HOME":          "/usr/lib/jvm/java-27-openjdk",
		},
	}
	if err := upsertProfileMCPServer("codex", dir, "rea", reaCfg); err != nil {
		t.Fatalf("upsert rea: %v", err)
	}
	hindsightCfg := map[string]any{
		"url": "http://127.0.0.1:8888/mcp/",
	}
	if err := upsertProfileMCPServer("codex", dir, "hindsight", hindsightCfg); err != nil {
		t.Fatalf("upsert hindsight: %v", err)
	}

	servers, err := readProfileMCPServers("codex", dir)
	if err != nil {
		t.Fatalf("read servers: %v", err)
	}
	if len(servers) != 2 {
		t.Fatalf("expected 2 servers, got %d: %+v", len(servers), servers)
	}
	if servers[0].Name != "hindsight" || servers[0].Transport != "http" {
		t.Fatalf("unexpected server[0]: %+v", servers[0])
	}
	if servers[1].Name != "rea" || servers[1].Transport != "stdio" {
		t.Fatalf("unexpected server[1]: %+v", servers[1])
	}
	envMap, ok := servers[1].Config["env"].(map[string]any)
	if !ok || envMap["GHIDRA_INSTALL_DIR"] != "/opt/ghidra" {
		t.Fatalf("expected env.GHIDRA_INSTALL_DIR preserved, got %+v", servers[1].Config)
	}

	// Verify model & other sections are intact
	m, eff := readCodexProfileModel(dir)
	if m != "gpt-5.3-codex" || eff != "high" {
		t.Fatalf("expected model/effort preserved, got %q/%q", m, eff)
	}
	raw, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(raw), "screen_reader_detection_done = true") {
		t.Fatalf("expected [tui] preserved:\n%s", string(raw))
	}

	// Remove rea and verify only hindsight remains
	removed, err := removeProfileMCPServer("codex", dir, "rea")
	if err != nil || !removed {
		t.Fatalf("remove rea failed: removed=%v err=%v", removed, err)
	}
	servers, err = readProfileMCPServers("codex", dir)
	if err != nil || len(servers) != 1 || servers[0].Name != "hindsight" {
		t.Fatalf("expected only hindsight left, got %+v err=%v", servers, err)
	}
}

func TestJSONProfileMCPCrud(t *testing.T) {
	tests := []struct {
		harness   string
		init      func(string) error
		config    map[string]any
		transport string
	}{
		{"agy", initAgyProfileDir, map[string]any{"command": "node", "args": []any{"server.js"}}, "stdio"},
		{"opencode", initOpencodeProfileDir, map[string]any{"type": "remote", "url": "http://127.0.0.1:8080/mcp"}, "http"},
		{"zcode", initZcodeProfileDir, map[string]any{"type": "http", "url": "http://127.0.0.1:8080/mcp"}, "http"},
	}
	for _, tt := range tests {
		t.Run(tt.harness, func(t *testing.T) {
			dir := t.TempDir()
			if err := tt.init(dir); err != nil {
				t.Fatal(err)
			}
			original, err := readProfileMCPServers(tt.harness, dir)
			if err != nil {
				t.Fatal(err)
			}
			const name = "test-crud-server"
			if err := upsertProfileMCPServer(tt.harness, dir, name, tt.config); err != nil {
				t.Fatal(err)
			}
			servers, err := readProfileMCPServers(tt.harness, dir)
			if err != nil || len(servers) != len(original)+1 {
				t.Fatalf("unexpected servers after upsert: %+v, err=%v", servers, err)
			}
			found := false
			for _, server := range servers {
				if server.Name == name && server.Transport == tt.transport {
					found = true
				}
			}
			if !found {
				t.Fatalf("server %q with transport %q missing", name, tt.transport)
			}
			if ok, err := removeProfileMCPServer(tt.harness, dir, name); err != nil || !ok {
				t.Fatalf("remove failed: ok=%v err=%v", ok, err)
			}
			servers, err = readProfileMCPServers(tt.harness, dir)
			if err != nil || len(servers) != len(original) {
				t.Fatalf("unexpected servers after removal: %+v, err=%v", servers, err)
			}
			for i := range original {
				if servers[i].Name != original[i].Name || servers[i].RawJSON != original[i].RawJSON {
					t.Fatalf("existing server %q changed", original[i].Name)
				}
			}
		})
	}
}

func TestProfileSkillSymlinkRemovalPreservesSharedTarget(t *testing.T) {
	root := t.TempDir()
	sharedSkill := filepath.Join(root, "shared-skills", "rust-engineering")
	if err := os.MkdirAll(sharedSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: rust-engineering\ndescription: Idiomatic Rust engineering workflow\n---\n# Rust\n"
	if err := os.WriteFile(filepath.Join(sharedSkill, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}

	profDir := filepath.Join(root, "prof")
	if err := initAgyProfileDir(profDir); err != nil {
		t.Fatal(err)
	}
	if err := linkProfileSkill("agy", profDir, sharedSkill, ""); err != nil {
		t.Fatalf("link skill: %v", err)
	}
	skills, err := readProfileSkills("agy", profDir)
	if err != nil || len(skills) != 1 {
		t.Fatalf("expected 1 skill, got %+v err=%v", skills, err)
	}
	if !skills[0].IsSymlink || skills[0].Description != "Idiomatic Rust engineering workflow" {
		t.Fatalf("unexpected skill metadata: %+v", skills[0])
	}

	removed, err := removeProfileSkill("agy", profDir, "rust-engineering")
	if err != nil || !removed {
		t.Fatalf("remove skill failed: removed=%v err=%v", removed, err)
	}
	// Shared target must still exist intact!
	if _, err := os.Stat(filepath.Join(sharedSkill, "SKILL.md")); err != nil {
		t.Fatalf("shared skill target should NOT have been deleted: %v", err)
	}
}

func TestBuildBwrapArgsIncludesRustupSharedDirsAndSafeExtraRW(t *testing.T) {
	home := t.TempDir()
	p := Paths{
		SharedSkillsDir: filepath.Join(home, ".config", "herdr-pool", "shared-skills"),
		MCPDir:          filepath.Join(home, ".local", "share", "herdr-pool", "mcp"),
	}
	wsDir := filepath.Join(home, "proj")
	_ = os.MkdirAll(wsDir, 0o755)
	safeCache := filepath.Join(home, ".cache", "rea")
	unsafeSSH := filepath.Join(home, ".ssh")
	_ = os.MkdirAll(unsafeSSH, 0o700)

	args := buildBwrapArgs(
		home,
		p,
		WorkspaceResolution{SpaceKey: wsDir, MainRepo: wsDir, Cwd: wsDir},
		NetModeHost,
		&SandboxLayout{},
		nil,
		[]string{safeCache, unsafeSSH},
		[]string{"HOME=" + home},
		[]string{"/bin/true"},
	)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, filepath.Join(home, ".rustup")) {
		t.Fatalf("expected ~/.rustup mount in bwrap args: %s", joined)
	}
	if !strings.Contains(joined, p.SharedSkillsDir) || !strings.Contains(joined, p.MCPDir) {
		t.Fatalf("expected shared-skills and mcp RO mounts in bwrap args: %s", joined)
	}
	if !strings.Contains(joined, "--bind "+safeCache+" "+safeCache) {
		t.Fatalf("expected auto-created safe extra_rw cache mounted rw: %s", joined)
	}
	if strings.Contains(joined, unsafeSSH) {
		t.Fatalf("unsafe ~/.ssh must NEVER be mounted: %s", joined)
	}
}

func TestOpencodeLaunchArgsUsesStandaloneAndAuto(t *testing.T) {
	editArgs := buildOpencodeLaunchArgs(LaunchOpts{
		BinPath:     "/usr/sbin/opencode",
		EditProfile: true,
		Autonomous:  false,
	})
	if strings.Join(editArgs, " ") != "/usr/sbin/opencode --standalone" {
		t.Fatalf("unexpected edit-profile opencode args: %v", editArgs)
	}

	// Non-TTY piped task run falls back to headless `opencode run --model`
	autoArgs := buildOpencodeLaunchArgs(LaunchOpts{
		BinPath:        "/usr/sbin/opencode",
		EditProfile:    false,
		Autonomous:     true,
		InteractiveTTY: false,
		Model:          "opencode/big-pickle",
		Task:           "fix bug",
	})
	joined := strings.Join(autoArgs, " ")
	if joined != "/usr/sbin/opencode run --standalone --auto --model opencode/big-pickle -- fix bug" {
		t.Fatalf("unexpected non-TTY opencode args: %v", autoArgs)
	}

	// Interactive TTY task run (Herdr / hc run --bg) launches full native TUI without --model flag
	ttyTaskArgs := buildOpencodeLaunchArgs(LaunchOpts{
		BinPath:        "/usr/sbin/opencode",
		EditProfile:    false,
		Autonomous:     true,
		InteractiveTTY: true,
		Model:          "opencode/big-pickle",
		Task:           "fix bug",
	})
	if strings.Contains(strings.Join(ttyTaskArgs, " "), "--model") {
		t.Fatalf("interactive TUI must not pass --model CLI flag: %v", ttyTaskArgs)
	}
	if strings.Join(ttyTaskArgs, " ") != "/usr/sbin/opencode --standalone --auto --prompt fix bug" {
		t.Fatalf("unexpected interactive TTY task opencode args: %v", ttyTaskArgs)
	}

	// Interactive TUI (no Task) must NOT pass --model on CLI (opencode v2 root rejects --model; staged via opencode.json)
	tuiArgs := buildOpencodeLaunchArgs(LaunchOpts{
		BinPath:        "/usr/sbin/opencode",
		EditProfile:    false,
		Autonomous:     true,
		InteractiveTTY: true,
		Model:          "opencode/big-pickle",
	})
	if strings.Contains(strings.Join(tuiArgs, " "), "--model") {
		t.Fatalf("root opencode TUI must not pass --model CLI flag: %v", tuiArgs)
	}
	if strings.Join(tuiArgs, " ") != "/usr/sbin/opencode --standalone --auto" {
		t.Fatalf("unexpected interactive opencode TUI args: %v", tuiArgs)
	}

	// Test OSC 7501 startup-idle filter across arbitrary byte chunk boundaries
	var out strings.Builder
	f := newOSC7501StartupFilter(&out)
	stream := "boot\x1b[32mgreen\x1b]11;?\x07" +
		"\x1b]7501;state=idle:app=opencode\x07" + // spurious startup idle (BEL) -> MUST BE DROPPED
		"\x1b]7501;state=idle:app=opencode\x1b\\" + // spurious startup idle (ST) -> MUST BE DROPPED
		"mid" +
		"\x1b]7501;state=working:app=opencode:title=x\x07" + // child started working -> latch passthrough
		"done-text" +
		"\x1b]7501;state=idle:app=opencode\x07" // post-turn idle -> MUST PASS THROUGH
	for i := 0; i < len(stream); i++ {
		if _, err := f.Write([]byte{stream[i]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Flush(); err != nil {
		t.Fatal(err)
	}
	want := "boot\x1b[32mgreen\x1b]11;?\x07mid\x1b]7501;state=working:app=opencode:title=x\x07done-text\x1b]7501;state=idle:app=opencode\x07"
	if out.String() != want {
		t.Fatalf("osc7501StartupFilter mismatch:\ngot:  %q\nwant: %q", out.String(), want)
	}

	// ZCode GLM model casing normalization
	if _, mod := parseZcodeModelSelection("glm-5.3-flash", ""); mod != "GLM-5.3-Flash" {
		t.Fatalf("expected GLM-5.3-Flash, got %q", mod)
	}
	if _, mod := parseZcodeModelSelection("zai/glm-5-turbo", ""); mod != "GLM-5-Turbo" {
		t.Fatalf("expected GLM-5-Turbo, got %q", mod)
	}
	if _, mod := parseZcodeModelSelection("glm-5.4", ""); mod != "GLM-5.4" {
		t.Fatalf("expected GLM-5.4, got %q", mod)
	}

	// mountBinaryAndResolvedTarget must NOT mount onto /usr/bin/* symlinks (already under RO /usr)
	mounts := mountBinaryAndResolvedTarget(nil, "/usr/bin/codex", "/home/test")
	for _, m := range mounts {
		if m.Dst == "/usr/bin/codex" {
			t.Fatalf("must not bind-mount onto /usr/bin/codex: %+v", mounts)
		}
	}

	// stageOpencodeConfig injects model into runCfg without mutating profCfg
	tmp := t.TempDir()
	profCfg := filepath.Join(tmp, "prof-opencode.json")
	runCfg := filepath.Join(tmp, "run-opencode.json")
	if err := os.WriteFile(profCfg, []byte("{\"autoupdate\":false}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := stageOpencodeConfig(profCfg, runCfg, "opencode/big-pickle", false); err != nil {
		t.Fatalf("stageOpencodeConfig failed: %v", err)
	}
	runBytes, _ := os.ReadFile(runCfg)
	if !strings.Contains(string(runBytes), `"model": "opencode/big-pickle"`) {
		t.Fatalf("expected staged model in runCfg, got: %s", string(runBytes))
	}
	profBytes, _ := os.ReadFile(profCfg)
	if strings.Contains(string(profBytes), "big-pickle") {
		t.Fatalf("profCfg should not be mutated, got: %s", string(profBytes))
	}

	// Verify YOLO flags are active in --edit-profile interactive tabs too when Autonomous=true (the default)
	if a := strings.Join(buildAgyLaunchArgs(LaunchOpts{BinPath: "agy", EditProfile: true, Autonomous: true}), " "); !strings.Contains(a, "--dangerously-skip-permissions") {
		t.Fatalf("expected agy YOLO flag in edit-profile: %s", a)
	}
	if a := strings.Join(buildCodexLaunchArgs(LaunchOpts{BinPath: "codex", EditProfile: true, Autonomous: true}), " "); !strings.Contains(a, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("expected codex YOLO flag in edit-profile: %s", a)
	}
	if a := strings.Join(buildZcodeLaunchArgs(LaunchOpts{BinPath: "zcode", EditProfile: true, Autonomous: true}), " "); !strings.Contains(a, "--mode yolo") {
		t.Fatalf("expected zcode YOLO flag in edit-profile: %s", a)
	}
	if a := strings.Join(buildOpencodeLaunchArgs(LaunchOpts{BinPath: "opencode", EditProfile: true, Autonomous: true}), " "); !strings.Contains(a, "--auto") {
		t.Fatalf("expected opencode YOLO flag in edit-profile: %s", a)
	}
	if a := strings.Join(buildKimiLaunchArgs(LaunchOpts{BinPath: "kimi", EditProfile: true, Autonomous: true}), " "); !strings.Contains(a, "--auto") {
		t.Fatalf("expected kimi auto flag in edit-profile: %s", a)
	}
}

func TestKimiLaunchArgsInteractiveYOLOAndResume(t *testing.T) {
	args := buildKimiLaunchArgs(LaunchOpts{BinPath: "kimi", Model: "m", Effort: "max", Task: "task", Autonomous: true, InteractiveTTY: true, Resume: true})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--yolo") || !strings.Contains(joined, "--continue") || strings.Contains(joined, "--prompt") {
		t.Fatalf("interactive resume launch wrong: %q", args)
	}
	args = buildKimiLaunchArgs(LaunchOpts{BinPath: "kimi", Model: "m", Effort: "max", Task: "task", Autonomous: true, InteractiveTTY: true})
	joined = strings.Join(args, " ")
	if !strings.Contains(joined, "--yolo") || strings.Contains(joined, "--prompt") {
		t.Fatalf("interactive new-task launch wrong: %q", args)
	}
	args = buildKimiLaunchArgs(LaunchOpts{BinPath: "kimi", EditProfile: true, Autonomous: true})
	joined = strings.Join(args, " ")
	if !strings.Contains(joined, "--auto") {
		t.Fatalf("edit-profile launch wrong: %q", args)
	}
	args = buildKimiLaunchArgs(LaunchOpts{BinPath: "kimi", Model: "m", Task: "task", Autonomous: true, InteractiveTTY: false})
	joined = strings.Join(args, " ")
	if !strings.Contains(joined, "--prompt task") {
		t.Fatalf("non-tty print launch wrong: %q", args)
	}
}

func TestRouterThreeConditionReadinessGate(t *testing.T) {
	tmp := t.TempDir()
	p := Paths{
		ConfigDir: filepath.Join(tmp, "cfg"),
		VaultsDir: filepath.Join(tmp, "vaults"),
	}
	_ = os.MkdirAll(p.ConfigDir, 0o700)
	_ = os.MkdirAll(p.VaultsDir, 0o700)
	envFile := filepath.Join(tmp, ".env")
	reg := defaultRegistry()

	// 0. None of the 3 conditions met -> blocked!
	rd, err := computeRouterReadiness(p, reg, envFile)
	if err != nil {
		t.Fatal(err)
	}
	if rd.CanStart {
		t.Fatalf("expected can_start=false when none of 3 conditions are satisfied: %+v", rd)
	}

	// 1. Condition A: .env LLM configured -> allowed!
	_ = os.WriteFile(envFile, []byte("HINDSIGHT_API_LLM_PROVIDER=openai\nHINDSIGHT_API_LLM_API_KEY=sk-real-key\nHINDSIGHT_API_LLM_MODEL=gpt-4o-mini\n"), 0o600)
	rd, _ = computeRouterReadiness(p, reg, envFile)
	if !rd.CanStart || !rd.EnvConfigured {
		t.Fatalf("expected can_start=true via .env: %+v", rd)
	}
	_ = os.Remove(envFile)

	// 2. Condition B: authorized OpenCode Go account -> allowed, unless toggle disabled!
	reg.Accounts = []Account{{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OPENCODE 1", AllowHerdr: true}}
	authDir := filepath.Join(p.VaultPath("opencode-1"), ".local", "share", "opencode")
	_ = os.MkdirAll(authDir, 0o700)
	_ = os.WriteFile(filepath.Join(authDir, "auth.json"), []byte(`{"opencode-go":{"type":"api","key":"oc_key"}}`), 0o600)
	rd, _ = computeRouterReadiness(p, reg, envFile)
	if !rd.CanStart || !rd.OpencodeGoReady {
		t.Fatalf("expected can_start=true via OpenCode Go: %+v", rd)
	}
	f := false
	_ = saveRouterSettings(p, RouterSettings{EnableOpencodeGo: &f, EnableOpencodeZen: &f})
	rd, _ = computeRouterReadiness(p, reg, envFile)
	if rd.CanStart || rd.OpencodeGoReady || rd.OpencodeZenReady {
		t.Fatalf("expected can_start=false when OpenCode Go & Zen toggled off and no OR/.env: %+v", rd)
	}

	// 3. Condition C: enabled OpenRouter key -> allowed even with OpenCode Go disabled!
	_ = saveAPIKeyConfig(p, openRouterKeys, APIKeyConfig{
		Keys: []APIKeyEntry{{ID: "or-1", Label: "OpenRouter 1", APIKey: "sk-or-v1-abc123456", Enabled: true}},
	})
	rd, _ = computeRouterReadiness(p, reg, envFile)
	if !rd.CanStart || !rd.OpenRouterReady || rd.OpencodeGoReady {
		t.Fatalf("expected can_start=true via OpenRouter only: %+v", rd)
	}
}

func TestCollectDisplayClipboardSpecAndBwrapArgs(t *testing.T) {
	// parseLocalX11DisplayNum validation
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{":0", "0", true},
		{":0.0", "0", true},
		{"unix:1.0", "1", true},
		{"localhost:10.0", "", false},
		{"../x", "", false},
		{"", "", false},
	} {
		got, ok := parseLocalX11DisplayNum(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("parseLocalX11DisplayNum(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	// Short /tmp root avoids Linux 108-byte sun_path limit for Unix sockets.
	sockRoot, err := os.MkdirTemp("/tmp", "hp-sock-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockRoot) })

	home := filepath.Join(sockRoot, "home")
	wsDir := filepath.Join(home, "proj")
	runtimeDir := filepath.Join(sockRoot, "run")
	x11Dir := filepath.Join(sockRoot, "x11")
	for _, d := range []string{wsDir, runtimeDir, x11Dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	waylandSock := filepath.Join(runtimeDir, "wayland-0")
	wl, err := net.Listen("unix", waylandSock)
	if err != nil {
		t.Fatalf("listen wayland sock: %v", err)
	}
	defer wl.Close()

	decoySock := filepath.Join(runtimeDir, "herdr-core.sock")
	dl, err := net.Listen("unix", decoySock)
	if err != nil {
		t.Fatalf("listen decoy sock: %v", err)
	}
	defer dl.Close()

	x11Sock := filepath.Join(x11Dir, "X0")
	xl, err := net.Listen("unix", x11Sock)
	if err != nil {
		t.Fatalf("listen x11 sock: %v", err)
	}
	defer xl.Close()

	xauthPath := filepath.Join(runtimeDir, ".mutter-Xwaylandauth.TEST")
	if err := os.WriteFile(xauthPath, []byte("xauth"), 0o600); err != nil {
		t.Fatal(err)
	}

	envMap := map[string]string{
		"XDG_RUNTIME_DIR":  runtimeDir,
		"WAYLAND_DISPLAY":  "wayland-0",
		"DISPLAY":          ":0",
		"XAUTHORITY":       xauthPath,
		"XDG_SESSION_TYPE": "wayland",
	}
	spec := collectDisplayClipboardSpec(home, func(k string) string { return envMap[k] }, x11Dir)

	if len(spec.TmpfsDirs) != 1 || spec.TmpfsDirs[0] != runtimeDir {
		t.Fatalf("expected TmpfsDirs=[%q], got %+v", runtimeDir, spec.TmpfsDirs)
	}
	if len(spec.Mounts) != 3 {
		t.Fatalf("expected 3 mounts (wayland, x11, xauth), got %+v", spec.Mounts)
	}
	mountsByDst := map[string]SandboxMount{}
	for _, m := range spec.Mounts {
		mountsByDst[m.Dst] = m
		if m.Src == decoySock || m.Src == runtimeDir {
			t.Fatalf("unexpected broad/decoy mount: %+v", m)
		}
	}
	if m, ok := mountsByDst[waylandSock]; !ok || m.ReadOnly {
		t.Fatalf("expected RW wayland mount, got %+v (ok=%v)", m, ok)
	}
	if m, ok := mountsByDst[x11Sock]; !ok || m.ReadOnly {
		t.Fatalf("expected RW x11 mount, got %+v (ok=%v)", m, ok)
	}
	if m, ok := mountsByDst[xauthPath]; !ok || !m.ReadOnly {
		t.Fatalf("expected RO xauth mount, got %+v (ok=%v)", m, ok)
	}

	envJoined := strings.Join(spec.Env, "\n")
	for _, want := range []string{
		"WAYLAND_DISPLAY=wayland-0",
		"XDG_RUNTIME_DIR=" + runtimeDir,
		"DISPLAY=:0",
		"XAUTHORITY=" + xauthPath,
		"XDG_SESSION_TYPE=wayland",
	} {
		if !strings.Contains(envJoined, want) {
			t.Fatalf("missing env %q in %v", want, spec.Env)
		}
	}

	// Verify buildBwrapArgs orders --perms 0700 --tmpfs <runtimeDir> BEFORE --bind <waylandSock>
	layout := &SandboxLayout{
		TmpfsDirs: spec.TmpfsDirs,
		Mounts:    spec.Mounts,
	}
	args := buildBwrapArgs(
		home,
		Paths{},
		WorkspaceResolution{SpaceKey: wsDir, MainRepo: wsDir, Cwd: wsDir},
		NetModeHost,
		layout,
		nil,
		nil,
		append([]string{"HOME=" + home}, spec.Env...),
		[]string{"/bin/true"},
	)
	joinedArgs := strings.Join(args, " ")
	tmpfsIdx := strings.Index(joinedArgs, "--perms 0700 --tmpfs "+runtimeDir)
	bindIdx := strings.Index(joinedArgs, "--bind "+waylandSock+" "+waylandSock)
	roXauthIdx := strings.Index(joinedArgs, "--ro-bind "+xauthPath+" "+xauthPath)
	clearenvIdx := strings.Index(joinedArgs, "--clearenv")
	wlEnvIdx := strings.Index(joinedArgs, "--setenv WAYLAND_DISPLAY wayland-0")
	if tmpfsIdx < 0 || bindIdx < 0 || roXauthIdx < 0 || clearenvIdx < 0 || wlEnvIdx < 0 {
		t.Fatalf("missing expected bwrap args in: %s", joinedArgs)
	}
	if tmpfsIdx > bindIdx || tmpfsIdx > roXauthIdx {
		t.Fatalf("tmpfs runtime dir must precede socket/xauth mounts: %s", joinedArgs)
	}
	if wlEnvIdx < clearenvIdx {
		t.Fatalf("WAYLAND_DISPLAY must follow --clearenv: %s", joinedArgs)
	}

	// Path traversal / non-socket WAYLAND_DISPLAY must be rejected
	badSpec := collectDisplayClipboardSpec(home, func(k string) string {
		if k == "WAYLAND_DISPLAY" {
			return "../evil"
		}
		if k == "XDG_RUNTIME_DIR" {
			return runtimeDir
		}
		return ""
	}, x11Dir)
	if len(badSpec.Mounts) != 0 || len(badSpec.TmpfsDirs) != 0 || len(badSpec.Env) != 0 {
		t.Fatalf("expected path-traversal WAYLAND_DISPLAY rejected, got %+v", badSpec)
	}
}

func TestAppendForwardedSandboxEnvPreservesTerminalIdentity(t *testing.T) {
	envMap := map[string]string{
		"COLORTERM":            "truecolor",
		"TERM_PROGRAM":         "ghostty",
		"TERM_PROGRAM_VERSION": "1.2.3",
		"KITTY_WINDOW_ID":      "",
		"LC_ALL":               "en_US.UTF-8",
	}
	got := appendForwardedSandboxEnv([]string{"HOME=/home/tester"}, func(k string) string { return envMap[k] })
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		"COLORTERM=truecolor",
		"TERM_PROGRAM=ghostty",
		"TERM_PROGRAM_VERSION=1.2.3",
		"LC_ALL=en_US.UTF-8",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %v", want, got)
		}
	}
	if strings.Contains(joined, "KITTY_WINDOW_ID=") {
		t.Fatalf("empty variable should not be forwarded: %v", got)
	}
}
