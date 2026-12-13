package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultCodexUsageURL  = "https://chatgpt.com/backend-api/wham/usage"
	defaultCodexModelsURL = "https://chatgpt.com/backend-api/codex/models?client_version=0.174.0"
	defaultCodexUserAgent = "codex_cli_rs/0.174.0"
)

type codexRPCMsg struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type codexLoginStartResp struct {
	Type    string `json:"type"`
	LoginID string `json:"loginId"`
	AuthURL string `json:"authUrl"`
}

type codexLoginCompletedParams struct {
	LoginID *string `json:"loginId"`
	Success bool    `json:"success"`
	Error   *string `json:"error"`
}

// Direct ChatGPT /backend-api/wham/usage response schema.
type whamRateLimitWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds *int64  `json:"limit_window_seconds"`
	ResetAfterSeconds  *int64  `json:"reset_after_seconds"`
	ResetAt            *int64  `json:"reset_at"`
}

type whamRateLimitDetails struct {
	Allowed         bool                 `json:"allowed"`
	LimitReached    bool                 `json:"limit_reached"`
	PrimaryWindow   *whamRateLimitWindow `json:"primary_window"`
	SecondaryWindow *whamRateLimitWindow `json:"secondary_window"`
}

type whamAdditionalRateLimit struct {
	LimitName      string                `json:"limit_name"`
	MeteredFeature string                `json:"metered_feature"`
	RateLimit      *whamRateLimitDetails `json:"rate_limit"`
}

type whamUsageResp struct {
	UserID               string                    `json:"user_id"`
	AccountID            string                    `json:"account_id"`
	Email                string                    `json:"email"`
	PlanType             string                    `json:"plan_type"`
	RateLimit            *whamRateLimitDetails     `json:"rate_limit"`
	CodeReviewRateLimit  *whamRateLimitDetails     `json:"code_review_rate_limit"`
	AdditionalRateLimits []whamAdditionalRateLimit `json:"additional_rate_limits"`
}

type codexAuthFile struct {
	AuthMode     string `json:"auth_mode"`
	OpenAIAPIKey string `json:"OPENAI_API_KEY"`
	Email        string `json:"email"`
	LastRefresh  string `json:"last_refresh"`
	Tokens       *struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		AccountID    string `json:"account_id"`
	} `json:"tokens"`
}

type codexRPCClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	cancel context.CancelFunc

	writeMu sync.Mutex
	nextID  int64

	pendingMu sync.Mutex
	pending   map[int64]chan codexRPCMsg
	notifs    chan codexRPCMsg
	done      chan struct{}
	closed    bool
}

func startCodexAppServer(parent context.Context, binPath string, home string, proxyURL string) (*codexRPCClient, error) {
	ctx, cancel := context.WithCancel(parent)
	codexHome := filepath.Join(home, ".codex")
	_ = os.MkdirAll(codexHome, 0o700)

	cmd := exec.CommandContext(ctx, binPath,
		"app-server",
		"--listen", "stdio://",
		"-c", `cli_auth_credentials_store="file"`,
	)
	cmd.Dir = home
	cmd.Env = slotEnv(home, proxyURL, "CODEX_HOME="+codexHome)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("codex stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("codex stdout pipe: %w", err)
	}
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start codex app-server: %w", err)
	}

	c := &codexRPCClient{
		cmd:     cmd,
		stdin:   stdin,
		cancel:  cancel,
		pending: make(map[int64]chan codexRPCMsg),
		notifs:  make(chan codexRPCMsg, 32),
		done:    make(chan struct{}),
	}

	go func() {
		defer close(c.done)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var msg codexRPCMsg
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				continue
			}
			if msg.ID != nil {
				c.pendingMu.Lock()
				ch := c.pending[*msg.ID]
				delete(c.pending, *msg.ID)
				c.pendingMu.Unlock()
				if ch != nil {
					ch <- msg
					close(ch)
				}
			} else if msg.Method != "" {
				select {
				case c.notifs <- msg:
				default:
				}
			}
		}
	}()

	initCtx, initCancel := context.WithTimeout(parent, 10*time.Second)
	defer initCancel()
	if _, err := c.call(initCtx, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name":    "usage-streamer",
			"version": "2.0.0",
		},
	}); err != nil {
		c.close()
		return nil, fmt.Errorf("codex initialize: %w", err)
	}
	_ = c.notify("initialized", map[string]any{})
	return c, nil
}

