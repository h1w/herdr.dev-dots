package modelcards

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

type recordedRequest struct {
	path  string
	query url.Values
}

type fixtureHandler func(path string, query url.Values) (string, error)

// recordingFetch serves local fixtures and records the path and query of every
// request. It also enforces the Fetch contract: callers pass a path, never a URL.
func recordingFetch(t *testing.T, handler fixtureHandler) (Fetch, *[]recordedRequest) {
	t.Helper()
	var calls []recordedRequest
	get := func(ctx context.Context, path string, out any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		parsed, err := url.Parse(path)
		if err != nil {
			return fmt.Errorf("parse %q: %w", path, err)
		}
		if parsed.Scheme != "" || parsed.Host != "" {
			t.Errorf("Fetch received a URL instead of a path: %q", path)
			return fmt.Errorf("Fetch received a URL: %q", path)
		}
		calls = append(calls, recordedRequest{path: parsed.Path, query: parsed.Query()})
		body, err := handler(parsed.Path, parsed.Query())
		if err != nil {
			return err
		}
		return json.Unmarshal([]byte(body), out)
	}
	return get, &calls
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(body)
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return string(body)
}
