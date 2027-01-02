package main

import (
	"bytes"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOSC7501OversizedFrameDroppedDuringStartup(t *testing.T) {
	var out bytes.Buffer
	f := newOSC7501StartupFilter(&out)
	// Terminated frame exceeding osc7501MaxBufSize must be dropped during startup.
	bigFrame := osc7501Prefix + "state=idle:" + strings.Repeat("x", osc7501MaxBufSize) + "\x07"
	if n, err := f.Write([]byte("before" + bigFrame + "after")); err != nil || n == 0 {
		t.Fatalf("Write failed: n=%d err=%v", n, err)
	}
	if err := f.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "beforeafter" {
		t.Fatalf("expected oversized OSC 7501 frame dropped during startup, got %q", got)
	}
}

func TestLockedWriterConcurrentWrites(t *testing.T) {
	var buf bytes.Buffer
	lw := &lockedWriter{w: &buf}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, _ = io.WriteString(lw, "abcdef")
			}
		}()
	}
	wg.Wait()
	if buf.Len() != 8*50*6 {
		t.Fatalf("unexpected byte count %d", buf.Len())
	}
}

func TestRunInteractiveTerminalDoesNotHangOnOrphanSlaveFD(t *testing.T) {
	// Spawn a background child that inherits stdout/stderr (the PTY slave)
	// and sleeps longer than the bounded drain timeout, while the leader exits quickly.
	cmd := exec.Command("sh", "-c", "sleep 5 & exit 0")
	var out bytes.Buffer
	q := newTerminalQuestions(Paths{}, SessionMeta{Harness: "codex"}, &out, false)

	done := make(chan struct {
		code int
		err  error
	}, 1)
	go func() {
		code, err := runInteractiveTerminal(cmd, q, nil)
		done <- struct {
			code int
			err  error
		}{code, err}
	}()

	select {
	case res := <-done:
		if res.err != nil || res.code != 0 {
			t.Fatalf("runInteractiveTerminal = (%d, %v), want (0, nil)", res.code, res.err)
		}
	case <-time.After(2500 * time.Millisecond):
		t.Fatal("runInteractiveTerminal hung waiting on orphan holding PTY slave FD")
	}
}
