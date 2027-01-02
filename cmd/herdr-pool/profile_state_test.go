package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProfileEditStateRootAndLockFallback(t *testing.T) {
	p := Paths{DataDir: t.TempDir()}
	r1 := profileEditStateRoot(p, "sp-1", "/space/a", "codex", "3d-model-creator")
	r2 := profileEditStateRoot(p, "sp-2", "/space/a", "codex", "3d-model-creator")
	r3 := profileEditStateRoot(p, "sp-1", "/space/a", "codex", "developer")
	if r1 == "" || r1 == r2 || r1 == r3 {
		t.Fatalf("expected distinct profile state roots: r1=%q r2=%q r3=%q", r1, r2, r3)
	}
	if !strings.HasPrefix(r1, filepath.Join(p.DataDir, "profile-state")) {
		t.Fatalf("unexpected profile state root %q", r1)
	}

	lock1, ok1, err := lockProfileEditState(r1)
	if err != nil || !ok1 || lock1 == nil {
		t.Fatalf("first lock failed: ok=%t err=%v", ok1, err)
	}
	defer lock1.Close()

	lock2, ok2, err := lockProfileEditState(r1)
	if err != nil || ok2 || lock2 != nil {
		t.Fatalf("expected second concurrent lock to fall back cleanly: ok=%t err=%v", ok2, err)
	}
}

