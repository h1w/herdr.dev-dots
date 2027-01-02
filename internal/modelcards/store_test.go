package modelcards

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (rt roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }
func fixtureResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}
func localStore(t *testing.T, now *time.Time, transport roundTripFunc) Store {
	t.Helper()
	root := t.TempDir()
	return Store{Dir: filepath.Join(root, "data"), KeyDir: filepath.Join(root, "keys"), client: &http.Client{Transport: transport}, clock: func() time.Time { return *now }}
}

func TestRefreshDueOnlyAndReactivateMissing(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var indexCalls, providerCalls int
	shard := `{"id":"openai-codex","models":{}}`
	store := localStore(t, &now, func(q *http.Request) (*http.Response, error) {
		if q.Host != "models.dev" || q.Header.Get("Authorization") != "" || q.Header.Get("x-api-key") != "" {
			t.Fatal("unexpected outbound request")
		}
		switch q.URL.Path {
		case modelsBase + "index.json":
			indexCalls++
			return fixtureResponse(200, fmt.Sprintf(`{"version":1,"providers":{"openai-codex":{"hash":"%.8x"}}}`, sha256.Sum256([]byte(shard)))), nil
		case modelsBase + "providers/openai-codex.json":
			providerCalls++
			return fixtureResponse(200, shard), nil
		}
		t.Fatalf("unexpected lookup %s", q.URL)
		return nil, nil
	})
	route := Route{Harness: "codex", Model: "luna", Levels: []string{"medium"}}
	active := []Route{route, {Harness: "opencode", Model: "custom-personal/private"}}
	sync := func() {
		t.Helper()
		err := store.Refresh(context.Background(), func() ([]Route, error) { return active, nil }, false)
		if err != nil {
			t.Fatal(err)
		}
	}
	sync()
	if st := store.Status(); st.Sources[0].Missing != 2 || st.Sources[0].NextCheck != stamp(now.Add(regular)) {
		t.Fatalf("missing metadata: %+v", st)
	}
	for range 20 {
		sync()
	}
	if indexCalls != 1 || providerCalls != 1 {
		t.Fatalf("unnecessary I/O %d/%d", indexCalls, providerCalls)
	}
	for range 3 {
		now = now.Add(regular)
		sync()
	}
	if indexCalls != 4 || providerCalls != 1 {
		t.Fatalf("unchanged provider redownloaded %d/%d", indexCalls, providerCalls)
	}
	// The service lists the model a month after the first unsuccessful lookup.
	shard = `{"id":"openai-codex","models":{"luna":{"id":"luna","type":"chat","release_date":"2026-01-01","canonical_id":"openai/luna","capabilities":{"tools":{"supported":true}}}}}`
	now = now.Add(regular)
	sync()
	if s := store.Status().Sources[0]; s.Partial != 1 || s.NextCheck != stamp(now.Add(partial)) {
		t.Fatalf("expected 3 days: %+v", s)
	}
	shard = strings.Replace(shard, `"tools":`, `"structured_output":false,"tools":`, 1)
	now = now.Add(partial)
	sync()
	if s := store.Status().Sources[0]; s.Full != 1 || s.NextCheck != stamp(now.Add(regular)) {
		t.Fatalf("expected 7 days: %+v", s)
	}
	active = nil
	sync()
	now = now.Add(regular * 3)
	sync()
	if indexCalls != 6 || providerCalls != 3 {
		t.Fatalf("disabled route fetched %d/%d", indexCalls, providerCalls)
	}
	db, err := store.Load()
	if err != nil || len(db.Refs) != 1 || len(db.Active) != 0 {
		t.Fatalf("disabled card lost: %+v %v", db, err)
	}
	if s := db.Describe(route, "medium", "paid", now); !strings.Contains(s, "ref(?)") {
		t.Fatalf("stale capability: %s", s)
	}
	active = []Route{route}
	sync()
	if indexCalls != 7 || providerCalls != 3 {
		t.Fatalf("reactivation did not use provider hash %d/%d", indexCalls, providerCalls)
	}
	db, _ = store.Load()
	if s := db.Describe(route, "medium", "paid", now); !strings.Contains(s, "ref(tools=1 json=0)") {
		t.Fatalf("fresh capabilities: %s", s)
	}
}

