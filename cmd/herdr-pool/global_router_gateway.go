package main

import (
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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
	"herdr-pool/shared/commandcode"
	"herdr-pool/shared/zcodecatalog"
)

// The worker only sees this loopback gateway and an ephemeral launch token.
// Provider credentials, account proxies, cooldowns and sticky selection stay
// inside the host gateway process.
type globalRouterGateway struct {
	token     string
	sessionID string
	paths     Paths
	ws        WorkspaceResolution
	modelID   string
	client    *http.Client
	requests  atomic.Uint64
	activity  func(apiEvent)

	initialResponseTimeoutOverride time.Duration
	attemptTimeoutOverride         time.Duration

	mu             sync.Mutex
	stickyRouteKey string
	stickyKeyID    string
}

func newGlobalRouterSessionID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "ses_" + hex.EncodeToString(b[:])
}

func globalRouterRouteStickyKey(route GlobalRouterRoute) string {
	return strings.TrimSpace(route.Provider) + "\x00" + normalizeGlobalRouterRawModel(route.Provider, route.Model)
}

func startGlobalRouterGateway(p Paths, ws WorkspaceResolution, modelID, network string) (baseURL, token string, closeGateway func(), err error) {
	return startGlobalRouterGatewayWithActivity(p, ws, modelID, network, nil)
}

func startGlobalRouterGatewayWithActivity(p Paths, ws WorkspaceResolution, modelID, network string, activity func(apiEvent)) (baseURL, token string, closeGateway func(), err error) {
	cfg, err := loadGlobalRouterConfig(p)
	if err != nil {
		return "", "", nil, err
	}
	model, _, ok := findGlobalRouterModel(cfg, modelID)
	if !ok {
		return "", "", nil, fmt.Errorf("global router model %q not found", modelID)
	}
	if model.Kind != "api_pool" {
		return "", "", nil, fmt.Errorf("global router model %q is not an api_pool model", modelID)
	}
	if protocol := globalRouterModelProtocol(model); protocol != globalRouterProtocolOpenAI {
		return "", "", nil, fmt.Errorf("global router model %q uses the %s protocol; launch it through its native gateway", modelID, protocol)
	}
	if reg, regErr := loadRegistry(p); regErr == nil {
		policy := resolveWorkspacePolicy(reg, nil, ws)
		if !globalRouterModelEnabledForPolicy(model, policy) {
			return "", "", nil, fmt.Errorf("global router model %q is disabled", modelID)
		}
	} else if !model.Enabled {
		return "", "", nil, fmt.Errorf("global router model %q is disabled", modelID)
	}
	if network != NetModeOffline {
		reg, err := loadRegistry(p)
		if err != nil {
			return "", "", nil, err
		}
		policy := resolveWorkspacePolicy(reg, nil, ws)
		authorized := false
		for i, route := range model.Routes {
			if !route.Enabled {
				continue
			}
			target, err := resolveGlobalRouterRouteTarget(p, reg, policy, model, route, i, nil)
			if err == nil && !target.Offline && len(target.CredentialIDs) != 0 {
				authorized = true
				break
			}
		}
		if !authorized {
			return "", "", nil, errors.New("no authorized API route for this global router model")
		}
	}
	return startLocalGateway(network, "/v1", func(token string, client *http.Client) http.Handler {
		return &globalRouterGateway{
			token: token, sessionID: newGlobalRouterSessionID(), paths: p, ws: ws, modelID: modelID,
			client: client, activity: activity,
		}
	})
}

func (g *globalRouterGateway) httpClient() *http.Client {
	if g.client != nil {
		return g.client
	}
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (g *globalRouterGateway) responseTimeout() time.Duration {
	if g.initialResponseTimeoutOverride > 0 {
		return g.initialResponseTimeoutOverride
	}
	return apiInitialResponseTimeout
}

type globalRouterActivity struct {
	gateway        *globalRouterGateway
	request        uint64
	started        time.Time
	deadline       time.Time
	attemptStarted time.Time
	attempt        int
	provider       string
	model          string
	accountLabel   string
}

func globalRouterProviderDisplayLabel(providerID, fallbackLabel string) string {
	switch strings.TrimSpace(providerID) {
	case "go":
		return "OpenCode Go"
	case "zen":
		return "OpenCode Zen"
	case "commandcode":
		return "Command Code"
	case "zcode":
		return "ZCode"
	case googleStudioKeys.ID:
		return "Google AI Studio"
	case openRouterKeys.ID:
		return "OpenRouter"
	default:
		if lbl := strings.TrimSpace(fallbackLabel); lbl != "" && lbl != providerID {
			return lbl
		}
		return strings.TrimSpace(providerID)
	}
}

func (g *globalRouterGateway) newRequestActivity() *globalRouterActivity {
	started := time.Now()
	return &globalRouterActivity{
		gateway: g, request: g.requests.Add(1), started: started,
		deadline: started.Add(g.responseTimeout()),
	}
}

func (a *globalRouterActivity) beginAttempt(account, provider, model, accountLabel string) {
	a.attempt++
	a.attemptStarted = time.Now()
	a.provider = strings.TrimSpace(provider)
	a.model = strings.TrimSpace(model)
	a.accountLabel = strings.TrimSpace(accountLabel)
	a.emit("attempt", account, 0, "", time.Time{})
}

func (a *globalRouterActivity) emit(kind, account string, status int, reason string, until time.Time) {
	a.emitFrom("", kind, account, status, reason, until)
}

func (a *globalRouterActivity) emitFrom(source, kind, account string, status int, reason string, until time.Time) {
	if a.gateway.activity == nil {
		return
	}
	if !safeAPIAccountID(account) {
		account = ""
	}
	e := apiEvent{
		AtMS: time.Now().UnixMilli(), Request: a.request, Attempt: a.attempt,
		Kind: kind, Account: account, AccountLabel: a.accountLabel, Provider: a.provider, Model: a.model,
		Status: status, Reason: reason, Source: source,
	}
	if !until.IsZero() {
		e.UntilMS = until.UnixMilli()
	}
	if kind == "attempt" || source == "deadline" {
		deadline := a.deadline
		if !deadline.IsZero() {
			e.DeadlineMS = deadline.UnixMilli()
		}
	}
	started := a.attemptStarted
	if started.IsZero() {
		started = a.started
	}
	e.DurationMS = max(0, time.Since(started).Milliseconds())
	a.gateway.activity(e)
}

func (a *globalRouterActivity) stopForDeadline(w http.ResponseWriter) {
	reason := apiDeadlineReason
	a.emitFrom("deadline", "blocked", "", http.StatusGatewayTimeout, reason, time.Time{})
	compatibleError(w, http.StatusBadRequest, reason)
}

func (a *globalRouterActivity) exhausted(w http.ResponseWriter, c apiCooldown) {
	a.emit("blocked", "", c.status, c.reason, c.until)
	message := "Pool exhausted"
	detail := map[string]any{"code": http.StatusBadRequest}
	if c.reason != "" {
		detail["cause"] = c.reason
		message += ". " + c.reason
	}
	if c.status != 0 {
		detail["upstream_status"] = c.status
		message += " (" + strconv.Itoa(c.status) + ")"
	}
	if !c.until.IsZero() {
		reset := geminiquota.ResetTime(c.until)
		detail["earliest_reset"] = reset
		message += ". Earliest reset " + reset
	}
	detail["message"] = message
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Should-Retry", "false")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": detail})
}

func globalRouterRecordFailure(store apipool.Store, target globalRouterResolvedRoute, id string, status int, headers http.Header) (apipool.Block, error) {
	now := time.Now()
	if status == http.StatusTooManyRequests {
		return store.Observe(target.ProviderID, id, target.Model, now, status, headers)
	}
	return store.ObserveKeyFailure(target.ProviderID, id, target.Model, now, status, headers)
}

