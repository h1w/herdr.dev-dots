package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"herdr-pool/internal/apipool"
)

// The Space, provider, model, effort, explicit exclusions and any account pin
// stay fixed for a worker. Pool members follow current policy on every attempt.
type apiRoute struct {
	provider apiKeyProvider
	paths    Paths
	ws       WorkspaceResolution
	model    ModelInfoSnap
	effort   string
	pinned   bool
	// allowed only gates startup and supplies unavailable rows on read errors.
	allowed  []string
	selected string
	exclude  map[string]bool
	// Shared by the gateway and monitor. First-use defaults are only safe
	// until either has seen persisted settings.
	registrySeen *atomic.Bool
	activity     func(apiEvent)
}

func allowsAPIModel(policy ResolvedSpacePolicy, account string, model ModelInfoSnap, effort string) bool {
	if !slices.Contains(policy.AllowedAccounts, account) ||
		isModelIDDisabledOnAccount(policy, account, "opencode", model.ID, model.ID) {
		return false
	}
	levels, disabled := allowedReasoningLevelsForAccount(policy, account, "opencode", model.ID, model)
	return !disabled && (effort == "" || slices.Contains(levels, effort))
}

func newAPIRoute(p Paths, ws WorkspaceResolution, reg Registry, policy ResolvedSpacePolicy, provider apiKeyProvider, selected string, pinned bool, exclude map[string]bool, model ModelInfoSnap, effort string) apiRoute {
	route := apiRoute{
		provider: provider, paths: p, ws: ws, model: model, effort: effort,
		pinned: pinned, selected: selected, exclude: maps.Clone(exclude),
		registrySeen: new(atomic.Bool),
	}
	route.registrySeen.Store(reg.persisted || policy.HasOverrides)
	for _, a := range reg.OpenCodeAPIAccounts {
		if a.Provider != provider.ID || route.exclude[a.ID] ||
			(pinned && a.ID != selected) ||
			!apiKeyModeAllows(policy, a.ID, pinned, a.AllowHerdr, a.ManualOnly) ||
			!allowsAPIModel(policy, a.ID, model, effort) {
			continue
		}
		if a.ID == selected {
			route.allowed = append([]string{a.ID}, route.allowed...)
		} else {
			route.allowed = append(route.allowed, a.ID)
		}
	}
	return route
}

type apiCredential struct {
	secret, project, label string
	baseURL, sessionID     string
	proxy                  *url.URL
}

func (route apiRoute) credentials() ([]string, map[string]apiCredential, error) {
	ids, creds, _, err := route.resolveCredentials()
	return ids, creds, err
}

func (route apiRoute) resolveCredentials() ([]string, map[string]apiCredential, int, error) {
	reg, err := loadRegistry(route.paths)
	if err != nil {
		return nil, nil, 0, err
	}
	if route.registrySeen != nil {
		if reg.persisted {
			route.registrySeen.Store(true)
		} else if route.registrySeen.Load() {
			return nil, nil, 0, errors.New("API registry unavailable")
		}
	}
	// Do not send a new credential to an old endpoint if a registered
	// provider is removed or reconfigured during an OpenCode session.
	provider, ok := reg.apiKeyProvider(route.provider.ID)
	if !ok || provider.BaseURL != route.provider.BaseURL || provider.Env != route.provider.Env {
		return nil, nil, 0, errors.New("API provider changed")
	}
	cfg, err := loadAPIKeyConfig(route.paths, provider, "")
	if err != nil {
		return nil, nil, 0, err
	}
	// Recompute with the same snapshot used for credentials, even when keys
	// are being edited while OpenCode is running.
	reg.setOpenCodeAPIAccounts(provider, cfg)
	policy := resolveWorkspacePolicy(reg, nil, route.ws)
	if policy.NetworkMode == NetModeOffline {
		return nil, nil, 0, errors.New("offline Space")
	}
	// An empty launch grant cannot be repaired by a later policy change: no
	// gateway should have started with this route in the first place.
	if len(route.allowed) == 0 {
		return nil, nil, 0, nil
	}
	keys := make([]string, 0, len(cfg.Keys))
	creds := make(map[string]apiCredential, len(cfg.Keys))
	seen := make(map[string]bool, len(cfg.Keys))
	for _, k := range cfg.Keys {
		id := k.ID
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if route.exclude[id] || (route.pinned && id != route.selected) {
			continue
		}
		if !allowsAPIModel(policy, id, route.model, route.effort) {
			continue
		}
		if !apiKeyModeAllows(policy, id, route.pinned, k.AllowHerdr, k.ManualOnly) || !validAPIKey(k.APIKey) {
			continue
		}
		var proxy *url.URL
		if k.ProxyID != "" {
			pr, _, ok := findProxyByID(reg.Proxies, k.ProxyID)
			if !ok {
				continue
			}
			proxy, err = url.Parse(pr.URL)
			if err != nil || proxy.Hostname() == "" || (proxy.Scheme != "socks5" && proxy.Scheme != "socks5h") {
				continue // A missing or malformed proxy must never silently become direct.
			}
		}
		keys = append(keys, id)
		label := safeCatalogText(k.Label, k.APIKey)
		creds[id] = apiCredential{secret: k.APIKey, project: k.QuotaProject, label: label, proxy: proxy}
	}
	if index := slices.Index(keys, route.selected); index > 0 {
		copy(keys[1:index+1], keys[:index])
		keys[0] = route.selected
	}
	excluded := 0
	if !route.pinned {
		excluded = spaceExcludedPoolKeys(reg, policy, route.provider.ID)
	}
	return keys, creds, excluded, nil
}

