package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
)

const sampleAPIModel = "vendor/Model:free"
const sampleAPIRequest = `{"model":"vendor/Model:free","messages":[{"role":"user","content":"example"}],"stream":true}`

func compatibleFixture(t *testing.T, endpoint, base string) (apiRoute, Registry, APIKeyConfig) {
	t.Helper()
	p := routerTestPaths(t)
	p.DataDir = t.TempDir()
	p.RegistryFile = filepath.Join(p.ConfigDir, "accounts.json")
	p.HarnessesDir, p.OrchestratorsDir, p.LeasesDir = t.TempDir(), t.TempDir(), t.TempDir()
	if base == "" {
		base = "https://fixture.example/llm/v1"
	}
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile), fmt.Sprintf(`{"providers":[{"id":"fixture","label":"Fixture","base_url":%q,"models":[{"id":%q}]}]}`, base, sampleAPIModel))
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	reg.Proxies = []ProxyEntry{{ID: "p1", URL: "socks5h://127.0.0.1:1234"}}
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	sp := defaultSpacePolicy("test")
	sp.UseDefaultAccounts = false
	var cfg APIKeyConfig
	var selected apiKeyProvider
	for _, provider := range reg.opencodeAPIKeyProviders() {
		if provider.ID == googleStudioKeys.ID {
			continue
		}
		m := ModelInfoSnap{ID: provider.ID + "/" + sampleAPIModel, IsFree: boolPtr(true)}
		if provider.ID == openRouterKeys.ID {
			if err := saveWorkerAPICatalog(p, provider, []ModelInfoSnap{m}); err != nil {
				t.Fatal(err)
			}
		}
		entry := APIKeyConfig{}
		for i := 1; i <= 5; i++ {
			id := fmt.Sprintf("%s-%d", provider.Prefix, i)
			k := APIKeyEntry{ID: id, APIKey: "test-" + id, AllowHerdr: i != 4, Enabled: true, ManualOnly: i == 3, EnabledModels: []string{m.ID}}
			if i == 2 {
				k.ProxyID = "p1"
			}
			entry.Keys = append(entry.Keys, k)
			if i != 5 {
				sp.AllowedAccounts = append(sp.AllowedAccounts, id)
			}
		}
		if err := saveAPIKeyConfig(p, provider, entry); err != nil {
			t.Fatal(err)
		}
		reg.setOpenCodeAPIAccounts(provider, entry)
		if endpoint == provider.ID {
			cfg, selected = entry, provider
		}
	}
	reg.Spaces[ws.SpaceKey] = sp
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	model := ModelInfoSnap{ID: endpoint + "/" + sampleAPIModel}
	route := newAPIRoute(p, ws, reg, resolveWorkspacePolicy(reg, nil, ws), selected, cfg.Keys[0].ID, false, nil, model, "")
	if !slices.Equal(route.allowed, []string{cfg.Keys[0].ID, cfg.Keys[1].ID}) {
		t.Fatalf("automatic grant escaped provider, mode or Space: %v", route.allowed)
	}
	return route, reg, cfg
}

func compatibleCall(g *apiGateway, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Cookie", "other")
	req.Header.Set("X-Api-Key", "other")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	return w
}

