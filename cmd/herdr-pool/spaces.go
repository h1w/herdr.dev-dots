package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	StrategySmallestFirst = "smallest_first"
	StrategyLargestFirst  = "largest_first"

	NetModeHost     = "host"
	NetModeIsolated = "isolated"
	NetModeOffline  = "offline"

	SandboxProxySameAsAccount = "same_as_account"
	SandboxProxyDirect        = "direct"

	JevProviderAuto        = "auto"
	JevProviderTypesafe    = "typesafe"
	JevProviderOpencodeZen = "opencode_zen"
	JevProviderOpencodeGo  = "opencode_go"
)

type JevConfig struct {
	ProfilePrompt string `json:"profile_prompt,omitempty"`
	ModelPrompt   string `json:"model_prompt,omitempty"`
	Provider      string `json:"provider,omitempty"`         // "auto" | "typesafe" | "opencode_zen" | "opencode_go"
	Model         string `json:"model,omitempty"`            // "" (auto) or explicit model ID (e.g. "jev-1.13-free", "jev-1.14", "jev-1.14.0")
	TypesafeKey   string `json:"typesafe_api_key,omitempty"` // legacy shared key, migrated to typesafe.json (never public)
	OpencodeKey   string `json:"opencode_api_key,omitempty"` // optional direct OpenCode Zen/Go key; stripped in public JSON
	AccountID     string `json:"account_id,omitempty"`       // optional specific opencode-* account ID ("" = auto)
	ProxyID       string `json:"proxy_id,omitempty"`         // ""/"auto" | "direct" | "<proxy-id>"
	// Computed/sanitized fields populated only in public API output (never persisted):
	HasTypesafeKey    bool   `json:"has_typesafe_key,omitempty"`
	TypesafeKeyMasked string `json:"typesafe_key_masked,omitempty"`
	HasOpencodeKey    bool   `json:"has_opencode_key,omitempty"`
	OpencodeKeyMasked string `json:"opencode_key_masked,omitempty"`
}

type AccountModelPolicy struct {
	DisabledModels  []string            `json:"disabled_models,omitempty"`  // explicitly disabled in this Space
	EnabledModels   []string            `json:"enabled_models,omitempty"`   // explicitly re-enabled in this Space
	DisabledEfforts map[string][]string `json:"disabled_efforts,omitempty"` // modelID -> efforts explicitly disabled in this Space
	EnabledEfforts  map[string][]string `json:"enabled_efforts,omitempty"`  // modelID -> efforts explicitly re-enabled in this Space
}

