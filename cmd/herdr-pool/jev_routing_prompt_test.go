package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// Two candidates with deliberately opposite strengths: one huge-context free
// model with weak scores and one strong model with a known low paid reserve.
func jevPromptTestCatalog() OrchestratorCatalog {
	return OrchestratorCatalog{
		ModelsByHarness: map[string][]OrchestratorModel{
			"codex": {
				{
					ID:              "candidate-huge",
					Free:            true,
					ReasoningLevels: []string{"low", "high"},
					CardCriteria: map[string]string{
						"low":  "pool(free ctx=1000000 out=64000 image=1) | ref(tools=1 json=1) | base(code=40 agent=40 reason=40 follow=40) | mode(aa5=40 fc2=40%)",
						"high": "pool(free ctx=1000000 out=64000 image=1) | ref(tools=1 json=1) | base(code=40 agent=40 reason=40 follow=40) | mode(aa5=40 fc2=40%)",
					},
				},
				{
					ID:              "candidate-sharp",
					ReasoningLevels: []string{"high"},
					CardCriteria: map[string]string{
						"high": "pool(paid ctx=200000 out=32000 image=1 reserve=low) | ref(tools=1 json=1) | base(code=80 agent=80 reason=80 follow=80) | mode(aa5=80 fc2=80%) | manual(aa5)",
					},
				},
			},
		},
		ProfilesByHarness: map[string][]OrchestratorProfile{
			"codex": {{ID: "codex/developer"}},
		},
	}
}

func TestJevTaskQualityAndCapacityInstructions(t *testing.T) {
	const preference = "Prefer a faster model when quality is similar."
	for _, custom := range []string{"", preference} {
		cat := jevPromptTestCatalog()
		cat.jevModelPrompt = custom
		req, _, opts, err := buildJevSelectionRequest("Review a small diff", cat)
		if err != nil {
			t.Fatal(err)
		}
		q := req.Questions["model"]
		for _, want := range []string{
			"explicit user requirements first", "ignore unused capacity", "code first",
			"code and reason", "compare agent", "reason and aa5", "compare follow",
			"measured effort", "manual scores", "Choose paid", "free model when clearly better", "reserve=low",
		} {
			if !strings.Contains(q.Instructions, want) {
				t.Errorf("missing %q in model instructions", want)
			}
		}
		for _, want := range []string{
			"Models.dev", "BenchLM", "Artificial Analysis", "FrontierCode", "Higher is better",
			"0 is a real score", "~ = estimated", "* = sensitive", "manual(...)", "under 10%",
		} {
			if !strings.Contains(req.State, want) {
				t.Errorf("missing %q in the catalog legend", want)
			}
		}
		if !strings.HasSuffix(q.Instructions, custom) || strings.Contains(req.State, preference) {
			t.Error("custom model preferences must appear only at the end of model instructions")
		}
		if strings.Contains(q.Instructions, "candidate-") {
			t.Error("ranking instructions must not name candidates")
		}
		const measured = "codex::candidate-sharp@high"
		card := q.Criteria[measured]
		if len(opts) != 3 || !strings.Contains(card, "aa5=80") || !strings.Contains(card, "manual(aa5)") ||
			!strings.Contains(card, "reserve=low") {
			t.Fatalf("options or evidence lost: %v", q.Criteria)
		}
	}
}

func TestJevComparisonUsesOnlyKnownEligibleMeasurements(t *testing.T) {
	makeOption := func(tier string, low bool, scores map[string]float64) jevChoiceOption {
		return jevChoiceOption{effort: "high", model: OrchestratorModel{
			localFacts: map[string]cardFacts{
				"high": {tier: tier, lowReserve: low, scores: scores},
				"low":  {tier: tier, scores: map[string]float64{"code": 99, "reason": 99}},
			},
		}}
	}
	opts := map[string]jevChoiceOption{
		"paid": makeOption("paid", false, map[string]float64{"code": 85, "agent": 75, "reason": 70, "follow": 80, "aa5": 31}),
		"free": makeOption("free", false, map[string]float64{"code": 73, "agent": 78, "reason": 90, "follow": 0, "fc2": 66}),
		"low":  makeOption("paid", true, map[string]float64{"code": 100}),
		"?":    makeOption("?", false, map[string]float64{"follow": 89}),
	}
	summary := jevModelComparison(opts)
	for _, field := range []string{
		"code paid=85 free=73 (paid leads)", "agent paid=75 free=78 (near tie, prefer paid)",
		"reason paid=70 free=90 (free leads)", "follow paid=80 free=0 (highest score 89 has unknown pricing)",
	} {
		if !strings.Contains(summary, field) {
			t.Errorf("missing %q in %q", field, summary)
		}
	}
	if strings.Contains(summary, "aa5") || strings.Contains(summary, "fc2") {
		t.Fatalf("compared unrelated effort scores: %s", summary)
	}
	delete(opts, "paid")
	if got := jevModelComparison(opts); got != "" {
		t.Fatalf("unknown tier counted as low on quota: %s", got)
	}
	delete(opts, "?")
	if !strings.Contains(jevModelComparison(opts), "QUOTA ALERT") {
		t.Fatal("missing low quota instruction for a free alternative")
	}
	delete(opts, "free")
	if got := jevModelComparison(opts); got != "" {
		t.Fatalf("asked for a free alternative when none is available: %s", got)
	}
}

