package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

func initialResponseGateway(route apiRoute, timeout time.Duration) *apiGateway {
	return &apiGateway{
		route:                          route,
		client:                         &http.Client{},
		initialResponseTimeoutOverride: timeout,
	}
}

func initialResponseCall(g *apiGateway, target string) (*http.Response, error) {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(`{}`))
	return g.newActivityRequest().requestUpstream(req, target, []byte(`{}`), apiCredential{secret: "private-test-secret"})
}

// stallServer accepts one request, optionally sends a status and headers, then
// blocks until the client goes away. done is closed when the handler exits.
func stallServer(t *testing.T, status int, sendHeaders bool) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		_, _ = io.Copy(io.Discard, r.Body)
		if sendHeaders {
			w.WriteHeader(status)
			w.(http.Flusher).Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	return srv, done
}

func waitUpstreamClosed(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream connection was not closed")
	}
}

func requireInitialResponseTimeout(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an initial-response timeout")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout does not unwrap to context.DeadlineExceeded: %v", err)
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("timeout is not a net.Error timeout: %v", err)
	}
	for _, private := range []string{"private-test-secret", "127.0.0.1"} {
		if strings.Contains(err.Error(), private) {
			t.Fatalf("timeout leaked %q: %v", private, err)
		}
	}
}

func TestInitialResponseTimeoutIsUniform(t *testing.T) {
	if apiConnectTimeout != 15*time.Second || apiInitialResponseTimeout != time.Minute {
		t.Fatalf("unexpected connection/response limits %s/%s", apiConnectTimeout, apiInitialResponseTimeout)
	}
	for _, route := range []apiRoute{
		{allowed: []string{"a", "b"}},
		{allowed: []string{"a"}},
		{allowed: []string{"a", "b"}, pinned: true},
	} {
		if got := initialResponseGateway(route, 0).initialResponseTimeout(); got != apiInitialResponseTimeout {
			t.Fatalf("%+v default timeout = %s, want %s", route, got, apiInitialResponseTimeout)
		}
		if got := initialResponseGateway(route, 25*time.Millisecond).initialResponseTimeout(); got != 25*time.Millisecond {
			t.Fatalf("%+v injected timeout = %s", route, got)
		}
	}
}

func TestGoogleAttemptTimeoutAndSharedBudget(t *testing.T) {
	route := apiRoute{provider: googleStudioKeys}
	defaults := initialResponseGateway(route, 0)
	if defaults.initialResponseTimeout() != apiGoogleInitialResponseTimeout ||
		defaults.responseBudget() != apiGoogleResponseBudget ||
		defaults.initialResponseTimeout() != 120*time.Second ||
		defaults.responseBudget() != 240*time.Second {
		t.Fatalf("Google defaults = attempt %s budget %s", defaults.initialResponseTimeout(), defaults.responseBudget())
	}
	totalOnly := initialResponseGateway(route, 250*time.Millisecond)
	if totalOnly.initialResponseTimeout() != apiGoogleInitialResponseTimeout || totalOnly.responseBudget() != 250*time.Millisecond {
		t.Fatalf("total override = attempt %s budget %s", totalOnly.initialResponseTimeout(), totalOnly.responseBudget())
	}
	attempt := initialResponseGateway(route, 250*time.Millisecond)
	attempt.attemptTimeoutOverride = 80 * time.Millisecond
	if attempt.initialResponseTimeout() != 80*time.Millisecond || attempt.responseBudget() != 250*time.Millisecond {
		t.Fatalf("attempt override = attempt %s budget %s", attempt.initialResponseTimeout(), attempt.responseBudget())
	}
	compatible := initialResponseGateway(apiRoute{allowed: []string{"a", "b"}}, 250*time.Millisecond)
	if compatible.initialResponseTimeout() != 250*time.Millisecond || compatible.responseBudget() != 250*time.Millisecond {
		t.Fatalf("compatible override changed: attempt %s budget %s", compatible.initialResponseTimeout(), compatible.responseBudget())
	}
	pinnedRoute := apiRoute{provider: googleStudioKeys, pinned: true}
	pinned := initialResponseGateway(pinnedRoute, 0)
	if pinned.initialResponseTimeout() != apiGoogleInitialResponseTimeout || pinned.responseBudget() != apiGoogleInitialResponseTimeout {
		t.Fatalf("pinned Google limits = attempt %s budget %s", pinned.initialResponseTimeout(), pinned.responseBudget())
	}
	monitor := newActivityMonitor(pinnedRoute)
	if monitor.summary.InitialTimeoutMS != apiGoogleInitialResponseTimeout.Milliseconds() ||
		monitor.summary.AttemptTimeoutMS != apiGoogleInitialResponseTimeout.Milliseconds() {
		t.Fatalf("pinned Google activity = %d/%d", monitor.summary.InitialTimeoutMS, monitor.summary.AttemptTimeoutMS)
	}
}

