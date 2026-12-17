package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
)

type apiCooldown struct {
	status int
	reason string
	until  time.Time
}

func keyCooldown(b apipool.Block) apiCooldown {
	return apiCooldown{b.Status, b.Reason(), b.Until}
}

func (c *apiCooldown) earliest(next apiCooldown) {
	if !next.until.IsZero() && (c.until.IsZero() || next.until.Before(c.until)) {
		*c = next
	}
}

// apiTransportFailureStatus maps a pre-response transport error to the status
// persisted with the account/model block; callers must first ensure the
// incoming request was not canceled.
func apiTransportFailureStatus(err error) int {
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

// A local deadline can leave eligible keys untried. Report that separately
// from pool exhaustion and never invent a reset time for these keys.
func (a *apiActivity) stopBeforeAttempt(w http.ResponseWriter, r *http.Request) bool {
	if r.Context().Err() != nil {
		a.emit("canceled", "", 0, "Request canceled", time.Time{})
		return true
	}
	if time.Now().Before(a.deadline) {
		return false
	}
	a.stopForDeadline(w)
	return true
}

const apiDeadlineReason = "Initial response deadline reached"

func (a *apiActivity) stopForDeadline(w http.ResponseWriter) {
	a.emitFrom("deadline", "blocked", "", http.StatusGatewayTimeout, apiDeadlineReason, time.Time{})
	compatibleError(w, http.StatusBadRequest, apiDeadlineReason)
}

// tryKey handles pre-output failures shared by the Google and compatible
// gateways. Each provider handles its own quota responses and stream format.
// A nil response means either try the next key or the request has ended.
func (a *apiActivity) tryKey(w http.ResponseWriter, r *http.Request, target string, body []byte, id string, cred apiCredential) (resp *http.Response, retry bool) {
	g := a.gateway
	// The reservation may have waited for a concurrent writer.
	if a.stopBeforeAttempt(w, r) {
		return nil, false
	}
	a.beginAttempt(id)
	resp, err := a.requestUpstream(r, target, body, cred)
	if err == nil && !apipool.IsKeyFailure(resp.StatusCode) {
		return resp, false
	}
	var status int
	var headers http.Header
	var source string
	var spentBudget bool
	if err != nil {
		if r.Context().Err() != nil {
			a.emit("canceled", id, 0, "Request canceled", time.Time{})
			return nil, false
		}
		source = "network"
		status = apiTransportFailureStatus(err)
		spentBudget = status == http.StatusGatewayTimeout && !time.Now().Before(a.deadline)
		// Pause a silent key that had a full opportunity to respond. Allow
		// up to 10% for setup and fast preceding failures, but don't punish a
		// fallback which only inherited the tail of someone else's deadline.
		if spentBudget && a.deadline.Sub(a.attemptStarted) < g.initialResponseTimeout()*9/10 {
			a.emitFrom("deadline", "error", id, status, apiDeadlineReason, time.Time{})
			a.stopForDeadline(w)
			return nil, false
		}
	} else {
		status, headers = resp.StatusCode, resp.Header
		_ = resp.Body.Close()
	}
	provider := g.route.provider
	model := workerAPIModelID(provider, g.route.model.ID)
	store := apipool.Store{DataDir: g.route.paths.DataDir}
	block, err := store.ObserveKeyFailure(provider.ID, id, model, time.Now(), status, headers)
	if err != nil {
		a.emit("error", id, 503, "Could not record API cooldown", time.Time{})
		if provider.ID == googleStudioKeys.ID {
			googleError(w, 503, "API cooldown state unavailable")
		} else {
			compatibleError(w, 503, "API cooldown state unavailable")
		}
		return nil, false
	}
	if spentBudget {
		a.emitFrom("deadline", "error", id, status, apiDeadlineReason, block.Until)
		a.stopForDeadline(w)
		return nil, false
	}
	a.emitFrom(source, "error", id, status, apiStatusReason(status), block.Until)
	return nil, true
}

// An error embedded in a started stream can only affect the next request.
// Preserve the original stream even when the cooldown store is unavailable.
// Google 429s are recorded by geminiquota using their structured details.
func (a *apiActivity) streamFailure(account string, status int, headers http.Header) {
	route := a.gateway.route
	model := workerAPIModelID(route.provider, route.model.ID)
	store := apipool.Store{DataDir: route.paths.DataDir}
	var block apipool.Block
	if status == http.StatusTooManyRequests && route.provider.ID != googleStudioKeys.ID {
		block, _ = store.Observe(route.provider.ID, account, model, time.Now(), status, headers)
	} else if apipool.IsKeyFailure(status) {
		block, _ = store.ObserveKeyFailure(route.provider.ID, account, model, time.Now(), status, headers)
	}
	a.emitFrom("stream", "error", account, status, apiStatusReason(status)+" during streaming", block.Until)
}

// The provider status belongs to the activity event. A terminal local
// refusal must stop OpenCode from starting its own backoff and retry loop.
func (a *apiActivity) exhausted(w http.ResponseWriter, c apiCooldown) {
	a.emit("blocked", "", c.status, c.reason, c.until)
	message := "Pool exhausted"
	if a.gateway.route.pinned {
		message = "Account unavailable"
	}
	detail := map[string]any{"code": http.StatusBadRequest}
	if c.reason != "" {
		detail["cause"] = c.reason
		message += ". " + c.reason
	}
	if c.status != 0 {
		detail["upstream_status"] = c.status
		code := " (" + strconv.Itoa(c.status) + ")"
		if !strings.HasSuffix(message, code) {
			message += code
		}
	}
	if !c.until.IsZero() {
		reset := geminiquota.ResetTime(c.until)
		detail["earliest_reset"] = reset
		message += ". Earliest reset " + reset
	}
	detail["message"] = message
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Should-Retry", "false")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": detail})
}
