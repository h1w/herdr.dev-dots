package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"herdr-pool/shared/commandcode"
)

type commandCodeIdentity struct {
	User struct {
		Email    string `json:"email"`
		UserName string `json:"userName"`
	} `json:"user"`
	Org struct {
		ID string `json:"id"`
	} `json:"org"`
}

type commandCodeBilling struct {
	Credits *struct {
		PlanID    string  `json:"planId"`
		Monthly   float64 `json:"monthlyCredits"`
		Purchased float64 `json:"purchasedCredits"`
		Free      float64 `json:"freeCredits"`
	} `json:"credits"`
	WindowLimits struct {
		FiveHour *commandCodeWindow `json:"fiveHour"`
		Weekly   *commandCodeWindow `json:"weekly"`
		Monthly  *commandCodeWindow `json:"monthly"`
	} `json:"windowLimits"`
}

type commandCodeWindow struct {
	Used    float64 `json:"used"`
	Cap     float64 `json:"cap"`
	ResetAt int64   `json:"resetAt"` // epoch milliseconds
}

type commandCodeSubscription struct {
	Data *struct {
		PlanID             string `json:"planId"`
		Status             string `json:"status"`
		CurrentPeriodStart string `json:"currentPeriodStart"`
		CurrentPeriodEnd   string `json:"currentPeriodEnd"`
	} `json:"data"`
}

type commandCodeUsageSummary struct {
	TotalCost             float64 `json:"totalCost"`
	TotalMonthlyCredits   float64 `json:"totalMonthlyCredits"`
	TotalPurchasedCredits float64 `json:"totalPurchasedCredits"`
	TotalFreeCredits      float64 `json:"totalFreeCredits"`
	PeriodBasis           string  `json:"periodBasis"`
	PeriodStart           string  `json:"periodStart"`
}

type CommandCodeDriver struct {
	slot        SlotConfig
	apiBase     string
	execTimeout time.Duration
	httpClient  *http.Client
}

func NewCommandCodeDriver(slot SlotConfig, execTimeout time.Duration) *CommandCodeDriver {
	_, client := newSlotHTTPClient(slot.ProxyURL, 25*time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &CommandCodeDriver{slot: slot, apiBase: commandcode.APIBase, execTimeout: execTimeout, httpClient: client}
}

func (d *CommandCodeDriver) ProviderName() string { return commandcode.Provider }

// Keep the retry local to the failed GET. The monitor sees a sanitized
// message and must not repeat all the successful requests in this poll.
var errCommandCodeTransport = errors.New("Command Code network request failed")
var errCommandCodeCanceled = errors.New("Command Code request canceled")

// Never propagate a response body or transport error containing request
// details into the logs, the usage snapshot or an authentication dialog.
func (d *CommandCodeDriver) getJSON(ctx context.Context, endpoint, key string, dst any) (int, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.apiBase+endpoint, nil)
	if err != nil {
		return 0, 0, errors.New("invalid Command Code request")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("User-Agent", "cli")
	req.Header.Set("Accept", "application/json")
	status, retry, err := d.getJSONOnce(req, dst)
	if !errors.Is(err, errCommandCodeTransport) {
		return status, retry, err
	}
	d.httpClient.CloseIdleConnections()
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return 0, 0, errCommandCodeCanceled
	case <-timer.C:
	}
	return d.getJSONOnce(req.Clone(ctx), dst)
}

func (d *CommandCodeDriver) getJSONOnce(req *http.Request, dst any) (int, time.Duration, error) {
	if req.Context().Err() != nil {
		return 0, 0, errCommandCodeCanceled
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return 0, 0, errCommandCodeCanceled
		}
		return 0, 0, errCommandCodeTransport
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), fmt.Errorf("Command Code returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		if req.Context().Err() != nil {
			return 0, 0, errCommandCodeCanceled
		}
		return 0, 0, errCommandCodeTransport
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return resp.StatusCode, 0, errors.New("invalid Command Code response")
	}
	return http.StatusOK, 0, nil
}

func (d *CommandCodeDriver) FetchUsage(ctx context.Context) UsageSnapshot {
	key, _ := commandcode.ReadKey(d.slot.Home)
	return d.fetchUsageWithKey(ctx, key)
}

