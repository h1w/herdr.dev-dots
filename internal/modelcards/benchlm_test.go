package modelcards

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

const benchAttribution = "Data from BenchLM.ai; retain supplied publisher attribution and license notices"

func TestBenchLMMapsSurfacesAndPreservesEvidence(t *testing.T) {
	feed := readFixture(t, "benchlm-feed.json")
	get, calls := recordingFetch(t, func(path string, query url.Values) (string, error) {
		if path != benchLMFeedPath {
			t.Errorf("path = %q, want %q", path, benchLMFeedPath)
		}
		return feed, nil
	})
	targets := []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02", Levels: []string{"low", "medium", "high"}},
		{Canonical: "openai/gpt-6-luna", Release: "2026-09-22"},
	}

	got, err := BenchLM(context.Background(), get, targets)
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("requests = %d, want 1", len(*calls))
	}
	query := (*calls)[0].query
	if query.Get("surfaces") != benchLMSurfaceList {
		t.Errorf("surfaces = %q, want %q", query.Get("surfaces"), benchLMSurfaceList)
	}

	gemini := got["google/gemini-3.8-flash"]
	if want := (Score{Value: 65.2}); gemini.Base["code"] != want {
		t.Errorf("code = %+v, want %+v", gemini.Base["code"], want)
	}
	if want := (Score{Value: 0, Estimated: true}); gemini.Base["agent"] != want {
		t.Errorf("agent = %+v, want %+v (zero must survive)", gemini.Base["agent"], want)
	}
	if _, ok := gemini.Base["reason"]; ok {
		t.Errorf("reason = %+v, want missing for a null score", gemini.Base["reason"])
	}
	if want := (Score{Value: 65.7, Estimated: true, Sensitive: true}); gemini.Base["follow"] != want {
		t.Errorf("follow = %+v, want %+v", gemini.Base["follow"], want)
	}
	if gemini.Method != "bench-align-v6.0-2026-11-19" {
		t.Errorf("method = %q", gemini.Method)
	}
	if gemini.AsOf != "2026-12-16" {
		t.Errorf("as of = %q", gemini.AsOf)
	}
	if gemini.Attribution != benchAttribution {
		t.Errorf("attribution = %q", gemini.Attribution)
	}

	luna := got["openai/gpt-6-luna"]
	if luna.Base["code"].Value != 62.5 || luna.Base["agent"].Value != 63.3 ||
		luna.Base["reason"].Value != 56.8 || luna.Base["follow"].Value != 57.2 {
		t.Errorf("luna base = %+v", luna.Base)
	}
	if !luna.Base["follow"].Sensitive {
		t.Errorf("luna follow = %+v, want sensitive", luna.Base["follow"])
	}
}

func TestBenchLMReleaseDateMismatchIsMissing(t *testing.T) {
	feed := readFixture(t, "benchlm-feed.json")
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return feed, nil })
	diagnostic := &sourceDiagnostic{}
	targets := []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-03", diagnostic: diagnostic}, // source says 2026-09-02
		{Canonical: "openai/gpt-6-luna", Release: "2026-09-22"},
	}
	got, err := BenchLM(context.Background(), get, targets)
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if _, ok := got["google/gemini-3.8-flash"]; ok {
		t.Errorf("release mismatch must not match: %+v", got)
	}
	if diagnostic.Reason != "release_mismatch" || diagnostic.SourceRelease != "2026-09-02" {
		t.Fatalf("diagnostic = %+v", diagnostic)
	}
	if len(diagnostic.Published) != 1 || diagnostic.Published[0].Release != "2026-09-02" || diagnostic.Published[0].Base["code"].Value != 65.2 {
		t.Fatalf("published mismatch reference = %+v", diagnostic.Published)
	}
	if diagnostic.attribution != benchAttribution || diagnostic.asOf != "2026-12-16" || diagnostic.method == "" {
		t.Fatalf("missing source credit: %+v", diagnostic)
	}
	if _, ok := got["openai/gpt-6-luna"]; !ok {
		t.Errorf("exact release must match: %+v", got)
	}
}

