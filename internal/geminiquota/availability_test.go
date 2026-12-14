package geminiquota

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAvailabilityEscalationAndRecovery(t *testing.T) {
	store := Store{DataDir: t.TempDir()}
	now := time.Now().UTC().Add(-30 * time.Second)
	a, same, b, c := Key{"gai-1", "one"}, Key{"gai-2", "one"}, Key{ID: "gai-3"}, Key{ID: "gai-4"}
	model := "gemini-text"
	body := []byte(`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"180s"}]}}`)
	first, err := store.ObserveUnavailable(a, "google/"+model, now, http.Header{"Retry-After": {"100"}}, body)
	if err != nil || first.Window != "unavailable" || !first.Until.Equal(now.Add(180*time.Second)) ||
		!strings.Contains(first.Reason(), "503") || strings.Contains(first.Reason(), "limit") {
		t.Fatalf("unexpected failure %+v %v", first, err)
	}
	if _, err := store.ObserveUnavailable(same, model, now, nil, nil); err != nil {
		t.Fatal(err)
	}
	if k, _, err := store.Reserve([]Key{a, same, b}, model, now); err != nil || k != b {
		t.Fatal("one project should not pause the model for another")
	}
	next, err := store.ObserveUnavailable(b, model, now, nil, nil)
	if err != nil || !next.Until.Equal(now.Add(20*time.Second)) {
		t.Fatalf("expected exponential delay %+v %v", next, err)
	}
	// A third project with a clean history must now yield to the model pause.
	reloaded := Store{DataDir: store.DataDir}
	if k, v, err := reloaded.Reserve([]Key{c}, "google/"+model, now); k.ID != "" || err != nil || v != next {
		t.Fatalf("shared backoff across gateway processes failed: %+v %+v %v", k, v, err)
	}
	if k, _, err := store.Reserve([]Key{c}, "gemini-other", now); k != c || err != nil {
		t.Fatal("other models should be unaffected")
	}
	st, err := store.Load()
	if err != nil || st.ModelPauses(now)[model] != ResetTime(next.Until) || st.Blocked(a, model, now) != first {
		t.Fatalf("missing delay or shortened provider deadline: %+v %v", st.ModelPauses(now), err)
	}
	for _, report := range st.Reports([]Key{a, same, b, c}, now) {
		if len(report.Limits) > 0 {
			t.Fatal("service availability confused with a numeric quota")
		}
	}
	// A real successful response clears the streak but preserves the
	// project's longer provider deadline and unrelated daily quota.
	daily := Violation{Window: "rpd", Limit: 20, Until: now.Add(8 * time.Hour)}
	if err := store.Observe(c, model, now, []Violation{daily}); err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}
	store.TrackResponse(resp, b, "google/"+model)
	resp.Body.Close()
	st, err = store.Load()
	if err != nil || len(st.Availability) > 0 || st.Blocked(c, model, now) != daily || st.Blocked(a, model, now) != first {
		t.Fatal("success erased unrelated cooldowns or did not reset the streak")
	}
}

func TestAvailabilityBackoffBoundedAndExpires(t *testing.T) {
	store := Store{DataDir: t.TempDir()}
	now := time.Now().UTC().Truncate(time.Second)
	keys := []Key{{ID: "gai-1"}, {ID: "gai-2"}}
	for i, sec := range []int{5, 10, 20, 40, 80, 120, 120} {
		got, err := store.ObserveUnavailable(keys[i%2], "gemini-test", now, nil, nil)
		want := now.Add(time.Duration(sec) * time.Second)
		if err != nil || !got.Until.Equal(want) {
			t.Fatalf("step %d: %+v %v", i, got, err)
		}
		now = want
	}
	now = now.Add(4 * time.Minute)
	if k, _, err := store.Reserve(keys, "gemini-test", now); err != nil || k.ID == "" {
		t.Fatal("old service backoff persisted")
	}
	got, err := store.ObserveUnavailable(keys[0], "gemini-test", now, nil, nil)
	if err != nil || !got.Until.Equal(now.Add(5*time.Second)) {
		t.Fatalf("expired history wasn't discarded: %+v %v", got, err)
	}
}
