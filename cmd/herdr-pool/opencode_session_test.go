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

func TestOpencodeWarmLaunchWaitsForPinnedModel(t *testing.T) {
	const prompt = "  inspect the worktree and fix the failing test  "
	got := buildOpencodeLaunchArgs(LaunchOpts{
		BinPath:        "/usr/sbin/opencode",
		InteractiveTTY: true,
		Autonomous:     true,
		NativeSession:  "ses_ready1",
		Model:          "deepseek/deepseek-v4.1-flash",
		Effort:         "high",
		Task:           prompt,
		OpencodeWarm:   true,
	})
	want := []string{
		opencodePython, "-I", "-c", opencodeCatalogProbe,
		"/usr/sbin/opencode", "deepseek/deepseek-v4.1-flash#high", "--warm", "--",
		"--auto", "--session", "ses_ready1", "--prompt", strings.TrimSpace(prompt),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("warm interactive launch = %q, want %q", got, want)
	}
	if slices.Contains(got, "--standalone") {
		t.Fatalf("warm launch must not start a second cold server: %q", got)
	}

	// Only a pinned interactive task may replace the standalone server.
	for _, tt := range []struct {
		name string
		opts LaunchOpts
		want []string
	}{
		{
			name: "unpinned task keeps standalone",
			opts: LaunchOpts{BinPath: "opencode", InteractiveTTY: true, Task: "task", OpencodeWarm: true},
			want: []string{"opencode", "--standalone", "--prompt", "task"},
		},
		{
			name: "no task keeps standalone",
			opts: LaunchOpts{BinPath: "opencode", InteractiveTTY: true, NativeSession: "ses_1", OpencodeWarm: true},
			want: []string{"opencode", "--standalone", "--session", "ses_1"},
		},
		{
			name: "headless task keeps standalone run",
			opts: LaunchOpts{BinPath: "opencode", NativeSession: "ses_1", Model: "deepseek/deepseek-v4.1-flash", Task: "task", OpencodeWarm: true},
			want: []string{"opencode", "run", "--standalone", "--model", "deepseek/deepseek-v4.1-flash", "--session", "ses_1", "--", "task"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if args := buildOpencodeLaunchArgs(tt.opts); !slices.Equal(args, tt.want) {
				t.Fatalf("launch = %q, want %q", args, tt.want)
			}
		})
	}
}

func TestOpencodeWarmLaunchIsScopedToRegisteredProviders(t *testing.T) {
	registered := apiKeyProvider{ID: "deepseek", Label: "DeepSeek", Env: "HERDR_API_KEY_DEEPSEEK", OpenCode: true}
	for _, tt := range []struct {
		name                string
		pinned, tty, apiKey bool
		provider            apiKeyProvider
		task                string
		want                bool
	}{
		{"registered custom", true, true, true, registered, "long task", true},
		{"not pinned", false, true, true, registered, "long task", false},
		{"not interactive", true, false, true, registered, "long task", false},
		{"not an API key", true, true, false, registered, "long task", false},
		{"empty task", true, true, true, registered, "  ", false},
		{"google studio", true, true, true, googleStudioKeys, "long task", false},
		{"openrouter", true, true, true, openRouterKeys, "long task", false},
		{"not opencode capable", true, true, true, apiKeyProvider{ID: "fixture"}, "long task", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := opencodeWarmLaunch(tt.pinned, tt.tty, tt.apiKey, tt.provider, tt.task); got != tt.want {
				t.Fatalf("opencodeWarmLaunch() = %v, want %v", got, tt.want)
			}
		})
	}
}

const testOpencodeCatalog = `{"data":[
	{"id":"iceman-contributor-free","providerID":"opencode-go","enabled":true},
	{"id":"subq-savant-1.4-free","providerID":"opencode-go","enabled":true,"variants":[{"id":"low"},{"id":"high"}]},
	{"id":"disabled-model","providerID":"opencode-go","enabled":false,"variants":[{"id":"max"}]},
	{"id":"anthropic/claude-3.7-sonnet","providerID":"openrouter","enabled":true,"variants":[{"id":"medium"},{"id":"high"}]}
]}`

func testSessionJSON(id, provider, model, variant string) string {
	b, _ := json.Marshal(map[string]any{
		"data": map[string]any{
			"id":    id,
			"model": opencodeModelRef{ProviderID: provider, ID: model, Variant: variant},
		},
	})
	return string(b)
}

func assertOpencodeError(t *testing.T, err error, id string, wantAll, forbid []string) {
	t.Helper()
	if err == nil || id != "" {
		t.Fatalf("expected error containing %v, got id=%q, err=%v", wantAll, id, err)
	}
	msg := err.Error()
	for _, want := range wantAll {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q missing %q", msg, want)
		}
	}
	for _, bad := range forbid {
		if strings.Contains(msg, bad) {
			t.Fatalf("error %q must not contain %q", msg, bad)
		}
	}
}