func TestBenchLMNemotronKeyIsReleaseSpecific(t *testing.T) {
	db, err := (Store{Dir: t.TempDir()}).Load()
	if err != nil {
		t.Fatal(err)
	}
	target := Target{Canonical: "nvidia/nemotron-3-ultra-550b-a55b", Release: "2026-06-04"}
	id := target.Canonical + "@" + target.Release
	if got := db.lookup(Bench, id); got != "" {
		t.Fatalf("unexpected static alias %q", got)
	}
	db.Benchmarks[id] = ratingEntry{Lookup: "nemotron-3-ultra-500b", JEV: true}
	target.lookup = db.lookup(Bench, id)
	for _, other := range []Target{
		{Canonical: target.Canonical}, {Canonical: target.Canonical, Release: "2026-06-05"},
		{Canonical: "another/nemotron-3-ultra-550b-a55b", Release: target.Release},
		{Canonical: "nvidia/nemotron-3-ultra-550b-a55b-v2", Release: target.Release},
	} {
		if db.lookup(Bench, other.Canonical+"@"+other.Release) != "" {
			t.Errorf("alias should not be shared with %+v", other)
		}
	}
	for _, tc := range []struct {
		creator, date string
		want          bool
	}{
		{"NVIDIA", target.Release, true},
		{"Other", target.Release, false},
		{"NVIDIA", "2026-06-05", false},
	} {
		get, _ := recordingFetch(t, func(path string, q url.Values) (string, error) {
			if path != benchLMFeedPath || q.Get("modelKeys") != "nemotron-3-ultra-500b" {
				t.Fatalf("unexpected lookup %s %v", path, q)
			}
			return fmt.Sprintf(`{"pagination":{"total":1},"items":[{"modelKey":"nemotron-3-ultra-500b",
				"creator":%q,"releaseDate":%q,"surfaces":{"coding":{"score":42,"evidenceStatus":"supported"},
				"agentic":{},"reasoning":{},"instructionFollowing":{}}}]}`, tc.creator, tc.date), nil
		})
		got, err := BenchLM(context.Background(), get, []Target{target})
		_, matched := got[target.Canonical]
		if err != nil || matched != tc.want {
			t.Errorf("creator %q release %q: got %v, %v", tc.creator, tc.date, got, err)
		}
	}
}

func TestBenchLMUnmatchedKeysAreVerifiedMissing(t *testing.T) {
	feed := readFixture(t, "benchlm-unmatched.json")
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return feed, nil })
	got, err := BenchLM(context.Background(), get, []Target{{Canonical: "openai/gpt-6-luna", Release: "2026-09-22"}})
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want no result for unmatched key", got)
	}
}

func TestBenchLMFeedWithoutReleaseUsesCompare(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{
		benchFeedItem("gemini-3-8-flash", "", "Google", map[string]any{
			"coding": benchSurface(65.2, "", false),
		}),
		benchFeedItem("gpt-6-luna", "", "OpenAI", map[string]any{
			"coding": benchSurface(62.5, "", false),
		}),
	}, nil, 0, nil)
	compare := benchComparePage(t,
		benchCompareModel("gemini-3-8-flash", "2026-09-02", "Google", map[string]any{
			"coding":  map[string]any{"score": 65.2, "evidenceStatus": "supported"},
			"agentic": map[string]any{"score": 66.1, "evidenceStatus": "supported"},
		}),
		benchCompareModel("gpt-6-luna", "2026-09-22", "OpenAI", map[string]any{
			"coding": map[string]any{"score": 62.5, "evidenceStatus": "supported"},
		}),
	)
	get, calls := recordingFetch(t, func(path string, query url.Values) (string, error) {
		switch path {
		case benchLMFeedPath:
			return feed, nil
		case benchLMComparePath:
			return compare, nil
		default:
			return "", fmt.Errorf("unexpected path %q", path)
		}
	})

	got, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02", Levels: []string{"high"}},
		{Canonical: "openai/gpt-6-luna", Release: "2026-09-22"},
	})
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	ratings := got["google/gemini-3.8-flash"]
	if ratings.Base["code"] != (Score{Value: 65.2}) {
		t.Errorf("code = %+v, want supplemented supported score", ratings.Base["code"])
	}
	if ratings.Base["agent"].Value != 66.1 {
		t.Errorf("agent = %+v, want compare value", ratings.Base["agent"])
	}
	if len(*calls) != 2 || (*calls)[1].path != benchLMComparePath {
		t.Fatalf("calls = %+v, want feed then compare", *calls)
	}
	if keys := (*calls)[1].query.Get("modelKeys"); keys != "gemini-3-8-flash,gpt-6-luna" {
		t.Errorf("compare modelKeys = %q", keys)
	}
}

func TestBenchLMMissingReleaseAfterCompareIsNotAssigned(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{
		benchFeedItem("gemini-3-8-flash", "", "Google", map[string]any{
			"coding": benchSurface(65.2, "supported", false),
		}),
	}, nil, 0, nil)
	single := benchSinglePage(t, "gemini-3-8-flash", "", "Google", map[string]any{
		"coding": map[string]any{"score": 65.2, "evidenceStatus": "supported"},
	})
	get, _ := recordingFetch(t, func(path string, _ url.Values) (string, error) {
		if path == benchLMFeedPath {
			return feed, nil
		}
		return single, nil
	})
	got, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02"},
	})
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want no score without a verified release date", got)
	}
}

