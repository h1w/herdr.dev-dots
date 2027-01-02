package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"herdr-pool/internal/hindroute"
	"herdr-pool/shared/commandcode"
	"herdr-pool/shared/zcodecatalog"
)

func routerTestPaths(t *testing.T) Paths {
	t.Helper()
	p := Paths{ConfigDir: t.TempDir(), VaultsDir: t.TempDir()}
	p.LockFile = filepath.Join(p.ConfigDir, ".lock")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("OPENCODE_ROUTER_MODELS", "")
	return p
}

func routerTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRouterModelsMigratesLegacyDefaultsOffline(t *testing.T) {
	p := routerTestPaths(t)
	routerTestFile(t, p.RouterSettingsFile(), `{"enable_opencode_zen":false,"enable_openrouter":false}`)
	status, err := readRouterModels(p, Registry{}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Fields(`
go:beam-contributor go:subq-savant-1.4-free go:iceman-contributor-free
zen:deepseek-v4.1-flash-free zen:mimo-v2.6-flash-free zen:hy4-flash-free zen:nemotron-3.5-super-vl-free
zen:flint-40b-free zen:iceman-free zen:nemotron-3.5-lightning-free zen:seaglass-alpha-free
openrouter:nvidia/nemotron-3.5-super-vl:free openrouter:particle-ai/particle-1:free
openrouter:google/gemma-4-31b-it:free openrouter:nvidia/nemotron-3-ultra-550b-a55b:free
openrouter:recursive/flint-v1.1:free openrouter:google/gemma-4-26b-a4b-it:free
openrouter:nvidia/nemotron-3.5-lightning:free openrouter:nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free`)
	var got []string
	for _, row := range status.Entries {
		got = append(got, row.Provider+":"+row.Model)
		if row.ID == "" || row.Enabled != (row.Provider == "go") {
			t.Errorf("incorrect migrated entry: %+v", row)
		}
	}
	if status.Revision != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("revision %d, entries %v; want revision zero and %v", status.Revision, got, want)
	}
	if _, err := os.Stat(filepath.Join(p.ConfigDir, "hindsight-model-priority.json")); !os.IsNotExist(err) {
		t.Fatalf("read should not create a priority file: %v", err)
	}
	wantProviders := []string{"go", "zen", "openrouter", "commandcode", hindroute.ZcodeProvider, hindroute.GoogleAIStudioID}
	if len(status.Providers) != len(wantProviders) {
		t.Fatalf("expected %d providers, got %d", len(wantProviders), len(status.Providers))
	}
	for i, provider := range status.Providers {
		wantCatalog := wantProviders[i] != hindroute.GoogleAIStudioID && wantProviders[i] != "commandcode"
		if provider.ID != wantProviders[i] || provider.Available || (len(provider.Models) > 0) != wantCatalog {
			t.Errorf("unexpected offline provider: %+v", provider)
		}
	}
}

