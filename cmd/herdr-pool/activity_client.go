package main

import (
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"time"
)

// OpenCode can back off between two gateway requests, especially with older
// workers. Only the monitor CLI reads this optional hint. It never affects
// routing or control of a terminal. The gateway retains no terminal text.
type activityRetry struct {
	Attempt int   `json:"attempt"`
	UntilMS int64 `json:"until_ms,omitempty"`
}

func (s activitySnapshot) mayHaveClientRetry() bool {
	if s.State != "live" {
		return false
	}
	for i := len(s.Events) - 1; i >= 0; i-- {
		switch s.Events[i].Kind {
		case "success", "canceled", "streaming":
			return false
		case "error", "blocked":
			return true
		}
	}
	return false
}

var (
	activityTerminalID = regexp.MustCompile(`^t[0-9a-z]{1,24}$`)
	retryNotice        = regexp.MustCompile(`(?m)^[ \t]*⚠\x{fe0f}?[ \t]+Retry(?:ing in ([0-9]{1,6})s| due)[ \t]*·[ \t]*attempt ([1-9][0-9]{0,5})[ \t]*·`)
	interruptHint      = regexp.MustCompile(`(?m)^[^\n]{0,40}\besc[ \t]+(?:again to )?interrupt\b`)
)

func parseOpenCodeRetry(screen string, nowMS int64) *activityRetry {
	// Scope this to the current busy TUI. A transcript, an idle screen or
	// multiple ambiguous notices must not masquerade as an active retry.
	matches := retryNotice.FindAllStringSubmatch(screen, 2)
	if len(matches) != 1 || !interruptHint.MatchString(screen) {
		return nil
	}
	attempt, _ := strconv.Atoi(matches[0][2])
	retry := &activityRetry{Attempt: attempt}
	if seconds, _ := strconv.Atoi(matches[0][1]); seconds > 0 {
		retry.UntilMS = nowMS + int64(seconds)*1000
	}
	return retry
}

func readOpenCodeRetry(q activityQuery, nowMS int64) *activityRetry {
	if q.CreatedMS <= 0 || !activityTerminalID.MatchString(q.ID) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()
	var term coreTerminal
	if !readCoreJSON(ctx, &term, "get", "--json", q.ID) ||
		term.Address != q.ID || term.CreatedMS != q.CreatedMS || term.State != "live" ||
		term.Status.App != "opencode" || term.Status.State != "working" {
		return nil
	}
	screen, ok := readCoreScreen(ctx, q.ID)
	if !ok {
		return nil
	}
	return parseOpenCodeRetry(screen, nowMS)
}

type coreTerminal struct {
	Address, Parent, State string
	CreatedMS              int64 `json:"created_ms"`
	Status                 struct{ App, State string }
}

func readCoreScreen(ctx context.Context, id string) (string, bool) {
	var current struct {
		Complete bool
		Text     string
	}
	ok := readCoreJSON(ctx, &current, "read", "--json", "--lines", "0", id)
	return current.Text, ok && current.Complete
}

// Read the current screen only, in the same machine's CLI. Never send text,
// paths, argv or provider messages back to the overlay or diagnostic logs.
func readCoreJSON(ctx context.Context, out any, args ...string) bool {
	cmd := exec.CommandContext(ctx, "hc", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return false
	}
	const limit = 512 << 10
	raw, err := io.ReadAll(io.LimitReader(stdout, limit+1))
	_ = stdout.Close()
	return cmd.Wait() == nil && err == nil && len(raw) <= limit && json.Unmarshal(raw, out) == nil
}
