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

const zcodePriority = `{"revision":1,"entries":[{"id":"zc","provider":"zcode","model":"GLM-5.4","effort":"high","enabled":true}]}`

func writeZcodeVault(t *testing.T, r *Router, id, rel, content string) {
	t.Helper()
	full := filepath.Join(r.dataDir, "vaults", id, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func zcodeRouter(t *testing.T, accounts, proxies string, vaults map[string]string, priority string) *Router {
	t.Helper()
	r := setupTestRouter(t, "", "", 0)
	replaceConfig(t, r.configDir, "accounts.json", fmt.Sprintf(`{"proxies":%s,"accounts":%s}`, proxies, accounts))
	for id, content := range vaults {
		writeZcodeVault(t, r, id, ".zcode/cli/config.json", content)
	}
	if priority != "" {
		replaceConfig(t, r.configDir, hindroute.PriorityFile, priority)
	}
	return r
}

type zcodeAttempt struct {
	key, model, effort, path string
	thinking                 map[string]any
	hasReasoning, hasOutput  bool
}

func TestZcodeChatUsesVaultKeyEffortAndFailover(t *testing.T) {
	var mu sync.Mutex
	var attempts []zcodeAttempt
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		thinking, _ := body["thinking"].(map[string]any)
		_, hasReasoning := body["reasoning"]
		_, hasOutput := body["output_config"]
		mu.Lock()
		attempts = append(attempts, zcodeAttempt{
			key:          strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "),
			model:        fmt.Sprint(body["model"]),
			effort:       fmt.Sprint(body["reasoning_effort"]),
			path:         req.URL.Path,
			thinking:     thinking,
			hasReasoning: hasReasoning, hasOutput: hasOutput,
		})
		mu.Unlock()
		if req.Header.Get("Authorization") == "Bearer zcode-key-1" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()
	t.Setenv("ZCODE_BASE_URL", upstream.URL+"/v1/")

	// List number 2 first so loadSources sorting by Number is exercised.
	r := zcodeRouter(t,
		`[{"id":"zcode-2","harness":"zcode","number":2,"allow_herdr":false},
		  {"id":"zcode-1","harness":"zcode","number":1,"allow_herdr":false}]`,
		`[]`,
		map[string]string{
			"zcode-1": `{"provider":{"zai":{"options":{"baseURL":"https://api.z.ai/api/anthropic","apiKey":"zcode-key-1"}}}}`,
			"zcode-2": `{"provider":{"bigmodel":{"options":{"apiKey":"zcode-key-2"}}}}`,
		},
		zcodePriority)
	h := r.Handler()
	w := routeRequest(h, "/v1/chat/completions",
		`{"model":"caller-model","reasoning_effort":"low","reasoning":{"effort":"max"},"output_config":{"effort":"max"},"thinking":{"type":"enabled"},"messages":[]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("chat returned %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Herdr-Account"); got != "zcode-2" {
		t.Errorf("failover account = %q, want zcode-2", got)
	}
	if got := w.Header().Get("X-Herdr-Model"); got != "zcode:GLM-5.4" {
		t.Errorf("model = %q, want zcode:GLM-5.4", got)
	}
	if len(attempts) != 2 || attempts[0].key != "zcode-key-1" || attempts[1].key != "zcode-key-2" {
		t.Fatalf("attempts = %+v, want both vault keys in order", attempts)
	}
	for _, a := range attempts {
		if a.model != "GLM-5.4" || a.effort != "high" || a.path != "/v1/chat/completions" ||
			a.thinking["type"] != "enabled" || a.hasReasoning || a.hasOutput {
			t.Errorf("unexpected upstream attempt: %+v", a)
		}
	}
	if _, rows, raw := routerStatus(t, h); rows["zc"] != "degraded" || strings.Contains(raw, "zcode-key") {
		t.Errorf("status rows=%v leaked a vault key: %s", rows, raw)
	}
}

func TestZcodeUsesDefaultGlobalAndBigModelBases(t *testing.T) {
	t.Setenv("ZCODE_BASE_URL", "")
	r := zcodeRouter(t,
		`[{"id":"zcode-1","harness":"zcode","number":1},
		  {"id":"zcode-2","harness":"zcode","number":2}]`,
		`[]`,
		map[string]string{
			"zcode-1": `{"provider":{"zai":{"options":{"apiKey":"zai-key"}}}}`,
			"zcode-2": `{"provider":{"bigmodel":{"options":{"apiKey":"bigmodel-key"}}}}`,
		},
		zcodePriority)
	src := r.loadSources()
	if len(src.zcodeAccounts) != 2 || src.zcodeAccounts[0].BaseURL != hindroute.DefaultZcodeChatBaseURL ||
		src.zcodeAccounts[1].BaseURL != hindroute.DefaultBigModelChatBaseURL {
		t.Fatalf("unexpected zcode accounts: %+v", src.zcodeAccounts)
	}
	provider := r.builtinProviders(src, true)[hindroute.ZcodeProvider]
	if provider.baseURL != hindroute.DefaultZcodeChatBaseURL || provider.reasoningFormat != "zcode" ||
		len(provider.credentials) != 2 {
		t.Fatalf("unexpected zcode provider: %+v", provider)
	}
	if provider.credentials[0].BaseURL != hindroute.DefaultZcodeChatBaseURL ||
		provider.credentials[1].BaseURL != hindroute.DefaultBigModelChatBaseURL {
		t.Fatalf("per-credential BaseURL was not preserved: %+v", provider.credentials)
	}
	if _, ok := r.builtinProviders(src, false)[hindroute.ZcodeProvider]; ok {
		t.Fatal("ZCode provider was registered for embeddings")
	}
}

func TestZcodePerCredentialBaseURLRouting(t *testing.T) {
	var gotPath, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotPath = req.URL.Path
		gotAuth = req.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer upstream.Close()
	t.Setenv("ZCODE_BASE_URL", "")
	r := zcodeRouter(t,
		`[{"id":"zcode-1","harness":"zcode","number":1}]`,
		`[]`,
		map[string]string{
			"zcode-1": fmt.Sprintf(`{"provider":{"zai":{"options":{"apiKey":"custom-key","baseURL":%q}}}}`, upstream.URL+"/custom/v1/"),
		},
		`{"revision":1,"entries":[{"id":"zc","provider":"zcode","model":"GLM-5.3","enabled":true}]}`)
	w := routeRequest(r.Handler(), "/v1/chat/completions", `{"messages":[]}`)
	if w.Code != http.StatusOK || gotPath != "/custom/v1/chat/completions" || gotAuth != "Bearer custom-key" {
		t.Fatalf("per-credential route: HTTP %d path=%q auth=%q body=%s", w.Code, gotPath, gotAuth, w.Body.String())
	}
}

func TestZcodeExplicitEffortShapes(t *testing.T) {
	for _, effort := range []string{"low", "high", "max", "off", "disabled"} {
		t.Run(effort, func(t *testing.T) {
			var got map[string]any
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				_, _ = io.WriteString(w, `{"choices":[]}`)
			}))
			defer upstream.Close()
			t.Setenv("ZCODE_BASE_URL", upstream.URL)
			r := zcodeRouter(t,
				`[{"id":"zcode-1","harness":"zcode","number":1}]`,
				`[]`, map[string]string{"zcode-1": `{"api_key":"zcode-key"}`},
				fmt.Sprintf(`{"revision":1,"entries":[{"id":"zc","provider":"zcode","model":"GLM-5.4","effort":%q,"enabled":true}]}`, effort))
			w := routeRequest(r.Handler(), "/v1/chat/completions",
				`{"reasoning_effort":"low","reasoning":{"effort":"max"},"thinking":{"type":"enabled"},"output_config":{"effort":"max"},"messages":[]}`)
			if w.Code != http.StatusOK {
				t.Fatalf("chat returned %d: %s", w.Code, w.Body.String())
			}
			for _, key := range []string{"reasoning", "output_config"} {
				if _, ok := got[key]; ok {
					t.Errorf("conflicting key %q was not removed: %v", key, got)
				}
			}
			thinking, _ := got["thinking"].(map[string]any)
			if effort == "off" || effort == "disabled" {
				if thinking["type"] != "disabled" {
					t.Errorf("thinking = %v, want disabled", thinking)
				}
				if _, ok := got["reasoning_effort"]; ok {
					t.Errorf("disabled effort still sent reasoning_effort: %v", got)
				}
			} else {
				if thinking["type"] != "enabled" || got["reasoning_effort"] != effort {
					t.Errorf("thinking=%v reasoning_effort=%v, want enabled %q", thinking, got["reasoning_effort"], effort)
				}
			}
		})
	}
}

func TestZcodeAccountReadinessFailsClosed(t *testing.T) {
	const secret = "zcode-vault-secret"
	account := func(extra string) string {
		return `[{"id":"zcode-1","harness":"zcode","number":1` + extra + `}]`
	}
	for _, tt := range []struct {
		name              string
		accounts, proxies string
		vaultID, vault    string
		priority          string
		want              string
	}{
		{"ready ignores allow_herdr", account(`,"allow_herdr":false`), `[]`, "zcode-1", `{"api_key":"` + secret + `"}`, zcodePriority, "ready"},
		{"disabled row", account(""), `[]`, "zcode-1", `{"api_key":"` + secret + `"}`, `{"revision":1,"entries":[{"id":"zc","provider":"zcode","model":"GLM-5.4","enabled":false}]}`, "disabled"},
		{"pending", account(`,"pending":true`), `[]`, "zcode-1", `{"api_key":"` + secret + `"}`, zcodePriority, "no_key"},
		{"missing assigned proxy", account(`,"proxy_id":"px"`), `[]`, "zcode-1", `{"api_key":"` + secret + `"}`, zcodePriority, "no_key"},
		{"invalid assigned proxy", account(`,"proxy_id":"px"`), `[{"id":"px","url":"http://127.0.0.1:8080"}]`, "zcode-1", `{"api_key":"` + secret + `"}`, zcodePriority, "no_key"},
		{"noncanonical id", `[{"id":"zcode-01","harness":"zcode","number":1}]`, `[]`, "zcode-01", `{"api_key":"` + secret + `"}`, zcodePriority, "no_key"},
		{"auth provider set", `[{"id":"zcode-1","harness":"zcode","auth_provider":"other","number":1}]`, `[]`, "zcode-1", `{"api_key":"` + secret + `"}`, zcodePriority, "no_key"},
		{"provider set", `[{"id":"zcode-1","harness":"zcode","provider":"go","number":1}]`, `[]`, "zcode-1", `{"api_key":"` + secret + `"}`, zcodePriority, "no_key"},
		{"wrong harness", `[{"id":"zcode-1","harness":"opencode","number":1}]`, `[]`, "zcode-1", `{"api_key":"` + secret + `"}`, zcodePriority, "no_key"},
		{"harness case", `[{"id":"zcode-1","harness":"ZCode","number":1}]`, `[]`, "zcode-1", `{"api_key":"` + secret + `"}`, zcodePriority, "no_key"},
		{"malformed key", account(""), `[]`, "zcode-1", `{"api_key":"bad key"}`, zcodePriority, "no_key"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := zcodeRouter(t, tt.accounts, tt.proxies, map[string]string{tt.vaultID: tt.vault}, tt.priority)
			h := r.Handler()
			_, rows, raw := routerStatus(t, h)
			if rows["zc"] != tt.want {
				t.Errorf("route status = %q, want %q", rows["zc"], tt.want)
			}
			if strings.Contains(raw, secret) || strings.Contains(raw, "bad key") {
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

func TestZcodeUsesAssignedProxyAndExcludesGoZen(t *testing.T) {
	const proxyURL = "socks5://127.0.0.1:1080"
	var hits atomic.Int32
	r := zcodeRouter(t,
		`[{"id":"zcode-1","harness":"zcode","number":1,"proxy_id":"px"}]`,
		fmt.Sprintf(`[{"id":"px","url":%q}]`, proxyURL),
		map[string]string{"zcode-1": `{"api_key":"zcode-key"}`},
		zcodePriority)
	writeZcodeVault(t, r, "zcode-1", ".local/share/opencode/auth.json",
		`{"opencode-go":{"key":"go-key"},"opencode":{"key":"zen-key"}}`)
	r.clientsByProxy[proxyURL] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		if req.URL.String() != hindroute.DefaultZcodeChatBaseURL+"/chat/completions" || req.Header.Get("Authorization") != "Bearer zcode-key" {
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
		t.Errorf("zcode account became an OpenCode Go/Zen source: %+v", src.accounts)
	}
	if len(src.zcodeAccounts) != 1 || src.zcodeAccounts[0].ProxyURL != proxyURL {
		t.Errorf("assigned proxy not honored: %+v", src.zcodeAccounts)
	}
	providers := r.builtinProviders(src, true)
	if len(providers["go"].credentials) != 0 || len(providers["zen"].credentials) != 0 {
		t.Errorf("ZCode vault leaked into Go/Zen credentials")
	}
	if len(providers[hindroute.ZcodeProvider].credentials) != 1 {
		t.Errorf("ZCode credential missing from chat provider")
	}
	w := routeRequest(r.Handler(), "/v1/chat/completions", `{"messages":[]}`)
	if w.Code != http.StatusOK || hits.Load() != 1 || w.Header().Get("X-Herdr-Account") != "zcode-1" {
		t.Errorf("proxied route: HTTP %d hits=%d account=%q", w.Code, hits.Load(), w.Header().Get("X-Herdr-Account"))
	}
}

func TestZcodeDoesNotFollowRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetHits.Add(1) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target.URL, http.StatusFound)
	}))
	defer redirect.Close()
	t.Setenv("ZCODE_BASE_URL", redirect.URL)

	r := zcodeRouter(t,
		`[{"id":"zcode-1","harness":"zcode","number":1}]`,
		`[]`, map[string]string{"zcode-1": `{"api_key":"zcode-key"}`}, zcodePriority)
	w := routeRequest(r.Handler(), "/v1/chat/completions", `{"messages":[]}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("redirecting upstream returned %d, want 503", w.Code)
	}
	if targetHits.Load() != 0 {
		t.Errorf("vault credential was redirected to another location")
	}
	if strings.Contains(w.Body.String(), "zcode-key") {
		t.Errorf("response leaked the vault key")
	}
}

func TestZcodeErrorRedaction(t *testing.T) {
	const secret = "zcode-secret-key"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"bad payload for %s"}}`, secret)
	}))
	defer upstream.Close()
	t.Setenv("ZCODE_BASE_URL", upstream.URL)
	r := zcodeRouter(t,
		`[{"id":"zcode-1","harness":"zcode","number":1}]`,
		`[]`, map[string]string{"zcode-1": `{"api_key":"` + secret + `"}`}, zcodePriority)
	w := routeRequest(r.Handler(), "/v1/chat/completions", `{"messages":[]}`)
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), secret) || !strings.Contains(w.Body.String(), "[redacted]") {
		t.Errorf("upstream error was not passed through redacted: %d %s", w.Code, w.Body.String())
	}
}

func TestZcodeFailoverToOtherProvider(t *testing.T) {
	var zcodeHits atomic.Int32
	zcodeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		zcodeHits.Add(1)
		if req.Header.Get("Authorization") != "Bearer zcode-key" {
			t.Errorf("unexpected ZCode auth %q", req.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer zcodeUpstream.Close()
	var fallbackAuth, fallbackModel string
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fallbackAuth = req.Header.Get("Authorization")
		var body struct{ Model string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		fallbackModel = body.Model
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer fallback.Close()
	t.Setenv("ZCODE_BASE_URL", zcodeUpstream.URL)

	r := zcodeRouter(t,
		`[{"id":"zcode-1","harness":"zcode","number":1}]`,
		`[]`, map[string]string{"zcode-1": `{"api_key":"zcode-key"}`},
		`{"revision":1,"entries":[
			{"id":"z1","provider":"zcode","model":"GLM-5.4","enabled":true},
			{"id":"or1","provider":"openrouter","model":"vendor/fallback","enabled":true}]}`)
	replaceConfig(t, r.configDir, "openrouter.json",
		`{"keys":[{"id":"or-1","api_key":"or-key","enabled":true}]}`)
	r.openRouterBaseURL = fallback.URL
	w := routeRequest(r.Handler(), "/v1/chat/completions", `{"messages":[]}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Model") != "openrouter:vendor/fallback" ||
		zcodeHits.Load() != 1 || fallbackAuth != "Bearer or-key" || fallbackModel != "vendor/fallback" {
		t.Fatalf("failover failed: HTTP %d model=%q zcodeHits=%d fallback=%q/%q body=%s",
			w.Code, w.Header().Get("X-Herdr-Model"), zcodeHits.Load(), fallbackAuth, fallbackModel, w.Body.String())
	}
}

