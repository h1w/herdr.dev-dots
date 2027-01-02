package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/modelcards"
	"herdr-pool/shared/zcodecatalog"
)

const (
	globalRouterProviderID    = "herdr-pool"
	globalRouterTokenEnv      = "HERDR_GLOBAL_ROUTER_TOKEN"
	globalRouterConfigVersion = 1
	globalRouterMaxConfigSize = 1 << 20
)

var (
	globalRouterSlugPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	globalRouterProviderPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
	globalRouterNativeHarnesses = map[string]bool{"agy": true, "codex": true, "zcode": true, "kimi": true}
)

type GlobalRouterConfig struct {
	Version   int                 `json:"version"`
	Revision  int64               `json:"revision"`
	StrictJEV bool                `json:"strict_jev"`
	Models    []GlobalRouterModel `json:"models"`
}

type GlobalRouterModel struct {
	ID              string              `json:"id"`
	Name            string              `json:"name"`
	Kind            string              `json:"kind"`
	Enabled         bool                `json:"enabled"`
	Strategy        string              `json:"strategy,omitempty"`
	Tier            string              `json:"tier,omitempty"`
	Note            string              `json:"note,omitempty"`
	CardModel       string              `json:"card_model,omitempty"`
	ReasoningLevels []string            `json:"reasoning_levels,omitempty"`
	Routes          []GlobalRouterRoute `json:"routes"`
}

type GlobalRouterRoute struct {
	Provider string `json:"provider,omitempty"`
	Harness  string `json:"harness,omitempty"`
	Model    string `json:"model"`
	Enabled  bool   `json:"enabled"`
}

type globalRouterModelStatus struct {
	Ready         bool   `json:"ready"`
	HealthyRoutes int    `json:"healthy_routes"`
	TotalRoutes   int    `json:"total_routes"`
	Reason        string `json:"reason"`
}

type globalRouterSourceModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type globalRouterAPIProviderSource struct {
	ID     string                    `json:"id"`
	Label  string                    `json:"label"`
	Models []globalRouterSourceModel `json:"models"`
}

type globalRouterNativeHarnessSource struct {
	Harness string                    `json:"harness"`
	Label   string                    `json:"label"`
	Models  []globalRouterSourceModel `json:"models"`
}

type globalRouterSources struct {
	APIProviders    []globalRouterAPIProviderSource   `json:"api_providers"`
	NativeHarnesses []globalRouterNativeHarnessSource `json:"native_harnesses"`
}

type globalRouterStatus struct {
	Config      GlobalRouterConfig                 `json:"config"`
	ModelStatus map[string]globalRouterModelStatus `json:"model_status"`
	Sources     globalRouterSources                `json:"sources"`
}

func defaultGlobalRouterConfig() GlobalRouterConfig {
	return GlobalRouterConfig{
		Version: globalRouterConfigVersion,
		Models:  []GlobalRouterModel{},
	}
}

func (p Paths) GlobalRouterFile() string {
	return filepath.Join(p.ConfigDir, "global-router.json")
}

func cloneGlobalRouterConfig(cfg GlobalRouterConfig) GlobalRouterConfig {
	out := cfg
	out.Models = make([]GlobalRouterModel, len(cfg.Models))
	for i := range cfg.Models {
		out.Models[i] = cfg.Models[i]
		out.Models[i].ReasoningLevels = slices.Clone(cfg.Models[i].ReasoningLevels)
		out.Models[i].Routes = slices.Clone(cfg.Models[i].Routes)
	}
	return out
}

func validateGlobalRouterConfig(cfg *GlobalRouterConfig) error {
	if cfg == nil {
		return errors.New("global router config is required")
	}
	if cfg.Version == 0 {
		cfg.Version = globalRouterConfigVersion
	}
	if cfg.Version != globalRouterConfigVersion {
		return fmt.Errorf("unsupported global router version %d", cfg.Version)
	}
	if cfg.Revision < 0 {
		return errors.New("global router revision must be non-negative")
	}
	if cfg.Models == nil {
		cfg.Models = []GlobalRouterModel{}
	}
	seen := make(map[string]bool, len(cfg.Models))
	for i := range cfg.Models {
		m := &cfg.Models[i]
		if !globalRouterSlugPattern.MatchString(m.ID) {
			return fmt.Errorf("model %d has an invalid id %q", i+1, m.ID)
		}
		if seen[m.ID] {
			return fmt.Errorf("duplicate model id %q", m.ID)
		}
		seen[m.ID] = true
		if len(m.Name) > 256 || strings.ContainsRune(m.Name, '\x00') {
			return fmt.Errorf("model %q has an invalid name", m.ID)
		}
		switch m.Kind {
		case "api_pool", "native":
		default:
			return fmt.Errorf("model %q has invalid kind %q", m.ID, m.Kind)
		}
		switch m.Strategy {
		case "", StrategySmallestFirst, StrategyLargestFirst:
		default:
			return fmt.Errorf("model %q has invalid strategy %q", m.ID, m.Strategy)
		}
		switch m.Tier {
		case "", "auto", "paid", "free":
		default:
			return fmt.Errorf("model %q has invalid tier %q", m.ID, m.Tier)
		}
		if len(m.Note) > 4096 || strings.ContainsRune(m.Note, '\x00') {
			return fmt.Errorf("model %q has an invalid note", m.ID)
		}
		if len(m.CardModel) > 256 || strings.ContainsRune(m.CardModel, '\x00') {
			return fmt.Errorf("model %q has an invalid card model", m.ID)
		}
		seenLevels := map[string]bool{}
		for _, level := range m.ReasoningLevels {
			if !validRouterField(level, 32) || seenLevels[strings.ToLower(level)] {
				return fmt.Errorf("model %q has an invalid reasoning level %q", m.ID, level)
			}
			seenLevels[strings.ToLower(level)] = true
		}
		if m.Routes == nil {
			m.Routes = []GlobalRouterRoute{}
		}
		seenRoutes := map[string]bool{}
		for j, route := range m.Routes {
			if !validRouterField(route.Model, 256) {
				return fmt.Errorf("model %q route %d has an invalid model", m.ID, j+1)
			}
			switch m.Kind {
			case "api_pool":
				if !validRouterField(route.Provider, 64) || !globalRouterProviderPattern.MatchString(route.Provider) {
					return fmt.Errorf("model %q route %d has an invalid provider", m.ID, j+1)
				}
				if route.Harness != "" {
					return fmt.Errorf("model %q route %d cannot set a native harness", m.ID, j+1)
				}
				key := "api\x00" + route.Provider + "\x00" + route.Model
				if seenRoutes[key] {
					return fmt.Errorf("model %q has a duplicate route", m.ID)
				}
				seenRoutes[key] = true
			case "native":
				harness := strings.ToLower(strings.TrimSpace(route.Harness))
				if route.Harness != harness || !globalRouterNativeHarnesses[harness] {
					return fmt.Errorf("model %q route %d has an invalid harness %q", m.ID, j+1, route.Harness)
				}
				if route.Provider != "" {
					return fmt.Errorf("model %q route %d cannot set an API provider", m.ID, j+1)
				}
				key := "native\x00" + harness + "\x00" + route.Model
				if seenRoutes[key] {
					return fmt.Errorf("model %q has a duplicate route", m.ID)
				}
				seenRoutes[key] = true
			}
		}
	}
	return nil
}

