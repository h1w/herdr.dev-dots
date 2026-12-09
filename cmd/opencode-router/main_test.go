package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func setupTestRouter(t *testing.T, goURL, zenURL string, numAccounts int) *Router {
	t.Helper()
	root := t.TempDir()
	cfgDir := filepath.Join(root, "cfg")
	dataDir := filepath.Join(root, "data")
	_ = os.MkdirAll(cfgDir, 0o700)

	var accounts []map[string]any
	for i := 1; i <= numAccounts; i++ {
		id := "opencode-" + string(rune('0'+i))
		accounts = append(accounts, map[string]any{
			"id":          id,
			"harness":     "opencode",
			"number":      i,
			"label":       "OPENCODE " + string(rune('0'+i)),
			"allow_herdr": true,
		})
		authDir := filepath.Join(dataDir, "vaults", id, ".local", "share", "opencode")
		_ = os.MkdirAll(authDir, 0o700)
		authBytes, _ := json.Marshal(map[string]any{
			"opencode-go": map[string]any{"type": "api", "key": "key-" + id},
			"opencode":    map[string]any{"type": "api", "key": "key-" + id},
		})
		_ = os.WriteFile(filepath.Join(authDir, "auth.json"), authBytes, 0o600)
	}
	regBytes, _ := json.Marshal(map[string]any{
		"accounts": accounts,
		"proxies":  []any{},
	})
	_ = os.WriteFile(filepath.Join(cfgDir, "accounts.json"), regBytes, 0o600)

	r := NewRouter(cfgDir, dataDir, false)
	r.goBaseURL = goURL
	r.zenBaseURL = zenURL
	r.chatPool = []ModelTarget{
		{Endpoint: "go", Model: "model-best"},
		{Endpoint: "zen", Model: "model-fallback"},
	}
	return r
}

