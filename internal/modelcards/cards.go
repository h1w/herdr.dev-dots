// Package modelcards maintains a machine-local reference cache. Selection uses
// only its immutable snapshot. The refresh path is independent of task routing.
package modelcards

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	ModelsDev = "modelsdev"
	Bench     = "benchlm"
	AA        = "aa"
	regular   = 7 * 24 * time.Hour
	partial   = 3 * 24 * time.Hour
	// Allow a second regular refresh period for service outages. Retain the
	// previous data on disk after that, but don't score a route on stale facts.
	maxAge = 2 * regular
)

var sources = []string{ModelsDev, Bench, AA}

type Route struct {
	Harness string   `json:"harness"`
	Model   string   `json:"model"`
	Levels  []string `json:"levels,omitempty"`
	Current bool     `json:"current,omitempty"`
	// Evidence from an explicit provider redirect. Never change the launch ID.
	Redirect      string    `json:"redirect,omitempty"`
	RedirectUntil time.Time `json:"redirect_until,omitzero"`
}

// AGY enumerates separate choices such as gemini-4-neon-high. Its native
// model ID is still passed unchanged to the launcher. Interpret a suffix
// for external measurements only if the manufacturer's entry lists it.
func (r Route) agyModel() (id, effort string) {
	id = r.Model
	if r.Harness == "agy" {
		if i := strings.LastIndexByte(id, '-'); i > 0 {
			switch id[i+1:] {
			case "low", "medium", "high", "xhigh", "max":
				return id[:i], id[i+1:]
			}
		}
	}
	return id, ""
}

// Only public provider namespaces are considered. No private server names,
// account IDs, tasks or notes are needed to identify a catalog entry.
func (r Route) reference() (string, string) {
	id := strings.TrimSpace(r.Model)
	switch r.Harness {
	case "codex":
		return "openai-codex", id
	case "zcode":
		return "zai-coding-plan", strings.ToLower(id)
	case "kimi":
		return "kimi-code-plan-global", id
	case "agy":
		base, _ := r.agyModel()
		switch {
		case strings.HasPrefix(base, "gemini-"):
			return "google-ai-plan", base
		case strings.HasPrefix(base, "claude-"):
			return "anthropic", base
		case strings.HasPrefix(base, "gpt-"):
			return "openai", base
		}
	case "opencode":
		provider, name, ok := strings.Cut(id, "/")
		if ok && name != "" && provider != "" && !strings.HasPrefix(provider, "custom-") {
			if provider == "zcode" {
				return "zai-coding-plan", strings.ToLower(name)
			}
			return provider, name
		}
	}
	return "", ""
}
func (r Route) key() string {
	p, id := r.reference()
	if p == "" {
		return ""
	}
	return p + "/" + id
}

type reference struct {
	Checked   time.Time `json:"checked"`
	Hash      string    `json:"hash,omitempty"`
	Retired   bool      `json:"retired,omitempty"`
	Canonical string    `json:"canonical,omitempty"`
	Release   string    `json:"release,omitempty"`
	Efforts   []string  `json:"efforts,omitempty"`
	Tools     *bool     `json:"tools,omitempty"`
	JSON      *bool     `json:"json,omitempty"`
}

func (r Route) fixedLevel(ref reference) string {
	_, level := r.agyModel()
	if level != "" && slices.Contains(ref.Efforts, level) {
		return level
	}
	return ""
}

func (r reference) identity() string {
	if r.Canonical == "" || r.Release == "" {
		return ""
	}
	return r.Canonical + "@" + r.Release
}

type ratingEntry struct {
	Checked time.Time `json:"checked"`
	Levels  []string  `json:"levels,omitempty"`
	// Empty means the release was looked up by its own name. Cache misses
	// carry this too, so correcting a lookup never waits for the weekly TTL.
	Lookup        string    `json:"lookup,omitempty"`
	JEV           bool      `json:"jev,omitempty"`
	MatchChecked  bool      `json:"match_checked,omitempty"`
	MatchRevision int64     `json:"match_revision,omitempty"`
	MatchNext     time.Time `json:"match_next,omitzero"`
	// Older AA caches could miss a score when the service included the
	// effort in both its slug and display name. Recheck those misses once.
	EffortSlugs bool             `json:"effort_slugs,omitempty"`
	Diagnostic  sourceDiagnostic `json:"diagnostic,omitzero"`
	Ratings
}
type sourceDiagnostic struct {
	Reason           string   `json:"reason,omitempty"`
	SourceRelease    string   `json:"source_release,omitempty"`
	AvailableEfforts []string `json:"available_efforts,omitempty"`
	// Published observations are deliberately separate from Ratings. An
	// observation need not describe the selected release or reasoning mode.
	Published []PublishedScore `json:"published,omitempty"`
	// During refresh, carry source credit even when the response only has
	// reference scores. Persist it on ratingEntry alongside ordinary scores.
	asOf, method, attribution string
}

// PublishedScore describes a measurement in the source's own coordinates.
// Only the Model Info source panel uses this record. Neither the router nor
// the manual editor may treat it as a measurement for the selected option.
type PublishedScore struct {
	Key     string           `json:"key"`
	Release string           `json:"release"`
	Effort  string           `json:"effort,omitempty"`
	Base    map[string]Score `json:"base,omitempty"`
	AA      *float64         `json:"aa5,omitempty"`
}

