package modelcards

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Both sources should resolve from public data alone. Duplicate routes for
// the same enabled public release cost only one decision per source.
func TestScoreLinksConfirmedCachedAndPrivate(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	const canonical = "lab/alpha-v2-1017"
	const date = "2026-10-17"
	const identity = canonical + "@" + date
	var calls, decisions int
	s := localStore(t, &now, func(q *http.Request) (*http.Response, error) {
		calls++
		switch q.URL.Path {
		case "/v1/usage":
			return fixtureResponse(200, "{}"), nil
		case "/v1/feed/models":
			switch k := q.URL.Query().Get("modelKeys"); k {
			case "alpha-v2-1017":
				return fixtureResponse(200, `{"pagination":{"total":0},"items":[],"unmatchedModelKeys":["alpha-v2-1017"]}`), nil
			case "alpha-v2":
				return fixtureResponse(200, `{"pagination":{"total":1},"items":[{"modelKey":"alpha-v2","creator":"Lab","releaseDate":"2026-10-17","surfaces":{"coding":{"score":72,"evidenceStatus":"supported"},"agentic":{},"reasoning":{},"instructionFollowing":{}}}]}`), nil
			}
		case "/v1/models":
			if q.URL.Query().Get("query") != "alpha v2" {
				t.Fatalf("bad query %s", q.URL)
			}
			return fixtureResponse(200, `{"items":[{"canonicalModelKey":"alpha-v2","name":"Alpha V2 1017","creator":"Lab","releaseDate":"2026-10-17"}],"pagination":{"total":1,"limit":25,"offset":0,"nextOffset":null}}`), nil
		case aaFreeModelsPath:
			return fixtureResponse(200, aaPageJSON(1, 1, false, 5, aaRowJSON("a", "Alpha V2 1017 (High)", "lab-alpha-v2-1017", "Lab", date, 35))), nil
		}
		t.Fatalf("unexpected request %s", q.URL)
		return nil, nil
	})
	for _, src := range []string{Bench, AA} {
		if err := s.SetKey(src, "fixture-only"); err != nil {
			t.Fatal(err)
		}
	}
	s.LinkRevision = 7
	s.ChooseLinks = func(_ context.Context, qs []LinkQuestion) ([]int, error) {
		decisions++
		raw, _ := json.Marshal(qs)
		if len(qs) != 1 || qs[0].Hint != canonical || len(qs[0].Candidates) != 1 || qs[0].Candidates[0].Release != date || strings.Contains(string(raw), "tenant") || strings.Contains(string(raw), "fixture-only") {
			t.Fatalf("metadata leak or duplicates %s", raw)
		}
		return []int{0}, nil
	}
	db := newDatabase()
	one := Route{Harness: "opencode", Model: "provider/tenant-1", Levels: []string{"high", "low"}}
	two := Route{Harness: "opencode", Model: "provider/tenant-2", Levels: []string{"high"}}
	db.Active = []Route{one, two}
	yes := true
	for _, r := range db.Active {
		db.Refs[r.key()] = reference{Hash: "ok", Canonical: canonical, Release: date, Checked: now, Tools: &yes, JSON: &yes}
	}
	if err := s.save(db); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.Refresh(context.Background(), func() ([]Route, error) { return db.Active, nil }, false); err != nil {
			t.Fatal(err)
		}
		loaded, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		if calls != 5 || decisions != 2 {
			t.Fatalf("calls=%d decisions=%d, state=%+v", calls, decisions, s.Status())
		}
		rows, err := s.Aliases()
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 4 || findAlias(t, rows, Bench, identity).Origin != "jev" || findAlias(t, rows, AA, identity).Origin != "jev" {
			t.Fatal(rows)
		}
		if v := loaded.Mode(one, "high", now).AA; v == nil || *v != 35 || loaded.Mode(one, "low", now).AA != nil {
			t.Fatal("AA effort mapping")
		}
		if b := loaded.details(two, now).Base["code"]; b != "72" {
			t.Fatalf("score %s", b)
		}
	}
}

