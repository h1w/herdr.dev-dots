package main

import (
	"encoding/json"
	"flag"
	"maps"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"herdr-pool/internal/geminiquota"
	"herdr-pool/shared/zcodecatalog"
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
	ID                 string   `json:"id"`
	AliasTarget        string   `json:"alias_target,omitempty"`
	Name               string   `json:"name,omitempty"`
	Type               string   `json:"type,omitempty"`
	Group              string   `json:"group,omitempty"`
	IsFree             *bool    `json:"is_free,omitempty"`
	InputPricePer1M    *float64 `json:"input_price_per_1m,omitempty"`
	OutputPricePer1M   *float64 `json:"output_price_per_1m,omitempty"`
	ContextWindow      int64    `json:"context_window,omitempty"`
	MaxOutputTokens    int64    `json:"max_output_tokens,omitempty"`
	SupportedEndpoints []string `json:"supported_endpoints,omitempty"`
	InputModalities    []string `json:"input_modalities,omitempty"`
	IsDefault          bool     `json:"is_default,omitempty"`
	ReasoningDefault   string   `json:"reasoning_default,omitempty"`
	ReasoningLevels    []string `json:"reasoning_levels,omitempty"`
}

type AccountQuotaLimitsSnap struct {
	Primary    *QuotaGroupSnap `json:"primary,omitempty"`
	Gemini     *QuotaGroupSnap `json:"gemini,omitempty"`
	ThirdParty *QuotaGroupSnap `json:"third_party,omitempty"`
}

type ModelCooldown struct {
	ResetTime string `json:"reset_time"`
	Reason    string `json:"reason"`
}

type AccountQuotaSnap struct {
	AccountID        string                   `json:"account_id"`
	Harness          string                   `json:"harness"`
	Provider         string                   `json:"provider,omitempty"`
	APIKeyAccount    bool                     `json:"-"`
	Status           string                   `json:"status"`
	Error            string                   `json:"error,omitempty"`
	Email            string                   `json:"email,omitempty"`
	PlanType         string                   `json:"plan_type,omitempty"`
	RemainingCredits *float64                 `json:"remaining_credits,omitempty"`
	Limits           AccountQuotaLimitsSnap   `json:"limits"`
	Models           []ModelInfoSnap          `json:"models,omitempty"`
	ModelCooldowns   map[string]ModelCooldown `json:"-"`
}

// Command Code can bill credits without reporting any time windows. Keep
// such accounts eligible with unknown quota, while enforcing reported caps
// and falling back to free models when a credit-only balance reaches zero.
func (s AccountQuotaSnap) creditOnly() bool {
	return isCommandCodeAuthProvider(s.Provider) && s.Limits.Primary == nil && s.Status == "ok" &&
		(s.RemainingCredits == nil || *s.RemainingCredits > 0)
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

type OrchestratorModel struct {
	ID              string            `json:"id"`
	Free            bool              `json:"free"`
	ReasoningLevels []string          `json:"reasoning_levels,omitempty"`
	Note            string            `json:"note,omitempty"`
	CardCriteria    map[string]string `json:"-"`
	localFacts      map[string]cardFacts
	cardModel       string `json:"-"`
}

type OrchestratorProfile struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	SystemPrompt string   `json:"system_prompt,omitempty"`
	Skills       []string `json:"skills"`
	MCPServers   []string `json:"mcp_servers"`
}

type OrchestratorCatalog struct {
	Mode string `json:"mode,omitempty"` // Set only for the public capacity response.
	// Both selection paths need the router instructions. Keep them out of
	// the catalog serialized for the orchestrator and out of shared task state.
	jevProfilePrompt  string
	jevModelPrompt    string
	JevAutoSelect     bool                             `json:"jev_auto_select"`
	ModelsByHarness   map[string][]OrchestratorModel   `json:"models_by_harness"`
	ProfilesByHarness map[string][]OrchestratorProfile `json:"profiles_by_harness"`
	EarliestResetTime string                           `json:"earliest_reset_time,omitempty"`
}

func isDecisionOnlyModel(m ModelInfoSnap) bool {
	if strings.EqualFold(strings.TrimSpace(m.Type), "decision") {
		return true
	}
	id := strings.ToLower(strings.TrimSpace(m.ID))
	return strings.HasPrefix(id, "jev-") || strings.Contains(id, "/jev-")
}

func isModelIDGloballyAllowed(enabled []string, modelID string) bool {
	if enabled == nil {
		return true // Legacy policy without an allowlist.
	}
	for _, id := range enabled {
		if strings.EqualFold(strings.TrimSpace(id), strings.TrimSpace(modelID)) {
			return true
		}
	}
	return false
}

func isModelIDDisabledOnAccount(policy ResolvedSpacePolicy, accID, harness, formattedID, rawID string) bool {
	zcodeCtx := isZcodePolicyIDContext(harness, accID, formattedID) || isZcodePolicyIDContext(harness, accID, rawID)
	if enabled, strict := policy.EffectiveEnabledModels[accID]; strict {
		if zcodeCtx {
			if !modelIDAllowedByZcodePolicy(enabled, formattedID, rawID) {
				return true
			}
		} else if !isModelIDGloballyAllowed(enabled, formattedID) {
			return true
		}
	}
	if len(policy.EffectiveDisabledModels) == 0 {
		return false
	}
	disabled := policy.EffectiveDisabledModels[accID]
	if len(disabled) == 0 {
		return false
	}
	if zcodeCtx {
		candidates := zcodePolicyCandidates(formattedID, rawID)
		for _, d := range disabled {
			if candidates[strings.ToLower(strings.TrimSpace(d))] {
				return true
			}
		}
		return false
	}
	candA := strings.ToLower(strings.TrimSpace(formattedID))
	candB := strings.ToLower(strings.TrimSpace(rawID))
	candZ := candB
	if strings.EqualFold(harness, "zcode") {
		for _, pref := range []string{"zai/", "bigmodel/"} {
			if strings.HasPrefix(candZ, pref) {
				candZ = strings.TrimPrefix(candZ, pref)
				break
			}
		}
	}
	for _, d := range disabled {
		dl := strings.ToLower(strings.TrimSpace(d))
		if dl == "" {
			continue
		}
		if (candA != "" && dl == candA) || (candB != "" && dl == candB) || (candZ != "" && dl == candZ) {
			return true
		}
		if strings.EqualFold(harness, "opencode") && !strings.Contains(dl, "/") && candB != "" && dl == candB {
			return true
		}
	}
	return false
}

