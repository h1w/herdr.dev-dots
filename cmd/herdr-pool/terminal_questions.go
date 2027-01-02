package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

func terminalApp(harness string) string {
	switch harness {
	case "agy":
		return "antigravity"
	case "kimi":
		return "kimi-code"
	default:
		return harness
	}
}

// Herdr already treats root OSC 7501 blocked as a request for attention.
// Codex's async queue and ZCode's question panel can remain "working".
// Match the live controls together, never a question mark in a transcript.
var (
	// Codex wraps the header but clips the count and shortcut at the
	// terminal edge. The optional countdown disappears again after 30s.
	codexQueue = regexp.MustCompile(`(?im)^[ \t]*[•·]?[ \t]*Queued\s+follow-\s*up\s+inputs[ \t]*\n` +
		`[ \t]*\?[ \t]+[1-9][0-9]* (ques[a-z]*)(?:[ \t]+·[ \t]*[0-9]*s?)?[ \t]*\n` +
		`[ \t]*shift\+(?:←|left|<)([^\n]*)$`)
	codexForm      = regexp.MustCompile(`(?im)^[ \t]*enter(?: submit|…)\s+\^\] skip\s+shift\+(?:→|right|>)(?: main prompt\b|(?: main)?…)`)
	zcodeForm      = regexp.MustCompile(`(?im)^[ \t]*┌─(?:Question [1-9][0-9]*/[1-9][0-9]*[:─]|Review answers─)`)
	openCodePicker = regexp.MustCompile(`(?im)^[ \t]*┃[ \t]+↑↓ select[ \t]+enter submit[ \t]+esc dismiss\b`)
)

func questionOnScreen(harness, screen string) bool {
	// Limit the search to the live composer, away from earlier chat output.
	screen = strings.ReplaceAll(screen, "\r\n", "\n")
	rows := strings.Split(strings.TrimRight(screen, " \n\t"), "\n")
	footer := strings.Join(rows[max(0, len(rows)-24):], "\n")
	switch harness {
	case "codex":
		if codexForm.MatchString(footer) {
			return true
		}
		m := codexQueue.FindStringSubmatch(footer)
		return m != nil && strings.HasPrefix("questions", strings.ToLower(m[1])) &&
			strings.HasPrefix(" to answer", strings.ToLower(strings.TrimRight(m[2], " \t")))
	case "zcode":
		return zcodeForm.MatchString(footer) &&
			(strings.Contains(footer, "Esc declines") || strings.Contains(footer, "Tool AskUserQuestion pending"))
	case "opencode":
		// Native OpenCode normally reports kind=question. The Web Search
		// picker has this footer even in builds without that report.
		return openCodePicker.MatchString(footer) &&
			strings.Contains(footer, "┃  1.") && strings.Contains(footer, "┃  2.")
	}
	return false
}

// Only the host side of the PTY can reach Core. The reader never waits for a
// screen snapshot, a parent to finish a draft, or a worker to answer.
type terminalQuestions struct {
	mu           sync.Mutex
	filter       *osc7501StartupFilter
	meta         SessionMeta
	state        string
	synthetic    bool
	deferred     []byte
	cancelPrompt context.CancelFunc
	ctx          context.Context
	stop         context.CancelFunc
	wg           sync.WaitGroup

	check      chan struct{}
	tail       []byte
	nextCheck  time.Time
	readScreen func(context.Context) (string, bool)
	notify     func(context.Context)
}

func newTerminalQuestions(p Paths, meta SessionMeta, dst io.Writer, startup bool) *terminalQuestions {
	ctx, stop := context.WithCancel(context.Background())
	q := &terminalQuestions{
		meta: meta, ctx: ctx, stop: stop,
		filter: newOSC7501StartupFilter(dst),
		check:  make(chan struct{}, 1),
	}
	q.filter.startup = startup
	if startup {
		q.state = "working"
	}
	if !activityTerminalID.MatchString(meta.TerminalID) || meta.EditProfile {
		return q
	}
	q.filter.onState = q.onState
	if !meta.Orchestrator {
		q.notify = func(ctx context.Context) { notifyQuestionParent(ctx, p, meta) }
	}
	switch meta.Harness {
	case "codex", "zcode", "opencode":
		q.readScreen = func(ctx context.Context) (string, bool) {
			return readCoreScreen(ctx, meta.TerminalID)
		}
		q.wg.Add(1)
		go q.watchScreen()
	}
	return q
}

