package main

import (
	"encoding/json"
	"flag"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type QuotaBucketSnap struct {
	Window           string `json:"window"`
	RemainingPercent int    `json:"remaining_percent"`
	ResetTime        string `json:"reset_time,omitempty"`
}

type QuotaGroupSnap struct {
	FiveHour *QuotaBucketSnap `json:"five_hour,omitempty"`
	Weekly   *QuotaBucketSnap `json:"weekly,omitempty"`
	Monthly  *QuotaBucketSnap `json:"monthly,omitempty"`
}

type ModelInfoSnap struct {
	ID               string   `json:"id"`
	Name             string   `json:"name,omitempty"`
	Group            string   `json:"group,omitempty"`
	IsFree           *bool    `json:"is_free,omitempty"`
	InputPricePer1M  *float64 `json:"input_price_per_1m,omitempty"`
	OutputPricePer1M *float64 `json:"output_price_per_1m,omitempty"`
	ContextWindow    int64    `json:"context_window,omitempty"`
}

type AccountQuotaLimitsSnap struct {
	Primary    *QuotaGroupSnap `json:"primary,omitempty"`
	Gemini     *QuotaGroupSnap `json:"gemini,omitempty"`
	ThirdParty *QuotaGroupSnap `json:"third_party,omitempty"`
}

type AccountQuotaSnap struct {
	AccountID string                 `json:"account_id"`
	Harness   string                 `json:"harness"`
	Status    string                 `json:"status"`
	Error     string                 `json:"error,omitempty"`
	Email     string                 `json:"email,omitempty"`
	PlanType  string                 `json:"plan_type,omitempty"`
	Limits    AccountQuotaLimitsSnap `json:"limits"`
	Models    []ModelInfoSnap        `json:"models,omitempty"`
}

type RankedAccount struct {
	AccountID       string   `json:"account_id"`
	Label           string   `json:"label"`
	Harness         string   `json:"harness"`
	ProfileID       string   `json:"profile,omitempty"`
	ResolvedModel   string   `json:"model,omitempty"`
	QuotaPool       string   `json:"quota_pool,omitempty"`
	VaultPath       string   `json:"vault_path"`
	Email           string   `json:"email,omitempty"`
	PlanType        string   `json:"plan_type,omitempty"`
	TierRank        int      `json:"tier_rank,omitempty"`
	FiveHourPct     int      `json:"five_hour_pct"`
	WeeklyPct       int      `json:"weekly_pct"`
	MonthlyPct      int      `json:"monthly_pct"`
	MinPct          int      `json:"min_pct"`
	ActiveLeases    int      `json:"active_leases"`
	ResetTime       string   `json:"reset_time,omitempty"`
	ProxyID         string   `json:"proxy_id,omitempty"`
	ProxyURL        string   `json:"proxy_url,omitempty"`
	FreeModelsOnly  bool     `json:"free_models_only,omitempty"`
	FreeModels      []string `json:"free_models,omitempty"`
	AvailableModels []string `json:"available_models,omitempty"`
}

type ExhaustedAccount struct {
	AccountID   string   `json:"account_id"`
	Label       string   `json:"label"`
	Harness     string   `json:"harness"`
	Status      string   `json:"status"`
	Reason      string   `json:"reason"`
	FiveHourPct int      `json:"five_hour_pct"`
	WeeklyPct   int      `json:"weekly_pct"`
	MonthlyPct  int      `json:"monthly_pct"`
	ResetTime   string   `json:"reset_time,omitempty"`
	FreeModels  []string `json:"free_models,omitempty"`
}

type HarnessModelsSummary struct {
	Paid []string `json:"paid,omitempty"`
	Free []string `json:"free,omitempty"`
}

func isModelFree(m ModelInfoSnap) bool {
	if m.IsFree != nil {
		return *m.IsFree
	}
	if m.InputPricePer1M != nil && m.OutputPricePer1M != nil {
		return *m.InputPricePer1M == 0 && *m.OutputPricePer1M == 0
	}
	return false
}

func formatAccountModelID(harness string, m ModelInfoSnap) string {
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return ""
	}
	if strings.EqualFold(harness, "opencode") && !strings.Contains(id, "/") {
		if strings.EqualFold(strings.TrimSpace(m.Group), "OpenCode Go") {
			return "opencode-go/" + id
		}
		return "opencode/" + id
	}
	return id
}

func isAgyThirdPartyModel(m ModelInfoSnap) bool {
	g := strings.ToLower(strings.TrimSpace(m.Group))
	id := strings.ToLower(strings.TrimSpace(m.ID))
	return strings.Contains(g, "claude") || strings.Contains(g, "gpt") ||
		strings.HasPrefix(id, "claude-") || strings.HasPrefix(id, "gpt-")
}

