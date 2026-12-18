package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"herdr-pool/internal/hindroute"
)

func TestGoogleStudioCatalogPaginatesAndFiltersChat(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models" || r.Header.Get("x-goog-api-key") != "fixture-google-key" ||
			strings.Contains(r.URL.RawQuery, "fixture-google-key") {
			t.Error("Gemini catalog request was not authenticated via header")
		}
		switch r.URL.Query().Get("pageToken") {
		case "":
			_, _ = io.WriteString(w, `{"nextPageToken":"a+/=","models":[
				 {"name":"models/gemini-text","displayName":"Gemini Text","inputTokenLimit":32768,"outputTokenLimit":65536,"extraUnknown":"ignored","supportedGenerationMethods":["generateContent"]},
				 {"name":"models/gemini-null","outputTokenLimit":null,"supportedGenerationMethods":["generateContent"]},
				 {"name":"models/gemini-invalid","outputTokenLimit":"65536","supportedGenerationMethods":["generateContent"]},
			 {"name":"models/gemini-embedding","supportedGenerationMethods":["embedContent"]},
			 {"name":"models/gemini-text-tts","supportedGenerationMethods":["generateContent"]},
			 {"name":"models/gemini-text-image","supportedGenerationMethods":["generateContent"]},
			 {"name":"models/gemini-text-live","supportedGenerationMethods":["bidiGenerateContent"]}
			]}`)
		case "a+/=":
			_, _ = io.WriteString(w, `{"models":[
			 {"name":"models/gemma-test-it","supportedGenerationMethods":["generateContent"]},
			 {"name":"models/gemini-text","supportedGenerationMethods":["generateContent"]},
			 {"name":"models/imagen-test","supportedGenerationMethods":["predict"]}
			]}`)
		default:
			t.Error("wrong page token")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	models, err := fetchGoogleStudioCatalog(context.Background(), server.Client(), server.URL+"/v1beta/models", "fixture-google-key")
	if err != nil || len(models) != 4 || models[0].ID != "google/gemini-text" || models[0].ContextWindow != 32768 ||
		models[0].Name != "Gemini Text" || models[0].MaxOutputTokens != 65536 || models[3].ID != "google/gemma-test-it" || models[3].MaxOutputTokens != 0 || models[0].IsFree != nil {
		t.Fatalf("unexpected chat models: %+v, %v", models, err)
	}
	if models[2].MaxOutputTokens != 0 || models[3].MaxOutputTokens != 0 {
		t.Fatalf("null or invalid optional output limits should stay unknown: %+v", models[2:])
	}
}

func TestGoogleStudioSharedKeysHaveIndependentWorkerAndHindsightPolicy(t *testing.T) {
	p := routerTestPaths(t)
	p.RegistryFile = filepath.Join(p.ConfigDir, "accounts.json")
	p.HarnessesDir, p.OrchestratorsDir, p.LeasesDir = t.TempDir(), t.TempDir(), t.TempDir()
	const googleModel = "google/gemini-text"
	data := `{"keys":[
	 {"id":"gai-1","api_key":"google-worker-fixture","enabled":false,"allow_herdr":true,"enabled_models":["google/gemini-text"]},
	 {"id":"gai-2","api_key":"google-hindsight-fixture","enabled":true,"allow_herdr":false}
	]}`
	routerTestFile(t, filepath.Join(p.ConfigDir, googleStudioKeys.ID+".json"), data)
	routerTestFile(t, workerAPICatalogPath(p, googleStudioKeys), `[{"id":"google/gemini-text","name":"Gemini Text"}]`)
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	st, err := buildStatus(p, reg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Accounts) != 2 || st.Accounts[0].VaultPath != "" || st.Accounts[0].BaseURL != "" {
		t.Fatalf("unexpected accounts: %+v", st.Accounts)
	}
	encoded, err := json.Marshal(st)
	if err != nil || strings.Contains(string(encoded), "-fixture") {
		t.Fatal("account status exposed key data")
	}
	space := resolveSpacePolicy(reg, nil, "")
	if !slices.Equal(space.AllowedAccounts, []string{"gai-1"}) {
		t.Fatalf("unexpected worker access: %v", space.AllowedAccounts)
	}
	ranked, _, _ := rankCandidatesForModel(reg, st, fetchAllQuotaSnapshots(st), space, "opencode", "", googleModel, nil, nil)
	if len(ranked) != 1 || ranked[0].AccountID != "gai-1" || ranked[0].ResolvedModel != googleModel {
		t.Fatalf("wrong worker routing: %+v", ranked)
	}
	priority, err := readRouterModels(p, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(priority.Providers, func(provider routerModelProvider) bool { return provider.ID == googleStudioKeys.ID })
	if i < 0 || !priority.Providers[i].Available || len(priority.Providers[i].Models) != 1 ||
		priority.Providers[i].Models[0].ID != "gemini-text" {
		t.Fatalf("wrong Google model source: %+v", priority.Providers)
	}
	routerTestFile(t, filepath.Join(p.ConfigDir, "hindsight-api-providers.json"), "{")
	if !routerRegisteredAPIReady(p, map[string]bool{googleStudioKeys.ID: true}) {
		t.Fatal("a malformed custom manifest must not prevent Google AI Studio from serving Hindsight")
	}
	routerTestFile(t, filepath.Join(p.ConfigDir, googleStudioKeys.ID+".json"), strings.ReplaceAll(data, `"enabled":true`, `"enabled":false`))
	if routerRegisteredAPIReady(p, map[string]bool{googleStudioKeys.ID: true}) {
		t.Fatal("worker-only key authorized Hindsight")
	}
}

func TestOpenCodeGoogleStudioNeverFallsBackToAntigravity(t *testing.T) {
	const model = "google/gemini-text"
	reg := defaultRegistry()
	api := opencodeAPIAccount(googleStudioKeys, APIKeyEntry{ID: "gai-1", AllowHerdr: true, EnabledModels: []string{model}})
	reg.Accounts = []Account{
		{ID: "agy-1", Harness: "agy", AllowHerdr: true, EnabledModels: []string{model}},
		api,
	}
	// Deliberately advertise the same model on both accounts. Only the
	// harness, never the spelling of the model, identifies the credential.
	st := PoolStatus{}
	snaps := map[string]AccountQuotaSnap{}
	for _, acc := range reg.Accounts {
		st.Accounts = append(st.Accounts, AccountStatus{ID: acc.ID, Harness: acc.Harness, Provider: acc.Provider, AllowHerdr: true})
		snaps[acc.ID] = AccountQuotaSnap{
			AccountID: acc.ID, Harness: acc.Harness, Status: "ok", APIKeyAccount: acc.Provider != "",
			Models: []ModelInfoSnap{{ID: model}},
			Limits: AccountQuotaLimitsSnap{Gemini: &QuotaGroupSnap{Weekly: &QuotaBucketSnap{RemainingPercent: 100}}},
		}
	}
	policy := resolveSpacePolicy(reg, nil, "")
	for harness, id := range map[string]string{"opencode": "gai-1", "agy": "agy-1"} {
		ranked, _, _ := rankCandidatesForModel(reg, st, snaps, policy, harness, "", model, nil, nil)
		if len(ranked) != 1 || ranked[0].AccountID != id {
			t.Fatalf("wrong %s routing for Gemini: %+v", harness, ranked)
		}
		ranked, _, _ = rankCandidatesForModel(reg, st, snaps, policy, harness, "", model, map[string]bool{id: true}, nil)
		if len(ranked) != 0 {
			t.Fatalf("%s switched to the other harness's account on exhaustion: %+v", harness, ranked)
		}
	}
}

func TestOpenCodeStagesGoogleNativeProvider(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")
	routerTestFile(t, path, `{"providers":{"opencode":{"settings":{"other":true}}}}`)
	model := ModelInfoSnap{ID: "google/gemini-text", Name: "Gemini Text", ContextWindow: 32768}
	if err := stageOpencodeAPIConfig(path, googleStudioKeys, model); err != nil {
		t.Fatal(err)
	}
	cfg, err := readJSONMapFile(path)
	if err != nil {
		t.Fatal(err)
	}
	providers := cfg["providers"].(map[string]any)
	google := providers["google"].(map[string]any)
	settings := google["settings"].(map[string]any)
	if providers["opencode"] == nil || google["package"] != "@opencode/ai/providers/google" ||
		settings["apiKey"] != fmt.Sprintf("{env:%s}", googleStudioKeys.Env) ||
		settings["baseURL"] != hindroute.GoogleGeminiBaseURL ||
		google["models"].(map[string]any)["gemini-text"] == nil {
		t.Fatalf("wrong staged provider: %+v", providers)
	}
}