func TestCompatibleRouteFailsClosedWhenPersistedRegistryIsUnavailable(t *testing.T) {
	for name, invalid := range map[string][]byte{"missing": nil, "empty": {}, "null": []byte("null"), "invalid": []byte("{")} {
		t.Run(name, func(t *testing.T) {
			route, reg, cfg := compatibleFixture(t, "fixture", "")
			if invalid == nil {
				if err := os.Remove(route.paths.RegistryFile); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(route.paths.RegistryFile, invalid, 0o600); err != nil {
				t.Fatal(err)
			}
			if ids, _, err := route.credentials(); err == nil || len(ids) != 0 {
				t.Fatalf("unavailable persisted registry authorized %v or returned no error, err=%v", ids, err)
			}
			rows := newActivityMonitor(route).snapshot(nil, nil).Accounts
			if len(rows) != len(route.allowed) || slices.ContainsFunc(rows, func(a activityAccount) bool { return a.Reason != "Route unavailable" }) {
				t.Fatalf("monitor reported available keys without saved settings: %+v", rows)
			}

			if err := saveRegistry(route.paths, reg); err != nil {
				t.Fatal(err)
			}
			if ids, _, err := route.credentials(); err != nil || !slices.Equal(ids, []string{cfg.Keys[0].ID, cfg.Keys[1].ID}) {
				t.Fatalf("restored custom policy authorized %v, err=%v", ids, err)
			}

			// An explicit valid switch to inherited/global settings can widen
			// membership again; a missing file cannot impersonate that switch.
			delete(reg.Spaces, route.ws.SpaceKey)
			if err := saveRegistry(route.paths, reg); err != nil {
				t.Fatal(err)
			}
			if ids, _, err := route.credentials(); err != nil || !slices.Equal(ids, []string{cfg.Keys[0].ID, cfg.Keys[1].ID, cfg.Keys[4].ID}) {
				t.Fatalf("valid inherited policy authorized %v, err=%v", ids, err)
			}
		})
	}
}

func TestCompatibleFirstUseRouteRemembersPersistedRegistry(t *testing.T) {
	route, persistedReg, cfg := compatibleFixture(t, "fixture", "")
	if err := os.Remove(route.paths.RegistryFile); err != nil {
		t.Fatal(err)
	}
	reg, err := loadRegistry(route.paths)
	if err != nil {
		t.Fatal(err)
	}
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	firstUse := newAPIRoute(route.paths, ws, reg, policy, route.provider, cfg.Keys[0].ID, false, nil, route.model, "")
	firstUseWant := []string{cfg.Keys[0].ID, cfg.Keys[4].ID}
	if ids, _, err := firstUse.credentials(); err != nil || !slices.Equal(ids, firstUseWant) {
		t.Fatalf("first-use defaults authorized %v, err=%v", ids, err)
	}
	reg.Proxies = persistedReg.Proxies // The second key needs this proxy.
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	// The monitor sees the file first. The gateway must remember it too.
	if rows := newActivityMonitor(firstUse).snapshot(nil, nil).Accounts; len(rows) != 3 || rows[1].ID != cfg.Keys[1].ID {
		t.Fatalf("first persisted snapshot = %+v", rows)
	}
	if err := os.Remove(route.paths.RegistryFile); err != nil {
		t.Fatal(err)
	}
	if ids, _, err := firstUse.credentials(); err == nil || len(ids) != 0 {
		t.Fatalf("route widened or returned no error after losing previously observed registry: %v, err=%v", ids, err)
	}
}

func fixtureReply(status int, content string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/event-stream"}, "Retry-After": {"120"}}, Body: io.NopCloser(strings.NewReader(content))}
}

func TestCompatibleRotationAndCatalog(t *testing.T) {
	for _, provider := range []string{"openrouter", "fixture"} {
		t.Run(provider, func(t *testing.T) {
			route, reg, cfg := compatibleFixture(t, provider, "")
			const stream = "data: hello\n\ndata: [DONE]\n\n"
			var attempts []string
			g := apiGateway{route: route, token: "one-session", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
				b, _ := io.ReadAll(req.Body)
				if string(b) != sampleAPIRequest || req.Header.Get("Cookie") != "" || req.Header.Get("X-Api-Key") != "" || req.URL.String() != route.provider.BaseURL+"/chat/completions" || req.URL.Host == "" {
					t.Fatal("request changed or routed to the wrong upstream")
				}
				proxy, _ := req.Context().Value(apiProxyContextKey{}).(*url.URL)
				attempts = append(attempts, req.Header.Get("Authorization"))
				if len(attempts) == 1 {
					if proxy != nil {
						t.Fatal("wrong first proxy")
					}
					return fixtureReply(429, "test-secret"), nil
				}
				if proxy == nil || proxy.Scheme != "socks5h" {
					t.Fatal("fallback skipped assigned proxy")
				}
				return fixtureReply(200, stream), nil
			})}}
			for i := 0; i < 2; i++ {
				w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
				if w.Code != 200 || w.Body.String() != stream || !w.Flushed {
					t.Fatalf("stream %d, %s", w.Code, w.Body.String())
				}
			}
			if !slices.Equal(attempts, []string{"Bearer " + cfg.Keys[0].APIKey, "Bearer " + cfg.Keys[1].APIKey, "Bearer " + cfg.Keys[1].APIKey}) {
				t.Fatalf("unexpected key order (%d attempts)", len(attempts))
			}
			check := func(exhausted bool) {
				t.Helper()
				st := assemblePoolStatus(route.paths, reg, nil, nil, nil)
				sp := resolveWorkspacePolicy(reg, nil, route.ws)
				st.Profiles = []ProfileInfo{{ID: "opencode/dev", Harness: "opencode", Name: "dev", Enabled: true}}
				sp.AllowedProfiles = []string{"opencode/dev"}
				snaps := fetchAllQuotaSnapshots(st)
				ranked, _, _ := rankCandidatesForModel(reg, st, snaps, sp, "opencode", "", route.model.ID, nil, nil)
				if exhausted && len(ranked) != 0 || !exhausted && (len(ranked) != 1 || ranked[0].AccountID != cfg.Keys[1].ID) {
					t.Fatalf("wrong ranking: %v", ranked)
				}
				cat := buildOrchestratorCatalog(reg, st, snaps, sp, "", "", nil, nil)
				models := cat.ModelsByHarness["opencode"]
				if len(models) != map[bool]int{true: 1, false: 2}[exhausted] || slices.ContainsFunc(models, func(m OrchestratorModel) bool { return m.ID == route.model.ID }) == exhausted {
					t.Fatalf("other provider blocked or Separate leaked into JEV: %v", models)
				}
				cd := snaps[cfg.Keys[0].ID].ModelCooldowns[route.model.ID]
				if _, err := time.Parse(time.RFC3339, cd.ResetTime); err != nil || !strings.Contains(cd.Reason, "429") {
					t.Fatalf("bad cooldown: %+v", cd)
				}
				for _, a := range st.Accounts {
					if !a.SupportsPoolModes {
						t.Error("API account missing pool mode support")
					}
					if a.Provider != provider && len(a.ModelCooldowns) != 0 || len(a.QuotaUsage) != 0 {
						t.Fatal("wrong scope or fabricated Google quota")
					}
				}
				raw, _ := json.Marshal(st)
				if strings.Contains(string(raw), cfg.Keys[0].APIKey) || strings.Contains(string(raw), "one-session") {
					t.Fatal("secret in status")
				}
			}
			check(false)
			store := apipool.Store{DataDir: route.paths.DataDir}
			if _, err := store.Observe(provider, cfg.Keys[1].ID, sampleAPIModel, time.Now(), 429, http.Header{"Retry-After": {"90"}}); err != nil {
				t.Fatal(err)
			}
			check(true)
			w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
			if w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" || w.Header().Get("Retry-After") != "" || len(attempts) != 3 {
				t.Fatalf("cooldown %v, attempts %v", w.Code, len(attempts))
			}
		})
	}
}

