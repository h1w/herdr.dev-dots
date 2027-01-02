package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestWorkerModelPolicyForEveryHarness(t *testing.T) {
	for _, spec := range harnessSpecs {
		t.Run(spec.Meta.ID, func(t *testing.T) {
			account := spec.Meta.ID + "-1"
			deniedID, selectedID := "previous", "selected"
			if spec.Meta.ID == "zcode" {
				deniedID, selectedID = "GLM-5.3", "glm-5.3-flash"
			}
			catalog := AccountQuotaSnap{
				Status: "ok",
				Models: []ModelInfoSnap{
					{ID: deniedID, IsFree: boolPtr(true)},
					{ID: selectedID, IsFree: boolPtr(true), ReasoningLevels: []string{"low", "high"}, ReasoningDefault: "low"},
				},
			}
			denied := formatAccountModelID(spec.Meta.ID, catalog.Models[0])
			selected := formatAccountModelID(spec.Meta.ID, catalog.Models[1])
			policy := ResolvedSpacePolicy{
				EffectiveEnabledModels:   map[string][]string{account: {denied, selected}},
				EffectiveDisabledModels:  map[string][]string{account: {denied}},
				EffectiveDisabledEfforts: map[string]map[string][]string{account: {selected: {"low"}}},
			}
			profile := ProfileInfo{Harness: spec.Meta.ID, DefaultModel: denied, ReasoningEffort: "low"}
			model, effort, err := resolveWorkerLaunchModel(profile, account, catalog, nil, policy, "", "")
			if err != nil || model != selected || effort != "high" {
				t.Fatalf("profile defaults displaced the routed model or effort: %q, %q, %v", model, effort, err)
			}
			for _, query := range [][2]string{{denied, ""}, {selected, "low"}, {"not-in-catalog", ""}} {
				if _, _, err := resolveWorkerLaunchModel(profile, account, catalog, nil, policy, query[0], query[1]); err == nil {
					t.Fatalf("accepted disabled or unverified selection %q", query)
				}
			}
			if _, _, err := resolveWorkerLaunchModel(profile, account, AccountQuotaSnap{}, nil, policy, selected, "high"); err == nil {
				t.Fatal("accepted a selected model without a catalog")
			}
		})
	}
}

func TestZcodeFallbackInheritsProfileEffortAndHonorsEffortPolicy(t *testing.T) {
	account := "zcode-lite"
	snap := AccountQuotaSnap{Status: "ok", Models: []ModelInfoSnap{{ID: "glm-5.3-flash", IsFree: boolPtr(true)}}}
	profile := ProfileInfo{Harness: "zcode", DefaultModel: "zai/GLM-5.3", ReasoningEffort: "low"}
	policy := ResolvedSpacePolicy{EffectiveEnabledModels: map[string][]string{account: {"glm-5.3-flash"}}}
	model, effort, err := resolveWorkerLaunchModel(profile, account, snap, nil, policy, "", "")
	if err != nil || model != "GLM-5.3-Flash" || effort != "low" {
		t.Fatalf("fallback did not retain the supported profile effort: %q, %q, %v", model, effort, err)
	}
	policy.EffectiveDisabledEfforts = map[string]map[string][]string{account: {"GLM-5.3-Flash": {"low"}}}
	model, effort, err = resolveWorkerLaunchModel(profile, account, snap, nil, policy, "", "")
	if err != nil || model != "GLM-5.3-Flash" || effort != "max" {
		t.Fatalf("fallback did not skip the disabled profile effort: %q, %q, %v", model, effort, err)
	}
	if _, _, err := resolveWorkerLaunchModel(profile, account, snap, nil, policy, "GLM-5.3-Flash", "ultra"); err == nil {
		t.Fatal("accepted an unsupported pinned effort")
	}
	snap.Models = append(snap.Models, ModelInfoSnap{ID: "GLM-5.2", IsFree: boolPtr(true)})
	if _, _, err := resolveWorkerLaunchModel(profile, account, snap, nil, ResolvedSpacePolicy{}, "GLM-5.2", ""); err == nil || !strings.Contains(err.Error(), "native ZCode Coding Plan catalog") {
		t.Fatalf("unsupported native model did not return a useful error: %v", err)
	}
}

