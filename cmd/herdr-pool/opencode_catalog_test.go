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
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenCodeCatalogStartup(t *testing.T) {
	const target = "provider/family/model:free"
	const ready = `{"data":[null,{},{"id":"family/model:free","providerID":"provider","enabled":true,"variants":[null,{},{"id":"high","settings":"omit-this-setting"}],"headers":"omit-this-setting"}]}`
	const other = `{"data":[{"id":"family/model:free","providerID":"other","enabled":true}]}`
	const noVariantsYet = `{"data":[{"id":"family/model:free","providerID":"provider","enabled":true}]}`
	for _, tt := range []struct {
		name    string
		replies []string
		reject  bool
	}{
		{"cold then partially loaded", []string{`{"data":[]}`, other, noVariantsYet, ready}, false},
		{"invalid response", []string{`{"data":"omit-this-setting"}`}, true},
		{"late timeout preserves partial result", []string{noVariantsYet, ""}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stall := tt.replies[len(tt.replies)-1] == ""
			if stall && testing.Short() {
				t.Skip("exercises the full catalog deadline")
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, password, ok := r.BasicAuth()
				if r.Method != "GET" || r.URL.Path != "/api/model" || !ok || user != "opencode" || password == "" {
					t.Error("expected authenticated model read")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				index := int(calls.Add(1)) - 1
				if index >= len(tt.replies) {
					t.Error("unexpected extra request")
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if tt.replies[index] == "" {
					<-r.Context().Done()
					return
				}
				fmt.Fprint(w, tt.replies[index])
			}))
			defer server.Close()
			dir := t.TempDir()
			// Stand in for 'serve --stdio'. One server must survive every
			// empty read, then shut down on EOF even on a malformed reply.
			binary := filepath.Join(dir, "opencode")
			const stub = `#!/bin/sh
set -eu
test "$*" = "serve --stdio --hostname 127.0.0.1 --port 0"
test -n "$OPENCODE_PASSWORD"
echo start >> lifecycle
printf '{"url":"%s"}\n' "$SERVER_URL"
cat >/dev/null
echo stop >> lifecycle
`
			if err := os.WriteFile(binary, []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			args := opencodePreflightArgs(binary, target+"#high", false, "GET", "/api/model")
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=/usr/bin:/bin", "SERVER_URL=" + server.URL}
			out, err := cmd.Output()
			if (err != nil) != tt.reject || strings.Contains(string(out), "omit-this-setting") || int(calls.Load()) != len(tt.replies) {
				t.Fatalf("got %d requests, error %v and response %q", calls.Load(), err, out)
			}
			if events, err := os.ReadFile(filepath.Join(dir, "lifecycle")); err != nil || string(events) != "start\nstop\n" {
				t.Fatalf("unexpected server lifecycle %q, %v", events, err)
			}
			if tt.reject {
				_, failure := prepareOpencodeSession(ctx, func(context.Context, ...string) ([]byte, error) {
					return out, err
				}, dir, target, "high", "")
				if failure == nil || !strings.Contains(failure.Error(), "Invalid response from OpenCode's private model API") {
					t.Fatalf("unexpected catalog failure %v", failure)
				}
			} else if stall {
				err := validateOpencodeCatalogModel(out, opencodeModelRef{ProviderID: "provider", ID: "family/model:free", Variant: "high"})
				if err == nil || !strings.Contains(err.Error(), "supported variants: none") {
					t.Fatalf("expected the last partial catalog, got %s, %v", out, err)
				}
			} else {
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
				if model.ProviderID+"/"+model.ID != target || !model.Enabled || len(model.Variants) != 1 || model.Variants[0].ID != "high" {
					t.Fatalf("expected the selected provider and variant, got %q", out)
				}
			}
		})
	}
}

