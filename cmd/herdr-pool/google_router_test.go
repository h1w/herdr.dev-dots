package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
)

const googleTestModel = "google/gemini-4-hydrogen"
const googleTestPath = "/v1beta/models/gemini-4-hydrogen:streamGenerateContent?alt=sse"
const googleQuotaReply = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Please retry in 17h30m16.387216036s.","details":[
{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier","quotaDimensions":{"location":"global","model":"gemini-4-hydrogen"},"quotaValue":"20"}]},
{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"63016s"}]}}`

type googleTestTransport func(*http.Request) (*http.Response, error)

func (f googleTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func newGoogleRouteFixture(t *testing.T) (apiRoute, Registry, APIKeyConfig) {
	t.Helper()
	p := routerTestPaths(t)
	p.DataDir = t.TempDir()
	p.RegistryFile = filepath.Join(p.ConfigDir, "accounts.json")
	p.HarnessesDir, p.OrchestratorsDir, p.LeasesDir = t.TempDir(), t.TempDir(), t.TempDir()
	reg := defaultRegistry()
	reg.Proxies = []ProxyEntry{{ID: "fixture-proxy", URL: "socks5://127.0.0.1:1234"}}
	cfg := APIKeyConfig{Keys: []APIKeyEntry{
		{ID: "gai-1", APIKey: "private-1", AllowHerdr: true, QuotaProject: "a", EnabledModels: []string{googleTestModel}},
		{ID: "gai-2", APIKey: "private-2", AllowHerdr: true, QuotaProject: "a"},
		{ID: "gai-3", APIKey: "private-3", AllowHerdr: true, QuotaProject: "b", ProxyID: "fixture-proxy"},
		{ID: "gai-4", APIKey: "hindsight-only", Enabled: true},
		{ID: "gai-5", APIKey: "excluded-by-space", AllowHerdr: true},
		{ID: "gai-6", APIKey: "excluded-at-launch", AllowHerdr: true},
	}}
	reg.setOpenCodeAPIAccounts(googleStudioKeys, cfg)
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	sp := defaultSpacePolicy("test")
	sp.UseDefaultAccounts = false
	sp.AllowedAccounts = []string{"gai-1", "gai-2", "gai-3", "gai-4", "gai-6"}
	reg.Spaces[ws.SpaceKey] = sp
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	model := ModelInfoSnap{ID: googleTestModel}
	if err := saveWorkerAPICatalog(p, googleStudioKeys, []ModelInfoSnap{model, {ID: "google/gemini-other"}}); err != nil {
		t.Fatal(err)
	}
	route := newAPIRoute(p, ws, reg, resolveWorkspacePolicy(reg, nil, ws), googleStudioKeys, "gai-1", false, map[string]bool{"gai-6": true}, model, "")
	if !slices.Equal(route.allowed, []string{"gai-1", "gai-2", "gai-3"}) {
		t.Fatalf("incorrect launch grant: %v", route.allowed)
	}
	return route, reg, cfg
}

func callGoogleGateway(g *apiGateway, path, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"contents":[]}`))
	r.Header.Set("x-goog-api-key", token)
	r.Header.Set("x-goog-user-project", "ignore-me")
	r.Header.Set("Authorization", "Bearer ignore-me")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestGoogleQuotaSameSessionFallbackAndJEV(t *testing.T) {
	route, reg, _ := newGoogleRouteFixture(t)
	const body = "data: {\"usageMetadata\":{\"promptTokenCount\":17}}\n\n"
	var sent []string
	g := apiGateway{route: route, token: "fixture-nonce", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		if string(raw) != `{"contents":[]}` || req.URL.String() != hindroute.GoogleGeminiBaseURL+"/models/gemini-4-hydrogen:streamGenerateContent?alt=sse" ||
			req.Header.Get("Authorization") != "" || req.Header.Get("x-goog-user-project") != "" {
			t.Fatal("unexpected target, headers or changed body")
		}
		secret := req.Header.Get("x-goog-api-key")
		sent = append(sent, secret)
		if secret == "private-1" {
			return &http.Response{StatusCode: 429, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(googleQuotaReply))}, nil
		}
		proxy, _ := req.Context().Value(apiProxyContextKey{}).(*url.URL)
		if secret != "private-3" || proxy == nil || proxy.Host != "127.0.0.1:1234" {
			t.Fatal("wrong fallback or proxy")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "Set-Cookie": {"private-3"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	started := time.Now()
	for i := 0; i < 2; i++ {
		w := callGoogleGateway(&g, googleTestPath+"&key=forged&userProject=other", g.token)
		if w.Code != 200 || w.Body.String() != body || !w.Flushed || w.Header().Get("Set-Cookie") != "" {
			t.Fatalf("stream: %d %q", w.Code, w.Body.String())
		}
	}
	if !slices.Equal(sent, []string{"private-1", "private-3", "private-3"}) {
		t.Fatal("replayed a request on a blocked project")
	}
	p := route.paths
	st := assemblePoolStatus(p, reg, nil, nil, nil)
	for _, acc := range st.Accounts {
		if acc.ID == "gai-1" || acc.ID == "gai-2" {
			if len(acc.QuotaUsage) != 2 || acc.QuotaUsage[1].Limits["rpd"] != 20 || len(acc.QuotaUsage[1].Accounts) != 0 {
				t.Fatalf("grouped usage missing or exposes group members: %+v", acc.QuotaUsage)
			}
			cd := acc.ModelCooldowns[googleTestModel]
			reset, err := time.Parse(time.RFC3339, cd.ResetTime)
			if err != nil || reset.Sub(started) < 17*time.Hour || !strings.Contains(cd.Reason, "RPD limit 20") || len(acc.ModelCooldowns) != 1 {
				t.Errorf("cooldown: %+v", acc.ModelCooldowns)
			}
		} else if acc.ID == "gai-3" && (len(acc.QuotaUsage) != 2 || acc.QuotaUsage[1].Local["rpd"] != 2 || acc.QuotaUsage[1].Local["tpd"] != 34) {
			t.Fatalf("local usage missing: %+v", acc.QuotaUsage)
		} else if len(acc.ModelCooldowns) > 0 {
			t.Fatal("other project was blocked")
		}
	}
	sp := resolveWorkspacePolicy(reg, nil, route.ws)
	sp.AllowedAccounts = []string{"gai-1", "gai-2", "gai-3"}
	snaps := fetchAllQuotaSnapshots(st)
	ranked, _, _ := rankCandidatesForModel(reg, st, snaps, sp, "opencode", "", googleTestModel, nil, nil)
	if len(ranked) != 1 || ranked[0].AccountID != "gai-3" {
		t.Fatalf("healthy candidates: %v", ranked)
	}
	st.Profiles = []ProfileInfo{{ID: "opencode/developer", Harness: "opencode", Name: "developer", Enabled: true}}
	sp.AllowedProfiles = []string{"opencode/developer"}
	cat := buildOrchestratorCatalog(reg, st, snaps, sp, "", "", map[string]bool{"gai-3": true}, nil)
	if len(cat.ModelsByHarness) != 0 || cat.EarliestResetTime == "" {
		t.Fatalf("JEV still sees exhausted model: %+v", cat)
	}
	for _, data := range []any{st, cat} {
		raw, _ := json.Marshal(data)
		if strings.Contains(string(raw), "private-") || strings.Contains(string(raw), "fixture-nonce") {
			t.Fatal("credential leaked in routing output")
		}
	}
}

func TestGoogleGatewayAuthorizationAndLivePolicy(t *testing.T) {
	route, reg, cfg := newGoogleRouteFixture(t)
	policy := resolveWorkspacePolicy(reg, nil, route.ws)
	pinned := newAPIRoute(route.paths, route.ws, reg, policy, googleStudioKeys, "gai-2", true, nil, route.model, "")
	if !slices.Equal(pinned.allowed, []string{"gai-2"}) {
		t.Fatal("explicit account got a pool")
	}
	policy.EffectiveDisabledEfforts = map[string]map[string][]string{"gai-1": {googleTestModel: {"high"}}}
	if allowsAPIModel(policy, "gai-1", ModelInfoSnap{ID: googleTestModel, ReasoningLevels: []string{"high", "low"}}, "high") {
		t.Fatal("disabled effort was allowed")
	}
	g := apiGateway{route: route, token: "nonce", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("disallowed traffic reached upstream")
		return nil, nil
	})}}
	for _, test := range []struct {
		path, token string
		want        int
	}{
		{googleTestPath, "", 401}, {googleTestPath, "other", 401}, {"/v1beta/models/gemini-other:generateContent", "nonce", 403}, {"/v1beta/files", "nonce", 403},
	} {
		if w := callGoogleGateway(&g, test.path, test.token); w.Code != test.want {
			t.Fatalf("got %d want %d", w.Code, test.want)
		}
	}
	cfg.Keys[0].AllowHerdr = false
	cfg.Keys[1].AllowHerdr = false
	cfg.Keys[2].ProxyID = "missing"
	// gai-4 remains disabled; it is in this Space's custom list, so enabling it
	// here would correctly make it eligible on the running route.
	if err := saveAPIKeyConfig(route.paths, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	if w := callGoogleGateway(&g, googleTestPath, g.token); w.Code != 403 {
		t.Fatalf("revoked routes: %d", w.Code)
	}
}