func TestSavedZcodePreviewIsUsedOnlyWhenAccountAndEffortPolicyPermitIt(t *testing.T) {
	account := "zcode-lite"
	snap := AccountQuotaSnap{Status: "ok", Models: []ModelInfoSnap{{ID: "glm-5.3-flash", IsFree: boolPtr(true)}}}
	policy := ResolvedSpacePolicy{
		EffectiveEnabledModels:   map[string][]string{account: {"glm-5.3-flash"}},
		EffectiveDisabledEfforts: map[string]map[string][]string{account: {"GLM-5.3-Flash": {"low"}}},
	}
	pref := zcodeModelPreference{ProviderID: "zai-api", ModelID: "GLM-5.3-Flash", Options: &struct {
		ReasoningLevel string `json:"reasoningLevel,omitempty"`
	}{ReasoningLevel: "low"}}
	model, effort := permittedSavedZcodePreference(account, snap, policy, pref)
	if model != "GLM-5.3-Flash" || effort != "" {
		t.Fatalf("saved preview ignored current model/effort policy incorrectly: %q, %q", model, effort)
	}
	pref.ModelID = "GLM-5.3"
	if model, effort = permittedSavedZcodePreference(account, snap, policy, pref); model != "" || effort != "" {
		t.Fatalf("disallowed saved model survived account policy: %q, %q", model, effort)
	}
}

func TestZcodeOrchestratorsCannotBypassAccountPolicyFallback(t *testing.T) {
	if canUseUnrankedAccountFallback("zcode", true, false) {
		t.Fatal("ZCode orchestrator can fall back to an unranked account")
	}
	if !canUseUnrankedAccountFallback("codex", true, false) || !canUseUnrankedAccountFallback("zcode", false, true) {
		t.Fatal("legacy non-ZCode orchestrator or edit-profile fallback changed")
	}
	policy := ResolvedSpacePolicy{AllowedAccounts: []string{"zcode-allowed"}}
	if !isZcodeAccountAllowed(policy, "zcode-allowed") || isZcodeAccountAllowed(policy, "zcode-denied") {
		t.Fatal("ZCode final account policy check does not match allowed accounts")
	}
}

