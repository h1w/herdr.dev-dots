package main

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func startMockAuthSocks5Server(t *testing.T, wantUser, wantPass, targetAddr string) (string, *[]string, *sync.Mutex) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock socks5: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var requestedHosts []string

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				hdr := make([]byte, 2)
				if _, err := io.ReadFull(conn, hdr); err != nil || hdr[0] != 5 {
					return
				}
				methods := make([]byte, hdr[1])
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				// Require username/password auth (method 2)
				if _, err := conn.Write([]byte{5, 2}); err != nil {
					return
				}
				authHdr := make([]byte, 2)
				if _, err := io.ReadFull(conn, authHdr); err != nil || authHdr[0] != 1 {
					return
				}
				uBuf := make([]byte, authHdr[1])
				if _, err := io.ReadFull(conn, uBuf); err != nil {
					return
				}
				pLen := make([]byte, 1)
				if _, err := io.ReadFull(conn, pLen); err != nil {
					return
				}
				pBuf := make([]byte, pLen[0])
				if _, err := io.ReadFull(conn, pBuf); err != nil {
					return
				}
				if string(uBuf) != wantUser || string(pBuf) != wantPass {
					_, _ = conn.Write([]byte{1, 1})
					return
				}
				if _, err := conn.Write([]byte{1, 0}); err != nil {
					return
				}

				reqHdr := make([]byte, 4)
				if _, err := io.ReadFull(conn, reqHdr); err != nil || reqHdr[0] != 5 || reqHdr[1] != 1 {
					return
				}
				var host string
				switch reqHdr[3] {
				case 3:
					lb := make([]byte, 1)
					if _, err := io.ReadFull(conn, lb); err != nil {
						return
					}
					hb := make([]byte, lb[0])
					if _, err := io.ReadFull(conn, hb); err != nil {
						return
					}
					host = string(hb)
				case 1:
					hb := make([]byte, 4)
					if _, err := io.ReadFull(conn, hb); err != nil {
						return
					}
					host = net.IP(hb).String()
				default:
					return
				}
				portBuf := make([]byte, 2)
				if _, err := io.ReadFull(conn, portBuf); err != nil {
					return
				}
				port := int(binary.BigEndian.Uint16(portBuf))

				mu.Lock()
				requestedHosts = append(requestedHosts, net.JoinHostPort(host, strconv.Itoa(port)))
				mu.Unlock()

				upstream, err := net.Dial("tcp4", targetAddr)
				if err != nil {
					_, _ = conn.Write([]byte{5, 4, 0, 1, 0, 0, 0, 0, 0, 0})
					return
				}
				defer upstream.Close()
				if _, err := conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
					return
				}
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(upstream, conn); done <- struct{}{} }()
				go func() { _, _ = io.Copy(conn, upstream); done <- struct{}{} }()
				<-done
			}(c)
		}
	}()

	return ln.Addr().String(), &requestedHosts, &mu
}

func TestHTTPToSocksBridgeConnectAndPlainHTTP(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok-tls:"+r.URL.Path)
	}))
	defer tlsSrv.Close()

	socksAddr, hosts, mu := startMockAuthSocks5Server(t, "alice", "secret99", tlsSrv.Listener.Addr().String())
	upstreamURL := "socks5://alice:secret99@" + socksAddr

	br, err := startHTTPToSocksBridge(upstreamURL)
	if err != nil {
		t.Fatalf("start bridge: %v", err)
	}
	defer br.Close()

	bridgeParsed, err := url.Parse(br.URL())
	if err != nil {
		t.Fatalf("parse bridge url: %v", err)
	}

	client := tlsSrv.Client()
	tr := client.Transport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(bridgeParsed)
	client.Transport = tr

	resp, err := client.Get("https://auth.example.com/oauth/token")
	if err != nil {
		t.Fatalf("HTTPS request through bridge failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "ok-tls:/oauth/token" {
		t.Fatalf("unexpected body %q", string(body))
	}

	mu.Lock()
	gotHosts := append([]string(nil), (*hosts)...)
	mu.Unlock()
	if len(gotHosts) != 1 || gotHosts[0] != "auth.example.com:443" {
		t.Fatalf("expected domain-name ATYP=0x03 connect to auth.example.com:443, got %v", gotHosts)
	}
}

func TestSlotEnvBridgesSocks5ToHTTPProxy(t *testing.T) {
	env := slotEnv("/vaults/codex", "socks5://u:p@127.0.0.1:1081")
	vals := map[string]string{}
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			vals[k] = v
		}
	}
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		v := vals[key]
		if !strings.HasPrefix(v, "http://127.0.0.1:") {
			t.Fatalf("expected %s to use local HTTP bridge, got %q", key, v)
		}
	}
	if vals["HTTP_PROXY"] != vals["HTTPS_PROXY"] || vals["HTTPS_PROXY"] != vals["ALL_PROXY"] {
		t.Fatalf("expected consistent bridge URL across proxy env vars: %+v", vals)
	}
	// Second call with the same upstream URL reuses the same bridge.
	env2 := slotEnv("/vaults/codex", "socks5://u:p@127.0.0.1:1081")
	for _, entry := range env2 {
		if k, v, ok := strings.Cut(entry, "="); ok && k == "HTTPS_PROXY" && v != vals["HTTPS_PROXY"] {
			t.Fatalf("expected cached bridge %q, got %q", vals["HTTPS_PROXY"], v)
		}
	}
	// Non-SOCKS5 proxy URLs are passed through untouched.
	envHTTP := slotEnv("/vaults/codex", "http://127.0.0.1:3128")
	for _, entry := range envHTTP {
		if k, v, ok := strings.Cut(entry, "="); ok && k == "HTTPS_PROXY" && v != "http://127.0.0.1:3128" {
			t.Fatalf("expected http proxy passthrough, got %q", v)
		}
	}
}

