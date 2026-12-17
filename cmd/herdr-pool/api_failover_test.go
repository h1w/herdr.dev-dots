package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
