package modelcards

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

var explicitVersion = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[0-9]+(?:\.[0-9]+)+[a-z0-9-]*$`)

// A new evidence rule can revisit cached misses immediately without
// bothering JEV about already confirmed identities.
const matcherVersion = 1

// A decision pins the observed identity, not just an alias that can move.
// A negative decision is cached too. No original prompts or API responses.
type catalogLink struct {
	To       string    `json:"to,omitempty"`
	Redirect string    `json:"redirect,omitempty"`
	Identity string    `json:"identity,omitempty"`
	Current  bool      `json:"current,omitempty"`
	Next     time.Time `json:"next"`
	Revision int64     `json:"revision,omitempty"`
	Matcher  int       `json:"matcher,omitempty"`
	Checked  time.Time `json:"checked"`
	Reason   string    `json:"reason,omitempty"`
}

func linkKey(r Route) string { return r.Harness + "::" + r.Model }

func containsLatest(value string) bool {
	return strings.Contains(normalizeID(value), "latest")
}

// RouteCurrent reports the stored current-model state for a route. Active
// membership is authoritative when present so views may construct bare Routes.
func (db *Database) RouteCurrent(r Route) bool {
	for _, active := range db.Active {
		if active.Harness == r.Harness && active.Model == r.Model {
			return active.Current
		}
	}
	if link, ok := db.Links[linkKey(r)]; ok && link.Current {
		return true
	}
	return r.Current
}

func stripTier(id string) string {
	return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(id), ":free"), "-free")
}

func linkName(id string) string { return normalizeID(stripTier(id)) }

// Drop the local endpoint completely. The result is a search predicate
// used in memory only, never the text sent to the decision model.
func linkSearch(r Route) (string, string) {
	if r.Harness != "opencode" {
		return "", ""
	}
	_, name, ok := strings.Cut(r.Model, "/")
	if !ok || !publicID.MatchString(name) || strings.Contains(name, "..") || strings.Count(name, "/") > 1 || isLatestAlias(name) || containsLatest(name) {
		return "", ""
	}
	creator, id := canonicalParts(name)
	return creator, linkName(id)
}

func currentRouteKey(r Route) string {
	key := r.key()
	provider, id, ok := strings.Cut(key, "/")
	if !ok || id == "" || !publicProvider.MatchString(provider) || strings.HasPrefix(provider, "custom-") ||
		strings.Contains(key, "..") || containsLatest(key) {
		return ""
	}
	return key
}

func (db *Database) canLink(r Route) bool {
	if IsOpenRouterRolling(r) {
		return db.redirectTarget(r) != ""
	}
	if db.RouteCurrent(r) {
		return currentRouteKey(r) != ""
	}
	if db.Refs[r.key()].identity() != "" {
		return false
	}
	_, name := linkSearch(r)
	return name != ""
}

func linkMatches(r Route, key string, ref reference) bool {
	if ref.Retired || !validModelsTarget(key) || !validModelsTarget(ref.Canonical) || ref.identity() == "" || ref.Hash == "" ||
		containsLatest(key) || containsLatest(ref.Canonical) {
		return false
	}
	creator, name := linkSearch(r)
	manufacturer, canonical := canonicalParts(ref.Canonical)
	_, leaf := canonicalParts(key)
	return name != "" && (creator == "" || creatorMatchesTarget(creator, manufacturer)) &&
		(name == linkName(leaf) || name == linkName(canonical))
}

func sameNamespace(a, b string) bool {
	a, b = normalizeID(a), normalizeID(b)
	return a != "" && b != "" && (a == b || aliasMatches(a, b))
}

func datedCanonical(canonical, release string) (string, time.Time, bool) {
	ns, leaf := canonicalParts(canonical)
	date, err := time.Parse(time.DateOnly, normalizeRelease(release))
	if err != nil {
		return "", time.Time{}, false
	}
	if !strings.HasSuffix(leaf, "-"+date.Format("0102")) {
		return "", time.Time{}, false
	}
	baseLeaf := leaf[:len(leaf)-5]
	if baseLeaf == "" {
		return "", time.Time{}, false
	}
	if ns == "" {
		return baseLeaf, date, true
	}
	return ns + "/" + baseLeaf, date, true
}

func sameCanonicalBase(a, b string) bool {
	an, al := canonicalParts(a)
	bn, bl := canonicalParts(b)
	return sameNamespace(an, bn) && normalizeID(al) == normalizeID(bl)
}

type currentEvidence struct {
	key   string
	ref   reference
	maker string
	base  string
	date  time.Time
}

func (db *Database) currentDirect(r Route) (currentEvidence, bool) {
	var ev currentEvidence
	ev.key = currentRouteKey(r)
	if ev.key == "" {
		return ev, false
	}
	ev.ref = db.Refs[ev.key]
	if ev.ref.Hash == "" || ev.ref.identity() == "" || !validModelsTarget(ev.ref.Canonical) ||
		containsLatest(ev.ref.Canonical) || containsLatest(ev.key) {
		return ev, false
	}
	maker, _ := canonicalParts(ev.ref.Canonical)
	if !publicProvider.MatchString(maker) || strings.HasPrefix(maker, "custom-") || containsLatest(maker) {
		return ev, false
	}
	base, date, dated := datedCanonical(ev.ref.Canonical, ev.ref.Release)
	if !dated {
		parsed, err := time.Parse(time.DateOnly, normalizeRelease(ev.ref.Release))
		if err != nil {
			return ev, false
		}
		base, date = ev.ref.Canonical, parsed
	}
	if !validModelsTarget(base) || containsLatest(base) {
		return ev, false
	}
	ev.maker, ev.base, ev.date = maker, base, date
	return ev, true
}

func (db *Database) currentTargetValid(r Route, key string, ref reference) bool {
	ev, ok := db.currentDirect(r)
	if !ok || !validModelsTarget(key) || containsLatest(key) {
		return false
	}
	if ref.Hash == "" || ref.identity() == "" || !validModelsTarget(ref.Canonical) || containsLatest(ref.Canonical) {
		return false
	}
	base, date, ok := datedCanonical(ref.Canonical, ref.Release)
	if !ok || !sameCanonicalBase(base, ev.base) || date.Before(ev.date) {
		return false
	}
	if key == ev.key {
		return ref.identity() == ev.ref.identity()
	}
	provider, _, _ := strings.Cut(key, "/")
	return provider == ev.maker
}

func (db *Database) activeLink(r Route) (catalogLink, bool) {
	link, ok := db.Links[linkKey(r)]
	if !ok || link.To == "" || !db.canLink(r) {
		return catalogLink{}, false
	}
	current := db.RouteCurrent(r)
	if link.Current != current {
		return catalogLink{}, false
	}
	ref := db.Refs[link.To]
	if ref.identity() == "" || ref.identity() != link.Identity {
		return catalogLink{}, false
	}
	if IsOpenRouterRolling(r) {
		if link.To != db.redirectTarget(r) || link.Redirect != link.To || !redirectMatches(link.To, ref) {
			return catalogLink{}, false
		}
	} else if current {
		if !db.currentTargetValid(r, link.To, ref) {
			return catalogLink{}, false
		}
	} else if !linkMatches(r, link.To, ref) {
		return catalogLink{}, false
	}
	return link, true
}

func (db *Database) dueLinks(revision int64, now time.Time, force bool) []Route {
	var todo []Route
	for _, r := range db.Active {
		if !db.canLink(r) {
			continue
		}
		prev := db.Links[linkKey(r)]
		_, valid := db.activeLink(r)
		current := db.RouteCurrent(r)
		knownMiss := prev.To == "" && prev.Reason != "" && prev.Revision == revision && prev.Redirect == db.redirectTarget(r) &&
			prev.Current == current && prev.Matcher == matcherVersion
		if !force && now.Before(prev.Next) && (valid || knownMiss) {
			continue
		}
		todo = append(todo, r)
	}
	return todo
}

type publicMatch struct {
	key string
	ref reference
}

// A maker can publish several API IDs for one release. Check every
// eligible row for conflicts and ask JEV once per distinct release.
func (pass *catalogPass) currentQuestion(ctx context.Context, db *Database, r Route, now time.Time) (LinkQuestion, []publicMatch, bool, error) {
	ev, ok := db.currentDirect(r)
	if !ok {
		return LinkQuestion{}, nil, false, nil
	}
	models, err := pass.provider(ctx, ev.maker)
	if err != nil {
		return LinkQuestion{}, nil, false, err
	}
	hash := pass.index.Providers[ev.maker].Hash
	var best publicMatch
	for _, id := range sortedKeys(models) {
		var m modelMetadata
		if json.Unmarshal(models[id], &m) != nil || !m.linkable(id) {
			continue
		}
		key := ev.maker + "/" + id
		ref := m.reference(ev.maker, id, hash, now)
		if !db.currentTargetValid(r, key, ref) {
			continue
		}
		if best.key != "" && best.ref.identity() != ref.identity() {
			return LinkQuestion{}, nil, true, nil
		}
		if best.key == "" || key == ref.Canonical {
			best = publicMatch{key, ref}
		}
	}
	if best.key == "" {
		return LinkQuestion{}, nil, false, nil
	}
	if db.currentTargetValid(r, ev.key, ev.ref) && ev.ref.identity() == best.ref.identity() {
		best = publicMatch{ev.key, ev.ref}
	}
	return best.question(ev.base, true), []publicMatch{best}, false, nil
}

func (hit publicMatch) question(hint string, current bool) LinkQuestion {
	return LinkQuestion{Hint: hint, Current: current, Candidates: []LinkCandidate{
		{Key: hit.key, Canonical: hit.ref.Canonical, Release: hit.ref.Release},
	}}
}

// Search a small fixed set of public catalogs. Never construct a remote
// request path from a private provider or model name.
func (pass *catalogPass) matches(ctx context.Context, todo []Route, now time.Time) (map[string][]publicMatch, error) {
	index := map[string][]publicMatch{}
	names := map[string]bool{}
	for _, r := range todo {
		if r.Current || IsOpenRouterRolling(r) {
			continue
		}
		_, name := linkSearch(r)
		names[name] = true
		index[name] = nil
	}
	if len(names) > 0 {
		for _, p := range []string{"openrouter", "opencode-go", "opencode"} {
			models, err := pass.provider(ctx, p)
			if err != nil {
				return nil, err
			}
			for _, id := range sortedKeys(models) {
				var m modelMetadata
				if json.Unmarshal(models[id], &m) != nil || !m.linkable(id) {
					continue
				}
				_, leaf := canonicalParts(id)
				_, canonical := canonicalParts(m.Canonical)
				hitNames := []string{linkName(leaf), linkName(canonical)}
				for _, name := range slices.Compact(hitNames) {
					if !names[name] {
						continue
					}
					ref := m.reference(p, id, pass.index.Providers[p].Hash, now)
					if ref.identity() != "" {
						index[name] = append(index[name], publicMatch{p + "/" + id, ref})
					}
				}
			}
		}
	}
	return index, nil
}

func linkQuestion(r Route, hits []publicMatch) (LinkQuestion, []publicMatch) {
	var q LinkQuestion
	var options []publicMatch
	var identity string
	_, name := linkSearch(r)
	// Prefer a public API ID identical to the requested one. Surcharged
	// endpoints (e.g. "-fast") can share its canonical ID and still have a
	// different rollout date. They are not evidence about the exact API ID.
	exact := slices.ContainsFunc(hits, func(hit publicMatch) bool {
		_, leaf := canonicalParts(hit.key)
		return linkName(leaf) == name && linkMatches(r, hit.key, hit.ref)
	})
	for _, hit := range hits {
		_, leaf := canonicalParts(hit.key)
		if exact && linkName(leaf) != name {
			continue
		}
		if !linkMatches(r, hit.key, hit.ref) {
			continue
		}
		if identity != "" && hit.ref.identity() != identity {
			// A bare name can refer to multiple releases. Neither JEV nor a
			// preferred provider can establish which one the local route serves.
			return LinkQuestion{}, nil
		}
		identity = hit.ref.identity()
		// All options so far describe one release. More IDs for it would
		// split the decision probability, so retain one representative.
		if len(options) != 0 {
			continue
		}
		creator, canonical := canonicalParts(hit.ref.Canonical)
		if linkName(canonical) == name {
			leaf = canonical
		}
		q = hit.question(creator+"/"+stripTier(leaf), false)
		options = []publicMatch{hit}
	}
	return q, options
}

// datedMakerQuestion resolves only exact API aliases that differ solely in
// marketplace listing dates, using an explicitly versioned maker release.
func (pass *catalogPass) datedMakerQuestion(ctx context.Context, r Route, hits []publicMatch, now time.Time) (LinkQuestion, []publicMatch, error) {
	if len(hits) < 2 {
		return LinkQuestion{}, nil, nil
	}
	canonical := hits[0].ref.Canonical
	namespace, leaf := canonicalParts(canonical)
	_, local := canonicalParts(r.Model)
	if !explicitVersion.MatchString(leaf) || stripTier(local) != leaf || !publicProvider.MatchString(namespace) {
		return LinkQuestion{}, nil, nil
	}
	portals, dates := map[string]bool{}, map[string]bool{}
	var earliest time.Time
	for _, h := range hits {
		_, api := canonicalParts(h.key)
		if !linkMatches(r, h.key, h.ref) || h.ref.Canonical != canonical || stripTier(api) != leaf {
			return LinkQuestion{}, nil, nil
		}
		date, err := time.Parse(time.DateOnly, h.ref.Release)
		if err != nil {
			return LinkQuestion{}, nil, nil
		}
		if earliest.IsZero() || date.Before(earliest) {
			earliest = date
		}
		portal, _, _ := strings.Cut(h.key, "/")
		portals[portal], dates[h.ref.Release] = true, true
	}
	if len(portals) < 2 || len(dates) < 2 {
		return LinkQuestion{}, nil, nil
	}
	// Search only providers from the public index, using public metadata.
	provider := namespace
	if _, exists := pass.index.Providers[provider]; !exists {
		token, _, _ := strings.Cut(leaf, "-")
		if len(token) < 4 || !strings.HasPrefix(namespace, token) {
			return LinkQuestion{}, nil, nil
		}
		provider = token
	}
	spec, exists := pass.index.Providers[provider]
	if !exists || spec.Hash == "" || spec.ID != provider || !strings.EqualFold(spec.Name, provider) || !publicProvider.MatchString(provider) {
		return LinkQuestion{}, nil, nil
	}
	models, err := pass.provider(ctx, provider)
	if err != nil {
		return LinkQuestion{}, nil, err
	}
	var found publicMatch
	for id, raw := range models {
		var m modelMetadata
		if json.Unmarshal(raw, &m) != nil || !m.linkable(id) || m.Canonical != canonical || stripTier(id) != leaf {
			continue
		}
		date, err := time.Parse(time.DateOnly, m.Release)
		if err != nil || date.After(earliest) || found.key != "" {
			return LinkQuestion{}, nil, nil
		}
		found = publicMatch{provider + "/" + id, m.reference(provider, id, spec.Hash, now)}
	}
	if found.key == "" || !linkMatches(r, found.key, found.ref) {
		return LinkQuestion{}, nil, nil
	}
	return found.question(canonical, false), []publicMatch{found}, nil
}

func (db *Database) refreshLinks(ctx context.Context, pass *catalogPass, s Store, now time.Time, force bool) error {
	todo := db.dueLinks(s.LinkRevision, now, force)
	if len(todo) == 0 {
		return nil
	}
	index, err := pass.matches(ctx, todo, now)
	if err != nil {
		return err
	}
	if db.Links == nil {
		db.Links = map[string]catalogLink{}
	}
	var questions []LinkQuestion
	var routes [][]Route
	var options [][]publicMatch
	seen := map[string]int{}
	baseNext := catalogLink{Checked: now, Next: now.Add(regular), Revision: s.LinkRevision, Matcher: matcherVersion}
	for _, r := range todo {
		next := baseNext
		next.Current = r.Current
		next.Redirect = db.redirectTarget(r)
		var q LinkQuestion
		var hits []publicMatch
		var ambiguous bool
		if next.Redirect != "" {
			ref := db.Refs[next.Redirect]
			if fresh(ref.Checked, now) && redirectMatches(next.Redirect, ref) {
				hit := publicMatch{next.Redirect, ref}
				q, hits = hit.question(ref.Canonical, false), []publicMatch{hit}
			}
		} else if r.Current {
			q, hits, ambiguous, err = pass.currentQuestion(ctx, db, r, now)
			if err != nil {
				return err
			}
		} else {
			_, name := linkSearch(r)
			q, hits = linkQuestion(r, index[name])
			if len(hits) == 0 {
				ambiguous = slices.ContainsFunc(index[name], func(h publicMatch) bool { return linkMatches(r, h.key, h.ref) })
				if ambiguous {
					q, hits, err = pass.datedMakerQuestion(ctx, r, index[name], now)
					if err != nil {
						return err
					}
				}
			}
		}
		if len(hits) == 0 {
			missing := next
			missing.Reason = "no_candidate"
			if ambiguous {
				missing.Reason = "conflicting_releases"
			}
			db.Links[linkKey(r)] = missing
			continue
		}
		// Identical public evidence across multiple local providers is one question.
		qkey := q.Hint + "\x00"
		if q.Current {
			qkey = "current\x00" + qkey
		}
		for _, hit := range hits {
			qkey += hit.key + "@" + hit.ref.identity() + "\x00"
		}
		if i, ok := seen[qkey]; ok {
			routes[i] = append(routes[i], r)
			continue
		}
		seen[qkey] = len(questions)
		routes = append(routes, []Route{r})
		questions = append(questions, q)
		options = append(options, hits)
	}
	if len(questions) == 0 {
		return nil
	}
	answers, err := s.ChooseLinks(ctx, questions)
	for i, rs := range routes {
		for _, r := range rs {
			key := linkKey(r)
			current := db.RouteCurrent(r)
			link := baseNext
			link.Current = current
			link.Redirect = db.redirectTarget(r)
			switch {
			case err != nil || len(answers) != len(questions) || answers[i] < -1 || answers[i] >= len(options[i]):
				// Isolate JEV failures from Models.dev and its retry schedule.
				// Keep an old decision only while the same identity is still present.
				old := db.Links[key]
				for _, hit := range options[i] {
					if old.To == hit.key && old.Identity == hit.ref.identity() && old.Current == current {
						if current && !db.currentTargetValid(r, hit.key, hit.ref) {
							continue
						}
						link.To, link.Identity = old.To, old.Identity
						db.Refs[hit.key] = hit.ref
						break
					}
				}
				link.Next = now.Add(time.Hour)
				link.Reason = "match_failed"
			case answers[i] == -1:
				link.Reason = "match_declined"
			case answers[i] >= 0:
				hit := options[i][answers[i]]
				valid := linkMatches(r, hit.key, hit.ref)
				if link.Redirect != "" {
					valid = hit.key == link.Redirect && redirectMatches(hit.key, hit.ref)
				} else if current {
					valid = db.currentTargetValid(r, hit.key, hit.ref)
				}
				if valid {
					db.Refs[hit.key] = hit.ref
					link.To, link.Identity = hit.key, hit.ref.identity()
				}
			}
			db.Links[key] = link
		}
	}
	return nil
}
