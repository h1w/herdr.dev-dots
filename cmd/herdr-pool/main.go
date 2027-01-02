package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
)

// HarnessAccountProvider describes an account provider that runs through an
// existing harness but owns a separate vault credential and numbering.
type HarnessAccountProvider struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Prefix    string `json:"prefix"`
	InputKind string `json:"input_kind"`
}

type HarnessMeta struct {
	ID               string                   `json:"id"`
	Label            string                   `json:"label"`
	Prefix           string                   `json:"prefix"`
	InputKind        string                   `json:"input_kind"` // "code" | "callback_url" | "api_key" | "device_code"
	AccountProviders []HarnessAccountProvider `json:"account_providers,omitempty"`
}

func findHarness(id string) (HarnessMeta, int, bool) {
	spec, idx, ok := findHarnessSpec(id)
	if ok {
		return spec.Meta, idx, true
	}
	return HarnessMeta{}, 999, false
}

func harnessRank(id string) int {
	_, idx, ok := findHarnessSpec(id)
	if ok {
		return idx
	}
	return 999
}

type Account struct {
	QuotaProject    string              `json:"-"` // From the Google API key store only.
	ManualOnly      bool                `json:"-"`
	HerdrPaused     bool                `json:"-"`
	Pending         bool                `json:"pending,omitempty"`
	Provider        string              `json:"provider,omitempty"`
	ID              string              `json:"id"`
	Harness         string              `json:"harness"`
	AuthProvider    string              `json:"auth_provider,omitempty"`
	Number          int                 `json:"number"`
	Label           string              `json:"label"`
	ShowUsage       bool                `json:"show_usage"`
	AllowHerdr      bool                `json:"allow_herdr"`
	AllowJev        *bool               `json:"allow_jev,omitempty"`
	ProxyID         string              `json:"proxy_id,omitempty"`
	EnabledModels   []string            `json:"enabled_models"`
	DisabledModels  []string            `json:"disabled_models,omitempty"`
	DisabledEfforts map[string][]string `json:"disabled_efforts,omitempty"`
	CreatedAt       string              `json:"created_at"`
}

func (a Account) IsActive() bool {
	return !a.Pending && (a.ShowUsage || a.AllowHerdr)
}

const defaultStreamerImage = "localhost/usage-streamer:latest"

type Registry struct {
	paths               Paths                        `json:"-"`
	persisted           bool                         `json:"-"`
	OpenCodeAPIAccounts []Account                    `json:"-"`
	APIModelSelections  map[string]apiModelSelection `json:"-"`
	APIKeyProviders     map[string]apiKeyProvider    `json:"-"`
	APIKeyProviderOrder []string                     `json:"-"`
	Version             int                          `json:"version"`
	Image               string                       `json:"image"`
	BasePort            int                          `json:"base_port"`
	PollInterval        string                       `json:"poll_interval"`
	AgyBin              string                       `json:"agy_bin"`
	CodexBin            string                       `json:"codex_bin,omitempty"`
	ZcodeBin            string                       `json:"zcode_bin,omitempty"`
	OpencodeBin         string                       `json:"opencode_bin,omitempty"`
	KimiBin             string                       `json:"kimi_bin,omitempty"`
	Defaults            GlobalDefaults               `json:"defaults"`
	Proxies             []ProxyEntry                 `json:"proxies,omitempty"`
	Accounts            []Account                    `json:"accounts"`
	Spaces              map[string]SpacePolicy       `json:"spaces,omitempty"`
}

type SlotSpec struct {
	ID           string `json:"id"`
	Harness      string `json:"harness"`
	AuthProvider string `json:"auth_provider,omitempty"`
	Label        string `json:"label"`
	Home         string `json:"home"`
	ProxyURL     string `json:"proxy_url,omitempty"`
}

type ContainerPlan struct {
	Name              string
	Index             int
	Port              int
	Slots             []SlotSpec
	VaultMaps         map[string]string // containerPath -> hostVaultPath
	SlotsJSON         string
	NeedsHostLoopback bool
	SpecHash          string
}

type ContainerStatus struct {
	Name    string   `json:"name"`
	Index   int      `json:"index"`
	Port    int      `json:"port"`
	BaseURL string   `json:"base_url"`
	Running bool     `json:"running"`
	Slots   []string `json:"slots"`
}

type AccountStatus struct {
	// Mode support must also be identifiable when manual_only is omitted
	// for a pooled or disabled key during a cross-machine comparison.
	SupportsPoolModes bool `json:"supports_pool_modes,omitempty"`

	Pending         bool                     `json:"pending,omitempty"`
	Provider        string                   `json:"provider,omitempty"`
	ProviderLabel   string                   `json:"provider_label,omitempty"`
	ShareModels     *bool                    `json:"share_models,omitempty"`
	CatalogModels   []ModelInfoSnap          `json:"catalog_models,omitempty"`
	ID              string                   `json:"id"`
	Harness         string                   `json:"harness"`
	AuthProvider    string                   `json:"auth_provider,omitempty"`
	Number          int                      `json:"number"`
	Label           string                   `json:"label"`
	ShowUsage       bool                     `json:"show_usage"`
	AllowHerdr      bool                     `json:"allow_herdr"`
	AllowJev        *bool                    `json:"allow_jev,omitempty"`
	ManualOnly      bool                     `json:"manual_only,omitempty"`
	HerdrPaused     bool                     `json:"herdr_paused,omitempty"`
	Active          bool                     `json:"active"`
	VaultPath       string                   `json:"vault_path"`
	Container       string                   `json:"container,omitempty"`
	Port            int                      `json:"port,omitempty"`
	BaseURL         string                   `json:"base_url,omitempty"`
	UsageURL        string                   `json:"usage_url,omitempty"`
	ProxyID         string                   `json:"proxy_id,omitempty"`
	ProxyLabel      string                   `json:"proxy_label,omitempty"`
	ProxyHost       string                   `json:"proxy_host,omitempty"`
	ProxyStatus     string                   `json:"proxy_status,omitempty"`
	ProxyExitIP     string                   `json:"proxy_exit_ip,omitempty"`
	ProxyCountry    string                   `json:"proxy_country,omitempty"`
	ProxyPingMs     int                      `json:"proxy_ping_ms,omitempty"`
	EnabledModels   []string                 `json:"enabled_models"`
	DisabledModels  []string                 `json:"disabled_models,omitempty"`
	DisabledEfforts map[string][]string      `json:"disabled_efforts,omitempty"`
	ModelCooldowns  map[string]ModelCooldown `json:"model_cooldowns,omitempty"`
	QuotaUsage      []geminiquota.Report     `json:"quota_usage,omitempty"`
}

type PoolStatus struct {
	googleJEVUntil     map[string]time.Time
	SupportsModelCards bool                           `json:"supports_model_cards"`
	Harnesses          []HarnessMeta                  `json:"harnesses"`
	Defaults           GlobalDefaults                 `json:"defaults"`
	SystemTerminal     SystemTerminalInfo             `json:"system_terminal,omitempty"`
	Containers         []ContainerStatus              `json:"containers"`
	Accounts           []AccountStatus                `json:"accounts"`
	Proxies            []ProxyEntry                   `json:"proxies"`
	Profiles           []ProfileInfo                  `json:"profiles"`
	Orchestrators      []ProfileInfo                  `json:"orchestrators"`
	Spaces             map[string]ResolvedSpacePolicy `json:"spaces"`
	SpaceIDPolicies    bool                           `json:"space_id_policies"`
	ActiveLeases       []LeaseEntry                   `json:"active_leases"`
}

