package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCollectSidebarSessions(t *testing.T) {
	dir := t.TempDir()
	p := Paths{DataDir: dir, SessionsDir: filepath.Join(dir, "sessions"), RegistryFile: filepath.Join(dir, "accounts.json")}
	if err := os.WriteFile(p.RegistryFile, []byte(`{"accounts":[{"id":"codex-1","label":"CODEX 1","harness":"codex"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 12, 11, 12, 0, 0, 500*int(time.Millisecond), time.UTC)
	save := func(id string, offset time.Duration, meta SessionMeta) {
		t.Helper()
		meta.RunID, meta.StartedAt = id, stamp.Add(offset).Format(time.RFC3339)
		if err := saveSessionMeta(p.SessionDir(id), meta); err != nil {
			t.Fatal(err)
		}
	}
	writeCodexPrefs := func(spaceID, model string) {
		t.Helper()
		cfg := filepath.Join(orchestratorStateRoot(p, spaceID, "/repo", "codex"), runtimeConfigPath("codex"))
		if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, []byte("model = \""+model+"\"\nmodel_reasoning_effort = \"high\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCodexPrefs("space-current", "gpt-6.2-sol")
	writeCodexPrefs("space-old", "different-model")

	save("orch", 2*time.Second, SessionMeta{TerminalID: "t1", Harness: "codex", Profile: "orchestrator/codex",
		Orchestrator: true, AccountID: "codex-1", SpaceKey: "/repo", SpaceID: "space-current"})
	save("worker-before-terminal-created", -time.Hour, SessionMeta{TerminalID: "t2", Harness: "codex",
		Profile: "codex/developer", AccountID: "codex-1", Model: "old-model", Effort: "low"})
	save("worker", 10*time.Second, SessionMeta{TerminalID: "t2", Harness: "opencode",
		Profile: "opencode/reviewer", AccountID: "other-account", Model: "provider/model", Effort: "max"})
	save("worker-ended", 30*time.Second, SessionMeta{TerminalID: "t2", Harness: "codex",
		Profile: "codex/developer", AccountID: "codex-1", Model: "ended-model", EndedAt: stamp.Add(time.Hour).Format(time.RFC3339)})
	save("legacy-orch", time.Second, SessionMeta{Harness: "codex", Profile: "orchestrator/codex", Cwd: "/repo",
		Orchestrator: true, AccountID: "codex-1", SpaceKey: "/repo", Model: "explicit-override"})
	save("different-terminal", time.Second, SessionMeta{TerminalID: "not-shown", Harness: "codex", Profile: "codex/developer"})

	details := collectSidebarSessions(p, []sidebarTerminal{
		{ID: "t1", CreatedMS: stamp.UnixMilli(), SpaceID: "space-old"},
		{ID: "t2", CreatedMS: stamp.UnixMilli()},
		{ID: "t3", CreatedMS: stamp.UnixMilli(), Orchestrator: "codex", Cwd: "/repo", SpaceID: "space-old"},
		{ID: "t4", CreatedMS: stamp.Add(time.Hour).UnixMilli(), Orchestrator: "codex", Cwd: "/repo"},
	})
	want := map[string]sidebarSession{
		"t1": {Harness: "codex", Profile: "Orchestrator", Account: "CODEX 1", Model: "gpt-6.2-sol", Effort: "high"},
		"t2": {Harness: "opencode", Profile: "reviewer", Account: "other-account", Model: "provider/model", Effort: "max"},
		"t3": {Harness: "codex", Profile: "Orchestrator", Account: "CODEX 1", Model: "explicit-override", Effort: "high"},
	}
	if len(details) != len(want) {
		t.Fatalf("got %#v, want %#v", details, want)
	}
	for id, expected := range want {
		if details[id] != expected {
			t.Errorf("%s = %#v, want %#v", id, details[id], expected)
		}
	}
}

func TestAPIPoolProviderForLaunch(t *testing.T) {
	custom := apiKeyProvider{ID: "custom-local-example-28d2058e", Label: "Sandbox.ai", OpenCode: true}
	tests := []struct {
		name     string
		harness  string
		isAPIKey bool
		provider apiKeyProvider
		pinned   bool
		netMode  string
		want     string
	}{
		{"google unpinned host", "opencode", true, googleStudioKeys, false, NetModeHost, googleStudioKeys.ID},
		{"openrouter unpinned isolated", "opencode", true, openRouterKeys, false, NetModeIsolated, openRouterKeys.ID},
		{"custom unpinned host", "opencode", true, custom, false, NetModeHost, custom.ID},
		{"pinned pool member", "opencode", true, googleStudioKeys, true, NetModeHost, ""},
		{"oauth account", "opencode", false, custom, false, NetModeHost, ""},
		{"offline", "opencode", true, custom, false, NetModeOffline, ""},
		{"non-opencode harness", "codex", true, custom, false, NetModeHost, ""},
		{"provider not for opencode", "opencode", true, apiKeyProvider{ID: "typesafe"}, false, NetModeHost, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := apiPoolProviderForLaunch(tt.harness, tt.isAPIKey, tt.provider, tt.pinned, tt.netMode); got != tt.want {
				t.Errorf("apiPoolProviderForLaunch() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSessionMetaAPIPoolProviderOmittedWhenEmpty(t *testing.T) {
	raw, err := json.Marshal(SessionMeta{RunID: "run-x"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "api_pool_provider") {
		t.Errorf("empty pool provider should be omitted: %s", raw)
	}
	raw, err = json.Marshal(SessionMeta{RunID: "run-x", APIPoolProvider: googleStudioKeys.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"api_pool_provider":"google-ai-studio"`) {
		t.Errorf("pool provider = %s, want google-ai-studio marker", raw)
	}
}

func TestCollectSidebarSessionsPoolLabels(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	p := Paths{DataDir: dir, ConfigDir: cfgDir, SessionsDir: filepath.Join(dir, "sessions"), RegistryFile: filepath.Join(cfgDir, "accounts.json")}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cfgDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("accounts.json", `{"accounts":[{"id":"gai-2","label":"GAI 2","harness":"opencode"}]}`)
	write("hindsight-api-providers.json", `{"providers":[{"id":"custom-local-example-28d2058e","label":"Sandbox.ai","base_url":"https://example.invalid/v1","models":[{"id":"vendor/model-a","name":"Model A"}]}]}`)
	write("google-ai-studio.json", `{"keys":[{"id":"gai-1","label":"GAI 1","api_key":"fixture-google-key","enabled":true,"allow_herdr":true}]}`)
	write("openrouter.json", `{"keys":[{"id":"or-1","label":"OR 1","api_key":"fixture-or-key","enabled":true,"allow_herdr":true}]}`)
	write("custom-local-example-28d2058e.json", `{"keys":[{"id":"api-custom-local-example-28d2058e-1","label":"Custom 1","api_key":"fixture-custom-key","enabled":true,"allow_herdr":true}]}`)

	const customID = "custom-local-example-28d2058e"
	customAccount := "api-" + customID + "-1"
	tests := []struct {
		name string
		meta SessionMeta
		want string
	}{
		{"new google pooled", SessionMeta{Harness: "opencode", AccountID: "gai-1", APIPoolProvider: googleStudioKeys.ID, GoogleRouter: true, NetworkMode: NetModeHost, Model: "google/gemini-a"}, "gai-pool"},
		{"new openrouter pooled", SessionMeta{Harness: "opencode", AccountID: "or-1", APIPoolProvider: openRouterKeys.ID, NetworkMode: NetModeIsolated, Model: "openrouter/vendor/model-a"}, "or-pool"},
		{"new custom pooled uses registry label", SessionMeta{Harness: "opencode", AccountID: customAccount, APIPoolProvider: customID, NetworkMode: NetModeHost, Model: customID + "/vendor/model-a"}, "Sandbox.ai pool"},
		{"removed provider keeps a generic pool label", SessionMeta{Harness: "opencode", AccountID: "api-custom-removed-1", APIPoolProvider: "custom-removed", NetworkMode: NetModeHost, Model: "custom-removed/vendor/model-a"}, "API pool"},
		{"pinned pool member keeps label", SessionMeta{Harness: "opencode", AccountID: "gai-2", GoogleRouter: true, NetworkMode: NetModeHost, Model: "google/gemini-a"}, "GAI 2"},
		{"oauth keeps account", SessionMeta{Harness: "opencode", AccountID: "other-account", NetworkMode: NetModeHost, Model: "provider/model"}, "other-account"},
		{"offline marker keeps account", SessionMeta{Harness: "opencode", AccountID: "gai-1", APIPoolProvider: googleStudioKeys.ID, NetworkMode: NetModeOffline, Model: "google/gemini-a"}, "gai-1"},
		{"legacy google signal survives key deletion", SessionMeta{Harness: "opencode", AccountID: "gai-deleted", JevSelected: true, GoogleRouter: true, NetworkMode: NetModeHost, Model: "google/gemini-a"}, "gai-pool"},
		{"legacy google without router signal unchanged", SessionMeta{Harness: "opencode", AccountID: "gai-1", JevSelected: true, NetworkMode: NetModeHost, Model: "google/gemini-a"}, "gai-1"},
		{"legacy openrouter exact account and model", SessionMeta{Harness: "opencode", AccountID: "or-1", JevSelected: true, NetworkMode: NetModeHost, Model: "openrouter/vendor/model-a"}, "or-pool"},
		{"legacy openrouter unknown account unchanged", SessionMeta{Harness: "opencode", AccountID: "or-999", JevSelected: true, NetworkMode: NetModeHost, Model: "openrouter/vendor/model-a"}, "or-999"},
		{"legacy openrouter wrong model namespace unchanged", SessionMeta{Harness: "opencode", AccountID: "or-1", JevSelected: true, NetworkMode: NetModeHost, Model: "google/gemini-a"}, "or-1"},
		{"legacy custom exact account and model", SessionMeta{Harness: "opencode", AccountID: customAccount, JevSelected: true, NetworkMode: NetModeHost, Model: customID + "/vendor/model-a"}, "Sandbox.ai pool"},
		{"legacy custom deleted account unchanged", SessionMeta{Harness: "opencode", AccountID: "api-custom-gone-1", JevSelected: true, NetworkMode: NetModeHost, Model: "custom-gone/vendor/model-a"}, "api-custom-gone-1"},
	}

	stamp := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	var terminals []sidebarTerminal
	for i, tt := range tests {
		id := "run-pool-" + strings.ReplaceAll(tt.name, " ", "-")
		meta := tt.meta
		meta.RunID, meta.TerminalID = id, id
		meta.Profile = "opencode/developer"
		meta.StartedAt = stamp.Add(time.Duration(i+1) * time.Second).Format(time.RFC3339)
		if err := saveSessionMeta(p.SessionDir(id), meta); err != nil {
			t.Fatal(err)
		}
		terminals = append(terminals, sidebarTerminal{ID: id, CreatedMS: stamp.UnixMilli()})
	}
	details := collectSidebarSessions(p, terminals)
	if len(details) != len(tests) {
		t.Fatalf("got %d sessions (%#v), want %d", len(details), details, len(tests))
	}
	for _, tt := range tests {
		id := "run-pool-" + strings.ReplaceAll(tt.name, " ", "-")
		row := details[id]
		if row.Model != tt.meta.Model {
			t.Errorf("%s changed the canonical model to %q", tt.name, row.Model)
		}
		wantLabel := ""
		if tt.want == "Sandbox.ai pool" {
			wantLabel = "vendor/model-a"
		}
		if row.ModelLabel != wantLabel {
			t.Errorf("%s model label = %q, want %q", tt.name, row.ModelLabel, wantLabel)
		}
		if got := row.Account; got != tt.want {
			t.Errorf("%s account = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestCollectSidebarSessionsLeasedFastPath(t *testing.T) {
	dir := t.TempDir()
	p := Paths{
		DataDir:      dir,
		SessionsDir:  filepath.Join(dir, "sessions"),
		LeasesDir:    filepath.Join(dir, "leases"),
		RegistryFile: filepath.Join(dir, "accounts.json"),
	}
	if err := os.MkdirAll(p.LeasesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.RegistryFile, []byte(`{"accounts":[{"id":"codex-1","label":"CODEX 1","harness":"codex"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	save := func(id string, offset time.Duration, meta SessionMeta) {
		t.Helper()
		meta.RunID = id
		meta.StartedAt = stamp.Add(offset).Format(time.RFC3339)
		if err := saveSessionMeta(p.SessionDir(id), meta); err != nil {
			t.Fatal(err)
		}
	}

	save("leased-worker", 2*time.Second, SessionMeta{
		TerminalID: "t-leased", Harness: "codex", Profile: "codex/developer",
		AccountID: "codex-1", Model: "gpt-6.2-sol",
	})
	lease, err := writeLease(p, LeaseEntry{
		RunID: "leased-worker", PID: os.Getpid(), AccountID: "codex-1",
		Harness: "codex", Profile: "codex/developer", SpaceKey: "/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })

	// Unleased non-orchestrator worker must NOT be loaded via full SessionsDir scan.
	save("unleased-worker", 3*time.Second, SessionMeta{
		TerminalID: "t-unleased", Harness: "codex", Profile: "codex/reviewer",
		AccountID: "codex-1", Model: "should-not-scan",
	})

	// When no legacy orchestrator terminals are unmatched, only leased sessions are read.
	details := collectSidebarSessions(p, []sidebarTerminal{
		{ID: "t-leased", CreatedMS: stamp.UnixMilli()},
		{ID: "t-unleased", CreatedMS: stamp.UnixMilli()},
		{ID: "t-plain-shell", CreatedMS: stamp.UnixMilli()},
	})
	if len(details) != 1 {
		t.Fatalf("got %#v, want only t-leased", details)
	}
	if details["t-leased"].Model != "gpt-6.2-sol" {
		t.Errorf("t-leased = %#v, want gpt-6.2-sol", details["t-leased"])
	}
	if _, found := details["t-unleased"]; found {
		t.Errorf("expected unleased worker to be skipped on leased fast path")
	}

	// Now add an unmatched legacy orchestrator terminal; fallback scan should resolve it.
	save("legacy-orch-fallback", 5*time.Second, SessionMeta{
		Harness: "codex", Profile: "orchestrator/codex", Cwd: "/repo",
		Orchestrator: true, AccountID: "codex-1", SpaceKey: "/repo", Model: "legacy-model",
	})
	details = collectSidebarSessions(p, []sidebarTerminal{
		{ID: "t-leased", CreatedMS: stamp.UnixMilli()},
		{ID: "t-legacy", CreatedMS: stamp.UnixMilli(), Orchestrator: "codex", Cwd: "/repo"},
	})
	if details["t-leased"].Model != "gpt-6.2-sol" {
		t.Errorf("t-leased = %#v, want gpt-6.2-sol", details["t-leased"])
	}
	if details["t-legacy"].Model != "legacy-model" {
		t.Errorf("t-legacy = %#v, want legacy-model", details["t-legacy"])
	}
}

func TestCollectSidebarSessionsRFC3339TimezoneComparison(t *testing.T) {
	dir := t.TempDir()
	p := Paths{
		DataDir:      dir,
		SessionsDir:  filepath.Join(dir, "sessions"),
		RegistryFile: filepath.Join(dir, "accounts.json"),
	}
	if err := os.WriteFile(p.RegistryFile, []byte(`{"accounts":[{"id":"codex-1","label":"CODEX 1","harness":"codex"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plus2 := time.FixedZone("UTC+2", 2*3600)
	baseUTC := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	// String "2026-12-11T14:00:01+02:00" > "2026-12-11T12:00:05Z",
	// but in real time 12:00:05Z is 4 seconds AFTER 14:00:01+02:00 (12:00:01Z).
	earlierTZ := baseUTC.Add(1 * time.Second).In(plus2).Format(time.RFC3339)
	laterUTC := baseUTC.Add(5 * time.Second).Format(time.RFC3339)

	// Exact match: later instant wins.
	if err := saveSessionMeta(p.SessionDir("exact-earlier"), SessionMeta{
		RunID: "exact-earlier", TerminalID: "t-exact", Harness: "codex",
		Profile: "codex/developer", AccountID: "codex-1", Model: "earlier-model", StartedAt: earlierTZ,
	}); err != nil {
		t.Fatal(err)
	}
	if err := saveSessionMeta(p.SessionDir("exact-later"), SessionMeta{
		RunID: "exact-later", TerminalID: "t-exact", Harness: "codex",
		Profile: "codex/developer", AccountID: "codex-1", Model: "later-model", StartedAt: laterUTC,
	}); err != nil {
		t.Fatal(err)
	}

	// Legacy fallback match: earliest instant wins.
	if err := saveSessionMeta(p.SessionDir("fb-later"), SessionMeta{
		RunID: "fb-later", Harness: "codex", Profile: "orchestrator/codex", Cwd: "/repo",
		Orchestrator: true, AccountID: "codex-1", SpaceKey: "/repo", Model: "fb-later-model", StartedAt: laterUTC,
	}); err != nil {
		t.Fatal(err)
	}
	if err := saveSessionMeta(p.SessionDir("fb-earlier"), SessionMeta{
		RunID: "fb-earlier", Harness: "codex", Profile: "orchestrator/codex", Cwd: "/repo",
		Orchestrator: true, AccountID: "codex-1", SpaceKey: "/repo", Model: "fb-earlier-model", StartedAt: earlierTZ,
	}); err != nil {
		t.Fatal(err)
	}

	details := collectSidebarSessions(p, []sidebarTerminal{
		{ID: "t-exact", CreatedMS: baseUTC.UnixMilli()},
		{ID: "t-fb", CreatedMS: baseUTC.UnixMilli(), Orchestrator: "codex", Cwd: "/repo"},
	})
	if details["t-exact"].Model != "later-model" {
		t.Errorf("exact model = %q, want later-model (parsed time comparison)", details["t-exact"].Model)
	}
	if details["t-fb"].Model != "fb-earlier-model" {
		t.Errorf("fallback model = %q, want fb-earlier-model (parsed time comparison)", details["t-fb"].Model)
	}
}

func TestCollectSidebarSessionsGlobalRouterActiveRoute(t *testing.T) {
	dir := t.TempDir()
	p := Paths{
		ConfigDir:    filepath.Join(dir, "config"),
		DataDir:      filepath.Join(dir, "data"),
		SessionsDir:  filepath.Join(dir, "data", "sessions"),
		RegistryFile: filepath.Join(dir, "config", "accounts.json"),
	}
	if err := os.MkdirAll(p.ConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveRegistry(p, defaultRegistry()); err != nil {
		t.Fatal(err)
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{
		Version: 1, StrictJEV: true,
		Models: []GlobalRouterModel{{
			ID: "deepseek-v4.1-flash-1214", Name: "DeepSeek V4.1 Flash 1214", Kind: "api_pool", Enabled: true,
			Routes: []GlobalRouterRoute{{Provider: "go", Model: "deepseek-v4.1-flash", Enabled: true}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	runID := "run-20270102-120000-abcdef"
	meta := SessionMeta{
		RunID:               runID,
		TerminalID:          "t-gr",
		Harness:             "opencode",
		Profile:             "orchestrator/opencode",
		Orchestrator:        true,
		AccountID:           globalRouterProviderID,
		APIPoolProvider:     globalRouterProviderID,
		APIActivityProvider: globalRouterProviderID,
		Model:               "herdr-pool/deepseek-v4.1-flash-1214",
		NetworkMode:         NetModeHost,
		StartedAt:           stamp.Format(time.RFC3339),
	}
	if err := saveSessionMeta(p.SessionDir(runID), meta); err != nil {
		t.Fatal(err)
	}
	monitor := newGlobalRouterActivityMonitor(p, WorkspaceResolution{SpaceKey: "/repo", explicitSpace: true}, "deepseek-v4.1-flash-1214")
	monitor.record(apiEvent{
		AtMS: time.Now().UnixMilli(), Request: 1, Attempt: 1, Kind: "streaming",
		Account: "opencode-1", AccountLabel: "OC 1", Provider: "OpenCode Go", Model: "deepseek-v4.1-flash",
	})
	stop, err := monitor.listen(p.SessionDir(runID), meta)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer stop()

	details := collectSidebarSessions(p, []sidebarTerminal{
		{ID: "t-gr", CreatedMS: stamp.UnixMilli(), Orchestrator: "opencode"},
	})
	got, ok := details["t-gr"]
	if !ok {
		t.Fatalf("expected t-gr in sidebar details, got %#v", details)
	}
	if got.Account != "Global Router" || got.ModelLabel != "DeepSeek V4.1 Flash 1214" {
		t.Fatalf("label = %q / %q, want Global Router / DeepSeek V4.1 Flash 1214", got.Account, got.ModelLabel)
	}
	if got.ActiveRoute == nil || got.ActiveRoute.Provider != "OpenCode Go" ||
		got.ActiveRoute.Model != "deepseek-v4.1-flash" || got.ActiveRoute.Account != "OC 1" ||
		got.ActiveRoute.State != "streaming" {
		t.Fatalf("active_route = %#v", got.ActiveRoute)
	}
	if got.Activity == nil || got.Activity.Provider != "Global Router" {
		t.Fatalf("activity = %#v", got.Activity)
	}

	// After failover to Command Code, sidebar reflects the new upstream route immediately.
	monitor.record(apiEvent{
		AtMS: time.Now().UnixMilli(), Request: 2, Attempt: 2, Kind: "success",
		Account: "commandcode-1", AccountLabel: "CC 1", Provider: "Command Code", Model: "deepseek/deepseek-v4.1-flash",
	})
	details2 := collectSidebarSessions(p, []sidebarTerminal{
		{ID: "t-gr", CreatedMS: stamp.UnixMilli(), Orchestrator: "opencode"},
	})
	got2 := details2["t-gr"].ActiveRoute
	if got2 == nil || got2.Provider != "Command Code" || got2.Model != "deepseek/deepseek-v4.1-flash" || got2.Account != "CC 1" || got2.State != "success" {
		t.Fatalf("after failover active_route = %#v", got2)
	}
}