func isProviderFailoverBadRequest(errBody []byte) bool {
	if isModelRemovedFailure(http.StatusBadRequest, errBody) {
		return true
	}
	lower := strings.ToLower(string(errBody))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "trains on request data") ||
		strings.Contains(lower, "outside europe") ||
		strings.Contains(lower, "select global") ||
		strings.Contains(lower, "freeusagelimit") ||
		strings.Contains(lower, "free usage limit") ||
		strings.Contains(lower, "gousagelimit") ||
		strings.Contains(lower, "go usage limit") ||
		strings.Contains(lower, "usage limit") ||
		strings.Contains(lower, "insufficient balance") ||
		strings.Contains(lower, "insufficient credits") ||
		strings.Contains(lower, "x-opencode-") ||
		strings.Contains(lower, "not supported on") ||
		strings.Contains(lower, "not available in your") ||
		strings.Contains(lower, "region") ||
		strings.Contains(lower, "subscription") ||
		strings.Contains(lower, "billing")
}

func sanitizeUpstreamErrorSnippet(errBody []byte, secret string) string {
	if len(errBody) == 0 {
		return ""
	}
	msg := ""
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(errBody, &parsed) == nil {
		msg = strings.TrimSpace(parsed.Error.Message)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Message)
		}
		if msg == "" {
			msg = strings.TrimSpace(parsed.Detail)
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(errBody))
	}
	if secret != "" {
		msg = strings.ReplaceAll(msg, secret, "[redacted]")
	}
	msg = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, msg)
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > 180 {
		msg = msg[:180] + "…"
	}
	return msg
}

func isModelRemovedFailure(status int, errBody []byte) bool {
	if status == http.StatusNotFound || status == http.StatusGone {
		return true
	}
	if status != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(string(errBody))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "unknown model") ||
		strings.Contains(lower, "model not found") ||
		strings.Contains(lower, "model_not_found") ||
		strings.Contains(lower, "does not exist") ||
		strings.Contains(lower, "deprecated") ||
		strings.Contains(lower, "no longer available") ||
		strings.Contains(lower, "invalid model") ||
		strings.Contains(lower, "isn't included") ||
		strings.Contains(lower, "model is not supported") ||
		strings.Contains(lower, "model unavailable")
}

func isReasoningParamRejection(errBody []byte) bool {
	lower := strings.ToLower(string(errBody))
	if lower == "" {
		return false
	}
	hasReasoningWord := strings.Contains(lower, "reasoning_effort") ||
		strings.Contains(lower, "\"reasoning\"") ||
		strings.Contains(lower, "'reasoning'") ||
		strings.Contains(lower, "reasoning") ||
		strings.Contains(lower, "thinking") ||
		strings.Contains(lower, "effort")
	if !hasReasoningWord {
		return false
	}
	return strings.Contains(lower, "unsupported") ||
		strings.Contains(lower, "unrecognized") ||
		strings.Contains(lower, "unknown") ||
		strings.Contains(lower, "invalid") ||
		strings.Contains(lower, "not allowed") ||
		strings.Contains(lower, "not supported") ||
		strings.Contains(lower, "extra_forbidden") ||
		strings.Contains(lower, "does not support") ||
		strings.Contains(lower, "cannot be used")
}

func globalRouterRewriteBody(body []byte, upstreamModel, reasoningFormat string) ([]byte, error) {
	out, _, err := globalRouterRewriteBodyForRoute(body, upstreamModel, reasoningFormat, "", nil, false, false)
	return out, err
}

func globalRouterRewriteBodyForRoute(
	body []byte, upstreamModel, reasoningFormat, routeEffort string,
	supportedLevels []string, knownCatalog bool, forceStripReasoning bool,
) ([]byte, bool, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return nil, false, errors.New("invalid JSON request body")
	}
	encodedModel, err := json.Marshal(upstreamModel)
	if err != nil {
		return nil, false, err
	}
	obj["model"] = encodedModel
	// Models like subq-savant-1.4-free reject the temperature parameter (capabilities.temperature=false).
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(upstreamModel)), "subq-savant") {
		delete(obj, "temperature")
	}
	requestedEffort := ""
	if raw, ok := obj["reasoning_effort"]; ok {
		var value string
		if json.Unmarshal(raw, &value) == nil {
			requestedEffort = strings.TrimSpace(value)
		}
	}
	if requestedEffort == "" {
		if raw, ok := obj["reasoning"]; ok {
			var reasoning struct {
				Effort string `json:"effort"`
			}
			if json.Unmarshal(raw, &reasoning) == nil {
				requestedEffort = strings.TrimSpace(reasoning.Effort)
			}
		}
	}
	effectiveEffort, strip := mapGlobalRouterEffort(requestedEffort, routeEffort, supportedLevels, knownCatalog)
	if forceStripReasoning || strings.EqualFold(strings.TrimSpace(reasoningFormat), "none") {
		strip = true
		effectiveEffort = ""
	}
	stripAll := func() {
		delete(obj, "reasoning_effort")
		delete(obj, "reasoning")
		delete(obj, "output_config")
		if reasoningFormat == "zcode" && !forceStripReasoning {
			obj["thinking"] = json.RawMessage(`{"type":"disabled"}`)
		} else {
			delete(obj, "thinking")
		}
	}
	sentReasoning := false
	if strip {
		stripAll()
	} else if effectiveEffort != "" {
		format := strings.ToLower(strings.TrimSpace(reasoningFormat))
		if format == "" {
			format = "openai"
		}
		switch format {
		case "openai":
			encodedEffort, err := json.Marshal(effectiveEffort)
			if err != nil {
				return nil, false, err
			}
			delete(obj, "reasoning")
			delete(obj, "thinking")
			delete(obj, "output_config")
			obj["reasoning_effort"] = encodedEffort
			sentReasoning = true
		case "commandcode":
			encodedEffort, err := json.Marshal(effectiveEffort)
			if err != nil {
				return nil, false, err
			}
			delete(obj, "reasoning")
			delete(obj, "thinking")
			delete(obj, "output_config")
			obj["reasoning_effort"] = encodedEffort
			sentReasoning = true
		case "zcode":
			delete(obj, "reasoning")
			delete(obj, "output_config")
			if zcodecatalog.NormalizeEffort(effectiveEffort) == "disabled" {
				obj["thinking"] = json.RawMessage(`{"type":"disabled"}`)
				delete(obj, "reasoning_effort")
			} else {
				encodedEffort, err := json.Marshal(effectiveEffort)
				if err != nil {
					return nil, false, err
				}
				obj["thinking"] = json.RawMessage(`{"type":"enabled"}`)
				obj["reasoning_effort"] = encodedEffort
				sentReasoning = true
			}
		case "openrouter":
			reasoning := map[string]json.RawMessage{}
			if raw, ok := obj["reasoning"]; ok {
				var existing map[string]json.RawMessage
				if json.Unmarshal(raw, &existing) == nil && existing != nil {
					reasoning = existing
				}
			}
			encodedEffort, err := json.Marshal(effectiveEffort)
			if err != nil {
				return nil, false, err
			}
			reasoning["effort"] = encodedEffort
			encodedReasoning, err := json.Marshal(reasoning)
			if err != nil {
				return nil, false, err
			}
			delete(obj, "reasoning_effort")
			delete(obj, "thinking")
			delete(obj, "output_config")
			obj["reasoning"] = encodedReasoning
			sentReasoning = true
		}
	} else if reasoningFormat == "zcode" {
		delete(obj, "reasoning")
		delete(obj, "output_config")
		delete(obj, "thinking")
		delete(obj, "reasoning_effort")
	} else {
		_, hasRE := obj["reasoning_effort"]
		_, hasR := obj["reasoning"]
		_, hasT := obj["thinking"]
		sentReasoning = hasRE || hasR || hasT
	}
	encoded, err := json.Marshal(obj)
	return encoded, sentReasoning, err
}

