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
	"strings"
	"time"

	"herdr-pool/shared/zcodecatalog"
)

const (
	defaultZcodeUsageURL        = "https://api.z.ai/api/monitor/usage/quota/limit"
	defaultBigModelUsageURL     = "https://open.bigmodel.cn/api/monitor/usage/quota/limit"
	defaultZcodeAnthropicURL    = "https://api.z.ai/api/anthropic"
	defaultZcodeModelsURL       = "https://api.z.ai/api/anthropic/v1/models"
	defaultZcodeCodingModelsURL = "https://api.z.ai/api/coding/paas/v4/models"
	defaultBigModelModelsURL    = "https://open.bigmodel.cn/api/anthropic/v1/models"
	defaultZcodeAPIKeyPage      = "https://z.ai/manage-apikey/apikey-list"
)

type zcodeLimitItem struct {
	Type          string  `json:"type"`
	Unit          int     `json:"unit"`
	Number        int     `json:"number"`
	Usage         float64 `json:"usage"`
	CurrentValue  float64 `json:"currentValue"`
	Remaining     float64 `json:"remaining"`
	Percentage    float64 `json:"percentage"`
	NextResetTime int64   `json:"nextResetTime"`
}

type zcodeQuotaResp struct {
	Code    int    `json:"code"`
	Msg     string `json:"msg"`
	Message string `json:"message"`
	Success *bool  `json:"success"`
	Data    *struct {
		Level  string           `json:"level"`
		Limits []zcodeLimitItem `json:"limits"`
	} `json:"data"`
}

type ZcodeDriver struct {
	slot        SlotConfig
	usageURL    string
	modelsURL   string
	execTimeout time.Duration
	transport   *http.Transport
	httpClient  *http.Client
}

func NewZcodeDriver(slot SlotConfig, execTimeout time.Duration) *ZcodeDriver {
	transport, client := newSlotHTTPClient(slot.ProxyURL, 20*time.Second)
	return &ZcodeDriver{
		slot:        slot,
		usageURL:    strings.TrimSpace(os.Getenv("ZCODE_USAGE_URL")),
		modelsURL:   strings.TrimSpace(os.Getenv("ZCODE_MODELS_URL")),
		execTimeout: execTimeout,
		transport:   transport,
		httpClient:  client,
	}
}

func (d *ZcodeDriver) ProviderName() string {
	return "zai-glm"
}

func (d *ZcodeDriver) configFilePath() string {
	return filepath.Join(d.slot.Home, ".zcode", "cli", "config.json")
}

func (d *ZcodeDriver) credsFilePath() string {
	return filepath.Join(d.slot.Home, ".zcode", "v2", "credentials.json")
}

