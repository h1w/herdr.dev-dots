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
	"os"
	"path/filepath"
	"slices"
	"strings"

	"herdr-pool/shared/zcodecatalog"
)

// The OpenCode process receives a per-launch token, never the Z.AI/BigModel
// credential. Every request is re-authorized against the current Space policy
// and uses the account's vault credential and proxy on the host.
type zcodeGateway struct {
	token          string
	session        string
	baseURL        string
	client         *http.Client
	models         map[string]ModelInfoSnap
	credential     func(ModelInfoSnap, string) (apiCredential, error)
	resolveBaseURL func() (string, error)
}

func readZcodeVaultCredential(vault string) (apiKey, baseURL string, err error) {
	for _, rel := range []string{
		filepath.Join(".zcode", "cli", "config.json"),
		filepath.Join(".zcode", "v2", "credentials.json"),
	} {
		raw, rerr := os.ReadFile(filepath.Join(vault, rel))
		if rerr != nil || len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			continue
		}
		key, base, _ := extractZcodeKeyFromMap(obj)
		if key == "" {
			continue
		}
		if base == "" {
			base = defaultZcodeAnthropicURL
		}
		return key, base, nil
	}
	return "", "", errors.New("sign in to ZCode first")
}

func zcodeUpstreamMessagesURL(baseURL string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultZcodeAnthropicURL
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid ZCode base URL")
	}
	if strings.HasSuffix(strings.ToLower(base), "/v1") {
		return base + "/messages", nil
	}
	return base + "/v1/messages", nil
}

func zcodeCredential(p Paths, ws WorkspaceResolution, account string, model ModelInfoSnap, effort string) (apiCredential, error) {
	return zcodeCredentialFor(p, ws, account, model, effort, false)
}

func zcodeCredentialFor(p Paths, ws WorkspaceResolution, account string, model ModelInfoSnap, effort string, editProfile bool) (apiCredential, error) {
	reg, err := loadRegistry(p)
	if err != nil {
		return apiCredential{}, err
	}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	if editProfile && !slices.Contains(policy.AllowedAccounts, account) {
		policy.AllowedAccounts = append(append([]string(nil), policy.AllowedAccounts...), account)
	}
	normalizedEffort := effort
	if isZcodePolicyContext("opencode", account) {
		normalizedEffort = zcodecatalog.NormalizeEffort(normalizedEffort)
	}
	if policy.NetworkMode != NetModeOffline && !slices.Contains(policy.AllowedAccounts, account) {
		return apiCredential{}, errors.New("ZCode account is not allowed in this Space")
	}
	if policy.NetworkMode != NetModeOffline && allowsAPIModel(policy, account, model, normalizedEffort) {
		for _, a := range reg.Accounts {
			if a.ID != account || a.Pending || !isZcodeOpencodeAccount(a.Harness, a.Provider, a.AuthProvider) {
				continue
			}
			var proxy *url.URL
			if a.ProxyID != "" {
				entry, _, ok := findProxyByID(reg.Proxies, a.ProxyID)
				proxy, err = url.Parse(entry.URL)
				if !ok || err != nil || proxy.Hostname() == "" || (proxy.Scheme != "socks5" && proxy.Scheme != "socks5h") {
					return apiCredential{}, errors.New("ZCode proxy is unavailable")
				}
			}
			key, baseURL, err := readZcodeVaultCredential(p.VaultPath(account))
			if err != nil || key == "" {
				return apiCredential{}, errors.New("sign in to ZCode first")
			}
			if _, err := zcodeUpstreamMessagesURL(baseURL); err != nil {
				return apiCredential{}, errors.New("ZCode base URL is invalid")
			}
			return apiCredential{secret: key, proxy: proxy}, nil
		}
	}
	return apiCredential{}, errors.New("ZCode account, model or effort is disabled")
}

func startZcodeGateway(p Paths, ws WorkspaceResolution, network, account string, runtime *zcodeRuntime) (string, func(), error) {
	return startZcodeGatewayWithMode(p, ws, network, account, runtime, false)
}