type sourceState struct {
	LastSuccess time.Time `json:"last_success,omitzero"`
	RetryAt     time.Time `json:"retry_at,omitzero"`
	Failures    int       `json:"failures,omitempty"`
	Error       string    `json:"error,omitempty"`
	Used        int       `json:"used,omitempty"`
	Limit       int       `json:"limit,omitempty"`
	Reset       time.Time `json:"reset,omitzero"`
}
type Database struct {
	Version      int                     `json:"version"`
	Active       []Route                 `json:"active,omitempty"`
	Refs         map[string]reference    `json:"references"`
	Benchmarks   map[string]ratingEntry  `json:"benchlm"`
	Intelligence map[string]ratingEntry  `json:"aa"`
	States       map[string]*sourceState `json:"sources"`
	Links        map[string]catalogLink  `json:"links,omitempty"`
	Manual       map[string]manualValues `json:"manual,omitempty"`
}

// A provider's current endpoint requires fresh release evidence. Its own
// catalog row may still describe an older release.
func (db *Database) referenceKey(r Route) string {
	if link, ok := db.activeLink(r); ok {
		return link.To
	}
	if db.RouteCurrent(r) || IsOpenRouterRolling(r) {
		return ""
	}
	return r.key()
}

func (db *Database) lookup(source, identity string) string {
	e := db.ratings(source)[identity]
	if e.JEV && validSlug(e.Lookup) && normalizeID(e.Lookup) == e.Lookup {
		return e.Lookup
	}
	return ""
}

func newDatabase() *Database {
	return &Database{Version: 1, Refs: map[string]reference{}, Benchmarks: map[string]ratingEntry{}, Intelligence: map[string]ratingEntry{}, States: map[string]*sourceState{}, Manual: map[string]manualValues{}}
}

type completeness int

const (
	pending completeness = iota
	missing
	incomplete
	full
)

func (c completeness) due(checked time.Time) time.Time {
	if c == pending {
		return time.Time{}
	}
	if c == incomplete {
		return checked.Add(partial)
	}
	return checked.Add(regular)
}
func (r reference) coverage() completeness {
	switch {
	case r.Checked.IsZero():
		return pending
	case r.Hash == "" || (r.Canonical == "" && r.Tools == nil && r.JSON == nil):
		return missing
	case r.Tools == nil || r.JSON == nil || r.identity() == "":
		return incomplete
	default:
		return full
	}
}
func (e ratingEntry) coverage(source string, levels []string) completeness {
	if e.Checked.IsZero() {
		return pending
	}
	if source == Bench {
		if len(e.Base) == 0 && len(e.FC2) == 0 {
			return missing
		}
		for _, metric := range metrics {
			if _, ok := e.Base[metric]; !ok {
				return incomplete
			}
		}
		// The standard BenchLM feed has four model-level surfaces. A separate
		// harness-specific benchmark is not part of this source's coverage.
	} else {
		matches := 0
		for _, level := range levels {
			if _, ok := e.AA[level]; ok {
				matches++
			}
		}
		if matches == 0 {
			return missing
		}
		if matches < len(levels) {
			return incomplete
		}
	}
	return full
}

func (e ratingEntry) needsEffortUpdate(source string, levels []string) bool {
	return source == AA && !e.EffortSlugs && e.coverage(source, levels) != full
}

func fresh(checked, now time.Time) bool {
	return !checked.IsZero() && !checked.After(now.Add(5*time.Minute)) && now.Sub(checked) <= maxAge
}

func flag(v *bool) string {
	if v == nil {
		return "?"
	}
	if *v {
		return "1"
	}
	return "0"
}
func numeric(v float64) string {
	if v == 0 {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

var metrics = []string{"code", "agent", "reason", "follow"}

// A confirmed release can be shared across accounts and providers. Never
// merge two releases just because a service reused the same model slug.
func (db *Database) targets(source string, now time.Time) map[string]Target {
	targets := map[string]Target{}
	for _, r := range db.Active {
		ref := db.Refs[db.referenceKey(r)]
		id := ref.identity()
		if id == "" || !fresh(ref.Checked, now) {
			continue
		}
		t := targets[id]
		t.Canonical = ref.Canonical
		t.Release = ref.Release
		t.lookup = db.lookup(source, id)
		t.diagnostic = &sourceDiagnostic{}
		if source == AA {
			if b := db.Benchmarks[id]; fresh(b.Checked, now) {
				t.benchReferences = b.Diagnostic.Published
			}
			levels := r.Levels
			if fixed := r.fixedLevel(ref); fixed != "" {
				levels = []string{fixed}
			}
			for _, l := range levels {
				if l != "" && !slices.Contains(t.Levels, l) {
					t.Levels = append(t.Levels, l)
				}
			}
			slices.Sort(t.Levels)
		}
		// The AA catalog is fetched once for the entire pool. Keep its
		// measurements visible even if a provider offers no effort control.
		// rawMode still requires an explicitly selected or pinned effort.
		t.entryID = id
		targets[id] = t
	}
	return targets
}
