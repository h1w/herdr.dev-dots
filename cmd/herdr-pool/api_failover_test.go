package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
