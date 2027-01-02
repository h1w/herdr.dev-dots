package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
)

const apiStreamFrameLimit = 64 << 10

var apiSSEErrorField = []byte(`"error"`)

// apiEvent is a value snapshot of one gateway transition. Keep reasons fixed
// and human-readable; provider text and request data must never enter events.
type apiEvent struct {
	AtMS       int64  `json:"at_ms"`
	Request    uint64 `json:"request"`
	Attempt    int    `json:"attempt"`
	Kind       string `json:"kind"`
	Account      string `json:"account,omitempty"`
	AccountLabel string `json:"account_label,omitempty"`
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model,omitempty"`
	Status     int    `json:"status,omitempty"`
	Source     string `json:"source,omitempty"`
	Reason     string `json:"reason,omitempty"`
	UntilMS    int64  `json:"until_ms,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	DeadlineMS int64  `json:"deadline_ms,omitempty"`
}

type apiActivity struct {
	gateway         *apiGateway
	request         uint64
	started         time.Time
	deadline        time.Time
	attemptStarted  time.Time
	attemptDeadline time.Time
	attempt         int
	localTimeout    bool
	lastHTTPStatus  int
	googleFailures  []geminiquota.Key
}

func (g *apiGateway) newActivityRequest() *apiActivity {
	started := time.Now()
	return &apiActivity{
		gateway: g, request: g.requests.Add(1), started: started,
		deadline: started.Add(g.responseBudget()),
	}
}

func (a *apiActivity) beginAttempt(account string) {
	a.attempt++
	a.localTimeout = false
	a.attemptStarted = time.Now()
	a.attemptDeadline = a.deadline
	if a.gateway.route.provider.ID == googleStudioKeys.ID {
		if next := a.attemptStarted.Add(a.gateway.initialResponseTimeout()); next.Before(a.attemptDeadline) {
			a.attemptDeadline = next
		}
	}
	a.emit("attempt", account, 0, "", time.Time{})
}

func (a *apiActivity) emit(kind, account string, status int, reason string, until time.Time) {
	a.emitFrom("", kind, account, status, reason, until)
}

func (a *apiActivity) emitFrom(source, kind, account string, status int, reason string, until time.Time) {
	g := a.gateway
	if g.route.activity == nil {
		return
	}
	if !safeAPIAccountID(account) {
		account = ""
	}
	e := apiEvent{
		AtMS: time.Now().UnixMilli(), Request: a.request, Attempt: a.attempt,
		Kind: kind, Account: account, Status: status, Reason: reason, Source: source,
	}
	if !until.IsZero() {
		e.UntilMS = until.UnixMilli()
	}
	if kind == "attempt" || source == "deadline" {
		deadline := a.deadline
		if (kind == "attempt" || kind == "error") && !a.attemptDeadline.IsZero() {
			deadline = a.attemptDeadline
		}
		if !deadline.IsZero() {
			e.DeadlineMS = deadline.UnixMilli()
		}
	}
	started := a.attemptStarted
	if started.IsZero() {
		started = a.started
	}
	e.DurationMS = max(0, time.Since(started).Milliseconds())
	g.route.activity(e)
}

func (a *apiActivity) stream(w http.ResponseWriter, r *http.Request, resp *http.Response, account string, knownFailure func() bool) {
	frameFailure := false
	if a.gateway.route.provider.ID != googleStudioKeys.ID && apipool.IsEventStream(resp.Header) {
		resp.Body = &apiErrorStreamBody{ReadCloser: resp.Body, onError: func(status int) {
			if frameFailure {
				return
			}
			frameFailure = true
			a.streamFailure(account, status, resp.Header)
		}}
	}
	a.emit("streaming", account, resp.StatusCode, "", time.Time{})
	streamAPIResponse(w, resp, func(err error, upstream bool) {
		failed := frameFailure || knownFailure != nil && knownFailure()
		if err == nil {
			if !failed {
				a.emit("success", account, resp.StatusCode, "", time.Time{})
			}
			return
		}
		if failed {
			return
		}
		if r.Context().Err() != nil {
			a.emit("canceled", account, resp.StatusCode, "Request canceled during streaming", time.Time{})
			return
		}
		if !upstream {
			a.emit("canceled", account, resp.StatusCode, "Client disconnected during streaming", time.Time{})
			return
		}
		a.emit("error", account, resp.StatusCode, "Provider stream truncated", time.Time{})
	})
}

// apiErrorStreamBody observes one bounded SSE data frame at a time and returns
// every byte to the caller unchanged.
type apiErrorStreamBody struct {
	io.ReadCloser
	frame     []byte
	lineSize  int
	lineLast  byte
	oversized bool
	finished  bool
	onError   func(int)
}

func (b *apiErrorStreamBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.observe(p[:n])
	}
	if err == io.EOF && !b.finished {
		b.finished = true
		b.finishFrame()
	}
	return n, err
}

func (b *apiErrorStreamBody) observe(data []byte) {
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			b.appendLine(data)
			return
		}
		b.appendLine(data[:i])
		if b.lineSize == 0 || b.lineSize == 1 && b.lineLast == '\r' {
			b.finishFrame()
		} else {
			b.appendFrame([]byte{'\n'})
		}
		b.lineSize, b.lineLast = 0, 0
		data = data[i+1:]
	}
}

func (b *apiErrorStreamBody) appendLine(part []byte) {
	if len(part) > 0 {
		b.lineSize = min(2, b.lineSize+len(part))
		b.lineLast = part[len(part)-1]
	}
	b.appendFrame(part)
}

func (b *apiErrorStreamBody) appendFrame(part []byte) {
	if b.oversized {
		return
	}
	if len(b.frame)+len(part) > apiStreamFrameLimit {
		clear(b.frame)
		b.frame = b.frame[:0]
		b.oversized = true
		return
	}
	b.frame = append(b.frame, part...)
}

func (b *apiErrorStreamBody) finishFrame() {
	if !b.oversized && len(b.frame) > 0 {
		data := apiSSEData(b.frame)
		var envelope struct {
			Error *struct {
				Code json.RawMessage `json:"code"`
			} `json:"error"`
		}
		if bytes.Contains(data, apiSSEErrorField) && json.Unmarshal(data, &envelope) == nil && envelope.Error != nil {
			var status int
			if json.Unmarshal(envelope.Error.Code, &status) != nil || status < 400 || status > 599 {
				status = 0
			}
			if b.onError != nil {
				b.onError(status)
			}
		}
	}
	clear(b.frame)
	b.frame = b.frame[:0]
	b.lineSize, b.lineLast = 0, 0
	b.oversized = false
}

func apiSSEData(frame []byte) []byte {
	data := frame
	write, hasData := 0, false
	for len(frame) > 0 {
		i := bytes.IndexByte(frame, '\n')
		line, rest := frame, []byte(nil)
		if i >= 0 {
			line, rest = frame[:i], frame[i+1:]
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if bytes.HasPrefix(line, []byte("data:")) {
			value := bytes.TrimPrefix(line, []byte("data:"))
			value = bytes.TrimPrefix(value, []byte{' '})
			if hasData {
				data[write] = '\n'
				write++
			}
			write += copy(data[write:], value)
			hasData = true
		}
		frame = rest
	}
	return data[:write]
}

func safeAPIAccountID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-.", r)) {
			return false
		}
	}
	return true
}

func apiStatusReason(status int) string {
	switch status {
	case 401:
		return "Provider authentication failed"
	case 402:
		return "Provider billing denied the request"
	case 403:
		return "Provider policy denied the request"
	case 408, 504:
		return "Provider timed out"
	case 429:
		return "Provider rate limited the request"
	case 502:
		return "Provider connection failed"
	case 503:
		return "Provider temporarily unavailable"
	default:
		if status >= 500 && status <= 599 {
			return "Provider server failed"
		}
		return "Provider returned an error"
	}
}