func TestOpenCodeWarmLaunchStartsTUIOnReadyServer(t *testing.T) {
	const target = "provider/family/model:free#high"
	const ready = `{"data":[{"id":"family/model:free","providerID":"provider","enabled":true,"variants":[{"id":"high"}],"headers":"omit-this-setting"}]}`
	const other = `{"data":[{"id":"family/model:free","providerID":"other","enabled":true,"variants":[{"id":"high"}]},{"id":"model:free","providerID":"provider/family","enabled":true,"variants":[{"id":"high"}]}]}`
	const disabled = `{"data":[{"id":"family/model:free","providerID":"provider","enabled":false,"variants":[{"id":"high"}]}]}`
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if r.Method != "GET" || r.URL.Path != "/api/model" || !ok || user != "opencode" || password == "" {
			t.Error("expected authenticated model read")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch int(calls.Add(1)) - 1 {
		case 0:
			fmt.Fprint(w, other)
		case 1:
			fmt.Fprint(w, disabled)
		default:
			fmt.Fprint(w, ready)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	binary := filepath.Join(dir, "opencode")
	const stub = `#!/bin/sh
set -eu
if [ "$1" = "serve" ]; then
  test "$*" = "serve --stdio --hostname 127.0.0.1 --port 0"
  test -n "$OPENCODE_PASSWORD"
  echo start >> lifecycle
  printf '{"url":"%s"}\n' "$SERVER_URL"
  cat >/dev/null
  echo stop >> lifecycle
  exit 0
fi
test "$1" = "--server"
test "$2" = "$SERVER_URL"
shift 2
test -n "$OPENCODE_PASSWORD"
for arg in "$@"; do
  test "$arg" != "--standalone"
done
echo "$*" >> tui
exit 7
`
	if err := os.WriteFile(binary, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args := append(opencodeWarmArgs(binary, target), "--auto", "--session", "ses_ready1", "--prompt", "actual task")
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "SERVER_URL=" + server.URL}
	out, err := cmd.Output()
	if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 7 {
		t.Fatalf("warm supervisor exit = %v, error %v, output %q", cmd.ProcessState, err, out)
	}
	if calls.Load() < 3 {
		t.Fatalf("warm supervisor accepted the catalog after %d request(s)", calls.Load())
	}
	if tui, err := os.ReadFile(filepath.Join(dir, "tui")); err != nil || string(tui) != "--auto --session ses_ready1 --prompt actual task\n" {
		t.Fatalf("unexpected TUI args %q, %v", tui, err)
	}
	if events, err := os.ReadFile(filepath.Join(dir, "lifecycle")); err != nil || string(events) != "start\nstop\n" {
		t.Fatalf("unexpected server lifecycle %q, %v", events, err)
	}
}

func TestOpenCodeWarmLaunchDoesNotStartTUIWithoutPinnedModel(t *testing.T) {
	const missing = `{"data":[{"id":"family/model:free","providerID":"other","enabled":true}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); !ok {
			t.Error("expected authenticated model read")
		}
		fmt.Fprint(w, missing)
	}))
	defer server.Close()

	dir := t.TempDir()
	binary := filepath.Join(dir, "opencode")
	const stub = `#!/bin/sh
set -eu
if [ "$1" = "serve" ]; then
  echo start >> lifecycle
  printf '{"url":"%s"}\n' "$SERVER_URL"
  cat >/dev/null
  echo stop >> lifecycle
  exit 0
fi
echo "$*" > tui
exit 7
`
	if err := os.WriteFile(binary, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args := append(opencodeWarmArgs(binary, "provider/family/model:free#high"), "--prompt", "must not run")
	// The production deadline is long enough for a cold provider; shorten only
	// this regression copy so a missing model fails the launch promptly.
	args[3] = strings.Replace(opencodeCatalogProbe, "CUSTOM_CATALOG_TIMEOUT = 12", "CUSTOM_CATALOG_TIMEOUT = 0.25", 1)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "SERVER_URL=" + server.URL}
	out, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("warm supervisor exit = %v, error %v, output %q", cmd.ProcessState, err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "tui")); err == nil {
		t.Fatal("TUI must not start before the pinned model is available")
	}
	if events, err := os.ReadFile(filepath.Join(dir, "lifecycle")); err != nil || string(events) != "start\nstop\n" {
		t.Fatalf("unexpected server lifecycle %q, %v", events, err)
	}
	if msg := string(out); strings.TrimSpace(msg) != opencodeCatalogReadinessError {
		t.Fatalf("unexpected rejection output %q", msg)
	}
}

func TestOpenCodeCatalogPreflightReadiness(t *testing.T) {
	const target = "provider/family/model:free#high"
	const other = `{"data":[{"id":"family/model:free","providerID":"other","enabled":true}]}`
	const ready = `{"data":[{"id":"family/model:free","providerID":"provider","enabled":true,"variants":[{"id":"high"}]}]}`
	for _, tt := range []struct {
		name       string
		readyAfter int32 // 0 never becomes ready
		stall      bool
	}{
		{"waits for the exact pinned model", 3, false},
		{"returns a partial catalog for specific diagnostics", 0, false},
		{"reports readiness when no catalog answers", 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, _, ok := r.BasicAuth(); !ok {
					t.Error("expected authenticated model read")
				}
				if tt.stall {
					<-r.Context().Done()
					return
				}
				if n := int(calls.Add(1)); tt.readyAfter != 0 && n >= int(tt.readyAfter) {
					fmt.Fprint(w, ready)
					return
				}
				fmt.Fprint(w, other)
			}))
			defer server.Close()

			dir := t.TempDir()
			binary := filepath.Join(dir, "opencode")
			const stub = `#!/bin/sh
set -eu
test "$*" = "serve --stdio --hostname 127.0.0.1 --port 0"
test -n "$OPENCODE_PASSWORD"
printf '{"url":"%s"}\n' "$SERVER_URL"
cat >/dev/null
`
			if err := os.WriteFile(binary, []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			args := opencodePreflightArgs(binary, target, true, "GET", "/api/model")
			if args[len(args)-1] != "--readiness" {
				t.Fatalf("custom preflight must request the bounded readiness deadline: %q", args)
			}
			// Shorten only this copy so the bounded deadline test stays fast.
			args[3] = strings.Replace(opencodeCatalogProbe, "CUSTOM_CATALOG_TIMEOUT = 12", "CUSTOM_CATALOG_TIMEOUT = 0.5", 1)
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=/usr/bin:/bin", "SERVER_URL=" + server.URL}
			start := time.Now()
			out, err := cmd.Output()
			elapsed := time.Since(start)

			switch {
			case tt.stall:
				if elapsed < 300*time.Millisecond || elapsed > 5*time.Second {
					t.Fatalf("readiness deadline returned after %v", elapsed)
				}
				if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() == 0 {
					t.Fatalf("expected a readiness failure, got %v", err)
				}
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatalf("expected an exit error, got %v", err)
				}
				if msg := strings.TrimSpace(string(exit.Stderr)); msg != opencodeCatalogReadinessError {
					t.Fatalf("stderr = %q, want %q", msg, opencodeCatalogReadinessError)
				}
				_, failure := prepareOpencodeSession(context.Background(), func(context.Context, ...string) ([]byte, error) {
					return out, err
				}, dir, target, "high", "")
				if failure == nil || !strings.Contains(failure.Error(), opencodeCatalogReadinessError) || strings.Contains(failure.Error(), "is unavailable") {
					t.Fatalf("parent readiness failure = %v", failure)
				}
			case tt.readyAfter == 0:
				if err != nil {
					t.Fatalf("partial catalog preflight failed: %v", err)
				}
				if elapsed < 300*time.Millisecond {
					t.Fatalf("bounded deadline was not applied: %v", elapsed)
				}
				_, failure := prepareOpencodeSession(context.Background(), func(context.Context, ...string) ([]byte, error) {
					return out, nil
				}, dir, target, "high", "")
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
				if calls.Load() < tt.readyAfter {
					t.Fatalf("preflight stopped before the pinned model was ready: %d request(s)", calls.Load())
				}
			}
		})
	}
}

func TestOpenCodeSessionCallsStayStandalone(t *testing.T) {
	for _, args := range [][]string{{"session.create", "--data", "{}"}, {"session.get", "--param", "sessionID=ses_a"}} {
		want := append([]string{"opencode", "api", "--standalone"}, args...)
		if got := opencodePreflightArgs("opencode", "provider/family/model", false, args...); !slices.Equal(got, want) {
			t.Fatalf("unexpected session command %q", got)
		}
	}
}
