package geminiquota

import (
	"net/http"
	"testing"
	"time"
)

func TestParse429(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		header     http.Header
		body       string
		want       []Violation
		untilDelta []time.Duration
	}{
		{
			name:       "multiline error.message fallback",
			body:       `{"error":{"message":"You exceeded your current quota...\n* Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 12, model: gemini-4-hydrogen, description: Generate content requests per day limit exceeded on Free Tier. See https://aistudio.google.com/docs/rate-limits.\nPlease retry in 2h."}}`,
			want:       []Violation{{Window: "rpd", Limit: 12, ProjectWide: false, FreeTier: true}},
			untilDelta: []time.Duration{2 * time.Hour},
		},
		{
			name: "multiline message and multiple bullets classify same metric by description",
			body: `You exceeded your current quota.
* Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 20, model: gemini-4-hydrogen, description: Generate content requests per day limit exceeded on Free Tier. See https://aistudio.google.com/docs/rate-limits.
* Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 5, description: Generate content requests per minute limit exceeded on Free Tier.
Please retry in 17h30m16.387216036s.`,
			want: []Violation{
				{Window: "rpd", Limit: 20, ProjectWide: false, FreeTier: true},
				{Window: "rpm", Limit: 5, ProjectWide: true, FreeTier: true},
			},
			untilDelta: []time.Duration{17*time.Hour + 30*time.Minute + 16*time.Second + 387216036*time.Nanosecond, time.Minute},
		},
		{
			name:       "structured description resolves request interval and FreeTier identifier",
			body:       `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateContentRequestsPerMinutePerProjectFreeTier","quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","quotaDimensions":{"model":"all"},"description":"Generate content requests per minute limit exceeded on Free Tier."}]}]}}`,
			want:       []Violation{{Window: "rpm", Limit: -1, ProjectWide: true, FreeTier: true}},
			untilDelta: []time.Duration{time.Minute},
		},
		{
			name:       "ambiguous request metric remains unknown without interval",
			body:       `Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 20`,
			want:       []Violation{{Window: "unknown", Limit: 20, ProjectWide: true, FreeTier: true}},
			untilDelta: []time.Duration{time.Minute},
		},
		{
			name:       "screenshot message with fractional retry",
			body:       `Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 20, model: gemini-4-hydrogen, description: Generate content requests per day limit exceeded on Free Tier. Please retry in 17h30m16.387216036s.`,
			want:       []Violation{{Window: "rpd", Limit: 20, ProjectWide: false, FreeTier: true}},
			untilDelta: []time.Duration{17*time.Hour + 30*time.Minute + 16*time.Second + 387216036*time.Nanosecond},
		},
		{
			name:       "structured per-model daily quota and retry info beats truncated message delay",
			body:       `{"error":{"message":"Quota exceeded. Please retry in 17h30m16.387216036s.","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier","quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","quotaDimensions":{"model":"gemini-4-hydrogen","location":"global"},"quotaValue":"20"}]},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"17h30m16.387s"}]}}`,
			want:       []Violation{{Window: "rpd", Limit: 20, ProjectWide: false, FreeTier: true}},
			untilDelta: []time.Duration{17*time.Hour + 30*time.Minute + 16*time.Second + 387216036*time.Nanosecond},
		},
		{
			name:       "explicit zero and project metric",
			body:       `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerMinutePerProject","quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests_per_minute","quotaValue":0}]}]}}`,
			want:       []Violation{{Window: "rpm", Limit: 0, ProjectWide: true, FreeTier: true}},
			untilDelta: []time.Duration{time.Minute},
		},
		{
			name:       "multiple daily and minute quotas retain separate defaults",
			body:       `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier","quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","quotaDimensions":{"model":"gemini-x"},"quotaValue":10},{"quotaId":"GenerateRequestsPerMinutePerProjectPerModel","quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests_per_minute","quotaDimensions":{"model":"gemini-x"}}]},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"30s"}]}}`,
			want:       []Violation{{Window: "rpd", Limit: 10, ProjectWide: false, FreeTier: true}, {Window: "rpm", Limit: -1, ProjectWide: false, FreeTier: true}},
			untilDelta: []time.Duration{20 * time.Hour, 30 * time.Second},
		},
		{
			name:       "Retry-After seconds",
			header:     http.Header{"Retry-After": []string{"90"}},
			body:       `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_input_token_count"}]}]}}`,
			want:       []Violation{{Window: "tpm", Limit: -1, ProjectWide: true, FreeTier: true}},
			untilDelta: []time.Duration{90 * time.Second},
		},
		{
			name:       "short retry info applies to minute quota",
			body:       `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","description":"requests per minute"}]},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3.5s"}]}}`,
			want:       []Violation{{Window: "rpm", Limit: -1, ProjectWide: true, FreeTier: true}},
			untilDelta: []time.Duration{3500 * time.Millisecond},
		},
		{
			name:       "retry hint without body violation",
			header:     http.Header{"Retry-After": []string{"3.5"}},
			want:       []Violation{{Window: "unknown", Limit: -1}},
			untilDelta: []time.Duration{3500 * time.Millisecond},
		},
		{
			name:       "retry info without violation",
			body:       `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"4s"}]}}`,
			want:       []Violation{{Window: "unknown", Limit: -1}},
			untilDelta: []time.Duration{4 * time.Second},
		},
		{
			name:       "SSE error envelope array",
			body:       `[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerMinutePerProjectFreeTier","quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","quotaValue":2}]}]}}]`,
			want:       []Violation{{Window: "rpm", Limit: 2, ProjectWide: true, FreeTier: true}},
			untilDelta: []time.Duration{time.Minute},
		},
		{
			name:       "Retry-After HTTP date",
			header:     http.Header{"Retry-After": []string{now.Add(2 * time.Hour).Format(http.TimeFormat)}},
			body:       `Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 4, description: Daily limit exceeded.`,
			want:       []Violation{{Window: "rpd", Limit: 4, ProjectWide: true, FreeTier: true}},
			untilDelta: []time.Duration{2 * time.Hour},
		},
		{
			name:       "unknown input is bounded and sanitized",
			body:       `untrusted provider text containing secret-xyz`,
			want:       []Violation{{Window: "unknown", Limit: -1}},
			untilDelta: []time.Duration{time.Minute},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Parse429(now, tt.header, []byte(tt.body))
			if len(got) != len(tt.want) {
				t.Fatalf("Parse429 returned %d items, want %d: %#v", len(got), len(tt.want), got)
			}
			for i := range got {
				if got[i].Window != tt.want[i].Window || got[i].Limit != tt.want[i].Limit || got[i].ProjectWide != tt.want[i].ProjectWide || got[i].FreeTier != tt.want[i].FreeTier {
					t.Errorf("item %d = %#v, want %#v", i, got[i], tt.want[i])
				}
				if got[i].Until.Sub(now) != tt.untilDelta[i] {
					t.Errorf("item %d until delta = %s, want %s", i, got[i].Until.Sub(now), tt.untilDelta[i])
				}
			}
		})
	}
}