func TestCombinedSourcesKeepFactsPrivateAndModesSeparate(t *testing.T) {
	now := time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC)
	aaFailed := false
	var aaCalls, benchCalls int
	store := localStore(t, &now, func(q *http.Request) (*http.Response, error) {
		if strings.Contains(q.URL.String(), "key-") || strings.Contains(q.URL.String(), "person-") {
			t.Fatal("private data in query")
		}
		switch q.Host {
		case "data.benchlm.ai":
			if q.Header.Get("Authorization") != "Bearer key-bench" || q.Header.Get("x-api-key") != "" {
				t.Fatal("wrong credential")
			}
			if q.URL.Path == "/v1/usage" {
				resp := fixtureResponse(200, "{}")
				resp.Header.Set("X-Data-Monthly-Remaining", "805")
				return resp, nil
			}
			if q.URL.Path != "/v1/feed/models" || q.URL.Query().Get("modelKeys") != "gpt-6-luna" {
				t.Fatalf("unexpected Bench request %v", q.URL)
			}
			benchCalls++
			return fixtureResponse(200, `{"dataAsOf":"2026-12-16","methodologyVersion":"bench-align-v6.0","attribution":"person-do-not-include","pagination":{"offset":0,"limit":100,"total":1,"nextOffset":null},"items":[{"modelKey":"gpt-6-luna","name":"GPT-6 Luna","creator":"OpenAI","releaseDate":"2026-09-22","surfaces":{"coding":{"score":0,"evidenceStatus":"supported","configurationSensitive":false},"agentic":{"score":63.3,"evidenceStatus":"supported","configurationSensitive":false},"reasoning":{"score":56.8,"evidenceStatus":"estimated","configurationSensitive":false},"instructionFollowing":{"score":57.2,"evidenceStatus":"supported","configurationSensitive":true}}}],"unmatchedModelKeys":[]}`), nil
		case "artificialanalysis.ai":
			aaCalls++
			if q.Header.Get("x-api-key") != "key-aa" || q.Header.Get("Authorization") != "" {
				t.Fatal("wrong credential")
			}
			if aaFailed {
				resp := fixtureResponse(429, "key-aa secret error")
				resp.Header.Set("Retry-After", "3600")
				return resp, nil
			}
			return fixtureResponse(200, `{"tier":"free","intelligence_index_version":5,"pagination":{"page":1,"page_size":200,"total_pages":1,"has_more":false},"data":[{"id":"test","name":"GPT-6 Luna (Medium)","slug":"gpt-6-luna","release_date":"2026-09-22","model_creator":{"id":"openai","name":"OpenAI"},"evaluations":{"artificial_analysis_intelligence_index":18}}]}`), nil
		}
		t.Fatalf("unexpected %v", q.URL)
		return nil, nil
	})
	for id, key := range map[string]string{AA: "key-aa", Bench: "key-bench"} {
		if err := store.SetKey(id, key); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(store.keyFile(id))
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatalf("bad key permissions %v %v", st, err)
		}
	}
	route := Route{Harness: "codex", Model: "gpt-6-luna", Levels: []string{"low", "medium"}}
	via := Route{Harness: "opencode", Model: "commandcode/gpt-6-luna", Levels: []string{"medium"}}
	discover := func() ([]Route, error) { return []Route{route, via}, nil }
	db, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	for _, r := range []Route{route, via} {
		db.Refs[r.key()] = reference{Checked: now, Canonical: "openai/gpt-6-luna", Release: "2026-09-22", Hash: "test", Tools: &yes, JSON: &yes}
	}
	if err = store.save(db); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := store.Refresh(context.Background(), discover, false); err != nil {
			t.Fatal(err)
		}
	}
	db, err = store.Load()
	if err != nil || aaCalls != 1 || benchCalls != 1 {
		t.Fatalf("unexpected calls %d %d %v", aaCalls, benchCalls, err)
	}
	desc := db.Describe(route, "medium", "paid ctx=100", now)
	for _, want := range []string{"paid ctx=100", "code=0", "agent=63.3", "reason=~56.8", "follow=57.2*", "aa5=18"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("missing %s in %s, %+v", want, desc, store.Status())
		}
	}
	if strings.Contains(desc, "person-") || strings.Contains(db.Describe(route, "low", "paid", now), "aa5=18") {
		t.Fatal("incorrect data projection")
	}
	aaFailed = true
	now = now.Add(partial)
	if err = store.Refresh(context.Background(), discover, false); err != nil {
		t.Fatal(err)
	}
	if err = store.Refresh(context.Background(), discover, false); err != nil {
		t.Fatal(err)
	}
	st := store.Status()
	if aaCalls != 2 || st.Sources[2].Error == "" || st.Sources[2].NextCheck != stamp(now.Add(time.Hour)) {
		t.Fatalf("retry storm or missing backoff %+v", st)
	}
	db, _ = store.Load()
	if !strings.Contains(db.Describe(route, "medium", "paid", now), "aa5=18") {
		t.Fatal("rate error erased last known value")
	}
	raw, _ := os.ReadFile(store.file())
	public, _ := json.Marshal(st)
	if strings.Contains(string(raw)+string(public), "key-") {
		t.Fatal("secret in cache or status")
	}
	if err = store.SetKey(AA, ""); err != nil {
		t.Fatal(err)
	}
	db, _ = store.Load()
	if len(db.Intelligence) > 0 || len(db.Benchmarks) != 1 || store.configured(AA) {
		t.Fatal("clear key did not remove only that source")
	}
}