func TestSpaceKeyModeNarrowsEstablishedAndPinnedGatewayRoutes(t *testing.T) {
	route, reg, _ := newGoogleRouteFixture(t)
	if !slices.Equal(route.allowed, []string{"gai-1", "gai-2", "gai-3"}) {
		t.Fatalf("fixture auto route = %v", route.allowed)
	}
	sp := reg.Spaces[route.ws.SpaceKey]
	sp.APIKeyModes = map[string]string{"gai-1": "off", "gai-2": "separate"}
	reg.Spaces[route.ws.SpaceKey] = sp
	custom := apiKeyProvider{ID: "fixture-compatible", Label: "Fixture Compatible", Prefix: "fix", OpenCode: true}
	customConfig := APIKeyConfig{Keys: []APIKeyEntry{{ID: "fix-1", APIKey: "fixture-custom", Enabled: true, AllowHerdr: true}}}
	reg.setOpenCodeAPIAccounts(custom, customConfig)
	if err := saveAPIKeyConfig(route.paths, custom, customConfig); err != nil {
		t.Fatal(err)
	}
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	policy := resolveWorkspacePolicy(reg, nil, route.ws)
	st := assemblePoolStatus(route.paths, reg, nil, nil, nil)
	idx := slices.IndexFunc(st.Accounts, func(a AccountStatus) bool { return a.ID == "gai-1" })
	if idx < 0 || st.Accounts[idx].ProviderLabel != googleStudioKeys.Label {
		t.Fatalf("built-in provider label missing from status: %+v", st.Accounts)
	}
	idx = slices.IndexFunc(st.Accounts, func(a AccountStatus) bool { return a.ID == "fix-1" })
	if idx < 0 || st.Accounts[idx].ProviderLabel != custom.Label {
		t.Fatalf("registered provider label missing from status: %+v", st.Accounts)
	}
	pinned := newAPIRoute(route.paths, route.ws, reg, policy, googleStudioKeys, "gai-2", true, nil, route.model, "")
	if !slices.Equal(pinned.allowed, []string{"gai-2"}) {
		t.Fatalf("Space Separate key was not explicitly routable: %v", pinned.allowed)
	}
	checkCredentials := func(got apiRoute, want ...string) {
		t.Helper()
		ids, _, err := got.credentials()
		if err != nil || !slices.Equal(ids, want) {
			t.Fatalf("refreshed credentials %v, want %v, err=%v", ids, want, err)
		}
	}
	// The live Space restriction immediately removes gai-2 from refresh and
	// failover, even though its launch snapshot included it.
	checkCredentials(route, "gai-3")
	checkCredentials(pinned, "gai-2")
	// Both routes and the activity panel must agree when a Space pauses a
	// provider's pool without pausing its separately assigned manual key.
	monitor := newActivityMonitor(route)
	sp.APIPoolHerdrEnabled = map[string]bool{googleStudioKeys.ID: false}
	reg.Spaces[route.ws.SpaceKey] = sp
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	checkCredentials(route)
	checkCredentials(pinned, "gai-2")
	if rows := monitor.snapshot(nil, nil).Accounts; len(rows) != 0 {
		t.Fatalf("fully paused Space still shows eligible Google keys: %+v", rows)
	}
	sp.APIPoolHerdrEnabled = nil
	sp.APISeparateHerdrEnabled = map[string]bool{"gai-2": false}
	reg.Spaces[route.ws.SpaceKey] = sp
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	checkCredentials(route, "gai-3")
	checkCredentials(pinned)
	if rows := monitor.snapshot(nil, nil).Accounts; len(rows) != 1 || rows[0].ID != "gai-3" || rows[0].Reason != "" {
		t.Fatalf("resumed Space did not restore the eligible Google key: %+v", rows)
	}
	sp.APISeparateHerdrEnabled = nil
	sp.APIKeyModes["gai-2"] = "off"
	reg.Spaces[route.ws.SpaceKey] = sp
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	checkCredentials(pinned)
}

