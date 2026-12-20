package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"herdr-pool/internal/apipool"
)

type timeoutFailure struct{}

func (timeoutFailure) Error() string   { return "fixture timeout" }
func (timeoutFailure) Timeout() bool   { return true }
func (timeoutFailure) Temporary() bool { return true }

func TestAPIFailoverStatusAndTransportClassification(t *testing.T) {
	for _, status := range []int{401, 402, 403, 408, 500, 503, 599} {
		if !apipool.IsKeyFailure(status) {
			t.Errorf("status %d should be eligible for failover", status)
		}
	}
	for _, status := range []int{200, 302, 307, 400, 404, 429} {
		if apipool.IsKeyFailure(status) {
			t.Errorf("status %d should not use generic failover", status)
		}
	}
	if got := apiTransportFailureStatus(timeoutFailure{}); got != http.StatusGatewayTimeout {
		t.Errorf("timeout status = %d, want 504", got)
	}
	if got := apiTransportFailureStatus(context.DeadlineExceeded); got != http.StatusGatewayTimeout {
		t.Errorf("context timeout status = %d, want 504", got)
	}
	if got := apiTransportFailureStatus(errors.New("connection refused")); got != http.StatusBadGateway {
		t.Errorf("connection status = %d, want 502", got)
	}
}

func TestAPIClientCancellationNeverRetriesOrPausesAKey(t *testing.T) {
	for _, provider := range []string{"fixture", "openrouter", "google-ai-studio"} {
		t.Run(provider, func(t *testing.T) {
			path, body := "/v1/chat/completions", sampleAPIRequest
			var route apiRoute
			if provider == googleStudioKeys.ID {
				route, _, _ = newGoogleRouteFixture(t)
				path, body = googleTestPath, "{}"
			} else {
				route, _, _ = compatibleFixture(t, provider, "")
			}
			monitor := newActivityMonitor(route)
			route.activity = monitor.record
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			g := apiGateway{route: route, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				cancel()
				return nil, req.Context().Err()
			})}}
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+g.token)
			req.Header.Set("x-goog-api-key", g.token)
			g.ServeHTTP(httptest.NewRecorder(), req)
			got := monitor.snapshot(nil, nil)
			if calls != 1 || got.Attempts != 1 || got.Retries != 0 || got.Errors != 0 || got.Blocked != 0 ||
				len(got.Active) != 0 || len(got.Events) != 2 || got.Events[1].Kind != "canceled" {
				t.Fatalf("client cancellation was treated as a key failure: %+v", got)
			}
			for _, account := range got.Accounts {
				if account.UntilMS != 0 || account.Reason != "" {
					t.Fatalf("client cancellation disabled a healthy key: %+v", account)
				}
			}
		})
	}
}

func TestLocalGatewayErrorsDisableRetries(t *testing.T) {
	for name, write := range map[string]func(http.ResponseWriter){
		"compatible": func(w http.ResponseWriter) {
			compatibleError(w, http.StatusServiceUnavailable, "API cooldown state unavailable")
		},
		"google": func(w http.ResponseWriter) {
			googleError(w, http.StatusServiceUnavailable, "Google AI Studio quota state unavailable")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			write(w)
			if w.Header().Get("X-Should-Retry") != "false" || w.Header().Get("Retry-After") != "" {
				t.Fatalf("local error included retry behavior: %v", w.Header())
			}
		})
	}
}

