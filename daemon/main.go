package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

type SlotMonitor struct {
	cfg               SlotConfig
	driver            HarnessDriver
	pollInterval      time.Duration
	unauthInterval    time.Duration
	minRefreshBackoff time.Duration
	forceMinBackoff   time.Duration
	modelsTTL         time.Duration

	mu                sync.RWMutex
	snapshot          UsageSnapshot
	lastAttempt       time.Time
	backoffUntil      time.Time
	consecutiveErrors int
	models            []ModelInfo
	modelsUpdatedAt   string
	modelsErr         string
	modelsLastAttempt time.Time
	refreshMu         sync.Mutex
}

func NewSlotMonitor(cfg SlotConfig, pollInterval, codexPollInterval, unauthInterval, execTimeout time.Duration) *SlotMonitor {
	var drv HarnessDriver
	slotPoll := pollInterval
	minBackoff := 3 * time.Second
	forceBackoff := 1 * time.Second

	switch strings.ToLower(cfg.Harness) {
	case "codex":
		drv = NewCodexDriver(cfg, execTimeout)
		slotPoll = codexPollInterval
		minBackoff = 10 * time.Second
		forceBackoff = 5 * time.Second
	case "zcode":
		drv = NewZcodeDriver(cfg, execTimeout)
		slotPoll = codexPollInterval
		minBackoff = 10 * time.Second
		forceBackoff = 5 * time.Second
	case "opencode":
		if strings.EqualFold(cfg.AuthProvider, "commandcode") {
			drv = NewCommandCodeDriver(cfg, execTimeout)
		} else {
			drv = NewOpencodeDriver(cfg, execTimeout)
		}
		slotPoll = codexPollInterval
		minBackoff = 10 * time.Second
		forceBackoff = 5 * time.Second
	case "kimi":
		drv = NewKimiDriver(cfg, execTimeout)
		slotPoll = codexPollInterval
		minBackoff = 10 * time.Second
		forceBackoff = 5 * time.Second
	default:
		cfg.Harness = "agy"
		drv = NewAgyDriver(cfg, execTimeout)
	}
	return &SlotMonitor{
		cfg:               cfg,
		driver:            drv,
		pollInterval:      slotPoll,
		unauthInterval:    unauthInterval,
		minRefreshBackoff: minBackoff,
		forceMinBackoff:   forceBackoff,
		modelsTTL:         durationEnv("MODELS_POLL_INTERVAL", 10*time.Minute),
		snapshot: UsageSnapshot{
			AccountID:   cfg.ID,
			AccountName: cfg.Label,
			Harness:     cfg.Harness,
			Provider:    drv.ProviderName(),
			Status:      "loading",
		},
	}
}

func (m *SlotMonitor) Get() UsageSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.snapshot
}

func (m *SlotMonitor) attachModelsLocked(snap *UsageSnapshot) {
	if snap == nil {
		return
	}
	if len(m.models) > 0 {
		cp := make([]ModelInfo, len(m.models))
		copy(cp, m.models)
		if snap.Provider == "commandcode" {
			cp = commandCodeAccessibleModels(cp, *snap)
		}
		snap.Models = cp
		snap.ModelsUpdatedAt = m.modelsUpdatedAt
		snap.ModelsError = ""
	} else if m.modelsErr != "" {
		snap.ModelsError = m.modelsErr
	}
}

