package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	ioctlTIOCGPTN   = 0x80045430
	ioctlTIOCSPTLCK = 0x40045431
	ioctlTIOCSWINSZ = 0x5414
)

type winsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

func openPTY(rows, cols uint16) (*os.File, *os.File, error) {
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}

	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), ioctlTIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		_ = ptmx.Close()
		return nil, nil, fmt.Errorf("TIOCSPTLCK: %w", errno)
	}

	var ptn uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), ioctlTIOCGPTN, uintptr(unsafe.Pointer(&ptn))); errno != 0 {
		_ = ptmx.Close()
		return nil, nil, fmt.Errorf("TIOCGPTN: %w", errno)
	}

	slavePath := fmt.Sprintf("/dev/pts/%d", ptn)
	slave, err := os.OpenFile(slavePath, os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		_ = ptmx.Close()
		return nil, nil, fmt.Errorf("open %s: %w", slavePath, err)
	}

	ws := winsize{Row: rows, Col: cols}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, slave.Fd(), ioctlTIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))

	return ptmx, slave, nil
}

var (
	reOSC8URL  = regexp.MustCompile(`\x1b\]8;[^;]*;(https://accounts\.google\.com/[^\x07\x1b]+)`)
	reANSI     = regexp.MustCompile(`\x1b(?:\][^\x07\x1b]*(?:\x07|\x1b\\)|\[[0-9;?]*[ -/]*[@-~]|[@-Z\\-_])`)
	rePlainURL = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/auth\?[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]+`)
)

func extractOAuthURL(raw []byte) string {
	if m := reOSC8URL.FindSubmatch(raw); len(m) == 2 {
		u := strings.TrimSpace(string(m[1]))
		if strings.Contains(u, "state=") {
			return u
		}
	}
	clean := reANSI.ReplaceAllString(string(raw), "")
	// Collapse carriage returns & line wraps that might split a long URL
	lines := strings.Split(clean, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(strings.TrimRight(lines[i], "\r"))
	}
	joined := strings.Join(lines, "")
	if m := rePlainURL.FindString(joined); m != "" && strings.Contains(m, "state=") {
		return m
	}
	if m := rePlainURL.FindString(clean); m != "" && strings.Contains(m, "state=") {
		return m
	}
	return ""
}

func stripANSIForLog(raw []byte) string {
	clean := reANSI.ReplaceAllString(string(raw), " ")
	clean = strings.ReplaceAll(clean, "\r", "\n")
	var kept []string
	for _, line := range strings.Split(clean, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			kept = append(kept, line)
		}
	}
	if len(kept) > 8 {
		kept = kept[len(kept)-8:]
	}
	return truncate(strings.Join(kept, " | "), 260)
}

type authSession struct {
	cmd    *exec.Cmd
	ptmx   *os.File
	url    string
	cancel context.CancelFunc

	mu     sync.Mutex
	buf    bytes.Buffer
	notify chan struct{}
	closed bool
}

func (s *authSession) appendOutput(p []byte) {
	s.mu.Lock()
	// Keep at most 128 KiB
	if s.buf.Len() > 128*1024 {
		data := s.buf.Bytes()
		s.buf.Reset()
		s.buf.Write(data[len(data)-64*1024:])
	}
	s.buf.Write(p)
	ch := s.notify
	s.notify = make(chan struct{})
	s.mu.Unlock()
	close(ch)
}

func (s *authSession) snapshotBuf() ([]byte, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]byte, s.buf.Len())
	copy(cp, s.buf.Bytes())
	return cp, s.notify
}

func (s *authSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	if s.cancel != nil {
		s.cancel()
	}
	if s.ptmx != nil {
		_ = s.ptmx.Close()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() {
			_ = s.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(1500 * time.Millisecond):
			_ = s.cmd.Process.Kill()
			<-done
		}
	}
}

type AuthManager struct {
	mon *Monitor

	mu      sync.Mutex
	session *authSession
}

func NewAuthManager(mon *Monitor) *AuthManager {
	return &AuthManager{mon: mon}
}

func (a *AuthManager) Cancel() {
	a.mu.Lock()
	sess := a.session
	a.session = nil
	a.mu.Unlock()
	if sess != nil {
		sess.close()
	}
}

func (a *AuthManager) Start(reqCtx context.Context) (string, error) {
	a.Cancel()

	ptmx, slave, err := openPTY(40, 1024)
	if err != nil {
		return "", err
	}

	sessCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	cmd := exec.CommandContext(sessCtx, a.mon.agyPath)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}

	if err := cmd.Start(); err != nil {
		cancel()
		_ = slave.Close()
		_ = ptmx.Close()
		return "", fmt.Errorf("start agy: %w", err)
	}
	_ = slave.Close()

	sess := &authSession{
		cmd:    cmd,
		ptmx:   ptmx,
		cancel: cancel,
		notify: make(chan struct{}),
	}

	go func() {
		tmp := make([]byte, 4096)
		for {
			n, rerr := ptmx.Read(tmp)
			if n > 0 {
				sess.appendOutput(tmp[:n])
			}
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) {
					// PTY closed or process exited
				}
				return
			}
		}
	}()

	// Auto-cleanup when 5m session expires
	go func() {
		<-sessCtx.Done()
		a.mu.Lock()
		if a.session == sess {
			a.session = nil
		}
		a.mu.Unlock()
		sess.close()
	}()

	waitCtx, waitCancel := context.WithTimeout(reqCtx, 20*time.Second)
	defer waitCancel()

	sentEnter := false
	for {
		raw, ch := sess.snapshotBuf()
		if u := extractOAuthURL(raw); u != "" {
			// Wait briefly for the code prompt to settle
			clean := strings.ToLower(reANSI.ReplaceAllString(string(raw), " "))
			if strings.Contains(clean, "authorization code") || strings.Contains(clean, "paste it below") {
				sess.url = u
				a.mu.Lock()
				a.session = sess
				a.mu.Unlock()
				return u, nil
			}
		}

		if !sentEnter {
			clean := strings.ToLower(reANSI.ReplaceAllString(string(raw), " "))
			if strings.Contains(clean, "select login method") || strings.Contains(clean, "google oauth") {
				sentEnter = true
				time.Sleep(150 * time.Millisecond)
				_, _ = ptmx.Write([]byte("\r"))
			}
		}

		select {
		case <-ch:
		case <-time.After(250 * time.Millisecond):
			// Re-check in case URL was already there without prompt string
			raw2, _ := sess.snapshotBuf()
			if u := extractOAuthURL(raw2); u != "" && sentEnter {
				sess.url = u
				a.mu.Lock()
				a.session = sess
				a.mu.Unlock()
				return u, nil
			}
		case <-waitCtx.Done():
			rawFinal, _ := sess.snapshotBuf()
			sess.close()
			return "", fmt.Errorf("timed out waiting for OAuth URL (%s)", stripANSIForLog(rawFinal))
		}
	}
}

func (a *AuthManager) SubmitCode(reqCtx context.Context, code string) (UsageSnapshot, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return UsageSnapshot{}, errors.New("authorization code is empty")
	}

	a.mu.Lock()
	sess := a.session
	a.mu.Unlock()
	if sess == nil {
		return UsageSnapshot{}, errors.New("no active sign-in session; click Sign in first")
	}

	// Send code and press Enter into the waiting agy TUI prompt
	if _, err := sess.ptmx.Write([]byte(code)); err != nil {
		a.Cancel()
		return UsageSnapshot{}, fmt.Errorf("write code to agy: %w", err)
	}
	time.Sleep(180 * time.Millisecond)
	if _, err := sess.ptmx.Write([]byte("\r")); err != nil {
		a.Cancel()
		return UsageSnapshot{}, fmt.Errorf("confirm code in agy: %w", err)
	}

	// Poll agy usage --json until auth persists in /data (usually 1-4 seconds)
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-reqCtx.Done():
			return UsageSnapshot{}, reqCtx.Err()
		case <-time.After(1200 * time.Millisecond):
		}

		snap := a.mon.Refresh(reqCtx, true)
		if snap.Status == "ok" {
			a.Cancel()
			return snap, nil
		}

		raw, _ := sess.snapshotBuf()
		lower := strings.ToLower(reANSI.ReplaceAllString(string(raw), " "))
		if strings.Contains(lower, "invalid_grant") ||
			strings.Contains(lower, "failed to exchange") ||
			strings.Contains(lower, "authentication failed") {
			a.Cancel()
			return snap, fmt.Errorf("OAuth failed: %s", stripANSIForLog(raw))
		}
	}

	raw, _ := sess.snapshotBuf()
	a.Cancel()
	return a.mon.Get(), fmt.Errorf("sign-in did not complete in time (%s)", stripANSIForLog(raw))
}

func registerAuthRoutes(mux *http.ServeMux, auth *AuthManager) {
	mux.HandleFunc("/auth/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": "error", "error": "use POST"})
			return
		}
		url, err := auth.Start(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"status": "error", "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "awaiting_code",
			"url":    url,
		})
	})

	mux.HandleFunc("/auth/code", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": "error", "error": "use POST"})
			return
		}
		var body struct {
			Code string `json:"code"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "error": "invalid JSON body"})
			return
		}
		snap, err := auth.SubmitCode(r.Context(), body.Code)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"status":   "error",
				"error":    err.Error(),
				"snapshot": snap,
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":   "ok",
			"snapshot": snap,
		})
	})

	mux.HandleFunc("/auth/cancel", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		auth.Cancel()
		writeJSON(w, http.StatusOK, map[string]any{"status": "cancelled"})
	})
}
