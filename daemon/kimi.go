package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultKimiClientID      = "17e5f671-d194-4dfb-9706-5516cb48c098"
	defaultKimiDeviceAuthURL = "https://auth.kimi.com/api/oauth/device_authorization"
	defaultKimiTokenURL      = "https://auth.kimi.com/api/oauth/token"
	defaultKimiUsageURL      = "https://api.kimi.com/coding/v1/usages"
	defaultKimiModelsURL     = "https://api.kimi.com/coding/v1/models"
	defaultKimiMeURL         = "https://api.kimi.com/coding/v1/me"
)

type flexFloat64 float64

func (f *flexFloat64) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		unq, err := strconv.Unquote(s)
		if err != nil {
			return err
		}
		unq = strings.TrimSpace(unq)
		if unq == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseFloat(unq, 64)
		if err != nil {
			return err
		}
		*f = flexFloat64(v)
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	*f = flexFloat64(v)
	return nil
}

type kimiCredentialsFile struct {
	AccessToken  string  `json:"access_token,omitempty"`
	RefreshToken string  `json:"refresh_token,omitempty"`
	ExpiresAt    float64 `json:"expires_at,omitempty"`
	TokenType    string  `json:"token_type,omitempty"`
	Scope        string  `json:"scope,omitempty"`
	APIKey       string  `json:"api_key,omitempty"`
	Email        string  `json:"email,omitempty"`
}

type kimiQuotaDetail struct {
	Limit     flexFloat64 `json:"limit"`
	Used      flexFloat64 `json:"used"`
	Remaining flexFloat64 `json:"remaining"`
	HasRem    bool        `json:"-"`
	ResetTime string      `json:"resetTime"`
}

func (k *kimiQuotaDetail) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	type alias kimiQuotaDetail
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*k = kimiQuotaDetail(a)
	if v, ok := raw["remaining"]; ok && strings.TrimSpace(string(v)) != "null" {
		k.HasRem = true
	}
	return nil
}

type kimiLimitWindow struct {
	Duration int64  `json:"duration"`
	TimeUnit string `json:"timeUnit"`
}

type kimiLimitEntry struct {
	Window *kimiLimitWindow `json:"window"`
	Detail *kimiQuotaDetail `json:"detail"`
}

type kimiUsageResp struct {
	Usage  *kimiQuotaDetail `json:"usage"`
	Limits []kimiLimitEntry `json:"limits"`
	User   *struct {
		Email      string `json:"email"`
		Username   string `json:"username"`
		Membership *struct {
			Level string `json:"level"`
		} `json:"membership"`
	} `json:"user"`
}

type kimiDeviceSession struct {
	deviceCode string
	userCode   string
	verifyURL  string
	interval   time.Duration
	expiresAt  time.Time
}

type KimiDriver struct {
	slot          SlotConfig
	clientID      string
	deviceAuthURL string
	tokenURL      string
	usageURL      string
	modelsURL     string
	meURL         string
	execTimeout   time.Duration

	transport  *http.Transport
	httpClient *http.Client

	authMu      sync.Mutex
	authSession *kimiDeviceSession
}

func NewKimiDriver(slot SlotConfig, execTimeout time.Duration) *KimiDriver {
	transport, client := newSlotHTTPClient(slot.ProxyURL, 20*time.Second)
	return &KimiDriver{
		slot:          slot,
		clientID:      envOr("KIMI_CLIENT_ID", defaultKimiClientID),
		deviceAuthURL: envOr("KIMI_DEVICE_AUTH_URL", defaultKimiDeviceAuthURL),
		tokenURL:      envOr("KIMI_TOKEN_URL", defaultKimiTokenURL),
		usageURL:      envOr("KIMI_USAGE_URL", defaultKimiUsageURL),
		modelsURL:     envOr("KIMI_MODELS_URL", defaultKimiModelsURL),
		meURL:         envOr("KIMI_ME_URL", defaultKimiMeURL),
		execTimeout:   execTimeout,
		transport:     transport,
		httpClient:    client,
	}
}

func (d *KimiDriver) ProviderName() string {
	return "kimi-code"
}

func (d *KimiDriver) credsFilePath() string {
	primary := filepath.Join(d.slot.Home, ".kimi-code", "credentials", "kimi-code.json")
	if info, err := os.Stat(primary); err == nil && info.Size() > 2 {
		return primary
	}
	legacy := filepath.Join(d.slot.Home, ".kimi", "credentials", "kimi-code.json")
	if info, err := os.Stat(legacy); err == nil && info.Size() > 2 {
		return legacy
	}
	return primary
}