// Count configured Pool keys outside a custom Space list, independently of
// model availability and temporary pauses, just like the Space settings.
func spaceExcludedPoolKeys(reg Registry, policy ResolvedSpacePolicy, providerID string) int {
	if policy.RawPolicy.UseDefaultAccounts {
		return 0
	}
	seen := make(map[string]bool, len(policy.RawPolicy.AllowedAccounts))
	for _, id := range policy.RawPolicy.AllowedAccounts {
		seen[id] = true
	}
	count := 0
	for _, account := range reg.OpenCodeAPIAccounts {
		if account.Provider == providerID && !seen[account.ID] && configuredAPIKeyMode(account) == "pool" {
			seen[account.ID] = true
			count++
		}
	}
	return count
}

type apiProxyContextKey struct{}

type apiGateway struct {
	route    apiRoute
	token    string
	client   *http.Client
	requests atomic.Uint64
	// Test-injectable total and per-attempt response ceilings. Zero keeps the
	// production defaults from api_initial_response.go. The existing override
	// remains the total budget for every provider.
	initialResponseTimeoutOverride time.Duration
	attemptTimeoutOverride         time.Duration
}

// No system-wide listener and no provider credentials inside the sandbox.
// pasta maps the host's loopback into isolated workers at 169.254.1.2.
func startAPIGateway(route apiRoute, network string) (baseURL, token string, closeGateway func(), err error) {
	suffix := "/v1"
	if route.provider.ID == googleStudioKeys.ID {
		suffix = "/v1beta"
	}
	if network != NetModeOffline && (len(route.allowed) == 0 || route.provider.BaseURL == "" || workerAPIModelID(route.provider, route.model.ID) == "") {
		return "", "", nil, errors.New("no authorized API route")
	}
	return startLocalGateway(network, suffix, func(token string, client *http.Client) http.Handler {
		return &apiGateway{route: route, token: token, client: client}
	})
}

