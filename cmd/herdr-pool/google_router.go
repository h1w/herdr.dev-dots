package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
)

func googleModelCooldowns(state geminiquota.Snapshot, readErr error, account Account, models []ModelInfoSnap, now time.Time) map[string]ModelCooldown {
	var out map[string]ModelCooldown
	key := geminiquota.Key{ID: account.ID, Project: account.QuotaProject}
	for _, model := range models {
		var cd ModelCooldown
		if readErr != nil {
			cd.Reason = "Google AI Studio quota state unavailable"
		} else if v := state.Blocked(key, model.ID, now); !v.Until.IsZero() {
			cd = ModelCooldown{ResetTime: geminiquota.ResetTime(v.Until), Reason: v.Reason()}
		} else {
			continue
		}
		if out == nil {
			out = make(map[string]ModelCooldown)
		}
		out[model.ID] = cd
	}
	return out
}

// A running worker is authorized for exactly its pinned Google model. The
// intersection with current policy lets an operator revoke keys mid-turn,
// without letting later changes expand the original worker's capabilities.
type googleRoute struct {
	paths   Paths
	ws      WorkspaceResolution
	model   ModelInfoSnap
	effort  string
	pinned  bool
	allowed []string
}

func allowsGoogleModel(policy ResolvedSpacePolicy, account string, model ModelInfoSnap, effort string) bool {
	if !slices.Contains(policy.AllowedAccounts, account) ||
		isModelIDDisabledOnAccount(policy, account, "opencode", model.ID, model.ID) {
		return false
	}
	levels, disabled := allowedReasoningLevelsForAccount(policy, account, "opencode", model.ID, model)
	return !disabled && (effort == "" || slices.Contains(levels, effort))
}