func (c *codexRPCClient) notify(method string, params any) error {
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

func (c *codexRPCClient) call(ctx context.Context, method string, params any) (codexRPCMsg, error) {
	c.writeMu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan codexRPCMsg, 1)
	c.pendingMu.Lock()
	c.pending[id] = ch
	c.pendingMu.Unlock()

	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		c.writeMu.Unlock()
		return codexRPCMsg{}, err
	}
	_, err = c.stdin.Write(append(b, '\n'))
	c.writeMu.Unlock()
	if err != nil {
		return codexRPCMsg{}, err
	}

	select {
	case msg, ok := <-ch:
		if !ok {
			return codexRPCMsg{}, errors.New("codex app-server closed connection")
		}
		return msg, nil
	case <-c.done:
		return codexRPCMsg{}, errors.New("codex app-server exited")
	case <-ctx.Done():
		return codexRPCMsg{}, ctx.Err()
	}
}

func (c *codexRPCClient) close() {
	c.pendingMu.Lock()
	if c.closed {
		c.pendingMu.Unlock()
		return
	}
	c.closed = true
	c.pendingMu.Unlock()

	if c.stdin != nil {
		_ = c.stdin.Close()
	}
	if c.cancel != nil {
		c.cancel()
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Signal(syscall.SIGTERM)
		waitDone := make(chan struct{})
		go func() {
			_ = c.cmd.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-time.After(1500 * time.Millisecond):
			_ = c.cmd.Process.Kill()
			<-waitDone
		}
	}
}

type codexAuthSession struct {
	client       *codexRPCClient
	loginID      string
	authURL      string
	callbackPort string
	cancel       context.CancelFunc
}

type CodexDriver struct {
	slot        SlotConfig
	binPath     string
	usageURL    string
	modelsURL   string
	userAgent   string
	execTimeout time.Duration

	transport  *http.Transport
	httpClient *http.Client

	authMu  sync.Mutex
	session *codexAuthSession
}

func NewCodexDriver(slot SlotConfig, execTimeout time.Duration) *CodexDriver {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	proxyFn := http.ProxyFromEnvironment
	if rawProxy := strings.TrimSpace(slot.ProxyURL); rawProxy != "" {
		if parsed, err := url.Parse(rawProxy); err == nil && parsed.Host != "" {
			if strings.EqualFold(parsed.Scheme, "socks5h") {
				parsed.Scheme = "socks5"
			}
			proxyFn = http.ProxyURL(parsed)
		}
	}
	transport := &http.Transport{
		Proxy: proxyFn,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			// Prefer IPv4 inside rootless podman containers where IPv6 routes often fail.
			if network == "tcp" {
				conn, err := dialer.DialContext(ctx, "tcp4", addr)
				if err == nil {
					return conn, nil
				}
			}
			return dialer.DialContext(ctx, network, addr)
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   2,
	}
	return &CodexDriver{
		slot:        slot,
		binPath:     envOr("CODEX_PATH", "/usr/local/bin/codex"),
		usageURL:    envOr("CODEX_USAGE_URL", defaultCodexUsageURL),
		modelsURL:   envOr("CODEX_MODELS_URL", defaultCodexModelsURL),
		userAgent:   envOr("CODEX_USER_AGENT", defaultCodexUserAgent),
		execTimeout: execTimeout,
		transport:   transport,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   25 * time.Second,
		},
	}
}

func (d *CodexDriver) ProviderName() string {
	return "openai-codex"
}

func (d *CodexDriver) authFilePath() string {
	return filepath.Join(d.slot.Home, ".codex", "auth.json")
}

func (d *CodexDriver) authFileExists() bool {
	info, err := os.Stat(d.authFilePath())
	return err == nil && info.Size() > 2
}

func decodeJWTPayload(tok string) map[string]any {
	parts := strings.Split(strings.TrimSpace(tok), ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return nil
	}
	return claims
}

