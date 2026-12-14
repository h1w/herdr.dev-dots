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

// Violation contains sanitized quota information for a caller to defer retry.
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
	quotaText  = regexp.MustCompile(`^Quota exceeded for metric:\s*([A-Za-z0-9._/-]+),\s*limit:\s*([0-9]+)(.*)$`)
	textModel  = regexp.MustCompile(`(?:^|,)\s*model:\s*([A-Za-z0-9._-]+)`)
	textDesc   = regexp.MustCompile(`(?:^|,)\s*description:\s*(.*)`)
	retryText  = regexp.MustCompile(`(?i)please retry in\s+([0-9]+(?:\.[0-9]+)?(?:ns|us|µs|μs|ms|s|m|h)(?:[0-9]+(?:\.[0-9]+)?(?:ns|us|µs|μs|ms|s|m|h))*)`)
	normalizer = strings.NewReplacer("_", "", "-", "", " ", "", ".", "", "/", "", ":", "")
)

type quotaViolation struct {
	QuotaID         string          `json:"quotaId"`
	QuotaMetric     string          `json:"quotaMetric"`
	QuotaDimensions map[string]any  `json:"quotaDimensions"`
	QuotaValue      json.RawMessage `json:"quotaValue"`
	Description     string          `json:"description"`
}

type googleDetail struct {
	Type       string           `json:"@type"`
	Violations []quotaViolation `json:"violations"`
	RetryDelay string           `json:"retryDelay"`
}

type errorEnvelope struct {
	Error struct {
		Message string         `json:"message"`
		Details []googleDetail `json:"details"`
	} `json:"error"`
	Message string         `json:"message"`
	Details []googleDetail `json:"details"`
}

type parsedViolation struct {
	window      string
	limit       int64
	projectWide bool
	freeTier    bool
}

var losAngeles = loadLosAngeles()

func loadLosAngeles() *time.Location {
	location, _ := time.LoadLocation("America/Los_Angeles")
	return location
}

// Both 429 and 503 can carry Google RPC or HTTP retry hints.
func parseProviderError(now time.Time, header http.Header, body []byte) ([]parsedViolation, time.Duration) {
	var violations []parsedViolation
	var messages []string
	var providerDelay time.Duration
	addDelay := func(delay time.Duration) {
		if delay > providerDelay {
			providerDelay = delay
		}
	}

	var envelopes []errorEnvelope
	if json.Unmarshal(body, &envelopes) != nil {
		var envelope errorEnvelope
		if json.Unmarshal(body, &envelope) == nil {
			envelopes = []errorEnvelope{envelope}
		} else if len(body) > 0 {
			messages = append(messages, string(body))
		}
	}
	for _, envelope := range envelopes {
		message := envelope.Error.Message
		if message == "" {
			message = envelope.Message
		}
		if message != "" {
			messages = append(messages, message)
		}
		details := envelope.Error.Details
		if len(details) == 0 {
			details = envelope.Details
		}
		for _, detail := range details {
			switch {
			case strings.HasSuffix(detail.Type, "google.rpc.QuotaFailure"):
				for _, item := range detail.Violations {
					if len(violations) == 32 {
						break
					}
					violations = append(violations, parsedViolation{
						window:      classify(item.QuotaID, item.QuotaMetric, item.Description),
						limit:       parseLimit(item.QuotaValue),
						projectWide: scope(item.QuotaID, item.QuotaMetric, item.QuotaDimensions),
						freeTier:    isFree(item.QuotaID, item.QuotaMetric, item.Description),
					})
				}
			case strings.HasSuffix(detail.Type, "google.rpc.RetryInfo"):
				if d, ok := parseProviderDuration(detail.RetryDelay); ok {
					addDelay(d)
				}
			}
		}
	}
	for _, message := range messages {
		if d, ok := messageRetry(message); ok {
			addDelay(d)
		}
	}

	if d, ok := parseRetryAfter(now, header); ok {
		addDelay(d)
	}
	if len(violations) == 0 {
		for _, message := range messages {
			violations = append(violations, parseTextViolations(message)...)
			if len(violations) >= 32 {
				violations = violations[:32]
				break
			}
		}
	}
	return violations, providerDelay
}

// Parse429 extracts recognized quota fields from a Google AI Studio 429.
func Parse429(now time.Time, header http.Header, body []byte) []Violation {
	violations, providerDelay := parseProviderError(now, header, body)
	if len(violations) == 0 {
		until := now.Add(shortRetry)
		if providerDelay > 0 {
			until = now.Add(providerDelay)
		}
		return []Violation{{Window: "unknown", Limit: -1, Until: until}}
	}

	hasDaily := false
	for _, violation := range violations {
		if isDaily(violation.window) {
			hasDaily = true
			break
		}
	}
	result := make([]Violation, 0, len(violations))
	for _, violation := range violations {
		until := defaultUntil(now, violation.window)
		if providerDelay > 0 {
			if isDaily(violation.window) {
				if providerDelay > shortRetry {
					until = now.Add(providerDelay)
				}
			} else if !hasDaily || providerDelay <= shortRetry {
				until = now.Add(providerDelay)
			}
		}
		result = append(result, Violation{
			Window: violation.window, Limit: violation.limit, Until: until,
			ProjectWide: violation.projectWide, FreeTier: violation.freeTier,
		})
	}
	return result
}

