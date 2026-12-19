package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	zcodeTestModel    = "GLM-5.3-Flash"
	zcodeTestEffort   = "low"
	zcodeTestSession  = "sess_123e4567-e89b-12d3-a456-426614174000"
	zcodeTestSessionB = "sess_01234567-89ab-cdef-0123-456789abcdef"
)

// zcodeTestEvents records OSC 7501 status reports and session saves in one
// ordered log, and signals each status so tests can await lifecycle phases.
type zcodeTestEvents struct {
	mu      sync.Mutex
	log     []string
	saveErr bool
	saved   chan string
	worked  chan struct{}
	idle    chan struct{}
	blocked chan struct{}
	failed  chan struct{}
}

func newZcodeTestEvents() *zcodeTestEvents {
	return &zcodeTestEvents{
		saved:   make(chan string, 8),
		worked:  make(chan struct{}, 8),
		idle:    make(chan struct{}, 8),
		blocked: make(chan struct{}, 8),
		failed:  make(chan struct{}, 8),
	}
}

func (e *zcodeTestEvents) Write(p []byte) (int, error) {
	const marker = "\x1b]7501;state="
	state := ""
	if s := string(p); strings.HasPrefix(s, marker) {
		if end := strings.IndexByte(s[len(marker):], ':'); end >= 0 {
			state = s[len(marker) : len(marker)+end]
		}
	}
	e.mu.Lock()
	e.log = append(e.log, "status:"+state)
	switch state {
	case "working":
		e.worked <- struct{}{}
	case "idle":
		e.idle <- struct{}{}
	case "blocked":
		e.blocked <- struct{}{}
	case "error":
		e.failed <- struct{}{}
	}
	e.mu.Unlock()
	return len(p), nil
}

func (e *zcodeTestEvents) saveSession(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.saveErr {
		return errors.New("injected save failure")
	}
	e.log = append(e.log, "save:"+id)
	e.saved <- id
	return nil
}

func (e *zcodeTestEvents) setSaveErr() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.saveErr = true
}

func (e *zcodeTestEvents) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.log...)
}

func zcodeLogCount(log []string, prefix string) int {
	n := 0
	for _, entry := range log {
		if strings.HasPrefix(entry, prefix) {
			n++
		}
	}
	return n
}

// zcodeTestInput records what the observer wrote to the fake terminal, with
// write timestamps so paste/Enter delays can be asserted.
type zcodeTestWrite struct {
	data string
	at   time.Time
}

type zcodeTestInput struct {
	mu     sync.Mutex
	writes []zcodeTestWrite
}

func (w *zcodeTestInput) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes = append(w.writes, zcodeTestWrite{data: string(p), at: time.Now()})
	w.mu.Unlock()
	return len(p), nil
}

func (w *zcodeTestInput) snapshot() []zcodeTestWrite {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]zcodeTestWrite(nil), w.writes...)
}

func (w *zcodeTestInput) text() string {
	var b strings.Builder
	for _, write := range w.snapshot() {
		b.WriteString(write.data)
	}
	return b.String()
}

type zcodeFuncWriter func([]byte) (int, error)

func (f zcodeFuncWriter) Write(p []byte) (int, error) { return f(p) }

func writeZcodeTestEvent(t *testing.T, path, event, session, turn string) {
	t.Helper()
	line, err := json.Marshal(map[string]string{"event": event, "sessionId": session, "turnId": turn})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	appendZcodeTestBytes(t, path, append(line, '\n'))
}