func TestRouterModelsUsesLegacyConfigThenRuntimeEnvironment(t *testing.T) {
	p := routerTestPaths(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	helper := filepath.Join(home, ".local", "bin", "herdr-hindsight")
	repo := filepath.Join(home, "repo")
	script := filepath.Join(repo, "scripts", "herdr-hindsight.sh")
	routerTestFile(t, script, "")
	if err := os.MkdirAll(filepath.Dir(helper), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(script, helper); err != nil {
		t.Fatal(err)
	}
	routerTestFile(t, filepath.Join(repo, "compose", "hindsight", ".env"),
		"OPENCODE_ROUTER_MODELS='zen:from-dotenv, or:vendor/model:free' # retained order\nOPENROUTER_API_KEY=secret-not-for-output # comment\n")
	if err := os.Unsetenv("OPENCODE_ROUTER_MODELS"); err != nil {
		t.Fatal(err)
	}
	assertModels := func(want ...string) routerModelsStatus {
		t.Helper()
		status, err := readRouterModels(p, Registry{}, "")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, row := range status.Entries {
			got = append(got, row.Provider+":"+row.Model)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("models = %v, want %v", got, want)
		}
		return status
	}

	status := assertModels("zen:from-dotenv", "openrouter:vendor/model:free")
	data, err := json.Marshal(status)
	if err != nil || strings.Contains(string(data), "secret-not-for-output") || !status.Providers[2].Available {
		t.Fatalf("OpenRouter .env key must affect availability without being serialized (error %v)", err)
	}
	t.Setenv("OPENCODE_ROUTER_MODELS", "go:from-process,from-process")
	assertModels("go:from-process")
	routerTestFile(t, p.RouterSettingsFile(), `{"chat_models":["go:from-config","zen:from-config"],"embedding_models":["go:not-chat"]}`)
	assertModels("go:from-config", "zen:from-config")
	routerTestFile(t, p.RouterSettingsFile(), `{"chat_models":[", ",""]}`)
	assertModels("go:from-process")
}

func TestRouterModelsPreservesExplicitEmptyAndIgnoresLegacyConfig(t *testing.T) {
	p := routerTestPaths(t)
	routerTestFile(t, filepath.Join(p.ConfigDir, "hindsight-model-priority.json"), `{"revision":7,"entries":[]}`)
	routerTestFile(t, p.RouterSettingsFile(), "invalid legacy json")
	t.Setenv("OPENCODE_ROUTER_MODELS", "go:old-model")
	status, err := readRouterModels(p, Registry{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if status.Revision != 7 || !reflect.DeepEqual(status.Entries, []hindroute.Entry{}) {
		t.Fatalf("unexpected explicit priority: %+v", status)
	}
}

func TestRouterCatalogSeparatesSourcesAndFiltersNonChatModels(t *testing.T) {
	p := routerTestPaths(t)
	reg := Registry{Accounts: []Account{
		{ID: "oc-1", Harness: "opencode", EnabledModels: []string{"opencode-go/registered-go", "anthropic/other", "opencode/registered-zen"}},
		{ID: "oc-2", Harness: "opencode"},
	}}
	routerTestFile(t, filepath.Join(p.VaultPath("oc-1"), ".local/share/opencode/auth.json"),
		`{"opencode-go":{"type":"api","key":"go-credential-secret"}}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "openrouter.json"),
		`{"keys":[{"id":"or-1","api_key":"or-credential-secret","enabled":true,"enabled_models":["openrouter/vendor/registered:free"]}],"override_enabled":true}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "typesafe.json"),
		`{"keys":[{"id":"ts-1","api_key":"typesafe-secret","enabled":true}]}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "openrouter-models.json"),
		`[{"id":"openrouter/vendor/example:free","name":"Example","reasoning_levels":["low","high"]},{"id":"openrouter/vendor/text-embedding"},{"id":"opencode/not-openrouter"}]`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "hindsight-api-providers.json"),
		`{"providers":[{"id":"sample","label":"Sample","base_url":"https://sample.invalid/v1","reasoning_format":"openai","models":[{"id":"text-chat","name":"Sample Chat","reasoning_levels":["medium"]}]}]}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "sample.json"),
		`{"keys":[{"id":"sample-1","api_key":"generic-credential-secret","enabled":true}],"override_enabled":true}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "unregistered.json"),
		`{"keys":[{"id":"x-1","api_key":"not-an-adapter","enabled":true}]}`)
	snaps := map[string]AccountQuotaSnap{
		"oc-1": {Models: []ModelInfoSnap{
			{ID: "shared", Group: "OpenCode Go", Name: "Go Shared", ReasoningLevels: []string{"high"}},
			{ID: "shared", Group: "OpenCode Zen · Free", Name: "Zen Shared"},
			{ID: "opencode-go/qualified", Name: "Qualified"},
			{ID: "anthropic/byok", Group: "OpenCode Go"},
			{ID: "gemini-embedding-2", Group: "OpenCode Go"},
			{ID: "system-one", Group: "OpenCode Go", Type: "decision"},
			{ID: "image-generator", Group: "OpenCode Zen", Type: "image_generation"},
			{ID: "unclassified"},
		}},
		"oc-2": {Models: []ModelInfoSnap{
			{ID: "shared", Group: "OpenCode Go", ReasoningLevels: []string{"low"}},
		}},
		"unregistered": {Models: []ModelInfoSnap{{ID: "unknown-account", Group: "OpenCode Go"}}},
	}
	priority := hindroute.Priority{Revision: 7, Entries: []hindroute.Entry{{ID: "retained", Provider: "zen", Model: "old-model", Enabled: true}}}
	providers, err := buildRouterCatalog(p, reg, map[string]string{"OPENROUTER_API_KEY": "env-credential-secret"}, priority, snaps)
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 7 {
		t.Fatalf("unexpected providers: %+v", providers)
	}
	byID := map[string]routerModelProvider{}
	for _, provider := range providers {
		byID[provider.ID] = provider
	}
	if !byID["go"].Available || !byID["zen"].Available || byID["openrouter"].Available || !byID["sample"].Available {
		t.Fatalf("availability did not honor credential stores and empty OpenRouter override: %+v", providers)
	}
	assertModel := func(provider, model, name string, effort ...string) {
		t.Helper()
		for _, candidate := range byID[provider].Models {
			if candidate.ID == model {
				if candidate.Name != name || !reflect.DeepEqual(candidate.ReasoningLevels, effort) {
					t.Errorf("incorrect %s model: %+v", provider, candidate)
				}
				return
			}
		}
		t.Errorf("missing %s model %q", provider, model)
	}
	assertModel("go", "shared", "Go Shared", "low", "high")
	assertModel("zen", "shared", "Zen Shared")
	assertModel("go", "qualified", "Qualified")
	assertModel("go", "registered-go", "registered-go")
	assertModel("zen", "registered-zen", "registered-zen")
	assertModel("zen", "old-model", "old-model")
	assertModel("openrouter", "vendor/example:free", "Example", "low", "high")
	assertModel("openrouter", "vendor/registered:free", "vendor/registered:free")
	assertModel("sample", "text-chat", "Sample Chat", "medium")
	data, err := json.Marshal(providers)
	if err != nil {
		t.Fatal(err)
	}
	for _, disallowed := range []string{"byok", "embedding", "system-one", "image-generator", "unclassified", "unknown-account", "not-openrouter", "secret", "typesafe", "unregistered", "sample.invalid"} {
		if strings.Contains(string(data), disallowed) {
			t.Errorf("catalog exposed %q", disallowed)
		}
	}
}

func TestRouterSetModelsCASAndExplicitEmpty(t *testing.T) {
	p := routerTestPaths(t)
	routerTestFile(t, p.RouterSettingsFile(), `{"enable_opencode_go":false}`)
	status, err := readRouterModels(p, Registry{}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := append([]hindroute.Entry(nil), status.Entries...)
	want[0].Enabled = true
	want[0], want[1] = want[1], want[0]
	const contenders = 8
	type edit struct {
		routerModelsStatus
		err error
	}
	results := make(chan edit, contenders)
	for i := 0; i < contenders; i++ {
		go func() {
			result, err := setRouterModels(p, Registry{}, "", 0, want)
			results <- edit{result, err}
		}()
	}
	winners := 0
	for i := 0; i < contenders; i++ {
		result := <-results
		if result.err != nil {
			if !strings.Contains(result.err.Error(), "revision conflict") {
				t.Fatalf("unexpected writer failure: %v", result.err)
			}
			continue
		}
		winners++
		if result.Revision != 1 || !reflect.DeepEqual(result.Entries, want) {
			t.Fatalf("did not persist the complete migrated list: %+v", result)
		}
	}
	if winners != 1 {
		t.Fatalf("got %d successful writers for one revision", winners)
	}
	status, err = setRouterModels(p, Registry{}, "", 1, []hindroute.Entry{})
	if err != nil || status.Revision != 2 || !reflect.DeepEqual(status.Entries, []hindroute.Entry{}) {
		t.Fatalf("empty write: %+v, %v", status, err)
	}
	priority, present, err := hindroute.ReadPriority(p.ConfigDir)
	if err != nil || !present || priority.Revision != 2 || !reflect.DeepEqual(priority.Entries, []hindroute.Entry{}) {
		t.Fatalf("empty persisted policy: %+v, %v, %v", priority, present, err)
	}
}

func TestRouterSetModelsValidatesChangesButAllowsRetiredSelections(t *testing.T) {
	p := routerTestPaths(t)
	const priorityFile = "hindsight-model-priority.json"
	routerTestFile(t, filepath.Join(p.ConfigDir, priorityFile),
		`{"revision":7,"entries":[{"id":"retired","provider":"old-adapter","model":"old-chat","effort":"old-mode","enabled":true}]}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "openrouter-models.json"),
		`[{"id":"openrouter/vendor/current","reasoning_levels":["high"]}]`)
	old := hindroute.Entry{ID: "retired", Provider: "old-adapter", Model: "old-chat", Effort: "old-mode"}
	current := hindroute.Entry{ID: "new", Provider: "openrouter", Model: "vendor/current", Effort: "high", Enabled: true}
	for _, tc := range []struct {
		name, reason string
		entries      []hindroute.Entry
	}{
		{"duplicate ID", "duplicate", []hindroute.Entry{old, old}},
		{"duplicate provider and model", "duplicate", []hindroute.Entry{
			{ID: "dup-a", Provider: "openrouter", Model: "vendor/current", Effort: "high", Enabled: true},
			{ID: "dup-b", Provider: "openrouter", Model: "vendor/current", Enabled: true},
		}},
		{"invalid provider", "provider", []hindroute.Entry{{ID: "invalid", Provider: "typesafe", Model: "x"}}},
		{"unknown model", "model", []hindroute.Entry{{ID: "invalid", Provider: "openrouter", Model: "vendor/not-listed"}}},
		{"unsupported effort", "effort", []hindroute.Entry{{ID: "invalid", Provider: "openrouter", Model: "vendor/current", Effort: "medium"}}},
		{"retired selection cannot change effort", "provider", []hindroute.Entry{{ID: "retired", Provider: "old-adapter", Model: "old-chat", Effort: "different"}}},
		{"oversized ID", "id", []hindroute.Entry{{ID: strings.Repeat("x", 400), Provider: "openrouter", Model: "vendor/current"}}},
		{"oversized list", "entries", make([]hindroute.Entry, 1000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := setRouterModels(p, Registry{}, "", 7, tc.entries); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected %q validation failure, got %v", tc.reason, err)
			}
		})
	}
	status, err := setRouterModels(p, Registry{}, "", 7, []hindroute.Entry{current, old})
	if err != nil || status.Revision != 8 || !reflect.DeepEqual(status.Entries, []hindroute.Entry{current, old}) {
		t.Fatalf("known selection and retired enable/order edit should persist: %+v, %v", status, err)
	}
}