func (d *KimiDriver) primaryCredsPath() string {
	return filepath.Join(d.slot.Home, ".kimi-code", "credentials", "kimi-code.json")
}

func (d *KimiDriver) readCreds() (*kimiCredentialsFile, error) {
	raw, err := os.ReadFile(d.credsFilePath())
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, os.ErrNotExist
	}
	var c kimiCredentialsFile
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func (d *KimiDriver) saveCreds(c *kimiCredentialsFile) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(d.primaryCredsPath(), append(b, '\n'), 0o600)
}

func (d *KimiDriver) applyKimiHeaders(req *http.Request) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "kimi-code/1.0")
	req.Header.Set("X-Msh-Platform", "kimi_cli")
	req.Header.Set("X-Msh-Version", "1.0.0")
	req.Header.Set("X-Msh-Device-Id", d.slot.ID)
}

func (d *KimiDriver) refreshOAuthToken(ctx context.Context, creds *kimiCredentialsFile) (*kimiCredentialsFile, error) {
	if creds == nil || strings.TrimSpace(creds.RefreshToken) == "" {
		return nil, errors.New("no refresh token")
	}
	form := url.Values{
		"client_id":     {d.clientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {strings.TrimSpace(creds.RefreshToken)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	d.applyKimiHeaders(req)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		d.transport.CloseIdleConnections()
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token refresh HTTP %d: %s", resp.StatusCode, firstLine(string(body)))
	}
	var tok struct {
		AccessToken  string  `json:"access_token"`
		RefreshToken string  `json:"refresh_token"`
		ExpiresIn    float64 `json:"expires_in"`
		TokenType    string  `json:"token_type"`
		Scope        string  `json:"scope"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || strings.TrimSpace(tok.AccessToken) == "" {
		return nil, errors.New("invalid refresh token response")
	}
	updated := *creds
	updated.AccessToken = strings.TrimSpace(tok.AccessToken)
	if strings.TrimSpace(tok.RefreshToken) != "" {
		updated.RefreshToken = strings.TrimSpace(tok.RefreshToken)
	}
	if tok.ExpiresIn > 0 {
		updated.ExpiresAt = float64(time.Now().Unix()) + tok.ExpiresIn
	}
	if strings.TrimSpace(tok.TokenType) != "" {
		updated.TokenType = strings.TrimSpace(tok.TokenType)
	}
	if strings.TrimSpace(tok.Scope) != "" {
		updated.Scope = strings.TrimSpace(tok.Scope)
	}
	_ = d.saveCreds(&updated)
	return &updated, nil
}

func (d *KimiDriver) fetchUsageRaw(ctx context.Context, bearer string) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.usageURL, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	d.applyKimiHeaders(req)
	req.Header.Set("Authorization", "Bearer "+bearer)

	resp, err := d.httpClient.Do(req)
	if err != nil {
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

func kimiWindowSeconds(w *kimiLimitWindow) int64 {
	if w == nil || w.Duration <= 0 {
		return 0
	}
	switch strings.ToUpper(strings.TrimSpace(w.TimeUnit)) {
	case "TIME_UNIT_SECOND", "SECOND", "SECONDS":
		return w.Duration
	case "TIME_UNIT_MINUTE", "MINUTE", "MINUTES":
		return w.Duration * 60
	case "TIME_UNIT_HOUR", "HOUR", "HOURS":
		return w.Duration * 3600
	case "TIME_UNIT_DAY", "DAY", "DAYS":
		return w.Duration * 86400
	default:
		return w.Duration * 60
	}
}

func kimiDetailToBucket(id, name, win string, winSecs int64, det *kimiQuotaDetail) *LimitBucket {
	if det == nil {
		return nil
	}
	limit := float64(det.Limit)
	rem := float64(det.Remaining)
	if !det.HasRem && limit > 0 {
		rem = limit - float64(det.Used)
	}
	remFrac := 1.0
	if limit > 0 {
		remFrac = clamp01(rem / limit)
	}
	remPct := int(math.Round(remFrac * 100.0))
	if remPct < 0 {
		remPct = 0
	}
	if remPct > 100 {
		remPct = 100
	}
	desc := ""
	if limit > 0 {
		desc = fmt.Sprintf("%.0f / %.0f remaining", math.Max(0, rem), limit)
	}
	return &LimitBucket{
		ID:                id,
		Name:              name,
		Window:            win,
		WindowSeconds:     winSecs,
		RemainingFraction: remFrac,
		RemainingPercent:  remPct,
		ResetTime:         strings.TrimSpace(det.ResetTime),
		Description:       desc,
	}
}

func normalizeKimiMembershipLevel(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "level_")
	s = strings.TrimPrefix(s, "tier_")
	return s
}

func (d *KimiDriver) FetchUsage(parent context.Context) UsageSnapshot {
	now := time.Now().UTC().Format(time.RFC3339)
	creds, err := d.readCreds()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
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
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "error",
			Error:       truncate("invalid kimi-code.json: "+err.Error(), 200),
			UpdatedAt:   now,
		}
	}

	email := strings.TrimSpace(creds.Email)
	bearer := strings.TrimSpace(creds.AccessToken)
	isOAuth := bearer != "" || strings.TrimSpace(creds.RefreshToken) != ""
	if !isOAuth {
		bearer = strings.TrimSpace(creds.APIKey)
	}
	if bearer == "" && strings.TrimSpace(creds.RefreshToken) == "" {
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

	refreshed := false
	if isOAuth && strings.TrimSpace(creds.RefreshToken) != "" {
		needRefresh := bearer == ""
		if !needRefresh && creds.ExpiresAt > 0 {
			exp := time.Unix(int64(creds.ExpiresAt), 0)
			if time.Until(exp) < 2*time.Minute {
				needRefresh = true
			}
		}
		if needRefresh {
			if updated, rerr := d.refreshOAuthToken(ctx, creds); rerr == nil && updated != nil {
				creds = updated
				bearer = strings.TrimSpace(creds.AccessToken)
				refreshed = true
			}
		}
	}

	if bearer == "" {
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

	statusCode, hdrs, body, err := d.fetchUsageRaw(ctx, bearer)
	if err == nil && statusCode == http.StatusUnauthorized && isOAuth && !refreshed && strings.TrimSpace(creds.RefreshToken) != "" {
		if updated, rerr := d.refreshOAuthToken(ctx, creds); rerr == nil && updated != nil {
			creds = updated
			bearer = strings.TrimSpace(creds.AccessToken)
			refreshed = true
			statusCode, hdrs, body, err = d.fetchUsageRaw(ctx, bearer)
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
			Error:       truncate("kimi usages request failed: "+err.Error(), 400),
			UpdatedAt:   now,
		}
	}

	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "unauthenticated",
			Error:       fmt.Sprintf("Kimi Code session expired (HTTP %d) — sign in again", statusCode),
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
		errMsg := fmt.Sprintf("HTTP %d from kimi usages API", statusCode)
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

	var parsed kimiUsageResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       email,
			Status:      "error",
			Error:       "invalid JSON from kimi usages API",
			UpdatedAt:   now,
		}
	}

	plan := ""
	if parsed.User != nil {
		if e := strings.TrimSpace(parsed.User.Email); e != "" {
			email = e
		} else if u := strings.TrimSpace(parsed.User.Username); u != "" && email == "" {
			email = u
		}
		if parsed.User.Membership != nil {
			plan = normalizeKimiMembershipLevel(parsed.User.Membership.Level)
		}
	}

	var primary GroupLimits
	var buckets []LimitBucket

	for idx, entry := range parsed.Limits {
		if entry.Detail == nil {
			continue
		}
		secs := kimiWindowSeconds(entry.Window)
		var secPtr *int64
		if secs > 0 {
			s := secs
			secPtr = &s
		}
		wk, wn, slotKind := windowMetaFromSeconds(secPtr, false)
		b := kimiDetailToBucket(fmt.Sprintf("kimi_%s_%d", wk, idx), wn, wk, secs, entry.Detail)
		if b != nil {
			assignBucketToGroupLimits(&primary, b, slotKind)
			buckets = append(buckets, *b)
		}
	}

	if parsed.Usage != nil {
		b := kimiDetailToBucket("kimi_weekly", "Weekly / Plan quota", "weekly", 7*86400, parsed.Usage)
		if b != nil {
			if primary.Weekly == nil {
				primary.Weekly = b
			} else if primary.FiveHour == nil {
				primary.FiveHour = b
			}
			buckets = append(buckets, *b)
		}
	}

	if primary.FiveHour == nil && primary.Weekly == nil {
		b := LimitBucket{
			ID:                "kimi_active",
			Name:              "Kimi Code",
			Window:            "active",
			RemainingFraction: 1,
			RemainingPercent:  100,
		}
		primary.FiveHour = &b
		buckets = append(buckets, b)
	}

	gName := "Kimi Code"
	if plan != "" {
		gName = fmt.Sprintf("Kimi Code (%s)", strings.ToUpper(plan))
	}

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
			Primary: &primary,
		},
		Groups: []UsageGroup{
			{
				Name:    gName,
				Buckets: buckets,
			},
		},
	}
}

func (d *KimiDriver) StartAuth(parent context.Context) (AuthStartResult, error) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()

	form := url.Values{
		"client_id": {d.clientID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.deviceAuthURL, strings.NewReader(form.Encode()))
	if err != nil {
		return AuthStartResult{}, err
	}
	d.applyKimiHeaders(req)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		d.transport.CloseIdleConnections()
		return AuthStartResult{}, fmt.Errorf("kimi device auth request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return AuthStartResult{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return AuthStartResult{}, fmt.Errorf("kimi device auth HTTP %d: %s", resp.StatusCode, firstLine(string(body)))
	}

	var dev struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	if err := json.Unmarshal(body, &dev); err != nil || strings.TrimSpace(dev.DeviceCode) == "" {
		return AuthStartResult{}, errors.New("invalid response from kimi device_authorization")
	}

	verifyURL := strings.TrimSpace(dev.VerificationURIComplete)
	if verifyURL == "" {
		verifyURL = strings.TrimSpace(dev.VerificationURI)
	}
	interval := time.Duration(dev.Interval) * time.Second
	if interval < 2*time.Second {
		interval = 3 * time.Second
	}
	if interval > 10*time.Second {
		interval = 10 * time.Second
	}
	expires := time.Duration(dev.ExpiresIn) * time.Second
	if expires <= 0 {
		expires = 15 * time.Minute
	}

	d.authMu.Lock()
	d.authSession = &kimiDeviceSession{
		deviceCode: strings.TrimSpace(dev.DeviceCode),
		userCode:   strings.TrimSpace(dev.UserCode),
		verifyURL:  verifyURL,
		interval:   interval,
		expiresAt:  time.Now().Add(expires),
	}
	d.authMu.Unlock()

	hint := "Approve Kimi Code in your browser, then click Complete sign-in. Or paste a Kimi API key (sk-kimi-...) below."
	if dev.UserCode != "" {
		hint = fmt.Sprintf("Verify code %s in your browser, then click Complete sign-in. Or paste a Kimi API key (sk-kimi-...) below.", dev.UserCode)
	}
	return AuthStartResult{
		URL:       verifyURL,
		InputKind: "device_code",
		UserCode:  strings.TrimSpace(dev.UserCode),
		Hint:      hint,
	}, nil
}

func (d *KimiDriver) pollDeviceToken(ctx context.Context, sess *kimiDeviceSession) (*kimiCredentialsFile, error) {
	deadline := time.Now().Add(20 * time.Second)
	if sess.expiresAt.Before(deadline) {
		deadline = sess.expiresAt
	}
	interval := sess.interval
	if interval < time.Second {
		interval = 2 * time.Second
	}

	for {
		form := url.Values{
			"client_id":   {d.clientID},
			"device_code": {sess.deviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, err
		}
		d.applyKimiHeaders(req)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, err := d.httpClient.Do(req)
		if err != nil {
			d.transport.CloseIdleConnections()
			return nil, fmt.Errorf("kimi token poll failed: %w", err)
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}

		if resp.StatusCode == http.StatusOK {
			var tok struct {
				AccessToken  string  `json:"access_token"`
				RefreshToken string  `json:"refresh_token"`
				ExpiresIn    float64 `json:"expires_in"`
				TokenType    string  `json:"token_type"`
				Scope        string  `json:"scope"`
			}
			if err := json.Unmarshal(body, &tok); err != nil || strings.TrimSpace(tok.AccessToken) == "" {
				return nil, errors.New("invalid token payload from kimi")
			}
			c := &kimiCredentialsFile{
				AccessToken:  strings.TrimSpace(tok.AccessToken),
				RefreshToken: strings.TrimSpace(tok.RefreshToken),
				TokenType:    strings.TrimSpace(tok.TokenType),
				Scope:        strings.TrimSpace(tok.Scope),
			}
			if tok.ExpiresIn > 0 {
				c.ExpiresAt = float64(time.Now().Unix()) + tok.ExpiresIn
			}
			if c.TokenType == "" {
				c.TokenType = "Bearer"
			}
			return c, nil
		}

		var errResp struct {
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &errResp)
		code := strings.ToLower(strings.TrimSpace(errResp.Error))
		switch code {
		case "authorization_pending":
			// keep polling until user approves or deadline hits
		case "slow_down":
			interval += 2 * time.Second
		case "expired_token":
			return nil, errors.New("device code expired — click Try again to start a fresh sign-in")
		case "access_denied":
			return nil, errors.New("authorization denied in browser")
		default:
			msg := strings.TrimSpace(errResp.ErrorDescription)
			if msg == "" {
				msg = firstLine(string(body))
			}
			return nil, fmt.Errorf("kimi auth failed (HTTP %d): %s", resp.StatusCode, msg)
		}

		if time.Now().After(deadline) {
			return nil, errors.New("still waiting for browser approval — approve in browser and click Complete sign-in again")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

func (d *KimiDriver) SubmitAuth(ctx context.Context, value string) (UsageSnapshot, error) {
	val := strings.TrimSpace(value)
	var creds *kimiCredentialsFile

	if val != "" {
		// Allow direct API key or JSON credentials paste as fallback
		if strings.HasPrefix(val, "{") {
			var parsed kimiCredentialsFile
			if err := json.Unmarshal([]byte(val), &parsed); err != nil {
				return UsageSnapshot{}, errors.New("invalid Kimi credentials JSON")
			}
			if strings.TrimSpace(parsed.AccessToken) == "" && strings.TrimSpace(parsed.RefreshToken) == "" && strings.TrimSpace(parsed.APIKey) == "" {
				return UsageSnapshot{}, errors.New("JSON must include access_token, refresh_token, or api_key")
			}
			creds = &parsed
		} else {
			creds = &kimiCredentialsFile{APIKey: val}
		}
	} else {
		d.authMu.Lock()
		sess := d.authSession
		d.authMu.Unlock()
		if sess == nil {
			return UsageSnapshot{}, errors.New("no active device login session — click Try again")
		}
		var err error
		creds, err = d.pollDeviceToken(ctx, sess)
		if err != nil {
			return UsageSnapshot{}, err
		}
	}

	credsPath := d.primaryCredsPath()
	prevRaw, prevErr := os.ReadFile(credsPath)
	if err := d.saveCreds(creds); err != nil {
		return UsageSnapshot{}, fmt.Errorf("save kimi credentials: %w", err)
	}

	snap := d.FetchUsage(ctx)
	if snap.Status == "unauthenticated" {
		if prevErr == nil {
			_ = writeFileAtomic(credsPath, prevRaw, 0o600)
		} else {
			_ = os.Remove(credsPath)
		}
		return snap, errors.New(snap.Error)
	}

	d.authMu.Lock()
	d.authSession = nil
	d.authMu.Unlock()
	return snap, nil
}

func (d *KimiDriver) CancelAuth() {
	d.authMu.Lock()
	d.authSession = nil
	d.authMu.Unlock()
}

func parseKimiModelsPayload(body []byte) ([]ModelInfo, error) {
	var parsed struct {
		Data []struct {
			ID              string `json:"id"`
			DisplayName     string `json:"display_name"`
			Name            string `json:"name"`
			Description     string `json:"description"`
			ContextLength   int64  `json:"context_length"`
			ContextWindow   int64  `json:"context_window"`
			MaxOutputTokens int64  `json:"max_output_tokens"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]ModelInfo, 0, len(parsed.Data))
	for _, it := range parsed.Data {
		id := strings.TrimSpace(it.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(it.DisplayName)
		if name == "" {
			name = strings.TrimSpace(it.Name)
		}
		if name == "" {
			name = id
		}
		ctxWin := it.ContextLength
		if ctxWin <= 0 {
			ctxWin = it.ContextWindow
		}
		out = append(out, ModelInfo{
			ID:              id,
			Name:            name,
			Description:     strings.TrimSpace(it.Description),
			ContextWindow:   ctxWin,
			MaxOutputTokens: it.MaxOutputTokens,
		})
	}
	return out, nil
}

func (d *KimiDriver) FetchModels(parent context.Context) ([]ModelInfo, error) {
	creds, err := d.readCreds()
	if err != nil {
		return nil, errors.New("not signed in")
	}
	bearer := strings.TrimSpace(creds.AccessToken)
	if bearer == "" {
		bearer = strings.TrimSpace(creds.APIKey)
	}
	if bearer == "" {
		return nil, errors.New("missing access token")
	}

	req, err := http.NewRequestWithContext(parent, http.MethodGet, d.modelsURL, nil)
	if err != nil {
		return nil, err
	}
	d.applyKimiHeaders(req)
	req.Header.Set("Authorization", "Bearer "+bearer)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		d.transport.CloseIdleConnections()
		return nil, err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if rerr != nil {
		d.transport.CloseIdleConnections()
		return nil, rerr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from kimi models API", resp.StatusCode)
	}
	models, perr := parseKimiModelsPayload(body)
	if perr != nil {
		return nil, perr
	}
	if len(models) == 0 {
		return nil, errors.New("kimi models API returned empty list")
	}
	return models, nil
}
