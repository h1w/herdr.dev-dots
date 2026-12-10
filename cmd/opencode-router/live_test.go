package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"herdr-pool/internal/hindroute"
)

func replaceConfig(t *testing.T, dir, file, data string) {
	t.Helper()
	tmp, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp.Name())
	_, err = io.WriteString(tmp, data)
	closeErr := tmp.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("write %s: %v, close: %v", file, err, closeErr)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, file)); err != nil {
		t.Fatal(err)
	}
}

func routeRequest(h http.Handler, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return w
}

func routerStatus(t *testing.T, h http.Handler) (int64, map[string]string, string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	var status struct {
		Revision int64                         `json:"model_priority_revision"`
		ChatPool []struct{ ID, Status string } `json:"chat_pool"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, e := range status.ChatPool {
		rows[e.ID] = e.Status
	}
	return status.Revision, rows, w.Body.String()
}

func TestLivePrioritySnapshotsCredentialsAndFallback(t *testing.T) {
	entered, resume := make(chan struct{}), make(chan struct{})
	var released bool
	release := func() {
		if !released {
			close(resume)
			released = true
		}
	}
	var primaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if primaryHits.Add(1) == 1 {
			close(entered)
			<-resume
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer primary.Close()
	defer release()
	type attempt struct{ auth, model string }
	fallbackHits := make(chan attempt, 4)
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		fallbackHits <- attempt{req.Header.Get("Authorization"), body.Model}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer fallback.Close()

	r := setupTestRouter(t, primary.URL, fallback.URL, 1)
	h := r.Handler()
	replaceConfig(t, r.configDir, "opencode-router.json", `{"enable_opencode_go":false,"enable_opencode_zen":false}`)
	replaceConfig(t, r.configDir, "hindsight-model-priority.json", `{"revision":7,"entries":[
		{"id":"first","provider":"go","model":"blocking","enabled":true},
		{"id":"second","provider":"zen","model":"old-fallback","enabled":true}
	]}`)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- routeRequest(h, "/v1/chat/completions", `{"messages":[]}`) }()
	select {
	case <-entered:
	case w := <-done:
		t.Fatalf("primary was not tried: %d %s", w.Code, w.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("primary did not receive request")
	}

	authDir := filepath.Join(r.dataDir, "vaults", "opencode-1", ".local", "share", "opencode")
	replaceConfig(t, authDir, "auth.json", `{"opencode":{"key":"new-zen-key"}}`)
	replaceConfig(t, r.configDir, "hindsight-model-priority.json", `{"revision":8,"entries":[
		{"id":"second","provider":"zen","model":"new-first","enabled":true},
		{"id":"first","provider":"go","model":"blocking","enabled":false}
	]}`)

	w := routeRequest(h, "/v1/chat/completions", `{"messages":[]}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Model") != "zen:new-first" {
		t.Errorf("new request did not use new revision: %d %s", w.Code, w.Body.String())
	}
	if revision, rows, raw := routerStatus(t, h); revision != 8 || rows["first"] != "disabled" || rows["second"] != "ready" || strings.Contains(raw, "new-zen-key") {
		t.Errorf("unexpected status revision=%d routes=%v", revision, rows)
	}
	release()
	select {
	case w = <-done:
		if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Model") != "zen:old-fallback" {
			t.Errorf("in-flight request did not keep its original fallback: %d %s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not finish")
	}
	close(fallbackHits)
	var hits []attempt
	for a := range fallbackHits {
		hits = append(hits, a)
	}
	want := []attempt{{"Bearer new-zen-key", "new-first"}, {"Bearer key-opencode-1", "old-fallback"}}
	if !reflect.DeepEqual(hits, want) {
		t.Errorf("fallback hits got %#v, want %#v", hits, want)
	}
}