type Paths struct {
	ConfigDir            string
	RegistryFile         string
	LockFile             string
	HarnessesDir         string
	OrchestratorsDir     string
	OrchestratorSkillDir string
	SharedSkillsDir      string
	DataDir              string
	VaultsDir            string
	MCPDir               string
	LeasesDir            string
	SessionsDir          string
}

func resolvePaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, err
	}
	cfgDir := strings.TrimSpace(os.Getenv("HERDR_POOL_CONFIG_DIR"))
	if cfgDir == "" {
		cfgDir = filepath.Join(home, ".config", "herdr-pool")
	}
	dataDir := strings.TrimSpace(os.Getenv("HERDR_POOL_DATA_DIR"))
	if dataDir == "" {
		dataDir = filepath.Join(home, ".local", "share", "herdr-pool")
	}
	p := Paths{
		ConfigDir:            cfgDir,
		RegistryFile:         filepath.Join(cfgDir, "accounts.json"),
		LockFile:             filepath.Join(cfgDir, ".lock"),
		HarnessesDir:         filepath.Join(cfgDir, "harnesses"),
		OrchestratorsDir:     filepath.Join(cfgDir, "orchestrators"),
		OrchestratorSkillDir: filepath.Join(cfgDir, "orchestrator-skill"),
		SharedSkillsDir:      filepath.Join(cfgDir, "shared-skills"),
		DataDir:              dataDir,
		VaultsDir:            filepath.Join(dataDir, "vaults"),
		MCPDir:               filepath.Join(dataDir, "mcp"),
		LeasesDir:            filepath.Join(dataDir, "leases"),
		SessionsDir:          filepath.Join(dataDir, "sessions"),
	}
	for _, d := range []string{p.ConfigDir, p.HarnessesDir, p.OrchestratorsDir, p.SharedSkillsDir, p.VaultsDir, p.MCPDir, p.LeasesDir, p.SessionsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return Paths{}, err
		}
	}
	return p, nil
}

func (p Paths) VaultPath(accountID string) string {
	return filepath.Join(p.VaultsDir, accountID)
}

