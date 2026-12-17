package main

import (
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
