package modelcards

import (
	"regexp"
	"strings"
)

var (
	openRouterAliasSource = regexp.MustCompile(`^~([a-z0-9][a-z0-9-]*)/([a-z0-9][a-z0-9_-]*)-latest(:free)?$`)
	openRouterAliasTarget = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*)/([a-z0-9][a-z0-9_-]*)-([0-9]+(?:\.[0-9]+)*)$`)
)

// OpenRouterRedirect validates a public latest alias and returns its same-tier concrete target.
func OpenRouterRedirect(id, slug string) string {
	source := openRouterAliasSource.FindStringSubmatch(id)
	target := openRouterAliasTarget.FindStringSubmatch(slug)
	if source == nil || target == nil || source[1] != target[1] || source[2] != target[2] {
		return ""
	}
	return slug + source[3]
}

// IsOpenRouterRolling only accepts a public, supported latest ID.
func IsOpenRouterRolling(r Route) bool {
	name, ok := strings.CutPrefix(r.Model, "openrouter/")
	return ok && r.Harness == "opencode" && openRouterAliasSource.MatchString(name)
}

// Only an active route can provide redirect evidence. UI and routing callers
// supply just a harness and launch ID. A previous link alone is insufficient.
func (db *Database) redirectTarget(r Route) string {
	if !IsOpenRouterRolling(r) {
		return ""
	}
	for _, a := range db.Active {
		if a.Harness != r.Harness || a.Model != r.Model {
			continue
		}
		target, ok := strings.CutPrefix(a.Redirect, "openrouter/")
		if !ok || a.Current || a.RedirectUntil.IsZero() {
			return ""
		}
		if resolved := OpenRouterRedirect(strings.TrimPrefix(a.Model, "openrouter/"), strings.TrimSuffix(target, ":free")); resolved != "" && resolved == target {
			return a.Redirect
		}
		return ""
	}
	return ""
}

func redirectMatches(key string, ref reference) bool {
	// The catalog must confirm the same maker and exact concrete version.
	_, leaf := canonicalParts(key)
	_, canonical := canonicalParts(ref.Canonical)
	return stripTier(leaf) == canonical && linkMatches(Route{Harness: "opencode", Model: key}, key, ref)
}
