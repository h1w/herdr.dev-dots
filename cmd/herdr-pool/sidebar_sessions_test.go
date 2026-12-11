package main

import (
	"os"
	"path/filepath"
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