func TestBenchLMFeedWithoutSurfacesUsesCompare(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{
		benchFeedItem("gemini-3-8-flash", "2026-09-02", "Google", nil),
	}, nil, 0, nil)
	single := benchSinglePage(t, "gemini-3-8-flash", "2026-09-02", "Google", map[string]any{
		"coding":               map[string]any{"score": 65.2, "evidenceStatus": "supported"},
		"agentic":              map[string]any{"score": 66.1, "evidenceStatus": "supported"},
		"reasoning":            map[string]any{"score": 69.4, "evidenceStatus": "supported"},
		"instructionFollowing": map[string]any{"score": 65.7, "evidenceStatus": "estimated"},
	})
	get, _ := recordingFetch(t, func(path string, _ url.Values) (string, error) {
		if path == benchLMFeedPath {
			return feed, nil
		}
		return single, nil
	})
	got, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02"},
	})
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	ratings := got["google/gemini-3.8-flash"]
	if len(ratings.Base) != 4 {
		t.Errorf("base = %+v, want all four surfaces from compare", ratings.Base)
	}
	if !ratings.Base["follow"].Estimated {
		t.Errorf("follow = %+v, want estimated", ratings.Base["follow"])
	}
}

func TestBenchLMLoneItemUsesSingleModelEndpoint(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{
		benchFeedItem("gemini-3-8-flash", "", "Google", map[string]any{
			"coding": benchSurface(65.2, "supported", false),
		}),
	}, nil, 0, nil)
	single := benchSinglePage(t, "gemini-3-8-flash", "2026-09-02", "Google", map[string]any{
		"coding": map[string]any{"score": 65.2, "evidenceStatus": "supported"},
	})
	get, calls := recordingFetch(t, func(path string, _ url.Values) (string, error) {
		if path == benchLMFeedPath {
			return feed, nil
		}
		return single, nil
	})
	got, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02"},
	})
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %+v, want the single model", got)
	}
	if len(*calls) != 2 || (*calls)[1].path != benchLMModelsPath+"gemini-3-8-flash" {
		t.Fatalf("calls = %+v, want the single-model endpoint", *calls)
	}
}

func TestBenchLMSingleNestedRankings(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{benchFeedItem("m-1", "", "Example", map[string]any{"coding": benchSurface(46.4, "estimated", false)})}, nil, 0, nil)
	nested := `{"dataAsOf":"2026-12-16","model":{"id":"m-1","canonicalModelKey":"m-1","slug":"public-name","name":"M 1","creator":"Example","releaseDate":"2026-06-04"},"rankings":{"model":{"modelKey":"m-1","creator":"Example","slug":"public-name","name":"M 1"},"rankings":[{"surface":"overall","score":34},{"surface":"coding","score":46.4,"configurationSensitive":false,"evidenceStatus":"estimated"},{"surface":"agentic","score":47,"evidenceStatus":"supported"},{"surface":"reasoning","score":null,"configurationSensitive":null,"evidenceStatus":null},{"surface":"instructionFollowing","score":42,"configurationSensitive":true,"evidenceStatus":"supported"}],"attribution":"Data from BenchLM.ai","dataAsOf":"2026-12-16","methodologyVersion":"bench-align-v6.0-2026-11-19"}}`
	get, _ := recordingFetch(t, func(path string, _ url.Values) (string, error) {
		if path == benchLMFeedPath {
			return feed, nil
		}
		return nested, nil
	})
	got, err := BenchLM(context.Background(), get, []Target{{Canonical: "example/m-1", Release: "2026-06-04"}})
	if err != nil {
		t.Fatal(err)
	}
	if got["example/m-1"].Base["code"].Value != 46.4 || !got["example/m-1"].Base["code"].Estimated || got["example/m-1"].Method != "bench-align-v6.0-2026-11-19" {
		t.Fatalf("ratings = %+v", got)
	}
	if _, ok := got["example/m-1"].Base["reason"]; ok {
		t.Fatal("null reasoning score must be absent")
	}
	if got["example/m-1"].Base["agent"].Value != 47 {
		t.Fatalf("agent = %+v", got["example/m-1"].Base["agent"])
	}
	if got["example/m-1"].Base["follow"].Value != 42 || !got["example/m-1"].Base["follow"].Sensitive {
		t.Fatalf("follow = %+v", got["example/m-1"].Base["follow"])
	}
}