func (d *CommandCodeDriver) fetchUsageWithKey(parent context.Context, key string) UsageSnapshot {
	snap := UsageSnapshot{
		AccountID: d.slot.ID, AccountName: d.slot.Label, Harness: d.slot.Harness,
		Provider: d.ProviderName(), UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Status: "unauthenticated", Error: "not signed in",
	}
	if key == "" {
		return snap
	}
	ctx, cancel := context.WithTimeout(parent, d.execTimeout)
	defer cancel()
	get := func(path string, dst any) bool {
		status, retry, err := d.getJSON(ctx, path, key, dst)
		if err == nil {
			return true
		}
		snap.Status, snap.Error = "error", err.Error()
		switch status {
		case http.StatusUnauthorized, http.StatusForbidden:
			snap.Status, snap.Error = "unauthenticated", "Command Code rejected the API key"
		case http.StatusTooManyRequests:
			snap.RetryAfter = max(retry, 2*time.Minute)
		}
		return false
	}
	var identity commandCodeIdentity
	if !get("/v1/whoami?limits=1", &identity) {
		return snap
	}
	snap.Email = strings.TrimSpace(identity.User.Email)
	if snap.Email == "" && strings.TrimSpace(identity.User.UserName) == "" {
		snap.Status, snap.Error = "error", "missing user in Command Code identity response"
		return snap
	}

	org := strings.TrimSpace(identity.Org.ID)
	query := ""
	if org != "" {
		query = "?orgId=" + url.QueryEscape(org)
	}
	var bill commandCodeBilling
	if !get("/v1/billing/credits"+query, &bill) {
		return snap
	}
	if c := bill.Credits; c != nil {
		snap.PlanType = commandCodePlan(c.PlanID)
		snap.commandCodeExtraCredits = c.Purchased > 0 || c.Free > 0
		balance := max(0, c.Monthly) + max(0, c.Purchased) + max(0, c.Free)
		snap.RemainingCredits = &balance
	}
	// Subscription accounts can omit planId from the credits response and
	// expose the active billing cycle (start/end) here. A pay-as-you-go key
	// can have credits and no subscription at all, so failures are non-fatal.
	var sub commandCodeSubscription
	subCtx, cancelSub := context.WithTimeout(ctx, 5*time.Second)
	_, _, subErr := d.getJSON(subCtx, "/v1/billing/subscriptions"+query, key, &sub)
	cancelSub()
	subActive := false
	var periodStart, periodEnd string
	if subErr == nil && sub.Data != nil && (sub.Data.Status == "active" || sub.Data.Status == "trialing") {
		subActive = true
		if snap.PlanType == "" {
			snap.PlanType = commandCodePlan(sub.Data.PlanID)
		}
		periodStart = strings.TrimSpace(sub.Data.CurrentPeriodStart)
		periodEnd = strings.TrimSpace(sub.Data.CurrentPeriodEnd)
	}
	switch snap.PlanType {
	case "individual-go", "individual-go-v1":
		snap.Status, snap.Error = "error", "Command Code Go does not include Provider API access"
		return snap
	}
	// Command Code reports 5h/weekly pacing in windowLimits, while monthly
	// allowance is tracked via remaining monthlyCredits plus billing-period
	// consumption from /v1/usage/summary.
	var summary commandCodeUsageSummary
	summaryOK := false
	if (bill.WindowLimits.Monthly == nil || bill.WindowLimits.Monthly.Cap <= 0) && (bill.Credits != nil || subActive) {
		params := url.Values{}
		if org != "" {
			params.Set("orgId", org)
		}
		if periodStart != "" {
			params.Set("since", periodStart)
		}
		summaryPath := "/v1/usage/summary"
		if encoded := params.Encode(); encoded != "" {
			summaryPath += "?" + encoded
		}
		sumCtx, cancelSum := context.WithTimeout(ctx, 5*time.Second)
		_, _, sumErr := d.getJSON(sumCtx, summaryPath, key, &summary)
		cancelSum()
		summaryOK = sumErr == nil
	}
	snap.Status, snap.Error = "ok", ""
	group := UsageGroup{Name: "Command Code"}
	bucket := func(id, label string, seconds int64, window *commandCodeWindow) *LimitBucket {
		if window == nil || window.Cap <= 0 {
			return nil
		}
		remaining := clamp01(1 - window.Used/window.Cap)
		b := LimitBucket{
			ID: "cc_" + id, Name: label, Window: id, WindowSeconds: seconds,
			RemainingFraction: remaining, RemainingPercent: int(math.Round(100 * remaining)),
		}
		if window.ResetAt > 0 {
			b.ResetTime = time.UnixMilli(window.ResetAt).UTC().Format(time.RFC3339)
		}
		group.Buckets = append(group.Buckets, b)
		return &b
	}
	monthly := commandCodeMonthlyBucket(bill, snap.PlanType, subActive, periodEnd, summary, summaryOK)
	limits := GroupLimits{
		FiveHour: bucket("5h", "5-Hour Window", 5*3600, bill.WindowLimits.FiveHour),
		Weekly:   bucket("weekly", "Weekly Window", 7*86400, bill.WindowLimits.Weekly),
		Monthly:  monthly,
	}
	if monthly != nil {
		group.Buckets = append(group.Buckets, *monthly)
	}
	if len(group.Buckets) > 0 {
		snap.Limits.Primary = &limits
		snap.Groups = []UsageGroup{group}
	}
	return snap
}

