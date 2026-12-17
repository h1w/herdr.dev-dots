package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
)

func TestAPIActivityConcurrentRequestsAreUniqueAndSanitized(t *testing.T) {
	route, _, cfg := compatibleFixture(t, "fixture", "")
	var mu sync.Mutex
	var events []apiEvent
	route.activity = func(e apiEvent) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	g := apiGateway{route: route, token: "fixture-token", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		return fixtureReply(200, "ok"), nil
	})}}

	const callers = 8
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
			if w.Code != 200 || w.Body.String() != "ok" {
				t.Errorf("gateway returned %d: %s", w.Code, w.Body.String())
			}
		}()
	}
	wg.Wait()

	mu.Lock()
	got := append([]apiEvent(nil), events...)
	mu.Unlock()
	byRequest := make(map[uint64][]apiEvent)
	for _, e := range got {
		if e.Request == 0 {
			t.Fatal("request ID was zero")
		}
		byRequest[e.Request] = append(byRequest[e.Request], e)
	}
	if len(byRequest) != callers {
		t.Fatalf("got %d distinct request IDs, want %d", len(byRequest), callers)
	}
	for request, seq := range byRequest {
		if len(seq) != 3 || seq[0].Kind != "attempt" || seq[1].Kind != "streaming" || seq[2].Kind != "success" {
			t.Fatalf("request %d has unexpected events: %+v", request, seq)
		}
		if seq[0].Attempt != 1 || seq[1].Attempt != 1 || seq[2].Attempt != 1 || seq[0].Account == "" {
			t.Fatalf("request %d has incomplete attempt data: %+v", request, seq)
		}
		for _, e := range seq {
			if e.Account != "" && !safeAPIAccountID(e.Account) {
				t.Fatalf("unsafe account identifier: %+v", e)
			}
		}
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{g.token, "example", "messages", cfg.Keys[0].APIKey, cfg.Keys[1].APIKey} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("activity leaked request data or credential %q", secret)
		}
	}
}

func TestAPIActivityRetryKeepsRequestAndIncrementsAttempt(t *testing.T) {
	route, _, _ := compatibleFixture(t, "fixture", "")
	var events []apiEvent
	route.activity = func(e apiEvent) { events = append(events, e) }
	calls := 0
	g := apiGateway{route: route, token: "token", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return fixtureReply(429, "private upstream detail"), nil
		}
		return fixtureReply(200, "ok"), nil
	})}}
	w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
	if w.Code != 200 {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	want := []string{"attempt", "error", "attempt", "streaming", "success"}
	if len(events) != len(want) {
		t.Fatalf("unexpected events: %+v", events)
	}
	request := events[0].Request
	for i, kind := range want {
		if events[i].Kind != kind || events[i].Request != request {
			t.Fatalf("event %d: %+v", i, events[i])
		}
	}
	if events[0].Attempt != 1 || events[1].Attempt != 1 || events[2].Attempt != 2 || events[3].Attempt != 2 || events[4].Attempt != 2 || events[1].Status != 429 || !strings.Contains(events[1].Reason, "429") {
		t.Fatalf("retry details missing: %+v", events)
	}
	raw, _ := json.Marshal(events)
	if strings.Contains(string(raw), "private upstream detail") || strings.Contains(string(raw), "token") {
		t.Fatalf("event leaked upstream data: %s", raw)
	}
}

type errorAfterPayload struct {
	payload []byte
	done    bool
}

func (r *errorAfterPayload) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		return copy(p, r.payload), nil
	}
	return 0, errors.New("private transport failure")
}

func (*errorAfterPayload) Close() error { return nil }

type fragmentedReader struct {
	data  []byte
	chunk int
}

