package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// ZCode owns the terminal. Its CLI has no interactive initial-prompt flag and
// does not publish OSC 7501, so only bridge input at startup and turn status.
type zcodeTerminal struct {
	state, task, session, model, effort string
	status                              io.Writer
	save                                func(string) error
	logs                                map[string]*zcodeLogCursor

	// Only the PTY reader accesses these fields. Closing ready hands control
	// to monitor without making it depend on the language of the UI.
	ready           chan struct{}
	frame           []byte
	paste, rendered bool
}

type zcodeLogCursor struct {
	info    os.FileInfo
	offset  int64
	discard bool
}

type zcodeTurnEvent struct {
	Event     string
	SessionID string
	TurnID    string
}

func newZcodeTerminal(state, task, session, model, effort string, status io.Writer, save func(string) error) (*zcodeTerminal, error) {
	if model == "" || effort == "" {
		return nil, errors.New("ZCode requires a selected model and reasoning level")
	}
	if session != "" {
		if err := verifyZcodeModelIO(state, session, "", model, effort); err != nil {
			return nil, fmt.Errorf("cannot verify the saved ZCode session, use handoff: %w", err)
		}
	}
	task, err := normalizeTerminalTask(task)
	if err != nil {
		return nil, err
	}
	z := &zcodeTerminal{
		state: state, task: task, session: session, model: model, effort: effort,
		ready: make(chan struct{}), logs: make(map[string]*zcodeLogCursor), status: status, save: save,
	}
	// Snapshot before launching the CLI. Never replay a previous turn on reopen.
	if err := z.readEvents(nil); err != nil {
		return nil, err
	}
	return z, nil
}

func (z *zcodeTerminal) observeOutput(p []byte) {
	if z.rendered {
		return
	}
	z.frame = append(z.frame, p...)
	// OpenTUI enables bracketed paste on its loading screen. Wait for the
	// model footer as well so input cannot be lost in the startup screen.
	z.paste = z.paste || bytes.Contains(z.frame, []byte("\x1b[?2004h"))
	marker := z.model
	if marker == "" {
		marker = "Type a prompt"
	}
	if z.paste && bytes.Contains(z.frame, []byte(marker)) {
		z.rendered = true
		z.frame = nil
		close(z.ready)
		return
	}
	if len(z.frame) > 256 {
		z.frame = append(z.frame[:0], z.frame[len(z.frame)-256:]...)
	}
}

func (z *zcodeTerminal) report(status string) {
	fmt.Fprintf(z.status, "\x1b]7501;state=%s:app=zcode\x07", status)
}

func (z *zcodeTerminal) monitor(input io.Writer, stop <-chan struct{}) error {
	return z.runMonitor(input, stop, zcodeTimeouts{
		catalog: 20 * time.Second, turnStart: 30 * time.Second, verify: 3 * time.Second,
	})
}

type zcodeTimeouts struct {
	catalog, turnStart, verify time.Duration
}

func (z *zcodeTerminal) runMonitor(input io.Writer, stop <-chan struct{}, timeouts zcodeTimeouts) error {
	select {
	case <-stop:
		return nil
	case <-time.After(60 * time.Second):
		return errors.New("ZCode did not show the selected model in its TUI. No task was submitted")
	case <-z.ready:
	}
	if z.session != "" {
		// CLI --resume selects a runtime, but only the TUI /resume command
		// rebuilds the visible transcript. Start in the ordinary composer.
		if err := submitTerminalPrompt(input, "/resume "+z.session, stop); err != nil {
			return fmt.Errorf("request ZCode resume: %w", err)
		}
	}
	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()
	// The native composer appears while MCP connections are still starting.
	// On resume it is the restored session's catalog that matters.
	waitSince := time.Now()
	restored, catalogReady, submitted := z.session == "", false, false
	var active string
	var waitingForTurn, finished time.Time
	handle := func(e zcodeTurnEvent) {
		if !zcodeSessionIDPattern.MatchString(e.SessionID) || z.session != "" && z.session != e.SessionID {
			return
		}
		switch e.Event {
		case "session.resumed":
			if !restored {
				restored, waitSince = true, time.Now()
			}
		case "mcp.startup.completed", "mcp.startup.failed":
			catalogReady = true
		}
		if !restored || e.TurnID == "" || len(e.TurnID) > 256 {
			return
		}
		switch e.Event {
		case "turn.started":
			submitted = true
			waitingForTurn = time.Time{}
			z.session, active = e.SessionID, e.TurnID
			finished = time.Time{}
			z.report("working")
		case "turn.completed":
			if active == e.TurnID {
				finished = time.Now()
			}
		case "turn.failed":
			// Native model creation can fail before turn.started.
			if active == e.TurnID || !waitingForTurn.IsZero() {
				waitingForTurn = time.Time{}
				active, finished = "", time.Time{}
				z.report("error")
			}
		}
	}
	for {
		select {
		case <-stop:
			return nil
		case <-ticker.C:
		}
		if err := z.readEvents(handle); err != nil {
			return err
		}
		if !restored {
			if time.Since(waitSince) >= 60*time.Second {
				return errors.New("ZCode did not restore the saved session. No follow-up was submitted")
			}
			continue
		}
		if !submitted {
			// A stalled optional server must not hold an otherwise usable
			// terminal forever. The TUI reports individual connection failures.
			if !catalogReady && time.Since(waitSince) < timeouts.catalog {
				continue
			}
			if z.session != "" && time.Since(waitSince) < 400*time.Millisecond {
				continue
			}
			submitted = true
			if z.task == "" {
				z.report("idle")
			} else if err := submitTerminalPrompt(input, z.task, stop); err != nil {
				return fmt.Errorf("submit task to ZCode: %w", err)
			} else {
				waitingForTurn = time.Now()
			}
		}
		// If a dialog consumed the paste, wake Core for inspection. Keep
		// the TUI open and never resend a task with uncertain delivery.
		if !waitingForTurn.IsZero() && time.Since(waitingForTurn) >= timeouts.turnStart {
			waitingForTurn = time.Time{}
			z.report("blocked")
		}
		// The turn record can precede both the final render and the last
		// model I/O write. Allow the renderer to flush before waking Core.
		if finished.IsZero() || time.Since(finished) < 180*time.Millisecond {
			continue
		}
		if err := verifyZcodeModelIO(z.state, z.session, active, z.model, z.effort); err != nil {
			if time.Since(finished) < timeouts.verify {
				continue
			}
			return fmt.Errorf("cannot verify ZCode turn: %w", err)
		}
		if err := z.save(z.session); err != nil {
			return fmt.Errorf("save ZCode session: %w", err)
		}
		active, finished = "", time.Time{}
		z.report("idle")
	}
}