func startZcodeGatewayWithMode(p Paths, ws WorkspaceResolution, network, account string, runtime *zcodeRuntime, editProfile bool) (string, func(), error) {
	base, token, closeGateway, err := startLocalGateway(network, "/v1", func(token string, client *http.Client) http.Handler {
		return &zcodeGateway{
			token: token, models: runtime.models, client: client,
			resolveBaseURL: func() (string, error) {
				_, baseURL, err := readZcodeVaultCredential(p.VaultPath(account))
				return baseURL, err
			},
			credential: func(m ModelInfoSnap, effort string) (apiCredential, error) {
				return zcodeCredentialFor(p, ws, account, m, effort, editProfile)
			},
		}
	})
	runtime.baseURL = base
	return token, closeGateway, err
}

func (g *zcodeGateway) messagesTarget() (string, error) {
	base := g.baseURL
	if g.resolveBaseURL != nil {
		resolved, err := g.resolveBaseURL()
		if err != nil {
			return "", err
		}
		base = resolved
	}
	return zcodeUpstreamMessagesURL(base)
}

func zcodeAuthorizedModel(models map[string]ModelInfoSnap, requested string) (ModelInfoSnap, string, bool) {
	if m, ok := models[requested]; ok {
		return m, strings.TrimSpace(requested), true
	}
	if raw, ok := strings.CutPrefix(requested, zcodeOpencodeProvider+"/"); ok && raw != "" {
		if m, found := models[raw]; found {
			return m, raw, true
		}
	}
	if m, ok := models[zcodeOpencodeProvider+"/"+requested]; ok {
		return m, requested, true
	}
	return ModelInfoSnap{}, "", false
}

// zcodeResolveEffort accepts only the native ZCode Anthropic effort shape and
// returns the canonical native level (off maps to disabled).
func zcodeResolveEffort(req struct {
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
}, model ModelInfoSnap) (string, bool) {
	if strings.TrimSpace(req.Effort) != "" || strings.TrimSpace(req.Reasoning.Effort) != "" {
		return "", false
	}
	thinkType := strings.ToLower(strings.TrimSpace(req.Thinking.Type))
	outputEffort := strings.TrimSpace(req.OutputConfig.Effort)
	effort := ""
	if thinkType == "disabled" {
		if outputEffort != "" && zcodecatalog.NormalizeEffort(outputEffort) != "disabled" {
			return "", false
		}
		effort = "disabled"
	} else {
		effort = zcodecatalog.NormalizeEffort(outputEffort)
	}
	if effort == "" {
		if len(model.ReasoningLevels) > 0 {
			return "", false
		}
		return "", true
	}
	switch effort {
	case "disabled", "low", "high", "max":
	default:
		return "", false
	}
	for _, level := range model.ReasoningLevels {
		if zcodecatalog.NormalizeEffort(level) == effort {
			return effort, true
		}
	}
	return "", false
}

func zcodeCanonicalRequestBody(body []byte, upstreamModel, effort string) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return nil, errors.New("invalid JSON request body")
	}
	delete(obj, "reasoning_effort")
	delete(obj, "reasoning")
	if upstreamModel != "" {
		encoded, err := json.Marshal(upstreamModel)
		if err != nil {
			return nil, err
		}
		obj["model"] = encoded
	}
	if effort == "disabled" {
		obj["thinking"] = json.RawMessage(`{"type":"disabled"}`)
		if raw, ok := obj["output_config"]; ok {
			var output map[string]json.RawMessage
			if json.Unmarshal(raw, &output) == nil {
				delete(output, "effort")
				if len(output) == 0 {
					delete(obj, "output_config")
				} else if encoded, err := json.Marshal(output); err == nil {
					obj["output_config"] = encoded
				}
			} else {
				delete(obj, "output_config")
			}
		}
	} else if effort != "" {
		obj["thinking"] = json.RawMessage(`{"type":"adaptive"}`)
		var output map[string]json.RawMessage
		if raw, ok := obj["output_config"]; ok {
			_ = json.Unmarshal(raw, &output)
		}
		if output == nil {
			output = map[string]json.RawMessage{}
		}
		encodedEffort, err := json.Marshal(effort)
		if err != nil {
			return nil, err
		}
		output["effort"] = encodedEffort
		encodedOutput, err := json.Marshal(output)
		if err != nil {
			return nil, err
		}
		obj["output_config"] = encodedOutput
	}
	return json.Marshal(obj)
}