func TestGooglePoolMembershipAndPinnedRoutes(t *testing.T) {
	running, reg, cfg := newGoogleRouteFixture(t)
	cfg.Keys[1].ManualOnly = true
	cfg.Keys[1].Enabled = true // The independent Hindsight permission is unchanged.
	if err := saveAPIKeyConfig(running.paths, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	reg.setOpenCodeAPIAccounts(googleStudioKeys, cfg)
	policy := resolveWorkspacePolicy(reg, nil, running.ws)
	st := assemblePoolStatus(running.paths, reg, nil, nil, nil)
	i := slices.IndexFunc(st.Accounts, func(a AccountStatus) bool { return a.ID == "gai-2" })
	if i < 0 || !st.Accounts[i].ManualOnly || !st.Accounts[i].AllowHerdr || !slices.Contains(policy.AllowedAccounts, "gai-2") {
		t.Fatal("account status or Space policy lost the manual-only permission")
	}
	if slices.Contains(policy.AllowedAccounts, "gai-4") {
		t.Fatal("Space allowlist overrode the key's Herdr Off mode")
	}
	exclude := map[string]bool{"gai-6": true}
	pooled := newAPIRoute(running.paths, running.ws, reg, policy, googleStudioKeys, "gai-1", false, exclude, running.model, "")
	pinned := newAPIRoute(running.paths, running.ws, reg, policy, googleStudioKeys, "gai-2", true, nil, running.model, "")
	if !slices.Equal(pooled.allowed, []string{"gai-1", "gai-3"}) || !slices.Equal(pinned.allowed, []string{"gai-2"}) {
		t.Fatalf("launch grants: pool %v, explicit %v", pooled.allowed, pinned.allowed)
	}
	check := func(route apiRoute, want ...string) {
		t.Helper()
		got, _, err := route.credentials()
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("credentials: %v, want %v, err %v", got, want, err)
		}
	}
	check(running, "gai-1", "gai-3")
	check(pinned, "gai-2")
	if active, _ := cfg.effective(googleStudioKeys); !slices.ContainsFunc(active, func(k APIKeyEntry) bool { return k.ID == "gai-2" }) {
		t.Fatal("manual Herdr mode disabled Hindsight")
	}
	cfg.Keys[1].AllowHerdr = false
	if err := saveAPIKeyConfig(running.paths, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	check(pinned)
	cfg.Keys[1].AllowHerdr, cfg.Keys[1].ManualOnly = true, false
	if err := saveAPIKeyConfig(running.paths, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	check(pooled, "gai-1", "gai-2", "gai-3")
	check(pinned, "gai-2")
}

func TestGoogleLivePoolMembershipUsesCurrentSpaceGrantAndLaunchExclusions(t *testing.T) {
	route, reg, cfg := newGoogleRouteFixture(t)
	policy := resolveWorkspacePolicy(reg, nil, route.ws)
	if got := spaceExcludedPoolKeys(reg, policy, googleStudioKeys.ID); got != 1 {
		t.Fatalf("custom Space excluded Pool key count = %d, want 1", got)
	}
	// The UI indicator follows configured Pool mode while global access is
	// paused. HerdrPaused keeps that configured mode visible in the registry.
	for i := range reg.OpenCodeAPIAccounts {
		if reg.OpenCodeAPIAccounts[i].ID == "gai-5" {
			reg.OpenCodeAPIAccounts[i].AllowHerdr = false
			reg.OpenCodeAPIAccounts[i].HerdrPaused = true
		}
	}
	if got := spaceExcludedPoolKeys(reg, policy, googleStudioKeys.ID); got != 1 {
		t.Fatalf("paused configured Pool key count = %d, want 1", got)
	}
	exclude := map[string]bool{"gai-3": true, "gai-6": true}
	pooled := newAPIRoute(route.paths, route.ws, reg, policy, googleStudioKeys, "gai-1", false, exclude, route.model, "")
	pinned := newAPIRoute(route.paths, route.ws, reg, policy, googleStudioKeys, "gai-2", true, nil, route.model, "")
	// The caller may reuse its exclusion map after route construction.
	exclude["gai-3"] = false

	check := func(got apiRoute, want ...string) {
		t.Helper()
		ids, _, err := got.credentials()
		if err != nil || !slices.Equal(ids, want) {
			t.Fatalf("credentials %v, want %v, err=%v", ids, want, err)
		}
	}
	check(pooled, "gai-1", "gai-2") // Exclusions persist; separate is not a pool grant.
	check(pinned, "gai-2")
	if ids, _, excluded, err := pinned.resolveCredentials(); err != nil || len(ids) != 1 || ids[0] != "gai-2" || excluded != 0 {
		t.Fatalf("pinned credential resolution = %v, excluded=%d, err=%v", ids, excluded, err)
	}

	// A key newly enabled and explicitly present in the custom Space list joins
	// this existing pool route. The same key remains excluded until that list is
	// explicitly amended.
	cfg.Keys[4].AllowHerdr = false
	if err := saveAPIKeyConfig(route.paths, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	check(pooled, "gai-1", "gai-2")
	cfg.Keys[4].AllowHerdr = true
	if err := saveAPIKeyConfig(route.paths, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	check(pooled, "gai-1", "gai-2")
	sp := reg.Spaces[route.ws.SpaceKey]
	sp.AllowedAccounts = append(sp.AllowedAccounts, "gai-5")
	cfg.Keys = append(cfg.Keys, APIKeyEntry{ID: "gai-7", APIKey: "private-7", AllowHerdr: true})
	reg.Spaces[route.ws.SpaceKey] = sp
	if err := saveAPIKeyConfig(route.paths, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	check(pooled, "gai-1", "gai-2", "gai-5")
	check(pinned, "gai-2")
	sp.AllowedAccounts = append(sp.AllowedAccounts, "gai-7")
	reg.Spaces[route.ws.SpaceKey] = sp
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	check(pooled, "gai-1", "gai-2", "gai-5", "gai-7")

	// Revocation is immediate; restoring the current grant and key permission
	// makes the key eligible again without changing the route's launch snapshot.
	cfg.Keys[4].AllowHerdr = false
	if err := saveAPIKeyConfig(route.paths, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	check(pooled, "gai-1", "gai-2", "gai-7")
	cfg.Keys[4].AllowHerdr = true
	if err := saveAPIKeyConfig(route.paths, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	check(pooled, "gai-1", "gai-2", "gai-5", "gai-7")
	if len(pooled.allowed) != 2 || !slices.Equal(pooled.allowed, []string{"gai-1", "gai-2"}) {
		t.Fatalf("live membership mutated launch grant: %v", pooled.allowed)
	}
	invalidLaunch := pooled
	invalidLaunch.allowed = nil
	if ids, _, err := invalidLaunch.credentials(); err != nil || len(ids) != 0 {
		t.Fatalf("empty launch grant was repaired by live membership: ids=%v err=%v", ids, err)
	}
}

func TestGoogleLivePoolMembershipUsesExactSpaceIDPolicy(t *testing.T) {
	route, reg, _ := newGoogleRouteFixture(t)
	route.ws.SpaceID = "space-router-exact"
	sp := defaultSpacePolicy("ID policy")
	sp.UseDefaultAccounts = false
	sp.AllowedAccounts = []string{"gai-1", "gai-3"}
	reg.Spaces[spaceIDPolicyKey(route.ws.SpaceID)] = sp
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	policy := resolveWorkspacePolicy(reg, nil, route.ws)
	route = newAPIRoute(route.paths, route.ws, reg, policy, googleStudioKeys, "gai-1", false, nil, route.model, "")
	if !slices.Equal(route.allowed, []string{"gai-1", "gai-3"}) {
		t.Fatalf("initial ID policy grant = %v", route.allowed)
	}

	sp.AllowedAccounts = []string{"gai-1"}
	reg.Spaces[spaceIDPolicyKey(route.ws.SpaceID)] = sp
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	ids, _, err := route.credentials()
	if err != nil || !slices.Equal(ids, []string{"gai-1"}) {
		t.Fatalf("live ID policy credentials = %v, err=%v", ids, err)
	}
	if got := spaceExcludedPoolKeys(reg, resolveWorkspacePolicy(reg, nil, route.ws), googleStudioKeys.ID); got != 4 {
		t.Fatalf("ID policy excluded Pool key count = %d, want 4", got)
	}
}

func TestGoogleDefaultIndependentProjectsAndRevocationDuringFailover(t *testing.T) {
	route, _, cfg := newGoogleRouteFixture(t)
	for i := range cfg.Keys {
		cfg.Keys[i].QuotaProject = ""
	}
	if err := saveAPIKeyConfig(route.paths, googleStudioKeys, cfg); err != nil {
		t.Fatal(err)
	}
	var sent []string
	g := &apiGateway{route: route, token: "nonce", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
		secret := req.Header.Get("x-goog-api-key")
		sent = append(sent, secret)
		if len(sent) == 4 {
			// The user moved key 2 to Separate while project 1 was
			// responding. The very same request must go to 3.
			cfg.Keys[1].ManualOnly = true
			if err := saveAPIKeyConfig(route.paths, googleStudioKeys, cfg); err != nil {
				t.Fatal(err)
			}
			return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(googleQuotaReply))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	for i := 0; i < 5; i++ {
		w := callGoogleGateway(g, "/v1beta/models/gemini-4-hydrogen:generateContent", g.token)
		if w.Code != 200 {
			t.Fatalf("request %d failed with %d", i+1, w.Code)
		}
	}
	if !slices.Equal(sent, []string{"private-1", "private-2", "private-3", "private-1", "private-3", "private-3"}) {
		t.Fatalf("unexpected rotation across independent projects %v", sent)
	}
}

func TestGoogleGatewayExhaustionAndNoReplay(t *testing.T) {
	for _, code := range []int{429, 302, 400, 401, 403, 408, 500, 502, 503, 504, 0} {
		route, _, _ := newGoogleRouteFixture(t)
		calls := 0
		g := apiGateway{route: route, token: "nonce", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
			calls++
			if code == 0 {
				return nil, errors.New("private-network-message")
			}
			return &http.Response{StatusCode: code, Header: http.Header{"Retry-After": {"120"}}, Body: io.NopCloser(strings.NewReader("private-1"))}, nil
		})}}
		w := callGoogleGateway(&g, googleTestPath, g.token)
		if strings.Contains(w.Body.String(), "private-") {
			t.Fatal("untrusted response leaked")
		}
		if code == 429 {
			if w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" || w.Header().Get("Retry-After") != "" || !strings.Contains(w.Body.String(), "Earliest reset") {
				t.Fatalf("missing terminal reset: %d %q", w.Code, w.Body.String())
			}
			w = callGoogleGateway(&g, googleTestPath, g.token)
			if w.Code != 400 || calls != 2 {
				t.Fatalf("all cooling: HTTP %d after %d calls", w.Code, calls)
			}
		} else if apipool.IsKeyFailure(code) || code == 0 {
			if calls != 3 || w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" || w.Header().Get("Retry-After") != "" {
				t.Fatalf("status %d: %d calls returned %d", code, calls, w.Code)
			}
		} else if calls != 1 || w.Code != code || w.Header().Get("X-Should-Retry") != "false" {
			t.Fatalf("non-failover status %d: %d calls returned %d", code, calls, w.Code)
		}
	}
}

func TestGoogle503FailuresArePerKeyAndExhaustWithoutRetryHints(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	var sent []string
	g := &apiGateway{route: route, token: "nonce", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
		sent = append(sent, req.Header.Get("x-goog-api-key"))
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("private-1"))}, nil
	})}}
	for i := 0; i < 2; i++ {
		w := callGoogleGateway(g, googleTestPath, g.token)
		if w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" || w.Header().Get("Retry-After") != "" ||
			strings.Contains(w.Body.String(), "private-") || strings.Contains(w.Body.String(), "RESOURCE_EXHAUSTED") {
			t.Fatalf("wrong error after attempt %d: %d %q", i, w.Code, w.Body.String())
		}
	}
	if !slices.Equal(sent, []string{"private-1", "private-3", "private-2"}) {
		t.Fatal("expected one attempt per eligible key")
	}
	state, err := (apipool.Store{DataDir: route.paths.DataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"gai-1", "gai-2", "gai-3"} {
		block := state.Blocked(googleStudioKeys.ID, id, "gemini-4-hydrogen", time.Now())
		if block.Status != http.StatusServiceUnavailable || !strings.Contains(block.Reason(), "503") {
			t.Fatalf("key %s missing temporary failure: %+v", id, block)
		}
	}
}

