package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestParseSocks5Proxy(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		wantURL  string
		wantHost string
		wantPort int
		wantUser string
		wantAuth bool
		wantErr  bool
	}{
		{
			name:     "bare host:port",
			in:       "185.22.14.9:1080",
			wantURL:  "socks5://185.22.14.9:1080",
			wantHost: "185.22.14.9",
			wantPort: 1080,
		},
		{
			name:     "socks5 with auth",
			in:       "socks5://alice:s3cr3t@proxy.example.com:10808",
			wantURL:  "socks5://alice:s3cr3t@proxy.example.com:10808",
			wantHost: "proxy.example.com",
			wantPort: 10808,
			wantUser: "alice",
			wantAuth: true,
		},
		{
			name:     "socks5h normalized to socks5",
			in:       "socks5h://127.0.0.1:1080",
			wantURL:  "socks5://127.0.0.1:1080",
			wantHost: "127.0.0.1",
			wantPort: 1080,
		},
		{
			name:     "host:port:user:pass format",
			in:       "198.51.100.7:9050:bob:pass123",
			wantURL:  "socks5://bob:pass123@198.51.100.7:9050",
			wantHost: "198.51.100.7",
			wantPort: 9050,
			wantUser: "bob",
			wantAuth: true,
		},
		{
			name:     "user:pass:host:port format",
			in:       "carol:pw@99:proxy.test:1081",
			wantURL:  "socks5://carol:pw%4099@proxy.test:1081",
			wantHost: "proxy.test",
			wantPort: 1081,
			wantUser: "carol",
			wantAuth: true,
		},
		{
			name:     "user:pass@host:port without scheme",
			in:       "dave:xyz@10.0.0.5:1080",
			wantURL:  "socks5://dave:xyz@10.0.0.5:1080",
			wantHost: "10.0.0.5",
			wantPort: 1080,
			wantUser: "dave",
			wantAuth: true,
		},
		{
			name:    "reject http scheme",
			in:      "http://1.2.3.4:8080",
			wantErr: true,
		},
		{
			name:    "reject missing port",
			in:      "socks5://1.2.3.4",
			wantErr: true,
		},
		{
			name:    "reject invalid port",
			in:      "socks5://1.2.3.4:99999",
			wantErr: true,
		},
		{
			name:    "reject empty",
			in:      "   ",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSocks5Proxy(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %+v", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.in, err)
			}
			if got.URL != tc.wantURL || got.Host != tc.wantHost || got.Port != tc.wantPort ||
				got.Username != tc.wantUser || got.HasAuth != tc.wantAuth {
				t.Fatalf("got %+v, want url=%q host=%q port=%d user=%q auth=%v",
					got, tc.wantURL, tc.wantHost, tc.wantPort, tc.wantUser, tc.wantAuth)
			}
		})
	}
}