func (g *globalRouterGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+g.token)) != 1 {
		compatibleError(w, http.StatusUnauthorized, "Invalid Pool token")
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" ||
		(r.URL.Path != "/v1/chat/completions" && r.URL.Path != "/v1/responses") {
		compatibleError(w, http.StatusForbidden, "Only chat and responses are allowed for this session")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		compatibleError(w, http.StatusRequestEntityTooLarge, "Could not read request (maximum 32 MiB)")
		return
	}
	virtualModel := globalRouterProviderID + "/" + g.modelID
	if !hasSelectedAPIModel(body, g.modelID) && !hasSelectedAPIModel(body, virtualModel) {
		compatibleError(w, http.StatusForbidden, "Only the selected model is allowed for this session")
		return
	}
	activity := g.newRequestActivity()
	cfg, err := loadGlobalRouterConfig(g.paths)
	if err != nil {
		activity.emit("blocked", "", 403, "Global router configuration unavailable", time.Time{})
		compatibleError(w, http.StatusForbidden, "Global router configuration unavailable")
		return
	}
	model, _, ok := findGlobalRouterModel(cfg, g.modelID)
	if !ok || model.Kind != "api_pool" {
		activity.emit("blocked", "", 403, "Model is unavailable", time.Time{})
		compatibleError(w, http.StatusForbidden, "Model is unavailable")
		return
	}
	if initReg, initRegErr := loadRegistry(g.paths); initRegErr == nil {
		if !globalRouterModelEnabledForPolicy(model, resolveWorkspacePolicy(initReg, nil, g.ws)) {
			activity.emit("blocked", "", 403, "Model is unavailable", time.Time{})
			compatibleError(w, http.StatusForbidden, "Model is unavailable")
			return
		}
	} else if !model.Enabled {
		activity.emit("blocked", "", 403, "Model is unavailable", time.Time{})
		compatibleError(w, http.StatusForbidden, "Model is unavailable")
		return
	}
	var enabledRoutes []int
	for i, route := range model.Routes {
		if route.Enabled {
			enabledRoutes = append(enabledRoutes, i)
		}
	}
	if len(enabledRoutes) == 0 {
		activity.emit("blocked", "", 403, "No enabled route for this model", time.Time{})
		compatibleError(w, http.StatusForbidden, "No enabled route for this model")
		return
	}
	g.mu.Lock()
	stickyRouteKey, stickyKeyID := g.stickyRouteKey, g.stickyKeyID
	g.mu.Unlock()
	start := 0
	if stickyRouteKey != "" {
		for i, routeIdx := range enabledRoutes {
			if globalRouterRouteStickyKey(model.Routes[routeIdx]) == stickyRouteKey {
				start = i
				break
			}
		}
	}
	order := append(append([]int(nil), enabledRoutes[start:]...), enabledRoutes[:start]...)
	tried := make(map[string]map[string]bool, len(order))
	var earliest apiCooldown
	sawCredential := false
	store := apipool.Store{DataDir: g.paths.DataDir}
	for _, routeIdx := range order {
		if r.Context().Err() != nil {
			activity.emit("canceled", "", 0, "Request canceled", time.Time{})
			return
		}
		if !time.Now().Before(activity.deadline) {
			activity.stopForDeadline(w)
			return
		}
		route := model.Routes[routeIdx]
		if !route.Enabled {
			continue
		}
		routeKey := globalRouterRouteStickyKey(route)
		// Reload global router config before each failover hop so disabling the
		// model or route mid-request stops further attempts immediately.
		liveCfg, liveCfgErr := loadGlobalRouterConfig(g.paths)
		if liveCfgErr != nil {
			activity.emit("blocked", "", 403, "Global router configuration unavailable", time.Time{})
			compatibleError(w, http.StatusForbidden, "Global router configuration unavailable")
			return
		}
		liveModel, _, liveModelOK := findGlobalRouterModel(liveCfg, g.modelID)
		if !liveModelOK || liveModel.Kind != "api_pool" {
			activity.emit("blocked", "", 403, "Model is unavailable", time.Time{})
			compatibleError(w, http.StatusForbidden, "Model is unavailable")
			return
		}
		liveRoute := route
		routeStillEnabled := false
		for _, candidate := range liveModel.Routes {
			if candidate.Enabled && globalRouterRouteStickyKey(candidate) == routeKey {
				liveRoute = candidate
				routeStillEnabled = true
				break
			}
		}
		if !routeStillEnabled {
			continue
		}
		// Resolve the registry and route keys on every failover hop so a
		// revoked key, closed Space, or edited policy is never reused.
		reg, regErr := loadRegistry(g.paths)
		if regErr != nil {
			activity.emit("blocked", "", 403, "No authorized API key for this model", time.Time{})
			compatibleError(w, http.StatusForbidden, "No authorized API key for this model")
			return
		}
		policy := resolveWorkspacePolicy(reg, nil, g.ws)
		if !globalRouterModelEnabledForPolicy(liveModel, policy) {
			activity.emit("blocked", "", 403, "Model is unavailable", time.Time{})
			compatibleError(w, http.StatusForbidden, "Model is unavailable")
			return
		}
		target, targetErr := resolveGlobalRouterRouteTarget(g.paths, reg, policy, liveModel, liveRoute, routeIdx, nil)
		if targetErr != nil || target.Offline || len(target.CredentialIDs) == 0 {
			continue
		}
		sawCredential = true
		supportedLevels, knownCatalog := resolveGlobalRouterRouteCapabilities(g.paths, reg, target)
		upstreamBody, sentReasoning, rewriteErr := globalRouterRewriteBodyForRoute(
			body, target.Model, target.ReasoningFormat, liveRoute.Effort, supportedLevels, knownCatalog, false,
		)
		if rewriteErr != nil {
			compatibleError(w, http.StatusBadRequest, "Invalid JSON request body")
			return
		}
		targetURL := strings.TrimRight(target.BaseURL, "/") + strings.TrimPrefix(r.URL.Path, "/v1")
		if tried[routeKey] == nil {
			tried[routeKey] = map[string]bool{}
		}
		routeTried := tried[routeKey]
		stickyAttempted := false
		for r.Context().Err() == nil {
			if !time.Now().Before(activity.deadline) {
				activity.stopForDeadline(w)
				return
			}
			// Refresh credentials and Space access on every attempt. A key or
			// provider edited mid-session must not be reused from the launch
			// snapshot. A reconfigured endpoint fails closed for this hop.
			freshReg, freshErr := loadRegistry(g.paths)
			if freshErr != nil {
				break
			}
			freshPolicy := resolveWorkspacePolicy(freshReg, nil, g.ws)
			freshTarget, freshTargetErr := resolveGlobalRouterRouteTarget(g.paths, freshReg, freshPolicy, liveModel, liveRoute, routeIdx, nil)
			if freshTargetErr != nil || freshTarget.Offline || len(freshTarget.CredentialIDs) == 0 {
				break
			}
			if freshTarget.ProviderID != target.ProviderID || freshTarget.BaseURL != target.BaseURL || freshTarget.ReasoningFormat != target.ReasoningFormat {
				break
			}
			target = freshTarget
			supportedLevels, knownCatalog = resolveGlobalRouterRouteCapabilities(g.paths, freshReg, target)
			upstreamBody, sentReasoning, rewriteErr = globalRouterRewriteBodyForRoute(
				body, target.Model, target.ReasoningFormat, liveRoute.Effort, supportedLevels, knownCatalog, false,
			)
			if rewriteErr != nil {
				compatibleError(w, http.StatusBadRequest, "Invalid JSON request body")
				return
			}
			targetURL = strings.TrimRight(target.BaseURL, "/") + strings.TrimPrefix(r.URL.Path, "/v1")
			var id string
			if routeKey == stickyRouteKey && stickyKeyID != "" && !stickyAttempted && !routeTried[stickyKeyID] {
				stickyAttempted = true
				if _, exists := target.Credentials[stickyKeyID]; exists {
					ctx, cancel := context.WithDeadline(r.Context(), activity.deadline)
					selected, block, reserveErr := store.ReserveUntriedContext(ctx, target.ProviderID, []string{stickyKeyID}, target.Model, time.Now(), routeTried)
					cancel()
					if reserveErr != nil {
						activity.emit("blocked", "", 503, "API cooldown state unavailable", time.Time{})
						compatibleError(w, http.StatusServiceUnavailable, "API cooldown state unavailable")
						return
					}
					if selected != "" {
						id = selected
					} else if !block.Until.IsZero() {
						earliest.earliest(keyCooldown(block))
					}
				}
			}
			if id == "" {
				ctx, cancel := context.WithDeadline(r.Context(), activity.deadline)
				selected, block, reserveErr := store.ReserveUntriedContext(ctx, target.ProviderID, target.CredentialIDs, target.Model, time.Now(), routeTried)
				cancel()
				if reserveErr != nil {
					activity.emit("blocked", "", 503, "API cooldown state unavailable", time.Time{})
					compatibleError(w, http.StatusServiceUnavailable, "API cooldown state unavailable")
					return
				}
				if selected == "" {
					if !block.Until.IsZero() {
						earliest.earliest(keyCooldown(block))
					}
					break
				}
				id = selected
			}
			routeTried[id] = true
			cred, exists := target.Credentials[id]
			if !exists {
				continue
			}
			if cred.sessionID == "" && (target.ProviderID == "commandcode" || target.ProviderID == "go" || target.ProviderID == "zen") {
				cred.sessionID = g.sessionID
			}
			credURL := targetURL
			if strings.TrimSpace(cred.baseURL) != "" {
				credURL = strings.TrimRight(strings.TrimSpace(cred.baseURL), "/") + strings.TrimPrefix(r.URL.Path, "/v1")
			}
			activity.beginAttempt(id, globalRouterProviderDisplayLabel(target.ProviderID, target.Provider.Label), target.Model, firstSidebarValue(historyPlainText(cred.label, 128), id))
			attemptGateway := &apiGateway{
				route:  apiRoute{provider: target.Provider, paths: g.paths, ws: g.ws},
				client: g.httpClient(),
			}
			helper := &apiActivity{
				gateway: attemptGateway, request: activity.request, started: activity.started,
				deadline: activity.deadline, attemptStarted: activity.attemptStarted,
				attemptDeadline: activity.deadline,
			}
			resp, requestErr := helper.requestUpstream(r, credURL, upstreamBody, cred)
			if requestErr != nil {
				if r.Context().Err() != nil {
					activity.emit("canceled", id, 0, "Request canceled", time.Time{})
					return
				}
				status := apiTransportFailureStatus(requestErr)
				hadOutput := apiErrorHadOutput(requestErr)
				block, recordErr := globalRouterRecordFailure(store, target, id, status, nil)
				if recordErr != nil {
					activity.emit("error", id, 503, "Could not record API cooldown", time.Time{})
					compatibleError(w, http.StatusServiceUnavailable, "Could not record API cooldown")
					return
				}
				earliest.earliest(keyCooldown(block))
				activity.emitFrom("network", "error", id, status, apiStatusReason(status), block.Until)
				if hadOutput {
					reason := "Incomplete first response. Pool stopped without retrying to avoid duplicate work"
					activity.emitFrom("network", "blocked", "", status, reason, time.Time{})
					compatibleError(w, http.StatusBadRequest, reason)
					return
				}
				continue
			}
			if resp == nil {
				return
			}
			if resp.StatusCode == http.StatusBadRequest {
				errSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
				src := apiResponseSource(resp)
				_ = resp.Body.Close()
				if sentReasoning && isReasoningParamRejection(errSnippet) {
					strippedBody, _, stripErr := globalRouterRewriteBodyForRoute(
						body, target.Model, target.ReasoningFormat, liveRoute.Effort, supportedLevels, knownCatalog, true,
					)
					if stripErr == nil && time.Now().Before(activity.deadline) {
						retryResp, retryErr := helper.requestUpstream(r, credURL, strippedBody, cred)
						if retryErr == nil && retryResp != nil {
							resp = retryResp
						} else if r.Context().Err() != nil {
							activity.emit("canceled", id, 0, "Request canceled", time.Time{})
							return
						} else {
							activity.emitFrom("upstream", "error", id, http.StatusBadRequest, apiStatusReason(http.StatusBadRequest), time.Time{})
							compatibleError(w, http.StatusBadRequest, "Provider returned "+http.StatusText(http.StatusBadRequest))
							return
						}
					} else {
						activity.emitFrom("upstream", "error", id, http.StatusBadRequest, apiStatusReason(http.StatusBadRequest), time.Time{})
						compatibleError(w, http.StatusBadRequest, "Provider returned "+http.StatusText(http.StatusBadRequest))
						return
					}
				} else if isProviderFailoverBadRequest(errSnippet) {
					block, recordErr := store.ObserveModelUnavailable(target.ProviderID, target.Model, time.Now(), http.StatusBadRequest, 15*time.Minute)
					if recordErr != nil {
						activity.emit("error", id, 503, "Could not record API cooldown", time.Time{})
						compatibleError(w, http.StatusServiceUnavailable, "Could not record API cooldown")
						return
					}
					earliest.earliest(keyCooldown(block))
					reason := block.Reason()
					if detail := sanitizeUpstreamErrorSnippet(errSnippet, cred.secret); detail != "" {
						reason = detail
					}
					activity.emitFrom(src, "error", id, http.StatusBadRequest, reason, block.Until)
					break
				} else {
					detail := sanitizeUpstreamErrorSnippet(errSnippet, cred.secret)
					reason := apiStatusReason(http.StatusBadRequest)
					msg := "Provider returned " + http.StatusText(http.StatusBadRequest)
					if detail != "" {
						reason = detail
						msg += ": " + detail
					}
					activity.emitFrom(src, "error", id, http.StatusBadRequest, reason, time.Time{})
					compatibleError(w, http.StatusBadRequest, msg)
					return
				}
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				status := resp.StatusCode
				headers := resp.Header
				source := apiResponseSource(resp)
				var errSnippet []byte
				if status != http.StatusNotFound && status != http.StatusGone && status != http.StatusTooManyRequests && !apipool.IsKeyFailure(status) {
					errSnippet, _ = io.ReadAll(io.LimitReader(resp.Body, 16<<10))
				}
				_ = resp.Body.Close()
				if status == http.StatusNotFound || status == http.StatusGone {
					block, recordErr := store.ObserveModelUnavailable(target.ProviderID, target.Model, time.Now(), status, 15*time.Minute)
					if recordErr != nil {
						activity.emit("error", id, 503, "Could not record API cooldown", time.Time{})
						compatibleError(w, http.StatusServiceUnavailable, "Could not record API cooldown")
						return
					}
					earliest.earliest(keyCooldown(block))
					activity.emitFrom(source, "error", id, status, block.Reason(), block.Until)
					break
				}
				if status == http.StatusTooManyRequests || apipool.IsKeyFailure(status) {
					block, recordErr := globalRouterRecordFailure(store, target, id, status, headers)
					if recordErr != nil {
						activity.emit("error", id, 503, "Could not record API cooldown", time.Time{})
						compatibleError(w, http.StatusServiceUnavailable, "Could not record API cooldown")
						return
					}
					earliest.earliest(keyCooldown(block))
					reason := apiStatusReason(status)
					if block.Until.After(time.Now()) && block.Reason() != "" {
						reason = block.Reason()
					}
					activity.emitFrom(source, "error", id, status, reason, block.Until)
					if block.Shared {
						break
					}
					continue
				}
				detail := sanitizeUpstreamErrorSnippet(errSnippet, cred.secret)
				reason := apiStatusReason(status)
				msg := "Provider returned " + http.StatusText(status)
				if detail != "" {
					reason = detail
					msg += ": " + detail
				}
				activity.emitFrom(source, "error", id, status, reason, time.Time{})
				compatibleError(w, status, msg)
				return
			}
			g.mu.Lock()
			g.stickyRouteKey = routeKey
			g.stickyKeyID = id
			g.mu.Unlock()
			defer resp.Body.Close()
			frameFailure := false
			if apipool.IsEventStream(resp.Header) {
				resp.Body = &apiErrorStreamBody{ReadCloser: resp.Body, onError: func(status int) {
					if frameFailure {
						return
					}
					frameFailure = true
					var block apipool.Block
					if status == http.StatusTooManyRequests || apipool.IsKeyFailure(status) {
						block, _ = globalRouterRecordFailure(store, target, id, status, resp.Header)
					}
					until := time.Time{}
					if !block.Until.IsZero() {
						until = block.Until
					}
					activity.emitFrom("stream", "error", id, status, apiStatusReason(status)+" during streaming", until)
				}}
			}
			activity.emit("streaming", id, resp.StatusCode, "", time.Time{})
			streamAPIResponse(w, resp, func(streamErr error, upstream bool) {
				failed := frameFailure
				if streamErr == nil {
					if !failed {
						activity.emit("success", id, resp.StatusCode, "", time.Time{})
					}
					return
				}
				if failed {
					return
				}
				if r.Context().Err() != nil {
					activity.emit("canceled", id, resp.StatusCode, "Request canceled during streaming", time.Time{})
					return
				}
				if !upstream {
					activity.emit("canceled", id, resp.StatusCode, "Client disconnected during streaming", time.Time{})
					return
				}
				activity.emit("error", id, resp.StatusCode, "Provider stream truncated", time.Time{})
			})
			return
		}
	}
	if !sawCredential {
		activity.emit("blocked", "", 403, "No authorized API key for this model", time.Time{})
		compatibleError(w, http.StatusForbidden, "No authorized API key for this model")
		return
	}
	activity.exhausted(w, earliest)
}

