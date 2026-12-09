package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOrchestratorRestagesOnlyModelPreferences(t *testing.T) {
	for _, tc := range []struct {
		harness, profileConfig, runtimeConfig, selected, model, effort string
	}{
		{
			"agy", "settings.json", "agy-cli/settings.json",
			`{"model":"Claude Opus 5.5 (High)","reasoningEffort":"high","oldLaunchOnly":true}`,
			"Claude Opus 5.5 (High)", "high",
		},
		{
			"codex", "config.toml", "codex/config.toml",
			"model = 'gpt-6.2-sol'\nmodel_reasoning_effort = 'xhigh'\noldLaunchOnly = true\n",
			"gpt-6.2-sol", "xhigh",
		},
		{
			"zcode", "provider_config.json", "zcode/v2/provider_config.json",
			`{"config":{"defaultModelSelection":{"providerId":"zai-api","modelId":"GLM-5.3-Flash","options":{"reasoningLevel":"high"}},"oldLaunchOnly":true}}`,
			"zai/GLM-5.3-Flash", "high",
		},
		{
			"opencode", "opencode.json", opencodeTUIState + "/model.json",
			`{"recent":[{"providerID":"opencode-go","modelID":"glm-5.3"}],"variant":{"opencode-go/glm-5.3":"high"}}`,
			"opencode-go/glm-5.3", "high",
		},
		{
			"kimi", "config.toml", "kimi-code/config.toml",
			"default_model = 'kimi-code/kimi-for-coding'\noldLaunchOnly = true\n[thinking]\nenabled = false\neffort = 'max'\nkeep = 'oldLaunchOnly'\n",
			"kimi-code/kimi-for-coding", "max",
		},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			base := t.TempDir()
			spec, _, _ := findHarnessSpec(tc.harness)
			shared := orchestratorStateRoot(Paths{DataDir: base}, "space-a", "", tc.harness)
			ctx := SandboxBuildCtx{
				RealHome: filepath.Join(base, "home"), ProfileDir: filepath.Join(base, "profile"),
				VaultPath: filepath.Join(base, "account-a"), BinPath: "/bin/true",
			}
			build := func(run, root string) *SandboxLayout {
				t.Helper()
				ctx.SessionDir = filepath.Join(base, run)
				ctx.OrchestratorStateRoot = root
				layout, err := spec.BuildSandboxLayout(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return layout
			}
			build("first", shared)

			runtimeFile := filepath.Join(shared, tc.runtimeConfig)
			if err := os.WriteFile(runtimeFile, []byte(tc.selected), 0o600); err != nil {
				t.Fatal(err)
			}
			profileFile := filepath.Join(ctx.ProfileDir, tc.profileConfig)
			profileRaw, err := os.ReadFile(profileFile)
			if err != nil {
				t.Fatal(err)
			}
			// Edit the profile between launches. These changes must win over the
			// previous launch's runtime settings (except for model preferences).
			var updated any = "newProfileValue"
			if filepath.Ext(profileFile) == ".json" {
				obj, err := readJSONMapFile(profileFile)
				if err != nil {
					t.Fatal(err)
				}
				obj["profileSetting"] = updated
				err = writeJSONMapFileAtomic(profileFile, obj, 0o600)
				if err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(profileFile, append([]byte("profileSetting = 'newProfileValue'\n"), profileRaw...), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx.VaultPath = filepath.Join(base, "account-b")
			second := build("second", shared)
			model, effort := readOrchestratorModelDefaults(shared, tc.harness)
			if model != tc.model || effort != tc.effort {
				t.Fatalf("reopened with model %q / effort %q; want %q / %q", model, effort, tc.model, tc.effort)
			}
			rebuiltConfig := runtimeFile
			if tc.harness == "opencode" {
				rebuiltConfig = filepath.Join(ctx.SessionDir, "state", "opencode-cfg", "opencode.json")
				var uiMount bool
				for _, m := range second.Mounts {
					uiMount = uiMount || (m.Src == filepath.Dir(runtimeFile) &&
						m.Dst == filepath.Join(ctx.RealHome, ".local", "state", "opencode") && !m.ReadOnly)
				}
				if !uiMount {
					t.Fatal("OpenCode model state is not writable at the native state path")
				}
				if model, effort := readOpencodeProfileModel(filepath.Dir(rebuiltConfig)); model != tc.model || effort != tc.effort {
					t.Fatalf("OpenCode staged model = %s, effort = %s", model, effort)
				}
			}
			raw, err := os.ReadFile(rebuiltConfig)
			if err != nil || !strings.Contains(string(raw), "newProfileValue") || strings.Contains(string(raw), "oldLaunchOnly") {
				t.Fatalf("incorrect restaged config: %s (%v)", raw, err)
			}
			if tc.harness == "kimi" {
				if cfg := readOrchestratorConfig(shared, "kimi"); configValue(cfg, "thinking.enabled") != false {
					t.Fatal("Kimi thinking switch must retain explicit false")
				}
			}
			otherRoot := orchestratorStateRoot(Paths{DataDir: base}, "space-b", "", tc.harness)
			other := build("other", otherRoot)
			worker := build("worker", "")
			if model, _ := readOrchestratorModelDefaults(otherRoot, tc.harness); model == tc.model {
				t.Fatal("model preference leaked into another Space")
			}
			for _, m := range worker.Mounts {
				if strings.HasPrefix(m.Src, shared+string(filepath.Separator)) {
					t.Fatal("worker mounted an orchestrator preference directory")
				}
			}
			if other.StateDir == worker.StateDir || worker.StateDir == second.StateDir {
				t.Fatal("worker reused another session's state")
			}
		})
	}
}

func TestKimiProfilePromptIsAppliedAndClearedAcrossOrchestratorLaunches(t *testing.T) {
	dir := t.TempDir()
	ctx := SandboxBuildCtx{
		RealHome: filepath.Join(dir, "home"), ProfileDir: filepath.Join(dir, "profile"),
		VaultPath: filepath.Join(dir, "vault"), SessionDir: filepath.Join(dir, "first"),
		OrchestratorStateRoot: filepath.Join(dir, "persistent"), BinPath: "/bin/true",
		SystemPrompt: "Role marker from the current Kimi profile.",
	}
	layout, err := buildKimiSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	systemPath := filepath.Join(layout.StateDir, "SYSTEM.md")
	raw, err := os.ReadFile(systemPath)
	if err != nil || !strings.Contains(string(raw), ctx.SystemPrompt) || !strings.Contains(string(raw), "${base_prompt}") {
		t.Fatalf("Kimi profile or built-in prompt missing: %q, %v", raw, err)
	}

	ctx.SessionDir = filepath.Join(dir, "second")
	ctx.SystemPrompt = ""
	if _, err := buildKimiSandboxLayout(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(systemPath); !os.IsNotExist(err) {
		t.Fatalf("cleared profile must not leave the previous prompt: %v", err)
	}
}