type GlobalDefaults struct {
	GPUAccess             bool              `json:"gpu_access"`
	AccountStrategy       string            `json:"account_strategy"`
	NetworkMode           string            `json:"network_mode"`
	SandboxProxy          string            `json:"sandbox_proxy"`
	MinQuotaPct           int               `json:"min_quota_pct"`
	KeepFreeModelAccounts *bool             `json:"keep_free_model_accounts"`
	JevAutoSelect         *bool             `json:"jev_auto_select"`
	JevConfig             JevConfig         `json:"jev_config,omitempty"`
	ModelNotes            map[string]string `json:"model_notes,omitempty"`
	ExtraROPaths          []string          `json:"extra_ro_paths,omitempty"`
	ExtraRWPaths          []string          `json:"extra_rw_paths,omitempty"`
	DefaultTerminal       string            `json:"default_terminal,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

type SpacePolicy struct {
	Label                   string                        `json:"label,omitempty"`
	Folder                  string                        `json:"folder,omitempty"` // ID-scoped effective folder override; not a policy restriction.
	GPUAccess               *bool                         `json:"gpu_access,omitempty"`
	AccountStrategy         string                        `json:"account_strategy,omitempty"`           // "inherit" | "smallest_first" | "largest_first"
	NetworkMode             string                        `json:"network_mode,omitempty"`               // "inherit" | "host" | "isolated" | "offline"
	SandboxProxy            string                        `json:"sandbox_proxy,omitempty"`              // legacy space-wide override: "inherit" | "same_as_account" | "direct" | "<proxy-id>"
	ProfileProxies          map[string]string             `json:"profile_proxies,omitempty"`            // per-profile override: profileID -> "same_as_account" | "direct" | "<proxy-id>"
	KeepFreeModelAccounts      string                        `json:"keep_free_model_accounts,omitempty"`      // "inherit" | "true" | "false"
	JevAutoSelect              string                        `json:"jev_auto_select,omitempty"`               // "inherit" | "true" | "false"
	StrictGlobalRouter         string                        `json:"strict_global_router,omitempty"`          // "inherit" | "true" | "false"
	UseDefaultProfiles      bool                          `json:"use_default_profiles"`                 // true => all globally enabled profiles
	AllowedProfiles         []string                      `json:"allowed_profiles,omitempty"`           // used when UseDefaultProfiles == false
	UseDefaultAccounts      bool                          `json:"use_default_accounts"`                 // true => all allow_herdr accounts
	AllowedAccounts         []string                      `json:"allowed_accounts,omitempty"`           // used when UseDefaultAccounts == false
	APIKeyModes             map[string]string             `json:"api_key_modes,omitempty"`              // per-key overrides: pool | separate | off
	APIPoolHerdrEnabled     map[string]bool               `json:"api_pool_herdr_enabled,omitempty"`     // provider -> local Pool Herdr access; absent means enabled
	APISeparateHerdrEnabled map[string]bool               `json:"api_separate_herdr_enabled,omitempty"` // account -> local Separate Herdr access; absent means enabled
	AccountModelOverrides      map[string]AccountModelPolicy `json:"account_model_overrides,omitempty"`      // per-account model enable/disable overrides
	GlobalRouterModelOverrides map[string]bool               `json:"global_router_model_overrides,omitempty"` // per-Space Global Router model enable/disable overrides; absent inherits global
	APIModelSharing            map[string]bool               `json:"api_model_sharing,omitempty"`            // provider -> shared/separate; absent inherits
	APIModelOverrides       map[string]AccountModelPolicy `json:"api_model_overrides,omitempty"`        // provider model overrides in shared mode
	ModelNotes              map[string]string             `json:"model_notes,omitempty"`                // per-Space model routing notes (<harness>:<model-id> -> note or "__clear__")
	ExtraROPaths            []string                      `json:"extra_ro_paths,omitempty"`
	ExtraRWPaths            []string                      `json:"extra_rw_paths,omitempty"`

	// AllowedAccounts is omitted when empty. Remember an explicitly empty
	// list as well as local provider pauses while global access is selected.
	HasSavedAccountList        bool            `json:"has_saved_account_list,omitempty"`
	DormantAPIPoolHerdrEnabled map[string]bool `json:"dormant_api_pool_herdr_enabled,omitempty"`
}

type WorkspaceResolution struct {
	SpaceKey      string `json:"space_key"`
	SpaceID       string `json:"space_id,omitempty"`
	MainRepo      string `json:"main_repo,omitempty"`
	RepoName      string `json:"repo_name,omitempty"`
	WorktreesDir  string `json:"worktrees_dir,omitempty"`
	Cwd           string `json:"cwd"`
	IsGit         bool   `json:"is_git"`
	IsWorktree    bool   `json:"is_worktree"`
	gitCommonDir  string
	explicitSpace bool
}

type ResolvedSpacePolicy struct {
	SpaceKey                   string                         `json:"space_key"`
	SpaceID                    string                         `json:"space_id,omitempty"`
	Folder                     string                         `json:"folder,omitempty"`
	LegacyPolicyAvailable      bool                           `json:"legacy_policy_available,omitempty"`
	GPUAccess                  bool                           `json:"gpu_access"`
	InheritedFrom              string                         `json:"inherited_from,omitempty"`
	Label                      string                         `json:"label"`
	HasOverrides               bool                           `json:"has_overrides"`
	AccountStrategy            string                         `json:"account_strategy"`
	NetworkMode                string                         `json:"network_mode"`
	SandboxProxy               string                         `json:"sandbox_proxy"`
	EffectiveProfileProxies    map[string]string              `json:"effective_profile_proxies"`
	MinQuotaPct                int                            `json:"min_quota_pct"`
	KeepFreeModelAccounts          bool                           `json:"keep_free_model_accounts"`
	JevAutoSelect                  bool                           `json:"jev_auto_select"`
	StrictGlobalRouter             string                         `json:"strict_global_router,omitempty"`
	UseDefaultProfiles         bool                           `json:"use_default_profiles"`
	AllowedProfiles            []string                       `json:"allowed_profiles"`
	UseDefaultAccounts         bool                           `json:"use_default_accounts"`
	AllowedAccounts            []string                       `json:"allowed_accounts"`
	ConfiguredAPIKeyModes      map[string]string              `json:"configured_api_key_modes"`
	EffectiveAPIKeyModes       map[string]string              `json:"effective_api_key_modes"`
	EffectiveEnabledModels         map[string][]string            `json:"effective_enabled_models,omitempty"`
	EffectiveDisabledModels        map[string][]string            `json:"effective_disabled_models,omitempty"`
	EffectiveDisabledEfforts       map[string]map[string][]string `json:"effective_disabled_efforts,omitempty"`
	EffectiveGlobalRouterOverrides map[string]bool                `json:"effective_global_router_overrides,omitempty"`
	GlobalAPIModelSharing          map[string]bool                `json:"global_api_model_sharing"`
	EffectiveAPIModelSharing   map[string]bool                `json:"effective_api_model_sharing"`
	EffectiveAPIModelOverrides map[string]AccountModelPolicy  `json:"effective_api_model_overrides,omitempty"`
	EffectiveModelNotes        map[string]string              `json:"effective_model_notes,omitempty"`
	ExtraROPaths               []string                       `json:"extra_ro_paths"`
	ExtraRWPaths               []string                       `json:"extra_rw_paths"`
	RawPolicy                  SpacePolicy                    `json:"raw_policy"`
}

func defaultGlobalDefaults() GlobalDefaults {
	return GlobalDefaults{
		AccountStrategy:       StrategySmallestFirst,
		NetworkMode:           NetModeHost,
		SandboxProxy:          SandboxProxySameAsAccount,
		MinQuotaPct:           2,
		KeepFreeModelAccounts: boolPtr(true),
		JevAutoSelect:         boolPtr(true),
		JevConfig: JevConfig{
			Provider: JevProviderAuto,
			ProxyID:  "auto",
		},
		ModelNotes:   map[string]string{},
		ExtraROPaths: []string{},
		ExtraRWPaths: []string{},
	}
}

func defaultSpacePolicy(label string) SpacePolicy {
	return SpacePolicy{
		Label:                 label,
		AccountStrategy:       "inherit",
		NetworkMode:           "inherit",
		SandboxProxy:          "inherit",
		ProfileProxies:        map[string]string{},
		KeepFreeModelAccounts: "inherit",
		JevAutoSelect:         "inherit",
		StrictGlobalRouter:    "inherit",
		UseDefaultProfiles:    true,
		AllowedProfiles:       []string{},
		UseDefaultAccounts:    true,
		AllowedAccounts:       []string{},
		AccountModelOverrides: map[string]AccountModelPolicy{},
		ModelNotes:            map[string]string{},
		ExtraROPaths:          []string{},
		ExtraRWPaths:          []string{},
	}
}

const modelNoteClearSentinel = "__clear__"

func normalizeModelNoteKey(harness, modelID string) string {
	h := strings.ToLower(strings.TrimSpace(harness))
	m := strings.ToLower(strings.TrimSpace(modelID))
	if m == "" {
		return ""
	}
	if h == "" {
		return m
	}
	return h + ":" + m
}

func cleanModelNotesMap(in map[string]string, allowClearSentinel bool) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string)
	for rawKey, rawVal := range in {
		k := strings.ToLower(strings.TrimSpace(rawKey))
		v := strings.TrimSpace(rawVal)
		if k == "" || v == "" {
			continue
		}
		if v == modelNoteClearSentinel && !allowClearSentinel {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func resolveEffectiveModelNotes(globalNotes, spaceNotes map[string]string) map[string]string {
	out := make(map[string]string)
	for k, v := range cleanModelNotesMap(globalNotes, false) {
		out[k] = v
	}
	for k, v := range cleanModelNotesMap(spaceNotes, true) {
		if v == modelNoteClearSentinel {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func resolveModelNote(notes map[string]string, harness, formattedID, rawID string) string {
	if len(notes) == 0 {
		return ""
	}
	candidates := []string{
		normalizeModelNoteKey(harness, formattedID),
		normalizeModelNoteKey(harness, rawID),
		strings.ToLower(strings.TrimSpace(formattedID)),
		strings.ToLower(strings.TrimSpace(rawID)),
	}
	for _, k := range candidates {
		if k == "" {
			continue
		}
		if v := strings.TrimSpace(notes[k]); v != "" && v != modelNoteClearSentinel {
			return v
		}
	}
	return ""
}

func normalizeJevProvider(s string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(s))
	switch v {
	case "", "auto", "default":
		return JevProviderAuto, nil
	case "typesafe", "typesafe_api", "typesafe.ai":
		return JevProviderTypesafe, nil
	case "opencode_zen", "opencode-zen", "zen":
		return JevProviderOpencodeZen, nil
	case "opencode_go", "opencode-go", "go":
		return JevProviderOpencodeGo, nil
	default:
		return "", fmt.Errorf("invalid JEV provider %q (expected: auto, typesafe, opencode_zen, opencode_go)", s)
	}
}

func normalizeJevConfig(cfg JevConfig, proxies []ProxyEntry) JevConfig {
	out := JevConfig{
		Provider:      JevProviderAuto,
		Model:         strings.TrimSpace(cfg.Model),
		TypesafeKey:   strings.TrimSpace(cfg.TypesafeKey),
		OpencodeKey:   strings.TrimSpace(cfg.OpencodeKey),
		AccountID:     strings.TrimSpace(cfg.AccountID),
		ProxyID:       "auto",
		ProfilePrompt: strings.TrimSpace(cfg.ProfilePrompt),
		ModelPrompt:   strings.TrimSpace(cfg.ModelPrompt),
	}
	if p, err := normalizeJevProvider(cfg.Provider); err == nil {
		out.Provider = p
	}
	if strings.EqualFold(out.Model, "auto") || strings.EqualFold(out.Model, "default") || out.Model == "-" {
		out.Model = ""
	}
	if strings.EqualFold(out.AccountID, "auto") || strings.EqualFold(out.AccountID, "none") || out.AccountID == "-" {
		out.AccountID = ""
	}
	px := strings.TrimSpace(cfg.ProxyID)
	lowerPx := strings.ToLower(px)
	switch {
	case px == "" || lowerPx == "auto" || lowerPx == "default" || lowerPx == "same_as_account":
		out.ProxyID = "auto"
	case lowerPx == "direct" || lowerPx == "none" || lowerPx == "-":
		out.ProxyID = "direct"
	default:
		if _, _, ok := findProxyByID(proxies, px); ok {
			out.ProxyID = px
		}
	}
	return out
}

func sanitizeGlobalDefaultsForPublic(d GlobalDefaults) GlobalDefaults {
	out := d
	if norm, err := normalizeDefaultTerminal(d.DefaultTerminal); err == nil {
		out.DefaultTerminal = norm
	} else {
		out.DefaultTerminal = ""
	}
	tsKey := strings.TrimSpace(d.JevConfig.TypesafeKey)
	ocKey := strings.TrimSpace(d.JevConfig.OpencodeKey)
	out.JevConfig.TypesafeKey = ""
	out.JevConfig.OpencodeKey = ""
	out.JevConfig.HasTypesafeKey = tsKey != ""
	if tsKey != "" {
		out.JevConfig.TypesafeKeyMasked = maskSecretKey(tsKey)
	} else {
		out.JevConfig.TypesafeKeyMasked = ""
	}
	out.JevConfig.HasOpencodeKey = ocKey != ""
	if ocKey != "" {
		out.JevConfig.OpencodeKeyMasked = maskSecretKey(ocKey)
	} else {
		out.JevConfig.OpencodeKeyMasked = ""
	}
	return out
}

func cleanModelIDList(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		s := strings.TrimSpace(it)
		if s == "" {
			continue
		}
		k := strings.ToLower(s)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i]) < strings.ToLower(out[j])
	})
	return out
}

func cleanEffortMap(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string)
	for rawMod, rawLvls := range in {
		mk := strings.ToLower(strings.TrimSpace(rawMod))
		if mk == "" {
			continue
		}
		var cleaned []string
		seen := make(map[string]bool)
		for _, lv := range rawLvls {
			e := strings.ToLower(strings.TrimSpace(lv))
			if e != "" && !seen[e] {
				seen[e] = true
				cleaned = append(cleaned, e)
			}
		}
		if len(cleaned) > 0 {
			sort.Strings(cleaned)
			out[mk] = cleaned
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeAccountModelPolicy(p AccountModelPolicy) AccountModelPolicy {
	dis := cleanModelIDList(p.DisabledModels)
	ena := cleanModelIDList(p.EnabledModels)
	if len(dis) == 0 {
		dis = nil
	}
	if len(ena) == 0 {
		ena = nil
	}
	return AccountModelPolicy{
		DisabledModels:  dis,
		EnabledModels:   ena,
		DisabledEfforts: cleanEffortMap(p.DisabledEfforts),
		EnabledEfforts:  cleanEffortMap(p.EnabledEfforts),
	}
}

func accountModelPolicyEmpty(p AccountModelPolicy) bool {
	return len(p.DisabledModels) == 0 && len(p.EnabledModels) == 0 &&
		len(p.DisabledEfforts) == 0 && len(p.EnabledEfforts) == 0
}

func resolveEffectiveDisabledEfforts(accounts []Account, overrides map[string]AccountModelPolicy) map[string]map[string][]string {
	out := make(map[string]map[string][]string)
	for _, acc := range accounts {
		byModel := make(map[string]map[string]bool)
		for rawMod, lvls := range acc.DisabledEfforts {
			mk := strings.ToLower(strings.TrimSpace(rawMod))
			if mk == "" {
				continue
			}
			for _, lv := range lvls {
				e := strings.ToLower(strings.TrimSpace(lv))
				if e == "" {
					continue
				}
				if byModel[mk] == nil {
					byModel[mk] = make(map[string]bool)
				}
				byModel[mk][e] = true
			}
		}
		if ov, ok := overrides[acc.ID]; ok {
			for rawMod, lvls := range ov.EnabledEfforts {
				mk := strings.ToLower(strings.TrimSpace(rawMod))
				if byModel[mk] == nil {
					continue
				}
				for _, lv := range lvls {
					delete(byModel[mk], strings.ToLower(strings.TrimSpace(lv)))
				}
			}
			for rawMod, lvls := range ov.DisabledEfforts {
				mk := strings.ToLower(strings.TrimSpace(rawMod))
				if mk == "" {
					continue
				}
				for _, lv := range lvls {
					e := strings.ToLower(strings.TrimSpace(lv))
					if e == "" {
						continue
					}
					if byModel[mk] == nil {
						byModel[mk] = make(map[string]bool)
					}
					byModel[mk][e] = true
				}
			}
		}
		accOut := make(map[string][]string)
		for mk, set := range byModel {
			if len(set) == 0 {
				continue
			}
			list := make([]string, 0, len(set))
			for e := range set {
				list = append(list, e)
			}
			sort.Strings(list)
			accOut[mk] = list
		}
		if len(accOut) > 0 {
			out[acc.ID] = accOut
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func resolveEffectiveDisabledModels(accounts []Account, overrides map[string]AccountModelPolicy) map[string][]string {
	out := make(map[string][]string)
	for _, acc := range accounts {
		set := make(map[string]string) // lower -> canonical
		for _, mid := range acc.DisabledModels {
			s := strings.TrimSpace(mid)
			if s != "" {
				set[strings.ToLower(s)] = s
			}
		}
		if ov, ok := overrides[acc.ID]; ok {
			for _, mid := range ov.EnabledModels {
				delete(set, strings.ToLower(strings.TrimSpace(mid)))
			}
			for _, mid := range ov.DisabledModels {
				s := strings.TrimSpace(mid)
				if s != "" {
					set[strings.ToLower(s)] = s
				}
			}
		}
		if len(set) > 0 {
			list := make([]string, 0, len(set))
			for _, v := range set {
				list = append(list, v)
			}
			sort.Slice(list, func(i, j int) bool {
				return strings.ToLower(list[i]) < strings.ToLower(list[j])
			})
			out[acc.ID] = list
		}
	}
	return out
}

func normalizeTriStateBool(s string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(s))
	switch v {
	case "", "inherit", "default":
		return "inherit", nil
	case "true", "1", "yes", "on":
		return "true", nil
	case "false", "0", "no", "off":
		return "false", nil
	default:
		return "", fmt.Errorf("invalid boolean override %q (expected: inherit, true, false)", s)
	}
}

func normalizeStrategy(s string, allowInherit bool) (string, error) {
	v := strings.ToLower(strings.TrimSpace(s))
	if v == "" || (allowInherit && (v == "inherit" || v == "default")) {
		if allowInherit {
			return "inherit", nil
		}
		return StrategySmallestFirst, nil
	}
	switch v {
	case StrategySmallestFirst, "smallest", "min":
		return StrategySmallestFirst, nil
	case StrategyLargestFirst, "largest", "max":
		return StrategyLargestFirst, nil
	default:
		return "", fmt.Errorf("invalid account strategy %q (expected: smallest_first, largest_first)", s)
	}
}

func normalizeNetworkMode(s string, allowInherit bool) (string, error) {
	v := strings.ToLower(strings.TrimSpace(s))
	if v == "" || (allowInherit && (v == "inherit" || v == "default")) {
		if allowInherit {
			return "inherit", nil
		}
		return NetModeHost, nil
	}
	switch v {
	case NetModeHost, NetModeIsolated, NetModeOffline:
		return v, nil
	default:
		return "", fmt.Errorf("invalid network mode %q (expected: host, isolated, offline)", s)
	}
}

func networkModeRank(mode string) int {
	switch mode {
	case NetModeHost:
		return 0
	case NetModeIsolated:
		return 1
	case NetModeOffline:
		return 2
	default:
		return 0
	}
}

func normalizeSandboxProxy(s string, proxies []ProxyEntry, allowInherit bool) (string, error) {
	v := strings.TrimSpace(s)
	lower := strings.ToLower(v)
	if v == "" || (allowInherit && (lower == "inherit" || lower == "default")) {
		if allowInherit {
			return "inherit", nil
		}
		return SandboxProxySameAsAccount, nil
	}
	switch lower {
	case SandboxProxySameAsAccount, "account", "same":
		return SandboxProxySameAsAccount, nil
	case SandboxProxyDirect, "none", "-":
		return SandboxProxyDirect, nil
	default:
		if _, _, ok := findProxyByID(proxies, v); !ok {
			return "", fmt.Errorf("sandbox proxy %q not found in pool", v)
		}
		return v, nil
	}
}

func normalizeGlobalDefaults(d GlobalDefaults, proxies []ProxyEntry) GlobalDefaults {
	out := defaultGlobalDefaults()
	out.GPUAccess = d.GPUAccess
	if s, err := normalizeStrategy(d.AccountStrategy, false); err == nil {
		out.AccountStrategy = s
	}
	if m, err := normalizeNetworkMode(d.NetworkMode, false); err == nil {
		out.NetworkMode = m
	}
	if sp, err := normalizeSandboxProxy(d.SandboxProxy, proxies, false); err == nil {
		out.SandboxProxy = sp
	}
	if d.MinQuotaPct >= 0 && d.MinQuotaPct <= 100 {
		out.MinQuotaPct = d.MinQuotaPct
	}
	if d.KeepFreeModelAccounts != nil {
		out.KeepFreeModelAccounts = boolPtr(*d.KeepFreeModelAccounts)
	}
	if d.JevAutoSelect != nil {
		out.JevAutoSelect = boolPtr(*d.JevAutoSelect)
	}
	out.JevConfig = normalizeJevConfig(d.JevConfig, proxies)
	out.ModelNotes = cleanModelNotesMap(d.ModelNotes, false)
	out.ExtraROPaths = cleanPathList(d.ExtraROPaths)
	out.ExtraRWPaths = cleanPathList(d.ExtraRWPaths)
	if norm, err := normalizeDefaultTerminal(d.DefaultTerminal); err == nil {
		out.DefaultTerminal = norm
	} else {
		out.DefaultTerminal = ""
	}
	return out
}

func spacePolicyHasOverrides(sp SpacePolicy) bool {
	if sp.GPUAccess != nil {
		return true
	}
	if sp.AccountStrategy != "" && sp.AccountStrategy != "inherit" {
		return true
	}
	if sp.NetworkMode != "" && sp.NetworkMode != "inherit" {
		return true
	}
	if sp.SandboxProxy != "" && sp.SandboxProxy != "inherit" {
		return true
	}
	if sp.KeepFreeModelAccounts != "" && sp.KeepFreeModelAccounts != "inherit" {
		return true
	}
	if sp.JevAutoSelect != "" && sp.JevAutoSelect != "inherit" {
		return true
	}
	if sp.StrictGlobalRouter != "" && sp.StrictGlobalRouter != "inherit" {
		return true
	}
	if len(sp.ProfileProxies) > 0 {
		return true
	}
	for _, ov := range sp.AccountModelOverrides {
		if !accountModelPolicyEmpty(ov) {
			return true
		}
	}
	if len(sp.APIModelSharing) > 0 || len(sp.APIModelOverrides) > 0 {
		return true
	}
	if len(sp.GlobalRouterModelOverrides) > 0 {
		return true
	}
	if len(sp.APIKeyModes) > 0 {
		return true
	}
	if len(sp.APIPoolHerdrEnabled) > 0 || len(sp.DormantAPIPoolHerdrEnabled) > 0 || len(sp.APISeparateHerdrEnabled) > 0 {
		return true
	}
	if len(cleanModelNotesMap(sp.ModelNotes, true)) > 0 {
		return true
	}
	if !sp.UseDefaultProfiles || !sp.UseDefaultAccounts || sp.HasSavedAccountList {
		return true
	}
	if len(sp.ExtraROPaths) > 0 || len(sp.ExtraRWPaths) > 0 {
		return true
	}
	return false
}

// transitionSpaceAccountList moves provider Pool pauses out of the way when a
// Space switches to the global account list and restores them for a custom
// list. Explicit pauses chosen while the global list is active stay active.
func transitionSpaceAccountList(sp *SpacePolicy, useDefault bool) {
	if sp.UseDefaultAccounts == useDefault {
		return
	}
	sp.UseDefaultAccounts = useDefault
	sp.HasSavedAccountList = useDefault
	if useDefault {
		sp.DormantAPIPoolHerdrEnabled = sp.APIPoolHerdrEnabled
		sp.APIPoolHerdrEnabled = nil
		return
	}
	if saved := sp.DormantAPIPoolHerdrEnabled; len(saved) != 0 {
		maps.Copy(saved, sp.APIPoolHerdrEnabled)
		sp.APIPoolHerdrEnabled = saved
	}
	sp.DormantAPIPoolHerdrEnabled = nil
}

func herdrWorktreesBaseDir() string {
	home, _ := os.UserHomeDir()
	herdrHome := strings.TrimSpace(os.Getenv("HERDR_APP_HOME"))
	if herdrHome == "" && home != "" {
		herdrHome = filepath.Join(home, ".config", "herdr-app")
	}
	defaultDir := filepath.Join(home, ".herdr", "worktrees")
	if herdrHome == "" {
		return defaultDir
	}
	raw, err := os.ReadFile(filepath.Join(herdrHome, "settings.json"))
	if err != nil {
		return defaultDir
	}
	var cfg struct {
		Worktrees struct {
			Directory string `json:"directory"`
		} `json:"worktrees"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return defaultDir
	}
	dir := strings.TrimSpace(cfg.Worktrees.Directory)
	if dir == "" {
		return defaultDir
	}
	return filepath.Clean(expandHomePath(dir))
}

func canonicalPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = expandHomePath(p)
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return filepath.Clean(p)
}

func workspaceGitPath(cwd, flag string) string {
	cmd := exec.Command("git", "-C", cwd, "rev-parse", "--path-format=absolute", flag)
	// A caller such as a Git hook can export another repository. These
	// variables take precedence over -C and would send the launch there.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return key == "GIT_DIR" || key == "GIT_WORK_TREE" || key == "GIT_COMMON_DIR"
	})
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return canonicalPath(string(out))
}

func resolveWorkspace(cwdArg, spaceArg string) (WorkspaceResolution, error) {
	cwd := strings.TrimSpace(cwdArg)
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return WorkspaceResolution{}, err
		}
	}
	cwd = canonicalPath(cwd)

	probeDir := cwd
	if strings.TrimSpace(spaceArg) != "" {
		probeDir = canonicalPath(spaceArg)
	}

	res := WorkspaceResolution{
		SpaceKey:      probeDir,
		Cwd:           cwd,
		explicitSpace: strings.TrimSpace(spaceArg) != "",
	}

	// Git determines the worktree mounts. An explicit Herdr Space is a separate
	// identity and must not be replaced by the Git root or the active pane's cwd.
	if common := workspaceGitPath(cwd, "--git-common-dir"); common != "" {
		mainRepo := common
		if filepath.Base(common) == ".git" {
			mainRepo = filepath.Dir(common)
		}
		repoName := filepath.Base(mainRepo)
		if repoName == ".bare" {
			repoName = filepath.Base(filepath.Dir(mainRepo))
		}
		topDir := workspaceGitPath(cwd, "--show-toplevel")
		if topDir == "" {
			topDir = cwd
		}
		res.IsGit = true
		res.gitCommonDir = common
		res.MainRepo = mainRepo
		res.RepoName = repoName
		if !res.explicitSpace {
			res.SpaceKey = mainRepo
		}
		res.IsWorktree = topDir != mainRepo
		res.WorktreesDir = filepath.Join(herdrWorktreesBaseDir(), repoName)
	}

	return res, nil
}

func resolveRoutingWorkspace(cwd, space string) (WorkspaceResolution, error) {
	if strings.TrimSpace(space) == "" && os.Getenv("HERDR_POOL_ORCHESTRATOR") == "1" {
		space = os.Getenv("HERDR_POOL_SPACE")
	}
	return resolveWorkspace(cwd, space)
}

const spaceIDPolicyPrefix = "id:"

func spaceIDPolicyKey(spaceID string) string {
	return spaceIDPolicyPrefix + strings.TrimSpace(spaceID)
}

func parseSpaceIDPolicyKey(key string) (string, bool) {
	if !strings.HasPrefix(key, spaceIDPolicyPrefix) || strings.TrimSpace(strings.TrimPrefix(key, spaceIDPolicyPrefix)) == "" {
		return "", false
	}
	return strings.TrimPrefix(key, spaceIDPolicyPrefix), true
}

func spacePolicyRegistryKey(spaceID, spaceKey string) string {
	if id := strings.TrimSpace(spaceID); id != "" {
		return spaceIDPolicyKey(id)
	}
	return canonicalPath(spaceKey)
}

func effectiveSpaceFolder(reg Registry, spaceID, fallback string) (string, bool) {
	if spaceID != "" {
		if sp, ok := reg.Spaces[spaceIDPolicyKey(spaceID)]; ok && strings.TrimSpace(sp.Folder) != "" {
			return canonicalPath(sp.Folder), true
		}
	}
	return canonicalPath(fallback), false
}

// Pool commands run by an orchestrator inherit that launch's identity and folder
// only when the caller stays within the orchestrator's current Space context.
func spaceCommandContext(p Paths, fallback, spaceID string) (string, string, bool) {
	spaceID = strings.TrimSpace(spaceID)
	if os.Getenv("HERDR_POOL_ORCHESTRATOR") != "1" {
		return spaceID, fallback, false
	}
	envID := strings.TrimSpace(os.Getenv("HERDR_POOL_SPACE_ID"))
	envSpace := strings.TrimSpace(os.Getenv("HERDR_POOL_SPACE"))
	if envID == "" {
		runID := strings.TrimSpace(os.Getenv("HERDR_POOL_RUN_ID"))
		if validRunID(runID) && envSpace != "" {
			if meta, err := loadSessionMeta(p.SessionDir(runID)); err == nil &&
				meta.Orchestrator && meta.RunID == runID && meta.SpaceID != "" &&
				canonicalPath(meta.SpaceKey) == canonicalPath(envSpace) {
				envID = meta.SpaceID
			}
		}
	}
	if envID != "" && spaceID != "" && spaceID != envID {
		return spaceID, fallback, false
	}
	if fallback == "" && envSpace != "" {
		fallback = envSpace
	}
	if envID == "" {
		return spaceID, fallback, envSpace != "" && canonicalPath(fallback) == canonicalPath(envSpace)
	}
	if fallback != "" && canonicalPath(fallback) != canonicalPath(envSpace) {
		return spaceID, fallback, false
	}
	if spaceID == "" {
		spaceID = envID
	}
	return spaceID, envSpace, true
}

func spaceLegacyPolicyAvailable(reg Registry, spaceID, fallback string) bool {
	if strings.TrimSpace(spaceID) == "" {
		return false
	}
	if idPolicy, ok := reg.Spaces[spaceIDPolicyKey(spaceID)]; ok && spacePolicyHasOverrides(idPolicy) {
		return false
	}
	legacy, ok := reg.Spaces[canonicalPath(fallback)]
	return ok && spacePolicyHasOverrides(legacy)
}

