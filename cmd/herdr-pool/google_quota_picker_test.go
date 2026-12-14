package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const (
	googlePro   = "google/gemini-2.5-pro"
	googleFlash = "google/gemini-2.5-flash"
	googleFree  = "google/gemma-3-free"
	orFree      = "openrouter/vendor/coder:free"
)

func googlePickerFixture() (Registry, PoolStatus, ResolvedSpacePolicy, map[string]AccountQuotaSnap) {
	reg := defaultRegistry()
	reg.setOpenCodeAPIAccounts(googleStudioKeys, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{
		{ID: "gai-1", APIKey: "fixture-1", AllowHerdr: true, EnabledModels: []string{googlePro, googleFlash, googleFree}},
		{ID: "gai-2", APIKey: "fixture-2", AllowHerdr: true, EnabledModels: []string{googlePro, googleFlash}, DisabledEfforts: map[string][]string{googlePro: {"high"}}},
	}})
	reg.setOpenCodeAPIAccounts(openRouterKeys, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{
		{ID: "or-1", APIKey: "fixture-or", AllowHerdr: true, EnabledModels: []string{orFree}},
	}})
	reg.Accounts = []Account{{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true, EnabledModels: []string{googlePro}}}

	profiles := []ProfileInfo{
		{ID: "opencode/developer", Harness: "opencode", Name: "developer", Enabled: true, DefaultModel: googlePro, ReasoningEffort: "high"},
		{ID: "agy/developer", Harness: "agy", Name: "developer", Enabled: true, DefaultModel: googlePro},
	}
	googleModels := []ModelInfoSnap{
		{ID: googlePro, Name: "Gemini Pro", ReasoningLevels: []string{"low", "high"}},
		{ID: googleFlash, Name: "Gemini Flash", ReasoningDefault: "low", ReasoningLevels: []string{"low", "medium"}},
		{ID: googleFree, Name: "Gemma Free", IsFree: boolPtr(true)},
	}
	st := PoolStatus{Profiles: profiles, Accounts: []AccountStatus{
		{ID: "gai-1", Harness: "opencode", Provider: googleStudioKeys.ID, Number: 1, Label: "GAI 1", AllowHerdr: true,
			CatalogModels: googleModels, EnabledModels: []string{googlePro, googleFlash, googleFree},
			ModelCooldowns: map[string]ModelCooldown{
				googlePro:  {ResetTime: "2026-12-15T02:00:00Z", Reason: "pro RPM limit"},
				googleFree: {ResetTime: "2026-12-15T01:30:00Z", Reason: "free RPD limit"},
			}},
		{ID: "gai-2", Harness: "opencode", Provider: googleStudioKeys.ID, Number: 2, Label: "GAI 2", AllowHerdr: true,
			CatalogModels: googleModels, EnabledModels: []string{googlePro, googleFlash}},
		{ID: "or-1", Harness: "opencode", Provider: openRouterKeys.ID, Number: 1, Label: "OR 1", AllowHerdr: true,
			CatalogModels: []ModelInfoSnap{{ID: orFree, Name: "OR Free", IsFree: boolPtr(true)}}, EnabledModels: []string{orFree}},
		{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true, EnabledModels: []string{googlePro}},
	}}
	policy := ResolvedSpacePolicy{
		AllowedAccounts: []string{"gai-1", "gai-2", "or-1", "agy-1"},
		AllowedProfiles: []string{"opencode/developer", "agy/developer"},
		EffectiveEnabledModels: map[string][]string{
			"gai-1": {googlePro, googleFlash, googleFree}, "gai-2": {googlePro, googleFlash},
			"or-1": {orFree}, "agy-1": {googlePro},
		},
		EffectiveDisabledEfforts: map[string]map[string][]string{
			"gai-1": {googleFlash: {"low"}}, "gai-2": {googlePro: {"high"}},
		},
	}
	snaps := fetchAllQuotaSnapshots(st)
	snaps["agy-1"] = AccountQuotaSnap{AccountID: "agy-1", Harness: "agy", Status: "ok",
		Limits:         AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 90}}},
		Models:         []ModelInfoSnap{{ID: googlePro, ReasoningDefault: "high", ReasoningLevels: []string{"low", "high"}}},
		ModelCooldowns: map[string]ModelCooldown{googlePro: {ResetTime: "2026-12-15T09:00:00Z", Reason: "ignored OAuth"}}}
	return reg, st, policy, snaps
}