func isEffortDisabledOnAccount(policy ResolvedSpacePolicy, accID, harness, formattedID, rawID, effort string) bool {
	if len(policy.EffectiveDisabledEfforts) == 0 || strings.TrimSpace(effort) == "" {
		return false
	}
	byModel := policy.EffectiveDisabledEfforts[accID]
	if len(byModel) == 0 {
		return false
	}
	zcodeCtx := isZcodePolicyIDContext(harness, accID, formattedID) || isZcodePolicyIDContext(harness, accID, rawID)
	effLow := strings.ToLower(strings.TrimSpace(effort))
	if zcodeCtx {
		effLow = zcodecatalog.NormalizeEffort(effLow)
		candidates := zcodePolicyCandidates(formattedID, rawID)
		for mk, lvls := range byModel {
			if !candidates[strings.ToLower(strings.TrimSpace(mk))] {
				continue
			}
			for _, lv := range lvls {
				policyLevel := zcodecatalog.NormalizeEffort(strings.ToLower(strings.TrimSpace(lv)))
				if policyLevel == effLow {
					return true
				}
			}
		}
		return false
	}
	candA := strings.ToLower(strings.TrimSpace(formattedID))
	candB := strings.ToLower(strings.TrimSpace(rawID))
	for mk, lvls := range byModel {
		mkl := strings.ToLower(strings.TrimSpace(mk))
		if mkl == "" {
			continue
		}
		matchedMod := (candA != "" && mkl == candA) || (candB != "" && mkl == candB)
		if !matchedMod && strings.EqualFold(harness, "opencode") && !strings.Contains(mkl, "/") && candB != "" && mkl == candB {
			matchedMod = true
		}
		if !matchedMod {
			continue
		}
		for _, lv := range lvls {
			policyLevel := strings.ToLower(strings.TrimSpace(lv))
			if strings.EqualFold(harness, "zcode") {
				policyLevel = zcodecatalog.NormalizeEffort(policyLevel)
			}
			if policyLevel == effLow {
				return true
			}
		}
	}
	return false
}

func allowedReasoningLevelsForAccount(policy ResolvedSpacePolicy, accID, harness, formattedID string, m ModelInfoSnap) (levels []string, allDisabled bool) {
	m = normalizeCatalogModelForPolicy(harness, accID, formattedID, m)
	if len(m.ReasoningLevels) == 0 {
		return nil, false
	}
	for _, lv := range m.ReasoningLevels {
		e := strings.ToLower(strings.TrimSpace(lv))
		if e == "" {
			continue
		}
		if accID != "" && isEffortDisabledOnAccount(policy, accID, harness, formattedID, m.ID, e) {
			continue
		}
		levels = append(levels, e)
	}
	if len(levels) == 0 {
		return nil, true
	}
	return levels, false
}

func normalizeCatalogModel(harness string, m ModelInfoSnap) ModelInfoSnap {
	h := strings.ToLower(strings.TrimSpace(harness))
	if h == "zcode" || (h == "opencode" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(m.ID)), zcodeOpencodeProvider+"/")) {
		m.ID, m.ReasoningLevels, m.ReasoningDefault = zcodecatalog.Apply(m.ID, m.Name, m.ReasoningLevels, m.ReasoningDefault)
	}
	return m
}

var reasoningEffortOrder = map[string]int{
	"off": 0, "none": 0, "minimal": 1, "low": 2, "medium": 3, "high": 4, "xhigh": 5, "max": 6, "ultra": 7,
}

func reasoningEffortRank(level string) (int, bool) {
	rank, ok := reasoningEffortOrder[strings.ToLower(strings.TrimSpace(level))]
	return rank, ok
}

