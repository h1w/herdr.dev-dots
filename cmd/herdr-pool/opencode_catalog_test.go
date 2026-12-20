package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	catalogTarget = "provider/family/model:free#high"

	// Provider settings and headers marked below must stay inside the sandbox.
	catalogReady    = `{"data":[{"id":"family/model:free","providerID":"provider","enabled":true,"variants":[{"id":"high"}],"headers":"omit-this-setting"}]}`
	catalogNoisy    = `{"data":[null,{},{"id":"family/model:free","providerID":"provider","enabled":true,"variants":[null,{},{"id":"high","settings":"omit-this-setting"}],"headers":"omit-this-setting"}]}`
	catalogOther    = `{"data":[{"id":"family/model:free","providerID":"other","enabled":true,"variants":[{"id":"high"}]},{"id":"model:free","providerID":"provider/family","enabled":true,"variants":[{"id":"high"}]}]}`
	catalogDisabled = `{"data":[{"id":"family/model:free","providerID":"provider","enabled":false,"variants":[{"id":"high"}]}]}`
	// catalogIncomplete is published before a provider plugin learns its
	// variants; it must not count as ready.
	catalogIncomplete = `{"data":[{"id":"family/model:free","providerID":"provider","enabled":true}]}`
	catalogEmpty      = `{"data":[]}`
	catalogInvalid    = `{"data":"omit-this-setting"}`
)

// fakeOpenCode stands in for the OpenCode binary. The serve branch publishes a
// private endpoint, records its temporary password and lifecycle, and stops on
// stdin EOF. The TUI branch records its launch first so an early launch is
// visible even when its assertions fail, then records the exact argv.
const fakeOpenCode = `#!/bin/sh
set -eu
if [ "$1" = "serve" ]; then
  test "$*" = "serve --stdio --hostname 127.0.0.1 --port 0"
  test -n "$OPENCODE_PASSWORD"
  printf '%s' "$OPENCODE_PASSWORD" > server.password
  echo start >> lifecycle
  printf '{"url":"%s"}\n' "$SERVER_URL"
  cat >/dev/null
  echo stop >> lifecycle
  exit 0
fi
echo launch >> tui.launch
test "$1" = "--server"
test "$2" = "$SERVER_URL"
shift 2
test -n "$OPENCODE_PASSWORD"
test "$OPENCODE_PASSWORD" = "$(cat server.password)"
test -f ready
: > tui.args
for arg in "$@"; do
  printf '%s\0' "$arg" >> tui.args
done
exit "${STUB_TUI_EXIT:-7}"
`

// catalogReply scripts one /api/model response. A stalled reply blocks until
// the probe hits its deadline; ready marks the pinned model as published.
type catalogReply struct {
	body  string
	delay time.Duration
	stall bool
	ready bool
}

// startCatalogServer serves scripted model replies. Every request must be an
// authenticated GET using the private server's temporary password, and an
// unexpected extra read fails the test. repeatLast keeps answering with the
// final reply so a never-ready catalog can be exercised.
func startCatalogServer(t *testing.T, dir string, repeatLast bool, replies ...catalogReply) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if r.Method != http.MethodGet || r.URL.Path != "/api/model" || !ok || user != "opencode" || password == "" {
			t.Error("expected an authenticated model read")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if want, err := os.ReadFile(filepath.Join(dir, "server.password")); err != nil || string(want) != password {
			t.Error("model read must use the private server's temporary password")
		}
		index := int(calls.Add(1)) - 1
		if index >= len(replies) {
			if !repeatLast || len(replies) == 0 {
				t.Error("unexpected extra model read")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			index = len(replies) - 1
		}
		reply := replies[index]
		if reply.delay > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(reply.delay):
			}
		}
		if reply.stall {
			<-r.Context().Done()
			return
		}
		if reply.ready {
			if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600); err != nil {
				t.Error(err)
			}
		}
		fmt.Fprint(w, reply.body)
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func writeFakeOpenCode(t *testing.T, dir string) string {
	t.Helper()
	binary := filepath.Join(dir, "opencode")
	if err := os.WriteFile(binary, []byte(fakeOpenCode), 0o700); err != nil {
		t.Fatal(err)
	}
	return binary
}