func jwtExpiry(tok string) (time.Time, bool) {
	claims := decodeJWTPayload(tok)
	if claims == nil {
		return time.Time{}, false
	}
	raw, ok := claims["exp"]
	if !ok {
		return time.Time{}, false
	}
	switch v := raw.(type) {
	case float64:
		if v > 0 {
			return time.Unix(int64(v), 0), true
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 {
			return time.Unix(n, 0), true
		}
	}
	return time.Time{}, false
}

func emailFromAuthFile(af *codexAuthFile) string {
	if af == nil {
		return ""
	}
	if e := strings.TrimSpace(af.Email); e != "" {
		return e
	}
	if af.Tokens == nil {
		return ""
	}
	if af.Tokens.IDToken != "" {
		if claims := decodeJWTPayload(af.Tokens.IDToken); claims != nil {
			if e, ok := claims["email"].(string); ok && strings.TrimSpace(e) != "" {
				return strings.TrimSpace(e)
			}
		}
	}
	if af.Tokens.AccessToken != "" {
		if claims := decodeJWTPayload(af.Tokens.AccessToken); claims != nil {
			if prof, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
				if e, ok := prof["email"].(string); ok && strings.TrimSpace(e) != "" {
					return strings.TrimSpace(e)
				}
			}
		}
	}
	return ""
}

func (d *CodexDriver) readAuthFile() (*codexAuthFile, error) {
	raw, err := os.ReadFile(d.authFilePath())
	if err != nil {
		return nil, err
	}
	var af codexAuthFile
	if err := json.Unmarshal(raw, &af); err != nil {
		return nil, err
	}
	return &af, nil
}

// refreshTokenViaCodex uses the official codex binary once to refresh and persist auth.json
// when the access token is expired or rejected with 401.
func (d *CodexDriver) refreshTokenViaCodex(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()

	client, err := startCodexAppServer(ctx, d.binPath, d.slot.Home, d.slot.ProxyURL)
	if err != nil {
		return err
	}
	defer client.close()

	msg, err := client.call(ctx, "account/read", map[string]any{
		"refreshToken": true,
	})
	if err != nil {
		return err
	}
	if msg.Error != nil {
		return errors.New(msg.Error.Message)
	}
	return nil
}

func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if ts, err := http.ParseTime(val); err == nil {
		if d := time.Until(ts); d > 0 {
			return d
		}
	}
	return 0
}

func (d *CodexDriver) fetchWhamUsage(ctx context.Context, accessToken, accountID string) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.usageURL, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if accountID != "" {
		req.Header.Set("ChatGPT-Account-Id", accountID)
	}
	req.Header.Set("User-Agent", d.userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		// Drop pooled sockets on transport failure (e.g. VPN blip / EOF) so retries open a fresh socket.
		d.transport.CloseIdleConnections()
		return 0, nil, nil, err
	}
	defer resp.Body.Close()

	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rerr != nil {
		d.transport.CloseIdleConnections()
		return resp.StatusCode, resp.Header, nil, rerr
	}
	return resp.StatusCode, resp.Header, body, nil
}