func mergeReasoningLevels(existing, add []string) []string {
	if len(add) == 0 {
		return existing
	}
	seen := make(map[string]bool, len(existing)+len(add))
	out := make([]string, 0, len(existing)+len(add))
	for _, lv := range existing {
		k := strings.ToLower(strings.TrimSpace(lv))
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for _, lv := range add {
		k := strings.ToLower(strings.TrimSpace(lv))
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, oki := reasoningEffortRank(out[i])
		rj, okj := reasoningEffortRank(out[j])
		if oki && okj && ri != rj {
			return ri < rj
		}
		return false
	})
	return out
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
	h := strings.ToLower(strings.TrimSpace(harness))
	if h == "zcode" {
		id, _, _ = zcodecatalog.Apply(id, m.Name, m.ReasoningLevels, m.ReasoningDefault)
	}
	if h == "opencode" {
		if strings.HasPrefix(strings.ToLower(id), zcodeOpencodeProvider+"/") {
			id, _, _ = zcodecatalog.Apply(id, m.Name, m.ReasoningLevels, m.ReasoningDefault)
		} else if !strings.Contains(id, "/") {
			if strings.EqualFold(strings.TrimSpace(m.Group), "OpenCode Go") {
				return "opencode-go/" + id
			}
			return "opencode/" + id
		}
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

func modelCooldownForSnap(snap AccountQuotaSnap, canonicalID string) (ModelCooldown, bool) {
	if !snap.APIKeyAccount {
		return ModelCooldown{}, false
	}
	cd, ok := snap.ModelCooldowns[canonicalID]
	return cd, ok
}

func formatModelCooldownReason(modelID string, cd ModelCooldown) string {
	reason := strings.TrimSpace(cd.Reason)
	if reason != "" {
		return "model " + modelID + " cooldown: " + reason
	}
	return "model " + modelID + " in quota cooldown"
}

func summarizeAccountModelCooldown(harness, accID string, snap AccountQuotaSnap, policy ResolvedSpacePolicy, freeModelsOnly bool) (reason, earliestReset string, ok bool) {
	if len(snap.ModelCooldowns) == 0 {
		return "", "", false
	}
	withoutCooldowns := snap
	withoutCooldowns.ModelCooldowns = nil
	eligible := extractUsableModelsForAccount(harness, accID, withoutCooldowns, policy, freeModelsOnly)
	var earliestID, earliestReason string
	blockedCount := 0
	for _, id := range eligible {
		cd, inCooldown := modelCooldownForSnap(snap, id)
		if !inCooldown {
			continue
		}
		blockedCount++
		prevEarliestReset := earliestReset
		earliestReset = earliestResetISO(earliestReset, cd.ResetTime)
		if earliestID == "" || earliestReset != prevEarliestReset {
			earliestID = id
			earliestReason = cd.Reason
		}
	}
	if blockedCount == 0 {
		return "", "", false
	}
	if blockedCount == 1 {
		return formatModelCooldownReason(earliestID, ModelCooldown{Reason: earliestReason}), earliestReset, true
	}
	if earliestReason != "" {
		return "all enabled models in cooldown (" + earliestID + ": " + earliestReason + ")", earliestReset, true
	}
	return "all enabled models in quota cooldown", earliestReset, true
}

func extractFreeModels(harness string, snap AccountQuotaSnap) []string {
	return extractFreeModelsForAccount(harness, "", snap, ResolvedSpacePolicy{})
}

func extractFreeModelsForAccount(harness, accID string, snap AccountQuotaSnap, policy ResolvedSpacePolicy) []string {
	var primaryFree []string
	var secondaryFree []string
	seen := make(map[string]bool)
	for _, m := range snap.Models {
		if isDecisionOnlyModel(m) || !isModelFree(m) || skipModelInCatalogForAccount(harness, accID, snap, m) {
			continue
		}
		id := formatAccountModelIDForAccount(harness, accID, snap, m)
		if id == "" || seen[id] {
			continue
		}
		if accID != "" && isModelIDDisabledOnAccount(policy, accID, harness, id, m.ID) {
			continue
		}
		if accID != "" {
			if _, allOff := allowedReasoningLevelsForAccount(policy, accID, harness, id, m); allOff {
				continue
			}
		}
		if _, inCooldown := modelCooldownForSnap(snap, id); inCooldown {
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
	return skipModelInCatalogForAccount(harness, "", snap, m)
}

func extractUsableModels(harness string, snap AccountQuotaSnap, policy ResolvedSpacePolicy, freeModelsOnly bool) []string {
	return extractUsableModelsForAccount(harness, "", snap, policy, freeModelsOnly)
}

func extractUsableModelsForAccount(harness, accID string, snap AccountQuotaSnap, policy ResolvedSpacePolicy, freeModelsOnly bool) []string {
	if freeModelsOnly {
		return extractFreeModelsForAccount(harness, accID, snap, policy)
	}
	var out []string
	seen := make(map[string]bool)
	for _, m := range snap.Models {
		if skipModelInCatalogForAccount(harness, accID, snap, m) {
			continue
		}
		id := formatAccountModelIDForAccount(harness, accID, snap, m)
		if id == "" || seen[id] {
			continue
		}
		if accID != "" && isModelIDDisabledOnAccount(policy, accID, harness, id, m.ID) {
			continue
		}
		if accID != "" {
			if _, allOff := allowedReasoningLevelsForAccount(policy, accID, harness, id, m); allOff {
				continue
			}
		}
		if _, inCooldown := modelCooldownForSnap(snap, id); inCooldown {
			continue
		}
		if !isModelFree(m) && !snap.APIKeyAccount && !snap.creditOnly() {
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

func countAgentCatalogModels(harness string, snap AccountQuotaSnap) int {
	return countAgentCatalogModelsForAccount(harness, "", snap)
}

func countAgentCatalogModelsForAccount(harness, accID string, snap AccountQuotaSnap) int {
	n := 0
	for _, m := range snap.Models {
		if !skipModelInCatalogForAccount(harness, accID, snap, m) {
			n++
		}
	}
	return n
}

func matchAccountModel(harness string, snap AccountQuotaSnap, requested string) (ModelInfoSnap, string, bool) {
	return matchAccountModelForAccount(harness, "", snap, requested)
}

func matchAccountModelForAccount(harness, accID string, snap AccountQuotaSnap, requested string) (ModelInfoSnap, string, bool) {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "" {
		return ModelInfoSnap{}, "", false
	}
	if isZcodeOpencodeSnapshotFor(harness, accID, snap, requested) {
		reqBase := strings.ToLower(stripZcodeProviderPrefix(req))
		for _, m := range snap.Models {
			nm := normalizeZcodeModel(m)
			if nm.ID == "" {
				continue
			}
			fid := zcodeOpencodeProvider + "/" + nm.ID
			if strings.ToLower(fid) == req {
				return nm, fid, true
			}
		}
		for _, m := range snap.Models {
			nm := normalizeZcodeModel(m)
			if nm.ID == "" {
				continue
			}
			if strings.ToLower(nm.ID) == reqBase || strings.ToLower(stripZcodeProviderPrefix(m.ID)) == reqBase {
				return nm, zcodeOpencodeProvider + "/" + nm.ID, true
			}
		}
		return ModelInfoSnap{}, "", false
	}
	// Pass 1: exact match on formatted CLI model ID
	for _, m := range snap.Models {
		fid := formatAccountModelID(harness, m)
		if strings.ToLower(fid) == req {
			return normalizeCatalogModel(harness, m), fid, true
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
				return normalizeCatalogModel(harness, m), fid, true
			}
			if fallbackMatch == nil {
				mc := m
				fallbackMatch = &mc
				fallbackID = fid
			}
		}
	}
	if fallbackMatch != nil {
		return normalizeCatalogModel(harness, *fallbackMatch), fallbackID, true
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
					return normalizeCatalogModel(harness, m), formatAccountModelID(harness, m), true
				}
			}
		}
	}
	return ModelInfoSnap{}, "", false
}

func chooseFallbackFreeModel(freeModels []string) string {
	for _, id := range freeModels {
		low := strings.ToLower(id)
		if strings.Contains(low, "embedding") || strings.HasPrefix(low, "jev-") || strings.Contains(low, "/jev-") {
			continue
		}
		return id
	}
	if len(freeModels) > 0 {
		return freeModels[0]
	}
	return ""
}

func fetchAllQuotaSnapshots(st PoolStatus) map[string]AccountQuotaSnap {
	return fetchQuotaSnapshots(st, &http.Client{Timeout: 3 * time.Second})
}

func fetchQuotaSnapshots(st PoolStatus, client *http.Client) map[string]AccountQuotaSnap {
	out := make(map[string]AccountQuotaSnap, len(st.Accounts))

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, a := range st.Accounts {
		if isOpencodeAPIAccount(a.Harness, a.Provider) {
			provider := apiKeyProvider{ID: a.Provider, Label: a.Provider, OpenCode: true}
			out[a.ID] = workerAPISnapshot(a, provider)
		}
	}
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
		// An unknown metered balance is not a smaller subscription quota.
		// Prefer a known balance on equal load; model-pinned OpenRouter
		// candidates still compete with one another normally.
		if (a.MinPct < 0) != (b.MinPct < 0) {
			return a.MinPct >= 0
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

// Whether an account advertises any model in a particular AGY quota pool
// that policy still permits. Quota health is evaluated separately.
func accountHasEnabledModelForPool(harness, accID string, snap AccountQuotaSnap, policy ResolvedSpacePolicy, match func(ModelInfoSnap) bool) bool {
	for _, m := range snap.Models {
		if !match(m) || skipModelInCatalogForAccount(harness, accID, snap, m) {
			continue
		}
		id := formatAccountModelIDForAccount(harness, accID, snap, m)
		if id == "" || isModelIDDisabledOnAccount(policy, accID, harness, id, m.ID) {
			continue
		}
		if _, allOff := allowedReasoningLevelsForAccount(policy, accID, harness, id, m); allOff {
			continue
		}
		return true
	}
	return false
}

// Keep explicit-only accounts in the Space permission list for a pinned
// launch. They contribute neither capacity nor reset times to auto selection.
func (a AccountStatus) inAutoPool(allowed, excluded map[string]bool, policy ResolvedSpacePolicy) bool {
	if !allowed[a.ID] || excluded[a.ID] {
		return false
	}
	if isOpencodeAPIAccount(a.Harness, a.Provider) {
		return apiKeyModeAllows(policy, a.ID, false, a.AllowHerdr, a.ManualOnly)
	}
	return !a.ManualOnly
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
		if harness != "" && !accountSupportsHarnessStatus(acc, harness) {
			continue
		}
		modelHarness := acc.Harness
		if harness != "" {
			modelHarness = harness
		}
		if !acc.inAutoPool(allowedSet, exclude, policy) {
			continue
		}
		snap, hasSnap := snaps[acc.ID]
		freeModels := extractFreeModelsForAccount(modelHarness, acc.ID, snap, policy)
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
				Harness:    modelHarness,
				Status:     snap.Status,
				Reason:     reason,
				FreeModels: freeModels,
			})
			continue
		}

		if snap.Limits.Primary == nil && !isOpencodeAPIAccount(acc.Harness, acc.Provider) && !snap.creditOnly() {
			if policy.KeepFreeModelAccounts && len(freeModels) > 0 {
				ra := RankedAccount{
					AccountID:       acc.ID,
					Label:           acc.Label,
					Harness:         modelHarness,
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
				Harness:    modelHarness,
				Status:     snap.Status,
				Reason:     "no primary quota data",
				FreeModels: freeModels,
			})
			continue
		}

		p5, pw, pm, minP, reset, unlockReset, isExh := evalQuotaGroup(snap.Limits.Primary, policy.MinQuotaPct)
		if isOpencodeAPIAccount(acc.Harness, acc.Provider) || snap.creditOnly() {
			p5, pw, pm, minP, isExh = -1, -1, -1, -1, false
		}
		freeModelsOnly := false
		agyThirdPartyExhausted := false
		if strings.EqualFold(acc.Harness, "agy") && snap.Limits.ThirdParty != nil {
			tp5, tpw, tpm, tmin, trst, tUnlock, tExh := evalQuotaGroup(snap.Limits.ThirdParty, policy.MinQuotaPct)
			has3P := accountHasEnabledModelForPool(modelHarness, acc.ID, snap, policy, isAgyThirdPartyModel)
			hasOther := accountHasEnabledModelForPool(modelHarness, acc.ID, snap, policy, func(m ModelInfoSnap) bool { return !isAgyThirdPartyModel(m) })
			if isExh {
				// AGY has separate Gemini and 3P Claude/GPT quota pools. If
				// Primary/Gemini is exhausted but 3P has healthy quota and an
				// enabled 3P model, the account is still usable via 3P.
				switch {
				case !tExh && has3P:
					p5, pw, pm, minP, reset, unlockReset = tp5, tpw, tpm, tmin, trst, tUnlock
					isExh = false
				case has3P && !hasOther:
					p5, pw, pm, minP, reset, unlockReset = tp5, tpw, tpm, tmin, trst, tUnlock
					isExh = tExh
					agyThirdPartyExhausted = isExh
				case has3P && hasOther && tExh:
					// Both pools are exhausted; recover when either pool recovers.
					reset = earliestResetISO(reset, trst)
					unlockReset = earliestResetISO(unlockReset, tUnlock)
				}
			} else if tExh && has3P && !hasOther {
				// Primary/Gemini is healthy, but this Space enables only 3P
				// models and their own quota pool is exhausted.
				p5, pw, pm, minP, reset, unlockReset = tp5, tpw, tpm, tmin, trst, tUnlock
				isExh = true
				agyThirdPartyExhausted = true
			}
		}
		if isExh {
			earliestReset = earliestResetISO(earliestReset, unlockReset)
			if policy.KeepFreeModelAccounts && len(freeModels) > 0 {
				freeModelsOnly = true
				reset = unlockReset
			} else {
				reason := "quota below threshold"
				if agyThirdPartyExhausted {
					reason = "third-party quota below threshold"
				}
				exhausted = append(exhausted, ExhaustedAccount{
					AccountID:   acc.ID,
					Label:       acc.Label,
					Harness:     modelHarness,
					Status:      "exhausted",
					Reason:      reason,
					FiveHourPct: p5,
					WeeklyPct:   pw,
					MonthlyPct:  pm,
					ResetTime:   unlockReset,
					FreeModels:  freeModels,
				})
				continue
			}
		}

		usableModels := extractUsableModelsForAccount(modelHarness, acc.ID, snap, policy, freeModelsOnly)
		if _, strict := policy.EffectiveEnabledModels[acc.ID]; len(usableModels) == 0 && (strict || isCommandCodeAuthProvider(acc.AuthProvider) || countAgentCatalogModelsForAccount(modelHarness, acc.ID, snap) > 0) {
			status := "disabled"
			reason := "all models disabled or unavailable by policy"
			exhReset := reset
			if cdReason, cdReset, hasCooldown := summarizeAccountModelCooldown(modelHarness, acc.ID, snap, policy, freeModelsOnly); hasCooldown {
				status = "exhausted"
				reason = cdReason
				exhReset = cdReset
				earliestReset = earliestResetISO(earliestReset, cdReset)
			}
			// Corner case: account is online with quota, but all its usable models are disabled by policy (or their specific quota pools are exhausted).
			exhausted = append(exhausted, ExhaustedAccount{
				AccountID:   acc.ID,
				Label:       acc.Label,
				Harness:     modelHarness,
				Status:      status,
				Reason:      reason,
				FiveHourPct: p5,
				WeeklyPct:   pw,
				MonthlyPct:  pm,
				ResetTime:   exhReset,
				FreeModels:  freeModels,
			})
			continue
		}

		ra := RankedAccount{
			AccountID:       acc.ID,
			Label:           acc.Label,
			Harness:         modelHarness,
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
			AvailableModels: usableModels,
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
	return rankCandidatesForModelWithEffort(reg, st, snaps, policy, harnessFilter, roleName, modelQuery, "", exclude, leaseCounts)
}

func rankCandidatesForModelWithEffort(
	reg Registry,
	st PoolStatus,
	snaps map[string]AccountQuotaSnap,
	policy ResolvedSpacePolicy,
	harnessFilter string,
	roleName string,
	modelQuery string,
	effortQuery string,
	exclude map[string]bool,
	leaseCounts map[string]int,
) ([]RankedAccount, []ExhaustedAccount, string) {
	harnessFilter = strings.ToLower(strings.TrimSpace(harnessFilter))
	roleName = strings.TrimSpace(roleName)
	modelQuery = strings.TrimSpace(modelQuery)
	effortQuery = strings.ToLower(strings.TrimSpace(effortQuery))
	if strings.EqualFold(harnessFilter, "zcode") {
		effortQuery = zcodecatalog.NormalizeEffort(effortQuery)
	}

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
		if harnessFilter != "" && !accountSupportsHarnessStatus(acc, harnessFilter) {
			continue
		}
		if !acc.inAutoPool(allowedAccSet, exclude, policy) {
			continue
		}
		target := acc.Harness
		if harnessFilter != "" {
			target = harnessFilter
		} else if isZcodeOpencodeAccount(acc.Harness, acc.Provider, acc.AuthProvider) {
			nativeProfileOK := true
			if roleName != "" {
				_, nativeProfileOK = roleProfileByHarness["zcode"]
			} else if len(policy.AllowedProfiles) > 0 {
				_, nativeProfileOK = roleProfileByHarness["zcode"]
			}
			opencodeProfileOK := true
			if roleName != "" {
				_, opencodeProfileOK = roleProfileByHarness["opencode"]
			} else if len(policy.AllowedProfiles) > 0 {
				_, opencodeProfileOK = roleProfileByHarness["opencode"]
			}
			if opencodeProfileOK && (strings.HasPrefix(strings.ToLower(modelQuery), zcodeOpencodeProvider+"/") || !nativeProfileOK) {
				target = "opencode"
			}
		}
		// When routing by role (or cross-harness without explicit harness), require an allowed profile on this harness.
		if roleName != "" {
			if _, ok := roleProfileByHarness[target]; !ok {
				continue
			}
		} else if harnessFilter == "" && len(policy.AllowedProfiles) > 0 {
			if _, ok := roleProfileByHarness[target]; !ok {
				continue
			}
		}

		snap, hasSnap := snaps[acc.ID]
		freeModels := extractFreeModelsForAccount(target, acc.ID, snap, policy)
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
				Harness:    target,
				Status:     snap.Status,
				Reason:     reason,
				FreeModels: freeModels,
			})
			continue
		}

		modInfo, resolvedModel, matched := matchAccountModelForAccount(target, acc.ID, snap, modelQuery)
		if matched && isDecisionOnlyModel(modInfo) {
			continue
		}
		if !matched {
			// If the caller explicitly pinned a harness and the daemon has no model catalog yet,
			// fall back to primary quota evaluation with the caller's raw model string.
			if harnessFilter != "" && len(snap.Models) == 0 && !isCommandCodeAuthProvider(acc.AuthProvider) && !isZcodeAccountID(acc.ID) {
				resolvedModel = modelQuery
			} else {
				continue
			}
		}
		effQuery := effortQuery
		if isZcodePolicyContext(target, acc.ID) {
			effQuery = zcodecatalog.NormalizeEffort(effQuery)
		}

		if isModelIDDisabledOnAccount(policy, acc.ID, target, resolvedModel, modInfo.ID) {
			exhausted = append(exhausted, ExhaustedAccount{
				AccountID:  acc.ID,
				Label:      acc.Label,
				Harness:    target,
				Status:     "disabled",
				Reason:     "model " + resolvedModel + " disabled on account by policy",
				FreeModels: freeModels,
			})
			continue
		}
		if matched {
			allowedLvls, allEffOff := allowedReasoningLevelsForAccount(policy, acc.ID, target, resolvedModel, modInfo)
			if allEffOff {
				exhausted = append(exhausted, ExhaustedAccount{
					AccountID:  acc.ID,
					Label:      acc.Label,
					Harness:    target,
					Status:     "disabled",
					Reason:     "all reasoning efforts disabled for " + resolvedModel + " on account",
					FreeModels: freeModels,
				})
				continue
			}
			if effQuery != "" {
				if isEffortDisabledOnAccount(policy, acc.ID, target, resolvedModel, modInfo.ID, effQuery) {
					exhausted = append(exhausted, ExhaustedAccount{
						AccountID:  acc.ID,
						Label:      acc.Label,
						Harness:    target,
						Status:     "disabled",
						Reason:     "effort " + effQuery + " disabled for " + resolvedModel + " on account",
						FreeModels: freeModels,
					})
					continue
				}
				if len(allowedLvls) > 0 {
					foundLvl := false
					for _, lv := range allowedLvls {
						if lv == effQuery {
							foundLvl = true
							break
						}
					}
					if !foundLvl {
						exhausted = append(exhausted, ExhaustedAccount{
							AccountID:  acc.ID,
							Label:      acc.Label,
							Harness:    target,
							Status:     "disabled",
							Reason:     "effort " + effQuery + " not supported by " + resolvedModel,
							FreeModels: freeModels,
						})
						continue
					}
				} else if strings.EqualFold(acc.Harness, "zcode") || isZcodePolicyContext(target, acc.ID) || isCommandCodeAuthProvider(acc.AuthProvider) {
					exhausted = append(exhausted, ExhaustedAccount{
						AccountID: acc.ID, Label: acc.Label, Harness: target, Status: "disabled",
						Reason:     "effort " + effQuery + " is unsupported for " + resolvedModel,
						FreeModels: freeModels,
					})
					continue
				}
			}
		} else if effQuery != "" && isEffortDisabledOnAccount(policy, acc.ID, target, resolvedModel, resolvedModel, effQuery) {
			exhausted = append(exhausted, ExhaustedAccount{
				AccountID:  acc.ID,
				Label:      acc.Label,
				Harness:    target,
				Status:     "disabled",
				Reason:     "effort " + effQuery + " disabled for " + resolvedModel + " on account",
				FreeModels: freeModels,
			})
			continue
		}

		if cd, inCooldown := modelCooldownForSnap(snap, resolvedModel); inCooldown {
			p5, pw, pm := -1, -1, -1
			cdReset := strings.TrimSpace(cd.ResetTime)
			earliestReset = earliestResetISO(earliestReset, cdReset)
			exhausted = append(exhausted, ExhaustedAccount{
				AccountID:   acc.ID,
				Label:       acc.Label,
				Harness:     target,
				Status:      "exhausted",
				Reason:      formatModelCooldownReason(resolvedModel, cd),
				FiveHourPct: p5,
				WeeklyPct:   pw,
				MonthlyPct:  pm,
				ResetTime:   cdReset,
				FreeModels:  freeModels,
			})
			continue
		}

		var qg *QuotaGroupSnap
		var poolName string
		if matched {
			qg, poolName = quotaGroupForModel(target, snap, &modInfo)
		} else {
			qg, poolName = snap.Limits.Primary, "primary"
		}

		modelIsFree := matched && isModelFree(modInfo)
		if qg == nil && !isOpencodeAPIAccount(acc.Harness, acc.Provider) && !snap.creditOnly() {
			if modelIsFree && policy.KeepFreeModelAccounts {
				ra := RankedAccount{
					AccountID:      acc.ID,
					Label:          acc.Label,
					Harness:        target,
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
					ra.ProfileID = roleProfileByHarness[target]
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
				Harness:    target,
				Status:     snap.Status,
				Reason:     "no quota data for model",
				FreeModels: freeModels,
			})
			continue
		}

		p5, pw, pm, minP, reset, unlockReset, isExh := evalQuotaGroup(qg, policy.MinQuotaPct)
		if isOpencodeAPIAccount(acc.Harness, acc.Provider) || snap.creditOnly() {
			p5, pw, pm, minP, isExh, poolName = -1, -1, -1, -1, false, acc.Provider
		}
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
					Harness:     target,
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
			Harness:        target,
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
			ra.ProfileID = roleProfileByHarness[target]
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
		targets := []string{acc.Harness}
		if isZcodeOpencodeAccount(acc.Harness, acc.Provider, acc.AuthProvider) && acc.Harness != "opencode" {
			targets = append(targets, "opencode")
		}
		if harnessFilter != "" {
			var filtered []string
			for _, h := range targets {
				if strings.EqualFold(h, harnessFilter) {
					filtered = append(filtered, harnessFilter)
				}
			}
			targets = filtered
		}
		if len(targets) == 0 || !acc.inAutoPool(allowedAccSet, exclude, policy) {
			continue
		}
		snap, ok := snaps[acc.ID]
		if !ok || snap.Status != "ok" || len(snap.Models) == 0 {
			continue
		}
		for _, h := range targets {
			if paidSeen[h] == nil {
				paidSeen[h] = make(map[string]bool)
				freeSeen[h] = make(map[string]bool)
			}
			cur := out[h]
			for _, m := range snap.Models {
				if skipModelInCatalogForAccount(h, acc.ID, snap, m) {
					continue
				}
				fid := formatAccountModelIDForAccount(h, acc.ID, snap, m)
				if fid == "" {
					continue
				}
				if isModelIDDisabledOnAccount(policy, acc.ID, h, fid, m.ID) {
					continue
				}
				if _, inCooldown := modelCooldownForSnap(snap, fid); inCooldown {
					continue
				}
				qg, _ := quotaGroupForModel(h, snap, &m)
				if _, allOff := allowedReasoningLevelsForAccount(policy, acc.ID, h, fid, m); allOff {
					continue
				}
				qgHealthy := isOpencodeAPIAccount(acc.Harness, acc.Provider) || snap.creditOnly()
				if qg != nil {
					_, _, _, _, _, _, exh := evalQuotaGroup(qg, policy.MinQuotaPct)
					qgHealthy = !exh
				}
				if isModelFree(m) {
					if qgHealthy || policy.KeepFreeModelAccounts {
						if !freeSeen[h][fid] {
							freeSeen[h][fid] = true
							cur.Free = append(cur.Free, fid)
						}
					}
				} else if qgHealthy {
					if !paidSeen[h][fid] {
						paidSeen[h][fid] = true
						cur.Paid = append(cur.Paid, fid)
					}
				}
			}
			if len(cur.Paid) > 0 || len(cur.Free) > 0 {
				out[h] = cur
			}
		}
	}
	return out
}