func TestSeedProfileEditStateSkipsEmptyNewerAndMigratesSession(t *testing.T) {
	root := t.TempDir()
	space := filepath.Join(root, "TestSimAssets")
	if err := os.MkdirAll(space, 0o700); err != nil {
		t.Fatal(err)
	}
	p := Paths{
		DataDir:     filepath.Join(root, "data"),
		SessionsDir: filepath.Join(root, "sessions"),
	}

	// Older run with real Codex rollout session and account scoping.
	realID := "run-20261224-122345-d013aa"
	realDir := p.SessionDir(realID)
	realMeta := SessionMeta{
		RunID:       realID,
		Harness:     "codex",
		Profile:     "codex/3d-model-creator",
		SpaceKey:    space,
		Cwd:         space,
		EditProfile: true,
		StartedAt:   time.Date(2026, 12, 24, 12, 23, 45, 0, time.UTC).Format(time.RFC3339),
	}
	if err := saveSessionMeta(realDir, realMeta); err != nil {
		t.Fatal(err)
	}
	rolloutRel := filepath.Join("sessions", "2026", "12", "24", "rollout-zil130.jsonl")
	realCodex := filepath.Join(realDir, "state", "codex")
	if err := os.MkdirAll(filepath.Join(realCodex, filepath.Dir(rolloutRel)), 0o700); err != nil {
		t.Fatal(err)
	}
	dirtyRollout := `{"type":"session_meta","payload":{"id":"thr-zil","account_scoped":true,"creator_account_id":"acct-old"}}` + "\n" +
		`{"type":"event_msg","payload":{"text":"ЗИЛ-130"}}` + "\n"
	if err := os.WriteFile(filepath.Join(realCodex, rolloutRel), []byte(dirtyRollout), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realCodex, "auth.json"), []byte(`{"secret":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Newer aborted launch with empty sessions directory must NOT shadow the real session.
	emptyID := "run-20261225-011323-456b9b"
	emptyDir := p.SessionDir(emptyID)
	emptyMeta := SessionMeta{
		RunID:       emptyID,
		Harness:     "codex",
		Profile:     "codex/3d-model-creator",
		SpaceKey:    space,
		SpaceID:     "sp-assets",
		Cwd:         space,
		EditProfile: true,
		StartedAt:   time.Date(2026, 12, 25, 1, 13, 23, 0, time.UTC).Format(time.RFC3339),
	}
	if err := saveSessionMeta(emptyDir, emptyMeta); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(emptyDir, "state", "codex", "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}

	profileRoot := profileEditStateRoot(p, "sp-assets", space, "codex", "3d-model-creator")
	lock, locked, err := lockProfileEditState(profileRoot)
	if err != nil || !locked {
		t.Fatalf("lock profile state: locked=%t err=%v", locked, err)
	}
	defer lock.Close()

	seedProfileEditStateIfEmpty(p, profileRoot, "sp-assets", space, "codex", "3d-model-creator")

	seededCodex := filepath.Join(profileRoot, "codex")
	seededRollout := filepath.Join(seededCodex, rolloutRel)
	if _, err := os.Stat(seededRollout); err != nil {
		t.Fatalf("expected seeded rollout file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(seededCodex, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("auth.json must not be copied during seed: %v", err)
	}

	profDir := filepath.Join(root, "profile")
	vaultDir := filepath.Join(root, "vault")
	layout, err := buildCodexSandboxLayout(SandboxBuildCtx{
		RealHome:         filepath.Join(root, "home"),
		ProfileDir:       profDir,
		VaultPath:        vaultDir,
		SessionDir:       filepath.Join(root, "new-run"),
		ProfileStateRoot: profileRoot,
		EditProfile:      true,
		BinPath:          "/usr/sbin/codex",
	})
	if err != nil {
		t.Fatalf("buildCodexSandboxLayout: %v", err)
	}
	if layout.StateDir != seededCodex {
		t.Fatalf("expected persistent profile state dir %q, got %q", seededCodex, layout.StateDir)
	}
	gotRollout, err := os.ReadFile(seededRollout)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gotRollout), "creator_account_id") || !strings.Contains(string(gotRollout), `"account_scoped":false`) {
		t.Fatalf("expected sanitized rollout header for cross-account /resume, got: %s", string(gotRollout))
	}
}

func TestSeedProfileEditStateSkipsHarnessCredentials(t *testing.T) {
	root := t.TempDir()
	space := filepath.Join(root, "TestSpace")
	if err := os.MkdirAll(space, 0o700); err != nil {
		t.Fatal(err)
	}
	p := Paths{
		DataDir:     filepath.Join(root, "data"),
		SessionsDir: filepath.Join(root, "sessions"),
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		harness   string
		runID     string
		stateName string
		files     map[string]string
		secrets   []string
		keep      string
	}{
		{
			harness: "agy", runID: "run-agy-credentials", stateName: "agy-cli",
			files: map[string]string{
				"brain/session/state.json":                "{\"kept\":true}",
				"settings.json":                           "{\"kept\":true}",
				"antigravity-oauth-token":                 "{\"token\":\"secret\"}",
				"antigravity-oauth-token-unified":         "{\"token\":\"secret\"}",
				"antigravity-oauth-token-unified-session": "",
				"auth.json":                               "{\"secret\":\"old\"}",
			},
			secrets: []string{"antigravity-oauth-token", "antigravity-oauth-token-unified", "antigravity-oauth-token-unified-session", "auth.json"},
			keep:    "settings.json",
		},
		{
			harness: "zcode", runID: "run-zcode-credentials", stateName: "zcode",
			files: map[string]string{
				"cli/rollout/session.jsonl": "{\"kept\":true}\n",
				"cli/db/db.sqlite":          "sqlite-data",
				"cli/config.json":           `{"provider":{"zai":{"options":{"apiKey":"secret"}}}}`,
				"v2/credentials.json":       `{"account-provider:coding-plan:account:1:api-key":"secret"}`,
				"v2/credential-secret":      "credential-secret",
				"v2/provider_config.json":   `{"apiKey":"secret"}`,
				".lock":                     "lock",
			},
			secrets: []string{"cli/config.json", "v2/credentials.json", "v2/credential-secret", "v2/provider_config.json", ".lock"},
			keep:    "cli/rollout/session.jsonl",
		},
		{
			harness: "kimi", runID: "run-kimi-credentials", stateName: "kimi-code",
			files: map[string]string{
				"sessions/session-1/wire.jsonl": "{\"kept\":true}\n",
				"credentials/kimi-code.json":    `{"access_token":"secret","refresh_token":"secret"}`,
			},
			secrets: []string{"credentials/kimi-code.json"},
			keep:    "sessions/session-1/wire.jsonl",
		},
	}
	for idx, tc := range cases {
		t.Run(tc.harness, func(t *testing.T) {
			profileRoot := filepath.Join(root, "profile-"+tc.harness)
			dst := filepath.Join(profileRoot, tc.stateName)
			if err := os.MkdirAll(dst, 0o700); err != nil {
				t.Fatal(err)
			}
			// Remove any previously seeded destination so each seed starts fresh.
			if err := os.RemoveAll(dst); err != nil {
				t.Fatal(err)
			}
			sessDir := p.SessionDir(tc.runID)
			meta := SessionMeta{
				RunID:       tc.runID,
				Harness:     tc.harness,
				Profile:     tc.harness + "/developer",
				SpaceID:     "sp-credentials",
				SpaceKey:    space,
				Cwd:         space,
				EditProfile: true,
				StartedAt:   time.Date(2026, 12, 25, 1, 2, idx, 0, time.UTC).Format(time.RFC3339),
			}
			if err := saveSessionMeta(sessDir, meta); err != nil {
				t.Fatal(err)
			}
			for rel, content := range tc.files {
				write(filepath.Join(sessDir, "state", tc.stateName, rel), content)
			}
			lock, locked, err := lockProfileEditState(profileRoot)
			if err != nil || !locked {
				t.Fatalf("lock profile state: locked=%t err=%v", locked, err)
			}
			defer lock.Close()
			seedProfileEditStateIfEmpty(p, profileRoot, "sp-credentials", space, tc.harness, "developer")
			if _, err := os.Stat(filepath.Join(dst, tc.keep)); err != nil {
				t.Fatalf("benign state file %q was not seeded: %v", tc.keep, err)
			}
			for _, rel := range tc.secrets {
				if _, err := os.Lstat(filepath.Join(dst, rel)); !os.IsNotExist(err) {
					t.Fatalf("credential/secret %q must not be copied during seed: %v", rel, err)
				}
			}
		})
	}
}