func TestParse429DailyDefaultUsesLosAngelesDST(t *testing.T) {
	now := time.Date(2026, time.March, 8, 8, 0, 0, 0, time.UTC)
	body := `Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 20, description: requests per day`
	got := Parse429(now, nil, []byte(body))
	if len(got) != 1 {
		t.Fatalf("Parse429 returned %d items, want 1", len(got))
	}
	want := time.Date(2026, time.March, 9, 7, 0, 0, 0, time.UTC)
	if !got[0].Until.Equal(want) {
		t.Errorf("Until = %s, want DST-adjusted next midnight %s", got[0].Until, want)
	}
}

func TestScope(t *testing.T) {
	tests := []struct {
		name       string
		id         string
		metric     string
		dimensions map[string]any
		want       bool
	}{
		{name: "project ID without metric", id: "GenerateRequestsPerMinutePerProject", want: true},
		{name: "explicit model dimension overrides project ID", id: "GenerateRequestsPerMinutePerProject", dimensions: map[string]any{"model": "gemini-4"}, want: false},
		{name: "explicit all-model dimension", id: "GenerateRequestsPerMinutePerProjectPerModel", dimensions: map[string]any{"model": "all"}, want: true},
		{name: "per-model ID overrides aggregate ID", id: "GenerateRequestsPerMinutePerProjectPerModelAggregate", want: false},
		{name: "aggregate ID", id: "GenerateRequestsPerMinutePerProjectAggregate", want: true},
		{name: "project metric fallback", metric: "generativelanguage.googleapis.com/generate_content_free_tier_requests", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := scope(tt.id, tt.metric, tt.dimensions); got != tt.want {
				t.Errorf("scope(%q, %q, %v) = %t, want %t", tt.id, tt.metric, tt.dimensions, got, tt.want)
			}
		})
	}
}
