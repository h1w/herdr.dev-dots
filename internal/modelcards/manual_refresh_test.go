package modelcards

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// User-entered values must not satisfy coverage checks or keep automatic
// scores from replacing them. Check the real refresh and persistence paths.
func TestManualRefreshRetiresOnlyConfirmedFields(t *testing.T) {
	now := time.Now().UTC()
	calls := 0
	s := localStore(t, &now, func(req *http.Request) (*http.Response, error) {
		if req.Host != "artificialanalysis.ai" {
			t.Fatalf("extra lookup %v", req.URL)
		}
		calls++
		if calls == 1 {
			r := fixtureResponse(429, "busy")
			r.Header.Set("Retry-After", "3600")
			return r, nil
		}
		return fixtureResponse(200, `{"tier":"free","intelligence_index_version":5,"pagination":{"page":1,"page_size":200,"total_pages":1,"has_more":false},"data":[{"id":"test","name":"GPT-6 Luna (Medium)","slug":"gpt-6-luna","release_date":"2026-09-22","model_creator":{"id":"openai","name":"OpenAI"},"evaluations":{"artificial_analysis_intelligence_index":18}}]}`), nil
	})
	if err := s.SetKey(AA, "aa-test"); err != nil {
		t.Fatal(err)
	}
	r := Route{Harness: "codex", Model: "gpt-6-luna", Levels: []string{"low", "medium"}}
	d := newDatabase()
	d.Active = []Route{r}
	d.Refs[r.key()] = reference{Hash: "h", Canonical: "openai/gpt-6-luna", Release: "2026-09-22", Checked: now}
	if err := s.save(d); err != nil {
		t.Fatal(err)
	}
	load := func() *Database {
		t.Helper()
		d, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	fill := func(level string, v map[string]*float64) {
		t.Helper()
		if err := s.Fill(r, level, s.Inspect(load(), r, now).FillVersion, v); err != nil {
			t.Fatal(err)
		}
	}
	fill("medium", map[string]*float64{"aa5": ptr(88), "follow": ptr(71.1), "fc2": ptr(23)})
	fill("low", map[string]*float64{"aa5": ptr(22)})
	if st := s.Status().Sources[2]; st.Full != 0 || st.Pending != 1 {
		t.Fatalf("manual polluted coverage %+v", st)
	}
	refresh := func() *Database {
		t.Helper()
		if err := s.Refresh(context.Background(), func() ([]Route, error) { return []Route{r}, nil }, false); err != nil {
			t.Fatal(err)
		}
		return load()
	}
	d = refresh()
	if got := d.Mode(r, "medium", now); got.AA == nil || *got.AA != 88 || len(got.Manual) != 2 {
		t.Fatal("failed refresh lost data", got)
	}
	refresh()
	if calls != 1 {
		t.Fatal("quota backoff bypassed", calls)
	}
	now = now.Add(61 * time.Minute)
	d = refresh()
	got, scores := d.DescribeWithScores(r, "medium", "test", now)
	if !strings.Contains(got, "aa5=18 fc2=23%") || !strings.Contains(got, "manual(fc2,follow)") {
		t.Fatal(got)
	}
	if !maps.Equal(scores, map[string]float64{"aa5": 18, "fc2": 23, "follow": 71.1}) {
		t.Fatal("routing comparison differs from the published and manual card", scores)
	}
	if _, low := d.DescribeWithScores(r, "low", "test", now); !maps.Equal(low, map[string]float64{"aa5": 22, "follow": 71.1}) {
		t.Fatal("measurements crossed efforts", low)
	}
	if got := d.Mode(r, "low", now); got.AA == nil || *got.AA != 22 {
		t.Fatal("wrong effort overwritten", got)
	}
	if err := s.Fill(r, "medium", fillVersion(d, r), map[string]*float64{"aa5": ptr(70)}); err == nil {
		t.Fatal("accepted overwrite")
	}
	if err := s.SetKey(AA, ""); err != nil {
		t.Fatal(err)
	}
	d = load()
	if got := d.Mode(r, "medium", now); got.AA != nil || got.FC2 == nil || *got.FC2 != 23 {
		t.Fatal("retired value returned", got)
	}
	if st, err := os.Stat(s.file()); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("bad permissions", err)
	}
}

func TestManualTwoEditorsCannotOverwriteEachOther(t *testing.T) {
	now := time.Now().UTC()
	s := localStore(t, &now, nil)
	r := Route{Harness: "opencode", Model: "custom-deployment/vendor/id"}
	d := newDatabase()
	d.Active = []Route{r}
	if err := s.save(d); err != nil {
		t.Fatal(err)
	}
	version := fillVersion(d, r)
	var group sync.WaitGroup
	errs := make(chan error, 2)
	for _, value := range []float64{0, 55.5} {
		group.Add(1)
		go func() { defer group.Done(); errs <- s.Fill(r, "", version, map[string]*float64{"code": &value}) }()
	}
	group.Wait()
	close(errs)
	saved := 0
	for err := range errs {
		if err == nil {
			saved++
		} else if !errors.Is(err, ErrBusy) && !errors.Is(err, errStaleFill) {
			t.Fatal(err)
		}
	}
	if saved != 1 {
		t.Fatal("expected a single successful edit", saved)
	}
}

func TestManualSharedRatingRetiresFallbackWhileDisabled(t *testing.T) {
	now := time.Now().UTC()
	s := localStore(t, &now, nil)
	r := Route{Harness: "opencode", Model: "first/alpha"}
	other := Route{Harness: "opencode", Model: "second/alpha"}
	db := newDatabase()
	ref := reference{Checked: now, Hash: "public", Canonical: "maker/alpha", Release: "2026-01-02"}
	db.Refs[r.key()], db.Refs[other.key()] = ref, ref
	db.Active = []Route{r}
	if err := s.save(db); err != nil {
		t.Fatal(err)
	}
	if err := s.Fill(r, "", fillVersion(db, r), map[string]*float64{"code": ptr(75), "follow": ptr(30)}); err != nil {
		t.Fatal(err)
	}
	db, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	db.Active = []Route{other}
	if db.details(other, now).Base["code"] != "?" || db.details(r, now).Base["code"] != "?" {
		t.Fatal("inactive entry appeared in routing")
	}
	db.Benchmarks[ref.identity()] = ratingEntry{Checked: now, Ratings: Ratings{Base: map[string]Score{"code": {Value: 0}}}}
	db.dropSupersededManual(now)
	clear(db.Benchmarks)
	db.Active = []Route{r}
	if d := db.details(r, now); d.Base["code"] != "?" || d.Base["follow"] != "30" {
		t.Fatalf("shared rating cleanup %+v", d)
	}
}