func loadGlobalRouterConfig(p Paths) (GlobalRouterConfig, error) {
	path := p.GlobalRouterFile()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return defaultGlobalRouterConfig(), nil
	}
	if err != nil {
		return GlobalRouterConfig{}, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return GlobalRouterConfig{}, fmt.Errorf("parse %s: empty file", filepath.Base(path))
	}
	var cfg GlobalRouterConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return GlobalRouterConfig{}, fmt.Errorf("parse %s: %w", filepath.Base(path), err)
	}
	if err := validateGlobalRouterConfig(&cfg); err != nil {
		return GlobalRouterConfig{}, err
	}
	return cfg, nil
}

func writeGlobalRouterConfigLocked(p Paths, cfg GlobalRouterConfig) error {
	if err := validateGlobalRouterConfig(&cfg); err != nil {
		return err
	}
	if err := os.MkdirAll(p.ConfigDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(p.ConfigDir, ".global-router-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	return os.Rename(tmp, p.GlobalRouterFile())
}

func globalRouterLockPaths(p Paths) Paths {
	if p.LockFile == "" && p.ConfigDir != "" {
		p.LockFile = filepath.Join(p.ConfigDir, ".lock")
	}
	return p
}

// saveGlobalRouterConfig atomically persists an already complete configuration.
func saveGlobalRouterConfig(p Paths, cfg GlobalRouterConfig) error {
	p = globalRouterLockPaths(p)
	return p.withLock(func() error {
		return writeGlobalRouterConfigLocked(p, cfg)
	})
}

func updateGlobalRouterConfig(p Paths, expected *int64, mutate func(*GlobalRouterConfig) error) (GlobalRouterConfig, error) {
	p = globalRouterLockPaths(p)
	var updated GlobalRouterConfig
	err := p.withLock(func() error {
		current, err := loadGlobalRouterConfig(p)
		if err != nil {
			return err
		}
		if expected != nil && current.Revision != *expected {
			return fmt.Errorf("global router revision conflict (expected %d, current %d); reload with global-router status", *expected, current.Revision)
		}
		if current.Revision == math.MaxInt64 {
			return errors.New("global router revision is exhausted")
		}
		next := cloneGlobalRouterConfig(current)
		if err := mutate(&next); err != nil {
			return err
		}
		next.Version = globalRouterConfigVersion
		next.Revision = current.Revision + 1
		if err := writeGlobalRouterConfigLocked(p, next); err != nil {
			return err
		}
		updated = next
		return nil
	})
	return updated, err
}

func globalRouterFallbackPaths() Paths {
	cfg := strings.TrimSpace(os.Getenv("HERDR_POOL_CONFIG_DIR"))
	data := strings.TrimSpace(os.Getenv("HERDR_POOL_DATA_DIR"))
	if cfg == "" || data == "" {
		if p, err := resolvePaths(); err == nil {
			if cfg == "" {
				cfg = p.ConfigDir
			}
			if data == "" {
				data = p.DataDir
			}
		}
	}
	if cfg == "" || data == "" {
		home, _ := os.UserHomeDir()
		if cfg == "" {
			cfg = filepath.Join(home, ".config", "herdr-pool")
		}
		if data == "" {
			data = filepath.Join(home, ".local", "share", "herdr-pool")
		}
	}
	return Paths{
		ConfigDir:    cfg,
		RegistryFile: filepath.Join(cfg, "accounts.json"),
		LockFile:     filepath.Join(cfg, ".lock"),
		DataDir:      data,
		VaultsDir:    filepath.Join(data, "vaults"),
		LeasesDir:    filepath.Join(data, "leases"),
		SessionsDir:  filepath.Join(data, "sessions"),
	}
}

func globalRouterPathsForRegistry(reg Registry) Paths {
	if reg.paths.ConfigDir != "" {
		p := reg.paths
		if p.DataDir == "" {
			fallback := globalRouterFallbackPaths()
			p.DataDir = fallback.DataDir
			if p.VaultsDir == "" {
				p.VaultsDir = fallback.VaultsDir
			}
		}
		if p.LockFile == "" {
			p.LockFile = filepath.Join(p.ConfigDir, ".lock")
		}
		return p
	}
	return globalRouterFallbackPaths()
}

func loadGlobalRouterConfigForRegistry(reg Registry) (GlobalRouterConfig, error) {
	return loadGlobalRouterConfig(globalRouterPathsForRegistry(reg))
}

func findGlobalRouterModel(cfg GlobalRouterConfig, id string) (GlobalRouterModel, int, bool) {
	for i := range cfg.Models {
		if cfg.Models[i].ID == id {
			return cfg.Models[i], i, true
		}
	}
	return GlobalRouterModel{}, -1, false
}

func parseGlobalRouterVirtualModelID(model string) (string, bool) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(model), globalRouterProviderID+"/")
	if !ok || !globalRouterSlugPattern.MatchString(raw) {
		return "", false
	}
	return raw, true
}

func normalizeGlobalRouterRawModel(provider, model string) string {
	raw := strings.TrimSpace(model)
	prefixes := []string{}
	switch provider {
	case "go":
		prefixes = []string{"opencode-go/", "opencode/", "go/"}
	case "zen":
		prefixes = []string{"opencode/", "opencode-go/", "zen/"}
	case "openrouter":
		prefixes = []string{"openrouter/"}
	default:
		if provider != "" {
			prefixes = []string{provider + "/"}
		}
	}
	for _, prefix := range prefixes {
		if len(raw) > len(prefix) && strings.EqualFold(raw[:len(prefix)], prefix) {
			return raw[len(prefix):]
		}
	}
	return raw
}

func formatGlobalRouterModelID(route GlobalRouterRoute) string {
	provider := strings.TrimSpace(route.Provider)
	raw := normalizeGlobalRouterRawModel(provider, route.Model)
	if raw == "" {
		return ""
	}
	switch provider {
	case "go":
		return "opencode-go/" + raw
	case "zen":
		return "opencode/" + raw
	}
	return provider + "/" + raw
}

