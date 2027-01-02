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

func TestJevOversizedChoiceIncludesEveryEffort(t *testing.T) {
	catalog := OrchestratorCatalog{
		jevProfilePrompt:  "Prefer a matching role.",
		jevModelPrompt:    "Prefer the highest available effort for free models.",
		ModelsByHarness:   map[string][]OrchestratorModel{"agy": {{ID: "solo"}}},
		ProfilesByHarness: map[string][]OrchestratorProfile{"agy": {{ID: "agy/dev"}}, "codex": {{ID: "codex/dev"}}},
	}
	for i := range 130 {
		catalog.ModelsByHarness["codex"] = append(catalog.ModelsByHarness["codex"], OrchestratorModel{ID: fmt.Sprintf("m%03d", i), Free: true, ReasoningLevels: []string{"low", "high"}})
	}
	seen := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JevSystemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		response := JevSystemOneResponse{Answers: map[string]JevSystemOneAnswer{}}
		for name, q := range req.Questions {
			want := catalog.jevModelPrompt
			if name == "profile" {
				want = catalog.jevProfilePrompt
			}
			if !strings.HasSuffix(q.Instructions, want) {
				t.Errorf("missing guidance for %s", name)
			}
			keys := slices.Sorted(maps.Keys(q.Criteria))
			if len(keys) < 2 || len(keys) > 255 {
				t.Errorf("invalid number of choices %s: %d", name, len(keys))
				return
			}
			choice := keys[len(keys)-1]
			if name != "profile" {
				for _, key := range keys {
					seen[key] = true
					if strings.HasPrefix(key, "codex::") {
						flag := "0"
						if strings.HasSuffix(key, "@high") {
							flag = "1"
						}
						if !strings.HasSuffix(q.Criteria[key], " | highest="+flag) {
							t.Errorf("missing effort metadata for %s in %s", key, name)
						}
					}
				}
			}
			if name == "model" && !slices.Contains(keys, "agy::solo") {
				t.Error("a whole harness was discarded")
			}
			response.Answers[name] = JevSystemOneAnswer{Choice: choice, Confidence: 1}
			if strings.HasPrefix(name, "model_") {
				// An unrelated choice or out-of-range score cannot displace
				// the best validated alternative in this group.
				response.Answers[name] = JevSystemOneAnswer{Choice: "unknown", Probabilities: map[string]float64{
					"unknown": 1, keys[0]: 5, choice: 0.8,
				}}
			}
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer srv.Close()
	sel, err := selectWithJev(context.Background(), JevResolvedBackend{Endpoint: srv.URL, Model: "jev"}, "work", catalog)
	if err != nil || sel.Calls != 2 || sel.Profile != "codex/dev" || sel.Model != "m129" || sel.Effort != "low" || len(seen) != 261 {
		t.Fatalf("selection %+v err=%v seen=%d", sel, err, len(seen))
	}
}

func TestJevSelectionRejectsHallucinatedChoice(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JevSystemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(JevSystemOneResponse{Answers: map[string]JevSystemOneAnswer{
			"profile": {Choice: "made-up/profile", Confidence: .9},
			"model":   {Choice: "made-up::model", Confidence: .9},
		}})
	}))
	defer srv.Close()
	cat := OrchestratorCatalog{ModelsByHarness: map[string][]OrchestratorModel{"codex": {{ID: "m1"}, {ID: "m2"}}}, ProfilesByHarness: map[string][]OrchestratorProfile{"codex": {{ID: "codex/dev"}, {ID: "codex/review"}}}}
	_, err := selectWithJev(context.Background(), JevResolvedBackend{Provider: JevProviderTypesafe, Endpoint: srv.URL, Model: "jev", apiKey: "k"}, "task", cat)
	if err == nil {
		t.Fatal("expected hallucinated choices to be rejected")
	}
}

func TestJevSelectionSingletonSkipsRequest(t *testing.T) {
	cat := OrchestratorCatalog{ModelsByHarness: map[string][]OrchestratorModel{"codex": {{ID: "m1", ReasoningLevels: []string{"off"}}}}, ProfilesByHarness: map[string][]OrchestratorProfile{"codex": {{ID: "codex/dev"}}}}
	sel, err := selectWithJev(context.Background(), JevResolvedBackend{Provider: JevProviderTypesafe, Endpoint: "http://127.0.0.1:1", Model: "jev"}, "task", cat)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Calls != 0 || sel.Profile != "codex/dev" || sel.Model != "m1" || sel.Effort != "off" {
		t.Fatalf("unexpected singleton selection: %+v", sel)
	}
}