func TestContainerProxyURL(t *testing.T) {
	cases := []struct {
		in           string
		want         string
		wantLoopback bool
	}{
		{"socks5://127.0.0.1:1080", "socks5://host.containers.internal:1080", true},
		{"socks5://user:pass@localhost:1080", "socks5://user:pass@host.containers.internal:1080", true},
		{"socks5h://[::1]:9050", "socks5://host.containers.internal:9050", true},
		{"socks5://185.22.14.9:1080", "socks5://185.22.14.9:1080", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, gotLoopback := containerProxyURL(tc.in)
		if got != tc.want || gotLoopback != tc.wantLoopback {
			t.Errorf("containerProxyURL(%q) = (%q, %v), want (%q, %v)", tc.in, got, gotLoopback, tc.want, tc.wantLoopback)
		}
	}
}

// startMinimalSocks5 starts a minimal RFC 1928 SOCKS5 TCP proxy for testing.
func startMinimalSocks5(t *testing.T, wantUser, wantPass string) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handleMinimalSocks5Conn(c, wantUser, wantPass)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func handleMinimalSocks5Conn(c net.Conn, wantUser, wantPass string) {
	defer c.Close()
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c, hdr); err != nil || hdr[0] != 5 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}

	if wantUser != "" {
		_, _ = c.Write([]byte{5, 2}) // user/pass auth
		ah := make([]byte, 2)
		if _, err := io.ReadFull(c, ah); err != nil {
			return
		}
		uBytes := make([]byte, ah[1])
		if _, err := io.ReadFull(c, uBytes); err != nil {
			return
		}
		pLen := make([]byte, 1)
		if _, err := io.ReadFull(c, pLen); err != nil {
			return
		}
		pBytes := make([]byte, pLen[0])
		if _, err := io.ReadFull(c, pBytes); err != nil {
			return
		}
		if string(uBytes) != wantUser || string(pBytes) != wantPass {
			_, _ = c.Write([]byte{1, 1}) // auth failure
			return
		}
		_, _ = c.Write([]byte{1, 0}) // auth success
	} else {
		_, _ = c.Write([]byte{5, 0}) // no auth
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil || req[0] != 5 || req[1] != 1 {
		return
	}
	var host string
	switch req[3] {
	case 1: // IPv4
		b := make([]byte, 4)
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 3: // Domain
		lb := make([]byte, 1)
		if _, err := io.ReadFull(c, lb); err != nil {
			return
		}
		b := make([]byte, lb[0])
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = string(b)
	case 4: // IPv6
		b := make([]byte, 16)
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = net.IP(b).String()
	default:
		return
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(c, portBuf); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf)

	upstream, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), 3*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer upstream.Close()
	_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})

	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstream, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, upstream); done <- struct{}{} }()
	<-done
}

func TestCheckSocks5ProxyGreenYellowRed(t *testing.T) {
	var responseDelay time.Duration
	ipSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if responseDelay > 0 {
			time.Sleep(responseDelay)
		}
		_, _ = fmt.Fprint(w, "ip=203.0.113.42\nloc=DE\n")
	}))
	defer ipSrv.Close()

	origEndpoints := proxyProbeEndpoints
	proxyProbeEndpoints = []probeEndpoint{
		{
			name: "test-trace",
			url:  ipSrv.URL,
			parse: origEndpoints[0].parse,
		},
	}
	defer func() { proxyProbeEndpoints = origEndpoints }()

	socksAddr, closeSocks := startMinimalSocks5(t, "u1", "p1")
	defer closeSocks()

	// 1. Fast authenticated proxy => green ("ok")
	responseDelay = 0
	resOK := checkSocks5Proxy(context.Background(), ProxyEntry{
		ID:  "proxy-1",
		URL: "socks5://u1:p1@" + socksAddr,
	})
	if resOK.Status != "ok" || resOK.ExitIP != "203.0.113.42" || resOK.Country != "DE" || resOK.PingMs <= 0 {
		t.Fatalf("expected green ok result, got %+v", resOK)
	}

	// 2. Slow authenticated proxy => yellow ("slow")
	responseDelay = 680 * time.Millisecond
	resSlow := checkSocks5Proxy(context.Background(), ProxyEntry{
		ID:  "proxy-1",
		URL: "socks5://u1:p1@" + socksAddr,
	})
	if resSlow.Status != "slow" || resSlow.ExitIP != "203.0.113.42" || resSlow.PingMs <= proxySlowThresholdMs {
		t.Fatalf("expected yellow slow result (>%dms), got %+v", proxySlowThresholdMs, resSlow)
	}

	// 3. Wrong credentials => red ("error")
	responseDelay = 0
	resBadAuth := checkSocks5Proxy(context.Background(), ProxyEntry{
		ID:  "proxy-1",
		URL: "socks5://u1:wrong@" + socksAddr,
	})
	if resBadAuth.Status != "error" || resBadAuth.ExitIP != "" || resBadAuth.LastError == "" {
		t.Fatalf("expected red error result on bad auth, got %+v", resBadAuth)
	}
}

