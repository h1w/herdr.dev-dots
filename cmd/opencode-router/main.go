package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultListenAddr        = ":8787"
	defaultGoBaseURL         = "https://opencode.ai/zen/go/v1"
	defaultZenBaseURL        = "https://opencode.ai/zen/v1"
	defaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
)

// ModelTarget is the model and policy settings for one ranked route.
type ModelTarget struct {
	ID       string
	Endpoint string
	Model    string
	Effort   string
	Enabled  bool
	Tier     int
	Label    string
}

func (m ModelTarget) Key() string {
	return m.Endpoint + ":" + m.Model
}

var defaultEmbeddingPool = []ModelTarget{
	{Endpoint: "go", Model: "qwen3-embedding-8b", Label: "Qwen3 Embedding 8B (Go free)"},
	{Endpoint: "go", Model: "gemini-embedding-2", Label: "Gemini Embedding 2 (Go free)"},
	{Endpoint: "go", Model: "text-embedding-3-small", Label: "Text Embedding 3 Small (Go free)"},
}

type OpencodeAccount struct {
	ID         string
	Label      string
	Number     int
	AllowHerdr bool
	GoKey      string
	ZenKey     string
	ProxyID    string
	ProxyHost  string
	ProxyURL   string
}

type apiKeyAccount struct {
	ID        string
	Label     string
	APIKey    string
	KeyMasked string
	ProxyID   string
	ProxyHost string
	ProxyURL  string
	Enabled   bool
}

type providerCredential struct {
	AccountID string
	APIKey    string
	ProxyURL  string
}

func (a OpencodeAccount) KeyFor(endpoint string) string {
	if endpoint == "zen" {
		if a.ZenKey != "" {
			return a.ZenKey
		}
		return a.GoKey
	}
	if a.GoKey != "" {
		return a.GoKey
	}
	return a.ZenKey
}

type cooldownEntry struct {
	Until     time.Time
	Status    int
	Reason    string
	ErrorType string
}

type modelStats struct {
	Requests    int64
	Successes   int64
	Errors      int64
	RateLimits  int64
	TotalLatMs  int64
	LastUsedAt  time.Time
	LastErrorAt time.Time
	LastError   string
}

type accountStats struct {
	Requests   int64
	Successes  int64
	Errors     int64
	RateLimits int64
	LastUsedAt time.Time
	LastError  string
}

type attemptTrace struct {
	AccountID  string `json:"account_id"`
	Endpoint   string `json:"endpoint"`
	Model      string `json:"model"`
	StatusCode int    `json:"status_code,omitempty"`
	LatencyMs  int64  `json:"latency_ms"`
	Error      string `json:"error,omitempty"`
	Skipped    bool   `json:"skipped,omitempty"`
}

type Router struct {
	configDir         string
	dataDir           string
	rewriteLoopback   bool
	goBaseURL         string
	zenBaseURL        string
	openRouterBaseURL string
	reqTimeout        time.Duration
	startedAt         time.Time

	mu               sync.RWMutex
	clientsByProxy   map[string]*http.Client
	cooldowns        map[string]cooldownEntry // key: accountID + "|" + endpoint + ":" + model
	nextCredential   map[string]uint64
	mStats           map[string]*modelStats
	aStats           map[string]*accountStats
	lastSuccessAcc   string
	lastSuccessMod   string
	lastSuccessRoute string
	lastSuccessAt    time.Time
	totalRequests    int64
	totalFallbacks   int64
	totalFailures    int64
}

func NewRouter(configDir, dataDir string, rewriteLoopback bool) *Router {
	r := &Router{
		configDir:         configDir,
		dataDir:           dataDir,
		rewriteLoopback:   rewriteLoopback,
		goBaseURL:         strings.TrimRight(envOr("OPENCODE_GO_BASE_URL", defaultGoBaseURL), "/"),
		zenBaseURL:        strings.TrimRight(envOr("OPENCODE_ZEN_BASE_URL", defaultZenBaseURL), "/"),
		openRouterBaseURL: strings.TrimRight(envOr("OPENROUTER_BASE_URL", defaultOpenRouterBaseURL), "/"),
		reqTimeout:        90 * time.Second,
		startedAt:         time.Now().UTC(),
		clientsByProxy:    map[string]*http.Client{},
		cooldowns:         map[string]cooldownEntry{},
		nextCredential:    map[string]uint64{},
		mStats:            map[string]*modelStats{},
		aStats:            map[string]*accountStats{},
	}
	return r
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

type diskAPIKey struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	APIKey  string `json:"api_key"`
	ProxyID string `json:"proxy_id"`
	Enabled bool   `json:"enabled"`
}