func TestBudgetAndLock(t *testing.T) {
	now := time.Now().UTC()
	var requests int
	store := localStore(t, &now, func(q *http.Request) (*http.Response, error) {
		requests++
		resp := fixtureResponse(200, "{}")
		resp.Header.Set("X-RateLimit-Limit", "100")
		resp.Header.Set("X-RateLimit-Remaining", "19")
		resp.Header.Set("X-RateLimit-Reset", fmt.Sprint(now.Add(2*time.Hour).Unix()))
		return resp, nil
	})
	db := newDatabase()
	st := &sourceState{Used: 80, Limit: 100, Reset: now.Add(time.Hour)}
	db.States[AA] = st
	r := requestSession{store: store, db: db, source: AA, state: st, key: "private"}
	var body map[string]any
	if err := r.get(context.Background(), "/data", &body); !errors.Is(err, errReserve) || requests != 0 {
		t.Fatalf("reserve %v", err)
	}
	r.priority = true
	if err := r.get(context.Background(), "/data", &body); err != nil || requests != 1 || st.Used != 81 || st.Reset.Unix() != now.Add(2*time.Hour).Unix() {
		t.Fatalf("manual request %v %+v", err, st)
	}
	st.Used = 100
	if err := r.get(context.Background(), "/data", &body); !errors.Is(err, errLimit) || requests != 1 {
		t.Fatalf("manual limit %v", err)
	}
	now = now.Add(3 * time.Hour)
	if err := r.get(context.Background(), "/data", &body); err != nil || requests != 2 {
		t.Fatalf("new window %v", err)
	}
	release, err := store.acquire()
	if err != nil {
		t.Fatal(err)
	}
	if !store.Running() {
		t.Fatal("failed to detect lock")
	}
	if err = store.Refresh(context.Background(), func() ([]Route, error) { t.Fatal("parallel update"); return nil, nil }, false); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	if _, err = store.Load(); err != nil {
		t.Fatal("selection blocked by refresh", err)
	}
	release()
	if store.Running() {
		t.Fatal("update lock leaked")
	}
}

