package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"herdr-pool/internal/hindroute"
)

// failoverLoopbackFixture builds a synthetic custom compatible provider with
// keys that all share the same (empty) proxy configuration.
func failoverLoopbackFixture(t *testing.T, upstream string, keys int) (apiRoute, APIKeyConfig) {
	t.Helper()
	p := routerTestPaths(t)
	p.DataDir = t.TempDir()
	p.RegistryFile = filepath.Join(p.ConfigDir, "accounts.json")
	p.HarnessesDir, p.OrchestratorsDir, p.LeasesDir = t.TempDir(), t.TempDir(), t.TempDir()
	routerTestFile(t, filepath.Join(p.ConfigDir, hindroute.ProvidersFile),
		fmt.Sprintf(`{"providers":[{"id":"fixture-loop","label":"Fixture Loop","base_url":%q,"models":[{"id":%q}]}]}`, upstream, sampleAPIModel))
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	provider, err := registeredAPIKeyProvider(p, "fixture-loop")
	if err != nil {
		t.Fatal(err)
	}
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), explicitSpace: true}
	sp := defaultSpacePolicy("test")
	sp.UseDefaultAccounts = false
	cfg := APIKeyConfig{}
	for i := 1; i <= keys; i++ {
		id := fmt.Sprintf("loop-%02d", i)
		cfg.Keys = append(cfg.Keys, APIKeyEntry{
			ID: id, APIKey: "test-" + id, AllowHerdr: true, Enabled: true,
			EnabledModels: []string{provider.ID + "/" + sampleAPIModel},
		})
		sp.AllowedAccounts = append(sp.AllowedAccounts, id)
	}
	if err := saveAPIKeyConfig(p, provider, cfg); err != nil {
		t.Fatal(err)
	}
	reg.setOpenCodeAPIAccounts(provider, cfg)
	reg.Spaces[ws.SpaceKey] = sp
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	route := newAPIRoute(p, ws, reg, resolveWorkspacePolicy(reg, nil, ws), provider, cfg.Keys[0].ID, false, nil,
		ModelInfoSnap{ID: provider.ID + "/" + sampleAPIModel}, "")
	if len(route.allowed) != keys {
		t.Fatalf("route has %d keys, want %d: %v", len(route.allowed), keys, route.allowed)
	}
	return route, cfg
}

// failoverCall runs the production gateway handler synchronously and reports a
// recovered stream abort separately from the recorded response.
func failoverCall(t *testing.T, g *apiGateway, path, body string) (*httptest.ResponseRecorder, any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+g.token)
	w := httptest.NewRecorder()
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		g.ServeHTTP(w, req)
	}()
	return w, recovered
}

func TestFailoverLoopbackSilentKeyThen503ThenLongStream(t *testing.T) {
	// A transport timeout on one key still leaves time to try another.
	const deadline = 200 * time.Millisecond
	const first, rest = "data: first\n\n", "data: rest\n\n"
	var cfg APIKeyConfig
	var hits [3]atomic.Int32
	var silentCanceled atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		index := slices.IndexFunc(cfg.Keys, func(k APIKeyEntry) bool { return k.APIKey == secret })
		if index < 0 {
			t.Errorf("unknown key reached upstream")
			return
		}
		hits[index].Add(1)
		switch index {
		case 0:
			// Silent key: consume the request so a disconnect is observed,
			// then wait for the attempt deadline to cancel the request.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
				silentCanceled.Store(true)
			case <-time.After(5 * time.Second):
			}
		case 1:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, first)
			w.(http.Flusher).Flush()
			// The stream stays open well past the attempt deadline.
			time.Sleep(3 * deadline)
			_, _ = io.WriteString(w, rest)
		}
	}))
	defer upstream.Close()
	route, cfg := failoverLoopbackFixture(t, upstream.URL, 3)

	var events []apiEvent
	route.activity = func(e apiEvent) { events = append(events, e) }
	g := &apiGateway{
		route: route, token: "fixture-token",
		client:                         &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: deadline}},
		initialResponseTimeoutOverride: 3 * deadline,
	}
	w, recovered := failoverCall(t, g, "/v1/chat/completions", sampleAPIRequest)
	if recovered != nil {
		t.Fatalf("stream was truncated after it started: %v", recovered)
	}
	if w.Code != http.StatusOK || w.Body.String() != first+rest {
		t.Fatalf("stream = %d %q", w.Code, w.Body.String())
	}
	if got := []int32{hits[0].Load(), hits[1].Load(), hits[2].Load()}; !slices.Equal(got, []int32{1, 1, 1}) {
		t.Fatalf("upstream attempts = %v, want one per key", got)
	}
	if !silentCanceled.Load() {
		t.Fatal("silent upstream was not canceled")
	}
	want := []struct {
		kind   string
		status int
	}{
		{"attempt", 0}, {"error", http.StatusGatewayTimeout},
		{"attempt", 0}, {"error", http.StatusServiceUnavailable},
		{"attempt", 0}, {"streaming", http.StatusOK}, {"success", http.StatusOK},
	}
	if len(events) != len(want) {
		t.Fatalf("activity events = %+v", events)
	}
	for i, e := range want {
		if events[i].Kind != e.kind || events[i].Status != e.status {
			t.Fatalf("event %d = %+v, want %s/%d", i, events[i], e.kind, e.status)
		}
	}
}