func (r *fragmentedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(r.chunk, len(p), len(r.data))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

func TestGoogleSSEQuotaErrorSuppressesSuccessAndDuplicateTruncation(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	var events []apiEvent
	route.activity = func(e apiEvent) { events = append(events, e) }
	const payload = "data: {}\n\n" + `data: {"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Please retry in 35s."}}` + "\n\n"
	g := apiGateway{route: route, token: "token", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"Text/Event-Stream; charset=utf-8"}}, Body: &errorAfterPayload{payload: []byte(payload)}}, nil
	})}}
	req := httptest.NewRequest(http.MethodPost, googleTestPath, strings.NewReader(`{"contents":[]}`))
	req.Header.Set("x-goog-api-key", "token")
	func() {
		defer func() {
			if recovered := recover(); recovered != http.ErrAbortHandler {
				t.Fatalf("stream should preserve abort behavior, got %v", recovered)
			}
		}()
		g.ServeHTTP(httptest.NewRecorder(), req)
	}()
	want := []string{"attempt", "streaming", "error"}
	if len(events) != len(want) {
		t.Fatalf("unexpected events: %+v", events)
	}
	for i, kind := range want {
		if events[i].Kind != kind {
			t.Fatalf("event %d: %+v", i, events[i])
		}
	}
	if events[2].Status != 429 || events[2].UntilMS <= 0 || !strings.Contains(events[2].Reason, "limit") {
		t.Fatalf("quota event lacks sanitized reason or reset: %+v", events[2])
	}
	raw, _ := json.Marshal(events)
	if strings.Contains(string(raw), "retry in") || strings.Contains(string(raw), "private") {
		t.Fatalf("event leaked provider message: %s", raw)
	}
}

func TestGoogleSSEUnavailableThenQuotaReportsOnce(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	var events []apiEvent
	route.activity = func(e apiEvent) { events = append(events, e) }
	const payload = "data: {}\n\n" + `data: {"error":{"code":503,"status":"UNAVAILABLE","message":"private provider detail"}}` + "\n\n" +
		`data: {"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Please retry in 35s."}}` + "\n\n"
	g := apiGateway{route: route, token: "token", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(payload))}, nil
	})}}
	started := time.Now()
	w := callGoogleGateway(&g, googleTestPath, "token")
	if w.Code != 200 || w.Body.String() != payload {
		t.Fatalf("changed SSE response: %d %q", w.Code, w.Body.String())
	}
	if len(events) != 3 || events[0].Kind != "attempt" || events[1].Kind != "streaming" || events[2].Kind != "error" || events[2].Status != 503 || !strings.Contains(events[2].Reason, "unavailable") || events[2].UntilMS <= started.UnixMilli() {
		t.Fatalf("unexpected SSE 503 events: %+v", events)
	}
	failures, err := (apipool.Store{DataDir: route.paths.DataDir}).Load()
	if err != nil || failures.Blocked(googleStudioKeys.ID, "gai-1", "gemini-4-hydrogen", started).Status != 503 ||
		failures.Blocked(googleStudioKeys.ID, "gai-2", "gemini-4-hydrogen", started).Status != 0 {
		t.Fatalf("stream failure must pause only the affected key: %v", err)
	}
	raw, _ := json.Marshal(events)
	if strings.Contains(string(raw), "private provider detail") {
		t.Fatalf("event leaked SSE content: %s", raw)
	}
	state, err := (geminiquota.Store{DataDir: route.paths.DataDir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if v := state.Blocked(geminiquota.Key{ID: "gai-1", Project: "a"}, "gemini-4-hydrogen", started); v.Window != "unknown" || v.Until.Before(started.Add(35*time.Second)) {
		t.Fatalf("429 quota after 503 was not recorded: %+v", v)
	}
}

func TestCompatibleSSEProviderErrorFramePreventsFalseSuccess(t *testing.T) {
	route, _, _ := compatibleFixture(t, "fixture", "")
	var events []apiEvent
	route.activity = func(e apiEvent) { events = append(events, e) }
	const payload = "data: {}\r\n\r\ndata: {\"error\": {\"code\": 503,\r\n" +
		"data: \"message\": \"private provider detail\"}}\r\n\r\n"
	g := apiGateway{route: route, token: "token", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		resp := fixtureReply(200, "")
		resp.Header.Set("Content-Type", "TEXT/EVENT-STREAM; charset=utf-8")
		resp.Body = io.NopCloser(&fragmentedReader{data: []byte(payload), chunk: 1})
		return resp, nil
	})}}
	w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
	if w.Code != 200 || w.Body.String() != payload {
		t.Fatalf("changed provider stream: %d %q", w.Code, w.Body.String())
	}
	if len(events) != 3 || events[0].Kind != "attempt" || events[1].Kind != "streaming" || events[2].Kind != "error" || events[2].Status != 503 || events[2].UntilMS <= 0 || strings.Contains(events[2].Reason, "private") {
		t.Fatalf("provider SSE error was not safely reported: %+v", events)
	}
}

