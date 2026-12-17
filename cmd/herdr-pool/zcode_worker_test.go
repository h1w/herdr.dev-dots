package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseZcodeJSONTurnRequiresExactNativeIdentity(t *testing.T) {
	want := zcodeTurnResult{SessionID: "sess_123e4567-e89b-12d3-a456-426614174000", TurnID: "turn-1", Response: "answer"}
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseZcodeJSONTurn(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("parseZcodeJSONTurn() = %+v, want %+v", got, want)
	}

	for _, tc := range []struct {
		name string
		edit func(map[string]any)
	}{
		{name: "missing session id", edit: func(m map[string]any) { delete(m, "sessionId") }},
		{name: "bad session id", edit: func(m map[string]any) { m["sessionId"] = "sess_latest" }},
		{name: "missing turn id", edit: func(m map[string]any) { delete(m, "turnId") }},
		{name: "missing response", edit: func(m map[string]any) { delete(m, "response") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err != nil {
				t.Fatal(err)
			}
			tc.edit(obj)
			bad, _ := json.Marshal(obj)
			if _, err := parseZcodeJSONTurn(bad); err == nil {
				t.Fatal("expected invalid JSON turn result to be rejected")
			}
		})
	}
}

func TestReadZcodeTaskTreatsBracketedMultilinePasteAsOneTurn(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("\x1b[200~first line\nsecond line\x1b[201~\r"))
	var out bytes.Buffer
	task, exit, err := readZcodeTask(reader, &out)
	if err != nil || exit || task != "first line\nsecond line" {
		t.Fatalf("readZcodeTask() = (%q, %t, %v)", task, exit, err)
	}
	if _, err := reader.ReadByte(); err == nil {
		t.Fatal("paste parser left trailing bytes that could trigger a second submission")
	}
}

func TestReadZcodeTaskEchoesUTF8WithoutChangingBytes(t *testing.T) {
	const text = "Проверка 2"
	reader := bufio.NewReader(strings.NewReader(text + "\r"))
	var out bytes.Buffer
	task, exit, err := readZcodeTask(reader, &out)
	if err != nil || exit || task != text {
		t.Fatalf("readZcodeTask() = (%q, %t, %v)", task, exit, err)
	}
	if got := out.String(); got != text+"\n" {
		t.Fatalf("echo changed UTF-8 bytes: %q", got)
	}
}

