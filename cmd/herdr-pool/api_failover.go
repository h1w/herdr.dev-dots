package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
)

type googleUnavailableObservation struct {
	key    geminiquota.Key
	model  string
	at     time.Time
	header http.Header
	body   []byte
}

type googleUnavailableRecord struct {
	observations []googleUnavailableObservation
}

type googleUnavailableContextKey struct{}

func (r *googleUnavailableRecord) add(key geminiquota.Key, model string, at time.Time, header http.Header, body []byte) {
	if r == nil {
		return
	}
	r.observations = append(r.observations, googleUnavailableObservation{
		key: key, model: model, at: at, header: header, body: body,
	})
}

// Flush once the request has chosen how to finish. Deferring keeps the
// gateway's own same-request key rotation intact while still sharing 503
// evidence with the Hindsight sidecar through the common quota store.
func (r *googleUnavailableRecord) flush(dataDir string) {
	if r == nil || len(r.observations) == 0 {
		return
	}
	observations := r.observations
	r.observations = nil
	store := geminiquota.Store{DataDir: dataDir}
	for _, observation := range observations {
		_, _ = store.ObserveUnavailable(observation.key, observation.model, observation.at, observation.header, observation.body)
	}
}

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

func (a *apiActivity) deadlineError() string {
	if a.gateway.route.provider.ID != googleStudioKeys.ID {
		return apiDeadlineReason
	}
	if a.attempt == 0 {
		return "Google AI Studio did not start responding before the response deadline"
	}
	return a.googleFailureReason("did not start responding")
}

func (a *apiActivity) googleFailureReason(detail string) string {
	word := "attempts"
	if a.attempt == 1 {
		word = "attempt"
	}
	reason := "Google AI Studio " + detail + " after " + strconv.Itoa(a.attempt) + " " + word
	if a.lastHTTPStatus != 0 {
		reason += " (last HTTP " + strconv.Itoa(a.lastHTTPStatus) + ")"
	}
	return reason
}

// Defer the routing decision until failover has actually failed. A healthy
// fallback is evidence the model is still usable in this Space.
func (a *apiActivity) googleRoutingNotice() string {
	if len(a.googleFailures) < 2 {
		return ""
	}
	route := a.gateway.route
	store := geminiquota.Store{DataDir: route.paths.DataDir}
	until, err := store.ObserveRoutingFailure(route.model.ID, time.Now(), a.googleFailures)
	if err != nil {
		return ". Could not save Google AI Studio routing state"
	}
	if until.IsZero() {
		return ""
	}
	return ". JEV will skip this model for new workers until " + geminiquota.ResetTime(until)
}

func (a *apiActivity) stopForDeadline(w http.ResponseWriter) {
	reason := a.deadlineError() + a.googleRoutingNotice()
	a.emitFrom("deadline", "blocked", "", http.StatusGatewayTimeout, reason, time.Time{})
	compatibleError(w, http.StatusBadRequest, reason)
}

func (a *apiActivity) recordKeyFailure(w http.ResponseWriter, id string, status int, headers http.Header) (apipool.Block, bool) {
	g := a.gateway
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
		return apipool.Block{}, false
	}
	return block, true
}

// tryKey handles pre-output failures shared by the Google and compatible
// gateways. Each provider handles its own quota responses and stream format.
// A nil response means either try the next key or the request has ended.
func (a *apiActivity) tryKey(w http.ResponseWriter, r *http.Request, target string, body []byte, id string, cred apiCredential) (resp *http.Response, retry bool) {
	g := a.gateway
	a.beginAttempt(id)
	resp, err := a.requestUpstream(r, target, body, cred)
	if err == nil && !apipool.IsKeyFailure(resp.StatusCode) {
		return resp, false
	}
	var status int
	var headers http.Header
	var source string
	var spentAttempt, hadOutput, shortTail bool
	if err != nil {
		if r.Context().Err() != nil {
			a.emit("canceled", id, 0, "Request canceled", time.Time{})
			return nil, false
		}
		source = "network"
		status = apiTransportFailureStatus(err)
		hadOutput = apiErrorHadOutput(err)
		spentAttempt = status == http.StatusGatewayTimeout && !time.Now().Before(a.attemptDeadline)
		fullLimit := min(g.initialResponseTimeout(), g.responseBudget())
		window := a.attemptDeadline.Sub(a.attemptStarted)
		shortTail = spentAttempt && fullLimit > 0 && window < fullLimit*9/10
	} else {
		status, headers = resp.StatusCode, resp.Header
		source = apiResponseSource(resp)
		var unavailableBody []byte
		googleUnavailable := g.route.provider.ID == googleStudioKeys.ID && status == http.StatusServiceUnavailable
		if googleUnavailable {
			unavailableBody, _ = io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		}
		_ = resp.Body.Close()
		if googleUnavailable {
			if record, _ := r.Context().Value(googleUnavailableContextKey{}).(*googleUnavailableRecord); record != nil {
				record.add(
					geminiquota.Key{ID: id, Project: cred.project},
					workerAPIModelID(g.route.provider, g.route.model.ID),
					time.Now(), headers.Clone(), unavailableBody,
				)
			}
		}
	}
	var block apipool.Block
	if !shortTail {
		// Pause a silent key that had a full opportunity to respond. A
		// fallback that only inherited the tail of the budget is not punished.
		var ok bool
		block, ok = a.recordKeyFailure(w, id, status, headers)
		if !ok {
			return nil, false
		}
	}
	if g.route.provider.ID == googleStudioKeys.ID && !hadOutput && !shortTail &&
		(spentAttempt || err == nil && (status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout)) {
		a.googleFailures = append(a.googleFailures, geminiquota.Key{ID: id, Project: cred.project})
	}
	if err == nil && source == "" {
		a.lastHTTPStatus = status
	}
	a.localTimeout = spentAttempt
	if spentAttempt {
		a.emitFrom("deadline", "error", id, status, apiDeadlineReason, block.Until)
	} else {
		a.emitFrom(source, "error", id, status, apiStatusReason(status), block.Until)
	}
	if hadOutput {
		// A partial first event is not a silent attempt. Prevent client
		// retries too, even if the underlying error would be retryable.
		if spentAttempt {
			source = "deadline"
		}
		reason := "Incomplete first response. Pool stopped without retrying to avoid duplicate work"
		a.emitFrom(source, "blocked", "", status, reason, time.Time{})
		compatibleError(w, http.StatusBadRequest, reason)
		return nil, false
	}
	if spentAttempt && (g.route.pinned || !time.Now().Before(a.deadline)) {
		a.stopForDeadline(w)
		return nil, false
	}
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
	notice := a.googleRoutingNotice()
	a.emit("blocked", "", c.status, c.reason+notice, c.until)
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
	message += notice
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