func TestApplyProxyEditUpdatesReferencesAndContainerPlans(t *testing.T) {
	tmp := t.TempDir()
	p := Paths{
		ConfigDir:    tmp,
		DataDir:      tmp,
		HarnessesDir: tmp + "/harnesses",
	}
	profDir := p.ProfileDir("agy", "custom")
	if err := saveProfileMeta(profDir, ProfileMeta{
		Harness:      "agy",
		Name:         "Custom",
		SandboxProxy: "proxy-1",
	}); err != nil {
		t.Fatalf("saveProfileMeta: %v", err)
	}

	reg := Registry{
		Image:    "localhost/usage-streamer:latest",
		BasePort: 18080,
		Proxies: []ProxyEntry{
			{
				ID:      "proxy-1",
				Label:   "NL Old",
				URL:     "socks5://olduser:oldpass@127.0.0.1:1092",
				Host:    "127.0.0.1",
				Port:    1092,
				HasAuth: true,
				Status:  "ok",
				ExitIP:  "212.34.130.54",
				Country: "NL",
				PingMs:  95,
			},
			{
				ID:   "proxy-2",
				URL:  "socks5://10.0.0.2:1080",
				Host: "10.0.0.2",
				Port: 1080,
			},
		},
		Accounts: []Account{
			{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", ShowUsage: true, AllowHerdr: true, ProxyID: "proxy-1"},
			{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", ShowUsage: true, AllowHerdr: true, ProxyID: "proxy-1"},
		},
	}

	plansBefore, _ := computePlans(p, reg, "img123")
	if len(plansBefore) != 1 || !plansBefore[0].NeedsHostLoopback {
		t.Fatalf("expected 1 plan with NeedsHostLoopback=true, got %+v", plansBefore)
	}

	// Duplicate URL of another proxy must fail.
	if _, err := applyProxyEdit(p, &reg, "proxy-1", "10.0.0.2:1080", false, ""); err == nil {
		t.Fatalf("expected duplicate URL error")
	}

	// Edit proxy-1 URL and label -> preserves ID, clears stale probe state, updates container plan spec hash.
	res, err := applyProxyEdit(p, &reg, "proxy-1", "newuser:newpass@185.22.14.9:10808", true, "DE Fast")
	if err != nil {
		t.Fatalf("applyProxyEdit: %v", err)
	}
	if !res.URLChanged {
		t.Fatalf("expected URLChanged=true")
	}
	if res.AffectedAccounts != 2 || res.AffectedProfiles != 1 {
		t.Fatalf("expected affected accounts=2 profiles=1, got accounts=%d profiles=%d", res.AffectedAccounts, res.AffectedProfiles)
	}
	if res.Updated.ID != "proxy-1" || res.Updated.Label != "DE Fast" || res.Updated.URL != "socks5://newuser:newpass@185.22.14.9:10808" {
		t.Fatalf("unexpected updated entry: %+v", res.Updated)
	}
	if res.Updated.Status != "unchecked" || res.Updated.ExitIP != "" || res.Updated.PingMs != 0 {
		t.Fatalf("expected stale check fields cleared, got %+v", res.Updated)
	}

	plansAfter, _ := computePlans(p, reg, "img123")
	if len(plansAfter) != 1 {
		t.Fatalf("expected 1 plan after edit, got %+v", plansAfter)
	}
	if plansAfter[0].SpecHash == plansBefore[0].SpecHash {
		t.Fatalf("expected SpecHash to change when proxy URL changed")
	}
	if plansAfter[0].NeedsHostLoopback {
		t.Fatalf("expected NeedsHostLoopback=false after switching from 127.0.0.1 to public IP")
	}
	for _, s := range plansAfter[0].Slots {
		if s.ProxyURL != "socks5://newuser:newpass@185.22.14.9:10808" {
			t.Fatalf("expected slot %s to inherit edited proxy URL, got %q", s.ID, s.ProxyURL)
		}
	}

	// Label-only edit must NOT mark URLChanged or wipe probe state.
	reg.Proxies[0].Status = "ok"
	reg.Proxies[0].ExitIP = "185.22.14.9"
	resLabel, err := applyProxyEdit(p, &reg, "proxy-1", "", true, "DE Renamed")
	if err != nil {
		t.Fatalf("label-only edit failed: %v", err)
	}
	if resLabel.URLChanged || resLabel.Updated.Status != "ok" || resLabel.Updated.Label != "DE Renamed" {
		t.Fatalf("unexpected label-only result: %+v", resLabel)
	}
}