func TestFixedModeUsesOnlyDeclaredAGYEffort(t *testing.T) {
	now := time.Now().UTC()
	d := newDatabase()
	route := Route{Harness: "agy", Model: "claude-opus-5-5-high"}
	if route.key() != "anthropic/claude-opus-5-5" {
		t.Fatal(route.key())
	}
	ref := reference{Canonical: route.key(), Release: "2026-08-03", Checked: now, Efforts: []string{"high"}}
	d.Refs[route.key()] = ref
	d.Intelligence[ref.identity()] = ratingEntry{Checked: now, Ratings: Ratings{AA: map[string]float64{"high": 45, "low": 22}}}
	d.Active = []Route{route}
	if !strings.Contains(d.Describe(route, "", "paid", now), "aa5=45") || len(d.targets(AA, now)) != 1 {
		t.Fatal("lost native AGY mode")
	}
	route.Model = "claude-opus-5-5-low"
	if strings.Contains(d.Describe(route, "", "paid", now), "aa5=22") {
		t.Fatal("assumed unverified mode")
	}
}

func TestMixedBatchProtectsReserveAndPreservesEarlierScores(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	calls := []string{}
	remaining := 199
	s := localStore(t, &now, func(req *http.Request) (*http.Response, error) {
		if req.Host == "models.dev" && req.URL.Path == modelsBase+"index.json" {
			// A forced refresh runs every source. An unavailable directory must
			// leave this week's verified identities usable by the other sources.
			return fixtureResponse(503, "{}"), nil
		}
		if req.URL.Path == "/v1/usage" {
			res := fixtureResponse(200, "{}")
			res.Header.Set("X-Data-Monthly-Remaining", fmt.Sprint(remaining))
			return res, nil
		}
		slug := req.URL.Query().Get("modelKeys")
		calls = append(calls, slug)
		if slug != "new" {
			t.Fatal("unexpected scheduled lookups in reserve", req.URL)
		}
		return fixtureResponse(200, `{"pagination":{"offset":0,"limit":100,"total":0,"nextOffset":null},"items":[],"unmatchedModelKeys":["new"]}`), nil
	})
	if err := s.SetKey(Bench, "private-key"); err != nil {
		t.Fatal(err)
	}
	d := newDatabase()
	yes := true
	for _, name := range []string{"old", "new"} {
		r := Route{Harness: "codex", Model: name, Levels: []string{"high"}}
		d.Active = append(d.Active, r)
		d.Refs[r.key()] = reference{Checked: now, Canonical: "openai/" + name, Release: "2025-01-01", Hash: "test", Tools: &yes, JSON: &yes}
	}
	d.Benchmarks["openai/old@2025-01-01"] = ratingEntry{Checked: now.Add(-regular), Ratings: Ratings{Base: map[string]Score{"code": {Value: 70}}}}
	if err := s.save(d); err != nil {
		t.Fatal(err)
	}
	discover := func() ([]Route, error) { return d.Active, nil }
	for range 2 {
		if err := s.Refresh(context.Background(), discover, false); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Load()
	if err != nil || len(calls) != 1 || got.States[Bench].Error != errReserve.Error() || !got.States[Bench].RetryAt.Equal(now.Add(24*time.Hour)) {
		t.Fatalf("reserve handling %v %v %+v", calls, err, got.States[Bench])
	}
	if got.Benchmarks["openai/old@2025-01-01"].Base["code"].Value != 70 || got.Benchmarks["openai/new@2025-01-01"].Checked.IsZero() {
		t.Fatal("old score or negative cache lost")
	}
	remaining = 0
	if err = s.Refresh(context.Background(), discover, true); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Load()
	if len(calls) != 1 || got.States[Bench].Error != errLimit.Error() || !got.States[Bench].RetryAt.Equal(now.Add(24*time.Hour)) {
		t.Fatalf("exhausted balance %+v", got.States[Bench])
	}
}

func TestRefreshCoalescesSettingsChanges(t *testing.T) {
	now := time.Now().UTC()
	s := localStore(t, &now, func(*http.Request) (*http.Response, error) { t.Fatal("unexpected request"); return nil, nil })
	discoveries := 0
	discover := func() ([]Route, error) {
		discoveries++
		if discoveries == 1 {
			for range 4 {
				err := s.Refresh(context.Background(), func() ([]Route, error) { t.Fatal("concurrent discovery"); return nil, nil }, false)
				if !errors.Is(err, ErrBusy) {
					t.Fatal("missing busy result", err)
				}
			}
			return nil, nil
		}
		if discoveries > 2 {
			t.Fatal("refresh loop")
		}
		return []Route{{Harness: "opencode", Model: "custom-local/test"}}, nil
	}
	if err := s.Refresh(context.Background(), discover, false); err != nil {
		t.Fatal(err)
	}
	d, err := s.Load()
	if err != nil || len(d.Active) != 1 || discoveries != 2 {
		t.Fatalf("last activation not applied: %+v %v", d, err)
	}
}

func TestConflictingReleaseDoesNotBlockOtherModels(t *testing.T) {
	d := newDatabase()
	now := time.Now().UTC()
	d.Active = []Route{{Harness: "codex", Model: "same"}, {Harness: "opencode", Model: "public/same"}, {Harness: "opencode", Model: "public/other"}}
	for i, r := range d.Active {
		name := "same"
		if i == 2 {
			name = "other"
		}
		d.Refs[r.key()] = reference{Checked: now, Canonical: "lab/" + name, Release: fmt.Sprintf("2026-01-0%d", i+1)}
	}
	targets := d.targets(Bench, now)
	if len(targets) != 3 || targets["lab/other@2026-01-03"].Canonical != "lab/other" {
		t.Fatal(targets)
	}
	for id, tgt := range targets {
		if tgt.resultKey() != id {
			t.Fatalf("release key %q collapsed to %q", id, tgt.resultKey())
		}
	}
}

func TestSharedCanonicalScoresAreIsolatedByRelease(t *testing.T) {
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	d := newDatabase()
	d.Active = []Route{{Harness: "opencode", Model: "provider-a/same", Levels: []string{"high"}}, {Harness: "opencode", Model: "provider-b/same", Levels: []string{"high"}}}
	for i, r := range d.Active {
		d.Refs[r.key()] = reference{Checked: now, Canonical: "lab/same", Release: fmt.Sprintf("2026-01-0%d", i+1), Tools: new(bool), JSON: new(bool)}
	}
	feed, aa := 0, 0
	s := localStore(t, &now, func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/usage":
			return fixtureResponse(200, "{}"), nil
		case benchLMFeedPath:
			feed++
			if req.URL.Query().Get("modelKeys") != "same" {
				t.Fatal("duplicate HTTP lookup")
			}
			return fixtureResponse(200, `{"pagination":{"total":1},"items":[{"modelKey":"same","creator":"Lab","releaseDate":"2026-01-01","surfaceScores":{"coding":{"score":72,"evidenceStatus":"supported"},"agentic":null,"reasoning":null,"instructionFollowing":null}}]}`), nil
		case aaFreeModelsPath:
			aa++
			return fixtureResponse(200, aaPageJSON(1, 1, false, 5, aaRowJSON("a", "Same (High)", "same-high", "Lab", "2026-01-01", 25), aaRowJSON("b", "Same (High)", "same-high", "Lab", "2026-01-02", 33))), nil
		default:
			t.Fatalf("unexpected request %q", req.URL.Path)
			return nil, nil
		}
	})
	for _, source := range []string{Bench, AA} {
		if err := s.SetKey(source, "fixture-only"); err != nil {
			t.Fatal(err)
		}
		s.refreshOne(context.Background(), d, source, false)
		if st := d.States[source]; st == nil || st.Error != "" {
			t.Fatalf("source %s: %+v", source, st)
		}
	}
	if feed != 1 || aa != 1 {
		t.Fatalf("requests %d %d", feed, aa)
	}
	if d.details(d.Active[0], now).Base["code"] != "72" || d.details(d.Active[1], now).Base["code"] != "?" || d.Benchmarks["lab/same@2026-01-02"].Diagnostic.Reason != "release_mismatch" {
		t.Fatalf("crossed releases: %+v", d.Benchmarks)
	}
	for i, want := range []float64{25, 33} {
		if got := d.Mode(d.Active[i], "high", now).AA; got == nil || *got != want {
			t.Fatalf("AA crossed releases: %+v", d.Intelligence)
		}
	}
}