func TestBenchLMSingleNestedMalformedShapes(t *testing.T) {
	for name, rankings := range map[string]string{
		"missing rows":       `{"model":{"modelKey":"m-1"}}`,
		"missing model":      `{"rankings":[]}`,
		"duplicate surface":  `{"model":{"modelKey":"m-1","creator":"Example","releaseDate":"2026-06-04"},"rankings":[{"surface":"coding","score":1},{"surface":"coding","score":2}]}`,
		"malformed row":      `{"model":{"modelKey":"m-1","creator":"Example","releaseDate":"2026-06-04"},"rankings":[{"surface":4,"score":1}]}`,
		"second ranking map": `{"model":{"modelKey":"m-1","creator":"Example","releaseDate":"2026-06-04","rankings":{"coding":{"score":1}}},"rankings":[{"surface":"coding","score":1}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			feed := benchFeedPage(t, []map[string]any{benchFeedItem("m-1", "", "Example", map[string]any{"coding": benchSurface(1, "supported", false)})}, nil, 0, nil)
			body := `{"model":{"modelKey":"m-1","creator":"Example","releaseDate":"2026-06-04"},"rankings":` + rankings + `}`
			get, _ := recordingFetch(t, func(path string, _ url.Values) (string, error) {
				if path == benchLMFeedPath {
					return feed, nil
				}
				return body, nil
			})
			if _, err := BenchLM(context.Background(), get, []Target{{Canonical: "example/m-1", Release: "2026-06-04"}}); err == nil {
				t.Fatal("expected malformed nested shape error")
			}
		})
	}
}

func TestBenchLMSingleTopLevelCanonicalKeyConflict(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{benchFeedItem("m-1", "", "Example", map[string]any{"coding": benchSurface(1, "supported", false)})}, nil, 0, nil)
	body := `{"modelKey":"m-1","canonicalModelKey":"other","creator":"Example","releaseDate":"2026-06-04","rankings":{}}`
	get, _ := recordingFetch(t, func(path string, _ url.Values) (string, error) {
		if path == benchLMFeedPath {
			return feed, nil
		}
		return body, nil
	})
	if _, err := BenchLM(context.Background(), get, []Target{{Canonical: "example/m-1", Release: "2026-06-04"}}); err == nil {
		t.Fatal("expected canonical key conflict")
	}
}

func TestBenchLMSingleLegacyRankingsShapes(t *testing.T) {
	for name, body := range map[string]string{
		"model rankings": `{"model":{"modelKey":"m-1","canonicalModelKey":"m-1","creator":"Example","releaseDate":"2026-06-04","rankings":{"coding":{"score":0,"evidenceStatus":"supported"}}}}`,
		"top rankings":   `{"modelKey":"m-1","canonicalModelKey":"m-1","creator":"Example","releaseDate":"2026-06-04","rankings":{"coding":{"score":0,"evidenceStatus":"supported"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			feed := benchFeedPage(t, []map[string]any{benchFeedItem("m-1", "", "Example", map[string]any{"coding": benchSurface(0, "supported", false)})}, nil, 0, nil)
			get, _ := recordingFetch(t, func(path string, _ url.Values) (string, error) {
				if path == benchLMFeedPath {
					return feed, nil
				}
				return body, nil
			})
			got, err := BenchLM(context.Background(), get, []Target{{Canonical: "example/m-1", Release: "2026-06-04"}})
			if err != nil {
				t.Fatal(err)
			}
			score, ok := got["example/m-1"].Base["code"]
			if !ok || score.Value != 0 {
				t.Fatalf("score = %+v, present=%v", score, ok)
			}
		})
	}
}

func TestBenchLMSingleNestedRejectsContradictoryCanonicalKey(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{benchFeedItem("m-1", "", "Example", map[string]any{"coding": benchSurface(34, "supported", false)})}, nil, 0, nil)
	bad := `{"dataAsOf":"2026-12-16","model":{"id":"m-1","canonicalModelKey":"m-1","creator":"Example","releaseDate":"2026-06-04"},"rankings":{"model":{"modelKey":"other","canonicalModelKey":"other","creator":"Example"},"rankings":[]}}`
	get, _ := recordingFetch(t, func(path string, _ url.Values) (string, error) {
		if path == benchLMFeedPath {
			return feed, nil
		}
		return bad, nil
	})
	if _, err := BenchLM(context.Background(), get, []Target{{Canonical: "example/m-1", Release: "2026-06-04"}}); err == nil {
		t.Fatal("expected contradictory key error")
	}
}

func TestBenchLMCreatorConflictIsNotAssigned(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{
		benchFeedItem("gemini-3-8-flash", "", "Acme", map[string]any{
			"coding": benchSurface(65.2, "supported", false),
		}),
	}, nil, 0, nil)
	single := benchSinglePage(t, "gemini-3-8-flash", "2026-09-02", "Other", map[string]any{
		"coding": map[string]any{"score": 65.2, "evidenceStatus": "supported"},
	})
	get, _ := recordingFetch(t, func(path string, _ url.Values) (string, error) {
		if path == benchLMFeedPath {
			return feed, nil
		}
		return single, nil
	})
	got, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02"},
	})
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want no score for conflicting creators", got)
	}
}