func TestSeparateGoogleKeysDoNotAdvertiseAutoCapacity(t *testing.T) {
	reg, st, policy, snaps := googlePickerFixture()
	// One key has limited models, the other could serve all requests.
	// Neither belongs in automatic results, even in a Space allowing both.
	st.Accounts[0].ManualOnly = true
	st.Accounts[1].ManualOnly = true
	const harness = "opencode"
	ranked, exhausted, reset := rankAccountsForHarness(reg, st, snaps, policy, harness, nil, nil)
	if len(ranked) != 1 || ranked[0].AccountID != "or-1" || len(exhausted) != 0 || reset != "" {
		t.Fatalf("harness rank %v, exhausted %v, reset %q", ranked, exhausted, reset)
	}
	ranked, exhausted, reset = rankCandidatesForModelWithEffort(reg, st, snaps, policy, harness, "developer", googlePro, "low", nil, nil)
	if len(ranked) != 0 || len(exhausted) != 0 || reset != "" {
		t.Fatalf("role rank %v, exhausted %v, reset %q", ranked, exhausted, reset)
	}
	summary := buildModelsByHarness(st, snaps, policy, harness, nil)[harness]
	if len(summary.Paid) != 0 || !slices.Equal(summary.Free, []string{orFree}) {
		t.Fatalf("models from a separate key leaked into availability: %+v", summary)
	}
	catalog := buildOrchestratorCatalog(reg, st, snaps, policy, harness, "", nil, nil)
	if models := catalog.ModelsByHarness[harness]; len(models) != 1 || models[0].ID != orFree {
		t.Fatalf("unexpected JEV catalog: %+v", models)
	}
}

func TestGoogleCooldownSnapshotContract(t *testing.T) {
	acc := AccountStatus{ID: "gai-1", Harness: "opencode", Provider: googleStudioKeys.ID,
		CatalogModels:  []ModelInfoSnap{{ID: googlePro}},
		ModelCooldowns: map[string]ModelCooldown{googlePro: {ResetTime: "2026-12-15T01:00:00Z", Reason: "RPM exceeded"}}}
	snap := workerAPISnapshot(acc, googleStudioKeys)
	if snap.ModelCooldowns[googlePro].Reason != "RPM exceeded" {
		t.Fatalf("Google API snapshot missed cooldown: %+v", snap.ModelCooldowns)
	}
	if got := workerAPISnapshot(acc, openRouterKeys).ModelCooldowns; len(got) != 0 {
		t.Fatalf("non-Google API snapshot received cooldowns: %+v", got)
	}
	statusJSON, err := json.Marshal(acc)
	if err != nil || !strings.Contains(string(statusJSON), `"model_cooldowns"`) {
		t.Fatalf("AccountStatus cooldown JSON missing: %s (%v)", statusJSON, err)
	}
	emptyJSON, _ := json.Marshal(AccountStatus{ID: "empty"})
	if strings.Contains(string(emptyJSON), "model_cooldowns") {
		t.Fatalf("empty cooldown map was not omitted: %s", emptyJSON)
	}
	snapJSON, err := json.Marshal(snap)
	if err != nil || strings.Contains(string(snapJSON), "model_cooldowns") || strings.Contains(string(snapJSON), "RPM exceeded") {
		t.Fatalf("quota snapshot exposed internal cooldowns: %s (%v)", snapJSON, err)
	}
}