func TestCompatiblePinnedAndRevokedKeys(t *testing.T) {
	route, reg, cfg := compatibleFixture(t, "fixture", "")
	sp := resolveWorkspacePolicy(reg, nil, route.ws)
	selected := cfg.Keys[2]
	pinned := newAPIRoute(route.paths, route.ws, reg, sp, route.provider, selected.ID, true, nil, route.model, "")
	if !slices.Equal(pinned.allowed, []string{selected.ID}) {
		t.Fatal("Separate not selectable")
	}
	calls := 0
	g := apiGateway{route: pinned, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Header.Get("Authorization") != "Bearer "+selected.APIKey {
			t.Fatal("escaped pinned account")
		}
		return fixtureReply(429, selected.APIKey), nil
	})}}
	if w := compatibleCall(&g, "/v1/responses", sampleAPIRequest); w.Code != 400 || !strings.Contains(w.Body.String(), "Account unavailable") || strings.Contains(w.Body.String(), selected.APIKey) || calls != 1 || w.Header().Get("X-Should-Retry") != "false" {
		t.Fatal("a manual launch changed keys or leaked the error")
	}
	cfg.Keys[2].AllowHerdr = false
	if err := saveAPIKeyConfig(route.paths, route.provider, cfg); err != nil {
		t.Fatal(err)
	}
	if w := compatibleCall(&g, "/v1/responses", sampleAPIRequest); w.Code != 403 || calls != 1 {
		t.Fatal("off key still usable after revocation")
	}

	g.route = route
	g.client.Transport = googleTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls != 2 || req.Header.Get("Authorization") != "Bearer "+cfg.Keys[0].APIKey {
			t.Fatal("retried with the key moved to Separate")
		}
		cfg.Keys[1].ManualOnly = true
		if err := saveAPIKeyConfig(route.paths, route.provider, cfg); err != nil {
			t.Fatal(err)
		}
		return fixtureReply(429, ""), nil
	})
	if w := compatibleCall(&g, "/v1/responses", sampleAPIRequest); w.Code != 400 || calls != 2 {
		t.Fatal("failed to recheck permissions")
	}
}