func TestRouterReadinessUsesExplicitEntriesInsteadOfLegacyGates(t *testing.T) {
	p := routerTestPaths(t)
	envFile := filepath.Join(p.ConfigDir, ".env")
	routerTestFile(t, p.RouterSettingsFile(), `{"enable_opencode_go":false,"enable_opencode_zen":false,"enable_openrouter":false}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "openrouter.json"),
		`{"keys":[{"id":"or-1","api_key":"active-router-key","enabled":true}]}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "typesafe.json"),
		`{"keys":[{"id":"ts-1","api_key":"not-an-llm-source","enabled":true}]}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "sample.json"),
		`{"keys":[{"id":"sample-1","api_key":"sample-key","enabled":true}],"override_enabled":true}`)
	routerTestFile(t, filepath.Join(p.ConfigDir, "hindsight-api-providers.json"),
		`{"providers":[{"id":"sample","label":"Sample","base_url":"https://sample.invalid/v1","models":[{"id":"sample-model"}]}]}`)
	reg := Registry{Accounts: []Account{{ID: "oc-1", Harness: "opencode"}}}
	routerTestFile(t, filepath.Join(p.VaultPath("oc-1"), ".local/share/opencode/auth.json"),
		`{"opencode-go":{"type":"api","key":"go-key"}}`)
	for _, tc := range []struct {
		name, entries                        string
		canStart, goReady, zenReady, orReady bool
	}{
		{name: "explicit empty"},
		{name: "disabled and unknown entries", entries: `
			{"id":"a","provider":"go","model":"beam-contributor","enabled":false},
			{"id":"b","provider":"typesafe","model":"x","enabled":true},
			{"id":"c","provider":"unregistered","model":"x","enabled":true}`},
		{name: "go despite legacy gate", entries: `{"id":"a","provider":"go","model":"beam-contributor","enabled":true}`, canStart: true, goReady: true},
		{name: "zen despite legacy gate", entries: `{"id":"a","provider":"zen","model":"iceman-free","enabled":true}`, canStart: true, zenReady: true},
		{name: "openrouter despite legacy gate", entries: `{"id":"a","provider":"openrouter","model":"vendor/model","enabled":true}`, canStart: true, orReady: true},
		{name: "explicitly registered API source", entries: `{"id":"a","provider":"sample","model":"sample-model","enabled":true}`, canStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routerTestFile(t, filepath.Join(p.ConfigDir, "hindsight-model-priority.json"), `{"revision":7,"entries":[`+tc.entries+`]}`)
			rd, err := computeRouterReadiness(p, reg, envFile)
			if err != nil {
				t.Fatal(err)
			}
			if rd.CanStart != tc.canStart || rd.OpencodeGoReady != tc.goReady || rd.OpencodeZenReady != tc.zenReady ||
				rd.OpenRouterReady != tc.orReady || (rd.BlockReason == "") != tc.canStart {
				t.Fatalf("unexpected readiness: %+v", rd)
			}
		})
	}
	routerTestFile(t, filepath.Join(p.ConfigDir, "hindsight-model-priority.json"), `{"revision":8,"entries":[]}`)
	routerTestFile(t, envFile, "HINDSIGHT_API_LLM_PROVIDER=ollama\nHINDSIGHT_API_LLM_MODEL=local-chat\n")
	routerTestFile(t, p.RouterSettingsFile(), "irrelevant malformed legacy config")
	rd, err := computeRouterReadiness(p, reg, envFile)
	if err != nil || !rd.CanStart || !rd.EnvConfigured {
		t.Fatalf("external .env bypass should work with explicit empty priority: %+v, %v", rd, err)
	}
}

func TestRouterModelCommandsRejectInvalidInputWithoutPersisting(t *testing.T) {
	p := routerTestPaths(t)
	for _, args := range [][]string{
		{"models", "extra"},
		{"set-models", "--entries-json=[]"},
		{"set-models", "--revision=0"},
		{"set-models", "--revision=0", "--entries-json=null"},
		{"set-models", "--revision=0", "--entries-json=[] []"},
		{"set-models", "--revision=0", `--entries-json=[{"key-fixture-secret":"x"}]`},
		{"set-models", "--revision=0", "--entries-json=" + strings.Repeat("x", 100<<10)},
	} {
		if _, err := runRouterModelsCommand(p, args); err == nil || strings.Contains(err.Error(), "key-fixture-secret") {
			t.Errorf("expected a safe error for invalid %s input", args[0])
		}
	}
	if _, err := os.Stat(filepath.Join(p.ConfigDir, "hindsight-model-priority.json")); !os.IsNotExist(err) {
		t.Fatalf("invalid commands should not create a priority file: %v", err)
	}
	status, err := runRouterModelsCommand(p, []string{"set-models", "--revision=0", "--entries-json=[]"})
	if err != nil || status.Revision != 1 || status.Entries == nil || len(status.Entries) != 0 {
		t.Fatalf("explicit empty CLI write failed: %+v, %v", status, err)
	}
}

func TestRouterModelsReadsLocalAccountsSnapshotWithoutRefresh(t *testing.T) {
	p := routerTestPaths(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/usage" {
			t.Errorf("unexpected Accounts request %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"accounts":{"oc-1":{"models":[{"id":"local-go","group":"OpenCode Go","reasoning_levels":["high"]}]}}}`))
	}))
	defer server.Close()
	reg := Registry{
		BasePort: server.Listener.Addr().(*net.TCPAddr).Port,
		Accounts: []Account{{ID: "oc-1", Harness: "opencode", ShowUsage: true}},
	}
	status, err := readRouterModels(p, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range status.Providers[0].Models {
		if model.ID == "local-go" && reflect.DeepEqual(model.ReasoningLevels, []string{"high"}) {
			return
		}
	}
	t.Fatal("local OpenCode Go model or its reasoning capability was missing")
}