func appendZcodeTestBytes(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func awaitZcode[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func awaitZcodeInput(t *testing.T, inp *zcodeTestInput, d time.Duration, fragment string) []zcodeTestWrite {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		if strings.Contains(inp.text(), fragment) {
			return inp.snapshot()
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal input never contained %q within %s", fragment, d)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertNoZcodeInput(t *testing.T, inp *zcodeTestInput, d time.Duration, fragment string) {
	t.Helper()
	time.Sleep(d)
	if strings.Contains(inp.text(), fragment) {
		t.Fatalf("terminal input contained %q before it was expected", fragment)
	}
}

func zcodeReadyFires(z *zcodeTerminal, d time.Duration) bool {
	select {
	case <-z.ready:
		return true
	case <-time.After(d):
		return false
	}
}

// zcodeMonitorTest is one observer wired to a simulated CLI: readiness has
// been driven through observeOutput and monitor is already running.
type zcodeMonitorTest struct {
	t        *testing.T
	state    string
	logPath  string
	ev       *zcodeTestEvents
	inp      *zcodeTestInput
	stop     chan struct{}
	done     chan error
	stopOnce sync.Once
}

func startZcodeMonitorTest(t *testing.T, task, session, model, effort string, prepare func(state string)) *zcodeMonitorTest {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	logPath := filepath.Join(state, "zcode", "cli", "log", "zcode-2026-12-17.jsonl")
	if prepare != nil {
		prepare(state)
	}
	ev := newZcodeTestEvents()
	z, err := newZcodeTerminal(state, task, session, model, effort, ev, ev.saveSession)
	if err != nil {
		t.Fatalf("newZcodeTerminal: %v", err)
	}
	z.observeOutput([]byte("\x1b[?2004h"))              // OpenTUI enables bracketed paste
	z.observeOutput([]byte("model: " + model + "\r\n")) // model footer renders
	m := &zcodeMonitorTest{
		t:       t,
		state:   state,
		logPath: logPath,
		ev:      ev,
		inp:     &zcodeTestInput{},
		stop:    make(chan struct{}),
		done:    make(chan error, 1),
	}
	go func() {
		defer close(m.done)
		m.done <- z.runMonitor(m.inp, m.stop, zcodeTimeouts{
			catalog: 1200 * time.Millisecond, turnStart: 800 * time.Millisecond, verify: 400 * time.Millisecond,
		})
	}()
	t.Cleanup(func() {
		m.stopMonitor()
		awaitZcode(t, m.done, "monitor shutdown")
	})
	return m
}

func (m *zcodeMonitorTest) appendEvent(event, session, turn string) {
	writeZcodeTestEvent(m.t, m.logPath, event, session, turn)
}

func (m *zcodeMonitorTest) stopMonitor() {
	m.stopOnce.Do(func() { close(m.stop) })
}

func TestZcodeOrchestratorFollowsLiveSessionChanges(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "zcode", "cli", "log", "zcode-test.jsonl")
	writeZcodeTestEvent(t, path, "turn.started", "previous", "old")
	ev := newZcodeTestEvents()
	z, err := newZcodeOrchestrator(root, "", ev)
	if err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- z.monitor(io.Discard, stop) }()
	defer func() {
		close(stop)
		if err := awaitZcode(t, done, "monitor shutdown"); err != nil {
			t.Fatal(err)
		}
	}()
	z.observeOutput([]byte("\x1b[?2004hType a pro"))
	z.observeOutput([]byte("mpt"))
	awaitZcode(t, ev.idle, "composer ready")
	writeZcodeTestEvent(t, path, "turn.started", "first", "a")
	awaitZcode(t, ev.worked, "first turn")
	writeZcodeTestEvent(t, path, "turn.started", "second", "b")
	writeZcodeTestEvent(t, path, "turn.completed", "first", "a")
	writeZcodeTestEvent(t, path, "turn.failed", "second", "b")
	awaitZcode(t, ev.failed, "second turn")
	writeZcodeTestEvent(t, path, "turn.started", "second", "c")
	writeZcodeTestEvent(t, path, "turn.completed", "second", "c")
	awaitZcode(t, ev.idle, "retry completed")
	want := []string{"status:idle", "status:working", "status:working", "status:error", "status:working", "status:idle"}
	if got := ev.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("orchestrator reported %v, want %v", got, want)
	}
}

func TestZcodeOrchestratorFirstPrompt(t *testing.T) {
	root := t.TempDir()
	if _, err := newZcodeOrchestrator(root, "a\x1b[201~\rb", io.Discard); err == nil {
		t.Fatal("accepted a task containing terminal controls")
	}
	z, err := newZcodeOrchestrator(root, "one\r\ntwo", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	inp := &zcodeTestInput{}
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- z.monitor(inp, stop) }()
	defer func() {
		close(stop)
		if err := awaitZcode(t, done, "monitor shutdown"); err != nil {
			t.Fatal(err)
		}
	}()
	z.observeOutput([]byte("\x1b[?2004hType a prompt"))
	z.observeOutput([]byte("Type a prompt"))
	awaitZcodeInput(t, inp, 2*time.Second, "\r")
	if got := inp.text(); got != "\x1b[200~one\ntwo\x1b[201~\r" {
		t.Fatalf("initial prompt = %q", got)
	}
}

