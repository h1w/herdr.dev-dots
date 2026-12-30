// Package hindroute defines the on-disk contract shared by Herdr Pool and its
// Hindsight sidecar. It contains no credentials.
package hindroute

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

const (
	PriorityFile     = "hindsight-model-priority.json"
	ProvidersFile    = "hindsight-api-providers.json"
	ManualModelsFile = "manual-api-models.json"
)

type Entry struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Effort   string `json:"effort,omitempty"`
	Enabled  bool   `json:"enabled"`
}

type Priority struct {
	Revision int64   `json:"revision"`
	Entries  []Entry `json:"entries"`
}

// ReadPriority distinguishes no saved policy (legacy defaults) from a saved
// empty list (no models). Writers must replace the file atomically.
func ReadPriority(configDir string) (Priority, bool, error) {
	raw, err := os.ReadFile(filepath.Join(configDir, PriorityFile))
	if errors.Is(err, os.ErrNotExist) {
		return Priority{}, false, nil
	}
	if err != nil {
		return Priority{}, false, err
	}
	var p Priority
	if err := json.Unmarshal(raw, &p); err != nil {
		return Priority{}, true, fmt.Errorf("parse %s: %w", PriorityFile, err)
	}
	if p.Revision <= 0 || p.Entries == nil {
		return Priority{}, true, fmt.Errorf("%s requires a positive revision and an entries array", PriorityFile)
	}
	seen := make(map[string]bool, len(p.Entries))
	for i, entry := range p.Entries {
		if strings.TrimSpace(entry.ID) == "" || seen[entry.ID] || !providerID.MatchString(entry.Provider) || strings.TrimSpace(entry.Model) == "" {
			return Priority{}, true, fmt.Errorf("%s: invalid entry at position %d", PriorityFile, i+1)
		}
		seen[entry.ID] = true
	}
	return p, true, nil
}

type APIProvider struct {
	ID              string  `json:"id"`
	Label           string  `json:"label"`
	BaseURL         string  `json:"base_url"`
	ReasoningFormat string  `json:"reasoning_format,omitempty"`
	Models          []Model `json:"models"`
}

const (
	GoogleAIStudioID    = "google-ai-studio"
	GoogleAIStudioLabel = "Google AI Studio"
	GoogleGeminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"
)

func GoogleAIStudio() APIProvider {
	return APIProvider{ID: GoogleAIStudioID, Label: GoogleAIStudioLabel,
		BaseURL: GoogleGeminiBaseURL + "/openai", ReasoningFormat: "none"}
}

// ChatAPIProviders includes first-class shared key providers and optional
// adapters from the manifest. The built-in routes survive a broken manifest.
func ChatAPIProviders(configDir string) ([]APIProvider, error) {
	registered, err := Providers(configDir)
	return append([]APIProvider{GoogleAIStudio()}, registered...), err
}