func TestCompatibleRequestScope(t *testing.T) {
	route, _, _ := compatibleFixture(t, "fixture", "")
	g := apiGateway{route: route, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("unauthorized upstream request")
		return nil, nil
	})}}
	const path = "/v1/chat/completions"
	for _, body := range []string{`{}`, `{"model":"other"}`, `{"model":"fixture/vendor/Model:free"}`, `{"model":"vendor/Model:free","models":["other"]}`, `{"model":"other","model":"vendor/Model:free"}`, `{"model":"vendor/Model:free","\u006dodel":"other"}`, `{"model":"vendor/Model:free","MODEL":"other"}`, `{"model":"vendor/Model:free","preset":"other"}`, sampleAPIRequest + `{}`} {
		if w := compatibleCall(&g, path, body); w.Code != 403 {
			t.Errorf("accepted %s", body)
		}
	}
	for _, p := range []string{"/v1/models", path + "?model=other", "/v1/embeddings", "/v1beta/models/example:generateContent"} {
		if w := compatibleCall(&g, p, sampleAPIRequest); w.Code != 403 {
			t.Errorf("accepted %s", p)
		}
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(sampleAPIRequest)))
	if w.Code != 401 {
		t.Fatal("missing bearer token accepted")
	}
	routerTestFile(t, filepath.Join(route.paths.ConfigDir, hindroute.ProvidersFile), `{"providers":[{"id":"fixture","label":"Edited","base_url":"https://changed.example/v1","models":[]}]}`)
	if w := compatibleCall(&g, path, sampleAPIRequest); w.Code != 403 {
		t.Fatal("provider changed during launch")
	}
}