// Read only newly appended lifecycle records in this run's private CLI log.
// Follow daily rotation. A partial line is revisited after the next flush.
func (z *zcodeTerminal) readEvents(handle func(zcodeTurnEvent)) error {
	root := filepath.Join(z.state, "zcode", "cli", "log")
	if err := requireNoSymlinkDirs(z.state, root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "zcode-") || !strings.HasSuffix(name, ".jsonl") || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		c := z.logs[name]
		if c == nil || !os.SameFile(info, c.info) || info.Size() < c.offset {
			c = &zcodeLogCursor{info: info}
			z.logs[name] = c
		}
		if handle == nil {
			c.offset = info.Size()
			continue
		}
		if info.Size() == c.offset {
			continue
		}
		if err := c.read(filepath.Join(root, name), info.Size(), handle); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (c *zcodeLogCursor) read(path string, size int64, handle func(zcodeTurnEvent)) error {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(c.info, info) {
		return nil
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.NewSectionReader(f, c.offset, min(size-c.offset, limit)))
	if err != nil {
		return err
	}
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			if len(data) >= limit {
				c.discard = true
				c.offset += int64(len(data))
			}
			break
		}
		line := data[:i]
		data = data[i+1:]
		c.offset += int64(i + 1)
		if !c.discard && (bytes.Contains(line, []byte("\"turn.")) || bytes.Contains(line, []byte("\"session.resumed\"")) || bytes.Contains(line, []byte("\"mcp.startup."))) {
			var event zcodeTurnEvent
			if json.Unmarshal(line, &event) == nil {
				handle(event)
			}
		}
		c.discard = false
	}
	return nil
}

// Unlike a routed worker, an orchestrator can change models and switch
// sessions from the native UI. Observe its live turns without pinning a
// worker session or replaying a previous launch's log.
type zcodeOrchestrator struct {
	*zcodeTerminal
}

func newZcodeOrchestrator(root, task string, status io.Writer) (*zcodeOrchestrator, error) {
	task, err := normalizeTerminalTask(task)
	if err != nil {
		return nil, err
	}
	z := &zcodeTerminal{state: root, task: task, status: status, logs: make(map[string]*zcodeLogCursor),
		ready: make(chan struct{})}
	if err := z.readEvents(nil); err != nil {
		return nil, err
	}
	return &zcodeOrchestrator{z}, nil
}

func (z *zcodeOrchestrator) monitor(input io.Writer, stop <-chan struct{}) error {
	ticker := time.NewTicker(180 * time.Millisecond)
	defer ticker.Stop()
	ready := z.ready
	started := time.Now()
	var session, turn string
	for {
		select {
		case <-stop:
			return nil
		case <-ready:
			ready = nil
			if z.task != "" {
				if err := submitTerminalPrompt(input, z.task, stop); err != nil {
					return err
				}
			} else if turn == "" {
				z.report("idle")
			}
		case <-ticker.C:
		}
		if ready != nil && z.task != "" && time.Since(started) > 60*time.Second {
			return errors.New("ZCode did not display the composer. No task was submitted")
		}
		// The orchestrator owns its session. Failure to observe an optional
		// log (e.g. during rotation) must not terminate the user's CLI.
		_ = z.readEvents(func(e zcodeTurnEvent) {
			if e.SessionID == "" || e.TurnID == "" {
				return
			}
			switch e.Event {
			case "turn.started":
				session, turn = e.SessionID, e.TurnID
				z.report("working")
			case "turn.completed", "turn.failed":
				if session == e.SessionID && turn == e.TurnID {
					session, turn = "", ""
					state := "idle"
					if e.Event == "turn.failed" {
						state = "error"
					}
					z.report(state)
				}
			}
		})
	}
}
