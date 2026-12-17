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
