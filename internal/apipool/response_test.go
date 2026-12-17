package apipool

import (
	"net/http"
	"testing"
)

func TestIsEventStream(t *testing.T) {
	for contentType, want := range map[string]bool{
		"text/event-stream":                  true,
		"Text/Event-Stream; charset=utf-8":   true,
		" TEXT/EVENT-STREAM ; charset=utf-8": true,
		"text/event-stream-other":            false,
		"application/json":                   false,
		"":                                   false,
	} {
		if got := IsEventStream(http.Header{"Content-Type": {contentType}}); got != want {
			t.Errorf("IsEventStream(%q) = %t", contentType, got)
		}
	}
}