func buildOrchestratorProfile(pr ProfileInfo) OrchestratorProfile {
	var skills []string
	if sks, err := readProfileSkills(pr.Harness, pr.Path); err == nil {
		for _, sk := range sks {
			if n := strings.TrimSpace(sk.Name); n != "" {
				skills = append(skills, n)
			}
		}
	}
	if skills == nil {
		skills = []string{}
	}
	var mcps []string
	if srvs, err := readProfileMCPServers(pr.Harness, pr.Path); err == nil {
		for _, s := range srvs {
			if n := strings.TrimSpace(s.Name); n != "" {
				mcps = append(mcps, n)
			}
		}
	}
	if mcps == nil {
		mcps = []string{}
	}
	return OrchestratorProfile{
		ID:           pr.ID,
		Name:         pr.Name,
		SystemPrompt: pr.SystemPrompt,
		Skills:       skills,
		MCPServers:   mcps,
	}
}

// Below this point prefer a capable free alternative. This is a soft routing
// preference, independent of the configured hard exclusion threshold.
const jevLowReservePercent = 10

// Apply JEV-only pauses before ranking so per-key resets and model availability
// agree. Keep the original snapshots intact for manual launches and resume.
func withGoogleJEVPauses(snaps map[string]AccountQuotaSnap, pauses map[string]time.Time, now time.Time) map[string]AccountQuotaSnap {
	if len(pauses) == 0 {
		return snaps
	}
	out := maps.Clone(snaps)
	for id, snap := range snaps {
		if !snap.APIKeyAccount || snap.PlanType != googleStudioKeys.ID {
			continue
		}
		cd := make(map[string]ModelCooldown, len(snap.ModelCooldowns)+len(pauses))
		maps.Copy(cd, snap.ModelCooldowns)
		for model, until := range pauses {
			if !until.After(now) {
				continue
			}
			key, reset := googleOpencodeProvider+"/"+model, geminiquota.ResetTime(until)
			if old, ok := cd[key]; ok && (old.ResetTime == "" || latestResetISO(old.ResetTime, reset) == old.ResetTime) {
				continue
			}
			cd[key] = ModelCooldown{ResetTime: reset, Reason: "JEV paused after repeated Google AI Studio failures"}
		}
		snap.ModelCooldowns = cd
		out[id] = snap
	}
	return out
}

