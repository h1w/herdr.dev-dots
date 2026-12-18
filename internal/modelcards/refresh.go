package modelcards

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Refresh is invoked only by explicit/background maintenance. It takes its
// own nonblocking lock before discovery and never holds the Pool registry lock.
func (s Store) Refresh(ctx context.Context, discover func() ([]Route, error), force bool) error {
	pendingFile := filepath.Join(s.Dir, ".pending")
	release, err := s.acquire()
	if errors.Is(err, ErrBusy) && !force {
		// A settings change arrived during a slower refresh. Coalesce any
		// number of background triggers and re-read membership when it ends.
		if err := os.WriteFile(pendingFile, nil, 0600); err != nil {
			return err
		}
		release, err = s.acquire()
	}
	if err != nil {
		return err
	}
	defer release()
	_ = os.Remove(pendingFile)
	d, err := s.loadForUpdate()
	if err != nil {
		return err
	}
	before, _ := json.Marshal(d)
	for {
		active, err := discover()
		if err != nil {
			return err
		}
		d.Active = active
		for _, source := range sources {
			if !s.configured(source) {
				continue
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			// A slow source must leave time for the others.
			sub, cancel := context.WithTimeout(ctx, 90*time.Second)
			s.refreshOne(sub, d, source, force)
			cancel()
		}
		d.dropSupersededManual(s.now())
		if os.Remove(pendingFile) != nil {
			break
		}
		force = false
	}
	after, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if bytes.Equal(before, after) {
		return nil
	}
	return s.save(d)
}

func newLevels(prev, next []string) bool {
	for _, l := range next {
		if !slices.Contains(prev, l) {
			return true
		}
	}
	return false
}

func (s Store) refreshOne(ctx context.Context, d *Database, source string, force bool) {
	now := s.now()
	st := d.States[source]
	if st == nil {
		st = &sourceState{}
	}
	r := &requestSession{store: s, db: d, state: st, source: source, priority: force}
	refs := map[string][]string{}
	var added, scheduled []Target
	if source == ModelsDev {
		refs = d.dueReferences(now, force)
		if len(refs) == 0 && (s.ChooseLinks == nil || len(d.dueLinks(s.LinkRevision, now, force)) == 0) {
			return
		}
	} else {
		eligible := d.targets(source, now)
		prior := d.ratings(source)
		for _, id := range sortedKeys(eligible) {
			t := eligible[id]
			e := prior[id]
			if e.Checked.IsZero() || newLevels(e.Levels, t.Levels) {
				added = append(added, t)
				r.priority = true
			} else if force || e.matchDue(s, now) || e.needsEffortUpdate(source, t.Levels) || !now.Before(e.coverage(source, t.Levels).due(e.Checked)) {
				scheduled = append(scheduled, t)
			}
		}
		if len(added)+len(scheduled) == 0 {
			return
		}
		// A single AA read already includes every model on every page.
		// Update the enabled release/level pairs together so subsequent
		// checks do not download the same pages again for adjacent TTLs.
		if source == AA {
			scheduled = nil
			added = nil
			for _, id := range sortedKeys(eligible) {
				scheduled = append(scheduled, eligible[id])
			}
		}
	}
	// Manual requests and new entries can use the reserve. Even manual
	// refresh must respect Retry-After or an exhausted quota.
	if st.RetryAt.After(now) {
		if !(r.priority && st.Error == errReserve.Error()) {
			return
		}
	}
	d.States[source] = st
	st.RetryAt = time.Time{}
	var err error
	if source == ModelsDev {
		err = d.refreshReferences(ctx, r.get, refs, now, s, force)
	} else {
		err = r.refreshScores(ctx, added, scheduled, force, now)
	}
	if err == nil {
		st.Error = ""
		st.Failures = 0
		st.LastSuccess = now
		st.RetryAt = time.Time{}
		return
	}
	st.Failures = min(8, st.Failures+1)
	switch {
	case errors.Is(err, errReserve):
		st.Error = errReserve.Error()
		st.RetryAt = balanceCheck(source, st.Reset, now)
	case errors.Is(err, errLimit):
		st.Error = errLimit.Error()
	case errors.Is(err, errKey):
		st.Error = errKey.Error()
		st.RetryAt = now.Add(6 * time.Hour)
	case errors.Is(err, errFormat):
		st.Error = errFormat.Error()
	default:
		st.Error = errRemote.Error()
	}
	if !st.RetryAt.After(now) {
		st.RetryAt = now.Add(min(6*time.Hour, 15*time.Minute<<(st.Failures-1)))
	}
}

func (r *requestSession) refreshScores(ctx context.Context, added, scheduled []Target, force bool, now time.Time) error {
	key, err := os.ReadFile(r.store.keyFile(r.source))
	if err != nil || len(key) == 0 || len(key) > 4096 {
		return errKey
	}
	r.key = string(key)
	targets := append(added, scheduled...)
	var results map[string]Ratings
	switch r.source {
	case Bench:
		if err = r.probeBench(ctx); err != nil {
			return err
		}
		// Routine checks never get the reserve just because a new model was
		// enabled at the same time. Allow one feed and a detail read per ID.
		if !force && len(added) > 0 && len(scheduled) > 0 && r.state.Used+2*len(targets) > r.state.Limit*8/10 {
			targets = added
		}
		results, err = r.benchWithLinks(ctx, targets)
	case AA:
		// AA's Free endpoint always reads the same pages. Reusing the result
		// for due rows never adds a request.
		results, err = artificialAnalysis(ctx, r.get, targets, r.store.ChooseLinks)
	}
	entries := r.db.ratings(r.source)
	for _, t := range targets {
		row, ok := results[t.resultKey()]
		if err != nil && !ok {
			continue // an interrupted batch is not evidence that a row is missing
		}
		if !ok && t.diagnostic != nil && len(t.diagnostic.Published) > 0 {
			row.AsOf, row.Method, row.Attribution = t.diagnostic.asOf, t.diagnostic.method, t.diagnostic.attribution
		}
		entry := ratingEntry{
			Checked: now, Levels: t.Levels, Lookup: t.lookup, Ratings: row, EffortSlugs: r.source == AA,
			Diagnostic: diagnosticValue(t.diagnostic),
			JEV:        t.lookup != "", MatchChecked: r.store.ChooseLinks != nil, MatchRevision: r.store.LinkRevision,
		}
		if entry.Diagnostic.Reason == "match_failed" {
			entry.MatchNext = now.Add(time.Hour)
		}
		if entry.Diagnostic.Reason == "release_mismatch" || entry.Diagnostic.Reason == "creator_mismatch" || entry.Diagnostic.Reason == "not_listed" {
			entry.Lookup = ""
			entry.JEV = false
		}
		entries[t.Canonical+"@"+t.Release] = entry
	}
	return err
}

func diagnosticValue(d *sourceDiagnostic) sourceDiagnostic {
	if d == nil {
		return sourceDiagnostic{}
	}
	return *d
}