// --- Global Router Google AI Studio gateway ------------------------------

var globalRouterGoogleUpstreamBase = hindroute.GoogleGeminiBaseURL

type globalRouterGoogleGateway struct {
	token    string
	paths    Paths
	ws       WorkspaceResolution
	modelID  string
	client   *http.Client
	requests atomic.Uint64
	activity func(apiEvent)
}

func startGlobalRouterGoogleGateway(p Paths, ws WorkspaceResolution, modelID, network string) (baseURL, token string, closeGateway func(), err error) {
	return startGlobalRouterGoogleGatewayWithActivity(p, ws, modelID, network, nil)
}

func startGlobalRouterGoogleGatewayWithActivity(p Paths, ws WorkspaceResolution, modelID, network string, activity func(apiEvent)) (baseURL, token string, closeGateway func(), err error) {
	cfg, err := loadGlobalRouterConfig(p)
	if err != nil {
		return "", "", nil, err
	}
	model, _, ok := findGlobalRouterModel(cfg, modelID)
	if !ok {
		return "", "", nil, fmt.Errorf("global router model %q not found", modelID)
	}
	if model.Kind != "api_pool" {
		return "", "", nil, fmt.Errorf("global router model %q is not an api_pool model", modelID)
	}
	if globalRouterModelProtocol(model) != globalRouterProtocolGemini {
		return "", "", nil, fmt.Errorf("global router model %q is not a google-ai-studio route", modelID)
	}
	if reg, regErr := loadRegistry(p); regErr == nil {
		if !globalRouterModelEnabledForPolicy(model, resolveWorkspacePolicy(reg, nil, ws)) {
			return "", "", nil, fmt.Errorf("global router model %q is disabled", modelID)
		}
	} else if !model.Enabled {
		return "", "", nil, fmt.Errorf("global router model %q is disabled", modelID)
	}
	if network != NetModeOffline {
		reg, err := loadRegistry(p)
		if err != nil {
			return "", "", nil, err
		}
		policy := resolveWorkspacePolicy(reg, nil, ws)
		authorized := false
		for i, route := range model.Routes {
			if !route.Enabled || strings.TrimSpace(route.Provider) != googleStudioKeys.ID {
				continue
			}
			target, err := resolveGlobalRouterRouteTarget(p, reg, policy, model, route, i, nil)
			if err == nil && !target.Offline && len(target.CredentialIDs) != 0 {
				authorized = true
				break
			}
		}
		if !authorized {
			return "", "", nil, errors.New("no authorized Google AI Studio key for this global router model")
		}
	}
	return startLocalGateway(network, "/v1beta", func(token string, client *http.Client) http.Handler {
		return &globalRouterGoogleGateway{
			token: token, paths: p, ws: ws, modelID: modelID,
			client: client, activity: activity,
		}
	})
}