func TestBenchLMWrongCreatorIsNotAssigned(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{
		completeFeedItem("gemini-3-8-flash", "2026-09-02"), // creator Vendor
	}, nil, 0, nil)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return feed, nil })
	got, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02"},
	})
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want no score when the creator conflicts with the namespace", got)
	}
}

func TestBenchLMCreatorAliasIsAccepted(t *testing.T) {
	surfaces := map[string]any{
		"coding":               benchSurface(61.4, "supported", false),
		"agentic":              benchSurface(60.3, "supported", false),
		"reasoning":            benchSurface(49.2, "supported", false),
		"instructionFollowing": benchSurface(50.5, "estimated", false),
	}
	feed := benchFeedPage(t, []map[string]any{
		benchFeedItem("glm-5-3-flash", "2026-08-26", "Z.ai", surfaces),
	}, nil, 0, nil)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return feed, nil })
	got, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "zhipuai/glm-5.3-flash", Release: "2026-08-26", Levels: []string{"low", "high"}},
	})
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if got["zhipuai/glm-5.3-flash"].Base["code"].Value != 61.4 {
		t.Errorf("got %+v, want the Z.ai alias to match zhipuai", got)
	}
}

func TestBenchLMPartialSurfacesTriggerCompare(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{
		benchFeedItem("gemini-3-8-flash", "2026-09-02", "Google", map[string]any{
			"coding": benchSurface(65.2, "supported", false),
		}),
	}, nil, 0, nil)
	single := benchSinglePage(t, "gemini-3-8-flash", "2026-09-02", "Google", map[string]any{
		"agentic":              map[string]any{"score": 66.1, "evidenceStatus": "supported"},
		"reasoning":            map[string]any{"score": 69.4, "evidenceStatus": "supported"},
		"instructionFollowing": map[string]any{"score": 65.7, "evidenceStatus": "estimated"},
	})
	get, calls := recordingFetch(t, func(path string, _ url.Values) (string, error) {
		if path == benchLMFeedPath {
			return feed, nil
		}
		return single, nil
	})
	got, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02"},
	})
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	base := got["google/gemini-3.8-flash"].Base
	if len(base) != 4 || base["agent"].Value != 66.1 {
		t.Errorf("base = %+v, want partial feed completed from compare", base)
	}
	if len(*calls) != 2 {
		t.Errorf("calls = %+v, want feed then supplement", *calls)
	}
}

func TestBenchLMLatestAliasIsNotScored(t *testing.T) {
	get, calls := recordingFetch(t, func(string, url.Values) (string, error) {
		return "", errors.New("must not fetch")
	})
	got, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "vendor/model-latest", Release: "2026-01-02"},
	})
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want nothing for a latest alias", got)
	}
	if len(*calls) != 0 {
		t.Errorf("requests = %d, want none", len(*calls))
	}
}

func TestBenchLMBatchesAtMostOneHundredKeys(t *testing.T) {
	targets := make([]Target, 205)
	for i := range targets {
		targets[i] = Target{Canonical: fmt.Sprintf("vendor/model-%d", i), Release: "2026-01-02"}
	}
	get, calls := recordingFetch(t, func(path string, query url.Values) (string, error) {
		return completeFeedPage(t, strings.Split(query.Get("modelKeys"), ",")), nil
	})

	got, err := BenchLM(context.Background(), get, targets)
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if len(*calls) != 3 {
		t.Fatalf("requests = %d, want 3", len(*calls))
	}
	total := 0
	for i, call := range *calls {
		keys := strings.Split(call.query.Get("modelKeys"), ",")
		if len(keys) > benchLMMaxKeys {
			t.Errorf("request %d has %d keys, want <= %d", i, len(keys), benchLMMaxKeys)
		}
		total += len(keys)
	}
	if total != len(targets) {
		t.Errorf("requested keys = %d, want %d", total, len(targets))
	}
	if len(got) != len(targets) {
		t.Errorf("results = %d, want %d", len(got), len(targets))
	}
}

func TestBenchLMKeepsEarlierBatchesOnLaterFailure(t *testing.T) {
	targets := make([]Target, 150)
	for i := range targets {
		targets[i] = Target{Canonical: fmt.Sprintf("vendor/model-%d", i), Release: "2026-01-02"}
	}
	call := 0
	get, _ := recordingFetch(t, func(path string, query url.Values) (string, error) {
		call++
		if call == 2 {
			return "", errors.New("boom")
		}
		return completeFeedPage(t, strings.Split(query.Get("modelKeys"), ",")), nil
	})

	got, err := BenchLM(context.Background(), get, targets)
	if err == nil {
		t.Fatal("BenchLM() error = nil, want transport failure")
	}
	if len(got) != 100 {
		t.Errorf("results after failure = %d, want the 100 from the first batch", len(got))
	}
}