func TestOpenCodeCatalogValidation(t *testing.T) {
	for _, tt := range []struct {
		name, model, effort, catalog string
		wantAll, forbid              []string
	}{
		{"empty catalog startup", "opencode-go/subq-savant-1.4-free", "high", `{"data":[]}`, []string{"empty", "starting up", "refusing to run a fallback model"}, []string{"does not have"}},
		{"missing provider", "missing-provider/subq-savant-1.4-free", "", testOpencodeCatalog, []string{"does not have provider", `"missing-provider"`, "refusing to run a fallback model"}, nil},
		{"missing model", "opencode-go/nonexistent-model", "", testOpencodeCatalog, []string{"does not have model", `"nonexistent-model"`, `"opencode-go"`, "refusing to run a fallback model"}, nil},
		{"disabled model", "opencode-go/disabled-model", "max", testOpencodeCatalog, []string{"opencode-go/disabled-model", "disabled", "refusing to run a fallback model"}, nil},
		{"unsupported variant lists ids", "opencode-go/subq-savant-1.4-free", "max", testOpencodeCatalog, []string{"does not have reasoning variant", `"max"`, "supported variants: low, high", "refusing to run a fallback model"}, nil},
		{"unsupported variant when none", "opencode-go/iceman-contributor-free", "max", testOpencodeCatalog, []string{"does not have reasoning variant", `"max"`, "supported variants: none", "refusing to run a fallback model"}, nil},
		{"duplicate entry prefers enabled", "opencode-go/subq-savant-1.4-free", "high", `{"data":[{"id":"subq-savant-1.4-free","providerID":"opencode-go","enabled":false},{"id":"subq-savant-1.4-free","providerID":"opencode-go","enabled":true,"variants":[{"id":"high"}]}]}`, nil, nil},
		{"default variant allowed", "opencode-go/subq-savant-1.4-free", "default", testOpencodeCatalog, nil, nil},
		{"nested model id with inline variant", "openrouter/anthropic/claude-3.7-sonnet#high", "low", testOpencodeCatalog, nil, nil},
		{"malformed invalid json", "opencode-go/subq-savant-1.4-free", "", `{"apiKey":"sk-secret-value"`, []string{"unexpected response from OpenCode's model catalog"}, []string{"sk-secret-value", "apiKey"}},
		{"malformed missing data key", "opencode-go/subq-savant-1.4-free", "", `{"error":"unauthorized","apiKey":"sk-secret-value"}`, []string{"unexpected response from OpenCode's model catalog"}, []string{"sk-secret-value", "apiKey", "unauthorized"}},
		{"malformed null data", "opencode-go/subq-savant-1.4-free", "", `{"data":null}`, []string{"unexpected response from OpenCode's model catalog"}, nil},
		{"malformed non-array data", "opencode-go/subq-savant-1.4-free", "", `{"data":"oops"}`, []string{"unexpected response from OpenCode's model catalog"}, nil},
		{"malformed null entries", "opencode-go/subq-savant-1.4-free", "", `{"data":[null,{}]}`, []string{"unexpected response from OpenCode's model catalog"}, nil},
		{"sanitizes control chars in variants", "opencode-go/subq-savant-1.4-free", "max", `{"data":[{"id":"subq-savant-1.4-free","providerID":"opencode-go","enabled":true,"variants":[{"id":"high\n\u001b[31mINJECT"}]}]}`, []string{"does not have reasoning variant", "high??[31mINJECT"}, []string{"\n", "\x1b"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want, err := parseOpencodeModelRef(tt.model, tt.effort)
			if err != nil {
				t.Fatalf("parseOpencodeModelRef: %v", err)
			}
			err = validateOpencodeCatalogModel([]byte(tt.catalog), want)
			if len(tt.wantAll) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			assertOpencodeError(t, err, "", tt.wantAll, tt.forbid)
		})
	}
}

