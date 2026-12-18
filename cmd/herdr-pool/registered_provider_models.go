package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"herdr-pool/internal/hindroute"
)

func catalogPositiveInt64(raw json.RawMessage) int64 {
	var value int64
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value < 1 {
		return 0
	}
	return value
}

func safeInputModalities(raw json.RawMessage) []string {
	var values []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return nil
	}
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, rawValue := range values {
		var value string
		if json.Unmarshal(rawValue, &value) != nil {
			continue
		}
		if (value == "text" || value == "image") && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

const registeredProviderCatalogDir = "registered-api-models"

type registeredProviderCatalogCache struct {
	BaseURL string          `json:"base_url"`
	Models  []ModelInfoSnap `json:"models"`
}

func registeredProviderCatalogPath(p Paths, providerID string) string {
	return filepath.Join(p.ConfigDir, registeredProviderCatalogDir, providerID+".json")
}

func loadRegisteredProviderCatalog(p Paths, provider apiKeyProvider) []ModelInfoSnap {
	raw, err := os.ReadFile(registeredProviderCatalogPath(p, provider.ID))
	if err != nil {
		return nil
	}
	var cache registeredProviderCatalogCache
	if json.Unmarshal(raw, &cache) != nil || cache.BaseURL != provider.BaseURL {
		return nil
	}
	models := make([]ModelInfoSnap, 0, len(cache.Models))
	for _, model := range cache.Models {
		if rawID, ok := strings.CutPrefix(model.ID, provider.ID+"/"); ok && hindroute.ValidModelID(rawID) {
			models = append(models, model)
		}
	}
	return models
}

func saveRegisteredProviderCatalog(p Paths, provider apiKeyProvider, models []ModelInfoSnap) error {
	dir := filepath.Join(p.ConfigDir, registeredProviderCatalogDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create registered provider model cache: %w", err)
	}
	data, err := json.MarshalIndent(registeredProviderCatalogCache{BaseURL: provider.BaseURL, Models: models}, "", "  ")
	if err != nil {
		return err
	}
	return p.withLock(func() error {
		return writeTextFileAtomic(registeredProviderCatalogPath(p, provider.ID), string(data)+"\n", 0600)
	})
}

func fetchRegisteredProviderCatalog(ctx context.Context, client *http.Client, endpoint, key string, provider apiKeyProvider) ([]ModelInfoSnap, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("registered provider has an invalid model catalog URL")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not connect to registered provider model catalog")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registered provider model catalog returned HTTP %d", res.StatusCode)
	}
	const maxCatalogBytes = 4 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, maxCatalogBytes+1))
	if err != nil || len(body) > maxCatalogBytes {
		return nil, fmt.Errorf("could not read registered provider model catalog")
	}
	var response struct {
		Data []struct {
			ID               string          `json:"id"`
			Name             string          `json:"name"`
			Type             string          `json:"type"`
			Group            string          `json:"group"`
			IsFree           *bool           `json:"is_free"`
			InputPricePer1M  *float64        `json:"input_price_per_1m"`
			OutputPricePer1M *float64        `json:"output_price_per_1m"`
			ContextWindow    int64           `json:"context_window"`
			MaxOutputTokens  json.RawMessage `json:"max_output_tokens"`
			InputModalities  json.RawMessage `json:"input_modalities"`
			ReasoningDefault string          `json:"reasoning_default"`
			ReasoningLevels  []string        `json:"reasoning_levels"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &response) != nil {
		return nil, fmt.Errorf("could not decode registered provider model catalog")
	}
	seen := make(map[string]bool, len(response.Data))
	models := make([]ModelInfoSnap, 0, len(response.Data))
	for _, item := range response.Data {
		if !hindroute.ValidModelID(item.ID) || strings.ContainsAny(item.ID, "{}") || strings.Contains(item.ID, key) || seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		name := strings.TrimSpace(item.Name)
		if name == "" || unsafeCatalogText(name, key) {
			name = item.ID
		}
		reasoningLevels := make([]string, 0, len(item.ReasoningLevels))
		if provider.ReasoningFormat != "" && provider.ReasoningFormat != "none" {
			for _, level := range item.ReasoningLevels {
				if !unsafeCatalogText(level, key) {
					reasoningLevels = append(reasoningLevels, level)
				}
			}
		}
		models = append(models, ModelInfoSnap{ID: provider.ID + "/" + item.ID, Name: name,
			Type: safeCatalogText(item.Type, key), Group: safeCatalogText(item.Group, key), IsFree: item.IsFree, InputPricePer1M: item.InputPricePer1M,
			OutputPricePer1M: item.OutputPricePer1M, ContextWindow: item.ContextWindow,
			MaxOutputTokens: catalogPositiveInt64(item.MaxOutputTokens), InputModalities: safeInputModalities(item.InputModalities),
			ReasoningDefault: safeCatalogText(item.ReasoningDefault, key), ReasoningLevels: reasoningLevels})
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("registered provider returned no valid models")
	}
	return models, nil
}

func unsafeCatalogText(value, key string) bool {
	lower := strings.ToLower(value)
	return key != "" && strings.Contains(value, key) || strings.Contains(lower, "{env:") || strings.Contains(lower, "{file:")
}

func safeCatalogText(value, key string) string {
	if unsafeCatalogText(value, key) {
		return ""
	}
	return value
}

func refreshRegisteredProviderCatalog(p Paths, provider apiKeyProvider, keyID string) (int, error) {
	if strings.TrimSpace(provider.BaseURL) == "" {
		return 0, fmt.Errorf("registered provider has no configured base URL")
	}
	reg, err := loadRegistry(p)
	if err != nil {
		return 0, err
	}
	cfg, err := loadAPIKeyConfig(p, provider, "")
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var lastErr error
	for _, key := range cfg.Keys {
		if keyID != "" && key.ID != keyID || keyID == "" && !key.Enabled && !key.AllowHerdr || !validAPIKey(key.APIKey) {
			continue
		}
		var proxyURL *url.URL
		if key.ProxyID != "" {
			proxy, _, found := findProxyByID(reg.Proxies, key.ProxyID)
			if !found {
				lastErr = fmt.Errorf("%s: configured proxy is missing", key.ID)
				continue
			}
			proxyURL, err = url.Parse(proxy.URL)
			if err != nil || proxyURL.Scheme == "" || proxyURL.Host == "" {
				lastErr = fmt.Errorf("%s: configured proxy is invalid", key.ID)
				continue
			}
		}
		transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		client := &http.Client{Transport: transport, Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		models, fetchErr := fetchRegisteredProviderCatalog(ctx, client, strings.TrimRight(provider.BaseURL, "/")+"/models", key.APIKey, provider)
		if fetchErr == nil && provider.BaseURL == sandbaseOfficialBaseURL {
			selected := key.EnabledModels
			if reg.sharesAPIModels(provider.ID) {
				selected = reg.sharedAPIModels(provider.ID)
			}
			enrichSandbaseModels(ctx, client, key.APIKey, provider, selected, models)
		}
		transport.CloseIdleConnections()
		if fetchErr != nil {
			lastErr = fmt.Errorf("%s: %w", key.ID, fetchErr)
			continue
		}
		if err := saveRegisteredProviderCatalog(p, provider, models); err != nil {
			return 0, err
		}
		return len(models), nil
	}
	if lastErr == nil {
		if keyID != "" {
			lastErr = fmt.Errorf("key %q was not found or has no usable credential", keyID)
		} else {
			lastErr = fmt.Errorf("add or enable a key for %s in Accounts first", provider.Label)
		}
	}
	return 0, lastErr
}

func cmdRefreshRegisteredProviderCatalog(p Paths, provider apiKeyProvider, args []string) {
	if len(args) > 1 {
		fatal("usage: herdr-pool api-keys <registered-provider> models [key-id]")
	}
	keyID := ""
	if len(args) == 1 {
		keyID = args[0]
	}
	count, err := refreshRegisteredProviderCatalog(p, provider, keyID)
	if err != nil {
		fatal("refresh %s models: %v", provider.Label, err)
	}
	printJSON(map[string]int{"models": count})
}
