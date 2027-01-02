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
	"testing"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
)

const testGoogleProxyURL = "socks5h://localhost:9000"

type googleHit struct {
	Auth  string
	Model string
}

type googleFixture struct {
	mu      sync.Mutex
	hits    []googleHit
	respond func(auth, model string) (int, http.Header, string)
}

func (f *googleFixture) transport() http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body struct{ Model string }
		_ = json.NewDecoder(req.Body).Decode(&body)
		auth := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		f.hits = append(f.hits, googleHit{auth, body.Model})
		f.mu.Unlock()
		status, header, respBody := http.StatusOK, http.Header{"Content-Type": {"application/json"}}, `{"choices":[]}`
		if f.respond != nil {
			status, header, respBody = f.respond(auth, body.Model)
		}
		if header == nil {
			header = http.Header{"Content-Type": {"application/json"}}
		}
		return &http.Response{StatusCode: status, Header: header,
			Body: io.NopCloser(strings.NewReader(respBody))}, nil
	})
}

func (f *googleFixture) snapshot() []googleHit {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]googleHit(nil), f.hits...)
}

func googleEntries(entries string) string {
	return fmt.Sprintf(`{"revision":1,"entries":[%s]}`, entries)
}

func googleEntry(id, model string) string {
	return fmt.Sprintf(`{"id":%q,"provider":%q,"model":%q,"enabled":true}`, id, hindroute.GoogleAIStudioID, model)
}

func setupGoogleRouter(t *testing.T, fixture *googleFixture, keys, entries string) (*Router, http.Handler) {
	t.Helper()
	r := setupTestRouter(t, "", "", 0)
	replaceConfig(t, r.configDir, "accounts.json", fmt.Sprintf(`{"proxies":[{"id":"proxy-1","url":%q}]}`, testGoogleProxyURL))
	replaceConfig(t, r.configDir, hindroute.GoogleAIStudioID+".json", keys)
	replaceConfig(t, r.configDir, hindroute.PriorityFile, entries)
	if fixture != nil {
		r.clientsByProxy[testGoogleProxyURL] = &http.Client{Transport: fixture.transport()}
	}
	return r, r.Handler()
}

type googleStatusRow struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	CooldownSec    int64  `json:"cooldown_sec"`
	CooldownReason string `json:"cooldown_reason"`
	CooldownReset  string `json:"cooldown_reset_at"`
	Shared         bool   `json:"shared_cooldown"`
	SharedReason   string `json:"shared_cooldown_reason"`
	SharedReset    string `json:"shared_cooldown_reset_at"`
	SharedWide     bool   `json:"shared_cooldown_project_wide"`
	SharedUnavail  bool   `json:"shared_quota_unavailable"`
}