func quotaGroupForModel(harness string, snap AccountQuotaSnap, m *ModelInfoSnap) (*QuotaGroupSnap, string) {
	if strings.EqualFold(harness, "agy") && m != nil {
		if isAgyThirdPartyModel(*m) && snap.Limits.ThirdParty != nil {
			return snap.Limits.ThirdParty, "third_party"
		}
		if snap.Limits.Gemini != nil {
			return snap.Limits.Gemini, "gemini"
		}
	}
	return snap.Limits.Primary, "primary"
}

func evalQuotaGroup(qg *QuotaGroupSnap, minQuotaPct int) (p5, pw, pm, minP int, reset, unlockReset string, exhausted bool) {
	p5, pw, pm = 100, 100, 100
	var r5, rw, rm string
	if qg != nil {
		if qg.FiveHour != nil {
			p5 = qg.FiveHour.RemainingPercent
			r5 = qg.FiveHour.ResetTime
		}
		if qg.Weekly != nil {
			pw = qg.Weekly.RemainingPercent
			rw = qg.Weekly.ResetTime
		}
		if qg.Monthly != nil {
			pm = qg.Monthly.RemainingPercent
			rm = qg.Monthly.ResetTime
		}
	}
	minP = p5
	if pw < minP {
		minP = pw
	}
	if pm < minP {
		minP = pm
	}
	reset = earliestResetISO(earliestResetISO(r5, rw), rm)
	if p5 <= minQuotaPct || pw <= minQuotaPct || pm <= minQuotaPct {
		exhausted = true
		if p5 <= minQuotaPct {
			unlockReset = latestResetISO(unlockReset, r5)
		}
		if pw <= minQuotaPct {
			unlockReset = latestResetISO(unlockReset, rw)
		}
		if pm <= minQuotaPct {
			unlockReset = latestResetISO(unlockReset, rm)
		}
		if unlockReset == "" {
			unlockReset = reset
		}
	}
	return p5, pw, pm, minP, reset, unlockReset, exhausted
}

func extractFreeModels(harness string, snap AccountQuotaSnap) []string {
	var primaryFree []string
	var secondaryFree []string
	seen := make(map[string]bool)
	for _, m := range snap.Models {
		if !isModelFree(m) {
			continue
		}
		id := formatAccountModelID(harness, m)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		// For OpenCode, prefer Zen Free models (opencode/...) ahead of Go-group contributor models (opencode-go/...)
		if strings.EqualFold(harness, "opencode") && strings.HasPrefix(id, "opencode-go/") {
			secondaryFree = append(secondaryFree, id)
		} else {
			primaryFree = append(primaryFree, id)
		}
	}
	return append(primaryFree, secondaryFree...)
}

func skipModelInCatalog(harness string, snap AccountQuotaSnap, m ModelInfoSnap) bool {
	// For OpenCode Go accounts, omit paid OpenCode Zen pay-per-token models from the concise catalog
	// (they remain explicitly matchable via --model opencode/<id> if desired).
	if strings.EqualFold(harness, "opencode") && strings.EqualFold(strings.TrimSpace(snap.PlanType), "go") {
		if !isModelFree(m) && strings.EqualFold(strings.TrimSpace(m.Group), "OpenCode Zen") {
			return true
		}
	}
	return false
}

