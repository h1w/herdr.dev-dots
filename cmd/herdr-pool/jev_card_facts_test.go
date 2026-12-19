package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestJevTierRequiresLocalEvidence(t *testing.T) {
	zero, price := 0.0, 0.3
	for _, tt := range []struct {
		name string
		snap ModelInfoSnap
		want string
	}{
		{"no rates", ModelInfoSnap{ID: "custom-example/model-free"}, "?"},
		{"partial zero", ModelInfoSnap{InputPricePer1M: &zero}, "?"},
		{"known positive", ModelInfoSnap{OutputPricePer1M: &price}, "paid"},
		{"both zero", ModelInfoSnap{InputPricePer1M: &zero, OutputPricePer1M: &zero}, "free"},
		{"explicit free", ModelInfoSnap{IsFree: boolPtr(true)}, "free"},
		{"explicit paid", ModelInfoSnap{IsFree: boolPtr(false)}, "paid"},
	} {
		var model OrchestratorModel
		model.addFacts(tt.snap, nil)
		if got := model.localFacts[""].tier; got != tt.want {
			t.Errorf("%s: tier %q, want %q", tt.name, got, tt.want)
		}
	}
	var mixed OrchestratorModel
	mixed.addFacts(ModelInfoSnap{IsFree: boolPtr(true)}, []string{"high", "low"})
	mixed.addFacts(ModelInfoSnap{}, []string{"high"})
	if mixed.localFacts["high"].tier != "?" || mixed.localFacts["low"].tier != "free" {
		t.Fatalf("tier leaked between effort levels: %+v", mixed.localFacts)
	}
}

func TestJevReserveByEligibleAccountAndEffort(t *testing.T) {
	group := func(n int) *QuotaGroupSnap {
		return &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 82},
			Weekly: &QuotaBucketSnap{RemainingPercent: n, ResetTime: "private-reset"}}
	}
	st := PoolStatus{Profiles: []ProfileInfo{{ID: "agy/dev", Harness: "agy", Name: "dev"}}}
	policy := ResolvedSpacePolicy{JevAutoSelect: true, KeepFreeModelAccounts: true, MinQuotaPct: 2,
		AllowedProfiles: []string{"agy/dev"}, AllowedAccounts: []string{"first-private", "second-private"},
		EffectiveDisabledEfforts: map[string]map[string][]string{
			"second-private": {"gemini-test": {"high"}},
		},
	}
	snaps := make(map[string]AccountQuotaSnap)
	for i, id := range policy.AllowedAccounts {
		st.Accounts = append(st.Accounts, AccountStatus{ID: id, Harness: "agy", Active: true})
		snaps[id] = AccountQuotaSnap{AccountID: id, Harness: "agy", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: group(70), Gemini: group(9 + i), ThirdParty: group(7)},
			Models: []ModelInfoSnap{
				{ID: "gemini-test", IsFree: boolPtr(false), ReasoningLevels: []string{"high", "low"}},
				{ID: "gemini-free", IsFree: boolPtr(true)},
				{ID: "claude-test", IsFree: boolPtr(false)},
			},
		}
	}
	p := Paths{DataDir: t.TempDir()}
	check := func(excluded map[string]bool, want map[string]bool, alert bool) {
		t.Helper()
		cat := buildOrchestratorCatalog(Registry{}, st, snaps, policy, "", "", excluded, nil)
		attachModelCards(p, cat)
		req, _, _, err := buildJevSelectionRequest("A small fix", cat)
		if err != nil {
			t.Fatal(err)
		}
		model := req.Questions["model"]
		if strings.Contains(model.Instructions, "QUOTA ALERT") != alert {
			t.Errorf("incorrect quota guidance for %v: %s", want, model.Instructions)
		}
		options := model.Criteria
		if len(options) != len(want) {
			t.Fatalf("unexpected options: %v", options)
		}
		for key, low := range want {
			value, ok := options["agy::"+key]
			if !ok || strings.Contains(value, "reserve=low") != low {
				t.Errorf("%s low=%t: %q", key, low, value)
			}
		}
		data, _ := json.Marshal(req)
		if strings.Contains(string(data), "private") || strings.Contains(string(data), "remaining_percent") {
			t.Errorf("raw quota or account sent to JEV: %s", data)
		}
	}
	check(nil, map[string]bool{"gemini-test@high": true, "gemini-test@low": false, "gemini-free": false, "claude-test": true}, false)
	check(map[string]bool{"second-private": true}, map[string]bool{"gemini-test@high": true, "gemini-test@low": true, "gemini-free": false, "claude-test": true}, true)
	policy.MinQuotaPct = 9
	check(nil, map[string]bool{"gemini-test@low": false, "gemini-free": false}, false)
}

func TestJevReserveNeverInferredFromUnknownBalance(t *testing.T) {
	p, st, snaps, policy := cardFixture(t)
	for _, snap := range snaps {
		for i := range snap.Models {
			snap.Models[i].IsFree = boolPtr(false)
		}
	}
	cat := buildOrchestratorCatalog(Registry{}, st, snaps, policy, "", "", nil, nil)
	attachModelCards(p, cat)
	criteria, _ := buildJevModelOptions(cat)
	if len(criteria) == 0 {
		t.Fatal("missing eligible API choices")
	}
	for key, card := range criteria {
		if strings.Contains(card, "reserve=") {
			t.Errorf("unmetered %s: %s", key, card)
		}
	}
}
