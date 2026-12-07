package main

import (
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

func TestAgyAndOpencodeMCPCrud(t *testing.T) {
	agyDir := t.TempDir()
	if err := initAgyProfileDir(agyDir); err != nil {
		t.Fatal(err)
	}
	if err := upsertProfileMCPServer("agy", agyDir, "context7", map[string]any{
		"command": "/usr/bin/node",
		"args":    []any{"/home/u/.local/share/herdr-pool/mcp/context7/index.js"},
	}); err != nil {
		t.Fatal(err)
	}
	servers, err := readProfileMCPServers("agy", agyDir)
	if err != nil || len(servers) != 1 || servers[0].Name != "context7" {
		t.Fatalf("unexpected agy servers: %+v err=%v", servers, err)
	}
	if ok, err := removeProfileMCPServer("agy", agyDir, "context7"); err != nil || !ok {
		t.Fatalf("remove agy server failed: ok=%v err=%v", ok, err)
	}

	ocDir := t.TempDir()
	if err := initOpencodeProfileDir(ocDir); err != nil {
		t.Fatal(err)
	}
	if err := upsertProfileMCPServer("opencode", ocDir, "hindsight", map[string]any{
		"type": "remote",
		"url":  "http://127.0.0.1:8888/mcp/",
	}); err != nil {
		t.Fatal(err)
	}
	ocServers, err := readProfileMCPServers("opencode", ocDir)
	if err != nil || len(ocServers) != 1 || ocServers[0].Name != "hindsight" || ocServers[0].Transport != "http" {
		t.Fatalf("unexpected opencode servers: %+v err=%v", ocServers, err)
	}
	if ok, err := removeProfileMCPServer("opencode", ocDir, "hindsight"); err != nil || !ok {
		t.Fatalf("remove opencode server failed: ok=%v err=%v", ok, err)
	}

	zcDir := t.TempDir()
	if err := initZcodeProfileDir(zcDir); err != nil {
		t.Fatal(err)
	}
	if err := upsertProfileMCPServer("zcode", zcDir, "hindsight", map[string]any{
		"type": "http",
		"url":  "http://127.0.0.1:8888/mcp/",
	}); err != nil {
		t.Fatal(err)
	}
	zcServers, err := readProfileMCPServers("zcode", zcDir)
	if err != nil || len(zcServers) != 1 || zcServers[0].Name != "hindsight" || zcServers[0].Transport != "http" {
		t.Fatalf("unexpected zcode servers: %+v err=%v", zcServers, err)
	}
	if ok, err := removeProfileMCPServer("zcode", zcDir, "hindsight"); err != nil || !ok {
		t.Fatalf("remove zcode server failed: ok=%v err=%v", ok, err)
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
		t.Fatalf("expected kimi YOLO flag in edit-profile: %s", a)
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
	_ = saveOpenRouterConfig(p, OpenRouterConfig{
		Keys: []OpenRouterKeyEntry{{ID: "or-1", Label: "OpenRouter 1", APIKey: "sk-or-v1-abc123456", Enabled: true}},
	})
	rd, _ = computeRouterReadiness(p, reg, envFile)
	if !rd.CanStart || !rd.OpenRouterReady || rd.OpencodeGoReady {
		t.Fatalf("expected can_start=true via OpenRouter only: %+v", rd)
	}
}