func TestInitialResponseFailureHadOutput(t *testing.T) {
	for _, test := range []struct {
		name    string
		payload string
		sse     bool
		status  int
		want    bool
	}{
		{name: "empty", sse: true, want: false},
		{name: "SSE comments only", payload: ": keepalive\n\n: again\n", sse: true, want: false},
		{name: "SSE partial data", payload: `data: {"partial`, sse: true, want: true},
		{name: "standalone retryable SSE", payload: `data: {"error":{"code":503}}` + "\n\n", sse: true, status: 503, want: false},
		{name: "partial JSON", payload: `{"candidates":[`, sse: false, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := bufio.NewReaderSize(strings.NewReader(test.payload), 1024)
			if test.payload != "" {
				if _, err := reader.Peek(len(test.payload)); err != nil {
					t.Fatal(err)
				}
			}
			body := &apiInitialResponseBody{reader: reader}
			if got := body.failureHadOutput(test.sse, test.status); got != test.want {
				t.Fatalf("failureHadOutput = %v, want %v", got, test.want)
			}
		})
	}
}

func TestAPIConnectionLimitEndsOnGotConn(t *testing.T) {
	for _, reused := range []bool{false, true} {
		ctx, cancel := context.WithCancelCause(context.Background())
		ctx, stop := apiConnectTrace(ctx, cancel, 100*time.Millisecond)
		httptrace.ContextClientTrace(ctx).GotConn(httptrace.GotConnInfo{Reused: reused})
		select {
		case <-ctx.Done():
			t.Errorf("connection timer cut off generation (reused %v): %v", reused, context.Cause(ctx))
		case <-time.After(150 * time.Millisecond):
		}
		stop()
		cancel(context.Canceled)
	}
}

func TestAPIConnectionLimitBoundsMissingConnection(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	ctx, stop := apiConnectTrace(ctx, cancel, 30*time.Millisecond)
	defer stop()
	select {
	case <-ctx.Done():
		if !apiInitialResponseTimedOut(ctx) {
			t.Fatalf("connection failure: %v", context.Cause(ctx))
		}
	case <-time.After(time.Second):
		t.Fatal("connection never timed out")
	}
}

func TestInitialResponseTimeoutBeforeHeadersClosesUpstream(t *testing.T) {
	for _, route := range []apiRoute{
		{allowed: []string{"a", "b"}},
		{allowed: []string{"a"}},
		{allowed: []string{"a", "b"}, pinned: true},
	} {
		srv, done := stallServer(t, 0, false)
		g := initialResponseGateway(route, 100*time.Millisecond)
		started := time.Now()
		resp, err := initialResponseCall(g, srv.URL)
		elapsed := time.Since(started)
		if resp != nil {
			resp.Body.Close()
			t.Fatalf("%+v: stalled headers were reported as a response: %+v", route, resp)
		}
		requireInitialResponseTimeout(t, err)
		if elapsed < 50*time.Millisecond || elapsed > 5*time.Second {
			t.Fatalf("%+v: unexpected timeout duration: %s", route, elapsed)
		}
		waitUpstreamClosed(t, done)
	}
}

func TestInitialResponseTimeoutForBlockedTransport(t *testing.T) {
	// A connect or proxy TLS attempt that never produces a response behaves
	// like this transport: it only returns once its attempt context ends.
	g := initialResponseGateway(apiRoute{allowed: []string{"a", "b"}}, 50*time.Millisecond)
	g.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	resp, err := initialResponseCall(g, "http://fixture.invalid/v1")
	if resp != nil {
		t.Fatalf("blocked transport reported a response: %+v", resp)
	}
	requireInitialResponseTimeout(t, err)
}

