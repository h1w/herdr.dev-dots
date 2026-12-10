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
)

const openRouterProvider = "openrouter"

var opencodeAPIKeyProviders = []apiKeyProvider{openRouterKeys, googleStudioKeys}

type apiModelSelection struct {
	separate bool
	common   *[]string
}

func (r Registry) sharesAPIModels(provider string) bool {
	return isOpencodeAPIProvider(provider) && !r.APIModelSelections[provider].separate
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

func workerAPIModelID(provider apiKeyProvider, id string) string {
	if provider == googleStudioKeys {
		return googleStudioModelID(id)
	}
	if provider == openRouterKeys {
		raw, _ := strings.CutPrefix(id, openRouterProvider+"/")
		if raw != id {
			return raw
		}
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
		AllowHerdr: key.AllowHerdr, ProxyID: key.ProxyID, EnabledModels: cleanModelIDList(key.EnabledModels),
		DisabledEfforts: cleanEffortMap(key.DisabledEfforts), CreatedAt: key.CreatedAt,
	}
}

func (r Registry) routingAccounts() []Account {
	return slices.Concat(r.Accounts, r.OpenCodeAPIAccounts)
}

func (r *Registry) setOpenCodeAPIAccounts(provider apiKeyProvider, cfg APIKeyConfig) {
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
			ContextLength int64    `json:"context_length"`
			Parameters    []string `json:"supported_parameters"`
			Pricing       struct {
				Prompt     string `json:"prompt"`
				Completion string `json:"completion"`
			}
			Architecture struct {
				OutputModalities []string `json:"output_modalities"`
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
			IsFree: &free, InputPricePer1M: input, OutputPricePer1M: output, ContextWindow: entry.ContextLength}
		if slices.Contains(entry.Parameters, "reasoning_effort") {
			m.ReasoningLevels = []string{"low", "medium", "high"}
		}
		models = append(models, m)
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("OpenRouter returned no text models")
	}
	return models, nil
}

func cmdRefreshOpenRouterCatalog(p Paths) {
	const url = "https://openrouter.ai/api/v1/models"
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
		AccountID: acc.ID, Harness: acc.Harness, Status: "ok", PlanType: provider.ID, Models: acc.CatalogModels,
	}
	if len(snap.Models) == 0 {
		snap.Status = "unavailable"
		snap.Error = provider.Label + " model catalog not loaded; refresh it in Accounts → API Keys"
	}
	return snap
}