func extractUsableModels(harness string, snap AccountQuotaSnap, policy ResolvedSpacePolicy, freeModelsOnly bool) []string {
	if freeModelsOnly {
		return extractFreeModels(harness, snap)
	}
	var out []string
	seen := make(map[string]bool)
	for _, m := range snap.Models {
		if skipModelInCatalog(harness, snap, m) {
			continue
		}
		id := formatAccountModelID(harness, m)
		if id == "" || seen[id] {
			continue
		}
		if !isModelFree(m) {
			qg, _ := quotaGroupForModel(harness, snap, &m)
			if qg == nil {
				continue
			}
			_, _, _, _, _, _, exh := evalQuotaGroup(qg, policy.MinQuotaPct)
			if exh {
				continue
			}
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func matchAccountModel(harness string, snap AccountQuotaSnap, requested string) (ModelInfoSnap, string, bool) {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "" {
		return ModelInfoSnap{}, "", false
	}
	// Pass 1: exact match on formatted CLI model ID
	for _, m := range snap.Models {
		fid := formatAccountModelID(harness, m)
		if strings.ToLower(fid) == req {
			return m, fid, true
		}
	}
	// Pass 2: exact match on raw model ID (preferring free / Zen Free models if duplicates exist)
	var fallbackMatch *ModelInfoSnap
	var fallbackID string
	for i := range snap.Models {
		m := snap.Models[i]
		if strings.ToLower(strings.TrimSpace(m.ID)) == req {
			fid := formatAccountModelID(harness, m)
			if isModelFree(m) && !strings.HasPrefix(fid, "opencode-go/") {
				return m, fid, true
			}
			if fallbackMatch == nil {
				mc := m
				fallbackMatch = &mc
				fallbackID = fid
			}
		}
	}
	if fallbackMatch != nil {
		return *fallbackMatch, fallbackID, true
	}
	// Pass 3: strip zai/ or bigmodel/ prefix for ZCode
	if strings.EqualFold(harness, "zcode") {
		stripped := req
		for _, pref := range []string{"zai/", "bigmodel/"} {
			if strings.HasPrefix(stripped, pref) {
				stripped = strings.TrimPrefix(stripped, pref)
				break
			}
		}
		if stripped != req {
			for _, m := range snap.Models {
				if strings.ToLower(strings.TrimSpace(m.ID)) == stripped {
					return m, formatAccountModelID(harness, m), true
				}
			}
		}
	}
	return ModelInfoSnap{}, "", false
}

func chooseFallbackFreeModel(freeModels []string) string {
	for _, id := range freeModels {
		if !strings.Contains(strings.ToLower(id), "embedding") {
			return id
		}
	}
	if len(freeModels) > 0 {
		return freeModels[0]
	}
	return ""
}

func fetchAllQuotaSnapshots(st PoolStatus) map[string]AccountQuotaSnap {
	out := make(map[string]AccountQuotaSnap, len(st.Accounts))
	client := &http.Client{Timeout: 3 * time.Second}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range st.Containers {
		if c.BaseURL == "" {
			continue
		}
		wg.Add(1)
		go func(baseURL string) {
			defer wg.Done()
			resp, err := client.Get(baseURL + "/usage")
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return
			}
			var bundle struct {
				Accounts map[string]AccountQuotaSnap `json:"accounts"`
			}
			if json.NewDecoder(resp.Body).Decode(&bundle) != nil || bundle.Accounts == nil {
				return
			}
			mu.Lock()
			for id, snap := range bundle.Accounts {
				out[id] = snap
			}
			mu.Unlock()
		}(c.BaseURL)
	}
	wg.Wait()
	return out
}

func earliestResetISO(a, b string) string {
	ta, erra := time.Parse(time.RFC3339, strings.TrimSpace(a))
	tb, errb := time.Parse(time.RFC3339, strings.TrimSpace(b))
	validA := erra == nil && !ta.IsZero() && ta.Year() > 1975
	validB := errb == nil && !tb.IsZero() && tb.Year() > 1975
	switch {
	case validA && validB:
		if ta.Before(tb) {
			return a
		}
		return b
	case validA:
		return a
	case validB:
		return b
	default:
		return ""
	}
}

func latestResetISO(a, b string) string {
	ta, erra := time.Parse(time.RFC3339, strings.TrimSpace(a))
	tb, errb := time.Parse(time.RFC3339, strings.TrimSpace(b))
	validA := erra == nil && !ta.IsZero() && ta.Year() > 1975
	validB := errb == nil && !tb.IsZero() && tb.Year() > 1975
	switch {
	case validA && validB:
		if ta.After(tb) {
			return a
		}
		return b
	case validA:
		return a
	case validB:
		return b
	default:
		return ""
	}
}

func sortRankedAccounts(ranked []RankedAccount, accounts []AccountStatus, strategy string) {
	accNum := make(map[string]int, len(accounts))
	for _, a := range accounts {
		accNum[a.ID] = a.Number
	}
	harnessOrder := make(map[string]int, len(harnessSpecs))
	for i, sp := range harnessSpecs {
		harnessOrder[sp.Meta.ID] = i
	}

	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		// 0. Prefer accounts with active paid quota over free-models-only fallback accounts
		if a.FreeModelsOnly != b.FreeModelsOnly {
			return !a.FreeModelsOnly
		}
		// 1. Prefer free accounts (0 active leases), then fewer active leases
		if a.ActiveLeases != b.ActiveLeases {
			return a.ActiveLeases < b.ActiveLeases
		}
		// For free-models-only fallback accounts, prefer more available free models, then deterministic order
		if a.FreeModelsOnly && b.FreeModelsOnly {
			if len(a.FreeModels) != len(b.FreeModels) {
				return len(a.FreeModels) > len(b.FreeModels)
			}
			if a.Harness != b.Harness {
				return harnessOrder[a.Harness] < harnessOrder[b.Harness]
			}
			return accNum[a.AccountID] < accNum[b.AccountID]
		}
		sameHarness := a.Harness == b.Harness
		if strategy == StrategyLargestFirst {
			// 2. Higher subscription tier first within the same harness
			if sameHarness && a.TierRank != b.TierRank {
				return a.TierRank > b.TierRank
			}
			// 3. Larger remaining limits first
			if a.MinPct != b.MinPct {
				return a.MinPct > b.MinPct
			}
			if a.FiveHourPct != b.FiveHourPct {
				return a.FiveHourPct > b.FiveHourPct
			}
			if a.WeeklyPct != b.WeeklyPct {
				return a.WeeklyPct > b.WeeklyPct
			}
			if a.MonthlyPct != b.MonthlyPct {
				return a.MonthlyPct > b.MonthlyPct
			}
		} else {
			// smallest_first:
			// 2. Lower subscription tier first within the same harness
			if sameHarness && a.TierRank != b.TierRank {
				return a.TierRank < b.TierRank
			}
			// 3. Smaller remaining limits first (burn smaller remaining balances first)
			if a.MinPct != b.MinPct {
				return a.MinPct < b.MinPct
			}
			if a.FiveHourPct != b.FiveHourPct {
				return a.FiveHourPct < b.FiveHourPct
			}
			if a.WeeklyPct != b.WeeklyPct {
				return a.WeeklyPct < b.WeeklyPct
			}
			if a.MonthlyPct != b.MonthlyPct {
				return a.MonthlyPct < b.MonthlyPct
			}
		}
		if a.Harness != b.Harness {
			return harnessOrder[a.Harness] < harnessOrder[b.Harness]
		}
		return accNum[a.AccountID] < accNum[b.AccountID]
	})
}