func TestPriorityDisableAllAndKeepEmbeddingsSeparate(t *testing.T) {
	var hits atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		if req.URL.Path != "/embeddings" {
			t.Errorf("unexpected upstream path %s", req.URL.Path)
		}
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer api.Close()
	r := setupTestRouter(t, api.URL, api.URL, 1)
	h := r.Handler()
	replaceConfig(t, r.configDir, "hindsight-model-priority.json", `{"revision":1,"entries":[
		{"id":"off","provider":"go","model":"model-best","enabled":false},
		{"id":"missing","provider":"unknown","model":"model-best","enabled":true},
		{"id":"no-key","provider":"openrouter","model":"model-best","enabled":true}
	]}`)
	t.Setenv("OPENROUTER_API_KEY", "")
	if w := routeRequest(h, "/v1/chat/completions", `{}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("disabled, unknown and offline routes returned %d, want 503", w.Code)
	}
	if rev, rows, _ := routerStatus(t, h); rev != 1 || !reflect.DeepEqual(rows, map[string]string{"off": "disabled", "missing": "unknown_provider", "no-key": "no_key"}) {
		t.Errorf("revision %d, routes %v", rev, rows)
	}
	replaceConfig(t, r.configDir, "hindsight-model-priority.json", `{"revision":2,"entries":[]}`)
	if w := routeRequest(h, "/v1/chat/completions", `{}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("explicit empty policy returned %d, want 503", w.Code)
	}
	if w := routeRequest(h, "/v1/embeddings", `{"input":"hi"}`); w.Code != http.StatusOK {
		t.Errorf("embeddings returned %d: %s", w.Code, w.Body.String())
	}
	replaceConfig(t, r.configDir, "opencode-router.json", `{"enable_opencode_go":false}`)
	if w := routeRequest(h, "/v1/embeddings", `{"input":"hi"}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("embeddings ignored legacy Go gate: %d", w.Code)
	}
	if hits.Load() != 1 {
		t.Errorf("upstream calls = %d, want one embedding", hits.Load())
	}
}

func TestPriorityReasoningFormats(t *testing.T) {
	for _, tt := range []struct {
		name, provider, format, effort, top, nested string
	}{
		{"go", "go", "", "high", "high", "caller-nested"},
		{"zen", "zen", "", "low", "low", "caller-nested"},
		{"openrouter", "openrouter", "", "medium", "caller-top", "medium"},
		{"registered-openai", "custom", "openai", "low", "low", "caller-nested"},
		{"registered-openrouter", "custom", "openrouter", "high", "caller-top", "high"},
		{"default", "openrouter", "", "Default", "caller-top", "caller-nested"},
		{"unsupported", "custom", "none", "high", "caller-top", "caller-nested"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body struct {
					Model     string
					Top       string `json:"reasoning_effort"`
					Reasoning struct {
						Effort  string
						Exclude bool
						Budget  int
					}
					Temperature float64
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body.Model != "example-model" || body.Top != tt.top || body.Reasoning.Effort != tt.nested ||
					!body.Reasoning.Exclude || body.Reasoning.Budget != 123 || body.Temperature != 0.7 {
					t.Errorf("unexpected upstream payload: %+v", body)
				}
				if tt.provider == "custom" && (req.URL.Path != "/custom/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer shared-custom-key" || req.Header.Get("X-Title") != "" || req.Header.Get("x-opencode-session") != "") {
					t.Errorf("unexpected custom provider request: path=%s", req.URL.Path)
				}
				_, _ = io.WriteString(w, `{"choices":[]}`)
			}))
			defer api.Close()
			r := setupTestRouter(t, api.URL, api.URL, 1)
			r.openRouterBaseURL = api.URL
			replaceConfig(t, r.configDir, "openrouter.json", `{"keys":[{"id":"or-1","api_key":"test-or-key","enabled":true}]}`)
			replaceConfig(t, r.configDir, "custom.json", `{"keys":[{"id":"disabled","api_key":"disabled-key"},{"id":"custom-1","api_key":"shared-custom-key","enabled":true}],"override_enabled":true,"override_keys":[{"id":"override","api_key":"override-key","enabled":true}]}`)
			replaceConfig(t, r.configDir, "hindsight-api-providers.json", fmt.Sprintf(`{"providers":[{"id":"custom","label":"Custom","base_url":%q,"reasoning_format":%q,"models":[{"id":"example-model","reasoning_levels":["low","high"]}]}]}`, api.URL+"/custom/v1/", tt.format))
			replaceConfig(t, r.configDir, "hindsight-model-priority.json", fmt.Sprintf(`{"revision":1,"entries":[{"id":"route","provider":%q,"model":"example-model","effort":%q,"enabled":true}]}`, tt.provider, tt.effort))

			w := routeRequest(r.Handler(), "/v1/chat/completions", `{"reasoning_effort":"caller-top","reasoning":{"effort":"caller-nested","exclude":true,"budget":123},"temperature":0.7}`)
			if w.Code != http.StatusOK {
				t.Fatalf("chat returned %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestPriorityFallsBackOnNetworkAnd429ThenSkipsAllCooling(t *testing.T) {
	var disconnects, rateLimits atomic.Int32
	goAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		disconnects.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer goAPI.Close()
	zenAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rateLimits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer zenAPI.Close()
	orAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer orAPI.Close()

	r := setupTestRouter(t, goAPI.URL, zenAPI.URL, 1)
	r.openRouterBaseURL = orAPI.URL
	replaceConfig(t, r.configDir, "openrouter.json", `{"keys":[{"id":"or-1","api_key":"test-or-key","enabled":true}]}`)
	const failing = `{"id":"first","provider":"go","model":"offline","enabled":true},
		{"id":"second","provider":"zen","model":"rate-limited","enabled":true}`
	replaceConfig(t, r.configDir, "hindsight-model-priority.json", `{"revision":1,"entries":[`+failing+`,
		{"id":"third","provider":"openrouter","model":"last","enabled":true}
	]}`)
	h := r.Handler()
	if w := routeRequest(h, "/v1/chat/completions", `{}`); w.Code != http.StatusOK || w.Header().Get("X-Herdr-Model") != "openrouter:last" {
		t.Fatalf("expected fallback after network and 429 failures: HTTP %d %s", w.Code, w.Body.String())
	}
	replaceConfig(t, r.configDir, "hindsight-model-priority.json", `{"revision":2,"entries":[`+failing+`]}`)
	if w := routeRequest(h, "/v1/chat/completions", `{}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("all routes cooling returned %d, want 503", w.Code)
	}
	if rev, rows, _ := routerStatus(t, h); rev != 2 || rows["first"] != "cooldown" || rows["second"] != "cooldown" {
		t.Errorf("revision %d, routes %v", rev, rows)
	}
	if disconnects.Load() != 1 || rateLimits.Load() != 1 {
		t.Errorf("cooling routes retried: go=%d zen=%d", disconnects.Load(), rateLimits.Load())
	}
}