func TestGoogleCooldownPickerAndJEV(t *testing.T) {
	reg, st, policy, snaps := googlePickerFixture()
	cat := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	models := cat.ModelsByHarness["opencode"]
	find := func(id string) (OrchestratorModel, bool) {
		for _, m := range models {
			if m.ID == id {
				return m, true
			}
		}
		return OrchestratorModel{}, false
	}
	pro, ok := find(googlePro)
	if !ok || !slices.Equal(pro.ReasoningLevels, []string{"low"}) {
		t.Fatalf("expected healthy gai-2 pro with only low effort, got %+v", pro)
	}
	if _, ok := find(googleFree); ok {
		t.Fatal("cooled-down free model appeared in JEV catalog")
	}
	if _, ok := find(orFree); !ok {
		t.Fatal("healthy mixed-catalog OpenRouter model disappeared")
	}
	if got := buildModelsByHarness(st, snaps, policy, "opencode", nil)["opencode"]; slices.Contains(got.Free, googleFree) || !slices.Contains(got.Free, orFree) {
		t.Fatalf("unexpected available model summary: %+v", got)
	}

	chosen, exhausted, reset := rankCandidatesForModelWithEffort(reg, st, snaps, policy, "opencode", "developer", googlePro, "low", nil, nil)
	if len(chosen) != 1 || chosen[0].AccountID != "gai-2" || len(exhausted) != 1 || exhausted[0].ResetTime != "2026-12-15T02:00:00Z" || reset != exhausted[0].ResetTime {
		t.Fatalf("model+effort selection ignored cooldown: chosen=%+v exhausted=%+v reset=%s", chosen, exhausted, reset)
	}
	chosen, exhausted, reset = rankCandidatesForModel(reg, st, snaps, policy, "", "", googleFree, nil, nil)
	if len(chosen) != 0 || reset != "2026-12-15T01:30:00Z" || len(exhausted) == 0 || exhausted[0].Status != "exhausted" || !strings.Contains(exhausted[0].Reason, "free RPD limit") {
		t.Fatalf("cooled-down model remained pickable: chosen=%+v reset=%s", chosen, reset)
	}
	disabledPolicy := policy
	disabledPolicy.EffectiveDisabledModels = map[string][]string{"gai-1": {googleFree}}
	_, disabled, disabledReset := rankCandidatesForModel(reg, st, snaps, disabledPolicy, "opencode", "", googleFree, nil, nil)
	if len(disabled) == 0 || disabled[0].Status != "disabled" || disabledReset != "" {
		t.Fatalf("policy-disabled cooldown was misreported as exhausted: %+v reset=%s", disabled, disabledReset)
	}
	if agy, _, _ := rankCandidatesForModel(reg, st, snaps, policy, "agy", "", googlePro, nil, nil); len(agy) != 1 || agy[0].AccountID != "agy-1" {
		t.Fatalf("Google cooldown affected same-ID OAuth model: %+v", agy)
	}
	accounts, _, _ := rankAccountsForHarness(reg, st, snaps, policy, "opencode", nil, nil)
	for _, a := range accounts {
		if a.AccountID == "gai-1" && !slices.Equal(a.AvailableModels, []string{googleFlash}) {
			t.Fatalf("harness picker retained cooled-down models: %+v", a.AvailableModels)
		}
	}

	pub, _ := json.Marshal(buildPublicAvailablePayload(cat))
	for _, secret := range []string{"gai-1", "RPM limit", "free RPD limit", "model_cooldowns"} {
		if strings.Contains(string(pub), secret) {
			t.Fatalf("sanitized JEV payload leaked %q: %s", secret, pub)
		}
	}
}

func TestGoogleCooldownWorkerFallbackAndExhaustionSummary(t *testing.T) {
	reg, st, policy, snaps := googlePickerFixture()
	profile := st.Profiles[0]
	snap := snaps["gai-1"]
	if _, _, err := resolveWorkerLaunchModel(profile, "gai-1", snap, nil, policy, googlePro, "high"); err == nil || !strings.Contains(err.Error(), "pro RPM limit") {
		t.Fatalf("explicit cooled-down model was accepted: %v", err)
	}
	model, effort, err := resolveWorkerLaunchModel(profile, "gai-1", snap, nil, policy, "", "")
	if err != nil || model != googleFlash || effort != "medium" {
		t.Fatalf("implicit fallback missed healthy model: %s#%s, %v", model, effort, err)
	}
	free := &RankedAccount{AccountID: "gai-1", Harness: "opencode", FreeModelsOnly: true}
	freeSnap := snap
	freeSnap.ModelCooldowns = map[string]ModelCooldown{googlePro: snap.ModelCooldowns[googlePro]}
	model, _, err = resolveWorkerLaunchModel(profile, "gai-1", freeSnap, free, policy, "", "")
	if err != nil || model != googleFree {
		t.Fatalf("free fallback did not skip cooled-down model: %s, %v", model, err)
	}

	st.Accounts[0].ModelCooldowns[googleFlash] = ModelCooldown{ResetTime: "2026-12-15T01:00:00Z", Reason: "flash limit"}
	snaps = fetchAllQuotaSnapshots(st)
	_, exhausted, reset := rankAccountsForHarness(reg, st, snaps, policy, "opencode", nil, nil)
	if len(exhausted) == 0 || reset != "2026-12-15T01:00:00Z" || !strings.Contains(exhausted[0].Reason, "flash limit") {
		t.Fatalf("all-cooldown account summary missed earliest reason/reset: %+v reset=%s", exhausted, reset)
	}
}
