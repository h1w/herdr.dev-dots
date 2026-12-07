package main

import (
	"context"
	"os"
	"strings"
	"time"
)

type SlotConfig struct {
	ID       string `json:"id"`
	Harness  string `json:"harness"` // "agy" | "codex"
	Label    string `json:"label"`
	Home     string `json:"home"` // e.g. "/vaults/agy" or "/vaults/codex"
	ProxyURL string `json:"proxy_url,omitempty"`
}

type LimitBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Window            string  `json:"window"`
	WindowSeconds     int64   `json:"window_seconds,omitempty"`
	RemainingFraction float64 `json:"remaining_fraction"`
	RemainingPercent  int     `json:"remaining_percent"`
	ResetTime         string  `json:"reset_time,omitempty"`
	Description       string  `json:"description,omitempty"`
}

type GroupLimits struct {
	FiveHour *LimitBucket `json:"five_hour,omitempty"`
	Weekly   *LimitBucket `json:"weekly,omitempty"`
}

type LimitsSummary struct {
	Primary    *GroupLimits `json:"primary,omitempty"`
	Gemini     *GroupLimits `json:"gemini,omitempty"`
	ThirdParty *GroupLimits `json:"third_party,omitempty"`
	Codex      *GroupLimits `json:"codex,omitempty"`
}

type UsageGroup struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Buckets     []LimitBucket `json:"buckets"`
}

type UsageSnapshot struct {
	AccountID   string        `json:"account_id"`
	AccountName string        `json:"account_name"`
	Harness     string        `json:"harness"`
	Provider    string        `json:"provider"`
	Email       string        `json:"email,omitempty"`
	PlanType    string        `json:"plan_type,omitempty"`
	Status      string        `json:"status"` // "loading" | "ok" | "unauthenticated" | "error"
	Error       string        `json:"error,omitempty"`
	UpdatedAt   string        `json:"updated_at,omitempty"`
	Limits      LimitsSummary `json:"limits"`
	Groups      []UsageGroup  `json:"groups,omitempty"`

	// Internal rate-limit hint (e.g. HTTP 429 Retry-After), not serialized.
	RetryAfter time.Duration `json:"-"`
}

type AuthStartResult struct {
	URL       string `json:"url"`
	InputKind string `json:"input_kind"` // "code" | "callback_url"
	Hint      string `json:"hint,omitempty"`
}

// HarnessDriver defines polling & interactive OAuth for a single harness slot.
type HarnessDriver interface {
	ProviderName() string
	FetchUsage(ctx context.Context) UsageSnapshot
	StartAuth(ctx context.Context) (AuthStartResult, error)
	SubmitAuth(ctx context.Context, value string) (UsageSnapshot, error)
	CancelAuth()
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
	if p := strings.TrimSpace(proxyURL); p != "" {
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
