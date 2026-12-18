package modelcards

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestCardLinksArePublicCachedAndReversible(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	const apiID = "deepseek/deepseek-v4.1-flash-1214"
	const target = "openrouter/" + apiID
	const date = "2026-12-14"
	shard := `{"id":"openrouter","models":{"deepseek/deepseek-v4.1-flash-1214":{"id":"deepseek/deepseek-v4.1-flash-1214","type":"chat","canonical_id":"deepseek/deepseek-v4.1-flash-1214","release_date":"2026-12-14","capabilities":{"tools":{"supported":true},"structured_output":true}}}}`
	var requests, decisions int
	s := localStore(t, &now, func(req *http.Request) (*http.Response, error) {
		requests++
		if req.Host != "models.dev" || req.Header.Get("Authorization") != "" {
			t.Fatal("unexpected request")
		}
		switch req.URL.Path {
		case modelsBase + "index.json":
			return fixtureResponse(200, fmt.Sprintf(`{"version":1,"providers":{"openrouter":{"hash":"%.8x"}}}`, sha256.Sum256([]byte(shard)))), nil
		case modelsBase + "providers/openrouter.json":
			return fixtureResponse(200, shard), nil
		}
		t.Fatal("private model or unknown provider was sent externally")
		return nil, nil
	})
	first := Route{Harness: "opencode", Model: "custom-internal/deepseek-v4.1-flash-1214-free"}
	second := Route{Harness: "opencode", Model: "custom-tenant/" + apiID}
	direct := Route{Harness: "opencode", Model: target}
	inactive := Route{Harness: "opencode", Model: "custom-private/not-enabled"}
	rolling := Route{Harness: "opencode", Model: "custom-private/deepseek-latest:free"}
	active := []Route{first, second, direct, rolling}
	s.ChooseLinks = func(_ context.Context, qs []LinkQuestion) ([]int, error) {
		decisions++
		raw, _ := json.Marshal(qs)
		if strings.Contains(string(raw), "custom-") || strings.Contains(string(raw), "tenant") || len(qs) != 1 || qs[0].Hint != apiID || len(qs[0].Candidates) != 1 || qs[0].Candidates[0].Key != target {
			t.Fatalf("expected one deduplicated public question: %s", raw)
		}
		return []int{0}, nil
	}
	sync := func() *Database {
		t.Helper()
		if err := s.Refresh(context.Background(), func() ([]Route, error) { return active, nil }, false); err != nil {
			t.Fatal(err)
		}
		d, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	db := sync()
	if requests != 2 || decisions != 1 || db.referenceKey(first) != target || db.referenceKey(second) != target || db.Refs[target].Release != date || len(db.Links) != 2 {
		t.Fatalf("initial requests %d decisions %d links %+v", requests, decisions, db.Links)
	}
	if _, ok := db.activeLink(rolling); ok {
		t.Fatal("rolling alias must stay unknown")
	}
	if _, ok := db.activeLink(inactive); ok {
		t.Fatal("inactive route was processed")
	}
	if link := db.Links[linkKey(first)]; link.To != target || link.Current || link.Identity != "deepseek/deepseek-v4.1-flash-1214@2026-12-14" {
		t.Fatalf("unexpected automatic link: %+v", link)
	}
	db = sync()
	if requests != 2 || decisions != 1 {
		t.Fatal("repeated refresh incurred extra requests")
	}
	// If the target itself changes version, the old link may not silently move.
	ref := db.Refs[target]
	ref.Release = "2026-12-15"
	db.Refs[target] = ref
	if _, valid := db.activeLink(second); valid {
		t.Fatal("unreviewed release change")
	}
	active = nil
	now = now.Add(8 * 24 * time.Hour)
	sync()
	if decisions != 1 || requests != 2 {
		t.Fatal("inactive routes incurred charges")
	}
}

func TestLinkMatchingVersionAndCreatorGuards(t *testing.T) {
	const id = "deepseek-v4.1-flash"
	hit := func(key, canonical, date string) publicMatch {
		return publicMatch{key, reference{Canonical: canonical, Hash: "verified", Release: date}}
	}
	old := hit("openrouter/deepseek/"+id, "deepseek/"+id, "2026-09-10")
	newRelease := hit("opencode-go/"+id, "deepseek/"+id+"-1214", "2026-12-14")
	dated := hit("openrouter/deepseek/"+id+"-1214", "deepseek/"+id+"-1214", "2026-12-14")
	fast := hit("opencode/"+id+"-fast", "deepseek/"+id+"-1214", "2026-12-15")
	bare := Route{Harness: "opencode", Model: "custom-example/deepseek/" + id}
	hits := []publicMatch{old, newRelease, dated, fast}
	if _, opts := linkQuestion(bare, hits); len(opts) != 0 {
		t.Fatal("mixed releases were linked")
	}
	if _, opts := linkQuestion(Route{Harness: "opencode", Model: "custom-example/other/" + id + "-1214"}, hits); len(opts) != 0 {
		t.Fatal("wrong manufacturer matched")
	}
	r := Route{Harness: "opencode", Model: "custom-example/" + id + "-1214-free"}
	if _, opts := linkQuestion(r, hits); len(opts) != 1 || opts[0].key != dated.key {
		t.Fatalf("exact API ID lost: %+v", opts)
	}
	// Multiple active IDs for one release should resolve to one answer.
	duplicate := hit("opencode/"+id+"-1214", dated.ref.Canonical, dated.ref.Release)
	repeats := []publicMatch{dated, duplicate, dated, duplicate, dated, duplicate, dated}
	if q, opts := linkQuestion(r, repeats); len(opts) != 1 || len(q.Candidates) != 1 || opts[0].key != dated.key {
		t.Fatalf("duplicate decision choices: %+v", q)
	}
	duplicate.ref.Release = "2026-12-15"
	if _, opts := linkQuestion(r, append(repeats, duplicate)); len(opts) != 0 {
		t.Fatal("conflicting release beyond the first six rows was ignored")
	}
	db := newDatabase()
	if !db.canLink(Route{Harness: "opencode", Model: "custom-example/" + id + "-1214"}) {
		t.Fatal("unverified public canonical route should be eligible for automatic linking")
	}
	if db.lookup(Bench, "deepseek/"+id+"-1214@2026-12-14") != "" {
		t.Fatal("cross-release benchmark alias")
	}
	db.Refs[old.key] = old.ref
	if db.canLink(Route{Harness: "opencode", Model: old.key}) {
		t.Fatal("a direct confirmed release was sent to JEV")
	}
}

func TestDatedMakerQuestion(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	api := Route{Harness: "opencode", Model: "custom-local/subq-savant-1.4-free"}
	canonical := "subquadratic/subq-savant-1.4"
	ref := func(day string) reference { return reference{Canonical: canonical, Release: day, Hash: "verified"} }
	hits := []publicMatch{{"opencode/subq-savant-1.4-free", ref("2026-12-04")}, {"opencode-go/subq-savant-1.4-free", ref("2026-12-06")}}
	makePass := func(provider, name, modelJSON string) *catalogPass {
		t.Helper()
		var idx providerIndex
		data := `{"version":1,"providers":{"` + provider + `":{"id":"` + provider + `","name":"` + name + `","hash":"hash"}}}`
		if err := json.Unmarshal([]byte(data), &idx); err != nil {
			t.Fatal(err)
		}
		var model modelMetadata
		if err := json.Unmarshal([]byte(modelJSON), &model); err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(model)
		if err != nil {
			t.Fatal(err)
		}
		_, id := canonicalParts(model.ID)
		return &catalogPass{index: idx, shards: map[string]map[string]json.RawMessage{provider: {id: encoded}}}
	}
	maker := `{"id":"subq-savant-1.4","type":"chat","status":"active","canonical_id":"subquadratic/subq-savant-1.4","release_date":"2026-12-02"}`
	pass := makePass("subquadratic", "Subquadratic", maker)
	_, got, err := pass.datedMakerQuestion(context.Background(), api, hits, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].key != "subquadratic/subq-savant-1.4" {
		t.Fatalf("expected unique maker evidence, got %+v", got)
	}
	fallbackAPI := Route{Harness: "opencode", Model: "custom-local/acme-widget-1.4-free"}
	fallbackHits := []publicMatch{{"opencode/acme-widget-1.4-free", reference{Canonical: "acmelabs/acme-widget-1.4", Release: "2026-12-04", Hash: "verified"}}, {"opencode-go/acme-widget-1.4-free", reference{Canonical: "acmelabs/acme-widget-1.4", Release: "2026-12-06", Hash: "verified"}}}
	fallbackMaker := `{"id":"acme-widget-1.4","type":"chat","status":"active","canonical_id":"acmelabs/acme-widget-1.4","release_date":"2026-12-02"}`
	cases := []struct {
		name                         string
		api                          Route
		hits                         []publicMatch
		provider, nameInIndex, model string
		want                         bool
	}{
		{"single portal", api, []publicMatch{hits[0], {"opencode/subq-savant-1.4-free", ref("2026-12-06")}}, "subquadratic", "Subquadratic", maker, false},
		{"same date", api, []publicMatch{hits[0], {"opencode-go/subq-savant-1.4-free", ref("2026-12-04")}}, "subquadratic", "Subquadratic", maker, false},
		{"maker after earliest listing", api, hits, "subquadratic", "Subquadratic", strings.Replace(maker, "2026-12-02", "2026-12-05", 1), false},
		{"mismatched provider identity", api, hits, "subquadratic", "Subquadratic", maker, false},
		{"token fallback", fallbackAPI, fallbackHits, "acme", "Acme", fallbackMaker, true},
		{"mismatched canonical", api, hits, "subquadratic", "Subquadratic", strings.Replace(maker, "subquadratic/", "other/", 1), false},
		{"no dotted version", Route{Harness: "opencode", Model: "custom-local/subq-savant-14-free"}, []publicMatch{{"opencode/subq-savant-14-free", reference{Canonical: "subquadratic/subq-savant-14", Release: "2026-12-04", Hash: "verified"}}, {"opencode-go/subq-savant-14-free", reference{Canonical: "subquadratic/subq-savant-14", Release: "2026-12-06", Hash: "verified"}}}, "subquadratic", "Subquadratic", strings.Replace(maker, "subq-savant-1.4", "subq-savant-14", -1), false},
		{"deprecated maker", api, hits, "subquadratic", "Subquadratic", strings.Replace(maker, `"status":"active"`, `"status":"deprecated"`, 1), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := tc.provider
			p := makePass(provider, tc.nameInIndex, tc.model)
			if tc.name == "mismatched provider identity" {
				spec := p.index.Providers[provider]
				spec.ID = "other"
				p.index.Providers[provider] = spec
			}
			_, got, err := p.datedMakerQuestion(context.Background(), tc.api, tc.hits, now)
			if err != nil {
				t.Fatal(err)
			}
			if (len(got) == 1) != tc.want {
				t.Fatalf("want candidate=%v, got %+v", tc.want, got)
			}
		})
	}
}

