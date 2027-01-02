package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/hindroute"
)

func setupGlobalRouterGatewayProvider(t *testing.T, p Paths, id, label, baseURL, format, modelID string, keys ...string) apiKeyProvider {
	t.Helper()
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile),
		`{"providers":[{"id":"`+id+`","label":"`+label+`","base_url":"`+baseURL+`","reasoning_format":"`+format+`","models":[{"id":"`+modelID+`","name":"`+modelID+`"}]}]}`)
	provider, err := registeredAPIKeyProvider(p, id)
	if err != nil {
		t.Fatal(err)
	}
	cfg := APIKeyConfig{ShareModels: boolPtr(false)}
	for _, key := range keys {
		keyID := "api-" + id + "-" + strings.TrimPrefix(key, "secret-")
		cfg.Keys = append(cfg.Keys, APIKeyEntry{
			ID: keyID, Label: keyID, APIKey: key, Enabled: true, AllowHerdr: true,
			EnabledModels: []string{provider.ID + "/" + modelID},
		})
	}
	if err := saveAPIKeyConfig(p, provider, cfg); err != nil {
		t.Fatal(err)
	}
	return provider
}

func setupGlobalRouterGatewayRegistry(t *testing.T, p Paths) WorkspaceResolution {
	t.Helper()
	reg := defaultRegistry()
	reg.Spaces = map[string]SpacePolicy{}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	return WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
}