// buildOrchestratorCatalog builds the strictly sanitized catalog exposed to orchestrators and JEV:
// ONLY model ID + free/paid flag per active harness, and separately the allowed profiles per active harness
// with system_prompt, skill names, and MCP server names (zero configs, zero proxy credentials/IPs/ports,
// zero emails/quota values/vault paths). JEV gets only a per-option low reserve
// flag. Exhausted/all-disabled harnesses and models disabled on all surviving
// accounts are strictly excluded.
func buildOrchestratorCatalog(
	reg Registry,
	st PoolStatus,
	snaps map[string]AccountQuotaSnap,
	policy ResolvedSpacePolicy,
	harnessFilter string,
	roleFilter string,
	exclude map[string]bool,
	leaseCounts map[string]int,
) OrchestratorCatalog {
	if policy.JevAutoSelect {
		snaps = withGoogleJEVPauses(snaps, st.googleJEVUntil, time.Now())
	}
	allowedProfSet := make(map[string]bool, len(policy.AllowedProfiles))
	for _, pid := range policy.AllowedProfiles {
		allowedProfSet[pid] = true
	}

	profilesByHarnessAll := make(map[string][]OrchestratorProfile)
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
		profilesByHarnessAll[pr.Harness] = append(profilesByHarnessAll[pr.Harness], buildOrchestratorProfile(pr))
	}

	if strictModels, strict := buildGlobalRouterStrictModels(reg, st, snaps, policy, harnessFilter, exclude); strict {
		modelsByHarness := make(map[string][]OrchestratorModel)
		profilesByHarness := make(map[string][]OrchestratorProfile)
		for harness, models := range strictModels {
			if len(models) == 0 {
				continue
			}
			modelsByHarness[harness] = models
			if profiles := profilesByHarnessAll[harness]; len(profiles) > 0 {
				profilesByHarness[harness] = profiles
			}
		}
		return OrchestratorCatalog{
			jevProfilePrompt:  reg.Defaults.JevConfig.ProfilePrompt,
			jevModelPrompt:    reg.Defaults.JevConfig.ModelPrompt,
			JevAutoSelect:     policy.JevAutoSelect,
			ModelsByHarness:   modelsByHarness,
			ProfilesByHarness: profilesByHarness,
		}
	}

	modelsByHarness := make(map[string][]OrchestratorModel)
	profilesByHarness := make(map[string][]OrchestratorProfile)
	var earliestReset string

	for _, spec := range harnessSpecs {
		h := spec.Meta.ID
		if harnessFilter != "" && h != harnessFilter {
			continue
		}
		hProfiles := profilesByHarnessAll[h]
		if len(hProfiles) == 0 {
			continue
		}
		ranked, _, reset := rankAccountsForHarness(reg, st, snaps, policy, h, exclude, leaseCounts)
		earliestReset = earliestResetISO(earliestReset, reset)
		if len(ranked) == 0 {
			continue
		}

		// Collect union of usable (enabled + healthy-quota or allowed-free) models across ONLY surviving ranked accounts.
		seen := make(map[string]int) // lower(id) -> index in hModels
		var hModels []OrchestratorModel
		for _, ra := range ranked {
			snap, ok := snaps[ra.AccountID]
			if !ok || snap.Status != "ok" {
				continue
			}
			for _, m := range snap.Models {
				m = normalizeCatalogModelForAccount(h, ra.AccountID, snap, m)
				if skipModelInCatalogForAccount(h, ra.AccountID, snap, m) {
					continue
				}
				fid := formatAccountModelIDForAccount(h, ra.AccountID, snap, m)
				if fid == "" {
					continue
				}
				if isModelIDDisabledOnAccount(policy, ra.AccountID, h, fid, m.ID) {
					continue
				}
				allowedLvls, allEffOff := allowedReasoningLevelsForAccount(policy, ra.AccountID, h, fid, m)
				if allEffOff {
					continue
				}
				if _, inCooldown := modelCooldownForSnap(snap, fid); inCooldown {
					continue
				}
				free := isModelFree(m)
				if ra.FreeModelsOnly && !free {
					continue
				}
				lowReserve := false
				if !free && !snap.APIKeyAccount && !snap.creditOnly() {
					qg, _ := quotaGroupForModel(h, snap, &m)
					if qg == nil {
						continue
					}
					_, _, _, remaining, _, _, exh := evalQuotaGroup(qg, policy.MinQuotaPct)
					if exh {
						continue
					}
					lowReserve = remaining < jevLowReservePercent
				}
				key := strings.ToLower(fid)
				if idx, exists := seen[key]; exists {
					if policy.JevAutoSelect {
						hModels[idx].addRouteFacts(m, allowedLvls, lowReserve)
					}
					if free && !hModels[idx].Free {
						hModels[idx].Free = true
					}
					if len(allowedLvls) > 0 {
						hModels[idx].ReasoningLevels = mergeReasoningLevels(hModels[idx].ReasoningLevels, allowedLvls)
					}
					continue
				}
				seen[key] = len(hModels)
				entry := OrchestratorModel{
					ID:              fid,
					Free:            free,
					ReasoningLevels: allowedLvls,
				}
				if policy.JevAutoSelect {
					entry.addRouteFacts(m, allowedLvls, lowReserve)
				} else {
					entry.Note = resolvePolicyModelNote(policy.EffectiveModelNotes, h, ra.AccountID, fid, m.ID)
				}
				hModels = append(hModels, entry)
			}
		}

		// If every surviving account had a model catalog and none yielded any usable model, omit this harness.
		if len(hModels) == 0 {
			hasCataloglessAccount := false
			for _, ra := range ranked {
				if snap, ok := snaps[ra.AccountID]; ok && countAgentCatalogModelsForAccount(h, ra.AccountID, snap) == 0 {
					hasCataloglessAccount = true
					break
				}
			}
			if !hasCataloglessAccount {
				continue
			}
			hModels = []OrchestratorModel{}
		}

		modelsByHarness[h] = hModels
		profilesByHarness[h] = hProfiles
	}

	cat := OrchestratorCatalog{
		jevProfilePrompt:  reg.Defaults.JevConfig.ProfilePrompt,
		jevModelPrompt:    reg.Defaults.JevConfig.ModelPrompt,
		JevAutoSelect:     policy.JevAutoSelect,
		ModelsByHarness:   modelsByHarness,
		ProfilesByHarness: profilesByHarness,
	}
	if len(modelsByHarness) == 0 && earliestReset != "" {
		cat.EarliestResetTime = earliestReset
	}
	return cat
}