func TestFailoverLoopbackFifteenTransientFailuresThenRed(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		raw, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.URL.Path != "/chat/completions" || string(raw) != sampleAPIRequest {
			t.Errorf("failover changed the endpoint, model or request body")
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()

	route, _ := failoverLoopbackFixture(t, upstream.URL, 15)
	monitor := newActivityMonitor(route)
	route.activity = monitor.record
	g := &apiGateway{route: route, token: "fixture-token", client: &http.Client{}}

	// First request: exactly one pass over all 15 keys, then a terminal error.
	w, recovered := failoverCall(t, g, "/v1/chat/completions", sampleAPIRequest)
	if recovered != nil {
		t.Fatalf("terminal request panicked: %v", recovered)
	}
	if w.Code != http.StatusBadRequest || w.Header().Get("X-Should-Retry") != "false" ||
		!strings.Contains(w.Body.String(), "Pool exhausted") {
		t.Fatalf("terminal response = %d %q retry=%q", w.Code, w.Body.String(), w.Header().Get("X-Should-Retry"))
	}
	if got := upstreamHits.Load(); got != 15 {
		t.Fatalf("upstream attempts = %d, want 15", got)
	}
	first := monitor.snapshot(nil, nil)
	if first.Requests != 1 || first.Attempts != 15 || first.Retries != 14 || first.Errors != 15 || first.Blocked != 0 ||
		len(first.Active) != 0 || len(first.Accounts) != 15 || first.SharedPause != nil {
		t.Fatalf("unexpected first request counts: %+v", first)
	}
	for _, row := range first.Accounts {
		if row.UntilMS <= first.NowMS || !strings.Contains(row.Reason, "503") {
			t.Fatalf("account was not marked cooling: %+v", row)
		}
	}
	events := first.Events
	counts := map[string]int{}
	attempted := map[string]bool{}
	for _, e := range events {
		counts[e.Kind]++
		if e.Kind == "attempt" {
			attempted[e.Account] = true
		}
	}
	if counts["attempt"] != 15 || counts["error"] != 15 || counts["blocked"] != 1 ||
		counts["streaming"] != 0 || counts["success"] != 0 {
		t.Fatalf("activity counts = %v", counts)
	}
	if len(attempted) != 15 {
		t.Fatalf("attempted %d distinct keys, want 15", len(attempted))
	}
	if last := events[len(events)-1]; last.Kind != "blocked" || last.Status != http.StatusServiceUnavailable || last.UntilMS == 0 {
		t.Fatalf("terminal activity = %+v", last)
	}

	// Every key is red now: the second request must be terminal immediately.
	before := len(events)
	w, recovered = failoverCall(t, g, "/v1/chat/completions", sampleAPIRequest)
	if recovered != nil {
		t.Fatalf("second request panicked: %v", recovered)
	}
	if w.Code != http.StatusBadRequest || w.Header().Get("X-Should-Retry") != "false" {
		t.Fatalf("second response = %d retry=%q", w.Code, w.Header().Get("X-Should-Retry"))
	}
	if got := upstreamHits.Load(); got != 15 {
		t.Fatalf("second request reached upstream: %d attempts", got)
	}
	second := monitor.snapshot(nil, nil)
	events = second.Events
	if second.Requests != 2 || second.Blocked != 1 || second.Attempts != 15 || second.Retries != 14 ||
		second.Errors != 15 || len(events)-before != 1 || events[len(events)-1].Kind != "blocked" {
		t.Fatalf("second request activity = %+v", events[before:])
	}
}
