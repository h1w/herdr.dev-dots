package modelcards

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRedirectPinsReleaseAndChangesWithoutWeeklyDelay(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	const alias = "openrouter/~z-ai/glm-latest:free"
	const a = "openrouter/z-ai/glm-5.3:free"
	const b = "openrouter/z-ai/glm-5.4:free"
	const shard = `{"id":"openrouter","models":{
 "z-ai/glm-5.3:free":{"id":"z-ai/glm-5.3:free","type":"chat","canonical_id":"zhipuai/glm-5.3","release_date":"2026-08-14","capabilities":{"tools":{"supported":true},"structured_output":true}},
 "z-ai/glm-5.4:free":{"id":"z-ai/glm-5.4:free","type":"chat","canonical_id":"zhipuai/glm-5.4","release_date":"2026-09-10","capabilities":{"tools":{"supported":false},"structured_output":false}}
 }}`
	var requests, decisions int
	s := localStore(t, &now, func(req *http.Request) (*http.Response, error) {
		requests++
		switch req.URL.Path {
		case modelsBase + "index.json":
			return fixtureResponse(200, fmt.Sprintf(`{"version":1,"providers":{"openrouter":{"hash":"%.8x"}}}`, sha256.Sum256([]byte(shard)))), nil
		case modelsBase + "providers/openrouter.json":
			return fixtureResponse(200, shard), nil
		}
		t.Fatalf("unrelated source %s", req.URL)
		return nil, nil
	})
	bare := Route{Harness: "opencode", Model: alias}
	active := bare
	active.Redirect = a
	active.RedirectUntil = now.Add(time.Hour)
	var fail, abstain bool
	s.ChooseLinks = func(_ context.Context, qs []LinkQuestion) ([]int, error) {
		decisions++
		if len(qs) != 1 || qs[0].Current || len(qs[0].Candidates) != 1 || qs[0].Candidates[0].Key != active.Redirect || qs[0].Hint != qs[0].Candidates[0].Canonical || strings.Contains(qs[0].Hint, "latest") {
			t.Fatalf("invalid public question %+v", qs)
		}
		if fail {
			return nil, errors.New("source down")
		}
		if abstain {
			return []int{-1}, nil
		}
		return []int{0}, nil
	}
	sync := func(want string) *Database {
		t.Helper()
		if err := s.Refresh(context.Background(), func() ([]Route, error) { return []Route{active}, nil }, false); err != nil {
			t.Fatal(err)
		}
		d, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		if got := d.referenceKey(bare); got != want {
			t.Fatalf("target %q, want %q, links %+v", got, want, d.Links)
		}
		return d
	}
	db := sync(a)
	if requests != 2 || decisions != 1 || s.Inspect(db, bare, now).Ref.Tools != "1" {
		t.Fatal(requests, decisions, db.Links)
	}
	if _, ok := db.Refs[alias]; ok {
		t.Fatal("rolling ID became a benchmark reference")
	}
	rows, err := s.Aliases()
	if err != nil || rows[0].Source == "" {
		t.Fatal(err)
	}
	matched := false
	for _, row := range rows {
		if row.From == linkKey(bare) {
			matched = row.Origin == "jev" && row.To == a && row.Reason == ""
		}
	}
	if !matched {
		t.Fatalf("missing alias: %+v", rows)
	}
	for i := range 5 {
		now = now.Add(time.Minute)
		active.RedirectUntil = now.Add(time.Hour)
		sync(a)
		if requests != 2 || decisions != 1 {
			t.Fatalf("check %d fetched unchanged evidence", i)
		}
	}
	// Replacing the catalog while a refresh is running must fail closed.
	s.RedirectCurrent = func(Route) bool { return false }
	revoked, err := s.Load()
	if err != nil || revoked.referenceKey(bare) != "" {
		t.Fatal("old catalog was trusted", err)
	}
	s.RedirectCurrent = nil
	// Retargeting while JEV fails cannot borrow the previous decision.
	active.Redirect = b
	fail = true
	sync("")
	sync("")
	if decisions != 2 {
		t.Fatal("failed match was retried too early", decisions)
	}
	fail = false
	active.Redirect = a
	abstain = true
	sync("")
	sync("")
	if decisions != 3 {
		t.Fatal("abstention retarget or cache", decisions)
	}
	active.Redirect = b
	abstain = false
	db = sync(b)
	if decisions != 4 || s.Inspect(db, bare, now).Ref.Tools != "0" {
		t.Fatal("new redirect not adopted", db.Links)
	}
	now = active.RedirectUntil
	expired, err := s.Load()
	if err != nil || expired.referenceKey(bare) != "" || s.Inspect(expired, bare, now).Ref.Tools != "?" {
		t.Fatal("expired redirect visible", err)
	}
	active.Redirect = ""
	active.RedirectUntil = time.Time{}
	before := requests
	sync("")
	if requests != before || decisions != 4 {
		t.Fatal("missing redirect triggered matching")
	}
}

func TestRedirectRejectsConflictingEvidence(t *testing.T) {
	r := Route{Harness: "opencode", Model: "openrouter/~z-ai/glm-latest:free", Redirect: "openrouter/z-ai/glm-5.3:free", RedirectUntil: time.Now().Add(time.Hour)}
	d := newDatabase()
	ref := reference{Hash: "verified", Canonical: "zhipuai/glm-5.3", Release: "2026-08-14", Checked: time.Now()}
	d.Refs[r.Redirect] = ref
	d.Links = map[string]catalogLink{linkKey(r): {To: r.Redirect, Redirect: r.Redirect, Identity: ref.identity()}}
	if _, ok := d.activeLink(r); ok {
		t.Fatal("inactive rolling route retained a link")
	}
	d.Active = []Route{r}
	if _, ok := d.activeLink(r); !ok {
		t.Fatal("expected live alias")
	}
	for _, key := range []string{"openrouter/z-ai/glm-5.3", "openrouter/z-ai/glm-5.4:free", "openrouter/other/glm-5.3:free", "openrouter/z-ai/glm-5.3-preview:free", "custom-local/z-ai/glm-5.3:free", "openrouter/~z-ai/glm-latest:free"} {
		d.Active[0].Redirect = key
		if _, ok := d.activeLink(r); ok {
			t.Fatalf("trusted %s", key)
		}
	}
	d.Active[0] = r
	retired := ref
	retired.Retired = true
	d.Refs[r.Redirect] = retired
	if _, ok := d.activeLink(r); ok {
		t.Fatal("retired provider record authorized a rolling identity")
	}
	for _, canonical := range []string{"other/glm-5.3", "zhipuai/glm-5.4", "zhipuai/glm-5.3-flash", "zhipuai/glm-latest"} {
		changed := ref
		changed.Canonical = canonical
		d.Refs[r.Redirect] = changed
		d.Links[linkKey(r)] = catalogLink{To: r.Redirect, Redirect: r.Redirect, Identity: changed.identity()}
		if _, ok := d.activeLink(r); ok {
			t.Fatalf("trusted mismatched canonical %s", canonical)
		}
	}
}
