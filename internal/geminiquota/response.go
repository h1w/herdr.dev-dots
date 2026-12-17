package geminiquota

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// TrackResponse observes the provider's final input-token count without
// delaying the first byte or replaying a stream. Missing usage stays unknown.
func (s Store) TrackResponse(resp *http.Response, key Key, model string) {
	s.TrackResponseWithProviderError(resp, key, model, nil)
}

// TrackResponseWithProviderError reports recognized provider errors from SSE
// while preserving response bytes and existing quota tracking behavior.
func (s Store) TrackResponseWithProviderError(resp *http.Response, key Key, model string, onError func(int, []Violation)) {
	stream := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	started := time.Now()
	s.markAvailable(model, started)
	quotaRecorded, errorReported := false, false
	resp.Body = &usageBody{ReadCloser: resp.Body, stream: stream, record: func(n int64) {
		// Once streaming has begun the response must remain usable even if
		// the local volume becomes temporarily unwritable.
		_ = s.AddTokens(key, model, started, n)
	}, providerError: func(status int, raw []byte) {
		// Google may signal an error inside a successful HTTP stream. Keep
		// the stream intact and never replay this request.
		now := time.Now()
		var violations []Violation
		if status == 429 && !quotaRecorded {
			violations = Parse429(now, nil, raw)
			_ = s.Observe(key, model, now, violations)
			quotaRecorded = true
		}
		if onError != nil && !errorReported {
			onError(status, violations)
			errorReported = true
		}
	}}
}

type usageBody struct {
	io.ReadCloser
	stream        bool
	buf           []byte
	skip          bool
	tokens        int64
	record        func(int64)
	providerError func(int, []byte)
}

func (b *usageBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	for data := p[:n]; len(data) > 0; {
		part, rest, complete := data, []byte(nil), false
		if b.stream {
			part, rest, complete = bytes.Cut(data, []byte{'\n'})
		}
		if len(b.buf)+len(part) > 2<<20 {
			b.skip = true
		}
		if !b.skip {
			b.buf = append(b.buf, part...)
		}
		if complete {
			b.consume()
		}
		data = rest
	}
	if err == io.EOF && b.record != nil {
		b.consume()
		if b.tokens > 0 {
			b.record(b.tokens)
		}
		b.record = nil
	}
	return n, err
}

func (b *usageBody) consume() {
	line, skip := bytes.TrimSpace(b.buf), b.skip
	b.buf, b.skip = b.buf[:0], false
	if skip || len(line) == 0 {
		return
	}
	if b.stream {
		var ok bool
		if line, ok = bytes.CutPrefix(line, []byte("data:")); !ok {
			return
		}
	}
	var reply struct {
		Error *struct {
			Code   int    `json:"code"`
			Status string `json:"status"`
		}
		UsageMetadata struct{ PromptTokenCount int64 }
		Usage         struct {
			PromptTokens int64 `json:"prompt_tokens"`
		}
	}
	if json.Unmarshal(line, &reply) == nil {
		// SSE frames can repeat the cumulative count.
		b.tokens = max(b.tokens, reply.UsageMetadata.PromptTokenCount, reply.Usage.PromptTokens)
		if b.providerError != nil && reply.Error != nil && (reply.Error.Code == 429 && reply.Error.Status == "RESOURCE_EXHAUSTED" || reply.Error.Code == 503 && reply.Error.Status == "UNAVAILABLE") {
			b.providerError(reply.Error.Code, line)
		}
	}
}
