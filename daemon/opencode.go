package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultOpencodeUsageURL = "https://opencode.ai/zen/go/v1/usage"
	defaultOpencodeAuthPage = "https://opencode.ai/auth"
)

type opencodeWindow struct {
	Status   string  `json:"status"`
	Percent  float64 `json:"percent"`
	ResetsAt string  `json:"resetsAt"`
}

type opencodeUsageBlock struct {
	Rolling *opencodeWindow `json:"rolling"`
	Weekly  *opencodeWindow `json:"weekly"`
	Monthly *opencodeWindow `json:"monthly"`
}

type opencodeUsageResp struct {
	Usage   *opencodeUsageBlock `json:"usage"`
	Rolling *opencodeWindow     `json:"rolling"`
	Weekly  *opencodeWindow     `json:"weekly"`
	Monthly *opencodeWindow     `json:"monthly"`
	Plan    string              `json:"plan"`
	Email   string              `json:"email"`
}

type OpencodeDriver struct {
	slot        SlotConfig
	usageURL    string
	execTimeout time.Duration
	transport   *http.Transport
	httpClient  *http.Client
}

func NewOpencodeDriver(slot SlotConfig, execTimeout time.Duration) *OpencodeDriver {
	transport, client := newSlotHTTPClient(slot.ProxyURL, 20*time.Second)
	return &OpencodeDriver{
		slot:        slot,
		usageURL:    envOr("OPENCODE_USAGE_URL", defaultOpencodeUsageURL),
		execTimeout: execTimeout,
		transport:   transport,
		httpClient:  client,
	}
}

func (d *OpencodeDriver) ProviderName() string {
	return "opencode"
}

func (d *OpencodeDriver) authFilePath() string {
	return filepath.Join(d.slot.Home, ".local", "share", "opencode", "auth.json")
}

func extractOpencodeAuth(path string) (goKey string, providers []string, ok bool) {
	raw, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return "", nil, false
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || len(obj) == 0 {
		return "", nil, false
	}

	extractEntryKey := func(v any) string {
		switch tv := v.(type) {
		case map[string]any:
			for _, f := range []string{"key", "access", "access_token", "token", "apiKey", "api_key"} {
				if s, ok := tv[f].(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		case string:
			return strings.TrimSpace(tv)
		}
		return ""
	}

	for _, pref := range []string{"opencode-go", "opencode", "zen"} {
		if v, exists := obj[pref]; exists {
			if k := extractEntryKey(v); k != "" {
				goKey = k
				break
			}
		}
	}

	for provName, v := range obj {
		if extractEntryKey(v) != "" {
			providers = append(providers, provName)
		}
	}
	sort.Strings(providers)
	return goKey, providers, len(providers) > 0
}

func opencodeWinToBucket(id, name, win string, winSec int64, w *opencodeWindow) *LimitBucket {
	if w == nil {
		return nil
	}
	usedPct := w.Percent
	if usedPct < 0 {
		usedPct = 0
	}
	if usedPct > 100 {
		usedPct = 100
	}
	remFrac := clamp01((100.0 - usedPct) / 100.0)
	remPct := int(math.Round(100.0 - usedPct))
	if remPct < 0 {
		remPct = 0
	}
	if remPct > 100 {
		remPct = 100
	}
	return &LimitBucket{
		ID:                id,
		Name:              name,
		Window:            win,
		WindowSeconds:     winSec,
		RemainingFraction: remFrac,
		RemainingPercent:  remPct,
		ResetTime:         strings.TrimSpace(w.ResetsAt),
	}
}

func (d *OpencodeDriver) buildBYOKSnapshot(now string, plan string, providers []string) UsageSnapshot {
	desc := "Configured providers: " + strings.Join(providers, ", ")
	b := LimitBucket{
		ID:                "opencode_byok",
		Name:              "OpenCode BYOK / Zen",
		Window:            plan,
		RemainingFraction: 1,
		RemainingPercent:  100,
		Description:       desc,
	}
	return UsageSnapshot{
		AccountID:   d.slot.ID,
		AccountName: d.slot.Label,
		Harness:     d.slot.Harness,
		Provider:    d.ProviderName(),
		PlanType:    plan,
		Status:      "ok",
		UpdatedAt:   now,
		Limits: LimitsSummary{
			Primary: &GroupLimits{
				FiveHour: &b,
			},
		},
		Groups: []UsageGroup{
			{
				Name:        "OpenCode (" + strings.ToUpper(plan) + ")",
				Description: desc,
				Buckets:     []LimitBucket{b},
			},
		},
	}
}

func (d *OpencodeDriver) FetchUsage(parent context.Context) UsageSnapshot {
	now := time.Now().UTC().Format(time.RFC3339)
	goKey, providers, hasAuth := extractOpencodeAuth(d.authFilePath())
	if !hasAuth {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "unauthenticated",
			Error:       "not signed in",
			UpdatedAt:   now,
		}
	}

	// Pure BYOK auth.json (no opencode-go/opencode key): account is valid & ready for orchestration
	if goKey == "" {
		return d.buildBYOKSnapshot(now, "byok", providers)
	}

	ctx, cancel := context.WithTimeout(parent, d.execTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.usageURL, nil)
	if err != nil {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "error",
			Error:       truncate("build request: "+err.Error(), 240),
			UpdatedAt:   now,
		}
	}
	req.Header.Set("Authorization", "Bearer "+goKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "opencode-cli/1.0")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		d.transport.CloseIdleConnections()
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "error",
			Error:       truncate("opencode usage request failed: "+err.Error(), 400),
			UpdatedAt:   now,
		}
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rerr != nil {
		d.transport.CloseIdleConnections()
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "error",
			Error:       truncate("opencode usage read failed: "+rerr.Error(), 400),
			UpdatedAt:   now,
		}
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "unauthenticated",
			Error:       fmt.Sprintf("OpenCode API key rejected (HTTP %d) — sign in again", resp.StatusCode),
			UpdatedAt:   now,
		}
	case resp.StatusCode == http.StatusNotFound:
		// OpenCode Zen pay-as-you-go keys or non-Go accounts do not expose /zen/go/v1/usage
		return d.buildBYOKSnapshot(now, "zen", providers)
	case resp.StatusCode == http.StatusTooManyRequests:
		ra := parseRetryAfter(resp.Header.Get("Retry-After"))
		if ra < 2*time.Minute {
			ra = 2 * time.Minute
		}
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "error",
			Error:       fmt.Sprintf("HTTP 429 Too Many Requests (retry after %s)", ra.Round(time.Second)),
			RetryAfter:  ra,
			UpdatedAt:   now,
		}
	case resp.StatusCode != http.StatusOK:
		snippet := strings.TrimSpace(firstLine(string(body)))
		errMsg := fmt.Sprintf("HTTP %d from opencode usage API", resp.StatusCode)
		if snippet != "" && !strings.HasPrefix(strings.ToLower(snippet), "<!doctype") && !strings.HasPrefix(strings.ToLower(snippet), "<html") {
			errMsg += ": " + snippet
		}
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "error",
			Error:       truncate(errMsg, 400),
			UpdatedAt:   now,
		}
	}

	var parsed opencodeUsageResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "error",
			Error:       "invalid JSON from opencode usage API",
			UpdatedAt:   now,
		}
	}

	blk := parsed.Usage
	if blk == nil {
		blk = &opencodeUsageBlock{
			Rolling: parsed.Rolling,
			Weekly:  parsed.Weekly,
			Monthly: parsed.Monthly,
		}
	}

	var primary GroupLimits
	var buckets []LimitBucket

	if b := opencodeWinToBucket("oc_rolling", "5-hour rolling window", "5h", 5*3600, blk.Rolling); b != nil {
		primary.FiveHour = b
		buckets = append(buckets, *b)
	}
	if b := opencodeWinToBucket("oc_weekly", "Weekly window", "weekly", 7*86400, blk.Weekly); b != nil {
		primary.Weekly = b
		buckets = append(buckets, *b)
	}
	if b := opencodeWinToBucket("oc_monthly", "Monthly allowance", "monthly", 30*86400, blk.Monthly); b != nil {
		primary.Monthly = b
		buckets = append(buckets, *b)
	}

	if primary.FiveHour == nil && primary.Weekly == nil && primary.Monthly == nil {
		return d.buildBYOKSnapshot(now, "zen", providers)
	}

	plan := strings.ToLower(strings.TrimSpace(parsed.Plan))
	if plan == "" {
		plan = "go"
	}

	return UsageSnapshot{
		AccountID:   d.slot.ID,
		AccountName: d.slot.Label,
		Harness:     d.slot.Harness,
		Provider:    d.ProviderName(),
		Email:       strings.TrimSpace(parsed.Email),
		PlanType:    plan,
		Status:      "ok",
		UpdatedAt:   now,
		Limits: LimitsSummary{
			Primary: &primary,
		},
		Groups: []UsageGroup{
			{
				Name:    "OpenCode Go",
				Buckets: buckets,
			},
		},
	}
}