func TestBenchLMSupplementGroupsAreBounded(t *testing.T) {
	targets := make([]Target, 6)
	for i := range targets {
		targets[i] = Target{Canonical: fmt.Sprintf("vendor/model-%d", i), Release: "2026-01-02"}
	}
	get, calls := recordingFetch(t, func(path string, query url.Values) (string, error) {
		switch path {
		case benchLMFeedPath:
			var items []map[string]any
			for _, key := range strings.Split(query.Get("modelKeys"), ",") {
				items = append(items, benchFeedItem(key, "", "Vendor", map[string]any{
					"coding": benchSurface(1, "supported", false),
				}))
			}
			return benchFeedPage(t, items, nil, 0, nil), nil
		case benchLMComparePath:
			var models []map[string]any
			for _, key := range strings.Split(query.Get("modelKeys"), ",") {
				models = append(models, benchCompareModel(key, "2026-01-02", "Vendor", map[string]any{
					"coding": map[string]any{"score": 1, "evidenceStatus": "supported"},
				}))
			}
			return benchComparePage(t, models...), nil
		default:
			key := strings.TrimPrefix(path, benchLMModelsPath)
			return benchSinglePage(t, key, "2026-01-02", "Vendor", map[string]any{
				"coding": map[string]any{"score": 1, "evidenceStatus": "supported"},
			}), nil
		}
	})

	got, err := BenchLM(context.Background(), get, targets)
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if len(got) != len(targets) {
		t.Errorf("results = %d, want %d", len(got), len(targets))
	}
	if len(*calls) != 3 {
		t.Fatalf("calls = %+v, want feed, compare and single", *calls)
	}
	if count := len(strings.Split((*calls)[1].query.Get("modelKeys"), ",")); count != benchLMMaxCompare {
		t.Errorf("compare keys = %d, want %d", count, benchLMMaxCompare)
	}
	if (*calls)[2].path != benchLMModelsPath+"model-5" {
		t.Errorf("last path = %q, want the single-model path", (*calls)[2].path)
	}
}

func TestBenchLMFollowsPagination(t *testing.T) {
	get, calls := recordingFetch(t, func(path string, query url.Values) (string, error) {
		switch query.Get("offset") {
		case "":
			return benchFeedPage(t, []map[string]any{
				completeFeedItem("model-a", "2026-01-02"),
			}, nil, 0, intPtr(1)), nil
		case "1":
			return benchFeedPage(t, []map[string]any{
				completeFeedItem("model-b", "2026-01-02"),
			}, nil, 1, nil), nil
		default:
			return "", fmt.Errorf("unexpected offset %q", query.Get("offset"))
		}
	})
	targets := []Target{
		{Canonical: "vendor/model-a", Release: "2026-01-02"},
		{Canonical: "vendor/model-b", Release: "2026-01-02"},
	}
	got, err := BenchLM(context.Background(), get, targets)
	if err != nil {
		t.Fatalf("BenchLM() error: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("results = %+v, want both pages", got)
	}
	if len(*calls) != 2 || (*calls)[1].query.Get("offset") != "1" {
		t.Errorf("calls = %+v, want a second request with offset=1", *calls)
	}
}

func TestBenchLMPaginationMustAdvance(t *testing.T) {
	get, _ := recordingFetch(t, func(path string, query url.Values) (string, error) {
		offset := 0
		if value := query.Get("offset"); value != "" {
			fmt.Sscanf(value, "%d", &offset)
		}
		return benchFeedPage(t, nil, nil, offset, intPtr(offset)), nil
	})
	_, err := BenchLM(context.Background(), get, []Target{{Canonical: "vendor/model-a"}})
	if err == nil || !strings.Contains(err.Error(), "does not advance") {
		t.Fatalf("error = %v, want a pagination loop error", err)
	}
}

func TestBenchLMDuplicateModelAcrossPagesIsInvalid(t *testing.T) {
	get, _ := recordingFetch(t, func(path string, query url.Values) (string, error) {
		item := benchFeedItem("model-a", "2026-01-02", "Vendor", map[string]any{"coding": benchSurface(1, "supported", false)})
		if query.Get("offset") == "" {
			return benchFeedPage(t, []map[string]any{item}, nil, 0, intPtr(1)), nil
		}
		return benchFeedPage(t, []map[string]any{item}, nil, 1, nil), nil
	})
	_, err := BenchLM(context.Background(), get, []Target{{Canonical: "vendor/model-a"}})
	if err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("error = %v, want duplicate model error", err)
	}
}

