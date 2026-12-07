package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func i64(v int64) *int64 { return &v }

func TestExtractWhamLimitsPromaxWeeklyOnly(t *testing.T) {
	raw := `{
		"email": "user@example.com",
		"plan_type": "promax",
		"rate_limit": {
			"allowed": true,
			"limit_reached": false,
			"primary_window": {
				"used_percent": 49,
				"limit_window_seconds": 604800,
				"reset_after_seconds": 310312,
				"reset_at": 1796895269
			},
			"secondary_window": null
		}
	}`
	var resp whamUsageResp
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	gl, groups := extractWhamLimits(resp)
	if gl.FiveHour != nil {
		t.Fatalf("expected FiveHour to be nil for 7-day primary window, got %+v", gl.FiveHour)
	}
	if gl.Weekly == nil {
		t.Fatalf("expected Weekly bucket to be populated")
	}
	if gl.Weekly.Window != "weekly" || gl.Weekly.Name != "Weekly window" {
		t.Fatalf("unexpected weekly window/name: %q / %q", gl.Weekly.Window, gl.Weekly.Name)
	}
	if gl.Weekly.RemainingPercent != 51 {
		t.Fatalf("expected 51%% remaining, got %d%%", gl.Weekly.RemainingPercent)
	}
	if gl.Weekly.WindowSeconds != 604800 {
		t.Fatalf("expected 604800s, got %d", gl.Weekly.WindowSeconds)
	}
	if len(groups) != 1 || len(groups[0].Buckets) != 1 {
		t.Fatalf("unexpected groups: %+v", groups)
	}
}

func TestExtractWhamLimitsFiveHourAndWeekly(t *testing.T) {
	resp := whamUsageResp{
		PlanType: "pro",
		RateLimit: &whamRateLimitDetails{
			PrimaryWindow: &whamRateLimitWindow{
				UsedPercent:        20,
				LimitWindowSeconds: i64(18000),
				ResetAt:            i64(1800000000),
			},
			SecondaryWindow: &whamRateLimitWindow{
				UsedPercent:        35,
				LimitWindowSeconds: i64(604800),
				ResetAt:            i64(1800500000),
			},
		},
	}
	gl, _ := extractWhamLimits(resp)
	if gl.FiveHour == nil || gl.FiveHour.Window != "5h" || gl.FiveHour.RemainingPercent != 80 {
		t.Fatalf("unexpected FiveHour: %+v", gl.FiveHour)
	}
	if gl.Weekly == nil || gl.Weekly.Window != "weekly" || gl.Weekly.RemainingPercent != 65 {
		t.Fatalf("unexpected Weekly: %+v", gl.Weekly)
	}
}

func TestWindowMetaFromSeconds(t *testing.T) {
	cases := []struct {
		secs      int64
		wantCode  string
		wantName  string
		wantSlot  string
	}{
		{1800, "30m", "30-minute window", "short"},
		{18000, "5h", "5-hour window", "short"},
		{86400, "24h", "24-hour window", "short"},
		{259200, "3d", "3-day window", "long"},
		{604800, "weekly", "Weekly window", "long"},
		{1209600, "14d", "14-day window", "long"},
	}
	for _, tc := range cases {
		code, name, slot := windowMetaFromSeconds(i64(tc.secs), false)
		if code != tc.wantCode || name != tc.wantName || slot != tc.wantSlot {
			t.Errorf("secs=%d got (%q,%q,%q), want (%q,%q,%q)",
				tc.secs, code, name, slot, tc.wantCode, tc.wantName, tc.wantSlot)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	if got := parseRetryAfter("120"); got != 120*time.Second {
		t.Fatalf("expected 120s, got %s", got)
	}
	future := time.Now().UTC().Add(90 * time.Second).Format(http.TimeFormat)
	if got := parseRetryAfter(future); got < 80*time.Second || got > 95*time.Second {
		t.Fatalf("expected ~90s from HTTP-date, got %s", got)
	}
}