func TestLegacyChatRetainsLastResortCooldownRetry(t *testing.T) {
	var hits atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer api.Close()
	r := setupTestRouter(t, api.URL, api.URL, 1)
	replaceConfig(t, r.configDir, "opencode-router.json", `{"chat_models":["go:only"]}`)
	h := r.Handler()
	for _, want := range []int{http.StatusServiceUnavailable, http.StatusOK} {
		if w := routeRequest(h, "/v1/chat/completions", `{}`); w.Code != want {
			t.Errorf("legacy chat returned HTTP %d, want %d", w.Code, want)
		}
	}
}

func TestMalformedPriorityDoesNotAcknowledgeOrUseLegacy(t *testing.T) {
	var hits atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer api.Close()
	r := setupTestRouter(t, api.URL, api.URL, 1)
	replaceConfig(t, r.configDir, "hindsight-model-priority.json", `{"revision":3,"entries":null}`)
	h := r.Handler()
	if w := routeRequest(h, "/v1/chat/completions", `{}`); w.Code != http.StatusServiceUnavailable || hits.Load() != 0 {
		t.Errorf("malformed priority fell back to legacy: HTTP %d, upstream calls %d", w.Code, hits.Load())
	}
	if rev, rows, raw := routerStatus(t, h); rev != 0 || len(rows) != 0 || !strings.Contains(raw, "model_priority_error") {
		t.Errorf("unexpected status for invalid priority: %s", raw)
	}
}

func TestLegacyDefaultsAndEnvironmentOrder(t *testing.T) {
	t.Setenv("OPENCODE_ROUTER_MODELS", "")
	r := NewRouter(t.TempDir(), t.TempDir(), false)
	chat, err := r.chatRoutes(r.loadSources(), false)
	if err != nil || len(chat.routes) != 19 || chat.revision != 0 {
		t.Fatalf("legacy defaults: %d routes at revision %d, error %v", len(chat.routes), chat.revision, err)
	}
	for i, want := range map[int]string{
		0: "go:beam-contributor", 3: "zen:deepseek-v4.1-flash-free", 11: "openrouter:nvidia/nemotron-3.5-super-vl:free",
	} {
		if key := chat.routes[i].target.Key(); key != want {
			t.Errorf("legacy route %d got %q, want %q", i, key, want)
		}
	}
	t.Setenv("OPENCODE_ROUTER_MODELS", "or:custom:free, zen:another")
	replaceConfig(t, r.configDir, "opencode-router.json", `{"enable_openrouter":false}`)
	chat, err = r.chatRoutes(r.loadSources(), false)
	if err != nil || len(chat.routes) != 2 {
		t.Fatalf("legacy env models: %d routes, error %v", len(chat.routes), err)
	}
	first, second := chat.routes[0].target, chat.routes[1].target
	if first.Enabled || first.Key() != "openrouter:custom:free" || !second.Enabled || second.Key() != "zen:another" {
		t.Errorf("legacy env model order and gates: %+v %+v", first, second)
	}
}