func googleRows(t *testing.T, h http.Handler) (map[string]googleStatusRow, string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	var status struct {
		ChatPool []googleStatusRow `json:"chat_pool"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	rows := map[string]googleStatusRow{}
	for _, row := range status.ChatPool {
		rows[row.ID] = row
	}
	return rows, w.Body.String()
}

func assertNoLeaks(t *testing.T, raw string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(raw, s) {
			t.Fatalf("status leaked %q: %s", s, raw)
		}
	}
}

func TestGoogleProjectWideAndModelScopeWithWorkerStore(t *testing.T) {
	fixture := &googleFixture{}
	keys := `{"keys":[
	 {"id":"gai-1","api_key":"key-a1-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"},
	 {"id":"gai-2","api_key":"key-a2-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"},
	 {"id":"gai-3","api_key":"key-b1-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-b"}
	]}`
	entries := googleEntries(googleEntry("gemini-a", "gemini-a") + "," + googleEntry("gemini-b", "gemini-b"))
	r, h := setupGoogleRouter(t, fixture, keys, entries)
	worker := geminiquota.Store{DataDir: r.dataDir}
	now := time.Now()
	until := now.Add(2 * time.Hour)
	if err := worker.Observe(geminiquota.Key{ID: "gai-1", Project: "proj-a"}, "gemini-a", now,
		[]geminiquota.Violation{{Window: "rpd", Limit: 20, Until: until, ProjectWide: true, FreeTier: true}}); err != nil {
		t.Fatal(err)
	}

	w := routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Account") != "gai-3" || w.Header().Get("X-Herdr-Model") != "google-ai-studio:gemini-a" {
		t.Fatalf("project-isolated fallback failed: HTTP %d acc=%q model=%q body=%s", w.Code, w.Header().Get("X-Herdr-Account"), w.Header().Get("X-Herdr-Model"), w.Body.String())
	}
	if got := fixture.snapshot(); len(got) != 1 || got[0] != (googleHit{"key-b1-fixture", "gemini-a"}) {
		t.Fatalf("hits = %+v, want only gai-3 on gemini-a", got)
	}
	rows, raw := googleRows(t, h)
	row := rows["gemini-a"]
	if row.Status != "degraded" || !row.Shared || !row.SharedWide || !strings.Contains(row.SharedReason, "project") || !strings.Contains(row.SharedReason, "RPD") {
		t.Fatalf("gemini-a status row = %+v", row)
	}
	reset, err := time.Parse(time.RFC3339, row.SharedReset)
	if err != nil || reset.Sub(until) > 5*time.Second || until.Sub(reset) > 5*time.Second {
		t.Fatalf("shared reset = %q, want approx %s (%v)", row.SharedReset, until.Format(time.RFC3339), err)
	}
	assertNoLeaks(t, raw, "proj-a", "proj-b", "key-a1-fixture", "key-a2-fixture", "key-b1-fixture")

	// A model-scoped block for proj-b on gemini-a must not block gemini-b there.
	if err := worker.Observe(geminiquota.Key{ID: "gai-3", Project: "proj-b"}, "gemini-a", time.Now(),
		[]geminiquota.Violation{{Window: "rpm", Limit: 5, Until: time.Now().Add(30 * time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	w = routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Model") != "google-ai-studio:gemini-b" {
		t.Fatalf("model fallback failed: HTTP %d model=%q body=%s", w.Code, w.Header().Get("X-Herdr-Model"), w.Body.String())
	}
	if got := fixture.snapshot(); len(got) != 2 || got[1] != (googleHit{"key-b1-fixture", "gemini-b"}) {
		t.Fatalf("hits = %+v, want second hit gai-3 on gemini-b", got)
	}
	rows, raw = googleRows(t, h)
	if rows["gemini-a"].Status != "cooldown" || !rows["gemini-a"].Shared {
		t.Fatalf("gemini-a should be in shared cooldown: %+v", rows["gemini-a"])
	}
	assertNoLeaks(t, raw, "proj-a", "proj-b", "key-a1-fixture", "key-a2-fixture", "key-b1-fixture")
}

func TestGoogle429ObservedWithProviderTimingAndFallback(t *testing.T) {
	const quotaBody = `{"error":{"message":"Quota exceeded.","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerMinutePerProjectPerModel-FreeTier","quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests_per_minute","quotaDimensions":{"model":"gemini-a"},"quotaValue":"15"}]}]}}`
	fixture := &googleFixture{respond: func(auth, model string) (int, http.Header, string) {
		if model == "gemini-a" {
			return http.StatusTooManyRequests, http.Header{"Content-Type": {"application/json"}, "Retry-After": {"180"}}, quotaBody
		}
		return http.StatusOK, nil, `{"choices":[]}`
	}}
	keys := `{"keys":[{"id":"gai-1","api_key":"key-fixture-secret","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"}]}`
	entries := googleEntries(googleEntry("gemini-a", "gemini-a") + "," + googleEntry("gemini-b", "gemini-b"))
	r, h := setupGoogleRouter(t, fixture, keys, entries)

	before := time.Now()
	w := routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Model") != "google-ai-studio:gemini-b" {
		t.Fatalf("distinct-route fallback after 429 failed: HTTP %d body=%s", w.Code, w.Body.String())
	}
	key := geminiquota.Key{ID: "gai-1", Project: "proj-a"}
	snap, err := (geminiquota.Store{DataDir: r.dataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	blocked := snap.Blocked(key, "gemini-a", time.Now())
	if blocked.Window != "rpm" || blocked.Until.Sub(before) < 170*time.Second || blocked.Until.Sub(before) > 190*time.Second {
		t.Fatalf("shared block = %+v, want rpm reset ~180s after request", blocked)
	}
	if other := snap.Blocked(key, "gemini-b", time.Now()); !other.Until.IsZero() {
		t.Fatalf("model-scoped 429 must not block gemini-b: %+v", other)
	}
	// Single source of truth: no duplicate local cooldown for a Google 429.
	if ce, ok := r.getCooldown("gai-1", ModelTarget{Endpoint: hindroute.GoogleAIStudioID, Model: "gemini-a"}); ok {
		t.Fatalf("google 429 must not create a local cooldown duplicate: %+v", ce)
	}

	w = routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("second request failed: HTTP %d body=%s", w.Code, w.Body.String())
	}
	hits := fixture.snapshot()
	aHits, bHits := 0, 0
	for _, hit := range hits {
		if hit.Model == "gemini-a" {
			aHits++
		} else {
			bHits++
		}
	}
	if aHits != 1 || bHits != 2 {
		t.Fatalf("hits = %+v, want gemini-a once and gemini-b twice", hits)
	}
	rows, raw := googleRows(t, h)
	row := rows["gemini-a"]
	if row.Status != "cooldown" || !row.Shared || !strings.Contains(row.SharedReason, "RPM") {
		t.Fatalf("gemini-a status row = %+v", row)
	}
	if reset, err := time.Parse(time.RFC3339, row.SharedReset); err != nil || reset.Sub(blocked.Until) > 5*time.Second || blocked.Until.Sub(reset) > 5*time.Second {
		t.Fatalf("status reset %q does not match shared block %s", row.SharedReset, blocked.Until.Format(time.RFC3339))
	}
	assertNoLeaks(t, raw, "proj-a", "key-fixture-secret")
}

func TestGoogleSharedBlockSurvivesRestartAndExpires(t *testing.T) {
	fixture := &googleFixture{}
	keys := `{"keys":[{"id":"gai-1","api_key":"key-fixture-secret","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"}]}`
	r, h := setupGoogleRouter(t, fixture, keys, googleEntries(googleEntry("gemini-a", "gemini-a")))
	until := time.Now().Add(1200 * time.Millisecond)
	worker := geminiquota.Store{DataDir: r.dataDir}
	if err := worker.Observe(geminiquota.Key{ID: "gai-1", Project: "proj-a"}, "gemini-a", time.Now(),
		[]geminiquota.Violation{{Window: "rpm", Limit: 5, Until: until}}); err != nil {
		t.Fatal(err)
	}
	if w := routeRequest(h, "/v1/chat/completions", `{}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("blocked request returned HTTP %d, want 503", w.Code)
	}
	// Fresh router: no local cooldowns, shared file state must still block.
	r2 := NewRouter(r.configDir, r.dataDir, false)
	r2.clientsByProxy[testGoogleProxyURL] = &http.Client{Transport: fixture.transport()}
	h2 := r2.Handler()
	if w := routeRequest(h2, "/v1/chat/completions", `{}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("restarted router returned HTTP %d, want 503", w.Code)
	}
	if len(fixture.snapshot()) != 0 {
		t.Fatalf("blocked requests reached upstream: %+v", fixture.snapshot())
	}
	rows, _ := googleRows(t, h2)
	row := rows["gemini-a"]
	if row.Status != "cooldown" || !row.Shared || row.CooldownSec < 1 || row.CooldownSec > 3 {
		t.Fatalf("status must show accurate short reset, not generic 60s: %+v", row)
	}
	if reset, err := time.Parse(time.RFC3339, row.SharedReset); err != nil || reset.Sub(until) > 2*time.Second || until.Sub(reset) > 2*time.Second {
		t.Fatalf("shared reset %q, want approx %s", row.SharedReset, until.Format(time.RFC3339))
	}
	time.Sleep(time.Until(until) + 100*time.Millisecond)
	if w := routeRequest(h2, "/v1/chat/completions", `{}`); w.Code != http.StatusOK {
		t.Fatalf("expired block did not release: HTTP %d body=%s", w.Code, w.Body.String())
	}
	if got := fixture.snapshot(); len(got) != 1 || got[0].Auth != "key-fixture-secret" {
		t.Fatalf("hits after expiry = %+v", got)
	}
}

func TestGoogle503FromWorkerAndSidecarStopsFanout(t *testing.T) {
	fixture := &googleFixture{respond: func(auth, model string) (int, http.Header, string) {
		if model == "gemini-a" {
			return 503, nil, "unavailable"
		}
		return 200, nil, `{"choices":[]}`
	}}
	keys := `{"keys":[
	 {"id":"gai-1","api_key":"key-a","enabled":true,"proxy_id":"proxy-1"},
	 {"id":"gai-2","api_key":"key-b","enabled":true,"proxy_id":"proxy-1"},
	 {"id":"gai-3","api_key":"key-c","enabled":true,"proxy_id":"proxy-1"}
	]}`
	r, h := setupGoogleRouter(t, fixture, keys, googleEntries(googleEntry("one", "gemini-a")+","+googleEntry("two", "gemini-b")))
	store := geminiquota.Store{DataDir: r.dataDir}
	if _, err := store.ObserveUnavailable(geminiquota.Key{ID: "gai-1"}, "google/gemini-a", time.Now(), nil, nil); err != nil {
		t.Fatal(err)
	}
	w := routeRequest(h, "/v1/chat/completions", `{}`)
	hits := fixture.snapshot()
	if w.Code != 200 || len(hits) != 2 || hits[0].Auth == "key-a" || hits[0].Model != "gemini-a" || hits[1].Model != "gemini-b" {
		t.Fatalf("model backoff should preserve the fallback route: HTTP %d %v", w.Code, hits)
	}
	rows, _ := googleRows(t, h)
	if row := rows["one"]; !row.Shared || row.Status != "cooldown" || !strings.Contains(row.SharedReason, "503") {
		t.Fatalf("missing shared service pause: %+v", row)
	}
}

func TestGoogleDirectKeyAndMissingConfiguredProxy(t *testing.T) {
	proxied := &googleFixture{}
	direct := &googleFixture{}
	keys := `{"keys":[
	 {"id":"gai-missing","api_key":"missing-fixture-secret","enabled":true,"proxy_id":"proxy-missing","quota_project":"proj-a"},
	 {"id":"gai-direct","api_key":"direct-fixture-secret","enabled":true,"quota_project":" proj-a "},
	 {"id":"gai-disabled","api_key":"disabled-fixture-secret","enabled":false,"proxy_id":"proxy-1","quota_project":"proj-a"}
	],"override_enabled":true,"override_keys":[
	 {"id":"gai-override","api_key":"override-fixture-secret","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"}
	]}`
	r, h := setupGoogleRouter(t, proxied, keys, googleEntries(googleEntry("gemini-a", "gemini-a")))
	r.clientsByProxy[""] = &http.Client{Transport: direct.transport()}

	src := r.loadSources()
	accounts, _ := r.loadAPIKeys(hindroute.GoogleAIStudioID, src.proxies)
	// Only the enabled shared direct key remains: empty ProxyID is usable
	// direct traffic, while a configured-but-unresolvable proxy is filtered
	// at load instead of silently going direct.
	if len(accounts) != 1 || accounts[0].ID != "gai-direct" || accounts[0].QuotaProject != "proj-a" {
		t.Fatalf("google accounts = %+v, want only gai-direct with trimmed quota_project", accounts)
	}

	w := routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Account") != "gai-direct" {
		t.Fatalf("direct google key request failed: HTTP %d acc=%q body=%s", w.Code, w.Header().Get("X-Herdr-Account"), w.Body.String())
	}
	if got := direct.snapshot(); len(got) != 1 || got[0].Auth != "direct-fixture-secret" {
		t.Fatalf("direct hits = %+v, want only the unproxied key", got)
	}
	if got := proxied.snapshot(); len(got) != 0 {
		t.Fatalf("missing-proxy key must not reach any transport: %+v", got)
	}
	snap, err := (geminiquota.Store{DataDir: r.dataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := snap.Buckets["project:proj-a"]; !ok {
		t.Fatalf("quota_project not parsed into shared scope, buckets=%v", bucketIDs(snap))
	}
	_, raw := googleRows(t, h)
	assertNoLeaks(t, raw, "proj-a", "missing-fixture-secret", "direct-fixture-secret", "disabled-fixture-secret", "override-fixture-secret")
}

func bucketIDs(snap geminiquota.Snapshot) []string {
	ids := make([]string, 0, len(snap.Buckets))
	for id := range snap.Buckets {
		ids = append(ids, id)
	}
	return ids
}

func TestGoogleAccountScopeWithoutProjectIsolatesKeys(t *testing.T) {
	fixture := &googleFixture{}
	keys := `{"keys":[
	 {"id":"gai-1","api_key":"key-1-fixture","enabled":true,"proxy_id":"proxy-1"},
	 {"id":"gai-2","api_key":"key-2-fixture","enabled":true,"proxy_id":"proxy-1"}
	]}`
	r, h := setupGoogleRouter(t, fixture, keys, googleEntries(googleEntry("gemini-a", "gemini-a")))
	worker := geminiquota.Store{DataDir: r.dataDir}
	if err := worker.Observe(geminiquota.Key{ID: "gai-1"}, "gemini-a", time.Now(),
		[]geminiquota.Violation{{Window: "rpm", Limit: 5, Until: time.Now().Add(30 * time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	w := routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Account") != "gai-2" {
		t.Fatalf("account-scoped isolation failed: HTTP %d acc=%q body=%s", w.Code, w.Header().Get("X-Herdr-Account"), w.Body.String())
	}
	if got := fixture.snapshot(); len(got) != 1 || got[0].Auth != "key-2-fixture" {
		t.Fatalf("hits = %+v, want only gai-2", got)
	}
}

func TestGoogleStreamingTrackResponseCountsTokens(t *testing.T) {
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"usage\":{\"prompt_tokens\":34}}\n\n"
	fixture := &googleFixture{respond: func(auth, model string) (int, http.Header, string) {
		return http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, body
	}}
	keys := `{"keys":[{"id":"gai-1","api_key":"key-fixture-secret","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"}]}`
	r, h := setupGoogleRouter(t, fixture, keys, googleEntries(googleEntry("gemini-a", "gemini-a")))

	w := routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"prompt_tokens":34`) || !strings.Contains(w.Body.String(), "hi") {
		t.Fatalf("stream passthrough failed: HTTP %d body=%q", w.Code, w.Body.String())
	}
	snap, err := (geminiquota.Store{DataDir: r.dataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	// AddTokens records into both project and per-model buckets.
	var tokens int64
	for _, b := range snap.Buckets {
		if b.Tokens > tokens {
			tokens = b.Tokens
		}
	}
	if tokens != 34 {
		t.Fatalf("tracked tokens = %d across %v, want 34", tokens, bucketIDs(snap))
	}
}

func TestGoogleWorkerInterleavingRotatesByProject(t *testing.T) {
	fixture := &googleFixture{}
	keys := `{"keys":[
	 {"id":"gai-1","api_key":"key-a-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"},
	 {"id":"gai-2","api_key":"key-b-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-b"}
	]}`
	r, h := setupGoogleRouter(t, fixture, keys, googleEntries(googleEntry("gemini-a", "gemini-a")))
	worker := geminiquota.Store{DataDir: r.dataDir}
	keyA := geminiquota.Key{ID: "gai-1", Project: "proj-a"}
	keyB := geminiquota.Key{ID: "gai-2", Project: "proj-b"}

	reserveByWorker := func() geminiquota.Key {
		t.Helper()
		chosen, _, err := worker.Reserve([]geminiquota.Key{keyA, keyB}, "gemini-a", time.Now())
		if err != nil || chosen.ID == "" {
			t.Fatalf("worker reserve: %v, %v", chosen, err)
		}
		return chosen
	}
	requestAccount := func() string {
		t.Helper()
		w := routeRequest(h, "/v1/chat/completions", `{}`)
		if w.Code != http.StatusOK {
			t.Fatalf("request failed: HTTP %d body=%s", w.Code, w.Body.String())
		}
		return w.Header().Get("X-Herdr-Account")
	}

	// Prior worker reservation uses proj-a most recently, so this process
	// must select proj-b even though its local rotation starts at gai-1.
	if got := reserveByWorker(); got != keyA {
		t.Fatalf("worker chose %+v, want proj-a key first", got)
	}
	if got := requestAccount(); got != "gai-2" {
		t.Fatalf("hindsight after worker proj-a = %q, want gai-2 (proj-b)", got)
	}
	// Now proj-b is most recent in the shared store: next pick is proj-a.
	if got := requestAccount(); got != "gai-1" {
		t.Fatalf("next hindsight = %q, want gai-1 (proj-a)", got)
	}
	// Worker interleaving again flips the shared least-recent project.
	if got := reserveByWorker(); got != keyB {
		t.Fatalf("worker chose %+v, want proj-b key", got)
	}
	if got := requestAccount(); got != "gai-1" {
		t.Fatalf("hindsight after worker proj-b = %q, want gai-1 (proj-a)", got)
	}
	wantHits := []googleHit{
		{"key-b-fixture", "gemini-a"}, {"key-a-fixture", "gemini-a"}, {"key-a-fixture", "gemini-a"},
	}
	if got := fixture.snapshot(); len(got) != len(wantHits) {
		t.Fatalf("hits = %+v, want single-selected hits %+v", got, wantHits)
	} else {
		for i := range wantHits {
			if got[i] != wantHits[i] {
				t.Fatalf("hits = %+v, want %+v", got, wantHits)
			}
		}
	}
}

func TestGoogle429ObserveFailureKeepsSanitizedLocalFallback(t *testing.T) {
	const quotaBody = `{"error":{"message":"Quota exceeded.","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerMinutePerProjectPerModel-FreeTier","quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests_per_minute","quotaDimensions":{"model":"gemini-a"},"quotaValue":"15"}]}]}}`
	var r *Router
	var saved []byte
	var sabotaged bool
	fixture := &googleFixture{respond: func(auth, model string) (int, http.Header, string) {
		if model == "gemini-a" && auth == "key-a1-fixture" {
			// Break the shared state after Reserve succeeded so Observe fails.
			path := filepath.Join(r.dataDir, "quotas", "google-ai-studio.json")
			saved, _ = os.ReadFile(path)
			_ = os.WriteFile(path, []byte("broken"), 0o600)
			sabotaged = true
			return http.StatusTooManyRequests, http.Header{"Content-Type": {"application/json"}, "Retry-After": {"180"}}, quotaBody
		}
		return http.StatusOK, nil, `{"choices":[]}`
	}}
	keys := `{"keys":[
	 {"id":"gai-1","api_key":"key-a1-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"},
	 {"id":"gai-3","api_key":"key-a3-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"},
	 {"id":"gai-2","api_key":"key-b1-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-b"}
	]}`
	entries := googleEntries(googleEntry("gemini-a", "gemini-a") + "," + googleEntry("gemini-b", "gemini-b"))
	var h http.Handler
	r, h = setupGoogleRouter(t, fixture, keys, entries)

	before := time.Now()
	w := routeRequest(h, "/v1/chat/completions", `{}`)
	if !sabotaged {
		t.Fatal("fixture sabotage did not run")
	}
	// Observe failed, and the broken store also fails the gemini-b selection.
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("first request = HTTP %d, want 503 (429 + unavailable fallback selection)", w.Code)
	}
	if got := fixture.snapshot(); len(got) != 1 || got[0] != (googleHit{"key-a1-fixture", "gemini-a"}) {
		t.Fatalf("hits = %+v, want one proj-a attempt", got)
	}

	// Restore the valid pre-429 store: it contains no refusal record, so only
	// the in-process sanitized fallback can keep proj-a keys out.
	path := filepath.Join(r.dataDir, "quotas", "google-ai-studio.json")
	if err := os.WriteFile(path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := (geminiquota.Store{DataDir: r.dataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	keyA := geminiquota.Key{ID: "gai-1", Project: "proj-a"}
	if blocked := snap.Blocked(keyA, "gemini-a", time.Now()); !blocked.Until.IsZero() {
		t.Fatalf("restored store unexpectedly blocks proj-a: %+v", blocked)
	}
	for _, id := range []string{"gai-1", "gai-3"} {
		ce, ok := r.getCooldown(id, ModelTarget{Endpoint: hindroute.GoogleAIStudioID, Model: "gemini-a"})
		if !ok || ce.Until.Sub(before) < 170*time.Second || ce.Until.Sub(before) > 190*time.Second || !strings.Contains(ce.Reason, "RPM") {
			t.Fatalf("fallback cooldown for %s = ok=%v %+v, want sanitized ~180s RPM", id, ok, ce)
		}
		assertNoLeaks(t, ce.Reason, "proj-a", "key-a1-fixture", "key-a3-fixture")
	}
	// Model-scoped refusal: same key on gemini-b is not fallback-cooled.
	if _, ok := r.getCooldown("gai-1", ModelTarget{Endpoint: hindroute.GoogleAIStudioID, Model: "gemini-b"}); ok {
		t.Fatal("model-scoped fallback must not cool gemini-b")
	}

	w = routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Account") != "gai-2" {
		t.Fatalf("second request = HTTP %d acc=%q body=%s, want proj-b gai-2", w.Code, w.Header().Get("X-Herdr-Account"), w.Body.String())
	}
	if got := fixture.snapshot(); len(got) != 2 || got[1] != (googleHit{"key-b1-fixture", "gemini-a"}) {
		t.Fatalf("hits = %+v, want proj-b second and no other proj-a key tried", got)
	}
}

func TestGoogleStatusNotReadyWhenStoreUnreadable(t *testing.T) {
	fixture := &googleFixture{}
	keys := `{"keys":[{"id":"gai-1","api_key":"key-fixture-secret","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"}]}`
	r, h := setupGoogleRouter(t, fixture, keys, googleEntries(googleEntry("gemini-a", "gemini-a")))
	dir := filepath.Join(r.dataDir, "quotas")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "google-ai-studio.json"), []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, raw := googleRows(t, h)
	row := rows["gemini-a"]
	if row.Status == "ready" || row.Status != "quota_unavailable" || !row.SharedUnavail {
		t.Fatalf("unreadable store row = %+v, want quota_unavailable (never ready)", row)
	}
	assertNoLeaks(t, raw, "proj-a", "key-fixture-secret")
	if w := routeRequest(h, "/v1/chat/completions", `{}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unreadable store request = HTTP %d, want fail-closed 503", w.Code)
	}
	if len(fixture.snapshot()) != 0 {
		t.Fatalf("unreadable store reached upstream: %+v", fixture.snapshot())
	}
}

func TestGoogleSameTargetFallsBackToOtherProject(t *testing.T) {
	const quotaBody = `{"error":{"message":"Quota exceeded.","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerMinutePerProjectPerModel-FreeTier","quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests_per_minute","quotaDimensions":{"model":"gemini-a"},"quotaValue":"15"}]}]}}`
	for _, tc := range []struct {
		name       string
		status     int
		header     http.Header
		body       string
		wantReason string
	}{
		{"429", http.StatusTooManyRequests, http.Header{"Content-Type": {"application/json"}, "Retry-After": {"180"}}, quotaBody, "RPM"},
		{"401", http.StatusUnauthorized, nil, `{"error":{"message":"invalid api key"}}`, "401"},
		{"500", http.StatusInternalServerError, nil, `{"error":{"message":"upstream boom"}}`, "500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &googleFixture{respond: func(auth, model string) (int, http.Header, string) {
				if auth == "key-a1-fixture" {
					return tc.status, tc.header, tc.body
				}
				return http.StatusOK, nil, `{"choices":[]}`
			}}
			keys := `{"keys":[
			 {"id":"gai-a1","api_key":"key-a1-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"},
			 {"id":"gai-a2","api_key":"key-a2-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"},
			 {"id":"gai-b1","api_key":"key-b1-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-b"}
			]}`
			// A single Google target: success must come from project B on
			// this same target/request, never key2 of project A or a later route.
			_, h := setupGoogleRouter(t, fixture, keys, googleEntries(googleEntry("gemini-a", "gemini-a")))
			w := routeRequest(h, "/v1/chat/completions", `{}`)
			if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Account") != "gai-b1" || w.Header().Get("X-Herdr-Model") != "google-ai-studio:gemini-a" {
				t.Fatalf("same-target project fallback failed: HTTP %d acc=%q model=%q body=%s", w.Code, w.Header().Get("X-Herdr-Account"), w.Header().Get("X-Herdr-Model"), w.Body.String())
			}
			want := []googleHit{{"key-a1-fixture", "gemini-a"}, {"key-b1-fixture", "gemini-a"}}
			got := fixture.snapshot()
			if len(got) != len(want) {
				t.Fatalf("hits = %+v, want exactly %+v (no A key2, no duplicates)", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("hits = %+v, want %+v", got, want)
				}
			}
		})
	}
}

func TestGoogleSelectionHonorsWorkerAPIPoolFailure(t *testing.T) {
	fixture := &googleFixture{}
	keys := `{"keys":[
	 {"id":"gai-1","api_key":"key-a-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-a"},
	 {"id":"gai-2","api_key":"key-b-fixture","enabled":true,"proxy_id":"proxy-1","quota_project":"proj-b"}
	]}`
	r, h := setupGoogleRouter(t, fixture, keys, googleEntries(googleEntry("gemini-a", "gemini-a")))
	store := apipool.Store{DataDir: r.dataDir}
	if _, err := store.ObserveKeyFailure(hindroute.GoogleAIStudioID, "gai-1", "gemini-a", time.Now(), http.StatusServiceUnavailable, http.Header{"Retry-After": {"120"}}); err != nil {
		t.Fatal(err)
	}
	w := routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusOK || w.Header().Get("X-Herdr-Account") != "gai-2" {
		t.Fatalf("worker apipool 503 was not skipped: HTTP %d acc=%q body=%s", w.Code, w.Header().Get("X-Herdr-Account"), w.Body.String())
	}
	if got := fixture.snapshot(); len(got) != 1 || got[0] != (googleHit{"key-b-fixture", "gemini-a"}) {
		t.Fatalf("hits = %+v, want only gai-2", got)
	}
	if _, err := store.ObserveKeyFailure(hindroute.GoogleAIStudioID, "gai-2", "gemini-a", time.Now(), http.StatusServiceUnavailable, http.Header{"Retry-After": {"120"}}); err != nil {
		t.Fatal(err)
	}
	w = routeRequest(h, "/v1/chat/completions", `{}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("all worker 503 keys bypassed: HTTP %d body=%s", w.Code, w.Body.String())
	}
	if got := fixture.snapshot(); len(got) != 1 {
		t.Fatalf("blocked keys reached upstream: %+v", got)
	}
}
