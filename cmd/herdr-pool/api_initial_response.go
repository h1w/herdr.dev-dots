package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"

	"herdr-pool/internal/apipool"
)

const (
	// Connection setup (including proxies and TLS) should fail fast, but
	// providers can take tens of seconds to start a large generation. The
	// first-response limit includes setup. Neither timer delays a real error.
	apiConnectTimeout = 15 * time.Second
	// Non-Google providers share one initial-response window across attempts.
	apiInitialResponseTimeout = time.Minute
	// Google gets one longer window per attempt inside a finite shared budget.
	// Twice the attempt window naturally caps full silent stalls at two tries.
	apiGoogleInitialResponseTimeout = 2 * time.Minute
	apiGoogleResponseBudget         = 4 * time.Minute
	// A 429 already establishes the quota failure. Give the optional
	// structured Google quota details a much shorter budget to arrive.
	apiQuotaDetailTimeout = 500 * time.Millisecond
	// The peek buffer stays in front of the stream, so match the streaming
	// read size instead of adding many tiny reads.
	apiInitialResponseBuffer = 32 << 10
)

// The per-attempt initial-response limit. Non-Google providers keep the shared
// legacy window; Google allows a slow first response within the shared budget.
func (g *apiGateway) initialResponseTimeout() time.Duration {
	if g.route.provider.ID == googleStudioKeys.ID {
		if g.attemptTimeoutOverride > 0 {
			return g.attemptTimeoutOverride
		}
		return apiGoogleInitialResponseTimeout
	}
	if g.initialResponseTimeoutOverride > 0 {
		return g.initialResponseTimeoutOverride
	}
	return apiInitialResponseTimeout
}

// The total window across all attempts of one request. The existing override
// keeps its meaning as the total budget. A pinned Google key can never retry,
// so its total wait is only one attempt.
func (g *apiGateway) responseBudget() time.Duration {
	if g.route.provider.ID == googleStudioKeys.ID {
		budget := apiGoogleResponseBudget
		if g.initialResponseTimeoutOverride > 0 {
			budget = g.initialResponseTimeoutOverride
		}
		if g.route.pinned {
			if attempt := g.initialResponseTimeout(); attempt < budget {
				budget = attempt
			}
		}
		return budget
	}
	return g.initialResponseTimeout()
}

// apiOutputError records that upstream produced real response bytes before a
// pre-output failure. Such a request must never be submitted again.
type apiOutputError struct{ err error }

func (e *apiOutputError) Error() string { return e.err.Error() }
func (e *apiOutputError) Unwrap() error { return e.err }

func apiErrorHadOutput(err error) bool {
	var output *apiOutputError
	return errors.As(err, &output)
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
	peekErr  error
	closer   io.Closer
	ctx      context.Context
	cancel   context.CancelCauseFunc
	timer    *time.Timer
	released sync.Once
}

func (b *apiInitialResponseBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	// Peek consumes a pending read error when asking for one byte beyond
	// the buffered prefix. Deliver it with the last bytes of that prefix.
	if b.peekErr != nil && b.reader.Buffered() == 0 {
		err = b.peekErr
		b.peekErr = nil
	}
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

// An SSE endpoint can report an error as the first event of an HTTP 200.
// Inspect at most one buffer without consuming response bytes. Ignore only
// empty lines and comments (including OpenRouter keepalives). Once a real
// event is seen, no later event can cause this request to be sent again.
func (b *apiInitialResponseBody) firstSSEError() (int, []byte, error) {
	frameStart, lineStart, scanned := 0, 0, 0
	hasFields := false
	for {
		buf, _ := b.reader.Peek(b.reader.Buffered())
		for scanned < len(buf) {
			n := bytes.IndexByte(buf[scanned:], '\n')
			if n < 0 {
				scanned = len(buf)
				break
			}
			end := scanned + n
			line := bytes.TrimSuffix(buf[lineStart:end], []byte{'\r'})
			scanned, lineStart = end+1, end+1
			if len(line) != 0 {
				hasFields = hasFields || line[0] != ':'
				continue
			}
			if hasFields {
				status, raw := standaloneSSEError(buf[frameStart:scanned])
				return status, raw, nil
			}
			frameStart = scanned
		}
		if len(buf) == b.reader.Size() {
			return 0, nil, nil
		}
		if _, err := b.reader.Peek(len(buf) + 1); err != nil {
			if frameStart == len(buf) {
				// Only comments have arrived so far.
				return 0, nil, err
			}
			b.peekErr = err
			return 0, nil, nil
		}
	}
}

// failureHadOutput inspects the already buffered prefix once, on a failure or
// cancellation path, without rescanning chunked keepalives during parsing.
// A standalone retryable SSE error event is classified for failover, not output.
func (b *apiInitialResponseBody) failureHadOutput(isSSE bool, status int) bool {
	if status != 0 {
		return false
	}
	buf, _ := b.reader.Peek(b.reader.Buffered())
	if len(buf) == 0 {
		return false
	}
	if !isSSE {
		return true
	}
	for len(buf) > 0 {
		line, rest := buf, []byte(nil)
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			line, rest = buf[:i], buf[i+1:]
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(line) > 0 && line[0] != ':' {
			return true
		}
		buf = rest
	}
	return false
}

func standaloneSSEError(frame []byte) (int, []byte) {
	if !bytes.Contains(frame, apiSSEErrorField) {
		return 0, nil
	}
	// apiSSEData compacts in place. Keep the original frame byte-for-byte
	// intact in case it contains generated content or an unknown envelope.
	data := apiSSEData(bytes.Clone(frame))
	var envelope map[string]json.RawMessage
	var detail struct {
		Code int
	}
	if json.Unmarshal(data, &envelope) != nil || len(envelope) != 1 ||
		json.Unmarshal(envelope["error"], &detail) != nil ||
		(detail.Code != http.StatusTooManyRequests && !apipool.IsKeyFailure(detail.Code)) {
		return 0, nil
	}
	return detail.Code, data
}

// Reuse the normal quota and failover paths while preserving the original
// error source in telemetry. No part of this body is sent to OpenCode.
type apiStreamErrorBody struct{ io.ReadCloser }

func apiResponseSource(resp *http.Response) string {
	if _, ok := resp.Body.(*apiStreamErrorBody); ok {
		return "stream"
	}
	return ""
}
