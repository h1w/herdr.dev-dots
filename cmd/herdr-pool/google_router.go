package main

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
)

// A key's last request may both time out and consume its project's remaining
// quota. Both windows must end before the key can serve another request.
func googleKeyCooldown(state geminiquota.Snapshot, failures apipool.Snapshot, key geminiquota.Key, model string, now time.Time) (time.Time, string) {
	quota := state.Blocked(key, model, now)
	fail := failures.Blocked(googleStudioKeys.ID, key.ID, strings.TrimPrefix(model, "google/"), now)
	if fail.Until.After(quota.Until) {
		return fail.Until, fail.Reason()
	}
	if !quota.Until.IsZero() {
		return quota.Until, quota.Reason()
	}
	return time.Time{}, ""
}

func googleModelCooldowns(state geminiquota.Snapshot, failures apipool.Snapshot, readErr error, account Account, models []ModelInfoSnap, now time.Time) map[string]ModelCooldown {
	var out map[string]ModelCooldown
	key := geminiquota.Key{ID: account.ID, Project: account.QuotaProject}
	for _, model := range models {
		var cd ModelCooldown
		if readErr != nil {
			cd.Reason = "Google AI Studio quota state unavailable"
		} else if until, reason := googleKeyCooldown(state, failures, key, model.ID, now); !until.IsZero() {
			cd = ModelCooldown{ResetTime: geminiquota.ResetTime(until), Reason: reason}
		} else {
			continue
		}
		if out == nil {
			out = make(map[string]ModelCooldown)
		}
		out[model.ID] = cd
	}
	return out
}

func googleError(w http.ResponseWriter, code int, message string) {
	detail := map[string]any{"code": code, "message": message}
	switch code {
	case http.StatusTooManyRequests:
		detail["status"] = "RESOURCE_EXHAUSTED"
	case http.StatusServiceUnavailable:
		detail["status"] = "UNAVAILABLE"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": detail})
}

func googleRetryAfter(w http.ResponseWriter, model string, block geminiquota.Violation) {
	delay := max(1, int((time.Until(block.Until)+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(delay))
	code := http.StatusTooManyRequests
	if block.Window == "unavailable" {
		code = http.StatusServiceUnavailable
	}
	googleError(w, code, block.Reason()+" for "+model+", earliest reset "+geminiquota.ResetTime(block.Until))
}

func (g *apiGateway) serveGoogle(w http.ResponseWriter, r *http.Request) {
	if g.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("x-goog-api-key")), []byte(g.token)) != 1 {
		googleError(w, 401, "Invalid Pool token")
		return
	}
	model := googleStudioModelID(g.route.model.ID)
	path := "/v1beta/models/" + model
	if r.Method != http.MethodPost || model == "" || (r.URL.Path != path+":generateContent" && r.URL.Path != path+":streamGenerateContent") {
		googleError(w, 403, "This session can only generate content with its selected Google model")
		return
	}
	target := hindroute.GoogleGeminiBaseURL + strings.TrimPrefix(r.URL.Path, "/v1beta")
	if r.URL.Query().Get("alt") == "sse" {
		target += "?alt=sse"
	}
	// Buffer the request only. Never replay a partially delivered response.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		googleError(w, 413, "Could not read Gemini request (maximum 32 MiB)")
		return
	}
	activity := g.newActivityRequest()
	store := geminiquota.Store{DataDir: g.route.paths.DataDir}
	var earliest geminiquota.Violation
	var triedIDs, triedProjects = map[string]bool{}, map[string]bool{}
	for r.Context().Err() == nil {
		// Check current key access and proxy settings again on failover. A
		// refusal must never cause us to use a key revoked during the request.
		ids, creds, err := g.route.credentials()
		if err != nil || len(ids) == 0 {
			activity.emit("blocked", "", 403, "No authorized Google AI Studio key for this model", time.Time{})
			googleError(w, 403, "No authorized Google AI Studio key for this model")
			return
		}
		keys := make([]geminiquota.Key, 0, len(ids))
		for _, id := range ids {
			if project := creds[id].project; !triedIDs[id] && !triedProjects[project] {
				keys = append(keys, geminiquota.Key{ID: id, Project: project})
			}
		}
		if len(keys) == 0 {
			break
		}
		key, block, err := store.Reserve(keys, model, time.Now())
		if err != nil {
			activity.emit("blocked", "", 503, "Google AI Studio quota state unavailable", time.Time{})
			googleError(w, 503, "Google AI Studio quota state unavailable")
			return
		}
		if key.ID == "" {
			if earliest.Until.IsZero() || block.Until.Before(earliest.Until) {
				earliest = block
			}
			break
		}
		activity.beginAttempt(key.ID)
		resp, err := g.request(r, target, body, creds[key.ID])
		if err != nil {
			activity.transportFailure(r, key.ID)
			googleError(w, 502, "Google AI Studio connection failed")
			return
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			now := time.Now()
			if resp.StatusCode == http.StatusServiceUnavailable {
				// Do not replay a failed generation. If the caller retries,
				// workers and the sidecar will share this backoff.
				v, err := store.ObserveUnavailable(key, model, now, resp.Header, raw)
				if err != nil {
					activity.emit("error", key.ID, 503, "Could not record Google AI Studio availability", time.Time{})
					googleError(w, 503, "Could not record Google AI Studio availability")
					return
				}
				activity.emit("error", key.ID, 503, v.Reason(), v.Until)
				googleRetryAfter(w, model, v)
				return
			}
			violations := geminiquota.Parse429(now, resp.Header, raw)
			if err := store.Observe(key, model, now, violations); err != nil {
				activity.emit("error", key.ID, 503, "Could not record Google AI Studio quota", time.Time{})
				googleError(w, 503, "Could not record Google AI Studio quota")
				return
			}
			latest := latestGoogleViolation(violations)
			if earliest.Until.IsZero() || latest.Until.Before(earliest.Until) {
				earliest = latest
			}
			activity.emit("error", key.ID, 429, latest.Reason(), latest.Until)
			// A refused request can be retried once per distinct budget. No
			// automatic replays on authentication, network or stream errors.
			triedIDs[key.ID] = true
			if key.Project != "" {
				triedProjects[key.Project] = true
			}
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			activity.emit("error", key.ID, resp.StatusCode, apiStatusReason(resp.StatusCode), time.Time{})
			googleError(w, resp.StatusCode, "Google AI Studio returned "+http.StatusText(resp.StatusCode))
			return
		}
		var inStreamFailure atomic.Bool
		store.TrackResponseWithProviderError(resp, key, model, func(status int, violations []geminiquota.Violation) {
			inStreamFailure.Store(true)
			if status == http.StatusTooManyRequests {
				latest := latestGoogleViolation(violations)
				activity.emit("error", key.ID, status, latest.Reason(), latest.Until)
				return
			}
			activity.emit("error", key.ID, status, "Google AI Studio temporarily unavailable (503)", time.Time{})
		})
		activity.stream(w, r, resp, key.ID, inStreamFailure.Load)
		return
	}
	if r.Context().Err() != nil {
		activity.emit("canceled", "", 0, "Request canceled", time.Time{})
		return
	}
	status := http.StatusTooManyRequests
	if earliest.Window == "unavailable" {
		status = http.StatusServiceUnavailable
	}
	activity.emit("blocked", "", status, earliest.Reason(), earliest.Until)
	googleRetryAfter(w, model, earliest)
}

func latestGoogleViolation(violations []geminiquota.Violation) geminiquota.Violation {
	var latest geminiquota.Violation
	for _, v := range violations {
		if v.Until.After(latest.Until) {
			latest = v
		}
	}
	return latest
}
