package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func rewriteLoopbackForContainer(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "127.0.0.1" || host == "localhost" || host == "::1" {
		port := u.Port()
		if port != "" {
			u.Host = net.JoinHostPort("host.containers.internal", port)
		} else {
			u.Host = "host.containers.internal"
		}
		return u.String()
	}
	return rawURL
}

func dialViaSocks5(ctx context.Context, proxyURL, targetAddr string) (net.Conn, error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("parse socks5 proxy: %w", err)
	}
	proxyHost := u.Hostname()
	proxyPort := u.Port()
	if proxyHost == "" || proxyPort == "" {
		return nil, errors.New("socks5 proxy missing host or port")
	}

	targetHost, targetPortStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, fmt.Errorf("split target addr: %w", err)
	}
	targetPort, err := strconv.Atoi(targetPortStr)
	if err != nil || targetPort < 1 || targetPort > 65535 {
		return nil, fmt.Errorf("invalid target port %q", targetPortStr)
	}

	var user, pass string
	hasAuth := false
	if u.User != nil {
		user = u.User.Username()
		p, hasPass := u.User.Password()
		if user != "" || hasPass {
			pass = p
			hasAuth = true
		}
	}

	d := &net.Dialer{Timeout: 12 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(proxyHost, proxyPort))
	if err != nil {
		return nil, fmt.Errorf("dial socks5 %s:%s: %w", proxyHost, proxyPort, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = conn.Close()
		}
	}()

	if deadline, has := ctx.Deadline(); has {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	}

	// Greeting
	methods := []byte{0x00}
	if hasAuth {
		methods = []byte{0x00, 0x02}
	}
	greet := append([]byte{0x05, byte(len(methods))}, methods...)
	if _, err := conn.Write(greet); err != nil {
		return nil, fmt.Errorf("socks5 greeting write: %w", err)
	}
	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return nil, fmt.Errorf("socks5 greeting read: %w", err)
	}
	if resp[0] != 0x05 {
		return nil, fmt.Errorf("invalid socks5 version %d", resp[0])
	}
	switch resp[1] {
	case 0x00:
		// No auth
	case 0x02:
		if !hasAuth {
			return nil, errors.New("socks5 requires auth but none provided")
		}
		if len(user) > 255 || len(pass) > 255 {
			return nil, errors.New("socks5 username/password too long")
		}
		authReq := make([]byte, 0, 3+len(user)+len(pass))
		authReq = append(authReq, 0x01, byte(len(user)))
		authReq = append(authReq, []byte(user)...)
		authReq = append(authReq, byte(len(pass)))
		authReq = append(authReq, []byte(pass)...)
		if _, err := conn.Write(authReq); err != nil {
			return nil, fmt.Errorf("socks5 auth write: %w", err)
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			return nil, fmt.Errorf("socks5 auth read: %w", err)
		}
		if authResp[1] != 0x00 {
			return nil, errors.New("socks5 authentication failed")
		}
	default:
		return nil, fmt.Errorf("socks5 unsupported auth method 0x%02x", resp[1])
	}

	// CONNECT using domain name (SOCKS5h — remote DNS)
	req := make([]byte, 0, 7+len(targetHost))
	req = append(req, 0x05, 0x01, 0x00)
	if ip := net.ParseIP(targetHost); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(targetHost) > 255 {
			return nil, errors.New("target hostname too long")
		}
		req = append(req, 0x03, byte(len(targetHost)))
		req = append(req, []byte(targetHost)...)
	}
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], uint16(targetPort))
	req = append(req, portBuf[:]...)
	if _, err := conn.Write(req); err != nil {
		return nil, fmt.Errorf("socks5 connect write: %w", err)
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, fmt.Errorf("socks5 connect read: %w", err)
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		return nil, fmt.Errorf("socks5 connect failed (rep=0x%02x)", hdr[1])
	}
	switch hdr[3] {
	case 0x01:
		var skip [6]byte
		_, err = io.ReadFull(conn, skip[:])
	case 0x03:
		var l [1]byte
		if _, err = io.ReadFull(conn, l[:]); err == nil {
			skip := make([]byte, int(l[0])+2)
			_, err = io.ReadFull(conn, skip)
		}
	case 0x04:
		var skip [18]byte
		_, err = io.ReadFull(conn, skip[:])
	default:
		return nil, fmt.Errorf("socks5 unknown address type 0x%02x", hdr[3])
	}
	if err != nil {
		return nil, fmt.Errorf("socks5 drain bound addr: %w", err)
	}

	_ = conn.SetDeadline(time.Time{})
	ok = true
	return conn, nil
}

func newHTTPClientForProxy(proxyURL string, timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 12 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		// Disable keep-alives so long-idle SOCKS5/upstream tunnels never yield stale EOFs
		DisableKeepAlives:     true,
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   12 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	px := strings.TrimSpace(proxyURL)
	if px != "" {
		lower := strings.ToLower(px)
		if strings.HasPrefix(lower, "socks5://") || strings.HasPrefix(lower, "socks5h://") {
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialViaSocks5(ctx, px, addr)
			}
		} else if parsed, err := url.Parse(px); err == nil {
			tr.Proxy = http.ProxyURL(parsed)
		}
	}
	// Do not set Client.Timeout: it includes reading the response body and
	// would truncate long streaming generations after their headers arrived.
	return &http.Client{Transport: tr}
}
