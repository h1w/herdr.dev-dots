package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// httpToSocksBridge is a lightweight local HTTP/HTTPS CONNECT proxy that
// forwards traffic through an upstream RFC 1928 SOCKS5 proxy (sending domain
// names with ATYP=0x03 so DNS resolution happens on the proxy exit).
// Subprocesses such as codex (Rust reqwest built without the socks feature)
// cannot speak socks5:// directly in HTTPS_PROXY and require an HTTP CONNECT
// proxy instead.
type httpToSocksBridge struct {
	ln          net.Listener
	upstreamURL string
	closeOnce   sync.Once

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	sem    chan struct{}
}

var (
	proxyBridgeMu sync.Mutex
	proxyBridges  = map[string]*httpToSocksBridge{}

	bridgeHandshakeTimeout = 15 * time.Second
	bridgeIdleTimeout      = 5 * time.Minute
	bridgeMaxConnections   = 64
	bridgeMaxBridges       = 64
)

func bridgeHandshakeLimit() time.Duration {
	if bridgeHandshakeTimeout > 0 {
		return bridgeHandshakeTimeout
	}
	return 15 * time.Second
}

func bridgeConnectionLimit() int {
	if bridgeMaxConnections > 0 {
		return bridgeMaxConnections
	}
	return 64
}

func bridgeLimit() int {
	if bridgeMaxBridges > 0 {
		return bridgeMaxBridges
	}
	return 64
}

func isSocks5ProxyURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "socks5://") || strings.HasPrefix(lower, "socks5h://")
}

// ensureHTTPProxyBridge returns an http://127.0.0.1:<port> bridge URL when
// rawProxyURL uses socks5:// or socks5h://. Non-SOCKS5 or empty URLs are
// returned unchanged.
func ensureHTTPProxyBridge(rawProxyURL string) string {
	trimmed := strings.TrimSpace(rawProxyURL)
	if !isSocks5ProxyURL(trimmed) {
		return trimmed
	}

	proxyBridgeMu.Lock()
	defer proxyBridgeMu.Unlock()
	if existing, ok := proxyBridges[trimmed]; ok && existing != nil {
		if !existing.isClosed() {
			return existing.URL()
		}
		delete(proxyBridges, trimmed)
	}
	if limit := bridgeLimit(); len(proxyBridges) >= limit {
		for key, old := range proxyBridges {
			delete(proxyBridges, key)
			if old != nil {
				old.Close()
			}
			break
		}
	}
	br, err := startHTTPToSocksBridge(trimmed)
	if err != nil {
		log.Printf("usage-streamer: start HTTP->SOCKS5 bridge failed: %v", err)
		return trimmed
	}
	proxyBridges[trimmed] = br
	return br.URL()
}

func closeHTTPProxyBridges() {
	proxyBridgeMu.Lock()
	bridges := make([]*httpToSocksBridge, 0, len(proxyBridges))
	for key, br := range proxyBridges {
		delete(proxyBridges, key)
		if br != nil {
			bridges = append(bridges, br)
		}
	}
	proxyBridgeMu.Unlock()
	for _, br := range bridges {
		br.Close()
	}
}

func startHTTPToSocksBridge(upstreamURL string) (*httpToSocksBridge, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("listen http->socks5 bridge: %w", err)
		}
	}
	br := &httpToSocksBridge{
		ln:          ln,
		upstreamURL: strings.TrimSpace(upstreamURL),
		conns:       map[net.Conn]struct{}{},
		sem:         make(chan struct{}, bridgeConnectionLimit()),
	}
	go br.serve()
	return br, nil
}

func (b *httpToSocksBridge) URL() string {
	return "http://" + b.ln.Addr().String()
}

func (b *httpToSocksBridge) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func (b *httpToSocksBridge) Close() {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		conns := make([]net.Conn, 0, len(b.conns))
		for c := range b.conns {
			conns = append(conns, c)
		}
		b.mu.Unlock()
		_ = b.ln.Close()
		for _, c := range conns {
			_ = c.Close()
		}
	})
}

func (b *httpToSocksBridge) track(c net.Conn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.conns[c] = struct{}{}
	return true
}

func (b *httpToSocksBridge) untrack(c net.Conn) {
	b.mu.Lock()
	delete(b.conns, c)
	b.mu.Unlock()
}