func TestLinkRetriesAndMissingCache(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	r := Route{Harness: "opencode", Model: "custom-private/acme/sample-1"}
	db := newDatabase()
	db.Active = []Route{r}
	var idx providerIndex
	json.Unmarshal([]byte(`{"providers":{"opencode":{"hash":"abc"}}}`), &idx)
	pass := catalogPass{index: idx, shards: map[string]map[string]json.RawMessage{
		"opencode": {"sample-1": json.RawMessage(`{"type":"chat","id":"sample-1","canonical_id":"acme/sample-1","release_date":"2026-12-10"}`)},
	}}
	var calls int
	s := Store{ChooseLinks: func(context.Context, []LinkQuestion) ([]int, error) {
		calls++
		switch calls {
		case 1:
			return nil, errors.New("temporary error with private text")
		case 2:
			return []int{-1}, nil
		case 3:
			return []int{9}, nil
		default:
			return []int{0}, nil
		}
	}}
	sync := func() {
		t.Helper()
		if err := db.refreshLinks(context.Background(), &pass, s, now, false); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	sync()
	if calls != 1 || db.Links[linkKey(r)].Reason != "match_failed" {
		t.Fatal("immediate retry after failure")
	}
	info := s.Inspect(db, r, now).Sources[0]
	if info.Reason != "match_failed" || info.Next != stamp(now.Add(time.Hour)) || info.Checked != stamp(now) {
		t.Fatalf("unhelpful failure status: %+v", info)
	}
	now = now.Add(time.Hour)
	sync()
	sync()
	if calls != 2 || db.Links[linkKey(r)].Reason != "match_declined" || db.referenceKey(r) != "" {
		t.Fatal("no-match should be a valid negative result")
	}
	now = now.Add(6 * 24 * time.Hour)
	sync()
	if calls != 2 {
		t.Fatal("negative decision was not cached")
	}
	s.LinkRevision++
	sync()
	if calls != 3 || db.referenceKey(r) != "" || db.Links[linkKey(r)].Reason != "match_failed" {
		t.Fatal("out-of-range answer should not be used")
	}
	now = now.Add(time.Hour)
	sync()
	if calls != 4 || db.referenceKey(r) != "opencode/sample-1" {
		t.Fatal("retry failed to recover")
	}
}

type currentFixture struct {
	now      time.Time
	store    Store
	route    Route
	target   string
	direct   string
	date     string
	requests int
}

func newCurrentFixture(t *testing.T, directCanonical, directRelease, makerModels string, choose func([]LinkQuestion) ([]int, error)) *currentFixture {
	t.Helper()
	f := &currentFixture{
		now:    time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		route:  Route{Harness: "opencode", Model: "fake-relay/familyalias/widget-9", Current: true},
		target: "acme/widget-9",
		direct: "acme/widget-9",
		date:   directRelease,
	}
	directShard := fmt.Sprintf(`{"id":"fake-relay","models":{"familyalias/widget-9":{"id":"familyalias/widget-9","type":"chat","canonical_id":"%s","release_date":"%s"}}}`, directCanonical, directRelease)
	makerShard := fmt.Sprintf(`{"id":"acme","models":%s}`, makerModels)
	f.store = localStore(t, &f.now, func(req *http.Request) (*http.Response, error) {
		f.requests++
		if req.Host != "models.dev" || req.Header.Get("Authorization") != "" || req.Header.Get("x-api-key") != "" {
			t.Fatal("unexpected request")
		}
		switch req.URL.Path {
		case modelsBase + "index.json":
			return fixtureResponse(200, fmt.Sprintf(`{"version":1,"providers":{"fake-relay":{"hash":"%.8x"},"acme":{"hash":"%.8x"}}}`,
				sha256.Sum256([]byte(directShard)), sha256.Sum256([]byte(makerShard)))), nil
		case modelsBase + "providers/fake-relay.json":
			return fixtureResponse(200, directShard), nil
		case modelsBase + "providers/acme.json":
			return fixtureResponse(200, makerShard), nil
		}
		t.Fatalf("private model or unknown provider was sent externally: %s", req.URL.Path)
		return nil, nil
	})
	f.store.ChooseLinks = func(_ context.Context, qs []LinkQuestion) ([]int, error) {
		if choose == nil {
			t.Fatalf("unexpected current question: %+v", qs)
		}
		return choose(qs)
	}
	return f
}

func (f *currentFixture) sync(t *testing.T, active []Route) *Database {
	t.Helper()
	if active == nil {
		active = []Route{f.route}
	}
	if err := f.store.Refresh(context.Background(), func() ([]Route, error) { return active, nil }, false); err != nil {
		t.Fatal(err)
	}
	db, err := f.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestCurrentLinkResolvesLatestPublicMakerCanonical(t *testing.T) {
	f := newCurrentFixture(t, "acme/widget-9", "2026-09-10",
		`{"widget-9":{"id":"widget-9","type":"chat","canonical_id":"acme/widget-9-1214","release_date":"2026-12-14"}}`,
		func(qs []LinkQuestion) ([]int, error) {
			raw, _ := json.Marshal(qs)
			if strings.Contains(string(raw), "fake-relay") || strings.Contains(string(raw), "familyalias") || strings.Contains(string(raw), "custom-") {
				t.Fatalf("local route data leaked into JEV question: %s", raw)
			}
			if len(qs) != 1 || !qs[0].Current || qs[0].Hint != "acme/widget-9" || len(qs[0].Candidates) != 1 ||
				qs[0].Candidates[0].Key != "acme/widget-9" || qs[0].Candidates[0].Canonical != "acme/widget-9-1214" || qs[0].Candidates[0].Release != "2026-12-14" {
				t.Fatalf("unexpected public current question: %s", raw)
			}
			return []int{0}, nil
		})
	db := f.sync(t, nil)
	bare := Route{Harness: f.route.Harness, Model: f.route.Model}
	link := db.Links[linkKey(f.route)]
	if f.requests != 3 || db.referenceKey(f.route) != f.target || db.referenceKey(bare) != f.target {
		t.Fatalf("current link not resolved: requests=%d key=%q links=%+v", f.requests, db.referenceKey(bare), db.Links)
	}
	if !link.Current || link.To != f.target || link.Identity != "acme/widget-9-1214@2026-12-14" || db.Refs[f.target].Release != "2026-12-14" {
		t.Fatalf("unexpected current link: %+v ref=%+v", link, db.Refs[f.target])
	}
	db = f.sync(t, nil)
	if f.requests != 3 || db.referenceKey(bare) != f.target {
		t.Fatal("repeated refresh incurred extra requests")
	}
	// Identity changes and stale pins are not trusted.
	ref := db.Refs[f.target]
	changed := ref
	changed.Release = "2026-12-15"
	db.Refs[f.target] = changed
	if _, ok := db.activeLink(f.route); ok || db.referenceKey(bare) != "" {
		t.Fatal("changed target identity remained active")
	}
	db.Refs[f.target] = ref
	directKey := f.route.key()
	direct := db.Refs[directKey]
	direct.Release = "2026-12-20"
	db.Refs[directKey] = direct
	if _, ok := db.activeLink(f.route); ok || db.referenceKey(bare) != "" {
		t.Fatal("stale pin remained active after direct reference advanced")
	}
	direct.Release = "2026-09-10"
	db.Refs[directKey] = direct
	// Removing Current must not keep applying the current-only link.
	db.Active[0].Current = false
	if _, ok := db.activeLink(bare); ok || db.referenceKey(bare) == f.target || db.RouteCurrent(bare) {
		t.Fatal("current link survived removal of Current")
	}
}

func TestCurrentLinkRejectsStaleAmbiguousMissingAndDeclined(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	run := func(t *testing.T, directRelease, makerModels string, choose func([]LinkQuestion) ([]int, error)) *Database {
		t.Helper()
		f := newCurrentFixture(t, "acme/widget-9", directRelease, makerModels, choose)
		f.now = now
		db := f.sync(t, nil)
		bare := Route{Harness: f.route.Harness, Model: f.route.Model}
		if db.referenceKey(bare) != "" || db.referenceKey(f.route) != "" {
			t.Fatalf("current model received stale scores: %q", db.referenceKey(bare))
		}
		link := db.Links[linkKey(f.route)]
		if !link.Current {
			t.Fatalf("negative current decision not marked current: %+v", link)
		}
		return db
	}

	t.Run("stale-suffix", func(t *testing.T) {
		run(t, "2026-09-10", `{"widget-9":{"id":"widget-9","type":"chat","canonical_id":"acme/widget-9-1213","release_date":"2026-12-14"}}`, nil)
	})
	t.Run("older-than-direct", func(t *testing.T) {
		run(t, "2026-12-20", `{"widget-9":{"id":"widget-9","type":"chat","canonical_id":"acme/widget-9-1214","release_date":"2026-12-14"}}`, nil)
	})
	t.Run("ambiguous", func(t *testing.T) {
		db := run(t, "2026-09-10",
			`{"widget-9":{"id":"widget-9","type":"chat","canonical_id":"acme/widget-9-1214","release_date":"2026-12-14"},"widget-9-new":{"id":"widget-9-new","type":"chat","canonical_id":"acme/widget-9-1215","release_date":"2026-12-15"}}`, nil)
		if db.Links[linkKey(Route{Harness: "opencode", Model: "fake-relay/familyalias/widget-9"})].Reason != "conflicting_releases" {
			t.Fatal("ambiguous current candidates not rejected")
		}
	})
	t.Run("missing", func(t *testing.T) {
		run(t, "2026-09-10", `{"other":{"id":"other","type":"chat","canonical_id":"acme/other-1214","release_date":"2026-12-14"}}`, nil)
	})
	t.Run("declined-and-cached", func(t *testing.T) {
		var decisions int
		f := newCurrentFixture(t, "acme/widget-9", "2026-09-10",
			`{"widget-9":{"id":"widget-9","type":"chat","canonical_id":"acme/widget-9-1214","release_date":"2026-12-14"}}`,
			func(qs []LinkQuestion) ([]int, error) {
				decisions++
				return []int{-1}, nil
			})
		db := f.sync(t, nil)
		bare := Route{Harness: f.route.Harness, Model: f.route.Model}
		if decisions != 1 || db.referenceKey(bare) != "" || db.Links[linkKey(f.route)].Reason != "match_declined" {
			t.Fatal("declined current link assigned a reference")
		}
		for range 3 {
			db = f.sync(t, nil)
		}
		if decisions != 1 || f.requests != 3 || db.referenceKey(bare) != "" {
			t.Fatal("negative current link retried on every due check")
		}
		f.now = f.now.Add(regular)
		db = f.sync(t, nil)
		if decisions != 2 || db.referenceKey(bare) != "" {
			t.Fatal("negative current link did not retry on its regular schedule")
		}
	})
	t.Run("failed", func(t *testing.T) {
		var decisions int
		f := newCurrentFixture(t, "acme/widget-9", "2026-09-10",
			`{"widget-9":{"id":"widget-9","type":"chat","canonical_id":"acme/widget-9-1214","release_date":"2026-12-14"}}`,
			func(qs []LinkQuestion) ([]int, error) {
				decisions++
				if decisions == 1 {
					return nil, errors.New("temporary failure")
				}
				return []int{0}, nil
			})
		db := f.sync(t, nil)
		bare := Route{Harness: f.route.Harness, Model: f.route.Model}
		if db.referenceKey(bare) != "" || db.Links[linkKey(f.route)].Reason != "match_failed" {
			t.Fatal("failed current link assigned a reference")
		}
		f.now = f.now.Add(time.Hour)
		db = f.sync(t, nil)
		if decisions != 2 || db.referenceKey(bare) != f.target {
			t.Fatal("failed current link did not recover")
		}
	})
}

func TestCurrentLinkPrefersExactDirectIDWhenCanonicalSame(t *testing.T) {
	f := newCurrentFixture(t, "acme/widget-9-1214", "2026-12-14",
		`{"widget-9":{"id":"widget-9","type":"chat","canonical_id":"acme/widget-9-1214","release_date":"2026-12-14"},"widget-9-alias":{"id":"widget-9-alias","type":"chat","canonical_id":"acme/widget-9-1214","release_date":"2026-12-14"}}`,
		func(qs []LinkQuestion) ([]int, error) {
			if len(qs) != 1 || !qs[0].Current || qs[0].Hint != "acme/widget-9" || len(qs[0].Candidates) != 1 || qs[0].Candidates[0].Key != "fake-relay/familyalias/widget-9" {
				t.Fatalf("expected exact direct ID candidate: %+v", qs)
			}
			return []int{0}, nil
		})
	db := f.sync(t, nil)
	bare := Route{Harness: f.route.Harness, Model: f.route.Model}
	if db.referenceKey(bare) != "fake-relay/familyalias/widget-9" || db.Links[linkKey(f.route)].To != "fake-relay/familyalias/widget-9" {
		t.Fatalf("exact direct ID was not preferred: %+v", db.Links)
	}
}

func TestCurrentLinkForbidsLatestAndPrivateRoutes(t *testing.T) {
	db := newDatabase()
	for _, r := range []Route{
		{Harness: "opencode", Model: "fake-relay/familyalias/widget-latest", Current: true},
		{Harness: "opencode", Model: "fake-relay/familyalias/latest-widget", Current: true},
		{Harness: "opencode", Model: "custom-private/acme/widget-9", Current: true},
	} {
		db.Active = []Route{r}
		if db.canLink(r) || db.referenceKey(r) != "" {
			t.Fatalf("unsafe current route was eligible: %+v", r)
		}
	}
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	s := localStore(t, &now, func(req *http.Request) (*http.Response, error) {
		t.Fatal("private current route contacted an external service")
		return nil, nil
	})
	r := Route{Harness: "opencode", Model: "custom-private/acme/widget-9", Current: true}
	if err := s.Refresh(context.Background(), func() ([]Route, error) { return []Route{r}, nil }, false); err != nil {
		t.Fatal(err)
	}
}

func TestCurrentLinkOneChoicePerReleaseExcludesRetiredModels(t *testing.T) {
	calls := 0
	f := newCurrentFixture(t, "acme/widget-9", "2026-09-10", `{
        "a":{"id":"a","type":"chat","status":"deprecated","canonical_id":"acme/widget-9-1214","release_date":"2026-12-14"},
        "b":{"id":"b","type":"chat","status":"Deprecated","canonical_id":"acme/widget-9-1017","release_date":"2026-10-17"},
        "widget-9":{"id":"widget-9","type":"chat","canonical_id":"acme/widget-9-1214","release_date":"2026-12-14"},
        "widget-9-same":{"id":"widget-9-same","type":"chat","canonical_id":"acme/widget-9-1214","release_date":"2026-12-14"}
    }`, func(qs []LinkQuestion) ([]int, error) {
		calls++
		if len(qs) != 1 || !qs[0].Current || len(qs[0].Candidates) != 1 || qs[0].Candidates[0].Key != "acme/widget-9" {
			t.Fatalf("retired or duplicate choice: %+v", qs)
		}
		return []int{0}, nil
	})
	db := f.sync(t, nil)
	if calls != 1 || db.referenceKey(f.route) != f.target {
		t.Fatalf("bad link decisions=%d links=%+v", calls, db.Links)
	}
}

func TestLinkRetryAfterMatcherUpgrade(t *testing.T) {
	now := time.Now().UTC()
	d := newDatabase()
	r := Route{Harness: "opencode", Model: "custom-local/lab-v2.1"}
	d.Active = []Route{r}
	old := catalogLink{Reason: "conflicting_releases", Next: now.Add(regular), Revision: 8}
	d.Links = map[string]catalogLink{linkKey(r): old}
	if len(d.dueLinks(8, now, false)) != 1 {
		t.Fatal("old miss blocked re-check")
	}
	old.Matcher = matcherVersion
	d.Links[linkKey(r)] = old
	if len(d.dueLinks(8, now, false)) != 0 {
		t.Fatal("new miss caused repeated requests")
	}
}
