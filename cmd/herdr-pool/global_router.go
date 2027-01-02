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
	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
	"herdr-pool/internal/modelcards"
	"herdr-pool/shared/commandcode"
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
	Effort   string `json:"effort,omitempty"`
	Enabled  bool   `json:"enabled"`
}

type globalRouterRouteStatus struct {
	Ready   bool   `json:"ready"`
	Missing bool   `json:"missing,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type globalRouterModelStatus struct {
	Ready         bool                      `json:"ready"`
	HealthyRoutes int                       `json:"healthy_routes"`
	TotalRoutes   int                       `json:"total_routes"`
	MissingRoutes int                       `json:"missing_routes,omitempty"`
	Reason        string                    `json:"reason"`
	RouteStatus   []globalRouterRouteStatus `json:"route_status,omitempty"`
}

type globalRouterSourceModel struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`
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

const (
	globalRouterProtocolOpenAI    = "openai"
	globalRouterProtocolGemini    = "gemini"
	globalRouterProtocolAnthropic = "anthropic"
)

func isCommandCodeAnthropicOnlyModel(rawModel string) bool {
	id := strings.ToLower(strings.TrimSpace(rawModel))
	id = strings.TrimPrefix(id, commandcode.Provider+"/")
	return strings.HasPrefix(id, "claude-") || strings.HasPrefix(id, "anthropic/claude")
}

func globalRouterRouteProtocol(provider, model string) string {
	switch strings.TrimSpace(provider) {
	case googleStudioKeys.ID:
		return globalRouterProtocolGemini
	case "commandcode":
		if isCommandCodeAnthropicOnlyModel(model) {
			return globalRouterProtocolAnthropic
		}
		return globalRouterProtocolOpenAI
	default:
		return globalRouterProtocolOpenAI
	}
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
		modelProtocol := ""
		hasGoogleRoute := false
		hasNonGoogleRoute := false
		for j, route := range m.Routes {
			if !validRouterField(route.Model, 256) {
				return fmt.Errorf("model %q route %d has an invalid model", m.ID, j+1)
			}
			if route.Effort != "" {
				effort := strings.ToLower(strings.TrimSpace(route.Effort))
				if !validRouterField(effort, 32) {
					return fmt.Errorf("model %q route %d has an invalid reasoning effort %q", m.ID, j+1, route.Effort)
				}
				m.Routes[j].Effort = effort
			}
			switch m.Kind {
			case "api_pool":
				if !validRouterField(route.Provider, 64) || !globalRouterProviderPattern.MatchString(route.Provider) {
					return fmt.Errorf("model %q route %d has an invalid provider", m.ID, j+1)
				}
				if route.Harness != "" {
					return fmt.Errorf("model %q route %d cannot set a native harness", m.ID, j+1)
				}
				protocol := globalRouterRouteProtocol(route.Provider, route.Model)
				if strings.TrimSpace(route.Provider) == googleStudioKeys.ID {
					hasGoogleRoute = true
				} else {
					hasNonGoogleRoute = true
				}
				if modelProtocol == "" {
					modelProtocol = protocol
				} else if protocol != modelProtocol {
					googleInvolved := protocol == globalRouterProtocolGemini || modelProtocol == globalRouterProtocolGemini
					if googleInvolved || strings.TrimSpace(route.Provider) == googleStudioKeys.ID {
						return fmt.Errorf("model %q cannot mix google-ai-studio with other providers: all enabled gai-* keys already auto-rotate under one google-ai-studio route", m.ID)
					}
					return fmt.Errorf("model %q cannot mix Anthropic-only Command Code model %q with OpenAI-compatible providers", m.ID, route.Model)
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
		if hasGoogleRoute && hasNonGoogleRoute {
			return fmt.Errorf("model %q cannot mix google-ai-studio with other providers: all enabled gai-* keys already auto-rotate under one google-ai-studio route", m.ID)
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
	case googleStudioKeys.ID:
		prefixes = []string{googleOpencodeProvider + "/", googleStudioKeys.ID + "/"}
	case "zcode":
		prefixes = []string{"zcode/", "zai/", "bigmodel/"}
	case "commandcode":
		prefixes = []string{"commandcode/"}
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
	case googleStudioKeys.ID:
		return googleOpencodeProvider + "/" + raw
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

type globalRouterNativeEffortInfo struct {
	Harness       string
	Variants      map[string]GlobalRouterRoute
	OrderedLevels []string
	DefaultRoute  GlobalRouterRoute
}

func splitNativeEffortModel(harness, modelID, explicitEffort string) (baseModel, effort string, ok bool) {
	trimmed := strings.TrimSpace(modelID)
	if trimmed == "" {
		return "", "", false
	}
	if eff := strings.ToLower(strings.TrimSpace(explicitEffort)); eff != "" {
		return trimmed, eff, true
	}
	i := strings.LastIndexByte(trimmed, '-')
	if i <= 0 || i == len(trimmed)-1 {
		return "", "", false
	}
	suffix := strings.ToLower(trimmed[i+1:])
	switch suffix {
	case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		return trimmed[:i], suffix, true
	default:
		return "", "", false
	}
}

func inspectGlobalRouterNativeEffortModel(model GlobalRouterModel) (globalRouterNativeEffortInfo, bool) {
	if model.Kind != "native" || len(model.Routes) == 0 {
		return globalRouterNativeEffortInfo{}, false
	}
	harness := ""
	variants := make(map[string]GlobalRouterRoute, len(model.Routes))
	var rawLevels []string
	var defaultRoute GlobalRouterRoute
	hasDefault := false
	hasExplicitSingle := len(model.Routes) == 1 &&
		!strings.EqualFold(strings.TrimSpace(model.ID), strings.TrimSpace(model.Routes[0].Model)) &&
		strings.TrimSpace(model.Routes[0].Effort) != ""
	if len(model.Routes) < 2 && !hasExplicitSingle {
		return globalRouterNativeEffortInfo{}, false
	}
	for _, route := range model.Routes {
		h := strings.ToLower(strings.TrimSpace(route.Harness))
		if h == "" || !globalRouterNativeHarnesses[h] {
			return globalRouterNativeEffortInfo{}, false
		}
		if harness == "" {
			harness = h
		} else if harness != h {
			return globalRouterNativeEffortInfo{}, false
		}
		_, eff, ok := splitNativeEffortModel(h, route.Model, route.Effort)
		if !ok {
			return globalRouterNativeEffortInfo{}, false
		}
		if !route.Enabled {
			continue
		}
		if _, dup := variants[eff]; dup {
			return globalRouterNativeEffortInfo{}, false
		}
		variants[eff] = route
		rawLevels = append(rawLevels, eff)
		if !hasDefault {
			defaultRoute = route
			hasDefault = true
		}
	}
	return globalRouterNativeEffortInfo{
		Harness:       harness,
		Variants:      variants,
		OrderedLevels: sortGlobalRouterLevels(rawLevels),
		DefaultRoute:  defaultRoute,
	}, true
}

func globalRouterStrictForPolicy(cfg GlobalRouterConfig, policy ResolvedSpacePolicy) bool {
	mode := strings.ToLower(strings.TrimSpace(policy.StrictGlobalRouter))
	if mode == "" || mode == "inherit" {
		mode = strings.ToLower(strings.TrimSpace(policy.RawPolicy.StrictGlobalRouter))
	}
	switch mode {
	case "true":
		return true
	case "false":
		return false
	default:
		return cfg.StrictJEV
	}
}

func globalRouterModelEnabledForPolicy(model GlobalRouterModel, policy ResolvedSpacePolicy) bool {
	if override, ok := policy.EffectiveGlobalRouterOverrides[model.ID]; ok {
		return override
	}
	if override, ok := policy.RawPolicy.GlobalRouterModelOverrides[model.ID]; ok {
		return override
	}
	return model.Enabled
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
		if !globalRouterModelEnabledForPolicy(candidate, policy) || candidate.Kind != "native" {
			continue
		}
		for _, route := range candidate.Routes {
			if !route.Enabled || (harness != "" && !strings.EqualFold(route.Harness, harness)) {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(route.Model), model) {
				policy.AccountStrategy = globalRouterEffectiveStrategy(candidate, policy)
				if globalRouterStrictForPolicy(cfg, policy) {
					policy.EffectiveEnabledModels = nil
					policy.EffectiveDisabledModels = nil
					policy.EffectiveDisabledEfforts = nil
				}
				return policy
			}
		}
	}
	return policy
}

func resolveGlobalRouterNativeLaunch(p Paths, harness, modelQuery, effortQuery string, policy ResolvedSpacePolicy) (resolvedHarness, resolvedModel, resolvedEffort string, resolvedPolicy ResolvedSpacePolicy, matched bool, err error) {
	modelQuery = strings.TrimSpace(modelQuery)
	if modelQuery == "" {
		return "", "", "", policy, false, nil
	}
	cfg, loadErr := loadGlobalRouterConfig(p)
	if loadErr != nil {
		return "", "", "", policy, false, nil
	}
	harness = strings.ToLower(strings.TrimSpace(harness))
	effortQuery = strings.ToLower(strings.TrimSpace(effortQuery))
	for _, candidate := range cfg.Models {
		if candidate.Kind != "native" || !strings.EqualFold(candidate.ID, modelQuery) {
			continue
		}
		if harness != "" {
			harnessMatches := false
			for _, route := range candidate.Routes {
				if strings.EqualFold(route.Harness, harness) {
					harnessMatches = true
					break
				}
			}
			if !harnessMatches {
				continue
			}
		}
		if !globalRouterModelEnabledForPolicy(candidate, policy) {
			return "", "", "", policy, false, fmt.Errorf("global router model %q is disabled", candidate.ID)
		}
		outPolicy := policy
		outPolicy.AccountStrategy = globalRouterEffectiveStrategy(candidate, policy)
		if globalRouterStrictForPolicy(cfg, policy) {
			outPolicy.EffectiveEnabledModels = nil
			outPolicy.EffectiveDisabledModels = nil
			outPolicy.EffectiveDisabledEfforts = nil
		}
		if info, isVariant := inspectGlobalRouterNativeEffortModel(candidate); isVariant {
			if len(info.OrderedLevels) == 0 {
				return "", "", "", policy, false, fmt.Errorf("global router model %q has no enabled routes", candidate.ID)
			}
			chosen := info.DefaultRoute
			if effortQuery != "" {
				if direct, ok := info.Variants[effortQuery]; ok {
					chosen = direct
				} else if mapped, strip := mapGlobalRouterEffort(effortQuery, "", info.OrderedLevels, true); !strip && mapped != "" {
					if target, ok := info.Variants[mapped]; ok {
						chosen = target
					}
				}
			}
			outEffort := effortQuery
			if info.Harness == "agy" {
				// AGY encodes reasoning effort inside the model ID suffix itself.
				outEffort = ""
			} else if strings.TrimSpace(chosen.Effort) != "" {
				outEffort = strings.ToLower(strings.TrimSpace(chosen.Effort))
			}
			return info.Harness, strings.TrimSpace(chosen.Model), outEffort, outPolicy, true, nil
		}
		for _, route := range candidate.Routes {
			if !route.Enabled {
				continue
			}
			if harness != "" && !strings.EqualFold(route.Harness, harness) {
				continue
			}
			outEffort := effortQuery
			if strings.EqualFold(route.Harness, "agy") {
				if _, _, hasSuffix := splitNativeEffortModel(route.Harness, route.Model, ""); hasSuffix {
					outEffort = ""
				}
			} else if outEffort == "" && strings.TrimSpace(route.Effort) != "" {
				outEffort = strings.ToLower(strings.TrimSpace(route.Effort))
			}
			return strings.ToLower(strings.TrimSpace(route.Harness)), strings.TrimSpace(route.Model), outEffort, outPolicy, true, nil
		}
		return "", "", "", policy, false, fmt.Errorf("global router model %q has no enabled routes", candidate.ID)
	}
	return "", "", "", policy, false, nil
}

type globalRouterResolvedRoute struct {
	Index           int
	Route           GlobalRouterRoute
	ProviderID      string
	Provider        apiKeyProvider
	Protocol        string
	BaseURL         string
	ReasoningFormat string
	Model           string
	FormattedModel  string
	CredentialIDs   []string
	Credentials     map[string]apiCredential
	Offline         bool
}

func globalRouterModelProtocol(model GlobalRouterModel) string {
	onlyProvider := ""
	multipleProviders := false
	hasExplicitEffort := false
	hasAnthropicOnly := false
	for _, route := range model.Routes {
		if !route.Enabled {
			continue
		}
		provider := strings.TrimSpace(route.Provider)
		if provider == googleStudioKeys.ID {
			return globalRouterProtocolGemini
		}
		if provider == "commandcode" && isCommandCodeAnthropicOnlyModel(route.Model) {
			hasAnthropicOnly = true
		}
		if strings.TrimSpace(route.Effort) != "" {
			hasExplicitEffort = true
		}
		if onlyProvider == "" {
			onlyProvider = provider
		} else if onlyProvider != provider {
			multipleProviders = true
		}
	}
	if !multipleProviders && (onlyProvider == "zcode" || onlyProvider == "commandcode") {
		if hasAnthropicOnly || !hasExplicitEffort {
			return globalRouterProtocolAnthropic
		}
	}
	return globalRouterProtocolOpenAI
}

// Global Router routing replaces legacy per-key Pool/Separate/Off and model
// checkbox flags. Only a custom Space account list (UseDefaultAccounts=false)
// restricts membership, in addition to the caller's explicit exclusions.
func globalRouterSpaceAllowsAccount(policy ResolvedSpacePolicy, id string) bool {
	if policy.UseDefaultAccounts || policy.RawPolicy.UseDefaultAccounts {
		return true
	}
	if policy.RawPolicy.AllowedAccounts != nil {
		return slices.Contains(policy.RawPolicy.AllowedAccounts, id)
	}
	return slices.Contains(policy.AllowedAccounts, id)
}

// globalRouterAPIKeyEnabled reports whether an API key entry is active for
// Global Router routing. On OpenCode API providers (Google AI Studio,
// OpenRouter, and custom OpenAI-compatible providers), k.Enabled is the
// independent Hindsight checkbox while k.AllowHerdr / k.PoolMode controls
// Herdr access. A key is excluded only when both Hindsight and Herdr are off.
func globalRouterAPIKeyEnabled(k APIKeyEntry) bool {
	if !validAPIKey(k.APIKey) {
		return false
	}
	return k.Enabled || k.AllowHerdr || k.configuredPoolMode() != "off"
}

func globalRouterEffectiveAPIKeys(p Paths, provider apiKeyProvider) []APIKeyEntry {
	cfg, err := loadAPIKeyConfig(p, provider, "")
	if err != nil {
		return nil
	}
	if cfg.OverrideEnabled {
		return cfg.OverrideKeys
	}
	return cfg.Keys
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

func globalRouterZcodeChatBaseURL(p Paths, a Account, reg Registry, rawBaseURL string) string {
	if env := strings.TrimRight(strings.TrimSpace(os.Getenv("ZCODE_BASE_URL")), "/"); env != "" {
		return env
	}
	proxyURL := ""
	if a.ProxyID != "" {
		if pr, _, ok := findProxyByID(reg.Proxies, a.ProxyID); ok {
			proxyURL = pr.URL
		}
	}
	if _, base := hindroute.ZcodeCredentials(p.VaultsDir, a.ID, a.ProxyID, proxyURL); base != "" {
		return strings.TrimRight(base, "/")
	}
	trimmed := strings.TrimSpace(rawBaseURL)
	lower := strings.ToLower(trimmed)
	switch {
	case trimmed == "":
		return hindroute.DefaultZcodeChatBaseURL
	case strings.Contains(lower, "bigmodel.cn"):
		return hindroute.DefaultBigModelChatBaseURL
	case strings.Contains(lower, "z.ai"):
		return hindroute.DefaultZcodeChatBaseURL
	default:
		return strings.TrimRight(trimmed, "/")
	}
}

func resolveGlobalRouterRouteTarget(p Paths, reg Registry, policy ResolvedSpacePolicy, model GlobalRouterModel, route GlobalRouterRoute, index int, exclude map[string]bool) (globalRouterResolvedRoute, error) {
	providerID := strings.TrimSpace(route.Provider)
	raw := normalizeGlobalRouterRawModel(providerID, route.Model)
	target := globalRouterResolvedRoute{
		Index: index, Route: route, ProviderID: providerID,
		Protocol: globalRouterRouteProtocol(providerID, raw),
		Model:    raw, Credentials: map[string]apiCredential{},
	}
	if raw == "" || providerID == "" {
		return target, nil
	}
	target.FormattedModel = formatGlobalRouterModelID(route)
	if policy.NetworkMode == NetModeOffline {
		target.Offline = true
		return target, nil
	}
	addKey := func(id string, k APIKeyEntry) {
		id = strings.TrimSpace(id)
		if id == "" || exclude[id] || !globalRouterAPIKeyEnabled(k) || !globalRouterSpaceAllowsAccount(policy, id) {
			return
		}
		proxy, ok := validateGlobalRouterProxy(reg, k.ProxyID)
		if !ok {
			return
		}
		if _, exists := target.Credentials[id]; exists {
			return
		}
		target.CredentialIDs = append(target.CredentialIDs, id)
		target.Credentials[id] = apiCredential{
			secret: strings.TrimSpace(k.APIKey), project: strings.TrimSpace(k.QuotaProject),
			label: safeCatalogText(k.Label, k.APIKey), proxy: proxy,
		}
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
			if a.Pending || exclude[a.ID] || !globalRouterSpaceAllowsAccount(policy, a.ID) {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(a.Harness), "opencode") || a.Provider != "" || a.AuthProvider != "" {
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
	case googleStudioKeys.ID:
		target.Provider = googleStudioKeys
		target.ReasoningFormat = "gemini"
		target.BaseURL = strings.TrimRight(googleStudioKeys.BaseURL, "/")
		for _, k := range globalRouterEffectiveAPIKeys(p, googleStudioKeys) {
			addKey(k.ID, k)
		}
	case "zcode":
		target.Provider = apiKeyProvider{ID: "zcode", Label: zcodeOpencodeLabel, Prefix: "zcode", OpenCode: true}
		target.ReasoningFormat = "zcode"
		target.BaseURL = globalRouterURLEnv("ZCODE_BASE_URL", hindroute.DefaultZcodeChatBaseURL)
		for _, a := range reg.Accounts {
			if a.Pending || exclude[a.ID] || !globalRouterSpaceAllowsAccount(policy, a.ID) {
				continue
			}
			if !isZcodeOpencodeAccount(a.Harness, a.Provider, a.AuthProvider) {
				continue
			}
			key, baseURL, err := readZcodeVaultCredential(p.VaultPath(a.ID))
			if err != nil || key == "" {
				continue
			}
			if _, err := zcodeUpstreamMessagesURL(baseURL); err != nil {
				continue
			}
			proxy, ok := validateGlobalRouterProxy(reg, a.ProxyID)
			if !ok {
				continue
			}
			chatBase := globalRouterZcodeChatBaseURL(p, a, reg, baseURL)
			target.CredentialIDs = append(target.CredentialIDs, a.ID)
			target.Credentials[a.ID] = apiCredential{
				secret: key, label: safeCatalogText(a.Label, key),
				baseURL: chatBase, proxy: proxy,
			}
		}
	case "commandcode":
		target.Provider = apiKeyProvider{ID: "commandcode", Label: "Command Code", Prefix: "commandcode", OpenCode: true}
		target.ReasoningFormat = "commandcode"
		target.BaseURL = globalRouterURLEnv("COMMANDCODE_BASE_URL", commandcode.APIBase+commandcode.ProviderPath)
		for _, a := range reg.Accounts {
			if a.Pending || exclude[a.ID] || !globalRouterSpaceAllowsAccount(policy, a.ID) {
				continue
			}
			if a.Harness != "opencode" || a.Provider != "" || !isCommandCodeAuthProvider(a.AuthProvider) {
				continue
			}
			key, err := commandcode.ReadKey(p.VaultPath(a.ID))
			if err != nil || strings.TrimSpace(key) == "" {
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
		if !ok {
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
		for _, k := range globalRouterEffectiveAPIKeys(p, provider) {
			addKey(k.ID, k)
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

func globalRouterModelMatchesAnthropic(provider, id, model string) bool {
	switch provider {
	case "zcode":
		return strings.EqualFold(stripZcodeProviderPrefix(id), stripZcodeProviderPrefix(model))
	case "commandcode":
		rawID, ok := commandcode.RawID(id)
		if !ok {
			rawID = strings.TrimSpace(id)
		}
		rawModel := strings.TrimPrefix(strings.TrimSpace(model), commandcode.Provider+"/")
		return strings.EqualFold(rawID, rawModel)
	}
	return false
}

func globalRouterAnthropicSnapshotModel(provider, account string, snap AccountQuotaSnap, model string) (ModelInfoSnap, bool) {
	var candidates []ModelInfoSnap
	if provider == "zcode" {
		snap = withZcodeSnapshotAccount(account, snap)
	}
	for _, raw := range snap.Models {
		m := normalizeCatalogModelForAccount("opencode", account, snap, raw)
		if skipModelInCatalogForAccount("opencode", account, snap, m) || isDecisionOnlyModel(m) {
			continue
		}
		candidates = append(candidates, raw)
		if globalRouterModelMatchesAnthropic(provider, m.ID, model) ||
			globalRouterModelMatchesAnthropic(provider, formatAccountModelIDForAccount("opencode", account, snap, m), model) ||
			globalRouterModelMatchesAnthropic(provider, raw.ID, model) {
			return m, true
		}
	}
	_ = candidates
	return ModelInfoSnap{}, false
}

func globalRouterAnthropicAccountReady(provider, account, model string, snaps map[string]AccountQuotaSnap, policy ResolvedSpacePolicy, apiSnapshot apipool.Snapshot, apiErr error, now time.Time) bool {
	if apiErr != nil {
		return false
	}
	snap, ok := snaps[account]
	if !ok || snap.Status != "ok" {
		return false
	}
	if provider == "zcode" {
		snap = withZcodeSnapshotAccount(account, snap)
		if !isZcodeOpencodeSnapshot("opencode", account, snap) && !strings.EqualFold(strings.TrimSpace(snap.Harness), "zcode") {
			return false
		}
	} else if provider == "commandcode" {
		if snap.Provider != "" && !isCommandCodeAuthProvider(snap.Provider) {
			return false
		}
	}
	if len(snap.Models) > 0 {
		if _, found := globalRouterAnthropicSnapshotModel(provider, account, snap, model); !found {
			return false
		}
	}
	rawModel := strings.TrimPrefix(strings.TrimPrefix(model, "google/"), provider+"/")
	if provider == "zcode" {
		rawModel = stripZcodeProviderPrefix(rawModel)
	}
	formatted := provider + "/" + rawModel
	for _, key := range []string{model, rawModel, formatted} {
		if cd, inCooldown := modelCooldownForSnap(snap, key); inCooldown && cd.ResetTime != "" {
			if reset, err := time.Parse(time.RFC3339, cd.ResetTime); err == nil && reset.After(now) {
				return false
			}
		}
	}
	if provider == "commandcode" {
		if snap.creditOnly() {
			return true
		}
		if snap.Limits.Primary == nil && snap.RemainingCredits != nil && *snap.RemainingCredits <= 0 {
			return false
		}
	}
	if snap.Limits.Primary != nil {
		if _, _, _, _, _, _, exhausted := evalQuotaGroup(snap.Limits.Primary, policy.MinQuotaPct); exhausted {
			return false
		}
	} else if provider == "zcode" {
		return false
	}
	if block := apiSnapshot.Blocked(provider, account, rawModel, now); !block.Until.IsZero() {
		return false
	}
	return true
}

func globalRouterRouteHealthy(
	p Paths, policy ResolvedSpacePolicy, target globalRouterResolvedRoute,
	snaps map[string]AccountQuotaSnap,
	apiSnapshot apipool.Snapshot, apiErr error,
	googleSnapshot geminiquota.Snapshot, googleErr error,
	now time.Time,
) bool {
	if target.Offline || len(target.CredentialIDs) == 0 {
		return false
	}
	switch target.ProviderID {
	case googleStudioKeys.ID:
		if apiErr != nil || googleErr != nil {
			return false
		}
		if until := googleSnapshot.RoutingPauseUntil(target.Model); until.After(now) {
			return false
		}
		if block := apiSnapshot.Blocked(googleStudioKeys.ID, "", target.Model, now); !block.Until.IsZero() {
			return false
		}
		for _, id := range target.CredentialIDs {
			cred := target.Credentials[id]
			key := geminiquota.Key{ID: id, Project: cred.project}
			if block := googleKeyCooldown(googleSnapshot, apiSnapshot, key, target.Model, now); block.until.IsZero() {
				return true
			}
		}
		return false
	case "zcode", "commandcode":
		for _, id := range target.CredentialIDs {
			if globalRouterAnthropicAccountReady(target.ProviderID, id, target.Model, snaps, policy, apiSnapshot, apiErr, now) {
				return true
			}
		}
		return false
	default:
		return globalRouterRouteAvailable(target, apiSnapshot, apiErr, now)
	}
}

func globalRouterModelMatchesRoute(m ModelInfoSnap, target globalRouterResolvedRoute) bool {
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return false
	}
	switch target.ProviderID {
	case googleStudioKeys.ID:
		if strings.EqualFold(id, target.Model) {
			return true
		}
		if raw := googleStudioModelID(id); raw != "" && strings.EqualFold(raw, target.Model) {
			return true
		}
		if raw, ok := strings.CutPrefix(id, googleStudioKeys.ID+"/"); ok && strings.EqualFold(raw, target.Model) {
			return true
		}
		return false
	case "zcode", "commandcode":
		if globalRouterModelMatchesAnthropic(target.ProviderID, id, target.Model) {
			return true
		}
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
	case googleStudioKeys.ID:
		for _, m := range loadWorkerAPICatalogWithManual(p, googleStudioKeys) {
			if globalRouterModelMatchesRoute(m, target) {
				normalized := m
				normalized.ID = target.Model
				return normalized, true
			}
		}
	case "zcode":
		for _, id := range zcodeCodingPlanSourceModels() {
			m := normalizeZcodeModel(ModelInfoSnap{ID: id, Name: id})
			if globalRouterModelMatchesAnthropic("zcode", m.ID, target.Model) {
				return ModelInfoSnap{ID: target.Model, Name: m.Name, ReasoningLevels: slices.Clone(m.ReasoningLevels), ReasoningDefault: m.ReasoningDefault}, true
			}
		}
		if raw := strings.TrimSpace(target.Model); raw != "" {
			m := normalizeZcodeModel(ModelInfoSnap{ID: raw, Name: raw})
			return ModelInfoSnap{ID: target.Model, Name: m.Name, ReasoningLevels: slices.Clone(m.ReasoningLevels), ReasoningDefault: m.ReasoningDefault}, true
		}
	case "commandcode":
		// Snapshot catalogs supply endpoint support; without one, keep a
		// minimal chat-compatible model description.
		if raw := strings.TrimSpace(target.Model); raw != "" {
			return ModelInfoSnap{ID: target.Model, Name: raw, SupportedEndpoints: []string{commandcode.Chat}}, true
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

func globalRouterEffortRank(level string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "off", "none", "disabled":
		return 0, true
	case "minimal":
		return 1, true
	case "low":
		return 2, true
	case "medium", "med":
		return 3, true
	case "high":
		return 4, true
	case "xhigh", "very_high":
		return 5, true
	case "max":
		return 6, true
	default:
		return 0, false
	}
}

func sortGlobalRouterLevels(levels []string) []string {
	out := normalizeGlobalRouterLevels(levels)
	sort.SliceStable(out, func(i, j int) bool {
		ri, oki := globalRouterEffortRank(out[i])
		rj, okj := globalRouterEffortRank(out[j])
		if oki && okj && ri != rj {
			return ri < rj
		}
		if oki != okj {
			return oki
		}
		return out[i] < out[j]
	})
	return out
}

func unionGlobalRouterLevels(a, b []string) []string {
	combined := make([]string, 0, len(a)+len(b))
	combined = append(combined, a...)
	combined = append(combined, b...)
	return sortGlobalRouterLevels(combined)
}

// mapGlobalRouterEffort adapts a requested reasoning effort (or explicit
// per-route override) to the closest reasoning level supported by a route.
// When the route explicitly disables reasoning or its catalog marks the model
// as non-reasoning, strip is returned as true so reasoning parameters are
// omitted rather than rejected by the upstream provider.
func mapGlobalRouterEffort(requested, routeOverride string, supported []string, knownCatalog bool) (effective string, strip bool) {
	raw := strings.TrimSpace(routeOverride)
	if raw == "" {
		raw = strings.TrimSpace(requested)
	}
	eff := strings.ToLower(raw)
	if eff == "" || eff == "default" || eff == "auto" {
		return "", false
	}
	normalized := normalizeGlobalRouterLevels(supported)
	if eff == "off" || eff == "none" || eff == "disabled" {
		for _, level := range normalized {
			if level == "off" || level == "none" || level == "disabled" {
				return level, false
			}
		}
		return "", true
	}
	if len(normalized) > 0 {
		for _, level := range normalized {
			if strings.EqualFold(level, eff) {
				return level, false
			}
		}
		reqRank, hasReqRank := globalRouterEffortRank(eff)
		if hasReqRank {
			best := ""
			bestDiff := 100
			bestRank := -1
			for _, level := range normalized {
				rank, ok := globalRouterEffortRank(level)
				if !ok || rank == 0 {
					continue
				}
				diff := reqRank - rank
				if diff < 0 {
					diff = -diff
				}
				// Prefer closest rank; on exact tie prefer the higher level to preserve reasoning quality.
				if best == "" || diff < bestDiff || (diff == bestDiff && rank > bestRank) {
					best = level
					bestDiff = diff
					bestRank = rank
				}
			}
			if best != "" {
				return best, false
			}
			return "", true
		}
		return normalized[len(normalized)-1], false
	}
	if knownCatalog {
		return "", true
	}
	return eff, false
}

func resolveGlobalRouterRouteCapabilities(p Paths, reg Registry, target globalRouterResolvedRoute) (levels []string, knownCatalog bool) {
	switch target.ProviderID {
	case openRouterProvider:
		for _, m := range loadWorkerAPICatalogWithManual(p, openRouterKeys) {
			if globalRouterModelMatchesRoute(m, target) {
				return normalizeGlobalRouterLevels(m.ReasoningLevels), true
			}
		}
	case "zcode":
		for _, id := range zcodeCodingPlanSourceModels() {
			m := normalizeZcodeModel(ModelInfoSnap{ID: id, Name: id})
			if globalRouterModelMatchesAnthropic("zcode", m.ID, target.Model) {
				return normalizeGlobalRouterLevels(m.ReasoningLevels), true
			}
		}
		if raw := strings.TrimSpace(target.Model); raw != "" {
			m := normalizeZcodeModel(ModelInfoSnap{ID: raw, Name: raw})
			return normalizeGlobalRouterLevels(m.ReasoningLevels), len(m.ReasoningLevels) > 0
		}
	case "go", "zen":
		for _, m := range loadManualAPIModels(p, target.ProviderID) {
			if strings.EqualFold(m.ID, target.Model) && len(m.ReasoningLevels) > 0 {
				return normalizeGlobalRouterLevels(m.ReasoningLevels), true
			}
		}
	default:
		if provider, ok := reg.apiKeyProvider(target.ProviderID); ok {
			for _, m := range loadRegisteredProviderCatalog(p, provider) {
				if globalRouterModelMatchesRoute(m, target) {
					if len(m.ReasoningLevels) > 0 {
						return normalizeGlobalRouterLevels(m.ReasoningLevels), true
					}
					return nil, false
				}
			}
			for _, m := range provider.Models {
				if strings.EqualFold(m.ID, target.Model) && len(m.ReasoningLevels) > 0 {
					return normalizeGlobalRouterLevels(m.ReasoningLevels), true
				}
			}
		}
	}
	return nil, false
}

func compileGlobalRouterVirtualModel(model GlobalRouterModel, routeInfos []ModelInfoSnap, found []bool) (ModelInfoSnap, []string, bool) {
	ctx, out, haveCtx, haveOut := int64(0), int64(0), false, false
	var modalities []string
	haveModalities := false
	var unionLevels []string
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
		if levels := normalizeGlobalRouterLevels(info.ReasoningLevels); len(levels) > 0 {
			unionLevels = unionGlobalRouterLevels(unionLevels, levels)
		}
		if !isModelFree(info) {
			allFree = false
		}
	}
	levels := sortGlobalRouterLevels(model.ReasoningLevels)
	if len(levels) == 0 {
		levels = unionLevels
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
		switch model.Kind {
		case "api_pool":
			target := globalRouterCardRefKey("opencode", globalRouterProviderID+"/"+model.ID)
			source := globalRouterCardRefKey("opencode", globalRouterCardModelForRoute(model, firstGlobalRouterRoute(model)))
			if target != "" && source != "" && target != source {
				needed[target] = source
			}
		case "native":
			if info, isVariant := inspectGlobalRouterNativeEffortModel(model); isVariant && len(info.OrderedLevels) > 0 {
				target := globalRouterCardRefKey(info.Harness, model.ID)
				source := globalRouterCardRefKey(info.Harness, globalRouterCardModelForRoute(model, info.DefaultRoute))
				if target != "" && source != "" && target != source {
					needed[target] = source
				}
			}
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

func globalRouterNativeRouteCandidates(reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap, policy ResolvedSpacePolicy, route GlobalRouterRoute, exclude map[string]bool) ([]RankedAccount, []ExhaustedAccount) {
	harness := strings.ToLower(strings.TrimSpace(route.Harness))
	model := strings.TrimSpace(route.Model)
	if !globalRouterNativeHarnesses[harness] || model == "" {
		return nil, nil
	}
	rankPolicy := policy
	rankPolicy.EffectiveEnabledModels = nil
	rankPolicy.EffectiveDisabledModels = nil
	rankPolicy.EffectiveDisabledEfforts = nil
	effort := strings.ToLower(strings.TrimSpace(route.Effort))
	if harness == "agy" {
		if _, _, hasSuffix := splitNativeEffortModel(harness, model, ""); hasSuffix {
			effort = ""
		}
	}
	ranked, exhausted, _ := rankCandidatesForModelWithEffort(reg, st, snaps, rankPolicy, harness, "", model, effort, exclude, nil)
	return ranked, exhausted
}

func globalRouterNativeRouteEligible(reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap, policy ResolvedSpacePolicy, route GlobalRouterRoute, exclude map[string]bool) bool {
	ranked, _ := globalRouterNativeRouteCandidates(reg, st, snaps, policy, route, exclude)
	return len(ranked) > 0
}

func buildGlobalRouterStrictModels(reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap, policy ResolvedSpacePolicy, harnessFilter string, exclude map[string]bool) (map[string][]OrchestratorModel, bool) {
	// An in-memory Registry with no config directory (used by isolated unit tests)
	// must not accidentally inherit the host user's ~/.config/herdr-pool/global-router.json.
	if reg.paths.ConfigDir == "" && strings.TrimSpace(os.Getenv("HERDR_POOL_CONFIG_DIR")) == "" {
		return nil, false
	}
	p := globalRouterPathsForRegistry(reg)
	cfg, err := loadGlobalRouterConfig(p)
	if err != nil {
		// If this Space explicitly disabled Strict Global Router, let legacy
		// selection proceed; otherwise fail closed when global-router.json exists,
		// is a symlink (even dangling), or cannot be stat'd due to permission errors.
		explicitMode := strings.ToLower(strings.TrimSpace(policy.StrictGlobalRouter))
		if explicitMode == "" || explicitMode == "inherit" {
			explicitMode = strings.ToLower(strings.TrimSpace(policy.RawPolicy.StrictGlobalRouter))
		}
		if explicitMode == "false" {
			return nil, false
		}
		if explicitMode == "true" {
			return map[string][]OrchestratorModel{}, true
		}
		if _, statErr := os.Lstat(p.GlobalRouterFile()); statErr == nil || !errors.Is(statErr, os.ErrNotExist) {
			return map[string][]OrchestratorModel{}, true
		}
		return nil, false
	}
	if !globalRouterStrictForPolicy(cfg, policy) {
		return nil, false
	}
	out := map[string][]OrchestratorModel{}
	snapshot, snapshotErr := apipool.Store{DataDir: p.DataDir}.Load()
	googleSnapshot, googleErr := geminiquota.Store{DataDir: p.DataDir}.Load()
	now := time.Now()
	for _, model := range cfg.Models {
		if !globalRouterModelEnabledForPolicy(model, policy) {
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
				if terr != nil || !globalRouterRouteHealthy(p, policy, target, snaps, snapshot, snapshotErr, googleSnapshot, googleErr, now) {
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
			if info, isVariant := inspectGlobalRouterNativeEffortModel(model); isVariant {
				harness := info.Harness
				if harnessFilter != "" && !strings.EqualFold(harnessFilter, harness) {
					continue
				}
				allowedOverride := normalizeGlobalRouterLevels(model.ReasoningLevels)
				var eligibleLevels []string
				entry := OrchestratorModel{
					ID:        strings.TrimSpace(model.ID),
					Note:      model.Note,
					cardModel: globalRouterCardModelForRoute(model, info.DefaultRoute),
				}
				anyFree := false
				for _, level := range info.OrderedLevels {
					if len(allowedOverride) > 0 && !slices.Contains(allowedOverride, level) {
						continue
					}
					route := info.Variants[level]
					if !globalRouterNativeRouteEligible(reg, st, snaps, policy, route, exclude) {
						continue
					}
					var matched []ModelInfoSnap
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
							matched = append(matched, m)
							if isModelFree(m) {
								anyFree = true
							}
						}
					}
					eligibleLevels = append(eligibleLevels, level)
					if len(matched) == 0 {
						entry.addRouteFacts(ModelInfoSnap{ID: route.Model, IsFree: boolPtr(model.Tier == "free")}, []string{level}, false)
					} else {
						for _, m := range matched {
							entry.addRouteFacts(m, []string{level}, false)
						}
					}
				}
				if len(eligibleLevels) == 0 {
					continue
				}
				entry.ReasoningLevels = eligibleLevels
				switch model.Tier {
				case "free":
					entry.Free = true
				case "paid":
					entry.Free = false
				default:
					entry.Free = anyFree
				}
				attachGlobalRouterEntryCards(p, harness, &entry, entry.cardModel)
				out[harness] = append(out[harness], entry)
				continue
			}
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
	return buildGlobalRouterStatusForConfig(p, ws, cfg)
}

func buildGlobalRouterStatusForConfig(p Paths, ws WorkspaceResolution, cfg GlobalRouterConfig) (globalRouterStatus, error) {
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
	googleSnapshot, googleErr := geminiquota.Store{DataDir: p.DataDir}.Load()
	now := time.Now()
	apiCatalogIndex := make(map[string]map[string]bool, len(status.Sources.APIProviders))
	for _, prov := range status.Sources.APIProviders {
		if len(prov.Models) == 0 {
			continue
		}
		set := make(map[string]bool, len(prov.Models))
		for _, m := range prov.Models {
			set[strings.ToLower(strings.TrimSpace(m.ID))] = true
		}
		apiCatalogIndex[prov.ID] = set
	}
	nativeCatalogIndex := make(map[string]map[string]bool, len(status.Sources.NativeHarnesses))
	for _, h := range status.Sources.NativeHarnesses {
		if len(h.Models) == 0 {
			continue
		}
		set := make(map[string]bool, len(h.Models))
		for _, m := range h.Models {
			set[strings.ToLower(strings.TrimSpace(m.ID))] = true
		}
		nativeCatalogIndex[strings.ToLower(strings.TrimSpace(h.Harness))] = set
	}
	for _, model := range cfg.Models {
		ms := globalRouterModelStatus{
			TotalRoutes: len(model.Routes),
			RouteStatus: make([]globalRouterRouteStatus, len(model.Routes)),
		}
		effectiveEnabled := globalRouterModelEnabledForPolicy(model, policy)
		if !effectiveEnabled {
			if model.Enabled {
				ms.Reason = "disabled in this Space"
			} else {
				ms.Reason = "model disabled"
			}
		}
		if model.Kind == "api_pool" {
			for i, route := range model.Routes {
				rs := globalRouterRouteStatus{}
				if !route.Enabled {
					rs.Reason = "disabled"
					ms.RouteStatus[i] = rs
					continue
				}
				provID := strings.TrimSpace(route.Provider)
				normID := strings.ToLower(normalizeGlobalRouterRawModel(provID, route.Model))
				if catSet, hasCatalog := apiCatalogIndex[provID]; hasCatalog && normID != "" && !catSet[normID] {
					rs.Missing = true
					ms.MissingRoutes++
				}
				target, terr := resolveGlobalRouterRouteTarget(p, reg, policy, model, route, i, nil)
				if terr == nil && globalRouterRouteHealthy(p, policy, target, snaps, snapshot, snapshotErr, googleSnapshot, googleErr, now) {
					rs.Ready = true
					if rs.Missing {
						rs.Reason = "not in provider catalog"
					}
					if effectiveEnabled {
						ms.HealthyRoutes++
					}
				} else if rs.Missing {
					rs.Reason = "not in provider catalog"
				} else if target.Offline {
					rs.Reason = "offline Space"
				} else if len(target.CredentialIDs) == 0 {
					rs.Reason = "no credentials"
				} else if block := snapshot.Blocked(target.ProviderID, "", target.Model, now); snapshotErr == nil && !block.Until.IsZero() {
					rs.Reason = block.Reason()
				} else if provID == "zcode" || provID == "commandcode" {
					rs.Reason = "no quota or offline"
				} else {
					rs.Reason = "cooldown"
				}
				ms.RouteStatus[i] = rs
			}
			if effectiveEnabled {
				if ms.HealthyRoutes > 0 {
					ms.Ready = true
				} else if len(model.Routes) == 0 {
					ms.Reason = "no routes configured"
				} else if ms.MissingRoutes == len(model.Routes) {
					ms.Reason = "routes missing from provider catalogs"
				} else {
					ms.Reason = "no enabled route has an available upstream credential"
				}
			}
		} else if model.Kind == "native" {
			for i, route := range model.Routes {
				rs := globalRouterRouteStatus{}
				if !route.Enabled {
					rs.Reason = "disabled"
					ms.RouteStatus[i] = rs
					continue
				}
				h := strings.ToLower(strings.TrimSpace(route.Harness))
				if catSet, hasCatalog := nativeCatalogIndex[h]; hasCatalog && !catSet[strings.ToLower(strings.TrimSpace(route.Model))] {
					rs.Missing = true
					ms.MissingRoutes++
				}
				ranked, exhausted := globalRouterNativeRouteCandidates(reg, st, snaps, policy, route, nil)
				if len(ranked) > 0 {
					rs.Ready = true
					if rs.Missing {
						rs.Reason = "not in harness catalog"
					}
					if effectiveEnabled {
						ms.HealthyRoutes++
					}
				} else {
					rs.Reason = "no eligible account"
					for _, ex := range exhausted {
						if ex.Status == "exhausted" {
							rs.Reason = "quota exhausted"
							break
						}
					}
				}
				ms.RouteStatus[i] = rs
			}
			if effectiveEnabled {
				if ms.HealthyRoutes > 0 {
					ms.Ready = true
				} else if len(model.Routes) == 0 {
					ms.Reason = "no routes configured"
				} else {
					ms.Reason = "no eligible account is available for the configured harness"
				}
			}
		} else if effectiveEnabled {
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

func (c *globalRouterModelCollector) add(id, name string, reasoningLevels ...string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = id
	}
	levels := sortGlobalRouterLevels(reasoningLevels)
	if c.seen == nil {
		c.seen = map[string]int{}
	}
	key := strings.ToLower(id)
	if idx, ok := c.seen[key]; ok {
		if c.models[idx].Name == c.models[idx].ID && name != id {
			c.models[idx].Name = name
		}
		if len(levels) > 0 {
			c.models[idx].ReasoningLevels = unionGlobalRouterLevels(c.models[idx].ReasoningLevels, levels)
		}
		return
	}
	c.seen[key] = len(c.models)
	c.models = append(c.models, globalRouterSourceModel{ID: id, Name: name, ReasoningLevels: levels})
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
	for _, id := range []string{"go", "zen", openRouterProvider, googleStudioKeys.ID, "zcode", "commandcode"} {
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
		if isZcodeOpencodeAccount(a.Harness, a.Provider, a.AuthProvider) {
			for _, model := range a.EnabledModels {
				raw := strings.TrimSpace(model)
				if raw == "" {
					continue
				}
				normalized := normalizeZcodeModel(ModelInfoSnap{ID: raw, Name: raw})
				if normalized.ID != "" && isRouterChatModel(normalized) {
					getCollector("zcode").add(normalized.ID, raw)
				}
			}
		}
		if a.Harness == "opencode" && a.Provider == "" && isCommandCodeAuthProvider(a.AuthProvider) {
			for _, model := range a.EnabledModels {
				if raw, ok := commandcode.RawID(model); ok && isRouterChatModel(ModelInfoSnap{ID: model}) {
					getCollector("commandcode").add(raw, raw)
				}
			}
		}
	}
	for accID, snap := range snaps {
		if snap.Status != "ok" {
			continue
		}
		if isCommandCodeAuthProvider(snap.Provider) {
			for _, raw := range snap.Models {
				if id, ok := commandcode.RawID(raw.ID); ok && isRouterChatModel(raw) {
					getCollector("commandcode").add(id, raw.Name, raw.ReasoningLevels...)
				}
			}
			continue
		}
		if isZcodeOpencodeSnapshot("opencode", accID, withZcodeSnapshotAccount(accID, snap)) || strings.EqualFold(strings.TrimSpace(snap.Harness), "zcode") {
			withAcc := withZcodeSnapshotAccount(accID, snap)
			for _, raw := range withAcc.Models {
				m := normalizeCatalogModelForAccount("opencode", accID, withAcc, raw)
				if skipModelInCatalogForAccount("opencode", accID, withAcc, m) || isDecisionOnlyModel(m) || !isRouterChatModel(m) {
					continue
				}
				if id := stripZcodeProviderPrefix(m.ID); id != "" {
					getCollector("zcode").add(id, m.Name, m.ReasoningLevels...)
				}
			}
			continue
		}
		for _, raw := range snap.Models {
			m := normalizeCatalogModelForAccount("opencode", accID, snap, raw)
			if skipModelInCatalogForAccount("opencode", accID, snap, m) || isDecisionOnlyModel(m) || !isRouterChatModel(m) {
				continue
			}
			if source, id := routerOpencodeModelSource(m); source != "" {
				getCollector(source).add(id, m.Name, m.ReasoningLevels...)
			}
		}
	}
	for _, id := range zcodeCodingPlanSourceModels() {
		normalized := normalizeZcodeModel(ModelInfoSnap{ID: id, Name: id})
		if normalized.ID != "" {
			getCollector("zcode").add(normalized.ID, normalized.Name, normalized.ReasoningLevels...)
		}
	}
	for _, provider := range reg.opencodeAPIKeyProviders() {
		switch provider.ID {
		case openRouterProvider:
			for _, m := range loadWorkerAPICatalogWithManual(p, openRouterKeys) {
				if strings.HasPrefix(m.ID, openRouterProvider+"/") && isRouterChatModel(m) {
					getCollector(openRouterProvider).add(normalizeGlobalRouterRawModel(openRouterProvider, m.ID), m.Name, m.ReasoningLevels...)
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
			for _, m := range loadWorkerAPICatalogWithManual(p, googleStudioKeys) {
				if raw := googleStudioModelID(m.ID); raw != "" && isRouterChatModel(m) {
					getCollector(googleStudioKeys.ID).add(raw, m.Name)
				}
			}
			for _, k := range append(append([]APIKeyEntry{}, loadGlobalRouterAPIKeys(p, provider)...), loadGlobalRouterOverrideAPIKeys(p, provider)...) {
				for _, model := range k.EnabledModels {
					if raw := googleStudioModelID(model); raw != "" && isRouterChatModel(ModelInfoSnap{ID: model}) {
						getCollector(googleStudioKeys.ID).add(raw, raw)
					}
				}
			}
		default:
			for _, m := range provider.Models {
				if isRouterChatModel(ModelInfoSnap{ID: m.ID}) {
					getCollector(provider.ID).add(m.ID, m.Name, m.ReasoningLevels...)
				}
			}
			for _, m := range loadRegisteredProviderCatalog(p, provider) {
				if raw, ok := strings.CutPrefix(m.ID, provider.ID+"/"); ok && isRouterChatModel(m) {
					getCollector(provider.ID).add(raw, m.Name, m.ReasoningLevels...)
				}
			}
		}
	}
	for _, providerID := range []string{"go", "zen", openRouterProvider, googleStudioKeys.ID} {
		for _, m := range loadManualAPIModels(p, providerID) {
			if providerID == googleStudioKeys.ID {
				if raw := googleStudioModelID(googleOpencodeProvider + "/" + m.ID); raw != "" {
					getCollector(providerID).add(raw, m.Name)
				}
				continue
			}
			if isRouterChatModel(ModelInfoSnap{ID: m.ID}) {
				getCollector(providerID).add(m.ID, m.Name)
			}
		}
	}

	apiSource := make([]globalRouterAPIProviderSource, 0, len(apiCatalogs))
	orderedAPI := []string{"go", "zen", openRouterProvider, googleStudioKeys.ID, "zcode", "commandcode"}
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
		case googleStudioKeys.ID:
			label = googleStudioKeys.Label
		case "zcode":
			label = zcodeOpencodeLabel
		case "commandcode":
			label = "Command Code"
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

func globalRouterSeedSlug(raw string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if valid {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.TrimLeft(b.String(), "-._")
	if out == "" {
		out = "model"
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func globalRouterSeedUniqueID(base string, used map[string]bool) string {
	base = globalRouterSeedSlug(base)
	if !used[base] {
		used[base] = true
		return base
	}
	for i := 2; ; i++ {
		suffix := "-" + strconv.Itoa(i)
		prefix := base
		if len(prefix)+len(suffix) > 64 {
			prefix = prefix[:64-len(suffix)]
		}
		candidate := prefix + suffix
		if !used[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}

const globalRouterSeedMaxUncuratedCatalog = 15

func buildGlobalRouterSeedSources(p Paths, reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap) globalRouterSources {
	full := buildGlobalRouterSources(p, reg, st, snaps)
	apiNames := map[string]map[string]string{}
	for _, prov := range full.APIProviders {
		names := make(map[string]string, len(prov.Models))
		for _, m := range prov.Models {
			names[strings.ToLower(m.ID)] = m.Name
		}
		apiNames[prov.ID] = names
	}
	nativeNames := map[string]map[string]string{}
	for _, h := range full.NativeHarnesses {
		names := make(map[string]string, len(h.Models))
		for _, m := range h.Models {
			names[strings.ToLower(m.ID)] = m.Name
		}
		nativeNames[h.Harness] = names
	}
	lookupAPIName := func(providerID, rawID string) string {
		if n := apiNames[providerID][strings.ToLower(rawID)]; n != "" {
			return n
		}
		return rawID
	}
	lookupNativeName := func(harness, rawID string) string {
		if n := nativeNames[harness][strings.ToLower(rawID)]; n != "" {
			return n
		}
		return rawID
	}

	apiCatalogs := map[string]*globalRouterModelCollector{}
	getCollector := func(id string) *globalRouterModelCollector {
		if apiCatalogs[id] == nil {
			apiCatalogs[id] = &globalRouterModelCollector{}
		}
		return apiCatalogs[id]
	}

	// Only import explicitly enabled models from OAuth/CLI accounts.
	for _, a := range reg.Accounts {
		if a.Pending {
			continue
		}
		if isRouterOpencodeAccount(a) {
			for _, model := range a.EnabledModels {
				if source, raw := routerOpencodeModelSource(ModelInfoSnap{ID: model}); source != "" && isRouterChatModel(ModelInfoSnap{ID: raw}) {
					getCollector(source).add(raw, lookupAPIName(source, raw))
				}
			}
		}
		if isZcodeOpencodeAccount(a.Harness, a.Provider, a.AuthProvider) {
			for _, model := range a.EnabledModels {
				raw := strings.TrimSpace(model)
				if raw == "" {
					continue
				}
				normalized := normalizeZcodeModel(ModelInfoSnap{ID: raw, Name: raw})
				if normalized.ID != "" && isRouterChatModel(normalized) {
					getCollector("zcode").add(normalized.ID, lookupAPIName("zcode", normalized.ID))
				}
			}
		}
		if a.Harness == "opencode" && a.Provider == "" && isCommandCodeAuthProvider(a.AuthProvider) {
			for _, model := range a.EnabledModels {
				if raw, ok := commandcode.RawID(model); ok && isRouterChatModel(ModelInfoSnap{ID: model}) {
					getCollector("commandcode").add(raw, lookupAPIName("commandcode", raw))
				}
			}
		}
	}

	// For API-key providers, import models explicitly enabled on enabled keys.
	// If no key specifies EnabledModels, only fall back to the provider's catalog
	// when it is a small curated set (never dumping hundreds of unchecked catalog models).
	for _, provider := range reg.opencodeAPIKeyProviders() {
		keys := globalRouterEffectiveAPIKeys(p, provider)
		enabledKeys := make([]APIKeyEntry, 0, len(keys))
		for _, k := range keys {
			if globalRouterAPIKeyEnabled(k) {
				enabledKeys = append(enabledKeys, k)
			}
		}
		if len(enabledKeys) == 0 {
			continue
		}
		col := getCollector(provider.ID)
		explicitCount := 0
		for _, k := range enabledKeys {
			for _, model := range k.EnabledModels {
				switch provider.ID {
				case openRouterProvider:
					if id := routerOpenRouterModelID(model); id != "" && isRouterChatModel(ModelInfoSnap{ID: model}) {
						col.add(id, lookupAPIName(provider.ID, id))
						explicitCount++
					}
				case googleStudioKeys.ID:
					if raw := googleStudioModelID(model); raw != "" && isRouterChatModel(ModelInfoSnap{ID: model}) {
						col.add(raw, lookupAPIName(provider.ID, raw))
						explicitCount++
					}
				default:
					raw := normalizeGlobalRouterRawModel(provider.ID, model)
					if raw != "" && isRouterChatModel(ModelInfoSnap{ID: raw}) {
						col.add(raw, lookupAPIName(provider.ID, raw))
						explicitCount++
					}
				}
			}
		}
		if explicitCount == 0 {
			for _, prov := range full.APIProviders {
				if prov.ID == provider.ID && len(prov.Models) > 0 && len(prov.Models) <= globalRouterSeedMaxUncuratedCatalog {
					for _, m := range prov.Models {
						col.add(m.ID, m.Name)
					}
					break
				}
			}
		}
	}

	apiSource := make([]globalRouterAPIProviderSource, 0, len(apiCatalogs))
	orderedAPI := []string{"go", "zen", openRouterProvider, googleStudioKeys.ID, "zcode", "commandcode"}
	for _, id := range reg.APIKeyProviderOrder {
		if _, ok := apiCatalogs[id]; ok && !slices.Contains(orderedAPI, id) && id != googleStudioKeys.ID {
			orderedAPI = append(orderedAPI, id)
		}
	}
	for _, id := range orderedAPI {
		collector := apiCatalogs[id]
		if collector == nil || len(collector.models) == 0 {
			continue
		}
		label := id
		for _, prov := range full.APIProviders {
			if prov.ID == id {
				label = prov.Label
				break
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
			if a.Pending || !strings.EqualFold(a.Harness, h) || a.AuthProvider != "" || a.Provider != "" {
				continue
			}
			for _, model := range a.EnabledModels {
				if isRouterChatModel(ModelInfoSnap{ID: model}) {
					collector.add(model, lookupNativeName(h, model))
				}
			}
		}
		if len(collector.models) > 0 {
			nativeSource = append(nativeSource, globalRouterNativeHarnessSource{
				Harness: h, Label: spec.Meta.Label, Models: collector.finish(),
			})
		}
	}
	return globalRouterSources{APIProviders: apiSource, NativeHarnesses: nativeSource}
}

func buildGlobalRouterSeedConfig(p Paths, ws WorkspaceResolution) (GlobalRouterConfig, error) {
	reg, err := loadRegistry(p)
	if err != nil {
		return GlobalRouterConfig{}, err
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		return GlobalRouterConfig{}, err
	}
	snaps := fetchAllQuotaSnapshots(st)
	sources := buildGlobalRouterSeedSources(p, reg, st, snaps)
	cfg := GlobalRouterConfig{Version: globalRouterConfigVersion, StrictJEV: true, Models: []GlobalRouterModel{}}
	usedIDs := map[string]bool{}
	addModel := func(rawID, name, kind string, routes []GlobalRouterRoute, idSuffix string) {
		if len(routes) == 0 {
			return
		}
		if strings.TrimSpace(name) == "" {
			name = rawID
		}
		base := globalRouterSeedSlug(rawID)
		if usedIDs[base] && idSuffix != "" {
			base = globalRouterSeedSlug(idSuffix + "-" + rawID)
		}
		id := globalRouterSeedUniqueID(base, usedIDs)
		cfg.Models = append(cfg.Models, GlobalRouterModel{
			ID: id, Name: name, Kind: kind, Enabled: true, Strategy: StrategySmallestFirst,
			Tier: "auto", Routes: routes,
		})
	}

	type groupedSeedModel struct {
		rawID  string
		name   string
		routes []GlobalRouterRoute
	}
	groups := map[string]int{}
	var grouped []groupedSeedModel
	addRoute := func(providerID, rawID, name string) {
		key := strings.TrimSpace(rawID)
		if key == "" {
			return
		}
		idx, ok := groups[key]
		if !ok {
			idx = len(grouped)
			groups[key] = idx
			grouped = append(grouped, groupedSeedModel{rawID: key, name: strings.TrimSpace(name)})
		}
		if (grouped[idx].name == "" || grouped[idx].name == key) && strings.TrimSpace(name) != "" && strings.TrimSpace(name) != key {
			grouped[idx].name = strings.TrimSpace(name)
		}
		for _, route := range grouped[idx].routes {
			if route.Provider == providerID && route.Model == key {
				return
			}
		}
		grouped[idx].routes = append(grouped[idx].routes, GlobalRouterRoute{Provider: providerID, Model: key, Enabled: true})
	}

	var googleProvider, zcodeProvider, commandCodeProvider *globalRouterAPIProviderSource
	openAIProviders := []globalRouterAPIProviderSource{}
	for i := range sources.APIProviders {
		provider := &sources.APIProviders[i]
		switch provider.ID {
		case googleStudioKeys.ID:
			googleProvider = provider
		case "zcode":
			zcodeProvider = provider
		case "commandcode":
			commandCodeProvider = provider
		default:
			openAIProviders = append(openAIProviders, *provider)
		}
	}
	for _, provider := range openAIProviders {
		for _, model := range provider.Models {
			addRoute(provider.ID, model.ID, model.Name)
		}
	}
	if zcodeProvider != nil {
		for _, model := range zcodeProvider.Models {
			addRoute("zcode", model.ID, model.Name)
		}
	}
	var commandCodeAnthropicOnly []globalRouterSourceModel
	if commandCodeProvider != nil {
		for _, model := range commandCodeProvider.Models {
			if isCommandCodeAnthropicOnlyModel(model.ID) {
				commandCodeAnthropicOnly = append(commandCodeAnthropicOnly, model)
				continue
			}
			addRoute("commandcode", model.ID, model.Name)
		}
	}
	for _, group := range grouped {
		addModel(group.rawID, group.name, "api_pool", group.routes, "")
	}
	if googleProvider != nil {
		for _, model := range googleProvider.Models {
			addModel(model.ID, model.Name, "api_pool", []GlobalRouterRoute{{
				Provider: googleStudioKeys.ID, Model: model.ID, Enabled: true,
			}}, googleStudioKeys.ID)
		}
	}
	for _, model := range commandCodeAnthropicOnly {
		addModel(model.ID, model.Name, "api_pool", []GlobalRouterRoute{{
			Provider: "commandcode", Model: model.ID, Enabled: true,
		}}, "commandcode")
	}
	for _, harness := range sources.NativeHarnesses {
		if !globalRouterNativeHarnesses[harness.Harness] {
			continue
		}
		if harness.Harness == "agy" {
			type agyVariantGroup struct {
				base   string
				routes []GlobalRouterRoute
			}
			byBase := map[string]int{}
			var agyGroups []agyVariantGroup
			for _, model := range harness.Models {
				if base, _, hasEffort := splitNativeEffortModel("agy", model.ID, ""); hasEffort {
					idx, ok := byBase[strings.ToLower(base)]
					if !ok {
						idx = len(agyGroups)
						byBase[strings.ToLower(base)] = idx
						agyGroups = append(agyGroups, agyVariantGroup{base: base})
					}
					agyGroups[idx].routes = append(agyGroups[idx].routes, GlobalRouterRoute{
						Harness: "agy", Model: model.ID, Enabled: true,
					})
					continue
				}
				addModel(model.ID, model.Name, "native", []GlobalRouterRoute{{
					Harness: "agy", Model: model.ID, Enabled: true,
				}}, "agy")
			}
			for _, g := range agyGroups {
				if len(g.routes) == 1 {
					addModel(g.routes[0].Model, g.routes[0].Model, "native", g.routes, "agy")
				} else {
					addModel(g.base, g.base, "native", g.routes, "agy")
				}
			}
			continue
		}
		for _, model := range harness.Models {
			addModel(model.ID, model.Name, "native", []GlobalRouterRoute{{
				Harness: harness.Harness, Model: model.ID, Enabled: true,
			}}, harness.Harness)
		}
	}
	return cfg, nil
}

func mergeGlobalRouterSeedModels(existing, generated GlobalRouterConfig) GlobalRouterConfig {
	merged := cloneGlobalRouterConfig(existing)
	if len(merged.Models) == 0 {
		merged = cloneGlobalRouterConfig(generated)
	} else {
		seen := make(map[string]bool, len(merged.Models))
		for _, model := range merged.Models {
			seen[model.ID] = true
		}
		for _, model := range generated.Models {
			if seen[model.ID] {
				continue
			}
			seen[model.ID] = true
			merged.Models = append(merged.Models, model)
		}
	}
	merged.Version = globalRouterConfigVersion
	merged.StrictJEV = true
	return merged
}

type globalRouterAnthropicSelection struct {
	ProviderID  string
	AccountID   string
	ModelRaw    string
	Model       ModelInfoSnap
	StagedModel string
}

type globalRouterAnthropicCandidate struct {
	selection   globalRouterAnthropicSelection
	harness     string
	number      int
	minPct      int
	fiveHourPct int
	weeklyPct   int
	monthlyPct  int
	tierRank    int
	leases      int
}

func globalRouterLaunchStrategy(model GlobalRouterModel) string {
	if model.Strategy == StrategyLargestFirst {
		return StrategyLargestFirst
	}
	return StrategySmallestFirst
}

func globalRouterAnthropicRuntimeModel(provider, raw string, model GlobalRouterModel, info ModelInfoSnap, found bool) (ModelInfoSnap, string) {
	if !found {
		switch provider {
		case "zcode":
			info = normalizeZcodeModel(ModelInfoSnap{ID: raw, Name: raw})
		case "commandcode":
			info = ModelInfoSnap{ID: commandcode.Provider + "/" + raw, Name: raw, SupportedEndpoints: []string{commandcode.Chat}}
		}
	}
	if provider == "zcode" {
		info = normalizeZcodeModel(info)
		raw = stripZcodeProviderPrefix(info.ID)
		info.ID = zcodeOpencodeProvider + "/" + raw
	} else {
		raw = strings.TrimPrefix(raw, commandcode.Provider+"/")
		info.ID = commandcode.Provider + "/" + raw
		if len(info.SupportedEndpoints) == 0 {
			info.SupportedEndpoints = []string{commandcode.Chat}
		}
	}
	if levels := normalizeGlobalRouterLevels(model.ReasoningLevels); len(levels) > 0 {
		if provider == "zcode" {
			normalized := make([]string, 0, len(levels))
			for _, level := range levels {
				if effort := zcodecatalog.NormalizeEffort(level); effort != "" {
					normalized = append(normalized, effort)
				}
			}
			info.ReasoningLevels = normalized
		} else {
			info.ReasoningLevels = levels
		}
	}
	if info.Name == "" {
		info.Name = raw
	}
	return info, raw
}

func selectGlobalRouterAnthropicCandidate(
	p Paths, reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap, policy ResolvedSpacePolicy,
	model GlobalRouterModel, exclude map[string]bool, apiSnapshot apipool.Snapshot, apiErr error, now time.Time,
) (globalRouterAnthropicSelection, error) {
	leases := countLeasesByAccount(pruneAndListLeases(p))
	accByID := make(map[string]AccountStatus, len(st.Accounts))
	for _, acc := range st.Accounts {
		accByID[acc.ID] = acc
	}
	strategy := globalRouterLaunchStrategy(model)
	var candidates []globalRouterAnthropicCandidate
	for i, route := range model.Routes {
		if !route.Enabled {
			continue
		}
		providerID := strings.TrimSpace(route.Provider)
		if providerID != "zcode" && providerID != "commandcode" {
			continue
		}
		target, err := resolveGlobalRouterRouteTarget(p, reg, policy, model, route, i, exclude)
		if err != nil || target.Offline || len(target.CredentialIDs) == 0 {
			continue
		}
		for _, account := range target.CredentialIDs {
			snap, hasSnap := snaps[account]
			if len(snaps) > 0 {
				if !hasSnap || !globalRouterAnthropicAccountReady(providerID, account, target.Model, snaps, policy, apiSnapshot, apiErr, now) {
					continue
				}
			}
			info, found := ModelInfoSnap{}, false
			if hasSnap {
				info, found = globalRouterAnthropicSnapshotModel(providerID, account, snap, target.Model)
			}
			runtimeModel, raw := globalRouterAnthropicRuntimeModel(providerID, target.Model, model, info, found)
			candidate := globalRouterAnthropicCandidate{
				selection: globalRouterAnthropicSelection{
					ProviderID: providerID, AccountID: account, ModelRaw: raw, Model: runtimeModel,
				},
				minPct: -1, fiveHourPct: -1, weeklyPct: -1, monthlyPct: -1, leases: leases[account],
			}
			if providerID == "zcode" {
				candidate.selection.StagedModel = formatZcodeOpencodeModelID(runtimeModel)
				candidate.harness = "zcode"
			} else {
				candidate.selection.StagedModel = commandcode.Provider + "/" + raw
				candidate.harness = "opencode"
			}
			if hasSnap {
				if acc, ok := accByID[account]; ok {
					candidate.number = acc.Number
					candidate.harness = acc.Harness
				}
				candidate.tierRank = planTierRank(candidate.harness, snap.PlanType)
				if snap.Limits.Primary != nil && !snap.creditOnly() {
					p5, pw, pm, minP, _, _, _ := evalQuotaGroup(snap.Limits.Primary, policy.MinQuotaPct)
					candidate.fiveHourPct, candidate.weeklyPct, candidate.monthlyPct, candidate.minPct = p5, pw, pm, minP
				}
			}
			candidates = append(candidates, candidate)
		}
	}
	if len(candidates) == 0 {
		return globalRouterAnthropicSelection{}, errors.New("no eligible ZCode or Command Code account is available")
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.leases != b.leases {
			return a.leases < b.leases
		}
		if (a.minPct < 0) != (b.minPct < 0) {
			return a.minPct >= 0
		}
		if strategy == StrategyLargestFirst {
			if a.tierRank != b.tierRank {
				return a.tierRank > b.tierRank
			}
			if a.minPct != b.minPct {
				return a.minPct > b.minPct
			}
			if a.fiveHourPct != b.fiveHourPct {
				return a.fiveHourPct > b.fiveHourPct
			}
			if a.weeklyPct != b.weeklyPct {
				return a.weeklyPct > b.weeklyPct
			}
			if a.monthlyPct != b.monthlyPct {
				return a.monthlyPct > b.monthlyPct
			}
		} else {
			if a.tierRank != b.tierRank {
				return a.tierRank < b.tierRank
			}
			if a.minPct != b.minPct {
				return a.minPct < b.minPct
			}
			if a.fiveHourPct != b.fiveHourPct {
				return a.fiveHourPct < b.fiveHourPct
			}
			if a.weeklyPct != b.weeklyPct {
				return a.weeklyPct < b.weeklyPct
			}
			if a.monthlyPct != b.monthlyPct {
				return a.monthlyPct < b.monthlyPct
			}
		}
		if a.number != b.number {
			return a.number < b.number
		}
		return a.selection.AccountID < b.selection.AccountID
	})
	return candidates[0].selection, nil
}

func selectGlobalRouterAnthropicLaunch(p Paths, ws WorkspaceResolution, model GlobalRouterModel, exclude map[string]bool) (globalRouterAnthropicSelection, error) {
	reg, err := loadRegistry(p)
	if err != nil {
		return globalRouterAnthropicSelection{}, err
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		return globalRouterAnthropicSelection{}, err
	}
	snaps := fetchAllQuotaSnapshots(st)
	policy := resolveWorkspacePolicy(reg, st.Profiles, ws)
	apiSnapshot, apiErr := (apipool.Store{DataDir: p.DataDir}).Load()
	return selectGlobalRouterAnthropicCandidate(p, reg, st, snaps, policy, model, exclude, apiSnapshot, apiErr, time.Now())
}

const globalRouterUsage = "usage: herdr-pool global-router <status|set-strict|toggle|save|seed|remove> ..."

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
	case "seed":
		fs.Bool("apply", false, "write imported models to global-router.json")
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
	case "seed":
		apply, err := strconv.ParseBool(strings.TrimSpace(fs.Lookup("apply").Value.String()))
		if err != nil {
			fatal("--apply must be true or false")
		}
		reg, err := loadRegistry(p)
		if err != nil {
			fatal("%v", err)
		}
		ws, err := resolveSpaceWorkspace(p, reg, "", *spaceFlag, *spaceIDFlag, false)
		if err != nil {
			fatal("%v", err)
		}
		generated, err := buildGlobalRouterSeedConfig(p, ws)
		if err != nil {
			fatal("%v", err)
		}
		if !apply {
			existing, err := loadGlobalRouterConfig(p)
			if err != nil {
				fatal("%v", err)
			}
			preview := mergeGlobalRouterSeedModels(existing, generated)
			preview.Revision = existing.Revision
			status, err := buildGlobalRouterStatusForConfig(p, ws, preview)
			if err != nil {
				fatal("%v", err)
			}
			printJSON(status)
			return
		}
		if _, err := updateGlobalRouterConfig(p, nil, func(cfg *GlobalRouterConfig) error {
			*cfg = mergeGlobalRouterSeedModels(*cfg, generated)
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
		var strictProbe struct {
			StrictJEV *bool `json:"strict_jev"`
		}
		if err := json.Unmarshal(raw, &strictProbe); err == nil && strictProbe.StrictJEV == nil && len(payload.Models) > 0 {
			payload.StrictJEV = true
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