func TestOpenCodeSessionPinningAndVerification(t *testing.T) {
	for _, tt := range []struct {
		name, model, effort, prevID, reply, wantID string
		wantSent                                   *opencodeModelRef
		wantAll, forbid                            []string
		maxCalls                                   int
	}{
		{"invalid empty inline variant", "opencode-go/subq-savant-1.4-free#", "high", "", "", "", nil, []string{"invalid OpenCode model"}, nil, 0},
		{"invalid empty model before hash", "opencode-go/#high", "", "", "", "", nil, []string{"invalid OpenCode model"}, nil, 0},
		{"invalid previous session id", "opencode-go/subq-savant-1.4-free", "high", "bad-id", "", "", nil, []string{"invalid OpenCode session ID"}, nil, 0},
		{"default variant normalized on create", "opencode-go/subq-savant-1.4-free", "default", "", testSessionJSON("ses_def1", "opencode-go", "subq-savant-1.4-free", "default"), "ses_def1", &opencodeModelRef{ProviderID: "opencode-go", ID: "subq-savant-1.4-free"}, nil, nil, 2},
		{"inline default overrides effort", "opencode-go/subq-savant-1.4-free#default", "high", "", testSessionJSON("ses_def2", "opencode-go", "subq-savant-1.4-free", ""), "ses_def2", &opencodeModelRef{ProviderID: "opencode-go", ID: "subq-savant-1.4-free"}, nil, nil, 2},
		{"nested model id with inline variant", "openrouter/anthropic/claude-3.7-sonnet#high", "low", "", testSessionJSON("ses_nested1", "openrouter", "anthropic/claude-3.7-sonnet", "high"), "ses_nested1", &opencodeModelRef{ProviderID: "openrouter", ID: "anthropic/claude-3.7-sonnet", Variant: "high"}, nil, nil, 2},
		{"new rejects wrong variant", "opencode-go/subq-savant-1.4-free", "high", "", testSessionJSON("ses_v1", "opencode-go", "subq-savant-1.4-free", "low"), "", nil, []string{"opencode-go/subq-savant-1.4-free#low", "expected opencode-go/subq-savant-1.4-free#high", "refusing to run a fallback model"}, nil, 2},
		{"new rejects unexpected variant for default", "opencode-go/subq-savant-1.4-free", "default", "", testSessionJSON("ses_v2", "opencode-go", "subq-savant-1.4-free", "high"), "", nil, []string{"opencode-go/subq-savant-1.4-free#high", "expected opencode-go/subq-savant-1.4-free", "refusing to run a fallback model"}, nil, 2},
		{"new rejects omitted model binding", "opencode-go/subq-savant-1.4-free", "high", "", `{"data":{"id":"ses_v3"}}`, "", nil, []string{"omitted its model binding", "refusing to run a fallback model"}, nil, 2},
		{"new rejects invalid session id", "opencode-go/subq-savant-1.4-free", "high", "", testSessionJSON("not_a_ses_id", "opencode-go", "subq-savant-1.4-free", "high"), "", nil, []string{"unexpected response from the OpenCode session API"}, nil, 2},
		{"malformed session response hides secrets", "opencode-go/subq-savant-1.4-free", "high", "", `{"authorization":"Bearer topsecret-token"}`, "", nil, []string{"unexpected response from the OpenCode session API"}, []string{"topsecret-token", "authorization"}, 2},
		{"resume rejects mismatched session id", "opencode-go/subq-savant-1.4-free", "high", "ses_expected1", testSessionJSON("ses_different2", "opencode-go", "subq-savant-1.4-free", "high"), "", nil, []string{"resumed session", "ses_different2", "ses_expected1", "refusing to run a fallback session"}, nil, 2},
		{"resume rejects wrong variant", "opencode-go/subq-savant-1.4-free", "high", "ses_resume1", testSessionJSON("ses_resume1", "opencode-go", "subq-savant-1.4-free", "low"), "", nil, []string{"opencode-go/subq-savant-1.4-free#low", "expected opencode-go/subq-savant-1.4-free#high", "refusing to run a fallback model"}, nil, 2},
		{"resume succeeds with nested model and variant", "openrouter/anthropic/claude-3.7-sonnet", "medium", "ses_resume_ok", testSessionJSON("ses_resume_ok", "openrouter", "anthropic/claude-3.7-sonnet", "medium"), "ses_resume_ok", nil, nil, nil, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			call := func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				if calls > tt.maxCalls {
					t.Fatalf("unexpected extra call #%d (%q); must not retry", calls, args)
				}
				if slices.Equal(args, []string{"GET", "/api/model"}) {
					return []byte(testOpencodeCatalog), nil
				}
				if tt.prevID != "" {
					if !slices.Equal(args, []string{"session.get", "--param", "sessionID=" + tt.prevID}) {
						t.Fatalf("unexpected resume args: %q", args)
					}
				} else if tt.wantSent != nil {
					var req struct {
						Model    opencodeModelRef
						Location map[string]string
					}
					if len(args) != 3 || args[0] != "session.create" || args[1] != "--data" ||
						json.Unmarshal([]byte(args[2]), &req) != nil ||
						req.Model != *tt.wantSent || req.Location["directory"] != "/worktree" {
						t.Fatalf("unexpected session.create payload: %q", args)
					}
				}
				return []byte(tt.reply), nil
			}
			gotID, err := prepareOpencodeSession(context.Background(), call, "/worktree", tt.model, tt.effort, tt.prevID)
			if len(tt.wantAll) > 0 {
				assertOpencodeError(t, err, gotID, tt.wantAll, tt.forbid)
				return
			}
			if err != nil || gotID != tt.wantID {
				t.Fatalf("prepareOpencodeSession() = (%q, %v), want (%q, nil)", gotID, err, tt.wantID)
			}
		})
	}
}