func TestRouterReadinessRecognizesOpenCodeOAuthButNotBYOK(t *testing.T) {
	p := routerTestPaths(t)
	envFile := filepath.Join(p.ConfigDir, "missing.env")
	reg := Registry{Accounts: []Account{{ID: "oc-1", Harness: "opencode"}}}
	routerTestFile(t, filepath.Join(p.ConfigDir, "hindsight-model-priority.json"),
		`{"revision":7,"entries":[{"id":"a","provider":"zen","model":"iceman-free","enabled":true}]}`)
	authFile := filepath.Join(p.VaultPath("oc-1"), ".local/share/opencode/auth.json")
	for _, tc := range []struct {
		auth  string
		ready bool
	}{
		{`{"zen":{"type":"oauth","access":"oc-vault-token"}}`, true},
		{`{"anthropic":{"type":"oauth","access":"byok-vault-token"}}`, false},
	} {
		routerTestFile(t, authFile, tc.auth)
		status, err := readRouterModels(p, reg, envFile)
		if err != nil || status.Providers[1].Available != tc.ready {
			t.Fatalf("unexpected Zen availability for OAuth vault shape: %v", err)
		}
		ready, err := computeRouterReadiness(p, reg, envFile)
		if err != nil || ready.CanStart != tc.ready || ready.OpencodeZenReady != tc.ready {
			t.Fatalf("unexpected readiness for OAuth vault shape: %+v, %v", ready, err)
		}
	}
}