func (q *terminalQuestions) Write(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	n, err := q.filter.Write(p)
	if q.readScreen != nil && q.state != "blocked" {
		// Redraws and noisy output can arrive at animation rates. Check at
		// most once per second unless there was actual input.
		hint := !q.synthetic && q.screenHint(p)
		if (q.synthetic || hint) && time.Now().After(q.nextCheck) {
			q.nextCheck = time.Now().Add(time.Second)
			q.scheduleCheck()
		}
	}
	return n, err
}

func (q *terminalQuestions) afterInput() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.synthetic {
		q.scheduleCheck()
	}
}

// Hints only wake the screen reader. A tool printing these words, split PTY
// writes and partial ANSI redraws are not sufficient to trigger an alert.
func (q *terminalQuestions) screenHint(p []byte) bool {
	q.tail = append(q.tail, p...)
	hint := bytes.Contains(q.tail, []byte("ueued")) || bytes.Contains(q.tail, []byte("uestion")) || bytes.Contains(q.tail, []byte("nswer")) ||
		bytes.Contains(q.tail, []byte("ubmit")) || bytes.Contains(q.tail, []byte("eclines"))
	if len(q.tail) > 8 {
		q.tail = append(q.tail[:0], q.tail[len(q.tail)-8:]...)
	}
	return hint
}

func (q *terminalQuestions) scheduleCheck() {
	select {
	case q.check <- struct{}{}:
	default:
	}
}

func (q *terminalQuestions) watchScreen() {
	defer q.wg.Done()
	misses := 0
	const redraw = 160 * time.Millisecond
	delay := redraw
	for {
		select {
		case <-q.ctx.Done():
			return
		case <-q.check:
		}
		// Coalesce a redraw and let Core render the PTY bytes first.
		select {
		case <-q.ctx.Done():
			return
		case <-time.After(delay):
		}
		ctx, cancel := context.WithTimeout(q.ctx, time.Second)
		screen, ok := q.readScreen(ctx)
		cancel()
		if !ok {
			// A stopped redraw can be the last one before a required answer.
			// Retry even if Core was unavailable through several attempts.
			delay = min(2*delay, 8*time.Second)
			q.scheduleCheck()
			continue
		}
		delay = redraw
		pending := questionOnScreen(q.meta.Harness, screen)
		// A terminal may clear the old panel before drawing the next
		// question or a review step. Confirm the disappearance once.
		q.mu.Lock()
		closing := q.synthetic && !pending
		q.mu.Unlock()
		if closing && misses == 0 {
			misses++
			q.scheduleCheck()
			continue
		}
		misses = 0
		q.screenChanged(pending)
	}
}

// onState is called by the stream filter under q.mu. Retain the native
// lifecycle and prevent redraws or continued background work from ringing
// again for the same unanswered question.
func (q *terminalQuestions) onState(state string, frame []byte) bool {
	q.state = state
	if q.synthetic && state != "blocked" && state != "error" {
		// An async question can outlive a turn. Save the most recent
		// native report, including its message, until the UI clears.
		q.deferred = bytes.Clone(frame)
		q.scheduleCheck()
		return false
	}
	q.deferred = nil
	q.synthetic = false
	q.setPending(state == "blocked")
	return true
}

func (q *terminalQuestions) screenChanged(pending bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil || q.state == "blocked" || q.state == "error" || q.synthetic == pending {
		return
	}
	q.synthetic = pending
	if pending {
		fmt.Fprintf(q.filter.dst, "\x1b]7501;state=blocked:app=%s:kind=question\x07", terminalApp(q.meta.Harness))
	} else if q.deferred != nil {
		_, _ = q.filter.dst.Write(q.deferred)
		q.deferred = nil
	} else {
		state := q.state
		if state == "" {
			state = "idle"
		}
		fmt.Fprintf(q.filter.dst, "\x1b]7501;state=%s:app=%s\x07", state, terminalApp(q.meta.Harness))
	}
	q.setPending(pending)
}