// An immediate error may start a new attempt. A silent request must not
// multiply its deadline by the number of credentials in the pool.
func TestAPIResponseBudget(t *testing.T) {
	for _, provider := range []string{"fixture", "openrouter", "google-ai-studio", "pinned"} {
		t.Run(provider, func(t *testing.T) {
			var route apiRoute
			google := provider == googleStudioKeys.ID || provider == "pinned"
			if google {
				route, _, _ = newGoogleRouteFixture(t)
			} else {
				route, _, _ = compatibleFixture(t, provider, "")
			}
			if provider == "pinned" {
				route.allowed, route.pinned = route.allowed[:1], true
			}
			calls := 0
			monitor := newActivityMonitor(route)
			route.activity = monitor.record
			const limit = 250 * time.Millisecond
			g := &apiGateway{route: route, token: "fixture", initialResponseTimeoutOverride: limit,
				client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 && !route.pinned {
						time.Sleep(60 * time.Millisecond)
						return fixtureReply(503, ""), nil
					}
					<-req.Context().Done()
					return nil, req.Context().Err()
				})}}
			var w *httptest.ResponseRecorder
			if google {
				w = callGoogleGateway(g, googleTestPath, g.token)
			} else {
				w = compatibleCall(g, "/v1/chat/completions", sampleAPIRequest)
			}
			wantCalls := 2
			if route.pinned {
				wantCalls = 1
			}
			wantReason := apiDeadlineReason
			if google {
				wantReason = "Google AI Studio did not start responding after " + strconv.Itoa(wantCalls) + " attempt"
			}
			if w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" || calls != wantCalls ||
				!strings.Contains(w.Body.String(), wantReason) ||
				strings.Contains(w.Body.String(), "exhausted") || strings.Contains(w.Body.String(), "reset") {
				t.Fatalf("unexpected deadline response: %d %q after %d attempts", w.Code, w.Body.String(), calls)
			}
			if google && !route.pinned && !strings.Contains(w.Body.String(), "(last HTTP 503)") {
				t.Fatalf("missing last real HTTP status: %q", w.Body.String())
			}
			if google && strings.Contains(w.Body.String(), "HTTP 504") {
				t.Fatalf("local timeout called HTTP 504: %q", w.Body.String())
			}
			s := monitor.snapshot(nil, nil)
			if s.JEVPausedUntilMS != 0 {
				t.Fatal("a short tail or one pinned key must not pause future JEV selections")
			}
			if len(s.Active) != 0 || s.Attempts != uint64(wantCalls) || s.Requests != 1 || s.Retries != uint64(wantCalls-1) ||
				len(s.Events) != 2*wantCalls+1 || s.Events[len(s.Events)-1].Kind != "blocked" ||
				s.Events[len(s.Events)-1].Source != "deadline" || s.Events[len(s.Events)-2].Source != "deadline" {
				t.Fatalf("budget events = %+v", s)
			}
			deadline := s.Events[0].DeadlineMS
			if deadline <= s.Events[0].AtMS || deadline-s.Events[0].AtMS > limit.Milliseconds() {
				t.Fatalf("missing or inflated deadline: %+v", s.Events[0])
			}
			for _, e := range s.Events {
				if e.Kind == "attempt" && e.DeadlineMS != deadline {
					t.Fatalf("attempt extended the deadline: %+v", e)
				}
			}
			for _, a := range s.Accounts {
				if a.ID == s.Events[0].Account {
					code := "503"
					if route.pinned {
						code = "504"
					}
					if a.UntilMS <= s.NowMS || !strings.Contains(a.Reason, code) {
						t.Fatalf("actual %s not recorded: %+v", code, a)
					}
				} else if a.UntilMS != 0 || a.Reason != "" {
					t.Fatalf("request deadline counted as key failure: %+v", a)
				}
			}
			if route.pinned {
				w = callGoogleGateway(g, googleTestPath, g.token)
				if calls != 1 || w.Code != 400 || !strings.Contains(w.Body.String(), "Account unavailable") {
					t.Fatalf("pinned key was used repeatedly after a full timeout: %d calls, %s", calls, w.Body.String())
				}
			}
		})
	}
}

// Google retries one silent key on another account while sharing the budget.
func TestGoogleSilentKeyRetriesWithinBudget(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	monitor := newActivityMonitor(route)
	route.activity = monitor.record
	calls := 0
	g := &apiGateway{
		route: route, token: "fixture",
		initialResponseTimeoutOverride: 200 * time.Millisecond,
		attemptTimeoutOverride:         100 * time.Millisecond,
		client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return fixtureReply(200, "data: {}\n\n"), nil
		})},
	}
	started := time.Now()
	w := callGoogleGateway(g, googleTestPath, g.token)
	if w.Code != 200 || w.Body.String() != "data: {}\n\n" || calls != 2 {
		t.Fatalf("silent retry = %d calls, HTTP %d %q", calls, w.Code, w.Body.String())
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("retry did not stay inside the short budget: %s", elapsed)
	}
	s := monitor.snapshot(nil, nil)
	if s.Attempts != 2 || s.Retries != 1 || s.Errors != 1 || len(s.Active) != 0 || len(s.Events) != 5 {
		t.Fatalf("silent retry activity = %+v", s)
	}
	first, failure, retry, streaming, success := s.Events[0], s.Events[1], s.Events[2], s.Events[3], s.Events[4]
	if first.Kind != "attempt" || failure.Kind != "error" || failure.Source != "deadline" || failure.Status != http.StatusGatewayTimeout ||
		failure.Account != first.Account || failure.UntilMS <= s.NowMS || failure.DeadlineMS == 0 ||
		retry.Kind != "attempt" || retry.Account == first.Account || streaming.Kind != "streaming" || success.Kind != "success" {
		t.Fatalf("silent retry events = %+v", s.Events)
	}
	for _, account := range s.Accounts {
		if account.ID == first.Account {
			if account.UntilMS <= s.NowMS || !strings.Contains(account.Reason, "504") {
				t.Fatalf("silent key was not persisted as timed out: %+v", account)
			}
		} else if account.UntilMS != 0 || account.Reason != "" {
			t.Fatalf("healthy key was paused: %+v", account)
		}
	}
}