type diskAPIKeyConfig struct {
	Keys            []diskAPIKey `json:"keys"`
	OverrideKeys    []diskAPIKey `json:"override_keys"`
	OverrideEnabled bool         `json:"override_enabled"`
}

func maskKey(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) <= 13 {
		return "••••"
	}
	pref := ""
	if strings.HasPrefix(s, "sk-or-v1-") {
		pref = "sk-or-v1-"
	}
	return pref + "••••" + s[len(s)-4:]
}

type diskRegistry struct {
	Proxies []struct {
		ID   string `json:"id"`
		URL  string `json:"url"`
		Host string `json:"host"`
		Port int    `json:"port"`
	} `json:"proxies"`
	Accounts []struct {
		ID         string `json:"id"`
		Harness    string `json:"harness"`
		Provider   string `json:"provider,omitempty"`
		Number     int    `json:"number"`
		Label      string `json:"label"`
		AllowHerdr bool   `json:"allow_herdr"`
		ProxyID    string `json:"proxy_id"`
	} `json:"accounts"`
}

type routerConfigFile struct {
	EnableOpencodeGo  *bool    `json:"enable_opencode_go,omitempty"`
	EnableOpencodeZen *bool    `json:"enable_opencode_zen,omitempty"`
	EnableOpenRouter  *bool    `json:"enable_openrouter,omitempty"`
	ChatModels        []string `json:"chat_models,omitempty"`
	EmbeddingModels   []string `json:"embedding_models,omitempty"`
}

func extractOpencodeKeys(authPath string) (goKey, zenKey string) {
	raw, err := os.ReadFile(authPath)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return "", ""
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return "", ""
	}
	readKey := func(name string) string {
		v, ok := obj[name]
		if !ok {
			return ""
		}
		switch tv := v.(type) {
		case map[string]any:
			for _, f := range []string{"key", "access", "access_token", "token", "apiKey", "api_key"} {
				if s, ok := tv[f].(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		case string:
			return strings.TrimSpace(tv)
		}
		return ""
	}
	goKey = readKey("opencode-go")
	zenKey = readKey("opencode")
	if zenKey == "" {
		zenKey = readKey("zen")
	}
	if goKey == "" {
		goKey = zenKey
	}
	if zenKey == "" {
		zenKey = goKey
	}
	return goKey, zenKey
}

type proxyConfig struct {
	url  string
	host string
}

type sourceSnapshot struct {
	accounts         []OpencodeAccount
	orAccounts       []apiKeyAccount
	openRouterSource string
	proxies          map[string]proxyConfig
	legacy           routerConfigFile
}

func (r *Router) loadSources() sourceSnapshot {
	src := sourceSnapshot{proxies: make(map[string]proxyConfig)}
	regPath := filepath.Join(r.configDir, "accounts.json")
	if raw, err := os.ReadFile(regPath); err == nil {
		var reg diskRegistry
		if json.Unmarshal(raw, &reg) == nil {
			for _, pr := range reg.Proxies {
				u := pr.URL
				if r.rewriteLoopback {
					u = rewriteLoopbackForContainer(u)
				}
				host := pr.Host
				if host != "" && pr.Port > 0 {
					host = fmt.Sprintf("%s:%d", host, pr.Port)
				}
				src.proxies[pr.ID] = proxyConfig{url: u, host: host}
			}
			for _, a := range reg.Accounts {
				if strings.ToLower(strings.TrimSpace(a.Harness)) != "opencode" || a.Provider != "" {
					continue
				}
				vaultAuth := filepath.Join(r.dataDir, "vaults", a.ID, ".local", "share", "opencode", "auth.json")
				goKey, zenKey := extractOpencodeKeys(vaultAuth)
				if goKey == "" && zenKey == "" {
					continue
				}
				px := src.proxies[a.ProxyID]
				src.accounts = append(src.accounts, OpencodeAccount{
					ID:         a.ID,
					Label:      a.Label,
					Number:     a.Number,
					AllowHerdr: a.AllowHerdr,
					GoKey:      goKey,
					ZenKey:     zenKey,
					ProxyID:    a.ProxyID,
					ProxyHost:  px.host,
					ProxyURL:   px.url,
				})
			}
		}
	}
	sort.Slice(src.accounts, func(i, j int) bool {
		a, b := src.accounts[i], src.accounts[j]
		if a.AllowHerdr != b.AllowHerdr {
			return a.AllowHerdr
		}
		return a.Number < b.Number
	})

	src.orAccounts, src.openRouterSource = r.loadAPIKeys("openrouter", src.proxies)
	if key := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); key != "" && len(src.orAccounts) == 0 && src.openRouterSource == "shared" {
		src.openRouterSource = "env"
		src.orAccounts = []apiKeyAccount{{
			ID: "or-env", Label: "OpenRouter (env)", APIKey: key, KeyMasked: maskKey(key), Enabled: true,
		}}
	}

	if raw, err := os.ReadFile(filepath.Join(r.configDir, "opencode-router.json")); err == nil {
		var cfg routerConfigFile
		if json.Unmarshal(raw, &cfg) == nil {
			src.legacy = cfg
		}
	}
	return src
}