func globalRouterURLEnv(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return strings.TrimRight(value, "/")
	}
	return strings.TrimRight(fallback, "/")
}

func globalRouterEffectiveStrategy(model GlobalRouterModel, policy ResolvedSpacePolicy) string {
	switch model.Strategy {
	case StrategySmallestFirst, StrategyLargestFirst:
		return model.Strategy
	}
	switch policy.AccountStrategy {
	case StrategyLargestFirst:
		return StrategyLargestFirst
	}
	return StrategySmallestFirst
}

func globalRouterNativeLaunchPolicy(p Paths, harness, model string, policy ResolvedSpacePolicy) ResolvedSpacePolicy {
	model = strings.TrimSpace(model)
	if model == "" {
		return policy
	}
	cfg, err := loadGlobalRouterConfig(p)
	if err != nil {
		return policy
	}
	for _, candidate := range cfg.Models {
		if !candidate.Enabled || candidate.Kind != "native" {
			continue
		}
		for _, route := range candidate.Routes {
			if !route.Enabled || (harness != "" && !strings.EqualFold(route.Harness, harness)) {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(route.Model), model) {
				policy.AccountStrategy = globalRouterEffectiveStrategy(candidate, policy)
				return policy
			}
		}
	}
	return policy
}

type globalRouterResolvedRoute struct {
	Index           int
	Route           GlobalRouterRoute
	ProviderID      string
	Provider        apiKeyProvider
	BaseURL         string
	ReasoningFormat string
	Model           string
	FormattedModel  string
	CredentialIDs   []string
	Credentials     map[string]apiCredential
	Offline         bool
}

func validateGlobalRouterProxy(reg Registry, proxyID string) (*url.URL, bool) {
	if strings.TrimSpace(proxyID) == "" {
		return nil, true
	}
	pr, _, ok := findProxyByID(reg.Proxies, proxyID)
	if !ok {
		return nil, false
	}
	proxy, err := url.Parse(pr.URL)
	if err != nil || proxy.Hostname() == "" || (proxy.Scheme != "socks5" && proxy.Scheme != "socks5h") {
		return nil, false
	}
	return proxy, true
}

func resolveGlobalRouterRouteTarget(p Paths, reg Registry, policy ResolvedSpacePolicy, model GlobalRouterModel, route GlobalRouterRoute, index int, exclude map[string]bool) (globalRouterResolvedRoute, error) {
	providerID := strings.TrimSpace(route.Provider)
	raw := normalizeGlobalRouterRawModel(providerID, route.Model)
	target := globalRouterResolvedRoute{
		Index: index, Route: route, ProviderID: providerID,
		Model: raw, Credentials: map[string]apiCredential{},
	}
	if raw == "" || providerID == "" {
		return target, nil
	}
	target.FormattedModel = formatGlobalRouterModelID(route)
	if policy.NetworkMode == NetModeOffline {
		target.Offline = true
		return target, nil
	}
	switch providerID {
	case "go", "zen":
		target.Provider = apiKeyProvider{ID: providerID, Label: providerID, OpenCode: false}
		target.ReasoningFormat = "openai"
		if providerID == "go" {
			target.BaseURL = globalRouterURLEnv("OPENCODE_GO_BASE_URL", "https://opencode.ai/zen/go/v1")
		} else {
			target.BaseURL = globalRouterURLEnv("OPENCODE_ZEN_BASE_URL", "https://opencode.ai/zen/v1")
		}
		for _, a := range reg.Accounts {
			if exclude[a.ID] || !slices.Contains(policy.AllowedAccounts, a.ID) || a.ManualOnly || !a.canUseJev() {
				continue
			}
			key, ok := readOpencodeVaultKey(p.VaultPath(a.ID), providerID == "go")
			if !ok || key == "" {
				continue
			}
			proxy, ok := validateGlobalRouterProxy(reg, a.ProxyID)
			if !ok {
				continue
			}
			target.CredentialIDs = append(target.CredentialIDs, a.ID)
			target.Credentials[a.ID] = apiCredential{secret: key, label: safeCatalogText(a.Label, key), proxy: proxy}
		}
	default:
		provider, ok := reg.apiKeyProvider(providerID)
		if !ok || providerID == googleStudioKeys.ID {
			return target, nil
		}
		target.Provider = provider
		target.ReasoningFormat = provider.ReasoningFormat
		baseURL := provider.BaseURL
		if providerID == openRouterProvider {
			baseURL = globalRouterURLEnv("OPENROUTER_BASE_URL", baseURL)
		}
		target.BaseURL = strings.TrimRight(baseURL, "/")
		if target.BaseURL == "" {
			return target, nil
		}
		cfg, err := loadAPIKeyConfig(p, provider, "")
		if err != nil {
			return target, err
		}
		keys := cfg.Keys
		if cfg.OverrideEnabled {
			keys = cfg.OverrideKeys
		}
		for _, k := range keys {
			id := strings.TrimSpace(k.ID)
			if id == "" || exclude[id] || !k.Enabled || !validAPIKey(k.APIKey) {
				continue
			}
			if !apiKeyModeAllows(policy, id, false, k.AllowHerdr, k.ManualOnly) {
				continue
			}
			if !slices.Contains(policy.AllowedAccounts, id) {
				continue
			}
			proxy, ok := validateGlobalRouterProxy(reg, k.ProxyID)
			if !ok {
				continue
			}
			target.CredentialIDs = append(target.CredentialIDs, id)
			target.Credentials[id] = apiCredential{secret: strings.TrimSpace(k.APIKey), label: safeCatalogText(k.Label, k.APIKey), proxy: proxy}
		}
	}
	return target, nil
}

func globalRouterRouteAvailable(target globalRouterResolvedRoute, snapshot apipool.Snapshot, loadErr error, now time.Time) bool {
	if loadErr != nil || target.Offline || len(target.CredentialIDs) == 0 {
		return false
	}
	if block := snapshot.Blocked(target.ProviderID, "", target.Model, now); !block.Until.IsZero() {
		return false
	}
	for _, id := range target.CredentialIDs {
		if block := snapshot.Blocked(target.ProviderID, id, target.Model, now); block.Until.IsZero() {
			return true
		}
	}
	return false
}

