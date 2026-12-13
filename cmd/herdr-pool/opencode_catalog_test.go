package main

import (
	"context"
	"encoding/json"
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
			args := opencodePreflightArgs(binary, target+"#high", "GET", "/api/model")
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

func TestOpenCodeSessionCallsStayStandalone(t *testing.T) {
	for _, args := range [][]string{{"session.create", "--data", "{}"}, {"session.get", "--param", "sessionID=ses_a"}} {
		want := append([]string{"opencode", "api", "--standalone"}, args...)
		if got := opencodePreflightArgs("opencode", "provider/family/model", args...); !slices.Equal(got, want) {
			t.Fatalf("unexpected session command %q", got)
		}
	}
}