func redactRankedAccountsForFull(in []RankedAccount) []RankedAccount {
	out := make([]RankedAccount, len(in))
	copy(out, in)
	for i := range out {
		out[i].ProxyURL = ""
	}
	return out
}

const jevWorkerLaunchExample = `herdr-pool run --auto --account auto --autonomous --space "$HERDR_POOL_SPACE" --space-id "$HERDR_POOL_SPACE_ID" --cwd <path> --task "..."`

func buildPublicAvailablePayload(catalog OrchestratorCatalog) any {
	if !catalog.JevAutoSelect {
		catalog.Mode = "manual"
		return catalog
	}
	harnesses := make([]string, 0, len(catalog.ModelsByHarness))
	for h := range catalog.ModelsByHarness {
		harnesses = append(harnesses, h)
	}
	sort.Strings(harnesses)

	roleSet := map[string]bool{}
	for _, profs := range catalog.ProfilesByHarness {
		for _, pr := range profs {
			if pr.Name != "" {
				roleSet[pr.Name] = true
			}
		}
	}
	roles := make([]string, 0, len(roleSet))
	for r := range roleSet {
		roles = append(roles, r)
	}
	sort.Strings(roles)

	out := map[string]any{
		"mode":                "jev",
		"jev_auto_select":     true,
		"has_capacity":        len(harnesses) > 0,
		"available_harnesses": harnesses,
		"available_roles":     roles,
		"message":             "JEV auto-selection is ENFORCED for this Space. Leave profile, role, harness, model, effort and account selection to JEV. Launch workers with " + jevWorkerLaunchExample,
	}
	if catalog.EarliestResetTime != "" {
		out["earliest_reset_time"] = catalog.EarliestResetTime
	}
	return out
}