func TestZcodeCredentialsStayOutOfLegacyAndEmbeddingRoutes(t *testing.T) {
	r := zcodeRouter(t,
		`[{"id":"zcode-1","harness":"zcode","number":1}]`,
		`[]`, map[string]string{"zcode-1": `{"api_key":"zcode-key"}`}, "")
	replaceConfig(t, r.configDir, "opencode-router.json",
		`{"chat_models":["zcode:GLM-5.4"],"embedding_models":["zcode:GLM-5.4"]}`)
	src := r.loadSources()
	if p, ok := r.builtinProviders(src, false)[hindroute.ZcodeProvider]; ok && (p.baseURL != "" || len(p.credentials) != 0) {
		t.Errorf("embedding providers resolved ZCode: %+v", p)
	}
	legacy, err := r.chatRoutes(src, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range legacy.routes {
		if route.target.Endpoint == hindroute.ZcodeProvider {
			t.Errorf("legacy chat route used ZCode: %+v", route.target)
		}
	}
	for _, route := range r.embeddingRoutes(src, false).routes {
		if route.target.Endpoint == hindroute.ZcodeProvider {
			t.Errorf("embedding route used ZCode: %+v", route.target)
		}
	}
}

func TestZcodeIsNotAReplacementForRegisteredProvider(t *testing.T) {
	r := zcodeRouter(t,
		`[{"id":"zcode-1","harness":"zcode","number":1}]`,
		`[]`, map[string]string{"zcode-1": `{"api_key":"zcode-key"}`}, zcodePriority)
	replaceConfig(t, r.configDir, hindroute.ProvidersFile,
		`{"providers":[{"id":"zcode","label":"Fake","base_url":"http://127.0.0.1:1","models":[{"id":"GLM-5.4"}]}]}`)
	plan, err := r.chatRoutes(r.loadSources(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.routes) != 1 || plan.routes[0].provider.reasoningFormat != "zcode" ||
		len(plan.routes[0].provider.credentials) != 1 ||
		plan.routes[0].provider.baseURL != hindroute.DefaultZcodeChatBaseURL {
		t.Fatalf("registered provider replaced the built-in ZCode route: %+v", plan.routes)
	}
}

func TestApplyReasoningStripsCallerOverridesForZcodeWithoutEffort(t *testing.T) {
	for _, effort := range []string{"", "default"} {
		body := map[string]any{
			"model":            "GLM-5.4",
			"reasoning":        map[string]any{"effort": "max"},
			"output_config":    map[string]any{"effort": "high"},
			"thinking":         map[string]any{"type": "enabled"},
			"reasoning_effort": "low",
		}
		applyReasoning(body, "zcode", effort)
		for _, key := range []string{"reasoning", "output_config", "thinking", "reasoning_effort"} {
			if _, exists := body[key]; exists {
				t.Fatalf("effort %q left caller key %q in body: %+v", effort, key, body)
			}
		}
	}
}