func (d *CodexDriver) FetchUsage(parent context.Context) UsageSnapshot {
	now := time.Now().UTC().Format(time.RFC3339)

	if !d.authFileExists() {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "unauthenticated",
			Error:       "not signed in",
			UpdatedAt:   now,
		}
	}

	af, err := d.readAuthFile()
	if err != nil {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "error",
			Error:       truncate("invalid auth.json: "+err.Error(), 200),
			UpdatedAt:   now,
		}
	}

	email := emailFromAuthFile(af)
	if af.Tokens == nil || (strings.TrimSpace(af.Tokens.AccessToken) == "" && strings.TrimSpace(af.Tokens.RefreshToken) == "") {
		if strings.TrimSpace(af.OpenAIAPIKey) != "" {
			return UsageSnapshot{
				AccountID:   d.slot.ID,
				AccountName: d.slot.Label,
				Harness:     d.slot.Harness,
				Provider:    d.ProviderName(),
				Email:       email,
				Status:      "error",
				Error:       "API key mode has no ChatGPT usage limits",
				UpdatedAt:   now,
			}
		}
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "unauthenticated",
			Error:       "not signed in",
			UpdatedAt:   now,
		}
	}

	ctx, cancel := context.WithTimeout(parent, d.execTimeout)
	defer cancel()

	accessToken := strings.TrimSpace(af.Tokens.AccessToken)
	refreshToken := strings.TrimSpace(af.Tokens.RefreshToken)
	accountID := strings.TrimSpace(af.Tokens.AccountID)
	refreshed := false

	// Proactively refresh if access_token is missing or expiring within 2 minutes.
	needRefresh := accessToken == ""
	if !needRefresh {
		if exp, ok := jwtExpiry(accessToken); ok && time.Until(exp) < 2*time.Minute {
			needRefresh = true
		}
	}
	if needRefresh && refreshToken != "" {
		if rerr := d.refreshTokenViaCodex(ctx); rerr == nil {
			refreshed = true
			if af2, aerr := d.readAuthFile(); aerr == nil && af2.Tokens != nil {
				af = af2
				accessToken = strings.TrimSpace(af.Tokens.AccessToken)
				accountID = strings.TrimSpace(af.Tokens.AccountID)
				if e := emailFromAuthFile(af); e != "" {
					email = e
				}
			}
		}
	}

	if accessToken == "" {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "unauthenticated",
			Error:       "missing access token — sign in again",
			UpdatedAt:   now,
		}
	}

	statusCode, hdrs, body, err := d.fetchWhamUsage(ctx, accessToken, accountID)
	if err == nil && statusCode == http.StatusUnauthorized && !refreshed && refreshToken != "" {
		if rerr := d.refreshTokenViaCodex(ctx); rerr == nil {
			refreshed = true
			if af2, aerr := d.readAuthFile(); aerr == nil && af2.Tokens != nil {
				af = af2
				accessToken = strings.TrimSpace(af.Tokens.AccessToken)
				accountID = strings.TrimSpace(af.Tokens.AccountID)
				if e := emailFromAuthFile(af); e != "" {
					email = e
				}
				if accessToken != "" {
					statusCode, hdrs, body, err = d.fetchWhamUsage(ctx, accessToken, accountID)
				}
			}
		}
	}

	if err != nil {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "error",
			Error:       truncate("wham/usage request failed: "+err.Error(), 400),
			UpdatedAt:   now,
		}
	}

	switch {
	case statusCode == http.StatusUnauthorized:
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "unauthenticated",
			Error:       "ChatGPT session expired (HTTP 401) — sign in again",
			UpdatedAt:   now,
		}
	case statusCode == http.StatusTooManyRequests:
		ra := parseRetryAfter(hdrs.Get("Retry-After"))
		if ra < 2*time.Minute {
			ra = 2 * time.Minute
		}
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "error",
			Error:       fmt.Sprintf("HTTP 429 Too Many Requests (retry after %s)", ra.Round(time.Second)),
			RetryAfter:  ra,
			UpdatedAt:   now,
		}
	case statusCode != http.StatusOK:
		snippet := strings.TrimSpace(firstLine(string(body)))
		errMsg := fmt.Sprintf("HTTP %d from wham/usage", statusCode)
		if snippet != "" && !strings.HasPrefix(strings.ToLower(snippet), "<!doctype") && !strings.HasPrefix(strings.ToLower(snippet), "<html") {
			errMsg += ": " + snippet
		}
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "error",
			Error:       truncate(errMsg, 400),
			UpdatedAt:   now,
		}
	}

	var parsed whamUsageResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "error",
			Error:       "invalid usage JSON from wham/usage",
			UpdatedAt:   now,
		}
	}

	if e := strings.TrimSpace(parsed.Email); e != "" {
		email = e
	}
	plan := strings.TrimSpace(parsed.PlanType)
	gl, groups := extractWhamLimits(parsed)

	return UsageSnapshot{
		AccountID:   d.slot.ID,
		AccountName: d.slot.Label,
		Harness:     d.slot.Harness,
		Provider:    d.ProviderName(),
		Email:       email,
		PlanType:    plan,
		Status:      "ok",
		UpdatedAt:   now,
		Limits: LimitsSummary{
			Primary: gl,
			Codex:   gl,
		},
		Groups: groups,
	}
}