func cmdAvailable(p Paths, args []string) {
	fs := flag.NewFlagSet("available", flag.ExitOnError)
	cwdFlag := fs.String("cwd", "", "working directory or worktree path")
	spaceFlag := fs.String("space", "", "explicit space folder path")
	spaceIDFlag := fs.String("space-id", "", "Herdr Space ID; use its ID-scoped policy")
	harnessFlag := fs.String("harness", "", "optional harness filter ("+supportedHarnessIDs()+")")
	roleFlag := fs.String("role", "", "optional role name filter (e.g. developer, reviewer)")
	modelFlag := fs.String("model", "", "optional model ID filter (with --full)")
	excludeFlag := fs.String("exclude-account", "", "comma-separated account IDs to exclude")
	fullFlag := fs.Bool("full", false, "include admin diagnostics (quotas/accounts/policies); default returns sanitized orchestrator catalog only")
	_ = fs.Parse(args)

	harnessFilter := strings.ToLower(strings.TrimSpace(*harnessFlag))
	if harnessFilter != "" {
		if _, _, ok := findHarnessSpec(harnessFilter); !ok {
			fatal("unsupported harness %q", harnessFilter)
		}
	}
	roleFilter := strings.TrimSpace(*roleFlag)
	modelFilter := strings.TrimSpace(*modelFlag)

	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	ws, err := resolveSpaceWorkspace(p, reg, *cwdFlag, *spaceFlag, *spaceIDFlag, false)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	policy := resolveWorkspacePolicy(reg, st.Profiles, ws)
	snaps := fetchAllQuotaSnapshots(st)
	leases := pruneAndListLeases(p)
	leaseCounts := countLeasesByAccount(leases)

	exclude := map[string]bool{}
	for _, id := range splitCSV(*excludeFlag) {
		exclude[id] = true
	}

	catalog := buildOrchestratorCatalog(reg, st, snaps, policy, harnessFilter, roleFilter, exclude, leaseCounts)
	inOrchestrator := strings.TrimSpace(os.Getenv("HERDR_POOL_ORCHESTRATOR")) == "1"
	if !*fullFlag || (policy.JevAutoSelect && inOrchestrator) {
		printJSON(buildPublicAvailablePayload(catalog))
		return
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
		accountsByHarness[spec.Meta.ID] = redactRankedAccountsForFull(ranked)
		exhaustedByHarness[spec.Meta.ID] = exh
		earliestReset = earliestResetISO(earliestReset, reset)
	}

	out := map[string]any{
		"workspace":            ws,
		"policy":               policy,
		"jev_auto_select":      policy.JevAutoSelect,
		"models_by_harness":    catalog.ModelsByHarness,
		"profiles_by_harness":  catalog.ProfilesByHarness,
		"allowed_profiles":     allowedProfiles,
		"accounts_by_harness":  accountsByHarness,
		"exhausted_by_harness": exhaustedByHarness,
		"active_leases":        leases,
		"earliest_reset_time":  earliestReset,
	}
	if modelFilter != "" || roleFilter != "" {
		cands, candExh, candReset := rankCandidatesForModel(reg, st, snaps, policy, harnessFilter, roleFilter, modelFilter, exclude, leaseCounts)
		if cands == nil {
			cands = []RankedAccount{}
		}
		if candExh == nil {
			candExh = []ExhaustedAccount{}
		}
		out["candidates"] = redactRankedAccountsForFull(cands)
		out["exhausted_candidates"] = candExh
		out["earliest_reset_time"] = candReset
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
	spaceIDFlag := fs.String("space-id", "", "Herdr Space ID; use its ID-scoped policy")
	roleFlag := fs.String("role", "", "role name to match allowed <harness>/<role> profiles (e.g. developer, reviewer)")
	modelFlag := fs.String("model", "", "model ID to route across allowed harnesses/accounts")
	effortFlag := fs.String("effort", "", "optional reasoning effort level to enforce when routing")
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

	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	ws, err := resolveSpaceWorkspace(p, reg, *cwdFlag, *spaceFlag, *spaceIDFlag, false)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	policy := resolveWorkspacePolicy(reg, st.Profiles, ws)
	if policy.JevAutoSelect && strings.TrimSpace(os.Getenv("HERDR_POOL_ORCHESTRATOR")) == "1" {
		fatal("JEV auto-selection is ENFORCED for Space %s: manual account/model picking via `herdr-pool pick` is blocked for orchestrators. Launch workers with `"+jevWorkerLaunchExample+"`.", ws.SpaceKey)
	}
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
	effortQuery := strings.TrimSpace(*effortFlag)
	if modelQuery != "" {
		if resolvedHarness, resolvedModel, resolvedEffort, resolvedPolicy, ok, rerr := resolveGlobalRouterNativeLaunch(p, harnessArg, modelQuery, effortQuery, policy); rerr != nil {
			fatal("%v", rerr)
		} else if ok {
			if harnessArg == "" {
				harnessArg = resolvedHarness
			}
			modelQuery = resolvedModel
			effortQuery = resolvedEffort
			policy = resolvedPolicy
		}
	}
	if modelQuery != "" || roleName != "" {
		ranked, _, earliestReset = rankCandidatesForModelWithEffort(reg, st, snaps, policy, harnessArg, roleName, modelQuery, effortQuery, exclude, leaseCounts)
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