func (b *httpToSocksBridge) serve() {
	for {
		c, err := b.ln.Accept()
		if err != nil {
			return
		}
		select {
		case b.sem <- struct{}{}:
		default:
			_ = c.SetWriteDeadline(time.Now().Add(time.Second))
			_, _ = io.WriteString(c, "HTTP/1.1 503 Service Unavailable\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
			_ = c.Close()
			continue
		}
		if !b.track(c) {
			<-b.sem
			_ = c.Close()
			continue
		}
		go func(c net.Conn) {
			defer func() {
				b.untrack(c)
				<-b.sem
				_ = c.Close()
			}()
			b.handleConn(c)
		}(c)
	}
}

func writeBridgeError(c net.Conn, status string, timeout time.Duration) {
	if timeout > 0 {
		_ = c.SetWriteDeadline(time.Now().Add(timeout))
	}
	_, _ = io.WriteString(c, "HTTP/1.1 "+status+"\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
}

func (b *httpToSocksBridge) handleConn(c net.Conn) {
	handshake := bridgeHandshakeLimit()
	if handshake > 0 {
		_ = c.SetReadDeadline(time.Now().Add(handshake))
	}
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	defer req.Body.Close()
	_ = c.SetReadDeadline(time.Time{})

	if strings.EqualFold(req.Method, http.MethodConnect) {
		host, portStr, splitErr := net.SplitHostPort(req.Host)
		if splitErr != nil {
			host = req.Host
			portStr = "443"
		}
		port, convErr := strconv.Atoi(portStr)
		if convErr != nil || port < 1 || port > 65535 || strings.TrimSpace(host) == "" {
			writeBridgeError(c, "400 Bad Request", handshake)
			return
		}
		upstream, dialErr := dialViaSocks5(b.upstreamURL, host, port, handshake)
		if dialErr != nil {
			writeBridgeError(c, "502 Bad Gateway", handshake)
			return
		}
		defer upstream.Close()
		if handshake > 0 {
			_ = c.SetWriteDeadline(time.Now().Add(handshake))
		}
		if _, err := io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		_ = c.SetWriteDeadline(time.Time{})
		pipeBidirectional(c, br, upstream)
		return
	}

	// Plain HTTP proxy request (e.g. GET http://example.com/path HTTP/1.1)
	targetHost := req.URL.Hostname()
	if targetHost == "" {
		if h, _, splitErr := net.SplitHostPort(req.Host); splitErr == nil {
			targetHost = h
		} else {
			targetHost = req.Host
		}
	}
	port := 80
	if pStr := req.URL.Port(); pStr != "" {
		if n, err := strconv.Atoi(pStr); err == nil && n > 0 {
			port = n
		}
	} else if _, pStr, splitErr := net.SplitHostPort(req.Host); splitErr == nil {
		if n, err := strconv.Atoi(pStr); err == nil && n > 0 {
			port = n
		}
	}
	if strings.TrimSpace(targetHost) == "" {
		writeBridgeError(c, "400 Bad Request", handshake)
		return
	}

	upstream, dialErr := dialViaSocks5(b.upstreamURL, targetHost, port, handshake)
	if dialErr != nil {
		writeBridgeError(c, "502 Bad Gateway", handshake)
		return
	}
	defer upstream.Close()

	outReq := req.Clone(req.Context())
	outReq.RequestURI = ""
	outReq.URL.Scheme = ""
	outReq.URL.Host = ""
	outReq.Header.Del("Proxy-Connection")
	outReq.Header.Set("Connection", "close")
	if handshake > 0 {
		_ = upstream.SetDeadline(time.Now().Add(handshake))
	}
	if err := outReq.Write(upstream); err != nil {
		return
	}
	if bridgeIdleTimeout <= 0 {
		_ = upstream.SetDeadline(time.Time{})
	}
	_, _ = copyStreamIdle(c, upstream, upstream, bridgeIdleTimeout, nil)
}

func copyStreamIdle(dst net.Conn, src io.Reader, srcConn net.Conn, idle time.Duration, lastActivity *atomic.Int64) (int64, error) {
	buf := make([]byte, 32*1024)
	var written int64
	for {
		if idle > 0 {
			_ = srcConn.SetReadDeadline(time.Now().Add(idle))
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if lastActivity != nil {
				lastActivity.Store(time.Now().UnixNano())
			}
			if idle > 0 {
				_ = dst.SetWriteDeadline(time.Now().Add(idle))
			}
			wn, werr := dst.Write(buf[:n])
			written += int64(wn)
			if werr != nil {
				return written, werr
			}
			if wn != n {
				return written, io.ErrShortWrite
			}
		}
		if rerr != nil {
			// In a bidirectional tunnel, an active one-way download (e.g. long
			// LLM SSE stream) must not be killed just because the upload side
			// had no bytes during the idle window.
			if idle > 0 && lastActivity != nil && isBridgeTimeout(rerr) {
				if time.Since(time.Unix(0, lastActivity.Load())) < idle {
					continue
				}
			}
			return written, rerr
		}
	}
}

func isBridgeTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func pipeBidirectional(client net.Conn, clientReader *bufio.Reader, upstream net.Conn) {
	idle := bridgeIdleTimeout
	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())
	done := make(chan error, 2)
	go func() {
		_, err := copyStreamIdle(upstream, clientReader, client, idle, &lastActivity)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- err
	}()
	go func() {
		_, err := copyStreamIdle(client, upstream, upstream, idle, &lastActivity)
		if tc, ok := client.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- err
	}()
	firstErr := <-done
	if isBridgeTimeout(firstErr) {
		_ = client.SetDeadline(time.Now())
		_ = upstream.SetDeadline(time.Now())
	}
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

	// Prefer IPv4 inside rootless podman containers where IPv6 routes often fail.
	conn, err := net.DialTimeout("tcp4", proxyAddr, timeout)
	if err != nil {
		conn, err = net.DialTimeout("tcp", proxyAddr, timeout)
		if err != nil {
			return nil, err
		}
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

	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}
