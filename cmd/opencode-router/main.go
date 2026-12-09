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

// ModelTarget represents one ranked free model in the failover pool.
type ModelTarget struct {
	Endpoint string `json:"endpoint"` // "go" | "openrouter" | "zen"
	Model    string `json:"model"`
	Tier     int    `json:"tier,omitempty"`
	Label    string `json:"label,omitempty"`
}

func (m ModelTarget) Key() string {
	return m.Endpoint + ":" + m.Model
}

// Default ranked free chat LLM pool:
//
//	Tier 1: OpenCode Go Plus free models (price=0, monthly_usage=null, fast, 1M-4M ctx)
//	Tier 2: OpenCode Zen free API models (official opencode.ai/zen/v1 endpoint)
//	Tier 3: OpenRouter :free fallbacks (1M/262k ctx, structured JSON / reasoning)
var defaultChatPool = []ModelTarget{
	// Tier 1 — OpenCode Go Plus free
	{Endpoint: "go", Model: "beam-contributor", Tier: 1, Label: "T1 · Beam 501B MoE (Go free, 1M ctx, JSON)"},
	{Endpoint: "go", Model: "subq-savant-1.4-free", Tier: 1, Label: "T1 · SubQ Savant 1.4 (Go free, 4M ctx, JSON)"},
	{Endpoint: "go", Model: "iceman-contributor-free", Tier: 1, Label: "T1 · Iceman Contributor (Go free, 262k ctx)"},
	// Tier 2 — OpenCode Zen free (official Zen API)
	{Endpoint: "zen", Model: "deepseek-v4.1-flash-free", Tier: 2, Label: "T2 · DeepSeek v4.1 Flash (Zen API)"},
	{Endpoint: "zen", Model: "mimo-v2.6-flash-free", Tier: 2, Label: "T2 · MiMo v2.6 Flash (Zen API)"},
	{Endpoint: "zen", Model: "hy4-flash-free", Tier: 2, Label: "T2 · HY4 Flash (Zen API, 1M ctx)"},
	{Endpoint: "zen", Model: "nemotron-3.5-super-vl-free", Tier: 2, Label: "T2 · Nemotron 3.5 Super VL (Zen API)"},
	{Endpoint: "zen", Model: "flint-40b-free", Tier: 2, Label: "T2 · Flint 40B (Zen API)"},
	{Endpoint: "zen", Model: "iceman-free", Tier: 2, Label: "T2 · Iceman Free (Zen API)"},
	{Endpoint: "zen", Model: "nemotron-3.5-lightning-free", Tier: 2, Label: "T2 · Nemotron 3.5 Lightning (Zen API)"},
	{Endpoint: "zen", Model: "seaglass-alpha-free", Tier: 2, Label: "T2 · Seaglass Alpha (Zen API)"},
	// Tier 3 — OpenRouter :free fallbacks
	{Endpoint: "openrouter", Model: "nvidia/nemotron-3.5-super-vl:free", Tier: 3, Label: "T3 · Nemotron 3.5 Super VL (OR 1M ctx, JSON)"},
	{Endpoint: "openrouter", Model: "particle-ai/particle-1:free", Tier: 3, Label: "T3 · Particle 1 (OR 1M ctx, JSON)"},
	{Endpoint: "openrouter", Model: "google/gemma-4-31b-it:free", Tier: 3, Label: "T3 · Gemma 4 31B (OR 262k ctx, JSON)"},
	{Endpoint: "openrouter", Model: "nvidia/nemotron-3-ultra-550b-a55b:free", Tier: 3, Label: "T3 · Nemotron 3 Ultra 550B (OR 1M ctx)"},
	{Endpoint: "openrouter", Model: "recursive/flint-v1.1:free", Tier: 3, Label: "T3 · Flint v1.1 (OR 262k ctx, JSON)"},
	{Endpoint: "openrouter", Model: "google/gemma-4-26b-a4b-it:free", Tier: 3, Label: "T3 · Gemma 4 26B MoE (OR 262k ctx, JSON)"},
	{Endpoint: "openrouter", Model: "nvidia/nemotron-3.5-lightning:free", Tier: 3, Label: "T3 · Nemotron 3.5 Lightning (OR 1M ctx)"},
	{Endpoint: "openrouter", Model: "nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free", Tier: 3, Label: "T3 · Nemotron 3 Nano 30B (OR 256k ctx)"},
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

type OpenRouterAccount struct {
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
	Provider  string // "opencode" | "openrouter"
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

	mu                sync.RWMutex
	lastReload        time.Time
	accounts          []OpencodeAccount
	orAccounts        []OpenRouterAccount
	enableOpencodeGo  bool
	enableOpencodeZen bool
	enableOpenRouter  bool
	openRouterSource  string
	chatPool          []ModelTarget
	embedPool         []ModelTarget
	clientsByProxy    map[string]*http.Client
	cooldowns         map[string]cooldownEntry // key: accountID + "|" + endpoint + ":" + model
	accRR             uint64
	orRR              uint64
	mStats            map[string]*modelStats
	aStats            map[string]*accountStats
	lastSuccessAcc    string
	lastSuccessMod    string
	lastSuccessAt     time.Time
	totalRequests     int64
	totalFallbacks    int64
	totalFailures     int64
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
		enableOpencodeGo:  true,
		enableOpencodeZen: true,
		enableOpenRouter:  true,
		chatPool:          append([]ModelTarget(nil), defaultChatPool...),
		embedPool:         append([]ModelTarget(nil), defaultEmbeddingPool...),
		clientsByProxy:    map[string]*http.Client{},
		cooldowns:         map[string]cooldownEntry{},
		mStats:            map[string]*modelStats{},
		aStats:            map[string]*accountStats{},
	}
	if envModels := strings.TrimSpace(os.Getenv("OPENCODE_ROUTER_MODELS")); envModels != "" {
		if parsed := parseModelSpecList(envModels); len(parsed) > 0 {
			r.chatPool = parsed
		}
	}
	r.reloadIfStale(true)
	return r
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func parseModelSpecList(raw string) []ModelTarget {
	var out []ModelTarget
	seen := map[string]bool{}
	for _, item := range strings.Split(raw, ",") {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		ep := "go"
		model := s
		if idx := strings.IndexByte(s, ':'); idx > 0 {
			p := strings.ToLower(strings.TrimSpace(s[:idx]))
			m := strings.TrimSpace(s[idx+1:])
			if (p == "go" || p == "zen" || p == "openrouter" || p == "or") && m != "" {
				if p == "or" {
					p = "openrouter"
				}
				ep = p
				model = m
			}
		}
		mt := ModelTarget{Endpoint: ep, Model: model}
		if !seen[mt.Key()] {
			seen[mt.Key()] = true
			out = append(out, mt)
		}
	}
	return out
}

type diskOpenRouterKey struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	APIKey  string `json:"api_key"`
	ProxyID string `json:"proxy_id"`
	Enabled bool   `json:"enabled"`
}

