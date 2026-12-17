package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestActivityClientRetryProjection(t *testing.T) {
	const now = int64(1700000000000)
	const waiting = "     ⚠ Retrying in 868s · attempt 7 · private provider message"
	const due = "   ⚠ Retry due · attempt 2 · provider details"
	const footer = "\n   ⬝⬝⬝■■■■■ esc interrupt    "
	for _, tt := range []struct {
		screen string
		want   string
	}{
		{waiting + footer, `{"attempt":7,"until_ms":1700000868000}`},
		{"previous output\n" + due + footer, `{"attempt":2}`},
		{waiting, "null"},
		{"user typed " + waiting + footer, "null"},
		{waiting + "\n" + due + footer, "null"},
		{"⚠ Retrying in 2s · attempt 0 · error" + footer, "null"},
	} {
		got, err := json.Marshal(parseOpenCodeRetry(tt.screen, now))
		if err != nil || string(got) != tt.want {
			t.Errorf("retry = %s, expected %s, err %v", got, tt.want, err)
		}
	}
}

func TestActivityClientRetryNeedsRelevantFailure(t *testing.T) {
	s := activitySnapshot{State: "live"}
	for _, step := range []struct {
		kind string
		want bool
	}{
		{"attempt", false}, {"error", true}, {"attempt", true}, {"streaming", false},
		{"error", true}, {"success", false}, {"blocked", true}, {"canceled", false},
	} {
		s.Events = append(s.Events, apiEvent{Kind: step.kind})
		if s.mayHaveClientRetry() != step.want {
			t.Errorf("unexpected retry eligibility after %q", step.kind)
		}
	}
}

func TestActivityClientRetryBindsLiveTerminal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	const stub = `#!/bin/sh
case "$*" in
  "get --json t42") echo '{"address":"t42","created_ms":2000,"state":"live","status":{"app":"opencode","state":"working"},"argv":["private"]}' ;;
  "read --json --lines 0 t42") printf '%s\n' '{"complete":true,"text":"⚠ Retrying in 13s · attempt 5 · private details\n esc interrupt"}' ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "hc"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	q := activityQuery{ID: "t42", CreatedMS: 2000}
	got := readOpenCodeRetry(q, 4000)
	if got == nil || got.Attempt != 5 || got.UntilMS != 17000 {
		t.Fatalf("missing client hint: %+v", got)
	}
	encoded, _ := json.Marshal(activitySnapshot{ClientRetry: got})
	if strings.Contains(string(encoded), "private") {
		t.Fatal("terminal text escaped projection")
	}
	q.CreatedMS++
	if readOpenCodeRetry(q, 4000) != nil {
		t.Fatal("old launch matched reused terminal")
	}
	for _, id := range []string{"machine/t42", "--help", "t42/path", "name", ""} {
		q.ID, q.CreatedMS = id, 2000
		if readOpenCodeRetry(q, 4000) != nil {
			t.Fatalf("accepted non-terminal identifier %q", id)
		}
	}
}