func (r *Router) loadAPIKeys(provider string, proxies map[string]proxyConfig) ([]apiKeyAccount, string) {
	raw, err := os.ReadFile(filepath.Join(r.configDir, provider+".json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, "error"
	}
	var cfg diskAPIKeyConfig
	if len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &cfg) != nil {
		return nil, "error"
	}
	keys, source := cfg.Keys, "shared"
	if provider == "openrouter" && cfg.OverrideEnabled {
		keys, source = cfg.OverrideKeys, "override"
	}
	var accounts []apiKeyAccount
	for _, key := range keys {
		apiKey := strings.TrimSpace(key.APIKey)
		if apiKey == "" || !key.Enabled {
			continue
		}
		px := proxies[key.ProxyID]
		label := strings.TrimSpace(key.Label)
		if label == "" {
			label = strings.ToUpper(key.ID)
		}
		accounts = append(accounts, apiKeyAccount{
			ID: key.ID, Label: label, APIKey: apiKey, KeyMasked: maskKey(apiKey),
			ProxyID: key.ProxyID, ProxyHost: px.host, ProxyURL: px.url, Enabled: true,
		})
	}
	return accounts, source
}

func (r *Router) clientForProxy(proxyURL string) *http.Client {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.clientsByProxy[proxyURL]; ok {
		return c
	}
	c := newHTTPClientForProxy(proxyURL, r.reqTimeout)
	r.clientsByProxy[proxyURL] = c
	return c
}

func cooldownKey(accountID string, target ModelTarget) string {
	return accountID + "|" + target.Key()
}

func (r *Router) getCooldown(accountID string, target ModelTarget) (cooldownEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ce, ok := r.cooldowns[cooldownKey(accountID, target)]
	if !ok || time.Now().After(ce.Until) {
		return cooldownEntry{}, false
	}
	return ce, true
}

func (r *Router) setCooldown(accountID string, target ModelTarget, dur time.Duration, status int, errType, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cooldowns[cooldownKey(accountID, target)] = cooldownEntry{
		Until:     time.Now().Add(dur),
		Status:    status,
		Reason:    reason,
		ErrorType: errType,
	}
}

func (r *Router) resetCooldowns() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.cooldowns)
	r.cooldowns = map[string]cooldownEntry{}
	return n
}

