package modelcards

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestAARefreshRechecksLegacyMissOnceAndOnlyCountsEnabledEfforts(t *testing.T) {
	now := time.Now().UTC()
	calls := 0
	s := localStore(t, &now, func(q *http.Request) (*http.Response, error) {
		calls++
		if q.URL.Path != aaFreeModelsPath {
			t.Fatal(q.URL)
		}
		return fixtureResponse(200, aaPageJSON(1, 1, false, 5,
			aaRowJSON("a", "DeepSeek V4.1 Flash 1214 (High)", "deepseek-v4-1-flash-1214-high", "DeepSeek", "2026-12-14", 39),
			aaRowJSON("b", "GLM 5.3 Flash (Max)", "glm-5-3-flash", "Z.ai", "2026-08-26", 28),
			aaRowJSON("c", "Disabled (High)", "disabled", "OpenAI", "2026-12-14", 87),
		)), nil
	})
	if err := s.SetKey(AA, "key"); err != nil {
		t.Fatal(err)
	}
	const ds = "deepseek/deepseek-v4.1-flash-1214"
	const glm = "zhipuai/glm-5.3-flash"
	levels := []string{"high", "low"}
	r := Route{Harness: "opencode", Model: "opencode-go/deepseek-v4.1-flash", Levels: levels}
	g := Route{Harness: "opencode", Model: "opencode-go/glm-5.3-flash", Levels: levels}
	db := newDatabase()
	db.Active = []Route{r, g}
	yes := true
	db.Refs[r.key()] = reference{Hash: "test", Checked: now, Canonical: ds, Release: "2026-12-14", Tools: &yes, JSON: &yes}
	db.Refs[g.key()] = reference{Hash: "test", Checked: now, Canonical: glm, Release: "2026-08-26", Tools: &yes, JSON: &yes}
	db.Intelligence[ds+"@2026-12-14"] = ratingEntry{Checked: now, Levels: levels}
	db.Intelligence[glm+"@2026-08-26"] = ratingEntry{Checked: now, Levels: []string{"low", "high", "max"}, Ratings: Ratings{AA: map[string]float64{"max": 28}}}
	if err := s.save(db); err != nil {
		t.Fatal(err)
	}
	if got := s.Status().Sources[2]; got.Missing != 2 || got.Partial != 0 {
		t.Fatal(got)
	}
	refresh := func() {
		if err := s.Refresh(context.Background(), func() ([]Route, error) { return db.Active, nil }, false); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	refresh()
	d, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Intelligence) != 2 || calls != 1 || d.Mode(r, "low", now).AA != nil || d.Mode(g, "high", now).AA != nil {
		t.Fatalf("calls=%d rows=%+v", calls, d.Intelligence)
	}
	if x := d.Mode(r, "high", now).AA; x == nil || *x != 39 {
		t.Fatal(d.Intelligence)
	}
	if got := s.Status().Sources[2]; got.Missing != 1 || got.Partial != 1 {
		t.Fatal(got)
	}
}