func (g *globalRouterGoogleGateway) httpClient() *http.Client {
	if g.client != nil {
		return g.client
	}
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (g *globalRouterGoogleGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("x-goog-api-key")), []byte(g.token)) != 1 {
		googleError(w, http.StatusUnauthorized, "Invalid Pool token")
		return
	}
	cfg, err := loadGlobalRouterConfig(g.paths)
	if err != nil {
		googleError(w, http.StatusForbidden, "Global router configuration unavailable")
		return
	}
	model, _, ok := findGlobalRouterModel(cfg, g.modelID)
	if !ok || model.Kind != "api_pool" {
		googleError(w, http.StatusForbidden, "Model is unavailable")
		return
	}
	if initReg, initRegErr := loadRegistry(g.paths); initRegErr == nil {
		if !globalRouterModelEnabledForPolicy(model, resolveWorkspacePolicy(initReg, nil, g.ws)) {
			googleError(w, http.StatusForbidden, "Model is unavailable")
			return
		}
	} else if !model.Enabled {
		googleError(w, http.StatusForbidden, "Model is unavailable")
		return
	}
	routeIdx := -1
	modelRaw := ""
	for i, route := range model.Routes {
		if route.Enabled && strings.TrimSpace(route.Provider) == googleStudioKeys.ID {
			routeIdx = i
			modelRaw = normalizeGlobalRouterRawModel(googleStudioKeys.ID, route.Model)
			break
		}
	}
	if routeIdx < 0 || modelRaw == "" {
		googleError(w, http.StatusForbidden, "No enabled Google AI Studio route for this model")
		return
	}
	expectedPath := "/v1beta/models/" + modelRaw
	if r.Method != http.MethodPost || (r.URL.Path != expectedPath+":generateContent" && r.URL.Path != expectedPath+":streamGenerateContent") {
		googleError(w, http.StatusForbidden, "This session can only generate content with its selected Google model")
		return
	}
	targetURL := globalRouterGoogleUpstreamBase + strings.TrimPrefix(r.URL.Path, "/v1beta")
	if r.URL.Query().Get("alt") == "sse" {
		targetURL += "?alt=sse"
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		googleError(w, http.StatusRequestEntityTooLarge, "Could not read Gemini request (maximum 32 MiB)")
		return
	}
	googleActivity := g.activity
	if googleActivity != nil {
		orig := googleActivity
		googleActivity = func(e apiEvent) {
			if e.Provider == "" {
				e.Provider = "Google AI Studio"
			}
			if e.Model == "" {
				e.Model = modelRaw
			}
			orig(e)
		}
	}
	attemptGateway := &apiGateway{
		route: apiRoute{
			provider: googleStudioKeys, paths: g.paths, ws: g.ws,
			model:    ModelInfoSnap{ID: googleOpencodeProvider + "/" + modelRaw},
			activity: googleActivity,
		},
		client: g.httpClient(),
	}
	nextRequest := g.requests.Add(1)
	attemptGateway.requests.Store(nextRequest - 1)
	activity := attemptGateway.newActivityRequest()
	unavailable := &googleUnavailableRecord{}
	r = r.WithContext(context.WithValue(r.Context(), googleUnavailableContextKey{}, unavailable))
	defer func() {
		if !activity.localTimeout {
			unavailable.flush(g.paths.DataDir)
		}
	}()
	quotaStore := geminiquota.Store{DataDir: g.paths.DataDir}
	apiStore := apipool.Store{DataDir: g.paths.DataDir}
	triedIDs, triedProjects := map[string]bool{}, map[string]bool{}
	for r.Context().Err() == nil {
		liveCfg, liveErr := loadGlobalRouterConfig(g.paths)
		if liveErr != nil {
			activity.emit("blocked", "", 403, "Global router configuration unavailable", time.Time{})
			googleError(w, http.StatusForbidden, "Global router configuration unavailable")
			return
		}
		liveModel, _, liveOK := findGlobalRouterModel(liveCfg, g.modelID)
		if !liveOK || !liveModel.Enabled || liveModel.Kind != "api_pool" || routeIdx >= len(liveModel.Routes) {
			activity.emit("blocked", "", 403, "Model is unavailable", time.Time{})
			googleError(w, http.StatusForbidden, "Model is unavailable")
			return
		}
		liveRoute := liveModel.Routes[routeIdx]
		if !liveRoute.Enabled || strings.TrimSpace(liveRoute.Provider) != googleStudioKeys.ID ||
			!strings.EqualFold(normalizeGlobalRouterRawModel(googleStudioKeys.ID, liveRoute.Model), modelRaw) {
			activity.emit("blocked", "", 403, "Model is unavailable", time.Time{})
			googleError(w, http.StatusForbidden, "Model is unavailable")
			return
		}
		reg, regErr := loadRegistry(g.paths)
		if regErr != nil {
			activity.emit("blocked", "", 403, "No authorized Google AI Studio key for this model", time.Time{})
			googleError(w, http.StatusForbidden, "No authorized Google AI Studio key for this model")
			return
		}
		policy := resolveWorkspacePolicy(reg, nil, g.ws)
		target, targetErr := resolveGlobalRouterRouteTarget(g.paths, reg, policy, liveModel, liveRoute, routeIdx, nil)
		if targetErr != nil || target.Offline || len(target.CredentialIDs) == 0 {
			activity.emit("blocked", "", 403, "No authorized Google AI Studio key for this model", time.Time{})
			googleError(w, http.StatusForbidden, "No authorized Google AI Studio key for this model")
			return
		}
		creds := target.Credentials
		apiState, apiErr := apiStore.Load()
		if apiErr != nil {
			activity.emit("blocked", "", 503, "API cooldown state unavailable", time.Time{})
			googleError(w, http.StatusServiceUnavailable, "API cooldown state unavailable")
			return
		}
		quotaState, quotaErr := quotaStore.Load()
		if quotaErr != nil {
			activity.emit("blocked", "", 503, "Google AI Studio quota state unavailable", time.Time{})
			googleError(w, http.StatusServiceUnavailable, "Google AI Studio quota state unavailable")
			return
		}
		now := time.Now()
		var terminal apiCooldown
		keys := make([]geminiquota.Key, 0, len(target.CredentialIDs))
		for _, id := range target.CredentialIDs {
			project := creds[id].project
			key := geminiquota.Key{ID: id, Project: project}
			if block := googleKeyCooldown(quotaState, apiState, key, modelRaw, now); !block.until.IsZero() {
				terminal.earliest(block)
				continue
			}
			if triedIDs[id] || project != "" && triedProjects[project] {
				continue
			}
			keys = append(keys, key)
		}
		if len(keys) == 0 {
			if activity.localTimeout {
				activity.stopForDeadline(w)
				return
			}
			activity.exhausted(w, terminal)
			return
		}
		if activity.stopBeforeAttempt(w, r) {
			return
		}
		if len(activity.googleFailures) >= googleOutageAttempts && geminiquota.MultipleProjects(activity.googleFailures) {
			reason := activity.googleFailureReason("is temporarily unavailable") + activity.googleRoutingNotice()
			activity.emit("blocked", "", 0, reason, time.Time{})
			compatibleError(w, http.StatusBadRequest, reason)
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), activity.deadline)
		key, block, reserveErr := quotaStore.ReserveContext(ctx, keys, modelRaw, time.Now())
		cancel()
		if activity.stopBeforeAttempt(w, r) {
			return
		}
		if reserveErr != nil {
			activity.emit("blocked", "", 503, "Google AI Studio quota state unavailable", time.Time{})
			googleError(w, http.StatusServiceUnavailable, "Google AI Studio quota state unavailable")
			return
		}
		if key.ID == "" {
			terminal.earliest(googleQuotaCooldown(block))
			activity.exhausted(w, terminal)
			return
		}
		triedIDs[key.ID] = true
		resp, retry := activity.tryKey(w, r, targetURL, body, key.ID, creds[key.ID])
		if retry {
			continue
		}
		if resp == nil {
			return
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			now := time.Now()
			violations := geminiquota.Parse429(now, resp.Header, raw)
			if err := quotaStore.Observe(key, modelRaw, now, violations); err != nil {
				activity.emit("error", key.ID, 503, "Could not record Google AI Studio quota", time.Time{})
				googleError(w, http.StatusServiceUnavailable, "Google AI Studio quota state unavailable")
				return
			}
			latest := latestGoogleViolation(violations)
			if apiResponseSource(resp) == "" {
				activity.lastHTTPStatus = http.StatusTooManyRequests
			}
			activity.emitFrom(apiResponseSource(resp), "error", key.ID, 429, latest.Reason(), latest.Until)
			if key.Project != "" {
				triedProjects[key.Project] = true
			}
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			activity.emit("error", key.ID, resp.StatusCode, apiStatusReason(resp.StatusCode), time.Time{})
			googleError(w, resp.StatusCode, "Google AI Studio returned "+http.StatusText(resp.StatusCode))
			return
		}
		unavailable.flush(g.paths.DataDir)
		var inStreamFailure atomic.Bool
		quotaStore.TrackResponseWithProviderError(resp, key, modelRaw, func(status int, violations []geminiquota.Violation) {
			inStreamFailure.Store(true)
			if status == http.StatusTooManyRequests {
				latest := latestGoogleViolation(violations)
				activity.emitFrom("stream", "error", key.ID, status, latest.Reason(), latest.Until)
				return
			}
			activity.streamFailure(key.ID, status, resp.Header)
		})
		activity.stream(w, r, resp, key.ID, inStreamFailure.Load)
		return
	}
	activity.emit("canceled", "", 0, "Request canceled", time.Time{})
}

