package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOpenRouterAccountPolicyAndRanking(t *testing.T) {
	const freeID = "openrouter/vendor/free:free"
	const paidID = "openrouter/vendor/paid"
	const noteKey = "opencode:" + freeID
	free, paid := true, false
	models := []ModelInfoSnap{{ID: freeID, IsFree: &free}, {ID: paidID, IsFree: &paid}}
	shared := []APIKeyEntry{
		{ID: "or-1", APIKey: "fixture-one", AllowHerdr: true, EnabledModels: []string{freeID, paidID}},
		{ID: "or-2", APIKey: "fixture-two", AllowHerdr: true, EnabledModels: []string{freeID, paidID}},
		{ID: "or-3", APIKey: "fixture-three", Enabled: true, EnabledModels: []string{freeID}}, // Hindsight only.
	}
	reg := defaultRegistry()
	reg.Defaults.ModelNotes = map[string]string{noteKey: "Global note"}
	reg.setOpenCodeAPIAccounts(openRouterKeys, APIKeyConfig{
		Keys: shared, OverrideEnabled: true,
		OverrideKeys: []APIKeyEntry{{ID: "or-4", APIKey: "override-fixture", Enabled: true, AllowHerdr: true, EnabledModels: []string{freeID}}},
	})
	space := canonicalPath(t.TempDir())
	policy := defaultSpacePolicy("test")
	policy.APIModelSharing = map[string]bool{openRouterProvider: false}
	policy.AccountModelOverrides = map[string]AccountModelPolicy{"or-1": {DisabledModels: []string{paidID}}}
	policy.ModelNotes = map[string]string{noteKey: "Space note"}
	reg.Spaces = map[string]SpacePolicy{space: policy}

	p := Paths{ConfigDir: t.TempDir(), HarnessesDir: t.TempDir(), OrchestratorsDir: t.TempDir(), LeasesDir: t.TempDir()}
	raw, err := json.Marshal(models)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(openRouterCatalogPath(p), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	profile := ProfileInfo{ID: "opencode/developer", Harness: "opencode", Name: "developer", Enabled: true}
	st, err := buildStatus(p, reg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	st.Profiles = []ProfileInfo{profile}
	snaps := fetchAllQuotaSnapshots(st)
	resolved := resolveSpacePolicy(reg, st.Profiles, space)
	if len(st.Containers) != 0 || len(st.Accounts) != 3 || len(resolved.AllowedAccounts) != 2 || !slices.Contains(resolved.AllowedAccounts, "or-1") {
		t.Fatalf("shared keys must use independent Herdr eligibility and no containers: %+v", resolved.AllowedAccounts)
	}
	ranked, _, _ := rankCandidatesForModel(reg, st, snaps, resolved, "opencode", "", freeID, nil, map[string]int{"or-1": 1})
	if len(ranked) != 2 || ranked[0].AccountID != "or-2" || ranked[1].AccountID != "or-1" {
		t.Fatalf("expected same model on both keys, with idle key preferred: %+v", ranked)
	}
	ranked, _, _ = rankCandidatesForModel(reg, st, snaps, resolved, "opencode", "", paidID, nil, nil)
	if len(ranked) != 1 || ranked[0].AccountID != "or-2" || ranked[0].MinPct != -1 {
		t.Fatalf("Space override did not restrict the paid model to the second key: %+v", ranked)
	}
	catalog := buildOrchestratorCatalog(reg, st, snaps, resolved, "", "", nil, nil)
	orModels := catalog.ModelsByHarness["opencode"]
	model := slices.IndexFunc(orModels, func(m OrchestratorModel) bool { return m.ID == freeID })
	if len(orModels) != 2 || model < 0 || orModels[model].Note != "" {
		t.Fatalf("expected both models once without notes in JEV: %+v", catalog)
	}
	manual := resolved
	manual.JevAutoSelect = false
	manualModels := buildOrchestratorCatalog(reg, st, snaps, manual, "", "", nil, nil).ModelsByHarness["opencode"]
	if !slices.ContainsFunc(manualModels, func(m OrchestratorModel) bool { return m.ID == freeID && m.Note == "Space note" }) {
		t.Fatal("manual mode lost its saved Space note")
	}
	policy.UseDefaultAccounts = false
	policy.AllowedAccounts = []string{"or-1", "or-3"}
	reg.Spaces[space] = policy
	resolved = resolveSpacePolicy(reg, st.Profiles, space)
	if !slices.Equal(resolved.AllowedAccounts, []string{"or-1"}) {
		t.Fatalf("a Space must not enable an OpenRouter key whose Herdr toggle is off: %v", resolved.AllowedAccounts)
	}
	if plans, _ := computePlans(p, reg, "fixture-image"); len(plans) != 0 {
		t.Fatal("OpenRouter keys were put into OAuth containers")
	}
	state, _ := json.Marshal(st)
	if strings.Contains(string(state), "fixture-one") || strings.Contains(string(state), "override-fixture") {
		t.Fatal("account status exposed the credentials")
	}
}

func TestFetchOpenRouterModelCatalog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("public catalog request sent a credential")
		}
		_, _ = w.Write([]byte(`{"data":[
		  {"id":"vendor/model:free","name":"Free","context_length":64000,"pricing":{"prompt":"0","completion":"0"},"supported_parameters":["reasoning_effort"],"architecture":{"input_modalities":["text","image","audio","text"],"top_provider":{"max_completion_tokens":999999},"unknown":true}},
		  {"id":"vendor/paid","pricing":{"prompt":"0.000002","completion":"0.000003"}},
		  {"id":"vendor/video","architecture":{"output_modalities":["video"]}}
		]}`))
	}))
	defer srv.Close()
	models, err := fetchOpenRouterCatalog(context.Background(), srv.Client(), srv.URL)
	if err != nil || len(models) != 2 {
		t.Fatalf("models = %+v, %v", models, err)
	}
	if models[0].ID != "openrouter/vendor/model:free" || !*models[0].IsFree || len(models[0].ReasoningLevels) == 0 ||
		*models[1].IsFree || *models[1].InputPricePer1M != 2 || *models[1].OutputPricePer1M != 3 ||
		!slices.Equal(models[0].InputModalities, []string{"text", "image"}) || models[0].MaxOutputTokens != 0 {
		t.Fatalf("unexpected model metadata: %+v", models)
	}
}

