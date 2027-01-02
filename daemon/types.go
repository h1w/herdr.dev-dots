package main

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"herdr-pool/shared/pooldto"
)

type SlotConfig struct {
	ID           string `json:"id"`
	Harness      string `json:"harness"` // "agy" | "codex" | "zcode" | "opencode" | "kimi"
	AuthProvider string `json:"auth_provider,omitempty"`
	Label        string `json:"label"`
	Home         string `json:"home"` // e.g. "/vaults/agy" or "/vaults/codex"
	ProxyURL     string `json:"proxy_url,omitempty"`
}

type LimitBucket = pooldto.LimitBucket
type GroupLimits = pooldto.GroupLimits
type LimitsSummary = pooldto.LimitsSummary
type UsageLimits = pooldto.UsageLimits
type UsageGroup = pooldto.UsageGroup

// ModelInfo mirrors pooldto.ModelInfo while retaining daemon-local Command
// Code plan metadata that is not part of the shared wire DTO.
type ModelInfo struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name,omitempty"`
	Type               string   `json:"type,omitempty"`
	Group              string   `json:"group,omitempty"`
	Description        string   `json:"description,omitempty"`
	IsFree             *bool    `json:"is_free,omitempty"`
	InputPricePer1M    *float64 `json:"input_price_per_1m,omitempty"`
	OutputPricePer1M   *float64 `json:"output_price_per_1m,omitempty"`
	CacheReadPer1M     *float64 `json:"cache_read_per_1m,omitempty"`
	CostNote           string   `json:"cost_note,omitempty"`
	ContextWindow      int64    `json:"context_window,omitempty"`
	MaxOutputTokens    int64    `json:"max_output_tokens,omitempty"`
	ReasoningDefault   string   `json:"reasoning_default,omitempty"`
	ReasoningLevels    []string `json:"reasoning_levels,omitempty"`
	IsDefault          bool     `json:"is_default,omitempty"`
	SupportedEndpoints []string `json:"supported_endpoints,omitempty"`
	InputModalities    []string `json:"input_modalities,omitempty"`
	minimumPlan        string
}

// UsageSnapshot mirrors pooldto.UsageSnapshot while retaining daemon-local
// Command Code credit state that is not serialized.
type UsageSnapshot struct {
	AccountID        string        `json:"account_id"`
	AccountName      string        `json:"account_name"`
	Harness          string        `json:"harness"`
	Provider         string        `json:"provider"`
	Email            string        `json:"email,omitempty"`
	PlanType         string        `json:"plan_type,omitempty"`
	RemainingCredits *float64      `json:"remaining_credits,omitempty"`
	Status           string        `json:"status"` // "loading" | "ok" | "unauthenticated" | "error"
	Error            string        `json:"error,omitempty"`
	VerificationURL  string        `json:"verification_url,omitempty"`
	UpdatedAt        string        `json:"updated_at,omitempty"`
	Limits           LimitsSummary `json:"limits"`
	Groups           []UsageGroup  `json:"groups,omitempty"`
	Models           []ModelInfo   `json:"models,omitempty"`
	ModelsError      string        `json:"models_error,omitempty"`
	ModelsUpdatedAt  string        `json:"models_updated_at,omitempty"`

	// Internal rate-limit hint (e.g. HTTP 429 Retry-After), not serialized.
	RetryAfter              time.Duration `json:"-"`
	commandCodeExtraCredits bool          `json:"-"`
}

type AuthStartResult struct {
	URL          string `json:"url"`
	InputKind    string `json:"input_kind"` // "code" | "callback_url" | "api_key" | "device_code"
	UserCode     string `json:"user_code,omitempty"`
	Hint         string `json:"hint,omitempty"`
	AuthProvider string `json:"auth_provider,omitempty"`
}

// HarnessDriver defines polling & interactive OAuth for a single harness slot.
type HarnessDriver interface {
	ProviderName() string
	FetchUsage(ctx context.Context) UsageSnapshot
	StartAuth(ctx context.Context) (AuthStartResult, error)
	SubmitAuth(ctx context.Context, value string) (UsageSnapshot, error)
	CancelAuth()
}

// ModelFetcher is optionally implemented by drivers that can list available models for the account.
type ModelFetcher interface {
	FetchModels(ctx context.Context) ([]ModelInfo, error)
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func durationEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line
		}
	}
	return ""
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func slotEnv(home string, proxyURL string, extra ...string) []string {
	base := []string{
		"PATH=" + envOr("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"),
		"TERM=" + envOr("TERM", "xterm-256color"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + home + "/.config",
		"XDG_DATA_HOME=" + home + "/.local/share",
		"XDG_CACHE_HOME=" + home + "/.cache",
		"SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22",
	}
	if p := ensureHTTPProxyBridge(proxyURL); p != "" {
		base = append(base,
			"ALL_PROXY="+p,
			"all_proxy="+p,
			"HTTPS_PROXY="+p,
			"https_proxy="+p,
			"HTTP_PROXY="+p,
			"http_proxy="+p,
			"NO_PROXY=127.0.0.1,localhost",
			"no_proxy=127.0.0.1,localhost",
		)
	}
	return append(base, extra...)
}

func newSlotHTTPClient(proxyURL string, timeout time.Duration) (*http.Transport, *http.Client) {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	proxyFn := http.ProxyFromEnvironment
	if rawProxy := strings.TrimSpace(proxyURL); rawProxy != "" {
		if parsed, err := url.Parse(rawProxy); err == nil && parsed.Host != "" {
			if strings.EqualFold(parsed.Scheme, "socks5h") {
				parsed.Scheme = "socks5"
			}
			proxyFn = http.ProxyURL(parsed)
		}
	}
	transport := &http.Transport{
		Proxy: proxyFn,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			// Prefer IPv4 inside rootless podman containers where IPv6 routes often fail.
			if network == "tcp" {
				conn, err := dialer.DialContext(ctx, "tcp4", addr)
				if err == nil {
					return conn, nil
				}
			}
			return dialer.DialContext(ctx, network, addr)
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   2,
	}
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return transport, &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	return pooldto.WriteFileAtomic(path, data, mode)
}