func TestJevRequestDeduplicatesRolesAndOmitsSingletonQuestions(t *testing.T) {
	cat := OrchestratorCatalog{ModelsByHarness: map[string][]OrchestratorModel{"agy": {{ID: "m1"}}, "codex": {{ID: "m2"}}}, ProfilesByHarness: map[string][]OrchestratorProfile{
		"agy":   {{ID: "agy/dev", SystemPrompt: " same   prompt ", Skills: []string{"s"}, MCPServers: []string{"m"}}},
		"codex": {{ID: "codex/dev", SystemPrompt: "same prompt", Skills: []string{"s"}, MCPServers: []string{"m"}}},
	}}
	req, _, _, err := buildJevSelectionRequest("task", cat)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Questions) != 2 {
		t.Fatalf("multi-choice request should have both questions: %#v", req.Questions)
	}
	if got := strings.Count(req.State, "prompt=same prompt"); got != 1 {
		t.Fatalf("expected one shared role definition, got %d: %s", got, req.State)
	}
	if strings.Contains(req.State, "m1") || strings.Contains(req.State, "m2") {
		t.Fatalf("state duplicated model entries: %s", req.State)
	}
	cat.ModelsByHarness = map[string][]OrchestratorModel{"agy": {{ID: "m1"}}}
	cat.ProfilesByHarness = map[string][]OrchestratorProfile{"agy": {{ID: "agy/dev"}}}
	req, _, _, err = buildJevSelectionRequest("task", cat)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Questions) != 0 {
		t.Fatalf("singleton options must not be sent: %#v", req.Questions)
	}
}

func TestJevRouterPromptIsolationAndWireQuestions(t *testing.T) {
	cat := OrchestratorCatalog{
		jevProfilePrompt:  "  prefer a backend role  ",
		jevModelPrompt:    "  choose fast for interactive tasks\nsecond line  ",
		ModelsByHarness:   map[string][]OrchestratorModel{"agy": {{ID: "a"}}, "codex": {{ID: "c"}}},
		ProfilesByHarness: map[string][]OrchestratorProfile{"agy": {{ID: "agy/dev"}}, "codex": {{ID: "codex/dev"}}},
	}
	req, _, _, err := buildJevSelectionRequest("task", cat)
	if err != nil {
		t.Fatal(err)
	}
	p, m := req.Questions["profile"].Instructions, req.Questions["model"].Instructions
	if !strings.Contains(p, "prefer a backend role") || strings.Contains(p, "choose fast") {
		t.Fatalf("profile prompt leaked: %q", p)
	}
	if !strings.HasSuffix(m, "choose fast for interactive tasks\nsecond line") ||
		strings.Contains(m, "prefer a backend role") || strings.Contains(m, jevLeastSufficientFallback) {
		t.Fatalf("model instructions incorrect: %q", m)
	}
	if strings.Contains(req.State, "choose fast") || strings.Contains(req.State, "prefer a backend") {
		t.Fatalf("prompt leaked to state: %s", req.State)
	}
	cat.jevProfilePrompt = ""
	req, _, _, _ = buildJevSelectionRequest("task", cat)
	if strings.Contains(req.Questions["profile"].Instructions, "prefer a backend") {
		t.Fatal("profile clear failed")
	}
	cat.jevModelPrompt = " \n  "
	req, _, _, _ = buildJevSelectionRequest("task", cat)
	if req.Questions["model"].Instructions != jevModelInstructionStem+" "+jevLeastSufficientFallback {
		t.Fatal("blank model prompt changed built-in wire")
	}
}

func TestJevRequestCollisionOptionsKeepIdentityAndExactEffortCard(t *testing.T) {
	cat := OrchestratorCatalog{ModelsByHarness: map[string][]OrchestratorModel{"codex": {
		{ID: "m@high", CardCriteria: map[string]string{"": "no-level-card"}},
		{ID: "m", ReasoningLevels: []string{"high"}, CardCriteria: map[string]string{"": "wrong-default-card"}},
	}}, ProfilesByHarness: map[string][]OrchestratorProfile{"codex": {{ID: "codex/dev"}}}}
	req, _, opts, err := buildJevSelectionRequest("task", cat)
	if err != nil {
		t.Fatal(err)
	}
	q := req.Questions["model"]
	if len(q.Criteria) != 2 {
		t.Fatalf("expected two colliding routes, got %#v", q.Criteria)
	}
	for key, choice := range opts {
		if !strings.HasPrefix(key, "option-") {
			t.Fatalf("collision key should be opaque, got %q", key)
		}
		label := q.Criteria[key]
		if !strings.Contains(label, "harness=codex") || !strings.Contains(label, "model=m") || !strings.Contains(label, "effort=") {
			t.Fatalf("opaque criterion lacks route identity: %q", label)
		}
		if choice.effort == "high" && strings.Contains(label, "wrong-default-card") {
			t.Fatalf("explicit effort inherited default card: %q", label)
		}
	}
}

