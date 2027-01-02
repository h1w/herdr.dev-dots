// Package pooldto contains the quota and model data transfer objects shared
// between the Herdr Pool daemon and clients, plus shared persistence helpers.
package pooldto

import (
	"os"
	"path/filepath"
	"time"
)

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
	Monthly  *LimitBucket `json:"monthly,omitempty"`
}

type LimitsSummary struct {
	Primary    *GroupLimits `json:"primary,omitempty"`
	Gemini     *GroupLimits `json:"gemini,omitempty"`
	ThirdParty *GroupLimits `json:"third_party,omitempty"`
	Codex      *GroupLimits `json:"codex,omitempty"`
}

// UsageLimits is retained as an alias for the limits summary block.
type UsageLimits = LimitsSummary

type UsageGroup struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Buckets     []LimitBucket `json:"buckets"`
}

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
}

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
	RetryAfter time.Duration `json:"-"`
}

// WriteFileAtomic writes data to path via a temporary file in the same
// directory so readers see either the previous file or the complete new file.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	fail := func(err error) error {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Chmod(perm); err != nil {
		return fail(err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