func TestGlobalRouterGatewayStickyKeyRewriteAndFailover(t *testing.T) {
	p := globalRouterTestPaths(t)
	var mu sync.Mutex
	var hits []string
	var bodies []string
	var models []string
	rateLimitFirst := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		hits = append(hits, key)
		bodies = append(bodies, string(raw))
		var obj struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &obj)
		models = append(models, obj.Model)
		fail := rateLimitFirst && key == "secret-1"
		mu.Unlock()
		if fail {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: ok\n\n")
	}))
	defer upstream.Close()
	setupGlobalRouterGatewayProvider(t, p, "fixture-gw", "Fixture GW", upstream.URL, "openai", "vendor/m", "secret-1", "secret-2")
	ws := setupGlobalRouterGatewayRegistry(t, p)
	model := GlobalRouterModel{
		ID: "virtual", Name: "Virtual", Kind: "api_pool", Enabled: true, Tier: "auto",
		Routes: []GlobalRouterRoute{{Provider: "fixture-gw", Model: "vendor/m", Enabled: true}},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	base, token, closeGateway, err := startGlobalRouterGateway(p, ws, model.ID, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()
	request := func(modelID, body string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, base+"/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	// Authentication and top-level model checks.
	badReq, _ := http.NewRequest(http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"herdr-pool/virtual"}`))
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d", badResp.StatusCode)
	}
	if status, _ := request(model.ID, `{"model":"wrong-model"}`); status != http.StatusForbidden {
		t.Fatalf("wrong model status = %d", status)
	}
	if status, _ := request(model.ID, `{"model":"wrong-model","models":["x"]}`); status != http.StatusForbidden {
		t.Fatalf("routing directives status = %d", status)
	}

	const richBody = `{"model":"herdr-pool/virtual","max_tokens":9007199254740993,"tools":[{"type":"function","function":{"name":"f","arguments":"{\"n\":12345678901234567890}"}}],"reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`
	if status, body := request(model.ID, richBody); status != http.StatusOK || body != "data: ok\n\n" {
		t.Fatalf("first request = %d %q", status, body)
	}
	if len(hits) != 1 || hits[0] != "secret-1" || models[0] != "vendor/m" {
		t.Fatalf("first upstream request = hits %v models %v", hits, models)
	}
	if !strings.Contains(bodies[0], "9007199254740993") || !strings.Contains(bodies[0], `{\"n\":12345678901234567890}`) {
		t.Fatalf("large number or tool args corrupted: %s", bodies[0])
	}
	if !strings.Contains(bodies[0], `"reasoning_effort":"high"`) {
		t.Fatalf("openai reasoning mapping missing: %s", bodies[0])
	}
	// The next turn keeps the same key even though LRU would rotate.
	if status, _ := request(model.ID, `{"model":"virtual","messages":[]}`); status != http.StatusOK {
		t.Fatalf("second request status = %d", status)
	}
	if !slices.Equal(hits, []string{"secret-1", "secret-1"}) {
		t.Fatalf("sticky key was not preserved: %v", hits)
	}
	// Bare virtual model id and prefixed model id are both accepted.
	if status, _ := request(model.ID, `{"model":"virtual","messages":[]}`); status != http.StatusOK {
		t.Fatalf("bare id status = %d", status)
	}

	// A 429 on the sticky key fails over to the other key in the provider and
	// becomes sticky for the following turn.
	mu.Lock()
	rateLimitFirst = true
	mu.Unlock()
	if status, _ := request(model.ID, `{"model":"herdr-pool/virtual","messages":[]}`); status != http.StatusOK {
		t.Fatalf("key failover status = %d", status)
	}
	if got := hits[len(hits)-2:]; !slices.Equal(got, []string{"secret-1", "secret-2"}) {
		t.Fatalf("key failover order = %v", got)
	}
	store := apipool.Store{DataDir: p.DataDir}
	snapshot, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if block := snapshot.Blocked("fixture-gw", "api-fixture-gw-1", "vendor/m", time.Now()); block.Until.IsZero() {
		t.Fatal("429 did not record apipool cooldown for the failed key")
	}
	if status, _ := request(model.ID, `{"model":"herdr-pool/virtual","messages":[]}`); status != http.StatusOK {
		t.Fatalf("post-failover sticky status = %d", status)
	}
	if hits[len(hits)-1] != "secret-2" {
		t.Fatalf("new sticky key was not used: %v", hits)
	}
}

func TestGlobalRouterGatewayCrossProviderFailoverAndActivity(t *testing.T) {
	p := globalRouterTestPaths(t)
	var firstHits, secondHits int
	var secondBody string
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits++
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits++
		raw, _ := io.ReadAll(r.Body)
		secondBody = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: done\n\n")
	}))
	defer second.Close()
	setupGlobalRouterGatewayProvider(t, p, "fixture-a", "Fixture A", first.URL, "openai", "vendor/a", "secret-a")
	// A second manifest entry is required alongside the first.
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile),
		`{"providers":[{"id":"fixture-a","label":"Fixture A","base_url":"`+first.URL+`","reasoning_format":"openai","models":[{"id":"vendor/a"}]},{"id":"fixture-b","label":"Fixture B","base_url":"`+second.URL+`","reasoning_format":"openrouter","models":[{"id":"vendor/b"}]}]}`)
	providerB, err := registeredAPIKeyProvider(p, "fixture-b")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, providerB, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{
		ID: "api-fixture-b-1", APIKey: "secret-b", Enabled: true, AllowHerdr: true,
		EnabledModels: []string{"fixture-b/vendor/b"},
	}}}); err != nil {
		t.Fatal(err)
	}
	ws := setupGlobalRouterGatewayRegistry(t, p)
	model := GlobalRouterModel{
		ID: "failover", Name: "Failover", Kind: "api_pool", Enabled: true,
		Routes: []GlobalRouterRoute{
			{Provider: "fixture-a", Model: "vendor/a", Enabled: true},
			{Provider: "fixture-b", Model: "vendor/b", Enabled: true},
		},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var events []apiEvent
	base, token, closeGateway, err := startGlobalRouterGatewayWithActivity(p, ws, model.ID, NetModeHost, func(event apiEvent) {
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()
	call := func() (int, string) {
		req, err := http.NewRequest(http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"herdr-pool/failover","reasoning_effort":"high","messages":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	if status, body := call(); status != http.StatusOK || body != "data: done\n\n" {
		t.Fatalf("failover response = %d %q", status, body)
	}
	if firstHits != 1 || secondHits != 1 {
		t.Fatalf("failover hits = %d/%d", firstHits, secondHits)
	}
	if !strings.Contains(secondBody, `"model":"vendor/b"`) || !strings.Contains(secondBody, `"effort":"high"`) {
		t.Fatalf("second provider body = %s", secondBody)
	}
	if status, _ := call(); status != http.StatusOK {
		t.Fatalf("second turn status = %d", status)
	}
	if firstHits != 1 || secondHits != 2 {
		t.Fatalf("sticky provider failed: hits = %d/%d", firstHits, secondHits)
	}
	mu.Lock()
	eventsCopy := append([]apiEvent(nil), events...)
	mu.Unlock()
	var kinds []string
	for _, e := range eventsCopy {
		kinds = append(kinds, e.Kind)
	}
	if len(eventsCopy) < 5 || !slices.Contains(kinds, "error") || !slices.Contains(kinds, "success") || eventsCopy[0].Kind != "attempt" {
		t.Fatalf("activity events = %+v", eventsCopy)
	}
	store := apipool.Store{DataDir: p.DataDir}
	snapshot, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if block := snapshot.Blocked("fixture-a", "api-fixture-a-a", "vendor/a", time.Now()); block.Until.IsZero() {
		t.Fatal("provider A cooldown missing")
	}
}

func TestGlobalRouterGatewayNeverReplaysAfterPartialOutput(t *testing.T) {
	p := globalRouterTestPaths(t)
	var secondHits int
	partial := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"")
	}))
	defer partial.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: fallback\n\n")
	}))
	defer fallback.Close()
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile),
		`{"providers":[{"id":"fixture-a","label":"Fixture A","base_url":"`+partial.URL+`","models":[{"id":"vendor/a"}]},{"id":"fixture-b","label":"Fixture B","base_url":"`+fallback.URL+`","models":[{"id":"vendor/b"}]}]}`)
	providerA, _ := registeredAPIKeyProvider(p, "fixture-a")
	providerB, _ := registeredAPIKeyProvider(p, "fixture-b")
	for _, item := range []struct {
		provider       apiKeyProvider
		id, key, model string
	}{
		{providerA, "api-fixture-a-1", "key-a", "fixture-a/vendor/a"},
		{providerB, "api-fixture-b-1", "key-b", "fixture-b/vendor/b"},
	} {
		if err := saveAPIKeyConfig(p, item.provider, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{
			ID: item.id, APIKey: item.key, Enabled: true, AllowHerdr: true, EnabledModels: []string{item.model},
		}}}); err != nil {
			t.Fatal(err)
		}
	}
	ws := setupGlobalRouterGatewayRegistry(t, p)
	model := GlobalRouterModel{
		ID: "partial", Name: "Partial", Kind: "api_pool", Enabled: true,
		Routes: []GlobalRouterRoute{
			{Provider: "fixture-a", Model: "vendor/a", Enabled: true},
			{Provider: "fixture-b", Model: "vendor/b", Enabled: true},
		},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	base, token, closeGateway, err := startGlobalRouterGateway(p, ws, model.ID, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()
	req, _ := http.NewRequest(http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"herdr-pool/partial","messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(string(raw), "fallback") {
		t.Fatalf("partial output was replayed through fallback: %s", raw)
	}
	if secondHits != 0 {
		t.Fatalf("fallback was replayed after partial output: %d (read err %v, body %s)", secondHits, readErr, raw)
	}
}

func TestGlobalRouterSandboxStagesSyntheticProviderWithoutRealKeys(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "profile")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, "opencode.json"), []byte(`{"model":"opencode/old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	provider := apiKeyProvider{
		ID: globalRouterProviderID, Label: "Herdr Pool", Prefix: "ephemeral-launch-token",
		Env: globalRouterTokenEnv, BaseURL: "http://127.0.0.1:4444/v1", OpenCode: true,
	}
	model := ModelInfoSnap{ID: "herdr-pool/virtual", Name: "Virtual", ReasoningLevels: []string{"high"}, ContextWindow: 128000, MaxOutputTokens: 16000}
	sessionDir := filepath.Join(dir, "session")
	layout, err := buildOpencodeSandboxLayout(SandboxBuildCtx{
		RealHome: filepath.Join(dir, "home"), ProfileDir: profile, SessionDir: sessionDir,
		Model: "herdr-pool/virtual", Effort: "high",
		OpencodeAPIProvider: provider, OpencodeAPIModel: model,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(sessionDir, "state", "opencode-cfg", "opencode.json")
	cfgRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(cfgRaw, &cfg); err != nil {
		t.Fatal(err)
	}
	providers, _ := cfg["providers"].(map[string]any)
	entry, _ := providers[globalRouterProviderID].(map[string]any)
	if entry == nil {
		t.Fatalf("synthetic provider missing: %s", cfgRaw)
	}
	settings, _ := entry["settings"].(map[string]any)
	if settings["baseURL"] != "http://127.0.0.1:4444/v1" || settings["apiKey"] != "ephemeral-launch-token" {
		t.Fatalf("provider settings = %#v", settings)
	}
	authRaw, err := os.ReadFile(filepath.Join(layout.StateDir, "auth.json"))
	if err != nil || !strings.Contains(string(authRaw), "ephemeral-launch-token") {
		t.Fatalf("auth.json = %s, %v", authRaw, err)
	}
	modelsRaw, err := os.ReadFile(filepath.Join(sessionDir, "state", "opencode-cfg", "herdr-models.json"))
	if err != nil || !strings.Contains(string(modelsRaw), "herdr-pool") || !strings.Contains(string(modelsRaw), "virtual") {
		t.Fatalf("herdr-models.json = %s, %v", modelsRaw, err)
	}
	env := strings.Join(layout.ExtraEnv, "\n")
	if !strings.Contains(env, "OPENCODE_MODELS_PATH=") || !strings.Contains(env, "OPENCODE_DISABLE_MODELS_FETCH=1") {
		t.Fatalf("staged env = %s", env)
	}
	for _, raw := range [][]byte{cfgRaw, authRaw, modelsRaw} {
		if strings.Contains(string(raw), "upstream-secret-key") {
			t.Fatal("real upstream key leaked into staged files")
		}
	}
}

func TestGlobalRouterGatewayGoZenVaultCredentials(t *testing.T) {
	var gotPath, gotAuth, gotModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		var obj struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &obj)
		gotModel = obj.Model
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: go-ok\n\n")
	}))
	defer upstream.Close()
	t.Setenv("OPENCODE_GO_BASE_URL", upstream.URL+"/v1")
	p := globalRouterTestPaths(t)
	reg := defaultRegistry()
	reg.Spaces = map[string]SpacePolicy{}
	reg.Accounts = []Account{{
		ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OpenCode 1",
		AllowHerdr: true, ShowUsage: true, EnabledModels: []string{"opencode-go/glm-5.3"},
	}}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(p.VaultPath("opencode-1"), ".local", "share", "opencode", "auth.json")
	routerTestFile(t, authPath, `{"opencode-go":{"type":"api","key":"vault-go-secret"}}`)
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	model := GlobalRouterModel{
		ID: "go-model", Name: "Go Model", Kind: "api_pool", Enabled: true,
		Routes: []GlobalRouterRoute{{Provider: "go", Model: "glm-5.3", Enabled: true}},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	base, token, closeGateway, err := startGlobalRouterGateway(p, ws, model.ID, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()
	req, _ := http.NewRequest(http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"herdr-pool/go-model","messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(raw) != "data: go-ok\n\n" {
		t.Fatalf("go gateway = %d %s", resp.StatusCode, raw)
	}
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer vault-go-secret" || gotModel != "glm-5.3" {
		t.Fatalf("upstream request path=%q auth=%q model=%q", gotPath, gotAuth, gotModel)
	}
}

func TestGlobalRouterGatewayIgnoresLegacyKeyFlagsAndHonorsCustomSpaceList(t *testing.T) {
	p := globalRouterTestPaths(t)
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer legacy-secret" {
			t.Errorf("upstream auth = %q", r.Header.Get("Authorization"))
		}
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), `"model":"vendor/legacy"`) {
			t.Errorf("upstream body = %s", raw)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: legacy-ok\n\n")
	}))
	defer upstream.Close()
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile),
		`{"providers":[{"id":"fixture-legacy","label":"Fixture Legacy","base_url":"`+upstream.URL+`","reasoning_format":"openai","models":[{"id":"vendor/legacy","name":"Legacy"}]}]}`)
	provider, err := registeredAPIKeyProvider(p, "fixture-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, provider, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{
		ID: "api-fixture-legacy-1", Label: "Legacy One", APIKey: "legacy-secret", Enabled: true,
		AllowHerdr: false, ManualOnly: true, PoolMode: "off", EnabledModels: []string{"fixture-legacy/other"},
	}}}); err != nil {
		t.Fatal(err)
	}
	ws := setupGlobalRouterGatewayRegistry(t, p)
	model := GlobalRouterModel{
		ID: "legacy-model", Name: "Legacy Model", Kind: "api_pool", Enabled: true,
		Routes: []GlobalRouterRoute{{Provider: "fixture-legacy", Model: "vendor/legacy", Enabled: true}},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	base, token, closeGateway, err := startGlobalRouterGateway(p, ws, model.ID, NetModeHost)
	if err != nil {
		t.Fatalf("legacy flags blocked global router gateway launch: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"herdr-pool/legacy-model","messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	closeGateway()
	if resp.StatusCode != http.StatusOK || string(raw) != "data: legacy-ok\n\n" || hits.Load() != 1 {
		t.Fatalf("legacy key route = %d %q hits=%d", resp.StatusCode, raw, hits.Load())
	}

	// A custom Space account list is still an explicit restriction.
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	reg.Spaces = map[string]SpacePolicy{}
	reg.Spaces[ws.SpaceKey] = SpacePolicy{Label: "restricted", UseDefaultAccounts: false, AllowedAccounts: []string{"someone-else"}}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	if _, _, closeGateway, err := startGlobalRouterGateway(p, ws, model.ID, NetModeHost); err == nil {
		closeGateway()
		t.Fatal("custom Space account restriction was ignored")
	}
}

func TestGlobalRouterGoZenIgnoresLegacyAccountFlags(t *testing.T) {
	p := globalRouterTestPaths(t)
	reg := defaultRegistry()
	reg.Spaces = map[string]SpacePolicy{}
	reg.Accounts = []Account{{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OpenCode 1",
		AllowHerdr: false, ManualOnly: true, AllowJev: boolPtr(false), ShowUsage: false,
		EnabledModels: []string{"opencode-go/other"}}}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(p.VaultPath("opencode-1"), ".local", "share", "opencode", "auth.json")
	routerTestFile(t, authPath, `{"opencode-go":{"type":"api","key":"vault-go-secret"},"opencode":{"type":"api","key":"vault-zen-secret"}}`)
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	model := GlobalRouterModel{ID: "go-model", Name: "Go Model", Kind: "api_pool", Enabled: true,
		Routes: []GlobalRouterRoute{{Provider: "go", Model: "glm-5.3", Enabled: true}}}
	target, err := resolveGlobalRouterRouteTarget(p, reg, policy, model, model.Routes[0], 0, nil)
	if err != nil || len(target.CredentialIDs) != 1 || target.CredentialIDs[0] != "opencode-1" {
		t.Fatalf("go route ignored legacy account flags incorrectly: %+v, %v", target, err)
	}
}

func TestGlobalRouterGatewayMixedGoCommandCodeAndZcodeFailover(t *testing.T) {
	p := globalRouterTestPaths(t)
	var goSession, goRequest, goClient, goUA string
	var ccSession, ccAuth, ccUA string
	var ccBody, zcodeBody map[string]any
	var goHits, ccHits, zcodeHits atomic.Int32

	goSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goHits.Add(1)
		goSession = r.Header.Get("x-opencode-session")
		goRequest = r.Header.Get("x-opencode-request")
		goClient = r.Header.Get("x-opencode-client")
		goUA = r.Header.Get("User-Agent")
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer goSrv.Close()
	ccSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := ccHits.Add(1)
		ccAuth = r.Header.Get("Authorization")
		ccSession = r.Header.Get("CommandCode-Session-Id")
		ccUA = r.Header.Get("User-Agent")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &ccBody)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: cc-ok\n\n")
	}))
	defer ccSrv.Close()
	zcodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zcodeHits.Add(1)
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer zcode-secret-1" {
			t.Errorf("unexpected zcode request path=%s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &zcodeBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: zcode-ok\n\n")
	}))
	defer zcodeSrv.Close()

	t.Setenv("OPENCODE_GO_BASE_URL", goSrv.URL)
	t.Setenv("COMMANDCODE_BASE_URL", ccSrv.URL)

	reg := defaultRegistry()
	reg.Spaces = map[string]SpacePolicy{}
	reg.Accounts = []Account{
		{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OC 1", AllowHerdr: true, ShowUsage: true},
		{ID: "commandcode-1", Harness: "opencode", AuthProvider: "commandcode", Number: 1, Label: "CC 1", AllowHerdr: true, ShowUsage: true},
		{ID: "zcode-1", Harness: "zcode", Number: 1, Label: "ZCode 1", AllowHerdr: true, ShowUsage: true},
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	routerTestFile(t, filepath.Join(p.VaultPath("opencode-1"), ".local", "share", "opencode", "auth.json"),
		`{"opencode-go":{"type":"api","key":"go-secret-1"}}`)
	routerTestFile(t, filepath.Join(p.VaultPath("commandcode-1"), ".commandcode", "auth.json"),
		`{"apiKey":"cc-secret-1"}`)
	routerTestFile(t, filepath.Join(p.VaultPath("zcode-1"), ".zcode", "cli", "config.json"),
		`{"provider":{"zai":{"options":{"apiKey":"zcode-secret-1","baseURL":"`+zcodeSrv.URL+`"}}}}`)

	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	model := GlobalRouterModel{
		ID: "deepseek-v4.1-flash-1214", Name: "DeepSeek V4.1 Flash 1214", Kind: "api_pool", Enabled: true,
		Routes: []GlobalRouterRoute{
			{Provider: "go", Model: "deepseek-v4.1-flash", Enabled: true},
			{Provider: "commandcode", Model: "deepseek/deepseek-v4.1-flash", Enabled: true},
			{Provider: "zcode", Model: "GLM-5.3", Enabled: true},
		},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	base, token, closeGateway, err := startGlobalRouterGateway(p, ws, model.ID, NetModeHost)
	if err != nil {
		t.Fatalf("start mixed gateway: %v", err)
	}
	defer closeGateway()

	req, _ := http.NewRequest(http.MethodPost, base+"/chat/completions",
		strings.NewReader(`{"model":"herdr-pool/deepseek-v4.1-flash-1214","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("x-opencode-client", "cli")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(raw) != "data: zcode-ok\n\n" {
		t.Fatalf("failover response = %d %q", resp.StatusCode, raw)
	}
	if goHits.Load() != 1 || ccHits.Load() != 1 || zcodeHits.Load() != 1 {
		t.Fatalf("hits go=%d cc=%d zcode=%d, want 1/1/1", goHits.Load(), ccHits.Load(), zcodeHits.Load())
	}
	if !strings.HasPrefix(goSession, "ses_") || !strings.HasPrefix(goRequest, "req_") || goClient != "cli" || goUA == "" {
		t.Fatalf("opencode-go headers session=%q req=%q client=%q ua=%q", goSession, goRequest, goClient, goUA)
	}
	if ccAuth != "Bearer cc-secret-1" || !strings.HasPrefix(ccSession, "ses_") || ccUA != "cli" {
		t.Fatalf("commandcode headers auth=%q session=%q ua=%q", ccAuth, ccSession, ccUA)
	}
	if ccBody["model"] != "deepseek/deepseek-v4.1-flash" || ccBody["reasoning_effort"] != "high" {
		t.Fatalf("commandcode body = %#v", ccBody)
	}
	if zcodeBody["model"] != "GLM-5.3" || zcodeBody["reasoning_effort"] != "high" {
		t.Fatalf("zcode body = %#v", zcodeBody)
	}
	if thinking, _ := zcodeBody["thinking"].(map[string]any); thinking["type"] != "enabled" {
		t.Fatalf("zcode thinking = %#v", zcodeBody["thinking"])
	}
}

