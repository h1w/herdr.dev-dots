package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestOpenCodePinsTUISessionBeforeSendingTask(t *testing.T) {
	const selected = "opencode-go/subq-savant-1.4-free"
	const previous = "ses_test123"
	const catalog = `{"data":[
		{"id":"iceman-contributor-free","providerID":"opencode-go","enabled":true},
		{"id":"subq-savant-1.4-free","providerID":"opencode-go","enabled":true,"variants":[{"id":"max"}]}
	]}`
	const prepared = `{"data":{"id":"ses_test123","model":{"providerID":"opencode-go","id":"subq-savant-1.4-free","variant":"max"}}}`
	const fallback = `{"data":{"id":"ses_test123","model":{"providerID":"opencode-go","id":"iceman-contributor-free"}}}`
	for _, tt := range []struct {
		name, previousID, listing, reply, wantError string
	}{
		{"fresh", "", catalog, prepared, ""},
		{"resume", previous, catalog, prepared, ""},
		{"wrong model", "", catalog, fallback, "refusing to run a fallback model"},
		{"wrong saved model", previous, catalog, fallback, "refusing to run a fallback model"},
		{"model missing", "", `{"data":[{"id":"iceman-contributor-free","providerID":"opencode-go","enabled":true}]}`, "", "does not have"},
		{"effort missing", "", strings.Replace(catalog, `"max"`, `"high"`, 1), "", "does not have"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			call := func(_ context.Context, args ...string) ([]byte, error) {
				if slices.Equal(args, []string{"GET", "/api/model"}) {
					return []byte(tt.listing), nil
				}
				if tt.reply == "" {
					t.Fatalf("must not create a session or send the task: %q", args)
				}
				if tt.previousID != "" {
					if !slices.Equal(args, []string{"session.get", "--param", "sessionID=" + previous}) {
						t.Fatalf("unexpected resume request: %q", args)
					}
				} else {
					var data struct {
						Model    opencodeModelRef
						Location map[string]string
					}
					if len(args) != 3 || args[0] != "session.create" || args[1] != "--data" ||
						json.Unmarshal([]byte(args[2]), &data) != nil ||
						data.Model != (opencodeModelRef{ProviderID: "opencode-go", ID: "subq-savant-1.4-free", Variant: "max"}) ||
						data.Location["directory"] != "/worktree" {
						t.Fatalf("request did not pin the model, variant and worktree: %q", args)
					}
				}
				return []byte(tt.reply), nil
			}
			id, err := prepareOpencodeSession(context.Background(), call, "/worktree", selected, "max", tt.previousID)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) || id != "" {
					t.Fatalf("expected rejection %q, got %q, %v", tt.wantError, id, err)
				}
				return
			}
			if err != nil || id != previous {
				t.Fatalf("pinned session = %q, %v", id, err)
			}
			args := buildOpencodeLaunchArgs(LaunchOpts{BinPath: "opencode", InteractiveTTY: true, Autonomous: true, NativeSession: id, Resume: tt.previousID != "", Task: "actual task"})
			if !slices.Equal(args, []string{"opencode", "--standalone", "--auto", "--session", previous, "--prompt", "actual task"}) {
				t.Fatalf("TUI must attach the pinned session before sending the task: %q", args)
			}
			args = buildOpencodeLaunchArgs(LaunchOpts{BinPath: "opencode", NativeSession: id, Model: selected, Effort: "max", Task: "actual task", Resume: tt.previousID != ""})
			if !slices.Equal(args, []string{"opencode", "run", "--standalone", "--model", selected + "#max", "--session", previous, "--", "actual task"}) {
				t.Fatalf("headless OpenCode must use the same verified binding: %q", args)
			}
		})
	}
}