func TestZcodeStagingPinsEffortAndRestrictsNativeCodingPlanModels(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "provider_config.json")
	if err := stageZcodeV2ProviderConfig("", dir, path, "offline-fixture-key", "https://localhost/mock", "glm-5.3-flash", "low", []string{"glm-5.3-flash"}, true, zcodeModelPreference{}); err != nil {
		t.Fatal(err)
	}
	cfg, err := readJSONMapFile(path)
	if err != nil {
		t.Fatal(err)
	}
	selection := cfg["config"].(map[string]any)["defaultModelSelection"].(map[string]any)
	if stringValue(selection, "providerId") != "zai-api" || stringValue(selection, "modelId") != "GLM-5.3-Flash" || stringValue(selection, "options.reasoningLevel") != "low" {
		t.Fatalf("native selection is not exact: %#v", selection)
	}
	rules := cfg["config"].(map[string]any)["modelConfigRules"].(map[string]any)["providerModelRules"].([]any)
	got := map[string]bool{}
	for _, item := range rules {
		rule := item.(map[string]any)
		if stringValue(rule, "providerId") != "zai-api" {
			continue
		}
		got[stringValue(rule, "modelId")] = rule["config"].(map[string]any)["enabled"].(bool)
	}
	want := map[string]bool{"GLM-5.4": false, "GLM-5.3": false, "GLM-5.3-Flash": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("native Coding Plan model allowlist = %#v, want %#v", got, want)
	}
	profileConfig := filepath.Join(dir, "profile-provider.json")
	if err := os.WriteFile(profileConfig, []byte(`{"schemaVersion":1,"config":{"providerConfigRules":{"providerRules":[]},"modelConfigRules":{"providerModelRules":[{"providerId":"zai-api","modelId":"GLM-5.3","config":{"enabled":false,"maxOutputTokens":2048}}]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	multiPath := filepath.Join(dir, "multi.json")
	if err := stageZcodeV2ProviderConfig(profileConfig, dir, multiPath, "", "", "GLM-5.3-Flash", "low", []string{"GLM-5.3", "GLM-5.3-Flash"}, true, zcodeModelPreference{}); err != nil {
		t.Fatal(err)
	}
	multi, err := readJSONMapFile(multiPath)
	if err != nil {
		t.Fatal(err)
	}
	multiRules := multi["config"].(map[string]any)["modelConfigRules"].(map[string]any)["providerModelRules"].([]any)
	for _, item := range multiRules {
		rule := item.(map[string]any)
		if stringValue(rule, "modelId") == "GLM-5.3" {
			settings := rule["config"].(map[string]any)
			if settings["enabled"] != true || settings["maxOutputTokens"] != float64(2048) {
				t.Fatalf("staging lost existing per-model settings: %#v", settings)
			}
		}
	}
	editPath := filepath.Join(dir, "edit.json")
	if err := stageZcodeV2ProviderConfig("", dir, editPath, "", "", "GLM-5.3-Flash", "low", nil, false, zcodeModelPreference{}); err != nil {
		t.Fatal(err)
	}
	editConfig, err := readJSONMapFile(editPath)
	if err != nil {
		t.Fatal(err)
	}
	editRules := editConfig["config"].(map[string]any)["modelConfigRules"].(map[string]any)["providerModelRules"].([]any)
	if len(editRules) != 0 {
		t.Fatalf("edit-profile staging added synthetic provider disables: %#v", editRules)
	}
	duplicateConfig := filepath.Join(dir, "duplicate-provider.json")
	duplicateJSON := `{"schemaVersion":1,"config":{"providerConfigRules":{"providerRules":[]},"modelConfigRules":{"providerModelRules":[{"providerId":"zai-api","modelId":"glm-5.3","config":{"enabled":true}},{"providerId":"ZAI-API","modelId":"GLM-5.3","config":{"enabled":true,"maxOutputTokens":2048}}]}}}`
	if err := os.WriteFile(duplicateConfig, []byte(duplicateJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	duplicatePath := filepath.Join(dir, "duplicate.json")
	if err := stageZcodeV2ProviderConfig(duplicateConfig, dir, duplicatePath, "", "", "GLM-5.3-Flash", "low", []string{"GLM-5.3-Flash"}, true, zcodeModelPreference{}); err != nil {
		t.Fatal(err)
	}
	duplicate, err := readJSONMapFile(duplicatePath)
	if err != nil {
		t.Fatal(err)
	}
	duplicateModelConfig := duplicate["config"].(map[string]any)["modelConfigRules"].(map[string]any)
	if rules, ok := duplicateModelConfig["manualProviderModelRules"].([]any); !ok || len(rules) != 0 {
		t.Fatalf("partial profile did not receive an empty manualProviderModelRules array: %#v", duplicateModelConfig)
	}
	duplicateRules := duplicateModelConfig["providerModelRules"].([]any)
	glm53Count := 0
	for _, item := range duplicateRules {
		rule := item.(map[string]any)
		if strings.EqualFold(stringValue(rule, "providerId"), "zai-api") && strings.EqualFold(stringValue(rule, "modelId"), "GLM-5.3") {
			glm53Count++
			if rule["config"].(map[string]any)["enabled"] != false || rule["config"].(map[string]any)["maxOutputTokens"] != float64(2048) {
				t.Fatalf("duplicate model rule enabled a disallowed model or lost its settings: %#v", rule)
			}
		}
	}
	if glm53Count != 1 {
		t.Fatalf("case-variant duplicate built-in rules were not collapsed: count=%d rules=%#v", glm53Count, duplicateRules)
	}
	if err := stageZcodeV2ProviderConfig("", dir, filepath.Join(dir, "unsupported.json"), "", "", "glm-5.2", "", nil, true, zcodeModelPreference{}); err == nil || !strings.Contains(err.Error(), "unavailable in the native ZCode Coding Plan catalog") {
		t.Fatalf("unsupported native model did not fail clearly: %v", err)
	}
}

func TestAgyNativeCatalogPinsSameLabelAsCLI(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(settings, []byte(`{"model":"Old default","effort":"low","theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog := []byte("Fetching available models...\nclaude-old\tOld default\nclaude-picked\tClaude Picked (High)\n")
	if err := pinAgyWorkerModel(dir, catalog, "claude-pick", "high"); err == nil {
		t.Fatal("AGY started without an exact model match")
	}
	if err := pinAgyWorkerModel(dir, catalog, "claude-picked", "high"); err != nil {
		t.Fatal(err)
	}
	cfg, err := readModelConfig(settings)
	if err != nil || stringValue(cfg, "model") != "Claude Picked (High)" ||
		stringValue(cfg, "reasoningEffort") != "high" || stringValue(cfg, "effort") != "" ||
		stringValue(cfg, "theme") != "dark" {
		t.Fatalf("AGY settings do not agree with the verified CLI selection: %v, %v", cfg, err)
	}
}

func TestKimiRoutesWithNativeAliasWithoutChangingWireIDPolicy(t *testing.T) {
	if got := workerHarnessModel("kimi", "kimi-for-coding"); got != "kimi-code/kimi-for-coding" {
		t.Fatalf("wire ID did not resolve to a native alias: %q", got)
	}
	if got := workerHarnessModel("kimi", "kimi-code/k3"); got != "kimi-code/k3" {
		t.Fatalf("native alias was rewritten: %q", got)
	}
}

func TestRoutedWorkerLaunchBindings(t *testing.T) {
	for _, tc := range []struct {
		harness, model, effort string
	}{
		{"agy", "gemini-selected", "high"},
		{"codex", "gpt-selected", "xhigh"},
		{"zcode", "glm-5.3-flash", "high"},
		{"opencode", "opencode-go/selected", "max"},
		{"kimi", "kimi-code/selected", "max"},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			root := t.TempDir()
			spec, _, _ := findHarnessSpec(tc.harness)
			profile := filepath.Join(root, "profile")
			if err := spec.InitProfileDir(profile); err != nil {
				t.Fatal(err)
			}
			if tc.harness == "zcode" {
				path := filepath.Join(profile, "config.json")
				if err := os.WriteFile(path, []byte(`{"model":{"main":"zai/GLM-5.3","lite":"zai/GLM-5.3"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			layout, err := spec.BuildSandboxLayout(SandboxBuildCtx{
				RealHome: root, ProfileDir: profile, VaultPath: filepath.Join(root, "vault"),
				SessionDir: filepath.Join(root, "run"), Model: tc.model, Effort: tc.effort, BinPath: tc.harness,
				AllowedModels: []string{"GLM-5.3-Flash"},
			})
			if err != nil {
				t.Fatal(err)
			}
			args := spec.BuildLaunchArgs(LaunchOpts{
				BinPath: layout.LaunchBin, Model: tc.model, Effort: tc.effort, Task: "actual task", Autonomous: true,
			})
			switch tc.harness {
			case "agy":
				if !strings.Contains(strings.Join(args, " "), "--model gemini-selected --effort high") {
					t.Fatalf("AGY did not receive pins: %q", args)
				}
			case "codex":
				for _, resume := range []bool{false, true} {
					args := spec.BuildLaunchArgs(LaunchOpts{BinPath: layout.LaunchBin, Model: tc.model, Effort: tc.effort, Task: "task", Resume: resume})
					if !strings.Contains(strings.Join(args, " "), `-m gpt-selected -c model_reasoning_effort="xhigh"`) {
						t.Fatalf("Codex did not receive pins (resume %t): %q", resume, args)
					}
				}
			case "zcode":
				cfg, err := readModelConfig(filepath.Join(layout.StateDir, "cli", "config.json"))
				if err != nil || stringValue(cfg, "model.main") != "zai/GLM-5.3-Flash" ||
					stringValue(cfg, "model.lite") != "zai/GLM-5.3-Flash" {
					t.Fatalf("ZCode CLI config still permits the profile models: %v, %v", cfg, err)
				}
				pref := readZcodeRuntimeModel(filepath.Join(root, "run", "state"))
				if pref.ModelID != "GLM-5.3-Flash" || pref.effort() != "high" {
					t.Fatalf("ZCode provider config did not receive pins: %+v", pref)
				}
			case "opencode":
				if !slices.Contains(args, "opencode-go/selected#max") {
					t.Fatalf("OpenCode headless launch did not receive pins: %q", args)
				}
			case "kimi":
				cfg, err := readModelConfig(filepath.Join(layout.StateDir, "config.toml"))
				if err != nil || stringValue(cfg, "default_model") != tc.model || stringValue(cfg, "thinking.effort") != tc.effort {
					t.Fatalf("Kimi config did not receive pins: %v, %v", cfg, err)
				}
				if !slices.Equal(args, []string{"kimi", "--model", tc.model, "--prompt", "actual task"}) {
					t.Fatalf("Kimi task launch did not receive pins: %q", args)
				}
			}
		})
	}
}

func TestAgyThirdPartyPickerQuotaExhaustion(t *testing.T) {
	reg := defaultRegistry()
	st := PoolStatus{Accounts: []AccountStatus{{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true}}}
	gemini := &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 90, ResetTime: "2026-12-20T00:00:00Z"}}
	thirdParty := &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 0, ResetTime: "2026-12-21T00:00:00Z"}}
	snaps := map[string]AccountQuotaSnap{
		"agy-1": {
			AccountID: "agy-1", Harness: "agy", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: gemini, Gemini: gemini, ThirdParty: thirdParty},
			Models: []ModelInfoSnap{
				{ID: "gemini-4-neon-high", Group: "Gemini"},
				{ID: "claude-opus-5-5-high", Group: "Claude & GPT"},
			},
		},
	}
	policy := ResolvedSpacePolicy{
		AccountStrategy: StrategySmallestFirst, MinQuotaPct: 2, KeepFreeModelAccounts: true,
		AllowedAccounts: []string{"agy-1"}, AllowedProfiles: []string{"agy/developer"},
		EffectiveEnabledModels: map[string][]string{"agy-1": {"claude-opus-5-5-high"}},
	}
	ranked, exhausted, reset := rankAccountsForHarness(reg, st, snaps, policy, "agy", nil, nil)
	if len(ranked) != 0 || len(exhausted) != 1 || exhausted[0].Status != "exhausted" ||
		!strings.Contains(exhausted[0].Reason, "third-party") || exhausted[0].ResetTime != "2026-12-21T00:00:00Z" ||
		exhausted[0].FiveHourPct != 0 || reset != "2026-12-21T00:00:00Z" {
		t.Fatalf("only-3P exhausted: ranked=%+v exhausted=%+v reset=%q", ranked, exhausted, reset)
	}
	policy.EffectiveEnabledModels["agy-1"] = []string{"gemini-4-neon-high"}
	ranked, exhausted, reset = rankAccountsForHarness(reg, st, snaps, policy, "agy", nil, nil)
	if len(ranked) != 1 || ranked[0].AccountID != "agy-1" || len(exhausted) != 0 || reset != "" ||
		!slices.Equal(ranked[0].AvailableModels, []string{"gemini-4-neon-high"}) {
		t.Fatalf("Gemini-only Space was affected by third-party exhaustion: ranked=%+v exhausted=%+v reset=%q", ranked, exhausted, reset)
	}
}