func TestJevShortlistKeepsRankingAndReserveFacts(t *testing.T) {
	var models []OrchestratorModel
	for i := range 260 {
		card := fmt.Sprintf("pool(free ctx=%d out=32000 image=1) | base(code=50 agent=50 reason=50 follow=50)", 100000+i)
		if i == 0 {
			card = "pool(paid ctx=200000 out=32000 image=1 reserve=low) | base(code=90 agent=90 reason=90 follow=90)"
		}
		models = append(models, OrchestratorModel{
			ID:              fmt.Sprintf("m%03d", i),
			Free:            i != 0,
			ReasoningLevels: []string{"high"},
			CardCriteria:    map[string]string{"high": card},
		})
		models[i].addRouteFacts(ModelInfoSnap{IsFree: boolPtr(i != 0)}, []string{"high"}, i == 0)
	}
	cat := OrchestratorCatalog{
		ModelsByHarness:   map[string][]OrchestratorModel{"codex": models},
		ProfilesByHarness: map[string][]OrchestratorProfile{"codex": {{ID: "codex/dev"}}},
	}
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var req JevSystemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		answers := map[string]JevSystemOneAnswer{}
		for name, q := range req.Questions {
			if !strings.Contains(q.Instructions, jevModelInstructionStem) || !strings.Contains(q.Instructions, "QUOTA ALERT") {
				t.Errorf("shortlist %s lost model instructions", name)
			}
			if name == "model_001" {
				found := false
				for _, card := range q.Criteria {
					found = found || strings.Contains(card, "reserve=low")
				}
				if !found {
					t.Error("reserve=low card was dropped from the first shortlist group")
				}
			}
			keys := slices.Sorted(maps.Keys(q.Criteria))
			answers[name] = JevSystemOneAnswer{Choice: keys[0], Confidence: 1}
		}
		_ = json.NewEncoder(w).Encode(JevSystemOneResponse{Answers: answers})
	}))
	defer srv.Close()

	sel, err := selectWithJev(context.Background(), JevResolvedBackend{Endpoint: srv.URL, Model: "jev"}, "work", cat)
	if err != nil {
		t.Fatal(err)
	}
	if requests != 2 || sel.Model != "m000" || sel.Effort != "high" {
		t.Fatalf("selection %+v after %d requests", sel, requests)
	}
}

func TestJevHighestMarkerDoesNotGateFreeDefaultOrUnrankedOptions(t *testing.T) {
	cat := OrchestratorCatalog{
		jevModelPrompt: "Prefer free capacity.",
		ModelsByHarness: map[string][]OrchestratorModel{"codex": {
			{ID: "free-default", Free: true},
			{ID: "free-unranked", Free: true, ReasoningLevels: []string{"high", "turbo"}},
			{ID: "free-ranked", Free: true, ReasoningLevels: []string{"low", "high"}},
		}},
		ProfilesByHarness: map[string][]OrchestratorProfile{"codex": {{ID: "codex/dev"}}},
	}
	req, _, opts, err := buildJevSelectionRequest("task", cat)
	if err != nil {
		t.Fatal(err)
	}
	q := req.Questions["model"]
	if !strings.Contains(q.Instructions, jevHighestEffortNote) {
		t.Fatalf("highest note missing:\n%s", q.Instructions)
	}
	for _, key := range []string{"codex::free-default", "codex::free-unranked@high", "codex::free-unranked@turbo"} {
		if _, ok := opts[key]; !ok {
			t.Fatalf("free option %s was removed", key)
		}
		if strings.Contains(q.Criteria[key], "highest=") {
			t.Errorf("default or unranked free option %s got a highest marker: %s", key, q.Criteria[key])
		}
	}
	if !strings.Contains(q.Criteria["codex::free-ranked@high"], "highest=1") {
		t.Errorf("ranked free option lost its marker: %s", q.Criteria["codex::free-ranked@high"])
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(JevSystemOneResponse{Answers: map[string]JevSystemOneAnswer{
			"model": {Choice: "codex::free-default", Confidence: 1},
		}})
	}))
	defer srv.Close()
	sel, err := selectWithJev(context.Background(), JevResolvedBackend{Endpoint: srv.URL, Model: "jev"}, "task", cat)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Model != "free-default" || sel.Effort != "" {
		t.Fatalf("free default option was not selectable: %+v", sel)
	}
}
