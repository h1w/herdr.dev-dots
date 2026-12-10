package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWorkerModelPolicyForEveryHarness(t *testing.T) {
	for _, spec := range harnessSpecs {
		t.Run(spec.Meta.ID, func(t *testing.T) {
			account := spec.Meta.ID + "-1"
			catalog := AccountQuotaSnap{
				Status: "ok",
				Models: []ModelInfoSnap{
					{ID: "previous", IsFree: boolPtr(true)},
					{ID: "selected", IsFree: boolPtr(true), ReasoningLevels: []string{"low", "high"}, ReasoningDefault: "low"},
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