func (p Paths) withLock(fn func() error) error {
	f, err := os.OpenFile(p.LockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open lock: %w", err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("acquire lock: %w", err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

func defaultRegistry() Registry {
	home, _ := os.UserHomeDir()
	agyBin := filepath.Join(home, ".local", "bin", "agy")
	if resolved, err := exec.LookPath("agy"); err == nil && resolved != "" {
		agyBin = resolved
	}
	codexBin := ""
	if resolved, err := exec.LookPath("codex"); err == nil && resolved != "" {
		codexBin = resolved
	}
	zcodeBin := ""
	if resolved, err := exec.LookPath("zcode"); err == nil && resolved != "" {
		zcodeBin = resolved
	}
	opencodeBin := ""
	if resolved, err := exec.LookPath("opencode"); err == nil && resolved != "" {
		opencodeBin = resolved
	}
	kimiBin := ""
	if resolved, err := exec.LookPath("kimi"); err == nil && resolved != "" {
		kimiBin = resolved
	}
	return Registry{
		Version:      2,
		Image:        defaultStreamerImage,
		BasePort:     18701,
		PollInterval: "10s",
		AgyBin:       agyBin,
		CodexBin:     codexBin,
		ZcodeBin:     zcodeBin,
		OpencodeBin:  opencodeBin,
		KimiBin:      kimiBin,
		Defaults:     defaultGlobalDefaults(),
		Proxies:      []ProxyEntry{},
		Accounts:     []Account{},
		Spaces:       map[string]SpacePolicy{},
	}
}

func loadRegistry(p Paths) (Registry, error) {
	reg := defaultRegistry()
	reg.paths = p
	reg.APIKeyProviders = map[string]apiKeyProvider{
		openRouterKeys.ID: openRouterKeys, googleStudioKeys.ID: googleStudioKeys,
	}
	reg.APIKeyProviderOrder = []string{openRouterKeys.ID, googleStudioKeys.ID}
	registered, err := hindroute.Providers(p.ConfigDir)
	if err != nil {
		// Registered adapters are optional. A stale or malformed manifest must
		// not stop the built-in Pool runtime from loading.
		registered = nil
	}
	for _, pr := range registered {
		provider := registeredAPIKeyProviderFrom(pr)
		reg.APIKeyProviders[provider.ID] = provider
		reg.APIKeyProviderOrder = append(reg.APIKeyProviderOrder, provider.ID)
	}
	for _, provider := range opencodeAPIKeyProviders {
		if cfg, err := loadAPIKeyConfig(p, provider, ""); err == nil {
			reg.setOpenCodeAPIAccounts(provider, cfg)
		}
	}
	for _, pr := range registered {
		provider := reg.APIKeyProviders[pr.ID]
		cfg, err := loadAPIKeyConfig(p, provider, "")
		if err != nil {
			continue
		}
		reg.setOpenCodeAPIAccounts(provider, cfg)
	}
	raw, err := os.ReadFile(p.RegistryFile)
	if errors.Is(err, os.ErrNotExist) {
		return reg, nil
	}
	if err != nil {
		return reg, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return reg, nil
	}
	if err := json.Unmarshal(trimmed, &reg); err != nil {
		return reg, fmt.Errorf("parse %s: %w", p.RegistryFile, err)
	}
	reg.persisted = true
	if reg.Version < 2 {
		reg.Version = 2
	}
	if reg.Image == "" {
		reg.Image = defaultStreamerImage
	}
	if reg.BasePort == 0 {
		reg.BasePort = 18701
	}
	if reg.PollInterval == "" {
		reg.PollInterval = "10s"
	}
	if reg.AgyBin == "" {
		reg.AgyBin = defaultRegistry().AgyBin
	}
	if reg.CodexBin == "" {
		reg.CodexBin = defaultRegistry().CodexBin
	}
	if reg.ZcodeBin == "" {
		reg.ZcodeBin = defaultRegistry().ZcodeBin
	}
	if reg.OpencodeBin == "" {
		reg.OpencodeBin = defaultRegistry().OpencodeBin
	}
	if reg.KimiBin == "" {
		reg.KimiBin = defaultRegistry().KimiBin
	}
	if reg.Proxies == nil {
		reg.Proxies = []ProxyEntry{}
	}
	if reg.Accounts == nil {
		reg.Accounts = []Account{}
	}
	if reg.Spaces == nil {
		reg.Spaces = map[string]SpacePolicy{}
	}
	reg.Defaults = normalizeGlobalDefaults(reg.Defaults, reg.Proxies)
	for i := range reg.Accounts {
		reg.Accounts[i].EnabledModels = cleanModelIDList(reg.Accounts[i].EnabledModels)
		reg.Accounts[i].DisabledModels = nil
	}
	sortAccounts(reg.Accounts)
	return reg, nil
}

func saveRegistry(p Paths, reg Registry) error {
	sortAccounts(reg.Accounts)
	b, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := p.RegistryFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p.RegistryFile)
}

func sortAccounts(accs []Account) {
	sort.Slice(accs, func(i, j int) bool {
		ri, rj := harnessRank(accs[i].Harness), harnessRank(accs[j].Harness)
		if ri != rj {
			return ri < rj
		}
		if accs[i].Harness != accs[j].Harness {
			return accs[i].Harness < accs[j].Harness
		}
		// Keep plain harness accounts ahead of auth-provider accounts sharing
		// the same harness so adding one never reshuffles existing slots.
		if accs[i].AuthProvider != accs[j].AuthProvider {
			return accs[i].AuthProvider < accs[j].AuthProvider
		}
		if accs[i].Number != accs[j].Number {
			return accs[i].Number < accs[j].Number
		}
		return accs[i].ID < accs[j].ID
	})
}

func nextAccountNumber(accs []Account, kind string) int {
	used := map[int]bool{}
	for _, a := range accs {
		if accountKind(a) == kind {
			used[a.Number] = true
		}
	}
	for n := 1; ; n++ {
		if !used[n] {
			return n
		}
	}
}

func computePlans(p Paths, reg Registry, imageID string) ([]ContainerPlan, map[string]ContainerPlan) {
	sorted := append([]Account(nil), reg.Accounts...)
	sortAccounts(sorted)

	activeByHarness := map[string][]Account{}
	var harnessKeys []string
	seenH := map[string]bool{}
	for _, a := range sorted {
		if !a.IsActive() {
			continue
		}
		activeByHarness[a.Harness] = append(activeByHarness[a.Harness], a)
		if !seenH[a.Harness] {
			seenH[a.Harness] = true
			harnessKeys = append(harnessKeys, a.Harness)
		}
	}
	sort.Slice(harnessKeys, func(i, j int) bool {
		ri, rj := harnessRank(harnessKeys[i]), harnessRank(harnessKeys[j])
		if ri != rj {
			return ri < rj
		}
		return harnessKeys[i] < harnessKeys[j]
	})

	maxContainers := 0
	for _, list := range activeByHarness {
		if len(list) > maxContainers {
			maxContainers = len(list)
		}
	}

	plans := make([]ContainerPlan, 0, maxContainers)
	byAccount := make(map[string]ContainerPlan)

	proxyByID := make(map[string]ProxyEntry, len(reg.Proxies))
	for _, pr := range reg.Proxies {
		proxyByID[pr.ID] = pr
	}

	for i := 1; i <= maxContainers; i++ {
		name := fmt.Sprintf("usage-streamer-%d", i)
		port := reg.BasePort + i - 1
		var slots []SlotSpec
		vaultMaps := map[string]string{}
		needsHostLoopback := false

		for _, h := range harnessKeys {
			list := activeByHarness[h]
			if len(list) < i {
				continue
			}
			acc := list[i-1]
			containerHome := "/vaults/" + acc.Harness
			proxyURL := ""
			if acc.ProxyID != "" {
				if pr, ok := proxyByID[acc.ProxyID]; ok {
					var isLoopback bool
					proxyURL, isLoopback = containerProxyURL(pr.URL)
					if isLoopback {
						needsHostLoopback = true
					}
				}
			}
			slots = append(slots, SlotSpec{
				ID:           acc.ID,
				Harness:      acc.Harness,
				AuthProvider: acc.AuthProvider,
				Label:        acc.Label,
				Home:         containerHome,
				ProxyURL:     proxyURL,
			})
			vaultMaps[containerHome] = p.VaultPath(acc.ID)
		}

		slotsBytes, _ := json.Marshal(slots)
		hashInput := fmt.Sprintf("img=%s|id=%s|port=%d|poll=%s|agy=%s|loopback=%t|label=disable|slots=%s|vaults=%v",
			reg.Image, imageID, port, reg.PollInterval, reg.AgyBin, needsHostLoopback, string(slotsBytes), vaultMaps)
		sum := sha256.Sum256([]byte(hashInput))

		plan := ContainerPlan{
			Name:              name,
			Index:             i,
			Port:              port,
			Slots:             slots,
			VaultMaps:         vaultMaps,
			SlotsJSON:         string(slotsBytes),
			NeedsHostLoopback: needsHostLoopback,
			SpecHash:          hex.EncodeToString(sum[:12]),
		}
		plans = append(plans, plan)
		for _, s := range slots {
			byAccount[s.ID] = plan
		}
	}

	return plans, byAccount
}

func buildStatus(p Paths, reg Registry, plans []ContainerPlan, byAccount map[string]ContainerPlan) (PoolStatus, error) {
	existing, _ := listManagedContainers()
	return assemblePoolStatus(p, reg, plans, byAccount, existing), nil
}

func assemblePoolStatus(p Paths, reg Registry, plans []ContainerPlan, byAccount map[string]ContainerPlan, existing map[string]podmanPSItem) PoolStatus {
	containers := make([]ContainerStatus, 0, len(plans))
	for _, pl := range plans {
		slotIDs := make([]string, 0, len(pl.Slots))
		for _, s := range pl.Slots {
			slotIDs = append(slotIDs, s.ID)
		}
		cur, ok := existing[pl.Name]
		containers = append(containers, ContainerStatus{
			Name:    pl.Name,
			Index:   pl.Index,
			Port:    pl.Port,
			BaseURL: fmt.Sprintf("http://127.0.0.1:%d", pl.Port),
			Running: ok && strings.EqualFold(cur.State, "running"),
			Slots:   slotIDs,
		})
	}

	proxyByID := make(map[string]ProxyEntry, len(reg.Proxies))
	for _, pr := range reg.Proxies {
		proxyByID[pr.ID] = pr
	}

	sorted := reg.routingAccounts()
	sortAccounts(sorted)
	var keys []geminiquota.Key
	var hasCompatibleKeys bool
	for _, a := range sorted {
		if a.Provider == googleStudioKeys.ID {
			keys = append(keys, geminiquota.Key{ID: a.ID, Project: a.QuotaProject})
		} else if _, ok := reg.apiKeyProvider(a.Provider); ok {
			hasCompatibleKeys = true
		}
	}
	var compatible apipool.Snapshot
	var compatibleErr error
	if hasCompatibleKeys || len(keys) > 0 {
		compatible, compatibleErr = (apipool.Store{DataDir: p.DataDir}).Load()
	}
	var quotas geminiquota.Snapshot
	var quotaErr error
	if len(keys) > 0 {
		quotas, quotaErr = (geminiquota.Store{DataDir: p.DataDir}).Load()
	}
	now := time.Now()
	usage := quotas.ByAccount(keys, now)
	apiCatalogs := map[string][]ModelInfoSnap{}
	accounts := make([]AccountStatus, 0, len(sorted))
	for _, a := range sorted {
		as := AccountStatus{
			Pending:         a.Pending,
			Provider:        a.Provider,
			ID:              a.ID,
			Harness:         a.Harness,
			AuthProvider:    a.AuthProvider,
			Number:          a.Number,
			Label:           a.Label,
			ShowUsage:       a.ShowUsage,
			AllowHerdr:      a.AllowHerdr,
			AllowJev:        jevStatusValue(a),
			ManualOnly:      a.ManualOnly,
			HerdrPaused:     a.HerdrPaused,
			Active:          a.IsActive(),
			VaultPath:       p.VaultPath(a.ID),
			EnabledModels:   cleanModelIDList(a.EnabledModels),
			DisabledEfforts: cleanEffortMap(a.DisabledEfforts),
		}
		if provider, ok := reg.apiKeyProvider(a.Provider); ok {
			as.VaultPath = "" // Raw key stays in the API-key store, not an OAuth vault.
			as.SupportsPoolModes = true
			as.ProviderLabel = provider.Label
			as.ShareModels = boolPtr(reg.sharesAPIModels(provider.ID))
			if *as.ShareModels {
				as.EnabledModels = reg.sharedAPIModels(provider.ID)
			}
			if _, loaded := apiCatalogs[provider.ID]; !loaded {
				apiCatalogs[provider.ID] = opencodeAPIModelCatalog(p, provider)
			}
			as.CatalogModels = apiCatalogs[provider.ID]
			if provider.ID == googleStudioKeys.ID {
				as.ModelCooldowns = googleModelCooldowns(quotas, compatible, errors.Join(quotaErr, compatibleErr), a, as.CatalogModels, now)
				as.QuotaUsage = usage[a.ID]
			} else {
				as.ModelCooldowns = compatibleModelCooldowns(compatible, compatibleErr, provider, a.ID, as.CatalogModels, now)
			}
		}
		if a.ProxyID != "" {
			if pr, ok := proxyByID[a.ProxyID]; ok {
				as.ProxyID = pr.ID
				as.ProxyLabel = pr.Label
				as.ProxyHost = fmt.Sprintf("%s:%d", pr.Host, pr.Port)
				as.ProxyStatus = pr.Status
				as.ProxyExitIP = pr.ExitIP
				as.ProxyCountry = pr.Country
				as.ProxyPingMs = pr.PingMs
			}
		}
		if pl, ok := byAccount[a.ID]; ok {
			as.Container = pl.Name
			as.Port = pl.Port
			as.BaseURL = fmt.Sprintf("http://127.0.0.1:%d", pl.Port)
			as.UsageURL = fmt.Sprintf("http://127.0.0.1:%d/usage?account=%s", pl.Port, a.ID)
		}
		accounts = append(accounts, as)
	}

	proxies := make([]ProxyEntry, len(reg.Proxies))
	copy(proxies, reg.Proxies)

	profiles := listProfiles(p)
	if profiles == nil {
		profiles = []ProfileInfo{}
	}
	orchestrators := listOrchestrators(p)
	if orchestrators == nil {
		orchestrators = []ProfileInfo{}
	}
	resolvedSpaces := make(map[string]ResolvedSpacePolicy, len(reg.Spaces))
	for k, sp := range reg.Spaces {
		if spaceID, ok := parseSpaceIDPolicyKey(k); ok {
			resolvedSpaces[k] = resolveSpacePolicyEntry(reg, profiles, k, canonicalPath(sp.Folder), spaceID, false)
		} else {
			resolvedSpaces[k] = resolveSpacePolicy(reg, profiles, k)
		}
	}
	activeLeases := pruneAndListLeases(p)

	return PoolStatus{
		googleJEVUntil:     quotas.RoutingPauses(now),
		SupportsModelCards: true,
		Harnesses:          harnessMetasForStatus(),
		Defaults:           sanitizeGlobalDefaultsForPublic(normalizeGlobalDefaults(reg.Defaults, reg.Proxies)),
		SystemTerminal:     detectSystemTerminalInfo(),
		Containers:         containers,
		Accounts:           accounts,
		Proxies:            proxies,
		Profiles:           profiles,
		Orchestrators:      orchestrators,
		Spaces:             resolvedSpaces,
		SpaceIDPolicies:    true,
		ActiveLeases:       activeLeases,
	}
}

func computeCurrentStatus(p Paths, reg Registry) (PoolStatus, error) {
	// Status uses ports, slots and live state, never the spec hash.
	plans, byAccount := computePlans(p, reg, "")
	return buildStatus(p, reg, plans, byAccount)
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "herdr-pool: "+format+"\n", args...)
	os.Exit(1)
}