func (r *Router) recordAttempt(accountID string, target ModelTarget, ok bool, isRateLimit bool, latMs int64, errMsg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ms := r.mStats[target.Key()]
	if ms == nil {
		ms = &modelStats{}
		r.mStats[target.Key()] = ms
	}
	as := r.aStats[accountID]
	if as == nil {
		as = &accountStats{}
		r.aStats[accountID] = as
	}
	ms.Requests++
	as.Requests++
	now := time.Now().UTC()
	if ok {
		ms.Successes++
		ms.TotalLatMs += latMs
		ms.LastUsedAt = now
		ms.LastError = ""
		as.Successes++
		as.LastUsedAt = now
		as.LastError = ""
		delete(r.cooldowns, cooldownKey(accountID, target))
		r.lastSuccessAcc = accountID
		r.lastSuccessMod = target.Key()
		r.lastSuccessRoute = target.ID
		r.lastSuccessAt = now
	} else {
		ms.Errors++
		ms.LastErrorAt = now
		ms.LastError = errMsg
		as.Errors++
		as.LastError = errMsg
		if isRateLimit {
			ms.RateLimits++
			as.RateLimits++
		}
	}
}

func classifyUpstreamFailure(status int, body []byte) (shouldFallback bool, cooldown time.Duration, errType string, shortReason string) {
	raw := strings.TrimSpace(string(body))
	var parsed struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &parsed)
	msg := strings.TrimSpace(parsed.Error.Message)
	if msg == "" {
		msg = raw
	}
	typ := strings.TrimSpace(parsed.Error.Type)
	lower := strings.ToLower(msg + " " + typ)

	switch {
	case status == http.StatusTooManyRequests:
		if strings.Contains(lower, "freeusagelimit") || strings.Contains(lower, "free usage limit") {
			return true, 2 * time.Minute, "free_limit", "429 free usage limit"
		}
		if strings.Contains(lower, "gousagelimit") {
			return true, 5 * time.Minute, "go_limit", "429 Go quota limit"
		}
		return true, 60 * time.Second, "rate_limit", "429 rate limited"
	case status == http.StatusPaymentRequired:
		return true, 15 * time.Minute, "payment_required", "402 paid model"
	case status == http.StatusUnauthorized:
		return true, 5 * time.Minute, "unauthorized", "401 invalid API key"
	case status == http.StatusForbidden:
		if strings.Contains(lower, "region") || strings.Contains(lower, "country") {
			return true, 30 * time.Minute, "region_blocked", "403 region blocked"
		}
		return true, 5 * time.Minute, "forbidden", "403 forbidden"
	case status == http.StatusNotFound || status == http.StatusGone:
		return true, 15 * time.Minute, "unavailable", fmt.Sprintf("%d model unavailable/deprecated", status)
	case status >= 500:
		return true, 30 * time.Second, "server_error", fmt.Sprintf("%d upstream error", status)
	case status == http.StatusBadRequest:
		if strings.Contains(lower, "trains on request data") {
			return true, 10 * time.Minute, "privacy_setting", "400 enable training-data opt-in in OpenCode privacy settings"
		}
		if strings.Contains(lower, "outside europe") || strings.Contains(lower, "select global") {
			return true, 10 * time.Minute, "region_setting", "400 set region to Global in OpenCode settings"
		}
		if strings.Contains(lower, "isn't included") || strings.Contains(lower, "not supported") || strings.Contains(lower, "unavailable") || strings.Contains(lower, "unknown model") || strings.Contains(lower, "deprecated") {
			return true, 15 * time.Minute, "model_rejected", "400 model rejected or unsupported"
		}
		// Genuine client bad request (malformed prompt/schema): do NOT blame the model
		return false, 0, "bad_request", "400 upstream rejected the request"
	default:
		return true, 30 * time.Second, "http_error", fmt.Sprintf("HTTP %d upstream error", status)
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (r *Router) executeFailover(
	ctx context.Context,
	apiPath string,
	reqBody map[string]any,
	plan routePlan,
	incomingHeaders http.Header,
	perAttemptTimeout time.Duration,
) (resp *http.Response, usedAccountID string, usedModel ModelTarget, attempts []attemptTrace, finalErr error) {
	if perAttemptTimeout <= 0 {
		perAttemptTimeout = r.reqTimeout
	}
	if len(plan.routes) == 0 {
		return nil, "", ModelTarget{}, nil, errors.New("model pool is empty")
	}

	r.mu.Lock()
	r.totalRequests++
	r.mu.Unlock()

	sessionID := "ses_" + randomHex(12)
	// Legacy routing retains the last-resort retry when all candidates are
	// cooling down. Explicit priority must skip them even without a fallback.
	passes := 1
	if plan.retryCooling {
		passes = 2
	}
	for pass := 0; pass < passes; pass++ {
		triedAnyInPass := false
		for _, route := range plan.routes {
			target := route.target
			if !target.Enabled || route.provider.baseURL == "" {
				continue
			}
			for _, cred := range route.provider.credentials {
				// Never blame remaining models if the caller already disconnected/canceled
				if ctx.Err() != nil {
					return nil, "", ModelTarget{}, attempts, ctx.Err()
				}
				if ce, cooling := r.getCooldown(cred.AccountID, target); cooling {
					if pass == 0 {
						attempts = append(attempts, attemptTrace{
							AccountID: cred.AccountID,
							Endpoint:  target.Endpoint,
							Model:     target.Model,
							Error:     fmt.Sprintf("cooldown (%ds left: %s)", int(time.Until(ce.Until).Seconds())+1, ce.Reason),
							Skipped:   true,
						})
						continue
					}
				} else if pass == 1 {
					// Already tried in pass 0
					continue
				}

				triedAnyInPass = true
				bodyClone := make(map[string]any, len(reqBody)+1)
				for k, v := range reqBody {
					bodyClone[k] = v
				}
				bodyClone["model"] = target.Model
				// Models like subq-savant-1.4-free reject temperature parameter (capabilities.temperature=false)
				if strings.HasPrefix(strings.ToLower(target.Model), "subq-savant") {
					delete(bodyClone, "temperature")
				}
				applyReasoning(bodyClone, route.provider.reasoningFormat, target.Effort)
				encoded, err := json.Marshal(bodyClone)
				if err != nil {
					return nil, cred.AccountID, target, attempts, err
				}

				upstreamURL := route.provider.baseURL + apiPath
				attemptCtx, attemptCancel := context.WithTimeout(ctx, perAttemptTimeout)
				upReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, upstreamURL, bytes.NewReader(encoded))
				if err != nil {
					attemptCancel()
					return nil, cred.AccountID, target, attempts, err
				}
				upReq.Header.Set("Content-Type", "application/json")
				upReq.Header.Set("Authorization", "Bearer "+cred.APIKey)
				if target.Endpoint == "openrouter" {
					upReq.Header.Set("HTTP-Referer", "https://herdr.dev")
					upReq.Header.Set("X-Title", "Herdr Hindsight")
				} else if target.Endpoint == "go" {
					upReq.Header.Set("x-opencode-session", sessionID)
					upReq.Header.Set("x-opencode-request", "req_"+randomHex(8))
					upReq.Header.Set("x-opencode-client", "cli")
				}
				if accHdr := incomingHeaders.Get("Accept"); accHdr != "" {
					upReq.Header.Set("Accept", accHdr)
				}

				t0 := time.Now()
				client := r.clientForProxy(cred.ProxyURL)
				upResp, callErr := client.Do(upReq)
				latMs := time.Since(t0).Milliseconds()

				if callErr != nil {
					attemptCancel()
					// If the caller itself canceled/disconnected, stop immediately without poisoning cooldowns!
					if ctx.Err() != nil {
						return nil, "", ModelTarget{}, attempts, ctx.Err()
					}
					// Transport errors can include the proxy URL or its credentials.
					errText := "upstream network error"
					if errors.Is(callErr, context.DeadlineExceeded) {
						errText = fmt.Sprintf("upstream timeout after %s", perAttemptTimeout)
					}
					r.setCooldown(cred.AccountID, target, 30*time.Second, 0, "network_error", errText)
					r.recordAttempt(cred.AccountID, target, false, false, latMs, errText)
					attempts = append(attempts, attemptTrace{
						AccountID: cred.AccountID,
						Endpoint:  target.Endpoint,
						Model:     target.Model,
						LatencyMs: latMs,
						Error:     errText,
					})
					continue
				}

				if upResp.StatusCode >= 200 && upResp.StatusCode < 300 {
					r.recordAttempt(cred.AccountID, target, true, false, latMs, "")
					if len(attempts) > 0 {
						r.mu.Lock()
						r.totalFallbacks++
						r.mu.Unlock()
					}
					attempts = append(attempts, attemptTrace{
						AccountID:  cred.AccountID,
						Endpoint:   target.Endpoint,
						Model:      target.Model,
						StatusCode: upResp.StatusCode,
						LatencyMs:  latMs,
					})
					// Wrap body so attemptCancel runs when caller finishes reading response
					origBody := upResp.Body
					upResp.Body = &cancelReadCloser{ReadCloser: origBody, cancel: attemptCancel}
					return upResp, cred.AccountID, target, attempts, nil
				}

				errBody, _ := io.ReadAll(io.LimitReader(upResp.Body, 8192))
				errBody = redactUpstreamKey(errBody, cred.APIKey)
				_ = upResp.Body.Close()
				attemptCancel()

				shouldFallback, cdDur, errType, shortReason := classifyUpstreamFailure(upResp.StatusCode, errBody)
				if shouldFallback {
					r.setCooldown(cred.AccountID, target, cdDur, upResp.StatusCode, errType, shortReason)
				}
				r.recordAttempt(cred.AccountID, target, false, upResp.StatusCode == http.StatusTooManyRequests, latMs, shortReason)
				attempts = append(attempts, attemptTrace{
					AccountID:  cred.AccountID,
					Endpoint:   target.Endpoint,
					Model:      target.Model,
					StatusCode: upResp.StatusCode,
					LatencyMs:  latMs,
					Error:      shortReason,
				})

				if !shouldFallback {
					// Pass genuine 400 client schema errors directly back
					return &http.Response{
						StatusCode: upResp.StatusCode,
						Header:     upResp.Header.Clone(),
						Body:       io.NopCloser(bytes.NewReader(errBody)),
					}, cred.AccountID, target, attempts, nil
				}
			}
		}
		if pass == 0 && triedAnyInPass {
			break
		}
	}

	r.mu.Lock()
	r.totalFailures++
	r.mu.Unlock()
	return nil, "", ModelTarget{}, attempts, errors.New("no configured route succeeded: routes are disabled, unavailable, failed, or in cooldown")
}

type cancelReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelReadCloser) Close() error {
	err := c.ReadCloser.Close()
	if c.cancel != nil {
		c.cancel()
	}
	return err
}

func (r *Router) handleOpenAIProxy(w http.ResponseWriter, req *http.Request, apiPath string, isEmbed bool) {
	if req.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, 25*1024*1024))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "failed to read request body: "+err.Error())
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}

	sources := r.loadSources()
	var plan routePlan
	if isEmbed {
		plan = r.embeddingRoutes(sources, true)
	} else {
		plan, err = r.chatRoutes(sources, true)
		if err != nil {
			writeOpenAIError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
	}
	upResp, usedAccID, usedModel, attempts, err := r.executeFailover(req.Context(), apiPath, payload, plan, req.Header, 60*time.Second)
	if err != nil {
		lastReason := err.Error()
		for i := len(attempts) - 1; i >= 0; i-- {
			if attempts[i].Error != "" {
				lastReason = fmt.Sprintf("%s (%s:%s -> %s)", err.Error(), attempts[i].Endpoint, attempts[i].Model, attempts[i].Error)
				break
			}
		}
		writeOpenAIError(w, http.StatusServiceUnavailable, lastReason)
		return
	}
	defer upResp.Body.Close()

	for k, vals := range upResp.Header {
		lk := strings.ToLower(k)
		if lk == "content-length" || lk == "transfer-encoding" || lk == "connection" {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("X-Herdr-Account", usedAccID)
	w.Header().Set("X-Herdr-Model", usedModel.Key())
	w.WriteHeader(upResp.StatusCode)

	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 16*1024)
	for {
		n, rerr := upResp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if canFlush {
				flusher.Flush()
			}
		}
		if rerr != nil {
			break
		}
	}
}