func TestZcodeBracketedPasteModeDisablesOnError(t *testing.T) {
	var out bytes.Buffer
	wantErr := errors.New("turn failed")
	err := withZcodeBracketedPaste(&out, func(terminal io.Writer) error {
		_, writeErr := io.WriteString(terminal, "первая\nвторая\n")
		if writeErr != nil {
			return writeErr
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("withZcodeBracketedPaste() error = %v", err)
	}
	if got, want := out.String(), "\x1b[?2004hпервая\nвторая\n\x1b[?2004l"; got != want {
		t.Fatalf("terminal output = %q, want %q", got, want)
	}
}

func TestZcodeTerminalModeUsesOnlcrWhileRelayKeepsRawOutput(t *testing.T) {
	ptmx, pts, err := openPTY()
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	defer pts.Close()

	restoreZcode, err := setRawTerminalMode(pts.Fd(), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pts.Write([]byte("one\ntwo\n")); err != nil {
		t.Fatal(err)
	}
	gotCRLF := make([]byte, len("one\r\ntwo\r\n"))
	if _, err := io.ReadFull(ptmx, gotCRLF); err != nil {
		t.Fatal(err)
	}
	if string(gotCRLF) != "one\r\ntwo\r\n" {
		t.Fatalf("ZCode PTY output = %q", gotCRLF)
	}
	restoreZcode()

	restoreRelay, err := makeRawTerminal(pts.Fd())
	if err != nil {
		t.Fatal(err)
	}
	defer restoreRelay()
	if _, err := pts.Write([]byte("one\ntwo\n")); err != nil {
		t.Fatal(err)
	}
	gotRaw := make([]byte, len("one\ntwo\n"))
	if _, err := io.ReadFull(ptmx, gotRaw); err != nil {
		t.Fatal(err)
	}
	if string(gotRaw) != "one\ntwo\n" {
		t.Fatalf("OSC relay PTY output changed: %q", gotRaw)
	}
}

func TestReadZcodeTaskUsesCtrlDToExit(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("\x04"))
	if task, exit, err := readZcodeTask(reader, &bytes.Buffer{}); err != nil || !exit || task != "" {
		t.Fatalf("readZcodeTask(Ctrl+D) = (%q, %t, %v)", task, exit, err)
	}
}

func TestZcodeExcerptIsBoundedAndRefusesSymlink(t *testing.T) {
	state := t.TempDir()
	if err := saveZcodeExcerpt(state, "answer\x1b]52;c;secret\x07"); err != nil {
		t.Fatal(err)
	}
	if got := readZcodeExcerpt(state); !strings.Contains(got, "ZCode: answer") || strings.Contains(got, "secret") {
		t.Fatalf("unexpected saved excerpt: %q", got)
	}
	if err := saveZcodeExcerpt(state, strings.Repeat("x", 2*zcodeExcerptLimit)); err != nil {
		t.Fatal(err)
	}
	if got := readZcodeExcerpt(state); len(got) > zcodeExcerptLimit {
		t.Fatalf("saved excerpt exceeded limit: %d bytes", len(got))
	}
	if err := os.Remove(filepath.Join(state, "zcode-worker-excerpt.txt")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("not safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(state, "zcode-worker-excerpt.txt")); err != nil {
		t.Fatal(err)
	}
	if got := readZcodeExcerpt(state); got != "" {
		t.Fatalf("symlinked excerpt was read: %q", got)
	}
}

func TestBuildZcodeJSONTurnArgsUsesExactResumeID(t *testing.T) {
	const sessionID = "sess_123e4567-e89b-12d3-a456-426614174000"
	got := buildZcodeJSONTurnArgs("/bin/zcode", "follow up", sessionID)
	want := []string{"/bin/zcode", "--mode", "yolo", "--resume", sessionID, "--prompt", "follow up", "--json"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("args = %#v, want %#v", got, want)
	}
	for _, arg := range got {
		if arg == "--continue" {
			t.Fatal("ZCode followup must resume an exact native session ID")
		}
	}
}

func TestZcodeInteractiveLoopSendsInitialTaskAndResumesFollowups(t *testing.T) {
	state := t.TempDir()
	const sessionID = "sess_123e4567-e89b-12d3-a456-426614174000"
	var output, errorOutput bytes.Buffer
	var calls []string
	var saved []string
	call := func(task, previous string) ([]byte, error) {
		calls = append(calls, previous+"\x00"+task)
		turnID := "turn-1"
		response := "first answer"
		if len(calls) == 2 {
			turnID, response = "turn-2", "followup answer"
			if previous != sessionID {
				t.Fatalf("followup resumed %q, want exact ID %q", previous, sessionID)
			}
		}
		writeTestZcodeModelIO(t, state, sessionID, turnID, "GLM-5.3-Flash", "low")
		return json.Marshal(zcodeTurnResult{SessionID: sessionID, TurnID: turnID, Response: response})
	}
	err := runZcodeInteractiveLoop("initial task", "", "", state, "GLM-5.3-Flash", "low",
		strings.NewReader("\x1b[200~two\nlines\x1b[201~\r\x04"), &output, &errorOutput, call,
		func(id string) error { saved = append(saved, id); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "\x00initial task" || calls[1] != sessionID+"\x00two\nlines" {
		t.Fatalf("turn calls = %#v", calls)
	}
	if len(saved) != 2 || saved[0] != sessionID || saved[1] != sessionID {
		t.Fatalf("saved IDs = %#v", saved)
	}
	for _, expected := range []string{"first answer", "followup answer", "state=working:app=zcode", "state=idle:app=zcode", "state=done:app=zcode"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("output missing %q: %q", expected, output.String())
		}
	}
	if errorOutput.Len() != 0 {
		t.Fatalf("unexpected error output: %q", errorOutput.String())
	}
	if got := strings.Count(output.String(), "\n> "); got != 2 {
		t.Fatalf("multiline hc send produced %d prompts, want one after each turn", got)
	}
}

func TestZcodeInteractiveReopenWaitsWithoutSendingPrompt(t *testing.T) {
	state := t.TempDir()
	const sessionID = "sess_123e4567-e89b-12d3-a456-426614174000"
	writeTestZcodeModelIO(t, state, sessionID, "turn-old", "GLM-5.3-Flash", "low")
	var output bytes.Buffer
	called := false
	err := runZcodeInteractiveLoop("", sessionID, "saved excerpt", state, "GLM-5.3-Flash", "low",
		strings.NewReader("\x04"), &output, &bytes.Buffer{}, func(string, string) ([]byte, error) {
			called = true
			return nil, nil
		}, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("no-prompt reopen invoked a turn before receiving input")
	}
	if !strings.Contains(output.String(), "saved excerpt") || !strings.Contains(output.String(), "state=idle:app=zcode") {
		t.Fatalf("reopen did not show excerpt and idle state: %q", output.String())
	}
}

func TestZcodeInteractiveReopenSendsInitialTaskOnceOnSavedSession(t *testing.T) {
	state := t.TempDir()
	const sessionID = "sess_123e4567-e89b-12d3-a456-426614174000"
	writeTestZcodeModelIO(t, state, sessionID, "turn-old", "GLM-5.3-Flash", "low")
	var output bytes.Buffer
	calls := 0
	err := runZcodeInteractiveLoop("resume task", sessionID, "saved excerpt", state, "GLM-5.3-Flash", "low",
		strings.NewReader("\x04"), &output, &bytes.Buffer{}, func(task, gotSessionID string) ([]byte, error) {
			calls++
			if task != "resume task" || gotSessionID != sessionID {
				t.Fatalf("first resume call = (%q, %q)", task, gotSessionID)
			}
			writeTestZcodeModelIO(t, state, sessionID, "turn-next", "GLM-5.3-Flash", "low")
			return json.Marshal(zcodeTurnResult{SessionID: sessionID, TurnID: "turn-next", Response: "answer"})
		}, func(id string) error {
			if id != sessionID {
				t.Fatalf("saved session ID = %q", id)
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !strings.Contains(output.String(), "answer") || !strings.Contains(output.String(), "state=working:app=zcode") {
		t.Fatalf("resume task calls=%d output=%q", calls, output.String())
	}
}

func TestClassifyZcodeCLIErrorReturnsOnlySafeBillingAndRateLimitGuidance(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, want string
	}{
		{
			"bracketed billing code",
			"request failed: [1113] body=private details x-api-key: sk-secret HTTP/1.1 429 Too Many Requests",
			"Personal Coding Plan",
		},
		{"structured code field", `response {"code":"1113","message":"private body"}`, "Personal Coding Plan"},
		{"quoted code field", `provider failure code: '1113' header=secret`, "Personal Coding Plan"},
		{"HTTP rate limit", "HTTP/1.1 429 Too Many Requests\nRetry-After: 30\nkey=secret", "rate limit"},
		{"structured status", `response {"status":429,"message":"too many requests"}`, "rate limit"},
		{"plain status field", "statusCode: 429 body=private", "rate limit"},
		{"unrelated numbers", "prompt mentioned [1113], retry count=429, token=secret", "request failed"},
		{"unrelated billing tag", "API catalog: [1113] is a model identifier", "request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyZcodeCLIError([]byte(tc.stderr)).Error()
			if !strings.Contains(got, tc.want) {
				t.Fatalf("classification = %q, want %q", got, tc.want)
			}
			for _, secret := range []string{"private details", "private body", "sk-secret", "secret", "Retry-After", "429 Too Many Requests"} {
				if strings.Contains(got, secret) {
					t.Fatalf("classification leaked %q: %q", secret, got)
				}
			}
		})
	}
}

func TestRunZcodeJSONCommandClassifiesFakeCLIErrorWithoutLeakingStderr(t *testing.T) {
	stderr := "request failed: [1113] x-api-key: sk-private body=provider details"
	cmd := exec.Command("sh", "-c", "printf '%s' \"$FAKE_ZCODE_STDERR\" >&2; exit 1")
	cmd.Env = []string{"FAKE_ZCODE_STDERR=" + stderr}
	_, err := runZcodeJSONCommand(cmd)
	if err == nil || !strings.Contains(err.Error(), "Personal Coding Plan") {
		t.Fatalf("classified fake CLI error = %v", err)
	}
	for _, secret := range []string{"sk-private", "provider details", "x-api-key", "body="} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("fake CLI error leaked %q: %v", secret, err)
		}
	}
}

func TestZcodeInteractiveLoopReportsTurnFailure(t *testing.T) {
	var output, errorOutput bytes.Buffer
	saved := false
	err := runZcodeInteractiveLoop("initial task", "", "", t.TempDir(), "GLM-5.3-Flash", "low",
		strings.NewReader(""), &output, &errorOutput, func(string, string) ([]byte, error) {
			return nil, os.ErrPermission
		}, func(string) error { saved = true; return nil })
	if err == nil || saved {
		t.Fatalf("failed turn result = %v, session saved = %t", err, saved)
	}
	if !strings.Contains(output.String(), "state=error:app=zcode") || errorOutput.Len() == 0 {
		t.Fatalf("failure did not report OSC error and text: output=%q stderr=%q", output.String(), errorOutput.String())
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

func TestSanitizeZcodeResponseRemovesTerminalControlsAndBoundsOutput(t *testing.T) {
	got := sanitizeZcodeResponse("hello\x1b]52;c;secret\x07\x1b[31mred\x1b[0m\x00\u009b\nnext", 9)
	if strings.ContainsAny(got, "\x1b\x00\x07") || len(got) > 9 {
		t.Fatalf("unsafe or unbounded response: %q", got)
	}
	if got != "hellored\n" {
		t.Fatalf("unexpected sanitized response: %q", got)
	}
}