func TestGoogleExhaustionUsesStrongestPerAccountReset(t *testing.T) {
	route, _, cfg := newGoogleRouteFixture(t)
	now := time.Now()
	apiStore := apipool.Store{DataDir: route.paths.DataDir}
	quotaStore := geminiquota.Store{DataDir: route.paths.DataDir}
	projectLimit := geminiquota.Violation{Window: "rpd", Limit: 20, Until: now.Add(time.Hour), ProjectWide: true, FreeTier: true}
	calls := 0
	g := apiGateway{route: route, token: "nonce", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Header.Get("x-goog-api-key") != cfg.Keys[0].APIKey {
			t.Fatalf("first attempt used unexpected key %q", req.Header.Get("x-goog-api-key"))
		}
		if _, err := apiStore.ObserveKeyFailure(googleStudioKeys.ID, cfg.Keys[2].ID, "gemini-4-hydrogen", now, http.StatusServiceUnavailable,
			http.Header{"Retry-After": {"1800"}}); err != nil {
			t.Fatal(err)
		}
		if err := quotaStore.Observe(geminiquota.Key{ID: cfg.Keys[0].ID, Project: "a"}, "gemini-4-hydrogen", now, []geminiquota.Violation{projectLimit}); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Retry-After": {"15"}}, Body: io.NopCloser(strings.NewReader("temporary failure"))}, nil
	})}}
	w := callGoogleGateway(&g, googleTestPath, g.token)
	if calls != 1 || w.Code != http.StatusBadRequest || w.Header().Get("X-Should-Retry") != "false" || w.Header().Get("Retry-After") != "" {
		t.Fatalf("failover did not stop at the two stronger blocks: %d calls, HTTP %d", calls, w.Code)
	}
	var response struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	_, resetText, _ := strings.Cut(response.Error.Message, ". Earliest reset ")
	reset, err := time.Parse(time.RFC3339, resetText)
	if err != nil || reset.Sub(now) < 29*time.Minute || reset.Sub(now) > 31*time.Minute {
		t.Fatalf("terminal reset does not reflect the earliest account-ready time: %q", response.Error.Message)
	}
}

