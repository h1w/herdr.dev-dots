package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestCommandCodeCatalog(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/provider/v1/models" || r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
			t.Errorf("unexpected catalog request %s %s or leaked credential", r.Method, r.URL)
			w.WriteHeader(400)
			return
		}
		switch r.URL.Query().Get("view") {
		case "client":
			w.Write([]byte(`{"roles":{"default":"vendor/GLM-Test:free"},"data":[
			{"id":"private","hidden":true},{"id":"not-in-api"},{"id":"unroutable"},{"id":"bad#high"},
			{"id":"claude","minimumPlan":"individual-pro","inputModalities":["text","image"],"maxOutputTokens":8192,"pricing":{"inputCost":2.5,"outputCost":5}},
			{"id":"vendor/GLM-Test:free","minimumPlan":"individual-go","reasoningEfforts":["off","low","high","high","unknown","max"],"pricing":{"inputCost":0,"outputCost":0}}
			]}`))
		default:
			w.Write([]byte(`{"data":[
			{"id":"private","supported_endpoints":["/messages"]},
			{"id":"vendor/GLM-Test:free","name":"GLM Test","context_length":128000,"supported_endpoints":["/chat/completions","/responses"]},
			{"id":"vendor/GLM-Test:free","supported_endpoints":["/messages"]},
			{"id":"claude","supported_endpoints":["/messages"]},
			{"id":"unroutable","supported_endpoints":["/other"]},
			{"id":"bad#high","supported_endpoints":["/chat/completions"]}
			]}`))
		}
	}))
	defer server.Close()
	d := NewCommandCodeDriver(SlotConfig{Harness: "opencode", AuthProvider: "commandcode"}, time.Second)
	d.apiBase = server.URL
	models, err := d.FetchModels(context.Background())
	if err != nil || len(models) != 2 {
		t.Fatalf("models = %+v, error %v", models, err)
	}
	first := models[0]
	if first.ID != "commandcode/vendor/GLM-Test:free" || !first.IsDefault || first.ContextWindow != 128000 ||
		first.IsFree == nil || !*first.IsFree || !slices.Equal(first.ReasoningLevels, []string{"off", "low", "high", "max"}) {
		t.Fatalf("first model = %+v", first)
	}
	second := models[1]
	if second.ID != "commandcode/claude" || second.IsFree == nil || *second.IsFree || len(second.ReasoningLevels) != 0 ||
		!slices.Equal(second.SupportedEndpoints, []string{"/messages"}) ||
		!slices.Contains(second.InputModalities, "image") || second.MaxOutputTokens != 8192 {
		t.Fatalf("second model = %+v", second)
	}
	mon := &SlotMonitor{models: models}
	for _, tt := range []struct {
		plan  string
		extra bool
		count int
	}{
		{"individual-goat", false, 1}, {"individual-pro", false, 2},
		{"individual-goat", true, 2}, {"individual-go", true, 0}, {"", true, 2},
	} {
		snap := UsageSnapshot{Provider: "commandcode", PlanType: tt.plan, commandCodeExtraCredits: tt.extra}
		mon.attachModelsLocked(&snap)
		if len(snap.Models) != tt.count || len(mon.models) != 2 {
			t.Errorf("plan %q, extra credits %v: got %d models, want %d", tt.plan, tt.extra, len(snap.Models), tt.count)
		}
	}
	server.Close()
	mon.driver = d
	if err := mon.maybeRefreshModels(context.Background(), true); err == nil || len(mon.models) != 2 {
		t.Fatalf("expected the last known catalog to survive a transient outage, got %v", err)
	}
}
