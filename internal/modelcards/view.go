package modelcards

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Facts is the sole projection used by the UI and the JEV wire format.
// Reference values describe the model/provider; limits come only from Pool.
type Facts struct {
	Tools string `json:"tools"`
	JSON  string `json:"json"`
}
type Details struct {
	Canonical   string            `json:"canonical,omitempty"`
	Release     string            `json:"release,omitempty"`
	Fixed       string            `json:"fixed_effort,omitempty"`
	Ref         Facts             `json:"ref"`
	Base        map[string]string `json:"base"`
	Sources     []SourceInfo      `json:"sources,omitempty"`
	FillVersion string            `json:"fill_version,omitempty"`
	Manual      []string          `json:"manual,omitempty"`
	// Keep the numbers alongside the annotated strings for routing. Never
	// recover metrics by parsing rendered cards, provider IDs or user text.
	baseValues map[string]float64
}
type Measurement struct {
	AA     *float64 `json:"aa5,omitempty"`
	FC2    *float64 `json:"fc2,omitempty"`
	Manual []string `json:"manual,omitempty"`
}

type SourceInfo struct {
	ID               string           `json:"id"`
	Alias            string           `json:"alias,omitempty"`
	Configured       bool             `json:"configured"`
	Status           string           `json:"status"`
	Checked          string           `json:"checked,omitempty"`
	Next             string           `json:"next_check,omitempty"`
	Error            string           `json:"error,omitempty"`
	AsOf             string           `json:"as_of,omitempty"`
	Method           string           `json:"method,omitempty"`
	Attribution      string           `json:"attribution,omitempty"`
	Reason           string           `json:"reason,omitempty"`
	SourceRelease    string           `json:"source_release,omitempty"`
	AvailableEfforts []string         `json:"available_efforts,omitempty"`
	Published        []PublishedScore `json:"published,omitempty"`
}

// Other provider settings can share one ratingEntry. Omit an AA observation
// here only if this route already exposes it as a selectable measurement.
func (e ratingEntry) publishedFor(source, release string, levels []string) []PublishedScore {
	var out []PublishedScore
	for _, row := range e.Diagnostic.Published {
		if !validSlug(row.Key) || row.Release == "" || validReleaseDate(row.Release) != nil {
			continue
		}
		if source == AA {
			if row.AA == nil || *row.AA < 0 || *row.AA > 100 {
				continue
			}
			if v, ok := e.AA[row.Effort]; ok && row.Release == release && slices.Contains(levels, row.Effort) && v == *row.AA {
				continue
			}
		} else if len(row.Base) == 0 || row.Release == release {
			continue
		}
		out = append(out, row)
		if len(out) == 12 {
			break
		}
	}
	return out
}

func (db *Database) rawDetails(r Route, now time.Time) Details {
	d := Details{Base: map[string]string{}, Ref: Facts{"?", "?"}, baseValues: map[string]float64{}}
	for _, k := range metrics {
		d.Base[k] = "?"
	}
	if db == nil {
		return d
	}
	ref := db.Refs[db.referenceKey(r)]
	if !fresh(ref.Checked, now) {
		return d
	}
	d.Canonical = ref.Canonical
	d.Release = ref.Release
	d.Fixed = r.fixedLevel(ref)
	d.Ref = Facts{flag(ref.Tools), flag(ref.JSON)}
	entry := db.Benchmarks[ref.identity()]
	if ref.identity() != "" && fresh(entry.Checked, now) {
		for _, k := range metrics {
			score, ok := entry.Base[k]
			if !ok || score.Value < 0 || score.Value > 100 {
				continue
			}
			v := numeric(score.Value)
			if score.Estimated {
				v = "~" + v
			}
			if score.Sensitive {
				v += "*"
			}
			d.Base[k] = v
			d.baseValues[k] = score.Value
		}
	}
	return d
}

func (db *Database) details(r Route, now time.Time) Details {
	d := db.rawDetails(r, now)
	mv, ok := db.manualFor(r)
	if !ok {
		return d
	}
	for k, v := range mv.Values {
		if !validManualValue(k, v) || !d.missingField(k) {
			continue
		}
		switch k {
		case "tools":
			d.Ref.Tools = numeric(v)
		case "json":
			d.Ref.JSON = numeric(v)
		default:
			d.Base[k] = numeric(v)
			d.baseValues[k] = v
		}
		d.Manual = append(d.Manual, k)
	}
	slices.Sort(d.Manual)
	return d
}

func (db *Database) rawMode(r Route, level string, now time.Time) Measurement {
	var m Measurement
	if db == nil {
		return m
	}
	ref := db.Refs[db.referenceKey(r)]
	if !fresh(ref.Checked, now) || ref.identity() == "" {
		return m
	}
	if level == "" {
		level = r.fixedLevel(ref)
	}
	if level == "" {
		return m
	}
	a := db.Intelligence[ref.identity()]
	if n, ok := a.AA[level]; ok && fresh(a.Checked, now) && n >= 0 && n <= 100 {
		m.AA = &n
	}
	if r.Harness == "codex" {
		b := db.Benchmarks[ref.identity()]
		if n, ok := b.FC2[level]; ok && fresh(b.Checked, now) && n >= 0 && n <= 100 {
			m.FC2 = &n
		}
	}
	return m
}

func (db *Database) Mode(r Route, level string, now time.Time) Measurement {
	m := db.rawMode(r, level, now)
	mv, ok := db.manualFor(r)
	if !ok {
		return m
	}
	if level == "" {
		level = r.fixedLevel(db.Refs[db.referenceKey(r)])
		if level == "" {
			return m
		}
	}
	for k, v := range mv.Modes[level] {
		if !validManualValue(k, v) {
			continue
		}
		if k == "aa5" && m.AA == nil {
			n := v
			m.AA = &n
			m.Manual = append(m.Manual, k)
		}
		if k == "fc2" && m.FC2 == nil && r.Harness == "codex" {
			n := v
			m.FC2 = &n
			m.Manual = append(m.Manual, k)
		}
	}
	slices.Sort(m.Manual)
	return m
}