// --- Global Router ZCode / Command Code Anthropic gateways ---------------

func globalRouterZcodeCredential(p Paths, ws WorkspaceResolution, account string) (apiCredential, string, error) {
	reg, err := loadRegistry(p)
	if err != nil {
		return apiCredential{}, "", err
	}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	if policy.NetworkMode == NetModeOffline {
		return apiCredential{}, "", errors.New("offline Space")
	}
	for _, a := range reg.Accounts {
		if a.ID != account || a.Pending || !isZcodeOpencodeAccount(a.Harness, a.Provider, a.AuthProvider) {
			continue
		}
		if !globalRouterSpaceAllowsAccount(policy, a.ID) {
			return apiCredential{}, "", errors.New("ZCode account is not allowed in this Space")
		}
		var proxy *url.URL
		if a.ProxyID != "" {
			entry, _, ok := findProxyByID(reg.Proxies, a.ProxyID)
			if !ok {
				return apiCredential{}, "", errors.New("ZCode proxy is unavailable")
			}
			proxy, err = url.Parse(entry.URL)
			if err != nil || proxy.Hostname() == "" || (proxy.Scheme != "socks5" && proxy.Scheme != "socks5h") {
				return apiCredential{}, "", errors.New("ZCode proxy is unavailable")
			}
		}
		key, baseURL, err := readZcodeVaultCredential(p.VaultPath(account))
		if err != nil || key == "" {
			return apiCredential{}, "", errors.New("sign in to ZCode first")
		}
		if _, err := zcodeUpstreamMessagesURL(baseURL); err != nil {
			return apiCredential{}, "", errors.New("ZCode base URL is invalid")
		}
		return apiCredential{secret: key, proxy: proxy}, baseURL, nil
	}
	return apiCredential{}, "", errors.New("ZCode account is unavailable")
}

func startGlobalRouterZcodeGateway(p Paths, ws WorkspaceResolution, network, account string, runtime *zcodeRuntime) (string, func(), error) {
	base, token, closeGateway, err := startLocalGateway(network, "/v1", func(token string, client *http.Client) http.Handler {
		return &zcodeGateway{
			token: token, models: runtime.models, client: client,
			resolveBaseURL: func() (string, error) {
				_, baseURL, err := readZcodeVaultCredential(p.VaultPath(account))
				return baseURL, err
			},
			credential: func(ModelInfoSnap, string) (apiCredential, error) {
				cred, _, err := globalRouterZcodeCredential(p, ws, account)
				return cred, err
			},
		}
	})
	runtime.baseURL = base
	return token, closeGateway, err
}

func globalRouterCommandCodeCredential(p Paths, ws WorkspaceResolution, account string) (apiCredential, error) {
	reg, err := loadRegistry(p)
	if err != nil {
		return apiCredential{}, err
	}
	policy := resolveWorkspacePolicy(reg, nil, ws)
	if policy.NetworkMode == NetModeOffline {
		return apiCredential{}, errors.New("offline Space")
	}
	for _, a := range reg.Accounts {
		if a.ID != account || a.Pending || a.Harness != "opencode" || a.Provider != "" || !isCommandCodeAuthProvider(a.AuthProvider) {
			continue
		}
		if !globalRouterSpaceAllowsAccount(policy, a.ID) {
			return apiCredential{}, errors.New("Command Code account is not allowed in this Space")
		}
		var proxy *url.URL
		if a.ProxyID != "" {
			entry, _, ok := findProxyByID(reg.Proxies, a.ProxyID)
			if !ok {
				return apiCredential{}, errors.New("Command Code proxy is unavailable")
			}
			proxy, err = url.Parse(entry.URL)
			if err != nil || proxy.Hostname() == "" || (proxy.Scheme != "socks5" && proxy.Scheme != "socks5h") {
				return apiCredential{}, errors.New("Command Code proxy is unavailable")
			}
		}
		key, err := commandcode.ReadKey(p.VaultPath(account))
		if err != nil {
			return apiCredential{}, errors.New("sign in to Command Code first")
		}
		return apiCredential{secret: key, proxy: proxy}, nil
	}
	return apiCredential{}, errors.New("Command Code account is unavailable")
}