func TestZcodeTerminalConstructorRejectsUnsafeTasks(t *testing.T) {
	valid := func(model, effort, task string) error {
		_, err := newZcodeTerminal(filepath.Join(t.TempDir(), "state"), task, "", model, effort, io.Discard, func(string) error { return nil })
		return err
	}
	if err := valid("", zcodeTestEffort, "task"); err == nil {
		t.Error("empty model accepted")
	}
	if err := valid(zcodeTestModel, "", "task"); err == nil {
		t.Error("empty effort accepted")
	}
	// Control sequences other than \n and \t must be rejected so a crafted
	// task cannot inject paste-end or escape sequences into the composer.
	// (Bare CR is normalized to a newline before this check.)
	for name, task := range map[string]string{
		"escape sequence": "\x1b[201~inject\x1b[200~",
		"OSC prefix":      "\x1b]0;title\x07task",
		"NUL byte":        "a\x00b",
		"oversized":       strings.Repeat("x", 64<<10+1),
		"invalid UTF-8":   "bad\xffutf8",
	} {
		if err := valid(zcodeTestModel, zcodeTestEffort, task); err == nil {
			t.Errorf("%s task accepted", name)
		}
	}
	if err := valid(zcodeTestModel, zcodeTestEffort, strings.Repeat("x", 64<<10)); err != nil {
		t.Errorf("task at the 64KiB boundary rejected: %v", err)
	}
	z, err := newZcodeTerminal(filepath.Join(t.TempDir(), "state"), "crlf\r\nmixed\rtail\nkept\ttab", "", zcodeTestModel, zcodeTestEffort, io.Discard, func(string) error { return nil })
	if err != nil {
		t.Fatalf("line-break and tab task rejected: %v", err)
	}
	if want := "crlf\nmixed\ntail\nkept\ttab"; z.task != want {
		t.Errorf("task normalization: got %q, want %q", z.task, want)
	}
}

