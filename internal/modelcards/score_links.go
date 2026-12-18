package modelcards

import (
	"context"
	"strings"
	"time"
)

// Optional searches are bounded even for a newly connected marketplace.
// The feed and any confirmed follow-up lookups are still batched.
const maxBenchSearches = 8

type scoreMatch struct {
	target    *Target
	candidate LinkCandidate
}

// A different public key can be used only after both catalog verification
// and an explicit choice by the configured Model Info backend.
func approveScoreLinks(ctx context.Context, source string, choose LinkChooser, matches []scoreMatch) []Target {
	if choose == nil || len(matches) == 0 {
		return nil
	}
	var questions []LinkQuestion
	var pending []scoreMatch
	for _, m := range matches {
		t, c := m.target, m.candidate
		prefix, slug, ok := strings.Cut(c.Key, "/")
		if !ok || prefix != source || !validSlug(slug) || normalizeID(slug) != slug || slug == t.sourceKey() {
			continue
		}
		if !validModelsTarget(t.Canonical) || !validModelsTarget(c.Canonical) || !sameCanonicalBase(t.Canonical, c.Canonical) ||
			t.Release == "" || t.Release != c.Release || validReleaseDate(c.Release) != nil {
			continue
		}
		// The catalog evidence and the target already agree after restricted
		// separator normalization. Keep the public canonical spelling (e.g.
		// v4.1) on the wire and the service's original slug as its key.
		c.Canonical = t.Canonical
		questions = append(questions, LinkQuestion{Hint: t.Canonical, Candidates: []LinkCandidate{c}})
		pending = append(pending, m)
	}
	if len(questions) == 0 {
		return nil
	}
	answers, err := choose(ctx, questions)
	var approved []Target
	for i, m := range pending {
		t := m.target
		switch {
		case err != nil || len(answers) != len(pending) || answers[i] < -1 || answers[i] > 0:
			*t.diagnostic = sourceDiagnostic{Reason: "match_failed"}
		case answers[i] == -1:
			*t.diagnostic = sourceDiagnostic{Reason: "match_declined"}
		default:
			_, t.lookup, _ = strings.Cut(m.candidate.Key, "/")
			*t.diagnostic = sourceDiagnostic{}
			approved = append(approved, *t)
		}
	}
	return approved
}

// Look only for releases absent from the primary feed. The query contains
// an already verified public identity, never an account or endpoint label.
func (r *requestSession) benchWithLinks(ctx context.Context, targets []Target) (map[string]Ratings, error) {
	results, err := BenchLM(ctx, r.get, targets)
	if err != nil || r.store.ChooseLinks == nil {
		return results, err
	}
	var matches []scoreMatch
	references := map[string]*Target{}
	attempts := 0
	for i := range targets {
		t := &targets[i]
		if _, ok := results[t.resultKey()]; ok || t.diagnostic == nil {
			continue
		}
		switch t.diagnostic.Reason {
		case "not_listed", "release_mismatch", "creator_mismatch":
			// An expired key cannot silently move to a new release.
			t.lookup = ""
		default:
			continue
		}
		if attempts >= maxBenchSearches {
			t.diagnostic.Reason = "match_failed"
			continue
		}
		attempts++
		hits, err := benchCandidates(ctx, r.get, *t)
		if err != nil {
			return results, err
		}
		if len(hits) == 1 {
			candidate := hits[0]
			if candidate.Release != t.Release {
				ref := *t
				ref.Release = candidate.Release
				ref.entryID = "reference:" + t.resultKey()
				ref.lookup = ""
				ref.diagnostic = &sourceDiagnostic{}
				references[ref.entryID] = t
				matches = append(matches, scoreMatch{&ref, candidate})
			} else {
				matches = append(matches, scoreMatch{t, candidate})
			}
		}
	}
	approved := approveScoreLinks(ctx, Bench, r.store.ChooseLinks, matches)
	for _, m := range matches {
		if original := references[m.target.entryID]; original != nil && m.target.diagnostic.Reason != "" {
			original.diagnostic.Reason = m.target.diagnostic.Reason
		}
	}
	if len(approved) == 0 {
		return results, nil
	}
	more, err := BenchLM(ctx, r.get, approved)
	for _, approvedTarget := range approved {
		original, isReference := references[approvedTarget.entryID]
		value, ok := more[approvedTarget.resultKey()]
		if !ok || len(value.Base) == 0 {
			// A catalog entry without benchmark scores is not a failed JEV
			// request. Keep the date diagnostic and the normal refresh period.
			continue
		}
		if !isReference {
			results[approvedTarget.resultKey()] = value
			continue
		}
		original.diagnostic.Reason, original.diagnostic.SourceRelease = "release_mismatch", approvedTarget.Release
		original.diagnostic.publishBench(approvedTarget.lookup, approvedTarget.Release, value)
	}
	return results, err
}

// AA returns the whole catalog in one pass. Look for an exact display name
// or a creator-prefixed slug in those same rows without another HTTP read.
func matchAALinks(ctx context.Context, choose LinkChooser, targets []Target, bySlug map[string][]aaRow) {
	var matches []scoreMatch
	for i := range targets {
		t := &targets[i]
		if t.diagnostic == nil || !validModelsTarget(t.Canonical) || t.Release == "" {
			continue
		}
		maker, leaf := canonicalParts(t.Canonical)
		name := normalizeID(leaf)
		if len(bySlug[name]) > 0 {
			t.lookup = ""
			continue
		}
		candidates := map[string]bool{}
		for slug, rows := range bySlug {
			if !validSlug(slug) {
				continue
			}
			for _, row := range rows {
				if !creatorMatchesTarget(maker, row.creator) || normalizeRelease(row.release) != t.Release {
					continue
				}
				prefix := normalizeID(row.creator) + "-"
				if slug == prefix+name || row.name == name || row.name == prefix+name {
					candidates[slug] = true
				}
			}
		}
		// The stored key was confirmed by JEV for this exact canonical ID
		// and release. A revalidated unique match needs no new decision.
		if len(candidates) == 1 && candidates[t.lookup] {
			continue
		}
		t.lookup = ""
		if len(candidates) != 1 {
			continue
		}
		for slug := range candidates {
			matches = append(matches, scoreMatch{t, LinkCandidate{Key: AA + "/" + slug, Canonical: maker + "/" + name, Release: t.Release}})
		}
	}
	approveScoreLinks(ctx, AA, choose, matches)
}

func (e ratingEntry) matchDue(s Store, now time.Time) bool {
	if s.ChooseLinks == nil {
		return false
	}
	if !e.MatchNext.IsZero() && !now.Before(e.MatchNext) {
		return true
	}
	switch e.Diagnostic.Reason {
	case "match_failed", "match_declined", "not_listed", "release_mismatch":
		return !e.MatchChecked || e.MatchRevision != s.LinkRevision
	}
	return false
}