func (r *Router) handleModels(w http.ResponseWriter, _ *http.Request) {
	sources := r.loadSources()
	chat, _ := r.chatRoutes(sources, false)
	embeddings := r.embeddingRoutes(sources, false)
	now := time.Now().Unix()
	data := []map[string]any{
		{"id": "opencode-free-pool", "object": "model", "created": now, "owned_by": "herdr-opencode-router"},
	}
	for _, pool := range [][]configuredRoute{chat.routes, embeddings.routes} {
		for _, route := range pool {
			m := route.target
			data = append(data, map[string]any{"id": m.Key(), "object": "model", "created": now, "owned_by": "opencode-" + m.Endpoint})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (r *Router) buildStatus() map[string]any {
	sources := r.loadSources()
	chat, priorityErr := r.chatRoutes(sources, false)
	embeddings := r.embeddingRoutes(sources, false)
	r.mu.RLock()
	defer r.mu.RUnlock()

	now := time.Now()
	accList := make([]map[string]any, 0, len(sources.accounts))
	for _, a := range sources.accounts {
		st := r.aStats[a.ID]
		entry := map[string]any{
			"id":          a.ID,
			"label":       a.Label,
			"allow_herdr": a.AllowHerdr,
			"proxy_id":    a.ProxyID,
			"proxy_host":  a.ProxyHost,
			"has_go_key":  a.GoKey != "",
			"has_zen_key": a.ZenKey != "",
		}
		if st != nil {
			entry["requests"] = st.Requests
			entry["successes"] = st.Successes
			entry["errors"] = st.Errors
			entry["rate_limits"] = st.RateLimits
			if !st.LastUsedAt.IsZero() {
				entry["last_used_at"] = st.LastUsedAt.Format(time.RFC3339)
			}
			if st.LastError != "" {
				entry["last_error"] = st.LastError
			}
		}
		accList = append(accList, entry)
	}

	orList := make([]map[string]any, 0, len(sources.orAccounts))
	for _, a := range sources.orAccounts {
		st := r.aStats[a.ID]
		entry := map[string]any{
			"id":         a.ID,
			"label":      a.Label,
			"key_masked": a.KeyMasked,
			"proxy_id":   a.ProxyID,
			"proxy_host": a.ProxyHost,
			"enabled":    a.Enabled,
		}
		if st != nil {
			entry["requests"] = st.Requests
			entry["successes"] = st.Successes
			entry["errors"] = st.Errors
			entry["rate_limits"] = st.RateLimits
			if !st.LastUsedAt.IsZero() {
				entry["last_used_at"] = st.LastUsedAt.Format(time.RFC3339)
			}
			if st.LastError != "" {
				entry["last_error"] = st.LastError
			}
		}
		orList = append(orList, entry)
	}

	buildPoolView := func(pool []configuredRoute) []map[string]any {
		out := make([]map[string]any, 0, len(pool))
		for idx, route := range pool {
			m := route.target
			st := r.mStats[m.Key()]
			item := map[string]any{
				"id":       m.ID,
				"provider": m.Endpoint,
				"enabled":  m.Enabled,
				"effort":   m.Effort,
				"rank":     idx + 1,
				"tier":     m.Tier,
				"key":      m.Key(),
				"endpoint": m.Endpoint,
				"model":    m.Model,
				"label":    m.Label,
				"active":   m.Enabled && r.lastSuccessRoute == m.ID && r.lastSuccessMod == m.Key(),
			}
			creds := route.provider.credentials
			coolingCount := 0
			var minRemaining int64
			var lastCoolReason string
			for _, cred := range creds {
				if ce, ok := r.cooldowns[cooldownKey(cred.AccountID, m)]; ok && now.Before(ce.Until) {
					coolingCount++
					rem := int64(ce.Until.Sub(now).Seconds()) + 1
					if minRemaining == 0 || rem < minRemaining {
						minRemaining = rem
						lastCoolReason = ce.Reason
					}
				}
			}
			switch {
			case !m.Enabled:
				item["status"] = "disabled"
			case route.provider.baseURL == "":
				item["status"] = "unknown_provider"
			case len(creds) == 0:
				if m.Endpoint == "go" || m.Endpoint == "zen" {
					item["status"] = "no_accounts"
				} else {
					item["status"] = "no_key"
				}
			case coolingCount == len(creds):
				item["status"] = "cooldown"
				item["cooldown_sec"] = minRemaining
				item["cooldown_reason"] = lastCoolReason
			case coolingCount > 0:
				item["status"] = "degraded"
				item["cooldown_sec"] = minRemaining
				item["cooldown_reason"] = lastCoolReason
			default:
				item["status"] = "ready"
			}
			if st != nil {
				item["requests"] = st.Requests
				item["successes"] = st.Successes
				item["errors"] = st.Errors
				item["rate_limits"] = st.RateLimits
				if st.Successes > 0 {
					item["avg_latency_ms"] = st.TotalLatMs / st.Successes
				}
				if !st.LastUsedAt.IsZero() {
					item["last_used_at"] = st.LastUsedAt.Format(time.RFC3339)
				}
				if st.LastError != "" {
					item["last_error"] = st.LastError
				}
			}
			out = append(out, item)
		}
		return out
	}

	res := map[string]any{
		"status":              "ok",
		"started_at":          r.startedAt.Format(time.RFC3339),
		"uptime_sec":          int64(time.Since(r.startedAt).Seconds()),
		"enable_opencode_go":  enabled(sources.legacy.EnableOpencodeGo),
		"enable_opencode_zen": enabled(sources.legacy.EnableOpencodeZen),
		"enable_openrouter":   enabled(sources.legacy.EnableOpenRouter),
		"total_requests":      r.totalRequests,
		"total_fallbacks":     r.totalFallbacks,
		"total_failures":      r.totalFailures,
		"last_account":        r.lastSuccessAcc,
		"last_model":          r.lastSuccessMod,
		"accounts":            accList,
		"openrouter_accounts": orList,
		"openrouter_source":   sources.openRouterSource,
		"chat_pool":           buildPoolView(chat.routes),
		"embedding_pool":      buildPoolView(embeddings.routes),
	}
	res["model_priority_revision"] = chat.revision
	if priorityErr != nil {
		res["model_priority_error"] = priorityErr.Error()
	}
	if !r.lastSuccessAt.IsZero() {
		res["last_success_at"] = r.lastSuccessAt.Format(time.RFC3339)
	}
	return res
}

func (r *Router) handleTest(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	chat, err := r.chatRoutes(r.loadSources(), true)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error(), "status": r.buildStatus()})
		return
	}

	payload := map[string]any{
		"messages": []map[string]any{
			{"role": "system", "content": `Reply strictly with JSON: {"ok": true}.`},
			{"role": "user", "content": "ping"},
		},
		"max_tokens":  32,
		"temperature": 0,
	}
	ctx, cancel := context.WithTimeout(req.Context(), 45*time.Second)
	defer cancel()

	upResp, usedAccID, usedModel, attempts, err := r.executeFailover(ctx, "/chat/completions", payload, chat, http.Header{}, 12*time.Second)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       false,
			"error":    err.Error(),
			"attempts": attempts,
			"status":   r.buildStatus(),
		})
		return
	}
	defer upResp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(upResp.Body, 64*1024))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         upResp.StatusCode >= 200 && upResp.StatusCode < 300,
		"account_id": usedAccID,
		"model":      usedModel.Key(),
		"attempts":   attempts,
		"status":     r.buildStatus(),
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeOpenAIError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "opencode_router_error",
		},
	})
}

