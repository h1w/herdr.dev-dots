package main

import (
	"net/http"
	"strings"
	"time"
)

// apiEvent is a value snapshot of one gateway transition. Keep reasons fixed
// and human-readable; provider text and request data must never enter events.
type apiEvent struct {
	AtMS       int64  `json:"at_ms"`
	Request    uint64 `json:"request"`
	Attempt    int    `json:"attempt"`
	Kind       string `json:"kind"`
	Account    string `json:"account,omitempty"`
	Status     int    `json:"status,omitempty"`
	Reason     string `json:"reason,omitempty"`
	UntilMS    int64  `json:"until_ms,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

type apiActivity struct {
	gateway        *apiGateway
	request        uint64
	started        time.Time
	attemptStarted time.Time
	attempt        int
}

func (g *apiGateway) newActivityRequest() *apiActivity {
	return &apiActivity{gateway: g, request: g.requests.Add(1), started: time.Now()}
}

func (a *apiActivity) beginAttempt(account string) {
	a.attempt++
	a.attemptStarted = time.Now()
	a.emit("attempt", account, 0, "", time.Time{})
}

func (a *apiActivity) emit(kind, account string, status int, reason string, until time.Time) {
	g := a.gateway
	if g.route.activity == nil {
		return
	}
	if !safeAPIAccountID(account) {
		account = ""
	}
	e := apiEvent{
		AtMS: time.Now().UnixMilli(), Request: a.request, Attempt: a.attempt,
		Kind: kind, Account: account, Status: status, Reason: reason,
	}
	if !until.IsZero() {
		e.UntilMS = until.UnixMilli()
	}
	started := a.attemptStarted
	if started.IsZero() {
		started = a.started
	}
	e.DurationMS = max(0, time.Since(started).Milliseconds())
	g.route.activity(e)
}

func (a *apiActivity) transportFailure(r *http.Request, account string) {
	if r.Context().Err() != nil {
		a.emit("canceled", account, 0, "Request canceled", time.Time{})
		return
	}
	a.emit("error", account, http.StatusBadGateway, "Provider connection failed", time.Time{})
}

func (a *apiActivity) stream(w http.ResponseWriter, r *http.Request, resp *http.Response, account string, knownFailure func() bool) {
	a.emit("streaming", account, resp.StatusCode, "", time.Time{})
	streamAPIResponse(w, resp, func(err error, upstream bool) {
		if err == nil {
			if knownFailure == nil || !knownFailure() {
				a.emit("success", account, resp.StatusCode, "", time.Time{})
			}
			return
		}
		if knownFailure != nil && knownFailure() {
			return
		}
		if r.Context().Err() != nil {
			a.emit("canceled", account, resp.StatusCode, "Request canceled during streaming", time.Time{})
			return
		}
		if !upstream {
			a.emit("canceled", account, resp.StatusCode, "Client disconnected during streaming", time.Time{})
			return
		}
		a.emit("error", account, resp.StatusCode, "Provider stream truncated", time.Time{})
	})
}

func safeAPIAccountID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-.", r)) {
			return false
		}
	}
	return true
}

func apiStatusReason(status int) string {
	switch status {
	case 401:
		return "Provider authentication failed"
	case 403:
		return "Provider policy denied the request"
	case 429:
		return "Provider rate limited the request"
	case 503:
		return "Provider unavailable"
	default:
		return "Provider returned an error"
	}
}