func TestAAAlternateScoreSafety(t *testing.T) {
	for _, tc := range []struct {
		name, creator, release, effort string
		answer                         int
		failure                        bool
		want                           string
		count                          int
	}{
		{"correct", "Maker", "2026-10-17", "High", 0, false, "", 1},
		{"other creator", "Wrong", "2026-10-17", "High", 0, false, "not_listed", 0},
		{"other date", "Maker", "2026-10-18", "High", 0, false, "not_listed", 0},
		{"generic reasoning", "Maker", "2026-10-17", "Reasoning", 0, false, "no_matching_effort", 1},
		{"declined", "Maker", "2026-10-17", "High", -1, false, "match_declined", 1},
		{"malformed answer", "Maker", "2026-10-17", "High", 2, false, "match_failed", 1},
		{"unavailable", "Maker", "2026-10-17", "High", 0, true, "match_failed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &sourceDiagnostic{}
			targets := []Target{{Canonical: "maker/example-4", Release: "2026-10-17", Levels: []string{"high"}, diagnostic: d}}
			get, requests := recordingFetch(t, func(string, url.Values) (string, error) {
				return aaPageJSON(1, 1, false, 5, aaRowJSON("id", "Example 4 ("+tc.effort+")", "maker-example-4", tc.creator, tc.release, 48)), nil
			})
			decisions := 0
			scores, err := artificialAnalysis(context.Background(), get, targets, func(_ context.Context, qs []LinkQuestion) ([]int, error) {
				decisions++
				if tc.failure {
					return nil, errors.New("timeout")
				}
				return []int{tc.answer}, nil
			})
			if err != nil || d.Reason != tc.want || len(*requests) != 1 || decisions != tc.count {
				t.Fatalf("got %+v calls=%d decisions=%d err=%v", d, len(*requests), decisions, err)
			}
			if tc.want == "" {
				if scores["maker/example-4"].AA["high"] != 48 {
					t.Fatal(scores)
				}
			} else if len(scores) != 0 {
				t.Fatal("unsafe score", scores)
			}
		})
	}
}

func TestScoreDecisionRetry(t *testing.T) {
	now := time.Now()
	s := Store{LinkRevision: 8, ChooseLinks: func(context.Context, []LinkQuestion) ([]int, error) { return nil, nil }}
	e := ratingEntry{MatchNext: now.Add(time.Hour), MatchChecked: true, MatchRevision: 8, Diagnostic: sourceDiagnostic{Reason: "match_failed"}}
	if e.matchDue(s, now) || !e.matchDue(s, now.Add(time.Hour)) {
		t.Fatal("transient failure retry")
	}
	s.LinkRevision++
	if !e.matchDue(s, now) {
		t.Fatal("new priorities should retry")
	}
	s.ChooseLinks = nil
	if e.matchDue(s, now.Add(24*time.Hour)) {
		t.Fatal("do not repeatedly fetch without a matcher")
	}
}

func TestAACachedDecisionNeedsSameUniqueEvidence(t *testing.T) {
	const slug = "maker-example"
	d := &sourceDiagnostic{}
	targets := []Target{{Canonical: "maker/example", Release: "2026-10-17", lookup: slug, diagnostic: d}}
	rows := map[string][]aaRow{slug: {{creator: "Maker", name: "example", release: "2026-10-17"}}}
	unavailable := func(context.Context, []LinkQuestion) ([]int, error) {
		t.Fatal("unnecessary JEV request")
		return nil, errors.New("unavailable")
	}
	matchAALinks(context.Background(), unavailable, targets, rows)
	if targets[0].lookup != slug {
		t.Fatal("lost verified key")
	}
	rows[slug][0].release = "2026-10-18"
	matchAALinks(context.Background(), unavailable, targets, rows)
	if targets[0].lookup != "" {
		t.Fatal("retained changed release")
	}
}

func TestScoreLinksCannotMoveCreatorBoundary(t *testing.T) {
	target := Target{Canonical: "maker-lab/example", Release: "2026-10-17", diagnostic: &sourceDiagnostic{}}
	matches := []scoreMatch{{&target, LinkCandidate{Key: AA + "/different", Canonical: "maker/lab-example", Release: target.Release}}}
	approveScoreLinks(context.Background(), AA, func(context.Context, []LinkQuestion) ([]int, error) {
		t.Fatal("distinct namespace sent for approval")
		return nil, nil
	}, matches)
}

