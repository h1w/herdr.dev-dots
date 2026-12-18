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
	defaultOpencodeUsageURL     = "https://opencode.ai/zen/go/v1/usage"
	defaultOpencodeGoModelsURL  = "https://opencode.ai/zen/go/v1/models"
	defaultOpencodeZenModelsURL = "https://opencode.ai/zen/v1/models"
	defaultOpencodeAuthPage     = "https://opencode.ai/auth"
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
	slot         SlotConfig
	usageURL     string
	goModelsURL  string
	zenModelsURL string
	execTimeout  time.Duration
	transport    *http.Transport
	httpClient   *http.Client
}

func NewOpencodeDriver(slot SlotConfig, execTimeout time.Duration) *OpencodeDriver {
	transport, client := newSlotHTTPClient(slot.ProxyURL, 25*time.Second)
	return &OpencodeDriver{
		slot:         slot,
		usageURL:     envOr("OPENCODE_USAGE_URL", defaultOpencodeUsageURL),
		goModelsURL:  envOr("OPENCODE_GO_MODELS_URL", defaultOpencodeGoModelsURL),
		zenModelsURL: envOr("OPENCODE_ZEN_MODELS_URL", defaultOpencodeZenModelsURL),
		execTimeout:  execTimeout,
		transport:    transport,
		httpClient:   client,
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

// parseOpencodeInputModalities extracts the optional OpenCode modalities.input
// list without letting malformed metadata fail the rest of the catalog.
func parseOpencodeInputModalities(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var modalities struct {
		Input []string `json:"input"`
	}
	if err := json.Unmarshal(raw, &modalities); err != nil {
		return nil
	}
	seen := map[string]bool{}
	var result []string
	for _, value := range modalities.Input {
		value = strings.ToLower(strings.TrimSpace(value))
		switch {
		case value == "text":
		case value == "image" || (strings.HasPrefix(value, "image/") && len(value) > len("image/")):
			value = "image"
		default:
			continue
		}
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

func parseOpencodeModelsPayload(body []byte, defaultGroup string, splitFreeGroup bool) ([]ModelInfo, error) {
	var parsed struct {
		Data []struct {
			ID          string          `json:"id"`
			Name        string          `json:"name"`
			Type        string          `json:"type"`
			Description string          `json:"description"`
			Modalities  json.RawMessage `json:"modalities"`
			Limit       *struct {
				Context int64 `json:"context"`
				Output  int64 `json:"output"`
			} `json:"limit"`
			Capabilities *struct {
				Reasoning *struct {
					Supported bool     `json:"supported"`
					Effort    []string `json:"effort"`
				} `json:"reasoning"`
			} `json:"capabilities"`
			Cost *struct {
				Text *struct {
					Input *struct {
						Price *float64 `json:"price"`
						Cache *struct {
							Read *float64 `json:"read"`
						} `json:"cache"`
					} `json:"input"`
					Output *struct {
						Price *float64 `json:"price"`
					} `json:"output"`
				} `json:"text"`
				Multipliers []struct {
					When   json.RawMessage `json:"when"`
					Factor json.RawMessage `json:"factor"`
				} `json:"multipliers"`
			} `json:"cost"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var freeList []ModelInfo
	var paidList []ModelInfo

	for _, it := range parsed.Data {
		id := strings.TrimSpace(it.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(it.Name)
		if name == "" {
			name = id
		}
		mi := ModelInfo{
			ID:          id,
			Name:        name,
			Type:        strings.TrimSpace(it.Type),
			Group:       defaultGroup,
			Description: strings.TrimSpace(it.Description),
		}
		mi.InputModalities = parseOpencodeInputModalities(it.Modalities)
		if it.Limit != nil {
			mi.ContextWindow = it.Limit.Context
			mi.MaxOutputTokens = it.Limit.Output
		}
		if it.Capabilities != nil && it.Capabilities.Reasoning != nil && len(it.Capabilities.Reasoning.Effort) > 0 {
			seenLvl := map[string]bool{}
			for _, lv := range it.Capabilities.Reasoning.Effort {
				e := strings.ToLower(strings.TrimSpace(lv))
				if e != "" && !seenLvl[e] {
					seenLvl[e] = true
					mi.ReasoningLevels = append(mi.ReasoningLevels, e)
				}
			}
		}
		if it.Cost != nil {
			if it.Cost.Text != nil {
				if it.Cost.Text.Input != nil && it.Cost.Text.Input.Price != nil {
					v := *it.Cost.Text.Input.Price
					mi.InputPricePer1M = &v
					if it.Cost.Text.Input.Cache != nil && it.Cost.Text.Input.Cache.Read != nil {
						cv := *it.Cost.Text.Input.Cache.Read
						mi.CacheReadPer1M = &cv
					}
				}
				if it.Cost.Text.Output != nil && it.Cost.Text.Output.Price != nil {
					v := *it.Cost.Text.Output.Price
					mi.OutputPricePer1M = &v
				}
			}
			if mi.InputPricePer1M != nil && mi.OutputPricePer1M != nil {
				isFree := *mi.InputPricePer1M == 0 && *mi.OutputPricePer1M == 0
				mi.IsFree = &isFree
			}
			var maxPeakMult float64
			for _, m := range it.Cost.Multipliers {
				// Only surface automatic peak-hour multipliers (utc_hours / utc_days) as Peak Nx;
				// skip opt-in batch/flex/priority service_tier multipliers.
				if !strings.Contains(string(m.When), "utc_") {
					continue
				}
				var f float64
				if json.Unmarshal(m.Factor, &f) == nil && f > maxPeakMult {
					maxPeakMult = f
				}
			}
			if maxPeakMult > 1 {
				if maxPeakMult == float64(int(maxPeakMult)) {
					mi.CostNote = fmt.Sprintf("Peak %dx", int(maxPeakMult))
				} else {
					mi.CostNote = fmt.Sprintf("Peak %.1fx", maxPeakMult)
				}
			}
		}

		if mi.IsFree != nil && *mi.IsFree {
			if splitFreeGroup {
				mi.Group = defaultGroup + " · Free"
			}
			freeList = append(freeList, mi)
		} else {
			paidList = append(paidList, mi)
		}
	}

	sort.Slice(freeList, func(i, j int) bool { return strings.ToLower(freeList[i].Name) < strings.ToLower(freeList[j].Name) })
	sort.Slice(paidList, func(i, j int) bool { return strings.ToLower(paidList[i].Name) < strings.ToLower(paidList[j].Name) })
	return append(freeList, paidList...), nil
}

func (d *OpencodeDriver) fetchOpencodeModelEndpoint(ctx context.Context, endpoint, apiKey, group string, splitFree bool) ([]ModelInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "opencode-cli/1.0")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		d.transport.CloseIdleConnections()
		return nil, err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if rerr != nil {
		d.transport.CloseIdleConnections()
		return nil, rerr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, endpoint)
	}
	return parseOpencodeModelsPayload(body, group, splitFree)
}

func (d *OpencodeDriver) FetchModels(parent context.Context) ([]ModelInfo, error) {
	goKey, providers, hasAuth := extractOpencodeAuth(d.authFilePath())
	if !hasAuth {
		return nil, errors.New("not signed in")
	}

	hasGo := false
	hasZen := false
	for _, p := range providers {
		switch strings.ToLower(p) {
		case "opencode-go":
			hasGo = true
		case "opencode", "zen":
			hasZen = true
		}
	}

	var zenFree []ModelInfo
	var zenPaid []ModelInfo
	var goModels []ModelInfo
	var lastErr error

	if hasZen || goKey != "" {
		models, err := d.fetchOpencodeModelEndpoint(parent, d.zenModelsURL, goKey, "OpenCode Zen", true)
		if err != nil {
			lastErr = err
		} else {
			for _, m := range models {
				if m.IsFree != nil && *m.IsFree {
					zenFree = append(zenFree, m)
				} else {
					zenPaid = append(zenPaid, m)
				}
			}
		}
	}

	if hasGo && goKey != "" {
		models, err := d.fetchOpencodeModelEndpoint(parent, d.goModelsURL, goKey, "OpenCode Go", false)
		if err != nil {
			lastErr = err
		} else {
			goModels = models
		}
	}

	out := make([]ModelInfo, 0, len(zenFree)+len(goModels)+len(zenPaid))
	out = append(out, zenFree...)
	out = append(out, goModels...)
	out = append(out, zenPaid...)

	if len(out) == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, errors.New("no models returned for OpenCode account")
	}
	return out, nil
}