func TestRollingAliasCannotInheritReleaseRatings(t *testing.T) {
	m := modelMetadata{ID: "~vendor/name-latest:free", Type: "chat", Canonical: "vendor/name-5", Release: "2026-01-01"}
	m.Capabilities.Tools.Supported = new(bool)
	if got := m.reference("openrouter", m.ID, "hash", time.Now()); got.identity() != "" || got.Tools == nil {
		t.Fatalf("incorrect alias projection: %+v", got)
	}
}

func TestCorruptCacheDoesNotBlockReadFallbackOrKeyRemoval(t *testing.T) {
	now := time.Now().UTC()
	s := localStore(t, &now, nil)
	if err := s.SetKey(AA, "fake"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.file(), []byte("truncated"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := s.Load()
	if !errors.Is(err, errInvalid) {
		t.Fatal(err)
	}
	if got := db.Describe(Route{}, "high", "free ctx=100", time.Now()); got != "pool(free ctx=100) | ref(?) | base(?) | mode(?)" {
		t.Fatal(got)
	}
	if err := s.SetKey(AA, ""); err != nil || s.configured(AA) {
		t.Fatal("could not remove key", err)
	}
	if _, err := s.Load(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(s.file() + ".invalid"); err != nil || string(b) != "truncated" {
		t.Fatal("did not preserve broken snapshot")
	}
}

func TestBenchReadLimitsGrowsKnownLimitForPaidPlans(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	st := &sourceState{Used: 10, Limit: 1000, Reset: now.Add(time.Hour)}
	r := requestSession{source: Bench, state: st}
	resp := fixtureResponse(200, "{}")
	resp.Header.Set("X-Data-Monthly-Remaining", "5000")
	r.readLimits(resp, now)
	if st.Limit != 5000 || st.Used != 0 {
		t.Fatalf("paid plan limit not adopted: %+v", st)
	}
	resp.Header.Set("X-Data-Monthly-Remaining", "3500")
	r.readLimits(resp, now)
	if st.Limit != 5000 || st.Used != 1500 {
		t.Fatalf("remaining count not applied to known paid limit: %+v", st)
	}
}

func TestRefreshConsumesPendingTriggerAndClearsMarker(t *testing.T) {
	now := time.Now().UTC()
	s := localStore(t, &now, func(*http.Request) (*http.Response, error) { t.Fatal("unexpected request"); return nil, nil })
	started := make(chan struct{})
	release := make(chan struct{})
	var discoveries atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- s.Refresh(context.Background(), func() ([]Route, error) {
			n := discoveries.Add(1)
			if n == 1 {
				close(started)
				<-release
			}
			return []Route{{Harness: "opencode", Model: fmt.Sprintf("m-%d", n)}}, nil
		}, false)
	}()
	<-started
	for range 3 {
		if err := s.Refresh(context.Background(), func() ([]Route, error) { t.Fatal("concurrent discovery"); return nil, nil }, false); !errors.Is(err, ErrBusy) {
			t.Fatalf("missing busy result: %v", err)
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	d, err := s.Load()
	if err != nil || len(d.Active) != 1 || d.Active[0].Model != fmt.Sprintf("m-%d", discoveries.Load()) || discoveries.Load() < 2 {
		t.Fatalf("pending trigger was dropped: active=%+v discoveries=%d err=%v", d.Active, discoveries.Load(), err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, ".pending")); !os.IsNotExist(err) {
		t.Fatalf(".pending was not consumed: %v", err)
	}
}