type diskOpenRouterConfig struct {
	Keys            []diskOpenRouterKey `json:"keys"`
	OverrideKeys    []diskOpenRouterKey `json:"override_keys"`
	OverrideEnabled bool                `json:"override_enabled"`
}

func maskKey(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) <= 8 {
		return "••••"
	}
	pref := s[:6]
	if strings.HasPrefix(s, "sk-or-v1-") && len(s) > 13 {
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

func (r *Router) reloadIfStale(force bool) {
	r.mu.RLock()
	stale := force || time.Since(r.lastReload) > 5*time.Second
	r.mu.RUnlock()
	if !stale {
		return
	}

	regPath := filepath.Join(r.configDir, "accounts.json")
	var accs []OpencodeAccount
	proxyByID := map[string]struct {
		url  string
		host string
	}{}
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
				proxyByID[pr.ID] = struct {
					url  string
					host string
				}{url: u, host: host}
			}
			for _, a := range reg.Accounts {
				if strings.ToLower(strings.TrimSpace(a.Harness)) != "opencode" {
					continue
				}
				vaultAuth := filepath.Join(r.dataDir, "vaults", a.ID, ".local", "share", "opencode", "auth.json")
				goKey, zenKey := extractOpencodeKeys(vaultAuth)
				if goKey == "" && zenKey == "" {
					continue
				}
				px := proxyByID[a.ProxyID]
				accs = append(accs, OpencodeAccount{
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
	sort.Slice(accs, func(i, j int) bool {
		if accs[i].AllowHerdr != accs[j].AllowHerdr {
			return accs[i].AllowHerdr
		}
		return accs[i].Number < accs[j].Number
	})

	// Load the shared OpenRouter keys or the Hindsight-only override set.
	var orAccs []OpenRouterAccount
	orSource := "shared"
	orPath := filepath.Join(r.configDir, "openrouter.json")
	if raw, err := os.ReadFile(orPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var orCfg diskOpenRouterConfig
		if json.Unmarshal(raw, &orCfg) == nil {
			keys := orCfg.Keys
			if orCfg.OverrideEnabled {
				keys = orCfg.OverrideKeys
				orSource = "override"
			}
			for _, k := range keys {
				apiKey := strings.TrimSpace(k.APIKey)
				if apiKey == "" || !k.Enabled {
					continue
				}
				px := proxyByID[k.ProxyID]
				lbl := strings.TrimSpace(k.Label)
				if lbl == "" {
					lbl = strings.ToUpper(k.ID)
				}
				orAccs = append(orAccs, OpenRouterAccount{
					ID:        k.ID,
					Label:     lbl,
					APIKey:    apiKey,
					KeyMasked: maskKey(apiKey),
					ProxyID:   k.ProxyID,
					ProxyHost: px.host,
					ProxyURL:  px.url,
					Enabled:   true,
				})
			}
		} else {
			orSource = "error"
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		orSource = "error"
	}
	if envOR := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); envOR != "" && len(orAccs) == 0 && orSource == "shared" {
		orSource = "env"
		orAccs = append(orAccs, OpenRouterAccount{
			ID:        "or-env",
			Label:     "OpenRouter (env)",
			APIKey:    envOR,
			KeyMasked: maskKey(envOR),
			Enabled:   true,
		})
	}

	// Optional config override file: ~/.config/herdr-pool/opencode-router.json
	var customChat []ModelTarget
	var customEmbed []ModelTarget
	enGo := true
	enZen := true
	enOR := true
	cfgPath := filepath.Join(r.configDir, "opencode-router.json")
	if raw, err := os.ReadFile(cfgPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var cfg routerConfigFile
		if json.Unmarshal(raw, &cfg) == nil {
			if cfg.EnableOpencodeGo != nil {
				enGo = *cfg.EnableOpencodeGo
			}
			if cfg.EnableOpencodeZen != nil {
				enZen = *cfg.EnableOpencodeZen
			}
			if cfg.EnableOpenRouter != nil {
				enOR = *cfg.EnableOpenRouter
			}
			if len(cfg.ChatModels) > 0 {
				customChat = parseModelSpecList(strings.Join(cfg.ChatModels, ","))
			}
			if len(cfg.EmbeddingModels) > 0 {
				customEmbed = parseModelSpecList(strings.Join(cfg.EmbeddingModels, ","))
			}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.accounts = accs
	r.orAccounts = orAccs
	r.openRouterSource = orSource
	r.enableOpencodeGo = enGo
	r.enableOpencodeZen = enZen
	r.enableOpenRouter = enOR
	r.lastReload = time.Now()
	if len(customChat) > 0 {
		r.chatPool = customChat
	} else if envModels := strings.TrimSpace(os.Getenv("OPENCODE_ROUTER_MODELS")); envModels != "" {
		if parsed := parseModelSpecList(envModels); len(parsed) > 0 {
			r.chatPool = parsed
		}
	} else if len(r.chatPool) == 0 {
		r.chatPool = append([]ModelTarget(nil), defaultChatPool...)
	}
	if len(customEmbed) > 0 {
		r.embedPool = customEmbed
	}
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
	if len(msg) > 180 {
		msg = msg[:177] + "..."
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
			return true, 15 * time.Minute, "model_rejected", "400 " + msg
		}
		// Genuine client bad request (malformed prompt/schema): do NOT blame the model
		return false, 0, "bad_request", msg
	default:
		return true, 30 * time.Second, "http_error", fmt.Sprintf("HTTP %d: %s", status, msg)
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (r *Router) baseURLFor(endpoint string) string {
	switch endpoint {
	case "go":
		return r.goBaseURL
	case "openrouter":
		return r.openRouterBaseURL
	default:
		return r.zenBaseURL
	}
}

func (r *Router) credentialsForEndpoint(endpoint string) []providerCredential {
	r.mu.Lock()
	defer r.mu.Unlock()
	if endpoint == "openrouter" {
		if !r.enableOpenRouter || len(r.orAccounts) == 0 {
			return nil
		}
		out := make([]providerCredential, 0, len(r.orAccounts))
		offset := int(r.orRR % uint64(len(r.orAccounts)))
		r.orRR++
		for i := range r.orAccounts {
			a := r.orAccounts[(offset+i)%len(r.orAccounts)]
			if a.APIKey == "" {
				continue
			}
			out = append(out, providerCredential{
				AccountID: a.ID,
				Provider:  "openrouter",
				APIKey:    a.APIKey,
				ProxyURL:  a.ProxyURL,
			})
		}
		return out
	}
	if endpoint == "zen" && !r.enableOpencodeZen {
		return nil
	}
	if endpoint == "go" && !r.enableOpencodeGo {
		return nil
	}
	if len(r.accounts) == 0 {
		return nil
	}
	out := make([]providerCredential, 0, len(r.accounts))
	offset := int(r.accRR % uint64(len(r.accounts)))
	r.accRR++
	for i := range r.accounts {
		a := r.accounts[(offset+i)%len(r.accounts)]
		key := a.KeyFor(endpoint)
		if key == "" {
			continue
		}
		out = append(out, providerCredential{
			AccountID: a.ID,
			Provider:  "opencode",
			APIKey:    key,
			ProxyURL:  a.ProxyURL,
		})
	}
	return out
}

func (r *Router) executeFailover(
	ctx context.Context,
	apiPath string,
	reqBody map[string]any,
	pool []ModelTarget,
	incomingHeaders http.Header,
	perAttemptTimeout time.Duration,
) (resp *http.Response, usedAccountID string, usedModel ModelTarget, attempts []attemptTrace, finalErr error) {
	if perAttemptTimeout <= 0 {
		perAttemptTimeout = r.reqTimeout
	}
	r.reloadIfStale(false)
	r.mu.RLock()
	hasAny := ((r.enableOpencodeGo || r.enableOpencodeZen) && len(r.accounts) > 0) || (r.enableOpenRouter && len(r.orAccounts) > 0)
	r.mu.RUnlock()
	if !hasAny {
		return nil, "", ModelTarget{}, nil, errors.New("no enabled OpenCode Go/Zen or OpenRouter LLM sources configured")
	}
	if len(pool) == 0 {
		return nil, "", ModelTarget{}, nil, errors.New("model pool is empty")
	}

	r.mu.Lock()
	r.totalRequests++
	r.mu.Unlock()

	sessionID := "ses_" + randomHex(12)
	// Keep one OpenRouter key set for the whole request, even if a config reload
	// switches between shared and override mode while it is in flight.
	orCreds := r.credentialsForEndpoint("openrouter")

	// Two passes: Pass 0 skips cooled-down pairs; Pass 1 (last resort) tries cooled-down pairs if EVERYTHING is in cooldown.
	for pass := 0; pass < 2; pass++ {
		triedAnyInPass := false
		for _, target := range pool {
			creds := orCreds
			if target.Endpoint != "openrouter" {
				creds = r.credentialsForEndpoint(target.Endpoint)
			}
			for _, cred := range creds {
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
				encoded, err := json.Marshal(bodyClone)
				if err != nil {
					return nil, cred.AccountID, target, attempts, err
				}

				upstreamURL := r.baseURLFor(target.Endpoint) + apiPath
				attemptCtx, attemptCancel := context.WithTimeout(ctx, perAttemptTimeout)
				upReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, upstreamURL, bytes.NewReader(encoded))
				if err != nil {
					attemptCancel()
					return nil, cred.AccountID, target, attempts, err
				}
				upReq.Header.Set("Content-Type", "application/json")
				upReq.Header.Set("Authorization", "Bearer "+cred.APIKey)
				if cred.Provider == "openrouter" {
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
					errText := callErr.Error()
					if errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
						errText = fmt.Sprintf("upstream timeout after %s", perAttemptTimeout)
					}
					if len(errText) > 160 {
						errText = errText[:157] + "..."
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
				if cred.Provider == "openrouter" {
					errBody = bytes.ReplaceAll(errBody, []byte(cred.APIKey), []byte("[redacted]"))
				}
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
	return nil, "", ModelTarget{}, attempts, errors.New("all configured accounts and free fallback models failed or are in cooldown")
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

	r.reloadIfStale(false)
	r.mu.RLock()
	var pool []ModelTarget
	if isEmbed {
		pool = append([]ModelTarget(nil), r.embedPool...)
	} else {
		pool = append([]ModelTarget(nil), r.chatPool...)
	}
	r.mu.RUnlock()

	upResp, usedAccID, usedModel, attempts, err := r.executeFailover(req.Context(), apiPath, payload, pool, req.Header, 60*time.Second)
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
	r.reloadIfStale(false)
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := time.Now().Unix()
	data := []map[string]any{
		{"id": "opencode-free-pool", "object": "model", "created": now, "owned_by": "herdr-opencode-router"},
	}
	for _, m := range r.chatPool {
		data = append(data, map[string]any{"id": m.Key(), "object": "model", "created": now, "owned_by": "opencode-" + m.Endpoint})
	}
	for _, m := range r.embedPool {
		data = append(data, map[string]any{"id": m.Key(), "object": "model", "created": now, "owned_by": "opencode-" + m.Endpoint})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (r *Router) buildStatus() map[string]any {
	r.reloadIfStale(false)
	r.mu.RLock()
	defer r.mu.RUnlock()

	now := time.Now()
	accList := make([]map[string]any, 0, len(r.accounts))
	for _, a := range r.accounts {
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

	orList := make([]map[string]any, 0, len(r.orAccounts))
	for _, a := range r.orAccounts {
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

	buildPoolView := func(pool []ModelTarget) []map[string]any {
		out := make([]map[string]any, 0, len(pool))
		for idx, m := range pool {
			st := r.mStats[m.Key()]
			item := map[string]any{
				"rank":     idx + 1,
				"tier":     m.Tier,
				"key":      m.Key(),
				"endpoint": m.Endpoint,
				"model":    m.Model,
				"label":    m.Label,
				"active":   r.lastSuccessMod == m.Key(),
			}
			// Aggregate cooldowns across accounts matching this model's provider
			var accIDs []string
			if m.Endpoint == "openrouter" {
				for _, a := range r.orAccounts {
					accIDs = append(accIDs, a.ID)
				}
			} else {
				for _, a := range r.accounts {
					accIDs = append(accIDs, a.ID)
				}
			}
			coolingCount := 0
			var minRemaining int64
			var lastCoolReason string
			for _, aid := range accIDs {
				if ce, ok := r.cooldowns[cooldownKey(aid, m)]; ok && now.Before(ce.Until) {
					coolingCount++
					rem := int64(time.Until(ce.Until).Seconds()) + 1
					if minRemaining == 0 || rem < minRemaining {
						minRemaining = rem
					}
					lastCoolReason = ce.Reason
				}
			}
			if m.Endpoint == "openrouter" && !r.enableOpenRouter {
				item["status"] = "disabled"
			} else if m.Endpoint == "go" && !r.enableOpencodeGo {
				item["status"] = "disabled"
			} else if m.Endpoint == "zen" && !r.enableOpencodeZen {
				item["status"] = "disabled"
			} else if len(accIDs) == 0 {
				if m.Endpoint == "openrouter" {
					item["status"] = "no_key"
				} else {
					item["status"] = "no_accounts"
				}
			} else if coolingCount >= len(accIDs) {
				item["status"] = "cooldown"
				item["cooldown_sec"] = minRemaining
				item["cooldown_reason"] = lastCoolReason
			} else if coolingCount > 0 {
				item["status"] = "degraded"
				item["cooldown_sec"] = minRemaining
				item["cooldown_reason"] = lastCoolReason
			} else {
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
		"enable_opencode_go":  r.enableOpencodeGo,
		"enable_opencode_zen": r.enableOpencodeZen,
		"enable_openrouter":   r.enableOpenRouter,
		"total_requests":      r.totalRequests,
		"total_fallbacks":     r.totalFallbacks,
		"total_failures":      r.totalFailures,
		"last_account":        r.lastSuccessAcc,
		"last_model":          r.lastSuccessMod,
		"accounts":            accList,
		"openrouter_accounts": orList,
		"openrouter_source":   r.openRouterSource,
		"chat_pool":           buildPoolView(r.chatPool),
		"embedding_pool":      buildPoolView(r.embedPool),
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
	r.reloadIfStale(true)
	r.mu.RLock()
	pool := append([]ModelTarget(nil), r.chatPool...)
	r.mu.RUnlock()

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

	upResp, usedAccID, usedModel, attempts, err := r.executeFailover(ctx, "/chat/completions", payload, pool, http.Header{}, 12*time.Second)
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
		r.reloadIfStale(false)
		r.mu.RLock()
		accCount := len(r.accounts)
		r.mu.RUnlock()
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
		r.reloadIfStale(true)
		writeJSON(w, http.StatusOK, map[string]any{"cleared": cleared, "status": r.buildStatus()})
	})
	mux.HandleFunc("/admin/reload", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		r.reloadIfStale(true)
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