type Model struct {
	ID              string   `json:"id"`
	Name            string   `json:"name,omitempty"`
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`
}

var providerID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)

// Providers returns API-key providers registered for OpenAI-compatible chat in
// addition to the built-in Go, Zen and OpenRouter adapters. Each uses the
// corresponding Accounts key file (<id>.json); the registry holds no keys.
func Providers(configDir string) ([]APIProvider, error) {
	raw, err := os.ReadFile(filepath.Join(configDir, ProvidersFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var reg struct {
		Providers []APIProvider `json:"providers"`
	}
	if err := json.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ProvidersFile, err)
	}
	used := map[string]bool{
		"go": true, "zen": true, "openrouter": true, "commandcode": true, ZcodeProvider: true, "typesafe": true,
		GoogleAIStudioID: true, GoogleAIStudioID + "-models": true, "openrouter-models": true,
		"accounts": true, "opencode-router": true,
		"hindsight-model-priority": true, "hindsight-api-providers": true,
		"manual-api-models": true,
	}
	for i := range reg.Providers {
		p := &reg.Providers[i]
		if !providerID.MatchString(p.ID) || used[p.ID] || strings.TrimSpace(p.Label) == "" {
			return nil, fmt.Errorf("%s: invalid or duplicate provider at position %d", ProvidersFile, i+1)
		}
		used[p.ID] = true
		base, err := url.Parse(p.BaseURL)
		if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Hostname() == "" || base.User != nil || base.ForceQuery || base.RawQuery != "" || base.Fragment != "" {
			return nil, fmt.Errorf("%s: invalid base_url for %s", ProvidersFile, p.ID)
		}
		p.BaseURL = strings.TrimRight(p.BaseURL, "/")
		switch p.ReasoningFormat {
		case "", "none", "openai", "openrouter":
		default:
			return nil, fmt.Errorf("%s: unsupported reasoning_format for %s", ProvidersFile, p.ID)
		}
		models := map[string]bool{}
		for j := range p.Models {
			m := &p.Models[j]
			if strings.TrimSpace(m.ID) == "" || models[m.ID] {
				return nil, fmt.Errorf("%s: invalid or duplicate model for %s", ProvidersFile, p.ID)
			}
			models[m.ID] = true
			if m.Name == "" {
				m.Name = m.ID
			}
			if p.ReasoningFormat == "" || p.ReasoningFormat == "none" {
				m.ReasoningLevels = nil
			}
		}
	}
	return reg.Providers, nil
}

// ValidModelID rejects values which the comma-separated routing CLI cannot
// represent unambiguously while retaining provider namespaces and colons.
func ValidModelID(id string) bool {
	return id != "" && len(id) <= 256 && strings.TrimSpace(id) == id && !strings.ContainsAny(id, ",#") &&
		!strings.ContainsFunc(id, unicode.IsControl)
}

var legacyModels = [...]string{
	"go:beam-contributor",
	"go:subq-savant-1.4-free",
	"go:iceman-contributor-free",
	"zen:deepseek-v4.1-flash-free",
	"zen:mimo-v2.6-flash-free",
	"zen:hy4-flash-free",
	"zen:nemotron-3.5-super-vl-free",
	"zen:flint-40b-free",
	"zen:iceman-free",
	"zen:nemotron-3.5-lightning-free",
	"zen:seaglass-alpha-free",
	"openrouter:nvidia/nemotron-3.5-super-vl:free",
	"openrouter:particle-ai/particle-1:free",
	"openrouter:google/gemma-4-31b-it:free",
	"openrouter:nvidia/nemotron-3-ultra-550b-a55b:free",
	"openrouter:recursive/flint-v1.1:free",
	"openrouter:google/gemma-4-26b-a4b-it:free",
	"openrouter:nvidia/nemotron-3.5-lightning:free",
	"openrouter:nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free",
}

// LegacyEntries converts the old list (including aliases and per-source
// switches) into editable rows without discarding any disabled entries.
func LegacyEntries(specs []string, goEnabled, zenEnabled, orEnabled bool) []Entry {
	enabled := map[string]bool{"go": goEnabled, "zen": zenEnabled, "openrouter": orEnabled}
	parse := func(specs []string) []Entry {
		seen := map[string]bool{}
		out := make([]Entry, 0, len(specs))
		for _, raw := range specs {
			for _, spec := range strings.Split(raw, ",") {
				spec = strings.TrimSpace(spec)
				if spec == "" {
					continue
				}
				provider, model := "go", spec
				if prefix, tail, found := strings.Cut(spec, ":"); found && strings.TrimSpace(tail) != "" {
					prefix = strings.ToLower(strings.TrimSpace(prefix))
					if prefix == "or" {
						prefix = "openrouter"
					}
					if _, ok := enabled[prefix]; ok {
						provider, model = prefix, strings.TrimSpace(tail)
					}
				}
				key := provider + ":" + model
				if seen[key] {
					continue
				}
				seen[key] = true
				out = append(out, Entry{ID: key, Provider: provider, Model: model, Enabled: enabled[provider]})
			}
		}
		return out
	}
	if entries := parse(specs); len(entries) != 0 {
		return entries
	}
	return parse(legacyModels[:])
}