func rankAccountsForHarness(
	reg Registry,
	st PoolStatus,
	snaps map[string]AccountQuotaSnap,
	policy ResolvedSpacePolicy,
	harness string,
	exclude map[string]bool,
	leaseCounts map[string]int,
) ([]RankedAccount, []ExhaustedAccount, string) {
	allowedSet := make(map[string]bool, len(policy.AllowedAccounts))
	for _, id := range policy.AllowedAccounts {
		allowedSet[id] = true
	}
	proxyByID := make(map[string]ProxyEntry, len(reg.Proxies))
	for _, pr := range reg.Proxies {
		proxyByID[pr.ID] = pr
	}

	var ranked []RankedAccount
	var exhausted []ExhaustedAccount
	var earliestReset string

	for _, acc := range st.Accounts {
		if harness != "" && acc.Harness != harness {
			continue
		}
		if !allowedSet[acc.ID] || exclude[acc.ID] {
			continue
		}
		snap, hasSnap := snaps[acc.ID]
		freeModels := extractFreeModels(acc.Harness, snap)
		if !hasSnap || snap.Status != "ok" {
			reason := "offline"
			if hasSnap && snap.Error != "" {
				reason = snap.Error
			} else if hasSnap && snap.Status != "" {
				reason = snap.Status
			}
			exhausted = append(exhausted, ExhaustedAccount{
				AccountID:  acc.ID,
				Label:      acc.Label,
				Harness:    acc.Harness,
				Status:     snap.Status,
				Reason:     reason,
				FreeModels: freeModels,
			})
			continue
		}

		if snap.Limits.Primary == nil {
			if policy.KeepFreeModelAccounts && len(freeModels) > 0 {
				ra := RankedAccount{
					AccountID:       acc.ID,
					Label:           acc.Label,
					Harness:         acc.Harness,
					VaultPath:       acc.VaultPath,
					Email:           snap.Email,
					PlanType:        snap.PlanType,
					TierRank:        planTierRank(acc.Harness, snap.PlanType),
					FiveHourPct:     0,
					WeeklyPct:       0,
					MonthlyPct:      0,
					MinPct:          0,
					ActiveLeases:    leaseCounts[acc.ID],
					FreeModelsOnly:  true,
					FreeModels:      freeModels,
					AvailableModels: freeModels,
				}
				if acc.ProxyID != "" {
					if pr, ok := proxyByID[acc.ProxyID]; ok {
						ra.ProxyID = pr.ID
						ra.ProxyURL = pr.URL
					}
				}
				ranked = append(ranked, ra)
				continue
			}
			exhausted = append(exhausted, ExhaustedAccount{
				AccountID:  acc.ID,
				Label:      acc.Label,
				Harness:    acc.Harness,
				Status:     snap.Status,
				Reason:     "no primary quota data",
				FreeModels: freeModels,
			})
			continue
		}

		p5, pw, pm, minP, reset, unlockReset, isExh := evalQuotaGroup(snap.Limits.Primary, policy.MinQuotaPct)
		freeModelsOnly := false
		if isExh {
			earliestReset = earliestResetISO(earliestReset, unlockReset)
			if policy.KeepFreeModelAccounts && len(freeModels) > 0 {
				freeModelsOnly = true
				reset = unlockReset
			} else {
				exhausted = append(exhausted, ExhaustedAccount{
					AccountID:   acc.ID,
					Label:       acc.Label,
					Harness:     acc.Harness,
					Status:      "exhausted",
					Reason:      "quota below threshold",
					FiveHourPct: p5,
					WeeklyPct:   pw,
					MonthlyPct:  pm,
					ResetTime:   unlockReset,
					FreeModels:  freeModels,
				})
				continue
			}
		}

		ra := RankedAccount{
			AccountID:       acc.ID,
			Label:           acc.Label,
			Harness:         acc.Harness,
			VaultPath:       acc.VaultPath,
			Email:           snap.Email,
			PlanType:        snap.PlanType,
			TierRank:        planTierRank(acc.Harness, snap.PlanType),
			FiveHourPct:     p5,
			WeeklyPct:       pw,
			MonthlyPct:      pm,
			MinPct:          minP,
			ActiveLeases:    leaseCounts[acc.ID],
			ResetTime:       reset,
			FreeModelsOnly:  freeModelsOnly,
			FreeModels:      freeModels,
			AvailableModels: extractUsableModels(acc.Harness, snap, policy, freeModelsOnly),
		}
		if acc.ProxyID != "" {
			if pr, ok := proxyByID[acc.ProxyID]; ok {
				ra.ProxyID = pr.ID
				ra.ProxyURL = pr.URL
			}
		}
		ranked = append(ranked, ra)
	}

	sortRankedAccounts(ranked, st.Accounts, policy.AccountStrategy)
	return ranked, exhausted, earliestReset
}

