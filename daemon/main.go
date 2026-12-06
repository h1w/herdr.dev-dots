package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

type agyRawOutput struct {
	Status  string `json:"status"`
	Command struct {
		Name string `json:"name"`
		Data struct {
			Description string     `json:"description"`
			Groups      []agyGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type agyGroup struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Buckets     []agyBucket `json:"buckets"`
}

type agyBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Description       string  `json:"description"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         string  `json:"reset_time"`
}

type LimitBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	RemainingPercent  int     `json:"remaining_percent"`
	ResetTime         string  `json:"reset_time"`
	Description       string  `json:"description,omitempty"`
}

type GroupLimits struct {
	FiveHour *LimitBucket `json:"five_hour,omitempty"`
	Weekly   *LimitBucket `json:"weekly,omitempty"`
}

type LimitsSummary struct {
	Gemini     *GroupLimits `json:"gemini,omitempty"`
	ThirdParty *GroupLimits `json:"third_party,omitempty"`
}

type UsageSnapshot struct {
	AccountID   string        `json:"account_id"`
	AccountName string        `json:"account_name"`
	Provider    string        `json:"provider"`
	Status      string        `json:"status"` // "loading" | "ok" | "unauthenticated" | "error"
	Error       string        `json:"error,omitempty"`
	UpdatedAt   string        `json:"updated_at,omitempty"`
	Limits      LimitsSummary `json:"limits"`
	Groups      []agyGroup    `json:"groups,omitempty"`
}

type Monitor struct {
	accountID         string
	accountName       string
	provider          string
	agyPath           string
	pollInterval      time.Duration
	unauthInterval    time.Duration
	execTimeout       time.Duration
	minRefreshBackoff time.Duration

	mu          sync.RWMutex
	snapshot    UsageSnapshot
	lastAttempt time.Time

	refreshMu sync.Mutex
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func durationEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

func NewMonitor() *Monitor {
	id := envOr("ACCOUNT_ID", "usage-streamer-1")
	name := envOr("ACCOUNT_NAME", id)
	provider := envOr("PROVIDER", "antigravity")
	return &Monitor{
		accountID:         id,
		accountName:       name,
		provider:          provider,
		agyPath:           envOr("AGY_PATH", "/usr/local/bin/agy"),
		pollInterval:      durationEnv("POLL_INTERVAL", 10*time.Second),
		unauthInterval:    durationEnv("UNAUTH_POLL_INTERVAL", 10*time.Second),
		execTimeout:       durationEnv("EXEC_TIMEOUT", 25*time.Second),
		minRefreshBackoff: 3 * time.Second,
		snapshot: UsageSnapshot{
			AccountID:   id,
			AccountName: name,
			Provider:    provider,
			Status:      "loading",
		},
	}
}

func (m *Monitor) Get() UsageSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.snapshot
}

func (m *Monitor) Refresh(ctx context.Context, force bool) UsageSnapshot {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()

	m.mu.RLock()
	cur := m.snapshot
	last := m.lastAttempt
	m.mu.RUnlock()

	if !force && cur.Status == "ok" && time.Since(last) < m.minRefreshBackoff {
		return cur
	}
	if force && cur.Status == "ok" && time.Since(last) < m.minRefreshBackoff {
		return cur
	}

	next := m.fetchOnce(ctx)
	m.mu.Lock()
	m.snapshot = next
	m.lastAttempt = time.Now()
	m.mu.Unlock()

	pruneLogs()
	return next
}

func (m *Monitor) fetchOnce(parent context.Context) UsageSnapshot {
	ctx, cancel := context.WithTimeout(parent, m.execTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, m.agyPath, "usage", "--json")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	now := time.Now().UTC().Format(time.RFC3339)

	combined := strings.TrimSpace(stdout.String() + "\n" + stderr.String())

	if err != nil {
		snap := UsageSnapshot{
			AccountID:   m.accountID,
			AccountName: m.accountName,
			Provider:    m.provider,
			UpdatedAt:   now,
		}
		lower := strings.ToLower(combined)
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			snap.Status = "error"
			snap.Error = "timeout running agy usage"
		case strings.Contains(lower, "please sign in") ||
			strings.Contains(lower, "not logged in") ||
			strings.Contains(lower, "sign in to view") ||
			strings.Contains(lower, "authentication required"):
			snap.Status = "unauthenticated"
			snap.Error = "not signed in"
		default:
			snap.Status = "error"
			if combined != "" {
				snap.Error = truncate(firstLine(combined), 200)
			} else {
				snap.Error = err.Error()
			}
		}
		return snap
	}

	var parsed agyRawOutput
	if jerr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &parsed); jerr != nil {
		return UsageSnapshot{
			AccountID:   m.accountID,
			AccountName: m.accountName,
			Provider:    m.provider,
			Status:      "error",
			Error:       "invalid JSON from agy usage",
			UpdatedAt:   now,
		}
	}

	summary := extractLimits(parsed.Command.Data.Groups)
	return UsageSnapshot{
		AccountID:   m.accountID,
		AccountName: m.accountName,
		Provider:    m.provider,
		Status:      "ok",
		UpdatedAt:   now,
		Limits:      summary,
		Groups:      parsed.Command.Data.Groups,
	}
}

func extractLimits(groups []agyGroup) LimitsSummary {
	var out LimitsSummary
	for _, g := range groups {
		lname := strings.ToLower(g.Name)
		gl := &GroupLimits{}
		for _, b := range g.Buckets {
			lb := &LimitBucket{
				ID:                b.ID,
				Name:              b.Name,
				Window:            b.Window,
				RemainingFraction: b.RemainingFraction,
				RemainingPercent:  int(math.Round(clamp01(b.RemainingFraction) * 100)),
				ResetTime:         b.ResetTime,
				Description:       b.Description,
			}
			win := strings.ToLower(b.Window)
			bid := strings.ToLower(b.ID)
			switch {
			case win == "5h" || strings.Contains(bid, "5h"):
				gl.FiveHour = lb
			case win == "weekly" || strings.Contains(bid, "weekly"):
				gl.Weekly = lb
			}
		}
		if strings.Contains(lname, "gemini") {
			out.Gemini = gl
		} else if out.ThirdParty == nil {
			out.ThirdParty = gl
		}
	}
	return out
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line
		}
	}
	return ""
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

// Keep the micro-volume tiny by pruning old agy log files.
func pruneLogs() {
	home := os.Getenv("HOME")
	if home == "" {
		return
	}
	logDir := filepath.Join(home, ".gemini", "antigravity-cli", "log")
	entries, err := os.ReadDir(logDir)
	if err != nil || len(entries) <= 2 {
		return
	}
	type fileItem struct {
		path string
		mod  time.Time
	}
	var files []fileItem
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, fileItem{
			path: filepath.Join(logDir, e.Name()),
			mod:  info.ModTime(),
		})
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].mod.After(files[j].mod)
	})
	for i := 2; i < len(files); i++ {
		_ = os.Remove(files[i].path)
	}
}

func (m *Monitor) RunLoop(ctx context.Context) {
	m.Refresh(ctx, true)
	for {
		wait := m.pollInterval
		if m.Get().Status == "unauthenticated" {
			wait = m.unauthInterval
		}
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

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	mon := NewMonitor()
	auth := NewAuthManager(mon)
	go mon.RunLoop(ctx)

	mux := http.NewServeMux()
	registerAuthRoutes(mux, auth)
	mux.HandleFunc("/usage", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Query().Get("refresh") == "1" || r.Method == http.MethodPost {
			snap := mon.Refresh(r.Context(), true)
			writeJSON(w, http.StatusOK, snap)
			return
		}
		writeJSON(w, http.StatusOK, mon.Get())
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		snap := mon.Get()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"account_id": snap.AccountID,
			"status":     snap.Status,
		})
	})

	addr := envOr("LISTEN_ADDR", ":8080")
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		auth.Cancel()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("agy-usage-daemon [%s] listening on %s (poll=%s)", mon.accountID, addr, mon.pollInterval)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}
