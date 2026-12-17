package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestZcodeSavedSelectionMustMatchBeforeResume(t *testing.T) {
	const id = "sess_123e4567-e89b-12d3-a456-426614174000"
	for _, tt := range []struct {
		saved string
		ok    bool
	}{
		{`["zai-api","GLM-5.3-Flash","high"]`, true},
		{`["zai-api","GLM-5.4","high"]`, false},
		{`["zai-api","GLM-5.3-Flash","max"]`, false},
		{`["bigmodel-api","GLM-5.3-Flash","high"]`, false},
		{`[]`, false},
		{`malformed`, false},
	} {
		run := func(_ context.Context, args ...string) ([]byte, error) {
			if args[len(args)-1] != id {
				t.Fatal("wrong session")
			}
			return []byte(tt.saved), nil
		}
		if err := verifyZcodeSavedSelection(run, id, "zai-api", "GLM-5.3-Flash", "high"); (err == nil) != tt.ok {
			t.Fatalf("unexpected result for %q: %v", tt.saved, err)
		}
	}
}

func TestValidateZcodeResumeIdentityRequiresExactSavedAccountModelEffort(t *testing.T) {
	source := SessionMeta{
		AccountID: "zcode-account", Model: "GLM-5.3-Flash", Effort: "low",
		NativeSessionID: "sess_123e4567-e89b-12d3-a456-426614174000", NativeSessionVerified: true,
	}
	if err := validateZcodeResumeIdentity(source, source.AccountID, source.Model, source.Effort); err != nil {
		t.Fatalf("matching saved identity rejected: %v", err)
	}
	for _, tc := range []struct{ account, model, effort string }{
		{"other-account", source.Model, source.Effort},
		{source.AccountID, "GLM-5.3", source.Effort},
		{source.AccountID, source.Model, "high"},
	} {
		if err := validateZcodeResumeIdentity(source, tc.account, tc.model, tc.effort); err == nil {
			t.Errorf("mismatched identity accepted: %+v", tc)
		}
	}
	source.NativeSessionVerified = false
	if err := validateZcodeResumeIdentity(source, source.AccountID, source.Model, source.Effort); err == nil {
		t.Fatal("unverified native session was accepted")
	}
}