func (d *OpencodeDriver) StartAuth(_ context.Context) (AuthStartResult, error) {
	return AuthStartResult{
		URL:       defaultOpencodeAuthPage,
		InputKind: "api_key",
		Hint:      "Paste your OpenCode Go / Zen API key, or paste a full auth.json object (or use Import OAuth for multi-provider BYOK auth.json).",
	}, nil
}

func (d *OpencodeDriver) SubmitAuth(ctx context.Context, value string) (UsageSnapshot, error) {
	val := strings.TrimSpace(value)
	if val == "" {
		return UsageSnapshot{}, errors.New("API key or auth.json content is empty")
	}

	var data []byte
	if strings.HasPrefix(val, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(val), &obj); err != nil || len(obj) == 0 {
			return UsageSnapshot{}, errors.New("invalid auth.json object")
		}
		b, err := json.MarshalIndent(obj, "", "  ")
		if err != nil {
			return UsageSnapshot{}, err
		}
		data = append(b, '\n')
	} else {
		wrapped := map[string]any{
			"opencode-go": map[string]any{
				"type": "api",
				"key":  val,
			},
			"opencode": map[string]any{
				"type": "api",
				"key":  val,
			},
		}
		b, err := json.MarshalIndent(wrapped, "", "  ")
		if err != nil {
			return UsageSnapshot{}, err
		}
		data = append(b, '\n')
	}

	authPath := d.authFilePath()
	prevRaw, prevErr := os.ReadFile(authPath)
	if err := writeFileAtomic(authPath, data, 0o600); err != nil {
		return UsageSnapshot{}, fmt.Errorf("save opencode auth.json: %w", err)
	}

	snap := d.FetchUsage(ctx)
	if snap.Status == "unauthenticated" {
		if prevErr == nil {
			_ = writeFileAtomic(authPath, prevRaw, 0o600)
		} else {
			_ = os.Remove(authPath)
		}
		return snap, errors.New(snap.Error)
	}
	return snap, nil
}

func (d *OpencodeDriver) CancelAuth() {}