func TestZcodeTerminalSnapshotSkipsPastLogEvents(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	logPath := filepath.Join(state, "zcode", "cli", "log", "zcode-2026-12-17.jsonl")
	writeZcodeTestEvent(t, logPath, "turn.started", zcodeTestSession, "turn-1")
	writeZcodeTestEvent(t, logPath, "turn.completed", zcodeTestSession, "turn-1")
	z, err := newZcodeTerminal(state, "task", "", zcodeTestModel, zcodeTestEffort, io.Discard, func(string) error { return nil })
	if err != nil {
		t.Fatalf("newZcodeTerminal: %v", err)
	}
	// Written after the snapshot: the only events this run may observe.
	// The second line is a genuinely malformed record; it must be skipped
	// without stalling the cursor.
	writeZcodeTestEvent(t, logPath, "app.booted", zcodeTestSession, "")
	appendZcodeTestBytes(t, logPath, []byte(`{"event":"turn.started","sessionId":"`+zcodeTestSession+"\n"))
	writeZcodeTestEvent(t, logPath, "turn.started", zcodeTestSession, "turn-2")
	var got []zcodeTurnEvent
	if err := z.readEvents(func(e zcodeTurnEvent) { got = append(got, e) }); err != nil {
		t.Fatalf("readEvents: %v", err)
	}
	if len(got) != 1 || got[0].Event != "turn.started" || got[0].SessionID != zcodeTestSession || got[0].TurnID != "turn-2" {
		t.Fatalf("snapshot replayed past or unparseable events: %+v", got)
	}
	got = nil
	if err := z.readEvents(func(e zcodeTurnEvent) { got = append(got, e) }); err != nil {
		t.Fatalf("second readEvents: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("events redelivered after the cursor advanced: %+v", got)
	}
}

func TestZcodeTerminalReadEventsAcrossPartialWritesRotationAndTruncation(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	logDir := filepath.Join(state, "zcode", "cli", "log")
	pathA := filepath.Join(logDir, "zcode-a.jsonl")
	pathB := filepath.Join(logDir, "zcode-b.jsonl")
	writeZcodeTestEvent(t, filepath.Join(logDir, "unrelated.jsonl"), "turn.started", zcodeTestSession, "other")
	z, err := newZcodeTerminal(state, "", "", zcodeTestModel, zcodeTestEffort, io.Discard, func(string) error { return nil })
	if err != nil {
		t.Fatalf("newZcodeTerminal: %v", err)
	}
	collect := func() []zcodeTurnEvent {
		var got []zcodeTurnEvent
		if err := z.readEvents(func(e zcodeTurnEvent) { got = append(got, e) }); err != nil {
			t.Fatalf("readEvents: %v", err)
		}
		return got
	}

	writeZcodeTestEvent(t, pathA, "turn.started", zcodeTestSession, "turn-1")
	if got := collect(); len(got) != 1 || got[0].TurnID != "turn-1" {
		t.Fatalf("first complete event not delivered: %+v", got)
	}
	// A partial write is revisited only once the CLI flushes the rest.
	appendZcodeTestBytes(t, pathA, []byte(`{"event":"turn.completed","sessionId":"`+zcodeTestSession+`","turnId":"turn-1"`))
	if got := collect(); len(got) != 0 {
		t.Fatalf("partial line delivered before its newline: %+v", got)
	}
	appendZcodeTestBytes(t, pathA, []byte("}\n"))
	if got := collect(); len(got) != 1 || got[0].Event != "turn.completed" || got[0].TurnID != "turn-1" {
		t.Fatalf("completed partial line not delivered: %+v", got)
	}
	// Daily rotation: a brand new log file is read from its start.
	writeZcodeTestEvent(t, pathB, "turn.started", zcodeTestSession, "turn-2")
	if got := collect(); len(got) != 1 || got[0].TurnID != "turn-2" {
		t.Fatalf("rotated file event not delivered: %+v", got)
	}
	// In-place truncation rewinds the cursor even though the inode is unchanged.
	if err := os.Truncate(pathA, 0); err != nil {
		t.Fatal(err)
	}
	appendZcodeTestBytes(t, pathA, []byte("rewritten-junk\n"))
	writeZcodeTestEvent(t, pathA, "turn.failed", zcodeTestSession, "turn-3")
	if got := collect(); len(got) != 1 || got[0].Event != "turn.failed" || got[0].TurnID != "turn-3" {
		t.Fatalf("truncated file not reread from its start: %+v", got)
	}
	// Recreated file under the same name gets a fresh cursor via SameFile.
	if err := os.Rename(pathB, filepath.Join(logDir, "zcode-b.rotated")); err != nil {
		t.Fatal(err)
	}
	appendZcodeTestBytes(t, pathB, []byte("junk\n"))
	writeZcodeTestEvent(t, pathB, "turn.started", zcodeTestSession, "turn-4")
	if got := collect(); len(got) != 1 || got[0].TurnID != "turn-4" {
		t.Fatalf("recreated file not reread from its start: %+v", got)
	}
	// A line exceeding the 1MiB read window is dropped whole; the next real
	// event after its tail must still be delivered.
	appendZcodeTestBytes(t, pathB, []byte(strings.Repeat("q", 1<<20)))
	if got := collect(); len(got) != 0 {
		t.Fatalf("oversized line delivered: %+v", got)
	}
	appendZcodeTestBytes(t, pathB, []byte("\n"))
	writeZcodeTestEvent(t, pathB, "turn.started", zcodeTestSession, "turn-5")
	got := collect()
	if len(got) != 1 || got[0].TurnID != "turn-5" {
		t.Fatalf("event after oversized line not delivered: %+v", got)
	}
	if got := collect(); len(got) != 0 {
		t.Fatalf("events redelivered: %+v", got)
	}
}

func TestZcodeTerminalReadEventsIgnoresSymlinkedLogs(t *testing.T) {
	t.Run("missing directories", func(t *testing.T) {
		z, err := newZcodeTerminal(filepath.Join(t.TempDir(), "absent"), "task", "", zcodeTestModel, zcodeTestEffort, io.Discard, func(string) error { return nil })
		if err != nil {
			t.Fatalf("newZcodeTerminal: %v", err)
		}
		if err := z.readEvents(func(zcodeTurnEvent) { t.Error("event delivered without a log directory") }); err != nil {
			t.Errorf("missing log directory returned an error: %v", err)
		}
	})
	t.Run("symlinked log file", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		logDir := filepath.Join(state, "zcode", "cli", "log")
		if err := os.MkdirAll(logDir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside.jsonl")
		writeZcodeTestEvent(t, outside, "turn.started", zcodeTestSession, "turn-1")
		if err := os.Symlink(outside, filepath.Join(logDir, "zcode-link.jsonl")); err != nil {
			t.Fatal(err)
		}
		z, err := newZcodeTerminal(state, "task", "", zcodeTestModel, zcodeTestEffort, io.Discard, func(string) error { return nil })
		if err != nil {
			t.Fatalf("newZcodeTerminal: %v", err)
		}
		if err := z.readEvents(func(zcodeTurnEvent) { t.Error("event delivered through a symlinked log") }); err != nil {
			t.Errorf("symlinked log file returned an error: %v", err)
		}
	})
	t.Run("symlinked log directory", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		logDir := filepath.Join(state, "zcode", "cli", "log")
		if err := os.MkdirAll(logDir, 0o700); err != nil {
			t.Fatal(err)
		}
		z, err := newZcodeTerminal(state, "task", "", zcodeTestModel, zcodeTestEffort, io.Discard, func(string) error { return nil })
		if err != nil {
			t.Fatalf("newZcodeTerminal: %v", err)
		}
		outside := t.TempDir()
		if err := os.RemoveAll(logDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, logDir); err != nil {
			t.Fatal(err)
		}
		if err := z.readEvents(func(zcodeTurnEvent) {}); err == nil {
			t.Fatal("symlinked log directory accepted")
		}
	})
}

