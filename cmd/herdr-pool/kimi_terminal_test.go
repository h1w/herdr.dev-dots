package main

import (
	"io"
	"strings"
	"testing"
	"time"
)

func TestKimiTerminalRejectsUnsafeTask(t *testing.T) {
	if _, err := newKimiTerminal("bad\x1btask"); err == nil {
		t.Fatal("expected control character task to be rejected")
	}
	if _, err := newKimiTerminal(strings.Repeat("a", (64<<10)+1)); err == nil {
		t.Fatal("expected oversized task to be rejected")
	}
}

func TestKimiTerminalReadyRequiresRootIdleOSC(t *testing.T) {
	cases := []struct {
		name  string
		input string
		ready bool
	}{
		{"root idle", "\x1b]7501;state=idle:app=kimi-code\x07", true},
		{"working", "\x1b]7501;state=working:app=kimi-code\x07", false},
		{"subagent idle", "\x1b]7501;state=idle:id=sess_1:app=kimi-code\x07", false},
		{"ordinary text", "state=idle", false},
		{"bracketed paste", "\x1b[?2004h", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k, err := newKimiTerminal("task")
			if err != nil {
				t.Fatal(err)
			}
			k.observeOutput([]byte(tc.input))
			select {
			case <-k.ready:
				if !tc.ready {
					t.Fatal("unexpected ready")
				}
			default:
				if tc.ready {
					t.Fatal("expected ready")
				}
			}
		})
	}
}

func TestKimiTerminalSplitOSCAtArbitraryBoundaries(t *testing.T) {
	seq := "\x1b]7501;state=idle:app=kimi-code\x07"
	for i := 1; i < len(seq); i++ {
		t.Run("split", func(t *testing.T) {
			k, err := newKimiTerminal("task")
			if err != nil {
				t.Fatal(err)
			}
			k.observeOutput([]byte(seq[:i]))
			select {
			case <-k.ready:
				t.Fatal("ready before complete sequence")
			default:
			}
			k.observeOutput([]byte(seq[i:]))
			select {
			case <-k.ready:
			case <-time.After(time.Second):
				t.Fatal("not ready after complete split sequence")
			}
		})
	}
}

func TestKimiTerminalSubmitsFirstTaskExactlyOnce(t *testing.T) {
	k, err := newKimiTerminal("hello")
	if err != nil {
		t.Fatal(err)
	}
	inp := &zcodeTestInput{}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- k.monitor(inp, stop) }()
	k.observeOutput([]byte("\x1b]7501;state=blocked:app=kimi-code:kind=permission\x07"))
	k.observeOutput([]byte("\x1b]7501;id=sub:state=idle\x07"))
	select {
	case <-k.ready:
		t.Fatal("sent a task into the project trust dialog")
	default:
	}
	k.observeOutput([]byte("\x1b]7501;state=id"))
	k.observeOutput([]byte("le:app=kimi-code\x07\x1b]7501;state=idle\x07"))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("monitor: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("monitor did not complete")
	}
	close(stop)
	inp.mu.Lock()
	defer inp.mu.Unlock()
	if len(inp.writes) == 0 {
		t.Fatal("task was not submitted")
	}
	// Ensure the task text appears exactly once across writes.
	joined := ""
	for _, w := range inp.writes {
		joined += w.data
	}
	if strings.Count(joined, "hello") != 1 {
		t.Fatalf("task submitted %d times: %q", strings.Count(joined, "hello"), joined)
	}
}

func TestKimiTerminalMonitorNoopWhenEmptyTask(t *testing.T) {
	k, err := newKimiTerminal("")
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- k.monitor(io.Discard, stop) }()
	close(stop)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("monitor: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("monitor did not return")
	}
}
