package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"herdr-pool/internal/hindroute"
)

// The two decision tasks share credentials and discovery, never their priorities.
func jevPriorityFile(cards bool) string {
	if cards {
		return "jev-cards-priority.json"
	}
	return "jev-router-priority.json"
}

func jevPriorityFor(p Paths, reg Registry, cards bool) (hindroute.Priority, error) {
	name := jevPriorityFile(cards)
	data, err := os.ReadFile(filepath.Join(p.ConfigDir, name))
	if errors.Is(err, os.ErrNotExist) {
		// Seed the existing router only until the first save. In particular a saved
		// [] must stay empty. New background work starts with a free model only.
		e := hindroute.Entry{ID: "jev-default", Provider: JevProviderOpencodeZen, Model: defaultOpencodeZenJevModel, Enabled: true}
		if !cards {
			cfg := normalizeGlobalDefaults(reg.Defaults, reg.Proxies).JevConfig
			provider := cfg.Provider
			if provider == JevProviderAuto || provider == "" {
				// Pick the initial legacy provider from configured sources,
				// independent of enabled flags. Turning off all its keys must
				// not activate a different provider outside the visible list.
				keys, keyErr := loadAPIKeyConfig(p, typesafeKeys, cfg.TypesafeKey)
				if keyErr != nil {
					return hindroute.Priority{}, keyErr
				}
				provider = JevProviderOpencodeZen
				if len(keys.Keys) > 0 || keys.OverrideEnabled || strings.TrimSpace(os.Getenv(typesafeKeys.Env)) != "" {
					provider = JevProviderTypesafe
				}
			}
			switch provider {
			case JevProviderOpencodeGo:
				e.Provider, e.Model = provider, defaultOpencodeGoJevModel
			case JevProviderTypesafe:
				e.Provider, e.Model = provider, defaultTypesafeJevModel
			}
			if cfg.Model != "" {
				e.Model = cfg.Model
			}
		}
		return hindroute.Priority{Entries: []hindroute.Entry{e}}, nil
	}
	if err != nil {
		return hindroute.Priority{}, err
	}
	var v hindroute.Priority
	if json.Unmarshal(data, &v) != nil || v.Revision < 1 || validateJevPriority(v.Entries) != nil {
		return hindroute.Priority{}, fmt.Errorf("invalid %s", name)
	}
	return v, nil
}

func validateJevPriority(entries []hindroute.Entry) error {
	if entries == nil || len(entries) > maxRouterModelEntries {
		return fmt.Errorf("expected a list of at most %d JEV models", maxRouterModelEntries)
	}
	ids := map[string]bool{}
	pairs := map[[2]string]bool{}
	for i, e := range entries {
		if !validRouterField(e.ID, 256) || ids[e.ID] || jevModelsEndpoint(e.Provider) == "" || !validRouterField(e.Model, 256) || e.Effort != "" {
			return fmt.Errorf("invalid JEV entry at position %d", i+1)
		}
		pair := [2]string{e.Provider, e.Model}
		if pairs[pair] {
			return fmt.Errorf("duplicate JEV provider and model at position %d", i+1)
		}
		ids[e.ID], pairs[pair] = true, true
	}
	return nil
}

// Set an explicit provider on a value copy so that the legacy auto choice
// can never cause a fallback to an unlisted provider.
func resolveJevEntry(p Paths, reg Registry, e hindroute.Entry) (JevResolvedBackend, error) {
	if jevModelsEndpoint(e.Provider) == "" {
		return JevResolvedBackend{}, errors.New("unsupported JEV provider")
	}
	cfg := &reg.Defaults.JevConfig
	cfg.Provider, cfg.Model = e.Provider, e.Model
	first, err := resolveJevBackend(p, reg)
	if err != nil || first.AccountID == "" || cfg.AccountID != "" {
		return first, err
	}
	seen := map[string]bool{first.apiKey: true}
	for _, a := range reg.Accounts {
		if a.ID == first.AccountID || !a.canUseJev() {
			continue
		}
		cfg.AccountID = a.ID
		b, err := resolveJevBackend(p, reg)
		if err == nil && !seen[b.apiKey] {
			first.fallbacks = append(first.fallbacks, b)
			seen[b.apiKey] = true
		}
	}
	return first, nil
}

type jevProviderSpec struct {
	id, label string
	defaults  []string
}

var jevProviderSpecs = []jevProviderSpec{
	{JevProviderTypesafe, "TypeSafe", []string{defaultTypesafeJevModel, "jev-latest", "jev-preview"}},
	{JevProviderOpencodeZen, "OpenCode Zen", []string{defaultOpencodeZenJevModel, "jev-1.14", "jev-1.13"}},
	{JevProviderOpencodeGo, "OpenCode Go", []string{defaultOpencodeGoJevModel}},
}