func TestInitialResponseTimerStopsAfterFirstByte(t *testing.T) {
	const first, rest = "data: first\n\n", "data: rest\n\n"
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, first)
		w.(http.Flusher).Flush()
		select {
		case <-release:
			_, _ = io.WriteString(w, rest)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	g := initialResponseGateway(apiRoute{allowed: []string{"a", "b"}}, 300*time.Millisecond)
	resp, err := initialResponseCall(g, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	// Wait past the initial ceiling before the rest of the stream exists. An
	// armed timer would have canceled the request by now.
	time.Sleep(600 * time.Millisecond)
	close(release)
	data, err := io.ReadAll(resp.Body)
	if err != nil || string(data) != first+rest {
		t.Fatalf("stream after first byte = %q, %v", data, err)
	}
}

func TestInitialResponseRejectsEmptySuccessBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	g := initialResponseGateway(apiRoute{allowed: []string{"a", "b"}}, time.Second)
	resp, err := initialResponseCall(g, srv.URL)
	if resp != nil {
		resp.Body.Close()
		t.Fatalf("empty 2xx body was reported as success: %+v", resp)
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("empty 2xx body error = %v", err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("empty 2xx body was misreported as a timeout: %v", err)
	}
}

func TestInitialResponseTimeoutForStuckSuccessBody(t *testing.T) {
	srv, done := stallServer(t, http.StatusOK, true)
	g := initialResponseGateway(apiRoute{allowed: []string{"a", "b"}}, 100*time.Millisecond)
	started := time.Now()
	resp, err := initialResponseCall(g, srv.URL)
	elapsed := time.Since(started)
	if resp != nil {
		resp.Body.Close()
		t.Fatalf("stuck 2xx body was reported as success: %+v", resp)
	}
	requireInitialResponseTimeout(t, err)
	if elapsed < 50*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("unexpected timeout duration: %s", elapsed)
	}
	waitUpstreamClosed(t, done)
}

func TestInitialResponseBoundsStalledErrorBody(t *testing.T) {
	srv, done := stallServer(t, http.StatusTooManyRequests, true)
	g := initialResponseGateway(apiRoute{allowed: []string{"a", "b"}}, 150*time.Millisecond)
	started := time.Now()
	resp, err := initialResponseCall(g, srv.URL)
	if err != nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("error response = %+v, %v", resp, err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("headers were held for the body ceiling: %s", elapsed)
	}
	started = time.Now()
	_, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	elapsed := time.Since(started)
	requireInitialResponseTimeout(t, err)
	if elapsed < 50*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("unexpected body timeout duration: %s", elapsed)
	}
	waitUpstreamClosed(t, done)
}

func TestInitialResponseDoesNotWaitForStalledGoogleQuotaDetails(t *testing.T) {
	srv, done := stallServer(t, http.StatusTooManyRequests, true)
	g := initialResponseGateway(apiRoute{provider: googleStudioKeys}, 0)
	resp, err := initialResponseCall(g, srv.URL)
	if err != nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("quota response = %+v, %v", resp, err)
	}
	start := time.Now()
	_, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	requireInitialResponseTimeout(t, err)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("stalled quota details held up failover for %s", elapsed)
	}
	waitUpstreamClosed(t, done)
}

func TestInitialResponseErrorBodyStillDrains(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "quota detail")
	}))
	defer srv.Close()
	g := initialResponseGateway(apiRoute{allowed: []string{"a", "b"}}, time.Second)
	resp, err := initialResponseCall(g, srv.URL)
	if err != nil || resp == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("error response = %+v, %v", resp, err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(data) != "quota detail" {
		t.Fatalf("error body = %q, %v", data, err)
	}
}

func TestInitialResponseCancellationClosesUpstream(t *testing.T) {
	received := make(chan struct{})
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		_, _ = io.Copy(io.Discard, r.Body)
		close(received)
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-received
		cancel()
	}()
	g := initialResponseGateway(apiRoute{allowed: []string{"a", "b"}}, 10*time.Second)
	req := httptest.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{}`)).WithContext(ctx)
	started := time.Now()
	resp, err := g.newActivityRequest().requestUpstream(req, srv.URL, []byte(`{}`), apiCredential{secret: "private-test-secret"})
	elapsed := time.Since(started)
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error = %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("cancellation was not prompt: %s", elapsed)
	}
	waitUpstreamClosed(t, done)
}

type byteThenErrorBody struct {
	sent bool
	err  error
}

func (b *byteThenErrorBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		p[0] = 'x'
		return 1, b.err
	}
	return 0, io.EOF
}

func (b *byteThenErrorBody) Close() error { return nil }

func TestInitialResponseKeepsByteAndErrorFromFirstRead(t *testing.T) {
	g := initialResponseGateway(apiRoute{allowed: []string{"a", "b"}}, time.Second)
	g.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: &byteThenErrorBody{err: io.ErrUnexpectedEOF}}, nil
	})}
	resp, err := initialResponseCall(g, "http://fixture.invalid/v1")
	if err != nil || resp == nil {
		t.Fatalf("first byte was discarded: %+v, %v", resp, err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(data) != "x" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated first read = %q, %v", data, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
