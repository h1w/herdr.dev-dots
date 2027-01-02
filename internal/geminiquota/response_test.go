package geminiquota

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestTrackStreamingAndJSONUsage(t *testing.T) {
	for _, test := range []struct {
		name, typ, body string
		want            int64
	}{
		{"native", "application/json", "{\n  \"usageMetadata\":{\"promptTokenCount\":42}\n}", 42},
		{"stream", "text/event-stream; charset=utf-8", "data: {\"usageMetadata\":{\"promptTokenCount\":51}}\r\n\r\ndata: {\"usageMetadata\":{\"promptTokenCount\":51}}\n\ndata: [DONE]\n", 51},
		{"openai", "text/event-stream", "data: {\"usage\":{\"prompt_tokens\":31}}", 31},
		{"no usage", "application/json", `{"text":"usageMetadata","promptTokenCount":3}`, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := Store{DataDir: t.TempDir()}
			key := Key{ID: "gai-1"}
			resp := &http.Response{Header: http.Header{"Content-Type": {test.typ}}, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(test.body)))}
			store.TrackResponse(resp, key, "gemini-test")
			got, err := io.ReadAll(resp.Body)
			if err != nil || string(got) != test.body {
				t.Fatal("stream changed")
			}
			_ = resp.Body.Close()
			state, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			for _, scope := range scopes(key, "gemini-test") {
				var n int64
				if b := state.Buckets[scope]; b != nil {
					n = b.Tokens
				}
				if n != test.want {
					t.Fatalf("got %d, want %d", n, test.want)
				}
			}
		})
	}
}

func TestQuotaErrorInsideStreamIsRecordedWithoutChangingFrames(t *testing.T) {
	const payload = "data: " + `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Please retry in 25s."}}` + "\n\n"
	store := Store{DataDir: t.TempDir()}
	key := Key{ID: "gai-1"}
	resp := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(payload)))}
	now := time.Now()
	store.TrackResponse(resp, key, "gemini-text")
	data, err := io.ReadAll(resp.Body)
	if err != nil || string(data) != payload {
		t.Fatal("stream changed")
	}
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if v := st.Blocked(key, "gemini-text", now); v.Window != "unknown" || v.Until.Before(now.Add(25*time.Second)) {
		t.Fatalf("quota missing: %+v", v)
	}
}

func TestQuotaAfterUnavailableFrameIsStillRecordedOnceWithoutCallback(t *testing.T) {
	const payload = "data: " + `{"error":{"code":503,"status":"UNAVAILABLE","message":"retry"}}` + "\n\n" +
		"data: " + `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Please retry in 25s."}}` + "\n\n" +
		"data: " + `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Please retry in 90s."}}` + "\n\n"
	store := Store{DataDir: t.TempDir()}
	key := Key{ID: "gai-1"}
	resp := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(payload)))}
	started := time.Now()
	store.TrackResponse(resp, key, "gemini-text")
	data, err := io.ReadAll(resp.Body)
	if err != nil || string(data) != payload {
		t.Fatal("stream changed")
	}
	state, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if v := state.Blocked(key, "gemini-text", started); v.Window != "unknown" || v.Until.Before(started.Add(25*time.Second)) || v.Until.After(started.Add(60*time.Second)) {
		t.Fatalf("expected the first 429 quota to be recorded once after the 503 frame: %+v", v)
	}
}

func TestUnavailableStreamInvokesCallbackAndDoesNotMarkAvailable(t *testing.T) {
	const payload = "data: " + `{"error":{"code":503,"status":"UNAVAILABLE","message":"retry"}}` + "\n\n"
	store := Store{DataDir: t.TempDir()}
	key := Key{ID: "gai-1", Project: "proj-a"}
	now := time.Now().UTC()
	// Establish a cross-project model outage that a 503-only stream must not clear.
	if _, err := store.ObserveUnavailable(Key{ID: "gai-2", Project: "proj-b"}, "gemini-text", now, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ObserveUnavailable(Key{ID: "gai-3", Project: "proj-c"}, "gemini-text", now, nil, nil); err != nil {
		t.Fatal(err)
	}
	before, err := store.Load()
	if err != nil || before.Availability["gemini-text"].Until.IsZero() {
		t.Fatalf("missing outage evidence: %+v %v", before.Availability, err)
	}
	resp := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(payload))}
	var statuses []int
	store.TrackResponseWithProviderError(resp, key, "gemini-text", func(status int, _ []Violation) {
		statuses = append(statuses, status)
	})
	data, err := io.ReadAll(resp.Body)
	if err != nil || string(data) != payload {
		t.Fatalf("stream changed: %v %q", err, data)
	}
	_ = resp.Body.Close()
	if len(statuses) != 1 || statuses[0] != http.StatusServiceUnavailable {
		t.Fatalf("onError statuses = %v, want 503", statuses)
	}
	after, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if after.Availability["gemini-text"].Until.IsZero() {
		t.Fatalf("503-only stream cleared outage evidence: %+v", after.Availability)
	}
	if v := after.Blocked(key, "gemini-text", time.Now()); v.Window != "unavailable" || v.Until.IsZero() {
		t.Fatalf("503-only stream was not recorded: %+v", v)
	}
}
