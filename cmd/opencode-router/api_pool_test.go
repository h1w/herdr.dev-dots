package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/hindroute"
)

func TestOpenRouterSharedCooldownSkipsModelAndAppearsInStatus(t *testing.T) {
	var openRouterHits int
	or := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		openRouterHits++
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "upstream secret response")
	}))
	defer or.Close()
	var fallbackHits int
	zen := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackHits++
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer zen.Close()

	r := setupTestRouter(t, "", zen.URL, 1)
	r.openRouterBaseURL = or.URL
	replaceConfig(t, r.configDir, "openrouter.json", `{"keys":[{"id":"or-shared","api_key":"or-fixture-secret","enabled":true}]}`)
	replaceConfig(t, r.configDir, hindroute.PriorityFile, `{"revision":1,"entries":[
		{"id":"or-first","provider":"openrouter","model":"vendor/model:free","enabled":true},
		{"id":"zen-fallback","provider":"zen","model":"fallback","enabled":true}
	]}`)
	h := r.Handler()

	for i := 0; i < 2; i++ {
		w := routeRequest(h, "/v1/chat/completions", `{}`)
		if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Model") != "zen:fallback" {
			t.Fatalf("request %d failed: HTTP %d model=%q body=%s", i+1, w.Code, w.Header().Get("X-Herdr-Model"), w.Body.String())
		}
	}
	if openRouterHits != 1 || fallbackHits != 2 {
		t.Fatalf("hits openrouter=%d fallback=%d, want 1 and 2", openRouterHits, fallbackHits)
	}
	if _, ok := r.getCooldown("or-shared", ModelTarget{Endpoint: "openrouter", Model: "vendor/model:free"}); ok {
		t.Fatal("shared OpenRouter 503 also created a local cooldown")
	}
	var status struct {
		ChatPool []map[string]any `json:"chat_pool"`
	}
	statusBody := httptest.NewRecorder()
	h.ServeHTTP(statusBody, httptest.NewRequest(http.MethodGet, "/status", nil))
	if err := json.Unmarshal(statusBody.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	for _, candidate := range status.ChatPool {
		if candidate["id"] == "or-first" {
			row = candidate
		}
	}
	if row == nil || row["status"] != "cooldown" || row["shared_cooldown"] != true || !strings.Contains(row["shared_cooldown_reason"].(string), "503") {
		t.Fatalf("OpenRouter status row = %#v; response=%s", row, statusBody.Body.String())
	}
	if strings.Contains(statusBody.Body.String(), "or-fixture-secret") || strings.Contains(statusBody.Body.String(), "upstream secret") {
		t.Fatalf("status leaked upstream data: %s", statusBody.Body.String())
	}
}