func TestBenchLMUnaccountedKeyIsInvalid(t *testing.T) {
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return benchFeedPage(t, nil, nil, 0, nil), nil
	})
	_, err := BenchLM(context.Background(), get, []Target{{Canonical: "vendor/model-a"}})
	if err == nil || !strings.Contains(err.Error(), "did not account") {
		t.Fatalf("error = %v, want unaccounted key error", err)
	}
}

func TestBenchLMUnrequestedModelIsInvalid(t *testing.T) {
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return benchFeedPage(t, []map[string]any{
			benchFeedItem("model-b", "2026-01-02", "Vendor", nil),
		}, nil, 0, nil), nil
	})
	_, err := BenchLM(context.Background(), get, []Target{{Canonical: "vendor/model-a"}})
	if err == nil || !strings.Contains(err.Error(), "unrequested") {
		t.Fatalf("error = %v, want unrequested model error", err)
	}
}

func TestBenchLMFeedAndCompareConflictIsInvalid(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{
		benchFeedItem("gemini-3-8-flash", "", "Google", map[string]any{
			"coding": benchSurface(1, "supported", false),
		}),
	}, nil, 0, nil)
	single := benchSinglePage(t, "gemini-3-8-flash", "2026-09-02", "Google", map[string]any{
		"coding": map[string]any{"score": 2, "evidenceStatus": "supported"},
	})
	get, _ := recordingFetch(t, func(path string, _ url.Values) (string, error) {
		if path == benchLMFeedPath {
			return feed, nil
		}
		return single, nil
	})
	_, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02"},
	})
	if err == nil || !strings.Contains(err.Error(), "conflicting scores") {
		t.Fatalf("error = %v, want conflicting score error", err)
	}
}

func TestBenchLMCompareMissingRequestedModelIsInvalid(t *testing.T) {
	feed := benchFeedPage(t, []map[string]any{
		benchFeedItem("gemini-3-8-flash", "", "Google", map[string]any{
			"coding": benchSurface(1, "supported", false),
		}),
		benchFeedItem("gpt-6-luna", "", "OpenAI", map[string]any{
			"coding": benchSurface(1, "supported", false),
		}),
	}, nil, 0, nil)
	compare := mustJSON(t, map[string]any{
		"dataAsOf":           "2026-12-16",
		"attribution":        benchAttribution,
		"methodologyVersion": "bench-align-v6.0-2026-11-19",
		"resolvedIdentifiers": []map[string]any{
			{"given": "gpt-6-luna", "modelKey": "gemini-3-8-flash", "name": "GPT-6 Luna"},
		},
		"models": []map[string]any{
			benchCompareModel("gemini-3-8-flash", "2026-09-02", "Google", map[string]any{
				"coding": map[string]any{"score": 1, "evidenceStatus": "supported"},
			}),
		},
	})
	get, _ := recordingFetch(t, func(path string, _ url.Values) (string, error) {
		if path == benchLMFeedPath {
			return feed, nil
		}
		return compare, nil
	})
	_, err := BenchLM(context.Background(), get, []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02"},
		{Canonical: "openai/gpt-6-luna", Release: "2026-09-22"},
	})
	if err == nil || !strings.Contains(err.Error(), "did not include") {
		t.Fatalf("error = %v, want missing compare model error", err)
	}
}

func TestBenchLMMissingItemsArrayIsInvalid(t *testing.T) {
	feed := `{"pagination": {"offset": 0, "limit": 100, "total": 0, "nextOffset": null}}`
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return feed, nil })
	_, err := BenchLM(context.Background(), get, []Target{{Canonical: "vendor/model-a"}})
	if err == nil || !strings.Contains(err.Error(), "items") {
		t.Fatalf("error = %v, want missing items error", err)
	}
}

func TestBenchLMTransportError(t *testing.T) {
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return "", errors.New("offline") })
	got, err := BenchLM(context.Background(), get, []Target{{Canonical: "vendor/model-a"}})
	if err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("error = %v, want transport error", err)
	}
	if got == nil {
		t.Error("results = nil, want a non-nil empty map")
	}
}

func TestBenchLMRejectsConflictingTargets(t *testing.T) {
	get, calls := recordingFetch(t, func(string, url.Values) (string, error) { return "", errors.New("must not fetch") })
	targets := []Target{
		{Canonical: "vendor/model-a", Release: "2026-01-02"},
		{Canonical: "vendor/model-a", Release: "2026-02-03"},
	}
	_, err := BenchLM(context.Background(), get, targets)
	if err == nil || !strings.Contains(err.Error(), "conflicting identities") {
		t.Fatalf("error = %v, want target conflict", err)
	}
	if len(*calls) != 0 {
		t.Errorf("requests = %d, want none", len(*calls))
	}
}