func extractZcodeCredentials(home string) (apiKey string, baseURL string, email string) {
	// 1. Primary: ~/.zcode/cli/config.json
	if raw, err := os.ReadFile(filepath.Join(home, ".zcode", "cli", "config.json")); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil && obj != nil {
			if e, ok := obj["email"].(string); ok {
				email = strings.TrimSpace(e)
			}
			// Native ZCode format: provider.zai.options.apiKey / baseURL
			if provs, ok := obj["provider"].(map[string]any); ok {
				for _, pref := range []string{"zai", "glm", "bigmodel"} {
					if pm, ok := provs[pref].(map[string]any); ok {
						if opts, ok := pm["options"].(map[string]any); ok {
							if k, ok := opts["apiKey"].(string); ok && strings.TrimSpace(k) != "" {
								apiKey = strings.TrimSpace(k)
							}
							if u, ok := opts["baseURL"].(string); ok && strings.TrimSpace(u) != "" {
								baseURL = strings.TrimSpace(u)
							}
						}
						if apiKey != "" {
							break
						}
					}
				}
				// Fallback to first provider entry with an apiKey
				if apiKey == "" {
					for _, pv := range provs {
						pm, ok := pv.(map[string]any)
						if !ok {
							continue
						}
						if opts, ok := pm["options"].(map[string]any); ok {
							if k, ok := opts["apiKey"].(string); ok && strings.TrimSpace(k) != "" {
								apiKey = strings.TrimSpace(k)
								if u, ok := opts["baseURL"].(string); ok && strings.TrimSpace(u) != "" {
									baseURL = strings.TrimSpace(u)
								}
								break
							}
						}
					}
				}
			}
			// Top-level fallback keys
			if apiKey == "" {
				for _, keyName := range []string{"api_key", "apiKey", "ZAI_API_KEY", "GLM_API_KEY"} {
					if k, ok := obj[keyName].(string); ok && strings.TrimSpace(k) != "" {
						apiKey = strings.TrimSpace(k)
						break
					}
				}
			}
			if baseURL == "" {
				for _, keyName := range []string{"base_url", "baseURL"} {
					if u, ok := obj[keyName].(string); ok && strings.TrimSpace(u) != "" {
						baseURL = strings.TrimSpace(u)
						break
					}
				}
			}
		}
	}

	// 2. Fallback: ~/.zcode/v2/credentials.json
	if apiKey == "" {
		if raw, err := os.ReadFile(filepath.Join(home, ".zcode", "v2", "credentials.json")); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			var obj map[string]any
			if json.Unmarshal(raw, &obj) == nil && obj != nil {
				if email == "" {
					if e, ok := obj["email"].(string); ok {
						email = strings.TrimSpace(e)
					}
				}
				for _, keyName := range []string{"api_key", "apiKey", "zcodejwttoken", "access_token", "token", "oauth:zai:access_token", "oauth:bigmodel:access_token", "oauth:zai_cn:access_token"} {
					if k, ok := obj[keyName].(string); ok && strings.TrimSpace(k) != "" {
						apiKey = strings.TrimSpace(k)
						if baseURL == "" && strings.Contains(keyName, "bigmodel") {
							baseURL = "https://open.bigmodel.cn/api/anthropic"
						}
						break
					}
				}
				// ZCode v0.18+ standalone manual API key format:
				// account-provider:coding-plan:account:<zai|bigmodel>-individual-coding-plan:account:<id>:api-key
				if apiKey == "" {
					for k, v := range obj {
						if strings.HasPrefix(k, "account-provider:coding-plan:") && strings.HasSuffix(k, ":api-key") {
							if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
								apiKey = strings.TrimSpace(s)
								if baseURL == "" && strings.Contains(strings.ToLower(k), "bigmodel") {
									baseURL = "https://open.bigmodel.cn/api/anthropic"
								}
								break
							}
						}
					}
				}
				if baseURL == "" {
					for _, keyName := range []string{"base_url", "baseURL"} {
						if u, ok := obj[keyName].(string); ok && strings.TrimSpace(u) != "" {
							baseURL = strings.TrimSpace(u)
							break
						}
					}
				}
			}
		}
	}
	return apiKey, baseURL, email
}

func (d *ZcodeDriver) resolveUsageURL(baseURL string) string {
	if d.usageURL != "" {
		return d.usageURL
	}
	if strings.Contains(strings.ToLower(baseURL), "bigmodel.cn") {
		return defaultBigModelUsageURL
	}
	return defaultZcodeUsageURL
}

func formatResetMillis(ts int64) string {
	if ts <= 0 {
		return ""
	}
	// Distinguish seconds vs milliseconds
	if ts < 1_000_000_000_000 {
		return time.Unix(ts, 0).UTC().Format(time.RFC3339)
	}
	return time.UnixMilli(ts).UTC().Format(time.RFC3339)
}

