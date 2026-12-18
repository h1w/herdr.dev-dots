package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"herdr-pool/internal/hindroute"
	"herdr-pool/internal/modelcards"
)

const openRouterProvider = "openrouter"

var opencodeAPIKeyProviders = []apiKeyProvider{openRouterKeys, googleStudioKeys}

type apiModelSelection struct {
	separate bool
	common   *[]string
}

func (r Registry) sharesAPIModels(provider string) bool {
	_, ok := r.apiKeyProvider(provider)
	return ok && !r.APIModelSelections[provider].separate
}

func (r Registry) apiKeyProvider(id string) (apiKeyProvider, bool) {
	provider, ok := r.APIKeyProviders[id]
	return provider, ok && provider.OpenCode
}

func (r Registry) opencodeAPIKeyProviders() []apiKeyProvider {
	providers := make([]apiKeyProvider, 0, len(r.APIKeyProviderOrder))
	for _, id := range r.APIKeyProviderOrder {
		if provider, ok := r.apiKeyProvider(id); ok {
			providers = append(providers, provider)
		}
	}
	return providers
}

func (r Registry) sharedAPIModels(provider string) []string {
	if selection := r.APIModelSelections[provider]; !selection.separate && selection.common != nil {
		return cleanModelIDList(*selection.common)
	}
	var selected []string
	for _, a := range r.OpenCodeAPIAccounts {
		if a.Provider == provider {
			selected = append(selected, a.EnabledModels...)
		}
	}
	return cleanModelIDList(selected)
}

func opencodeAPIProvider(id string) (apiKeyProvider, bool) {
	for _, provider := range opencodeAPIKeyProviders {
		if provider.ID == id {
			return provider, true
		}
	}
	return apiKeyProvider{}, false
}

func isOpencodeAPIProvider(id string) bool {
	_, ok := opencodeAPIProvider(id)
	return ok
}

func isOpencodeAPIAccount(harness, provider string) bool {
	return strings.EqualFold(strings.TrimSpace(harness), "opencode") && strings.TrimSpace(provider) != ""
}

func workerAPIModelID(provider apiKeyProvider, id string) string {
	if provider.ID == googleStudioKeys.ID {
		return googleStudioModelID(id)
	}
	if provider.ID == openRouterKeys.ID {
		raw, _ := strings.CutPrefix(id, openRouterProvider+"/")
		if raw != id {
			return raw
		}
	}
	if registeredOpencodeProvider(provider) {
		raw, ok := strings.CutPrefix(id, provider.ID+"/")
		if !ok || !hindroute.ValidModelID(raw) {
			return ""
		}
		return raw
	}
	return ""
}

func opencodeAPIAccount(provider apiKeyProvider, key APIKeyEntry) Account {
	label := strings.TrimSpace(key.Label)
	if label == "" {
		label = strings.ToUpper(key.ID)
	}
	number, _ := strconv.Atoi(strings.TrimPrefix(key.ID, provider.Prefix+"-"))
	return Account{
		ID: key.ID, Harness: "opencode", Provider: provider.ID, Number: number, Label: label,
		QuotaProject: key.QuotaProject,
		ManualOnly:   key.ManualOnly,
		HerdrPaused:  key.herdrPaused(),
		AllowHerdr:   key.AllowHerdr, ProxyID: key.ProxyID, EnabledModels: cleanModelIDList(key.EnabledModels),
		DisabledEfforts: cleanEffortMap(key.DisabledEfforts), CreatedAt: key.CreatedAt,
	}
}

func opencodeAPIModelCatalog(p Paths, provider apiKeyProvider) []ModelInfoSnap {
	if provider.ID == openRouterKeys.ID || provider.ID == googleStudioKeys.ID {
		return loadWorkerAPICatalogWithManual(p, provider)
	}
	discovered := loadRegisteredProviderCatalog(p, provider)
	byID := make(map[string]int, len(discovered))
	for i, model := range discovered {
		byID[model.ID] = i
	}
	models := append([]ModelInfoSnap(nil), discovered...)
	for _, model := range provider.Models {
		id := provider.ID + "/" + model.ID
		if i, ok := byID[id]; ok {
			// Keep manifest-authored labels and reasoning choices while retaining
			// metadata supplied by the upstream catalog.
			if model.Name != "" {
				models[i].Name = model.Name
			}
			if len(model.ReasoningLevels) != 0 {
				models[i].ReasoningLevels = slices.Clone(model.ReasoningLevels)
			}
			continue
		}
		models = append(models, ModelInfoSnap{ID: id, Name: model.Name, ReasoningLevels: slices.Clone(model.ReasoningLevels)})
	}
	return models
}

func (r Registry) routingAccounts() []Account {
	return slices.Concat(r.Accounts, r.OpenCodeAPIAccounts)
}

func (r *Registry) setOpenCodeAPIAccounts(provider apiKeyProvider, cfg APIKeyConfig) {
	if r.APIKeyProviders == nil {
		r.APIKeyProviders = map[string]apiKeyProvider{}
	}
	if _, exists := r.APIKeyProviders[provider.ID]; !exists {
		r.APIKeyProviderOrder = append(r.APIKeyProviderOrder, provider.ID)
	}
	r.APIKeyProviders[provider.ID] = provider
	if r.APIModelSelections == nil {
		r.APIModelSelections = make(map[string]apiModelSelection)
	}
	r.APIModelSelections[provider.ID] = apiModelSelection{separate: !boolDefaultTrue(cfg.ShareModels), common: cfg.SharedModels}
	r.OpenCodeAPIAccounts = slices.DeleteFunc(r.OpenCodeAPIAccounts, func(a Account) bool { return a.Provider == provider.ID })
	for _, key := range cfg.Keys {
		if key.ID != "" && strings.TrimSpace(key.APIKey) != "" {
			r.OpenCodeAPIAccounts = append(r.OpenCodeAPIAccounts, opencodeAPIAccount(provider, key))
		}
	}
}

