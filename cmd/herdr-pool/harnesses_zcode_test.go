package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractZcodeHandoffSummaryFromModelIORecords(t *testing.T) {
	// This mirrors the official Agent CLI model_io JSONL shape: request.messages
	// uses full/delta offsets and the completed assistant turn is response.text.
	stateDir := t.TempDir()
	rolloutDir := filepath.Join(stateDir, "zcode", "cli", "rollout")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	modelIO := `{"type":"model_io","sessionId":"session-1","querySource":"main_turn","request":{"messagesKind":"full","messageOffset":0,"messageCount":1,"messages":[{"role":"user","content":"Inspect the staged provider settings."}]},"response":{"text":"The provider settings are staged in the per-run config."}}` + "\n" +
		`{"type":"model_io","sessionId":"session-1","querySource":"main_turn","request":{"messagesKind":"delta","messageOffset":1,"messageCount":3,"messages":[{"role":"assistant","content":"I will inspect the mount and persistence paths."},{"role":"user","content":[{"type":"text","text":"Also verify the handoff summary."}]}]},"response":{"text":"The mount is read-only and the handoff summary needs the model_io format."}}` + "\n" +
		`{"type":"model_io","sessionId":"session-1","querySource":"session_title","request":{"messagesKind":"full","messages":[{"role":"user","content":"Generate a short title"}]},"response":{"text":"Provider lifecycle review"}}` + "\n"
	if err := os.WriteFile(filepath.Join(rolloutDir, "model-io-session-1.jsonl"), []byte(modelIO), 0o600); err != nil {
		t.Fatal(err)
	}
	// Unrelated JSONL is not a ZCode transcript and must not shadow model-io.
	unrelatedDir := filepath.Join(stateDir, "zcode", "cli", "data")
	if err := os.MkdirAll(unrelatedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unrelatedDir, "events.jsonl"), []byte(`{"role":"assistant","text":"wrong source"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	summary, err := extractZcodeHandoffSummary(stateDir, 2000)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"User: Inspect the staged provider settings.",
		"Assistant: The provider settings are staged in the per-run config.",
		"User: Also verify the handoff summary.",
		"Assistant: The mount is read-only and the handoff summary needs the model_io format.",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("handoff summary missing %q: %s", want, summary)
		}
	}
	if strings.Contains(summary, "Generate a short title") || strings.Contains(summary, "wrong source") {
		t.Fatalf("handoff summary included non-conversation data: %s", summary)
	}
}

func TestExtractZcodeHandoffSummaryFindsDevelopmentModelIODirectory(t *testing.T) {
	stateDir := t.TempDir()
	debugDir := filepath.Join(stateDir, "zcode", "cli", "debug")
	if err := os.MkdirAll(debugDir, 0o700); err != nil {
		t.Fatal(err)
	}
	record := `{"type":"model_io","request":{"messagesKind":"full","messages":[{"role":"user","content":"Check development logs."}]},"response":{"text":"Development logs are supported."}}` + "\n"
	if err := os.WriteFile(filepath.Join(debugDir, "model-io-session-2.jsonl"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	summary, err := extractZcodeHandoffSummary(stateDir, 2000)
	if err != nil || !strings.Contains(summary, "User: Check development logs.") {
		t.Fatalf("development handoff summary = %q, err=%v", summary, err)
	}
}

func TestExtractZcodeHandoffSummaryFiltersRemindersAndOverlappingSnapshots(t *testing.T) {
	stateDir := t.TempDir()
	rolloutDir := filepath.Join(stateDir, "zcode", "cli", "rollout")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rolloutDir, "model-io-sess_fixture.jsonl")
	first := `{"type":"model_io","querySource":"main_turn","request":{"messagesKind":"full","messages":[{"role":"user","content":"<system-reminder>\nSECRET_PRIVATE_INSTRUCTIONS\n</system-reminder>"},{"role":"user","content":"Old prompt"}]},"response":{"text":"Old answer"}}`
	second := `{"type":"model_io","querySource":"main_turn","request":{"messagesKind":"full","messages":[{"role":"user","content":"<system-reminder>\nSECRET_PRIVATE_INSTRUCTIONS_AND_TOOL_LIST\n</system-reminder>"},{"role":"user","content":"Old prompt"},{"role":"assistant","content":"Old answer"},{"role":"user","content":[{"type":"text","text":"Latest real request"},{"type":"thinking","text":"SECRET_THINKING"},{"type":"tool","text":"SECRET_TOOL_OUTPUT"}]}],"headers":{"Authorization":"SECRET_HEADER"},"body":"SECRET_BODY"},"response":{"text":"Latest answer"}}`
	delta := `{"type":"model_io","querySource":"main_turn","request":{"messagesKind":"delta","messageOffset":4,"messages":[{"role":"assistant","content":"Latest answer"},{"role":"user","content":"Follow-up request"}]},"response":{"text":"Follow-up answer"}}`
	if err := os.WriteFile(path, []byte(first+"\n"+second+"\n"+delta+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	completeSummary, err := extractZcodeHandoffSummary(stateDir, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, excluded := range []string{
		"SECRET_PRIVATE", "SECRET_THINKING", "SECRET_TOOL_OUTPUT", "SECRET_HEADER", "SECRET_BODY",
	} {
		if strings.Contains(completeSummary, excluded) {
			t.Errorf("summary leaked %q: %s", excluded, completeSummary)
		}
	}
	for _, once := range []string{"User: Old prompt", "Assistant: Old answer"} {
		if got := strings.Count(completeSummary, once); got != 1 {
			t.Errorf("full snapshots duplicated %q %d times: %s", once, got, completeSummary)
		}
	}
	if got := strings.Count(completeSummary, "Assistant: Latest answer"); got != 1 {
		t.Errorf("delta overlap duplicated latest answer %d times: %s", got, completeSummary)
	}

	summary, err := extractZcodeHandoffSummary(stateDir, 120)
	if err != nil {
		t.Fatal(err)
	}
	for _, included := range []string{"Latest real request", "Follow-up request", "Follow-up answer"} {
		if !strings.Contains(summary, included) {
			t.Errorf("summary omitted latest content %q: %s", included, summary)
		}
	}
	if got := len([]rune(strings.TrimPrefix(summary, "### Recent ZCode session\n"))); got > 120 {
		t.Errorf("summary content exceeds char budget: got %d runes", got)
	}
}

func TestZcodeHistoryKeepsWholeReplyWhenItFitsAndPreservesTail(t *testing.T) {
	state := t.TempDir()
	dir := filepath.Join(state, "zcode", "cli", "rollout")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	reply := "Review verdict " + strings.Repeat("д", 1600) + " final words"
	line := `{"type":"model_io","querySource":"main_turn","response":{"text":"` + reply + `"}}`
	if err := os.WriteFile(filepath.Join(dir, "model-io-session.jsonl"), []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	whole, err := extractZcodeHandoffSummary(state, 2000)
	if err != nil || !strings.Contains(whole, "Assistant: "+reply) {
		t.Fatalf("reply truncated despite sufficient budget: %d runes, %v", len([]rune(whole)), err)
	}
	tail, err := extractZcodeHandoffSummary(state, 250)
	if err != nil || len([]rune(tail)) > 250 || !strings.HasSuffix(tail, " final words") {
		t.Fatalf("history must fit the budget and keep the last words: %q, %v", tail, err)
	}
}

func TestExtractZcodeHandoffSummaryIgnoresSymlinkedTranscript(t *testing.T) {
	stateDir := t.TempDir()
	rolloutDir := filepath.Join(stateDir, "zcode", "cli", "rollout")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(stateDir, "outside.jsonl")
	if err := os.WriteFile(target, []byte(`{"type":"model_io","request":{"messagesKind":"full","messages":[{"role":"user","content":"Must not read symlink target."}]}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(rolloutDir, "model-io-sess_link.jsonl")); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	summary, err := extractZcodeHandoffSummary(stateDir, 200)
	if err != nil || summary != "" {
		t.Fatalf("symlink transcript summary = %q, err=%v", summary, err)
	}
}

func TestZcodeProviderConfigRestageAndModelRestriction(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "profile")
	if err := initZcodeProfileDir(profile); err != nil {
		t.Fatal(err)
	}
	vault := filepath.Join(root, "vault")
	stateRoot := filepath.Join(root, "state")
	stalePath := filepath.Join(stateRoot, "zcode", "v2", "provider_config.json")
	if err := os.MkdirAll(filepath.Dir(stalePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stalePath, []byte(`{"stale":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := SandboxBuildCtx{
		RealHome:              filepath.Join(root, "home"),
		ProfileDir:            profile,
		VaultPath:             vault,
		SessionDir:            filepath.Join(root, "session"),
		OrchestratorStateRoot: stateRoot,
		BinPath:               "/bin/true",
		AllowedModels:         []string{"GLM-4.5"},
	}
	if _, err := buildZcodeSandboxLayout(ctx); err == nil || !strings.Contains(err.Error(), "no native ZCode Coding Plan models") {
		t.Fatalf("expected restricted model rejection, got %v", err)
	}
	if _, err := os.Lstat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("previous v2/provider_config.json was not cleared on restage: %v", err)
	}
	ctx.AllowedModels = []string{"GLM-5.3"}
	layout, err := buildZcodeSandboxLayout(ctx)
	if err != nil {
		t.Fatalf("build zcode layout with allowed models and empty explicit model: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(layout.StateDir, "v2", "provider_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Config struct {
			ModelConfigRules struct {
				ProviderModelRules []map[string]any `json:"providerModelRules"`
			} `json:"modelConfigRules"`
		} `json:"config"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse staged provider_config.json: %v\n%s", err, raw)
	}
	if len(doc.Config.ModelConfigRules.ProviderModelRules) == 0 {
		t.Fatalf("restrictModels gate skipped when Model was empty: %s", raw)
	}
	found := false
	for _, rule := range doc.Config.ModelConfigRules.ProviderModelRules {
		if rule["modelId"] == "GLM-5.3" {
			cfg, _ := rule["config"].(map[string]any)
			if cfg["enabled"] == true {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("allowed GLM-5.3 rule missing from staged provider config: %s", raw)
	}
}

func TestKimiEditProfileOAuthAndMCPStagingErrors(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "profile")
	if err := initKimiProfileDir(profile); err != nil {
		t.Fatal(err)
	}
	vault := filepath.Join(root, "vault")
	credPath := filepath.Join(vault, ".kimi-code", "credentials", "kimi-code.json")
	if err := os.MkdirAll(filepath.Dir(credPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credPath, []byte(`{"access_token":"oauth-token","refresh_token":"refresh-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := SandboxBuildCtx{
		RealHome:    filepath.Join(root, "home"),
		ProfileDir:  profile,
		VaultPath:   vault,
		SessionDir:  filepath.Join(root, "session"),
		EditProfile: true,
		BinPath:     "/bin/true",
	}
	layout, err := buildKimiSandboxLayout(ctx)
	if err != nil {
		t.Fatalf("build kimi edit-profile layout: %v", err)
	}
	runCfg := filepath.Join(layout.StateDir, "config.toml")
	raw, err := os.ReadFile(runCfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `[providers."managed:kimi-code".oauth]`) || !strings.Contains(string(raw), `storage = "file"`) {
		t.Fatalf("edit-profile OAuth config missing file-backed storage: %s", raw)
	}
	foundCfg := false
	for _, sf := range layout.SyncFiles {
		if sf.TargetPath == filepath.Join(profile, "config.toml") {
			foundCfg = true
			hash, mod, ok := fileSHA256AndMod(runCfg)
			if !ok || sf.OrigHash != hash || sf.OrigModNano != mod {
				t.Fatalf("config.toml sync hash does not match staged OAuth config: spec=%+v staged=%s/%d", sf, hash, mod)
			}
		}
	}
	if !foundCfg {
		t.Fatal("edit-profile config.toml sync spec missing")
	}

	// Force profMCP staging to fail even without a Hindsight bank; it must not be swallowed.
	mcpPath := filepath.Join(profile, "mcp.json")
	if err := os.Remove(mcpPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mcpPath, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx.EditProfile = false
	ctx.SessionDir = filepath.Join(root, "session-worker")
	if _, err := buildKimiSandboxLayout(ctx); err == nil || !strings.Contains(err.Error(), "stage kimi MCP config") {
		t.Fatalf("expected Kimi MCP staging failure to surface, got %v", err)
	}
}