func TestCompatibleNeverReplayUnconfirmedFailures(t *testing.T) {
	for _, code := range []int{0, 302, 307, 400, 401, 402, 403, 408, 500, 502, 503, 504, 200} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			route, _, _ := compatibleFixture(t, "fixture", "")
			calls := 0
			g := apiGateway{route: route, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if code == 0 {
					return nil, errors.New("mock-secret")
				}
				resp := fixtureReply(code, "mock-secret")
				if code == 200 {
					resp.Body = io.NopCloser(io.MultiReader(strings.NewReader("data: partial\n"), iotest.ErrReader(io.ErrUnexpectedEOF)))
				}
				return resp, nil
			})}}
			if code == 200 {
				defer func() {
					if recover() != http.ErrAbortHandler || calls != 1 {
						t.Error("truncated stream was replayed or returned as a success")
					}
				}()
			}
			w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
			wantCalls, wantStatus := 1, code
			if code == 0 || apipool.IsKeyFailure(code) {
				wantCalls, wantStatus = 2, http.StatusBadRequest
			}
			if calls != wantCalls || strings.Contains(w.Body.String(), "mock-secret") || w.Code != wantStatus {
				t.Errorf("invalid failover result: %d attempts, status %d (want %d, %d)", calls, w.Code, wantCalls, wantStatus)
			}
			if wantStatus == http.StatusBadRequest && (w.Header().Get("X-Should-Retry") != "false" || w.Header().Get("Retry-After") != "") {
				t.Error("exhaustion response is retryable or includes a retry hint")
			}
		})
	}
}

func TestCompatibleLoopbackAndStaging(t *testing.T) {
	var attempts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/custom/api/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		switch attempts.Add(1) {
		case 1:
			if r.Header.Get("Authorization") != "Bearer test-api-fixture-1" {
				t.Error("wrong first key")
			}
			w.Header().Set("Retry-After", "37")
			w.WriteHeader(429)
		case 2:
			if r.Header.Get("Authorization") != "Bearer test-api-fixture-2" {
				t.Error("wrong second key")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: ready\n\ndata: [DONE]\n\n")
		case 3:
			http.Redirect(w, r, "/secret", http.StatusTemporaryRedirect)
		default:
			t.Error("unexpected replay or redirect")
		}
	}))
	defer upstream.Close()
	route, _, cfg := compatibleFixture(t, "fixture", upstream.URL+"/custom/api/v1")
	cfg.Keys[1].ProxyID = ""
	if err := saveAPIKeyConfig(route.paths, route.provider, cfg); err != nil {
		t.Fatal(err)
	}
	base, token, closeGateway, err := startAPIGateway(route, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()
	for _, provider := range []apiKeyProvider{route.provider, openRouterKeys} {
		cfgPath := filepath.Join(t.TempDir(), "opencode.json")
		routerTestFile(t, cfgPath, `{"providers":{"openrouter":{"settings":{"baseURL":"https://stale.example","apiKey":"stale"}}}}`)
		provider.BaseURL = base
		if err := stageOpencodeAPIConfig(cfgPath, provider, ModelInfoSnap{ID: provider.ID + "/" + sampleAPIModel}); err != nil {
			t.Fatal(err)
		}
		data, err := readJSONMapFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		entry := data["providers"].(map[string]any)[provider.ID].(map[string]any)
		opts := entry["settings"].(map[string]any)
		if opts["apiKey"] != "{env:"+provider.Env+"}" || opts["baseURL"] != base {
			t.Fatal("did not stage the session gateway")
		}
	}
	client := http.Client{Timeout: 3 * time.Second}
	for _, expected := range []int{200, 307} {
		req, err := http.NewRequest(http.MethodPost, base+"/chat/completions", strings.NewReader(sampleAPIRequest))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != expected || resp.Header.Get("Location") != "" || expected == 200 && string(body) != "data: ready\n\ndata: [DONE]\n\n" {
			t.Fatalf("loopback response %v, %v", resp.StatusCode, err)
		}
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts.Load())
	}
}

func TestOpenRouterFreeCapStopsRotation(t *testing.T) {
	route, _, _ := compatibleFixture(t, "openrouter", "")
	calls := 0
	g := apiGateway{route: route, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		resp := fixtureReply(429, "")
		resp.Header.Set("X-RateLimit-Limit", "50")
		resp.Header.Set("X-RateLimit-Remaining", "0")
		resp.Header.Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10))
		return resp, nil
	})}}
	for i := 0; i < 2; i++ {
		w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "Pool exhausted") || calls != 1 ||
			w.Header().Get("X-Should-Retry") != "false" || w.Header().Get("Retry-After") != "" {
			t.Fatal("global free-tier cap caused a second request")
		}
	}
}