func globalRouterModelMatchesRoute(m ModelInfoSnap, target globalRouterResolvedRoute) bool {
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return false
	}
	if target.ProviderID == "go" || target.ProviderID == "zen" {
		if source, raw := routerOpencodeModelSource(m); source != "" && strings.EqualFold(raw, target.Model) {
			return source == target.ProviderID
		}
	}
	if strings.EqualFold(id, target.Model) || strings.EqualFold(id, target.FormattedModel) {
		return true
	}
	for _, prefix := range []string{"opencode-go/", "opencode/", "openrouter/", target.ProviderID + "/"} {
		if len(id) >= len(prefix) && strings.EqualFold(id[:len(prefix)], prefix) {
			rest := id[len(prefix):]
			if strings.EqualFold(rest, target.Model) {
				if target.ProviderID == "go" || target.ProviderID == "zen" {
					if source, _ := routerOpencodeModelSource(ModelInfoSnap{ID: id}); source == target.ProviderID {
						return true
					}
					if prefix == "opencode-go/" || prefix == "opencode/" || prefix == "openrouter/" {
						continue
					}
				}
				return true
			}
		}
	}
	if target.ProviderID == "go" || target.ProviderID == "zen" {
		if source, raw := routerOpencodeModelSource(m); source == target.ProviderID && strings.EqualFold(raw, target.Model) {
			return true
		}
	}
	return false
}

func globalRouterRouteModelInfo(p Paths, reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap, target globalRouterResolvedRoute) (ModelInfoSnap, bool) {
	for _, id := range target.CredentialIDs {
		snap, ok := snaps[id]
		if !ok || snap.Status != "ok" {
			continue
		}
		for _, raw := range snap.Models {
			m := normalizeCatalogModelForAccount("opencode", id, snap, raw)
			if skipModelInCatalogForAccount("opencode", id, snap, m) {
				continue
			}
			if globalRouterModelMatchesRoute(m, target) {
				m.ID = target.Model
				return m, true
			}
		}
	}
	switch target.ProviderID {
	case openRouterProvider:
		for _, m := range loadWorkerAPICatalogWithManual(p, openRouterKeys) {
			normalized := m
			normalized.ID = normalizeGlobalRouterRawModel(openRouterProvider, m.ID)
			if globalRouterModelMatchesRoute(m, target) {
				normalized.ID = target.Model
				return normalized, true
			}
		}
	case "go", "zen":
		// Manual catalog entries can add model names and reasoning levels even
		// when no usage snapshot is available.
		for _, m := range loadManualAPIModels(p, target.ProviderID) {
			if m.ID == target.Model {
				return ModelInfoSnap{ID: target.Model, Name: m.Name, ReasoningLevels: slices.Clone(m.ReasoningLevels)}, true
			}
		}
	default:
		if provider, ok := reg.apiKeyProvider(target.ProviderID); ok {
			for _, m := range loadRegisteredProviderCatalog(p, provider) {
				normalized := m
				normalized.ID = normalizeGlobalRouterRawModel(provider.ID, m.ID)
				if globalRouterModelMatchesRoute(m, target) {
					normalized.ID = target.Model
					return normalized, true
				}
			}
			for _, m := range provider.Models {
				if m.ID == target.Model {
					return ModelInfoSnap{ID: target.Model, Name: m.Name, ReasoningLevels: slices.Clone(m.ReasoningLevels)}, true
				}
			}
		}
	}
	return ModelInfoSnap{ID: target.Model}, false
}

func normalizeGlobalRouterLevels(levels []string) []string {
	seen := make(map[string]bool, len(levels))
	out := make([]string, 0, len(levels))
	for _, raw := range levels {
		level := strings.ToLower(strings.TrimSpace(raw))
		if level != "" && !seen[level] {
			seen[level] = true
			out = append(out, level)
		}
	}
	return out
}

func intersectGlobalRouterLevels(a, b []string) []string {
	if a == nil || b == nil {
		return nil
	}
	set := make(map[string]bool, len(b))
	for _, level := range b {
		set[strings.ToLower(level)] = true
	}
	var out []string
	for _, level := range a {
		if set[strings.ToLower(level)] {
			out = append(out, strings.ToLower(level))
		}
	}
	return out
}

func intersectGlobalRouterModalities(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	set := make(map[string]bool, len(b))
	for _, m := range b {
		set[strings.ToLower(strings.TrimSpace(m))] = true
	}
	var out []string
	for _, m := range a {
		key := strings.ToLower(strings.TrimSpace(m))
		if set[key] {
			out = append(out, m)
		}
	}
	return out
}

func compileGlobalRouterVirtualModel(model GlobalRouterModel, routeInfos []ModelInfoSnap, found []bool) (ModelInfoSnap, []string, bool) {
	ctx, out, haveCtx, haveOut := int64(0), int64(0), false, false
	var modalities []string
	haveModalities := false
	var commonLevels []string
	haveLevels := false
	allFree := len(routeInfos) > 0
	for i, info := range routeInfos {
		if i >= len(found) || !found[i] {
			allFree = false
			continue
		}
		if info.ContextWindow > 0 && (!haveCtx || info.ContextWindow < ctx) {
			ctx, haveCtx = info.ContextWindow, true
		}
		if info.MaxOutputTokens > 0 && (!haveOut || info.MaxOutputTokens < out) {
			out, haveOut = info.MaxOutputTokens, true
		}
		if len(info.InputModalities) > 0 {
			if !haveModalities {
				modalities = slices.Clone(info.InputModalities)
				haveModalities = true
			} else {
				modalities = intersectGlobalRouterModalities(modalities, info.InputModalities)
			}
		}
		levels := normalizeGlobalRouterLevels(info.ReasoningLevels)
		if !haveLevels {
			commonLevels = levels
			haveLevels = true
		} else {
			commonLevels = intersectGlobalRouterLevels(commonLevels, levels)
		}
		if !isModelFree(info) {
			allFree = false
		}
	}
	levels := normalizeGlobalRouterLevels(model.ReasoningLevels)
	if len(levels) == 0 {
		levels = commonLevels
	}
	levels = mergeReasoningLevels(nil, levels)
	free := false
	switch model.Tier {
	case "free":
		free = true
	case "paid":
		free = false
	default:
		free = allFree
	}
	snap := ModelInfoSnap{
		ID:              model.ID,
		Name:            model.Name,
		InputModalities: modalities,
		ReasoningLevels: levels,
		IsFree:          boolPtr(free),
	}
	if snap.Name == "" {
		snap.Name = model.ID
	}
	if haveCtx {
		snap.ContextWindow = ctx
	}
	if haveOut {
		snap.MaxOutputTokens = out
	}
	if !haveModalities {
		snap.InputModalities = nil
	}
	return snap, levels, true
}