// windowMetaFromSeconds maps OpenAI's limit_window_seconds to:
//   - shortCode: concise window id ("30m", "5h", "24h", "3d", "weekly", "14d", ...)
//   - displayName: human-readable popup label ("5-hour window", "Weekly window", "24-hour window", ...)
//   - slotKind: "short" (<= 24h) or "long" (> 24h / weekly)
func windowMetaFromSeconds(secs *int64, isSecondary bool) (string, string, string) {
	if secs == nil || *secs <= 0 {
		if isSecondary {
			return "weekly", "Weekly window", "long"
		}
		return "5h", "5-hour window", "short"
	}
	s := *secs
	switch {
	case s < 3600:
		mins := maxInt64(1, (s+30)/60)
		return fmt.Sprintf("%dm", mins), fmt.Sprintf("%d-minute window", mins), "short"
	case s < 86400:
		hrs := maxInt64(1, (s+1800)/3600)
		return fmt.Sprintf("%dh", hrs), fmt.Sprintf("%d-hour window", hrs), "short"
	case s >= 6*86400 && s <= 8*86400:
		return "weekly", "Weekly window", "long"
	default:
		days := maxInt64(1, (s+43200)/86400)
		if days == 1 {
			return "24h", "24-hour window", "short"
		}
		return fmt.Sprintf("%dd", days), fmt.Sprintf("%d-day window", days), "long"
	}
}

func whamWindowToBucket(prefix string, w *whamRateLimitWindow, isSecondary bool) (*LimitBucket, string) {
	if w == nil {
		return nil, ""
	}
	wk, wn, slotKind := windowMetaFromSeconds(w.LimitWindowSeconds, isSecondary)
	usedPct := w.UsedPercent
	if usedPct < 0 {
		usedPct = 0
	}
	if usedPct > 100 {
		usedPct = 100
	}
	remFrac := clamp01((100.0 - usedPct) / 100.0)
	remPct := int(math.Round(100.0 - usedPct))
	if remPct < 0 {
		remPct = 0
	}
	if remPct > 100 {
		remPct = 100
	}

	resetISO := ""
	if w.ResetAt != nil && *w.ResetAt > 0 {
		resetISO = time.Unix(*w.ResetAt, 0).UTC().Format(time.RFC3339)
	} else if w.ResetAfterSeconds != nil && *w.ResetAfterSeconds > 0 {
		resetISO = time.Now().Add(time.Duration(*w.ResetAfterSeconds) * time.Second).UTC().Format(time.RFC3339)
	}

	var winSecs int64
	if w.LimitWindowSeconds != nil && *w.LimitWindowSeconds > 0 {
		winSecs = *w.LimitWindowSeconds
	}

	return &LimitBucket{
		ID:                prefix + "_" + wk,
		Name:              wn,
		Window:            wk,
		WindowSeconds:     winSecs,
		RemainingFraction: remFrac,
		RemainingPercent:  remPct,
		ResetTime:         resetISO,
	}, slotKind
}

func assignBucketToGroupLimits(gl *GroupLimits, b *LimitBucket, slotKind string) {
	if b == nil {
		return
	}
	if b.Window == "monthly" || b.WindowSeconds >= 25*86400 {
		if gl.Monthly == nil {
			gl.Monthly = b
			return
		}
	}
	if slotKind == "long" {
		if gl.Weekly == nil {
			gl.Weekly = b
		} else if gl.Monthly == nil {
			gl.Monthly = b
		} else if gl.FiveHour == nil {
			gl.FiveHour = b
		}
		return
	}
	if gl.FiveHour == nil {
		gl.FiveHour = b
	} else if gl.Weekly == nil {
		gl.Weekly = b
	} else if gl.Monthly == nil {
		gl.Monthly = b
	}
}

