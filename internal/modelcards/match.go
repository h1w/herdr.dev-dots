package modelcards

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// canonicalParts splits a Models.dev canonical id into its namespace and model
// id. Targets are normally namespaced, but a bare model key is tolerated.
func canonicalParts(canonical string) (namespace, model string) {
	canonical = strings.TrimSpace(canonical)
	if i := strings.LastIndexByte(canonical, '/'); i >= 0 {
		return canonical[:i], canonical[i+1:]
	}
	return "", canonical
}

// normalizeID folds case and separator differences between public ids
// ("gemini-3.8-flash", "Gemini 3.8 Flash", "gemini_3_8_flash"). It never drops
// or reorders version numbers, so callers still require an exact match.
func normalizeID(id string) string {
	var b strings.Builder
	b.Grow(len(id))
	pendingDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(id)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			if pendingDash && b.Len() > 0 {
				b.WriteByte('-')
			}
			pendingDash = false
			b.WriteRune(r)
		default:
			pendingDash = true
		}
	}
	return b.String()
}

func releaseDate(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if len(value) < 10 {
		return value, false
	}
	if _, err := time.Parse("2006-01-02", value[:10]); err != nil {
		return value, false
	}
	return value[:10], true
}

// normalizeRelease keeps the date part of an ISO timestamp. A value that is
// not a date is returned trimmed so it can be compared and rejected, never
// silently treated as absent.
func normalizeRelease(release string) string {
	if date, ok := releaseDate(release); ok {
		return date
	}
	return strings.TrimSpace(release)
}

type releaseCheck int

const (
	releaseUnknown releaseCheck = iota
	releaseEqual
	releaseDiffers
)

func compareRelease(target, source string) releaseCheck {
	t, s := normalizeRelease(target), normalizeRelease(source)
	switch {
	case t == "" || s == "":
		return releaseUnknown
	case t == s:
		return releaseEqual
	default:
		return releaseDiffers
	}
}

// uniqueTargets rejects conflicting identities for the same result key.
// Repeating the same target is harmless and keeps the caller's order.
func uniqueTargets(targets []Target) ([]Target, error) {
	seen := make(map[string]Target, len(targets))
	order := make([]string, 0, len(targets))
	for _, target := range targets {
		target.Canonical = strings.TrimSpace(target.Canonical)
		if target.Canonical == "" {
			return nil, fmt.Errorf("target has an empty canonical id")
		}
		if previous, ok := seen[target.resultKey()]; ok {
			if previous.Release != target.Release || previous.sourceKey() != target.sourceKey() || !sameLevels(previous.Levels, target.Levels) {
				return nil, fmt.Errorf("conflicting identities for target %q", target.Canonical)
			}
			continue
		}
		seen[target.resultKey()] = target
		order = append(order, target.resultKey())
	}
	unique := make([]Target, 0, len(order))
	for _, canonical := range order {
		unique = append(unique, seen[canonical])
	}
	return unique, nil
}

func sameLevels(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	left, right := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(left)
	sort.Strings(right)
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// mergeVersion combines version labels that describe the same scoring
// snapshot. Equal labels and one label being a prefix of the other (for
// example "bench-align-v6.0" and "bench-align-v6.0-2026-11-19") agree; any
// other pair is a conflict.
func mergeVersion(current, next string) (string, error) {
	current, next = strings.TrimSpace(current), strings.TrimSpace(next)
	switch {
	case next == "":
		return current, nil
	case current == "":
		return next, nil
	case current == next:
		return current, nil
	case strings.HasPrefix(next, current):
		return next, nil
	case strings.HasPrefix(current, next):
		return current, nil
	default:
		return "", fmt.Errorf("conflicting source versions %q and %q", current, next)
	}
}

// compactKey removes every separator so effort labels such as "x-high",
// "x_high" and "xhigh" compare as one.
func compactKey(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func validNumber(value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("non-finite number %v", value)
	}
	return nil
}

func validReleaseDate(value string) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	if _, ok := releaseDate(value); !ok {
		return fmt.Errorf("release date %q is not YYYY-MM-DD", value)
	}
	return nil
}

func sameFloat(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// creatorAliases is deliberately short: only names known to denote the same
// lab under two public spellings. Unknown names must match exactly.
var creatorAliases = map[string]string{
	"reflection-ai": "reflection",
	"zhipuai":       "z-ai",
	"x-ai":          "xai",
	"meta-llama":    "meta",
}

func aliasMatches(a, b string) bool {
	return creatorAliases[a] == b || creatorAliases[b] == a
}

// creatorsCompatible reports whether two source records name the same creator.
// Empty names are unknown, not a conflict.
func creatorsCompatible(a, b string) bool {
	a, b = normalizeID(a), normalizeID(b)
	if a == "" || b == "" {
		return true
	}
	return a == b || aliasMatches(a, b)
}

// creatorMatchesTarget requires a source creator to agree with the target's
// namespace. A bare canonical has no namespace to contradict.
func creatorMatchesTarget(namespace, creator string) bool {
	namespace = normalizeID(namespace)
	if namespace == "" {
		return true
	}
	creator = normalizeID(creator)
	if creator == "" {
		return false
	}
	return namespace == creator || aliasMatches(namespace, creator)
}
