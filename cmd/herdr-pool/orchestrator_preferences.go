package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Only copy the preferences a harness's model picker writes. The rest of the
// runtime config must come from the current profile and account on every launch.
func orchestratorConfigKeys(harness string) []string {
	switch harness {
	case "agy":
		// AGY stores the selected reasoning variant in the model label.
		return []string{"model", "effort", "reasoningEffort"}
	case "codex":
		return []string{"model", "model_reasoning_effort"}
	case "kimi":
		return []string{"default_model", "default_thinking", "thinking.enabled", "thinking.effort", "thinking.mode"}
	}
	return nil
}

func runtimeConfigPath(harness string) string {
	switch harness {
	case "agy":
		return filepath.Join("agy-cli", "settings.json")
	case "codex", "kimi":
		dir := harness
		if harness == "kimi" {
			dir = "kimi-code"
		}
		return filepath.Join(dir, "config.toml")
	}
	return ""
}

func configValue(obj map[string]any, key string) any {
	if table, field, nested := strings.Cut(key, "."); nested {
		obj, _ = obj[table].(map[string]any)
		key = field
	}
	return obj[key]
}

func setConfigValue(obj map[string]any, key string, value any) {
	if table, field, nested := strings.Cut(key, "."); nested {
		child, _ := obj[table].(map[string]any)
		if child == nil {
			child = map[string]any{}
			obj[table] = child
		}
		obj, key = child, field
	}
	obj[key] = value
}

func stringValue(obj map[string]any, key string) string {
	s, _ := configValue(obj, key).(string)
	return strings.TrimSpace(s)
}

func readModelConfig(path string) (map[string]any, error) {
	if filepath.Ext(path) == ".json" {
		return readJSONMapFile(path)
	}
	out := map[string]any{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err := toml.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func writeModelConfig(path string, obj map[string]any) error {
	if filepath.Ext(path) == ".json" {
		return writeJSONMapFileAtomic(path, obj, 0o600)
	}
	raw, err := toml.Marshal(obj)
	if err != nil {
		return err
	}
	return writeTextFileAtomic(path, string(raw), 0o600)
}

func readOrchestratorConfig(root, harness string) map[string]any {
	if root == "" || runtimeConfigPath(harness) == "" {
		return nil
	}
	obj, err := readModelConfig(filepath.Join(root, runtimeConfigPath(harness)))
	if err != nil {
		return nil
	}
	return obj
}

func stageModelConfig(src, dst, harness string, previous map[string]any) (string, int64, error) {
	prefs := map[string]any{}
	for _, key := range orchestratorConfigKeys(harness) {
		switch v := configValue(previous, key).(type) {
		case string:
			prefs[key] = v
		case bool:
			if key == "default_thinking" || key == "thinking.enabled" {
				prefs[key] = v
			}
		}
	}
	if len(prefs) == 0 {
		return copyFileWithMode(src, dst, 0o600)
	}
	obj, err := readModelConfig(src)
	if err != nil {
		return "", 0, fmt.Errorf("read profile config: %w", err)
	}
	for key, val := range prefs {
		setConfigValue(obj, key, val)
	}
	if err := writeModelConfig(dst, obj); err != nil {
		return "", 0, err
	}
	hash, mod, _ := fileSHA256AndMod(dst)
	return hash, mod, nil
}

type zcodeModelPreference struct {
	ProviderID string `json:"providerId"`
	ModelID    string `json:"modelId"`
	Options    *struct {
		ReasoningLevel string `json:"reasoningLevel,omitempty"`
	} `json:"options,omitempty"`
}

func readZcodeRuntimeModel(root string) zcodeModelPreference {
	if root == "" {
		return zcodeModelPreference{}
	}
	selection := readZcodeProviderSelection(filepath.Join(root, "zcode", "v2", "provider_config.json"))
	if selection.ProviderID == "" {
		return zcodeModelPreference{}
	}
	return selection
}

func readZcodeProviderSelection(path string) zcodeModelPreference {
	raw, err := os.ReadFile(path)
	if err != nil {
		return zcodeModelPreference{}
	}
	var doc struct {
		Config struct {
			Selection zcodeModelPreference `json:"defaultModelSelection"`
		} `json:"config"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return zcodeModelPreference{}
	}
	selection := doc.Config.Selection
	selection.ModelID = strings.TrimSpace(selection.ModelID)
	selection.ProviderID = strings.TrimSpace(selection.ProviderID)
	if selection.ModelID == "" {
		return zcodeModelPreference{}
	}
	return selection
}

func (pref zcodeModelPreference) effort() string {
	if pref.Options != nil {
		return pref.Options.ReasoningLevel
	}
	return ""
}

func (pref zcodeModelPreference) model() string {
	if pref.ModelID == "" {
		return ""
	}
	provider := pref.ProviderID
	switch provider {
	case zcodeTemplateZaiID, "account:zai-individual-coding-plan":
		provider = "zai"
	case zcodeTemplateBigModelID, "account:bigmodel-individual-coding-plan":
		provider = "bigmodel"
	}
	return provider + "/" + pref.ModelID
}

const opencodeTUIState = "opencode-state"

func readOpencodeRuntimeModel(root string) (string, string) {
	if root == "" {
		return "", ""
	}
	raw, err := os.ReadFile(filepath.Join(root, opencodeTUIState, "model.json"))
	if err != nil {
		return "", ""
	}
	var state struct {
		Recent []struct {
			ProviderID string `json:"providerID"`
			ModelID    string `json:"modelID"`
			Variant    string `json:"variant"`
		} `json:"recent"`
		Variant map[string]string `json:"variant"`
	}
	if json.Unmarshal(raw, &state) != nil {
		return "", ""
	}
	for _, recent := range state.Recent {
		if recent.ProviderID != "" && recent.ModelID != "" {
			model := recent.ProviderID + "/" + recent.ModelID
			variant, ok := state.Variant[model]
			if !ok {
				variant = recent.Variant
			}
			if variant == "default" {
				variant = ""
			}
			return model, variant
		}
	}
	return "", ""
}

func readOrchestratorModelDefaults(root, harness string) (string, string) {
	switch harness {
	case "agy":
		cfg := readOrchestratorConfig(root, harness)
		effort := stringValue(cfg, "effort")
		if effort == "" {
			effort = stringValue(cfg, "reasoningEffort")
		}
		return stringValue(cfg, "model"), effort
	case "codex":
		cfg := readOrchestratorConfig(root, harness)
		return stringValue(cfg, "model"), stringValue(cfg, "model_reasoning_effort")
	case "zcode":
		pref := readZcodeRuntimeModel(root)
		return pref.model(), pref.effort()
	case "opencode":
		return readOpencodeRuntimeModel(root)
	case "kimi":
		cfg := readOrchestratorConfig(root, harness)
		return stringValue(cfg, "default_model"), stringValue(cfg, "thinking.effort")
	}
	return "", ""
}

// AGY settings use the picker label and ZCode keeps a provider-qualified
// selection. The account model catalog may use a different ID for the same model.
func profileModelForAccount(profile ProfileInfo, snap AccountQuotaSnap) string {
	model := strings.TrimSpace(profile.DefaultModel)
	if !profile.Orchestrator || model == "" {
		return model
	}
	if _, id, ok := matchAccountModel(profile.Harness, snap, model); ok {
		return id
	}
	if profile.Harness == "agy" {
		for _, available := range snap.Models {
			if strings.EqualFold(strings.TrimSpace(available.Name), model) {
				return formatAccountModelID(profile.Harness, available)
			}
		}
	}
	return model
}