func cmdStatus(p Paths, args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	doReconcile := fs.Bool("reconcile", false, "reconcile containers before reporting status")
	_ = fs.Parse(args)

	if *doReconcile {
		var st PoolStatus
		err := p.withLock(func() error {
			reg, err := loadRegistry(p)
			if err != nil {
				return err
			}
			st, err = reconcilePool(p, reg, reconcileOptions{repairRunning: true})
			return err
		})
		if err != nil {
			fatal("%v", err)
		}
		printJSON(st)
		return
	}

	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdReconcile(p Paths, args []string) {
	fs := flag.NewFlagSet("reconcile", flag.ExitOnError)
	target := fs.String("container", "", "only reconcile the configured streamer with this name")
	_ = fs.Parse(args)
	if fs.NArg() != 0 {
		fatal("usage: herdr-pool reconcile [--container NAME]")
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "container" && strings.TrimSpace(*target) == "" {
			fatal("--container requires a configured usage-streamer name")
		}
	})
	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		st, err = reconcilePool(p, reg, reconcileOptions{repairRunning: true, target: *target})
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdAdd(p Paths, args []string) {
	harnessArg := ""
	flagArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		harnessArg = strings.ToLower(strings.TrimSpace(args[0]))
		flagArgs = args[1:]
	}

	fs := flag.NewFlagSet("add", flag.ExitOnError)
	labelFlag := fs.String("label", "", "custom account label")
	showUsage := fs.Bool("show-usage", true, "show account in Herdr usage footer")
	allowHerdr := fs.Bool("allow-herdr", true, "allow Herdr orchestrator to use account")
	noReconcile := fs.Bool("no-reconcile", false, "skip reconciling containers")
	_ = fs.Parse(flagArgs)

	if harnessArg == "" && fs.NArg() > 0 {
		harnessArg = strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	}
	if harnessArg == "" {
		fatal("usage: herdr-pool add <%s> [--label NAME] [--show-usage=true] [--allow-herdr=true]", accountKindPipe())
	}
	meta, harness, authProvider, ok := resolveAccountTarget(harnessArg)
	if !ok {
		fatal("unsupported account %q (harnesses: %s; account providers: %s)", harnessArg, supportedHarnessIDs(), commandCodeAuthProvider)
	}

	var added AccountStatus
	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		num := nextAccountNumber(reg.Accounts, meta.ID)
		id := fmt.Sprintf("%s-%d", meta.ID, num)
		label := strings.TrimSpace(*labelFlag)
		if label == "" {
			label = fmt.Sprintf("%s %d", meta.Prefix, num)
		}
		acc := Account{
			EnabledModels: []string{},
			ID:            id,
			Harness:       harness,
			AuthProvider:  authProvider,
			Number:        num,
			Label:         label,
			ShowUsage:     *showUsage,
			AllowHerdr:    *allowHerdr,
			CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		}
		if err := os.MkdirAll(p.VaultPath(id), 0o700); err != nil {
			return err
		}
		reg.Accounts = append(reg.Accounts, acc)
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		if *noReconcile {
			st, err = computeCurrentStatus(p, reg)
		} else {
			st, err = reconcile(p, reg)
		}
		if err != nil {
			return err
		}
		for _, a := range st.Accounts {
			if a.ID == id {
				added = a
				break
			}
		}
		return nil
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"added":      added,
		"harnesses":  st.Harnesses,
		"containers": st.Containers,
		"accounts":   st.Accounts,
		"proxies":    st.Proxies,
	})
}

