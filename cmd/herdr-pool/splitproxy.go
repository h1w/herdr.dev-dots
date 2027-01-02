package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	splitProxyMaxConns         = 128
	splitProxyHandshakeTimeout = 10 * time.Second
)

// SplitProxyRouter is a lightweight in-process pure-Go proxy that accepts both
// HTTP/HTTPS CONNECT and SOCKS5h requests on a single ephemeral loopback port.
// Requests whose target hostname matches APIDomains are forwarded through
// AccountProxyURL; all other requests are forwarded through SandboxProxyURL (or direct).
type SplitProxyRouter struct {
	ln                  net.Listener
	apiDomains          []string
	accountProxyURL     string
	sandboxProxyURL     string
	allowDirectLoopback bool // test-only; always false in production
	sem                 chan struct{}
	mu                  sync.Mutex
	conns               map[net.Conn]struct{}
	closed              bool
	closeOnce           sync.Once
}

func startSplitProxyRouter(apiDomains []string, accountProxyURL, sandboxProxyURL string) (*SplitProxyRouter, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen split-proxy: %w", err)
	}
	normDomains := make([]string, 0, len(apiDomains))
	for _, d := range apiDomains {
		d = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d), "."))
		if d != "" {
			normDomains = append(normDomains, d)
		}
	}
	r := &SplitProxyRouter{
		ln:              ln,
		apiDomains:      normDomains,
		accountProxyURL: strings.TrimSpace(accountProxyURL),
		sandboxProxyURL: strings.TrimSpace(sandboxProxyURL),
		sem:             make(chan struct{}, splitProxyMaxConns),
		conns:           make(map[net.Conn]struct{}),
	}
	go r.serve()
	return r, nil
}

func (r *SplitProxyRouter) Port() int {
	if addr, ok := r.ln.Addr().(*net.TCPAddr); ok {
		return addr.Port
	}
	return 0
}

func (r *SplitProxyRouter) Addr() string {
	return r.ln.Addr().String()
}

func (r *SplitProxyRouter) Close() {
	r.closeOnce.Do(func() {
		_ = r.ln.Close()
		r.mu.Lock()
		r.closed = true
		conns := make([]net.Conn, 0, len(r.conns))
		for c := range r.conns {
			conns = append(conns, c)
		}
		r.conns = nil
		r.mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
}

func (r *SplitProxyRouter) trackConn(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		_ = c.Close()
		return false
	}
	r.conns[c] = struct{}{}
	return true
}

func (r *SplitProxyRouter) untrackConn(c net.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.conns, c)
}

func (r *SplitProxyRouter) serve() {
	for {
		c, err := r.ln.Accept()
		if err != nil {
			return
		}
		select {
		case r.sem <- struct{}{}:
			if !r.trackConn(c) {
				<-r.sem
				return
			}
			go func(conn net.Conn) {
				defer func() {
					r.untrackConn(conn)
					<-r.sem
				}()
				r.handleConn(conn)
			}(c)
		default:
			_ = c.Close()
		}
	}
}

func matchesDomainSuffix(host string, domains []string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return false
	}
	for _, d := range domains {
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}

func (r *SplitProxyRouter) routeProxyForHost(host string) string {
	if matchesDomainSuffix(host, r.apiDomains) {
		return r.accountProxyURL
	}
	return r.sandboxProxyURL
}

func isBlockedDirectIP(addr string, allowLoopback bool) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return true
	}
	ip = ip.Unmap().WithZone("")
	if ip.IsLoopback() {
		return !allowLoopback
	}
	return ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsPrivate()
}

func (r *SplitProxyRouter) dialTarget(host string, port int) (net.Conn, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid target port %d", port)
	}
	targetAddr := net.JoinHostPort(host, strconv.Itoa(port))
	proxyURL := r.routeProxyForHost(host)
	if proxyURL == "" {
		d := net.Dialer{
			Timeout: 12 * time.Second,
			Control: func(_, address string, _ syscall.RawConn) error {
				if isBlockedDirectIP(address, r.allowDirectLoopback) {
					return fmt.Errorf("direct connection to %s is blocked", address)
				}
				return nil
			},
		}
		return d.Dial("tcp", targetAddr)
	}
	return dialViaSocks5(proxyURL, host, port, 12*time.Second)
}