// The caller holds refreshMu so manual and scheduled refreshes cannot race.
func (m *SlotMonitor) maybeRefreshModels(ctx context.Context, force bool) error {
	mf, ok := m.driver.(ModelFetcher)
	if !ok {
		return errors.New("this harness does not provide a model catalog")
	}
	m.mu.RLock()
	hasModels := len(m.models) > 0
	lastTry := m.modelsLastAttempt
	ttl := m.modelsTTL
	m.mu.RUnlock()

	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	now := time.Now()
	if !force {
		if hasModels && now.Sub(lastTry) < ttl {
			return nil
		}
		if !hasModels && !lastTry.IsZero() && now.Sub(lastTry) < time.Minute {
			return nil
		}
	}

	mCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	models, err := mf.FetchModels(mCtx)
	if err == nil && len(models) == 0 {
		err = errors.New("provider returned no models")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.modelsLastAttempt = time.Now()
	if err == nil {
		m.models = models
		m.modelsUpdatedAt = time.Now().UTC().Format(time.RFC3339)
		m.modelsErr = ""
		m.attachModelsLocked(&m.snapshot)
	} else {
		log.Printf("[%s] models fetch error: %v", m.cfg.ID, err)
		m.modelsErr = truncate(err.Error(), 240)
		if m.snapshot.Status == "ok" && len(m.models) == 0 {
			m.snapshot.ModelsError = m.modelsErr
		}
	}
	return err
}

func (m *SlotMonitor) forceRefreshModels(ctx context.Context) (UsageSnapshot, error) {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	if err := ctx.Err(); err != nil {
		return UsageSnapshot{}, err
	}
	if err := m.maybeRefreshModels(ctx, true); err != nil {
		return UsageSnapshot{}, err
	}
	return m.Get(), nil
}

func (m *SlotMonitor) SetSnapshot(snap UsageSnapshot) {
	m.mu.Lock()
	if snap.Status == "ok" {
		m.attachModelsLocked(&snap)
		m.consecutiveErrors = 0
		m.backoffUntil = time.Time{}
	} else if snap.Status == "unauthenticated" {
		m.models = nil
		m.modelsUpdatedAt = ""
		m.modelsErr = ""
		m.modelsLastAttempt = time.Time{}
	}
	m.snapshot = snap
	m.lastAttempt = time.Now()
	m.mu.Unlock()
}

func (m *SlotMonitor) Refresh(ctx context.Context, force bool) UsageSnapshot {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()

	m.mu.RLock()
	cur := m.snapshot
	last := m.lastAttempt
	prevErrors := m.consecutiveErrors
	backoffUntil := m.backoffUntil
	m.mu.RUnlock()

	now := time.Now()
	if !force && !backoffUntil.IsZero() && now.Before(backoffUntil) {
		return cur
	}
	if !force && cur.Status == "ok" && now.Sub(last) < m.minRefreshBackoff {
		return cur
	}
	if force && cur.Status == "ok" && now.Sub(last) < m.forceMinBackoff {
		return cur
	}

	next := m.driver.FetchUsage(ctx)
	lowerErr := strings.ToLower(next.Error)
	rateLimited := next.RetryAfter > 0 || isRateLimitText(lowerErr)

	// Quick 1-shot retry on transient network error (e.g. VPN reconnect / EOF),
	// but NEVER immediately retry when rate-limited (HTTP 429).
	if next.Status == "error" && !rateLimited && isTransientNetworkText(lowerErr) {
		select {
		case <-ctx.Done():
		case <-time.After(1500 * time.Millisecond):
			retrySnap := m.driver.FetchUsage(ctx)
			next = retrySnap
			lowerErr = strings.ToLower(next.Error)
			rateLimited = next.RetryAfter > 0 || isRateLimitText(lowerErr)
		}
	}

	if next.Status == "ok" {
		m.maybeRefreshModels(ctx, force)
		m.SetSnapshot(next)
		return m.Get()
	}

	if next.Status == "unauthenticated" {
		m.mu.Lock()
		m.consecutiveErrors = 0
		m.backoffUntil = time.Time{}
		m.models = nil
		m.modelsUpdatedAt = ""
		m.modelsErr = ""
		m.modelsLastAttempt = time.Time{}
		m.snapshot = next
		m.lastAttempt = time.Now()
		m.mu.Unlock()
		return next
	}

	errCount := prevErrors + 1
	var nextBackoff time.Duration
	if rateLimited {
		nextBackoff = next.RetryAfter
		if nextBackoff < 2*time.Minute {
			nextBackoff = 2 * time.Minute
		}
		if errCount > 1 {
			scaled := nextBackoff * time.Duration(1<<minInt(errCount-1, 3))
			if scaled > 15*time.Minute {
				scaled = 15 * time.Minute
			}
			nextBackoff = scaled
		}
	} else {
		// Gentle progressive backoff on consecutive errors (capped at 5m).
		mult := 1 << minInt(errCount-1, 3)
		nextBackoff = m.pollInterval * time.Duration(mult)
		if nextBackoff > 5*time.Minute {
			nextBackoff = 5 * time.Minute
		}
	}
	until := time.Now().Add(nextBackoff)

	// Keep last known good limits across brief transient network glitches or 429s
	// instead of flashing red "err" in the footer during a brief VPN hiccup.
	// Surface a verification link immediately since it needs user action.
	const maxKeepGoodErrors = 5
	if !force && cur.Status == "ok" && next.Status == "error" && next.VerificationURL == "" && errCount < maxKeepGoodErrors {
		log.Printf("[%s] transient poll error (%d/%d), keeping last good snapshot (backoff %s): %s",
			m.cfg.ID, errCount, maxKeepGoodErrors, nextBackoff.Round(time.Second), next.Error)
		m.mu.Lock()
		m.consecutiveErrors = errCount
		m.backoffUntil = until
		m.lastAttempt = time.Now()
		m.mu.Unlock()
		return cur
	}

	log.Printf("[%s] poll error (%d), next retry in %s: %s",
		m.cfg.ID, errCount, nextBackoff.Round(time.Second), next.Error)
	m.mu.Lock()
	m.consecutiveErrors = errCount
	m.backoffUntil = until
	m.attachModelsLocked(&next)
	m.snapshot = next
	m.lastAttempt = time.Now()
	m.mu.Unlock()
	return next
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (m *SlotMonitor) nextWait() time.Duration {
	m.mu.RLock()
	status := m.snapshot.Status
	backoffUntil := m.backoffUntil
	m.mu.RUnlock()

	if status == "unauthenticated" {
		return m.unauthInterval
	}
	wait := m.pollInterval
	if !backoffUntil.IsZero() {
		if rem := time.Until(backoffUntil); rem > wait {
			wait = rem
		}
	}
	return wait
}

func (m *SlotMonitor) RunLoop(ctx context.Context) {
	m.Refresh(ctx, true)
	for {
		wait := m.nextWait()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			m.Refresh(ctx, false)
		}
	}
}

func loadSlots() []SlotConfig {
	raw := strings.TrimSpace(os.Getenv("SLOTS_JSON"))
	if raw != "" {
		var slots []SlotConfig
		if err := json.Unmarshal([]byte(raw), &slots); err != nil {
			log.Fatalf("invalid SLOTS_JSON: %v", err)
		}
		seenHarness := map[string]bool{}
		var out []SlotConfig
		for _, s := range slots {
			h := strings.ToLower(strings.TrimSpace(s.Harness))
			if h == "" {
				h = "agy"
			}
			if seenHarness[h] {
				log.Fatalf("duplicate harness %q in SLOTS_JSON (max 1 account per harness per container)", h)
			}
			seenHarness[h] = true
			if s.Home == "" {
				s.Home = "/vaults/" + h
			}
			if s.Label == "" {
				s.Label = s.ID
			}
			s.Harness = h
			s.AuthProvider = strings.ToLower(strings.TrimSpace(s.AuthProvider))
			if s.AuthProvider != "" && (h != "opencode" || s.AuthProvider != "commandcode") {
				log.Fatalf("unsupported auth provider for %q in SLOTS_JSON", h)
			}
			out = append(out, s)
		}
		return out
	}

	// Legacy fallback for single-account env vars
	id := envOr("ACCOUNT_ID", "agy-1")
	name := envOr("ACCOUNT_NAME", id)
	harness := strings.ToLower(envOr("HARNESS", "agy"))
	home := envOr("HOME", "/data")
	return []SlotConfig{{
		ID:      id,
		Harness: harness,
		Label:   name,
		Home:    home,
	}}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func setCORS(w http.ResponseWriter) {
	// No wildcard Access-Control-Allow-Origin: browser requests are rejected
	// below, while local non-browser clients (QuickJS/curl/Go) need no CORS.
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
}

func rejectBrowserCSRF(w http.ResponseWriter, r *http.Request) bool {
	site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if strings.TrimSpace(r.Header.Get("Origin")) != "" || site == "cross-site" || site == "same-site" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin browser requests are not allowed"})
		return true
	}
	return false
}

func withBrowserCSRFProtection(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rejectBrowserCSRF(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

func refreshModelsHandler(byID map[string]*SlotMonitor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if rejectBrowserCSRF(w, r) {
			return
		}
		setCORS(w)
		switch r.Method {
		case http.MethodOptions:
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodPost:
		default:
			w.Header().Set("Allow", "POST, OPTIONS")
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
			return
		}
		mon := byID[strings.TrimSpace(r.URL.Query().Get("account"))]
		if mon == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "account slot not found in this container"})
			return
		}
		snap, err := mon.forceRefreshModels(r.Context())
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": truncate(err.Error(), 240)})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"account_id":        snap.AccountID,
			"models":            snap.Models,
			"models_updated_at": snap.ModelsUpdatedAt,
		})
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	containerName := envOr("CONTAINER_NAME", envOr("ACCOUNT_ID", "usage-streamer-1"))
	pollInterval := durationEnv("POLL_INTERVAL", 15*time.Second)
	codexPollDefault := 60 * time.Second
	if pollInterval > codexPollDefault {
		codexPollDefault = pollInterval
	}
	codexPollInterval := durationEnv("CODEX_POLL_INTERVAL", codexPollDefault)
	unauthInterval := durationEnv("UNAUTH_POLL_INTERVAL", 15*time.Second)
	execTimeout := durationEnv("EXEC_TIMEOUT", 35*time.Second)

	slots := loadSlots()
	monitors := make([]*SlotMonitor, 0, len(slots))
	byID := make(map[string]*SlotMonitor, len(slots))
	byHarness := make(map[string]*SlotMonitor, len(slots))

	for _, s := range slots {
		mon := NewSlotMonitor(s, pollInterval, codexPollInterval, unauthInterval, execTimeout)
		monitors = append(monitors, mon)
		byID[s.ID] = mon
		byHarness[s.Harness] = mon
		go mon.RunLoop(ctx)
	}

	resolveMonitor := func(accountID, harness string) *SlotMonitor {
		if accountID != "" {
			// A stale port might now serve another account with the same
			// harness. Never send a credential to that account as a fallback.
			return byID[accountID]
		}
		if harness != "" {
			if m, ok := byHarness[strings.ToLower(harness)]; ok {
				return m
			}
		}
		if len(monitors) == 1 && accountID == "" && harness == "" {
			return monitors[0]
		}
		return nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/models/refresh", refreshModelsHandler(byID))

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if rejectBrowserCSRF(w, r) {
			return
		}
		setCORS(w)
		slotInfo := make([]map[string]any, 0, len(monitors))
		for _, m := range monitors {
			snap := m.Get()
			slotInfo = append(slotInfo, map[string]any{
				"account_id": m.cfg.ID,
				"harness":    m.cfg.Harness,
				"label":      m.cfg.Label,
				"status":     snap.Status,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"container": containerName,
			"slots":     slotInfo,
		})
	})

	mux.HandleFunc("/usage", func(w http.ResponseWriter, r *http.Request) {
		if rejectBrowserCSRF(w, r) {
			return
		}
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		accountQ := strings.TrimSpace(r.URL.Query().Get("account"))
		harnessQ := strings.TrimSpace(r.URL.Query().Get("harness"))
		force := r.URL.Query().Get("refresh") == "1" || r.Method == http.MethodPost

		if accountQ != "" || harnessQ != "" {
			mon := resolveMonitor(accountQ, harnessQ)
			if mon == nil {
				writeJSON(w, http.StatusNotFound, map[string]any{"status": "error", "error": "account slot not found in this container"})
				return
			}
			if force {
				writeJSON(w, http.StatusOK, mon.Refresh(r.Context(), true))
				return
			}
			writeJSON(w, http.StatusOK, mon.Get())
			return
		}

		// Multi-slot bundle response
		accounts := make(map[string]UsageSnapshot, len(monitors))
		if force {
			var wg sync.WaitGroup
			var mu sync.Mutex
			for _, m := range monitors {
				wg.Add(1)
				go func(mon *SlotMonitor) {
					defer wg.Done()
					snap := mon.Refresh(r.Context(), true)
					mu.Lock()
					accounts[mon.cfg.ID] = snap
					mu.Unlock()
				}(m)
			}
			wg.Wait()
		} else {
			for _, m := range monitors {
				accounts[m.cfg.ID] = m.Get()
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"container": containerName,
			"accounts":  accounts,
		})
	})

	mux.HandleFunc("/auth/start", func(w http.ResponseWriter, r *http.Request) {
		if rejectBrowserCSRF(w, r) {
			return
		}
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": "error", "error": "use POST"})
			return
		}
		var body struct {
			AccountID string `json:"account_id"`
			Harness   string `json:"harness"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		accID := strings.TrimSpace(body.AccountID)
		if accID == "" {
			accID = strings.TrimSpace(r.URL.Query().Get("account"))
		}
		harness := strings.TrimSpace(body.Harness)
		if harness == "" {
			harness = strings.TrimSpace(r.URL.Query().Get("harness"))
		}
		mon := resolveMonitor(accID, harness)
		if mon == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"status": "error", "error": "account slot not found"})
			return
		}
		res, err := mon.driver.StartAuth(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"status": "error", "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":        "awaiting_input",
			"account_id":    mon.cfg.ID,
			"harness":       mon.cfg.Harness,
			"auth_provider": res.AuthProvider,
			"input_kind":    res.InputKind,
			"url":           res.URL,
			"user_code":     res.UserCode,
			"hint":          res.Hint,
		})
	})

	handleSubmit := func(w http.ResponseWriter, r *http.Request) {
		if rejectBrowserCSRF(w, r) {
			return
		}
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": "error", "error": "use POST"})
			return
		}
		var body struct {
			AccountID    string `json:"account_id"`
			Harness      string `json:"harness"`
			AuthProvider string `json:"auth_provider"`
			Value        string `json:"value"`
			Code         string `json:"code"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "error": "invalid JSON body"})
			return
		}
		accID := strings.TrimSpace(body.AccountID)
		if accID == "" {
			accID = strings.TrimSpace(r.URL.Query().Get("account"))
		}
		harness := strings.TrimSpace(body.Harness)
		if harness == "" {
			harness = strings.TrimSpace(r.URL.Query().Get("harness"))
		}
		val := strings.TrimSpace(body.Value)
		if val == "" {
			val = strings.TrimSpace(body.Code)
		}
		mon := resolveMonitor(accID, harness)
		if mon == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"status": "error", "error": "account slot not found"})
			return
		}
		if body.AuthProvider != "" && body.AuthProvider != mon.cfg.AuthProvider {
			writeJSON(w, http.StatusConflict, map[string]string{"status": "error", "error": "account provider changed"})
			return
		}
		snap, err := mon.driver.SubmitAuth(r.Context(), val)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"status":   "error",
				"error":    err.Error(),
				"snapshot": snap,
			})
			return
		}
		mon.SetSnapshot(snap)
		if snap.Status == "ok" {
			go func() {
				_, _ = mon.forceRefreshModels(ctx)
			}()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":   "ok",
			"snapshot": snap,
		})
	}
	mux.HandleFunc("/auth/submit", handleSubmit)
	mux.HandleFunc("/auth/code", handleSubmit)

	mux.HandleFunc("/auth/cancel", func(w http.ResponseWriter, r *http.Request) {
		if rejectBrowserCSRF(w, r) {
			return
		}
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var body struct {
			AccountID string `json:"account_id"`
			Harness   string `json:"harness"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		accID := strings.TrimSpace(body.AccountID)
		if accID == "" {
			accID = strings.TrimSpace(r.URL.Query().Get("account"))
		}
		harness := strings.TrimSpace(body.Harness)
		if harness == "" {
			harness = strings.TrimSpace(r.URL.Query().Get("harness"))
		}
		if accID == "" && harness == "" {
			for _, m := range monitors {
				m.driver.CancelAuth()
			}
		} else if mon := resolveMonitor(accID, harness); mon != nil {
			mon.driver.CancelAuth()
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "cancelled"})
	})

	addr := envOr("LISTEN_ADDR", ":8080")
	srv := &http.Server{
		Addr:              addr,
		Handler:           withBrowserCSRFProtection(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	go func() {
		<-ctx.Done()
		for _, m := range monitors {
			m.driver.CancelAuth()
		}
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		closeHTTPProxyBridges()
	}()

	slotNames := make([]string, 0, len(slots))
	for _, s := range slots {
		slotNames = append(slotNames, s.ID+"("+s.Harness+")")
	}
	log.Printf("usage-streamer-daemon [%s] slots=[%s] listening on %s (poll=%s codex_poll=%s)",
		containerName, strings.Join(slotNames, ","), addr, pollInterval, codexPollInterval)

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}