func TestCompatibleSSEQuotaAppliesToNextRequestWithoutMonitor(t *testing.T) {
	route, _, _ := compatibleFixture(t, "fixture", "")
	const payload = "data: {}\n\n" + `data: {"error":{"code":429}}` + "\n\n"
	calls := 0
	g := apiGateway{route: route, token: "token", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return fixtureReply(200, payload), nil
	})}}
	for i := 1; i <= 2; i++ {
		w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
		if w.Code != 200 || w.Body.String() != payload || calls != i {
			t.Fatalf("request %d was replayed or modified: response %d, attempts %d", i, w.Code, calls)
		}
	}
	w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
	if w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" || !strings.Contains(w.Body.String(), "429") || calls != 2 {
		t.Fatalf("expected a local terminal block after two 429 streams: %d, attempts %d", w.Code, calls)
	}
}

func TestCompatibleSSEErrorWithNonnumericCodeOmitsStatus(t *testing.T) {
	route, _, _ := compatibleFixture(t, "fixture", "")
	var events []apiEvent
	route.activity = func(e apiEvent) { events = append(events, e) }
	const payload = `data: {"error":{"code":"server_error","message":"private"}}` + "\n\n"
	g := apiGateway{route: route, token: "token", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		return fixtureReply(200, payload), nil
	})}}
	w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
	if w.Code != 200 || w.Body.String() != payload || len(events) != 3 || events[2].Kind != "error" || events[2].Status != 0 {
		t.Fatalf("nonnumeric SSE error was not safely classified: %d %+v", w.Code, events)
	}
	raw, _ := json.Marshal(events[2])
	if strings.Contains(string(raw), "status") || strings.Contains(string(raw), "private") {
		t.Fatalf("unsafe status or message emitted: %s", raw)
	}
}

func TestCompatibleSSELiteralErrorAndOversizedFrameDoNotFail(t *testing.T) {
	route, _, _ := compatibleFixture(t, "fixture", "")
	var events []apiEvent
	route.activity = func(e apiEvent) { events = append(events, e) }
	oversized := `data: {"error":{"code":503,"padding":"` + strings.Repeat("x", apiStreamFrameLimit) + `"}}` + "\n\n"
	literal := `data: {"choices":[{"delta":{"content":"the word error is ordinary text"}}]}` + "\n\n"
	payload := oversized + literal
	g := apiGateway{route: route, token: "token", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		return fixtureReply(200, payload), nil
	})}}
	w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
	if w.Code != 200 || w.Body.String() != payload {
		t.Fatal("oversized or literal error frame changed the response")
	}
	if len(events) != 3 || events[0].Kind != "attempt" || events[1].Kind != "streaming" || events[2].Kind != "success" {
		t.Fatalf("normal stream marked failed: %+v", events)
	}
}