func resolveSpaceWorkspace(p Paths, reg Registry, cwd, fallback, spaceID string, orchestrator bool) (WorkspaceResolution, error) {
	hasExplicitFallback := strings.TrimSpace(fallback) != ""
	if fallback == "" && os.Getenv("HERDR_POOL_ORCHESTRATOR") == "1" {
		fallback = strings.TrimSpace(os.Getenv("HERDR_POOL_SPACE"))
	}
	spaceID, fallback, keepContextFolder := spaceCommandContext(p, fallback, spaceID)
	if fallback == "" && spaceID != "" {
		fallback = cwd
	}
	applySavedFolder := orchestrator || (!hasExplicitFallback && !keepContextFolder)
	if spaceID != "" && applySavedFolder {
		var hasSavedFolder bool
		fallback, hasSavedFolder = effectiveSpaceFolder(reg, spaceID, fallback)
		if hasSavedFolder && orchestrator {
			info, err := os.Stat(fallback)
			if err != nil || !info.IsDir() {
				if err == nil {
					err = fmt.Errorf("path is not a directory")
				}
				return WorkspaceResolution{}, fmt.Errorf("saved Space folder %q is unavailable: %w", fallback, err)
			}
		}
		if hasSavedFolder && orchestrator {
			cwd = fallback
		}
	}
	ws, err := resolveWorkspace(cwd, fallback)
	if err != nil {
		return WorkspaceResolution{}, err
	}
	ws.SpaceID = spaceID
	return ws, nil
}

func resolveWorkspacePolicy(reg Registry, profiles []ProfileInfo, ws WorkspaceResolution) ResolvedSpacePolicy {
	if id := strings.TrimSpace(ws.SpaceID); id != "" {
		resolved := resolveSpacePolicyEntry(reg, profiles, spaceIDPolicyKey(id), ws.SpaceKey, id, false)
		resolved.LegacyPolicyAvailable = spaceLegacyPolicyAvailable(reg, id, ws.SpaceKey)
		return resolved
	}
	// Match the settings UI for selected Spaces. A nested Space with no
	// settings inherits machine defaults, not another Space's overrides.
	return resolveSpacePolicyInternal(reg, profiles, ws.SpaceKey, !ws.explicitSpace)
}

func findAncestorSpacePolicy(reg Registry, spaceKey string) (string, SpacePolicy, bool) {
	cur := canonicalPath(spaceKey)
	for {
		parent := filepath.Dir(cur)
		if parent == "" || parent == cur {
			return "", SpacePolicy{}, false
		}
		if sp, ok := reg.Spaces[parent]; ok && spacePolicyHasOverrides(sp) {
			return parent, sp, true
		}
		cur = parent
	}
}

func resolveSpacePolicy(reg Registry, profiles []ProfileInfo, spaceKey string) ResolvedSpacePolicy {
	return resolveSpacePolicyInternal(reg, profiles, spaceKey, true)
}

func resolveSpacePolicyExact(reg Registry, profiles []ProfileInfo, spaceKey string) ResolvedSpacePolicy {
	return resolveSpacePolicyInternal(reg, profiles, spaceKey, false)
}

func resolveSpacePolicyInternal(reg Registry, profiles []ProfileInfo, spaceKey string, inheritAncestor bool) ResolvedSpacePolicy {
	spaceKey = canonicalPath(spaceKey)
	return resolveSpacePolicyEntry(reg, profiles, spaceKey, spaceKey, "", inheritAncestor)
}

func resolveSpacePolicyEntry(reg Registry, profiles []ProfileInfo, registryKey, spaceKey, spaceID string, inheritAncestor bool) ResolvedSpacePolicy {
	spaceKey = canonicalPath(spaceKey)
	defs := normalizeGlobalDefaults(reg.Defaults, reg.Proxies)

	sp, exists := reg.Spaces[registryKey]
	inheritedFrom := ""
	if (!exists || !spacePolicyHasOverrides(sp)) && inheritAncestor {
		if ancKey, ancPolicy, ok := findAncestorSpacePolicy(reg, spaceKey); ok {
			sp = ancPolicy
			exists = true
			inheritedFrom = ancKey
		}
	}
	if !exists {
		sp = defaultSpacePolicy(filepath.Base(spaceKey))
	} else {
		if sp.AccountStrategy == "" {
			sp.AccountStrategy = "inherit"
		}
		if sp.NetworkMode == "" {
			sp.NetworkMode = "inherit"
		}
		if sp.SandboxProxy == "" {
			sp.SandboxProxy = "inherit"
		}
		if sp.KeepFreeModelAccounts == "" {
			sp.KeepFreeModelAccounts = "inherit"
		} else if norm, err := normalizeTriStateBool(sp.KeepFreeModelAccounts); err == nil {
			sp.KeepFreeModelAccounts = norm
		} else {
			sp.KeepFreeModelAccounts = "inherit"
		}
		if sp.JevAutoSelect == "" {
			sp.JevAutoSelect = "inherit"
		} else if norm, err := normalizeTriStateBool(sp.JevAutoSelect); err == nil {
			sp.JevAutoSelect = norm
		} else {
			sp.JevAutoSelect = "inherit"
		}
		if sp.StrictGlobalRouter == "" {
			sp.StrictGlobalRouter = "inherit"
		} else if norm, err := normalizeTriStateBool(sp.StrictGlobalRouter); err == nil {
			sp.StrictGlobalRouter = norm
		} else {
			sp.StrictGlobalRouter = "inherit"
		}
		if sp.Label == "" {
			sp.Label = filepath.Base(spaceKey)
			if spaceKey == "" && spaceID != "" {
				sp.Label = "Space " + spaceID
			}
		}
		if sp.AllowedProfiles == nil {
			sp.AllowedProfiles = []string{}
		}
		if sp.AllowedAccounts == nil {
			sp.AllowedAccounts = []string{}
		}
		if sp.ProfileProxies == nil {
			sp.ProfileProxies = map[string]string{}
		}
		if sp.AccountModelOverrides == nil {
			sp.AccountModelOverrides = map[string]AccountModelPolicy{}
		} else {
			cleanOv := make(map[string]AccountModelPolicy, len(sp.AccountModelOverrides))
			for aid, ov := range sp.AccountModelOverrides {
				norm := normalizeAccountModelPolicy(ov)
				if !accountModelPolicyEmpty(norm) {
					cleanOv[aid] = norm
				}
			}
			sp.AccountModelOverrides = cleanOv
		}
		sp.ExtraROPaths = cleanPathList(sp.ExtraROPaths)
		sp.ExtraRWPaths = cleanPathList(sp.ExtraRWPaths)
	}

	effStrategy := defs.AccountStrategy
	if sp.AccountStrategy != "" && sp.AccountStrategy != "inherit" {
		if s, err := normalizeStrategy(sp.AccountStrategy, false); err == nil {
			effStrategy = s
		}
	}
	effNet := defs.NetworkMode
	if sp.NetworkMode != "" && sp.NetworkMode != "inherit" {
		if m, err := normalizeNetworkMode(sp.NetworkMode, false); err == nil {
			effNet = m
		}
	}
	effProxy := defs.SandboxProxy
	if sp.SandboxProxy != "" && sp.SandboxProxy != "inherit" {
		if pr, err := normalizeSandboxProxy(sp.SandboxProxy, reg.Proxies, false); err == nil {
			effProxy = pr
		}
	}

	effProfileProxies := make(map[string]string, len(profiles))
	for _, pr := range profiles {
		pVal := SandboxProxySameAsAccount
		if v, err := normalizeSandboxProxy(pr.SandboxProxy, reg.Proxies, false); err == nil {
			pVal = v
		}
		if sp.SandboxProxy != "" && sp.SandboxProxy != "inherit" {
			pVal = effProxy
		}
		if ov, ok := sp.ProfileProxies[pr.ID]; ok && ov != "" && ov != "inherit" {
			if v, err := normalizeSandboxProxy(ov, reg.Proxies, false); err == nil {
				pVal = v
			}
		}
		effProfileProxies[pr.ID] = pVal
	}

	profileExists := map[string]bool{}
	for _, pr := range profiles {
		profileExists[pr.ID] = true
	}
	var allowedProfiles []string
	if sp.UseDefaultProfiles {
		for _, pr := range profiles {
			if pr.Enabled {
				allowedProfiles = append(allowedProfiles, pr.ID)
			}
		}
	} else {
		seen := map[string]bool{}
		for _, pid := range sp.AllowedProfiles {
			if profileExists[pid] && !seen[pid] {
				seen[pid] = true
				allowedProfiles = append(allowedProfiles, pid)
			}
		}
	}
	if allowedProfiles == nil {
		allowedProfiles = []string{}
	}

	allAccounts := reg.routingAccounts()
	accountExists := map[string]bool{}
	for _, a := range allAccounts {
		_, isAPIKeyAccount := reg.apiKeyProvider(a.Provider)
		accountExists[a.ID] = !a.Pending && (!isAPIKeyAccount || configuredAPIKeyMode(a) != "off")
	}
	var allowedAccounts []string
	if sp.UseDefaultAccounts {
		for _, a := range allAccounts {
			_, isAPIKey := reg.apiKeyProvider(a.Provider)
			if !a.Pending && (a.AllowHerdr || isAPIKey && configuredAPIKeyMode(a) != "off") {
				allowedAccounts = append(allowedAccounts, a.ID)
			}
		}
	} else {
		seen := map[string]bool{}
		for _, aid := range sp.AllowedAccounts {
			if accountExists[aid] && !seen[aid] {
				seen[aid] = true
				allowedAccounts = append(allowedAccounts, aid)
			}
		}
	}
	if allowedAccounts == nil {
		allowedAccounts = []string{}
	}
	baseAllowedAccounts := make(map[string]bool, len(allowedAccounts))
	for _, accountID := range allowedAccounts {
		baseAllowedAccounts[accountID] = true
	}

	extraRO := append([]string(nil), defs.ExtraROPaths...)
	extraRO = append(extraRO, sp.ExtraROPaths...)
	extraRO = cleanPathList(extraRO)

	extraRW := append([]string(nil), defs.ExtraRWPaths...)
	extraRW = append(extraRW, sp.ExtraRWPaths...)
	extraRW = cleanPathList(extraRW)

	effKeepFree := defs.KeepFreeModelAccounts == nil || *defs.KeepFreeModelAccounts
	if sp.KeepFreeModelAccounts == "true" {
		effKeepFree = true
	} else if sp.KeepFreeModelAccounts == "false" {
		effKeepFree = false
	}

	effJevAuto := defs.JevAutoSelect == nil || *defs.JevAutoSelect
	if sp.JevAutoSelect == "true" {
		effJevAuto = true
	} else if sp.JevAutoSelect == "false" {
		effJevAuto = false
	}

	gpuAccess := defs.GPUAccess
	if sp.GPUAccess != nil {
		gpuAccess = *sp.GPUAccess
	}

	configuredAPIKeyModes := make(map[string]string)
	effectiveAPIKeyModes := make(map[string]string)
	for _, account := range allAccounts {
		if !isOpencodeAPIAccount(account.Harness, account.Provider) {
			continue
		}
		mode := configuredSpaceAPIKeyModeForMembership(sp, account, baseAllowedAccounts[account.ID])
		configuredAPIKeyModes[account.ID] = mode
		if mode != "off" && (!account.AllowHerdr || account.Pending) {
			mode = "off"
		}
		poolHerdrEnabled, hasLocalPoolPreference := sp.APIPoolHerdrEnabled[account.Provider]
		if mode == "pool" && hasLocalPoolPreference && !poolHerdrEnabled {
			mode = "off"
		}
		separateHerdrEnabled, hasLocalSeparatePreference := sp.APISeparateHerdrEnabled[account.ID]
		if mode == "separate" && hasLocalSeparatePreference && !separateHerdrEnabled {
			mode = "off"
		}
		effectiveAPIKeyModes[account.ID] = mode
	}
	allowedAccounts = slices.DeleteFunc(allowedAccounts, func(id string) bool {
		mode, isAPIKey := effectiveAPIKeyModes[id]
		return isAPIKey && mode == "off"
	})
	globalAPISharing, effAPISharing, sharedAPIOverrides, modelOverrides := reg.resolveSpaceAPIModels(sp, allAccounts)
	effDisabledModels := resolveEffectiveDisabledModels(allAccounts, modelOverrides)
	effectiveEnabledModels := make(map[string][]string)
	for _, acc := range allAccounts {
		if acc.EnabledModels != nil {
			models := cleanModelIDList(append(append([]string{}, acc.EnabledModels...), modelOverrides[acc.ID].EnabledModels...))
			effectiveEnabledModels[acc.ID] = models
		}
	}
	effDisabledEfforts := resolveEffectiveDisabledEfforts(allAccounts, sp.AccountModelOverrides)
	effModelNotes := resolveEffectiveModelNotes(defs.ModelNotes, sp.ModelNotes)
	var effGlobalRouterOverrides map[string]bool
	if len(sp.GlobalRouterModelOverrides) > 0 {
		effGlobalRouterOverrides = maps.Clone(sp.GlobalRouterModelOverrides)
	}

	return ResolvedSpacePolicy{
		SpaceKey:                       spaceKey,
		SpaceID:                        spaceID,
		Folder:                         sp.Folder,
		GPUAccess:                      gpuAccess,
		InheritedFrom:                  inheritedFrom,
		Label:                          sp.Label,
		HasOverrides:                   exists && spacePolicyHasOverrides(sp),
		AccountStrategy:                effStrategy,
		NetworkMode:                    effNet,
		SandboxProxy:                   effProxy,
		EffectiveProfileProxies:        effProfileProxies,
		MinQuotaPct:                    defs.MinQuotaPct,
		KeepFreeModelAccounts:          effKeepFree,
		JevAutoSelect:                  effJevAuto,
		StrictGlobalRouter:             sp.StrictGlobalRouter,
		UseDefaultProfiles:             sp.UseDefaultProfiles,
		AllowedProfiles:                allowedProfiles,
		UseDefaultAccounts:             sp.UseDefaultAccounts,
		AllowedAccounts:                allowedAccounts,
		ConfiguredAPIKeyModes:          configuredAPIKeyModes,
		EffectiveAPIKeyModes:           effectiveAPIKeyModes,
		EffectiveEnabledModels:         effectiveEnabledModels,
		EffectiveDisabledModels:        effDisabledModels,
		EffectiveDisabledEfforts:       effDisabledEfforts,
		EffectiveGlobalRouterOverrides: effGlobalRouterOverrides,
		GlobalAPIModelSharing:          globalAPISharing,
		EffectiveAPIModelSharing:       effAPISharing,
		EffectiveAPIModelOverrides:     sharedAPIOverrides,
		EffectiveModelNotes:            effModelNotes,
		ExtraROPaths:                   extraRO,
		ExtraRWPaths:                   extraRW,
		RawPolicy:                      sp,
	}
}