func TestGlobalRouterGatewayReasoningMismatchClampingAnd400Fallback(t *testing.T) {
	// Unit-test mapGlobalRouterEffort clamping & overrides first.
	if eff, strip := mapGlobalRouterEffort("max", "", []string{"low", "high"}, true); eff != "high" || strip {
		t.Fatalf("clamp max->high = %q strip=%v", eff, strip)
	}
	if eff, strip := mapGlobalRouterEffort("high", "low", []string{"low", "medium", "high"}, true); eff != "low" || strip {
		t.Fatalf("override high->low = %q strip=%v", eff, strip)
	}
	if eff, strip := mapGlobalRouterEffort("high", "off", []string{"low", "high"}, true); eff != "" || !strip {
		t.Fatalf("override off = %q strip=%v", eff, strip)
	}
	if eff, strip := mapGlobalRouterEffort("high", "", nil, true); eff != "" || !strip {
		t.Fatalf("known non-reasoning catalog = %q strip=%v", eff, strip)
	}

	p := globalRouterTestPaths(t)
	var firstReqBody map[string]any
	var secondAttempts []map[string]any
	var mu sync.Mutex

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = json.Unmarshal(raw, &firstReqBody)
		mu.Unlock()
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		mu.Lock()
		secondAttempts = append(secondAttempts, parsed)
		mu.Unlock()
		if _, hasEffort := parsed["reasoning_effort"]; hasEffort {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"Unsupported parameter: reasoning_effort"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: fallback-no-reasoning-ok\n\n")
	}))
	defer srvB.Close()

	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile), `{"providers":[
		{"id":"fixture-clamped","label":"Clamped","base_url":"`+srvA.URL+`","reasoning_format":"openai","models":[{"id":"vendor/m","name":"M","reasoning_levels":["low","high"]}]},
		{"id":"fixture-strict400","label":"Strict400","base_url":"`+srvB.URL+`","reasoning_format":"openai","models":[{"id":"vendor/m","name":"M"}]}
	]}`)
	provA, _ := registeredAPIKeyProvider(p, "fixture-clamped")
	provB, _ := registeredAPIKeyProvider(p, "fixture-strict400")
	if err := saveAPIKeyConfig(p, provA, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{ID: "k-a", APIKey: "sec-a", Enabled: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, provB, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{ID: "k-b", APIKey: "sec-b", Enabled: true}}}); err != nil {
		t.Fatal(err)
	}
	ws := setupGlobalRouterGatewayRegistry(t, p)
	model := GlobalRouterModel{
		ID: "mixed-reasoning", Name: "Mixed Reasoning", Kind: "api_pool", Enabled: true,
		Routes: []GlobalRouterRoute{
			{Provider: "fixture-clamped", Model: "vendor/m", Enabled: true},
			{Provider: "fixture-strict400", Model: "vendor/m", Enabled: true},
		},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	base, token, closeGateway, err := startGlobalRouterGateway(p, ws, model.ID, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()

	// Caller asks for "max": Provider A only supports ["low","high"] -> clamped to "high",
	// returns 429 -> Provider B rejects reasoning_effort with 400 -> gateway strips reasoning & retries -> 200 OK!
	req, _ := http.NewRequest(http.MethodPost, base+"/chat/completions",
		strings.NewReader(`{"model":"herdr-pool/mixed-reasoning","reasoning_effort":"max","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(raw) != "data: fallback-no-reasoning-ok\n\n" {
		t.Fatalf("response = %d %q", resp.StatusCode, raw)
	}
	mu.Lock()
	defer mu.Unlock()
	if firstReqBody["reasoning_effort"] != "high" {
		t.Fatalf("provider A reasoning_effort = %#v, want clamped \"high\"", firstReqBody["reasoning_effort"])
	}
	if len(secondAttempts) != 2 {
		t.Fatalf("provider B attempts = %d, want 2 (initial + stripped retry)", len(secondAttempts))
	}
	if secondAttempts[0]["reasoning_effort"] != "max" {
		t.Fatalf("provider B first attempt = %#v", secondAttempts[0])
	}
	if _, stillHas := secondAttempts[1]["reasoning_effort"]; stillHas {
		t.Fatalf("provider B retry still had reasoning_effort: %#v", secondAttempts[1])
	}
}

func TestGlobalRouterGatewayFailsOverOnRemovedModel404And400(t *testing.T) {
	p := globalRouterTestPaths(t)
	var hits404, hits400, hitsOK atomic.Int32

	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits404.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"message":"model not found"}}`)
	}))
	defer srv404.Close()
	srv400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits400.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"Unknown model: vendor/dead-2"}}`)
	}))
	defer srv400.Close()
	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsOK.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: healthy-route-ok\n\n")
	}))
	defer srvOK.Close()

	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile), `{"providers":[
		{"id":"fixture-dead404","label":"Dead404","base_url":"`+srv404.URL+`","reasoning_format":"openai","models":[{"id":"vendor/dead-1","name":"Dead1"}]},
		{"id":"fixture-dead400","label":"Dead400","base_url":"`+srv400.URL+`","reasoning_format":"openai","models":[{"id":"vendor/dead-2","name":"Dead2"}]},
		{"id":"fixture-live","label":"Live","base_url":"`+srvOK.URL+`","reasoning_format":"openai","models":[{"id":"vendor/live","name":"Live"}]}
	]}`)
	for _, item := range []struct{ prov, kid string }{
		{"fixture-dead404", "k-404"}, {"fixture-dead400", "k-400"}, {"fixture-live", "k-live"},
	} {
		pr, _ := registeredAPIKeyProvider(p, item.prov)
		if err := saveAPIKeyConfig(p, pr, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{ID: item.kid, APIKey: "sec-" + item.kid, Enabled: true}}}); err != nil {
			t.Fatal(err)
		}
	}
	ws := setupGlobalRouterGatewayRegistry(t, p)
	model := GlobalRouterModel{
		ID: "removed-failover", Name: "Removed Failover", Kind: "api_pool", Enabled: true,
		Routes: []GlobalRouterRoute{
			{Provider: "fixture-dead404", Model: "vendor/dead-1", Enabled: true},
			{Provider: "fixture-dead400", Model: "vendor/dead-2", Enabled: true},
			{Provider: "fixture-live", Model: "vendor/live", Enabled: true},
		},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, StrictJEV: true, Models: []GlobalRouterModel{model}}); err != nil {
		t.Fatal(err)
	}
	base, token, closeGateway, err := startGlobalRouterGateway(p, ws, model.ID, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()

	for reqNum := 1; reqNum <= 2; reqNum++ {
		req, _ := http.NewRequest(http.MethodPost, base+"/chat/completions",
			strings.NewReader(`{"model":"herdr-pool/removed-failover","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(raw) != "data: healthy-route-ok\n\n" {
			t.Fatalf("request %d = %d %q", reqNum, resp.StatusCode, raw)
		}
	}
	if hits404.Load() != 1 || hits400.Load() != 1 || hitsOK.Load() != 2 {
		t.Fatalf("hits 404=%d 400=%d ok=%d, want 1/1/2 (dead routes cached after first failure)", hits404.Load(), hits400.Load(), hitsOK.Load())
	}
	snap, err := (apipool.Store{DataDir: p.DataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if block := snap.Blocked("fixture-dead404", "", "vendor/dead-1", time.Now()); block.Until.IsZero() || !block.Shared {
		t.Fatalf("expected shared model-unavailable block for 404 route, got %+v", block)
	}
}

func TestGlobalRouterGatewayProvider400FailoverTemperatureStripAndSanitizedDetail(t *testing.T) {
	// 1. Provider-specific 400 (privacy/region/usage-limit) fails over, and subq-savant strips temperature.
	p := globalRouterTestPaths(t)
	var secondBody map[string]any
	srvPrivacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This free model trains on request data; enable opt-in"}}`)
	}))
	defer srvPrivacy.Close()
	srvSavant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &secondBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: savant-ok\n\n")
	}))
	defer srvSavant.Close()
	srvTerminal400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"malformed tool schema near sec-term-secret"}}`)
	}))
	defer srvTerminal400.Close()

	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile), `{"providers":[
		{"id":"fixture-privacy","label":"Privacy","base_url":"`+srvPrivacy.URL+`","reasoning_format":"openai","models":[{"id":"subq-savant-1.4-free","name":"Savant"}]},
		{"id":"fixture-savant","label":"Savant","base_url":"`+srvSavant.URL+`","reasoning_format":"openai","models":[{"id":"subq-savant-1.4-free","name":"Savant"}]},
		{"id":"fixture-term400","label":"Term400","base_url":"`+srvTerminal400.URL+`","reasoning_format":"openai","models":[{"id":"vendor/m","name":"M"}]}
	]}`)
	for _, item := range []struct{ prov, kid, sec string }{
		{"fixture-privacy", "k-priv", "sec-priv"},
		{"fixture-savant", "k-sav", "sec-sav"},
		{"fixture-term400", "k-term", "sec-term-secret"},
	} {
		pr, _ := registeredAPIKeyProvider(p, item.prov)
		if err := saveAPIKeyConfig(p, pr, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{ID: item.kid, APIKey: item.sec, Enabled: true}}}); err != nil {
			t.Fatal(err)
		}
	}
	ws := setupGlobalRouterGatewayRegistry(t, p)
	models := []GlobalRouterModel{
		{
			ID: "subq-savant-1.4-free", Name: "SubQ Savant 1.4 Free", Kind: "api_pool", Enabled: true,
			Routes: []GlobalRouterRoute{
				{Provider: "fixture-privacy", Model: "subq-savant-1.4-free", Enabled: true},
				{Provider: "fixture-savant", Model: "subq-savant-1.4-free", Enabled: true},
			},
		},
		{
			ID: "terminal-400", Name: "Terminal 400", Kind: "api_pool", Enabled: true,
			Routes: []GlobalRouterRoute{
				{Provider: "fixture-term400", Model: "vendor/m", Enabled: true},
			},
		},
	}
	if err := saveGlobalRouterConfig(p, GlobalRouterConfig{Version: 1, StrictJEV: true, Models: models}); err != nil {
		t.Fatal(err)
	}

	base1, token1, close1, err := startGlobalRouterGateway(p, ws, "subq-savant-1.4-free", NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer close1()
	req1, _ := http.NewRequest(http.MethodPost, base1+"/chat/completions",
		strings.NewReader(`{"model":"herdr-pool/subq-savant-1.4-free","temperature":0.7,"messages":[{"role":"user","content":"hi"}]}`))
	req1.Header.Set("Authorization", "Bearer "+token1)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	raw1, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || string(raw1) != "data: savant-ok\n\n" {
		t.Fatalf("privacy failover response = %d %q", resp1.StatusCode, raw1)
	}
	if _, hasTemp := secondBody["temperature"]; hasTemp {
		t.Fatalf("expected temperature stripped for subq-savant, got %#v", secondBody)
	}

	// 2. Genuine client 400 returns sanitized detail and redacts echoed secret.
	base2, token2, close2, err := startGlobalRouterGateway(p, ws, "terminal-400", NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer close2()
	req2, _ := http.NewRequest(http.MethodPost, base2+"/chat/completions",
		strings.NewReader(`{"model":"herdr-pool/terminal-400","messages":[{"role":"user","content":"hi"}]}`))
	req2.Header.Set("Authorization", "Bearer "+token2)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	raw2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("terminal 400 status = %d %q", resp2.StatusCode, raw2)
	}
	if !strings.Contains(string(raw2), "malformed tool schema") || strings.Contains(string(raw2), "sec-term-secret") || !strings.Contains(string(raw2), "[redacted]") {
		t.Fatalf("expected sanitized & redacted 400 body, got %q", raw2)
	}
}