func TestGoogleGatewayNetworkModesAndStaging(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	for mode, prefix := range map[string]string{NetModeHost: "http://127.0.0.1:", NetModeIsolated: "http://169.254.1.2:", NetModeOffline: "http://127.0.0.1:0/"} {
		base, token, closeGateway, err := startAPIGateway(route, mode)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(base, prefix) || token == "" || strings.Contains(token, "private-") {
			t.Fatalf("bad gateway for %s", mode)
		}
		if mode == NetModeHost {
			res, err := http.Post(base+"/models/gemini-4-hydrogen:generateContent", "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != 401 {
				t.Fatal("listener must require run token")
			}
		}
		closeGateway()
		provider := googleStudioKeys
		provider.BaseURL = base
		path := filepath.Join(t.TempDir(), "opencode.json")
		routerTestFile(t, path, "{}")
		if err := stageOpencodeAPIConfig(path, provider, route.model); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), base) || strings.Contains(string(data), token) || strings.Contains(string(data), "private-") {
			t.Fatal("staged URL/credential mismatch")
		}
	}
}

func TestGoogleGatewayStreamErrorNeverReplays(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	calls := 0
	g := &apiGateway{route: route, token: "nonce", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		calls++
		body := io.MultiReader(strings.NewReader("data: {}\n\n"), iotest.ErrReader(io.ErrUnexpectedEOF))
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body)}, nil
	})}}
	defer func() {
		if got := recover(); got != http.ErrAbortHandler || calls != 1 {
			t.Fatalf("want stream aborted after one attempt, got %v after %d", got, calls)
		}
	}()
	callGoogleGateway(g, googleTestPath, g.token)
}