func (db *Database) Describe(route Route, level, pool string, now time.Time) string {
	text, _ := db.DescribeWithScores(route, level, pool, now)
	return text
}

// DescribeWithScores returns only measurements actually shown on this card,
// including manual values and the selected effort's verified measurements.
func (db *Database) DescribeWithScores(route Route, level, pool string, now time.Time) (string, map[string]float64) {
	d := db.details(route, now)
	m := db.Mode(route, level, now)
	ref, base, mode := "?", "?", "?"
	if d.Ref.Tools != "?" || d.Ref.JSON != "?" {
		ref = "tools=" + d.Ref.Tools + " json=" + d.Ref.JSON
	}
	var parts []string
	anyScore := false
	for _, k := range metrics {
		if d.Base[k] != "?" {
			anyScore = true
		}
		parts = append(parts, k+"="+d.Base[k])
	}
	if anyScore {
		base = strings.Join(parts, " ")
	}
	if m.AA != nil || m.FC2 != nil {
		aa, fc := "?", "?"
		if m.AA != nil {
			aa = numeric(*m.AA)
			d.baseValues["aa5"] = *m.AA
		}
		if m.FC2 != nil {
			fc = numeric(*m.FC2) + "%"
			d.baseValues["fc2"] = *m.FC2
		}
		mode = "aa5=" + aa + " fc2=" + fc
	}
	out := fmt.Sprintf("pool(%s) | ref(%s) | base(%s) | mode(%s)", pool, ref, base, mode)
	if len(d.Manual)+len(m.Manual) > 0 {
		fields := append(slices.Clone(d.Manual), m.Manual...)
		slices.Sort(fields)
		out += " | manual(" + strings.Join(fields, ",") + ")"
	}
	return out, d.baseValues
}

func (s Store) Inspect(db *Database, route Route, now time.Time) Details {
	if db == nil {
		db = newDatabase()
	}
	d := db.details(route, now)
	d.FillVersion = fillVersion(db, route)
	key := db.referenceKey(route)
	ref := db.Refs[key]
	for _, source := range sources {
		info := SourceInfo{ID: source, Configured: s.configured(source)}
		c, checked := ref.coverage(), ref.Checked
		if key == "" {
			c = missing
		}
		var matchNext time.Time
		if source == ModelsDev {
			if key != route.key() {
				info.Alias = key
			}
			if link, ok := db.Links[linkKey(route)]; ok && db.canLink(route) && link.To == "" && link.Redirect == db.redirectTarget(route) {
				info.Reason = link.Reason
				matchNext = link.Next
				if checked.IsZero() {
					checked = link.Checked
				}
			} else if isLatestAlias(route.Model) && ref.identity() == "" {
				info.Reason = "rolling_id"
			} else if key == "" {
				info.Reason = "private_model"
			} else if c == missing {
				info.Reason = "no_reference"
			}
		}
		if source != ModelsDev {
			info.Alias = db.lookup(source, ref.identity())
			entry := db.ratings(source)[ref.identity()]
			matchNext = entry.MatchNext
			info.AsOf, info.Method, info.Attribution = entry.AsOf, entry.Method, entry.Attribution
			levels := route.Levels
			if source == Bench {
				levels = nil
			}
			if source == AA && d.Fixed != "" {
				levels = []string{d.Fixed}
			}
			c, checked = entry.coverage(source, levels), entry.Checked
			if ref.identity() != "" && fresh(ref.Checked, now) && fresh(entry.Checked, now) {
				info.Published = entry.publishedFor(source, ref.Release, levels)
			}
			if source == AA && len(levels) == 0 || ref.identity() == "" {
				c = missing
			} else if newLevels(entry.Levels, levels) {
				c = pending
			}
			if isLatestAlias(route.Model) && ref.identity() == "" {
				info.Reason = "rolling_id"
			} else if key == "" {
				if route.key() == "" {
					info.Reason = "private_model"
				} else {
					info.Reason = "no_reference"
				}
			} else if source == AA && len(levels) == 0 {
				info.Reason = "no_effort"
			} else if ref.Release == "" {
				info.Reason = "no_release"
			} else {
				info.Reason, info.SourceRelease = entry.Diagnostic.Reason, entry.Diagnostic.SourceRelease
				info.AvailableEfforts = slices.Clone(entry.Diagnostic.AvailableEfforts)
			}
		}
		info.Status, info.Checked = []string{"pending", "missing", "partial", "full"}[c], stamp(checked)
		if !checked.IsZero() && !fresh(checked, now) {
			info.Status = "stale"
		}
		if source != ModelsDev && !ref.Checked.IsZero() && !fresh(ref.Checked, now) && !checked.IsZero() {
			info.Status = "stale"
		}
		if info.Status != "missing" && info.Status != "partial" {
			info.Reason, info.SourceRelease, info.AvailableEfforts = "", "", nil
		}
		next := c.due(checked)
		if !matchNext.IsZero() && (next.IsZero() || matchNext.Before(next)) {
			next = matchNext
		}
		if st := db.States[source]; st != nil {
			info.Error = st.Error
			if st.RetryAt.After(next) {
				next = st.RetryAt
			}
		}
		if info.Configured && !checked.IsZero() && (source == ModelsDev || ref.identity() != "") {
			info.Next = stamp(next)
		}
		d.Sources = append(d.Sources, info)
	}
	return d
}
