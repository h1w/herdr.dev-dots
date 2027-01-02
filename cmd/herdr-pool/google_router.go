package main

import (
	"context"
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
func googleKeyCooldown(state geminiquota.Snapshot, failures apipool.Snapshot, key geminiquota.Key, model string, now time.Time) apiCooldown {
	quota := state.Blocked(key, model, now)
	fail := failures.Blocked(googleStudioKeys.ID, key.ID, strings.TrimPrefix(model, "google/"), now)
	if fail.Until.After(quota.Until) {
		return keyCooldown(fail)
	}
	return googleQuotaCooldown(quota)
}

func googleQuotaCooldown(v geminiquota.Violation) apiCooldown {
	if v.Until.IsZero() {
		return apiCooldown{}
	}
	status := http.StatusTooManyRequests
	if v.Window == "unavailable" {
		status = http.StatusServiceUnavailable
	}
	return apiCooldown{status, v.Reason(), v.Until}
}

func googleModelCooldowns(state geminiquota.Snapshot, failures apipool.Snapshot, readErr error, account Account, models []ModelInfoSnap, now time.Time) map[string]ModelCooldown {
	var out map[string]ModelCooldown
	key := geminiquota.Key{ID: account.ID, Project: account.QuotaProject}
	for _, model := range models {
		var cd ModelCooldown
		if readErr != nil {
			cd.Reason = "Google AI Studio quota state unavailable"
		} else if block := googleKeyCooldown(state, failures, key, model.ID, now); !block.until.IsZero() {
			cd = ModelCooldown{ResetTime: geminiquota.ResetTime(block.until), Reason: block.reason}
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

// A provider outage can otherwise replay a single prompt on every key in a
// large pool. Allow a third attempt to recover, then stop before reserving
// more keys if the failures span independent projects.
const googleOutageAttempts = 3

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
	unavailable := &googleUnavailableRecord{}
	r = r.WithContext(context.WithValue(r.Context(), googleUnavailableContextKey{}, unavailable))
	activity := g.newActivityRequest()
	defer func() {
		// Preserve TestAPIResponseBudget invariant: when a fallback key hits
		// the local budget deadline on a short tail, do not flush a broader
		// geminiquota unavailable mark onto untouched sibling keys.
		if !activity.localTimeout {
			unavailable.flush(g.route.paths.DataDir)
		}
	}()
	store := geminiquota.Store{DataDir: g.route.paths.DataDir}
	apiStore := apipool.Store{DataDir: g.route.paths.DataDir}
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
		// Recompute on each pass. A concurrent quota observation, revocation
		// or expired cooldown can change which account recovers first.
		var terminal apiCooldown
		keys := make([]geminiquota.Key, 0, len(ids))
		for _, id := range ids {
			project := creds[id].project
			key := geminiquota.Key{ID: id, Project: project}
			if block := googleKeyCooldown(quotaState, apiState, key, model, now); !block.until.IsZero() {
				terminal.earliest(block)
				continue
			}
			if triedIDs[id] || project != "" && triedProjects[project] {
				continue
			}
			keys = append(keys, key)
		}
		if len(keys) == 0 {
			if activity.localTimeout {
				activity.stopForDeadline(w)
				return
			}
			activity.exhausted(w, terminal)
			return
		}
		if activity.stopBeforeAttempt(w, r) {
			return
		}
		if len(activity.googleFailures) >= googleOutageAttempts && geminiquota.MultipleProjects(activity.googleFailures) {
			reason := activity.googleFailureReason("is temporarily unavailable") + activity.googleRoutingNotice()
			activity.emit("blocked", "", 0, reason, time.Time{})
			compatibleError(w, http.StatusBadRequest, reason)
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), activity.deadline)
		key, block, err := store.ReserveContext(ctx, keys, model, time.Now())
		cancel()
		if activity.stopBeforeAttempt(w, r) {
			return
		}
		if err != nil {
			activity.emit("blocked", "", 503, "Google AI Studio quota state unavailable", time.Time{})
			googleError(w, 503, "Google AI Studio quota state unavailable")
			return
		}
		if key.ID == "" {
			terminal.earliest(googleQuotaCooldown(block))
			activity.exhausted(w, terminal)
			return
		}
		triedIDs[key.ID] = true
		resp, retry := activity.tryKey(w, r, target, body, key.ID, creds[key.ID])
		if retry {
			continue
		}
		if resp == nil {
			return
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
			if apiResponseSource(resp) == "" {
				activity.lastHTTPStatus = http.StatusTooManyRequests
			}
			activity.emitFrom(apiResponseSource(resp), "error", key.ID, 429, latest.Reason(), latest.Until)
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
		unavailable.flush(g.route.paths.DataDir)
		var inStreamFailure atomic.Bool
		store.TrackResponseWithProviderError(resp, key, model, func(status int, violations []geminiquota.Violation) {
			inStreamFailure.Store(true)
			if status == http.StatusTooManyRequests {
				latest := latestGoogleViolation(violations)
				activity.emitFrom("stream", "error", key.ID, status, latest.Reason(), latest.Until)
				return
			}
			activity.streamFailure(key.ID, status, resp.Header)
		})
		activity.stream(w, r, resp, key.ID, inStreamFailure.Load)
		return
	}
	activity.emit("canceled", "", 0, "Request canceled", time.Time{})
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