func startGlobalRouterCommandCodeGateway(p Paths, ws WorkspaceResolution, network, account, session string, runtime *commandCodeRuntime) (string, func(), error) {
	base, token, closeGateway, err := startLocalGateway(network, "/v1", func(token string, client *http.Client) http.Handler {
		return &commandCodeGateway{
			token: token, session: session, models: runtime.models,
			client: client, baseURL: commandcode.APIBase + commandcode.ProviderPath,
			credential: func(ModelInfoSnap, string) (apiCredential, error) {
				return globalRouterCommandCodeCredential(p, ws, account)
			},
		}
	})
	runtime.baseURL = base
	return token, closeGateway, err
}

// --- Live activity monitor for the global router -------------------------

type globalRouterActivityMonitor struct {
	paths   Paths
	ws      WorkspaceResolution
	modelID string

	mu           sync.Mutex
	changed      chan struct{}
	active       map[uint64]apiEvent
	currentRoute *activityRoute
	summary      activitySnapshot
}

func newGlobalRouterActivityMonitor(p Paths, ws WorkspaceResolution, modelID string) *globalRouterActivityMonitor {
	return &globalRouterActivityMonitor{
		paths: p, ws: ws, modelID: modelID,
		active: make(map[uint64]apiEvent),
		summary: activitySnapshot{
			State: "live", Events: make([]apiEvent, 0, activityHistory),
			LiveMembership:   true,
			ConnectTimeoutMS: apiConnectTimeout.Milliseconds(),
			InitialTimeoutMS: apiInitialResponseTimeout.Milliseconds(),
		},
	}
}

func (m *globalRouterActivityMonitor) record(event apiEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := &m.summary
	s.Revision++
	s.Requests = max(s.Requests, event.Request)
	switch event.Kind {
	case "attempt", "streaming":
		m.active[event.Request] = event
		if event.Kind == "attempt" {
			s.Attempts++
			if event.Attempt > 1 {
				s.Retries++
			}
		}
		if event.Provider != "" || event.Model != "" || event.Account != "" {
			m.currentRoute = &activityRoute{
				Provider: event.Provider,
				Model:    event.Model,
				Account:  firstSidebarValue(event.AccountLabel, event.Account),
				State:    event.Kind,
			}
		}
	default:
		delete(m.active, event.Request)
		if event.Kind == "error" {
			s.Errors++
		} else if event.Kind == "blocked" && event.Attempt == 0 {
			s.Blocked++
		}
		if event.Kind == "success" && (event.Provider != "" || event.Model != "" || event.Account != "") {
			m.currentRoute = &activityRoute{
				Provider: event.Provider,
				Model:    event.Model,
				Account:  firstSidebarValue(event.AccountLabel, event.Account),
				State:    "success",
			}
		} else if event.Kind == "error" && m.currentRoute != nil && m.currentRoute.Model == event.Model &&
			(m.currentRoute.Account == event.Account || (event.AccountLabel != "" && m.currentRoute.Account == event.AccountLabel)) {
			m.currentRoute.State = "error"
		}
	}
	if len(s.Events) == activityHistory {
		copy(s.Events, s.Events[1:])
		s.Events = s.Events[:activityHistory-1]
	}
	s.Events = append(s.Events, event)
	if m.changed != nil {
		close(m.changed)
		m.changed = nil
	}
}

func (m *globalRouterActivityMonitor) currentRouteSnapshot() *activityRoute {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.currentRoute == nil {
		return nil
	}
	cp := *m.currentRoute
	return &cp
}

func (m *globalRouterActivityMonitor) snapshot(after *uint64, done <-chan struct{}) activitySnapshot {
	m.mu.Lock()
	if after != nil && *after == m.summary.Revision {
		if m.changed == nil {
			m.changed = make(chan struct{})
		}
		changed := m.changed
		m.mu.Unlock()
		select {
		case <-done:
			return activitySnapshot{State: "ended"}
		case <-changed:
		case <-time.After(activityRefresh):
		}
		m.mu.Lock()
	}
	s := m.summary
	s.Events = append([]apiEvent(nil), s.Events...)
	s.Active = make([]apiEvent, 0, len(m.active))
	for _, current := range m.active {
		s.Active = append(s.Active, current)
	}
	if m.currentRoute != nil {
		cp := *m.currentRoute
		s.CurrentRoute = &cp
	}
	m.mu.Unlock()
	slicesSortActive(s.Active)
	m.readAccounts(&s, time.Now())
	return s
}

func slicesSortActive(active []apiEvent) {
	for i := 1; i < len(active); i++ {
		for j := i; j > 0 && active[j].Request > active[j-1].Request; j-- {
			active[j], active[j-1] = active[j-1], active[j]
		}
	}
}

func (m *globalRouterActivityMonitor) readAccounts(s *activitySnapshot, now time.Time) {
	s.NowMS = now.UnixMilli()
	s.SharedPause = nil
	s.JEVPausedUntilMS = 0
	s.Accounts = []activityAccount{}
	cfg, err := loadGlobalRouterConfig(m.paths)
	if err != nil {
		return
	}
	model, _, ok := findGlobalRouterModel(cfg, m.modelID)
	if !ok {
		return
	}
	reg, err := loadRegistry(m.paths)
	if err != nil {
		return
	}
	policy := resolveWorkspacePolicy(reg, nil, m.ws)
	snapshot, loadErr := (apipool.Store{DataDir: m.paths.DataDir}).Load()
	googleSnapshot, googleErr := (geminiquota.Store{DataDir: m.paths.DataDir}).Load()
	seen := map[string]bool{}
	for i, route := range model.Routes {
		if !route.Enabled {
			continue
		}
		target, err := resolveGlobalRouterRouteTarget(m.paths, reg, policy, model, route, i, nil)
		if err != nil || target.Offline {
			continue
		}
		if target.ProviderID == googleStudioKeys.ID {
			if googleErr == nil {
				if until := googleSnapshot.RoutingPauseUntil(target.Model); until.After(now) {
					s.JEVPausedUntilMS = until.UnixMilli()
				}
				if until := googleSnapshot.Availability[strings.TrimPrefix(target.Model, googleOpencodeProvider+"/")].Until; until.After(now) {
					s.SharedPause = &activityPause{Status: http.StatusServiceUnavailable, UntilMS: until.UnixMilli()}
				}
			}
		} else if block := snapshot.Blocked(target.ProviderID, "", target.Model, now); loadErr == nil && !block.Until.IsZero() && block.Shared {
			s.SharedPause = &activityPause{Status: block.Status, UntilMS: block.Until.UnixMilli()}
		}
		for _, id := range target.CredentialIDs {
			key := target.ProviderID + "\x00" + id
			if seen[key] {
				continue
			}
			seen[key] = true
			cred := target.Credentials[id]
			provLabel := globalRouterProviderDisplayLabel(target.ProviderID, target.Provider.Label)
			baseLabel := firstSidebarValue(historyPlainText(cred.label, 128), id)
			rowLabel := baseLabel
			if provLabel != "" && !strings.HasPrefix(strings.ToLower(baseLabel), strings.ToLower(provLabel)) {
				rowLabel = provLabel + " · " + baseLabel
			}
			row := activityAccount{ID: id, Label: rowLabel}
			if target.ProviderID == googleStudioKeys.ID {
				if googleErr != nil || loadErr != nil {
					row.Reason = "Quota state unavailable"
				} else {
					reportModel := strings.TrimPrefix(strings.TrimPrefix(target.Model, googleOpencodeProvider+"/"), googleStudioKeys.ID+"/")
					key := geminiquota.Key{ID: id, Project: cred.project}
					for _, report := range googleSnapshot.ByAccount([]geminiquota.Key{key}, now)[id] {
						if report.Model == reportModel {
							row.Usage = &activityUsage{RPM: report.Local["rpm"], RPD: report.Local["rpd"], RPDLimit: report.Limits["rpd"]}
							break
						}
					}
					if block := googleKeyCooldown(googleSnapshot, snapshot, key, target.Model, now); !block.until.IsZero() {
						row.UntilMS, row.Reason = block.until.UnixMilli(), block.reason
					}
				}
			} else if loadErr != nil {
				row.Reason = "Quota state unavailable"
			} else if block := snapshot.Blocked(target.ProviderID, id, target.Model, now); !block.Until.IsZero() {
				row.UntilMS, row.Reason = block.Until.UnixMilli(), block.Reason()
			}
			s.Accounts = append(s.Accounts, row)
		}
	}
}

