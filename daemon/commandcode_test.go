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

	"herdr-pool/shared/commandcode"
)

func TestCommandCodeDriverAuthAndUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer cc-valid-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		if r.Header.Get("User-Agent") != "cli" {
			t.Errorf("expected User-Agent 'cli', got %q", r.Header.Get("User-Agent"))
		}

		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/v1/whoami") {
			_, _ = w.Write([]byte(`{
				"user": {"email": "dev@commandcode.ai", "userName": "developer"},
				"org": {"id": "org_123", "name": "Command Code Org"},
				"plan": {"type": "individual-pro", "name": "Pro"},
				"orgLimits": []
			}`))
			return
		}
		if strings.Contains(r.URL.Path, "/v1/billing/credits") {
			_, _ = w.Write([]byte(`{
				"credits": {"planId": "individual-max", "monthlyCredits": 1000, "purchasedCredits": 0, "freeCredits": 0},
				"windowLimits": {
					"fiveHour": {"used": 200, "cap": 1000, "resetAt": 1800000000000}
				}
			}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	home := t.TempDir()
	drv := NewCommandCodeDriver(SlotConfig{ID: "cc-1", Harness: "opencode", AuthProvider: "commandcode", Label: "CommandCode 1", Home: home}, 5*time.Second)
	drv.apiBase = srv.URL

	start, err := drv.StartAuth(context.Background())
	if err != nil || start.InputKind != "api_key" || start.AuthProvider != "commandcode" {
		t.Fatalf("unexpected StartAuth: %+v err=%v", start, err)
	}

	snap := drv.FetchUsage(context.Background())
	if snap.Status != "unauthenticated" {
		t.Fatalf("expected unauthenticated, got %+v", snap)
	}

	if _, err := drv.SubmitAuth(context.Background(), "cc-bad-key"); err == nil {
		t.Fatalf("expected error for invalid key")
	}

	snap, err = drv.SubmitAuth(context.Background(), "cc-valid-key")
	if err != nil {
		t.Fatalf("SubmitAuth failed: %v", err)
	}
	if snap.Status != "ok" || snap.PlanType != "individual-max" || snap.Email != "dev@commandcode.ai" {
		t.Fatalf("unexpected snap: %+v", snap)
	}
	if snap.Limits.Primary == nil || snap.Limits.Primary.FiveHour == nil {
		t.Fatalf("missing primary 5h limit: %+v", snap.Limits)
	}
	if snap.Limits.Primary.FiveHour.RemainingPercent != 80 {
		t.Fatalf("expected 80%% remaining, got %d", snap.Limits.Primary.FiveHour.RemainingPercent)
	}
	if _, err := drv.SubmitAuth(context.Background(), "cc-bad-key"); err == nil {
		t.Fatal("expected invalid replacement key to fail")
	}
	if got, err := commandcode.ReadKey(home); err != nil || got != "cc-valid-key" {
		t.Fatal("a rejected key changed the original credential")
	}
}

func TestCommandCodeSubscriptionPlan(t *testing.T) {
	for _, tt := range []struct {
		name, subscription, plan, status string
	}{
		{"GOAT", `{"data":{"planId":"individual-goat","status":"active"}}`, "individual-goat", "ok"},
		{"trial", `{"data":{"planId":"individual_pro_v1_monthly","status":"trialing"}}`, "individual-pro-v1", "ok"},
		{"Go", `{"data":{"planId":"individual-go-monthly","status":"active"}}`, "individual-go", "error"},
		{"expired", `{"data":{"planId":"individual-go","status":"canceled"}}`, "", "ok"},
		{"credits only", `{"data":null}`, "", "ok"},
		{"unavailable", "", "", "ok"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture" {
					t.Error("missing auth")
				}
				if r.URL.Path != "/v1/whoami" && r.URL.Query().Get("orgId") != "org / +" {
					t.Error("missing organization")
				}
				switch r.URL.Path {
				case "/v1/whoami":
					w.Write([]byte(`{"user":{"email":"tester@example.com"},"org":{"id":"org / +"}}`))
				case "/v1/billing/credits":
					w.Write([]byte(`{"credits":{"monthlyCredits":70},"windowLimits":{"weekly":{"used":25,"cap":100}}}`))
				case "/v1/billing/subscriptions":
					if tt.subscription == "" {
						http.Error(w, "unavailable", 503)
						return
					}
					w.Write([]byte(tt.subscription))
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer server.Close()
			d := NewCommandCodeDriver(SlotConfig{Harness: "opencode"}, time.Second)
			d.apiBase = server.URL
			s := d.fetchUsageWithKey(context.Background(), "fixture")
			if s.PlanType != tt.plan || s.Status != tt.status || s.RemainingCredits == nil || *s.RemainingCredits != 70 {
				t.Fatalf("unexpected subscription or credits: %+v", s)
			}
			if s.Status == "ok" && (s.Limits.Primary == nil || s.Limits.Primary.Weekly.RemainingPercent != 75) {
				t.Fatal("missing or incorrect weekly limit")
			}
		})
	}
}

func TestCommandCodeNormalizeAuthAndReadKey(t *testing.T) {
	rawPlain := []byte("   cc-key-12345   ")
	norm, err := commandcode.NormalizeAuth(rawPlain)
	if err != nil {
		t.Fatalf("NormalizeAuth plain failed: %v", err)
	}
	var obj map[string]any
	if json.Unmarshal(norm, &obj) != nil || obj["apiKey"] != "cc-key-12345" {
		t.Fatalf("unexpected normalized plain auth: %s", string(norm))
	}

	rawJSON := []byte(`{"apiKey": "cc-key-json"}`)
	norm2, err := commandcode.NormalizeAuth(rawJSON)
	if err != nil {
		t.Fatalf("NormalizeAuth JSON failed: %v", err)
	}
	if json.Unmarshal(norm2, &obj) != nil || obj["apiKey"] != "cc-key-json" {
		t.Fatalf("unexpected normalized JSON auth: %s", string(norm2))
	}

	vault := t.TempDir()
	if err := os.MkdirAll(filepath.Join(vault, ".commandcode"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, ".commandcode", "auth.json"), norm2, 0o600); err != nil {
		t.Fatal(err)
	}

	key, err := commandcode.ReadKey(vault)
	if err != nil || key != "cc-key-json" {
		t.Fatalf("ReadKey failed: %v (key=%q)", err, key)
	}
}