// An early transport/connect timeout is a network failure, not the local
// attempt deadline, and still retries another key inside the budget.
func TestGoogleEarlyTransportTimeoutStaysNetworkSource(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	monitor := newActivityMonitor(route)
	route.activity = monitor.record
	calls := 0
	g := &apiGateway{
		route: route, token: "fixture",
		initialResponseTimeoutOverride: 400 * time.Millisecond,
		attemptTimeoutOverride:         200 * time.Millisecond,
		client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return nil, timeoutFailure{}
			}
			return fixtureReply(200, "data: {}\n\n"), nil
		})},
	}
	if w := callGoogleGateway(g, googleTestPath, g.token); calls != 2 || w.Code != 200 {
		t.Fatalf("early timeout retry = %d calls, HTTP %d %q", calls, w.Code, w.Body.String())
	}
	s := monitor.snapshot(nil, nil)
	if len(s.Events) != 5 || s.Events[1].Kind != "error" || s.Events[1].Source != "network" ||
		s.Events[1].Status != http.StatusGatewayTimeout || s.Errors != 1 {
		t.Fatalf("early timeout classified as local deadline: %+v", s.Events)
	}
}

// The shared 2x budget bounds full stalls to two attempts; no third key is tried.
func TestGoogleSilentBudgetStopsAfterTwoFullAttempts(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	monitor := newActivityMonitor(route)
	route.activity = monitor.record
	calls := 0
	g := &apiGateway{
		route: route, token: "fixture",
		initialResponseTimeoutOverride: 600 * time.Millisecond,
		attemptTimeoutOverride:         300 * time.Millisecond,
		client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls > 2 {
				return fixtureReply(200, "data: {}\n\n"), nil
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})},
	}
	started := time.Now()
	w := callGoogleGateway(g, googleTestPath, g.token)
	elapsed := time.Since(started)
	if calls != 2 || w.Code != http.StatusBadRequest || w.Header().Get("X-Should-Retry") != "false" ||
		!strings.Contains(w.Body.String(), "Google AI Studio did not start responding after 2 attempts") ||
		strings.Contains(w.Body.String(), "HTTP 504") ||
		strings.Contains(w.Body.String(), "exhausted") || strings.Contains(w.Body.String(), "reset") {
		t.Fatalf("budget stop = %d calls, HTTP %d %q", calls, w.Code, w.Body.String())
	}
	if elapsed < 550*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("budget stop took %s, want near the shared 600ms budget", elapsed)
	}
	s := monitor.snapshot(nil, nil)
	if s.Attempts != 2 || s.Retries != 1 || s.Errors != 2 || len(s.Active) != 0 || len(s.Events) != 5 {
		t.Fatalf("budget activity = %+v", s)
	}
	last := s.Events[len(s.Events)-1]
	if last.Kind != "blocked" || last.Source != "deadline" || last.Status != http.StatusGatewayTimeout ||
		!strings.Contains(last.Reason, "after 2 attempts") || last.DeadlineMS == 0 ||
		s.Events[1].Source != "deadline" || s.Events[3].Source != "deadline" ||
		s.Events[1].DeadlineMS >= last.DeadlineMS {
		t.Fatalf("budget deadlines = %+v", s.Events)
	}
	attempted := map[string]bool{s.Events[0].Account: true, s.Events[2].Account: true}
	cooling := 0
	for _, account := range s.Accounts {
		if attempted[account.ID] {
			if account.UntilMS <= s.NowMS || !strings.Contains(account.Reason, "504") {
				t.Fatalf("silent key missing cooldown: %+v", account)
			}
			cooling++
		} else if account.UntilMS != 0 || account.Reason != "" {
			t.Fatalf("untried key was paused: %+v", account)
		}
	}
	if cooling != 2 {
		t.Fatalf("silent keys cooldown = %+v", s.Accounts)
	}
	if s.JEVPausedUntilMS <= s.NowMS || !strings.Contains(w.Body.String(), "JEV will skip this model") || s.SharedPause != nil {
		t.Fatalf("missing JEV-only pause: %+v", s)
	}
	// A title request can still use the remaining key in this chat. Its
	// success must not undo the routing decision for the failed task.
	if w := callGoogleGateway(g, googleTestPath, g.token); w.Code != 200 || calls != 3 || monitor.snapshot(nil, nil).JEVPausedUntilMS != s.JEVPausedUntilMS {
		t.Fatalf("unexpected recovery behavior: HTTP %d after %d attempts", w.Code, calls)
	}
}

