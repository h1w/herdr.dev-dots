package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
)

const anthropicRequestLimit = 32 << 20

type anthropicMessagesRequest struct {
	Model     string `json:"model"`
	Effort    string `json:"reasoning_effort"`
	Reasoning struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	OutputConfig struct {
		Effort string `json:"effort"`
	} `json:"output_config"`
	Thinking struct {
		Type string `json:"type"`
	} `json:"thinking"`
}

type anthropicUpstreamTarget struct {
	url     string
	body    []byte
	secret  string
	proxy   *url.URL
	headers map[string]string
}

type anthropicGatewayFailure struct {
	status  int
	message string
}

func anthropicFailure(status int, message string) *anthropicGatewayFailure {
	return &anthropicGatewayFailure{status: status, message: message}
}

// anthropicMessagesGateway owns the security-critical request pipeline shared
// by the local ZCode and Command Code inference gateways: constant-time local
// token authentication, bounded body reads, selected-model validation,
// credential-isolated upstream requests, redacted status mapping and streaming
// response forwarding. Provider-specific policy, effort and credential checks
// are supplied by prepare.
type anthropicMessagesGateway struct {
	provider string
	token    string
	client   *http.Client
	prepare  func(*http.Request, []byte, anthropicMessagesRequest) (anthropicUpstreamTarget, *anthropicGatewayFailure)
}

func (g *anthropicMessagesGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bearer := subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+g.token))
	key := subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Api-Key")), []byte(g.token))
	if g.token == "" || (bearer|key) != 1 {
		compatibleError(w, http.StatusUnauthorized, "Invalid Pool token")
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		compatibleError(w, http.StatusForbidden, "Only "+g.provider+" inference is available")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, anthropicRequestLimit))
	if err != nil {
		compatibleError(w, http.StatusRequestEntityTooLarge, g.provider+" request exceeds 32 MiB")
		return
	}
	var req anthropicMessagesRequest
	if json.Unmarshal(body, &req) != nil || !hasSelectedAPIModel(body, req.Model) {
		compatibleError(w, http.StatusBadRequest, "Invalid "+g.provider+" model request")
		return
	}
	target, failure := g.prepare(r, body, req)
	if failure != nil {
		compatibleError(w, failure.status, failure.message)
		return
	}
	ctx := context.WithValue(r.Context(), apiProxyContextKey{}, target.proxy)
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, target.url, bytes.NewReader(target.body))
	if err != nil {
		compatibleError(w, http.StatusInternalServerError, "Cannot construct "+g.provider+" request")
		return
	}
	upstream.Header.Set("Authorization", "Bearer "+target.secret)
	upstream.Header.Set("Content-Type", "application/json")
	for name, value := range target.headers {
		upstream.Header.Set(name, value)
	}
	client := g.client
	if client == nil {
		client = http.DefaultClient
	}
	if client.CheckRedirect == nil {
		// The production gateway client already disables redirects. Keep the
		// same no-follow guarantee for callers passing a default client.
		noFollow := *client
		noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &noFollow
	}
	resp, err := client.Do(upstream)
	if err != nil {
		compatibleError(w, http.StatusBadGateway, g.provider+" request failed")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Never echo provider bodies or headers into a session.
		status := resp.StatusCode
		message := g.provider + " inference failed"
		switch status {
		case http.StatusBadRequest:
			message = g.provider + " rejected the request. Check the model and effort."
		case http.StatusUnauthorized:
			message = g.provider + " rejected the API key"
		case http.StatusPaymentRequired, http.StatusForbidden:
			message = g.provider + " denied access. Check your plan, model access and credits."
		case http.StatusTooManyRequests:
			message = g.provider + " rate limit reached"
		}
		if status < 400 {
			status = http.StatusBadGateway
		}
		compatibleError(w, status, message)
		return
	}
	streamAPIResponse(w, resp, func(error, bool) {})
}
