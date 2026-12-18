package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type sandbaseRoundTrip func(*http.Request) (*http.Response, error)

func (f sandbaseRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const sandbaseFixture = `{"id":"uuid-1","name":"deepseek/deepseek-v4.1-flash-1214","enabled":true,"capability_tags":["chat","vision"],"unified_schema":{"properties":{"max_tokens":{"type":"integer","maximum":384000}}},"model_card":{"prompt_token_price":"0.3","completion_token_price":"1.2","free_quota_eligible":false,"readme":"- Context window: 1,048,576 tokens."}}`
const sandbaseFreeFixture = `{"id":"uuid-1","name":"vendor/model:free","enabled":true,"capability_tags":["chat","vision"],"unified_schema":{"properties":{"max_tokens":{"type":"integer","maximum":384000}}},"model_card":{"prompt_token_price":"0","completion_token_price":"0","free_quota_eligible":false,"price_formula":"usage.prompt_tokens * 0 / 1000000 + usage.completion_tokens * 0 / 1000000","reasoning_price":null,"base_price":null,"markup_ratio":null,"readme":"- Context window: 1,048,576 tokens."}}`

const sandbaseFreeEmptyReadmeFixture = `{"id":"uuid-1","name":"vendor/model:free","enabled":true,"capability_tags":["chat"],"unified_schema":{"properties":{}},"model_card":{"prompt_token_price":"0","completion_token_price":"0","free_quota_eligible":false,"price_formula":"usage.prompt_tokens * 0 / 1000000 + usage.completion_tokens * 0 / 1000000","reasoning_price":null,"base_price":null,"markup_ratio":null,"readme":""}}`

const sandbasePublicModelsFixture = `{"code":0,"message":"ok","data":[{"name":"vendor/model:free","type":"llm","id":"uuid-1","enabled":true,"context_length":1048576}]}`

func TestSandbaseSelectedDetailsAndLiteralSlashPath(t *testing.T) {
	provider := apiKeyProvider{ID: "generated-id", BaseURL: sandbaseOfficialBaseURL, OpenCode: true}
	modelID := provider.ID + "/deepseek/deepseek-v4.1-flash-1214"
	requests := 0
	client := &http.Client{Transport: sandbaseRoundTrip(func(req *http.Request) (*http.Response, error) {
		requests++
		if got, want := req.URL.EscapedPath(), "/v1/models/deepseek/deepseek-v4.1-flash-1214"; got != want {
			t.Fatalf("escaped path=%q want %q", got, want)
		}
		if req.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("credential missing")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(sandbaseFixture)), Header: make(http.Header), Request: req}, nil
	})}
	models := []ModelInfoSnap{{ID: modelID}}
	enrichSandbaseModels(context.Background(), client, "fixture", provider, []string{modelID, provider.ID + "/absent"}, models)
	if requests != 1 || models[0].MaxOutputTokens != 384000 || models[0].ContextWindow != 1048576 || !containsImage(models[0].InputModalities) || models[0].IsFree == nil || *models[0].IsFree {
		t.Fatalf("requests=%d model=%+v", requests, models[0])
	}
}

func TestSandbaseConfirmedFreePricesEnrichFreeAndJEVTier(t *testing.T) {
	provider := apiKeyProvider{ID: "generated", BaseURL: sandbaseOfficialBaseURL, OpenCode: true}
	modelID := provider.ID + "/vendor/model:free"
	body := sandbaseFreeFixture
	client := &http.Client{Transport: sandbaseRoundTrip(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}, nil
	})}
	models := []ModelInfoSnap{{ID: modelID, Name: "preserved"}}
	enrichSandbaseModels(context.Background(), client, "fixture", provider, []string{modelID}, models)
	if models[0].IsFree == nil || !*models[0].IsFree || models[0].Name != "preserved" {
		t.Fatalf("model=%+v", models[0])
	}
	var card OrchestratorModel
	card.addFacts(models[0], nil)
	if got := card.localFacts[""]; got.tier != "free" {
		t.Fatalf("JEV tier=%q", got.tier)
	}
}