func extractWhamLimits(resp whamUsageResp) (*GroupLimits, []UsageGroup) {
	gl := &GroupLimits{}
	var buckets []LimitBucket

	if resp.RateLimit != nil {
		if b, kind := whamWindowToBucket("codex", resp.RateLimit.PrimaryWindow, false); b != nil {
			assignBucketToGroupLimits(gl, b, kind)
			buckets = append(buckets, *b)
		}
		if b, kind := whamWindowToBucket("codex", resp.RateLimit.SecondaryWindow, true); b != nil {
			assignBucketToGroupLimits(gl, b, kind)
			buckets = append(buckets, *b)
		}
	}

	groups := []UsageGroup{{
		Name:    "Codex",
		Buckets: buckets,
	}}

	if resp.CodeReviewRateLimit != nil {
		var crBuckets []LimitBucket
		if b, _ := whamWindowToBucket("code_review", resp.CodeReviewRateLimit.PrimaryWindow, false); b != nil {
			crBuckets = append(crBuckets, *b)
		}
		if b, _ := whamWindowToBucket("code_review", resp.CodeReviewRateLimit.SecondaryWindow, true); b != nil {
			crBuckets = append(crBuckets, *b)
		}
		if len(crBuckets) > 0 {
			groups = append(groups, UsageGroup{
				Name:    "Code Review",
				Buckets: crBuckets,
			})
		}
	}

	for _, extra := range resp.AdditionalRateLimits {
		if extra.RateLimit == nil {
			continue
		}
		key := strings.TrimSpace(extra.MeteredFeature)
		if key == "" {
			key = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(extra.LimitName), " ", "_"))
		}
		if key == "" {
			key = "extra"
		}
		var eb []LimitBucket
		if b, _ := whamWindowToBucket(key, extra.RateLimit.PrimaryWindow, false); b != nil {
			eb = append(eb, *b)
		}
		if b, _ := whamWindowToBucket(key, extra.RateLimit.SecondaryWindow, true); b != nil {
			eb = append(eb, *b)
		}
		if len(eb) > 0 {
			name := strings.TrimSpace(extra.LimitName)
			if name == "" {
				name = key
			}
			groups = append(groups, UsageGroup{
				Name:    name,
				Buckets: eb,
			})
		}
	}

	return gl, groups
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func extractRedirectPort(authURL string) string {
	u, err := url.Parse(authURL)
	if err != nil {
		return "1455"
	}
	redir := u.Query().Get("redirect_uri")
	if redir == "" {
		return "1455"
	}
	ru, err := url.Parse(redir)
	if err != nil || ru.Port() == "" {
		return "1455"
	}
	return ru.Port()
}

func (d *CodexDriver) CancelAuth() {
	d.authMu.Lock()
	sess := d.session
	d.session = nil
	d.authMu.Unlock()
	if sess == nil {
		return
	}
	if sess.client != nil && sess.loginID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = sess.client.call(ctx, "account/login/cancel", map[string]any{"loginId": sess.loginID})
		cancel()
	}
	if sess.cancel != nil {
		sess.cancel()
	}
	if sess.client != nil {
		sess.client.close()
	}
}

func (d *CodexDriver) StartAuth(reqCtx context.Context) (AuthStartResult, error) {
	d.CancelAuth()
	_ = os.MkdirAll(d.slot.Home, 0o700)

	sessCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	client, err := startCodexAppServer(sessCtx, d.binPath, d.slot.Home, d.slot.ProxyURL)
	if err != nil {
		cancel()
		return AuthStartResult{}, err
	}

	callCtx, callCancel := context.WithTimeout(reqCtx, 15*time.Second)
	defer callCancel()

	msg, err := client.call(callCtx, "account/login/start", map[string]any{
		"type": "chatgpt",
	})
	if err != nil {
		cancel()
		client.close()
		return AuthStartResult{}, fmt.Errorf("codex login start: %w", err)
	}
	if msg.Error != nil {
		cancel()
		client.close()
		return AuthStartResult{}, fmt.Errorf("codex login start: %s", msg.Error.Message)
	}

	var parsed codexLoginStartResp
	if err := json.Unmarshal(msg.Result, &parsed); err != nil || parsed.AuthURL == "" {
		cancel()
		client.close()
		return AuthStartResult{}, errors.New("codex did not return an authUrl")
	}

	sess := &codexAuthSession{
		client:       client,
		loginID:      parsed.LoginID,
		authURL:      parsed.AuthURL,
		callbackPort: extractRedirectPort(parsed.AuthURL),
		cancel:       cancel,
	}

	d.authMu.Lock()
	d.session = sess
	d.authMu.Unlock()

	go func() {
		<-sessCtx.Done()
		d.authMu.Lock()
		if d.session == sess {
			d.session = nil
		}
		d.authMu.Unlock()
		client.close()
	}()

	return AuthStartResult{
		URL:       parsed.AuthURL,
		InputKind: "callback_url",
		Hint:      "After signing in, the browser redirects to localhost (which won't load). Copy that full callback URL and paste it here.",
	}, nil
}

