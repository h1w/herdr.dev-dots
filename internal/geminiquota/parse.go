package geminiquota

import (
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

// Violation is the sanitized quota information needed by a caller to defer a
// retry. It deliberately contains no provider supplied message or identifier.
type Violation struct {
	Window      string
	Limit       int64
	Until       time.Time
	ProjectWide bool
	FreeTier    bool
}

const (
	shortRetry = time.Minute
	maxRetry   = 30 * 24 * time.Hour
)

var (
	textMessage = regexp.MustCompile(`^Quota exceeded for metric:\s*([A-Za-z0-9._/-]+),\s*limit:\s*([0-9]+)(?:,\s*model:\s*([A-Za-z0-9._-]+))?(?:,\s*description:\s*(.*?))?\.?\s*$`)
	textRetry   = regexp.MustCompile(`(?i)please retry in\s+([0-9]+(?:\.[0-9]+)?(?:ns|us|µs|μs|ms|s|m|h)(?:[0-9]+(?:\.[0-9]+)?(?:ns|us|µs|μs|ms|s|m|h))*)\s*\.?\s*$`)
)

// Parse429 extracts only recognized quota fields from a Google AI Studio 429.
// Callers should invoke it only for HTTP 429 responses.
func Parse429(now time.Time, header http.Header, body []byte) []Violation {
	var violations []parsedViolation
	var delays []time.Duration
	var message string

	var envelope struct {
		Error struct {
			Message string            `json:"message"`
			Details []json.RawMessage `json:"details"`
		} `json:"error"`
		Details []json.RawMessage `json:"details"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		message = envelope.Error.Message
		if r := textRetry.FindStringSubmatch(message); r != nil {
			if d, ok := parseProviderDuration(r[1]); ok {
				delays = append(delays, d)
			}
		}
		details := envelope.Error.Details
		if len(details) == 0 {
			details = envelope.Details
		}
		for _, raw := range details {
			if len(violations) >= 32 {
				break
			}
			var detail map[string]json.RawMessage
			if json.Unmarshal(raw, &detail) != nil {
				continue
			}
			var typ string
			_ = json.Unmarshal(detail["@type"], &typ)
			switch {
			case strings.HasSuffix(typ, "google.rpc.QuotaFailure"):
				var failure struct {
					Violations []struct {
						QuotaID         string          `json:"quotaId"`
						QuotaMetric     string          `json:"quotaMetric"`
						QuotaDimensions map[string]any  `json:"quotaDimensions"`
						QuotaValue      json.RawMessage `json:"quotaValue"`
					} `json:"violations"`
				}
				if json.Unmarshal(raw, &failure) != nil {
					continue
				}
				for _, item := range failure.Violations {
					if len(violations) >= 32 {
						break
					}
					violations = append(violations, parsedViolation{
						window:      classify(item.QuotaID, item.QuotaMetric),
						limit:       parseLimit(item.QuotaValue),
						projectWide: scope(item.QuotaID, item.QuotaMetric, item.QuotaDimensions),
						freeTier:    isFree(item.QuotaID, item.QuotaMetric),
					})
				}
			case strings.HasSuffix(typ, "google.rpc.RetryInfo"):
				var retry struct {
					Delay string `json:"retryDelay"`
				}
				if json.Unmarshal(raw, &retry) == nil {
					if d, ok := parseProviderDuration(retry.Delay); ok {
						delays = append(delays, d)
					}
				}
			}
		}
	} else {
		message = string(body)
	}

	if len(violations) == 0 {
		if m := textMessage.FindStringSubmatch(strings.TrimSpace(message)); m != nil {
			metric, limit, model, description := m[1], m[2], m[3], m[4]
			v := parsedViolation{
				window:      classify("", metric),
				limit:       parseLimit(json.RawMessage(limit)),
				projectWide: model == "" && isProjectMetric(metric),
				freeTier:    isFree("", metric) || strings.Contains(strings.ToLower(description), "free tier"),
			}
			violations = append(violations, v)
			if r := textRetry.FindStringSubmatch(description); r != nil {
				if d, ok := parseProviderDuration(r[1]); ok {
					delays = append(delays, d)
				}
			}
		}
	}

	if d, ok := parseRetryAfter(now, header); ok {
		delays = append(delays, d)
	}
	var providerDelay time.Duration
	for _, d := range delays {
		if d > providerDelay {
			providerDelay = d
		}
	}

	if len(violations) == 0 {
		return []Violation{{Window: "unknown", Limit: -1, Until: now.Add(shortRetry)}}
	}

	result := make([]Violation, 0, len(violations))
	for _, v := range violations {
		until := defaultUntil(now, v.window)
		if providerDelay > 0 {
			// A brief shared retry hint can describe a transient window while a
			// daily quota remains exhausted until its reset.
			if v.window == "rpd" || v.window == "tpd" {
				if providerDelay > shortRetry {
					until = now.Add(providerDelay)
				}
			} else if now.Add(providerDelay).After(until) {
				until = now.Add(providerDelay)
			}
		}
		result = append(result, Violation{
			Window: v.window, Limit: v.limit, Until: until,
			ProjectWide: v.projectWide, FreeTier: v.freeTier,
		})
	}
	return result
}

type parsedViolation struct {
	window      string
	limit       int64
	projectWide bool
	freeTier    bool
}

func parseLimit(raw json.RawMessage) int64 {
	if len(raw) == 0 || string(raw) == "null" {
		return -1
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil && n >= 0 {
			return n
		}
		return -1
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		if value, err := strconv.ParseInt(string(n), 10, 64); err == nil && value >= 0 {
			return value
		}
	}
	return -1
}

func classify(id, metric string) string {
	s := strings.ToLower(id + " " + metric)
	switch {
	case strings.Contains(s, "spend"), strings.Contains(s, "billing"), strings.Contains(s, "cost"):
		return "spend"
	case strings.Contains(s, "request") && (strings.Contains(s, "day") || strings.Contains(s, "daily") || strings.Contains(s, "per_day")):
		return "rpd"
	case strings.Contains(s, "token") && (strings.Contains(s, "day") || strings.Contains(s, "daily") || strings.Contains(s, "per_day")):
		return "tpd"
	case strings.Contains(s, "request") && (strings.Contains(s, "minute") || strings.Contains(s, "per_minute")):
		return "rpm"
	case strings.Contains(s, "token") && (strings.Contains(s, "minute") || strings.Contains(s, "per_minute")):
		return "tpm"
	case strings.Contains(s, "generate_content_free_tier_requests"):
		return "rpd"
	case strings.Contains(s, "generate_content_free_tier_input_token_count"):
		return "tpd"
	default:
		return "unknown"
	}
}

func isFree(id, metric string) bool {
	s := strings.ToLower(id + " " + metric)
	return strings.Contains(s, "free_tier") || strings.Contains(s, "free-tier")
}

func scope(id, metric string, dimensions map[string]any) bool {
	allModels := false
	modelScoped := false
	for key, value := range dimensions {
		if !strings.EqualFold(key, "model") {
			continue
		}
		model, ok := value.(string)
		if !ok || model == "" {
			continue
		}
		if strings.EqualFold(model, "all") || strings.EqualFold(model, "*") || strings.Contains(strings.ToLower(model), "aggregate") {
			allModels = true
		} else {
			modelScoped = true
		}
	}
	if allModels {
		return true
	}
	if modelScoped {
		return false
	}
	s := strings.ToLower(id)
	if strings.Contains(s, "permodel") || strings.Contains(s, "per_model") {
		return false
	}
	if strings.Contains(s, "allmodels") || strings.Contains(s, "all_models") || strings.Contains(s, "aggregate") {
		return true
	}
	return isProjectMetric(metric)
}

func isProjectMetric(metric string) bool {
	s := strings.ToLower(metric)
	return strings.HasPrefix(s, "generativelanguage.googleapis.com/") || strings.Contains(s, "per_project") || strings.Contains(s, "perproject")
}

func parseProviderDuration(s string) (time.Duration, bool) {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil || d <= 0 || d > maxRetry {
		return 0, false
	}
	return d, true
}

func parseRetryAfter(now time.Time, header http.Header) (time.Duration, bool) {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil {
		if seconds <= 0 || seconds > maxRetry.Seconds() || math.IsInf(seconds, 0) || math.IsNaN(seconds) {
			return 0, false
		}
		return time.Duration(seconds * float64(time.Second)), true
	}
	date, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	d := date.Sub(now)
	if d <= 0 || d > maxRetry {
		return 0, false
	}
	return d, true
}

func defaultUntil(now time.Time, window string) time.Time {
	if window == "rpd" || window == "tpd" {
		location, err := time.LoadLocation("America/Los_Angeles")
		if err == nil {
			local := now.In(location)
			nextDay := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, location)
			return nextDay
		}
	}
	return now.Add(shortRetry)
}
