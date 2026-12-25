package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func execPythonSQLite(t *testing.T, dbPath, script string) string {
	t.Helper()
	const py = `import sqlite3, sys
conn = sqlite3.connect(sys.argv[1], timeout=5)
try:
    conn.executescript(sys.argv[2])
    conn.commit()
finally:
    conn.close()`
	cmd := exec.Command(opencodePython, "-I", "-c", py, dbPath, script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python sqlite3 setup failed on %s: %v: %s", dbPath, err, string(out))
	}
	return string(out)
}

func queryPythonSQLiteJSON(t *testing.T, dbPath, query string) []map[string]any {
	t.Helper()
	const py = `import json, sqlite3, sys
conn = sqlite3.connect(sys.argv[1], timeout=5)
conn.row_factory = sqlite3.Row
try:
    rows = [dict(r) for r in conn.execute(sys.argv[2]).fetchall()]
    print(json.dumps(rows))
finally:
    conn.close()`
	cmd := exec.Command(opencodePython, "-I", "-c", py, dbPath, query)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python sqlite3 query failed on %s: %v: %s", dbPath, err, string(out))
	}
	var rows []map[string]any
	if err := json.Unmarshal(out, &rows); err != nil {
		t.Fatalf("unmarshal sqlite3 json: %v: %s", err, string(out))
	}
	return rows
}