// Partial real SSE bytes are output: a stalled first event must not replay.
func TestGooglePartialRealOutputNeverRetries(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	monitor := newActivityMonitor(route)
	route.activity = monitor.record
	var calls atomic.Int32
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"partial`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	g := &apiGateway{
		route: route, token: "fixture",
		initialResponseTimeoutOverride: 400 * time.Millisecond,
		attemptTimeoutOverride:         80 * time.Millisecond,
		client:                         &http.Client{},
	}
	// Deliver the fixture via a custom transport base URL while keeping route
	// credentials and state unchanged.
	origClient := g.client
	g.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.URL.Scheme, req.URL.Host = "http", srv.Listener.Addr().String()
		return origClient.Do(req)
	})}
	w := callGoogleGateway(g, googleTestPath, g.token)
	waitUpstreamClosed(t, done)
	if calls.Load() != 1 || w.Code != http.StatusBadRequest || w.Header().Get("X-Should-Retry") != "false" ||
		!strings.Contains(w.Body.String(), "Incomplete first response") || strings.Contains(w.Body.String(), "HTTP 504") {
		t.Fatalf("partial output was replayed: %d calls, HTTP %d %q", calls.Load(), w.Code, w.Body.String())
	}
	s := monitor.snapshot(nil, nil)
	if s.Attempts != 1 || s.Retries != 0 || s.Errors != 1 || len(s.Events) != 3 ||
		s.Events[1].Source != "deadline" || s.Events[1].DeadlineMS == 0 {
		t.Fatalf("partial output activity = %+v", s)
	}
}

func TestAPIResponseBudgetPausesOnlySilentKey(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	monitor := newActivityMonitor(route)
	route.activity = monitor.record
	calls := 0
	g := &apiGateway{route: route, token: "fixture", initialResponseTimeoutOverride: 300 * time.Millisecond,
		client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return fixtureReply(200, "data: {}\n\n"), nil
		})}}
	if w := callGoogleGateway(g, googleTestPath, g.token); calls != 1 || w.Code != 400 ||
		!strings.Contains(w.Body.String(), "Google AI Studio did not start responding after 1 attempt") ||
		strings.Contains(w.Body.String(), "HTTP 504") {
		t.Fatalf("unbounded timeout: %d calls, %d %q", calls, w.Code, w.Body.String())
	}
	s := monitor.snapshot(nil, nil)
	if s.Accounts[0].UntilMS <= s.NowMS || s.Accounts[1].UntilMS != 0 || s.Accounts[2].UntilMS != 0 {
		t.Fatalf("expected only the silent key paused: %+v", s.Accounts)
	}
	if w := callGoogleGateway(g, googleTestPath, g.token); w.Code != 200 || calls != 2 {
		t.Fatalf("healthy key unavailable after timeout: %d calls, %d %q", calls, w.Code, w.Body.String())
	}
	s = monitor.snapshot(nil, nil)
	if last := s.Events[len(s.Events)-1]; last.Kind != "success" || last.Account == s.Accounts[0].ID {
		t.Fatalf("silent key immediately reused: %+v", s.Events)
	}
}