func allowedProfilesByRole(policy ResolvedSpacePolicy, roleName string) map[string]string {
	roleLower := strings.ToLower(strings.TrimSpace(roleName))
	out := make(map[string]string)
	for _, pid := range policy.AllowedProfiles {
		h, n, err := parseProfileID(pid)
		if err != nil {
			continue
		}
		if roleLower == "" {
			if _, exists := out[h]; !exists {
				out[h] = pid
			}
		} else if strings.ToLower(n) == roleLower {
			out[h] = pid
		}
	}
	return out
}

// rankCandidatesForModel selects and ranks eligible accounts across one or all allowed harnesses
// for a specific model (and/or role name), respecting Space policy, per-model quota pools
// (e.g. AGY Gemini vs 3P Claude), and free-model fallback rules.
func rankCandidatesForModel(
	reg Registry,
	st PoolStatus,
	snaps map[string]AccountQuotaSnap,
	policy ResolvedSpacePolicy,
	harnessFilter string,
	roleName string,
	modelQuery string,
	exclude map[string]bool,
	leaseCounts map[string]int,
) ([]RankedAccount, []ExhaustedAccount, string) {
	harnessFilter = strings.ToLower(strings.TrimSpace(harnessFilter))
	roleName = strings.TrimSpace(roleName)
	modelQuery = strings.TrimSpace(modelQuery)

	roleProfileByHarness := allowedProfilesByRole(policy, roleName)

	// If no model filter is given, rank across matching harnesses using regular harness ranking.
	if modelQuery == "" {
		var allRanked []RankedAccount
		var allExh []ExhaustedAccount
		var earliest string
		for _, spec := range harnessSpecs {
			h := spec.Meta.ID
			if harnessFilter != "" && h != harnessFilter {
				continue
			}
			if roleName != "" {
				if _, ok := roleProfileByHarness[h]; !ok {
					continue
				}
			}
			r, e, rst := rankAccountsForHarness(reg, st, snaps, policy, h, exclude, leaseCounts)
			for i := range r {
				if pid, ok := roleProfileByHarness[h]; ok && roleName != "" {
					r[i].ProfileID = pid
				}
			}
			allRanked = append(allRanked, r...)
			allExh = append(allExh, e...)
			earliest = earliestResetISO(earliest, rst)
		}
		sortRankedAccounts(allRanked, st.Accounts, policy.AccountStrategy)
		return allRanked, allExh, earliest
	}

	allowedAccSet := make(map[string]bool, len(policy.AllowedAccounts))
	for _, id := range policy.AllowedAccounts {
		allowedAccSet[id] = true
	}
	proxyByID := make(map[string]ProxyEntry, len(reg.Proxies))
	for _, pr := range reg.Proxies {
		proxyByID[pr.ID] = pr
	}

	var ranked []RankedAccount
	var exhausted []ExhaustedAccount
	var earliestReset string

	for _, acc := range st.Accounts {
		if harnessFilter != "" && acc.Harness != harnessFilter {
			continue
		}
		if !allowedAccSet[acc.ID] || exclude[acc.ID] {
			continue
		}
		// When routing by role (or cross-harness without explicit harness), require an allowed profile on this harness.
		if roleName != "" {
			if _, ok := roleProfileByHarness[acc.Harness]; !ok {
				continue
			}
		} else if harnessFilter == "" && len(policy.AllowedProfiles) > 0 {
			if _, ok := roleProfileByHarness[acc.Harness]; !ok {
				continue
			}
		}

		snap, hasSnap := snaps[acc.ID]
		freeModels := extractFreeModels(acc.Harness, snap)
		if !hasSnap || snap.Status != "ok" {
			reason := "offline"
			if hasSnap && snap.Error != "" {
				reason = snap.Error
			} else if hasSnap && snap.Status != "" {
				reason = snap.Status
			}
			exhausted = append(exhausted, ExhaustedAccount{
				AccountID:  acc.ID,
				Label:      acc.Label,
				Harness:    acc.Harness,
				Status:     snap.Status,
				Reason:     reason,
				FreeModels: freeModels,
			})
			continue
		}

		modInfo, resolvedModel, matched := matchAccountModel(acc.Harness, snap, modelQuery)
		if !matched {
			// If the caller explicitly pinned a harness and the daemon has no model catalog yet,
			// fall back to primary quota evaluation with the caller's raw model string.
			if harnessFilter != "" && len(snap.Models) == 0 {
				resolvedModel = modelQuery
			} else {
				continue
			}
		}

		var qg *QuotaGroupSnap
		var poolName string
		if matched {
			qg, poolName = quotaGroupForModel(acc.Harness, snap, &modInfo)
		} else {
			qg, poolName = snap.Limits.Primary, "primary"
		}

		modelIsFree := matched && isModelFree(modInfo)
		if qg == nil {
			if modelIsFree && policy.KeepFreeModelAccounts {
				ra := RankedAccount{
					AccountID:      acc.ID,
					Label:          acc.Label,
					Harness:        acc.Harness,
					ResolvedModel:  resolvedModel,
					QuotaPool:      "free",
					VaultPath:      acc.VaultPath,
					Email:          snap.Email,
					PlanType:       snap.PlanType,
					TierRank:       planTierRank(acc.Harness, snap.PlanType),
					ActiveLeases:   leaseCounts[acc.ID],
					FreeModelsOnly: true,
					FreeModels:     freeModels,
				}
				if roleName != "" {
					ra.ProfileID = roleProfileByHarness[acc.Harness]
				}
				if acc.ProxyID != "" {
					if pr, ok := proxyByID[acc.ProxyID]; ok {
						ra.ProxyID = pr.ID
						ra.ProxyURL = pr.URL
					}
				}
				ranked = append(ranked, ra)
				continue
			}
			exhausted = append(exhausted, ExhaustedAccount{
				AccountID:  acc.ID,
				Label:      acc.Label,
				Harness:    acc.Harness,
				Status:     snap.Status,
				Reason:     "no quota data for model",
				FreeModels: freeModels,
			})
			continue
		}

		p5, pw, pm, minP, reset, unlockReset, isExh := evalQuotaGroup(qg, policy.MinQuotaPct)
		freeModelsOnly := false
		if isExh {
			earliestReset = earliestResetISO(earliestReset, unlockReset)
			if modelIsFree && policy.KeepFreeModelAccounts {
				freeModelsOnly = true
				reset = unlockReset
				poolName = "free"
			} else {
				exhausted = append(exhausted, ExhaustedAccount{
					AccountID:   acc.ID,
					Label:       acc.Label,
					Harness:     acc.Harness,
					Status:      "exhausted",
					Reason:      "quota below threshold for " + resolvedModel,
					FiveHourPct: p5,
					WeeklyPct:   pw,
					MonthlyPct:  pm,
					ResetTime:   unlockReset,
					FreeModels:  freeModels,
				})
				continue
			}
		}

		ra := RankedAccount{
			AccountID:      acc.ID,
			Label:          acc.Label,
			Harness:        acc.Harness,
			ResolvedModel:  resolvedModel,
			QuotaPool:      poolName,
			VaultPath:      acc.VaultPath,
			Email:          snap.Email,
			PlanType:       snap.PlanType,
			TierRank:       planTierRank(acc.Harness, snap.PlanType),
			FiveHourPct:    p5,
			WeeklyPct:      pw,
			MonthlyPct:     pm,
			MinPct:         minP,
			ActiveLeases:   leaseCounts[acc.ID],
			ResetTime:      reset,
			FreeModelsOnly: freeModelsOnly,
			FreeModels:     freeModels,
		}
		if roleName != "" {
			ra.ProfileID = roleProfileByHarness[acc.Harness]
		}
		if acc.ProxyID != "" {
			if pr, ok := proxyByID[acc.ProxyID]; ok {
				ra.ProxyID = pr.ID
				ra.ProxyURL = pr.URL
			}
		}
		ranked = append(ranked, ra)
	}

	sortRankedAccounts(ranked, st.Accounts, policy.AccountStrategy)
	return ranked, exhausted, earliestReset
}