func TestSandbaseFreeRequiresExplicitUnconflictedZeroPrices(t *testing.T) {
	base := sandbaseFreeFixture
	tests := []struct {
		name, body, id string
		wantFree       bool
	}{
		{"confirmed", base, "vendor/model:free", true},
		{"missing price", strings.Replace(base, `"completion_token_price":"0",`, "", 1), "vendor/model:free", false},
		{"tiny nonzero", strings.Replace(base, `"prompt_token_price":"0",`, `"prompt_token_price":"0.0000000000000000000000000000000000000001",`, 1), "vendor/model:free", false},
		{"reasoning charge", strings.Replace(base, `"reasoning_price":null`, `"reasoning_price":"0.1"`, 1), "vendor/model:free", false},
		{"base price", strings.Replace(base, `"base_price":null`, `"base_price":"0.1"`, 1), "vendor/model:free", false},
		{"markup", strings.Replace(base, `"markup_ratio":null`, `"markup_ratio":"1.1"`, 1), "vendor/model:free", false},
		{"formula conflict", strings.Replace(base, `prompt_tokens * 0`, `prompt_tokens * 1`, 1), "vendor/model:free", false},
		{"nonfree id", strings.Replace(base, "vendor/model:free", "vendor/model", 1), "vendor/model", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: sandbaseRoundTrip(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body)), Header: make(http.Header), Request: req}, nil
			})}
			facts, ok := fetchSandbaseDetail(context.Background(), client, "fixture", apiKeyProvider{BaseURL: sandbaseOfficialBaseURL}, tc.id)
			if !ok || facts.free != tc.wantFree {
				t.Fatalf("facts=%+v ok=%v", facts, ok)
			}
		})
	}
}

func TestSandbaseFreeDoesNotOverridePositiveCatalogPrices(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input, output float64
	}{
		{"input", 0.1, 0},
		{"output", 0, 0.1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modelID := "generated/vendor/model:free"
			client := &http.Client{Transport: sandbaseRoundTrip(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(sandbaseFreeFixture)), Header: make(http.Header), Request: req}, nil
			})}
			models := []ModelInfoSnap{{ID: modelID, InputPricePer1M: &tc.input, OutputPricePer1M: &tc.output}}
			provider := apiKeyProvider{ID: "generated", BaseURL: sandbaseOfficialBaseURL}
			enrichSandbaseModels(context.Background(), client, "fixture", provider, []string{modelID}, models)
			if models[0].IsFree != nil {
				t.Fatalf("overrode positive catalog price: %+v", models[0])
			}
		})
	}
}

func TestSandbasePublicContextSharedUnauthenticatedLookup(t *testing.T) {
	provider := apiKeyProvider{ID: "generated", BaseURL: sandbaseOfficialBaseURL, OpenCode: true}
	modelIDs := []string{"generated/vendor/model:free", "generated/vendor/other:free"}
	details := map[string]string{
		"vendor/model:free": sandbaseFreeEmptyReadmeFixture,
		"vendor/other:free": strings.Replace(sandbaseFreeEmptyReadmeFixture, "vendor/model:free", "vendor/other:free", 1),
	}
	publicCalls := 0
	client := &http.Client{Transport: sandbaseRoundTrip(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.String() == sandbaseModelsURL:
			publicCalls++
			if len(req.Header) != 0 {
				t.Fatalf("public request sent headers: %v", req.Header)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":0,"message":"ok","data":[{"name":"vendor/model:free","type":"llm","id":"uuid-1","enabled":true,"context_length":1048576},{"name":"vendor/other:free","type":"llm","id":"uuid-1","enabled":true,"context_length":2048}]}`)), Header: make(http.Header), Request: req}, nil
		default:
			name := strings.TrimPrefix(req.URL.Path, "/v1/models/")
			body, ok := details[name]
			if !ok || req.Header.Get("Authorization") != "Bearer fixture" {
				t.Fatalf("unexpected detail request %s headers=%v", req.URL, req.Header)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}, nil
		}
	})}
	models := []ModelInfoSnap{{ID: modelIDs[0], ContextWindow: 4096}, {ID: modelIDs[1]}}
	enrichSandbaseModels(context.Background(), client, "fixture", provider, modelIDs, models)
	if publicCalls != 1 || models[0].ContextWindow != 4096 || models[1].ContextWindow != 2048 {
		t.Fatalf("publicCalls=%d models=%+v", publicCalls, models)
	}
}

func TestSandbasePublicContextRequiresMatchingUniqueEnabledListing(t *testing.T) {
	duplicate := `{"code":0,"message":"ok","data":[{"name":"vendor/model:free","type":"llm","id":"uuid-1","enabled":true,"context_length":1048576},{"name":"vendor/model:free","type":"llm","id":"uuid-1","enabled":true,"context_length":2048}]}`
	for _, tc := range []struct {
		name, public string
		want         int64
	}{
		{"match", sandbasePublicModelsFixture, 1048576},
		{"missing status", strings.Replace(sandbasePublicModelsFixture, `"code":0,`, "", 1), 0},
		{"non-success status", strings.Replace(sandbasePublicModelsFixture, `"code":0`, `"code":42`, 1), 0},
		{"uuid mismatch", strings.Replace(sandbasePublicModelsFixture, "uuid-1", "uuid-other", 1), 0},
		{"name mismatch", strings.Replace(sandbasePublicModelsFixture, "vendor/model:free", "vendor/other:free", 1), 0},
		{"disabled", strings.Replace(sandbasePublicModelsFixture, `"enabled":true`, `"enabled":false`, 1), 0},
		{"wrong type", strings.Replace(sandbasePublicModelsFixture, `"type":"llm"`, `"type":"image"`, 1), 0},
		{"invalid limit", strings.Replace(sandbasePublicModelsFixture, `1048576`, `10000001`, 1), 0},
		{"duplicate", duplicate, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			public := tc.public
			client := &http.Client{Transport: sandbaseRoundTrip(func(req *http.Request) (*http.Response, error) {
				body := sandbaseFreeEmptyReadmeFixture
				if req.URL.String() == sandbaseModelsURL {
					body = public
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}, nil
			})}
			models := []ModelInfoSnap{{ID: "generated/vendor/model:free"}}
			enrichSandbaseModels(context.Background(), client, "fixture", apiKeyProvider{ID: "generated", BaseURL: sandbaseOfficialBaseURL, OpenCode: true}, []string{models[0].ID}, models)
			if models[0].ContextWindow != tc.want {
				t.Fatalf("context=%d want %d", models[0].ContextWindow, tc.want)
			}
		})
	}
}