func (d *ZcodeDriver) FetchUsage(parent context.Context) UsageSnapshot {
	now := time.Now().UTC().Format(time.RFC3339)
	apiKey, baseURL, email := extractZcodeCredentials(d.slot.Home)
	if apiKey == "" {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "unauthenticated",
			Error:       "not signed in",
			UpdatedAt:   now,
		}
	}

	ctx, cancel := context.WithTimeout(parent, d.execTimeout)
	defer cancel()

	endpoint := d.resolveUsageURL(baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "error",
			Error:       truncate("build request: "+err.Error(), 240),
			UpdatedAt:   now,
		}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "zcode-cli/1.0")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		d.transport.CloseIdleConnections()
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "error",
			Error:       truncate("z.ai quota request failed: "+err.Error(), 400),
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
			Email:       email,
			Status:      "error",
			Error:       truncate("z.ai quota read failed: "+rerr.Error(), 400),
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
			Email:       email,
			Status:      "unauthenticated",
			Error:       fmt.Sprintf("Z.AI API key rejected (HTTP %d) — sign in again", resp.StatusCode),
			UpdatedAt:   now,
		}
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
			Email:       email,
			Status:      "error",
			Error:       fmt.Sprintf("HTTP 429 Too Many Requests (retry after %s)", ra.Round(time.Second)),
			RetryAfter:  ra,
			UpdatedAt:   now,
		}
	case resp.StatusCode != http.StatusOK:
		snippet := strings.TrimSpace(firstLine(string(body)))
		errMsg := fmt.Sprintf("HTTP %d from z.ai quota API", resp.StatusCode)
		if snippet != "" && !strings.HasPrefix(strings.ToLower(snippet), "<!doctype") && !strings.HasPrefix(strings.ToLower(snippet), "<html") {
			errMsg += ": " + snippet
		}
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "error",
			Error:       truncate(errMsg, 400),
			UpdatedAt:   now,
		}
	}

	var parsed zcodeQuotaResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "error",
			Error:       "invalid JSON from z.ai quota API",
			UpdatedAt:   now,
		}
	}

	if (parsed.Code != 0 && parsed.Code != 200) || (parsed.Success != nil && !*parsed.Success) {
		msg := strings.TrimSpace(parsed.Msg)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Message)
		}
		if msg == "" {
			msg = fmt.Sprintf("API code %d", parsed.Code)
		}
		status := "error"
		if parsed.Code == 401 || parsed.Code == 403 || parsed.Code == 1001 || strings.Contains(strings.ToLower(msg), "unauthorized") || strings.Contains(strings.ToLower(msg), "token") {
			status = "unauthenticated"
		}
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      status,
			Error:       truncate("Z.AI API: "+msg, 300),
			UpdatedAt:   now,
		}
	}

	plan := ""
	var primary GroupLimits
	var tokenBuckets []LimitBucket
	var toolBuckets []LimitBucket

	if parsed.Data != nil {
		plan = strings.ToLower(strings.TrimSpace(parsed.Data.Level))
		for idx, item := range parsed.Data.Limits {
			usedPct := item.Percentage
			if usedPct == 0 && item.Usage > 0 && item.CurrentValue > 0 {
				usedPct = (item.CurrentValue / item.Usage) * 100.0
			}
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
			resetISO := formatResetMillis(item.NextResetTime)

			typ := strings.ToUpper(strings.TrimSpace(item.Type))
			isQuotaLimit := typ == "TOKENS_LIMIT" || typ == "CREDIT_LIMIT"
			desc := ""
			if item.Usage > 0 {
				if typ == "CREDIT_LIMIT" {
					desc = fmt.Sprintf("%.0f / %.0f credits used", item.CurrentValue, item.Usage)
				} else {
					desc = fmt.Sprintf("%.0f / %.0f used", item.CurrentValue, item.Usage)
				}
			}
			switch {
			case isQuotaLimit && item.Unit == 3:
				b := LimitBucket{
					ID:                "zai_5h",
					Name:              "5-hour quota",
					Window:            "5h",
					WindowSeconds:     5 * 3600,
					RemainingFraction: remFrac,
					RemainingPercent:  remPct,
					ResetTime:         resetISO,
					Description:       desc,
				}
				primary.FiveHour = &b
				tokenBuckets = append(tokenBuckets, b)
			case isQuotaLimit && item.Unit == 6:
				b := LimitBucket{
					ID:                "zai_weekly",
					Name:              "Weekly quota",
					Window:            "weekly",
					WindowSeconds:     7 * 86400,
					RemainingFraction: remFrac,
					RemainingPercent:  remPct,
					ResetTime:         resetISO,
					Description:       desc,
				}
				primary.Weekly = &b
				tokenBuckets = append(tokenBuckets, b)
			case isQuotaLimit && item.Unit == 5:
				b := LimitBucket{
					ID:                "zai_monthly",
					Name:              "Monthly quota",
					Window:            "monthly",
					WindowSeconds:     30 * 86400,
					RemainingFraction: remFrac,
					RemainingPercent:  remPct,
					ResetTime:         resetISO,
					Description:       desc,
				}
				primary.Monthly = &b
				tokenBuckets = append(tokenBuckets, b)
			case typ == "TIME_LIMIT":
				b := LimitBucket{
					ID:                fmt.Sprintf("zai_mcp_%d", idx),
					Name:              "MCP / Monthly tools",
					Window:            "mcp",
					RemainingFraction: remFrac,
					RemainingPercent:  remPct,
					ResetTime:         resetISO,
					Description:       desc,
				}
				toolBuckets = append(toolBuckets, b)
			default:
				win := fmt.Sprintf("u%d", item.Unit)
				name := fmt.Sprintf("%s (unit %d)", typ, item.Unit)
				if isQuotaLimit && primary.FiveHour == nil {
					win = "5h"
					name = "5-hour quota"
				} else if isQuotaLimit && primary.Weekly == nil {
					win = "weekly"
					name = "Weekly quota"
				}
				b := LimitBucket{
					ID:                fmt.Sprintf("zai_%s_%d", win, idx),
					Name:              name,
					Window:            win,
					RemainingFraction: remFrac,
					RemainingPercent:  remPct,
					ResetTime:         resetISO,
					Description:       desc,
				}
				if win == "5h" && primary.FiveHour == nil {
					primary.FiveHour = &b
				} else if win == "weekly" && primary.Weekly == nil {
					primary.Weekly = &b
				}
				tokenBuckets = append(tokenBuckets, b)
			}
		}
	}

	if primary.FiveHour == nil && primary.Weekly == nil && len(toolBuckets) > 0 {
		b := toolBuckets[0]
		primary.FiveHour = &b
	}
	if primary.FiveHour == nil && primary.Weekly == nil {
		// Authenticated account on pay-as-you-go or empty limits array
		b := LimitBucket{
			ID:                "zai_api",
			Name:              "Z.AI API key",
			Window:            "api",
			RemainingFraction: 1,
			RemainingPercent:  100,
			Description:       "No active coding-plan rolling limits reported",
		}
		primary.FiveHour = &b
		tokenBuckets = append(tokenBuckets, b)
	}

	var groups []UsageGroup
	if len(tokenBuckets) > 0 {
		gName := "GLM Coding Plan"
		if plan != "" {
			gName = fmt.Sprintf("GLM Coding Plan (%s)", strings.ToUpper(plan))
		}
		groups = append(groups, UsageGroup{
			Name:    gName,
			Buckets: tokenBuckets,
		})
	}
	if len(toolBuckets) > 0 {
		groups = append(groups, UsageGroup{
			Name:    "MCP & Search Quota",
			Buckets: toolBuckets,
		})
	}

	return UsageSnapshot{
		AccountID:   d.slot.ID,
		AccountName: d.slot.Label,
		Harness:     d.slot.Harness,
		Provider:    d.ProviderName(),
		Email:       email,
		PlanType:    plan,
		Status:      "ok",
		UpdatedAt:   now,
		Limits: LimitsSummary{
			Primary: &primary,
		},
		Groups: groups,
	}
}