func TestJevSingletonUsesActualEffortOptionAndCard(t *testing.T) {
	cat := OrchestratorCatalog{ModelsByHarness: map[string][]OrchestratorModel{"codex": {{ID: "only", ReasoningLevels: []string{"high"}, CardCriteria: map[string]string{"": "default", "high": "pool(paid ctx=272000)"}}}}, ProfilesByHarness: map[string][]OrchestratorProfile{"codex": {{ID: "codex/dev"}}}}
	criteria, _ := buildJevModelOptions(cat)
	if criteria["codex::only@high"] != "pool(paid ctx=272000)" {
		t.Fatalf("option criteria = %#v", criteria)
	}
	state := formatSanitizedCatalogForJev("task", profileDefinitions(cat), criteria)
	if !strings.Contains(state, "codex::only@high | pool(paid ctx=272000)") || strings.Contains(state, "default") {
		t.Fatalf("singleton state did not use real effort option: %s", state)
	}
}

func TestJevMismatchFailsWithoutPositivelyScoredCompatiblePair(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(JevSystemOneResponse{Answers: map[string]JevSystemOneAnswer{
			"profile": {Choice: "agy/dev", Confidence: .9, Probabilities: map[string]float64{"agy/dev": .9, "codex/dev": 0}},
			"model":   {Choice: "codex::m", Confidence: .9, Probabilities: map[string]float64{"codex::m": .9, "agy::m": 0}},
		}})
	}))
	defer srv.Close()
	cat := OrchestratorCatalog{ModelsByHarness: map[string][]OrchestratorModel{"agy": {{ID: "m"}}, "codex": {{ID: "m"}}}, ProfilesByHarness: map[string][]OrchestratorProfile{"agy": {{ID: "agy/dev"}}, "codex": {{ID: "codex/dev"}}}}
	_, err := selectWithJev(context.Background(), JevResolvedBackend{Provider: JevProviderTypesafe, Endpoint: srv.URL, Model: "jev", apiKey: "k"}, "task", cat)
	if err == nil || !strings.Contains(err.Error(), "coherent scored") {
		t.Fatalf("expected clear no-scored-pair failure, got %v", err)
	}
}

func TestJevFreeEffortAnnotations(t *testing.T) {
	// Free on one account, unknown on another for high. Only low is
	// unambiguously free. A paid max should never be flagged as free.
	mixed := OrchestratorModel{ID: "mixed", Free: true, ReasoningLevels: []string{"high", "low", "max"}}
	mixed.addFacts(ModelInfoSnap{IsFree: boolPtr(true)}, []string{"low", "high"})
	mixed.addFacts(ModelInfoSnap{}, []string{"high"})
	mixed.addFacts(ModelInfoSnap{IsFree: boolPtr(false)}, []string{"max"})

	cat := OrchestratorCatalog{
		jevProfilePrompt: "Choose an appropriate role.",
		jevModelPrompt:   "Use the highest available free effort.",
		ProfilesByHarness: map[string][]OrchestratorProfile{
			"codex": {{ID: "codex/dev"}}, "opencode": {{ID: "opencode/dev"}},
		},
		ModelsByHarness: map[string][]OrchestratorModel{
			"codex": {
				{ID: "m", Free: true, ReasoningLevels: []string{"xhigh", "max", "high"}},
				{ID: "default", Free: true},
				{ID: "unranked", Free: true, ReasoningLevels: []string{"high", "turbo"}},
				mixed,
			},
			"opencode": {
				{ID: "m", Free: true, ReasoningLevels: []string{"xhigh", "high"}},
				{ID: "one", Free: true, ReasoningLevels: []string{"high"}},
			},
		},
	}
	want := map[string]string{
		"codex::m@high": "0", "codex::m@xhigh": "0", "codex::m@max": "1",
		"opencode::m@high": "0", "opencode::m@xhigh": "1", "opencode::one@high": "1",
		"codex::default": "", "codex::unranked@high": "", "codex::unranked@turbo": "",
		"codex::mixed@low": "1", "codex::mixed@high": "", "codex::mixed@max": "",
	}
	req, _, _, err := buildJevSelectionRequest("task", cat)
	if err != nil {
		t.Fatal(err)
	}
	q := req.Questions["model"]
	if !strings.HasSuffix(q.Instructions, jevHighestEffortNote+"\n\n"+cat.jevModelPrompt) ||
		strings.Contains(req.Questions["profile"].Instructions, "highest=") || strings.Contains(req.State, "highest=") {
		t.Errorf("effort guidance should be confined to the model question: %+v", req)
	}
	cat.jevModelPrompt = "  "
	plain, _, _, err := buildJevSelectionRequest("task", cat)
	if err != nil {
		t.Fatal(err)
	}
	original := plain.Questions["model"].Criteria
	if len(q.Criteria) != len(want) || len(original) != len(want) {
		t.Fatalf("changed number of choices: %d / %d", len(q.Criteria), len(original))
	}
	for key, flag := range want {
		card := original[key]
		if card == "" || strings.Contains(card, "highest=") {
			t.Fatalf("blank prompt changed %q: %q", key, card)
		}
		if flag != "" {
			card += " | highest=" + flag
		}
		if q.Criteria[key] != card {
			t.Errorf("%s = %q, want %q", key, q.Criteria[key], card)
		}
	}
	cat.jevModelPrompt = "Choose fast."
	paid := OrchestratorModel{ID: "paid", ReasoningLevels: []string{"low", "high"}}
	paid.addFacts(ModelInfoSnap{IsFree: boolPtr(false)}, paid.ReasoningLevels)
	cat.ModelsByHarness = map[string][]OrchestratorModel{"codex": {paid}}
	req, _, _, err = buildJevSelectionRequest("task", cat)
	if err != nil {
		t.Fatal(err)
	}
	if q := req.Questions["model"]; len(q.Criteria) != 2 || strings.Contains(q.Instructions, "highest=") {
		t.Fatalf("unexpected paid guidance: %+v", q)
	}
}

