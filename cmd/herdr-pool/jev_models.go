package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type jevCatalogModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func jevModelsEndpoint(provider string) string {
	switch provider {
	case JevProviderTypesafe:
		return "https://api.typesafe.ai/v1/models"
	case JevProviderOpencodeZen:
		return "https://opencode.ai/inference/v1/models"
	case JevProviderOpencodeGo:
		return "https://opencode.ai/inference/go/v1/models"
	default:
		return ""
	}
}

func fetchJevModels(ctx context.Context, client *http.Client, endpoint string, backend JevResolvedBackend) ([]jevCatalogModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if backend.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+backend.apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &jevHTTPError{status: resp.StatusCode, text: fmt.Sprintf("%s model catalog returned HTTP %d", backend.Provider, resp.StatusCode)}
	}

	var data struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&data); err != nil {
		return nil, fmt.Errorf("decode %s model catalog: %w", backend.Provider, err)
	}

	seen := map[string]bool{}
	var models []jevCatalogModel
	add := func(id, name string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		name = strings.TrimSpace(name)
		if name == "" {
			name = id
		}
		models = append(models, jevCatalogModel{ID: id, Name: name})
	}
	if backend.Provider == JevProviderTypesafe {
		for _, model := range data.Models {
			add(model.Name, model.Name)
		}
	} else {
		for _, model := range data.Data {
			// The OpenCode list includes chat models; only System One models can answer JEV requests.
			if model.Type == "decision" || (model.Type == "" && strings.HasPrefix(model.ID, "jev-")) {
				add(model.ID, model.Name)
			}
		}
	}
	if len(models) == 0 {
		return nil, errors.New("provider returned no System One models")
	}
	return models, nil
}

func fetchJevCatalog(ctx context.Context, backend JevResolvedBackend, endpointFor func(JevResolvedBackend) string) (JevResolvedBackend, []jevCatalogModel, error) {
	var chosen JevResolvedBackend
	var models []jevCatalogModel
	err := tryJevBackends(ctx, backend, func(ctx context.Context, candidate JevResolvedBackend) error {
		endpoint := endpointFor(candidate)
		if endpoint == "" {
			return fmt.Errorf("no model catalog for JEV provider %q", candidate.Provider)
		}
		client := makeJevHTTPClient(candidate.proxyURL, 8*time.Second)
		found, fetchErr := fetchJevModels(ctx, client, endpoint, candidate)
		if fetchErr != nil {
			return fetchErr
		}
		chosen, models = candidate, found
		return nil
	})
	return chosen, models, err
}

func refreshJevCatalog(p Paths, reg Registry) {
	backend, err := resolveJevRoute(p, reg, false)
	if err != nil {
		fatal("%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	chosen, models, err := fetchJevCatalog(ctx, backend, func(candidate JevResolvedBackend) string {
		return jevModelsEndpoint(candidate.Provider)
	})
	if err != nil {
		fatal("refresh JEV models: %v", err)
	}
	printJSON(map[string]any{"provider": chosen.Provider, "models": models})
}
