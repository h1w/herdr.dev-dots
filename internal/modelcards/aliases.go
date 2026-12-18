package modelcards

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"time"
)

// Alias is an observation from the current snapshot. Only JEV can confirm a
// different source ID. A direct lookup is not an alias.
type Alias struct {
	Source    string `json:"source"`
	From      string `json:"from"`
	To        string `json:"to"`
	Automatic string `json:"automatic"`
	Origin    string `json:"origin"`
	Active    bool   `json:"active"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	Version   string `json:"version"`
}

var modelPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+~-]*$`)

func validSlug(v string) bool {
	return v != "" && len(v) <= 200 && !strings.Contains(v, "/") && !strings.Contains(v, "\\") && !strings.Contains(v, "..") && !isLatestAlias(v) && publicID.MatchString(v)
}

func validModelsTarget(v string) bool {
	provider, model, ok := strings.Cut(v, "/")
	if !ok || len(model) > 200 || !publicProvider.MatchString(provider) || strings.HasPrefix(provider, "custom-") || strings.Contains(v, "\\") || strings.Contains(v, "..") {
		return false
	}
	parts := strings.Split(model, "/")
	for _, part := range parts {
		if !modelPart.MatchString(part) || isLatestAlias(part) {
			return false
		}
	}
	return true
}

// Aliases never starts a refresh. The same release shared by multiple
// accounts or routes needs only one lookup per score source.
func (s Store) Aliases() ([]Alias, error) {
	db, err := s.Load()
	if err != nil {
		return nil, err
	}
	now := s.now()
	rows := map[string]Alias{}
	put := func(a Alias) {
		k := a.Source + "\x00" + a.From
		a.Active = true
		hash := sha256.Sum256([]byte(k))
		a.Version = hex.EncodeToString(hash[:8])
		rows[k] = a
	}
	for _, r := range db.Active {
		a := Alias{Source: ModelsDev, From: linkKey(r), Automatic: r.key(), Origin: "auto", Status: modelsStatus(db, r, now)}
		if link, ok := db.activeLink(r); ok {
			a.To, a.Origin = link.To, "jev"
		} else if ref := db.Refs[db.referenceKey(r)]; ref.identity() != "" {
			a.To = r.key()
		} else if link, ok := db.Links[linkKey(r)]; ok && db.canLink(r) && link.To == "" && link.Redirect == db.redirectTarget(r) {
			a.Reason = link.Reason
		} else if isLatestAlias(r.Model) {
			a.Reason = "rolling_id"
		} else if a.Status == "missing" {
			a.Reason = "no_reference"
		}
		put(a)
	}
	for _, source := range []string{Bench, AA} {
		for id, t := range db.targets(source, now) {
			entry := db.ratings(source)[id]
			_, leaf := canonicalParts(t.Canonical)
			direct := normalizeID(leaf)
			a := Alias{Source: source, From: id, Automatic: direct, Origin: "auto", Status: ratingStatus(entry, source, t, now), Reason: entry.Diagnostic.Reason}
			if t.lookup != "" {
				a.Origin = "jev"
				a.To = t.lookup
			} else if a.Status == "full" || a.Status == "partial" || a.Reason == "no_matching_effort" || a.Reason == "no_scores" {
				a.To = direct
			}
			put(a)
		}
	}
	out := make([]Alias, 0, len(rows))
	for _, k := range sortedKeys(rows) {
		out = append(out, rows[k])
	}
	return out, nil
}

func modelsStatus(db *Database, r Route, now time.Time) string {
	key := db.referenceKey(r)
	if key == "" {
		return "missing"
	}
	ref := db.Refs[key]
	if ref.Checked.IsZero() {
		return "pending"
	}
	if !fresh(ref.Checked, now) {
		return "stale"
	}
	return []string{"pending", "missing", "partial", "full"}[ref.coverage()]
}

func ratingStatus(e ratingEntry, source string, t Target, now time.Time) string {
	if e.Checked.IsZero() || newLevels(e.Levels, t.Levels) {
		return "pending"
	}
	if !fresh(e.Checked, now) {
		return "stale"
	}
	return []string{"pending", "missing", "partial", "full"}[e.coverage(source, t.Levels)]
}