func writeTestZcodeModelIO(t *testing.T, state, sessionID, turnID, model, effort string) {
	t.Helper()
	path := filepath.Join(state, "zcode", "cli", "rollout", "model-io-"+sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	record := map[string]any{
		"type": "model_io", "querySource": "main_turn", "sessionId": sessionID, "turnId": turnID,
		"model":   map[string]any{"providerId": "zai-api", "modelId": model},
		"request": map[string]any{"body": map[string]any{"output_config": map[string]any{"effort": effort}}},
	}
	b, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendTestZcodeModelIO(t *testing.T, path, sessionID, turnID, provider, model, effort string) {
	t.Helper()
	record := map[string]any{
		"type": "model_io", "querySource": "main_turn", "sessionId": sessionID, "turnId": turnID,
		"model":   map[string]any{"providerId": provider, "modelId": model},
		"request": map[string]any{"body": map[string]any{"output_config": map[string]any{"effort": effort}}},
	}
	b, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyZcodeModelIORequiresMatchingTurnSessionModelAndEffort(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(filepath.Join(state, "zcode", "cli", "rollout"), 0o700); err != nil {
		t.Fatal(err)
	}
	const sessionID = "sess_123e4567-e89b-12d3-a456-426614174000"
	path := filepath.Join(state, "zcode", "cli", "rollout", "model-io-"+sessionID+".jsonl")
	writeRecord := func(session, turn, model, effort string) {
		t.Helper()
		record := map[string]any{
			"type": "model_io", "querySource": "main_turn", "sessionId": session, "turnId": turn,
			"model":   map[string]any{"providerId": "zai-api", "modelId": model},
			"request": map[string]any{"body": map[string]any{"output_config": map[string]any{"effort": effort}}},
		}
		b, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeRecord(sessionID, "turn-1", "GLM-5.3-Flash", "low")
	if err := verifyZcodeModelIO(state, sessionID, "turn-1", "GLM-5.3-Flash", "low"); err != nil {
		t.Fatalf("valid record rejected: %v", err)
	}
	for _, tc := range []struct {
		name, session, turn, model, effort string
	}{
		{"session mismatch", "sess_00000000-0000-0000-0000-000000000000", "turn-1", "GLM-5.3-Flash", "low"},
		{"turn mismatch", sessionID, "turn-2", "GLM-5.3-Flash", "low"},
		{"model mismatch", sessionID, "turn-1", "GLM-5.3", "low"},
		{"effort mismatch", sessionID, "turn-1", "GLM-5.3-Flash", "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := verifyZcodeModelIO(state, tc.session, tc.turn, tc.model, tc.effort); err == nil {
				t.Fatal("mismatched model I/O record was accepted")
			}
		})
	}
}

func TestVerifyZcodeModelIOAllowsBigModelProvider(t *testing.T) {
	state := t.TempDir()
	const sessionID = "sess_123e4567-e89b-12d3-a456-426614174000"
	path := filepath.Join(state, "zcode", "cli", "rollout", "model-io-"+sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	appendTestZcodeModelIO(t, path, sessionID, "turn-1", "bigmodel-api", "GLM-5.3-Flash", "low")
	if err := verifyZcodeModelIO(state, sessionID, "turn-1", "GLM-5.3-Flash", "low"); err != nil {
		t.Fatalf("BigModel native provider record rejected: %v", err)
	}
}

func TestVerifyZcodeModelIOTailsLargeLogsAndRejectsStaleMatchingRecord(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	rollout := filepath.Join(state, "zcode", "cli", "rollout")
	if err := os.MkdirAll(rollout, 0o700); err != nil {
		t.Fatal(err)
	}
	const sessionID = "sess_123e4567-e89b-12d3-a456-426614174000"
	path := filepath.Join(rollout, "model-io-"+sessionID+".jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(f, `{"type":"older","padding":"%s"}`+"\n", strings.Repeat("x", 17<<20)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	appendTestZcodeModelIO(t, path, sessionID, "turn-1", "zai-api", "GLM-5.3-Flash", "low")
	if err := verifyZcodeModelIO(state, sessionID, "turn-1", "GLM-5.3-Flash", "low"); err != nil {
		t.Fatalf("valid recent record after a >16 MiB earlier record rejected: %v", err)
	}
	appendTestZcodeModelIO(t, path, sessionID, "turn-2", "zai-api", "GLM-5.3-Flash", "high")
	if err := verifyZcodeModelIO(state, sessionID, "turn-1", "GLM-5.3-Flash", "low"); err == nil {
		t.Fatal("an earlier matching record hid the latest turn's mismatched effort")
	}
}

func TestZcodeVerificationSkipsOlderDamageAndTitlesButRejectsStaleMainTurn(t *testing.T) {
	state := t.TempDir()
	const id = "sess_123e4567-e89b-12d3-a456-426614174000"
	const model = "GLM-5.3-Flash"
	path := filepath.Join(state, "zcode", "cli", "rollout", "model-io-"+id+".jsonl")
	writeTestZcodeModelIO(t, state, id, "turn-old", model, "low")
	appendLine := func(text string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	verify := func(turn string) error { return verifyZcodeModelIO(state, id, turn, model, "low") }
	appendLine("damaged\n")
	if verify("") == nil {
		t.Fatal("resumed across a damaged final record")
	}
	appendTestZcodeModelIO(t, path, id, "turn-new", "zai-api", model, "low")
	appendLine("{\"type\":\"model_io\",\"querySource\":\"session_title\"}\n{")
	if err := verify("turn-new"); err != nil {
		t.Fatal(err)
	}
	appendLine(fmt.Sprintf("\"type\":\"model_io\",\"querySource\":\"main_turn\",\"sessionId\":%q,\"turnId\":\"turn-new\",\"model\":{\"providerId\":\"zai-api\",\"modelId\":%q},\"request\":{\"body\":{\"model\":\"GLM-5.4\",\"output_config\":{\"effort\":\"low\"}}}}\n", id, model))
	if verify("turn-new") == nil {
		t.Fatal("accepted a different model in the request body")
	}
}

func TestVerifyZcodeModelIONeverFollowsSymlinks(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	rollout := filepath.Join(state, "zcode", "cli", "rollout")
	if err := os.MkdirAll(rollout, 0o700); err != nil {
		t.Fatal(err)
	}
	const sessionID = "sess_123e4567-e89b-12d3-a456-426614174000"
	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte(`{"type":"model_io"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(rollout, "model-io-"+sessionID+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := verifyZcodeModelIO(state, sessionID, "turn-1", "GLM-5.3", "low"); err == nil {
		t.Fatal("symlinked model I/O log was accepted")
	}
	if err := os.Remove(filepath.Join(rollout, "model-io-"+sessionID+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(state, "zcode")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(state, "zcode")); err != nil {
		t.Fatal(err)
	}
	if err := verifyZcodeModelIO(state, sessionID, "turn-1", "GLM-5.3", "low"); err == nil {
		t.Fatal("symlinked ZCode state directory was accepted")
	}
}
