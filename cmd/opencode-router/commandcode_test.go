package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"herdr-pool/internal/hindroute"
)

const commandCodePriority = `{"revision":1,"entries":[{"id":"cc","provider":"commandcode","model":"Vendor/Model:Free","effort":"high","enabled":true}]}`

func commandCodeRouter(t *testing.T, accounts, proxies string, vaults map[string]string, priority string) *Router {
	t.Helper()
	r := setupTestRouter(t, "", "", 0)
	replaceConfig(t, r.configDir, "accounts.json", fmt.Sprintf(`{"proxies":%s,"accounts":%s}`, proxies, accounts))
	for id, content := range vaults {
		dir := filepath.Join(r.dataDir, "vaults", id, ".commandcode")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if priority != "" {
		replaceConfig(t, r.configDir, hindroute.PriorityFile, priority)
	}
	return r
}

func TestCommandCodeChatUsesVaultKeyEffortAndStableSession(t *testing.T) {
	type attempt struct {
		key, model, effort, session, path          string
		hasReasoning, hasThinking, hasOutputConfig bool
	}
	var mu sync.Mutex
	var attempts []attempt
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		_, hasReasoning := body["reasoning"]
		_, hasThinking := body["thinking"]
		_, hasOutputConfig := body["output_config"]
		mu.Lock()
		attempts = append(attempts, attempt{
			key:          strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "),
			model:        fmt.Sprint(body["model"]),
			effort:       fmt.Sprint(body["reasoning_effort"]),
			session:      req.Header.Get("CommandCode-Session-Id"),
			path:         req.URL.Path,
			hasReasoning: hasReasoning, hasThinking: hasThinking, hasOutputConfig: hasOutputConfig,
		})
		mu.Unlock()
		if req.Header.Get("Authorization") == "Bearer cc-key-1" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()

	r := commandCodeRouter(t,
		`[{"id":"commandcode-1","harness":"opencode","auth_provider":"commandcode","number":1,"allow_herdr":false},
		  {"id":"commandcode-2","harness":"opencode","auth_provider":"commandcode","number":2,"allow_herdr":false}]`,
		`[]`,
		map[string]string{"commandcode-1": `{"apiKey":"cc-key-1"}`, "commandcode-2": `{"apiKey":"cc-key-2"}`},
		commandCodePriority)
	r.commandCodeBaseURL = upstream.URL + "/provider/v1"
	h := r.Handler()
	w := routeRequest(h, "/v1/chat/completions",
		`{"model":"caller-model","reasoning_effort":"low","reasoning":{"effort":"max"},"thinking":{"type":"enabled"},"output_config":{"effort":"max"},"messages":[]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("chat returned %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Herdr-Account"); got != "commandcode-2" {
		t.Errorf("failover account = %q, want commandcode-2", got)
	}
	if got := w.Header().Get("X-Herdr-Model"); got != "commandcode:Vendor/Model:Free" {
		t.Errorf("model = %q, want the raw case-sensitive ID", got)
	}
	if len(attempts) != 2 || attempts[0].key != "cc-key-1" || attempts[1].key != "cc-key-2" {
		t.Fatalf("attempts = %+v, want both vault keys in order", attempts)
	}
	for _, a := range attempts {
		if a.model != "Vendor/Model:Free" || a.effort != "high" || a.session == "" ||
			a.session != attempts[0].session || a.path != "/provider/v1/chat/completions" ||
			a.hasReasoning || a.hasThinking || a.hasOutputConfig {
			t.Errorf("unexpected upstream attempt: %+v", a)
		}
	}
	if _, rows, raw := routerStatus(t, h); rows["cc"] != "degraded" || strings.Contains(raw, "cc-key") {
		t.Errorf("status rows=%v leaked a vault key: %s", rows, raw)
	}
}

func TestCommandCodeExplicitEffortRemovesCallerOverrides(t *testing.T) {
	for _, effort := range []string{"off", "high"} {
		t.Run(effort, func(t *testing.T) {
			var got map[string]any
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				_, _ = io.WriteString(w, `{"choices":[]}`)
			}))
			defer upstream.Close()
			r := commandCodeRouter(t,
				`[{"id":"commandcode-1","harness":"opencode","auth_provider":"commandcode","number":1}]`,
				`[]`, map[string]string{"commandcode-1": `{"apiKey":"cc-key"}`},
				fmt.Sprintf(`{"revision":1,"entries":[{"id":"cc","provider":"commandcode","model":"m","effort":%q,"enabled":true}]}`, effort))
			r.commandCodeBaseURL = upstream.URL + "/provider/v1"
			w := routeRequest(r.Handler(), "/v1/chat/completions",
				`{"reasoning_effort":"low","reasoning":{"effort":"max"},"thinking":{"type":"enabled"},"output_config":{"effort":"max"}}`)
			if w.Code != http.StatusOK {
				t.Fatalf("chat returned %d: %s", w.Code, w.Body.String())
			}
			if got["reasoning_effort"] != effort {
				t.Errorf("reasoning_effort = %v, want %q", got["reasoning_effort"], effort)
			}
			for _, key := range []string{"reasoning", "thinking", "output_config"} {
				if _, ok := got[key]; ok {
					t.Errorf("caller override %q was not removed: %v", key, got)
				}
			}
		})
	}
}

func TestCommandCodeAccountReadinessFailsClosed(t *testing.T) {
	const secret = "cc-vault-secret"
	account := func(extra string) string {
		return `[{"id":"commandcode-1","harness":"opencode","auth_provider":"commandcode","number":1` + extra + `}]`
	}
	for _, tt := range []struct {
		name              string
		accounts, proxies string
		vaultID, vault    string
		priority          string
		want              string
	}{
		{"ready ignores allow_herdr", account(`,"allow_herdr":false`), `[]`, "commandcode-1", `{"apiKey":"` + secret + `"}`, commandCodePriority, "ready"},
		{"disabled row", account(""), `[]`, "commandcode-1", `{"apiKey":"` + secret + `"}`, `{"revision":1,"entries":[{"id":"cc","provider":"commandcode","model":"m","enabled":false}]}`, "disabled"},
		{"pending", account(`,"pending":true`), `[]`, "commandcode-1", `{"apiKey":"` + secret + `"}`, commandCodePriority, "no_key"},
		{"missing assigned proxy", account(`,"proxy_id":"px"`), `[]`, "commandcode-1", `{"apiKey":"` + secret + `"}`, commandCodePriority, "no_key"},
		{"invalid assigned proxy", account(`,"proxy_id":"px"`), `[{"id":"px","url":"http://127.0.0.1:8080"}]`, "commandcode-1", `{"apiKey":"` + secret + `"}`, commandCodePriority, "no_key"},
		{"noncanonical id", `[{"id":"commandcode-01","harness":"opencode","auth_provider":"commandcode","number":1}]`, `[]`, "commandcode-01", `{"apiKey":"` + secret + `"}`, commandCodePriority, "no_key"},
		{"other auth provider", `[{"id":"commandcode-1","harness":"opencode","auth_provider":"other","number":1}]`, `[]`, "commandcode-1", `{"apiKey":"` + secret + `"}`, commandCodePriority, "no_key"},
		{"auth provider case", `[{"id":"commandcode-1","harness":"opencode","auth_provider":"CommandCode","number":1}]`, `[]`, "commandcode-1", `{"apiKey":"` + secret + `"}`, commandCodePriority, "no_key"},
		{"wrong harness", `[{"id":"commandcode-1","harness":"zcode","auth_provider":"commandcode","number":1}]`, `[]`, "commandcode-1", `{"apiKey":"` + secret + `"}`, commandCodePriority, "no_key"},
		{"harness case", `[{"id":"commandcode-1","harness":"OpenCode","auth_provider":"commandcode","number":1}]`, `[]`, "commandcode-1", `{"apiKey":"` + secret + `"}`, commandCodePriority, "no_key"},
		{"provider set", `[{"id":"commandcode-1","harness":"opencode","provider":"go","auth_provider":"commandcode","number":1}]`, `[]`, "commandcode-1", `{"apiKey":"` + secret + `"}`, commandCodePriority, "no_key"},
		{"malformed key", account(""), `[]`, "commandcode-1", `{"apiKey":"` + secret + `","token":"mixed"}`, commandCodePriority, "no_key"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := commandCodeRouter(t, tt.accounts, tt.proxies, map[string]string{tt.vaultID: tt.vault}, tt.priority)
			h := r.Handler()
			_, rows, raw := routerStatus(t, h)
			if rows["cc"] != tt.want {
				t.Errorf("route status = %q, want %q", rows["cc"], tt.want)
			}
			if strings.Contains(raw, secret) {
				t.Errorf("status leaked the vault key")
			}
			if tt.want != "ready" {
				if w := routeRequest(h, "/v1/chat/completions", `{"messages":[]}`); w.Code != http.StatusServiceUnavailable {
					t.Errorf("unusable route returned %d, want 503", w.Code)
				}
			}
		})
	}
}

func TestCommandCodeUsesAssignedProxyAndExcludesGoZen(t *testing.T) {
	const proxyURL = "socks5://127.0.0.1:1080"
	var hits atomic.Int32
	r := commandCodeRouter(t,
		`[{"id":"commandcode-1","harness":"opencode","auth_provider":"commandcode","number":1,"proxy_id":"px"}]`,
		fmt.Sprintf(`[{"id":"px","url":%q}]`, proxyURL),
		map[string]string{"commandcode-1": `{"apiKey":"cc-key"}`},
		commandCodePriority)
	authDir := filepath.Join(r.dataDir, "vaults", "commandcode-1", ".local", "share", "opencode")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authDir, "auth.json"), []byte(`{"opencode-go":{"key":"go-key"},"opencode":{"key":"zen-key"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.clientsByProxy[proxyURL] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		if req.URL.String() != "https://api.commandcode.ai/provider/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer cc-key" {
			t.Errorf("unexpected proxied request: %s", req.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"choices":[]}`)),
		}, nil
	})}

	src := r.loadSources()
	if len(src.accounts) != 0 {
		t.Errorf("auth_provider account became an OpenCode Go/Zen source: %+v", src.accounts)
	}
	if len(src.commandCodeAccounts) != 1 || src.commandCodeAccounts[0].ProxyURL != proxyURL {
		t.Errorf("assigned proxy not honored: %+v", src.commandCodeAccounts)
	}
	providers := r.builtinProviders(src, true)
	if len(providers["go"].credentials) != 0 || len(providers["zen"].credentials) != 0 {
		t.Errorf("Command Code vault leaked into Go/Zen credentials")
	}
	w := routeRequest(r.Handler(), "/v1/chat/completions", `{"messages":[]}`)
	if w.Code != http.StatusOK || hits.Load() != 1 || w.Header().Get("X-Herdr-Account") != "commandcode-1" {
		t.Errorf("proxied route: HTTP %d hits=%d account=%q", w.Code, hits.Load(), w.Header().Get("X-Herdr-Account"))
	}
}

func TestCommandCodeDoesNotFollowRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetHits.Add(1) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target.URL, http.StatusFound)
	}))
	defer redirect.Close()

	r := commandCodeRouter(t,
		`[{"id":"commandcode-1","harness":"opencode","auth_provider":"commandcode","number":1}]`,
		`[]`, map[string]string{"commandcode-1": `{"apiKey":"cc-key"}`}, commandCodePriority)
	r.commandCodeBaseURL = redirect.URL + "/provider/v1"
	w := routeRequest(r.Handler(), "/v1/chat/completions", `{"messages":[]}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("redirecting upstream returned %d, want 503", w.Code)
	}
	if targetHits.Load() != 0 {
		t.Errorf("vault credential was redirected to another location")
	}
	if strings.Contains(w.Body.String(), "cc-key") {
		t.Errorf("response leaked the vault key")
	}
}

func TestCommandCodeErrorRedaction(t *testing.T) {
	const secret = "cc-secret-key"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"bad payload for %s"}}`, secret)
	}))
	defer upstream.Close()
	r := commandCodeRouter(t,
		`[{"id":"commandcode-1","harness":"opencode","auth_provider":"commandcode","number":1}]`,
		`[]`, map[string]string{"commandcode-1": `{"apiKey":"` + secret + `"}`}, commandCodePriority)
	r.commandCodeBaseURL = upstream.URL + "/provider/v1"
	w := routeRequest(r.Handler(), "/v1/chat/completions", `{"messages":[]}`)
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), secret) || !strings.Contains(w.Body.String(), "[redacted]") {
		t.Errorf("upstream error was not passed through redacted: %d %s", w.Code, w.Body.String())
	}
}

func TestCommandCodeFailoverOnServerError(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()
	r := commandCodeRouter(t,
		`[{"id":"commandcode-1","harness":"opencode","auth_provider":"commandcode","number":1}]`,
		`[]`, map[string]string{"commandcode-1": `{"apiKey":"cc-key"}`},
		`{"revision":1,"entries":[
			{"id":"first","provider":"commandcode","model":"vendor/first","enabled":true},
			{"id":"second","provider":"commandcode","model":"vendor/second","enabled":true}]}`)
	r.commandCodeBaseURL = upstream.URL + "/provider/v1"
	w := routeRequest(r.Handler(), "/v1/chat/completions", `{"messages":[]}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Model") != "commandcode:vendor/second" || hits.Load() != 2 {
		t.Errorf("server error did not fail over: HTTP %d model=%q hits=%d", w.Code, w.Header().Get("X-Herdr-Model"), hits.Load())
	}
}

func TestCommandCodeCredentialsStayOutOfLegacyAndEmbeddingRoutes(t *testing.T) {
	r := commandCodeRouter(t,
		`[{"id":"commandcode-1","harness":"opencode","auth_provider":"commandcode","number":1}]`,
		`[]`, map[string]string{"commandcode-1": `{"apiKey":"cc-key"}`}, "")
	replaceConfig(t, r.configDir, "opencode-router.json",
		`{"chat_models":["commandcode:vendor/model"],"embedding_models":["commandcode:vendor/model"]}`)
	if p := r.builtinProviders(r.loadSources(), false)[commandCodeProviderID]; p.baseURL != "" {
		t.Errorf("embedding providers resolved Command Code: %+v", p)
	}
	legacy, err := r.chatRoutes(r.loadSources(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range legacy.routes {
		if route.target.Endpoint == commandCodeProviderID {
			t.Errorf("legacy chat route used Command Code: %+v", route.target)
		}
	}
	for _, route := range r.embeddingRoutes(r.loadSources(), false).routes {
		if route.target.Endpoint == commandCodeProviderID {
			t.Errorf("embedding route used Command Code: %+v", route.target)
		}
	}
}

func TestCommandCodeIsNotAReplacementForRegisteredProvider(t *testing.T) {
	r := commandCodeRouter(t,
		`[{"id":"commandcode-1","harness":"opencode","auth_provider":"commandcode","number":1}]`,
		`[]`, map[string]string{"commandcode-1": `{"apiKey":"cc-key"}`}, commandCodePriority)
	replaceConfig(t, r.configDir, hindroute.ProvidersFile,
		`{"providers":[{"id":"commandcode","label":"Fake","base_url":"http://127.0.0.1:1","models":[{"id":"Vendor/Model:Free"}]}]}`)
	plan, err := r.chatRoutes(r.loadSources(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.routes) != 1 || plan.routes[0].provider.baseURL != r.commandCodeBaseURL ||
		len(plan.routes[0].provider.credentials) != 1 {
		t.Fatalf("registered provider replaced the built-in Command Code route: %+v", plan.routes)
	}
}