func TestZcodeObserveOutputReadinessAcrossChunks(t *testing.T) {
	newTerminal := func() *zcodeTerminal {
		t.Helper()
		z, err := newZcodeTerminal(filepath.Join(t.TempDir(), "state"), "task", "", zcodeTestModel, zcodeTestEffort, io.Discard, func(string) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return z
	}
	z := newTerminal()
	z.observeOutput([]byte(zcodeTestModel))
	if zcodeReadyFires(z, 150*time.Millisecond) {
		t.Fatal("model footer alone enabled readiness before bracketed paste")
	}
	z.observeOutput([]byte("\x1b[?2004h"))
	if !zcodeReadyFires(z, 2*time.Second) {
		t.Fatal("readiness did not fire once paste and model were both seen")
	}

	z = newTerminal()
	z.observeOutput([]byte("\x1b[?2004")) // partial paste sequence
	if zcodeReadyFires(z, 150*time.Millisecond) {
		t.Fatal("partial paste sequence enabled readiness")
	}
	z.observeOutput([]byte("h"))
	if zcodeReadyFires(z, 150*time.Millisecond) {
		t.Fatal("paste alone enabled readiness without the model footer")
	}
	z.observeOutput([]byte(zcodeTestModel))
	if !zcodeReadyFires(z, 2*time.Second) {
		t.Fatal("readiness did not fire after the split paste sequence and model")
	}

	// The model footer itself split across reads, with the first half pushed
	// through the 256-byte frame window.
	z = newTerminal()
	z.observeOutput([]byte("\x1b[?2004h"))
	z.observeOutput([]byte(strings.Repeat(".", 300) + "GLM-"))
	if zcodeReadyFires(z, 150*time.Millisecond) {
		t.Fatal("partial model footer enabled readiness")
	}
	z.observeOutput([]byte("5.3-Flash"))
	if !zcodeReadyFires(z, 2*time.Second) {
		t.Fatal("readiness did not fire for a model split across chunked reads")
	}

	// After readiness, later output must not double-close the channel.
	z = newTerminal()
	z.observeOutput([]byte("\x1b[?2004h" + zcodeTestModel))
	if !zcodeReadyFires(z, 2*time.Second) {
		t.Fatal("readiness did not fire")
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("observeOutput after readiness panicked: %v", r)
			}
		}()
		z.observeOutput([]byte("more output"))
	}()

	var reported []byte
	zr := newTerminal()
	zr.status = zcodeFuncWriter(func(p []byte) (int, error) { reported = append(reported, p...); return len(p), nil })
	zr.report("working")
	if want := "\x1b]7501;state=working:app=zcode\x07"; string(reported) != want {
		t.Errorf("report payload: got %q, want %q", reported, want)
	}
}

func TestSubmitZcodePromptWrapsPasteAndDelaysEnter(t *testing.T) {
	inp := &zcodeTestInput{}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- submitTerminalPrompt(inp, "hello\nworld", stop) }()
	writes := awaitZcodeInput(t, inp, 2*time.Second, "\r")
	if err := awaitZcode(t, done, "completion"); err != nil {
		t.Fatalf("submitTerminalPrompt: %v", err)
	}
	if len(writes) != 2 {
		t.Fatalf("expected paste payload then Enter, got %d writes: %q", len(writes), writes[0].data)
	}
	if want := "\x1b[200~hello\nworld\x1b[201~"; writes[0].data != want {
		t.Errorf("paste payload: got %q, want %q", writes[0].data, want)
	}
	if writes[1].data != "\r" {
		t.Errorf("Enter write: got %q, want %q", writes[1].data, "\r")
	}
	if delay := writes[1].at.Sub(writes[0].at); delay < 150*time.Millisecond {
		t.Errorf("Enter sent %s after the paste; OpenTUI needs the 150ms commit delay", delay)
	}

	// A stopped observer abandons the draft without pressing Enter.
	inp2 := &zcodeTestInput{}
	stop2 := make(chan struct{})
	close(stop2)
	done2 := make(chan error, 1)
	go func() { done2 <- submitTerminalPrompt(inp2, "abandoned", stop2) }()
	if err := awaitZcode(t, done2, "completion"); err != nil {
		t.Fatalf("stopped submitTerminalPrompt: %v", err)
	}
	if text := inp2.text(); strings.Contains(text, "\r") {
		t.Errorf("stopped submit still pressed Enter: %q", text)
	}
}

