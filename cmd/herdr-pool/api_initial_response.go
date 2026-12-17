package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http/httptrace"
	"sync"
	"time"
)

const (
	// Connection setup (including proxies and TLS) should fail fast, but
	// providers can take tens of seconds to start a large generation. The
	// first-response limit includes setup. Neither timer delays a real error.
	apiConnectTimeout         = 15 * time.Second
	apiInitialResponseTimeout = time.Minute
	// A 429 already establishes the quota failure. Give the optional
	// structured Google quota details a much shorter budget to arrive.
	apiQuotaDetailTimeout = 500 * time.Millisecond
	// The peek buffer stays in front of the stream, so match the streaming
	// read size instead of adding many tiny reads.
	apiInitialResponseBuffer = 32 << 10
)

// initialResponseTimeout is the per-attempt ceiling. Tests inject a shorter
// interval through the gateway field; zero keeps the production value.
func (g *apiGateway) initialResponseTimeout() time.Duration {
	if g.initialResponseTimeoutOverride > 0 {
		return g.initialResponseTimeoutOverride
	}
	return apiInitialResponseTimeout
}

func apiInitialResponseTimedOut(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), context.DeadlineExceeded)
}

// GotConn includes the proxy handshake and TLS, and also fires for a reused
// connection. Keep the overall attempt timer independent so connection setup
// never adds another full response window.
func apiConnectTrace(ctx context.Context, cancel context.CancelCauseFunc, limit time.Duration) (context.Context, func()) {
	timer := time.AfterFunc(limit, func() { cancel(context.DeadlineExceeded) })
	stop := func() { timer.Stop() }
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { stop() },
	}), stop
}

// apiInitialResponseBody passes an upstream body through unchanged while
// releasing the attempt context on EOF or Close. The bufio.Reader in front of
// it is what lets request peek at the first byte without losing bytes or an
// error that a single Read returned together with data.
type apiInitialResponseBody struct {
	reader   *bufio.Reader
	closer   io.Closer
	ctx      context.Context
	cancel   context.CancelCauseFunc
	timer    *time.Timer
	released sync.Once
}

func (b *apiInitialResponseBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	if err != nil {
		b.release()
		if apiInitialResponseTimedOut(b.ctx) {
			return n, context.DeadlineExceeded
		}
	}
	return n, err
}

func (b *apiInitialResponseBody) Close() error {
	b.release()
	return b.closer.Close()
}

func (b *apiInitialResponseBody) release() {
	b.released.Do(func() {
		b.timer.Stop()
		b.cancel(context.Canceled)
	})
}