func startLocalGateway(network, suffix string, handler func(string, *http.Client) http.Handler) (baseURL, token string, closeGateway func(), err error) {
	if network == NetModeOffline {
		return "http://127.0.0.1:0" + suffix, "offline", func() {}, nil
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", "", nil, err
	}
	token = hex.EncodeToString(nonce[:])
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", "", nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		proxy, _ := req.Context().Value(apiProxyContextKey{}).(*url.URL)
		return proxy, nil
	}
	gateway := handler(token, &http.Client{
		Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
	srv := &http.Server{Handler: gateway, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	host := "127.0.0.1"
	if network == NetModeIsolated {
		host = "169.254.1.2"
	}
	baseURL = fmt.Sprintf("http://%s:%d%s", host, ln.Addr().(*net.TCPAddr).Port, suffix)
	return baseURL, token, func() { _ = srv.Close(); transport.CloseIdleConnections() }, nil
}

func (g *apiGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.route.provider.ID == googleStudioKeys.ID {
		g.serveGoogle(w, r)
		return
	}
	g.serveOpenAI(w, r)
}

func apiRandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (a *apiActivity) requestUpstream(r *http.Request, target string, body []byte, cred apiCredential) (*http.Response, error) {
	g := a.gateway
	parent := context.WithValue(r.Context(), apiProxyContextKey{}, cred.proxy)
	expires := a.attemptDeadline
	if expires.IsZero() {
		expires = a.deadline
	}
	timeout := time.Until(expires)
	if timeout <= 0 {
		return nil, context.DeadlineExceeded
	}
	// The timer cancels only this attempt, so the retry loop can still use the
	// parent request after a timeout. Stopping it once a successful response
	// starts is what keeps an ongoing stream alive.
	ctx, cancel := context.WithCancelCause(parent)
	timer := time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
	if timeout > apiConnectTimeout {
		var stopConnect func()
		ctx, stopConnect = apiConnectTrace(ctx, cancel, apiConnectTimeout)
		defer stopConnect()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		timer.Stop()
		cancel(err)
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if g.route.provider.ID == googleStudioKeys.ID {
		req.Header.Set("x-goog-api-key", cred.secret)
	} else {
		req.Header.Set("Authorization", "Bearer "+cred.secret)
		switch g.route.provider.ID {
		case openRouterKeys.ID:
			req.Header.Set("HTTP-Referer", "https://herdr.dev")
			req.Header.Set("X-Title", "Herdr Pool")
		case "commandcode":
			if sid := strings.TrimSpace(cred.sessionID); sid != "" {
				req.Header.Set("CommandCode-Session-Id", sid)
			}
			req.Header.Set("User-Agent", "cli")
		case "go", "zen":
			sid := strings.TrimSpace(r.Header.Get("x-opencode-session"))
			if sid == "" {
				sid = strings.TrimSpace(cred.sessionID)
			}
			if sid == "" {
				sid = "ses_" + apiRandomHex(12)
			}
			reqID := strings.TrimSpace(r.Header.Get("x-opencode-request"))
			if reqID == "" {
				reqID = "req_" + apiRandomHex(8)
			}
			clientHdr := strings.TrimSpace(r.Header.Get("x-opencode-client"))
			if clientHdr == "" {
				clientHdr = "cli"
			}
			req.Header.Set("x-opencode-session", sid)
			req.Header.Set("x-opencode-request", reqID)
			req.Header.Set("x-opencode-client", clientHdr)
			ua := strings.TrimSpace(r.Header.Get("User-Agent"))
			if ua == "" {
				ua = "opencode-cli/1.0"
			}
			req.Header.Set("User-Agent", ua)
		}
	}
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		timedOut := apiInitialResponseTimedOut(ctx)
		timer.Stop()
		cancel(context.Canceled)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if timedOut {
			return nil, context.DeadlineExceeded
		}
		return nil, err
	}
	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	isSSE := apipool.IsEventStream(resp.Header)
	size := apiInitialResponseBuffer
	if isSSE {
		size = apiStreamFrameLimit
	}
	buffered := bufio.NewReaderSize(resp.Body, size)
	initial := &apiInitialResponseBody{reader: buffered, closer: resp.Body, ctx: ctx, cancel: cancel, timer: timer}
	resp.Body = initial
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Only Google 429s need the body. Never spend the full first-byte
		// timeout waiting for optional quota details, or extend the deadline.
		if resp.StatusCode == http.StatusTooManyRequests && g.route.provider.ID == googleStudioKeys.ID &&
			time.Until(expires) > apiQuotaDetailTimeout {
			timer.Reset(apiQuotaDetailTimeout)
		}
		return resp, nil
	}
	// A 2xx with an empty or stuck body has not produced a usable response.
	first, err := buffered.Peek(1)
	var status int
	var raw []byte
	if err == nil && isSSE {
		switch first[0] {
		case 'd', 'e', 'i', 'r', ':', '\r', '\n': // data, event, id, retry, or a keepalive
			status, raw, err = initial.firstSSEError()
		}
	}
	timer.Stop()
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	} else if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		hadOutput := initial.failureHadOutput(isSSE, status)
		_ = initial.Close()
		if hadOutput {
			return nil, &apiOutputError{err}
		}
		return nil, fmt.Errorf("upstream response ended before any content: %w", err)
	}
	if status != 0 {
		_ = initial.Close()
		resp.StatusCode = status
		resp.Body = &apiStreamErrorBody{io.NopCloser(bytes.NewReader(raw))}
	}
	return resp, nil
}

func streamAPIResponse(w http.ResponseWriter, resp *http.Response, onEnd func(error, bool)) {
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	buffer := make([]byte, 32<<10)
	controller := http.NewResponseController(w)
	for {
		n, err := resp.Body.Read(buffer)
		if n > 0 {
			if _, err := w.Write(buffer[:n]); err != nil {
				onEnd(err, false)
				return
			}
			_ = controller.Flush()
		}
		if err != nil {
			if err != io.EOF {
				// A normal handler return would add a successful chunk
				// terminator to a truncated generation.
				onEnd(err, true)
				panic(http.ErrAbortHandler)
			}
			onEnd(nil, true)
			return
		}
	}
}
