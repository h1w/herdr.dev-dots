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

type AccountQuotaSnap struct {
	AccountID string `json:"account_id"`
	Harness   string `json:"harness"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	Email     string `json:"email,omitempty"`
	PlanType  string `json:"plan_type,omitempty"`
	Limits    struct {
		Primary *QuotaGroupSnap `json:"primary,omitempty"`
	} `json:"limits"`
}

type RankedAccount struct {
	AccountID    string `json:"account_id"`
	Label        string `json:"label"`
	Harness      string `json:"harness"`
	VaultPath    string `json:"vault_path"`
	Email        string `json:"email,omitempty"`
	PlanType     string `json:"plan_type,omitempty"`
	TierRank     int    `json:"tier_rank,omitempty"`
	FiveHourPct  int    `json:"five_hour_pct"`
	WeeklyPct    int    `json:"weekly_pct"`
	MonthlyPct   int    `json:"monthly_pct"`
	MinPct       int    `json:"min_pct"`
	ActiveLeases int    `json:"active_leases"`
	ResetTime    string `json:"reset_time,omitempty"`
	ProxyID      string `json:"proxy_id,omitempty"`
	ProxyURL     string `json:"proxy_url,omitempty"`
}

type ExhaustedAccount struct {
	AccountID   string `json:"account_id"`
	Label       string `json:"label"`
	Harness     string `json:"harness"`
	Status      string `json:"status"`
	Reason      string `json:"reason"`
	FiveHourPct int    `json:"five_hour_pct"`
	WeeklyPct   int    `json:"weekly_pct"`
	MonthlyPct  int    `json:"monthly_pct"`
	ResetTime   string `json:"reset_time,omitempty"`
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
		if !hasSnap || snap.Status != "ok" || snap.Limits.Primary == nil {
			reason := "offline"
			if hasSnap && snap.Error != "" {
				reason = snap.Error
			} else if hasSnap && snap.Status != "" {
				reason = snap.Status
			}
			exhausted = append(exhausted, ExhaustedAccount{
				AccountID: acc.ID,
				Label:     acc.Label,
				Harness:   acc.Harness,
				Status:    snap.Status,
				Reason:    reason,
			})
			continue
		}

		p5, pw, pm := 100, 100, 100
		var r5, rw, rm string
		if snap.Limits.Primary.FiveHour != nil {
			p5 = snap.Limits.Primary.FiveHour.RemainingPercent
			r5 = snap.Limits.Primary.FiveHour.ResetTime
		}
		if snap.Limits.Primary.Weekly != nil {
			pw = snap.Limits.Primary.Weekly.RemainingPercent
			rw = snap.Limits.Primary.Weekly.ResetTime
		}
		if snap.Limits.Primary.Monthly != nil {
			pm = snap.Limits.Primary.Monthly.RemainingPercent
			rm = snap.Limits.Primary.Monthly.ResetTime
		}
		minP := p5
		if pw < minP {
			minP = pw
		}
		if pm < minP {
			minP = pm
		}
		reset := earliestResetISO(earliestResetISO(r5, rw), rm)

		if p5 <= policy.MinQuotaPct || pw <= policy.MinQuotaPct || pm <= policy.MinQuotaPct {
			// Account unlocks only when all exhausted windows reset (use latest reset among exhausted buckets).
			unlockReset := ""
			if p5 <= policy.MinQuotaPct {
				unlockReset = latestResetISO(unlockReset, r5)
			}
			if pw <= policy.MinQuotaPct {
				unlockReset = latestResetISO(unlockReset, rw)
			}
			if pm <= policy.MinQuotaPct {
				unlockReset = latestResetISO(unlockReset, rm)
			}
			if unlockReset == "" {
				unlockReset = reset
			}
			earliestReset = earliestResetISO(earliestReset, unlockReset)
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
			})
			continue
		}

		ra := RankedAccount{
			AccountID:    acc.ID,
			Label:        acc.Label,
			Harness:      acc.Harness,
			VaultPath:    acc.VaultPath,
			Email:        snap.Email,
			PlanType:     snap.PlanType,
			TierRank:     planTierRank(acc.Harness, snap.PlanType),
			FiveHourPct:  p5,
			WeeklyPct:    pw,
			MonthlyPct:   pm,
			MinPct:       minP,
			ActiveLeases: leaseCounts[acc.ID],
			ResetTime:    reset,
		}
		if acc.ProxyID != "" {
			if pr, ok := proxyByID[acc.ProxyID]; ok {
				ra.ProxyID = pr.ID
				ra.ProxyURL = pr.URL
			}
		}
		ranked = append(ranked, ra)
	}

	// Lookup account number for deterministic tie-breaking
	accNum := make(map[string]int, len(st.Accounts))
	for _, a := range st.Accounts {
		accNum[a.ID] = a.Number
	}

	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		// 1. Prefer free accounts (0 active leases), then fewer active leases
		if a.ActiveLeases != b.ActiveLeases {
			return a.ActiveLeases < b.ActiveLeases
		}
		if policy.AccountStrategy == StrategyLargestFirst {
			// 2. Higher subscription tier first (0 for AGY -> no tier factor)
			if a.TierRank != b.TierRank {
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
			// 2. Lower subscription tier first (0 for AGY -> no tier factor)
			if a.TierRank != b.TierRank {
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
		return accNum[a.AccountID] < accNum[b.AccountID]
	})

	return ranked, exhausted, earliestReset
}

func cmdAvailable(p Paths, args []string) {
	fs := flag.NewFlagSet("available", flag.ExitOnError)
	cwdFlag := fs.String("cwd", "", "working directory or worktree path")
	spaceFlag := fs.String("space", "", "explicit space folder path")
	harnessFlag := fs.String("harness", "", "optional harness filter ("+supportedHarnessIDs()+")")
	excludeFlag := fs.String("exclude-account", "", "comma-separated account IDs to exclude")
	_ = fs.Parse(args)

	harnessFilter := strings.ToLower(strings.TrimSpace(*harnessFlag))
	if harnessFilter != "" {
		if _, _, ok := findHarnessSpec(harnessFilter); !ok {
			fatal("unsupported harness %q", harnessFilter)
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

	printJSON(map[string]any{
		"workspace":            ws,
		"policy":               policy,
		"allowed_profiles":     allowedProfiles,
		"accounts_by_harness":  accountsByHarness,
		"exhausted_by_harness": exhaustedByHarness,
		"active_leases":        leases,
		"earliest_reset_time":  earliestReset,
	})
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
	excludeFlag := fs.String("exclude-account", "", "comma-separated account IDs to exclude")
	stratFlag := fs.String("strategy", "", "override strategy: smallest_first or largest_first")
	_ = fs.Parse(flagArgs)

	if harnessArg == "" && fs.NArg() > 0 {
		harnessArg = strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	}
	if harnessArg == "" {
		fatal("usage: herdr-pool pick <%s> [--cwd <path>] [--space <path>] [--exclude-account id1,id2] [--strategy smallest_first|largest_first]", supportedHarnessPipe())
	}
	if _, _, ok := findHarnessSpec(harnessArg); !ok {
		fatal("unsupported harness %q", harnessArg)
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
	ranked, _, earliestReset := rankAccountsForHarness(reg, st, snaps, policy, harnessArg, exclude, leaseCounts)

	if len(ranked) == 0 {
		if earliestReset != "" {
			fatal("no eligible account available for harness %q (earliest reset: %s)", harnessArg, earliestReset)
		}
		fatal("no eligible account available for harness %q", harnessArg)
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
	if best.ProxyID != "" {
		out["proxy_id"] = best.ProxyID
		out["proxy_url"] = best.ProxyURL
	}
	printJSON(out)
}