func cmdConfig(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool config <get|set|model-note> ...")
	}
	switch args[0] {
	case "get":
		reg, err := loadRegistry(p)
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{
			"defaults":        sanitizeGlobalDefaultsForPublic(normalizeGlobalDefaults(reg.Defaults, reg.Proxies)),
			"system_terminal": detectSystemTerminalInfo(),
		})
	case "set":
		cmdConfigSet(p, args[1:])
	case "model-note":
		cmdConfigModelNote(p, args[1:])
	default:
		fatal("unknown config subcommand %q (expected: get, set, model-note)", args[0])
	}
}

func cmdConfigModelNote(p Paths, args []string) {
	if len(args) < 2 {
		fatal("usage: herdr-pool config model-note <harness> <model-id> [--note \"...\"] [--clear]")
	}
	spec, _, ok := findHarnessSpec(args[0])
	if !ok {
		fatal("unsupported harness %q", args[0])
	}
	modelID := strings.TrimSpace(args[1])
	if modelID == "" {
		fatal("model ID is required")
	}
	fs := flag.NewFlagSet("config model-note", flag.ExitOnError)
	noteFlag := fs.String("note", "", "personal model note excluded from JEV (empty to clear)")
	clearFlag := fs.Bool("clear", false, "clear global note for this model")
	_ = fs.Parse(args[2:])

	key := normalizeModelNoteKey(spec.Meta.ID, modelID)
	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		defs := normalizeGlobalDefaults(reg.Defaults, reg.Proxies)
		if defs.ModelNotes == nil {
			defs.ModelNotes = map[string]string{}
		}
		note := strings.TrimSpace(*noteFlag)
		if *clearFlag || note == "" {
			delete(defs.ModelNotes, key)
		} else {
			defs.ModelNotes[key] = note
		}
		defs.ModelNotes = cleanModelNotesMap(defs.ModelNotes, false)
		reg.Defaults = defs
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdConfigSet(p Paths, args []string) {
	fs := flag.NewFlagSet("config set", flag.ExitOnError)
	stratFlag := fs.String("account-strategy", "", "smallest_first or largest_first")
	gpuAccessFlag := fs.String("gpu-access", "", "enable host GPU devices by default (true or false)")
	netFlag := fs.String("network-mode", "", "host, isolated, or offline")
	proxyFlag := fs.String("sandbox-proxy", "", "same_as_account, direct, or <proxy-id>")
	minQuotaFlag := fs.Int("min-quota-pct", -1, "minimum quota percent threshold (0..100)")
	keepFreeFlag := fs.String("keep-free-model-accounts", "", "keep exhausted accounts that still offer free models (true or false)")
	jevAutoFlag := fs.String("jev-auto-select", "", "enable JEV automatic profile+model selection globally (true or false)")
	jevProviderFlag := fs.String("jev-provider", "", "JEV backend provider: auto, typesafe, opencode_zen, opencode_go")
	jevModelFlag := fs.String("jev-model", "", "JEV model ID (or 'auto' for provider default)")
	jevTypesafeKeyFlag := fs.String("jev-typesafe-key", "", "replace the JEV TypeSafe override with one key (or 'none' to clear it)")
	jevOpencodeKeyFlag := fs.String("jev-opencode-key", "", "optional OpenCode Zen/Go API key for JEV (or 'none' to clear)")
	jevAccountFlag := fs.String("jev-account", "", "optional opencode account ID to use for JEV (or 'auto')")
	jevProxyFlag := fs.String("jev-proxy", "", "proxy for JEV requests: auto, direct, or <proxy-id>")
	jevProfilePromptFlag := fs.String("jev-profile-prompt", "", "custom JEV profile selection instructions (empty to clear)")
	jevModelPromptFlag := fs.String("jev-model-prompt", "", "custom JEV model selection instructions (empty to clear)")
	extraROFlag := fs.String("extra-ro", "", "comma-separated extra read-only host paths (or 'none' to clear)")
	extraRWFlag := fs.String("extra-rw", "", "comma-separated extra read-write host paths (or 'none' to clear)")
	defaultTerminalFlag := fs.String("default-terminal", "", "external terminal emulator command (or 'default'/'reset'/'none' for OS default)")
	_ = fs.Parse(args)

	extraROSet := false
	extraRWSet := false
	defaultTerminalSet := false
	minQuotaSet := false
	jevModelSet := false
	jevTypesafeKeySet := false
	jevOpencodeKeySet := false
	jevAccountSet := false
	jevProfilePromptSet := false
	jevModelPromptSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "extra-ro":
			extraROSet = true
		case "extra-rw":
			extraRWSet = true
		case "default-terminal":
			defaultTerminalSet = true
		case "min-quota-pct":
			minQuotaSet = true
		case "jev-model":
			jevModelSet = true
		case "jev-typesafe-key":
			jevTypesafeKeySet = true
		case "jev-opencode-key":
			jevOpencodeKeySet = true
		case "jev-account":
			jevAccountSet = true
		case "jev-profile-prompt":
			jevProfilePromptSet = true
		case "jev-model-prompt":
			jevModelPromptSet = true
		}
	})

	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		defs := normalizeGlobalDefaults(reg.Defaults, reg.Proxies)
		if *gpuAccessFlag != "" {
			v, err := strconv.ParseBool(*gpuAccessFlag)
			if err != nil {
				return fmt.Errorf("invalid --gpu-access: %w", err)
			}
			defs.GPUAccess = v
		}
		if *stratFlag != "" {
			v, err := normalizeStrategy(*stratFlag, false)
			if err != nil {
				return err
			}
			defs.AccountStrategy = v
		}
		if *netFlag != "" {
			v, err := normalizeNetworkMode(*netFlag, false)
			if err != nil {
				return err
			}
			defs.NetworkMode = v
		}
		if *proxyFlag != "" {
			v, err := normalizeSandboxProxy(*proxyFlag, reg.Proxies, false)
			if err != nil {
				return err
			}
			defs.SandboxProxy = v
		}
		if minQuotaSet {
			if *minQuotaFlag < 0 || *minQuotaFlag > 100 {
				return fmt.Errorf("invalid --min-quota-pct %d (expected 0..100)", *minQuotaFlag)
			}
			defs.MinQuotaPct = *minQuotaFlag
		}
		if strings.TrimSpace(*keepFreeFlag) != "" {
			v, err := strconv.ParseBool(strings.TrimSpace(*keepFreeFlag))
			if err != nil {
				return fmt.Errorf("invalid --keep-free-model-accounts: %w", err)
			}
			defs.KeepFreeModelAccounts = boolPtr(v)
		}
		if strings.TrimSpace(*jevAutoFlag) != "" {
			v, err := strconv.ParseBool(strings.TrimSpace(*jevAutoFlag))
			if err != nil {
				return fmt.Errorf("invalid --jev-auto-select: %w", err)
			}
			defs.JevAutoSelect = boolPtr(v)
		}
		if jevModelSet || strings.TrimSpace(*jevProviderFlag) != "" {
			priority, err := jevPriorityFor(p, reg, false)
			if err != nil {
				return err
			}
			if priority.Revision > 0 {
				return errors.New("JEV Router uses a saved model list. Edit it with jev set-priority --scope=router")
			}
		}
		if strings.TrimSpace(*jevProviderFlag) != "" {
			prov, err := normalizeJevProvider(*jevProviderFlag)
			if err != nil {
				return err
			}
			defs.JevConfig.Provider = prov
		}
		if jevModelSet {
			raw := strings.TrimSpace(*jevModelFlag)
			if raw == "" || strings.EqualFold(raw, "auto") || strings.EqualFold(raw, "default") || raw == "-" {
				defs.JevConfig.Model = ""
			} else {
				defs.JevConfig.Model = raw
			}
		}
		if jevOpencodeKeySet {
			raw := strings.TrimSpace(*jevOpencodeKeyFlag)
			if raw == "" || strings.EqualFold(raw, "none") || raw == "-" {
				defs.JevConfig.OpencodeKey = ""
			} else {
				defs.JevConfig.OpencodeKey = raw
			}
		}
		if jevAccountSet {
			raw := strings.TrimSpace(*jevAccountFlag)
			if raw == "" || strings.EqualFold(raw, "auto") || strings.EqualFold(raw, "none") || raw == "-" {
				defs.JevConfig.AccountID = ""
			} else {
				defs.JevConfig.AccountID = raw
			}
		}
		if jevProfilePromptSet {
			defs.JevConfig.ProfilePrompt = *jevProfilePromptFlag
		}
		if jevModelPromptSet {
			defs.JevConfig.ModelPrompt = *jevModelPromptFlag
		}
		if strings.TrimSpace(*jevProxyFlag) != "" {
			px := strings.TrimSpace(*jevProxyFlag)
			lowerPx := strings.ToLower(px)
			switch {
			case lowerPx == "auto" || lowerPx == "default" || lowerPx == "same_as_account":
				defs.JevConfig.ProxyID = "auto"
			case lowerPx == "direct" || lowerPx == "none" || lowerPx == "-":
				defs.JevConfig.ProxyID = "direct"
			default:
				if _, _, ok := findProxyByID(reg.Proxies, px); !ok {
					return fmt.Errorf("JEV proxy %q not found in pool", px)
				}
				defs.JevConfig.ProxyID = px
			}
		}
		defs.JevConfig = normalizeJevConfig(defs.JevConfig, reg.Proxies)
		if extraROSet {
			raw := strings.TrimSpace(*extraROFlag)
			if raw == "" || strings.EqualFold(raw, "none") || raw == "-" {
				defs.ExtraROPaths = []string{}
			} else {
				defs.ExtraROPaths = cleanPathList(splitCSV(raw))
			}
		}
		if extraRWSet {
			raw := strings.TrimSpace(*extraRWFlag)
			if raw == "" || strings.EqualFold(raw, "none") || raw == "-" {
				defs.ExtraRWPaths = []string{}
			} else {
				defs.ExtraRWPaths = cleanPathList(splitCSV(raw))
			}
		}
		if defaultTerminalSet {
			norm, err := normalizeDefaultTerminal(*defaultTerminalFlag)
			if err != nil {
				return err
			}
			defs.DefaultTerminal = norm
		}
		if jevTypesafeKeySet {
			cfg, err := loadAPIKeyConfig(p, typesafeKeys, defs.JevConfig.TypesafeKey)
			if err != nil {
				return err
			}
			raw := strings.TrimSpace(*jevTypesafeKeyFlag)
			cfg.OverrideKeys = nil
			cfg.OverrideEnabled = raw != "" && !strings.EqualFold(raw, "none") && raw != "-"
			if cfg.OverrideEnabled {
				if !validAPIKey(raw) {
					return errors.New("a valid TypeSafe API key is required")
				}
				cfg.add(typesafeKeys, true, raw, "", "")
			}
			if err := saveAPIKeyConfig(p, typesafeKeys, cfg); err != nil {
				return err
			}
			defs.JevConfig.TypesafeKey = ""
		}
		reg.Defaults = defs
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdSpace(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool space <list|get|set|model-note|reset> ...")
	}
	switch args[0] {
	case "list", "ls":
		cmdSpaceList(p)
	case "get":
		cmdSpaceGet(p, args[1:])
	case "set":
		cmdSpaceSet(p, args[1:])
	case "model-note":
		cmdSpaceModelNote(p, args[1:])
	case "reset", "remove", "rm":
		cmdSpaceReset(p, args[1:])
	default:
		fatal("unknown space subcommand %q (expected: list, get, set, model-note, reset)", args[0])
	}
}