// warmArgs builds the production warm launch for the fake binary in dir.
func warmArgs(t *testing.T, dir, task string) []string {
	t.Helper()
	args := buildOpencodeLaunchArgs(LaunchOpts{
		BinPath:        writeFakeOpenCode(t, dir),
		InteractiveTTY: true,
		Autonomous:     true,
		OpencodeWarm:   true,
		NativeSession:  "ses_ready1",
		Model:          "provider/family/model:free",
		Effort:         "high",
		Task:           task,
	})
	if !slices.Contains(args, "--warm") || slices.Contains(args, "--standalone") {
		t.Fatalf("expected the warm launcher, got %q", args)
	}
	return args
}

// fakeCommand runs a probe argv against the stub server, in the test directory
// where the stub records its state.
func fakeCommand(ctx context.Context, dir string, args []string, serverURL string, env ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "SERVER_URL=" + serverURL}, env...)
	return cmd
}

func TestOpenCodeCatalogStartup(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		replies []catalogReply
		reject  bool
	}{
		{"cold then partially loaded", []catalogReply{{body: catalogEmpty}, {body: catalogOther}, {body: catalogIncomplete}, {body: catalogNoisy}}, false},
		{"invalid response", []catalogReply{{body: catalogInvalid}}, true},
		{"late timeout preserves partial result", []catalogReply{{body: catalogIncomplete}, {stall: true}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.replies[len(tt.replies)-1].stall && testing.Short() {
				t.Skip("exercises the full catalog deadline")
			}
			t.Parallel()
			dir := t.TempDir()
			server, calls := startCatalogServer(t, dir, false, tt.replies...)
			args := opencodePreflightArgs(writeFakeOpenCode(t, dir), catalogTarget, false, "GET", "/api/model")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			out, err := fakeCommand(ctx, dir, args, server.URL).Output()
			if (err != nil) != tt.reject || strings.Contains(string(out), "omit-this-setting") || int(calls.Load()) != len(tt.replies) {
				t.Fatalf("got %d requests, error %v and response %q", calls.Load(), err, out)
			}
			if events, err := os.ReadFile(filepath.Join(dir, "lifecycle")); err != nil || string(events) != "start\nstop\n" {
				t.Fatalf("unexpected private server lifecycle %q, %v", events, err)
			}
			switch {
			case tt.reject:
				_, failure := prepareOpencodeSession(ctx, func(context.Context, ...string) ([]byte, error) {
					return out, err
				}, dir, "provider/family/model:free", "high", "")
				if failure == nil || !strings.Contains(failure.Error(), "Invalid response from OpenCode's private model API") {
					t.Fatalf("unexpected catalog failure %v", failure)
				}
			case tt.replies[len(tt.replies)-1].stall:
				err := validateOpencodeCatalogModel(out, opencodeModelRef{ProviderID: "provider", ID: "family/model:free", Variant: "high"})
				if err == nil || !strings.Contains(err.Error(), "supported variants: none") {
					t.Fatalf("expected the last partial catalog, got %s, %v", out, err)
				}
			default:
				var catalog struct {
					Data []struct {
						opencodeModelRef
						Enabled  bool
						Variants []struct{ ID string }
					}
				}
				if err := json.Unmarshal(out, &catalog); err != nil || len(catalog.Data) != 1 {
					t.Fatalf("invalid model list %q", out)
				}
				model := catalog.Data[0]
				if model.ProviderID+"/"+model.ID != "provider/family/model:free" || !model.Enabled || len(model.Variants) != 1 || model.Variants[0].ID != "high" {
					t.Fatalf("expected the selected provider and variant, got %q", out)
				}
			}
		})
	}
}