func completeFeedPage(t *testing.T, keys []string) string {
	t.Helper()
	items := make([]map[string]any, 0, len(keys))
	for _, key := range keys {
		items = append(items, completeFeedItem(key, "2026-01-02"))
	}
	return benchFeedPage(t, items, nil, 0, nil)
}

func completeFeedItem(key, release string) map[string]any {
	return benchFeedItem(key, release, "Vendor", map[string]any{
		"coding":               benchSurface(1, "supported", false),
		"agentic":              benchSurface(1, "supported", false),
		"reasoning":            benchSurface(1, "supported", false),
		"instructionFollowing": benchSurface(1, "supported", false),
	})
}

func benchFeedPage(t *testing.T, items []map[string]any, unmatched []string, offset int, next *int) string {
	t.Helper()
	if items == nil {
		items = []map[string]any{}
	}
	if unmatched == nil {
		unmatched = []string{}
	}
	return mustJSON(t, map[string]any{
		"items":              items,
		"unmatchedModelKeys": unmatched,
		"pagination":         map[string]any{"offset": offset, "limit": 100, "total": len(items), "nextOffset": next},
		"dataAsOf":           "2026-12-16",
		"attribution":        benchAttribution,
		"methodologyVersion": "bench-align-v6.0-2026-11-19",
	})
}

func benchFeedItem(key, release, creator string, surfaces map[string]any) map[string]any {
	item := map[string]any{"modelKey": key, "name": key, "creator": creator}
	if release != "" {
		item["releaseDate"] = release
	}
	if surfaces != nil {
		item["surfaces"] = surfaces
	}
	return item
}

func benchSurface(score any, evidence string, sensitive bool) map[string]any {
	value := map[string]any{"score": score}
	if evidence != "" {
		value["evidenceStatus"] = evidence
	}
	if sensitive {
		value["configurationSensitive"] = true
	}
	return value
}

func benchComparePage(t *testing.T, models ...map[string]any) string {
	t.Helper()
	if models == nil {
		models = []map[string]any{}
	}
	return mustJSON(t, map[string]any{
		"models":             models,
		"dataAsOf":           "2026-12-16",
		"attribution":        benchAttribution,
		"methodologyVersion": "bench-align-v6.0-2026-11-19",
	})
}

func benchCompareModel(key, release, creator string, rankings map[string]any) map[string]any {
	model := map[string]any{"modelKey": key, "name": key, "creator": creator, "rankings": rankings}
	if release != "" {
		model["releaseDate"] = release
	}
	return model
}

func benchSinglePage(t *testing.T, key, release, creator string, rankings map[string]any) string {
	t.Helper()
	model := benchCompareModel(key, release, creator, rankings)
	model["dataAsOf"] = "2026-12-16"
	model["attribution"] = benchAttribution
	model["methodologyVersion"] = "bench-align-v6.0-2026-11-19"
	return mustJSON(t, model)
}

func intPtr(value int) *int { return &value }

func TestBenchLMCurrentFeedSurfaceScores(t *testing.T) {
	const raw = `{"pagination":{"total":1},"items":[{"modelKey":"alpha","creator":"Lab","releaseDate":"2026-10-17","surfaceScores":{"coding":{"score":0,"evidenceStatus":"estimated"},"agentic":{"score":75.7,"configurationSensitive":true,"evidenceStatus":"supported"},"reasoning":null,"instructionFollowing":null}}]}`
	for _, tc := range []struct {
		name, extra string
		fail        bool
	}{
		{"current", "", false},
		{"both agree", `"surfaces":{"agentic":{"score":75.7}},`, false},
		{"conflict", `"surfaces":{"agentic":{"score":42}},`, true},
		{"null conflict", `"surfaces":{"reasoning":{"score":44}},`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			get, calls := recordingFetch(t, func(path string, _ url.Values) (string, error) {
				if path != benchLMFeedPath {
					t.Fatalf("redundant request: %s", path)
				}
				return strings.Replace(raw, `"surfaceScores":`, tc.extra+`"surfaceScores":`, 1), nil
			})
			got, err := BenchLM(context.Background(), get, []Target{{Canonical: "lab/alpha", Release: "2026-10-17"}})
			if (err != nil) != tc.fail || len(*calls) != 1 {
				t.Fatalf("got=%v err=%v requests=%d", got, err, len(*calls))
			}
			if tc.fail {
				if len(got) != 0 {
					t.Fatal("conflicting data returned")
				}
				return
			}
			base := got["lab/alpha"].Base
			if len(base) != 2 || base["code"] != (Score{Estimated: true}) || base["agent"] != (Score{Value: 75.7, Sensitive: true}) {
				t.Fatalf("evidence, zero or null changed: %+v", base)
			}
		})
	}
}