func globalRouterCardRefKey(harness, model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "codex":
		return "openai-codex/" + model
	case "zcode":
		return "zai-coding-plan/" + strings.ToLower(model)
	case "kimi":
		return "kimi-code-plan-global/" + model
	case "agy":
		base := model
		if i := strings.LastIndexByte(base, '-'); i > 0 {
			switch base[i+1:] {
			case "low", "medium", "high", "xhigh", "max":
				base = base[:i]
			}
		}
		switch {
		case strings.HasPrefix(base, "gemini-"):
			return "google-ai-plan/" + base
		case strings.HasPrefix(base, "claude-"):
			return "anthropic/" + base
		case strings.HasPrefix(base, "gpt-"):
			return "openai/" + base
		}
	case "opencode":
		provider, name, ok := strings.Cut(model, "/")
		if ok && provider != "" && name != "" && !strings.HasPrefix(provider, "custom-") {
			if provider == "zcode" {
				return "zai-coding-plan/" + strings.ToLower(name)
			}
			return provider + "/" + name
		}
	}
	return ""
}

// ensureGlobalRouterCardAliases mirrors a configured CardModel reference under
// the virtual/overridden model key used by card rendering. This keeps the
// immutable card lookup path working while the catalog keeps its canonical
// virtual display ID.
func ensureGlobalRouterCardAliases(p Paths) {
	if p.DataDir == "" {
		return
	}
	cfg, err := loadGlobalRouterConfig(p)
	if err != nil || len(cfg.Models) == 0 || !cfg.StrictJEV {
		return
	}
	needed := map[string]string{}
	for _, model := range cfg.Models {
		if !model.Enabled {
			continue
		}
		switch model.Kind {
		case "api_pool":
			target := globalRouterCardRefKey("opencode", globalRouterProviderID+"/"+model.ID)
			source := globalRouterCardRefKey("opencode", globalRouterCardModelForRoute(model, firstGlobalRouterRoute(model)))
			if target != "" && source != "" && target != source {
				needed[target] = source
			}
		case "native":
			for _, route := range model.Routes {
				if !route.Enabled {
					continue
				}
				target := globalRouterCardRefKey(route.Harness, route.Model)
				source := globalRouterCardRefKey(route.Harness, globalRouterCardModelForRoute(model, route))
				if target != "" && source != "" && target != source {
					needed[target] = source
				}
			}
		}
	}
	if len(needed) == 0 {
		return
	}
	dir := filepath.Join(p.DataDir, "model-cards")
	cardsPath := filepath.Join(dir, "cards.json")
	if _, err := os.Stat(cardsPath); err != nil {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	raw, err := os.ReadFile(cardsPath)
	if err != nil {
		return
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return
	}
	refsRaw, ok := doc["references"]
	if !ok {
		return
	}
	var refs map[string]json.RawMessage
	if err := json.Unmarshal(refsRaw, &refs); err != nil || refs == nil {
		return
	}
	changed := false
	for target, source := range needed {
		if _, exists := refs[target]; exists {
			continue
		}
		ref, exists := refs[source]
		if !exists {
			continue
		}
		refs[target] = ref
		changed = true
	}
	if !changed {
		return
	}
	refsBytes, err := json.Marshal(refs)
	if err != nil {
		return
	}
	doc["references"] = refsBytes
	out, err := json.Marshal(doc)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".cards-router-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return
	}
	_, writeErr := tmp.Write(out)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if errors.Join(writeErr, syncErr, closeErr) != nil {
		return
	}
	_ = os.Rename(tmpName, cardsPath)
}

func attachGlobalRouterEntryCards(p Paths, harness string, entry *OrchestratorModel, cardModel string) {
	if entry == nil || strings.TrimSpace(cardModel) == "" {
		return
	}
	db, err := cardStore(p).Load()
	if err != nil || db == nil {
		return
	}
	route := modelcards.Route{Harness: harness, Model: strings.TrimSpace(cardModel)}
	if entry.CardCriteria == nil {
		entry.CardCriteria = map[string]string{}
	}
	now := time.Now()
	for level, facts := range entry.localFacts {
		entry.CardCriteria[level], facts.scores = db.DescribeWithScores(route, level, facts.describe(harness, entry.ID), now)
		entry.localFacts[level] = facts
	}
}

func globalRouterCardModelForRoute(model GlobalRouterModel, route GlobalRouterRoute) string {
	if cardModel := strings.TrimSpace(model.CardModel); cardModel != "" {
		return cardModel
	}
	if model.Kind == "api_pool" && strings.TrimSpace(route.Provider) != "" {
		if id := formatGlobalRouterModelID(route); id != "" {
			return id
		}
	}
	if model.Kind == "native" && strings.TrimSpace(route.Model) != "" {
		return strings.TrimSpace(route.Model)
	}
	if strings.TrimSpace(route.Model) != "" {
		return strings.TrimSpace(route.Model)
	}
	return model.ID
}

func globalRouterNativeRouteEligible(reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap, policy ResolvedSpacePolicy, route GlobalRouterRoute, exclude map[string]bool) bool {
	harness := strings.ToLower(strings.TrimSpace(route.Harness))
	if !globalRouterNativeHarnesses[harness] {
		return false
	}
	for _, acc := range st.Accounts {
		if acc.Pending || acc.ManualOnly || exclude[acc.ID] {
			continue
		}
		if !accountSupportsHarnessStatus(acc, harness) {
			continue
		}
		if isOpencodeAPIAccount(acc.Harness, acc.Provider) {
			continue
		}
		if !slices.Contains(policy.AllowedAccounts, acc.ID) {
			continue
		}
		return true
	}
	return false
}