func cmdSpaceModelNote(p Paths, args []string) {
	if len(args) < 3 {
		fatal("usage: herdr-pool space model-note <fallback-folder> <harness> <model-id> [--space-id=<id>] [--note \"...\"] [--clear] [--inherit]")
	}
	spec, _, ok := findHarnessSpec(args[1])
	if !ok {
		fatal("unsupported harness %q", args[1])
	}
	modelID := strings.TrimSpace(args[2])
	if modelID == "" {
		fatal("model ID is required")
	}
	fs := flag.NewFlagSet("space model-note", flag.ExitOnError)
	spaceIDFlag := fs.String("space-id", "", "Herdr Space ID; use its ID-scoped policy")
	noteFlag := fs.String("note", "", "Space-specific model note excluded from JEV")
	clearFlag := fs.Bool("clear", false, "explicitly suppress any global note for this model in this Space")
	inheritFlag := fs.Bool("inherit", false, "remove Space override and inherit global model note")
	_ = fs.Parse(args[3:])

	key := normalizeModelNoteKey(spec.Meta.ID, modelID)
	var ws WorkspaceResolution
	var resolved ResolvedSpacePolicy
	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		if reg.Spaces == nil {
			reg.Spaces = map[string]SpacePolicy{}
		}
		spaceID, fallback, keepContextFolder := spaceCommandContext(p, args[0], *spaceIDFlag)
		spaceKey := canonicalPath(fallback)
		if !keepContextFolder {
			spaceKey, _ = effectiveSpaceFolder(reg, spaceID, fallback)
		}
		ws, err = resolveWorkspace(spaceKey, spaceKey)
		if err != nil {
			return err
		}
		ws.SpaceID = spaceID
		registryKey := spacePolicyRegistryKey(spaceID, ws.SpaceKey)
		sp, exists := reg.Spaces[registryKey]
		if !exists {
			sp = defaultSpacePolicy(filepath.Base(ws.SpaceKey))
		}
		if sp.ModelNotes == nil {
			sp.ModelNotes = map[string]string{}
		}
		note := strings.TrimSpace(*noteFlag)
		switch {
		case *inheritFlag:
			delete(sp.ModelNotes, key)
		case *clearFlag:
			// Only store clear sentinel if a global note exists; otherwise inheriting is identical
			defs := normalizeGlobalDefaults(reg.Defaults, reg.Proxies)
			if strings.TrimSpace(defs.ModelNotes[key]) != "" {
				sp.ModelNotes[key] = modelNoteClearSentinel
			} else {
				delete(sp.ModelNotes, key)
			}
		case note == "":
			delete(sp.ModelNotes, key)
		default:
			sp.ModelNotes[key] = note
		}
		sp.ModelNotes = cleanModelNotesMap(sp.ModelNotes, true)
		if spacePolicyHasOverrides(sp) || sp.Folder != "" {
			reg.Spaces[registryKey] = sp
		} else {
			delete(reg.Spaces, registryKey)
		}
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		st, err = computeCurrentStatus(p, reg)
		if err != nil {
			return err
		}
		resolved = resolveSpacePolicyEntry(reg, st.Profiles, registryKey, ws.SpaceKey, spaceID, false)
		resolved.LegacyPolicyAvailable = spaceLegacyPolicyAvailable(reg, spaceID, fallback)
		return nil
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"workspace":  ws,
		"policy":     resolved,
		"defaults":   st.Defaults,
		"profiles":   st.Profiles,
		"accounts":   st.Accounts,
		"proxies":    st.Proxies,
		"containers": st.Containers,
		"spaces":     st.Spaces,
	})
}

func cmdSpaceList(p Paths) {
	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	profiles := listProfiles(p)
	keys := make([]string, 0, len(reg.Spaces))
	for k := range reg.Spaces {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]ResolvedSpacePolicy, 0, len(keys))
	for _, k := range keys {
		if spaceID, ok := parseSpaceIDPolicyKey(k); ok {
			sp := reg.Spaces[k]
			out = append(out, resolveSpacePolicyEntry(reg, profiles, k, canonicalPath(sp.Folder), spaceID, false))
		} else {
			out = append(out, resolveSpacePolicyExact(reg, profiles, k))
		}
	}
	printJSON(map[string]any{
		"defaults": sanitizeGlobalDefaultsForPublic(normalizeGlobalDefaults(reg.Defaults, reg.Proxies)),
		"spaces":   out,
	})
}

func cmdSpaceGet(p Paths, args []string) {
	targetPath := ""
	if len(args) > 0 {
		targetPath = args[0]
	}
	fs := flag.NewFlagSet("space get", flag.ExitOnError)
	spaceIDFlag := fs.String("space-id", "", "Herdr Space ID; use its ID-scoped policy")
	if len(args) > 0 {
		_ = fs.Parse(args[1:])
	}
	fallbackPath := targetPath
	spaceID, targetPath, keepContextFolder := spaceCommandContext(p, targetPath, *spaceIDFlag)
	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	if spaceID != "" && !keepContextFolder {
		targetPath, _ = effectiveSpaceFolder(reg, spaceID, targetPath)
	}
	ws, err := resolveWorkspace(targetPath, targetPath)
	if err != nil {
		fatal("%v", err)
	}
	ws.SpaceID = spaceID
	profiles := listProfiles(p)
	registryKey := spacePolicyRegistryKey(spaceID, ws.SpaceKey)
	resolved := resolveSpacePolicyEntry(reg, profiles, registryKey, ws.SpaceKey, spaceID, false)
	resolved.LegacyPolicyAvailable = spaceLegacyPolicyAvailable(reg, spaceID, fallbackPath)
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"workspace":     ws,
		"policy":        resolved,
		"global_router": spaceGlobalRouterPayload(p, ws),
		"defaults":      st.Defaults,
		"profiles":      st.Profiles,
		"accounts":      st.Accounts,
		"proxies":       st.Proxies,
		"containers":    st.Containers,
	})
}

func spaceGlobalRouterPayload(p Paths, ws WorkspaceResolution) any {
	cfg, err := loadGlobalRouterConfig(p)
	if err != nil || len(cfg.Models) == 0 {
		return nil
	}
	status, err := buildGlobalRouterStatusForConfig(p, ws, cfg)
	if err != nil {
		return map[string]any{"config": cfg}
	}
	return status
}