func commandCodeMonthlyBucket(bill commandCodeBilling, planType string, subActive bool, periodEnd string, summary commandCodeUsageSummary, summaryOK bool) *LimitBucket {
	resetISO := ""
	if periodEnd != "" {
		if ts, err := time.Parse(time.RFC3339Nano, periodEnd); err == nil {
			resetISO = ts.UTC().Format(time.RFC3339)
		}
	}
	if w := bill.WindowLimits.Monthly; w != nil && w.Cap > 0 {
		remaining := clamp01(1 - w.Used/w.Cap)
		b := LimitBucket{
			ID: "cc_monthly", Name: "Monthly Window", Window: "monthly", WindowSeconds: 30 * 86400,
			RemainingFraction: remaining, RemainingPercent: int(math.Round(100 * remaining)),
			ResetTime: resetISO,
		}
		if w.ResetAt > 0 {
			b.ResetTime = time.UnixMilli(w.ResetAt).UTC().Format(time.RFC3339)
		}
		return &b
	}
	if bill.Credits == nil && !subActive {
		return nil
	}
	var monthlyRem float64
	hasExtra := false
	if bill.Credits != nil {
		monthlyRem = max(0, bill.Credits.Monthly)
		hasExtra = bill.Credits.Purchased > 0 || bill.Credits.Free > 0
	}
	monthlyUsed := 0.0
	if summaryOK {
		monthlyUsed = max(0, summary.TotalMonthlyCredits)
		if monthlyUsed == 0 && summary.TotalCost > 0 &&
			summary.TotalPurchasedCredits == 0 && summary.TotalFreeCredits == 0 && !hasExtra {
			monthlyUsed = summary.TotalCost
		}
	}
	planCap := 0.0
	if subActive || planType != "" {
		planCap = commandCodePlanMonthlyCredits[planType]
	}
	var capCredits float64
	switch {
	case summaryOK && strings.EqualFold(strings.TrimSpace(summary.PeriodBasis), "billing-period") && monthlyRem+monthlyUsed > 0:
		capCredits = monthlyRem + monthlyUsed
	case planCap > 0 || monthlyRem+monthlyUsed > 0:
		capCredits = max(planCap, monthlyRem+monthlyUsed)
	default:
		return nil
	}
	if capCredits <= 0 {
		return nil
	}
	remaining := clamp01(monthlyRem / capCredits)
	return &LimitBucket{
		ID: "cc_monthly", Name: "Monthly Window", Window: "monthly", WindowSeconds: 30 * 86400,
		RemainingFraction: remaining, RemainingPercent: int(math.Round(100 * remaining)),
		ResetTime: resetISO,
	}
}

func (d *CommandCodeDriver) StartAuth(context.Context) (AuthStartResult, error) {
	return AuthStartResult{
		URL: "https://commandcode.ai/settings/keys", InputKind: "api_key", AuthProvider: d.ProviderName(),
		Hint: "Paste your Command Code API key.",
	}, nil
}

func (d *CommandCodeDriver) SubmitAuth(ctx context.Context, value string) (UsageSnapshot, error) {
	normalized, key, err := commandcode.ParseAuth([]byte(value))
	if err != nil {
		return UsageSnapshot{}, err
	}
	// Check the candidate first so a typo never replaces a working vault.
	snap := d.fetchUsageWithKey(ctx, key)
	if snap.Status != "ok" {
		return snap, errors.New(snap.Error)
	}
	if err := writeFileAtomic(filepath.Join(d.slot.Home, commandcode.AuthPath), normalized, 0o600); err != nil {
		return UsageSnapshot{}, fmt.Errorf("save Command Code credential: %w", err)
	}
	return snap, nil
}

func (d *CommandCodeDriver) CancelAuth() {}
