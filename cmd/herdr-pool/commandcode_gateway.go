package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"herdr-pool/shared/commandcode"
)

// The OpenCode process receives a per-launch token, never the Command Code
// credential. Each request remains bound to one vault and one fixed service.
type commandCodeGateway struct {
	token      string
	session    string
	baseURL    string
	client     *http.Client
	models     map[string]ModelInfoSnap
	credential func(ModelInfoSnap, string) (apiCredential, error)
}

func commandCodeCredential(p Paths, ws WorkspaceResolution, account string, model ModelInfoSnap, effort string) (apiCredential, error) {
	reg, err := loadRegistry(p)
	if err != nil {
		return apiCredential{}, err
	}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	if policy.NetworkMode != NetModeOffline && allowsAPIModel(policy, account, model, effort) {
		for _, a := range reg.Accounts {
			if a.ID != account || a.Pending || a.Harness != "opencode" || a.Provider != "" || !isCommandCodeAuthProvider(a.AuthProvider) {
				continue
			}
			var proxy *url.URL
			if a.ProxyID != "" {
				entry, _, ok := findProxyByID(reg.Proxies, a.ProxyID)
				proxy, err = url.Parse(entry.URL)
				if !ok || err != nil || proxy.Hostname() == "" || (proxy.Scheme != "socks5" && proxy.Scheme != "socks5h") {
					return apiCredential{}, errors.New("Command Code proxy is unavailable")
				}
			}
			key, err := commandcode.ReadKey(p.VaultPath(account))
			if err != nil {
				return apiCredential{}, errors.New("sign in to Command Code first")
			}
			return apiCredential{secret: key, proxy: proxy}, nil
		}
	}
	return apiCredential{}, errors.New("Command Code account, model or effort is disabled")
}

func startCommandCodeGateway(p Paths, ws WorkspaceResolution, network, account, session string, runtime *commandCodeRuntime) (string, func(), error) {
	base, token, closeGateway, err := startLocalGateway(network, "/v1", func(token string, client *http.Client) http.Handler {
		return &commandCodeGateway{token: token, session: session, models: runtime.models,
			client: client, baseURL: commandcode.APIBase + commandcode.ProviderPath,
			credential: func(m ModelInfoSnap, effort string) (apiCredential, error) {
				return commandCodeCredential(p, ws, account, m, effort)
			},
		}
	})
	runtime.baseURL = base
	return token, closeGateway, err
}

func (g *commandCodeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bearer := subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+g.token))
	key := subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Api-Key")), []byte(g.token))
	if g.token == "" || (bearer|key) != 1 {
		compatibleError(w, http.StatusUnauthorized, "Invalid Pool token")
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		compatibleError(w, http.StatusForbidden, "Only Command Code inference is available")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		compatibleError(w, http.StatusRequestEntityTooLarge, "Command Code request exceeds 32 MiB")
		return
	}
	var req struct {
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
	if json.Unmarshal(body, &req) != nil || !hasSelectedAPIModel(body, req.Model) {
		compatibleError(w, http.StatusBadRequest, "Invalid Command Code model request")
		return
	}
	model, ok := g.models[req.Model]
	endpoint := commandcode.Endpoint(model.SupportedEndpoints)
	if !ok || endpoint == "" || r.URL.Path != "/v1"+endpoint {
		compatibleError(w, http.StatusForbidden, "Command Code model or endpoint is unavailable")
		return
	}
	effort := req.Effort
	conflict := req.OutputConfig.Effort != "" || req.Reasoning.Effort != ""
	if endpoint == commandcode.Messages {
		effort = req.OutputConfig.Effort
		conflict = req.Effort != "" || req.Reasoning.Effort != ""
		if req.Thinking.Type == "disabled" {
			conflict = conflict || (effort != "" && effort != "off")
			effort = "off"
		}
	} else if endpoint == commandcode.Responses {
		effort = req.Reasoning.Effort
		conflict = req.Effort != "" || req.OutputConfig.Effort != ""
	}
	if conflict || (effort == "" && len(model.ReasoningLevels) > 0) || (effort != "" && !slices.Contains(model.ReasoningLevels, effort)) {
		compatibleError(w, http.StatusForbidden, "Command Code effort is unavailable")
		return
	}
	cred, err := g.credential(model, effort)
	if err != nil || cred.secret == "" {
		compatibleError(w, http.StatusForbidden, "Command Code account, proxy, model or effort is unavailable")
		return
	}
	ctx := context.WithValue(r.Context(), apiProxyContextKey{}, cred.proxy)
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, g.baseURL+endpoint, bytes.NewReader(body))
	if err != nil {
		compatibleError(w, http.StatusInternalServerError, "Cannot construct Command Code request")
		return
	}
	upstream.Header.Set("Authorization", "Bearer "+cred.secret)
	upstream.Header.Set("Content-Type", "application/json")
	for _, name := range []string{"Accept", "Anthropic-Version", "Anthropic-Beta"} {
		if v := r.Header.Get(name); v != "" {
			upstream.Header.Set(name, v)
		}
	}
	// The Provider API groups requests by conversation. OpenCode preserves
	// X-Session-ID across turns and native resumes.
	session := strings.TrimSpace(r.Header.Get("X-Session-Id"))
	if session == "" {
		session = g.session
	}
	upstream.Header.Set("CommandCode-Session-Id", session)
	resp, err := g.client.Do(upstream)
	if err != nil {
		compatibleError(w, http.StatusBadGateway, "Command Code request failed")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Avoid echoing provider error bodies or headers into a session.
		status := resp.StatusCode
		message := "Command Code inference failed"
		switch status {
		case 400:
			message = "Command Code rejected the request. Check the model and effort."
		case 401:
			message = "Command Code rejected the API key"
		case 402, 403:
			message = "Command Code denied access. Check your plan, model access and credits."
		case 429:
			message = "Command Code rate limit reached"
		}
		if status < 400 {
			status = http.StatusBadGateway
		}
		compatibleError(w, status, message)
		return
	}
	streamAPIResponse(w, resp, func(error, bool) {})
}