// The warm launcher must publish a catalog with the pinned model in one
// private server, then hand that same server and its temporary password to the
// TUI with the task as a single argument.
func TestOpenCodeWarmLaunchSendsPromptToPinnedServer(t *testing.T) {
	t.Parallel()
	firstPrompt := strings.TrimSpace(strings.Repeat("Проверь \"задачу\" в каталоге work/пример и запусти тесты.\n", 75))
	for _, exitCode := range []int{0, 7} {
		t.Run("tui exit "+strconv.Itoa(exitCode), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			server, calls := startCatalogServer(t, dir, false,
				catalogReply{body: catalogOther},
				catalogReply{body: catalogDisabled},
				catalogReply{body: catalogIncomplete},
				catalogReply{body: catalogReady, ready: true},
			)
			args := warmArgs(t, dir, firstPrompt)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := fakeCommand(ctx, dir, args, server.URL, "STUB_TUI_EXIT="+strconv.Itoa(exitCode))
			_, err := cmd.Output()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exitCode || (err != nil) != (exitCode != 0) {
				t.Fatalf("warm supervisor must forward the TUI exit %d: %v", exitCode, err)
			}
			if got := calls.Load(); got != 4 {
				t.Fatalf("warm launch accepted the catalog after %d read(s), want 4", got)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "tui.args"))
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Split(string(raw), "\x00")
			if got[len(got)-1] != "" {
				t.Fatalf("TUI argv is not NUL terminated: %q", raw)
			}
			// Equality proves the multiline task is one argument, sent once.
			if want := []string{"--auto", "--session", "ses_ready1", "--prompt", firstPrompt}; !slices.Equal(got[:len(got)-1], want) {
				t.Fatalf("TUI argv = %q, want %q", got[:len(got)-1], want)
			}
			if launch, err := os.ReadFile(filepath.Join(dir, "tui.launch")); err != nil || string(launch) != "launch\n" {
				t.Fatalf("TUI must start exactly once: %q, %v", launch, err)
			}
			if events, err := os.ReadFile(filepath.Join(dir, "lifecycle")); err != nil || string(events) != "start\nstop\n" {
				t.Fatalf("unexpected private server lifecycle %q, %v", events, err)
			}
		})
	}
}

func TestOpenCodeWarmLaunchDoesNotStartTUIWithoutPinnedModel(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the full catalog readiness deadline")
	}
	t.Parallel()
	dir := t.TempDir()
	server, calls := startCatalogServer(t, dir, true, catalogReply{body: catalogOther})
	args := warmArgs(t, dir, "must not run")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := fakeCommand(ctx, dir, args, server.URL).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("warm supervisor error %v, output %q", err, out)
	}
	if msg := strings.TrimSpace(string(out)); msg != opencodeCatalogReadinessError {
		t.Fatalf("unexpected rejection output %q", msg)
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("warm launch gave up after %d read(s)", got)
	}
	if launch, err := os.ReadFile(filepath.Join(dir, "tui.launch")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("TUI must not start before the pinned model is available: %q, %v", launch, err)
	}
	if events, err := os.ReadFile(filepath.Join(dir, "lifecycle")); err != nil || string(events) != "start\nstop\n" {
		t.Fatalf("unexpected private server lifecycle %q, %v", events, err)
	}
}

func TestGoogleOpenCodeCatalogSlowFirstRead(t *testing.T) {
	if testing.Short() {
		t.Skip("exercises a catalog read beyond the default 5s deadline")
	}
	t.Parallel()
	dir := t.TempDir()
	const body = `{"data":[{"id":"gemini-test","providerID":"google","enabled":true}]}`
	server, calls := startCatalogServer(t, dir, false, catalogReply{body: body, delay: 5500 * time.Millisecond})
	args := opencodePreflightArgs(writeFakeOpenCode(t, dir), "google/gemini-test", false, "GET", "/api/model")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := fakeCommand(ctx, dir, args, server.URL).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("slow Google catalog: %s", exit.Stderr)
		}
		t.Fatal(err)
	}
	if err := validateOpencodeCatalogModel(out, opencodeModelRef{ProviderID: "google", ID: "gemini-test"}); err != nil || calls.Load() != 1 {
		t.Fatalf("unexpected catalog after %d reads: %v", calls.Load(), err)
	}
}