func TestRegisteredProviderShared429AndLiveRecheck(t *testing.T) {
	firstCall := true
	var hitKeys []string
	var r *Router
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hitKeys = append(hitKeys, req.Header.Get("Authorization"))
		if firstCall {
			firstCall = false
			// Simulate another router observing a provider-wide pause during this request.
			_, err := (apipool.Store{DataDir: r.dataDir}).Observe("sample-api", "api-a", "vendor/model", time.Now(), http.StatusServiceUnavailable, http.Header{"Retry-After": {"600"}})
			if err != nil {
				t.Errorf("record shared test cooldown: %v", err)
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer api.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer fallback.Close()

	r = setupTestRouter(t, "", fallback.URL, 1)
	replaceConfig(t, r.configDir, hindroute.ProvidersFile, `{"providers":[{"id":"sample-api","label":"Sample","base_url":"`+api.URL+`","models":[{"id":"vendor/model"}]}]}`)
	replaceConfig(t, r.configDir, "sample-api.json", `{"keys":[
		{"id":"api-a","api_key":"api-secret-a","enabled":true},
		{"id":"api-b","api_key":"api-secret-b","enabled":true}
	]}`)
	replaceConfig(t, r.configDir, hindroute.PriorityFile, `{"revision":1,"entries":[
		{"id":"primary","provider":"sample-api","model":"vendor/model","enabled":true},
		{"id":"fallback","provider":"zen","model":"fallback","enabled":true}
	]}`)
	h := r.Handler()
	w := routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Model") != "zen:fallback" {
		t.Fatalf("blocked provider did not fall through: HTTP %d model=%q: %s", w.Code, w.Header().Get("X-Herdr-Model"), w.Body.String())
	}
	if len(hitKeys) != 1 || hitKeys[0] != "Bearer api-secret-a" {
		t.Fatalf("provider attempts = %v, want only the initial account", hitKeys)
	}
	if _, ok := r.getCooldown("api-b", ModelTarget{Endpoint: "sample-api", Model: "vendor/model"}); ok {
		t.Fatal("live shared block created a local cooldown for an unattempted account")
	}
	snap, err := (apipool.Store{DataDir: r.dataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"api-a", "api-b"} {
		block := snap.Blocked("sample-api", id, "vendor/model", time.Now())
		if block.Until.IsZero() {
			t.Fatalf("live shared block missing for %s", id)
		}
	}
}

func TestRegisteredProvider429IsAccountScopedAndShared(t *testing.T) {
	var hitKeys []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		auth := req.Header.Get("Authorization")
		hitKeys = append(hitKeys, auth)
		if auth == "Bearer api-secret-a" {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer api.Close()
	r := setupTestRouter(t, "", "", 0)
	replaceConfig(t, r.configDir, hindroute.ProvidersFile, `{"providers":[{"id":"sample-api","label":"Sample","base_url":"`+api.URL+`","models":[{"id":"vendor/model"}]}]}`)
	replaceConfig(t, r.configDir, "sample-api.json", `{"keys":[
		{"id":"api-a","api_key":"api-secret-a","enabled":true},
		{"id":"api-b","api_key":"api-secret-b","enabled":true}
	]}`)
	replaceConfig(t, r.configDir, hindroute.PriorityFile, `{"revision":1,"entries":[{"id":"primary","provider":"sample-api","model":"vendor/model","enabled":true}]}`)
	h := r.Handler()
	w := routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Account") != "api-b" {
		t.Fatalf("429 fallback returned HTTP %d account=%q: %s", w.Code, w.Header().Get("X-Herdr-Account"), w.Body.String())
	}
	if len(hitKeys) != 2 || hitKeys[0] != "Bearer api-secret-a" || hitKeys[1] != "Bearer api-secret-b" {
		t.Fatalf("provider attempts = %v, want shared-key order api-a then api-b", hitKeys)
	}
	target := ModelTarget{Endpoint: "sample-api", Model: "vendor/model"}
	if _, ok := r.getCooldown("api-a", target); ok {
		t.Fatal("persisted 429 also created a local cooldown")
	}
	snap, err := (apipool.Store{DataDir: r.dataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if block := snap.Blocked("sample-api", "api-a", "vendor/model", time.Now()); block.Status != http.StatusTooManyRequests || block.Until.Before(time.Now().Add(9*time.Minute)) {
		t.Fatalf("account 429 block = %+v", block)
	}
	if block := snap.Blocked("sample-api", "api-b", "vendor/model", time.Now()); !block.Until.IsZero() {
		t.Fatalf("account-scoped 429 blocked api-b: %+v", block)
	}
	var status struct {
		ChatPool []map[string]any `json:"chat_pool"`
	}
	statusResponse := httptest.NewRecorder()
	h.ServeHTTP(statusResponse, httptest.NewRequest(http.MethodGet, "/status", nil))
	if err := json.Unmarshal(statusResponse.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	row := status.ChatPool[0]
	if row["status"] != "degraded" || row["shared_cooldown"] != true || row["shared_cooldown_provider_wide"] != false || row["shared_cooldown_reason"] != "provider rate limit (429)" {
		t.Fatalf("scoped 429 status row = %#v", row)
	}
	if strings.Contains(statusResponse.Body.String(), "api-secret") {
		t.Fatalf("status leaked API credentials: %s", statusResponse.Body.String())
	}
}

func TestInvalidSharedAPIStateFailsClosedAndStatusReportsIt(t *testing.T) {
	var hits int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer api.Close()
	r := setupTestRouter(t, "", "", 0)
	replaceConfig(t, r.configDir, hindroute.ProvidersFile, `{"providers":[{"id":"sample-api","label":"Sample","base_url":"`+api.URL+`","models":[{"id":"vendor/model"}]}]}`)
	replaceConfig(t, r.configDir, "sample-api.json", `{"keys":[{"id":"api-a","api_key":"api-secret-a","enabled":true}]}`)
	replaceConfig(t, r.configDir, hindroute.PriorityFile, `{"revision":1,"entries":[{"id":"primary","provider":"sample-api","model":"vendor/model","enabled":true}]}`)
	quotaDir := filepath.Join(r.dataDir, "quotas")
	if err := os.MkdirAll(quotaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(quotaDir, "openai-compatible.json"), []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := r.Handler()
	if w := routeRequest(h, "/v1/chat/completions", `{}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("invalid state request returned HTTP %d: %s", w.Code, w.Body.String())
	}
	if hits != 0 {
		t.Fatalf("invalid state reached upstream %d times", hits)
	}
	var status struct {
		ChatPool []map[string]any `json:"chat_pool"`
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.ChatPool) != 1 || status.ChatPool[0]["shared_cooldown_unavailable"] != true || status.ChatPool[0]["status"] != "cooldown_unavailable" {
		t.Fatalf("invalid state status = %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "not-json") || strings.Contains(w.Body.String(), "api-secret-a") {
		t.Fatalf("status leaked state or credentials: %s", w.Body.String())
	}
}

func TestFailedSharedObserveFallsBackToLocalCooldown(t *testing.T) {
	var r *Router
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		quotaDir := filepath.Join(r.dataDir, "quotas")
		if err := os.MkdirAll(quotaDir, 0o700); err != nil {
			t.Errorf("create quota directory: %v", err)
		}
		if err := os.Mkdir(filepath.Join(quotaDir, "openai-compatible.json"), 0o700); err != nil {
			t.Errorf("block shared store write: %v", err)
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer api.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer fallback.Close()
	r = setupTestRouter(t, "", fallback.URL, 1)
	replaceConfig(t, r.configDir, hindroute.ProvidersFile, `{"providers":[{"id":"sample-api","label":"Sample","base_url":"`+api.URL+`","models":[{"id":"vendor/model"}]}]}`)
	replaceConfig(t, r.configDir, "sample-api.json", `{"keys":[{"id":"api-a","api_key":"api-secret-a","enabled":true}]}`)
	replaceConfig(t, r.configDir, hindroute.PriorityFile, `{"revision":1,"entries":[
		{"id":"primary","provider":"sample-api","model":"vendor/model","enabled":true},
		{"id":"fallback","provider":"zen","model":"fallback","enabled":true}
	]}`)
	w := routeRequest(r.Handler(), "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Model") != "zen:fallback" {
		t.Fatalf("write-error fallback returned HTTP %d model=%q: %s", w.Code, w.Header().Get("X-Herdr-Model"), w.Body.String())
	}
	if _, ok := r.getCooldown("api-a", ModelTarget{Endpoint: "sample-api", Model: "vendor/model"}); !ok {
		t.Fatal("failed shared write did not retain a local cooldown")
	}
}

func TestSharedCooldownIntegrationKeepsNoDataDirBehavior(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer api.Close()
	r := setupTestRouter(t, "", "", 0)
	r.dataDir = ""
	replaceConfig(t, r.configDir, hindroute.ProvidersFile, `{"providers":[{"id":"sample-api","label":"Sample","base_url":"`+api.URL+`","models":[{"id":"vendor/model"}]}]}`)
	replaceConfig(t, r.configDir, "sample-api.json", `{"keys":[{"id":"api-a","api_key":"api-secret-a","enabled":true}]}`)
	replaceConfig(t, r.configDir, hindroute.PriorityFile, `{"revision":1,"entries":[{"id":"primary","provider":"sample-api","model":"vendor/model","enabled":true}]}`)
	if w := routeRequest(r.Handler(), "/v1/chat/completions", `{}`); w.Code != http.StatusOK {
		t.Fatalf("empty dataDir changed routing: HTTP %d: %s", w.Code, w.Body.String())
	}
}

func TestSharedAPIKeyWithUnresolvedConfiguredProxyIsNotUsed(t *testing.T) {
	r := setupTestRouter(t, "", "", 0)
	replaceConfig(t, r.configDir, "sample-api.json", `{"keys":[{"id":"api-a","api_key":"api-secret","enabled":true,"proxy_id":"missing-proxy"}]}`)
	accounts, _ := r.loadAPIKeys("sample-api", map[string]proxyConfig{})
	if len(accounts) != 0 {
		t.Fatalf("keys with an unresolved configured proxy must be skipped, got %+v", accounts)
	}
	if _, err := os.Stat(filepath.Join(r.configDir, "sample-api.json")); err != nil {
		t.Fatal(err)
	}
}

func TestSharedCooldownSourceScopeIsHindsightChatSharedKeysOnly(t *testing.T) {
	t.Run("shared Hindsight OpenRouter", func(t *testing.T) {
		r := setupTestRouter(t, "", "", 0)
		replaceConfig(t, r.configDir, "openrouter.json", `{"keys":[{"id":"or-shared","api_key":"shared-secret","enabled":true}]}`)
		replaceConfig(t, r.configDir, hindroute.PriorityFile, `{"revision":1,"entries":[{"id":"or","provider":"openrouter","model":"vendor/model:free","enabled":true}]}`)
		plan, err := r.chatRoutes(r.loadSources(), false)
		if err != nil || len(plan.routes) != 1 || !plan.routes[0].provider.sharedAPIKeys {
			t.Fatalf("shared Hindsight route = %+v, error %v", plan, err)
		}
		if embedded := r.embeddingRoutes(r.loadSources(), false); len(embedded.routes) == 0 {
			t.Fatal("expected default embedding routes")
		} else {
			for _, route := range embedded.routes {
				if route.provider.sharedAPIKeys {
					t.Fatalf("embedding route opted into shared API cooldowns: %+v", route)
				}
			}
		}
	})

	t.Run("OpenRouter override", func(t *testing.T) {
		r := setupTestRouter(t, "", "", 0)
		replaceConfig(t, r.configDir, "openrouter.json", `{"override_enabled":true,"override_keys":[{"id":"or-override","api_key":"override-secret","enabled":true}]}`)
		replaceConfig(t, r.configDir, hindroute.PriorityFile, `{"revision":1,"entries":[{"id":"or","provider":"openrouter","model":"vendor/model:free","enabled":true}]}`)
		plan, err := r.chatRoutes(r.loadSources(), false)
		if err != nil || len(plan.routes) != 1 || plan.routes[0].provider.sharedAPIKeys {
			t.Fatalf("override route = %+v, error %v", plan, err)
		}
	})

	t.Run("OpenRouter environment key", func(t *testing.T) {
		r := setupTestRouter(t, "", "", 0)
		t.Setenv("OPENROUTER_API_KEY", "env-secret")
		replaceConfig(t, r.configDir, hindroute.PriorityFile, `{"revision":1,"entries":[{"id":"or","provider":"openrouter","model":"vendor/model:free","enabled":true}]}`)
		plan, err := r.chatRoutes(r.loadSources(), false)
		if err != nil || len(plan.routes) != 1 || plan.routes[0].provider.sharedAPIKeys {
			t.Fatalf("environment-key route = %+v, error %v", plan, err)
		}
	})

	t.Run("legacy model environment with shared credential", func(t *testing.T) {
		r := setupTestRouter(t, "", "", 0)
		replaceConfig(t, r.configDir, "openrouter.json", `{"keys":[{"id":"or-shared","api_key":"shared-secret","enabled":true}]}`)
		replaceConfig(t, r.configDir, "opencode-router.json", `{}`)
		t.Setenv("OPENCODE_ROUTER_MODELS", "openrouter:vendor/model:free")
		plan, err := r.chatRoutes(r.loadSources(), false)
		if err != nil || len(plan.routes) != 1 || !plan.routes[0].provider.sharedAPIKeys || !plan.retryCooling {
			t.Fatalf("legacy route = %+v, error %v", plan, err)
		}
	})

	t.Run("legacy cooldown retry does not bypass shared block", func(t *testing.T) {
		var hits int
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits++
			_, _ = io.WriteString(w, `{"choices":[]}`)
		}))
		defer api.Close()
		r := setupTestRouter(t, "", "", 0)
		r.openRouterBaseURL = api.URL
		replaceConfig(t, r.configDir, "openrouter.json", `{"keys":[{"id":"or-shared","api_key":"shared-secret","enabled":true}]}`)
		replaceConfig(t, r.configDir, "opencode-router.json", `{}`)
		t.Setenv("OPENCODE_ROUTER_MODELS", "openrouter:vendor/model:free")
		if _, err := (apipool.Store{DataDir: r.dataDir}).Observe("openrouter", "or-shared", "vendor/model:free", time.Now(), http.StatusServiceUnavailable, nil); err != nil {
			t.Fatal(err)
		}
		w := routeRequest(r.Handler(), "/v1/chat/completions", `{}`)
		if w.Code != http.StatusServiceUnavailable || hits != 0 {
			t.Fatalf("legacy retry bypassed shared block: HTTP %d upstream hits=%d body=%s", w.Code, hits, w.Body.String())
		}
	})
}