func normalizeCallbackURL(raw string, expectedPort string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("callback URL is empty")
	}
	if strings.HasPrefix(raw, "/auth/callback") {
		raw = "http://127.0.0.1:" + expectedPort + raw
	} else if strings.HasPrefix(raw, "localhost:") || strings.HasPrefix(raw, "127.0.0.1:") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid callback URL: %w", err)
	}
	host := strings.ToLower(u.Hostname())
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return "", errors.New("expected a localhost/127.0.0.1 callback URL from the browser redirect")
	}
	if u.Query().Get("code") == "" && u.Query().Get("error") == "" {
		return "", errors.New("callback URL is missing the OAuth code parameter")
	}
	port := expectedPort
	if port == "" {
		port = u.Port()
	}
	if port == "" {
		port = "1455"
	}
	return fmt.Sprintf("http://127.0.0.1:%s%s", port, u.RequestURI()), nil
}

func (d *CodexDriver) SubmitAuth(reqCtx context.Context, callbackRaw string) (UsageSnapshot, error) {
	d.authMu.Lock()
	sess := d.session
	d.authMu.Unlock()
	if sess == nil {
		return UsageSnapshot{}, errors.New("no active Codex sign-in session; click Sign in first")
	}

	targetURL, err := normalizeCallbackURL(callbackRaw, sess.callbackPort)
	if err != nil {
		return UsageSnapshot{}, err
	}

	httpClient := &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return UsageSnapshot{}, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return UsageSnapshot{}, fmt.Errorf("replay callback to codex: %w", err)
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	// Wait for account/login/completed notification (or auth.json appearing)
	waitDeadline := time.NewTimer(20 * time.Second)
	defer waitDeadline.Stop()
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()

	completed := false
	for !completed {
		select {
		case notif := <-sess.client.notifs:
			if notif.Method == "account/login/completed" {
				var p codexLoginCompletedParams
				if json.Unmarshal(notif.Params, &p) == nil {
					if !p.Success {
						errMsg := "Codex login failed"
						if p.Error != nil && *p.Error != "" {
							errMsg = *p.Error
						}
						d.CancelAuth()
						return UsageSnapshot{}, errors.New(errMsg)
					}
					completed = true
				}
			}
		case <-ticker.C:
			if d.authFileExists() {
				completed = true
			}
		case <-waitDeadline.C:
			d.CancelAuth()
			return UsageSnapshot{}, fmt.Errorf("timed out waiting for Codex to finish sign-in (HTTP %d: %s)", resp.StatusCode, truncate(string(bodyBytes), 120))
		case <-reqCtx.Done():
			return UsageSnapshot{}, reqCtx.Err()
		}
	}

	// Give Codex a brief moment to flush auth.json, then close auth session & poll rate limits.
	time.Sleep(250 * time.Millisecond)
	d.CancelAuth()

	snap := d.FetchUsage(reqCtx)
	if snap.Status != "ok" {
		if d.authFileExists() {
			return snap, fmt.Errorf("signed in, but rate limit check returned %s: %s", snap.Status, snap.Error)
		}
		return snap, fmt.Errorf("sign-in did not persist auth: %s", snap.Error)
	}
	return snap, nil
}