func TestOpenCodeCatalogPreflightReadiness(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		replies    []catalogReply
		repeatLast bool
		slow       bool
	}{
		{"waits for the exact pinned model", []catalogReply{{body: catalogOther}, {body: catalogOther}, {body: catalogReady}}, false, false},
		{"returns a partial catalog for specific diagnostics", []catalogReply{{body: catalogOther}}, true, true},
		{"reports readiness when no catalog answers", []catalogReply{{stall: true}}, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.slow && testing.Short() {
				t.Skip("exercises the full readiness deadline")
			}
			t.Parallel()
			dir := t.TempDir()
			server, calls := startCatalogServer(t, dir, tt.repeatLast, tt.replies...)
			args := opencodePreflightArgs(writeFakeOpenCode(t, dir), catalogTarget, true, "GET", "/api/model")
			if args[len(args)-1] != "--readiness" {
				t.Fatalf("custom preflight must request the bounded readiness deadline: %q", args)
			}
			// The embedded helper runs unmodified, so the real deadline and its
			// diagnostics are covered.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			start := time.Now()
			out, err := fakeCommand(ctx, dir, args, server.URL).Output()
			elapsed := time.Since(start)

			switch {
			case tt.replies[0].stall:
				if elapsed < 10*time.Second {
					t.Fatalf("readiness deadline returned after %v, want the full bounded wait", elapsed)
				}
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() == 0 {
					t.Fatalf("expected a readiness failure, got %v", err)
				}
				if msg := strings.TrimSpace(string(exit.Stderr)); msg != opencodeCatalogReadinessError {
					t.Fatalf("stderr = %q, want %q", msg, opencodeCatalogReadinessError)
				}
				_, failure := prepareOpencodeSession(context.Background(), func(context.Context, ...string) ([]byte, error) {
					return out, err
				}, dir, "provider/family/model:free", "high", "")
				if failure == nil || !strings.Contains(failure.Error(), opencodeCatalogReadinessError) || strings.Contains(failure.Error(), "is unavailable") {
					t.Fatalf("parent readiness failure = %v", failure)
				}
			case tt.repeatLast:
				if err != nil {
					t.Fatalf("partial catalog preflight failed: %v", err)
				}
				if elapsed < 10*time.Second {
					t.Fatalf("bounded deadline was not applied: %v", elapsed)
				}
				_, failure := prepareOpencodeSession(context.Background(), func(context.Context, ...string) ([]byte, error) {
					return out, nil
				}, dir, "provider/family/model:free", "high", "")
				if failure == nil || !strings.Contains(failure.Error(), `does not have provider "provider"`) {
					t.Fatalf("specific catalog failure = %v", failure)
				}
			default:
				if err != nil {
					t.Fatalf("readiness preflight failed: %v (%q)", err, out)
				}
				var catalog struct {
					Data []struct {
						ProviderID string `json:"providerID"`
					} `json:"data"`
				}
				if err := json.Unmarshal(out, &catalog); err != nil || len(catalog.Data) != 1 || catalog.Data[0].ProviderID != "provider" {
					t.Fatalf("preflight returned the wrong catalog: %q", out)
				}
				if got := calls.Load(); got != 3 {
					t.Fatalf("preflight stopped after %d read(s), want 3", got)
				}
			}
			if events, err := os.ReadFile(filepath.Join(dir, "lifecycle")); err != nil || string(events) != "start\nstop\n" {
				t.Fatalf("unexpected private server lifecycle %q, %v", events, err)
			}
		})
	}
}

func TestOpenCodeSessionCallsStayStandalone(t *testing.T) {
	for _, args := range [][]string{{"session.create", "--data", "{}"}, {"session.get", "--param", "sessionID=ses_a"}} {
		want := append([]string{"opencode", "api", "--standalone"}, args...)
		for _, custom := range []bool{false, true} {
			if got := opencodePreflightArgs("opencode", "provider/family/model", custom, args...); !slices.Equal(got, want) {
				t.Fatalf("unexpected session command %q", got)
			}
		}
	}
}
