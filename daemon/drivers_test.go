package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestZcodeDriverUsageAndAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer id.good-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":401,"msg":"invalid api key"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"code": 200,
			"data": {
				"level": "pro",
				"limits": [
					{"type":"TOKENS_LIMIT","unit":3,"percentage":16,"nextResetTime":1777819631597},
					{"type":"TOKENS_LIMIT","unit":6,"percentage":4,"nextResetTime":1778262784969},
					{"type":"TIME_LIMIT","unit":5,"percentage":20,"usage":100,"currentValue":20,"nextResetTime":1780336384978}
				]
			}
		}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	drv := NewZcodeDriver(SlotConfig{ID: "zcode-1", Harness: "zcode", Label: "ZCODE 1", Home: home}, 5*time.Second)
	drv.usageURL = srv.URL

	// Unauthenticated initially
	snap := drv.FetchUsage(context.Background())
	if snap.Status != "unauthenticated" {
		t.Fatalf("expected unauthenticated, got %+v", snap)
	}

	// Bad key should fail and rollback file
	if _, err := drv.SubmitAuth(context.Background(), "id.bad-secret"); err == nil {
		t.Fatalf("expected error for invalid API key")
	}
	if _, err := os.Stat(filepath.Join(home, ".zcode", "cli", "config.json")); !os.IsNotExist(err) {
		t.Fatalf("expected failed SubmitAuth to rollback config.json")
	}

	// Good key succeeds and returns parsed limits
	snap, err := drv.SubmitAuth(context.Background(), "id.good-secret")
	if err != nil {
		t.Fatalf("SubmitAuth failed: %v", err)
	}
	if snap.Status != "ok" || snap.PlanType != "pro" {
		t.Fatalf("unexpected snap: %+v", snap)
	}
	if snap.Limits.Primary == nil || snap.Limits.Primary.FiveHour == nil || snap.Limits.Primary.Weekly == nil {
		t.Fatalf("missing primary limits: %+v", snap.Limits.Primary)
	}
	if snap.Limits.Primary.FiveHour.RemainingPercent != 84 {
		t.Fatalf("expected 84%% 5h remaining, got %d", snap.Limits.Primary.FiveHour.RemainingPercent)
	}
	if snap.Limits.Primary.Weekly.RemainingPercent != 96 {
		t.Fatalf("expected 96%% weekly remaining, got %d", snap.Limits.Primary.Weekly.RemainingPercent)
	}
	if len(snap.Groups) != 2 {
		t.Fatalf("expected 2 groups (tokens + MCP), got %d", len(snap.Groups))
	}
}

func TestZcodeDriverCreditLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"code": 200,
			"success": true,
			"data": {
				"level": "max",
				"limits": [
					{"type":"CREDIT_LIMIT","unit":3,"number":5,"usage":28000,"currentValue":4300,"remaining":23700,"percentage":15,"nextResetTime":1796666511000},
					{"type":"CREDIT_LIMIT","unit":6,"number":1,"usage":140000,"currentValue":75520,"remaining":64480,"percentage":53,"nextResetTime":1797124527000}
				]
			}
		}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	drv := NewZcodeDriver(SlotConfig{ID: "zcode-1", Harness: "zcode", Label: "ZCODE 1", Home: home}, 5*time.Second)
	drv.usageURL = srv.URL

	snap, err := drv.SubmitAuth(context.Background(), "id.max-secret")
	if err != nil {
		t.Fatalf("SubmitAuth failed: %v", err)
	}
	if snap.Status != "ok" || snap.PlanType != "max" {
		t.Fatalf("unexpected snap: %+v", snap)
	}
	if snap.Limits.Primary == nil || snap.Limits.Primary.FiveHour == nil || snap.Limits.Primary.Weekly == nil {
		t.Fatalf("expected both 5h and weekly primary limits, got %+v", snap.Limits.Primary)
	}
	if snap.Limits.Primary.FiveHour.Window != "5h" || snap.Limits.Primary.FiveHour.RemainingPercent != 85 {
		t.Fatalf("unexpected 5h bucket: %+v", snap.Limits.Primary.FiveHour)
	}
	if snap.Limits.Primary.Weekly.Window != "weekly" || snap.Limits.Primary.Weekly.RemainingPercent != 47 {
		t.Fatalf("unexpected weekly bucket: %+v", snap.Limits.Primary.Weekly)
	}
	if len(snap.Groups) != 1 || len(snap.Groups[0].Buckets) != 2 {
		t.Fatalf("expected 1 group with exactly 2 buckets (no fallback api bucket), got %+v", snap.Groups)
	}
}

func TestOpencodeDriverGoAndBYOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch auth {
		case "Bearer oc-go-valid":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"usage": {
					"rolling": {"status":"ok","percent":9,"resetsAt":"2026-08-14T07:20:04.810Z"},
					"weekly": {"status":"ok","percent":34,"resetsAt":"2026-08-18T00:00:00.000Z"},
					"monthly": {"status":"ok","percent":12,"resetsAt":"2026-09-01T00:00:00.000Z"}
				}
			}`))
		case "Bearer oc-zen-payg":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	// 1. OpenCode Go subscription
	home1 := t.TempDir()
	drv1 := NewOpencodeDriver(SlotConfig{ID: "opencode-1", Harness: "opencode", Label: "OPENCODE 1", Home: home1}, 5*time.Second)
	drv1.usageURL = srv.URL

	snap, err := drv1.SubmitAuth(context.Background(), "oc-go-valid")
	if err != nil {
		t.Fatalf("SubmitAuth go key failed: %v", err)
	}
	if snap.Status != "ok" || snap.PlanType != "go" {
		t.Fatalf("unexpected go snap: %+v", snap)
	}
	if snap.Limits.Primary.FiveHour.RemainingPercent != 91 || snap.Limits.Primary.Weekly.RemainingPercent != 66 {
		t.Fatalf("unexpected remaining pcts: 5h=%d weekly=%d", snap.Limits.Primary.FiveHour.RemainingPercent, snap.Limits.Primary.Weekly.RemainingPercent)
	}
	if snap.Limits.Primary.Monthly == nil || snap.Limits.Primary.Monthly.RemainingPercent != 88 {
		t.Fatalf("expected monthly 88%% remaining, got %+v", snap.Limits.Primary.Monthly)
	}

	// 2. OpenCode Zen pay-as-you-go (404 on /zen/go/v1/usage -> ok zen fallback)
	home2 := t.TempDir()
	drv2 := NewOpencodeDriver(SlotConfig{ID: "opencode-2", Harness: "opencode", Label: "OPENCODE 2", Home: home2}, 5*time.Second)
	drv2.usageURL = srv.URL
	snap2, err := drv2.SubmitAuth(context.Background(), "oc-zen-payg")
	if err != nil || snap2.Status != "ok" || snap2.PlanType != "zen" {
		t.Fatalf("expected zen fallback ok, got err=%v snap=%+v", err, snap2)
	}

	// 3. Pure BYOK auth.json (e.g. anthropic + openrouter)
	home3 := t.TempDir()
	drv3 := NewOpencodeDriver(SlotConfig{ID: "opencode-3", Harness: "opencode", Label: "OPENCODE 3", Home: home3}, 5*time.Second)
	drv3.usageURL = srv.URL
	snap3, err := drv3.SubmitAuth(context.Background(), `{"anthropic":{"type":"api","key":"sk-ant-123"}}`)
	if err != nil || snap3.Status != "ok" || snap3.PlanType != "byok" {
		t.Fatalf("expected byok ok, got err=%v snap=%+v", err, snap3)
	}
}

func TestKimiDriverDeviceFlowRefreshAndUsage(t *testing.T) {
	pollCalls := 0
	refreshed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/oauth/device_authorization":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "dev-123",
				"user_code":                 "WD-9999",
				"verification_uri":          "https://auth.kimi.com/activate",
				"verification_uri_complete": "https://auth.kimi.com/activate?user_code=WD-9999",
				"expires_in":                600,
				"interval":                  1,
			})
		case "/api/oauth/token":
			_ = r.ParseForm()
			gt := r.FormValue("grant_type")
			if gt == "urn:ietf:params:oauth:grant-type:device_code" {
				pollCalls++
				if pollCalls == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "tok-initial",
					"refresh_token": "ref-1",
					"expires_in":    3600,
					"token_type":    "Bearer",
				})
				return
			}
			if gt == "refresh_token" && r.FormValue("refresh_token") == "ref-1" {
				refreshed = true
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "tok-fresh",
					"refresh_token": "ref-2",
					"expires_in":    3600,
					"token_type":    "Bearer",
				})
				return
			}
			w.WriteHeader(http.StatusBadRequest)
		case "/coding/v1/usages":
			auth := r.Header.Get("Authorization")
			if auth == "Bearer tok-expired" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if auth != "Bearer tok-initial" && auth != "Bearer tok-fresh" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{
				"usage": {"limit":"100","remaining":"74","resetTime":"2026-02-11T17:32:50Z"},
				"limits": [
					{
						"window": {"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},
						"detail": {"limit":"100","remaining":"85","resetTime":"2026-02-07T12:32:50Z"}
					}
				],
				"user": {
					"email": "dev@kimi.test",
					"membership": {"level":"LEVEL_INTERMEDIATE"}
				}
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	home := t.TempDir()
	drv := NewKimiDriver(SlotConfig{ID: "kimi-1", Harness: "kimi", Label: "KIMI 1", Home: home}, 5*time.Second)
	drv.deviceAuthURL = srv.URL + "/api/oauth/device_authorization"
	drv.tokenURL = srv.URL + "/api/oauth/token"
	drv.usageURL = srv.URL + "/coding/v1/usages"

	start, err := drv.StartAuth(context.Background())
	if err != nil {
		t.Fatalf("StartAuth failed: %v", err)
	}
	if start.InputKind != "device_code" || start.UserCode != "WD-9999" || !strings.Contains(start.URL, "WD-9999") {
		t.Fatalf("unexpected start result: %+v", start)
	}

	snap, err := drv.SubmitAuth(context.Background(), "")
	if err != nil {
		t.Fatalf("SubmitAuth device flow failed: %v", err)
	}
	if snap.Status != "ok" || snap.PlanType != "intermediate" || snap.Email != "dev@kimi.test" {
		t.Fatalf("unexpected kimi snap: %+v", snap)
	}
	if snap.Limits.Primary.FiveHour.RemainingPercent != 85 || snap.Limits.Primary.Weekly.RemainingPercent != 74 {
		t.Fatalf("unexpected kimi limits: 5h=%d weekly=%d", snap.Limits.Primary.FiveHour.RemainingPercent, snap.Limits.Primary.Weekly.RemainingPercent)
	}

	// Simulate expired token -> should auto-refresh via refresh_token
	_ = drv.saveCreds(&kimiCredentialsFile{
		AccessToken:  "tok-expired",
		RefreshToken: "ref-1",
		ExpiresAt:    float64(time.Now().Add(1 * time.Hour).Unix()),
	})
	snap2 := drv.FetchUsage(context.Background())
	if !refreshed || snap2.Status != "ok" {
		t.Fatalf("expected auto-refresh on 401, refreshed=%v snap=%+v", refreshed, snap2)
	}
}
