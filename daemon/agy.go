package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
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
	reOSC8URL          = regexp.MustCompile(`\x1b\]8;[^;]*;(https://accounts\.google\.com/[^\x07\x1b]+)`)
	reANSI             = regexp.MustCompile(`\x1b(?:\][^\x07\x1b]*(?:\x07|\x1b\\)|\[[0-9;?]*[ -/]*[@-~]|[@-Z\\-_])`)
	rePlainURL         = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/auth\?[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]+`)
	reAgyValidationURL = regexp.MustCompile(`"validation_url"\s*:\s*("(?:[^"\\]|\\.)*")`)
)

func extractAgyOAuthURL(raw []byte) string {
	if m := reOSC8URL.FindSubmatch(raw); len(m) == 2 {
		u := strings.TrimSpace(string(m[1]))
		if strings.Contains(u, "state=") {
			return u
		}
	}
	clean := reANSI.ReplaceAllString(string(raw), "")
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

var agyOAuthTokenNames = []string{
	"antigravity-oauth-token-unified",
	"antigravity-oauth-token",
}

const agyUnifiedSessionMarker = "antigravity-oauth-token-unified-session"

type agyBackedUpFile struct {
	path string
	data []byte
}

type agyAuthSession struct {
	cmd       *exec.Cmd
	ptmx      *os.File
	url       string
	cancel    context.CancelFunc
	prevFiles []agyBackedUpFile

	mu        sync.Mutex
	buf       bytes.Buffer
	notify    chan struct{}
	closed    bool
	succeeded bool
}

func (s *agyAuthSession) appendOutput(p []byte) {
	s.mu.Lock()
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

func (s *agyAuthSession) snapshotBuf() ([]byte, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]byte, s.buf.Len())
	copy(cp, s.buf.Bytes())
	return cp, s.notify
}

func (s *agyAuthSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	prevFiles := s.prevFiles
	succeeded := s.succeeded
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
	// If re-login was cancelled or failed before writing a new token, restore the previous OAuth files safely.
	if !succeeded && len(prevFiles) > 0 {
		for _, bf := range prevFiles {
			if _, err := os.Stat(bf.path); err != nil {
				_ = os.MkdirAll(filepath.Dir(bf.path), 0o700)
				_ = os.WriteFile(bf.path, bf.data, 0o600)
			}
		}
	}
}

type AgyDriver struct {
	slot        SlotConfig
	binPath     string
	execTimeout time.Duration

	authMu  sync.Mutex
	session *agyAuthSession
}

func NewAgyDriver(slot SlotConfig, execTimeout time.Duration) *AgyDriver {
	return &AgyDriver{
		slot:        slot,
		binPath:     envOr("AGY_PATH", "/usr/local/bin/agy"),
		execTimeout: execTimeout,
	}
}

func (d *AgyDriver) ProviderName() string {
	return "antigravity"
}

func (d *AgyDriver) env() []string {
	return slotEnv(d.slot.Home, d.slot.ProxyURL)
}

func (d *AgyDriver) authDir() string {
	return filepath.Join(d.slot.Home, ".gemini", "antigravity-cli")
}

func (d *AgyDriver) existingAuthPath() string {
	dir := d.authDir()
	for _, name := range agyOAuthTokenNames {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && info.Size() > 2 {
			return p
		}
	}
	return ""
}

func (d *AgyDriver) authFileExists() bool {
	return d.existingAuthPath() != ""
}

func isRateLimitText(lower string) bool {
	return strings.Contains(lower, "http 429") ||
		strings.Contains(lower, "429 too many") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "rate limited")
}

func isTransientNetworkText(lower string) bool {
	return strings.Contains(lower, "eof") ||
		strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "deadline exceeded") ||
		strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "no such host") ||
		strings.Contains(lower, "dial tcp") ||
		strings.Contains(lower, "read tcp") ||
		strings.Contains(lower, "write tcp") ||
		strings.Contains(lower, "tls") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "network is unreachable") ||
		strings.Contains(lower, "temporary failure") ||
		strings.Contains(lower, "error sending request") ||
		strings.Contains(lower, "http2") ||
		strings.Contains(lower, "server misbehaving") ||
		strings.Contains(lower, "http 502") ||
		strings.Contains(lower, "http 503") ||
		strings.Contains(lower, "http 504") ||
		strings.Contains(lower, "bad gateway") ||
		strings.Contains(lower, "service unavailable") ||
		strings.Contains(lower, "gateway timeout") ||
		isRateLimitText(lower)
}