func cmdRemove(p Paths, args []string) {
	fs := flag.NewFlagSet("remove", flag.ExitOnError)
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fatal("usage: herdr-pool remove <account-id>")
	}
	targetID := strings.TrimSpace(fs.Arg(0))

	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		found := false
		next := make([]Account, 0, len(reg.Accounts))
		for _, a := range reg.Accounts {
			if a.ID == targetID {
				found = true
				continue
			}
			next = append(next, a)
		}
		if !found {
			return fmt.Errorf("account %q not found", targetID)
		}
		reg.Accounts = next
		// Clean up space policy references to the deleted account
		for k, sp := range reg.Spaces {
			var kept []string
			for _, aid := range sp.AllowedAccounts {
				if aid != targetID {
					kept = append(kept, aid)
				}
			}
			sp.AllowedAccounts = kept
			if sp.AccountModelOverrides != nil {
				delete(sp.AccountModelOverrides, targetID)
			}
			reg.Spaces[k] = sp
		}
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		// Reconcile containers first so no container holds the vault mount open
		st, err = reconcile(p, reg)
		if err != nil {
			return err
		}
		// Permanently wipe OAuth vault directory
		vault := p.VaultPath(targetID)
		if strings.HasPrefix(vault, p.VaultsDir+string(os.PathSeparator)) {
			if rmErr := os.RemoveAll(vault); rmErr != nil {
				return fmt.Errorf("remove vault %s: %w", vault, rmErr)
			}
		}
		return nil
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdSet(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool set <account-id> [--show-usage=true|false] [--allow-herdr=true|false] [--allow-jev=true|false] [--label=NAME] [--proxy=<proxy-id|none>] [--disable-model=<id,...>] [--enable-model=<id,...>] [--enabled-models=<csv>]")
	}
	targetID := strings.TrimSpace(args[0])
	fs := flag.NewFlagSet("set", flag.ExitOnError)
	showUsageStr := fs.String("show-usage", "", "true or false")
	allowHerdrStr := fs.String("allow-herdr", "", "true or false")
	allowJevStr := fs.String("allow-jev", "", "true or false")
	labelStr := fs.String("label", "", "new label")
	proxyStr := fs.String("proxy", "", "proxy ID from pool, or none/direct to clear")
	disableModelStr := fs.String("disable-model", "", "comma-separated model IDs to disable globally on this account")
	enableModelStr := fs.String("enable-model", "", "comma-separated model IDs to re-enable globally on this account")
	enabledModelsStr := fs.String("enabled-models", "", "replace the account model allowlist (comma-separated; empty disables all)")
	disableEffortStr := fs.String("disable-effort", "", "comma-separated <model-id>:<effort> pairs to disable globally on this account")
	enableEffortStr := fs.String("enable-effort", "", "comma-separated <model-id>:<effort> pairs to re-enable globally on this account")
	resetEffortsStr := fs.String("reset-model-efforts", "", "model ID whose disabled efforts to clear (or 'all')")
	_ = fs.Parse(args[1:])

	enabledModelsSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "enabled-models" {
			enabledModelsSet = true
		}
	})

	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		var account *Account
		for i := range reg.Accounts {
			if reg.Accounts[i].ID == targetID {
				account = &reg.Accounts[i]
				break
			}
		}
		var keyCfg APIKeyConfig
		var keyProvider apiKeyProvider
		var apiKey *APIKeyEntry
		if account == nil {
			var keyIndex int
			var found bool
			keyProvider, keyCfg, keyIndex, found, err = findAPIKeyAccount(p, reg, targetID)
			if err != nil {
				return err
			}
			if found {
				apiKey = &keyCfg.Keys[keyIndex]
				acc := opencodeAPIAccount(keyProvider, *apiKey)
				account = &acc
			}
		}
		if account == nil {
			return fmt.Errorf("account %q not found", targetID)
		}
		before := *account
		if apiKey != nil && *showUsageStr != "" {
			return fmt.Errorf("%s keys do not use a usage-streamer container", keyProvider.Label)
		}
		if *showUsageStr != "" {
			v, err := strconv.ParseBool(*showUsageStr)
			if err != nil {
				return fmt.Errorf("invalid --show-usage: %w", err)
			}
			account.ShowUsage = v
		}
		if *allowHerdrStr != "" {
			v, err := strconv.ParseBool(*allowHerdrStr)
			if err != nil {
				return fmt.Errorf("invalid --allow-herdr: %w", err)
			}
			if apiKey == nil {
				account.AllowHerdr = v
			} else {
				mode := apiKey.configuredPoolMode()
				if !v && mode == "pool" {
					transitionAPIKeyMode(apiKey, "off", keyCfg.poolHerdrEnabled(), nil)
				} else if v && mode == "pool" {
					if !apiKey.AllowHerdr && !keyCfg.poolHerdrEnabled() {
						return errors.New("Pool key remains paused by api-keys <provider> pool-herdr")
					}
					transitionAPIKeyMode(apiKey, "pool", keyCfg.poolHerdrEnabled(), nil)
				} else if mode == "separate" {
					transitionAPIKeyMode(apiKey, "separate", keyCfg.poolHerdrEnabled(), boolPtr(v))
				} else if v && mode == "off" && apiKey.ManualOnly && apiKey.PoolMode == "" {
					transitionAPIKeyMode(apiKey, "separate", keyCfg.poolHerdrEnabled(), boolPtr(true))
				} else if v && mode == "off" {
					transitionAPIKeyMode(apiKey, "pool", keyCfg.poolHerdrEnabled(), nil)
				}
				account.AllowHerdr = apiKey.AllowHerdr
			}
		}
		if *allowJevStr != "" {
			v, err := strconv.ParseBool(*allowJevStr)
			if err != nil {
				return fmt.Errorf("invalid --allow-jev: %w", err)
			}
			if !isRouterOpencodeAccount(*account) {
				return errors.New("--allow-jev is only supported for native OpenCode accounts")
			}
			account.AllowJev = boolPtr(v)
		}
		if strings.TrimSpace(*labelStr) != "" {
			account.Label = strings.TrimSpace(*labelStr)
		}
		if *proxyStr != "" {
			pv := strings.TrimSpace(*proxyStr)
			lower := strings.ToLower(pv)
			if lower == "none" || lower == "direct" || lower == "-" {
				account.ProxyID = ""
			} else {
				if _, _, ok := findProxyByID(reg.Proxies, pv); !ok {
					return fmt.Errorf("proxy %q not found in pool", pv)
				}
				account.ProxyID = pv
			}
		}
		models := account.EnabledModels
		editsModels := enabledModelsSet || strings.TrimSpace(*enableModelStr) != "" || strings.TrimSpace(*disableModelStr) != ""
		if apiKey != nil && editsModels && reg.sharesAPIModels(keyProvider.ID) {
			models = reg.sharedAPIModels(keyProvider.ID)
		}
		if enabledModelsSet {
			models = splitCSV(*enabledModelsStr)
		}
		if strings.TrimSpace(*enableModelStr) != "" {
			models = append(models, splitCSV(*enableModelStr)...)
		}
		if strings.TrimSpace(*disableModelStr) != "" {
			remove := make(map[string]bool)
			for _, m := range splitCSV(*disableModelStr) {
				remove[strings.ToLower(strings.TrimSpace(m))] = true
			}
			kept := make([]string, 0, len(models))
			for _, m := range models {
				if !remove[strings.ToLower(strings.TrimSpace(m))] {
					kept = append(kept, m)
				}
			}
			models = kept
		}
		account.EnabledModels = cleanModelIDList(models)
		if strings.TrimSpace(*resetEffortsStr) != "" {
			raw := strings.TrimSpace(*resetEffortsStr)
			if strings.EqualFold(raw, "all") {
				account.DisabledEfforts = nil
			} else if account.DisabledEfforts != nil {
				for _, m := range splitCSV(raw) {
					delete(account.DisabledEfforts, strings.ToLower(strings.TrimSpace(m)))
				}
			}
		}
		if strings.TrimSpace(*disableEffortStr) != "" {
			if account.DisabledEfforts == nil {
				account.DisabledEfforts = map[string][]string{}
			}
			for _, pair := range splitCSV(*disableEffortStr) {
				colon := strings.LastIndexByte(pair, ':')
				if colon <= 0 || colon >= len(pair)-1 {
					return fmt.Errorf("invalid --disable-effort %q (expected <model-id>:<effort>)", pair)
				}
				mk := strings.ToLower(strings.TrimSpace(pair[:colon]))
				eff := strings.ToLower(strings.TrimSpace(pair[colon+1:]))
				account.DisabledEfforts[mk] = append(account.DisabledEfforts[mk], eff)
			}
		}
		if strings.TrimSpace(*enableEffortStr) != "" && account.DisabledEfforts != nil {
			for _, pair := range splitCSV(*enableEffortStr) {
				colon := strings.LastIndexByte(pair, ':')
				if colon <= 0 || colon >= len(pair)-1 {
					return fmt.Errorf("invalid --enable-effort %q (expected <model-id>:<effort>)", pair)
				}
				mk := strings.ToLower(strings.TrimSpace(pair[:colon]))
				eff := strings.ToLower(strings.TrimSpace(pair[colon+1:]))
				cur := account.DisabledEfforts[mk]
				var kept []string
				for _, x := range cur {
					if strings.ToLower(strings.TrimSpace(x)) != eff {
						kept = append(kept, x)
					}
				}
				if len(kept) == 0 {
					delete(account.DisabledEfforts, mk)
				} else {
					account.DisabledEfforts[mk] = kept
				}
			}
		}
		account.DisabledEfforts = cleanEffortMap(account.DisabledEfforts)
		if apiKey != nil {
			if editsModels {
				for _, model := range account.EnabledModels {
					if workerAPIModelID(keyProvider, model) == "" {
						return fmt.Errorf("model %q is not a %s model ID", model, keyProvider.Label)
					}
				}
				if reg.sharesAPIModels(keyProvider.ID) {
					keyCfg.SharedModels = &account.EnabledModels
				} else {
					apiKey.EnabledModels = account.EnabledModels
				}
			}
			apiKey.AllowHerdr, apiKey.Label, apiKey.ProxyID = account.AllowHerdr, account.Label, account.ProxyID
			apiKey.DisabledEfforts = account.DisabledEfforts
			if err := saveAPIKeyConfig(p, keyProvider, keyCfg); err != nil {
				return err
			}
			reg.setOpenCodeAPIAccounts(keyProvider, keyCfg)
			st, err = computeCurrentStatus(p, reg)
			return err
		}
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		// ShowUsage and AllowHerdr share the same running slot. Changing
		// either switch only affects Podman if the slot appears or disappears.
		if before.IsActive() != account.IsActive() ||
			(account.IsActive() && (account.Label != before.Label || account.ProxyID != before.ProxyID)) {
			st, err = reconcile(p, reg)
		} else {
			st, err = computeCurrentStatus(p, reg)
		}
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func copyDirRecursive(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			_ = os.Remove(target)
			return os.Symlink(link, target)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}

