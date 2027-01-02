package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"herdr-pool/internal/hindroute"
)

type routerModelProvider struct {
	ID        string            `json:"id"`
	Label     string            `json:"label"`
	Available bool              `json:"available"`
	Models    []hindroute.Model `json:"models"`
	listed    map[string]hindroute.Model
}

type routerModelsStatus struct {
	hindroute.Priority
	Providers []routerModelProvider `json:"providers"`
}

func legacyRouterEntries(p Paths, env map[string]string) ([]hindroute.Entry, error) {
	rs, err := loadRouterSettings(p)
	if err != nil {
		return nil, err
	}
	specs := rs.ChatModels
	if !hasRouterModelSpec(specs) {
		raw, ok := os.LookupEnv("OPENCODE_ROUTER_MODELS")
		if !ok {
			raw = env["OPENCODE_ROUTER_MODELS"]
		}
		specs = []string{raw}
	}
	return hindroute.LegacyEntries(specs, boolDefaultTrue(rs.EnableOpencodeGo),
		boolDefaultTrue(rs.EnableOpencodeZen), boolDefaultTrue(rs.EnableOpenRouter)), nil
}

func hasRouterModelSpec(specs []string) bool {
	for _, raw := range specs {
		for _, spec := range strings.Split(raw, ",") {
			if strings.TrimSpace(spec) != "" {
				return true
			}
		}
	}
	return false
}

func readRouterPriority(p Paths, env map[string]string) (hindroute.Priority, error) {
	priority, exists, err := hindroute.ReadPriority(p.ConfigDir)
	if err == nil && !exists {
		priority.Entries, err = legacyRouterEntries(p, env)
	}
	return priority, err
}

func readRouterModels(p Paths, reg Registry, envPath string) (routerModelsStatus, error) {
	env := routerRuntimeEnv(envPath)
	priority, err := readRouterPriority(p, env)
	if err != nil {
		return routerModelsStatus{}, err
	}
	providers, err := routerCatalog(p, reg, env, priority)
	if err != nil {
		return routerModelsStatus{}, err
	}
	return routerModelsStatus{Priority: priority, Providers: providers}, nil
}

func routerRuntimeEnv(envPath string) map[string]string {
	if strings.TrimSpace(envPath) == "" {
		envPath = defaultHindsightEnvPath()
	}
	return parseDotEnvFile(envPath)
}

func effectiveRouterOpenRouterKeys(cfg APIKeyConfig, env map[string]string) ([]APIKeyEntry, string) {
	keys, source := cfg.effective(openRouterKeys)
	if len(keys) == 0 && source == "shared" {
		if key := strings.TrimSpace(env[openRouterKeys.Env]); key != "" {
			return []APIKeyEntry{{ID: "or-env", Label: openRouterKeys.Env, APIKey: key, Enabled: true}}, "env"
		}
	}
	return keys, source
}

const (
	maxRouterModelEntries = 256
	maxRouterEntriesJSON  = 96 << 10
)

func decodeRouterEntries(raw string) ([]hindroute.Entry, error) {
	if len(raw) > maxRouterEntriesJSON {
		return nil, errors.New("--entries-json is too large")
	}
	var entries []hindroute.Entry
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entries); err != nil || entries == nil {
		return nil, errors.New("--entries-json must be an array of model entries")
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, errors.New("--entries-json must contain exactly one array")
	}
	return entries, nil
}

func runRouterModelsCommand(p Paths, args []string) (routerModelsStatus, error) {
	if len(args) == 0 {
		return routerModelsStatus{}, errors.New("expected router models or router set-models")
	}
	command := args[0]
	fs := flag.NewFlagSet("router "+command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	envPath := fs.String("env-file", "", "optional path to compose/hindsight/.env")
	var revision int64 = -1
	var raw string
	switch command {
	case "models":
	case "set-models":
		fs.Int64Var(&revision, "revision", -1, "current model priority revision")
		fs.StringVar(&raw, "entries-json", "", "complete model priority JSON array")
	default:
		return routerModelsStatus{}, errors.New("expected router models or router set-models")
	}
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return routerModelsStatus{}, fmt.Errorf("invalid router %s arguments", command)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		return routerModelsStatus{}, err
	}
	if command == "models" {
		return readRouterModels(p, reg, *envPath)
	}
	if revision < 0 {
		return routerModelsStatus{}, errors.New("--revision must be a non-negative integer")
	}
	entries, err := decodeRouterEntries(raw)
	if err != nil {
		return routerModelsStatus{}, err
	}
	return setRouterModels(p, reg, *envPath, revision, entries)
}

