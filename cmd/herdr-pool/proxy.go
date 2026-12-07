package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	proxySlowThresholdMs = 600
	proxyCheckTimeout    = 10 * time.Second
)

type ProxyEntry struct {
	ID        string `json:"id"`
	Label     string `json:"label,omitempty"`
	URL       string `json:"url"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	Username  string `json:"username,omitempty"`
	HasAuth   bool   `json:"has_auth,omitempty"`
	Status    string `json:"status"` // "unchecked" | "ok" | "slow" | "error"
	ExitIP    string `json:"exit_ip,omitempty"`
	Country   string `json:"country,omitempty"`
	PingMs    int    `json:"ping_ms,omitempty"`
	LastError string `json:"last_error,omitempty"`
	CheckedAt string `json:"checked_at,omitempty"`
	CreatedAt string `json:"created_at"`
}

type parsedProxy struct {
	URL      string
	Host     string
	Port     int
	Username string
	HasAuth  bool
}

func isValidPortStr(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

// parseSocks5Proxy accepts common SOCKS5 formats:
//   - socks5://[user:pass@]host:port
//   - socks5h://[user:pass@]host:port
//   - [user:pass@]host:port
//   - host:port:user:pass
//   - user:pass:host:port
func parseSocks5Proxy(raw string) (parsedProxy, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return parsedProxy{}, errors.New("proxy address is empty")
	}

	if strings.Contains(s, "://") {
		idx := strings.Index(s, "://")
		scheme := strings.ToLower(strings.TrimSpace(s[:idx]))
		if scheme != "socks5" && scheme != "socks5h" {
			return parsedProxy{}, fmt.Errorf("unsupported proxy scheme %q (only socks5:// is supported)", scheme)
		}
		s = "socks5://" + s[idx+3:]
	} else {
		// Handle host:port:user:pass or user:pass:host:port (even if password contains '@').
		if !strings.Contains(s, "[") {
			parts := strings.Split(s, ":")
			if len(parts) == 4 {
				if _, ok := isValidPortStr(parts[1]); ok && parts[0] != "" && !strings.Contains(parts[0], "@") {
					u := &url.URL{
						Scheme: "socks5",
						User:   url.UserPassword(parts[2], parts[3]),
						Host:   net.JoinHostPort(parts[0], parts[1]),
					}
					s = u.String()
				} else if _, ok := isValidPortStr(parts[3]); ok && parts[2] != "" && !strings.Contains(parts[2], "@") {
					u := &url.URL{
						Scheme: "socks5",
						User:   url.UserPassword(parts[0], parts[1]),
						Host:   net.JoinHostPort(parts[2], parts[3]),
					}
					s = u.String()
				}
			}
		}
		if !strings.HasPrefix(s, "socks5://") {
			s = "socks5://" + s
		}
	}

	u, err := url.Parse(s)
	if err != nil {
		return parsedProxy{}, fmt.Errorf("invalid socks5 proxy URL: %w", err)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return parsedProxy{}, errors.New("proxy host is missing")
	}
	portStr := strings.TrimSpace(u.Port())
	port, ok := isValidPortStr(portStr)
	if !ok {
		return parsedProxy{}, errors.New("proxy port is missing or invalid (expected 1..65535)")
	}

	canonical := &url.URL{
		Scheme: "socks5",
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
	}
	var username string
	var hasAuth bool
	if u.User != nil {
		username = u.User.Username()
		pass, hasPass := u.User.Password()
		if username != "" || hasPass {
			hasAuth = true
			if hasPass {
				canonical.User = url.UserPassword(username, pass)
			} else {
				canonical.User = url.User(username)
			}
		}
	}

	return parsedProxy{
		URL:      canonical.String(),
		Host:     host,
		Port:     port,
		Username: username,
		HasAuth:  hasAuth,
	}, nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

// containerProxyURL rewrites host loopback proxy addresses so rootless Podman containers
// can reach a SOCKS5 listener running on the host via host.containers.internal.
func containerProxyURL(rawURL string) (string, bool) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL, false
	}
	if strings.EqualFold(u.Scheme, "socks5h") {
		u.Scheme = "socks5"
	}
	if isLoopbackHost(u.Hostname()) {
		port := u.Port()
		if port != "" {
			u.Host = net.JoinHostPort("host.containers.internal", port)
		} else {
			u.Host = "host.containers.internal"
		}
		return u.String(), true
	}
	return u.String(), false
}

func nextProxyID(proxies []ProxyEntry) string {
	used := map[int]bool{}
	for _, pr := range proxies {
		if strings.HasPrefix(pr.ID, "proxy-") {
			if n, err := strconv.Atoi(strings.TrimPrefix(pr.ID, "proxy-")); err == nil && n > 0 {
				used[n] = true
			}
		}
	}
	for n := 1; ; n++ {
		if !used[n] {
			return fmt.Sprintf("proxy-%d", n)
		}
	}
}

func findProxyByID(proxies []ProxyEntry, id string) (ProxyEntry, int, bool) {
	id = strings.TrimSpace(id)
	for i, pr := range proxies {
		if pr.ID == id {
			return pr, i, true
		}
	}
	return ProxyEntry{}, -1, false
}

type proxyProbeResult struct {
	ExitIP  string
	Country string
	PingMs  int
	Err     error
}

type probeEndpoint struct {
	name  string
	url   string
	parse func([]byte) (ip, country string, err error)
}

var proxyProbeEndpoints = []probeEndpoint{
	{
		name: "cloudflare",
		url:  "https://cloudflare.com/cdn-cgi/trace",
		parse: func(body []byte) (string, string, error) {
			var ip, loc string
			for _, line := range strings.Split(string(body), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "ip=") {
					ip = strings.TrimSpace(strings.TrimPrefix(line, "ip="))
				} else if strings.HasPrefix(line, "loc=") {
					loc = strings.TrimSpace(strings.TrimPrefix(line, "loc="))
				}
			}
			if net.ParseIP(ip) == nil {
				return "", "", errors.New("invalid IP from cloudflare trace")
			}
			return ip, loc, nil
		},
	},
	{
		name: "ip-api",
		url:  "http://ip-api.com/json/?fields=status,query,countryCode",
		parse: func(body []byte) (string, string, error) {
			var resp struct {
				Status      string `json:"status"`
				Query       string `json:"query"`
				CountryCode string `json:"countryCode"`
			}
			if err := json.Unmarshal(body, &resp); err != nil {
				return "", "", err
			}
			ip := strings.TrimSpace(resp.Query)
			if net.ParseIP(ip) == nil {
				return "", "", errors.New("invalid IP from ip-api")
			}
			return ip, strings.TrimSpace(resp.CountryCode), nil
		},
	},
	{
		name: "ifconfig.me",
		url:  "https://ifconfig.me/ip",
		parse: func(body []byte) (string, string, error) {
			ip := strings.TrimSpace(string(body))
			if net.ParseIP(ip) == nil {
				return "", "", errors.New("invalid IP from ifconfig.me")
			}
			return ip, "", nil
		},
	},
}

func probeSingleEndpoint(ctx context.Context, proxyURL *url.URL, ep probeEndpoint) proxyProbeResult {
	dialer := &net.Dialer{
		Timeout: 6 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyURL(proxyURL),
		DialContext:           dialer.DialContext,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   6 * time.Second,
		ResponseHeaderTimeout: 7 * time.Second,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   proxyCheckTimeout,
	}

	var wroteReq time.Time
	var firstByte time.Time
	trace := &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil && wroteReq.IsZero() {
				wroteReq = time.Now()
			}
		},
		GotFirstResponseByte: func() {
			if firstByte.IsZero() {
				firstByte = time.Now()
			}
		},
	}

	reqStart := time.Now()
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, ep.url, nil)
	if err != nil {
		return proxyProbeResult{Err: err}
	}
	req.Header.Set("User-Agent", "herdr-pool/1.0")
	req.Header.Set("Accept", "application/json, text/plain")

	resp, err := client.Do(req)
	if err != nil {
		return proxyProbeResult{Err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return proxyProbeResult{Err: fmt.Errorf("%s returned HTTP %d", ep.name, resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if err != nil {
		return proxyProbeResult{Err: err}
	}
	ip, country, err := ep.parse(body)
	if err != nil {
		return proxyProbeResult{Err: err}
	}

	var pingDur time.Duration
	if !wroteReq.IsZero() && !firstByte.IsZero() && firstByte.After(wroteReq) {
		pingDur = firstByte.Sub(wroteReq)
	} else if !firstByte.IsZero() && firstByte.After(reqStart) {
		pingDur = firstByte.Sub(reqStart)
	} else {
		pingDur = time.Since(reqStart)
	}
	pingMs := int(pingDur.Milliseconds())
	if pingMs < 1 {
		pingMs = 1
	}

	return proxyProbeResult{
		ExitIP:  ip,
		Country: strings.ToUpper(country),
		PingMs:  pingMs,
	}
}

func summarizeProxyError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "username/password authentication failed") ||
		strings.Contains(lower, "no acceptable authentication methods") ||
		strings.Contains(lower, "authentication"):
		return "SOCKS5 auth failed"
	case strings.Contains(lower, "connection refused"):
		return "connection refused"
	case strings.Contains(lower, "no such host"):
		return "host not found"
	case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out"):
		return "timeout"
	case strings.Contains(lower, "network is unreachable"):
		return "network unreachable"
	case strings.Contains(lower, "connection reset"):
		return "connection reset"
	case strings.Contains(lower, "eof"):
		return "unexpected EOF"
	default:
		if len(msg) > 96 {
			return msg[:96] + "..."
		}
		return msg
	}
}

func checkSocks5Proxy(parent context.Context, entry ProxyEntry) ProxyEntry {
	now := time.Now().UTC().Format(time.RFC3339)
	entry.CheckedAt = now

	parsed, err := url.Parse(entry.URL)
	if err != nil {
		entry.Status = "error"
		entry.ExitIP = ""
		entry.Country = ""
		entry.PingMs = 0
		entry.LastError = summarizeProxyError(err)
		return entry
	}
	if strings.EqualFold(parsed.Scheme, "socks5h") {
		parsed.Scheme = "socks5"
	}

	ctx, cancel := context.WithTimeout(parent, proxyCheckTimeout)
	defer cancel()

	ch := make(chan proxyProbeResult, len(proxyProbeEndpoints))
	for _, ep := range proxyProbeEndpoints {
		ep := ep
		go func() {
			ch <- probeSingleEndpoint(ctx, parsed, ep)
		}()
	}

	var firstErr error
	for i := 0; i < len(proxyProbeEndpoints); i++ {
		res := <-ch
		if res.Err == nil && res.ExitIP != "" {
			cancel()
			entry.ExitIP = res.ExitIP
			entry.Country = res.Country
			entry.PingMs = res.PingMs
			entry.LastError = ""
			if res.PingMs <= proxySlowThresholdMs {
				entry.Status = "ok"
			} else {
				entry.Status = "slow"
			}
			return entry
		}
		if firstErr == nil && res.Err != nil {
			firstErr = res.Err
		}
	}

	entry.Status = "error"
	entry.ExitIP = ""
	entry.Country = ""
	entry.PingMs = 0
	if firstErr != nil {
		entry.LastError = summarizeProxyError(firstErr)
	} else {
		entry.LastError = "proxy check failed"
	}
	return entry
}

func cmdProxy(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool proxy <list|add|edit|remove|check> ...")
	}
	switch args[0] {
	case "list", "ls":
		cmdProxyList(p)
	case "add":
		cmdProxyAdd(p, args[1:])
	case "edit", "update", "set":
		cmdProxyEdit(p, args[1:])
	case "remove", "rm", "delete":
		cmdProxyRemove(p, args[1:])
	case "check":
		cmdProxyCheck(p, args[1:])
	default:
		fatal("unknown proxy subcommand %q (expected: list, add, edit, remove, check)", args[0])
	}
}

func cmdProxyList(p Paths) {
	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdProxyAdd(p Paths, args []string) {
	rawSpec := ""
	flagArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		rawSpec = args[0]
		flagArgs = args[1:]
	}

	fs := flag.NewFlagSet("proxy add", flag.ExitOnError)
	labelFlag := fs.String("label", "", "optional label for the proxy")
	noCheck := fs.Bool("no-check", false, "skip initial IP and ping check")
	_ = fs.Parse(flagArgs)

	if rawSpec == "" && fs.NArg() > 0 {
		rawSpec = fs.Arg(0)
	}
	if strings.TrimSpace(rawSpec) == "" {
		fatal("usage: herdr-pool proxy add <socks5://[user:pass@]host:port> [--label NAME] [--no-check]")
	}

	parsed, err := parseSocks5Proxy(rawSpec)
	if err != nil {
		fatal("%v", err)
	}

	var added ProxyEntry
	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		for _, existing := range reg.Proxies {
			if existing.URL == parsed.URL {
				return fmt.Errorf("proxy %s:%d is already in the pool (%s)", parsed.Host, parsed.Port, existing.ID)
			}
		}
		id := nextProxyID(reg.Proxies)
		added = ProxyEntry{
			ID:        id,
			Label:     strings.TrimSpace(*labelFlag),
			URL:       parsed.URL,
			Host:      parsed.Host,
			Port:      parsed.Port,
			Username:  parsed.Username,
			HasAuth:   parsed.HasAuth,
			Status:    "unchecked",
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		}
		reg.Proxies = append(reg.Proxies, added)
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}

	if !*noCheck {
		checked := checkSocks5Proxy(context.Background(), added)
		err = p.withLock(func() error {
			reg, err := loadRegistry(p)
			if err != nil {
				return err
			}
			if _, idx, ok := findProxyByID(reg.Proxies, checked.ID); ok {
				reg.Proxies[idx].Status = checked.Status
				reg.Proxies[idx].ExitIP = checked.ExitIP
				reg.Proxies[idx].Country = checked.Country
				reg.Proxies[idx].PingMs = checked.PingMs
				reg.Proxies[idx].LastError = checked.LastError
				reg.Proxies[idx].CheckedAt = checked.CheckedAt
				added = reg.Proxies[idx]
				if err := saveRegistry(p, reg); err != nil {
					return err
				}
			}
			st, err = computeCurrentStatus(p, reg)
			return err
		})
		if err != nil {
			fatal("%v", err)
		}
	}

	printJSON(map[string]any{
		"added":      added,
		"harnesses":  st.Harnesses,
		"containers": st.Containers,
		"accounts":   st.Accounts,
		"proxies":    st.Proxies,
	})
}

type proxyEditResult struct {
	Updated          ProxyEntry
	URLChanged       bool
	AffectedAccounts int
	AffectedProfiles int
}

func applyProxyEdit(p Paths, reg *Registry, targetID, rawSpec string, setLabel bool, newLabel string) (proxyEditResult, error) {
	targetID = strings.TrimSpace(targetID)
	rawSpec = strings.TrimSpace(rawSpec)
	if targetID == "" {
		return proxyEditResult{}, errors.New("proxy id is required")
	}
	if rawSpec == "" && !setLabel {
		return proxyEditResult{}, errors.New("nothing to update: pass a new proxy address and/or --label")
	}

	_, idx, ok := findProxyByID(reg.Proxies, targetID)
	if !ok {
		return proxyEditResult{}, fmt.Errorf("proxy %q not found", targetID)
	}

	cur := reg.Proxies[idx]
	urlChanged := false
	if rawSpec != "" {
		parsed, err := parseSocks5Proxy(rawSpec)
		if err != nil {
			return proxyEditResult{}, err
		}
		for i, existing := range reg.Proxies {
			if i == idx {
				continue
			}
			if existing.URL == parsed.URL {
				return proxyEditResult{}, fmt.Errorf("proxy %s:%d is already in the pool (%s)", parsed.Host, parsed.Port, existing.ID)
			}
		}
		if cur.URL != parsed.URL {
			urlChanged = true
			cur.URL = parsed.URL
			cur.Host = parsed.Host
			cur.Port = parsed.Port
			cur.Username = parsed.Username
			cur.HasAuth = parsed.HasAuth
			cur.Status = "unchecked"
			cur.ExitIP = ""
			cur.Country = ""
			cur.PingMs = 0
			cur.LastError = ""
			cur.CheckedAt = ""
		}
	}
	if setLabel {
		cur.Label = strings.TrimSpace(newLabel)
	}
	reg.Proxies[idx] = cur

	affectedAccounts := 0
	for _, a := range reg.Accounts {
		if a.ProxyID == targetID {
			affectedAccounts++
		}
	}
	affectedProfiles := 0
	for _, pr := range listProfiles(p) {
		if pr.SandboxProxy == targetID {
			affectedProfiles++
		}
	}

	return proxyEditResult{
		Updated:          cur,
		URLChanged:       urlChanged,
		AffectedAccounts: affectedAccounts,
		AffectedProfiles: affectedProfiles,
	}, nil
}

func cmdProxyEdit(p Paths, args []string) {
	// Accept positional args before or after flags:
	//   herdr-pool proxy edit <proxy-id> [socks5://...] [--url=...] [--label=NAME] [--no-check]
	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--label" || a == "-label" || a == "--url" || a == "-url" {
			flagArgs = append(flagArgs, a)
			if i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
			continue
		}
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
		} else {
			positional = append(positional, a)
		}
	}

	fs := flag.NewFlagSet("proxy edit", flag.ExitOnError)
	urlFlag := fs.String("url", "", "new SOCKS5 proxy address")
	labelFlag := fs.String("label", "", "new label for the proxy (empty string clears label)")
	noCheck := fs.Bool("no-check", false, "skip IP and ping re-check after updating URL")
	_ = fs.Parse(flagArgs)

	setLabel := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "label" {
			setLabel = true
		}
	})

	targetID := ""
	rawSpec := strings.TrimSpace(*urlFlag)
	if len(positional) >= 1 {
		targetID = strings.TrimSpace(positional[0])
	}
	if rawSpec == "" && len(positional) >= 2 {
		rawSpec = strings.TrimSpace(positional[1])
	}
	if targetID == "" || (rawSpec == "" && !setLabel) {
		fatal("usage: herdr-pool proxy edit <proxy-id> <socks5://[user:pass@]host:port> [--label NAME] [--no-check]")
	}

	var editRes proxyEditResult
	var reconciled bool
	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		res, err := applyProxyEdit(p, &reg, targetID, rawSpec, setLabel, *labelFlag)
		if err != nil {
			return err
		}
		editRes = res
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		if res.URLChanged && res.AffectedAccounts > 0 {
			st, err = reconcile(p, reg)
			reconciled = err == nil
		} else {
			st, err = computeCurrentStatus(p, reg)
		}
		return err
	})
	if err != nil {
		fatal("%v", err)
	}

	updated := editRes.Updated
	if editRes.URLChanged && !*noCheck {
		checked := checkSocks5Proxy(context.Background(), updated)
		err = p.withLock(func() error {
			reg, err := loadRegistry(p)
			if err != nil {
				return err
			}
			if _, idx, ok := findProxyByID(reg.Proxies, checked.ID); ok {
				reg.Proxies[idx].Status = checked.Status
				reg.Proxies[idx].ExitIP = checked.ExitIP
				reg.Proxies[idx].Country = checked.Country
				reg.Proxies[idx].PingMs = checked.PingMs
				reg.Proxies[idx].LastError = checked.LastError
				reg.Proxies[idx].CheckedAt = checked.CheckedAt
				updated = reg.Proxies[idx]
				if err := saveRegistry(p, reg); err != nil {
					return err
				}
			}
			st, err = computeCurrentStatus(p, reg)
			return err
		})
		if err != nil {
			fatal("%v", err)
		}
	}

	printJSON(map[string]any{
		"updated":           updated,
		"url_changed":       editRes.URLChanged,
		"affected_accounts": editRes.AffectedAccounts,
		"affected_profiles": editRes.AffectedProfiles,
		"reconciled":        reconciled,
		"harnesses":         st.Harnesses,
		"containers":        st.Containers,
		"accounts":          st.Accounts,
		"proxies":           st.Proxies,
	})
}

func cmdProxyRemove(p Paths, args []string) {
	fs := flag.NewFlagSet("proxy remove", flag.ExitOnError)
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fatal("usage: herdr-pool proxy remove <proxy-id>")
	}
	targetID := strings.TrimSpace(fs.Arg(0))

	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		found := false
		next := make([]ProxyEntry, 0, len(reg.Proxies))
		for _, pr := range reg.Proxies {
			if pr.ID == targetID {
				found = true
				continue
			}
			next = append(next, pr)
		}
		if !found {
			return fmt.Errorf("proxy %q not found", targetID)
		}
		reg.Proxies = next

		affectedAccounts := false
		for i := range reg.Accounts {
			if reg.Accounts[i].ProxyID == targetID {
				reg.Accounts[i].ProxyID = ""
				affectedAccounts = true
			}
		}
		if reg.Defaults.SandboxProxy == targetID {
			reg.Defaults.SandboxProxy = SandboxProxySameAsAccount
		}
		for k, sp := range reg.Spaces {
			if sp.SandboxProxy == targetID {
				sp.SandboxProxy = "inherit"
			}
			for pid, pv := range sp.ProfileProxies {
				if pv == targetID {
					delete(sp.ProfileProxies, pid)
				}
			}
			reg.Spaces[k] = sp
		}
		for _, pr := range listProfiles(p) {
			if pr.SandboxProxy == targetID {
				meta := ProfileMeta{
					Harness:      pr.Harness,
					Name:         pr.Name,
					SystemPrompt: pr.SystemPrompt,
					Enabled:      pr.Enabled,
					SandboxProxy: SandboxProxySameAsAccount,
					ExtraROPaths: pr.ExtraROPaths,
					CreatedAt:    pr.CreatedAt,
				}
				_ = saveProfileMeta(pr.Path, meta)
			}
		}
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		if affectedAccounts {
			st, err = reconcile(p, reg)
		} else {
			st, err = computeCurrentStatus(p, reg)
		}
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdProxyCheck(p Paths, args []string) {
	targetID := ""
	flagArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		targetID = strings.TrimSpace(args[0])
		flagArgs = args[1:]
	}

	fs := flag.NewFlagSet("proxy check", flag.ExitOnError)
	checkAll := fs.Bool("all", false, "check all proxies in the pool")
	_ = fs.Parse(flagArgs)

	if targetID == "" && fs.NArg() > 0 {
		targetID = strings.TrimSpace(fs.Arg(0))
	}

	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}

	var targets []ProxyEntry
	if targetID != "" && !*checkAll {
		pr, _, ok := findProxyByID(reg.Proxies, targetID)
		if !ok {
			fatal("proxy %q not found", targetID)
		}
		targets = []ProxyEntry{pr}
	} else {
		targets = append([]ProxyEntry(nil), reg.Proxies...)
	}

	results := make(map[string]ProxyEntry, len(targets))
	if len(targets) > 0 {
		var mu sync.Mutex
		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for _, pr := range targets {
			pr := pr
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				res := checkSocks5Proxy(context.Background(), pr)
				mu.Lock()
				results[res.ID] = res
				mu.Unlock()
			}()
		}
		wg.Wait()
	}

	var checkedList []ProxyEntry
	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		changed := false
		for i := range reg.Proxies {
			if res, ok := results[reg.Proxies[i].ID]; ok {
				reg.Proxies[i].Status = res.Status
				reg.Proxies[i].ExitIP = res.ExitIP
				reg.Proxies[i].Country = res.Country
				reg.Proxies[i].PingMs = res.PingMs
				reg.Proxies[i].LastError = res.LastError
				reg.Proxies[i].CheckedAt = res.CheckedAt
				checkedList = append(checkedList, reg.Proxies[i])
				changed = true
			}
		}
		if changed {
			if err := saveRegistry(p, reg); err != nil {
				return err
			}
		}
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}

	sort.Slice(checkedList, func(i, j int) bool { return checkedList[i].ID < checkedList[j].ID })
	printJSON(map[string]any{
		"checked":    checkedList,
		"harnesses":  st.Harnesses,
		"containers": st.Containers,
		"accounts":   st.Accounts,
		"proxies":    st.Proxies,
	})
}
