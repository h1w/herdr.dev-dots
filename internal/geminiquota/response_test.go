package geminiquota

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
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
