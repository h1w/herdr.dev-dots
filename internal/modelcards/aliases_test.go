package modelcards

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func findAlias(t *testing.T, rows []Alias, source, from string) Alias {
	t.Helper()
	for _, row := range rows {
		if row.Source == source && row.From == from {
			return row
		}
	}
	t.Fatalf("missing alias %s %s: %+v", source, from, rows)
	return Alias{}
}

func TestReadOnlyAliasMigration(t *testing.T) {
	now := time.Now().UTC()
	s := Store{Dir: t.TempDir()}
	db := newDatabase()
	r := Route{Harness: "opencode", Model: "public/demo", Levels: []string{"high"}}
	db.Active = []Route{r}
	yes := true
	const id = "maker/demo@2026-01-01"
	db.Refs[r.key()] = reference{Hash: "abc", Checked: now, Canonical: "maker/demo", Release: "2026-01-01", Tools: &yes, JSON: &yes}
	db.Benchmarks[id] = ratingEntry{Lookup: "manual-id", Checked: now, Ratings: Ratings{Base: map[string]Score{"code": {Value: 92}}}}
	db.Intelligence[id] = ratingEntry{Lookup: "maker-demo", JEV: true, Checked: now, Levels: r.Levels, Ratings: Ratings{AA: map[string]float64{"high": 45}}}
	db.States[Bench] = &sourceState{Used: 37, Limit: 1000}
	if err := s.save(db); err != nil {
		t.Fatal(err)
	}
	// An old configuration must never be treated as evidence or block readers.
	if err := os.WriteFile(filepath.Join(s.Dir, "model-card-aliases.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Aliases()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || findAlias(t, rows, AA, id).Origin != "jev" || findAlias(t, rows, Bench, id).To != "" ||
		findAlias(t, rows, ModelsDev, linkKey(r)).Origin != "auto" {
		t.Fatal(rows)
	}
	loaded, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.details(r, now).Base["code"] != "?" || loaded.States[Bench].Used != 37 {
		t.Fatal("old override reused or quota lost")
	}
	if v := loaded.Mode(r, "high", now).AA; v == nil || *v != 45 {
		t.Fatal("confirmed score lost")
	}
	db.Active = nil
	if err := s.save(db); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.Aliases(); err != nil || len(rows) != 0 {
		t.Fatal("inactive rows", rows, err)
	}
}