func TestZcodeTerminalMonitorTurnLifecycleAndFollowUp(t *testing.T) {
	m := startZcodeMonitorTest(t, "do the thing", "", zcodeTestModel, zcodeTestEffort, nil)
	writeTestZcodeModelIO(t, m.state, zcodeTestSession, "turn-1", zcodeTestModel, zcodeTestEffort)

	// The first task must wait for the MCP startup signal, or its requests
	// would race the still-loading tool catalog.
	assertNoZcodeInput(t, m.inp, 600*time.Millisecond, "\x1b[200~do the thing")
	m.appendEvent("mcp.startup.completed", zcodeTestSession, "")
	awaitZcodeInput(t, m.inp, 5*time.Second, "\x1b[200~do the thing\x1b[201~")
	awaitZcodeInput(t, m.inp, 5*time.Second, "\r")

	// Unusable identities must never drive the lifecycle.
	m.appendEvent("turn.started", "junk-session", "t0")
	m.appendEvent("turn.started", zcodeTestSession, "")
	m.appendEvent("turn.completed", zcodeTestSession, "turn-0") // no active turn yet
	m.appendEvent("turn.started", zcodeTestSession, "turn-1")
	awaitZcode(t, m.ev.worked, "working")
	if saves := zcodeLogCount(m.ev.snapshot(), "save:"); saves != 0 {
		t.Errorf("saved before a verifiable turn completed: %d saves", saves)
	}

	// A completion for another turn must not finish the active one.
	m.appendEvent("turn.completed", zcodeTestSession, "turn-999")
	m.appendEvent("turn.completed", zcodeTestSession, "turn-1")
	if id := awaitZcode(t, m.ev.saved, "saved session"); id != zcodeTestSession {
		t.Fatalf("saved session %q, want %q", id, zcodeTestSession)
	}
	awaitZcode(t, m.ev.idle, "idle")
	log := m.ev.snapshot()
	if wi, si, ii := slices.Index(log, "status:working"), slices.Index(log, "save:"+zcodeTestSession), slices.Index(log, "status:idle"); wi < 0 || si < 0 || ii < 0 || wi >= si || si >= ii {
		t.Errorf("expected working → save → idle order, got %v", log)
	}

	// Follow-up turn: state resets and the cycle repeats end to end.
	appendTestZcodeModelIO(t, filepath.Join(m.state, "zcode", "cli", "rollout", "model-io-"+zcodeTestSession+".jsonl"),
		zcodeTestSession, "turn-2", "zai-api", zcodeTestModel, zcodeTestEffort)
	m.appendEvent("turn.started", zcodeTestSession, "turn-2")
	awaitZcode(t, m.ev.worked, "second working")
	m.appendEvent("turn.completed", zcodeTestSession, "turn-2")
	if id := awaitZcode(t, m.ev.saved, "saved session"); id != zcodeTestSession {
		t.Fatalf("follow-up saved session %q, want %q", id, zcodeTestSession)
	}
	awaitZcode(t, m.ev.idle, "second idle")
	log = m.ev.snapshot()
	if n := zcodeLogCount(log, "save:"); n != 2 {
		t.Errorf("expected two saves after the follow-up turn, got %d", n)
	}
	if n := zcodeLogCount(log, "status:idle"); n != 2 {
		t.Errorf("expected two idle reports after the follow-up turn, got %d", n)
	}

	m.stopMonitor()
	if err := awaitZcode(t, m.done, "completion"); err != nil {
		t.Errorf("monitor returned %v on stop, want nil", err)
	}
}

