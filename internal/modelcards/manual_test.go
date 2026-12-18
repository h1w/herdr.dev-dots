package modelcards

import (
	"errors"
	"math"
	"testing"
	"time"
)

func TestManualFillOverlayAndConfirmationCleanup(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	s := localStore(t, &now, nil)
	r := Route{Harness: "codex", Model: "account/deployment-x", Levels: []string{"medium"}}
	d := newDatabase()
	d.Active = []Route{r}
	if err := s.save(d); err != nil {
		t.Fatal(err)
	}
	loaded, _ := s.Load()
	version := fillVersion(loaded, r)
	zero := 0.0
	if err := s.Fill(Route{Harness: r.Harness, Model: r.Model}, "", version, map[string]*float64{"code": &zero, "tools": &zero}); err != nil {
		t.Fatal(err)
	}
	d, _ = s.Load()
	got := d.details(r, now)
	if got.Base["code"] != "0" || got.Ref.Tools != "0" {
		t.Fatalf("manual projection %+v", got)
	}
	if d.Describe(r, "", "pool", now) == "" {
		t.Fatal("missing description")
	}
	if err := s.Fill(r, "", version, map[string]*float64{"agent": ptr(50)}); !errors.Is(err, errStaleFill) {
		t.Fatalf("stale version: %v", err)
	}
	// An automatic zero is still confirmed and permanently clears its fallback.
	d.Refs[r.key()] = reference{Checked: now, Canonical: "openai/deploy", Release: "2026-01-01", Tools: manualBool(false), JSON: manualBool(false)}
	d.Benchmarks["openai/deploy@2026-01-01"] = ratingEntry{Checked: now, Ratings: Ratings{Base: map[string]Score{"code": {Value: 0}}}}
	d.dropSupersededManual(now)
	if _, ok := d.Manual[linkKey(r)].Values["code"]; ok {
		t.Fatal("confirmed field retained")
	}
	if got := d.details(r, now).Base["code"]; got != "0" {
		t.Fatalf("automatic code value %q", got)
	}
}

func TestManualModeAndValidation(t *testing.T) {
	now := time.Now().UTC()
	s := localStore(t, &now, nil)
	r := Route{Harness: "codex", Model: "full/provider/id", Levels: []string{"medium"}}
	d := newDatabase()
	d.Active = []Route{r}
	_ = s.save(d)
	d, _ = s.Load()
	v := fillVersion(d, r)
	score := 0.0
	if err := s.Fill(r, "medium", v, map[string]*float64{"aa5": &score, "fc2": &score}); err != nil {
		t.Fatal(err)
	}
	d, _ = s.Load()
	m := d.Mode(r, "medium", now)
	if m.AA == nil || *m.AA != 0 || m.FC2 == nil || *m.FC2 != 0 || len(m.Manual) != 2 {
		t.Fatalf("mode %+v", m)
	}
	v = fillVersion(d, r)
	bad := math.NaN()
	if err := s.Fill(r, "medium", v, map[string]*float64{"aa5": &bad}); !errors.Is(err, errInvalidFill) {
		t.Fatalf("NaN accepted: %v", err)
	}
	if err := s.Fill(Route{Harness: "codex", Model: "other"}, "medium", v, map[string]*float64{"aa5": &score}); !errors.Is(err, errInactiveFill) {
		t.Fatalf("inactive route: %v", err)
	}
}

func TestManualIdentityVisibilityAndReleaseLifecycle(t *testing.T) {
	now := time.Now().UTC()
	r := Route{Harness: "opencode", Model: "vendor/full-model", Levels: []string{"high"}}
	d := newDatabase()
	d.Active = []Route{r}
	d.Manual[linkKey(r)] = manualValues{Values: map[string]float64{"code": 42}}
	if got := d.details(r, now).Base["code"]; got != "42" {
		t.Fatalf("unknown stable route fallback %q", got)
	}
	// An unresolved rolling alias cannot show manual data.
	rolling := Route{Harness: "codex", Model: "gpt-latest"}
	d.Active = []Route{rolling}
	d.Manual[linkKey(rolling)] = manualValues{Values: map[string]float64{"code": 42}}
	if got := d.details(rolling, now).Base["code"]; got != "?" {
		t.Fatalf("rolling fallback %q", got)
	}
	// A temporary missing reference keeps established data visible.
	d.Active = []Route{r}
	d.Manual[linkKey(r)] = manualValues{Identity: "vendor/model@2026-01-01", Values: map[string]float64{"code": 42}}
	if got := d.details(r, now).Base["code"]; got != "42" {
		t.Fatalf("missing reference hid fallback %q", got)
	}
	// A verified release switch removes only this route's old fallback.
	d.Refs[r.key()] = reference{Checked: now, Canonical: "vendor/model", Release: "2026-02-01"}
	d.dropSupersededManual(now)
	if _, ok := d.Manual[linkKey(r)]; ok {
		t.Fatal("old release fallback survived switch")
	}
	// Similar model IDs under another provider remain isolated.
	r2 := Route{Harness: "opencode", Model: "other/full-model"}
	d.Active = []Route{r2}
	d.Manual[linkKey(r2)] = manualValues{Values: map[string]float64{"code": 7}}
	if got := d.details(r2, now).Base["code"]; got != "7" {
		t.Fatalf("cross-provider fallback %q", got)
	}
}

func TestManualAGYFixedEffortAndClear(t *testing.T) {
	now := time.Now().UTC()
	s := localStore(t, &now, nil)
	r := Route{Harness: "agy", Model: "gpt-6-high", Levels: []string{"low", "high"}}
	d := newDatabase()
	d.Active = []Route{r}
	d.Refs[r.key()] = reference{Checked: now, Canonical: "openai/gpt-6", Release: "2026-01-01", Efforts: []string{"high"}}
	if err := s.save(d); err != nil {
		t.Fatal(err)
	}
	d, _ = s.Load()
	version := fillVersion(d, r)
	val := 55.0
	if err := s.Fill(r, "", version, map[string]*float64{"aa5": &val}); err != nil {
		t.Fatalf("fixed effort fill: %v", err)
	}
	d, _ = s.Load()
	if m := d.Mode(r, "", now); m.AA == nil || *m.AA != 55 {
		t.Fatalf("fixed effort mode %+v", m)
	}
	version = fillVersion(d, r)
	if err := s.Fill(r, "", version, map[string]*float64{"aa5": nil}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	d, _ = s.Load()
	if m := d.Mode(r, "", now); m.AA != nil {
		t.Fatalf("manual value remained after clear %+v", m)
	}
}

func manualBool(v bool) *bool { return &v }
func ptr(v float64) *float64  { return &v }