func TestDaemonRejectsBrowserOriginAndCrossSiteRequests(t *testing.T) {
	handler := withBrowserCSRFProtection(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setCORS(w)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	cases := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"plain client", nil, http.StatusOK},
		{"origin header", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"null origin", map[string]string{"Origin": "null"}, http.StatusForbidden},
		{"cross-site fetch", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"same-origin fetch", map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/health", nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.want, rec.Body)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("wildcard CORS header must not be emitted, got %q", got)
			}
		})
	}
	// Direct handler invocation is guarded as well.
	d := &modelRefreshTestDriver{models: []ModelInfo{{ID: "m"}}}
	mon := &SlotMonitor{cfg: SlotConfig{ID: "account-1"}, driver: d, modelsTTL: time.Hour}
	refresh := refreshModelsHandler(map[string]*SlotMonitor{"account-1": mon})
	req := httptest.NewRequest(http.MethodPost, "/models/refresh?account=account-1", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	refresh.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || d.calls != 0 {
		t.Fatalf("direct origin request status=%d calls=%d body=%s", rec.Code, d.calls, rec.Body)
	}
}

func TestHTTPToSocksBridgeHandshakeReadDeadline(t *testing.T) {
	oldHandshake := bridgeHandshakeTimeout
	bridgeHandshakeTimeout = 120 * time.Millisecond
	defer func() { bridgeHandshakeTimeout = oldHandshake }()

	br, err := startHTTPToSocksBridge("socks5://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	defer br.Close()
	conn, err := net.Dial("tcp4", strings.TrimPrefix(br.URL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	start := time.Now()
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected stalled handshake to be closed")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("handshake deadline took too long: %s", elapsed)
	}
}

func TestHTTPToSocksBridgeIdleTunnelDeadline(t *testing.T) {
	oldIdle := bridgeIdleTimeout
	bridgeIdleTimeout = 150 * time.Millisecond
	defer func() { bridgeIdleTimeout = oldIdle }()

	// Target accepts the tunnel but never sends anything.
	target, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		for {
			c, err := target.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				time.Sleep(2 * time.Second)
			}(c)
		}
	}()
	socksAddr, _, _ := startMockAuthSocks5Server(t, "u", "p", target.Addr().String())
	br, err := startHTTPToSocksBridge("socks5://u:p@" + socksAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer br.Close()
	conn, err := net.Dial("tcp4", strings.TrimPrefix(br.URL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "CONNECT idle.example:443 HTTP/1.1\r\nHost: idle.example:443\r\n\r\n")
	brReader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(brReader, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT failed: resp=%v err=%v", resp, err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	start := time.Now()
	if _, err := brReader.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected idle tunnel to be closed")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("idle tunnel deadline took too long: %s", elapsed)
	}
}

func TestHTTPToSocksBridgeBoundsConnectionsAndClosesActive(t *testing.T) {
	oldMax := bridgeMaxConnections
	oldHandshake := bridgeHandshakeTimeout
	bridgeMaxConnections = 1
	bridgeHandshakeTimeout = 2 * time.Second
	defer func() {
		bridgeMaxConnections = oldMax
		bridgeHandshakeTimeout = oldHandshake
	}()

	br, err := startHTTPToSocksBridge("socks5://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	defer br.Close()
	addr := strings.TrimPrefix(br.URL(), "http://")
	first, err := net.Dial("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	// Hold the single connection slot in request parsing.
	_, _ = io.WriteString(first, "GET http://example.com/ HTTP/1.1\r\n")
	time.Sleep(50 * time.Millisecond)

	second, err := net.Dial("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	_ = second.SetReadDeadline(time.Now().Add(time.Second))
	raw, _ := io.ReadAll(second)
	if !strings.Contains(string(raw), "503 Service Unavailable") {
		t.Fatalf("expected bounded connection rejection, got %q", raw)
	}
	// Closing the bridge must close active connections too.
	br.Close()
	_ = first.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := first.Read(make([]byte, 1)); err == nil {
		t.Fatal("active connection survived bridge Close")
	}
}

func TestHTTPProxyBridgeRegistryIsBounded(t *testing.T) {
	oldLimit := bridgeMaxBridges
	bridgeMaxBridges = 2
	defer func() {
		bridgeMaxBridges = oldLimit
		closeHTTPProxyBridges()
	}()
	closeHTTPProxyBridges()
	for _, port := range []string{"10811", "10812", "10813"} {
		if url := ensureHTTPProxyBridge("socks5://u:p@127.0.0.1:" + port); !strings.HasPrefix(url, "http://127.0.0.1:") {
			t.Fatalf("bridge not created for port %s: %q", port, url)
		}
	}
	proxyBridgeMu.Lock()
	count := len(proxyBridges)
	proxyBridgeMu.Unlock()
	if count > 2 {
		t.Fatalf("bridge registry grew past bound: %d", count)
	}
}