func cmdSpaceSet(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool space set <fallback-folder> [--space-id=<id>] [--folder=/absolute/path|--folder=] [--adopt-folder-policy] [policy flags...]")
	}
	fallbackPath := args[0]
	ws, err := resolveWorkspace(fallbackPath, fallbackPath)
	if err != nil {
		fatal("%v", err)
	}

	fs := flag.NewFlagSet("space set", flag.ExitOnError)
	spaceIDFlag := fs.String("space-id", "", "Herdr Space ID; use its ID-scoped policy")
	folderFlag := fs.String("folder", "", "ID-scoped effective folder override (empty clears the override)")
	adoptFolderPolicyFlag := fs.Bool("adopt-folder-policy", false, "copy the exact fallback-folder policy into an unconfigured Space ID")
	labelFlag := fs.String("label", "", "display label for space")
	gpuAccessFlag := fs.String("gpu-access", "", "GPU device access: inherit, true, or false")
	stratFlag := fs.String("account-strategy", "", "inherit, smallest_first, or largest_first")
	netFlag := fs.String("network-mode", "", "inherit, host, isolated, or offline")
	proxyFlag := fs.String("sandbox-proxy", "", "inherit, same_as_account, direct, or <proxy-id>")
	profileProxyFlag := fs.String("profile-proxy", "", "per-profile proxy override: <harness/name>=<inherit|same_as_account|direct|proxy-id>")
	keepFreeFlag := fs.String("keep-free-model-accounts", "", "inherit, true, or false")
	jevAutoFlag := fs.String("jev-auto-select", "", "inherit, true, or false")
	strictGlobalRouterFlag := fs.String("strict-global-router", "", "inherit, true, or false (per-Space override for Strict Global Router)")
	accountModelFlag := fs.String("account-model", "", "comma-separated per-account model overrides: <account-id>:<model-id>=<inherit|enabled|disabled>")
	apiSharingFlag := fs.String("api-model-sharing", "", "API key model selection: <provider>=<inherit|shared|separate>")
	apiKeyModeFlag := fs.String("api-key-mode", "", "per-Space API key mode: <account-id>=<pool|separate|off|inherit>")
	apiPoolHerdrFlag := fs.String("api-pool-herdr", "", "per-Space Pool Herdr access: <provider-id>=<true|false|inherit>")
	apiSeparateHerdrFlag := fs.String("api-separate-herdr", "", "per-Space Separate Herdr access: <account-id>=<true|false|inherit>")
	accountEffortFlag := fs.String("account-effort", "", "comma-separated per-account reasoning effort overrides: <account-id>:<model-id>:<effort>=<inherit|enabled|disabled>")
	globalRouterModelFlag := fs.String("global-router-model", "", "comma-separated per-Space Global Router model overrides: <model-id>=<inherit|enabled|disabled>")
	resetGlobalRouterModelsFlag := fs.Bool("reset-global-router-models", false, "clear all per-Space Global Router model overrides")
	resetAccountModelsFlag := fs.String("reset-account-models", "", "comma-separated account IDs whose per-Space model/effort overrides to reset (or 'all')")
	useDefProfStr := fs.String("use-default-profiles", "", "true or false")
	allowedProfStr := fs.String("allowed-profiles", "", "comma-separated profile IDs (or 'none')")
	useDefAccStr := fs.String("use-default-accounts", "", "true or false")
	allowedAccStr := fs.String("allowed-accounts", "", "comma-separated account IDs (or 'none')")
	extraROStr := fs.String("extra-ro", "", "comma-separated extra read-only host paths (or 'none')")
	extraRWStr := fs.String("extra-rw", "", "comma-separated extra read-write host paths (or 'none')")
	_ = fs.Parse(args[1:])

	allowedProfSet := false
	allowedAccSet := false
	apiKeyModeSet := false
	apiPoolHerdrSet := false
	apiSeparateHerdrSet := false
	folderSet := false
	extraROSet := false
	extraRWSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "allowed-profiles":
			allowedProfSet = true
		case "allowed-accounts":
			allowedAccSet = true
		case "api-key-mode":
			apiKeyModeSet = true
		case "api-pool-herdr":
			apiPoolHerdrSet = true
		case "api-separate-herdr":
			apiSeparateHerdrSet = true
		case "folder":
			folderSet = true
		case "extra-ro":
			extraROSet = true
		case "extra-rw":
			extraRWSet = true
		}
	})

	var resolved ResolvedSpacePolicy
	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		if reg.Spaces == nil {
			reg.Spaces = map[string]SpacePolicy{}
		}
		spaceID, requestFallback, keepContextFolder := spaceCommandContext(p, fallbackPath, *spaceIDFlag)
		if spaceID == "" && (folderSet || *adoptFolderPolicyFlag) {
			return errors.New("--folder and --adopt-folder-policy require --space-id")
		}
		registryKey := spacePolicyRegistryKey(spaceID, fallbackPath)
		sp, exists := reg.Spaces[registryKey]
		if !exists {
			sp = defaultSpacePolicy(filepath.Base(fallbackPath))
		}
		if folderSet {
			if strings.TrimSpace(*folderFlag) == "" {
				sp.Folder = ""
			} else {
				folder, err := validateSpaceFolder(*folderFlag)
				if err != nil {
					return err
				}
				sp.Folder = folder
			}
		}
		if *adoptFolderPolicyFlag {
			if spacePolicyHasOverrides(sp) {
				return errors.New("cannot adopt fallback-folder policy: this Space ID already has policy overrides")
			}
			legacy, ok := reg.Spaces[canonicalPath(fallbackPath)]
			if !ok || !spacePolicyHasOverrides(legacy) {
				return errors.New("cannot adopt fallback-folder policy: no exact policy exists for the fallback folder")
			}
			folder := sp.Folder
			sp = legacy
			sp.Folder = folder
			sp.APIKeyModes = maps.Clone(sp.APIKeyModes)
			sp.APIPoolHerdrEnabled = maps.Clone(sp.APIPoolHerdrEnabled)
			sp.DormantAPIPoolHerdrEnabled = maps.Clone(sp.DormantAPIPoolHerdrEnabled)
			sp.APISeparateHerdrEnabled = maps.Clone(sp.APISeparateHerdrEnabled)
			sp.GlobalRouterModelOverrides = maps.Clone(sp.GlobalRouterModelOverrides)
		}
		if spaceID != "" {
			if !keepContextFolder {
				ws.SpaceKey, _ = effectiveSpaceFolder(reg, spaceID, requestFallback)
				if folderSet && strings.TrimSpace(*folderFlag) == "" {
					ws.SpaceKey = canonicalPath(requestFallback)
				} else if folderSet {
					ws.SpaceKey = sp.Folder
				}
			}
			ws.SpaceID = spaceID
		}
		if ws.SpaceKey == "" {
			ws.SpaceKey = canonicalPath(fallbackPath)
		}
		if strings.TrimSpace(*labelFlag) != "" {
			sp.Label = strings.TrimSpace(*labelFlag)
		}
		if *gpuAccessFlag != "" {
			v, err := normalizeTriStateBool(*gpuAccessFlag)
			if err != nil {
				return fmt.Errorf("invalid --gpu-access: %w", err)
			}
			sp.GPUAccess = nil
			if v != "inherit" {
				sp.GPUAccess = boolPtr(v == "true")
			}
		}
		if *stratFlag != "" {
			v, err := normalizeStrategy(*stratFlag, true)
			if err != nil {
				return err
			}
			sp.AccountStrategy = v
		}
		if *netFlag != "" {
			v, err := normalizeNetworkMode(*netFlag, true)
			if err != nil {
				return err
			}
			sp.NetworkMode = v
		}
		if *proxyFlag != "" {
			v, err := normalizeSandboxProxy(*proxyFlag, reg.Proxies, true)
			if err != nil {
				return err
			}
			sp.SandboxProxy = v
		}
		if *profileProxyFlag != "" {
			if sp.ProfileProxies == nil {
				sp.ProfileProxies = map[string]string{}
			}
			for _, pair := range splitCSV(*profileProxyFlag) {
				eq := strings.IndexByte(pair, '=')
				if eq <= 0 {
					return fmt.Errorf("invalid --profile-proxy %q (expected <harness/name>=<value>)", pair)
				}
				h, n, perr := parseProfileID(pair[:eq])
				if perr != nil {
					return perr
				}
				pid := h + "/" + n
				val, verr := normalizeSandboxProxy(pair[eq+1:], reg.Proxies, true)
				if verr != nil {
					return verr
				}
				if val == "inherit" {
					delete(sp.ProfileProxies, pid)
				} else {
					sp.ProfileProxies[pid] = val
				}
			}
		}
		if *keepFreeFlag != "" {
			v, err := normalizeTriStateBool(*keepFreeFlag)
			if err != nil {
				return fmt.Errorf("invalid --keep-free-model-accounts: %w", err)
			}
			sp.KeepFreeModelAccounts = v
		}
		if *jevAutoFlag != "" {
			v, err := normalizeTriStateBool(*jevAutoFlag)
			if err != nil {
				return fmt.Errorf("invalid --jev-auto-select: %w", err)
			}
			sp.JevAutoSelect = v
		}
		if *strictGlobalRouterFlag != "" {
			v, err := normalizeTriStateBool(*strictGlobalRouterFlag)
			if err != nil {
				return fmt.Errorf("invalid --strict-global-router: %w", err)
			}
			sp.StrictGlobalRouter = v
		}
		if *apiSharingFlag != "" {
			if err := reg.setSpaceAPIModelSharing(&sp, *apiSharingFlag); err != nil {
				return err
			}
		}
		accountByID := map[string]Account{}
		if strings.TrimSpace(*accountModelFlag) != "" || strings.TrimSpace(*resetAccountModelsFlag) != "" {
			for _, a := range reg.routingAccounts() {
				accountByID[a.ID] = a
			}
		}
		if strings.TrimSpace(*resetAccountModelsFlag) != "" {
			if sp.AccountModelOverrides == nil {
				sp.AccountModelOverrides = map[string]AccountModelPolicy{}
			}
			raw := strings.TrimSpace(*resetAccountModelsFlag)
			if strings.EqualFold(raw, "all") {
				sp.AccountModelOverrides = map[string]AccountModelPolicy{}
				sp.APIModelOverrides = nil
			} else {
				for _, aid := range splitCSV(raw) {
					provider := accountByID[aid].Provider
					if reg.sharesAPIModelsInSpace(sp, provider) {
						if sp.APIModelOverrides == nil {
							sp.APIModelOverrides = map[string]AccountModelPolicy{}
						}
						// An explicit empty shared override restores the global
						// list without losing dormant per-key selections.
						sp.APIModelOverrides[provider] = AccountModelPolicy{}
						ov := sp.AccountModelOverrides[aid]
						ov.DisabledEfforts, ov.EnabledEfforts = nil, nil
						if !accountModelPolicyEmpty(ov) {
							sp.AccountModelOverrides[aid] = ov
							continue
						}
					}
					delete(sp.AccountModelOverrides, aid)
				}
			}
		}
		if strings.TrimSpace(*accountModelFlag) != "" {
			if sp.AccountModelOverrides == nil {
				sp.AccountModelOverrides = map[string]AccountModelPolicy{}
			}
			for _, item := range splitCSV(*accountModelFlag) {
				eq := strings.LastIndexByte(item, '=')
				if eq <= 0 {
					return fmt.Errorf("invalid --account-model %q (expected <account-id>:<model-id>=<inherit|enabled|disabled>)", item)
				}
				lhs := strings.TrimSpace(item[:eq])
				val := strings.ToLower(strings.TrimSpace(item[eq+1:]))
				colon := strings.IndexByte(lhs, ':')
				if colon <= 0 || colon >= len(lhs)-1 {
					return fmt.Errorf("invalid --account-model %q (expected <account-id>:<model-id>=<inherit|enabled|disabled>)", item)
				}
				aid := strings.TrimSpace(lhs[:colon])
				mid := strings.TrimSpace(lhs[colon+1:])
				account, ok := accountByID[aid]
				if !ok {
					return fmt.Errorf("account %q not found", aid)
				}
				if provider, ok := reg.apiKeyProvider(account.Provider); ok && workerAPIModelID(provider, mid) == "" {
					return fmt.Errorf("model %q is not a %s model ID", mid, provider.Label)
				}
				if reg.sharesAPIModelsInSpace(sp, account.Provider) {
					ov, err := applySpaceModelOverride(reg.sharedSpaceAPIModelOverrides(sp, account.Provider), mid, val)
					if err != nil {
						return err
					}
					if sp.APIModelOverrides == nil {
						sp.APIModelOverrides = map[string]AccountModelPolicy{}
					}
					sp.APIModelOverrides[account.Provider] = ov
					continue
				}
				ov, err := applySpaceModelOverride(sp.AccountModelOverrides[aid], mid, val)
				if err != nil {
					return err
				}
				if accountModelPolicyEmpty(ov) {
					delete(sp.AccountModelOverrides, aid)
				} else {
					sp.AccountModelOverrides[aid] = ov
				}
			}
		}
		if strings.TrimSpace(*accountEffortFlag) != "" {
			if sp.AccountModelOverrides == nil {
				sp.AccountModelOverrides = map[string]AccountModelPolicy{}
			}
			accByID := make(map[string]Account, len(reg.Accounts))
			for _, a := range reg.routingAccounts() {
				accByID[a.ID] = a
			}
			for _, item := range splitCSV(*accountEffortFlag) {
				eq := strings.LastIndexByte(item, '=')
				if eq <= 0 {
					return fmt.Errorf("invalid --account-effort %q (expected <account-id>:<model-id>:<effort>=<inherit|enabled|disabled>)", item)
				}
				lhs := strings.TrimSpace(item[:eq])
				val := strings.ToLower(strings.TrimSpace(item[eq+1:]))
				c1 := strings.IndexByte(lhs, ':')
				c2 := strings.LastIndexByte(lhs, ':')
				if c1 <= 0 || c2 <= c1+1 || c2 >= len(lhs)-1 {
					return fmt.Errorf("invalid --account-effort %q (expected <account-id>:<model-id>:<effort>=<inherit|enabled|disabled>)", item)
				}
				aid := strings.TrimSpace(lhs[:c1])
				midLow := strings.ToLower(strings.TrimSpace(lhs[c1+1 : c2]))
				effLow := strings.ToLower(strings.TrimSpace(lhs[c2+1:]))
				acc, ok := accByID[aid]
				if !ok {
					return fmt.Errorf("account %q not found", aid)
				}
				ov := sp.AccountModelOverrides[aid]
				if ov.DisabledEfforts == nil {
					ov.DisabledEfforts = map[string][]string{}
				}
				if ov.EnabledEfforts == nil {
					ov.EnabledEfforts = map[string][]string{}
				}
				removeStr := func(list []string, target string) []string {
					out := make([]string, 0, len(list))
					for _, x := range list {
						if strings.ToLower(strings.TrimSpace(x)) != target {
							out = append(out, x)
						}
					}
					return out
				}
				globallyDisabled := false
				for gMod, gLvls := range acc.DisabledEfforts {
					if strings.ToLower(strings.TrimSpace(gMod)) == midLow {
						for _, gl := range gLvls {
							if strings.ToLower(strings.TrimSpace(gl)) == effLow {
								globallyDisabled = true
								break
							}
						}
					}
				}
				ov.DisabledEfforts[midLow] = removeStr(ov.DisabledEfforts[midLow], effLow)
				ov.EnabledEfforts[midLow] = removeStr(ov.EnabledEfforts[midLow], effLow)
				switch val {
				case "inherit", "default":
					// already removed from both
				case "disabled", "disable", "false", "0", "off":
					if !globallyDisabled {
						ov.DisabledEfforts[midLow] = append(ov.DisabledEfforts[midLow], effLow)
					}
				case "enabled", "enable", "true", "1", "on":
					if globallyDisabled {
						ov.EnabledEfforts[midLow] = append(ov.EnabledEfforts[midLow], effLow)
					}
				default:
					return fmt.Errorf("invalid --account-effort state %q (expected inherit, enabled, or disabled)", val)
				}
				ov = normalizeAccountModelPolicy(ov)
				if accountModelPolicyEmpty(ov) {
					delete(sp.AccountModelOverrides, aid)
				} else {
					sp.AccountModelOverrides[aid] = ov
				}
			}
		}
		if *resetGlobalRouterModelsFlag {
			sp.GlobalRouterModelOverrides = nil
		}
		if strings.TrimSpace(*globalRouterModelFlag) != "" {
			if sp.GlobalRouterModelOverrides == nil {
				sp.GlobalRouterModelOverrides = map[string]bool{}
			}
			grCfg, grErr := loadGlobalRouterConfig(p)
			if grErr != nil {
				return grErr
			}
			for _, item := range splitCSV(*globalRouterModelFlag) {
				eq := strings.LastIndexByte(item, '=')
				if eq <= 0 || eq >= len(item)-1 {
					return fmt.Errorf("invalid --global-router-model %q (expected <model-id>=<inherit|enabled|disabled>)", item)
				}
				mid := strings.TrimSpace(item[:eq])
				val := strings.ToLower(strings.TrimSpace(item[eq+1:]))
				if !globalRouterSlugPattern.MatchString(mid) {
					return fmt.Errorf("invalid Global Router model id %q", mid)
				}
				gModel, _, exists := findGlobalRouterModel(grCfg, mid)
				switch val {
				case "inherit", "default":
					delete(sp.GlobalRouterModelOverrides, mid)
				case "enabled", "enable", "true", "1", "on":
					if exists && gModel.Enabled {
						delete(sp.GlobalRouterModelOverrides, mid)
					} else {
						sp.GlobalRouterModelOverrides[mid] = true
					}
				case "disabled", "disable", "false", "0", "off":
					if exists && !gModel.Enabled {
						delete(sp.GlobalRouterModelOverrides, mid)
					} else {
						sp.GlobalRouterModelOverrides[mid] = false
					}
				default:
					return fmt.Errorf("invalid --global-router-model state %q (expected inherit, enabled, or disabled)", val)
				}
			}
			if len(sp.GlobalRouterModelOverrides) == 0 {
				sp.GlobalRouterModelOverrides = nil
			}
		}
		if *useDefProfStr != "" {
			v, err := strconv.ParseBool(*useDefProfStr)
			if err != nil {
				return fmt.Errorf("invalid --use-default-profiles: %w", err)
			}
			sp.UseDefaultProfiles = v
		}
		if allowedProfSet {
			raw := strings.TrimSpace(*allowedProfStr)
			if raw == "" || strings.EqualFold(raw, "none") || raw == "-" {
				sp.AllowedProfiles = []string{}
			} else {
				var list []string
				for _, item := range splitCSV(raw) {
					h, n, err := parseProfileID(item)
					if err != nil {
						return err
					}
					list = append(list, h+"/"+n)
				}
				sp.AllowedProfiles = list
			}
		}
		if *useDefAccStr != "" {
			v, err := strconv.ParseBool(*useDefAccStr)
			if err != nil {
				return fmt.Errorf("invalid --use-default-accounts: %w", err)
			}
			transitionSpaceAccountList(&sp, v)
		}
		if allowedAccSet {
			raw := strings.TrimSpace(*allowedAccStr)
			if raw == "" || strings.EqualFold(raw, "none") || raw == "-" {
				sp.AllowedAccounts = []string{}
			} else {
				sp.AllowedAccounts = splitCSV(raw)
			}
		}
		if apiPoolHerdrSet {
			if err := reg.setSpaceAPIPoolHerdr(&sp, *apiPoolHerdrFlag); err != nil {
				return err
			}
		}
		if apiKeyModeSet {
			if err := reg.setSpaceAPIKeyMode(&sp, *apiKeyModeFlag); err != nil {
				return err
			}
		}
		if apiSeparateHerdrSet {
			if err := reg.setSpaceAPISeparateHerdr(&sp, *apiSeparateHerdrFlag); err != nil {
				return err
			}
		}
		if extraROSet {
			raw := strings.TrimSpace(*extraROStr)
			if raw == "" || strings.EqualFold(raw, "none") || raw == "-" {
				sp.ExtraROPaths = []string{}
			} else {
				sp.ExtraROPaths = cleanPathList(splitCSV(raw))
			}
		}
		if extraRWSet {
			raw := strings.TrimSpace(*extraRWStr)
			if raw == "" || strings.EqualFold(raw, "none") || raw == "-" {
				sp.ExtraRWPaths = []string{}
			} else {
				sp.ExtraRWPaths = cleanPathList(splitCSV(raw))
			}
		}

		if spacePolicyHasOverrides(sp) || sp.Folder != "" {
			reg.Spaces[registryKey] = sp
		} else {
			delete(reg.Spaces, registryKey)
		}
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		profiles := listProfiles(p)
		resolved = resolveSpacePolicyEntry(reg, profiles, registryKey, ws.SpaceKey, spaceID, false)
		resolved.LegacyPolicyAvailable = spaceLegacyPolicyAvailable(reg, spaceID, fallbackPath)
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"workspace":     ws,
		"policy":        resolved,
		"global_router": spaceGlobalRouterPayload(p, ws),
		"spaces":        st.Spaces,
		"defaults":      st.Defaults,
		"accounts":      st.Accounts,
	})
}