func TestOpenRouterStagingPinsModelAndPreservesTuning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.json")
	routerTestFile(t, path, `{"providers":{"openrouter":{
    "headers":{"Authorization":"stale-bearer","X-Title":"Test"},
    "settings":{"apiKey":"stale-secret","baseURL":"https://stale.example"},
    "models":{"vendor/Model:free":{
        "modelID":"stale-model","name":"My label","package":"stale-package",
        "settings":{"apiKey":"stale-key","baseURL":"stale-url"},
        "variants":[{"id":"high","body":{"models":["stale-fallback"],"temperature":0.8},"headers":{"authorization":"stale-variant"}}]
    },"other":{"modelID":"unchanged"}}
  }}}`)
	provider := openRouterKeys
	provider.BaseURL = "http://127.0.0.1:1234/v1"
	if err := stageOpencodeAPIConfig(path, provider, ModelInfoSnap{ID: "openrouter/" + sampleAPIModel}); err != nil {
		t.Fatal(err)
	}
	doc, err := readJSONMapFile(path)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(doc)
	if strings.Contains(string(encoded), "stale-") || strings.Contains(string(encoded), "stale.example") {
		t.Fatal("old routing options survived staging")
	}
	for _, value := range []string{provider.BaseURL, "{env:OPENROUTER_API_KEY}", "@opencode/ai/providers/openrouter", `"modelID":"vendor/Model:free"`, "My label", "X-Title", "unchanged", `"temperature":0.8`, `"id":"high"`} {
		if !strings.Contains(string(encoded), value) {
			t.Errorf("missing %s", value)
		}
	}
}

func TestCompatible402QuotaResetHeaderPreventsFiveMinuteLoop(t *testing.T) {
	route, reg, cfg := compatibleFixture(t, "fixture", "")
	resetAt := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Second)
	var calls atomic.Int32
	g := apiGateway{route: route, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		resp := fixtureReply(402, `{"error":{"code":"free_plan_limit"}}`)
		resp.Header.Set("x-dl-quota-resets-at", resetAt.Format(time.RFC3339Nano))
		return resp, nil
	})}}

	first := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
	if first.Code != 400 || calls.Load() != int32(len(route.allowed)) {
		t.Fatalf("first call code=%d calls=%d want %d", first.Code, calls.Load(), len(route.allowed))
	}
	wantReset := geminiquota.ResetTime(resetAt)
	if !strings.Contains(first.Body.String(), wantReset) {
		t.Fatalf("exhausted error missed real quota reset %q: %s", wantReset, first.Body.String())
	}

	// Second request immediately blocks locally without contacting upstream again.
	second := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
	if second.Code != 400 || calls.Load() != int32(len(route.allowed)) || !strings.Contains(second.Body.String(), wantReset) {
		t.Fatalf("second call code=%d calls=%d body=%s", second.Code, calls.Load(), second.Body.String())
	}

	// Cooldown remains active past the legacy 5-minute fallback until resetAt.
	snap, err := (apipool.Store{DataDir: route.paths.DataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	cds := compatibleModelCooldowns(snap, nil, route.provider, cfg.Keys[0].ID, []ModelInfoSnap{route.model}, time.Now().UTC().Add(10*time.Minute))
	cd, ok := cds[route.model.ID]
	if !ok || cd.ResetTime != wantReset {
		t.Fatalf("cooldown after 10m = %+v (ok=%v), want ResetTime=%q", cd, ok, wantReset)
	}
	st := assemblePoolStatus(route.paths, reg, nil, nil, nil)
	if len(st.Accounts) == 0 {
		t.Fatal("missing accounts in assembled status")
	}
}