func parseCodexHTTPModels(body []byte) ([]ModelInfo, error) {
	var parsed struct {
		Models []struct {
			Slug                     string `json:"slug"`
			ID                       string `json:"id"`
			DisplayName              string `json:"display_name"`
			Description              string `json:"description"`
			Visibility               string `json:"visibility"`
			ContextWindow            int64  `json:"context_window"`
			DefaultReasoningLevel    string `json:"default_reasoning_level"`
			SupportedReasoningLevels []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]ModelInfo, 0, len(parsed.Models))
	for _, m := range parsed.Models {
		if strings.EqualFold(strings.TrimSpace(m.Visibility), "hide") {
			continue
		}
		id := strings.TrimSpace(m.Slug)
		if id == "" {
			id = strings.TrimSpace(m.ID)
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(m.DisplayName)
		if name == "" {
			name = id
		}
		var levels []string
		seenLvl := map[string]bool{}
		for _, lv := range m.SupportedReasoningLevels {
			e := strings.ToLower(strings.TrimSpace(lv.Effort))
			if e != "" && !seenLvl[e] {
				seenLvl[e] = true
				levels = append(levels, e)
			}
		}
		out = append(out, ModelInfo{
			ID:               id,
			Name:             name,
			Description:      strings.TrimSpace(m.Description),
			ContextWindow:    m.ContextWindow,
			ReasoningDefault: strings.TrimSpace(m.DefaultReasoningLevel),
			ReasoningLevels:  levels,
		})
	}
	return out, nil
}

func (d *CodexDriver) fetchModelsViaAppServer(parent context.Context) ([]ModelInfo, error) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()

	client, err := startCodexAppServer(ctx, d.binPath, d.slot.Home, d.slot.ProxyURL)
	if err != nil {
		return nil, err
	}
	defer client.close()

	msg, err := client.call(ctx, "model/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	if msg.Error != nil {
		return nil, errors.New(msg.Error.Message)
	}
	var res struct {
		Data []struct {
			ID                        string `json:"id"`
			Model                     string `json:"model"`
			DisplayName               string `json:"displayName"`
			Description               string `json:"description"`
			Hidden                    bool   `json:"hidden"`
			DefaultReasoningEffort    string `json:"defaultReasoningEffort"`
			SupportedReasoningEfforts []struct {
				ReasoningEffort string `json:"reasoningEffort"`
				Effort          string `json:"effort"`
			} `json:"supportedReasoningEfforts"`
			IsDefault bool `json:"isDefault"`
		} `json:"data"`
	}
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]ModelInfo, 0, len(res.Data))
	for _, m := range res.Data {
		if m.Hidden {
			continue
		}
		id := strings.TrimSpace(m.ID)
		if id == "" {
			id = strings.TrimSpace(m.Model)
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(m.DisplayName)
		if name == "" {
			name = id
		}
		var levels []string
		seenLvl := map[string]bool{}
		for _, lv := range m.SupportedReasoningEfforts {
			e := strings.ToLower(strings.TrimSpace(lv.ReasoningEffort))
			if e == "" {
				e = strings.ToLower(strings.TrimSpace(lv.Effort))
			}
			if e != "" && !seenLvl[e] {
				seenLvl[e] = true
				levels = append(levels, e)
			}
		}
		out = append(out, ModelInfo{
			ID:               id,
			Name:             name,
			Description:      strings.TrimSpace(m.Description),
			ReasoningDefault: strings.TrimSpace(m.DefaultReasoningEffort),
			ReasoningLevels:  levels,
			IsDefault:        m.IsDefault,
		})
	}
	return out, nil
}

func (d *CodexDriver) FetchModels(parent context.Context) ([]ModelInfo, error) {
	if !d.authFileExists() {
		return nil, errors.New("not signed in")
	}
	af, err := d.readAuthFile()
	if err != nil || af == nil || af.Tokens == nil || strings.TrimSpace(af.Tokens.AccessToken) == "" {
		return nil, errors.New("missing access token")
	}
	accessToken := strings.TrimSpace(af.Tokens.AccessToken)
	accountID := strings.TrimSpace(af.Tokens.AccountID)

	req, err := http.NewRequestWithContext(parent, http.MethodGet, d.modelsURL, nil)
	if err == nil {
		req.Header.Set("Authorization", "Bearer "+accessToken)
		if accountID != "" {
			req.Header.Set("ChatGPT-Account-Id", accountID)
		}
		req.Header.Set("User-Agent", d.userAgent)
		req.Header.Set("Accept", "application/json")

		resp, rerr := d.httpClient.Do(req)
		if rerr == nil {
			body, berr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			_ = resp.Body.Close()
			if berr == nil && resp.StatusCode == http.StatusOK {
				if models, perr := parseCodexHTTPModels(body); perr == nil && len(models) > 0 {
					return models, nil
				}
			}
		} else {
			d.transport.CloseIdleConnections()
		}
	}

	// Fallback to official codex app-server model/list RPC
	models, ferr := d.fetchModelsViaAppServer(parent)
	if ferr != nil {
		return nil, ferr
	}
	if len(models) == 0 {
		return nil, errors.New("codex returned empty model list")
	}
	return models, nil
}