func (q *terminalQuestions) setPending(pending bool) {
	if !pending {
		if q.cancelPrompt != nil {
			q.cancelPrompt()
			q.cancelPrompt = nil
		}
		return
	}
	if q.notify == nil || q.cancelPrompt != nil {
		return
	}
	ctx, cancel := context.WithCancel(q.ctx)
	q.cancelPrompt = cancel
	q.wg.Add(1)
	go func() { defer q.wg.Done(); q.notify(ctx) }()
}

func (q *terminalQuestions) Close() {
	q.stop()
	q.wg.Wait()
	_ = q.filter.Flush()
}

// A worker can render arbitrary text. It never chooses the target, message,
// or keys. Deliver one fixed notice to its verified parent, who must inspect
// the current screen and decide how to respond. Keep normal --no-notify.
func notifyQuestionParent(ctx context.Context, p Paths, worker SessionMeta) {
	if worker.Orchestrator || worker.EditProfile || !activityTerminalID.MatchString(worker.TerminalID) {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
		var child, parent coreTerminal
		lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
		ok := readCoreJSON(lookup, &child, "get", "--json", worker.TerminalID)
		cancel()
		if !ok {
			continue
		}
		if child.State != "live" || child.Address != worker.TerminalID || child.CreatedMS <= 0 ||
			sidebarLaunchDelay(worker, sidebarTerminal{CreatedMS: child.CreatedMS}) < 0 ||
			child.Status.State != "blocked" || !activityTerminalID.MatchString(child.Parent) || child.Parent == worker.TerminalID {
			return
		}
		lookup, cancel = context.WithTimeout(ctx, 2*time.Second)
		ok = readCoreJSON(lookup, &parent, "get", "--json", child.Parent)
		cancel()
		if !ok {
			continue
		}
		if parent.Address != child.Parent || !questionParent(p, worker, parent) {
			return
		}
		args := []string{"send"}
		switch parent.Status.State {
		case "working", "idle":
			args = append(args, "--if", parent.Status.State)
		case "done":
			// Core has no --if done. A normal send still honors both
			// unfinished human drafts and a newly blocked terminal.
		default:
			// The parent may be waiting for its own answer.
			continue
		}
		msg := "Herdr Pool worker " + worker.TerminalID + " needs input. Check hc get and hc read --lines 0 for that worker now. Ignore this notice if stale. Otherwise decide within the user's authority, submit with hc keys, check for follow-up dialogs and verify work resumed. Continue the original task."
		if worker.Harness == "codex" {
			msg += " For a collapsed Codex question press shift+left first and read again."
		}
		cmd := exec.CommandContext(ctx, "hc", append(args, parent.Address, msg)...)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "HC_TERMINAL_ID=") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		// Never force input into the parent's own question. Retry only a
		// definite rejection, never an ambiguous or successful send.
		if cmd.Run() == nil || cmd.ProcessState == nil {
			return
		}
		switch cmd.ProcessState.ExitCode() {
		case 9, 10: // blocked or --if status mismatch, nothing typed
			continue
		default:
			return
		}
	}
}

// Only a live Pool orchestrator in the worker's own Space may be steered.
// Do not use the foreground tab, a worker-provided name, or a stale run ID.
func questionParent(p Paths, worker SessionMeta, term coreTerminal) bool {
	if !activityTerminalID.MatchString(term.Address) || term.State != "live" || term.CreatedMS <= 0 {
		return false
	}
	_, ok := findLeasedSession(p, "", func(m SessionMeta) bool {
		if m.SpaceID != worker.SpaceID || (m.SpaceID == "" && (m.SpaceKey == "" || m.SpaceKey != worker.SpaceKey)) {
			return false
		}
		return m.Orchestrator && m.TerminalID == term.Address && m.Harness != "" && isValidOrchestratorProfile(m.Harness, m.Profile) &&
			term.Status.App == terminalApp(m.Harness) &&
			!m.EditProfile && m.EndedAt == "" && m.StartedAt <= worker.StartedAt &&
			sidebarLaunchDelay(m, sidebarTerminal{CreatedMS: term.CreatedMS}) >= 0
	})
	return ok
}