func (d *ZcodeDriver) StartAuth(_ context.Context) (AuthStartResult, error) {
	return AuthStartResult{
		URL:       defaultZcodeAPIKeyPage,
		InputKind: "api_key",
		Hint:      "Use API Keys → Personal Coding Plan for your Z.AI key. Standard keys may show quota yet fail with code 1113. For BigModel CN, paste JSON {\"api_key\":\"...\",\"base_url\":\"https://open.bigmodel.cn/api/anthropic\"}.",
	}, nil
}

func buildZcodeConfigJSON(apiKey, baseURL string) ([]byte, error) {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultZcodeAnthropicURL
	}
	cfg := map[string]any{
		"provider": map[string]any{
			"zai": map[string]any{
				"name": "Z.AI Coding Plan",
				"kind": "anthropic",
				"options": map[string]any{
					"baseURL": baseURL,
					"apiKey":  apiKey,
				},
			},
		},
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func (d *ZcodeDriver) SubmitAuth(ctx context.Context, value string) (UsageSnapshot, error) {
	val := strings.TrimSpace(value)
	if val == "" {
		return UsageSnapshot{}, errors.New("API key is empty")
	}

	var data []byte
	var err error
	if strings.HasPrefix(val, "{") {
		var obj map[string]any
		if jerr := json.Unmarshal([]byte(val), &obj); jerr != nil || obj == nil {
			return UsageSnapshot{}, errors.New("invalid JSON payload")
		}
		if _, hasProv := obj["provider"]; hasProv {
			data = append([]byte(val), '\n')
		} else {
			key := ""
			for _, k := range []string{"api_key", "apiKey", "ZAI_API_KEY", "GLM_API_KEY"} {
				if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
					key = strings.TrimSpace(v)
					break
				}
			}
			if key == "" {
				return UsageSnapshot{}, errors.New("JSON must contain \"api_key\" or \"provider\"")
			}
			bu := ""
			for _, k := range []string{"base_url", "baseURL"} {
				if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
					bu = strings.TrimSpace(v)
					break
				}
			}
			data, err = buildZcodeConfigJSON(key, bu)
			if err != nil {
				return UsageSnapshot{}, err
			}
		}
	} else {
		data, err = buildZcodeConfigJSON(val, "")
		if err != nil {
			return UsageSnapshot{}, err
		}
	}

	cfgPath := d.configFilePath()
	prevRaw, prevErr := os.ReadFile(cfgPath)
	if err := writeFileAtomic(cfgPath, data, 0o600); err != nil {
		return UsageSnapshot{}, fmt.Errorf("save zcode config: %w", err)
	}

	snap := d.FetchUsage(ctx)
	if snap.Status == "unauthenticated" {
		if prevErr == nil {
			_ = writeFileAtomic(cfgPath, prevRaw, 0o600)
		} else {
			_ = os.Remove(cfgPath)
		}
		return snap, errors.New(snap.Error)
	}
	return snap, nil
}

