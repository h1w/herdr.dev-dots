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

	autoArgs := buildOpencodeLaunchArgs(LaunchOpts{
		BinPath:     "/usr/sbin/opencode",
		EditProfile: false,
		Autonomous:  true,
		Task:        "fix bug",
	})
	joined := strings.Join(autoArgs, " ")
	if !strings.Contains(joined, "--standalone") || !strings.Contains(joined, "--auto") || !strings.Contains(joined, "--prompt fix bug") {
		t.Fatalf("unexpected autonomous opencode args: %v", autoArgs)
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