func TestJevLowerFreeEffortStillSelectable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JevSystemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		q := req.Questions["model"]
		const lowKey = "codex::m@low"
		if len(q.Criteria) != 2 || !strings.HasSuffix(q.Criteria["codex::m@high"], " | highest=1") {
			t.Errorf("did not offer both levels: %#v", q.Criteria)
		}
		if !strings.Contains(q.Criteria[lowKey], "highest=0") {
			t.Errorf("lower option missing highest=0: %s", q.Criteria[lowKey])
		}
		_ = json.NewEncoder(w).Encode(JevSystemOneResponse{Answers: map[string]JevSystemOneAnswer{
			"model": {Choice: lowKey, Confidence: 1},
		}})
	}))
	defer srv.Close()

	cat := OrchestratorCatalog{
		jevModelPrompt: "Prefer the highest available effort for free models.",
		ModelsByHarness: map[string][]OrchestratorModel{
			"codex": {{
				ID:              "m",
				ReasoningLevels: []string{"low", "high"},
				localFacts: map[string]cardFacts{
					"low":  {tier: "free"},
					"high": {tier: "free"},
				},
			}},
		},
		ProfilesByHarness: map[string][]OrchestratorProfile{
			"codex": {{ID: "codex/dev"}},
		},
	}
	sel, err := selectWithJev(context.Background(), JevResolvedBackend{Endpoint: srv.URL, Model: "jev"}, "task", cat)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Effort != "low" {
		t.Fatalf("lower effort was not retained/selectable: %+v", sel)
	}
}

func TestJevShortlistPrunesEliminatedProfiles(t *testing.T) {
	criteria := map[string]string{}
	profiles := map[string]string{}
	for i := range 300 {
		id := fmt.Sprintf("codex/p%03d", i)
		criteria[id] = "role " + id
		profiles[id] = criteria[id]
	}
	req := JevSystemOneRequest{Questions: map[string]JevSystemOneQuestion{
		"profile": {Type: "choice", Criteria: criteria},
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JevSystemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		response := JevSystemOneResponse{Answers: map[string]JevSystemOneAnswer{}}
		for name, q := range req.Questions {
			keys := slices.Sorted(maps.Keys(q.Criteria))
			if len(keys) == 0 || len(keys) > 255 {
				t.Errorf("invalid shortlist group %s: %d", name, len(keys))
				return
			}
			response.Answers[name] = JevSystemOneAnswer{Choice: keys[len(keys)-1], Confidence: 1}
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer srv.Close()
	opts := map[string]jevChoiceOption{}
	calls, err := shortlistJevOptions(context.Background(), JevResolvedBackend{Endpoint: srv.URL, Model: "jev"}, req, opts, profiles)
	if err != nil || calls == 0 {
		t.Fatalf("shortlist calls=%d err=%v", calls, err)
	}
	if len(profiles) == 0 || len(profiles) >= 300 || len(profiles) != len(req.Questions["profile"].Criteria) {
		t.Fatalf("profiles were not pruned with shortlist criteria: profiles=%d criteria=%d", len(profiles), len(req.Questions["profile"].Criteria))
	}
	for id := range profiles {
		if _, ok := req.Questions["profile"].Criteria[id]; !ok {
			t.Fatalf("eliminated profile %q survived shortlist", id)
		}
	}
}
