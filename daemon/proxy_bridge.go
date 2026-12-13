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
}

var (
	proxyBridgeMu sync.Mutex
	proxyBridges  = map[string]*httpToSocksBridge{}
)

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
		return existing.URL()
	}
	br, err := startHTTPToSocksBridge(trimmed)
	if err != nil {
		log.Printf("usage-streamer: start HTTP->SOCKS5 bridge failed: %v", err)
		return trimmed
	}
	proxyBridges[trimmed] = br
	return br.URL()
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
	}
	go br.serve()
	return br, nil
}

func (b *httpToSocksBridge) URL() string {
	return "http://" + b.ln.Addr().String()
}

func (b *httpToSocksBridge) Close() {
	b.closeOnce.Do(func() {
		_ = b.ln.Close()
	})
}

func (b *httpToSocksBridge) serve() {
	for {
		c, err := b.ln.Accept()
		if err != nil {
			return
		}
		go b.handleConn(c)
	}
}

func (b *httpToSocksBridge) handleConn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	defer req.Body.Close()

	if strings.EqualFold(req.Method, http.MethodConnect) {
		host, portStr, splitErr := net.SplitHostPort(req.Host)
		if splitErr != nil {
			host = req.Host
			portStr = "443"
		}
		port, convErr := strconv.Atoi(portStr)
		if convErr != nil || port < 1 || port > 65535 || strings.TrimSpace(host) == "" {
			_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
			return
		}
		upstream, dialErr := dialViaSocks5(b.upstreamURL, host, port, 15*time.Second)
		if dialErr != nil {
			_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
			return
		}
		defer upstream.Close()
		if _, err := io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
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
		_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
		return
	}

	upstream, dialErr := dialViaSocks5(b.upstreamURL, targetHost, port, 15*time.Second)
	if dialErr != nil {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer upstream.Close()

	outReq := req.Clone(req.Context())
	outReq.RequestURI = ""
	outReq.URL.Scheme = ""
	outReq.URL.Host = ""
	outReq.Header.Del("Proxy-Connection")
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