func (m *globalRouterActivityMonitor) listen(sessionDir string, meta SessionMeta) (func(), error) {
	dir, err := os.Open(sessionDir)
	if err != nil {
		return nil, err
	}
	path := activitySocket(dir)
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(path)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		dir.Close()
		return nil, err
	}
	done := make(chan struct{})
	stop := func() {
		close(done)
		_ = listener.Close()
		_ = dir.Close()
	}
	if err := os.Chmod(path, 0o600); err != nil {
		stop()
		return nil, err
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(activityRefresh + 2*time.Second))
				var q activityQuery
				if json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&q) != nil || !q.matches(meta) {
					return
				}
				if q.SummaryOnly {
					_ = json.NewEncoder(conn).Encode(activitySnapshot{
						State:        "live",
						CurrentRoute: m.currentRouteSnapshot(),
					})
					return
				}
				_ = json.NewEncoder(conn).Encode(m.snapshot(q.After, done))
			}()
		}
	}()
	return stop, nil
}

// --- Sandbox staging ------------------------------------------------------

func globalRouterStageToken(provider apiKeyProvider) string {
	if token := strings.TrimSpace(provider.Prefix); token != "" {
		return token
	}
	return strings.TrimSpace(os.Getenv(globalRouterTokenEnv))
}

func stageGlobalRouterOpencodeProvider(runCfgPath string, provider apiKeyProvider, model ModelInfoSnap, dataStateDir, modelsEnvPath string, layout *SandboxLayout) error {
	token := globalRouterStageToken(provider)
	if token == "" {
		return errors.New("missing global router launch token")
	}
	if strings.TrimSpace(provider.BaseURL) == "" {
		return errors.New("missing global router gateway URL")
	}
	rawID := workerAPIModelID(provider, model.ID)
	if rawID == "" {
		rawID = strings.TrimPrefix(model.ID, globalRouterProviderID+"/")
	}
	if rawID == "" {
		return errors.New("invalid global router model")
	}
	cfg, err := readJSONMapFile(runCfgPath)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(model.Name)
	if name == "" {
		name = rawID
	}
	nativeModel := map[string]any{
		"name": name, "modelID": rawID,
		"package": "@opencode/ai/providers/openai-compatible",
		"capabilities": map[string]any{
			"tools": true, "input": []string{"text"}, "output": []string{"text"},
			"reasoning": map[string]bool{"supported": len(model.ReasoningLevels) > 0},
		},
	}
	var variants []map[string]any
	for _, level := range model.ReasoningLevels {
		level = strings.ToLower(strings.TrimSpace(level))
		if level == "" {
			continue
		}
		variants = append(variants, map[string]any{
			"id": level, "body": map[string]any{"reasoning_effort": level},
		})
	}
	if len(variants) > 0 {
		nativeModel["variants"] = variants
		nativeModel["body"] = variants[0]["body"]
	}
	if model.ContextWindow > 0 || model.MaxOutputTokens > 0 {
		limit := map[string]int64{}
		if model.ContextWindow > 0 {
			limit["context"] = model.ContextWindow
		}
		if model.MaxOutputTokens > 0 {
			limit["output"] = model.MaxOutputTokens
		}
		nativeModel["limit"] = limit
	}
	providerCfg := map[string]any{
		"name": "Herdr Pool", "package": "@opencode/ai/providers/openai-compatible",
		"settings": map[string]any{"baseURL": provider.BaseURL, "apiKey": token},
		"models":   map[string]any{rawID: nativeModel},
	}
	delete(cfg, "provider")
	delete(cfg, "enabled_providers")
	delete(cfg, "disabled_providers")
	delete(cfg, "small_model")
	cfg["providers"] = map[string]any{globalRouterProviderID: providerCfg}
	policies, _ := cfg["policies"].([]any)
	cfg["policies"] = append(policies,
		map[string]string{"action": "provider.use", "resource": "*", "effect": "deny"},
		map[string]string{"action": "provider.use", "resource": globalRouterProviderID, "effect": "allow"},
	)
	if err := writeJSONMapFileAtomic(runCfgPath, cfg, 0o600); err != nil {
		return err
	}
	if err := os.MkdirAll(dataStateDir, 0o700); err != nil {
		return err
	}
	auth := map[string]any{
		globalRouterProviderID: map[string]any{"type": "api", "key": token},
	}
	if err := writeJSONMapFileAtomic(filepath.Join(dataStateDir, "auth.json"), auth, 0o600); err != nil {
		return err
	}
	catalog := map[string]any{
		globalRouterProviderID: map[string]any{
			"id": globalRouterProviderID, "name": "Herdr Pool",
			"api": provider.BaseURL,
			"models": map[string]any{
				rawID: map[string]any{"id": rawID, "name": name},
			},
		},
	}
	modelsPath := filepath.Join(filepath.Dir(runCfgPath), "herdr-models.json")
	if err := writeJSONMapFileAtomic(modelsPath, catalog, 0o600); err != nil {
		return err
	}
	if layout != nil {
		if modelsEnvPath == "" {
			modelsEnvPath = modelsPath
		}
		layout.ExtraEnv = append(layout.ExtraEnv,
			"OPENCODE_MODELS_PATH="+modelsEnvPath,
			"OPENCODE_DISABLE_MODELS_FETCH=1",
		)
	}
	return nil
}

// globalRouterLaunchModelSnapshot derives the model description used to stage
// OpenCode from the configured model. It never needs a live provider call.
func globalRouterLaunchModelSnapshot(p Paths, model GlobalRouterModel) ModelInfoSnap {
	snap := ModelInfoSnap{
		ID:              globalRouterProviderID + "/" + model.ID,
		Name:            model.Name,
		ReasoningLevels: normalizeGlobalRouterLevels(model.ReasoningLevels),
	}
	if snap.Name == "" {
		snap.Name = model.ID
	}
	reg, err := loadRegistry(p)
	if err != nil {
		return snap
	}
	var st PoolStatus
	var snaps map[string]AccountQuotaSnap
	if computed, stErr := computeCurrentStatus(p, reg); stErr == nil {
		st = computed
		snaps = fetchAllQuotaSnapshots(st)
	}
	policy := resolveSpacePolicyExact(reg, st.Profiles, "")
	var infos []ModelInfoSnap
	var found []bool
	for i, route := range model.Routes {
		if !route.Enabled {
			continue
		}
		target, terr := resolveGlobalRouterRouteTarget(p, reg, policy, model, route, i, nil)
		if terr != nil || target.Model == "" {
			providerID := strings.TrimSpace(route.Provider)
			target = globalRouterResolvedRoute{
				Index: i, Route: route, ProviderID: providerID,
				Model:          normalizeGlobalRouterRawModel(providerID, route.Model),
				FormattedModel: formatGlobalRouterModelID(route),
				Credentials:    map[string]apiCredential{},
			}
		}
		if target.Model == "" {
			continue
		}
		info, ok := globalRouterRouteModelInfo(p, reg, st, snaps, target)
		infos = append(infos, info)
		found = append(found, ok)
	}
	if len(infos) > 0 {
		if compiled, levels, _ := compileGlobalRouterVirtualModel(model, infos, found); compiled.ContextWindow > 0 || compiled.MaxOutputTokens > 0 || len(levels) > 0 {
			if len(snap.ReasoningLevels) == 0 {
				snap.ReasoningLevels = levels
			}
			snap.ContextWindow = compiled.ContextWindow
			snap.MaxOutputTokens = compiled.MaxOutputTokens
		}
	}
	return snap
}
