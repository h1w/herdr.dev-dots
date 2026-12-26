package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
				case "/v1/usage/summary":
					w.Write([]byte(`{"totalMonthlyCredits":0,"periodBasis":"billing-period"}`))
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type closeTrackingBody struct {
	io.Reader
	closed bool
}

func (b *closeTrackingBody) Close() error { b.closed = true; return nil }

func TestCommandCodeRetryRecoversFirstPoll(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, commandcode.AuthPath)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"apiKey":"test-cc-token"}`), 0600); err != nil {
		t.Fatal(err)
	}
	m := NewSlotMonitor(SlotConfig{ID: "test", Harness: "opencode", AuthProvider: "commandcode", Home: home}, time.Minute, time.Minute, time.Minute, 3*time.Second)
	calls := map[string]int{}
	m.driver.(*CommandCodeDriver).httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		path := r.URL.RequestURI()
		calls[path]++
		public := strings.HasPrefix(path, "/provider/")
		if public && r.Header.Get("Authorization") != "" || !public && r.Header.Get("Authorization") != "Bearer test-cc-token" {
			t.Fatal("wrong authentication for endpoint")
		}
		var body string
		switch path {
		case "/v1/whoami?limits=1":
			body = `{"user":{"email":"test@example.com"}}`
		case "/v1/billing/credits":
			if calls[path] == 1 {
				return nil, errors.New("temporary network failure")
			}
			body = `{"credits":{"planId":"individual-max","monthlyCredits":12}}`
		case "/v1/billing/subscriptions":
			body = `{"data":null}`
		case "/v1/usage/summary":
			body = `{"totalMonthlyCredits":0}`
		case "/provider/v1/models":
			body = `{"data":[{"id":"lab/alpha","supported_endpoints":["/chat/completions"]}]}`
		case "/provider/v1/models?view=client":
			if calls[path] == 1 {
				return nil, io.ErrUnexpectedEOF
			}
			body = `{"data":[{"id":"lab/alpha","inputModalities":["text"]}]}`
		default:
			t.Fatalf("unexpected path %s", path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	got := m.Refresh(context.Background(), true)
	if got.Status != "ok" || got.RemainingCredits == nil || *got.RemainingCredits != 12 || len(got.Models) != 1 ||
		calls["/v1/whoami?limits=1"] != 1 || calls["/v1/billing/credits"] != 2 ||
		calls["/provider/v1/models"] != 1 || calls["/provider/v1/models?view=client"] != 2 {
		t.Fatalf("unexpected cold start, status %s, models %d, calls %v", got.Status, len(got.Models), calls)
	}
}

func TestCommandCodeGetJSONTransportRetryBoundaries(t *testing.T) {
	t.Run("persistent transport error is bounded and redacted", func(t *testing.T) {
		calls := 0
		d := NewCommandCodeDriver(SlotConfig{}, time.Second)
		d.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Header.Get("Authorization") != "Bearer top-secret" {
				t.Error("credential not preserved")
			}
			return nil, errors.New("transport leaked top-secret")
		})
		_, _, err := d.getJSON(context.Background(), "/x", "top-secret", new(any))
		if calls != 2 || err == nil || strings.Contains(err.Error(), "top-secret") || isTransientNetworkText(strings.ToLower(err.Error())) {
			t.Fatalf("calls %d err %v", calls, err)
		}
	})
	t.Run("interrupted body closes and retries once", func(t *testing.T) {
		calls := 0
		body := &closeTrackingBody{Reader: failingReader{}}
		d := NewCommandCodeDriver(SlotConfig{}, time.Second)
		d.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 2 {
				if !body.closed {
					t.Fatal("first response was left open during retry")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body, Request: r}, nil
		})
		var response struct{ OK bool }
		_, _, err := d.getJSON(context.Background(), "/x", "", &response)
		if calls != 2 || err != nil || !body.closed || !response.OK {
			t.Fatalf("calls %d closed %v err %v", calls, body.closed, err)
		}
	})
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failure secret") }

func TestCommandCodeGetJSONDoesNotRetryHTTPOrMalformedOrCanceled(t *testing.T) {
	for _, status := range []int{401, 403, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			d := NewCommandCodeDriver(SlotConfig{}, time.Second)
			d.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				h := make(http.Header)
				h.Set("Retry-After", "17")
				return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader("secret")), Request: r}, nil
			})
			got, retry, err := d.getJSON(context.Background(), "/x", "secret", new(any))
			if calls != 1 || got != status || err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("calls %d status %d err %v", calls, got, err)
			}
			if status == 429 && retry != 17*time.Second {
				t.Fatalf("retry after %s", retry)
			}
		})
	}
	t.Run("malformed JSON", func(t *testing.T) {
		calls := 0
		d := NewCommandCodeDriver(SlotConfig{}, time.Second)
		d.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{")), Request: r}, nil
		})
		_, _, err := d.getJSON(context.Background(), "/x", "", new(any))
		if calls != 1 || err == nil {
			t.Fatalf("calls %d err %v", calls, err)
		}
	})
	t.Run("canceled before attempt", func(t *testing.T) {
		calls := 0
		d := NewCommandCodeDriver(SlotConfig{}, time.Second)
		d.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) { calls++; return nil, errors.New("unexpected") })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := d.getJSON(ctx, "/x", "secret", new(any))
		if calls != 0 || err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("calls %d err %v", calls, err)
		}
	})
	t.Run("canceled during attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		d := NewCommandCodeDriver(SlotConfig{}, time.Second)
		calls := 0
		d.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			cancel()
			return nil, errors.New("private transport detail")
		})
		_, _, err := d.getJSON(ctx, "/x", "secret", new(any))
		if calls != 1 || !errors.Is(err, errCommandCodeCanceled) {
			t.Fatalf("calls %d err %v", calls, err)
		}
	})
}

func TestCommandCodeMonthlyLimitCalculation(t *testing.T) {
	t.Run("computes monthly bucket from billing-period summary and subscription reset", func(t *testing.T) {
		var sawSince, sawOrg string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/whoami":
				w.Write([]byte(`{"user":{"email":"dev@example.com"},"org":{"id":"org_42"}}`))
			case "/v1/billing/credits":
				w.Write([]byte(`{
					"credits":{"monthlyCredits":34.9855851037,"purchasedCredits":0,"freeCredits":0},
					"windowLimits":{
						"fiveHour":{"used":0,"cap":14,"resetAt":0},
						"weekly":{"used":0,"cap":35,"resetAt":0}
					}
				}`))
			case "/v1/billing/subscriptions":
				w.Write([]byte(`{
					"data":{
						"status":"active",
						"planId":"individual-goat",
						"currentPeriodStart":"2026-12-18T02:24:40.000Z",
						"currentPeriodEnd":"2027-01-18T02:24:40.000Z"
					}
				}`))
			case "/v1/usage/summary":
				sawSince = r.URL.Query().Get("since")
				sawOrg = r.URL.Query().Get("orgId")
				w.Write([]byte(`{
					"totalCost":35.0144148963,
					"totalMonthlyCredits":35.0144148963,
					"totalPurchasedCredits":0,
					"totalFreeCredits":0,
					"periodBasis":"billing-period"
				}`))
			default:
				t.Errorf("unexpected path %s", r.URL.Path)
			}
		}))
		defer srv.Close()

		d := NewCommandCodeDriver(SlotConfig{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode"}, 5*time.Second)
		d.apiBase = srv.URL
		snap := d.fetchUsageWithKey(context.Background(), "cc-key")
		if snap.Status != "ok" || snap.PlanType != "individual-goat" {
			t.Fatalf("unexpected snap: %+v", snap)
		}
		if sawSince != "2026-12-18T02:24:40.000Z" || sawOrg != "org_42" {
			t.Fatalf("expected since and orgId forwarded to summary, got since=%q orgId=%q", sawSince, sawOrg)
		}
		if snap.Limits.Primary == nil || snap.Limits.Primary.FiveHour == nil || snap.Limits.Primary.Weekly == nil || snap.Limits.Primary.Monthly == nil {
			t.Fatalf("expected 5h, weekly and monthly limits, got %+v", snap.Limits.Primary)
		}
		m := snap.Limits.Primary.Monthly
		if m.ID != "cc_monthly" || m.Window != "monthly" || m.RemainingPercent != 50 || m.ResetTime != "2027-01-18T02:24:40Z" {
			t.Fatalf("unexpected monthly bucket: %+v", m)
		}
		if len(snap.Groups) != 1 || len(snap.Groups[0].Buckets) != 3 || snap.Groups[0].Buckets[2].ID != "cc_monthly" {
			t.Fatalf("expected 3 buckets in group including cc_monthly, got %+v", snap.Groups)
		}
	})

	t.Run("falls back to plan cap when usage summary is unavailable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/whoami":
				w.Write([]byte(`{"user":{"email":"dev@example.com"}}`))
			case "/v1/billing/credits":
				w.Write([]byte(`{
					"credits":{"monthlyCredits":35,"purchasedCredits":0,"freeCredits":0},
					"windowLimits":{"fiveHour":{"used":0,"cap":14},"weekly":{"used":0,"cap":35}}
				}`))
			case "/v1/billing/subscriptions":
				w.Write([]byte(`{"data":{"status":"active","planId":"individual-goat","currentPeriodEnd":"2027-01-18T02:24:40.000Z"}}`))
			case "/v1/usage/summary":
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}
		}))
		defer srv.Close()

		d := NewCommandCodeDriver(SlotConfig{Harness: "opencode"}, 5*time.Second)
		d.apiBase = srv.URL
		snap := d.fetchUsageWithKey(context.Background(), "cc-key")
		if snap.Limits.Primary == nil || snap.Limits.Primary.Monthly == nil {
			t.Fatalf("missing monthly fallback: %+v", snap.Limits)
		}
		if snap.Limits.Primary.Monthly.RemainingPercent != 50 || snap.Limits.Primary.Monthly.ResetTime != "2027-01-18T02:24:40Z" {
			t.Fatalf("unexpected fallback monthly bucket: %+v", snap.Limits.Primary.Monthly)
		}
	})

	t.Run("reports 0 percent when monthly credits are exhausted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/whoami":
				w.Write([]byte(`{"user":{"email":"dev@example.com"}}`))
			case "/v1/billing/credits":
				w.Write([]byte(`{
					"credits":{"monthlyCredits":0,"purchasedCredits":0,"freeCredits":0},
					"windowLimits":{"fiveHour":{"used":0,"cap":14},"weekly":{"used":0,"cap":35}}
				}`))
			case "/v1/billing/subscriptions":
				w.Write([]byte(`{"data":{"status":"active","planId":"individual-goat","currentPeriodEnd":"2027-01-18T02:24:40.000Z"}}`))
			case "/v1/usage/summary":
				w.Write([]byte(`{"totalMonthlyCredits":70,"periodBasis":"billing-period"}`))
			}
		}))
		defer srv.Close()

		d := NewCommandCodeDriver(SlotConfig{Harness: "opencode"}, 5*time.Second)
		d.apiBase = srv.URL
		snap := d.fetchUsageWithKey(context.Background(), "cc-key")
		if snap.Limits.Primary == nil || snap.Limits.Primary.Monthly == nil || snap.Limits.Primary.Monthly.RemainingPercent != 0 {
			t.Fatalf("expected 0%% monthly limit, got %+v", snap.Limits.Primary)
		}
	})

	t.Run("uses dynamic billing-period total when plan cap increases", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/whoami":
				w.Write([]byte(`{"user":{"email":"dev@example.com"}}`))
			case "/v1/billing/credits":
				w.Write([]byte(`{"credits":{"monthlyCredits":80}}`))
			case "/v1/billing/subscriptions":
				w.Write([]byte(`{"data":{"status":"active","planId":"individual-goat"}}`))
			case "/v1/usage/summary":
				w.Write([]byte(`{"totalMonthlyCredits":20,"periodBasis":"billing-period"}`))
			}
		}))
		defer srv.Close()

		d := NewCommandCodeDriver(SlotConfig{Harness: "opencode"}, 5*time.Second)
		d.apiBase = srv.URL
		snap := d.fetchUsageWithKey(context.Background(), "cc-key")
		if snap.Limits.Primary == nil || snap.Limits.Primary.Monthly == nil || snap.Limits.Primary.Monthly.RemainingPercent != 80 {
			t.Fatalf("expected 80%% monthly limit from 80/(80+20), got %+v", snap.Limits.Primary)
		}
	})

	t.Run("keeps pure pay-as-you-go accounts credit-only without monthly bucket", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/whoami":
				w.Write([]byte(`{"user":{"email":"payg@example.com"}}`))
			case "/v1/billing/credits":
				w.Write([]byte(`{"credits":{"monthlyCredits":0,"purchasedCredits":25,"freeCredits":0}}`))
			case "/v1/billing/subscriptions":
				w.Write([]byte(`{"data":null}`))
			case "/v1/usage/summary":
				w.Write([]byte(`{"totalCost":10,"totalMonthlyCredits":0,"totalPurchasedCredits":10,"periodBasis":"calendar-month"}`))
			}
		}))
		defer srv.Close()

		d := NewCommandCodeDriver(SlotConfig{Harness: "opencode"}, 5*time.Second)
		d.apiBase = srv.URL
		snap := d.fetchUsageWithKey(context.Background(), "cc-key")
		if snap.Status != "ok" || snap.Limits.Primary != nil || snap.RemainingCredits == nil || *snap.RemainingCredits != 25 {
			t.Fatalf("expected credit-only PAYG snapshot without limits, got %+v", snap)
		}
	})

	t.Run("honors explicit windowLimits.monthly when provided by API", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/whoami":
				w.Write([]byte(`{"user":{"email":"dev@example.com"}}`))
			case "/v1/billing/credits":
				w.Write([]byte(`{
					"credits":{"monthlyCredits":35},
					"windowLimits":{"monthly":{"used":30,"cap":100,"resetAt":0}}
				}`))
			case "/v1/billing/subscriptions":
				w.Write([]byte(`{"data":{"status":"active","planId":"individual-goat","currentPeriodEnd":"2027-01-18T02:24:40.000Z"}}`))
			default:
				t.Errorf("unexpected summary call when windowLimits.monthly is already present: %s", r.URL.Path)
			}
		}))
		defer srv.Close()

		d := NewCommandCodeDriver(SlotConfig{Harness: "opencode"}, 5*time.Second)
		d.apiBase = srv.URL
		snap := d.fetchUsageWithKey(context.Background(), "cc-key")
		if snap.Limits.Primary == nil || snap.Limits.Primary.Monthly == nil {
			t.Fatalf("missing explicit monthly bucket: %+v", snap.Limits)
		}
		if snap.Limits.Primary.Monthly.RemainingPercent != 70 || snap.Limits.Primary.Monthly.ResetTime != "2027-01-18T02:24:40Z" {
			t.Fatalf("unexpected explicit monthly bucket: %+v", snap.Limits.Primary.Monthly)
		}
	})
}
