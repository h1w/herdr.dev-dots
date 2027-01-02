package main

import (
	"errors"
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
	g.anthropicGateway().ServeHTTP(w, r)
}

func (g *commandCodeGateway) anthropicGateway() *anthropicMessagesGateway {
	return &anthropicMessagesGateway{
		provider: "Command Code",
		token:    g.token,
		client:   g.client,
		prepare:  g.prepareAnthropicRequest,
	}
}

func (g *commandCodeGateway) prepareAnthropicRequest(r *http.Request, body []byte, req anthropicMessagesRequest) (anthropicUpstreamTarget, *anthropicGatewayFailure) {
	const (
		unavailable  = "Command Code account, proxy, model or effort is unavailable"
		effortDenied = "Command Code effort is unavailable"
	)
	model, ok := g.models[req.Model]
	endpoint := commandcode.Endpoint(model.SupportedEndpoints)
	if !ok || endpoint == "" || r.URL.Path != "/v1"+endpoint {
		return anthropicUpstreamTarget{}, anthropicFailure(http.StatusForbidden, "Command Code model or endpoint is unavailable")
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
		return anthropicUpstreamTarget{}, anthropicFailure(http.StatusForbidden, effortDenied)
	}
	cred, err := g.credential(model, effort)
	if err != nil || cred.secret == "" {
		return anthropicUpstreamTarget{}, anthropicFailure(http.StatusForbidden, unavailable)
	}
	headers := make(map[string]string, 4)
	for _, name := range []string{"Accept", "Anthropic-Version", "Anthropic-Beta"} {
		if v := r.Header.Get(name); v != "" {
			headers[name] = v
		}
	}
	// The Provider API groups requests by conversation. OpenCode preserves
	// X-Session-ID across turns and native resumes.
	session := strings.TrimSpace(r.Header.Get("X-Session-Id"))
	if session == "" {
		session = g.session
	}
	headers["CommandCode-Session-Id"] = session
	return anthropicUpstreamTarget{
		url: g.baseURL + endpoint, body: body, secret: cred.secret, proxy: cred.proxy, headers: headers,
	}, nil
}