func TestOpenCodeStagesOpenRouterConfigWithoutChangingExistingDB(t *testing.T) {
	dir := t.TempDir()
	profile, vault := filepath.Join(dir, "profile"), filepath.Join(dir, "vault")
	state := filepath.Join(dir, "orchestrator")
	dataDir := filepath.Join(state, "opencode-data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"auth.json": "old OAuth credentials", "opencode.db": "old session data"} {
		if err := os.WriteFile(filepath.Join(dataDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	vaultAuth := filepath.Join(vault, ".local", "share", "opencode", "auth.json")
	if err := writeJSONMapFileAtomic(vaultAuth, map[string]any{"opencode": map[string]string{"type": "api", "key": "other-fixture"}}, 0o600); err != nil {
		t.Fatal(err)
	}
	const modelID = "openrouter/vendor/smoke:free"
	layout, err := buildOpencodeSandboxLayout(SandboxBuildCtx{
		RealHome: filepath.Join(dir, "home"), ProfileDir: profile, VaultPath: vault,
		SessionDir: filepath.Join(dir, "session"), OrchestratorStateRoot: state, Model: modelID,
		OpencodeAPIProvider: openRouterKeys, OpencodeAPIModel: ModelInfoSnap{ID: modelID, Name: "Smoke", ContextWindow: 64000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(layout.StateDir, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("legacy auth.json should not be staged or imported for OpenRouter: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(layout.StateDir, "opencode.db")); err != nil || string(raw) != "old session data" {
		t.Fatal("staging changed the existing session DB")
	}
	stagedCfg := filepath.Join(dir, "session", "state", "opencode-cfg", "opencode.json")
	cfg, err := readJSONMapFile(stagedCfg)
	if err != nil || cfg["model"] != modelID || cfg["providers"] == nil {
		t.Fatalf("OpenRouter model was not staged: %v, %v", cfg, err)
	}
	settings := cfg["providers"].(map[string]any)["openrouter"].(map[string]any)["settings"].(map[string]any)
	if settings["apiKey"] != "{env:OPENROUTER_API_KEY}" {
		t.Fatal("OpenRouter should read the per-launch key independently of DB migration")
	}
	for _, sf := range layout.SyncFiles {
		if filepath.Base(sf.TargetPath) == "auth.json" {
			t.Fatal("API key would be synced into an OAuth vault")
		}
	}
	for _, env := range layout.ExtraEnv {
		if strings.HasPrefix(env, "OPENROUTER_API_KEY=") {
			t.Fatal("raw credential would enter bubblewrap arguments")
		}
	}
}
