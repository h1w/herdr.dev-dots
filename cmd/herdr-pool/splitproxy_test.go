package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSplitProxyIsBlockedDirectIP(t *testing.T) {
	cases := []struct {
		addr          string
		allowLoopback bool
		wantBlocked   bool
	}{
		{"127.0.0.1:80", false, true},
		{"127.0.0.1:80", true, false},
		{"127.255.255.254:443", false, true},
		{"[::1]:443", false, true},
		{"[::1]:443", true, false},
		{"[::ffff:127.0.0.1]:80", false, true},
		{"[::ffff:127.0.0.1]:80", true, false},
		{"0.0.0.0:80", false, true},
		{"[::]:80", false, true},
		{"169.254.169.254:80", false, true},
		{"[fe80::1]:80", false, true},
		{"[::ffff:169.254.169.254]:80", false, true},
		{"10.0.0.1:80", false, true},
		{"172.16.0.1:80", false, true},
		{"192.168.1.1:80", false, true},
		{"[fc00::1]:80", false, true},
		{"[fd12:3456::1]:80", false, true},
		{"[::ffff:10.0.0.1]:80", false, true},
		{"[::ffff:192.168.1.1]:80", false, true},
		{"93.184.216.34:443", false, false},
		{"[2606:2800:220:1:248:1893:25c8:1946]:443", false, false},
		{"not-an-ip:80", false, true},
	}
	for _, tc := range cases {
		if got := isBlockedDirectIP(tc.addr, tc.allowLoopback); got != tc.wantBlocked {
			t.Errorf("isBlockedDirectIP(%q, allowLoopback=%v) = %v, want %v",
				tc.addr, tc.allowLoopback, got, tc.wantBlocked)
		}
	}
}

func TestSplitProxyBlocksLoopbackDirectInProduction(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	r, err := startSplitProxyRouter(nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if conn, err := r.dialTarget("127.0.0.1", port); err == nil {
		_ = conn.Close()
		t.Fatal("expected direct dial to loopback to be blocked in production")
	}

	// Only explicit internal test field permits loopback.
	r.allowDirectLoopback = true
	conn, err := r.dialTarget("127.0.0.1", port)
	if err != nil {
		t.Fatalf("expected loopback dial allowed with allowDirectLoopback: %v", err)
	}
	_ = conn.Close()
}

func TestSplitProxyPortValidationAndHopByHopHeaders(t *testing.T) {
	r, err := startSplitProxyRouter(nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// SOCKS5 port 0 must be rejected.
	c, err := net.DialTimeout("tcp", r.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	greetingResp := make([]byte, 2)
	if _, err := io.ReadFull(c, greetingResp); err != nil {
		t.Fatal(err)
	}
	req := []byte{5, 1, 0, 1, 93, 184, 216, 34, 0, 0}
	binary.BigEndian.PutUint16(req[8:10], 0)
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 10)
	if _, err := io.ReadFull(c, reply); err != nil {
		t.Fatal(err)
	}
	if reply[1] == 0 {
		t.Fatalf("expected SOCKS5 port 0 to fail, got reply %v", reply)
	}

	// Plain HTTP invalid port must return 400.
	c2, err := net.DialTimeout("tcp", r.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	_ = c2.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(c2, "GET http://example.com:70000/ HTTP/1.1\r\nHost: example.com:70000\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c2), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for out-of-range HTTP port, got %d", resp.StatusCode)
	}

	// Hop-by-hop + Proxy-Authorization stripping.
	h := http.Header{}
	h.Set("Proxy-Authorization", "Basic secret")
	h.Set("Proxy-Authenticate", "Basic")
	h.Set("Proxy-Connection", "keep-alive")
	h.Set("Keep-Alive", "timeout=5")
	h.Set("TE", "trailers")
	h.Set("Trailers", "X-Checksum")
	h.Set("Upgrade", "websocket")
	h.Set("Connection", "X-Custom-Hop, Keep-Alive")
	h.Set("X-Custom-Hop", "drop-me")
	h.Set("X-Keep", "preserve")
	stripHopByHopHeaders(h)
	for _, k := range []string{
		"Proxy-Authorization",
		"Proxy-Authenticate",
		"Proxy-Connection",
		"Keep-Alive",
		"TE",
		"Trailers",
		"Upgrade",
		"Connection",
		"X-Custom-Hop",
	} {
		if got := h.Get(k); got != "" {
			t.Errorf("expected header %s stripped, got %q", k, got)
		}
	}
	if h.Get("X-Keep") != "preserve" {
		t.Errorf("expected X-Keep preserved, got %q", h.Get("X-Keep"))
	}
}

func TestSplitProxyPlainHTTPStripsHeadersEndToEnd(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	rawReqCh := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var buf bytes.Buffer
		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				break
			}
			buf.WriteString(line)
			if line == "\r\n" {
				break
			}
		}
		rawReqCh <- buf.String()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
	}()

	r, err := startSplitProxyRouter(nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	r.allowDirectLoopback = true
	defer r.Close()

	c, err := net.DialTimeout("tcp", r.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_, err = io.WriteString(c,
		"GET http://127.0.0.1:"+strconv.Itoa(port)+"/test HTTP/1.1\r\n"+
			"Host: 127.0.0.1\r\n"+
			"Proxy-Authorization: Basic secret\r\n"+
			"Connection: X-Hop\r\n"+
			"X-Hop: drop\r\n"+
			"X-Pass: yes\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(c)
	got := <-rawReqCh
	for _, forbidden := range []string{"Proxy-Authorization", "X-Hop", "drop"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("origin request leaked %q:\n%s", forbidden, got)
		}
	}
	if !strings.Contains(got, "X-Pass: yes") {
		t.Fatalf("origin request missing X-Pass:\n%s", got)
	}
}

func TestSplitProxyCloseClosesActiveConns(t *testing.T) {
	r, err := startSplitProxyRouter(nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.DialTimeout("tcp", r.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Wait until server tracks the accepted connection.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		n := len(r.conns)
		r.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.Close()
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	if _, err := c.Read(b[:]); err == nil {
		t.Fatal("expected active connection closed when router Close() returns")
	}
}