func buildGlobalRouterStrictModels(reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap, policy ResolvedSpacePolicy, harnessFilter string, exclude map[string]bool) (map[string][]OrchestratorModel, bool) {
	p := globalRouterPathsForRegistry(reg)
	cfg, err := loadGlobalRouterConfig(p)
	if err != nil {
		// Fail closed if a persisted global-router.json exists but cannot be
		// read or parsed, rather than silently reverting JEV to legacy checkboxes.
		if _, statErr := os.Stat(p.GlobalRouterFile()); statErr == nil {
			return map[string][]OrchestratorModel{}, true
		}
		return nil, false
	}
	if !cfg.StrictJEV {
		return nil, false
	}
	out := map[string][]OrchestratorModel{}
	snapshot, snapshotErr := apipool.Store{DataDir: p.DataDir}.Load()
	now := time.Now()
	for _, model := range cfg.Models {
		if !model.Enabled {
			continue
		}
		switch model.Kind {
		case "api_pool":
			if harnessFilter != "" && !strings.EqualFold(harnessFilter, "opencode") {
				continue
			}
			var infos []ModelInfoSnap
			var found []bool
			for i, route := range model.Routes {
				if !route.Enabled {
					continue
				}
				target, terr := resolveGlobalRouterRouteTarget(p, reg, policy, model, route, i, exclude)
				if terr != nil || !globalRouterRouteAvailable(target, snapshot, snapshotErr, now) {
					continue
				}
				info, ok := globalRouterRouteModelInfo(p, reg, st, snaps, target)
				infos = append(infos, info)
				found = append(found, ok)
			}
			if len(infos) == 0 {
				continue
			}
			snap, levels, _ := compileGlobalRouterVirtualModel(model, infos, found)
			entry := OrchestratorModel{
				ID:              globalRouterProviderID + "/" + model.ID,
				Free:            isModelFree(snap),
				ReasoningLevels: levels,
				Note:            model.Note,
				cardModel:       globalRouterCardModelForRoute(model, firstGlobalRouterRoute(model)),
			}
			entry.addRouteFacts(snap, levels, false)
			attachGlobalRouterEntryCards(p, "opencode", &entry, entry.cardModel)
			out["opencode"] = append(out["opencode"], entry)
		case "native":
			for _, route := range model.Routes {
				if !route.Enabled {
					continue
				}
				harness := strings.ToLower(strings.TrimSpace(route.Harness))
				if harnessFilter != "" && !strings.EqualFold(harnessFilter, harness) {
					continue
				}
				if !globalRouterNativeRouteEligible(reg, st, snaps, policy, route, exclude) {
					continue
				}
				levels := normalizeGlobalRouterLevels(model.ReasoningLevels)
				entry := OrchestratorModel{
					ID:              strings.TrimSpace(route.Model),
					Note:            model.Note,
					ReasoningLevels: levels,
					cardModel:       globalRouterCardModelForRoute(model, route),
				}
				var matched []ModelInfoSnap
				var matchedLevels [][]string
				for _, acc := range st.Accounts {
					if acc.Pending || acc.ManualOnly || exclude[acc.ID] || isOpencodeAPIAccount(acc.Harness, acc.Provider) {
						continue
					}
					if !accountSupportsHarnessStatus(acc, harness) || !slices.Contains(policy.AllowedAccounts, acc.ID) {
						continue
					}
					snap, ok := snaps[acc.ID]
					if !ok || snap.Status != "ok" {
						continue
					}
					for _, raw := range snap.Models {
						m := normalizeCatalogModelForAccount(harness, acc.ID, snap, raw)
						if skipModelInCatalogForAccount(harness, acc.ID, snap, m) {
							continue
						}
						fid := formatAccountModelIDForAccount(harness, acc.ID, snap, m)
						if fid == "" || !strings.EqualFold(fid, route.Model) {
							if !strings.EqualFold(strings.TrimSpace(m.ID), route.Model) {
								continue
							}
						}
						allowed, allOff := allowedReasoningLevelsForAccount(policy, acc.ID, harness, fid, m)
						if allOff {
							continue
						}
						matched = append(matched, m)
						matchedLevels = append(matchedLevels, allowed)
					}
				}
				if len(levels) == 0 {
					for _, allowed := range matchedLevels {
						if len(allowed) > 0 {
							levels = mergeReasoningLevels(levels, allowed)
						}
					}
					entry.ReasoningLevels = levels
				}
				free := false
				switch model.Tier {
				case "free":
					free = true
				case "paid":
					free = false
				default:
					for _, m := range matched {
						if isModelFree(m) {
							free = true
							break
						}
					}
				}
				entry.Free = free
				if len(matched) == 0 {
					entry.addRouteFacts(ModelInfoSnap{ID: route.Model, IsFree: boolPtr(free)}, levels, false)
				} else {
					for i, m := range matched {
						entry.addRouteFacts(m, matchedLevels[i], false)
					}
				}
				attachGlobalRouterEntryCards(p, harness, &entry, entry.cardModel)
				out[harness] = append(out[harness], entry)
			}
		}
	}
	return out, true
}

func firstGlobalRouterRoute(model GlobalRouterModel) GlobalRouterRoute {
	for _, route := range model.Routes {
		if route.Enabled {
			return route
		}
	}
	if len(model.Routes) > 0 {
		return model.Routes[0]
	}
	return GlobalRouterRoute{}
}

func buildGlobalRouterStatus(p Paths, ws WorkspaceResolution) (globalRouterStatus, error) {
	cfg, err := loadGlobalRouterConfig(p)
	if err != nil {
		return globalRouterStatus{}, err
	}
	reg, err := loadRegistry(p)
	if err != nil {
		return globalRouterStatus{}, err
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		return globalRouterStatus{}, err
	}
	policy := resolveWorkspacePolicy(reg, st.Profiles, ws)
	snaps := fetchAllQuotaSnapshots(st)
	status := globalRouterStatus{
		Config:      cfg,
		ModelStatus: make(map[string]globalRouterModelStatus, len(cfg.Models)),
		Sources:     buildGlobalRouterSources(p, reg, st, snaps),
	}
	snapshot, snapshotErr := apipool.Store{DataDir: p.DataDir}.Load()
	now := time.Now()
	for _, model := range cfg.Models {
		ms := globalRouterModelStatus{TotalRoutes: len(model.Routes)}
		if !model.Enabled {
			ms.Reason = "model disabled"
		} else if model.Kind == "api_pool" {
			for i, route := range model.Routes {
				if !route.Enabled {
					continue
				}
				target, terr := resolveGlobalRouterRouteTarget(p, reg, policy, model, route, i, nil)
				if terr == nil && globalRouterRouteAvailable(target, snapshot, snapshotErr, now) {
					ms.HealthyRoutes++
				}
			}
			if ms.HealthyRoutes > 0 {
				ms.Ready = true
			} else if len(model.Routes) == 0 {
				ms.Reason = "no routes configured"
			} else {
				ms.Reason = "no enabled route has an available upstream credential"
			}
		} else if model.Kind == "native" {
			for _, route := range model.Routes {
				if route.Enabled && globalRouterNativeRouteEligible(reg, st, snaps, policy, route, nil) {
					ms.HealthyRoutes++
				}
			}
			if ms.HealthyRoutes > 0 {
				ms.Ready = true
			} else if len(model.Routes) == 0 {
				ms.Reason = "no routes configured"
			} else {
				ms.Reason = "no eligible account is available for the configured harness"
			}
		} else {
			ms.Reason = "unsupported model kind"
		}
		status.ModelStatus[model.ID] = ms
	}
	return status, nil
}

