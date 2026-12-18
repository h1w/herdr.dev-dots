package modelcards

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

type manualValues struct {
	Identity string                        `json:"identity,omitempty"`
	Values   map[string]float64            `json:"values,omitempty"`
	Modes    map[string]map[string]float64 `json:"modes,omitempty"`
}

var errInvalidFill = errors.New("invalid manual model card fill")
var errInactiveFill = errors.New("manual model card route is not active")
var errStaleFill = errors.New("manual model card fill is stale")

// These are the only fields the card editor may supply. Both the writer and
// the read-only projection validate them so a damaged cache cannot inject facts.
func validManualValue(field string, v float64) bool {
	if field == "tools" || field == "json" {
		return v == 0 || v == 1
	}
	return (slices.Contains(metrics, field) || field == "aa5" || field == "fc2") && v >= 0 && v <= 100
}

func (d Details) missingField(field string) bool {
	switch field {
	case "tools":
		return d.Ref.Tools == "?"
	case "json":
		return d.Ref.JSON == "?"
	}
	return d.Base[field] == "?"
}

func (m Measurement) missingField(field string) bool {
	return field == "aa5" && m.AA == nil || field == "fc2" && m.FC2 == nil
}

func activeRouteFor(db *Database, r Route) (Route, bool) {
	for _, a := range db.Active {
		if a.Harness == r.Harness && a.Model == r.Model {
			return a, true
		}
	}
	return Route{}, false
}

func (db *Database) manualFor(r Route) (manualValues, bool) {
	if db == nil || len(db.Manual) == 0 {
		return manualValues{}, false
	}
	mv, ok := db.Manual[linkKey(r)]
	if !ok {
		return manualValues{}, false
	}
	a, ok := activeRouteFor(db, r)
	if !ok {
		return manualValues{}, false
	}
	identity := db.Refs[db.referenceKey(a)].identity()
	if identity == "" && (isLatestAlias(a.Model) || a.Current) {
		return manualValues{}, false
	}
	return mv, mv.Identity == "" || identity == "" || mv.Identity == identity
}

func fillVersion(db *Database, r Route) string {
	a, ok := activeRouteFor(db, r)
	if !ok || ((isLatestAlias(a.Model) || a.Current) && db.Refs[db.referenceKey(a)].identity() == "") {
		return ""
	}
	mv := db.Manual[linkKey(a)]
	// Rechecking an unchanged redirect must not invalidate an open editor.
	a.RedirectUntil = time.Time{}
	b, _ := json.Marshal(struct {
		Active   Route        `json:"activeRoute"`
		Identity string       `json:"identity"`
		Manual   manualValues `json:"manualValues"`
	}{a, db.Refs[db.referenceKey(a)].identity(), mv})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Fill applies a single patch to missing fields. A nil value removes a
// previous fallback. The whole update is rejected on any stale or invalid edit.
func (s Store) Fill(r Route, effort, version string, values map[string]*float64) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	d, err := s.Load()
	if err != nil {
		return err
	}
	a, ok := activeRouteFor(d, r)
	if !ok {
		return errInactiveFill
	}
	if version == "" || fillVersion(d, a) != version {
		return errStaleFill
	}
	ref := d.Refs[d.referenceKey(a)]
	if a.Harness == "agy" && effort == "" {
		effort = a.fixedLevel(ref)
	}
	if effort != "" && !knownManualEffort(a, effort, ref) {
		return errInvalidFill
	}
	if len(values) == 0 {
		return errInvalidFill
	}
	mv := d.Manual[linkKey(a)]
	identity := ref.identity()
	if mv.Identity != "" && identity != "" && mv.Identity != identity {
		return errStaleFill
	}
	if identity != "" {
		mv.Identity = identity
	}
	now := s.now()
	base, mode := d.rawDetails(a, now), d.rawMode(a, effort, now)
	for field, ptr := range values {
		isMode := field == "aa5" || field == "fc2"
		fields := mv.Values
		if isMode {
			if effort == "" || field == "fc2" && a.Harness != "codex" || !mode.missingField(field) {
				return errInvalidFill
			}
			fields = mv.Modes[effort]
		} else if !base.missingField(field) {
			return errInvalidFill
		}
		if ptr == nil {
			if _, ok := fields[field]; !ok {
				return errInvalidFill
			}
			delete(fields, field)
			if isMode && len(fields) == 0 {
				delete(mv.Modes, effort)
			}
			continue
		}
		if !validManualValue(field, *ptr) {
			return errInvalidFill
		}
		if fields == nil {
			fields = make(map[string]float64)
			if isMode {
				if mv.Modes == nil {
					mv.Modes = make(map[string]map[string]float64)
				}
				mv.Modes[effort] = fields
			} else {
				mv.Values = fields
			}
		}
		fields[field] = *ptr
	}
	if len(mv.Values) == 0 && len(mv.Modes) == 0 {
		delete(d.Manual, linkKey(a))
	} else {
		if d.Manual == nil {
			d.Manual = map[string]manualValues{}
		}
		d.Manual[linkKey(a)] = mv
	}
	return s.save(d)
}

func knownManualEffort(r Route, effort string, ref reference) bool {
	if r.Harness == "agy" {
		return r.fixedLevel(ref) == effort
	}
	return slices.Contains(r.Levels, effort)
}

func (db *Database) dropSupersededManual(now time.Time) {
	if db == nil || len(db.Manual) == 0 {
		return
	}
	// A different enabled provider can supply a score for a matching
	// release while this route is disabled. Retire that fallback too,
	// without adding the disabled provider to any source request.
	for key, mv := range db.Manual {
		h, id, ok := strings.Cut(key, "::")
		if !ok {
			delete(db.Manual, key)
			continue
		}
		r := Route{Harness: h, Model: id}
		identity := db.Refs[db.referenceKey(r)].identity()
		if mv.Identity != "" && identity != "" && mv.Identity != identity {
			delete(db.Manual, key)
			continue
		}
		if mv.Identity == "" && identity != "" {
			mv.Identity = identity
		}
		d := db.rawDetails(r, now)
		for field := range mv.Values {
			if !d.missingField(field) {
				delete(mv.Values, field)
			}
		}
		for effort, fields := range mv.Modes {
			m := db.rawMode(r, effort, now)
			for field := range fields {
				if !m.missingField(field) {
					delete(fields, field)
				}
			}
			if len(fields) == 0 {
				delete(mv.Modes, effort)
			}
		}
		if len(mv.Values) == 0 && len(mv.Modes) == 0 {
			delete(db.Manual, key)
		} else {
			db.Manual[key] = mv
		}
	}
}