func TestAPICredentialsExposeOnlySafeConfiguredLabels(t *testing.T) {
	route, _, cfg := compatibleFixture(t, "fixture", "")
	cfg.Keys[0].Label = "Friendly key"
	cfg.Keys[1].Label = "contains-" + cfg.Keys[1].APIKey + "-secret"
	if err := saveAPIKeyConfig(route.paths, route.provider, cfg); err != nil {
		t.Fatal(err)
	}
	_, credentials, err := route.credentials()
	if err != nil {
		t.Fatal(err)
	}
	if credentials[cfg.Keys[0].ID].label != "Friendly key" || credentials[cfg.Keys[1].ID].label != "" {
		t.Fatalf("unsafe label projection: %q, %q", credentials[cfg.Keys[0].ID].label, credentials[cfg.Keys[1].ID].label)
	}
	cfg.Keys[1].Label = "{env:API_SECRET}"
	if err := saveAPIKeyConfig(route.paths, route.provider, cfg); err != nil {
		t.Fatal(err)
	}
	_, credentials, err = route.credentials()
	if err != nil || credentials[cfg.Keys[1].ID].label != "" {
		t.Fatalf("template label was not suppressed: %q, %v", credentials[cfg.Keys[1].ID].label, err)
	}
}

func TestAPIActivityClassifiesProviderAndTransportFailures(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		status       int
		transportErr bool
	}{
		{name: "provider unavailable", status: 503, reason: "temporarily unavailable"},
		{name: "authentication", status: 401, reason: "authentication failed"},
		{name: "billing", status: 402, reason: "billing"},
		{name: "policy", status: 403, reason: "policy denied"},
		{name: "request timeout", status: 408, reason: "timed out"},
		{name: "gateway timeout", status: 504, reason: "timed out"},
		{name: "transport", status: 0, reason: "connection failed", transportErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			route, _, _ := compatibleFixture(t, "fixture", "")
			var events []apiEvent
			route.activity = func(e apiEvent) { events = append(events, e) }
			g := apiGateway{route: route, token: "token", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
				if test.transportErr {
					return nil, errors.New("secret-bearing transport error")
				}
				return fixtureReply(test.status, "secret-bearing provider response"), nil
			})}}
			w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
			status := test.status
			if test.transportErr {
				status = 502
			}
			if w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" || len(events) != 5 ||
				events[4].Kind != "blocked" || events[4].Status != status || events[4].UntilMS <= 0 {
				t.Fatalf("unexpected response %d and events %+v", w.Code, events)
			}
			for i, id := range route.allowed {
				start, failure := events[2*i], events[2*i+1]
				if (failure.Source == "network") != test.transportErr {
					t.Fatalf("network vs HTTP classification: %+v", failure)
				}
				if start.Kind != "attempt" || start.Account != id || start.Attempt != i+1 ||
					failure.Kind != "error" || failure.Account != id || failure.Attempt != i+1 ||
					failure.Status != status || !strings.Contains(failure.Reason, test.reason) || failure.UntilMS <= 0 {
					t.Fatalf("wrong failure on attempt %d: %+v", i+1, events)
				}
			}
			raw, _ := json.Marshal(events)
			if strings.Contains(string(raw), "secret-bearing") || strings.Contains(w.Body.String(), "secret-bearing") {
				t.Fatalf("failure data leaked: %s", raw)
			}
		})
	}
}

func TestAPIActivityLocalCooldownHasNoAccountOrAttempt(t *testing.T) {
	route, _, cfg := compatibleFixture(t, "fixture", "")
	var events []apiEvent
	route.activity = func(e apiEvent) { events = append(events, e) }
	store := apipool.Store{DataDir: route.paths.DataDir}
	for _, key := range cfg.Keys[:2] {
		if _, err := store.Observe(route.provider.ID, key.ID, sampleAPIModel, time.Now(), 429, http.Header{"Retry-After": {"120"}}); err != nil {
			t.Fatal(err)
		}
	}
	g := apiGateway{route: route, token: "token", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("cooldown block reached upstream")
		return nil, nil
	})}}
	w := compatibleCall(&g, "/v1/chat/completions", sampleAPIRequest)
	if w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" || len(events) != 1 ||
		events[0].Kind != "blocked" || events[0].Status != 429 || events[0].Attempt != 0 ||
		events[0].Account != "" || events[0].UntilMS <= 0 || !strings.Contains(events[0].Reason, "429") {
		t.Fatalf("unexpected local cooldown: response %d events %+v", w.Code, events)
	}
}