type globalRouterModelCollector struct {
	models []globalRouterSourceModel
	seen   map[string]int
}

func (c *globalRouterModelCollector) add(id, name string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = id
	}
	if c.seen == nil {
		c.seen = map[string]int{}
	}
	key := strings.ToLower(id)
	if idx, ok := c.seen[key]; ok {
		if c.models[idx].Name == c.models[idx].ID && name != id {
			c.models[idx].Name = name
		}
		return
	}
	c.seen[key] = len(c.models)
	c.models = append(c.models, globalRouterSourceModel{ID: id, Name: name})
}

func (c *globalRouterModelCollector) finish() []globalRouterSourceModel {
	sort.Slice(c.models, func(i, j int) bool {
		return strings.ToLower(c.models[i].ID) < strings.ToLower(c.models[j].ID)
	})
	if c.models == nil {
		return []globalRouterSourceModel{}
	}
	return c.models
}

func buildGlobalRouterSources(p Paths, reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap) globalRouterSources {
	apiCatalogs := map[string]*globalRouterModelCollector{}
	getCollector := func(id string) *globalRouterModelCollector {
		if apiCatalogs[id] == nil {
			apiCatalogs[id] = &globalRouterModelCollector{}
		}
		return apiCatalogs[id]
	}
	for _, id := range []string{"go", "zen", openRouterProvider} {
		getCollector(id)
	}
	for _, id := range reg.APIKeyProviderOrder {
		if _, ok := reg.apiKeyProvider(id); !ok || id == googleStudioKeys.ID || id == openRouterProvider {
			continue
		}
		getCollector(id)
	}
	for _, a := range reg.Accounts {
		if isRouterOpencodeAccount(a) {
			for _, model := range a.EnabledModels {
				if source, raw := routerOpencodeModelSource(ModelInfoSnap{ID: model}); source != "" && isRouterChatModel(ModelInfoSnap{ID: raw}) {
					getCollector(source).add(raw, raw)
				}
			}
		}
	}
	for accID, snap := range snaps {
		if snap.Status != "ok" {
			continue
		}
		for _, raw := range snap.Models {
			m := normalizeCatalogModelForAccount("opencode", accID, snap, raw)
			if skipModelInCatalogForAccount("opencode", accID, snap, m) || isDecisionOnlyModel(m) || !isRouterChatModel(m) {
				continue
			}
			if source, id := routerOpencodeModelSource(m); source != "" {
				getCollector(source).add(id, m.Name)
			}
		}
	}
	for _, provider := range reg.opencodeAPIKeyProviders() {
		switch provider.ID {
		case openRouterProvider:
			for _, m := range loadWorkerAPICatalogWithManual(p, openRouterKeys) {
				if strings.HasPrefix(m.ID, openRouterProvider+"/") && isRouterChatModel(m) {
					getCollector(openRouterProvider).add(normalizeGlobalRouterRawModel(openRouterProvider, m.ID), m.Name)
				}
			}
			for _, k := range append(append([]APIKeyEntry{}, loadGlobalRouterAPIKeys(p, provider)...), loadGlobalRouterOverrideAPIKeys(p, provider)...) {
				for _, model := range k.EnabledModels {
					if id := routerOpenRouterModelID(model); id != "" && isRouterChatModel(ModelInfoSnap{ID: model}) {
						getCollector(openRouterProvider).add(id, id)
					}
				}
			}
		case googleStudioKeys.ID:
		default:
			for _, m := range provider.Models {
				if isRouterChatModel(ModelInfoSnap{ID: m.ID}) {
					getCollector(provider.ID).add(m.ID, m.Name)
				}
			}
			for _, m := range loadRegisteredProviderCatalog(p, provider) {
				if raw, ok := strings.CutPrefix(m.ID, provider.ID+"/"); ok && isRouterChatModel(m) {
					getCollector(provider.ID).add(raw, m.Name)
				}
			}
		}
	}
	for _, providerID := range []string{"go", "zen", openRouterProvider} {
		for _, m := range loadManualAPIModels(p, providerID) {
			if isRouterChatModel(ModelInfoSnap{ID: m.ID}) {
				getCollector(providerID).add(m.ID, m.Name)
			}
		}
	}

	apiSource := make([]globalRouterAPIProviderSource, 0, len(apiCatalogs))
	orderedAPI := []string{"go", "zen", openRouterProvider}
	for _, id := range reg.APIKeyProviderOrder {
		if _, ok := apiCatalogs[id]; ok && !slices.Contains(orderedAPI, id) && id != googleStudioKeys.ID {
			orderedAPI = append(orderedAPI, id)
		}
	}
	for _, id := range orderedAPI {
		collector := apiCatalogs[id]
		if collector == nil {
			collector = &globalRouterModelCollector{}
		}
		label := id
		switch id {
		case "go":
			label = "OpenCode Go"
		case "zen":
			label = "OpenCode Zen"
		case openRouterProvider:
			label = "OpenRouter"
		default:
			if provider, ok := reg.apiKeyProvider(id); ok && strings.TrimSpace(provider.Label) != "" {
				label = provider.Label
			}
		}
		apiSource = append(apiSource, globalRouterAPIProviderSource{ID: id, Label: label, Models: collector.finish()})
	}

	nativeSource := make([]globalRouterNativeHarnessSource, 0, 4)
	for _, spec := range harnessSpecs {
		h := spec.Meta.ID
		if !globalRouterNativeHarnesses[h] {
			continue
		}
		collector := &globalRouterModelCollector{}
		for _, a := range reg.Accounts {
			if !strings.EqualFold(a.Harness, h) || a.AuthProvider != "" || a.Provider != "" {
				continue
			}
			for _, model := range a.EnabledModels {
				if isRouterChatModel(ModelInfoSnap{ID: model}) {
					collector.add(model, model)
				}
			}
			snap, ok := snaps[a.ID]
			if !ok || snap.Status != "ok" {
				continue
			}
			for _, raw := range snap.Models {
				m := normalizeCatalogModelForAccount(h, a.ID, snap, raw)
				if skipModelInCatalogForAccount(h, a.ID, snap, m) || isDecisionOnlyModel(m) || !isRouterChatModel(m) {
					continue
				}
				fid := formatAccountModelIDForAccount(h, a.ID, snap, m)
				if fid != "" {
					collector.add(fid, m.Name)
				}
			}
		}
		if len(collector.models) == 0 && h == "zcode" {
			for _, id := range zcodeCodingPlanSourceModels() {
				collector.add(id, id)
			}
		}
		nativeSource = append(nativeSource, globalRouterNativeHarnessSource{
			Harness: h, Label: spec.Meta.Label, Models: collector.finish(),
		})
	}
	return globalRouterSources{APIProviders: apiSource, NativeHarnesses: nativeSource}
}