func parseTextViolations(message string) []parsedViolation {
	lines := strings.Split(message, "\n")
	var result []parsedViolation
	var block []string
	flush := func() {
		if len(block) == 0 {
			return
		}
		line := strings.TrimSpace(strings.Join(block, " "))
		line = strings.TrimLeft(line, "*- \t")
		if match := quotaText.FindStringSubmatch(line); match != nil {
			rest := match[3]
			fields := rest
			if descriptionStart := strings.Index(fields, ", description:"); descriptionStart >= 0 {
				fields = fields[:descriptionStart]
			}
			model := ""
			if found := textModel.FindStringSubmatch(fields); found != nil {
				model = found[1]
			}
			description := ""
			if found := textDesc.FindStringSubmatch(rest); found != nil {
				description = found[1]
			}
			result = append(result, parsedViolation{
				window:      classify("", match[1], description),
				limit:       parseLimit(json.RawMessage(match[2])),
				projectWide: model == "" && isProjectMetric(match[1]),
				freeTier:    isFree("", match[1], description),
			})
		}
		block = nil
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "Quota exceeded for metric:") {
			flush()
			block = []string{trimmed}
		} else if len(block) > 0 && !strings.Contains(strings.ToLower(trimmed), "please retry in") {
			block = append(block, trimmed)
		}
	}
	flush()
	return result
}

func messageRetry(message string) (time.Duration, bool) {
	match := retryText.FindStringSubmatch(message)
	if match == nil {
		return 0, false
	}
	return parseProviderDuration(match[1])
}

func isDaily(window string) bool { return window == "rpd" || window == "tpd" }

func parseLimit(raw json.RawMessage) int64 {
	if len(raw) == 0 || string(raw) == "null" {
		return -1
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		var number json.Number
		if json.Unmarshal(raw, &number) != nil {
			return -1
		}
		value = string(number)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

func classify(id, metric, description string) string {
	s := normalize(id + " " + metric + " " + description)
	switch {
	case strings.Contains(s, "spend"), strings.Contains(s, "billing"), strings.Contains(s, "cost"):
		return "spend"
	case containsAny(s, "perday", "daily", "requestday") && strings.Contains(s, "request"):
		return "rpd"
	case containsAny(s, "perday", "daily", "tokenday") && strings.Contains(s, "token"):
		return "tpd"
	case containsAny(s, "perminute", "minute") && strings.Contains(s, "request"):
		return "rpm"
	case containsAny(s, "perminute", "minute") && strings.Contains(s, "token"):
		return "tpm"
	case strings.Contains(s, "generatecontentfreetierinputtokencount"):
		return "tpm"
	default:
		return "unknown"
	}
}

func normalize(value string) string {
	return normalizer.Replace(strings.ToLower(value))
}

func containsAny(s string, values ...string) bool {
	for _, value := range values {
		if strings.Contains(s, value) {
			return true
		}
	}
	return false
}

func isFree(id, metric, description string) bool {
	return strings.Contains(normalize(id+metric+description), "freetier")
}

func scope(id, metric string, dimensions map[string]any) bool {
	for key, value := range dimensions {
		model, ok := value.(string)
		if !strings.EqualFold(key, "model") || !ok || model == "" {
			continue
		}
		modelScope := normalize(model)
		if modelScope == "all" || model == "*" || strings.Contains(modelScope, "allmodels") || strings.Contains(modelScope, "aggregate") {
			return true
		}
		return false
	}
	id = normalize(id)
	if strings.Contains(id, "permodel") {
		return false
	}
	if strings.Contains(id, "allmodels") || strings.Contains(id, "aggregate") {
		return true
	}
	if strings.Contains(id, "perproject") {
		return true
	}
	return isProjectMetric(metric)
}

func isProjectMetric(metric string) bool {
	s := strings.ToLower(metric)
	return strings.HasPrefix(s, "generativelanguage.googleapis.com/") || strings.Contains(s, "perproject") || strings.Contains(s, "per_project")
}

func parseProviderDuration(value string) (time.Duration, bool) {
	duration, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || duration <= 0 || duration > maxRetry {
		return 0, false
	}
	return duration, true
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
	duration := date.Sub(now)
	if duration <= 0 || duration > maxRetry {
		return 0, false
	}
	return duration, true
}

// defaultUntil returns the next Los Angeles midnight for daily quotas and a
// short retry for all other windows.
func defaultUntil(now time.Time, window string) time.Time {
	if isDaily(window) && losAngeles != nil {
		local := now.In(losAngeles)
		return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, losAngeles)
	}
	return now.Add(shortRetry)
}
