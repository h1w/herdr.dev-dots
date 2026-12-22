//go:build linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestBrowserTypeStdinActionsAndValidation(t *testing.T) {
	for _, test := range []struct {
		in  []string
		out []string
	}{
		{[]string{"type", "1", "--stdin"}, []string{"type", "--stdin", "--", "1"}},
		{[]string{"type", "#pw", "--stdin", "--submit"}, []string{"type", "--stdin", "--submit", "--", "#pw"}},
		{[]string{"type", "1", "--", "--stdin"}, []string{"type", "--", "1", "--stdin"}},
		{[]string{"type", "1", "--", "--submit"}, []string{"type", "--", "1", "--submit"}},
		{[]string{"type", "1", "--", "--stdin", "--submit"}, []string{"type", "--submit", "--", "1", "--stdin"}},
		{[]string{"type", "1", "hello"}, []string{"type", "--", "1", "hello"}},
		{[]string{"type", "1", "hello", "--submit"}, []string{"type", "--submit", "--", "1", "hello"}},
		{[]string{"type", "1", "--owner", "--submit"}, []string{"type", "--submit", "--", "1", "--owner"}},
	} {
		got, err := browserAction(test.in)
		if err != nil || !reflect.DeepEqual(got, test.out) {
			t.Errorf("browserAction(%v) = (%v, %v), want (%v, nil)", test.in, got, err, test.out)
		}
	}

	for _, bad := range [][]string{
		{"type", "", "hello"},
		{"type", "", "--stdin"},
		{"type", "", "--stdin", "--submit"},
		{"type", "", "--", "hello"},
		{"type", "1", "--stdin", "extra"},
		{"type", "1", "--stdin", "--owner"},
		{"type", "1", "--", "--stdin", "extra"},
	} {
		if got, err := browserAction(bad); err == nil {
			t.Errorf("browserAction(%v) unexpectedly succeeded with %v", bad, got)
		}
	}
}

func TestReadBrowserTypeStdin(t *testing.T) {
	if got, err := readBrowserTypeStdin(strings.NewReader("line\n")); err != nil || got != "line\n" {
		t.Fatalf("trailing newline: got (%q, %v)", got, err)
	}
	if got, err := readBrowserTypeStdin(strings.NewReader("s3cr3t-utf8-✓")); err != nil || got != "s3cr3t-utf8-✓" {
		t.Fatalf("valid utf-8: got (%q, %v)", got, err)
	}
	if got, err := readBrowserTypeStdin(strings.NewReader("")); err != nil || got != "" {
		t.Fatalf("empty stdin: got (%q, %v)", got, err)
	}
	if _, err := readBrowserTypeStdin(strings.NewReader(strings.Repeat("a", browserTypeStdinLimit+1))); err == nil {
		t.Fatal("expected error for oversized stdin")
	}
	if _, err := readBrowserTypeStdin(strings.NewReader(string([]byte{0xff, 0xfe}))); err == nil {
		t.Fatal("expected error for invalid UTF-8")
	}
}

func TestBrowserPluginRunWithInputPipesSecretOffArgv(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "fake-plugin")
	argvFile := filepath.Join(dir, "argv.txt")
	stdinFile := filepath.Join(dir, "stdin.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argvFile + "\ncat > " + stdinFile + "\nprintf 'typed into #pw'\n"
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	secret := "super-secret-password-value"
	b := browserPlugin{exe: exe}
	out, err := b.runWithInput(context.Background(), "t7", []byte(secret), "type", "--stdin", "--submit", "--", "#pw")
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "typed into #pw" {
		t.Fatalf("unexpected output: %q", out)
	}
	argvBytes, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(argvBytes)), "--owner\nt7\ntype\n--stdin\n--submit\n--\n#pw"; got != want {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	if strings.Contains(string(argvBytes), secret) {
		t.Fatal("secret leaked into argv")
	}
	stdinBytes, err := os.ReadFile(stdinFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(stdinBytes) != secret {
		t.Fatalf("stdin = %q, want %q", stdinBytes, secret)
	}
}

func TestBrowserPluginRunWithInputErrorDoesNotEchoSecret(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "fake-plugin")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\ncat >/dev/null\nprintf '%s' secret-echo-value\nexit 3\n"), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := (browserPlugin{exe: exe}).runWithInput(context.Background(), "t7", []byte("secret-echo-value"), "type", "--stdin", "--", "#pw")
	if err == nil || strings.Contains(err.Error(), "secret-echo-value") {
		t.Fatalf("error leaked secret: %v", err)
	}
}

func TestHandleBrowserRequestValidatesStdinField(t *testing.T) {
	p, _, q, _ := browserFixture(t)
	q.Args = []string{"type", "#pw", "--stdin"}
	q.Input = nil
	if _, err := handleBrowserRequest(p, q, time.Second); err == nil || !strings.Contains(err.Error(), "requires stdin input") {
		t.Fatalf("expected missing stdin input error, got %v", err)
	}

	badUTF8 := string([]byte{0xff})
	q.Input = &badUTF8
	if _, err := handleBrowserRequest(p, q, time.Second); err == nil || !strings.Contains(err.Error(), "bounded valid UTF-8") {
		t.Fatalf("expected invalid UTF-8 stdin error, got %v", err)
	}

	tooBig := strings.Repeat("x", browserTypeStdinLimit+1)
	q.Input = &tooBig
	if _, err := handleBrowserRequest(p, q, time.Second); err == nil || !strings.Contains(err.Error(), "bounded valid UTF-8") {
		t.Fatalf("expected oversized stdin error, got %v", err)
	}

	okInput := "unexpected"
	q.Args = []string{"snapshot"}
	q.Input = &okInput
	if _, err := handleBrowserRequest(p, q, time.Second); err == nil || !strings.Contains(err.Error(), errNoBrowserAccess.Error()) {
		t.Fatalf("expected access rejection for unexpected stdin input on non-type command, got %v", err)
	}
}
