package modelcards

import (
	"context"
	"errors"
	"slices"
)

// Fetch receives an absolute path including query, never a URL. The caller supplies
// the source-specific fixed origin, authorization, limits, timeout and quota checks.
type Fetch func(context.Context, string, any) error

var ErrNotFound = errors.New("model not found")

// Target is an exact public model identity from Models.dev. No local account or prompt.
type Target struct {
	Canonical  string   // namespaced public ID, e.g. openai/gpt-6-luna
	Release    string   // YYYY-MM-DD
	Levels     []string // exact active reasoning levels, excluding implicit default
	lookup     string   // optional exact source key for this release only
	entryID    string   // release-specific cache key, never sent to a source
	diagnostic *sourceDiagnostic
	// Optional, for display only. A second source can confirm a short
	// benchmark name when an endpoint has a different listing date.
	benchReferences []PublishedScore
}

// Public callers receive results indexed by canonical name. The cache
// can have several provider releases under that name in the same batch.
// Keep those results separate even when they share one HTTP lookup.
func (t Target) resultKey() string {
	if t.entryID != "" {
		return t.entryID
	}
	return t.Canonical
}

func (t Target) sourceKey() string {
	if t.lookup != "" {
		return t.lookup
	}
	_, model := canonicalParts(t.Canonical)
	return normalizeID(model)
}

type Score struct {
	Value     float64 `json:"value"`
	Estimated bool    `json:"estimated,omitempty"`
	Sensitive bool    `json:"sensitive,omitempty"`
}

type Ratings struct {
	Base        map[string]Score   `json:"base,omitempty"` // code, agent, reason, follow
	AA          map[string]float64 `json:"aa,omitempty"`   // Intelligence Index v5, by effort
	FC2         map[string]float64 `json:"fc2,omitempty"`  // Codex only, percent by effort
	AsOf        string             `json:"as_of,omitempty"`
	Method      string             `json:"method,omitempty"`
	Attribution string             `json:"attribution,omitempty"`
}

func setDiagnostic(dst *sourceDiagnostic, reason, release string, efforts []string) {
	if dst == nil {
		return
	}
	if dst.Reason == "" || reason == "" {
		if reason != "" {
			dst.Reason = reason
		}
		if release != "" {
			dst.SourceRelease = release
		}
		for _, effort := range efforts {
			switch effort {
			case "low", "high", "medium", "max", "off", "minimal", "xhigh":
				if !slices.Contains(dst.AvailableEfforts, effort) {
					dst.AvailableEfforts = append(dst.AvailableEfforts, effort)
				}
			}
		}
	}
}