func cmdMigrateVolume(p Paths, args []string) {
	fs := flag.NewFlagSet("migrate-volume", flag.ExitOnError)
	labelFlag := fs.String("label", "", "account label")
	_ = fs.Parse(args)
	if fs.NArg() < 2 {
		fatal("usage: herdr-pool migrate-volume <podman-volume-name> <%s> [--label NAME]", supportedHarnessPipe())
	}
	volName := strings.TrimSpace(fs.Arg(0))
	harnessArg := strings.ToLower(strings.TrimSpace(fs.Arg(1)))
	meta, _, ok := findHarness(harnessArg)
	if !ok {
		fatal("unsupported harness %q", harnessArg)
	}

	mountOut, err := exec.Command("podman", "volume", "inspect", "--format", "{{.Mountpoint}}", volName).Output()
	if err != nil {
		fatal("inspect volume %q: %v", volName, err)
	}
	srcDir := strings.TrimSpace(string(mountOut))
	if srcDir == "" {
		fatal("empty mountpoint for volume %q", volName)
	}

	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		num := nextAccountNumber(reg.Accounts, meta.ID)
		id := fmt.Sprintf("%s-%d", meta.ID, num)
		label := strings.TrimSpace(*labelFlag)
		if label == "" {
			label = fmt.Sprintf("%s %d", meta.Prefix, num)
		}
		dst := p.VaultPath(id)
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return err
		}
		if err := copyDirRecursive(srcDir, dst); err != nil {
			return fmt.Errorf("copy volume data: %w", err)
		}
		reg.Accounts = append(reg.Accounts, Account{
			EnabledModels: []string{},
			ID:            id,
			Harness:       meta.ID,
			Number:        num,
			Label:         label,
			ShowUsage:     true,
			AllowHerdr:    true,
			CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		})
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		st, err = reconcile(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func expandHomePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" {
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

func readOAuthPayload(filePath string, useStdin bool, deleteSource bool) ([]byte, error) {
	filePath = strings.TrimSpace(filePath)
	if filePath != "" {
		resolved := expandHomePath(filePath)
		if deleteSource {
			defer func() { _ = os.Remove(resolved) }()
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("read oauth file: %w", err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%s is a directory, expected an OAuth file", resolved)
		}
		if info.Size() > 2*1024*1024 {
			return nil, errors.New("oauth file is larger than 2 MiB")
		}
		return os.ReadFile(resolved)
	}
	if useStdin {
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, 2*1024*1024+1))
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		if len(raw) > 2*1024*1024 {
			return nil, errors.New("oauth stdin payload is larger than 2 MiB")
		}
		return raw, nil
	}
	return nil, errors.New("specify --file <path> or --stdin")
}