func TestSanitizeCodexCrossAccountState(t *testing.T) {
	stateDir := t.TempDir()
	rolloutDir := filepath.Join(stateDir, "sessions", "2026", "12", "25")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}

	dirtyPath := filepath.Join(rolloutDir, "rollout-2026-12-25T07-00-00-abc.jsonl")
	dirtyLine1 := `{"timestamp":"2026-12-25T07:00:00Z","type":"session_meta","payload":{"id":"thr-1","cwd":"/repo","account_scoped":true,"creator_account_id":"acct-a","creator_user_id":"user-a"}}` + "\n"
	tailBytes := []byte("{\"type\":\"event_msg\",\"payload\":{\"text\":\"keep  exact   bytes & <tags>\"}}\n{\"type\":\"response_item\",\"payload\":{\"role\":\"assistant\",\"text\":\"ok\"}}\n")
	if err := os.WriteFile(dirtyPath, append([]byte(dirtyLine1), tailBytes...), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fast-path clean file (no creator_ or account_scoped keys).
	cleanFastPath := filepath.Join(rolloutDir, "rollout-clean-fast.jsonl")
	cleanFastContent := `{"type":"session_meta","payload":{"id":"thr-clean-1","cwd":"/repo"}}` + "\n" + `{"type":"event_msg","payload":{"text":"hi"}}` + "\n"
	if err := os.WriteFile(cleanFastPath, []byte(cleanFastContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// Slow-path clean file (account_scoped already false, no creator_* keys).
	cleanSlowPath := filepath.Join(rolloutDir, "rollout-clean-slow.jsonl")
	cleanSlowContent := `{"type":"session_meta","payload":{"id":"thr-clean-2","account_scoped":false}}` + "\n"
	if err := os.WriteFile(cleanSlowPath, []byte(cleanSlowContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// Non-session_meta line 1 containing creator_ keys must be skipped untouched.
	nonMetaPath := filepath.Join(rolloutDir, "rollout-non-meta.jsonl")
	nonMetaContent := `{"type":"event_msg","payload":{"account_scoped":true,"creator_account_id":"keep-me"}}` + "\n"
	if err := os.WriteFile(nonMetaPath, []byte(nonMetaContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// External symlink targets must never be modified.
	externalDir := t.TempDir()
	symlinkTarget := filepath.Join(externalDir, "rollout-target.jsonl")
	symlinkTargetContent := dirtyLine1 + string(tailBytes)
	if err := os.WriteFile(symlinkTarget, []byte(symlinkTargetContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symlinkTarget, filepath.Join(rolloutDir, "rollout-symlink.jsonl")); err != nil {
		t.Fatal(err)
	}
	symlinkDirTarget := filepath.Join(externalDir, "linked-dir")
	if err := os.MkdirAll(symlinkDirTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	linkedDirFile := filepath.Join(symlinkDirTarget, "rollout-in-linked-dir.jsonl")
	if err := os.WriteFile(linkedDirFile, []byte(symlinkTargetContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symlinkDirTarget, filepath.Join(stateDir, "sessions", "linked")); err != nil {
		t.Fatal(err)
	}

	// Set older mtimes on clean files to verify sanitizer does not rewrite them.
	past := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, p := range []string{cleanFastPath, cleanSlowPath, nonMetaPath} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}

	// Create state_5.sqlite in WAL mode with creator_account_id / creator_user_id populated.
	dbPath := filepath.Join(stateDir, "state_5.sqlite")
	execPythonSQLite(t, dbPath, `
		PRAGMA journal_mode=WAL;
		CREATE TABLE threads (
			id TEXT PRIMARY KEY,
			title TEXT,
			creator_account_id TEXT,
			creator_user_id TEXT
		);
		INSERT INTO threads (id, title, creator_account_id, creator_user_id)
		VALUES ('thr-1', 'first', 'acct-a', 'user-a'),
		       ('thr-2', 'second', 'acct-b', NULL);
	`)
	if _, err := os.Stat(dbPath + "-wal"); err != nil {
		// Verify WAL journal mode is active (file may be empty or present before checkpoint).
		t.Logf("WAL sidecar stat: %v", err)
	}

	if err := sanitizeCodexCrossAccountState(stateDir); err != nil {
		t.Fatalf("sanitizeCodexCrossAccountState failed: %v", err)
	}

	// Verify dirty rollout line 1 sanitized and subsequent lines preserved byte-for-byte.
	gotDirty, err := os.ReadFile(dirtyPath)
	if err != nil {
		t.Fatal(err)
	}
	line1, rest, found := bytes.Cut(gotDirty, []byte("\n"))
	if !found {
		t.Fatalf("expected newline after line 1, got %q", gotDirty)
	}
	var meta map[string]any
	if err := json.Unmarshal(line1, &meta); err != nil {
		t.Fatalf("unmarshal sanitized line 1: %v", err)
	}
	if meta["type"] != "session_meta" || meta["timestamp"] != "2026-12-25T07:00:00Z" {
		t.Fatalf("unexpected top-level meta: %#v", meta)
	}
	payload, _ := meta["payload"].(map[string]any)
	if payload["id"] != "thr-1" || payload["cwd"] != "/repo" {
		t.Fatalf("payload lost fields: %#v", payload)
	}
	if payload["account_scoped"] != false {
		t.Fatalf("expected account_scoped=false, got %#v", payload["account_scoped"])
	}
	if _, exists := payload["creator_account_id"]; exists {
		t.Fatalf("creator_account_id should be removed: %#v", payload)
	}
	if _, exists := payload["creator_user_id"]; exists {
		t.Fatalf("creator_user_id should be removed: %#v", payload)
	}
	if !bytes.Equal(rest, tailBytes) {
		t.Fatalf("rollout tail changed:\n got: %q\nwant: %q", rest, tailBytes)
	}

	// Verify clean/non-meta files kept exact original mtime.
	for _, p := range []string{cleanFastPath, cleanSlowPath, nonMetaPath} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(past) {
			t.Fatalf("file %s mtime changed: got %v, want %v", filepath.Base(p), info.ModTime(), past)
		}
	}

	// Verify symlinks were not followed.
	for _, p := range []string{symlinkTarget, linkedDirFile} {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != symlinkTargetContent {
			t.Fatalf("symlink target %s was modified: %q", p, string(got))
		}
	}

	// Verify SQLite creator columns cleared while preserving thread rows.
	rows := queryPythonSQLiteJSON(t, dbPath, "SELECT id, title, creator_account_id, creator_user_id FROM threads ORDER BY id;")
	if len(rows) != 2 {
		t.Fatalf("expected 2 thread rows, got %#v", rows)
	}
	for _, row := range rows {
		if row["creator_account_id"] != nil || row["creator_user_id"] != nil {
			t.Fatalf("creator columns were not cleared: %#v", row)
		}
	}
	if rows[0]["title"] != "first" || rows[1]["title"] != "second" {
		t.Fatalf("thread titles altered: %#v", rows)
	}
}

func TestSanitizeCodexCrossAccountStateSchemaVariantsAndPythonFallback(t *testing.T) {
	// Force Python fallback by clearing PATH so sqlite3 CLI is unavailable.
	t.Setenv("PATH", t.TempDir())

	t.Run("missing threads table", func(t *testing.T) {
		dir := t.TempDir()
		execPythonSQLite(t, filepath.Join(dir, "state_5.sqlite"), "CREATE TABLE other (id TEXT);")
		if err := sanitizeCodexCrossAccountState(dir); err != nil {
			t.Fatalf("expected no-op for missing threads table, got: %v", err)
		}
	})

	t.Run("older schema without creator columns", func(t *testing.T) {
		dir := t.TempDir()
		execPythonSQLite(t, filepath.Join(dir, "state_5.sqlite"), "CREATE TABLE threads (id TEXT PRIMARY KEY, title TEXT);")
		if err := sanitizeCodexCrossAccountState(dir); err != nil {
			t.Fatalf("expected no-op for older threads schema, got: %v", err)
		}
	})

	t.Run("python fallback clears creator columns", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "state_5.sqlite")
		execPythonSQLite(t, dbPath, `
			CREATE TABLE threads (id TEXT PRIMARY KEY, creator_account_id TEXT, creator_user_id TEXT);
			INSERT INTO threads VALUES ('t1', 'acct-old', 'user-old');
		`)
		if err := sanitizeCodexCrossAccountState(dir); err != nil {
			t.Fatalf("python fallback failed: %v", err)
		}
		rows := queryPythonSQLiteJSON(t, dbPath, "SELECT creator_account_id, creator_user_id FROM threads;")
		if len(rows) != 1 || rows[0]["creator_account_id"] != nil || rows[0]["creator_user_id"] != nil {
			t.Fatalf("expected cleared columns via python fallback, got %#v", rows)
		}
	})
}

func TestBuildCodexSandboxLayoutCrossAccountReopen(t *testing.T) {
	base := t.TempDir()
	orchRoot := filepath.Join(base, "orchestrator", "codex")
	ctx := SandboxBuildCtx{
		RealHome:              filepath.Join(base, "home"),
		ProfileDir:            filepath.Join(base, "profile"),
		VaultPath:             filepath.Join(base, "vault-a"),
		SessionDir:            filepath.Join(base, "run-1"),
		OrchestratorStateRoot: orchRoot,
		BinPath:               "/usr/bin/true",
	}

	first, err := buildCodexSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rolloutDir := filepath.Join(first.StateDir, "sessions", "2026", "12", "25")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rolloutPath := filepath.Join(rolloutDir, "rollout-1.jsonl")
	line2 := `{"type":"event_msg","payload":{"text":"preserved"}}` + "\n"
	content := `{"type":"session_meta","payload":{"id":"thr-reopen","account_scoped":true,"creator_account_id":"acct-a","creator_user_id":"user-a"}}` + "\n" + line2
	if err := os.WriteFile(rolloutPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(first.StateDir, "state_5.sqlite")
	execPythonSQLite(t, dbPath, `
		CREATE TABLE threads (id TEXT PRIMARY KEY, creator_account_id TEXT, creator_user_id TEXT);
		INSERT INTO threads VALUES ('thr-reopen', 'acct-a', 'user-a');
	`)

	ctx.VaultPath = filepath.Join(base, "vault-b")
	ctx.SessionDir = filepath.Join(base, "run-2")
	second, err := buildCodexSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second.StateDir != first.StateDir {
		t.Fatalf("expected reused stateDir %s, got %s", first.StateDir, second.StateDir)
	}

	gotRollout, err := os.ReadFile(rolloutPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(gotRollout), line2) {
		t.Fatalf("rollout tail lost: %q", string(gotRollout))
	}
	if strings.Contains(string(gotRollout), "creator_account_id") || strings.Contains(string(gotRollout), "creator_user_id") {
		t.Fatalf("creator fields survived reopen: %q", string(gotRollout))
	}
	if !strings.Contains(string(gotRollout), `"account_scoped":false`) {
		t.Fatalf("expected account_scoped:false after reopen: %q", string(gotRollout))
	}

	rows := queryPythonSQLiteJSON(t, dbPath, "SELECT id, creator_account_id, creator_user_id FROM threads;")
	if len(rows) != 1 || rows[0]["id"] != "thr-reopen" || rows[0]["creator_account_id"] != nil || rows[0]["creator_user_id"] != nil {
		t.Fatalf("expected cleared thread row after reopen, got %#v", rows)
	}
}

func TestBuildOpencodeSandboxLayoutCrossAccountReopen(t *testing.T) {
	base := t.TempDir()
	orchRoot := filepath.Join(base, "orchestrator", "opencode")
	ctx := SandboxBuildCtx{
		RealHome:              filepath.Join(base, "home"),
		ProfileDir:            filepath.Join(base, "profile"),
		VaultPath:             filepath.Join(base, "vault-a"),
		SessionDir:            filepath.Join(base, "run-1"),
		OrchestratorStateRoot: orchRoot,
		BinPath:               "/usr/bin/true",
	}

	first, err := buildOpencodeSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(first.StateDir, "opencode.db")
	execPythonSQLite(t, dbPath, `
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, title TEXT);
		CREATE TABLE credential (id TEXT PRIMARY KEY, secret TEXT);
		CREATE TABLE account_state (id TEXT PRIMARY KEY, state TEXT);
		CREATE TABLE account (id TEXT PRIMARY KEY, email TEXT);
		CREATE TABLE control_account (id TEXT PRIMARY KEY, token TEXT);
		INSERT INTO session_v2 VALUES ('sess-1', 'keep me');
		INSERT INTO credential VALUES ('c1', 'old-secret');
		INSERT INTO account_state VALUES ('as1', 'active');
		INSERT INTO account VALUES ('a1', 'old@example.com');
		INSERT INTO control_account VALUES ('ca1', 'old-token');
	`)

	ctx.VaultPath = filepath.Join(base, "vault-b")
	ctx.SessionDir = filepath.Join(base, "run-2")
	second, err := buildOpencodeSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second.StateDir != first.StateDir {
		t.Fatalf("expected reused stateDir %s, got %s", first.StateDir, second.StateDir)
	}

	sessRows := queryPythonSQLiteJSON(t, dbPath, "SELECT id, title FROM session_v2;")
	if len(sessRows) != 1 || sessRows[0]["id"] != "sess-1" || sessRows[0]["title"] != "keep me" {
		t.Fatalf("session_v2 rows were altered: %#v", sessRows)
	}
	for _, tbl := range []string{"credential", "account_state", "account", "control_account"} {
		rows := queryPythonSQLiteJSON(t, dbPath, "SELECT * FROM "+tbl+";")
		if len(rows) != 0 {
			t.Fatalf("table %s should be cleared on reopen, got %#v", tbl, rows)
		}
	}
}

func TestBuildZcodeSandboxLayoutCrossAccountReopen(t *testing.T) {
	base := t.TempDir()
	orchRoot := filepath.Join(base, "orchestrator", "zcode")
	vaultA := filepath.Join(base, "vault-a")
	vaultB := filepath.Join(base, "vault-b")
	writeVaultCfg := func(vault, apiKey string) {
		p := filepath.Join(vault, ".zcode", "cli", "config.json")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		raw := `{"provider":{"zai":{"options":{"apiKey":"` + apiKey + `","baseURL":"https://api.z.ai/api/anthropic"}}}}`
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeVaultCfg(vaultA, "key-account-a")
	writeVaultCfg(vaultB, "key-account-b")

	ctx := SandboxBuildCtx{
		RealHome:              filepath.Join(base, "home"),
		ProfileDir:            filepath.Join(base, "profile"),
		VaultPath:             vaultA,
		SessionDir:            filepath.Join(base, "run-1"),
		OrchestratorStateRoot: orchRoot,
		BinPath:               "/usr/bin/true",
	}

	first, err := buildZcodeSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	secretA, err := os.ReadFile(filepath.Join(first.StateDir, "v2", "credential-secret"))
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(first.StateDir, "cli", "db", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	execPythonSQLite(t, dbPath, `
		CREATE TABLE sessions (id TEXT PRIMARY KEY, title TEXT);
		INSERT INTO sessions VALUES ('z-1', 'keep zcode history');
	`)

	ctx.VaultPath = vaultB
	ctx.SessionDir = filepath.Join(base, "run-2")
	second, err := buildZcodeSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second.StateDir != first.StateDir {
		t.Fatalf("expected reused stateDir %s, got %s", first.StateDir, second.StateDir)
	}

	// cli/db/db.sqlite preserved.
	rows := queryPythonSQLiteJSON(t, dbPath, "SELECT id, title FROM sessions;")
	if len(rows) != 1 || rows[0]["id"] != "z-1" || rows[0]["title"] != "keep zcode history" {
		t.Fatalf("zcode db.sqlite was altered: %#v", rows)
	}

	// v2/credential-secret replaced with vault-b's secret (not vault-a's).
	secretB, err := os.ReadFile(filepath.Join(second.StateDir, "v2", "credential-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(secretA, secretB) || len(secretB) == 0 {
		t.Fatalf("expected credential-secret to be regenerated/restaged for vault-b (a=%q, b=%q)", secretA, secretB)
	}

	// v2/provider_config.json restaged with vault-b's key (not vault-a's).
	provCfg, err := os.ReadFile(filepath.Join(second.StateDir, "v2", "provider_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(provCfg), "key-account-a") {
		t.Fatalf("old vault-a apiKey survived in v2/provider_config.json: %s", string(provCfg))
	}
	if !strings.Contains(string(provCfg), "key-account-b") {
		t.Fatalf("new vault-b apiKey missing from v2/provider_config.json: %s", string(provCfg))
	}
}
