package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgyUsageVerificationURL(t *testing.T) {
	const verifyError = "Error: Eligibility check failed: Your current account is not eligible for Antigravity. Verify your account to continue."
	const unrelatedError = "Error: Eligibility check failed: Antigravity is unavailable in your region."
	link := "https://accounts.google.com/v3/signin/continue?plt=" + strings.Repeat("x", 450) + "&flowName=Test%20flow"
	logBody := func(link string) string {
		raw, _ := json.Marshal(link)
		return `I1209 19:09:53.906378     202 http_helpers.go:1081] Failed to make code assist backend request: {
  "error": {
    "code": 403,
    "message": "Verify your account to continue.",
    "details": [{
      "reason": "VALIDATION_REQUIRED",
      "metadata": {
        "validation_url": ` + string(raw) + `,
        "validation_learn_more_url": "https://support.google.com/accounts"
      }
    }]
  }
}`
	}

	for _, tt := range []struct {
		name    string
		stderr  string
		log     string
		stale   bool
		wantURL string
	}{
		{name: "returns full link from account log", stderr: verifyError, log: logBody(link), wantURL: link},
		{name: "ignores unrelated errors", stderr: unrelatedError, log: logBody(link)},
		{name: "ignores logs from previous polls", stderr: verifyError, log: logBody(link), stale: true},
		{name: "ignores other hosts", stderr: verifyError, log: logBody("https://accounts.google.com.example.com/verify")},
		{name: "ignores non-HTTPS URLs", stderr: verifyError, log: logBody("http://accounts.google.com/verify")},
		{name: "ignores URLs with credentials", stderr: verifyError, log: logBody("https://user@accounts.google.com/verify")},
		{name: "no verification link", stderr: verifyError, log: `{"validation_learn_more_url":"https://support.google.com/accounts"}`},
		{name: "successful poll", log: logBody(link)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			agyHome := filepath.Join(home, ".gemini", "antigravity-cli")
			logDir := filepath.Join(agyHome, "log")
			if err := os.MkdirAll(logDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(agyHome, "antigravity-oauth-token"), []byte(`{"email":"test@example.com"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			logPath := filepath.Join(logDir, "cli-test.log")
			var script string
			if tt.stale {
				if err := os.WriteFile(logPath, []byte(tt.log), 0o600); err != nil {
					t.Fatal(err)
				}
				past := time.Now().Add(-time.Minute)
				if err := os.Chtimes(logPath, past, past); err != nil {
					t.Fatal(err)
				}
			} else {
				script = "sleep 0.02\ncat > .gemini/antigravity-cli/log/cli-test.log <<'LOG'\n" + tt.log + "\nLOG\n"
			}
			if tt.stderr == "" {
				script += "echo '{\"status\":\"ok\"}'\n"
			} else {
				script += "echo '" + tt.stderr + "' >&2\nexit 1\n"
			}
			d := NewAgyDriver(SlotConfig{ID: "agy-1", Harness: "agy", Home: home}, 5*time.Second)
			d.binPath = filepath.Join(home, "agy")
			if err := os.WriteFile(d.binPath, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
				t.Fatal(err)
			}

			snap := d.FetchUsage(context.Background())
			wantStatus := "error"
			if tt.stderr == "" {
				wantStatus = "ok"
			}
			if snap.Status != wantStatus || snap.Error != tt.stderr || snap.VerificationURL != tt.wantURL {
				t.Fatalf("unexpected usage snapshot: %+v", snap)
			}
			raw, err := json.Marshal(snap)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), `"verification_url"`) != (tt.wantURL != "") {
				t.Fatalf("unexpected verification_url in usage response: %s", raw)
			}
		})
	}
}

func TestAgyUnifiedTokenAuthAndModels(t *testing.T) {
	home := t.TempDir()
	agyHome := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyHome, "antigravity-oauth-token-unified"), []byte(`{"auth_method":"oauth","id_token_email":"unified@example.com","token":{"access_token":"tok"},"unified":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyHome, "antigravity-oauth-token-unified-session"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	d := NewAgyDriver(SlotConfig{ID: "agy-1", Harness: "agy", Home: home}, 5*time.Second)
	d.binPath = filepath.Join(home, "agy")
	script := "#!/bin/sh\necho 'Fetching available models...'\nprintf 'gemini-4-neon-high\\tGemini 4 Neon (High)\\nclaude-opus-5-5-high\\tClaude Opus 5.5 (High)\\n'\n"
	if err := os.WriteFile(d.binPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	if !d.authFileExists() {
		t.Fatal("expected authFileExists()=true for antigravity-oauth-token-unified")
	}
	if got := d.readEmail(); got != "unified@example.com" {
		t.Fatalf("readEmail() = %q, want unified@example.com", got)
	}
	models, err := d.FetchModels(context.Background())
	if err != nil {
		t.Fatalf("FetchModels() failed: %v", err)
	}
	if len(models) != 2 || models[0].ID != "gemini-4-neon-high" || models[1].ID != "claude-opus-5-5-high" {
		t.Fatalf("unexpected models: %+v", models)
	}
}