func TestFailoverAcrossModelsAndAccountsWithCooldown(t *testing.T) {
	var goHits atomic.Int32
	var zenHits atomic.Int32
	var sawSessionHeader atomic.Bool

	goSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.Header.Get("x-opencode-session"), "ses_") {
			sawSessionHeader.Store(true)
		}
		goHits.Add(1)
		// First account fails with 429, second account succeeds on call #2? Let's fail all Go calls with 429 to test model failover!
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"FreeUsageLimitError","message":"rate limited"}}`))
	}))
	defer goSrv.Close()

	zenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		zenHits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		if body["model"] != "model-fallback" {
			t.Errorf("expected rewritten model=model-fallback, got %v", body["model"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-1","choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`))
	}))
	defer zenSrv.Close()

	router := setupTestRouter(t, goSrv.URL, zenSrv.URL, 2)
	ts := httptest.NewServer(router.Handler())
	defer ts.Close()

	// Request 1: tries model-best across both accounts (2 x 429 -> cooldown), then falls back to zen:model-fallback -> 200!
	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"opencode-free-pool","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after fallback, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Herdr-Model") != "zen:model-fallback" {
		t.Fatalf("expected X-Herdr-Model=zen:model-fallback, got %q", resp.Header.Get("X-Herdr-Model"))
	}
	if !sawSessionHeader.Load() {
		t.Fatalf("expected x-opencode-session header sent upstream")
	}
	if goHits.Load() != 2 || zenHits.Load() != 1 {
		t.Fatalf("expected 2 go attempts + 1 zen success, got go=%d zen=%d", goHits.Load(), zenHits.Load())
	}

	// Request 2: model-best is now in cooldown on both accounts, so it MUST skip Go completely and hit Zen directly!
	resp2, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"opencode-free-pool","messages":[{"role":"user","content":"hi2"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on second call, got %d", resp2.StatusCode)
	}
	if goHits.Load() != 2 || zenHits.Load() != 2 {
		t.Fatalf("expected model-best skipped during cooldown (go still 2, zen 2), got go=%d zen=%d", goHits.Load(), zenHits.Load())
	}

	// Reset cooldowns via /admin/reset-cooldowns and confirm model-best is retried
	rstResp, err := http.Post(ts.URL+"/admin/reset-cooldowns", "application/json", nil)
	if err != nil || rstResp.StatusCode != http.StatusOK {
		t.Fatalf("reset-cooldowns failed: err=%v resp=%v", err, rstResp)
	}
	_ = rstResp.Body.Close()
	resp3, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"opencode-free-pool","messages":[{"role":"user","content":"hi3"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp3.Body.Close()
	if goHits.Load() <= 2 {
		t.Fatalf("expected model-best retried after cooldown reset, got goHits=%d", goHits.Load())
	}
}

func TestAccountRotationWithinSameModel(t *testing.T) {
	goSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		auth := req.Header.Get("Authorization")
		if auth == "Bearer key-opencode-1" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit","message":"acc1 limited"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer goSrv.Close()

	router := setupTestRouter(t, goSrv.URL, goSrv.URL, 2)
	ts := httptest.NewServer(router.Handler())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"opencode-free-pool","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 via opencode-2 on same best model, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Herdr-Account") != "opencode-2" || resp.Header.Get("X-Herdr-Model") != "go:model-best" {
		t.Fatalf("expected opencode-2 on go:model-best, got acc=%q mod=%q", resp.Header.Get("X-Herdr-Account"), resp.Header.Get("X-Herdr-Model"))
	}
}

func TestFailoverFromOpenCodeGoToOpenRouter(t *testing.T) {
	goSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"rate_limit","message":"go limited"}}`))
	}))
	defer goSrv.Close()

	var sawORAuth, sawORTitle bool
	orSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") == "Bearer sk-or-v1-test1234567890" {
			sawORAuth = true
		}
		if req.Header.Get("X-Title") == "Herdr Hindsight" {
			sawORTitle = true
		}
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		if body["model"] != "google/gemma-4-31b-it:free" {
			t.Errorf("expected openrouter model google/gemma-4-31b-it:free, got %v", body["model"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"or-ok","choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`))
	}))
	defer orSrv.Close()

	router := setupTestRouter(t, goSrv.URL, goSrv.URL, 1)
	router.openRouterBaseURL = orSrv.URL
	orCfg, _ := json.Marshal(map[string]any{
		"keys": []map[string]any{
			{"id": "or-1", "label": "OpenRouter 1", "api_key": "sk-or-v1-test1234567890", "enabled": true},
		},
	})
	_ = os.WriteFile(filepath.Join(router.configDir, "openrouter.json"), orCfg, 0o600)
	router.chatPool = []ModelTarget{
		{Endpoint: "go", Model: "beam-contributor", Tier: 1},
		{Endpoint: "openrouter", Model: "google/gemma-4-31b-it:free", Tier: 2},
	}
	router.reloadIfStale(true)

	ts := httptest.NewServer(router.Handler())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"opencode-free-pool","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 via OpenRouter fallback, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Herdr-Account") != "or-1" || resp.Header.Get("X-Herdr-Model") != "openrouter:google/gemma-4-31b-it:free" {
		t.Fatalf("unexpected failover headers: acc=%q mod=%q", resp.Header.Get("X-Herdr-Account"), resp.Header.Get("X-Herdr-Model"))
	}
	if !sawORAuth || !sawORTitle {
		t.Fatalf("expected OpenRouter auth & title headers, got auth=%v title=%v", sawORAuth, sawORTitle)
	}
}

func TestCallerContextCancelDoesNotPoisonPool(t *testing.T) {
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		<-req.Context().Done()
	}))
	defer slowSrv.Close()

	router := setupTestRouter(t, slowSrv.URL, slowSrv.URL, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already canceled caller context

	_, _, _, _, err := router.executeFailover(
		ctx,
		"/chat/completions",
		map[string]any{"messages": []any{}},
		router.chatPool,
		http.Header{},
		5*time.Second,
	)
	if err == nil {
		t.Fatalf("expected context canceled error")
	}
	if len(router.cooldowns) != 0 {
		t.Fatalf("caller cancel must NOT poison pool cooldowns, got %d cooldowns", len(router.cooldowns))
	}
}