func openRouterCatalogPath(p Paths) string {
	return workerAPICatalogPath(p, openRouterKeys)
}

func workerAPICatalogPath(p Paths, provider apiKeyProvider) string {
	return filepath.Join(p.ConfigDir, provider.ID+"-models.json")
}

func loadWorkerAPICatalog(p Paths, provider apiKeyProvider) []ModelInfoSnap {
	var models []ModelInfoSnap
	if raw, err := os.ReadFile(workerAPICatalogPath(p, provider)); err == nil {
		_ = json.Unmarshal(raw, &models)
	}
	return models
}

func saveWorkerAPICatalog(p Paths, provider apiKeyProvider, models []ModelInfoSnap) error {
	data, err := json.Marshal(models)
	if err != nil {
		return err
	}
	return p.withLock(func() error {
		return writeTextFileAtomic(workerAPICatalogPath(p, provider), string(data)+"\n", 0o600)
	})
}

func fetchOpenRouterCatalog(ctx context.Context, client *http.Client, url string) ([]ModelInfoSnap, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OpenRouter model catalog returned HTTP %d", res.StatusCode)
	}
	var index struct {
		Data []struct {
			ID, Name      string
			AliasTarget   json.RawMessage `json:"alias_target"`
			ContextLength int64           `json:"context_length"`
			Parameters    []string        `json:"supported_parameters"`
			Pricing       struct {
				Prompt     string `json:"prompt"`
				Completion string `json:"completion"`
			}
			Architecture struct {
				InputModalities  json.RawMessage `json:"input_modalities"`
				OutputModalities []string        `json:"output_modalities"`
			}
		}
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 12<<20)).Decode(&index); err != nil {
		return nil, fmt.Errorf("decode OpenRouter catalog: %w", err)
	}
	cost := func(perToken string) *float64 {
		number, err := strconv.ParseFloat(perToken, 64)
		if err != nil || number < 0 {
			return nil
		}
		number *= 1e6
		return &number
	}
	models := make([]ModelInfoSnap, 0, len(index.Data))
	seen := map[string]bool{}
	textIDs := map[string]bool{}
	aliasIDs := map[string]bool{}
	counts := map[string]int{}
	for _, entry := range index.Data {
		id := strings.TrimSpace(entry.ID)
		counts[id]++
		if id != entry.ID {
			continue
		}
		if len(entry.AliasTarget) > 0 && string(entry.AliasTarget) != "null" {
			aliasIDs[id] = true
		}
		if len(entry.Architecture.OutputModalities) == 0 || slices.Contains(entry.Architecture.OutputModalities, "text") {
			textIDs[id] = true
		}
	}
	for _, entry := range index.Data {
		id := strings.TrimSpace(entry.ID)
		if !strings.Contains(id, "/") || seen[id] ||
			(len(entry.Architecture.OutputModalities) > 0 && !slices.Contains(entry.Architecture.OutputModalities, "text")) {
			continue
		}
		seen[id] = true
		input, output := cost(entry.Pricing.Prompt), cost(entry.Pricing.Completion)
		free := strings.HasSuffix(id, ":free") || (input != nil && output != nil && *input == 0 && *output == 0)
		m := ModelInfoSnap{ID: openRouterProvider + "/" + id, Name: entry.Name, Group: "OpenRouter",
			IsFree: &free, InputPricePer1M: input, OutputPricePer1M: output, ContextWindow: entry.ContextLength,
			InputModalities: safeInputModalities(entry.Architecture.InputModalities)}
		if slices.Contains(entry.Parameters, "reasoning_effort") {
			m.ReasoningLevels = []string{"low", "medium", "high"}
		}
		var alias struct {
			Slug string `json:"slug"`
		}
		if len(entry.AliasTarget) > 0 && json.Unmarshal(entry.AliasTarget, &alias) == nil {
			target := modelcards.OpenRouterRedirect(id, alias.Slug)
			if id == entry.ID && counts[id] == 1 && target != "" && counts[target] == 1 && textIDs[target] && !aliasIDs[target] {
				m.AliasTarget = openRouterProvider + "/" + target
			}
		}
		models = append(models, m)
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("OpenRouter returned no text models")
	}
	return models, nil
}

func cmdRefreshOpenRouterCatalog(p Paths) {
	url := openRouterKeys.BaseURL + "/models"
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	models, err := fetchOpenRouterCatalog(ctx, http.DefaultClient, url)
	if err != nil {
		fatal("refresh OpenRouter models: %v", err)
	}
	if err := saveWorkerAPICatalog(p, openRouterKeys, models); err != nil {
		fatal("save OpenRouter models: %v", err)
	}
	printJSON(map[string]int{"models": len(models)})
}

func workerAPISnapshot(acc AccountStatus, provider apiKeyProvider) AccountQuotaSnap {
	snap := AccountQuotaSnap{
		AccountID: acc.ID, Harness: acc.Harness, APIKeyAccount: true, Status: "ok", PlanType: provider.ID, Models: acc.CatalogModels,
	}
	if acc.Provider == provider.ID {
		snap.ModelCooldowns = acc.ModelCooldowns
	}
	if len(snap.Models) == 0 {
		snap.Status = "unavailable"
		snap.Error = provider.Label + " model catalog not loaded; refresh it in Accounts → API Keys"
	}
	return snap
}