func TestZcodeTerminalMonitorResumesSavedSessionBeforeFollowUp(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	ev := newZcodeTestEvents()
	// A saved session is refused without a verifiable model I/O record.
	if _, err := newZcodeTerminal(state, "follow up", zcodeTestSession, zcodeTestModel, zcodeTestEffort, ev, ev.saveSession); err == nil || !strings.Contains(err.Error(), "handoff") {
		t.Fatalf("saved session without model I/O accepted (err=%v)", err)
	}
	m := startZcodeMonitorTest(t, "follow up", zcodeTestSession, zcodeTestModel, zcodeTestEffort, func(state string) {
		writeTestZcodeModelIO(t, state, zcodeTestSession, "turn-9", zcodeTestModel, zcodeTestEffort)
	})
	awaitZcodeInput(t, m.inp, 5*time.Second, "\x1b[200~/resume "+zcodeTestSession+"\x1b[201~")
	awaitZcodeInput(t, m.inp, 5*time.Second, "\r")
	// Only the restored session's own catalog signal may end the wait.
	m.appendEvent("session.resumed", zcodeTestSessionB, "r0")
	m.appendEvent("session.resumed", zcodeTestSession, "r1")
	resumedAt := time.Now()
	m.appendEvent("mcp.startup.completed", zcodeTestSessionB, "")
	assertNoZcodeInput(t, m.inp, 600*time.Millisecond, "\x1b[200~follow up")
	m.appendEvent("mcp.startup.completed", zcodeTestSession, "")
	writes := awaitZcodeInput(t, m.inp, 5*time.Second, "\x1b[200~follow up\x1b[201~")
	var taskAt time.Time
	for _, w := range writes {
		if strings.Contains(w.data, "\x1b[200~follow up") {
			taskAt = w.at
			break
		}
	}
	if pause := taskAt.Sub(resumedAt); pause < 400*time.Millisecond {
		t.Errorf("follow-up submitted %s after restore; the composer needs the 400ms settle pause", pause)
	}

	// Events for other sessions never drive this worker's lifecycle.
	m.appendEvent("turn.started", zcodeTestSessionB, "turn-b1")
	m.appendEvent("turn.completed", zcodeTestSessionB, "turn-b1")
	m.appendEvent("turn.started", zcodeTestSession, "turn-10")
	awaitZcode(t, m.ev.worked, "working")
	appendTestZcodeModelIO(t, filepath.Join(m.state, "zcode", "cli", "rollout", "model-io-"+zcodeTestSession+".jsonl"),
		zcodeTestSession, "turn-10", "zai-api", zcodeTestModel, zcodeTestEffort)
	m.appendEvent("turn.completed", zcodeTestSession, "turn-10")
	if id := awaitZcode(t, m.ev.saved, "saved session"); id != zcodeTestSession {
		t.Fatalf("saved session %q, want %q", id, zcodeTestSession)
	}
	awaitZcode(t, m.ev.idle, "idle")
	log := m.ev.snapshot()
	if n := zcodeLogCount(log, "save:"); n != 1 {
		t.Errorf("expected exactly one save, got %d: %v", n, log)
	}

	m.stopMonitor()
	if err := awaitZcode(t, m.done, "completion"); err != nil {
		t.Errorf("monitor returned %v on stop, want nil", err)
	}
}

func TestZcodeTerminalMonitorTaskWaitsBoundedWithoutMCPSignal(t *testing.T) {
	// A stalled MCP server must not hold an otherwise usable terminal
	// forever: without any startup signal, the fallback deadline ends the
	// wait and an empty task leaves the composer idle.
	m := startZcodeMonitorTest(t, "", "", zcodeTestModel, zcodeTestEffort, nil)
	select {
	case <-m.ev.idle:
		t.Fatal("idle reported before the MCP startup fallback deadline")
	case <-time.After(600 * time.Millisecond):
	}
	awaitZcode(t, m.ev.idle, "idle after the MCP fallback deadline")
}

func TestZcodeTerminalUnacknowledgedTaskKeepsComposerOpen(t *testing.T) {
	m := startZcodeMonitorTest(t, "one delivery", "", zcodeTestModel, zcodeTestEffort, nil)
	m.appendEvent("mcp.startup.failed", zcodeTestSession, "")
	awaitZcode(t, m.ev.blocked, "a task that did not start a turn")
	if got := m.inp.text(); got != "\x1b[200~one delivery\x1b[201~\r" {
		t.Fatalf("unexpected task delivery: %q", got)
	}
	m.appendEvent("turn.started", zcodeTestSession, "delayed")
	awaitZcode(t, m.ev.worked, "delayed start")
}

