package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"herdr-pool/shared/commandcode"
)

const commandCodeTokenEnv = "HERDR_COMMANDCODE_TOKEN"

// A launch gets only the intersection of this account's live catalog, quota
// and enabled Space models/efforts. Keys are raw IDs inside the provider.
type commandCodeRuntime struct {
	baseURL string
	models  map[string]ModelInfoSnap
}

func commandCodeModels(account string, snap AccountQuotaSnap, policy ResolvedSpacePolicy, freeOnly bool) map[string]ModelInfoSnap {
	models := make(map[string]ModelInfoSnap)
	if snap.Status != "ok" || !isCommandCodeAuthProvider(snap.Provider) || !slices.Contains(policy.AllowedAccounts, account) {
		return models
	}
	allowed := extractUsableModelsForAccount("opencode", account, snap, policy, freeOnly)
	for _, m := range snap.Models {
		id, ok := commandcode.RawID(m.ID)
		if !ok || !slices.Contains(allowed, m.ID) || commandcode.Endpoint(m.SupportedEndpoints) == "" {
			continue
		}
		m.ReasoningLevels, _ = allowedReasoningLevelsForAccount(policy, account, "opencode", m.ID, m)
		models[id] = m
	}
	return models
}

func commandCodeEffortBody(endpoint, effort string) map[string]any {
	switch endpoint {
	case commandcode.Messages:
		if effort == "off" {
			return map[string]any{"thinking": map[string]string{"type": "disabled"}}
		}
		return map[string]any{
			"thinking":      map[string]string{"type": "adaptive"},
			"output_config": map[string]string{"effort": effort},
		}
	case commandcode.Responses:
		return map[string]any{"reasoning": map[string]string{"effort": effort}}
	default:
		return map[string]any{"reasoning_effort": effort}
	}
}

func commandCodeNativeModel(rawID string, m ModelInfoSnap) (map[string]any, error) {
	endpoint := commandcode.Endpoint(m.SupportedEndpoints)
	pkg := "@opencode/ai/providers/openai-compatible"
	switch endpoint {
	case commandcode.Messages:
		pkg = "@opencode/ai/providers/anthropic-compatible"
	case commandcode.Responses:
		pkg += "/responses"
	case commandcode.Chat:
	default:
		return nil, errors.New("unsupported Command Code model endpoint")
	}
	input := []string{"text"}
	for _, mode := range m.InputModalities {
		if mode == "file" {
			mode = "pdf"
		}
		if (mode == "image" || mode == "pdf") && !slices.Contains(input, mode) {
			input = append(input, mode)
		}
	}
	variants := make([]map[string]any, 0, len(m.ReasoningLevels))
	for _, level := range m.ReasoningLevels {
		if !commandcode.ValidEffort(level) {
			return nil, fmt.Errorf("unknown Command Code reasoning effort on %s", m.ID)
		}
		variants = append(variants, map[string]any{"id": level, "body": commandCodeEffortBody(endpoint, level)})
	}
	name := m.Name
	if name == "" {
		name = rawID
	}
	cfg := map[string]any{
		"name": name, "modelID": rawID, "package": pkg,
		"capabilities": map[string]any{
			"tools": true, "input": input, "output": []string{"text"},
			// Suppress the adapter's inferred variants. Efforts such as
			// off, max and xhigh mean different things on different models.
			"reasoning": map[string]bool{"supported": len(variants) > 0},
		},
		"variants": variants,
	}
	// OpenCode can also use its unlabelled default in the native picker
	// and on background requests. Give it an allowed effort as well.
	if len(variants) > 0 {
		cfg["body"] = variants[0]["body"]
	}
	if m.ContextWindow > 0 {
		limit := map[string]int64{"context": m.ContextWindow}
		if m.MaxOutputTokens > 0 {
			limit["output"] = m.MaxOutputTokens
		}
		cfg["limit"] = limit
	}
	if m.InputPricePer1M != nil && m.OutputPricePer1M != nil {
		cfg["cost"] = map[string]any{"input": *m.InputPricePer1M, "output": *m.OutputPricePer1M}
	}
	return cfg, nil
}

func (runtime *commandCodeRuntime) stage(path string, layout *SandboxLayout, configDir string) error {
	if runtime.baseURL == "" || len(runtime.models) == 0 {
		return errors.New("no authorized Command Code models")
	}
	cfg, err := readJSONMapFile(path)
	if err != nil {
		return err
	}
	models := make(map[string]any, len(runtime.models))
	for rawID, m := range runtime.models {
		native, err := commandCodeNativeModel(rawID, m)
		if err != nil {
			return err
		}
		models[rawID] = native
	}
	// The provider in models.dev can list obsolete IDs, omit new models or
	// use a different wire protocol. Use only our per-account live view and
	// do not import provider settings or credentials from the source profile.
	const emptyCatalog = "herdr-models.json"
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), emptyCatalog), []byte("{}\n"), 0o600); err != nil {
		return err
	}
	layout.ExtraEnv = append(layout.ExtraEnv,
		"OPENCODE_MODELS_PATH="+filepath.Join(configDir, emptyCatalog),
		"OPENCODE_DISABLE_MODELS_FETCH=1",
	)
	delete(cfg, "provider")
	delete(cfg, "enabled_providers")
	delete(cfg, "disabled_providers")
	delete(cfg, "small_model")
	cfg["providers"] = map[string]any{commandcode.Provider: map[string]any{
		"name": "Command Code", "package": "@opencode/ai/providers/openai-compatible",
		"settings": map[string]string{"baseURL": runtime.baseURL, "apiKey": "{env:" + commandCodeTokenEnv + "}"},
		"models":   models,
	}}
	policies, _ := cfg["policies"].([]any)
	cfg["policies"] = append(policies,
		map[string]string{"action": "provider.use", "resource": "*", "effect": "deny"},
		map[string]string{"action": "provider.use", "resource": commandcode.Provider, "effect": "allow"},
	)
	return writeJSONMapFileAtomic(path, cfg, 0o600)
}
