package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
)

type GlobalDefaults struct {
	AccountStrategy       string   `json:"account_strategy"`
	NetworkMode           string   `json:"network_mode"`
	SandboxProxy          string   `json:"sandbox_proxy"`
	MinQuotaPct           int      `json:"min_quota_pct"`
	KeepFreeModelAccounts *bool    `json:"keep_free_model_accounts"`
	ExtraROPaths          []string `json:"extra_ro_paths,omitempty"`
	ExtraRWPaths          []string `json:"extra_rw_paths,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

type SpacePolicy struct {
	Label                 string            `json:"label,omitempty"`
	AccountStrategy       string            `json:"account_strategy,omitempty"`         // "inherit" | "smallest_first" | "largest_first"
	NetworkMode           string            `json:"network_mode,omitempty"`             // "inherit" | "host" | "isolated" | "offline"
	SandboxProxy          string            `json:"sandbox_proxy,omitempty"`            // legacy space-wide override: "inherit" | "same_as_account" | "direct" | "<proxy-id>"
	ProfileProxies        map[string]string `json:"profile_proxies,omitempty"`          // per-profile override: profileID -> "same_as_account" | "direct" | "<proxy-id>"
	KeepFreeModelAccounts string            `json:"keep_free_model_accounts,omitempty"` // "inherit" | "true" | "false"
	UseDefaultProfiles    bool              `json:"use_default_profiles"`               // true => all globally enabled profiles
	AllowedProfiles       []string          `json:"allowed_profiles,omitempty"`         // used when UseDefaultProfiles == false
	UseDefaultAccounts    bool              `json:"use_default_accounts"`               // true => all allow_herdr accounts
	AllowedAccounts       []string          `json:"allowed_accounts,omitempty"`         // used when UseDefaultAccounts == false
	ExtraROPaths          []string          `json:"extra_ro_paths,omitempty"`
	ExtraRWPaths          []string          `json:"extra_rw_paths,omitempty"`
}

type WorkspaceResolution struct {
	SpaceKey     string `json:"space_key"`
	MainRepo     string `json:"main_repo,omitempty"`
	RepoName     string `json:"repo_name,omitempty"`
	WorktreesDir string `json:"worktrees_dir,omitempty"`
	Cwd          string `json:"cwd"`
	IsGit        bool   `json:"is_git"`
	IsWorktree   bool   `json:"is_worktree"`
}

type ResolvedSpacePolicy struct {
	SpaceKey                string            `json:"space_key"`
	InheritedFrom           string            `json:"inherited_from,omitempty"`
	Label                   string            `json:"label"`
	HasOverrides            bool              `json:"has_overrides"`
	AccountStrategy         string            `json:"account_strategy"`
	NetworkMode             string            `json:"network_mode"`
	SandboxProxy            string            `json:"sandbox_proxy"`
	EffectiveProfileProxies map[string]string `json:"effective_profile_proxies"`
	MinQuotaPct             int               `json:"min_quota_pct"`
	KeepFreeModelAccounts   bool              `json:"keep_free_model_accounts"`
	UseDefaultProfiles      bool              `json:"use_default_profiles"`
	AllowedProfiles         []string          `json:"allowed_profiles"`
	UseDefaultAccounts      bool              `json:"use_default_accounts"`
	AllowedAccounts         []string          `json:"allowed_accounts"`
	ExtraROPaths            []string          `json:"extra_ro_paths"`
	ExtraRWPaths            []string          `json:"extra_rw_paths"`
	RawPolicy               SpacePolicy       `json:"raw_policy"`
}

func defaultGlobalDefaults() GlobalDefaults {
	return GlobalDefaults{
		AccountStrategy:       StrategySmallestFirst,
		NetworkMode:           NetModeHost,
		SandboxProxy:          SandboxProxySameAsAccount,
		MinQuotaPct:           2,
		KeepFreeModelAccounts: boolPtr(true),
		ExtraROPaths:          []string{},
		ExtraRWPaths:          []string{},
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
		UseDefaultProfiles:    true,
		AllowedProfiles:       []string{},
		UseDefaultAccounts:    true,
		AllowedAccounts:       []string{},
		ExtraROPaths:          []string{},
		ExtraRWPaths:          []string{},
	}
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
	out.ExtraROPaths = cleanPathList(d.ExtraROPaths)
	out.ExtraRWPaths = cleanPathList(d.ExtraRWPaths)
	return out
}

func spacePolicyHasOverrides(sp SpacePolicy) bool {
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
	if len(sp.ProfileProxies) > 0 {
		return true
	}
	if !sp.UseDefaultProfiles || !sp.UseDefaultAccounts {
		return true
	}
	if len(sp.ExtraROPaths) > 0 || len(sp.ExtraRWPaths) > 0 {
		return true
	}
	return false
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
		SpaceKey: probeDir,
		Cwd:      cwd,
	}

	// Probe git common dir to locate canonical main repo (even if probeDir is a linked worktree)
	out, err := exec.Command("git", "-C", probeDir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err == nil {
		common := filepath.Clean(strings.TrimSpace(string(out)))
		if common != "" {
			mainRepo := common
			if strings.HasSuffix(mainRepo, string(os.PathSeparator)+".git") {
				mainRepo = filepath.Dir(mainRepo)
			}
			mainRepo = canonicalPath(mainRepo)

			repoName := filepath.Base(mainRepo)
			if repoName == ".bare" {
				repoName = filepath.Base(filepath.Dir(mainRepo))
			}

			topOut, topErr := exec.Command("git", "-C", cwd, "rev-parse", "--show-toplevel").Output()
			topDir := cwd
			if topErr == nil && strings.TrimSpace(string(topOut)) != "" {
				topDir = canonicalPath(strings.TrimSpace(string(topOut)))
			}

			res.IsGit = true
			res.MainRepo = mainRepo
			res.RepoName = repoName
			res.SpaceKey = mainRepo
			res.IsWorktree = topDir != mainRepo
			res.WorktreesDir = filepath.Join(herdrWorktreesBaseDir(), repoName)
		}
	}

	return res, nil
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
	defs := normalizeGlobalDefaults(reg.Defaults, reg.Proxies)

	sp, exists := reg.Spaces[spaceKey]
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
		if sp.Label == "" {
			sp.Label = filepath.Base(spaceKey)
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

	accountExists := map[string]bool{}
	for _, a := range reg.Accounts {
		accountExists[a.ID] = true
	}
	var allowedAccounts []string
	if sp.UseDefaultAccounts {
		for _, a := range reg.Accounts {
			if a.AllowHerdr {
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

	return ResolvedSpacePolicy{
		SpaceKey:                spaceKey,
		InheritedFrom:           inheritedFrom,
		Label:                   sp.Label,
		HasOverrides:            exists && spacePolicyHasOverrides(sp),
		AccountStrategy:         effStrategy,
		NetworkMode:             effNet,
		SandboxProxy:            effProxy,
		EffectiveProfileProxies: effProfileProxies,
		MinQuotaPct:             defs.MinQuotaPct,
		KeepFreeModelAccounts:   effKeepFree,
		UseDefaultProfiles:      sp.UseDefaultProfiles,
		AllowedProfiles:         allowedProfiles,
		UseDefaultAccounts:      sp.UseDefaultAccounts,
		AllowedAccounts:         allowedAccounts,
		ExtraROPaths:            extraRO,
		ExtraRWPaths:            extraRW,
		RawPolicy:               sp,
	}
}

func cmdConfig(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool config <get|set> ...")
	}
	switch args[0] {
	case "get":
		reg, err := loadRegistry(p)
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{
			"defaults": normalizeGlobalDefaults(reg.Defaults, reg.Proxies),
		})
	case "set":
		cmdConfigSet(p, args[1:])
	default:
		fatal("unknown config subcommand %q (expected: get, set)", args[0])
	}
}

func cmdConfigSet(p Paths, args []string) {
	fs := flag.NewFlagSet("config set", flag.ExitOnError)
	stratFlag := fs.String("account-strategy", "", "smallest_first or largest_first")
	netFlag := fs.String("network-mode", "", "host, isolated, or offline")
	proxyFlag := fs.String("sandbox-proxy", "", "same_as_account, direct, or <proxy-id>")
	minQuotaFlag := fs.Int("min-quota-pct", -1, "minimum quota percent threshold (0..100)")
	keepFreeFlag := fs.String("keep-free-model-accounts", "", "keep exhausted accounts that still offer free models (true or false)")
	extraROFlag := fs.String("extra-ro", "", "comma-separated extra read-only host paths (or 'none' to clear)")
	extraRWFlag := fs.String("extra-rw", "", "comma-separated extra read-write host paths (or 'none' to clear)")
	_ = fs.Parse(args)

	extraROSet := false
	extraRWSet := false
	minQuotaSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "extra-ro" {
			extraROSet = true
		}
		if f.Name == "extra-rw" {
			extraRWSet = true
		}
		if f.Name == "min-quota-pct" {
			minQuotaSet = true
		}
	})

	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		defs := normalizeGlobalDefaults(reg.Defaults, reg.Proxies)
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
		fatal("usage: herdr-pool space <list|get|set|reset> ...")
	}
	switch args[0] {
	case "list", "ls":
		cmdSpaceList(p)
	case "get":
		cmdSpaceGet(p, args[1:])
	case "set":
		cmdSpaceSet(p, args[1:])
	case "reset", "remove", "rm":
		cmdSpaceReset(p, args[1:])
	default:
		fatal("unknown space subcommand %q (expected: list, get, set, reset)", args[0])
	}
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
		out = append(out, resolveSpacePolicyExact(reg, profiles, k))
	}
	printJSON(map[string]any{
		"defaults": normalizeGlobalDefaults(reg.Defaults, reg.Proxies),
		"spaces":   out,
	})
}

func cmdSpaceGet(p Paths, args []string) {
	targetPath := ""
	if len(args) > 0 {
		targetPath = args[0]
	}
	ws, err := resolveWorkspace(targetPath, targetPath)
	if err != nil {
		fatal("%v", err)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	profiles := listProfiles(p)
	resolved := resolveSpacePolicyExact(reg, profiles, ws.SpaceKey)
	st, err := computeCurrentStatus(p, reg)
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
	})
}

func cmdSpaceSet(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool space set <folder-path> [--account-strategy=...] [--network-mode=...] [--sandbox-proxy=...] [--keep-free-model-accounts=inherit|true|false] [--use-default-profiles=true|false] [--allowed-profiles=...] [--use-default-accounts=true|false] [--allowed-accounts=...]")
	}
	ws, err := resolveWorkspace(args[0], args[0])
	if err != nil {
		fatal("%v", err)
	}

	fs := flag.NewFlagSet("space set", flag.ExitOnError)
	labelFlag := fs.String("label", "", "display label for space")
	stratFlag := fs.String("account-strategy", "", "inherit, smallest_first, or largest_first")
	netFlag := fs.String("network-mode", "", "inherit, host, isolated, or offline")
	proxyFlag := fs.String("sandbox-proxy", "", "inherit, same_as_account, direct, or <proxy-id>")
	profileProxyFlag := fs.String("profile-proxy", "", "per-profile proxy override: <harness/name>=<inherit|same_as_account|direct|proxy-id>")
	keepFreeFlag := fs.String("keep-free-model-accounts", "", "inherit, true, or false")
	useDefProfStr := fs.String("use-default-profiles", "", "true or false")
	allowedProfStr := fs.String("allowed-profiles", "", "comma-separated profile IDs (or 'none')")
	useDefAccStr := fs.String("use-default-accounts", "", "true or false")
	allowedAccStr := fs.String("allowed-accounts", "", "comma-separated account IDs (or 'none')")
	extraROStr := fs.String("extra-ro", "", "comma-separated extra read-only host paths (or 'none')")
	extraRWStr := fs.String("extra-rw", "", "comma-separated extra read-write host paths (or 'none')")
	_ = fs.Parse(args[1:])

	allowedProfSet := false
	allowedAccSet := false
	extraROSet := false
	extraRWSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "allowed-profiles":
			allowedProfSet = true
		case "allowed-accounts":
			allowedAccSet = true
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
		sp, exists := reg.Spaces[ws.SpaceKey]
		if !exists {
			sp = defaultSpacePolicy(filepath.Base(ws.SpaceKey))
		}
		if strings.TrimSpace(*labelFlag) != "" {
			sp.Label = strings.TrimSpace(*labelFlag)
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
			sp.UseDefaultAccounts = v
		}
		if allowedAccSet {
			raw := strings.TrimSpace(*allowedAccStr)
			if raw == "" || strings.EqualFold(raw, "none") || raw == "-" {
				sp.AllowedAccounts = []string{}
			} else {
				sp.AllowedAccounts = splitCSV(raw)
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

		if spacePolicyHasOverrides(sp) {
			reg.Spaces[ws.SpaceKey] = sp
		} else {
			delete(reg.Spaces, ws.SpaceKey)
		}
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		profiles := listProfiles(p)
		resolved = resolveSpacePolicyExact(reg, profiles, ws.SpaceKey)
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"workspace": ws,
		"policy":    resolved,
		"spaces":    st.Spaces,
		"defaults":  st.Defaults,
	})
}

func cmdSpaceReset(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool space reset <folder-path>")
	}
	ws, err := resolveWorkspace(args[0], args[0])
	if err != nil {
		fatal("%v", err)
	}
	var resolved ResolvedSpacePolicy
	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		delete(reg.Spaces, ws.SpaceKey)
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		profiles := listProfiles(p)
		resolved = resolveSpacePolicyExact(reg, profiles, ws.SpaceKey)
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"workspace": ws,
		"policy":    resolved,
		"spaces":    st.Spaces,
		"defaults":  st.Defaults,
	})
}