func cmdSpaceReset(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool space reset <fallback-folder> [--space-id=<id>]")
	}
	fallbackPath := args[0]
	fs := flag.NewFlagSet("space reset", flag.ExitOnError)
	spaceIDFlag := fs.String("space-id", "", "Herdr Space ID; reset its ID-scoped policy")
	_ = fs.Parse(args[1:])
	spaceID, requestFallback, keepContextFolder := spaceCommandContext(p, fallbackPath, *spaceIDFlag)
	var resolved ResolvedSpacePolicy
	var st PoolStatus
	var ws WorkspaceResolution
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		registryKey := spacePolicyRegistryKey(spaceID, fallbackPath)
		folder := ""
		if sp, ok := reg.Spaces[registryKey]; ok {
			folder = sp.Folder
		}
		delete(reg.Spaces, registryKey)
		if folder != "" {
			reg.Spaces[registryKey] = SpacePolicy{Folder: folder}
		}
		spaceKey := canonicalPath(requestFallback)
		if !keepContextFolder {
			spaceKey, _ = effectiveSpaceFolder(reg, spaceID, requestFallback)
		}
		ws, err = resolveWorkspace(spaceKey, spaceKey)
		if err != nil {
			return err
		}
		ws.SpaceID = spaceID
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		profiles := listProfiles(p)
		resolved = resolveSpacePolicyEntry(reg, profiles, registryKey, ws.SpaceKey, spaceID, false)
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"workspace":     ws,
		"policy":        resolved,
		"global_router": spaceGlobalRouterPayload(p, ws),
		"spaces":        st.Spaces,
		"defaults":      st.Defaults,
		"accounts":      st.Accounts,
	})
}

func validateSpaceFolder(folder string) (string, error) {
	folder = strings.TrimSpace(folder)
	if folder == "" {
		return "", errors.New("--folder requires an absolute existing directory (use --folder= to clear the override)")
	}
	expanded := expandHomePath(folder)
	if !filepath.IsAbs(expanded) {
		return "", fmt.Errorf("invalid --folder %q: path must be absolute", folder)
	}
	canonical := canonicalPath(expanded)
	info, err := os.Stat(canonical)
	if err != nil {
		return "", fmt.Errorf("invalid --folder %q: target directory is unavailable: %w", folder, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("invalid --folder %q: target is not a directory", folder)
	}
	return canonical, nil
}
