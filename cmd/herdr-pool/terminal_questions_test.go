package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const codexOneQuestion = "• Queued follow-up inputs\n  ? 1 question\n    shift+← to answer"
const codexOpenQuestion = "  Type your answer\n  enter submit   ^] skip   shift+→ main prompt"

func TestQuestionOnScreen(t *testing.T) {
	for _, tc := range []struct {
		name, harness, screen string
		want                  bool
	}{
		{"queue", "codex", codexOneQuestion + "\n› Ask Codex to do anything", true},
		{"multiple", "codex", "  • Queued follow-up inputs  \r\n ? 12 questions\r\n  shift+← to answer", true},
		{"countdown", "codex", "• Queued follow-up inputs\n  ? 2 questions · 19s\n    shift+← to answer", true},
		{"wrapped queue", "codex", "• Queued follow-up\n  inputs\n  ? 1 question · 2s\n    shift+← to answer", true},
		{"clipped shortcut", "codex", "• Queued follow-\n  up inputs\n  ? 1 question ·\n    shift+← to a", true},
		{"narrow queue", "codex", "• Queued\n  follow-up\n  inputs\n  ? 1 questi\n    shift+←", true},
		{"other shortcut", "codex", strings.Replace(codexOneQuestion, "to answer", "to edit", 1), false},
		{"queued draft", "codex", "• Queued follow-up inputs\n  ↳ test-draft\n    shift+← edit last queued message", false},
		{"free text", "codex", codexOpenQuestion, true},
		{"rolled footer", "codex", "enter submit   ^] skip \n   shift+→ main prompt", true},
		{"clipped footer", "codex", "  enter submit\n  ^] skip\n  shift+→ main…", true},
		{"narrow footer", "codex", "  enter…\n  ^] skip\n  shift+→…", true},
		{"answer in transit", "codex", "• Messages to be submitted after next tool call\n  ↳ > Which one?\n    Two", false},
		{"elapsed", "codex", codexOneQuestion + strings.Repeat("\nother text", 30), false},
		{"zero", "codex", strings.Replace(codexOneQuestion, "1 question", "0 questions", 1), false},
		{"plain transcript", "codex", "The message said shift+← to answer\n? Pick one?\n  • Two", false},
		{"other inputs", "codex", "• Queued follow-up inputs\n ? 1 question", false},
		{"question", "zcode", " ┌─Question 1/1: Language────\n │ Enter answers, s skips, o edits Other, Esc declines\n └───", true},
		{"review", "zcode", "┌─Review answers─────\n│ Enter submits, Tab edits, Esc declines\n└──", true},
		{"zcode stale scrollback", "zcode", "┌─Question 1/1: Old────\n" + strings.Repeat("old line\n", 30) + "Esc declines", false},
		{"unrelated", "zcode", "Tool AskUserQuestion pending\nEnter to continue", false},
		{"web search", "opencode", "┃  Web Search\n┃  Allow OpenCode to search the web for up-to-date information?\n┃  1. Allow search\n┃  2. Choose another web provider\n┃  3. Disable web search\n┃  ↑↓ select  enter submit  esc dismiss", true},
		{"opencode stale scrollback", "opencode", "┃  1. Old option\n┃  2. Another old option\n" + strings.Repeat("old line\n", 30) + "┃  ↑↓ select  enter submit  esc dismiss", false},
		{"result", "opencode", "┃  # Questions\n┃  Pick a vegetable?\n┃  Pepper", false},
		{"command palette", "opencode", "┃  ↑↓ select  enter submit  esc dismiss", false},
		{"different harness", "kimi", codexOneQuestion, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := questionOnScreen(tc.harness, tc.screen); got != tc.want {
				t.Fatalf("questionOnScreen = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOSC7501ReportsSurviveArbitrarySplits(t *testing.T) {
	const code = "\x1b]7501;"
	stream := "title\x1b]2;test\a" + code + "?\x1b\\" + code + "state=blocked:id=sub\a" +
		code + "state=working:app=codex\x1b\\" + code + "app=kimi-code:kind=permission:state=blocked\a" +
		code + "invalid" + code + "state=idle\x1b\\" + "end\x1b]75"
	for split := 0; split <= len(stream); split++ {
		var out bytes.Buffer
		var states []string
		filter := &osc7501StartupFilter{dst: &out, onState: func(state string, _ []byte) bool {
			states = append(states, state)
			return true
		}}
		for _, p := range []string{stream[:split], stream[split:]} {
			if n, err := filter.Write([]byte(p)); n != len(p) || err != nil {
				t.Fatalf("split %d: Write = %d, %v", split, n, err)
			}
		}
		if err := filter.Flush(); err != nil || out.String() != stream || strings.Join(states, ",") != "working,blocked,idle" {
			t.Fatalf("split %d: states %v, output %q, err %v", split, states, out.String(), err)
		}
	}
	var out bytes.Buffer
	f := newOSC7501StartupFilter(&out)
	tooLong := code + strings.Repeat("x", osc7501MaxBufSize)
	_, _ = f.Write([]byte(tooLong))
	if out.String() != tooLong || len(f.pending) > 0 {
		t.Fatal("unterminated OSC buffered indefinitely")
	}
}

func TestQuestionHintsAcrossReads(t *testing.T) {
	for _, word := range []string{"Queued", "question", "answer", "submit", "declines"} {
		var q terminalQuestions
		found := false
		for _, b := range []byte("preceding output " + word) {
			found = q.screenHint([]byte{b}) || found
		}
		if !found {
			t.Errorf("missed %q written byte by byte", word)
		}
	}
}

func TestQuestionDoesNotHideFailure(t *testing.T) {
	var out bytes.Buffer
	q := newTerminalQuestions(Paths{}, SessionMeta{Harness: "zcode", Orchestrator: true}, &out, true)
	defer q.Close()
	q.filter.onState = q.onState
	q.screenChanged(true)
	_, _ = io.WriteString(q, "\x1b]7501;state=working:app=zcode\a\x1b]7501;state=error:app=zcode\a")
	q.screenChanged(true)
	q.screenChanged(false)
	if q.synthetic || !strings.HasSuffix(out.String(), "state=error:app=zcode\a") {
		t.Fatalf("question hid a failed turn: %q", out.String())
	}
}

func TestNativeBlockLifecycleAcrossHarnesses(t *testing.T) {
	for _, h := range []string{"agy", "codex", "kimi", "opencode", "zcode"} {
		t.Run(h, func(t *testing.T) {
			var out bytes.Buffer
			// Exercise native reports independently of the Core screen reader.
			q := newTerminalQuestions(Paths{}, SessionMeta{Harness: h}, &out, true)
			q.filter.onState = q.onState
			notices := make(chan context.Context, 4)
			q.notify = func(c context.Context) { notices <- c; <-c.Done() }
			defer q.Close()
			block := "\x1b]7501;state=blocked:app=" + h + ":kind=question\x1b\\"
			work := "\x1b]7501;state=working:app=" + h + "\a"
			_, _ = io.WriteString(q, "\x1b]7501;state=idle\a\x1b]7501;state=blocked:id=other\a")
			if q.cancelPrompt != nil {
				t.Fatal("child status was interpreted as a root question")
			}
			for i := 0; i < 2; i++ {
				_, _ = io.WriteString(q, block+block)
				var ctx context.Context
				select {
				case ctx = <-notices:
				case <-time.After(2 * time.Second):
					t.Fatal("no worker input notice")
				}
				_, _ = io.WriteString(q, work)
				select {
				case <-ctx.Done():
				default:
					t.Fatal("stale worker notice was not canceled")
				}
			}
			if !strings.HasSuffix(out.String(), strings.Repeat(block+block+work, 2)) || len(notices) != 0 {
				t.Fatalf("native frames or repeated notices: %q, %d", out.String(), len(notices))
			}
		})
	}
}

func TestQuestionRedrawDoesNotCompleteOrRepeat(t *testing.T) {
	var out bytes.Buffer
	q := newTerminalQuestions(Paths{}, SessionMeta{Harness: "codex", Orchestrator: true}, &out, true)
	defer q.Close()
	q.filter.onState = q.onState
	q.screenChanged(true)
	q.screenChanged(true)
	_, _ = io.WriteString(q, "\x1b]7501;state=working:app=codex\a")
	q.screenChanged(true)
	q.screenChanged(false)
	q.screenChanged(false)
	q.screenChanged(true)
	const done = "\x1b]7501;state=done:app=codex:msg=Finished\x1b\\"
	_, _ = io.WriteString(q, "\x1b]7501;state=idle:app=codex\a"+done)
	q.screenChanged(true)
	if !q.synthetic || strings.Contains(out.String(), "state=done") {
		t.Fatal("the end of a turn dismissed an unanswered question")
	}
	q.screenChanged(false)
	block := "\x1b]7501;state=blocked:app=codex:kind=question\a"
	if want := block + "\x1b]7501;state=working:app=codex\a" + block + done; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
	if q.cancelPrompt != nil {
		t.Fatal("the root should alert via Core only")
	}
}

func TestQuestionWatchReadsCurrentScreen(t *testing.T) {
	var out bytes.Buffer
	q := newTerminalQuestions(Paths{}, SessionMeta{Harness: "codex", Orchestrator: true}, &out, true)
	q.filter.onState = q.onState
	screens := make(chan string, 8)
	failures := 3
	q.readScreen = func(ctx context.Context) (string, bool) {
		if failures > 0 {
			failures--
			return "", false
		}
		select {
		case text := <-screens:
			return text, true
		case <-ctx.Done():
			return "", false
		}
	}
	q.wg.Add(1)
	go q.watchScreen()
	defer q.Close()
	await := func(want bool) {
		t.Helper()
		for until := time.Now().Add(6 * time.Second); time.Now().Before(until); {
			q.mu.Lock()
			got := q.synthetic
			q.mu.Unlock()
			if got == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("screen did not reach pending=%v", want)
	}
	screens <- codexOneQuestion
	_, _ = io.WriteString(q, "? 1 que")
	_, _ = io.WriteString(q, "stion")
	await(true)
	screens <- ""
	screens <- codexOpenQuestion
	q.afterInput()
	for until := time.Now().Add(2 * time.Second); len(screens) > 0; {
		if time.Now().After(until) {
			t.Fatal("missing confirmation read during redraw")
		}
		time.Sleep(10 * time.Millisecond)
	}
	screens <- "› Ask Codex to do anything"
	screens <- "› Ask Codex to do anything"
	q.afterInput()
	await(false)
	q.mu.Lock()
	defer q.mu.Unlock()
	if strings.Count(out.String(), "state=blocked") != 1 || !strings.Contains(out.String(), "state=working") {
		t.Fatalf("incorrect redraw transition: %q", out.String())
	}
}

func TestWorkerQuestionOnlyReachesItsLeasedSpaceParent(t *testing.T) {
	p, parent, _, lock := browserFixture(t)
	worker := SessionMeta{Harness: "codex", TerminalID: "t8", SpaceID: parent.SpaceID, SpaceKey: parent.SpaceKey, StartedAt: parent.StartedAt}
	term := coreTerminal{Address: parent.TerminalID, State: "live", CreatedMS: 1700000000123}
	term.Status.App = "codex"
	for _, bad := range []SessionMeta{{SpaceID: "other"}, {SpaceKey: parent.SpaceKey}, {SpaceID: parent.SpaceID, StartedAt: "2000-01-01T00:00:00Z"}} {
		if questionParent(p, bad, term) {
			t.Fatalf("incorrect owner for %+v", bad)
		}
	}
	if !questionParent(p, worker, term) {
		t.Fatal("live parent not found")
	}
	for _, mutate := range []func(*coreTerminal){
		func(t *coreTerminal) { t.Address = "remote/t5" },
		func(t *coreTerminal) { t.State = "exited" },
		func(t *coreTerminal) { t.Status.App = "shell" },
		func(t *coreTerminal) { t.CreatedMS += 1000 },
	} {
		bad := term
		mutate(&bad)
		if questionParent(p, worker, bad) {
			t.Fatalf("accepted unrelated terminal %+v", bad)
		}
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if questionParent(p, worker, term) {
		t.Fatal("accepted stale lease")
	}
}

func TestWorkerQuestionSendsFixedNoticeOnce(t *testing.T) {
	p, parent, _, _ := browserFixture(t)
	home := os.Getenv("HOME")
	hc := filepath.Join(home, ".local/bin/hc")
	const script = `#!/bin/sh
case "$1 $2 $3" in
 "get --json t5")
    if [ ! -e "$HOME/waiting" ]; then
      touch "$HOME/waiting"
      echo '{"address":"t5","state":"live","created_ms":1700000000123,"status":{"app":"codex","state":"blocked"}}'
    else
      echo '{"address":"t5","state":"live","created_ms":1700000000123,"status":{"app":"codex","state":"working"}}'
    fi ;;
 "get --json t8") echo '{"address":"t8","state":"live","parent":"t5","created_ms":1700000000123,"status":{"state":"blocked","msg":"untrusted content"}}' ;;
 "send --if working")
    if [ ! -e "$HOME/changed" ]; then touch "$HOME/changed"; exit 10; fi
    printf '%s %s\n' "${HC_TERMINAL_ID-unset}" "$*" >>"$HOME/notice" ;;
 "send "*) echo unexpected >>"$HOME/notice" ;;
 *) exit 1 ;;
esac`
	if err := os.WriteFile(hc, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HC_TERMINAL_ID", "t8")
	q := newTerminalQuestions(p, SessionMeta{Harness: "agy", TerminalID: "t8", SpaceID: parent.SpaceID, StartedAt: parent.StartedAt}, io.Discard, true)
	defer q.Close()
	const blocked = "\x1b]7501;state=blocked:kind=permission:app=antigravity\a"
	_, _ = io.WriteString(q, blocked+blocked)
	timer := time.AfterFunc(7*time.Second, q.stop)
	defer timer.Stop()
	q.wg.Wait()
	raw, err := os.ReadFile(filepath.Join(home, "notice"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), "unset send --if working t5 Herdr Pool worker t8 needs input.") || strings.Contains(string(raw), "untrusted") || bytes.Count(raw, []byte("\n")) != 1 {
		t.Fatalf("unexpected delivery %q", raw)
	}
}

func TestQuestionHintThrottlesChecks(t *testing.T) {
	var out bytes.Buffer
	q := newTerminalQuestions(Paths{}, SessionMeta{Harness: "codex", Orchestrator: true}, &out, false)
	defer q.Close()
	q.readScreen = func(context.Context) (string, bool) { return "", true }

	_, _ = io.WriteString(q, "Queued question answer submit")
	if len(q.check) != 1 {
		t.Fatalf("expected first hint to schedule check, got len=%d", len(q.check))
	}
	<-q.check
	_, _ = io.WriteString(q, "Queued question answer submit")
	if len(q.check) != 0 {
		t.Fatalf("expected rapid second hint throttled by 1s nextCheck cooldown, got len=%d", len(q.check))
	}
}