func buildModelsByHarness(
	st PoolStatus,
	snaps map[string]AccountQuotaSnap,
	policy ResolvedSpacePolicy,
	harnessFilter string,
	exclude map[string]bool,
) map[string]HarnessModelsSummary {
	allowedAccSet := make(map[string]bool, len(policy.AllowedAccounts))
	for _, id := range policy.AllowedAccounts {
		allowedAccSet[id] = true
	}

	out := make(map[string]HarnessModelsSummary)
	paidSeen := make(map[string]map[string]bool)
	freeSeen := make(map[string]map[string]bool)

	for _, acc := range st.Accounts {
		if harnessFilter != "" && acc.Harness != harnessFilter {
			continue
		}
		if !allowedAccSet[acc.ID] || exclude[acc.ID] {
			continue
		}
		snap, ok := snaps[acc.ID]
		if !ok || snap.Status != "ok" || len(snap.Models) == 0 {
			continue
		}
		if paidSeen[acc.Harness] == nil {
			paidSeen[acc.Harness] = make(map[string]bool)
			freeSeen[acc.Harness] = make(map[string]bool)
		}
		cur := out[acc.Harness]
		for _, m := range snap.Models {
			if skipModelInCatalog(acc.Harness, snap, m) {
				continue
			}
			fid := formatAccountModelID(acc.Harness, m)
			if fid == "" {
				continue
			}
			qg, _ := quotaGroupForModel(acc.Harness, snap, &m)
			qgHealthy := false
			if qg != nil {
				_, _, _, _, _, _, exh := evalQuotaGroup(qg, policy.MinQuotaPct)
				qgHealthy = !exh
			}
			if isModelFree(m) {
				if qgHealthy || policy.KeepFreeModelAccounts {
					if !freeSeen[acc.Harness][fid] {
						freeSeen[acc.Harness][fid] = true
						cur.Free = append(cur.Free, fid)
					}
				}
			} else if qgHealthy {
				if !paidSeen[acc.Harness][fid] {
					paidSeen[acc.Harness][fid] = true
					cur.Paid = append(cur.Paid, fid)
				}
			}
		}
		if len(cur.Paid) > 0 || len(cur.Free) > 0 {
			out[acc.Harness] = cur
		}
	}
	return out
}

