package modelcards

import (
	"testing"
	"time"
)

func TestInspectDiagnosticReasonPrecedence(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	yes := true
	assert := func(r Route, db *Database, source, status, reason string) {
		t.Helper()
		for _, i := range (Store{}).Inspect(db, r, now).Sources {
			if i.ID == source {
				if i.Status != status || i.Reason != reason {
					t.Errorf("%s got %s/%s want %s/%s", source, i.Status, i.Reason, status, reason)
				}
				return
			}
		}
		t.Fatalf("source %s absent", source)
	}
	r := Route{Harness: "opencode", Model: "openrouter/model-latest:free", Levels: []string{"medium"}}
	assert(r, newDatabase(), Bench, "missing", "rolling_id")
	private := Route{Harness: "opencode", Model: "custom-private/model"}
	assert(private, newDatabase(), AA, "missing", "private_model")
	db := newDatabase()
	aliasKey := "public/model"
	db.Links = map[string]catalogLink{linkKey(private): {To: aliasKey, Identity: aliasKey + "@2026-01-01", Checked: now, Next: now.Add(regular)}}
	db.Refs[aliasKey] = reference{Checked: now, Hash: "abc", Canonical: aliasKey, Release: "2026-01-01", Tools: &yes, JSON: &yes}
	assert(private, db, AA, "missing", "no_effort")
	r = Route{Harness: "codex", Model: "m", Levels: []string{"medium"}}
	db = newDatabase()
	id := "openai/m@2026-01-01"
	db.Refs[r.key()] = reference{Checked: now, Canonical: "openai/m", Release: "2026-01-01", Tools: &yes, JSON: &yes}
	db.Benchmarks[id] = ratingEntry{Checked: now, Levels: r.Levels, Diagnostic: sourceDiagnostic{Reason: "release_mismatch", SourceRelease: "2026-01-02"}}
	db.Intelligence[id] = ratingEntry{Checked: now, Levels: r.Levels, Diagnostic: sourceDiagnostic{Reason: "release_mismatch", SourceRelease: "2026-01-02"}}
	assert(r, db, Bench, "missing", "release_mismatch")
	assert(r, db, AA, "missing", "release_mismatch")
	noDate := Route{Harness: "codex", Model: "other", Levels: []string{"medium"}}
	db.Refs[noDate.key()] = reference{Checked: now, Canonical: "openai/other", Tools: &yes, JSON: &yes}
	assert(noDate, db, AA, "missing", "no_release")
	db.Benchmarks[id] = ratingEntry{Checked: now.Add(-3 * regular), Levels: r.Levels, Diagnostic: sourceDiagnostic{Reason: "no_scores"}}
	assert(r, db, Bench, "stale", "")
	db.Benchmarks[id] = ratingEntry{Checked: now, Levels: r.Levels, Ratings: Ratings{Base: map[string]Score{"code": {Value: 10}, "agent": {Value: 10}, "reason": {Value: 10}, "follow": {Value: 10}}}}
	assert(r, db, Bench, "full", "")
}