func TestRegisteredProviderRotatesSharedKeysAndUsesTheirProxies(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	const proxiedKey = "test-proxied-key"
	const directKey = "test-direct-key"
	var proxyHits, directHits atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		directHits.Add(1)
		if req.Header.Get("Authorization") != "Bearer "+directKey {
			t.Error("direct request did not carry its shared key")
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer api.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.String() != api.URL+"/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer "+proxiedKey {
			t.Error("proxied request has wrong destination or key")
		}
		if proxyHits.Add(1) == 2 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"bad payload for key %s"}}`, proxiedKey)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer proxy.Close()

	r := setupTestRouter(t, "", "", 0)
	replaceConfig(t, r.configDir, "accounts.json", fmt.Sprintf(`{"proxies":[{"id":"px","url":%q}]}`, proxy.URL))
	replaceConfig(t, r.configDir, "hindsight-api-providers.json", fmt.Sprintf(`{"providers":[{"id":"other","label":"Other","base_url":%q,"models":[{"id":"target"}]}]}`, api.URL+"/v1"))
	replaceConfig(t, r.configDir, "other.json", fmt.Sprintf(`{"keys":[
		{"id":"direct-disabled","api_key":"disabled","enabled":false},
		{"id":"proxied","api_key":%q,"enabled":true,"proxy_id":"px"},
		{"id":"direct","api_key":%q,"enabled":true}
	],"override_enabled":true,"override_keys":[{"id":"override","api_key":"override","enabled":true}]}`, proxiedKey, directKey))
	replaceConfig(t, r.configDir, "hindsight-model-priority.json", `{"revision":1,"entries":[{"id":"route","provider":"other","model":"target","enabled":true}]}`)
	h := r.Handler()
	for _, account := range []string{"proxied", "direct"} {
		if w := routeRequest(h, "/v1/chat/completions", `{}`); w.Code != http.StatusOK || w.Header().Get("X-Herdr-Account") != account {
			t.Fatalf("wanted account %s: got HTTP %d on %q", account, w.Code, w.Header().Get("X-Herdr-Account"))
		}
	}
	w := routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), proxiedKey) || !strings.Contains(w.Body.String(), "[redacted]") {
		t.Errorf("upstream 400 was not passed through with the key redacted")
	}
	if _, _, status := routerStatus(t, h); strings.Contains(status, proxiedKey) || strings.Contains(status, directKey) {
		t.Errorf("status contains an upstream key")
	}
	if proxyHits.Load() != 2 || directHits.Load() != 1 {
		t.Errorf("upstream hits: proxy=%d direct=%d", proxyHits.Load(), directHits.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestGoogleStudioPriorityUsesGeminiChatAndOnlyHindsightKeys(t *testing.T) {
	r := setupTestRouter(t, "", "", 0)
	const proxyURL = "socks5h://localhost:9000"
	replaceConfig(t, r.configDir, "accounts.json", fmt.Sprintf(`{"proxies":[{"id":"proxy-1","url":%q}]}`, proxyURL))
	replaceConfig(t, r.configDir, hindroute.ProvidersFile, "broken optional manifest")
	replaceConfig(t, r.configDir, hindroute.GoogleAIStudioID+".json", `{"keys":[
	 {"id":"gai-1","api_key":"worker-fixture","enabled":false,"allow_herdr":true},
	 {"id":"gai-2","api_key":"hindsight-fixture","enabled":true,"proxy_id":"proxy-1"}
	]}`)
	replaceConfig(t, r.configDir, hindroute.PriorityFile, `{"revision":7,"entries":[
	 {"id":"gemini","provider":"google-ai-studio","model":"gemini-text","enabled":true}
	]}`)
	r.clientsByProxy[proxyURL] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions" ||
			req.Header.Get("Authorization") != "Bearer hindsight-fixture" {
			t.Errorf("unexpected Gemini target: %s", req.URL)
		}
		var body struct{ Model string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Model != "gemini-text" {
			t.Errorf("wrong Gemini model: %+v, %v", body, err)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"choices":[]}`))}, nil
	})}
	h := r.Handler()
	w := routeRequest(h, "/v1/chat/completions", `{"model":"router"}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Account") != "gai-2" {
		t.Fatalf("Google route failed: HTTP %d: %s", w.Code, w.Body)
	}
	if revision, rows, status := routerStatus(t, h); revision != 7 || rows["gemini"] == "" || strings.Contains(status, "-fixture") {
		t.Fatalf("unexpected status revision=%d rows=%+v", revision, rows)
	}
}