func TestRouterCommandCodeCatalogAndPriority(t *testing.T) {
	p := routerTestPaths(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/usage" || r.Header.Get("Authorization") != "" {
			t.Error("catalog must only read the cached local snapshot")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"accounts":{"commandcode-1":{
			"account_id":"commandcode-1","provider":"commandcode","harness":"opencode","status":"ok","models":[
			{"id":"commandcode/Team/Mixed:free","name":"Mixed","supported_endpoints":["/messages","/chat/completions"],"reasoning_levels":["max","off","ultra","high","xhigh"]},
			{"id":"commandcode/anthropic-only","supported_endpoints":["/messages"]},
			{"id":"commandcode/responses-only","supported_endpoints":["/responses"]},
			{"id":"commandcode/audio","type":"audio","supported_endpoints":["/chat/completions"]},
			{"id":"opencode-go/other","supported_endpoints":["/chat/completions"]},
			{"id":"commandcode/unverified"}]}}}`))
	}))
	defer server.Close()
	a := Account{ID: "commandcode-1", Number: 1, Harness: "opencode", AuthProvider: commandcode.Provider,
		ShowUsage: true, AllowHerdr: false, EnabledModels: []string{"commandcode/anthropic-only"}}
	reg := Registry{BasePort: server.Listener.Addr().(*net.TCPAddr).Port, Accounts: []Account{a}}
	routerTestFile(t, filepath.Join(p.VaultPath(a.ID), commandcode.AuthPath), `{"apiKey":"test-cc-secret"}`)
	env := filepath.Join(p.ConfigDir, "missing.env")
	status, err := readRouterModels(p, reg, env)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(status)
	if err != nil || strings.Contains(string(raw), "test-cc-secret") {
		t.Fatal("router catalog was not safe to serialize")
	}
	var cc routerModelProvider
	for _, provider := range status.Providers {
		if provider.ID == commandcode.Provider {
			cc = provider
		} else if provider.Available {
			t.Fatalf("Command Code unexpectedly authorized %s", provider.ID)
		}
	}
	want := []hindroute.Model{{ID: "Team/Mixed:free", Name: "Mixed", ReasoningLevels: []string{"off", "high", "xhigh", "max"}}}
	if !cc.Available || cc.Label != "Command Code" || !reflect.DeepEqual(cc.Models, want) {
		t.Fatalf("unexpected Command Code catalog: %+v", cc.Models)
	}
	entry := hindroute.Entry{ID: "c1", Provider: cc.ID, Model: want[0].ID, Effort: "off", Enabled: true}
	for _, bad := range []struct{ model, effort string }{{entry.Model, "low"}, {"team/mixed:free", ""}, {"anthropic-only", ""}, {"unverified", ""}} {
		other := entry
		other.Model, other.Effort = bad.model, bad.effort
		if err := validateRouterEntries(nil, []hindroute.Entry{other}, status.Providers); err == nil {
			t.Errorf("accepted unsupported model/effort %+v", bad)
		}
	}
	next, err := setRouterModels(p, reg, env, status.Revision, []hindroute.Entry{entry})
	if err != nil || !reflect.DeepEqual(next.Entries, []hindroute.Entry{entry}) {
		t.Fatalf("save priority: %v", err)
	}
	ready, err := computeRouterReadiness(p, reg, env)
	if err != nil || !ready.CanStart || !ready.CommandCodeReady || ready.OpencodeGoCount != 0 {
		t.Fatalf("Command Code-only priority readiness: %+v, %v", ready, err)
	}
	// A temporary outage must still allow disabling existing rows.
	server.Close()
	entry.Enabled = false
	if _, err := setRouterModels(p, reg, env, next.Revision, []hindroute.Entry{entry}); err != nil {
		t.Fatal(err)
	}
	ready, err = computeRouterReadiness(p, reg, env)
	if err != nil || ready.CanStart || ready.CommandCodeReady || ready.CommandCodeCount != 1 {
		t.Fatalf("disabled entry incorrectly selected: %+v, %v", ready, err)
	}
}

func TestRouterCommandCodeRequiresOwnCredentialAndProxy(t *testing.T) {
	p := routerTestPaths(t)
	a := Account{ID: "commandcode-1", Harness: "opencode", AuthProvider: commandcode.Provider, ProxyID: "p1"}
	reg := Registry{Accounts: []Account{a}}
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.PriorityFile),
		`{"revision":1,"entries":[{"id":"c","provider":"commandcode","model":"vendor/model","enabled":true}]}`)
	routerTestFile(t, filepath.Join(p.VaultPath(a.ID), ".local/share/opencode/auth.json"), `{"zen":{"key":"test-only"}}`)
	check := func(want bool) {
		t.Helper()
		ready, err := computeRouterReadiness(p, reg, filepath.Join(p.ConfigDir, "missing.env"))
		if err != nil || ready.CanStart != want || ready.CommandCodeReady != want || ready.OpencodeGoCount != 0 {
			t.Fatalf("expected Command Code ready=%t, got %+v, %v", want, ready, err)
		}
	}
	reg.Proxies = []ProxyEntry{{ID: "p1", URL: "socks5://127.0.0.1:8123"}}
	check(false)
	routerTestFile(t, filepath.Join(p.VaultPath(a.ID), commandcode.AuthPath), `{"apiKey":"cc-test"}`)
	check(true)
	reg.Accounts[0].Pending = true
	check(false)
	reg.Accounts[0] = a
	reg.Proxies = nil
	check(false)
}

func zcodeVaultConfig(key, baseURL string) string {
	if baseURL == "" {
		return fmt.Sprintf(`{"provider":{"zai":{"options":{"apiKey":%q}}}}`, key)
	}
	return fmt.Sprintf(`{"provider":{"zai":{"options":{"apiKey":%q,"baseURL":%q}}}}`, key, baseURL)
}

func TestRouterZcodeCatalogAndPriority(t *testing.T) {
	p := routerTestPaths(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/usage" || r.Header.Get("Authorization") != "" {
			t.Error("catalog must only read the cached local snapshot")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"accounts":{"zcode-1":{
			"account_id":"zcode-1","provider":"zai-glm","harness":"zcode","status":"ok","models":[
			{"id":"glm-5.4","name":"GLM-5.4 Live","reasoning_levels":["low","high","max","off","ultra"]},
			{"id":"GLM-5.3","type":"decision"},
			{"id":"glm-5.3-flash","name":"GLM-5.3-Flash","reasoning_levels":["high","max"]},
			{"id":"glm-5.2","name":"GLM-5.2","reasoning_levels":["disabled","high","max"]},
			{"id":"glm-4.5","name":"GLM-4.5"},
			{"id":"glm-5.4","type":"image_generation"},
			{"id":"zcode/not-in-plan"}]}}}`))
	}))
	defer server.Close()
	a := Account{ID: "zcode-1", Number: 1, Harness: "zcode", ShowUsage: true, AllowHerdr: false}
	reg := Registry{BasePort: server.Listener.Addr().(*net.TCPAddr).Port, Accounts: []Account{a}}
	routerTestFile(t, filepath.Join(p.VaultPath(a.ID), ".zcode/cli/config.json"), `{"api_key":"test-zcode-secret"}`)
	env := filepath.Join(p.ConfigDir, "missing.env")
	status, err := readRouterModels(p, reg, env)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(status)
	if err != nil || strings.Contains(string(raw), "test-zcode-secret") {
		t.Fatal("router catalog was not safe to serialize")
	}
	var zc routerModelProvider
	for _, provider := range status.Providers {
		if provider.ID == hindroute.ZcodeProvider {
			zc = provider
		} else if provider.ID != hindroute.GoogleAIStudioID && provider.Available {
			t.Fatalf("ZCode unexpectedly authorized %s", provider.ID)
		}
	}
	want := []hindroute.Model{
		{ID: "GLM-5.3", Name: "GLM-5.3", ReasoningLevels: []string{"low", "high", "max"}},
		{ID: "GLM-5.3-Flash", Name: "GLM-5.3-Flash", ReasoningLevels: []string{"low", "high", "max"}},
		{ID: "GLM-5.4", Name: "GLM-5.4 Live", ReasoningLevels: []string{"low", "high", "max"}},
	}
	if !zc.Available || zc.Label != "ZCode (Z.AI GLM)" || !reflect.DeepEqual(zc.Models, want) {
		t.Fatalf("unexpected ZCode catalog: %+v", zc)
	}
	entry := hindroute.Entry{ID: "z1", Provider: zc.ID, Model: "GLM-5.4", Effort: "high", Enabled: true}
	for _, bad := range []struct{ model, effort string }{
		{entry.Model, "medium"},
		{entry.Model, "off"},
		{entry.Model, "disabled"},
		{"glm-5.4", ""},
		{"GLM-5.2", ""},
		{"GLM-4.5", ""},
		{"not-in-plan", ""},
	} {
		other := entry
		other.Model, other.Effort = bad.model, bad.effort
		if err := validateRouterEntries(nil, []hindroute.Entry{other}, status.Providers); err == nil {
			t.Errorf("accepted unsupported ZCode model/effort %+v", bad)
		}
	}
	next, err := setRouterModels(p, reg, env, status.Revision, []hindroute.Entry{entry})
	if err != nil || !reflect.DeepEqual(next.Entries, []hindroute.Entry{entry}) {
		t.Fatalf("save priority: %v", err)
	}
	ready, err := computeRouterReadiness(p, reg, env)
	if err != nil || !ready.CanStart || !ready.ZcodeReady || ready.ZcodeCount != 1 || ready.OpencodeGoCount != 0 {
		t.Fatalf("ZCode-only priority readiness: %+v, %v", ready, err)
	}
	// A temporary outage must still allow disabling existing rows.
	server.Close()
	entry.Enabled = false
	if _, err := setRouterModels(p, reg, env, next.Revision, []hindroute.Entry{entry}); err != nil {
		t.Fatal(err)
	}
	ready, err = computeRouterReadiness(p, reg, env)
	if err != nil || ready.CanStart || ready.ZcodeReady || ready.ZcodeCount != 1 {
		t.Fatalf("disabled entry incorrectly selected: %+v, %v", ready, err)
	}
}