func setRouterModels(p Paths, reg Registry, envPath string, revision int64, entries []hindroute.Entry) (routerModelsStatus, error) {
	if revision < 0 {
		return routerModelsStatus{}, errors.New("--revision must be a non-negative integer")
	}
	if entries == nil || len(entries) > maxRouterModelEntries {
		return routerModelsStatus{}, fmt.Errorf("entries must be an array with at most %d entries", maxRouterModelEntries)
	}
	env := routerRuntimeEnv(envPath)
	var status routerModelsStatus
	err := p.withLock(func() error {
		current, err := readRouterPriority(p, env)
		if err != nil {
			return err
		}
		if current.Revision != revision {
			return fmt.Errorf("model priority revision conflict (expected %d, current %d); reload with router models", revision, current.Revision)
		}
		if revision == math.MaxInt64 {
			return errors.New("model priority revision is exhausted")
		}
		providers, err := routerCatalog(p, reg, env, current)
		if err != nil {
			return err
		}
		if err := validateRouterEntries(current.Entries, entries, providers); err != nil {
			return err
		}
		next := hindroute.Priority{Revision: revision + 1, Entries: entries}
		if err := saveRouterPriority(p.ConfigDir, next); err != nil {
			return err
		}
		for i := range providers {
			fillRouterModelOptions(&providers[i], next.Entries)
		}
		status = routerModelsStatus{Priority: next, Providers: providers}
		return nil
	})
	return status, err
}

func validateRouterEntries(current, entries []hindroute.Entry, providers []routerModelProvider) error {
	prior := make(map[string]hindroute.Entry, len(current))
	for _, e := range current {
		prior[e.ID] = e
	}
	catalogs := make(map[string]map[string]hindroute.Model, len(providers))
	for _, p := range providers {
		catalogs[p.ID] = p.listed
	}
	seen := make(map[string]bool, len(entries))
	pairs := make(map[[2]string]bool, len(entries))
	for i, entry := range entries {
		old, existed := prior[entry.ID]
		if !existed && !validRouterField(entry.ID, 256) {
			return fmt.Errorf("entry %d has an invalid id", i+1)
		}
		if seen[entry.ID] {
			return fmt.Errorf("entry %d has a duplicate id", i+1)
		}
		seen[entry.ID] = true
		pair := [2]string{entry.Provider, entry.Model}
		if pairs[pair] {
			return fmt.Errorf("entry %d has a duplicate provider and model", i+1)
		}
		pairs[pair] = true
		if existed && old.Provider == entry.Provider && old.Model == entry.Model && old.Effort == entry.Effort {
			continue // An existing selection survives disappearing catalogs or credentials.
		}
		catalog, ok := catalogs[entry.Provider]
		if !ok {
			return fmt.Errorf("entry %d has an unregistered provider", i+1)
		}
		model, ok := catalog[entry.Model]
		if !ok || !validRouterField(entry.Model, 256) {
			return fmt.Errorf("entry %d model is not in the provider catalog", i+1)
		}
		if entry.Effort != "" && (!validRouterField(entry.Effort, 32) || !slices.Contains(model.ReasoningLevels, entry.Effort)) {
			return fmt.Errorf("entry %d effort is not supported by the model", i+1)
		}
	}
	return nil
}

func validRouterField(s string, max int) bool {
	return s != "" && len(s) <= max && s == strings.TrimSpace(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}

func saveRouterPriority(configDir string, next hindroute.Priority) error {
	return saveModelJSON(configDir, hindroute.PriorityFile, next)
}

func saveModelJSON(configDir, name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(configDir, "."+name+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(append(data, '\n'))
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(configDir, name))
}