func TestApproveScoreLinksPreservesRegularTargets(t *testing.T) {
	target := Target{Canonical: "lab/alpha", Release: "2026-10-17", diagnostic: &sourceDiagnostic{}}
	got := approveScoreLinks(context.Background(), Bench, func(_ context.Context, qs []LinkQuestion) ([]int, error) {
		if len(qs) != 1 || qs[0].Candidates[0].Release != "2026-10-17" {
			t.Fatalf("questions=%+v", qs)
		}
		return []int{0}, nil
	}, []scoreMatch{{&target, LinkCandidate{Key: "benchlm/alpha-public", Canonical: "lab/alpha", Release: "2026-10-17"}}})
	if len(got) != 1 || got[0].lookup != "alpha-public" || got[0].entryID != "" {
		t.Fatalf("approved=%+v", got)
	}
}

func TestBenchWithLinksReferenceUsesProductionEntryIDWithoutScoringExact(t *testing.T) {
	for _, answer := range []int{0, -1} {
		t.Run(map[int]string{0: "approved", -1: "declined"}[answer], func(t *testing.T) {
			now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
			const canonical = "reflection/beam-1.0-501b-a23b"
			const release = "2026-12-01"
			var feedCalls int
			s := localStore(t, &now, func(q *http.Request) (*http.Response, error) {
				switch q.URL.Path {
				case "/v1/usage":
					return fixtureResponse(200, `{"limit":1000,"used":0}`), nil
				case "/v1/feed/models":
					feedCalls++
					if q.URL.Query().Get("modelKeys") == "beam-contributor" {
						return fixtureResponse(200, `{"items":[],"pagination":{"offset":0,"limit":100,"total":0},"unmatchedModelKeys":["beam-contributor"]}`), nil
					}
					if q.URL.Query().Get("modelKeys") == "reflection-beam" {
						return fixtureResponse(200, `{"items":[{"modelKey":"reflection-beam","name":"Beam 1.0 501B-A23B","creator":"Reflection AI","releaseDate":"2026-10-16","surfaces":{"coding":{"score":31.3,"evidenceStatus":"supported"},"agentic":{"score":51.4,"evidenceStatus":"supported"},"reasoning":{},"instructionFollowing":{"score":39.7,"evidenceStatus":"supported"}}}],"pagination":{"offset":0,"limit":100,"total":1},"unmatchedModelKeys":[]}`), nil
					}
					return fixtureResponse(200, `{"items":[],"pagination":{"offset":0,"limit":100,"total":0},"unmatchedModelKeys":["beam-1-0-501b-a23b"]}`), nil
				case "/v1/models":
					return fixtureResponse(200, `{"items":[{"canonicalModelKey":"reflection-beam","name":"Beam 1.0 501B-A23B","creator":"Reflection AI","releaseDate":"2026-10-16"}],"pagination":{"offset":0,"limit":25,"total":1,"nextOffset":null}}`), nil
				}
				t.Fatalf("unexpected request %s", q.URL)
				return nil, nil
			})
			if err := s.SetKey(Bench, "fixture"); err != nil {
				t.Fatal(err)
			}
			s.ChooseLinks = func(_ context.Context, qs []LinkQuestion) ([]int, error) {
				if len(qs) != 1 || qs[0].Candidates[0].Release != "2026-10-16" {
					t.Fatalf("questions=%+v", qs)
				}
				return []int{answer}, nil
			}
			d := &sourceDiagnostic{}
			targets := []Target{{Canonical: canonical, Release: release, entryID: canonical + "@" + release, diagnostic: d}}
			r := &requestSession{store: s, source: Bench, state: &sourceState{}, key: "fixture"}
			got, err := r.benchWithLinks(context.Background(), targets)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 0 {
				t.Fatalf("reference leaked into exact results: %+v", got)
			}
			if answer == 0 {
				if len(d.Published) != 1 || d.Published[0].Key != "reflection-beam" || d.Published[0].Release != "2026-10-16" || d.Published[0].Base["code"].Value != 31.3 {
					t.Fatalf("published=%+v", d.Published)
				}
			} else if len(d.Published) != 0 || d.Reason != "match_declined" {
				t.Fatalf("declined diagnostic=%+v", d)
			}
			if feedCalls > 3 {
				t.Fatalf("unexpected feed requests %d", feedCalls)
			}
		})
	}
}