func TestSandbasePublicContextOptionalSourceSkipsOrRejectsRedirect(t *testing.T) {
	for _, tc := range []struct {
		name      string
		selected  string
		models    []ModelInfoSnap
		redirect  bool
		wantCalls int
	}{
		{"no selected detail", "generated/missing:free", []ModelInfoSnap{{ID: "generated/missing:free"}}, false, 0},
		{"redirect", "generated/vendor/model:free", []ModelInfoSnap{{ID: "generated/vendor/model:free"}}, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			publicCalls := 0
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: sandbaseRoundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == sandbaseModelsURL {
					publicCalls++
					if tc.redirect {
						return &http.Response{StatusCode: http.StatusFound, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{"Location": []string{"https://elsewhere.invalid/"}}, Request: req}, nil
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(sandbasePublicModelsFixture)), Header: make(http.Header), Request: req}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(sandbaseFreeEmptyReadmeFixture)), Header: make(http.Header), Request: req}, nil
			})}
			provider := apiKeyProvider{ID: "generated", BaseURL: sandbaseOfficialBaseURL, OpenCode: true}
			enrichSandbaseModels(context.Background(), client, "fixture", provider, []string{tc.selected}, tc.models)
			if publicCalls != tc.wantCalls {
				t.Fatalf("public calls=%d want %d", publicCalls, tc.wantCalls)
			}
		})
	}
}

func TestSandbaseDoesNotFetchUnsupportedOrUnsafeOrUnselected(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: sandbaseRoundTrip(func(*http.Request) (*http.Response, error) { requests++; return nil, io.EOF })}
	provider := apiKeyProvider{ID: "generated", BaseURL: sandbaseOfficialBaseURL, OpenCode: true}
	models := []ModelInfoSnap{{ID: "generated/a/b"}, {ID: "generated/a/../b"}, {ID: "generated/a%2fb"}, {ID: "generated/a?b"}, {ID: "generated/unselected"}}
	enrichSandbaseModels(context.Background(), client, "fixture", provider, []string{"generated/a/b", "generated/a/../b", "generated/a%2fb", "generated/a?b"}, models)
	if requests != 1 {
		t.Fatalf("safe selected path requests=%d", requests)
	}
	provider.BaseURL = "https://api.sandbase.ai/v1/"
	enrichSandbaseModels(context.Background(), client, "fixture", provider, []string{"generated/a/b"}, models)
	if requests != 1 {
		t.Fatalf("unsupported base made request: %d", requests)
	}
}

func TestSandbaseRejectsCrossIdentityAndInvalidFacts(t *testing.T) {
	provider := apiKeyProvider{ID: "generated", BaseURL: sandbaseOfficialBaseURL, OpenCode: true}
	for _, tc := range []struct {
		name, body   string
		context, max int64
	}{{"cross-id", strings.Replace(sandbaseFixture, "deepseek/deepseek-v4.1-flash-1214", "other/model", 1), 0, 0}, {"bad-size", strings.Replace(strings.Replace(sandbaseFixture, `"type":"integer"`, `"type":"string"`, 1), "1,048,576", "1,04,576", 1), 0, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: sandbaseRoundTrip(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body)), Header: make(http.Header), Request: req}, nil
			})}
			facts, ok := fetchSandbaseDetail(context.Background(), client, "fixture", provider, "deepseek/deepseek-v4.1-flash-1214")
			if tc.name == "cross-id" && ok {
				t.Fatal("accepted mismatched model identity")
			}
			if ok && (facts.context != tc.context || facts.maxOutput != tc.max) {
				t.Fatalf("accepted invalid metadata: %+v", facts)
			}
		})
	}
}

func containsImage(values []string) bool {
	for _, v := range values {
		if v == "image" {
			return true
		}
	}
	return false
}