func TestProviderToggleDisablesOpenCodeGoAndUsesOpenRouterOnly(t *testing.T) {
	goCalled := false
	goSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		goCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	defer goSrv.Close()

	orSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"or-only","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer orSrv.Close()

	router := setupTestRouter(t, goSrv.URL, goSrv.URL, 1)
	router.openRouterBaseURL = orSrv.URL
	orCfg, _ := json.Marshal(map[string]any{
		"keys": []map[string]any{
			{"id": "or-1", "label": "OpenRouter 1", "api_key": "sk-or-v1-onlykey", "enabled": true},
		},
	})
	_ = os.WriteFile(filepath.Join(router.configDir, "openrouter.json"), orCfg, 0o600)
	_ = os.WriteFile(filepath.Join(router.configDir, "opencode-router.json"), []byte(`{"enable_opencode_go":false,"enable_openrouter":true}`), 0o600)
	router.chatPool = []ModelTarget{
		{Endpoint: "go", Model: "beam-contributor", Tier: 1},
		{Endpoint: "openrouter", Model: "google/gemma-4-31b-it:free", Tier: 2},
	}
	router.reloadIfStale(true)

	ts := httptest.NewServer(router.Handler())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"opencode-free-pool","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 via OpenRouter when OpenCode Go disabled, got %d", resp.StatusCode)
	}
	if goCalled {
		t.Fatalf("OpenCode Go must NOT be called when enable_opencode_go=false")
	}
	if resp.Header.Get("X-Herdr-Account") != "or-1" {
		t.Fatalf("expected X-Herdr-Account=or-1, got %q", resp.Header.Get("X-Herdr-Account"))
	}
}

func TestOpenRouterKeyScopesAndSameModelFailover(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "env-fallback")
	type hit struct{ key, model string }
	hits := make(chan hit, 12)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		key := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		hits <- hit{key, body.Model}
		if key == "shared-limited" {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer server.Close()

	r := setupTestRouter(t, server.URL, server.URL, 0)
	r.openRouterBaseURL = server.URL
	r.chatPool = []ModelTarget{{Endpoint: "openrouter", Model: "first:free"}, {Endpoint: "openrouter", Model: "second:free"}}
	file := filepath.Join(r.configDir, "openrouter.json")
	cfg := diskOpenRouterConfig{
		Keys: []diskOpenRouterKey{
			{ID: "or-1", APIKey: "shared-limited", Enabled: true},
			{ID: "or-2", APIKey: "shared-ready", Enabled: true},
		},
		OverrideKeys: []diskOpenRouterKey{
			{ID: "or-3", APIKey: "override-only", Enabled: true},
		},
	}
	proxy := httptest.NewServer(r.Handler())
	defer proxy.Close()

	reload := func(source string) {
		t.Helper()
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := http.Post(proxy.URL+"/admin/reload", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var status struct {
			Source string `json:"openrouter_source"`
		}
		if err := json.NewDecoder(res.Body).Decode(&status); err != nil || status.Source != source {
			t.Fatalf("reload did not activate %s: %s, error %v", source, status.Source, err)
		}
	}
	request := func(code int, account string) {
		t.Helper()
		res, err := http.Post(proxy.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"opencode-free-pool","messages":[{"role":"user","content":"test"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != code || res.Header.Get("X-Herdr-Account") != account {
			t.Fatalf("request returned HTTP %d on account %q, want %d on %q", res.StatusCode, res.Header.Get("X-Herdr-Account"), code, account)
		}
	}
	reload("shared")
	request(http.StatusOK, "or-2")
	cfg.OverrideEnabled = true
	reload("override")
	request(http.StatusOK, "or-3")
	cfg.OverrideKeys[0].Enabled = false
	reload("override")
	request(http.StatusServiceUnavailable, "")
	cfg.OverrideEnabled = false
	reload("shared")
	request(http.StatusOK, "or-2")

	want := []hit{
		{"shared-limited", "first:free"}, {"shared-ready", "first:free"},
		{"override-only", "first:free"}, {"shared-ready", "first:free"},
	}
	close(hits)
	var got []hit
	for h := range hits {
		got = append(got, h)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("routing attempts got %+v, want %+v", got, want)
	}
}