func TestRouterZcodeBundledCatalogAvailableWithoutSnapshot(t *testing.T) {
	p := routerTestPaths(t)
	a := Account{ID: "zcode-1", Number: 1, Harness: "zcode"}
	reg := Registry{Accounts: []Account{a}}
	routerTestFile(t, filepath.Join(p.VaultPath(a.ID), ".zcode/cli/config.json"), `{"api_key":"zcode-secret"}`)
	providers, err := buildRouterCatalog(p, reg, map[string]string{}, hindroute.Priority{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range providers {
		if provider.ID != hindroute.ZcodeProvider {
			continue
		}
		if !provider.Available || len(provider.Models) != len(zcodecatalog.CodingPlanModels()) {
			t.Fatalf("bundled ZCode catalog missing: %+v", provider)
		}
		for _, id := range zcodecatalog.CodingPlanModels() {
			if !slices.ContainsFunc(provider.Models, func(m hindroute.Model) bool {
				return m.ID == id && len(m.ReasoningLevels) > 0
			}) {
				t.Errorf("bundled ZCode model %q missing reasoning levels: %+v", id, provider.Models)
			}
		}
		return
	}
	t.Fatal("ZCode provider missing from catalog")
}

func TestRouterZcodeRequiresOwnCredentialAndProxy(t *testing.T) {
	p := routerTestPaths(t)
	a := Account{ID: "zcode-1", Harness: "zcode", ProxyID: "p1"}
	reg := Registry{Accounts: []Account{a}}
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.PriorityFile),
		`{"revision":1,"entries":[{"id":"z","provider":"zcode","model":"GLM-5.4","enabled":true}]}`)
	routerTestFile(t, filepath.Join(p.VaultPath(a.ID), ".local/share/opencode/auth.json"), `{"zen":{"key":"test-only"}}`)
	env := filepath.Join(p.ConfigDir, "missing.env")
	check := func(want bool) {
		t.Helper()
		ready, err := computeRouterReadiness(p, reg, env)
		if err != nil || ready.CanStart != want || ready.ZcodeReady != want || ready.OpencodeGoCount != 0 {
			t.Fatalf("expected ZCode ready=%t, got %+v, %v", want, ready, err)
		}
	}
	reg.Proxies = []ProxyEntry{{ID: "p1", URL: "socks5://127.0.0.1:8123"}}
	check(false)
	routerTestFile(t, filepath.Join(p.VaultPath(a.ID), ".zcode/cli/config.json"), zcodeVaultConfig("zcode-test", ""))
	check(true)
	if ready, _ := computeRouterReadiness(p, reg, env); ready.ZcodeCount != 1 {
		t.Fatalf("ZCode account count = %d, want 1", ready.ZcodeCount)
	}
	reg.Accounts[0].Pending = true
	check(false)
	reg.Accounts[0] = a
	reg.Proxies = nil
	check(false)
	reg.Proxies = []ProxyEntry{{ID: "p1", URL: "http://127.0.0.1:8123"}}
	check(false)
	reg.Proxies = []ProxyEntry{{ID: "p1", URL: "socks5://127.0.0.1:8123"}}
	reg.Accounts[0].AuthProvider = "commandcode"
	check(false)
	reg.Accounts[0] = a
	reg.Accounts[0].Provider = "go"
	check(false)
}

func TestRouterReadinessHonorsHostOpenRouterEnv(t *testing.T) {
	p := routerTestPaths(t)
	t.Setenv("OPENROUTER_API_KEY", "host-env-key")
	routerTestFile(t, p.RouterSettingsFile(), `{"enable_opencode_go":false,"enable_opencode_zen":false,"enable_openrouter":true}`)
	rd, err := computeRouterReadiness(p, defaultRegistry(), filepath.Join(p.ConfigDir, "missing.env"))
	if err != nil {
		t.Fatal(err)
	}
	if !rd.CanStart || !rd.OpenRouterReady || rd.OpenRouterSource != "env" || rd.OpenRouterCount != 1 || len(rd.OpenRouterKeys) != 1 {
		t.Fatalf("host process OPENROUTER_API_KEY ignored: %+v", rd)
	}
	raw, _ := json.Marshal(rd)
	if strings.Contains(string(raw), "host-env-key") {
		t.Fatalf("readiness leaked host key: %s", raw)
	}
}
