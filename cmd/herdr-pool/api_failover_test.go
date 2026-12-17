package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
			if w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" || calls != wantCalls ||
				!strings.Contains(w.Body.String(), "Initial response deadline reached") ||
				strings.Contains(w.Body.String(), "exhausted") || strings.Contains(w.Body.String(), "reset") {
				t.Fatalf("unexpected deadline response: %d %q after %d attempts", w.Code, w.Body.String(), calls)
			}
			s := monitor.snapshot(nil, nil)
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
	if w := callGoogleGateway(g, googleTestPath, g.token); calls != 1 || w.Code != 400 || !strings.Contains(w.Body.String(), apiDeadlineReason) {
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