func extractEmailFromJWT(jwt string) string {
	parts := strings.Split(strings.TrimSpace(jwt), ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Email string `json:"email"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return strings.TrimSpace(claims.Email)
}

func normalizeAndValidateOAuth(harness string, raw []byte) ([]byte, string, error) {
	spec, _, ok := findHarnessSpec(harness)
	if !ok || spec.NormalizeOAuth == nil {
		return nil, "", fmt.Errorf("OAuth import is not implemented for harness %q", harness)
	}
	return spec.NormalizeOAuth(raw)
}

func writeVaultOAuth(vaultPath, harness string, data []byte) error {
	spec, _, ok := findHarnessSpec(harness)
	if !ok || spec.VaultAuthRelPath == "" {
		return fmt.Errorf("unsupported harness %q", harness)
	}
	dst := filepath.Join(vaultPath, spec.VaultAuthRelPath)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fmt.Errorf("mkdir oauth dir: %w", err)
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write oauth temp: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save oauth file: %w", err)
	}
	if harness == "agy" {
		var obj map[string]any
		if json.Unmarshal(data, &obj) == nil {
			if unified, ok := obj["unified"].(bool); ok && unified {
				unifiedDst := filepath.Join(filepath.Dir(dst), "antigravity-oauth-token-unified")
				if uErr := os.WriteFile(unifiedDst+".tmp", data, 0o600); uErr == nil {
					_ = os.Chmod(unifiedDst+".tmp", 0o600)
					_ = os.Rename(unifiedDst+".tmp", unifiedDst)
				}
				sessDst := filepath.Join(filepath.Dir(dst), "antigravity-oauth-token-unified-session")
				_ = os.WriteFile(sessDst, nil, 0o600)
			}
		}
	}
	return nil
}

func triggerAccountRefresh(usageURL string) {
	if usageURL == "" {
		return
	}
	sep := "?"
	if strings.Contains(usageURL, "?") {
		sep = "&"
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Get(usageURL + sep + "refresh=1")
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}

func cmdImport(p Paths, args []string) {
	harnessArg := ""
	flagArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		harnessArg = strings.ToLower(strings.TrimSpace(args[0]))
		flagArgs = args[1:]
	}

	fs := flag.NewFlagSet("import", flag.ExitOnError)
	fileFlag := fs.String("file", "", "path to prepared OAuth JSON file")
	stdinFlag := fs.Bool("stdin", false, "read OAuth JSON from stdin")
	deleteSource := fs.Bool("delete-source", false, "delete source --file after reading")
	labelFlag := fs.String("label", "", "custom account label")
	showUsage := fs.Bool("show-usage", true, "show account in Herdr usage footer")
	allowHerdr := fs.Bool("allow-herdr", true, "allow Herdr orchestrator to use account")
	_ = fs.Parse(flagArgs)

	if harnessArg == "" && fs.NArg() > 0 {
		harnessArg = strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	}
	if harnessArg == "" {
		fatal("usage: herdr-pool import <%s> (--file <path> | --stdin) [--label NAME]", accountKindPipe())
	}
	meta, harness, authProvider, ok := resolveAccountTarget(harnessArg)
	if !ok {
		fatal("unsupported account %q (harnesses: %s; account providers: %s)", harnessArg, supportedHarnessIDs(), commandCodeAuthProvider)
	}

	raw, err := readOAuthPayload(*fileFlag, *stdinFlag, *deleteSource)
	if err != nil {
		fatal("%v", err)
	}
	normalized, email, err := normalizeAccountAuth(harness, authProvider, raw)
	if err != nil {
		fatal("%v", err)
	}

	var added AccountStatus
	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		num := nextAccountNumber(reg.Accounts, meta.ID)
		id := fmt.Sprintf("%s-%d", meta.ID, num)
		label := strings.TrimSpace(*labelFlag)
		if label == "" {
			label = fmt.Sprintf("%s %d", meta.Prefix, num)
		}
		vault := p.VaultPath(id)
		if err := os.MkdirAll(vault, 0o700); err != nil {
			return err
		}
		if err := writeAccountVaultAuth(vault, harness, authProvider, normalized); err != nil {
			// A conflicting provider can leave existing credentials here.
			// Only clean up an empty directory on failure.
			_ = os.Remove(vault)
			return err
		}
		reg.Accounts = append(reg.Accounts, Account{
			EnabledModels: []string{},
			ID:            id,
			Harness:       harness,
			AuthProvider:  authProvider,
			Number:        num,
			Label:         label,
			ShowUsage:     *showUsage,
			AllowHerdr:    *allowHerdr,
			CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		})
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		st, err = reconcile(p, reg)
		if err != nil {
			return err
		}
		for _, a := range st.Accounts {
			if a.ID == id {
				added = a
				break
			}
		}
		return nil
	})
	if err != nil {
		fatal("%v", err)
	}
	if added.UsageURL != "" {
		triggerAccountRefresh(added.UsageURL)
	}
	printJSON(map[string]any{
		"added":      added,
		"email":      email,
		"harnesses":  st.Harnesses,
		"containers": st.Containers,
		"accounts":   st.Accounts,
		"proxies":    st.Proxies,
	})
}

func cmdSetAuth(p Paths, args []string) {
	targetID := ""
	flagArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		targetID = strings.TrimSpace(args[0])
		flagArgs = args[1:]
	}

	fs := flag.NewFlagSet("set-auth", flag.ExitOnError)
	fileFlag := fs.String("file", "", "path to prepared OAuth JSON file")
	stdinFlag := fs.Bool("stdin", false, "read OAuth JSON from stdin")
	deleteSource := fs.Bool("delete-source", false, "delete source --file after reading")
	_ = fs.Parse(flagArgs)

	if targetID == "" && fs.NArg() > 0 {
		targetID = strings.TrimSpace(fs.Arg(0))
	}
	if targetID == "" {
		fatal("usage: herdr-pool set-auth <account-id> (--file <path> | --stdin)")
	}

	raw, err := readOAuthPayload(*fileFlag, *stdinFlag, *deleteSource)
	if err != nil {
		fatal("%v", err)
	}

	var updated AccountStatus
	var email string
	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		idx := -1
		for i, a := range reg.Accounts {
			if a.ID == targetID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("account %q not found", targetID)
		}
		acc := reg.Accounts[idx]
		wasPending := acc.Pending
		reg.Accounts[idx].Pending = false
		normalized, em, err := normalizeAccountAuth(acc.Harness, acc.AuthProvider, raw)
		if err != nil {
			return err
		}
		email = em
		vault := p.VaultPath(acc.ID)
		if err := os.MkdirAll(vault, 0o700); err != nil {
			return err
		}
		if err := writeAccountVaultAuth(vault, acc.Harness, acc.AuthProvider, normalized); err != nil {
			return err
		}
		if wasPending {
			if err := saveRegistry(p, reg); err != nil {
				return err
			}
		}
		st, err = reconcile(p, reg)
		if err != nil {
			return err
		}
		for _, a := range st.Accounts {
			if a.ID == acc.ID {
				updated = a
				break
			}
		}
		return nil
	})
	if err != nil {
		fatal("%v", err)
	}
	if updated.UsageURL != "" {
		triggerAccountRefresh(updated.UsageURL)
	}
	printJSON(map[string]any{
		"account":    updated,
		"email":      email,
		"harnesses":  st.Harnesses,
		"containers": st.Containers,
		"accounts":   st.Accounts,
		"proxies":    st.Proxies,
	})
}

func usage() {
	hList := supportedHarnessPipe()
	fmt.Fprintf(os.Stderr, `herdr-pool - dynamic usage-streamer, account vault & sandbox orchestrator

Usage:
  herdr-pool status [--reconcile]
  herdr-pool reconcile [--container NAME]
  herdr-pool add <%s> [--label NAME] [--show-usage=true] [--allow-herdr=true]
  herdr-pool sync-account <source> ...
  herdr-pool import <%s> (--file <path> | --stdin) [--label NAME] [--show-usage=true] [--allow-herdr=true]
  herdr-pool set-auth <account-id> (--file <path> | --stdin)
  herdr-pool remove <account-id>
  herdr-pool set <account-id> [--show-usage=true|false] [--allow-herdr=true|false] [--allow-jev=true|false] [--label=NAME] [--proxy=<proxy-id|none>]
  herdr-pool proxy <list|add|edit|remove|check> ...
  herdr-pool api-keys providers
  herdr-pool api-keys add-provider --label=<name> --base-url=<url> [--file=<path>|--stdin]
  herdr-pool api-keys set-provider <provider-id> [--label=<name>] [--base-url=<url>]
  herdr-pool api-keys remove-provider <provider-id>
  herdr-pool api-keys google-ai-studio quotas [--import-sessions]
  herdr-pool api-keys google-ai-studio add --stdin [--pool-mode=pool|separate|off] [--quota-project=<alias>]
  herdr-pool api-keys google-ai-studio set <key-id> [--pool-mode=pool|separate|off] [--quota-project=<alias>]
  herdr-pool api-keys <provider> set-all --pool-mode=pool|separate|off
  herdr-pool api-keys <provider> pool-herdr --enabled=true|false
  herdr-pool api-keys <provider> set <key-id> --separate-herdr=true|false
  herdr-pool api-keys <provider> <list|add|set|remove|override|reveal|share-models> ...
  herdr-pool sync-api-keys <list|export|import> ...
  herdr-pool profile <list|add|set|remove|path> ...
  herdr-pool orchestrator <list|set|inspect|mcp|skill|path|reset-prompt> ...
  herdr-pool browser <open URL [--new-tab]|show|tabs|tab N|close-tab [N]|snapshot|click|type|screenshot|close|help> ...  (local orchestrators)
  herdr-pool config <get|set> ...
  herdr-pool open-terminal [--cwd DIR] [--title TITLE] [--terminal TERM] [-- argv...]
  herdr-pool space <list|get|set|reset> ...
  herdr-pool space set <fallback-folder> [--space-id=<id>] [--api-key-mode=<key-id>=pool|separate|off|inherit]
      [--api-pool-herdr=<provider>=true|false|inherit] [--api-separate-herdr=<key-id>=true|false|inherit]
  herdr-pool available [--cwd <path>] [--space <path>] [--space-id <id>] [--harness <%s>] [--full]
  herdr-pool select --task "..." [--cwd <path>] [--space <path>] [--space-id <id>] [--exclude-account id1,id2]
  herdr-pool jev <status|models>
  herdr-pool jev test [--cards]
  herdr-pool jev priority --scope=<router|cards> [--refresh]
  herdr-pool jev set-priority --scope=<router|cards> --revision=N --entries-json=ARRAY
  herdr-pool jev cards [status|refresh [--due] [--background]]
  herdr-pool jev cards show --harness H --model ID [--account ACCOUNT] [--space PATH] [--space-id ID]
  herdr-pool jev cards fill --harness H --model ID --version VERSION --values JSON [--effort LEVEL] [--account ACCOUNT] [--space PATH] [--space-id ID]
  herdr-pool jev cards aliases
  herdr-pool jev cards set-key <benchlm|aa> (--file PATH | --stdin)
  herdr-pool jev cards clear-key <benchlm|aa>
  herdr-pool router models
  herdr-pool router set-models --revision=N --entries-json=<array>
  herdr-pool global-router status [--space <path>] [--space-id <id>]
  herdr-pool global-router set-strict --enabled=true|false [--revision=N]
  herdr-pool global-router toggle --id=<id> --enabled=true|false [--revision=N]
  herdr-pool global-router save --revision=N [--file=<path>|--config-json=<json>]
  herdr-pool global-router seed [--apply]
  herdr-pool global-router remove --id=<id> [--revision=N]
  herdr-pool hindsight <bank|ensure> [--cwd <path>] [--space <path>] [--url <base-url>]
  herdr-pool hindsight bind --bank-id <project-bank-id> [--cwd <path>]
  herdr-pool pick <%s> [--cwd <path>] [--space <path>] [--exclude-account id1,id2]
  herdr-pool run --orchestrator <%s> [--account auto|<id>] [--cwd <path>] [--space <path>] [--space-id <id>] [--resume] [--task "..."]
  herdr-pool run --auto --account auto --autonomous --space <path> --space-id <id> --cwd <path> --task "..."  (JEV)
  herdr-pool run (--profile <%s>/<name> | --role <name>) [--model <id>] [--effort <level>] [--account auto|<id>] [--cwd <path>] [--space <path>] [--space-id <id>] [--task "..."]  (manual)
  herdr-pool run --profile <harness/name> --edit-profile [--cwd <path>]
  herdr-pool run --resume --session-id <run-id> [--space <path>] [--space-id <id>] [--exclude-account <id>] [--no-prompt | --task "..."]
  herdr-pool run (--auto | --profile <harness/name> --model <id>) --handoff-from <run-id> [--space <path>] [--space-id <id>] [--task "..."]
  herdr-pool history --space <path> [--space-id <id>] [--unassigned] [--harness <name>] [--profile <harness/name>] [--limit N] [--offset N] [--session-id <run-id>]
  herdr-pool sessions [--active]
  herdr-pool sessions --sidebar <terminals-json> | --activity <launch-json> | --artifact <link-json>
  herdr-pool dedupe-cache [--apply]
  herdr-pool gc [--max-age 14d] [--keep-meta] [--apply] [--json]
  herdr-pool handoff <run-id> [--format json|markdown]
  herdr-pool sync-templates
  herdr-pool migrate-volume <podman-volume> <%s> [--label NAME]
`, accountKindPipe(), accountKindPipe(), hList, hList, hList, hList, hList)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	p, err := resolvePaths()
	if err != nil {
		fatal("%v", err)
	}
	switch os.Args[1] {
	case "status":
		cmdStatus(p, os.Args[2:])
	case "reconcile":
		cmdReconcile(p, os.Args[2:])
	case "add":
		cmdAdd(p, os.Args[2:])
	case "sync-account":
		cmdSyncAccount(p, os.Args[2:])
	case "sync-api-keys":
		cmdSyncAPIKeys(p, os.Args[2:])
	case "import":
		cmdImport(p, os.Args[2:])
	case "set-auth":
		cmdSetAuth(p, os.Args[2:])
	case "remove", "rm", "delete":
		cmdRemove(p, os.Args[2:])
	case "set":
		cmdSet(p, os.Args[2:])
	case "proxy":
		cmdProxy(p, os.Args[2:])
	case "api-keys":
		cmdAPIKeys(p, os.Args[2:])
	case "router":
		cmdRouter(p, os.Args[2:])
	case "global-router":
		cmdGlobalRouter(p, os.Args[2:])
	case "profile", "profiles":
		cmdProfile(p, os.Args[2:])
	case "orchestrator", "orchestrators":
		cmdOrchestrator(p, os.Args[2:])
	case "browser":
		cmdBrowser(p, os.Args[2:])
	case "config":
		cmdConfig(p, os.Args[2:])
	case "open-terminal":
		cmdOpenTerminal(p, os.Args[2:])
	case "space", "spaces":
		cmdSpace(p, os.Args[2:])
	case "available":
		cmdAvailable(p, os.Args[2:])
	case "select":
		cmdSelect(p, os.Args[2:])
	case "jev":
		cmdJev(p, os.Args[2:])
	case "hindsight":
		cmdHindsight(p, os.Args[2:])
	case "pick":
		cmdPick(p, os.Args[2:])
	case "run":
		cmdRun(p, os.Args[2:])
	case "history":
		cmdWorkerHistory(p, os.Args[2:], workerWorktreeStatus)
	case "sessions":
		cmdSessions(p, os.Args[2:])
	case "dedupe-cache":
		cmdDedupeCache(p, os.Args[2:])
	case "gc":
		cmdGC(p, os.Args[2:])
	case "handoff":
		cmdHandoff(p, os.Args[2:])
	case "sync-templates":
		cmdSyncTemplates(p, os.Args[2:])
	case "migrate-volume":
		cmdMigrateVolume(p, os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if cardInputsChanged(os.Args[1:]) {
		// Background maintenance cannot turn a committed setting into a failure.
		_ = startCardRefresh(p, false)
	}
}
