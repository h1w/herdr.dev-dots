package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

const (
	// apiInitialResponseTimeout bounds connect, proxy TLS, headers, the first
	// body byte and a stalled error body for every gateway attempt. Fifteen
	// seconds keeps a silent key from holding the request when another key can
	// serve it, and still bounds a pinned or single-account attempt.
	apiInitialResponseTimeout = 15 * time.Second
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