func TestGoogleQuotaCorruptFilePreventsLaunch(t *testing.T) {
	route, reg, _ := newGoogleRouteFixture(t)
	store := geminiquota.Store{DataDir: route.paths.DataDir}
	routerTestFile(t, filepath.Join(store.DataDir, "quotas", "google-ai-studio.json"), "{broken")
	st := assemblePoolStatus(route.paths, reg, nil, nil, nil)
	ranked, _, _ := rankAccountsForHarness(reg, st, fetchAllQuotaSnapshots(st), resolveWorkspacePolicy(reg, nil, route.ws), "opencode", nil, nil)
	if len(ranked) != 0 {
		t.Fatal("bad quota state was treated as available")
	}
}

func TestGoogleWorker503RecordsSharedGeminiquotaOutage(t *testing.T) {
	route, reg, _ := newGoogleRouteFixture(t)
	policy := resolveWorkspacePolicy(reg, nil, route.ws)
	pinned := newAPIRoute(route.paths, route.ws, reg, policy, googleStudioKeys, "gai-1", true, nil, route.model, "")
	started := time.Now()
	g := apiGateway{route: pinned, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		return fixtureReply(http.StatusServiceUnavailable, "private-upstream-detail"), nil
	})}}
	if w := callGoogleGateway(&g, googleTestPath, g.token); w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "private-upstream-detail") {
		t.Fatalf("unexpected 503 response: %d %q", w.Code, w.Body.String())
	}
	state, err := (geminiquota.Store{DataDir: route.paths.DataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	blocked := state.Blocked(geminiquota.Key{ID: "gai-1", Project: "a"}, googleTestModel, started)
	if blocked.Window != "unavailable" || !blocked.Until.After(started) {
		t.Fatalf("worker 503 missing from shared geminiquota state: %+v", blocked)
	}
}