func (d *ZcodeDriver) CancelAuth() {}

func (d *ZcodeDriver) resolveModelsURLs(baseURL string) []string {
	if d.modelsURL != "" {
		return []string{d.modelsURL}
	}
	if strings.Contains(strings.ToLower(baseURL), "bigmodel.cn") {
		return []string{defaultBigModelModelsURL, "https://open.bigmodel.cn/api/coding/paas/v4/models"}
	}
	return []string{defaultZcodeModelsURL, defaultZcodeCodingModelsURL}
}

func parseZcodeModelsPayload(body []byte) ([]ModelInfo, error) {
	var parsed struct {
		Data []struct {
			ID               string   `json:"id"`
			DisplayName      string   `json:"display_name"`
			Name             string   `json:"name"`
			CreatedAt        string   `json:"created_at"`
			Created          int64    `json:"created"`
			ReasoningLevels  []string `json:"reasoning_levels"`
			ReasoningDefault string   `json:"reasoning_default"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]ModelInfo, 0, len(parsed.Data))
	// Reverse order so newest GLM versions appear at top
	for i := len(parsed.Data) - 1; i >= 0; i-- {
		it := parsed.Data[i]
		id := strings.TrimSpace(it.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(it.DisplayName)
		if name == "" {
			name = strings.TrimSpace(it.Name)
		}
		if name == "" {
			name = id
		}
		id, reasoningLevels, reasoningDefault := zcodecatalog.Apply(id, name, it.ReasoningLevels, it.ReasoningDefault)
		out = append(out, ModelInfo{
			ID:               id,
			Name:             name,
			ReasoningDefault: reasoningDefault,
			ReasoningLevels:  reasoningLevels,
		})
	}
	return out, nil
}

func (d *ZcodeDriver) FetchModels(parent context.Context) ([]ModelInfo, error) {
	apiKey, baseURL, _ := extractZcodeCredentials(d.slot.Home)
	if apiKey == "" {
		return nil, errors.New("not signed in")
	}
	var lastErr error
	for _, endpoint := range d.resolveModelsURLs(baseURL) {
		req, err := http.NewRequestWithContext(parent, http.MethodGet, endpoint, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "zcode-cli/1.0")

		resp, err := d.httpClient.Do(req)
		if err != nil {
			d.transport.CloseIdleConnections()
			lastErr = err
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			d.transport.CloseIdleConnections()
			lastErr = rerr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("HTTP %d from z.ai models API", resp.StatusCode)
			continue
		}
		models, perr := parseZcodeModelsPayload(body)
		if perr != nil {
			lastErr = perr
			continue
		}
		if len(models) > 0 {
			return models, nil
		}
		lastErr = errors.New("z.ai models API returned empty list")
	}
	if lastErr == nil {
		lastErr = errors.New("failed to fetch z.ai models")
	}
	return nil, lastErr
}