func loadGlobalRouterAPIKeys(p Paths, provider apiKeyProvider) []APIKeyEntry {
	cfg, err := loadAPIKeyConfig(p, provider, "")
	if err != nil {
		return nil
	}
	return cfg.Keys
}

func loadGlobalRouterOverrideAPIKeys(p Paths, provider apiKeyProvider) []APIKeyEntry {
	cfg, err := loadAPIKeyConfig(p, provider, "")
	if err != nil {
		return nil
	}
	return cfg.OverrideKeys
}

func zcodeCodingPlanSourceModels() []string {
	return zcodecatalog.CodingPlanModels()
}

const globalRouterUsage = "usage: herdr-pool global-router <status|set-strict|toggle|save|remove> ..."

func cmdGlobalRouter(p Paths, args []string) {
	if len(args) == 0 {
		args = []string{"status"}
	}
	command := args[0]
	fs := flag.NewFlagSet("global-router "+command, flag.ContinueOnError)
	spaceFlag := fs.String("space", "", "explicit space folder path")
	spaceIDFlag := fs.String("space-id", "", "Herdr Space ID; use its ID-scoped policy")
	switch command {
	case "status":
	case "set-strict":
		fs.String("enabled", "", "enable or disable Strict JEV mode (true|false)")
		fs.Int64("revision", -1, "current global router revision")
	case "toggle":
		fs.String("id", "", "global router model ID")
		fs.String("enabled", "", "enable or disable the model (true|false)")
		fs.Int64("revision", -1, "current global router revision")
	case "remove":
		fs.String("id", "", "global router model ID")
		fs.Int64("revision", -1, "current global router revision")
	case "save":
		fs.Int64("revision", -1, "current global router revision")
		fs.String("file", "", "path to the complete global router configuration JSON")
		fs.String("config-json", "", "complete global router configuration JSON")
	default:
		fatal("%s", globalRouterUsage)
	}
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		fatal("%s", globalRouterUsage)
	}
	revisionFlag := int64(-1)
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "revision" {
			revisionFlag, _ = strconv.ParseInt(f.Value.String(), 10, 64)
			if revisionFlag < 0 {
				fatal("--revision must be a non-negative integer")
			}
		}
	})
	var expected *int64
	if revisionFlag >= 0 {
		v := revisionFlag
		expected = &v
	}
	statusFor := func() globalRouterStatus {
		reg, err := loadRegistry(p)
		if err != nil {
			fatal("%v", err)
		}
		ws, err := resolveSpaceWorkspace(p, reg, "", *spaceFlag, *spaceIDFlag, false)
		if err != nil {
			fatal("%v", err)
		}
		status, err := buildGlobalRouterStatus(p, ws)
		if err != nil {
			fatal("%v", err)
		}
		return status
	}
	switch command {
	case "status":
		printJSON(statusFor())
	case "set-strict":
		raw := strings.TrimSpace(fs.Lookup("enabled").Value.String())
		enabled, err := strconv.ParseBool(raw)
		if raw == "" || err != nil {
			fatal("--enabled must be true or false")
		}
		if _, err := updateGlobalRouterConfig(p, expected, func(cfg *GlobalRouterConfig) error {
			cfg.StrictJEV = enabled
			return nil
		}); err != nil {
			fatal("%v", err)
		}
		printJSON(statusFor())
	case "toggle":
		id := strings.TrimSpace(fs.Lookup("id").Value.String())
		raw := strings.TrimSpace(fs.Lookup("enabled").Value.String())
		enabled, err := strconv.ParseBool(raw)
		if id == "" || raw == "" || err != nil {
			fatal("--id and --enabled=true|false are required")
		}
		if _, err := updateGlobalRouterConfig(p, expected, func(cfg *GlobalRouterConfig) error {
			_, idx, ok := findGlobalRouterModel(*cfg, id)
			if !ok {
				return fmt.Errorf("global router model %q not found", id)
			}
			cfg.Models[idx].Enabled = enabled
			return nil
		}); err != nil {
			fatal("%v", err)
		}
		printJSON(statusFor())
	case "remove":
		id := strings.TrimSpace(fs.Lookup("id").Value.String())
		if id == "" {
			fatal("--id is required")
		}
		if _, err := updateGlobalRouterConfig(p, expected, func(cfg *GlobalRouterConfig) error {
			_, idx, ok := findGlobalRouterModel(*cfg, id)
			if !ok {
				return fmt.Errorf("global router model %q not found", id)
			}
			cfg.Models = append(cfg.Models[:idx], cfg.Models[idx+1:]...)
			return nil
		}); err != nil {
			fatal("%v", err)
		}
		printJSON(statusFor())
	case "save":
		if revisionFlag < 0 {
			fatal("--revision is required")
		}
		file := strings.TrimSpace(fs.Lookup("file").Value.String())
		rawJSON := strings.TrimSpace(fs.Lookup("config-json").Value.String())
		if (file == "") == (rawJSON == "") {
			fatal("use exactly one of --file PATH or --config-json JSON")
		}
		var raw []byte
		if file != "" {
			data, err := os.ReadFile(file)
			if err != nil {
				fatal("read %s: %v", file, err)
			}
			raw = data
		} else {
			raw = []byte(rawJSON)
		}
		if len(raw) > globalRouterMaxConfigSize {
			fatal("global router configuration is too large")
		}
		if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			fatal("invalid global router configuration")
		}
		var payload GlobalRouterConfig
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&payload); err != nil {
			fatal("invalid global router configuration: %v", err)
		}
		if decoder.Decode(new(json.RawMessage)) != io.EOF {
			fatal("invalid global router configuration: trailing data")
		}
		if payload.Version == 0 {
			payload.Version = globalRouterConfigVersion
		}
		if payload.Version != globalRouterConfigVersion {
			fatal("unsupported global router version %d", payload.Version)
		}
		if payload.Revision != 0 && expected != nil && payload.Revision != *expected {
			fatal("global router revision conflict (payload %d, expected %d)", payload.Revision, *expected)
		}
		if _, err := updateGlobalRouterConfig(p, expected, func(cfg *GlobalRouterConfig) error {
			cfg.StrictJEV = payload.StrictJEV
			cfg.Models = payload.Models
			if cfg.Models == nil {
				cfg.Models = []GlobalRouterModel{}
			}
			if err := validateGlobalRouterConfig(cfg); err != nil {
				return err
			}
			return nil
		}); err != nil {
			fatal("%v", err)
		}
		printJSON(statusFor())
	}
}