func (r *Router) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		accCount := len(r.loadSources().accounts)
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "accounts": accCount})
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, r.buildStatus())
	})
	mux.HandleFunc("/v1/models", r.handleModels)
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, req *http.Request) {
		r.handleOpenAIProxy(w, req, "/chat/completions", false)
	})
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, req *http.Request) {
		r.handleOpenAIProxy(w, req, "/embeddings", true)
	})
	mux.HandleFunc("/admin/reset-cooldowns", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		cleared := r.resetCooldowns()
		writeJSON(w, http.StatusOK, map[string]any{"cleared": cleared, "status": r.buildStatus()})
	})
	mux.HandleFunc("/admin/reload", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, r.buildStatus())
	})
	mux.HandleFunc("/admin/test", r.handleTest)
	return mux
}

func main() {
	listenAddr := envOr("LISTEN_ADDR", defaultListenAddr)
	cfgDir := envOr("HERDR_POOL_CONFIG_DIR", "/herdr-config")
	dataDir := envOr("HERDR_POOL_DATA_DIR", "/herdr-data")
	rewriteLoopback := strings.ToLower(envOr("REWRITE_LOOPBACK_PROXY", "true")) != "false"

	router := NewRouter(cfgDir, dataDir, rewriteLoopback)
	log.Printf("opencode-router listening on %s (config=%s, data=%s)", listenAddr, cfgDir, dataDir)
	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           router.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("server failed: %v", err)
	}
}