func newGoogleRoute(p Paths, ws WorkspaceResolution, reg Registry, policy ResolvedSpacePolicy, selected string, pinned bool, exclude map[string]bool, model ModelInfoSnap, effort string) googleRoute {
	route := googleRoute{paths: p, ws: ws, model: model, effort: effort, pinned: pinned}
	for _, a := range reg.OpenCodeAPIAccounts {
		if a.Provider != googleStudioKeys.ID || !a.AllowHerdr || exclude[a.ID] ||
			(pinned && a.ID != selected) || (!pinned && a.ManualOnly) ||
			!allowsGoogleModel(policy, a.ID, model, effort) {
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

type googleCredential struct {
	secret string
	proxy  *url.URL
}

func (route googleRoute) credentials() ([]geminiquota.Key, map[string]googleCredential, error) {
	reg, err := loadRegistry(route.paths)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := loadAPIKeyConfig(route.paths, googleStudioKeys, "")
	if err != nil {
		return nil, nil, err
	}
	// Recompute with the same snapshot used for credentials, even when keys
	// are being edited while OpenCode is running.
	reg.setOpenCodeAPIAccounts(googleStudioKeys, cfg)
	policy := resolveWorkspacePolicy(reg, nil, route.ws)
	if policy.NetworkMode == NetModeOffline {
		return nil, nil, errors.New("offline Space")
	}
	creds := map[string]googleCredential{}
	keys := make([]geminiquota.Key, 0, len(route.allowed))
	for _, id := range route.allowed {
		if !allowsGoogleModel(policy, id, route.model, route.effort) {
			continue
		}
		i := slices.IndexFunc(cfg.Keys, func(k APIKeyEntry) bool { return k.ID == id })
		if i < 0 {
			continue
		}
		k := cfg.Keys[i]
		if !k.AllowHerdr || (!route.pinned && k.ManualOnly) || !validAPIKey(k.APIKey) {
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
		keys = append(keys, geminiquota.Key{ID: id, Project: k.QuotaProject})
		creds[id] = googleCredential{secret: k.APIKey, proxy: proxy}
	}
	return keys, creds, nil
}

type googleProxyContextKey struct{}

type googleGateway struct {
	route  googleRoute
	token  string
	client *http.Client
}

// No system-wide listener and no Google credentials inside the sandbox.
// pasta maps the host's loopback into isolated workers at 169.254.1.2.
func startGoogleGateway(route googleRoute, network string) (baseURL, token string, closeGateway func(), err error) {
	if network == NetModeOffline {
		return "http://127.0.0.1:0/v1beta", "offline", func() {}, nil
	}
	if len(route.allowed) == 0 || googleStudioModelID(route.model.ID) == "" {
		return "", "", nil, errors.New("no authorized Google AI Studio route")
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
		proxy, _ := req.Context().Value(googleProxyContextKey{}).(*url.URL)
		return proxy, nil
	}
	transport.ResponseHeaderTimeout = 2 * time.Minute
	gateway := &googleGateway{route: route, token: token, client: &http.Client{
		Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	srv := &http.Server{Handler: gateway, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	host := "127.0.0.1"
	if network == NetModeIsolated {
		host = "169.254.1.2"
	}
	baseURL = fmt.Sprintf("http://%s:%d/v1beta", host, ln.Addr().(*net.TCPAddr).Port)
	return baseURL, token, func() { _ = srv.Close(); transport.CloseIdleConnections() }, nil
}

func googleError(w http.ResponseWriter, code int, message string) {
	detail := map[string]any{"code": code, "message": message}
	switch code {
	case http.StatusTooManyRequests:
		detail["status"] = "RESOURCE_EXHAUSTED"
	case http.StatusServiceUnavailable:
		detail["status"] = "UNAVAILABLE"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": detail})
}

func googleRetryAfter(w http.ResponseWriter, model string, block geminiquota.Violation) {
	delay := max(1, int((time.Until(block.Until)+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(delay))
	code := http.StatusTooManyRequests
	if block.Window == "unavailable" {
		code = http.StatusServiceUnavailable
	}
	googleError(w, code, block.Reason()+" for "+model+", earliest reset "+geminiquota.ResetTime(block.Until))
}

func (g *googleGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("x-goog-api-key")), []byte(g.token)) != 1 {
		googleError(w, 401, "Invalid Pool token")
		return
	}
	model := googleStudioModelID(g.route.model.ID)
	path := "/v1beta/models/" + model
	if r.Method != http.MethodPost || model == "" || (r.URL.Path != path+":generateContent" && r.URL.Path != path+":streamGenerateContent") {
		googleError(w, 403, "This session can only generate content with its selected Google model")
		return
	}
	target := hindroute.GoogleGeminiBaseURL + strings.TrimPrefix(r.URL.Path, "/v1beta")
	if r.URL.Query().Get("alt") == "sse" {
		target += "?alt=sse"
	}
	// Buffer the request only. Never replay a partially delivered response.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		googleError(w, 413, "Could not read Gemini request (maximum 32 MiB)")
		return
	}
	store := geminiquota.Store{DataDir: g.route.paths.DataDir}
	var earliest geminiquota.Violation
	var triedIDs, triedProjects = map[string]bool{}, map[string]bool{}
	for r.Context().Err() == nil {
		// Check current key access and proxy settings again on failover. A
		// refusal must never cause us to use a key revoked during the request.
		keys, creds, err := g.route.credentials()
		if err != nil || len(keys) == 0 {
			googleError(w, 403, "No authorized Google AI Studio key for this model")
			return
		}
		keys = slices.DeleteFunc(keys, func(k geminiquota.Key) bool {
			return triedIDs[k.ID] || triedProjects[k.Project]
		})
		if len(keys) == 0 {
			break
		}
		key, block, err := store.Reserve(keys, model, time.Now())
		if err != nil {
			googleError(w, 503, "Google AI Studio quota state unavailable")
			return
		}
		if key.ID == "" {
			if earliest.Until.IsZero() || block.Until.Before(earliest.Until) {
				earliest = block
			}
			break
		}
		cred := creds[key.ID]
		ctx := context.WithValue(r.Context(), googleProxyContextKey{}, cred.proxy)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
		if err != nil {
			googleError(w, 500, "Invalid Google AI Studio route")
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", cred.secret)
		resp, err := g.client.Do(req)
		if err != nil {
			googleError(w, 502, "Google AI Studio connection failed")
			return
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			now := time.Now()
			if resp.StatusCode == http.StatusServiceUnavailable {
				// Do not replay a failed generation. If the caller retries,
				// workers and the sidecar will share this backoff.
				v, err := store.ObserveUnavailable(key, model, now, resp.Header, raw)
				if err != nil {
					googleError(w, 503, "Could not record Google AI Studio availability")
					return
				}
				googleRetryAfter(w, model, v)
				return
			}
			violations := geminiquota.Parse429(now, resp.Header, raw)
			if err := store.Observe(key, model, now, violations); err != nil {
				googleError(w, 503, "Could not record Google AI Studio quota")
				return
			}
			var latest geminiquota.Violation
			for _, v := range violations {
				if v.Until.After(latest.Until) {
					latest = v
				}
			}
			if earliest.Until.IsZero() || latest.Until.Before(earliest.Until) {
				earliest = latest
			}
			// A refused request can be retried once per distinct budget. No
			// automatic replays on authentication, network or stream errors.
			triedIDs[key.ID] = true
			if key.Project != "" {
				triedProjects[key.Project] = true
			}
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			googleError(w, resp.StatusCode, "Google AI Studio returned "+http.StatusText(resp.StatusCode))
			return
		}
		store.TrackResponse(resp, key, model)
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		buffer := make([]byte, 32<<10)
		controller := http.NewResponseController(w)
		for {
			n, err := resp.Body.Read(buffer)
			if n > 0 {
				if _, err := w.Write(buffer[:n]); err != nil {
					return
				}
				_ = controller.Flush()
			}
			if err != nil {
				if err != io.EOF {
					// A normal handler return would add a successful chunk
					// terminator to a truncated generation.
					panic(http.ErrAbortHandler)
				}
				return
			}
		}
	}
	if r.Context().Err() != nil {
		return
	}
	googleRetryAfter(w, model, earliest)
}
