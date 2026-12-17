package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"

	"herdr-pool/internal/geminiquota"
)

const apiPoolExhaustedMessage = "Pool exhausted"
const apiAccountUnavailableMessage = "Account unavailable"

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

func apiExhaustionMessage(message, reason string, status int, until time.Time) string {
	if message == "" {
		message = apiPoolExhaustedMessage
	}
	text := message
	if reason != "" {
		text += ". Cause: " + reason
	}
	if status != 0 {
		text += " (upstream status " + strconv.Itoa(status) + ")"
	}
	if !until.IsZero() {
		text += ". Earliest reset " + geminiquota.ResetTime(until)
	}
	return text
}

func apiKeyFailureReason(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "Provider authentication denied the request"
	case http.StatusPaymentRequired:
		return "Provider billing denied the request"
	case http.StatusForbidden:
		return "Provider policy denied the request"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "Provider timed out"
	case http.StatusBadGateway:
		return "Provider connection failed"
	case http.StatusServiceUnavailable:
		return "Provider unavailable"
	default:
		if status >= 500 && status <= 599 {
			return "Provider server failed"
		}
		return "Provider returned an error"
	}
}