func (g *zcodeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bearer := subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+g.token))
	key := subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Api-Key")), []byte(g.token))
	if g.token == "" || (bearer|key) != 1 {
		compatibleError(w, http.StatusUnauthorized, "Invalid Pool token")
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		compatibleError(w, http.StatusForbidden, "Only ZCode inference is available")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		compatibleError(w, http.StatusRequestEntityTooLarge, "ZCode request exceeds 32 MiB")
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
		compatibleError(w, http.StatusBadRequest, "Invalid ZCode model request")
		return
	}
	model, upstreamModel, ok := zcodeAuthorizedModel(g.models, req.Model)
	if !ok || r.URL.Path != "/v1/messages" {
		compatibleError(w, http.StatusForbidden, "ZCode model or endpoint is unavailable")
		return
	}
	effort, ok := zcodeResolveEffort(req, model)
	if !ok {
		compatibleError(w, http.StatusForbidden, "ZCode effort is unavailable")
		return
	}
	cred, err := g.credential(model, effort)
	if err != nil || cred.secret == "" {
		compatibleError(w, http.StatusForbidden, "ZCode account, proxy, model or effort is unavailable")
		return
	}
	upstreamBody, err := zcodeCanonicalRequestBody(body, upstreamModel, effort)
	if err != nil {
		compatibleError(w, http.StatusBadRequest, "Invalid ZCode model request")
		return
	}
	target, err := g.messagesTarget()
	if err != nil {
		compatibleError(w, http.StatusForbidden, "ZCode account, proxy, model or effort is unavailable")
		return
	}
	ctx := context.WithValue(r.Context(), apiProxyContextKey{}, cred.proxy)
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(upstreamBody))
	if err != nil {
		compatibleError(w, http.StatusInternalServerError, "Cannot construct ZCode request")
		return
	}
	upstream.Header.Set("Authorization", "Bearer "+cred.secret)
	upstream.Header.Set("x-api-key", cred.secret)
	upstream.Header.Set("Content-Type", "application/json")
	if v := r.Header.Get("Accept"); v != "" {
		upstream.Header.Set("Accept", v)
	}
	version := strings.TrimSpace(r.Header.Get("Anthropic-Version"))
	if version == "" {
		version = "2023-06-01"
	}
	upstream.Header.Set("Anthropic-Version", version)
	if beta := r.Header.Get("Anthropic-Beta"); beta != "" {
		upstream.Header.Set("Anthropic-Beta", beta)
	}
	client := g.client
	if client == nil {
		client = http.DefaultClient
	}
	clientCopy := *client
	clientCopy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if cred.proxy != nil {
		baseTransport := clientCopy.Transport
		if baseTransport == nil {
			baseTransport = http.DefaultTransport
		}
		transport, ok := baseTransport.(*http.Transport)
		if !ok {
			compatibleError(w, http.StatusForbidden, "ZCode proxy is unavailable")
			return
		}
		cloned := transport.Clone()
		cloned.Proxy = http.ProxyURL(cred.proxy)
		clientCopy.Transport = cloned
		defer cloned.CloseIdleConnections()
	}
	resp, err := clientCopy.Do(upstream)
	if err != nil {
		compatibleError(w, http.StatusBadGateway, "ZCode request failed")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Never echo provider bodies or headers into a session.
		status := resp.StatusCode
		message := "ZCode inference failed"
		switch status {
		case 400:
			message = "ZCode rejected the request. Check the model and effort."
		case 401:
			message = "ZCode rejected the API key"
		case 402, 403:
			message = "ZCode denied access. Check your plan, model access and credits."
		case 429:
			message = "ZCode rate limit reached"
		}
		if status < 400 {
			status = http.StatusBadGateway
		}
		compatibleError(w, status, message)
		return
	}
	streamAPIResponse(w, resp, func(error, bool) {})
}
