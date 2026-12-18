package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCardFillStrictFlatPatch(t *testing.T) {
	for _, raw := range []string{"", "{}", "[]", "null", `{"code":1,"code":0}`, `{"code":1,"\u0063ode":0}`, `{"code":1} []`, `{"x":true}`, `{"code":"85.5"}`, `{"x":1e309}`, `{"x":[] }`, `{"x":1,}`, `{"":1}`, strings.Repeat(" ", 1025) + `{"code":1}`} {
		if _, err := decodeCardPatch(raw); err == nil {
			t.Errorf("accepted %.64q", raw)
		}
	}
	values, err := decodeCardPatch(`{"tools":0,"code":85.5,"aa5":null}`)
	if err != nil || len(values) != 3 || values["aa5"] != nil || *values["tools"] != 0 || *values["code"] != 85.5 {
		t.Fatal(values, err)
	}
}

func TestCardFillScopeAndJEVProjection(t *testing.T) {
	p, st, snaps, policy := cardFixture(t)
	store := cardStore(p)
	reg := defaultRegistry()
	now := time.Now().UTC()
	seed, err := json.Marshal(map[string]any{
		"version": 1, "active": enabledCardRoutes(st, snaps),
		"references": map[string]any{cardModelID: map[string]any{"checked": now, "hash": "h", "canonical": "vendor/model", "release": "2026-01-01", "tools": false}},
		"benchlm":    map[string]any{"vendor/model@2026-01-01": map[string]any{"checked": now, "base": map[string]any{"code": map[string]any{"value": 0}}}},
		"aa":         map[string]any{}, "sources": map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(store.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(store.Dir, "cards.json")
	if err = os.WriteFile(file, seed, 0600); err != nil {
		t.Fatal(err)
	}
	view := func(account string) cardView {
		t.Helper()
		v, err := inspectModelCard(p, reg, st, snaps, policy, "opencode", cardModelID, account, "space")
		if err != nil || !v.Enabled || v.FillVersion == "" {
			t.Fatalf("editable view %+v err %v", v, err)
		}
		return v
	}
	v := view("one")
	if v.Ref.Tools != "0" || v.Base["code"] != "0" {
		t.Fatalf("bad fixture %+v", v)
	}
	for _, patch := range []string{`{"agent":95,"tools":1}`, `{"code":0}`, `{"code":null}`, `{"agent":101}`, `{"id":7}`, `{"mix":0}`, `{"note":5}`, `{"ctx":4}`, `{"image":1}`, `{"fc2":12}`, `{"aa5":null}`} {
		if err := applyCardFill(store, v, "low", v.FillVersion, patch); err == nil {
			t.Errorf("accepted %s", patch)
		}
	}
	// Account two allows high, account one does not. The union alone is insufficient.
	if err := applyCardFill(store, v, "high", v.FillVersion, `{"aa5":55}`); err == nil {
		t.Fatal("other account's effort editable")
	}
	disabled := v
	disabled.Enabled = false
	if err := applyCardFill(store, disabled, "low", v.FillVersion, `{"reason":43}`); err == nil {
		t.Fatal("disabled route editable")
	}
	if current, err := os.ReadFile(file); err != nil || string(current) != string(seed) {
		t.Fatal("failed patch changed the file", err)
	}
	if err := applyCardFill(store, v, "low", v.FillVersion, `{"reason":71.2,"json":0,"aa5":0}`); err != nil {
		t.Fatal(err)
	}
	if err := applyCardFill(store, v, "low", v.FillVersion, `{"agent":9}`); err == nil {
		t.Fatal("second outdated editor was allowed")
	}
	updated := view("one")
	if updated.FillVersion == v.FillVersion || updated.Ref.JSON != "0" || updated.Base["reason"] != "71.2" || !slices.Equal(updated.Manual, []string{"json", "reason"}) {
		t.Fatalf("effective %+v", updated)
	}
	for _, src := range updated.Sources {
		if src.Status == "full" {
			t.Fatalf("manual falsely reported as source data %+v", src)
		}
	}
	catalog := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	attachModelCards(p, catalog)
	req, _, _, err := buildJevSelectionRequest("AAAABBBB", catalog)
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range updated.Options {
		text := req.Questions["model"].Criteria[opt.Key]
		if opt.Criterion != text || !strings.Contains(text, "reason=71.2") || !strings.Contains(text, "tools=0 json=0") || !strings.Contains(text, "manual(") {
			t.Errorf("view mismatch %s %s", opt.Key, text)
		}
		low := opt.Effort == "low"
		if low != (opt.AA != nil && *opt.AA == 0) || low != slices.Contains(opt.Manual, "aa5") || low != strings.Contains(text, "aa5=0") {
			t.Errorf("bad manual effort %s", text)
		}
	}
	raw, _ := json.Marshal(req)
	if !strings.Contains(req.State, "unverified") || strings.Contains(string(raw), "DO_NOT_SEND_THIS") || strings.Contains(string(raw), updated.FillVersion) {
		t.Fatal("JEV missing provenance, or private metadata leaked")
	}
	if err := applyCardFill(store, updated, "low", updated.FillVersion, `{"reason":null,"aa5":null,"json":null}`); err != nil {
		t.Fatal(err)
	}
	reset := view("one")
	if reset.Base["reason"] != "?" || reset.Ref.JSON != "?" || len(reset.Manual) > 0 {
		t.Fatalf("clear failed %+v", reset)
	}
}
