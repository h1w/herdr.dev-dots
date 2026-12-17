package main

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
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
	w.Header().Set("X-Should-Retry", "false")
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

func googleExhausted(w http.ResponseWriter, message, cause string, status int, until time.Time) {
	if message == "" {
		message = apiPoolExhaustedMessage
	}
	text := apiExhaustionMessage(message, cause, status, until)
	googleError(w, http.StatusBadRequest, text)
}

func googleQuotaStatus(block geminiquota.Violation) int {
	if block.Window == "unavailable" {
		return http.StatusServiceUnavailable
	}
	return http.StatusTooManyRequests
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
	apiStore := apipool.Store{DataDir: g.route.paths.DataDir}
	var terminalStatus int
	var terminalReason string
	var terminalUntil time.Time
	recordFailure := func(status int, reason string, until time.Time) {
		if terminalStatus == 0 || !until.IsZero() && (terminalUntil.IsZero() || until.Before(terminalUntil)) {
			terminalStatus, terminalReason, terminalUntil = status, reason, until
		}
	}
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
		apiState, err := apiStore.Load()
		if err != nil {
			activity.emit("blocked", "", 503, "API cooldown state unavailable", time.Time{})
			googleError(w, 503, "API cooldown state unavailable")
			return
		}
		quotaState, err := store.Load()
		if err != nil {
			activity.emit("blocked", "", 503, "Google AI Studio quota state unavailable", time.Time{})
			googleError(w, 503, "Google AI Studio quota state unavailable")
			return
		}
		now := time.Now()
		keys := make([]geminiquota.Key, 0, len(ids))
		for _, id := range ids {
			project := creds[id].project
			key := geminiquota.Key{ID: id, Project: project}
			apiBlock := apiState.Blocked(googleStudioKeys.ID, id, model, now)
			quotaBlock := quotaState.Blocked(key, model, now)
			if !apiBlock.Until.IsZero() || !quotaBlock.Until.IsZero() {
				if apiBlock.Until.After(quotaBlock.Until) {
					recordFailure(apiBlock.Status, apiBlock.Reason(), apiBlock.Until)
				} else {
					recordFailure(googleQuotaStatus(quotaBlock), quotaBlock.Reason(), quotaBlock.Until)
				}
				continue
			}
			if triedIDs[id] || project != "" && triedProjects[project] {
				continue
			}
			keys = append(keys, key)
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
			if !block.Until.IsZero() {
				recordFailure(googleQuotaStatus(block), block.Reason(), block.Until)
			}
			break
		}
		activity.beginAttempt(key.ID)
		resp, err := g.request(r, target, body, creds[key.ID])
		if err != nil {
			if r.Context().Err() != nil {
				activity.emit("canceled", key.ID, 0, "Request canceled", time.Time{})
				return
			}
			status := apiTransportFailureStatus(err)
			blocked, recordErr := apiStore.ObserveKeyFailure(googleStudioKeys.ID, key.ID, model, time.Now(), status, nil)
			if recordErr != nil {
				activity.emit("error", key.ID, 503, "Could not record API cooldown", time.Time{})
				googleError(w, 503, "API cooldown state unavailable")
				return
			}
			reason := apiKeyFailureReason(status)
			activity.emit("error", key.ID, status, reason, blocked.Until)
			triedIDs[key.ID] = true
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			now := time.Now()
			violations := geminiquota.Parse429(now, resp.Header, raw)
			if err := store.Observe(key, model, now, violations); err != nil {
				activity.emit("error", key.ID, 503, "Could not record Google AI Studio quota", time.Time{})
				googleError(w, 503, "Google AI Studio quota state unavailable")
				return
			}
			latest := latestGoogleViolation(violations)
			activity.emit("error", key.ID, 429, latest.Reason(), latest.Until)
			triedIDs[key.ID] = true
			if key.Project != "" {
				triedProjects[key.Project] = true
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			status := resp.StatusCode
			if !apipool.IsKeyFailure(status) {
				activity.emit("error", key.ID, status, apiStatusReason(status), time.Time{})
				googleError(w, status, "Google AI Studio returned "+http.StatusText(status))
				return
			}
			blocked, recordErr := apiStore.ObserveKeyFailure(googleStudioKeys.ID, key.ID, model, time.Now(), status, resp.Header)
			if recordErr != nil {
				activity.emit("error", key.ID, 503, "Could not record API cooldown", time.Time{})
				googleError(w, 503, "API cooldown state unavailable")
				return
			}
			reason := apiKeyFailureReason(status)
			activity.emit("error", key.ID, status, reason, blocked.Until)
			triedIDs[key.ID] = true
			continue
		}
		defer resp.Body.Close()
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
	if terminalStatus == 0 {
		terminalStatus = http.StatusServiceUnavailable
	}
	activity.emit("blocked", "", terminalStatus, terminalReason, terminalUntil)
	message := apiPoolExhaustedMessage
	if g.route.pinned {
		message = apiAccountUnavailableMessage
	}
	googleExhausted(w, message, terminalReason, terminalStatus, terminalUntil)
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