func (r *SplitProxyRouter) handleConn(c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(splitProxyHandshakeTimeout))
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	if err != nil || len(first) == 0 {
		return
	}
	if first[0] == 0x05 {
		r.handleSocks5(c, br)
		return
	}
	r.handleHTTP(c, br)
}

func (r *SplitProxyRouter) handleSocks5(c net.Conn, br *bufio.Reader) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil || hdr[0] != 5 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	// Accept no-auth (0x00)
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(br, req); err != nil || req[0] != 5 || req[1] != 1 {
		_, _ = c.Write([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	var host string
	switch req[3] {
	case 1: // IPv4
		b := make([]byte, 4)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 3: // Domain
		lb := make([]byte, 1)
		if _, err := io.ReadFull(br, lb); err != nil {
			return
		}
		b := make([]byte, lb[0])
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = string(b)
	case 4: // IPv6
		b := make([]byte, 16)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	default:
		_, _ = c.Write([]byte{5, 8, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(br, portBuf); err != nil {
		return
	}
	port := int(binary.BigEndian.Uint16(portBuf))
	if port < 1 || port > 65535 {
		_, _ = c.Write([]byte{5, 2, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}

	upstream, err := r.dialTarget(host, port)
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	if !r.trackConn(upstream) {
		return
	}
	defer func() {
		r.untrackConn(upstream)
		_ = upstream.Close()
	}()

	_ = c.SetReadDeadline(time.Time{})
	if _, err := c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
		return
	}
	pipeBidirectional(c, br, upstream)
}

func stripHopByHopHeaders(h http.Header) {
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range []string{
		"Connection",
		"Proxy-Connection",
		"Proxy-Authorization",
		"Proxy-Authenticate",
		"Keep-Alive",
		"TE",
		"Trailers",
		"Upgrade",
	} {
		h.Del(name)
	}
}

func (r *SplitProxyRouter) handleHTTP(c net.Conn, br *bufio.Reader) {
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	defer req.Body.Close()

	if strings.EqualFold(req.Method, http.MethodConnect) {
		host, portStr, err := net.SplitHostPort(req.Host)
		if err != nil {
			host = req.Host
			portStr = "443"
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
			return
		}
		upstream, err := r.dialTarget(host, port)
		if err != nil {
			_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
			return
		}
		if !r.trackConn(upstream) {
			return
		}
		defer func() {
			r.untrackConn(upstream)
			_ = upstream.Close()
		}()
		_ = c.SetReadDeadline(time.Time{})
		if _, err := io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		pipeBidirectional(c, br, upstream)
		return
	}

	// Plain HTTP proxy request (e.g. GET http://example.com/foo HTTP/1.1)
	targetHost := req.URL.Hostname()
	if targetHost == "" {
		h, _, splitErr := net.SplitHostPort(req.Host)
		if splitErr == nil {
			targetHost = h
		} else {
			targetHost = req.Host
		}
	}
	port := 80
	if pStr := req.URL.Port(); pStr != "" {
		n, err := strconv.Atoi(pStr)
		if err != nil || n < 1 || n > 65535 {
			_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
			return
		}
		port = n
	} else if _, pStr, err := net.SplitHostPort(req.Host); err == nil {
		n, err := strconv.Atoi(pStr)
		if err != nil || n < 1 || n > 65535 {
			_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
			return
		}
		port = n
	}
	if targetHost == "" {
		_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
		return
	}

	upstream, err := r.dialTarget(targetHost, port)
	if err != nil {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	if !r.trackConn(upstream) {
		return
	}
	defer func() {
		r.untrackConn(upstream)
		_ = upstream.Close()
	}()
	_ = c.SetReadDeadline(time.Time{})

	// Rewrite proxy request to origin form
	outReq := req.Clone(req.Context())
	outReq.RequestURI = ""
	outReq.URL.Scheme = ""
	outReq.URL.Host = ""
	stripHopByHopHeaders(outReq.Header)
	outReq.Header.Set("Connection", "close")
	if err := outReq.Write(upstream); err != nil {
		return
	}
	_, _ = io.Copy(c, upstream)
}

func pipeBidirectional(client net.Conn, clientReader *bufio.Reader, upstream net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, clientReader)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		if tc, ok := client.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}

// dialViaSocks5 establishes a TCP tunnel through an upstream RFC 1928 SOCKS5 proxy.
// Domain names are sent with ATYP=0x03 so DNS resolution happens on the proxy side.
func dialViaSocks5(rawProxyURL, targetHost string, targetPort int, timeout time.Duration) (net.Conn, error) {
	u, err := url.Parse(strings.TrimSpace(rawProxyURL))
	if err != nil {
		return nil, fmt.Errorf("parse socks5 url: %w", err)
	}
	proxyAddr := u.Host
	if proxyAddr == "" {
		return nil, errors.New("empty socks5 proxy host")
	}

	conn, err := net.DialTimeout("tcp", proxyAddr, timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	var username, password string
	hasAuth := false
	if u.User != nil {
		username = u.User.Username()
		pw, hasPw := u.User.Password()
		if username != "" || hasPw {
			password = pw
			hasAuth = true
		}
	}

	var greeting []byte
	if hasAuth {
		greeting = []byte{5, 2, 0, 2}
	} else {
		greeting = []byte{5, 1, 0}
	}
	if _, err := conn.Write(greeting); err != nil {
		_ = conn.Close()
		return nil, err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp[0] != 5 {
		_ = conn.Close()
		return nil, errors.New("invalid socks5 server version")
	}
	switch resp[1] {
	case 0:
		// No auth required
	case 2:
		if !hasAuth {
			_ = conn.Close()
			return nil, errors.New("socks5 server requires authentication")
		}
		if len(username) > 255 || len(password) > 255 {
			_ = conn.Close()
			return nil, errors.New("socks5 credentials exceed 255 bytes")
		}
		authBuf := make([]byte, 0, 3+len(username)+len(password))
		authBuf = append(authBuf, 1, byte(len(username)))
		authBuf = append(authBuf, []byte(username)...)
		authBuf = append(authBuf, byte(len(password)))
		authBuf = append(authBuf, []byte(password)...)
		if _, err := conn.Write(authBuf); err != nil {
			_ = conn.Close()
			return nil, err
		}
		authResp := make([]byte, 2)
		if _, err := io.ReadFull(conn, authResp); err != nil {
			_ = conn.Close()
			return nil, err
		}
		if authResp[1] != 0 {
			_ = conn.Close()
			return nil, errors.New("socks5 authentication failed")
		}
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 unsupported auth method %d", resp[1])
	}

	// Build CONNECT request
	req := []byte{5, 1, 0}
	if ip := net.ParseIP(targetHost); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 1)
			req = append(req, ip4...)
		} else {
			req = append(req, 4)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(targetHost) > 255 {
			_ = conn.Close()
			return nil, errors.New("target hostname too long for socks5")
		}
		req = append(req, 3, byte(len(targetHost)))
		req = append(req, []byte(targetHost)...)
	}
	portBytes := make([]byte, 2)
	binary.BigEndian.PutUint16(portBytes, uint16(targetPort))
	req = append(req, portBytes...)

	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, err
	}

	replyHdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, replyHdr); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if replyHdr[0] != 5 || replyHdr[1] != 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 connect failed (code %d)", replyHdr[1])
	}
	// Drain bound address + port
	switch replyHdr[3] {
	case 1:
		if _, err := io.CopyN(io.Discard, conn, 4+2); err != nil {
			_ = conn.Close()
			return nil, err
		}
	case 3:
		lb := make([]byte, 1)
		if _, err := io.ReadFull(conn, lb); err != nil {
			_ = conn.Close()
			return nil, err
		}
		if _, err := io.CopyN(io.Discard, conn, int64(lb[0])+2); err != nil {
			_ = conn.Close()
			return nil, err
		}
	case 4:
		if _, err := io.CopyN(io.Discard, conn, 16+2); err != nil {
			_ = conn.Close()
			return nil, err
		}
	default:
		_ = conn.Close()
		return nil, errors.New("socks5 invalid reply address type")
	}

	// Clear connect deadline for normal streaming
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}