func TestZcodeTerminalFailureBeforeTurnStart(t *testing.T) {
	m := startZcodeMonitorTest(t, "one delivery", "", zcodeTestModel, zcodeTestEffort, nil)
	m.appendEvent("mcp.startup.completed", zcodeTestSession, "")
	awaitZcodeInput(t, m.inp, 5*time.Second, "\r")
	m.appendEvent("turn.failed", zcodeTestSession, "creation-failure")
	awaitZcode(t, m.ev.failed, "model creation error")
	if log := m.ev.snapshot(); !slices.Equal(log, []string{"status:error"}) {
		t.Fatalf("unexpected lifecycle after model creation failure: %v", log)
	}
}

func TestZcodeTerminalMonitorRequiresVerifiedModelIOBeforeIdle(t *testing.T) {
	t.Run("effort mismatch", func(t *testing.T) {
		m := startZcodeMonitorTest(t, "task", "", zcodeTestModel, zcodeTestEffort, func(state string) {
			writeTestZcodeModelIO(t, state, zcodeTestSession, "turn-1", zcodeTestModel, "high")
		})
		m.appendEvent("mcp.startup.completed", zcodeTestSession, "")
		awaitZcodeInput(t, m.inp, 5*time.Second, "\r")
		m.appendEvent("turn.started", zcodeTestSession, "turn-1")
		awaitZcode(t, m.ev.worked, "working")
		m.appendEvent("turn.completed", zcodeTestSession, "turn-1")
		err := awaitZcode(t, m.done, "completion")
		if err == nil {
			t.Fatal("monitor reported a turn whose model I/O effort mismatched")
		}
		log := m.ev.snapshot()
		if zcodeLogCount(log, "save:") != 0 || zcodeLogCount(log, "status:idle") != 0 {
			t.Errorf("unverified turn was saved or reported idle: %v", log)
		}
	})
	t.Run("torn final record", func(t *testing.T) {
		m := startZcodeMonitorTest(t, "task", "", zcodeTestModel, zcodeTestEffort, func(state string) {
			writeTestZcodeModelIO(t, state, zcodeTestSession, "turn-1", zcodeTestModel, zcodeTestEffort)
			path := filepath.Join(state, "zcode", "cli", "rollout", "model-io-"+zcodeTestSession+".jsonl")
			// A later complete-but-damaged record must invalidate the stale
			// matching record instead of letting it stand in for the turn.
			appendZcodeTestBytes(t, path, []byte(`{"type":"model_io","querySource":"main_turn"`+"\n"))
		})
		m.appendEvent("mcp.startup.completed", zcodeTestSession, "")
		awaitZcodeInput(t, m.inp, 5*time.Second, "\r")
		m.appendEvent("turn.started", zcodeTestSession, "turn-1")
		awaitZcode(t, m.ev.worked, "working")
		m.appendEvent("turn.completed", zcodeTestSession, "turn-1")
		err := awaitZcode(t, m.done, "completion")
		if err == nil {
			t.Fatal("monitor accepted a stale matching record behind a damaged one")
		}
		if !strings.Contains(err.Error(), "verify") {
			t.Errorf("unexpected monitor error: %v", err)
		}
		log := m.ev.snapshot()
		if zcodeLogCount(log, "save:") != 0 || zcodeLogCount(log, "status:idle") != 0 {
			t.Errorf("unverified turn was saved or reported idle: %v", log)
		}
	})
}

func TestZcodeTerminalMonitorSurfacesSaveFailure(t *testing.T) {
	m := startZcodeMonitorTest(t, "task", "", zcodeTestModel, zcodeTestEffort, nil)
	writeTestZcodeModelIO(t, m.state, zcodeTestSession, "turn-1", zcodeTestModel, zcodeTestEffort)
	m.appendEvent("mcp.startup.completed", zcodeTestSession, "")
	awaitZcodeInput(t, m.inp, 5*time.Second, "\r")
	m.appendEvent("turn.started", zcodeTestSession, "turn-1")
	awaitZcode(t, m.ev.worked, "working")
	m.ev.setSaveErr()
	m.appendEvent("turn.completed", zcodeTestSession, "turn-1")
	err := awaitZcode(t, m.done, "completion")
	if err == nil || !strings.Contains(err.Error(), "save ZCode session") {
		t.Fatalf("save failure not surfaced to the monitor: %v", err)
	}
	log := m.ev.snapshot()
	if zcodeLogCount(log, "status:idle") != 0 {
		t.Errorf("idle reported despite the failed save: %v", log)
	}
	if len(m.ev.saved) != 0 {
		t.Errorf("failed save recorded a session: %v", log)
	}
}