// Only the public decision-model catalog is cached. Refresh via an explicit
// action, outside the registry lock. A failed provider keeps its last catalog.
func jevPriorityCatalog(p Paths, reg Registry, entries []hindroute.Entry, refresh bool) ([]routerModelProvider, error) {
	const filename = "jev-catalog.json"
	cache := map[string][]jevCatalogModel{}
	if raw, err := os.ReadFile(filepath.Join(p.DataDir, filename)); err == nil {
		if json.Unmarshal(raw, &cache) != nil || cache == nil {
			cache = map[string][]jevCatalogModel{}
		}
	}
	providers := make([]routerModelProvider, 0, len(jevProviderSpecs))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var updated bool
	for _, spec := range jevProviderSpecs {
		b, err := resolveJevEntry(p, reg, hindroute.Entry{Provider: spec.id})
		provider := routerModelProvider{ID: spec.id, Label: spec.label, Available: err == nil, listed: map[string]hindroute.Model{}}
		if provider.Available && refresh {
			err := tryJevBackends(ctx, b, func(ctx context.Context, candidate JevResolvedBackend) error {
				client := makeJevHTTPClient(candidate.proxyURL, 6*time.Second)
				defer client.CloseIdleConnections()
				models, err := fetchJevModels(ctx, client, jevModelsEndpoint(spec.id), candidate)
				if err == nil {
					cache[spec.id] = models
					updated = true
				}
				return err
			})
			if err != nil && len(cache[spec.id]) == 0 {
				fmt.Fprintf(os.Stderr, "JEV %s catalog unavailable, using built-in options\n", spec.label)
			}
		}
		for _, m := range cache[spec.id] {
			if !validRouterField(m.ID, 256) {
				continue
			}
			if !validRouterField(m.Name, 256) {
				m.Name = m.ID
			}
			provider.listed[m.ID] = hindroute.Model{ID: m.ID, Name: m.Name}
		}
		if len(provider.listed) == 0 {
			for _, id := range spec.defaults {
				provider.listed[id] = hindroute.Model{ID: id, Name: id}
			}
		}
		fillRouterModelOptions(&provider, entries)
		providers = append(providers, provider)
	}
	if updated {
		if err := saveModelJSON(p.DataDir, filename, cache); err != nil {
			return nil, err
		}
	}
	return providers, nil
}

func runJevPriority(p Paths, reg Registry, args []string) (routerModelsStatus, error) {
	var empty routerModelsStatus
	fs := flag.NewFlagSet("jev "+args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	scope := fs.String("scope", "", "router or cards")
	var refresh bool
	var revision int64
	var raw string
	save := args[0] == "set-priority"
	if save {
		fs.Int64Var(&revision, "revision", -1, "current revision")
		fs.StringVar(&raw, "entries-json", "", "model priority JSON array")
	} else {
		fs.BoolVar(&refresh, "refresh", false, "refresh decision models")
	}
	if fs.Parse(args[1:]) != nil || fs.NArg() != 0 || (*scope != "router" && *scope != "cards") {
		return empty, errors.New("expected jev priority --scope=router|cards [--refresh] or jev set-priority --scope=router|cards --revision=N --entries-json=ARRAY")
	}
	cards := *scope == "cards"
	if !save {
		current, err := jevPriorityFor(p, reg, cards)
		if err != nil {
			return empty, err
		}
		providers, err := jevPriorityCatalog(p, reg, current.Entries, refresh)
		return routerModelsStatus{Priority: current, Providers: providers}, err
	}
	if revision < 0 || revision == math.MaxInt64 {
		return empty, errors.New("invalid JEV priority revision")
	}
	entries, err := decodeRouterEntries(raw)
	if err != nil {
		return empty, err
	}
	if err = validateJevPriority(entries); err != nil {
		return empty, err
	}
	var status routerModelsStatus
	err = p.withLock(func() error {
		priority, err := jevPriorityFor(p, reg, cards)
		if err != nil {
			return err
		}
		if priority.Revision != revision {
			return errors.New("JEV model priority revision conflict, reload the list")
		}
		providers, err := jevPriorityCatalog(p, reg, entries, false)
		if err != nil {
			return err
		}
		if err = validateRouterEntries(priority.Entries, entries, providers); err != nil {
			return err
		}
		status = routerModelsStatus{Priority: hindroute.Priority{Revision: revision + 1, Entries: entries}, Providers: providers}
		return saveModelJSON(p.ConfigDir, jevPriorityFile(cards), status.Priority)
	})
	return status, err
}