func (d *AgyDriver) readEmail() string {
	p := d.existingAuthPath()
	if p == "" {
		return ""
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	var meta struct {
		IDTokenEmail string `json:"id_token_email"`
		Email        string `json:"email"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	if e := strings.TrimSpace(meta.IDTokenEmail); e != "" {
		return e
	}
	return strings.TrimSpace(meta.Email)
}

func (d *AgyDriver) FetchUsage(parent context.Context) UsageSnapshot {
	ctx, cancel := context.WithTimeout(parent, d.execTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, d.binPath, "usage", "--json")
	cmd.Env = d.env()
	cmd.Dir = d.slot.Home
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	startedAt := time.Now()
	err := cmd.Run()
	now := time.Now().UTC().Format(time.RFC3339)
	logs := d.pruneLogs()

	combined := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
	if err != nil {
		snap := UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Email:       d.readEmail(),
			UpdatedAt:   now,
		}
		lower := strings.ToLower(combined)
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			snap.Status = "error"
			snap.Error = "timeout running agy usage"
		case strings.Contains(lower, "eligibility check failed") &&
			strings.Contains(lower, "verify your account to continue"):
			snap.Status = "error"
			snap.Error = truncate(firstLine(combined), 400)
			snap.VerificationURL = agyVerificationURL(logs, startedAt)
		case isTransientNetworkText(lower):
			snap.Status = "error"
			snap.Error = truncate(firstLine(combined), 400)
		case !d.authFileExists() ||
			strings.Contains(lower, "please sign in") ||
			strings.Contains(lower, "not logged in") ||
			strings.Contains(lower, "sign in to view") ||
			strings.Contains(lower, "authentication required"):
			snap.Status = "unauthenticated"
			snap.Error = "not signed in"
		default:
			snap.Status = "error"
			if combined != "" {
				snap.Error = truncate(firstLine(combined), 400)
			} else {
				snap.Error = err.Error()
			}
		}
		return snap
	}

	var parsed agyRawOutput
	if jerr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &parsed); jerr != nil {
		return UsageSnapshot{
			AccountID:   d.slot.ID,
			AccountName: d.slot.Label,
			Harness:     d.slot.Harness,
			Provider:    d.ProviderName(),
			Status:      "error",
			Error:       "invalid JSON from agy usage",
			UpdatedAt:   now,
		}
	}

	summary, groups := extractAgyLimits(parsed.Command.Data.Groups)
	return UsageSnapshot{
		AccountID:   d.slot.ID,
		AccountName: d.slot.Label,
		Harness:     d.slot.Harness,
		Provider:    d.ProviderName(),
		Email:       d.readEmail(),
		Status:      "ok",
		UpdatedAt:   now,
		Limits:      summary,
		Groups:      groups,
	}
}

func parseAgyModelsOutput(raw string) []ModelInfo {
	var out []ModelInfo
	seen := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(strings.ToLower(line), "fetching ") {
			continue
		}
		var id, name string
		if idx := strings.IndexByte(line, '\t'); idx > 0 {
			id = strings.TrimSpace(line[:idx])
			name = strings.TrimSpace(line[idx+1:])
		} else if fields := strings.Fields(line); len(fields) >= 1 {
			id = strings.TrimSpace(fields[0])
			if len(fields) > 1 {
				name = strings.TrimSpace(strings.Join(fields[1:], " "))
			}
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if name == "" {
			name = id
		}
		lid := strings.ToLower(id)
		group := "Claude & GPT"
		switch {
		case strings.Contains(lid, "orchestrator"):
			group = "Orchestrator"
		case strings.HasPrefix(lid, "gemini"):
			group = "Gemini"
		}
		out = append(out, ModelInfo{
			ID:    id,
			Name:  name,
			Group: group,
		})
	}
	return out
}

func (d *AgyDriver) FetchModels(parent context.Context) ([]ModelInfo, error) {
	if !d.authFileExists() {
		return nil, errors.New("not signed in")
	}
	ctx, cancel := context.WithTimeout(parent, d.execTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, d.binPath, "models")
	cmd.Env = d.env()
	cmd.Dir = d.slot.Home
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		combined := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
		if combined != "" {
			return nil, errors.New(truncate(firstLine(combined), 240))
		}
		return nil, err
	}
	models := parseAgyModelsOutput(stdout.String())
	if len(models) == 0 {
		return nil, errors.New("agy models returned empty list")
	}
	return models, nil
}

func extractAgyLimits(rawGroups []agyGroup) (LimitsSummary, []UsageGroup) {
	var out LimitsSummary
	var groups []UsageGroup
	for _, g := range rawGroups {
		lname := strings.ToLower(g.Name)
		gl := &GroupLimits{}
		ug := UsageGroup{
			Name:        g.Name,
			Description: g.Description,
		}
		for _, b := range g.Buckets {
			lb := LimitBucket{
				ID:                b.ID,
				Name:              b.Name,
				Window:            b.Window,
				RemainingFraction: clamp01(b.RemainingFraction),
				RemainingPercent:  int(math.Round(clamp01(b.RemainingFraction) * 100)),
				ResetTime:         b.ResetTime,
				Description:       b.Description,
			}
			ug.Buckets = append(ug.Buckets, lb)
			lbCopy := lb
			win := strings.ToLower(b.Window)
			bid := strings.ToLower(b.ID)
			switch {
			case win == "5h" || strings.Contains(bid, "5h"):
				gl.FiveHour = &lbCopy
			case win == "weekly" || strings.Contains(bid, "weekly"):
				gl.Weekly = &lbCopy
			}
		}
		groups = append(groups, ug)
		if strings.Contains(lname, "gemini") {
			out.Gemini = gl
		} else if out.ThirdParty == nil {
			out.ThirdParty = gl
		}
	}
	if out.Gemini != nil && (out.Gemini.FiveHour != nil || out.Gemini.Weekly != nil) {
		out.Primary = out.Gemini
	} else if out.ThirdParty != nil {
		out.Primary = out.ThirdParty
	}
	return out, groups
}

type agyLogFile struct {
	path string
	mod  time.Time
	size int64
}

func agyVerificationURL(logs []agyLogFile, startedAt time.Time) string {
	const maxLogBytes = 1 << 20
	for _, entry := range logs {
		// Ignore logs from before this poll (the vault may have held a different account).
		if entry.mod.Before(startedAt) || !strings.HasSuffix(entry.path, ".log") {
			continue
		}
		f, err := os.Open(entry.path)
		if err != nil {
			continue
		}
		// The verification response is logged during this command, near the end.
		size := min(entry.size, maxLogBytes)
		raw, err := io.ReadAll(io.NewSectionReader(f, entry.size-size, size))
		_ = f.Close()
		if err != nil {
			continue
		}
		matches := reAgyValidationURL.FindAllSubmatch(raw, -1)
		for i := len(matches) - 1; i >= 0; i-- {
			var link string
			if json.Unmarshal(matches[i][1], &link) != nil {
				continue
			}
			u, err := url.Parse(link)
			if err == nil && u.Scheme == "https" && strings.EqualFold(u.Host, "accounts.google.com") && u.User == nil && strings.HasPrefix(u.Path, "/") {
				return link
			}
		}
	}
	return ""
}

func (d *AgyDriver) pruneLogs() []agyLogFile {
	logDir := filepath.Join(d.slot.Home, ".gemini", "antigravity-cli", "log")
	entries, err := os.ReadDir(logDir)
	if err != nil {
		return nil
	}
	var files []agyLogFile
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, agyLogFile{
			path: filepath.Join(logDir, e.Name()),
			mod:  info.ModTime(),
			size: info.Size(),
		})
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].mod.After(files[j].mod)
	})
	keep := min(2, len(files))
	for _, entry := range files[keep:] {
		_ = os.Remove(entry.path)
	}
	return files[:keep]
}

func (d *AgyDriver) CancelAuth() {
	d.authMu.Lock()
	sess := d.session
	d.session = nil
	d.authMu.Unlock()
	if sess != nil {
		sess.close()
	}
}

func (d *AgyDriver) StartAuth(reqCtx context.Context) (AuthStartResult, error) {
	d.CancelAuth()
	_ = os.MkdirAll(d.slot.Home, 0o700)

	// For re-login on an already-authenticated account, temporarily move aside existing OAuth files
	// (both unified and legacy formats) so `agy` enters the fresh Google OAuth URL flow;
	// if cancelled, close() restores them untouched.
	authDir := d.authDir()
	var prevFiles []agyBackedUpFile
	for _, name := range append(append([]string(nil), agyOAuthTokenNames...), agyUnifiedSessionMarker) {
		p := filepath.Join(authDir, name)
		if raw, rerr := os.ReadFile(p); rerr == nil {
			prevFiles = append(prevFiles, agyBackedUpFile{path: p, data: raw})
			_ = os.Remove(p)
		}
	}
	restorePrev := func() {
		for _, bf := range prevFiles {
			_ = os.MkdirAll(filepath.Dir(bf.path), 0o700)
			_ = os.WriteFile(bf.path, bf.data, 0o600)
		}
	}

	ptmx, slave, err := openPTY(40, 1024)
	if err != nil {
		restorePrev()
		return AuthStartResult{}, err
	}

	sessCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	cmd := exec.CommandContext(sessCtx, d.binPath)
	cmd.Env = d.env()
	cmd.Dir = d.slot.Home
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
		restorePrev()
		return AuthStartResult{}, fmt.Errorf("start agy: %w", err)
	}
	_ = slave.Close()

	sess := &agyAuthSession{
		cmd:       cmd,
		ptmx:      ptmx,
		cancel:    cancel,
		prevFiles: prevFiles,
		notify:    make(chan struct{}),
	}

	go func() {
		tmp := make([]byte, 4096)
		for {
			n, rerr := ptmx.Read(tmp)
			if n > 0 {
				sess.appendOutput(tmp[:n])
			}
			if rerr != nil {
				return
			}
		}
	}()

	go func() {
		<-sessCtx.Done()
		d.authMu.Lock()
		if d.session == sess {
			d.session = nil
		}
		d.authMu.Unlock()
		sess.close()
	}()

	waitCtx, waitCancel := context.WithTimeout(reqCtx, 20*time.Second)
	defer waitCancel()

	sentEnter := false
	for {
		raw, ch := sess.snapshotBuf()
		if u := extractAgyOAuthURL(raw); u != "" {
			clean := strings.ToLower(reANSI.ReplaceAllString(string(raw), " "))
			if strings.Contains(clean, "authorization code") || strings.Contains(clean, "paste it below") {
				sess.url = u
				d.authMu.Lock()
				d.session = sess
				d.authMu.Unlock()
				return AuthStartResult{
					URL:       u,
					InputKind: "code",
					Hint:      "Sign in with Google and paste the authorization code.",
				}, nil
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
			raw2, _ := sess.snapshotBuf()
			if u := extractAgyOAuthURL(raw2); u != "" && sentEnter {
				sess.url = u
				d.authMu.Lock()
				d.session = sess
				d.authMu.Unlock()
				return AuthStartResult{
					URL:       u,
					InputKind: "code",
					Hint:      "Sign in with Google and paste the authorization code.",
				}, nil
			}
		case <-waitCtx.Done():
			rawFinal, _ := sess.snapshotBuf()
			sess.close()
			return AuthStartResult{}, fmt.Errorf("timed out waiting for OAuth URL (%s)", stripANSIForLog(rawFinal))
		}
	}
}

func (d *AgyDriver) SubmitAuth(reqCtx context.Context, code string) (UsageSnapshot, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return UsageSnapshot{}, errors.New("authorization code is empty")
	}

	d.authMu.Lock()
	sess := d.session
	d.authMu.Unlock()
	if sess == nil {
		return UsageSnapshot{}, errors.New("no active sign-in session; click Sign in first")
	}

	if _, err := sess.ptmx.Write([]byte(code)); err != nil {
		d.CancelAuth()
		return UsageSnapshot{}, fmt.Errorf("write code to agy: %w", err)
	}
	time.Sleep(180 * time.Millisecond)
	if _, err := sess.ptmx.Write([]byte("\r")); err != nil {
		d.CancelAuth()
		return UsageSnapshot{}, fmt.Errorf("confirm code in agy: %w", err)
	}

	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-reqCtx.Done():
			return UsageSnapshot{}, reqCtx.Err()
		case <-time.After(1200 * time.Millisecond):
		}

		snap := d.FetchUsage(reqCtx)
		if snap.Status == "ok" {
			sess.mu.Lock()
			sess.succeeded = true
			sess.mu.Unlock()
			d.CancelAuth()
			return snap, nil
		}

		raw, _ := sess.snapshotBuf()
		lower := strings.ToLower(reANSI.ReplaceAllString(string(raw), " "))
		if strings.Contains(lower, "invalid_grant") ||
			strings.Contains(lower, "failed to exchange") ||
			strings.Contains(lower, "authentication failed") {
			d.CancelAuth()
			return snap, fmt.Errorf("OAuth failed: %s", stripANSIForLog(raw))
		}
	}

	raw, _ := sess.snapshotBuf()
	d.CancelAuth()
	return UsageSnapshot{}, fmt.Errorf("sign-in did not complete in time (%s)", stripANSIForLog(raw))
}
