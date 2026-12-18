package modelcards

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPublishedScoresStaySeparateFromSelectionAndManualFields(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	store := Store{Dir: t.TempDir(), KeyDir: t.TempDir(), clock: func() time.Time { return now }}
	db := newDatabase()
	route := Route{Harness: "opencode", Model: "example/model-1.0", Levels: []string{"high"}}
	ref := reference{Checked: now, Hash: "abc", Canonical: "example/model-1.0", Release: "2026-12-01"}
	db.Active = []Route{route}
	db.Refs[route.key()] = ref
	zero, high, max := 0.0, 13.0, 18.0
	db.Benchmarks[ref.identity()] = ratingEntry{Checked: now, Diagnostic: sourceDiagnostic{
		Reason: "release_mismatch", SourceRelease: "2026-10-16",
		Published: []PublishedScore{{Key: "example-model", Release: "2026-10-16", Base: map[string]Score{"code": {Value: 31.3, Estimated: true}}}},
	}}
	db.Intelligence[ref.identity()] = ratingEntry{Checked: now, Levels: route.Levels,
		Ratings: Ratings{AA: map[string]float64{"high": high}}, Diagnostic: sourceDiagnostic{Published: []PublishedScore{
			{Key: "example-model-high", Release: ref.Release, Effort: "high", AA: &high},
			{Key: "example-model", Release: ref.Release, Effort: "max", AA: &max},
			{Key: "example-model", Release: "2026-10-16", AA: &zero},
		}},
	}
	if err := store.save(db); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	view := store.Inspect(loaded, route, now)
	if len(view.Sources[1].Published) != 1 || len(view.Sources[2].Published) != 2 || view.Sources[2].Published[0].Effort != "max" || *view.Sources[2].Published[1].AA != 0 {
		t.Fatalf("expected only reference results outside selectable efforts: %+v", view.Sources)
	}
	raw, err := json.Marshal(view.Sources)
	if err != nil || !strings.Contains(string(raw), `"aa5":0`) || !strings.Contains(string(raw), `"estimated":true`) {
		t.Fatalf("missing source values or flags: %s (%v)", raw, err)
	}
	if view.Base["code"] != "?" || !view.missingField("code") {
		t.Fatalf("published score leaked into base: %+v", view)
	}
	if got := loaded.Describe(route, "high", "paid", now); !strings.Contains(got, "aa5=13") || strings.Contains(got, "31.3") || strings.Contains(got, "18") {
		t.Fatalf("reference leaked into criterion %q", got)
	}
	if err := store.Fill(route, "high", view.FillVersion, map[string]*float64{"code": &high}); err != nil {
		t.Fatal(err)
	}
	loaded, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := store.Inspect(loaded, route, now); got.Base["code"] != "13" || !reflect.DeepEqual(got.Manual, []string{"code"}) {
		t.Fatalf("reference incorrectly locked or superseded manual fallback: %+v", got)
	}
	stale := store.Inspect(loaded, route, now.Add(maxAge+time.Hour))
	for _, s := range stale.Sources {
		if len(s.Published) != 0 {
			t.Fatal("stale reference displayed")
		}
	}
}

func TestPublishedScoresUnboundEffortDoesNotBecomeMode(t *testing.T) {
	now := time.Now().UTC()
	db := newDatabase()
	r := Route{Harness: "opencode", Model: "maker/example"}
	db.Active = []Route{r}
	ref := reference{Hash: "ok", Checked: now, Canonical: r.key(), Release: "2026-12-14"}
	db.Refs[r.key()] = ref
	targets := db.targets(AA, now)
	if len(targets) != 1 || len(targets[ref.identity()].Levels) != 0 {
		t.Fatalf("no matching unbound target: %+v", targets)
	}
	value := 41.0
	db.Intelligence[ref.identity()] = ratingEntry{Checked: now, Ratings: Ratings{AA: map[string]float64{"default": value}}, Diagnostic: sourceDiagnostic{Published: []PublishedScore{{Key: "example", Release: ref.Release, AA: &value}}}}
	v := (Store{}).Inspect(db, r, now)
	if a := v.Sources[2]; len(a.Published) != 1 || a.Reason != "no_effort" || a.Status != "missing" {
		t.Fatalf("unbound source %+v", a)
	}
	if !strings.HasSuffix(db.Describe(r, "", "free", now), "mode(?)") || db.Mode(r, "", now).AA != nil {
		t.Fatal("inferred an effort")
	}
}
