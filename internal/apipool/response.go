package apipool

import (
	"net/http"
	"strings"
)

// IsEventStream accepts a case-insensitive SSE media type with optional
// parameters. The initial probe and both streaming observers must agree.
func IsEventStream(h http.Header) bool {
	mediaType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
}
