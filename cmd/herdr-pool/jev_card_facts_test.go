package main

import "testing"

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