func cmdAvailable(p Paths, args []string) {
	fs := flag.NewFlagSet("available", flag.ExitOnError)
	cwdFlag := fs.String("cwd", "", "working directory or worktree path")
	spaceFlag := fs.String("space", "", "explicit space folder path")
	harnessFlag := fs.String("harness", "", "optional harness filter ("+supportedHarnessIDs()+")")
	roleFlag := fs.String("role", "", "optional role name filter (e.g. systems-dev, reviewer, re-cpp)")
	modelFlag := fs.String("model", "", "optional model ID filter to rank cross-harness candidates")
	excludeFlag := fs.String("exclude-account", "", "comma-separated account IDs to exclude")
	_ = fs.Parse(args)

	harnessFilter := strings.ToLower(strings.TrimSpace(*harnessFlag))
	if harnessFilter != "" {
		if _, _, ok := findHarnessSpec(harnessFilter); !ok {
			fatal("unsupported harness %q", harnessFilter)
		}
	}
	roleFilter := strings.TrimSpace(*roleFlag)
	modelFilter := strings.TrimSpace(*modelFlag)

	ws, err := resolveWorkspace(*cwdFlag, *spaceFlag)
	if err != nil {
		fatal("%v", err)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	policy := resolveSpacePolicy(reg, st.Profiles, ws.SpaceKey)
	snaps := fetchAllQuotaSnapshots(st)
	leases := pruneAndListLeases(p)
	leaseCounts := countLeasesByAccount(leases)

	exclude := map[string]bool{}
	for _, id := range splitCSV(*excludeFlag) {
		exclude[id] = true
	}

	allowedProfSet := map[string]bool{}
	for _, pid := range policy.AllowedProfiles {
		allowedProfSet[pid] = true
	}
	var allowedProfiles []ProfileInfo
	for _, pr := range st.Profiles {
		if !allowedProfSet[pr.ID] {
			continue
		}
		if harnessFilter != "" && pr.Harness != harnessFilter {
			continue
		}
		if roleFilter != "" && !strings.EqualFold(pr.Name, roleFilter) {
			continue
		}
		allowedProfiles = append(allowedProfiles, pr)
	}
	if allowedProfiles == nil {
		allowedProfiles = []ProfileInfo{}
	}

	accountsByHarness := map[string][]RankedAccount{}
	exhaustedByHarness := map[string][]ExhaustedAccount{}
	var earliestReset string

	for _, spec := range harnessSpecs {
		if harnessFilter != "" && spec.Meta.ID != harnessFilter {
			continue
		}
		ranked, exh, reset := rankAccountsForHarness(reg, st, snaps, policy, spec.Meta.ID, exclude, leaseCounts)
		if ranked == nil {
			ranked = []RankedAccount{}
		}
		if exh == nil {
			exh = []ExhaustedAccount{}
		}
		accountsByHarness[spec.Meta.ID] = ranked
		exhaustedByHarness[spec.Meta.ID] = exh
		earliestReset = earliestResetISO(earliestReset, reset)
	}

	out := map[string]any{
		"workspace":            ws,
		"policy":               policy,
		"allowed_profiles":     allowedProfiles,
		"accounts_by_harness":  accountsByHarness,
		"exhausted_by_harness": exhaustedByHarness,
		"models_by_harness":    buildModelsByHarness(st, snaps, policy, harnessFilter, exclude),
		"active_leases":        leases,
		"earliest_reset_time":  earliestReset,
	}
	if modelFilter != "" || roleFilter != "" {
		cands, _, _ := rankCandidatesForModel(reg, st, snaps, policy, harnessFilter, roleFilter, modelFilter, exclude, leaseCounts)
		if cands == nil {
			cands = []RankedAccount{}
		}
		out["candidates"] = cands
	}
	printJSON(out)
}

func cmdPick(p Paths, args []string) {
	harnessArg := ""
	flagArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		harnessArg = strings.ToLower(strings.TrimSpace(args[0]))
		flagArgs = args[1:]
	}

	fs := flag.NewFlagSet("pick", flag.ExitOnError)
	cwdFlag := fs.String("cwd", "", "working directory or worktree path")
	spaceFlag := fs.String("space", "", "explicit space folder path")
	roleFlag := fs.String("role", "", "role name to match allowed <harness>/<role> profiles (e.g. systems-dev)")
	modelFlag := fs.String("model", "", "model ID to route across allowed harnesses/accounts")
	excludeFlag := fs.String("exclude-account", "", "comma-separated account IDs to exclude")
	stratFlag := fs.String("strategy", "", "override strategy: smallest_first or largest_first")
	_ = fs.Parse(flagArgs)

	if harnessArg == "" && fs.NArg() > 0 {
		harnessArg = strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	}
	roleName := strings.TrimSpace(*roleFlag)
	modelQuery := strings.TrimSpace(*modelFlag)

	if harnessArg == "" && modelQuery == "" && roleName == "" {
		fatal("usage: herdr-pool pick [<%s>] [--model <id>] [--role <name>] [--cwd <path>] [--space <path>] [--exclude-account id1,id2] [--strategy smallest_first|largest_first]", supportedHarnessPipe())
	}
	if harnessArg != "" {
		if _, _, ok := findHarnessSpec(harnessArg); !ok {
			fatal("unsupported harness %q", harnessArg)
		}
	}

	ws, err := resolveWorkspace(*cwdFlag, *spaceFlag)
	if err != nil {
		fatal("%v", err)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	policy := resolveSpacePolicy(reg, st.Profiles, ws.SpaceKey)
	if *stratFlag != "" {
		s, err := normalizeStrategy(*stratFlag, false)
		if err != nil {
			fatal("%v", err)
		}
		policy.AccountStrategy = s
	}

	exclude := map[string]bool{}
	for _, id := range splitCSV(*excludeFlag) {
		exclude[id] = true
	}

	snaps := fetchAllQuotaSnapshots(st)
	leases := pruneAndListLeases(p)
	leaseCounts := countLeasesByAccount(leases)

	var ranked []RankedAccount
	var earliestReset string
	if modelQuery != "" || roleName != "" {
		ranked, _, earliestReset = rankCandidatesForModel(reg, st, snaps, policy, harnessArg, roleName, modelQuery, exclude, leaseCounts)
	} else {
		ranked, _, earliestReset = rankAccountsForHarness(reg, st, snaps, policy, harnessArg, exclude, leaseCounts)
	}

	if len(ranked) == 0 {
		target := harnessArg
		if modelQuery != "" {
			if target != "" {
				target += " / model " + modelQuery
			} else {
				target = "model " + modelQuery
			}
		}
		if roleName != "" {
			target += " (role " + roleName + ")"
		}
		if earliestReset != "" {
			fatal("no eligible account available for %s (earliest reset: %s)", strings.TrimSpace(target), earliestReset)
		}
		fatal("no eligible account available for %s", strings.TrimSpace(target))
	}
	best := ranked[0]
	out := map[string]any{
		"account_id":    best.AccountID,
		"label":         best.Label,
		"harness":       best.Harness,
		"vault_path":    best.VaultPath,
		"five_hour_pct": best.FiveHourPct,
		"weekly_pct":    best.WeeklyPct,
		"monthly_pct":   best.MonthlyPct,
		"min_pct":       best.MinPct,
		"plan_type":     best.PlanType,
		"active_leases": best.ActiveLeases,
		"strategy":      policy.AccountStrategy,
		"space_key":     policy.SpaceKey,
	}
	if best.ProfileID != "" {
		out["profile"] = best.ProfileID
	}
	if best.ResolvedModel != "" {
		out["model"] = best.ResolvedModel
	}
	if best.QuotaPool != "" {
		out["quota_pool"] = best.QuotaPool
	}
	if best.ProxyID != "" {
		out["proxy_id"] = best.ProxyID
		out["proxy_url"] = best.ProxyURL
	}
	if best.FreeModelsOnly {
		out["free_models_only"] = true
	}
	if len(best.FreeModels) > 0 {
		out["free_models"] = best.FreeModels
	}
	if len(best.AvailableModels) > 0 {
		out["available_models"] = best.AvailableModels
	}
	printJSON(out)
}
