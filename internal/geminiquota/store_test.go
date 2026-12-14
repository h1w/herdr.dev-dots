package geminiquota

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResetTimeCeiling(t *testing.T) {
	instant := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	for _, step := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond, time.Second} {
		want := "2026-12-15T08:00:00Z"
		if step > 0 {
			want = "2026-12-15T08:00:01Z"
		}
		if got := ResetTime(instant.Add(step)); got != want {
			t.Errorf("midnight PT + %v: got %s, want %s", step, got, want)
		}
	}
}

func TestSharedQuotaRotationAndScope(t *testing.T) {
	store := Store{DataDir: t.TempDir()}
	keys := []Key{{"gai-1", "first"}, {"gai-2", "first"}, {"gai-3", "second"}}
	now := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	const model = "gemini-4-hydrogen"
	for _, i := range []int{0, 2, 1, 2, 0, 2, 1, 2} {
		key, block, err := store.Reserve(keys, model, now)
		if err != nil || key != keys[i] || !block.Until.IsZero() {
			t.Fatalf("want %v, got %v, %v, %v", keys[i], key, block, err)
		}
	}
	day := Violation{Window: "rpd", Limit: 20, Until: now.Add(18 * time.Hour), FreeTier: true}
	minute := Violation{Window: "tpm", Limit: 100, Until: now.Add(10 * time.Second), ProjectWide: true}
	for _, v := range []Violation{day, minute, {Window: "rpd", Limit: 20, Until: now.Add(time.Hour), FreeTier: true}} {
		if err := store.Observe(keys[0], model, now, []Violation{v}); err != nil {
			t.Fatal(err)
		}
	}
	state, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if v := state.Blocked(keys[1], "google/"+model, now); v != day {
		t.Fatalf("same-project model did not respect longest cooldown: %+v", v)
	}
	if v := state.Blocked(keys[1], "gemini-other", now); v != minute {
		t.Fatalf("other model should only see aggregate limit: %+v", v)
	}
	if v := state.Blocked(keys[0], "gemini-other", minute.Until); !v.Until.IsZero() {
		t.Fatalf("expired aggregate: %+v", v)
	}
	if k, _, err := store.Reserve(keys, model, now); err != nil || k != keys[2] {
		t.Fatalf("eligible route: %v, %v", k, err)
	}
	if err := store.Observe(keys[2], model, now, []Violation{minute}); err != nil {
		t.Fatal(err)
	}
	if k, v, err := store.Reserve(keys, model, now); err != nil || k.ID != "" || v != minute {
		t.Fatalf("want earliest available project reset: %v, %+v, %v", k, v, err)
	}
	info, err := os.Stat(filepath.Join(store.dir(), "google-ai-studio.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("quota state must be private")
	}
}

func TestConcurrentReservationsRespectLearnedDailyBudget(t *testing.T) {
	dir := t.TempDir()
	store := Store{DataDir: dir}
	keys := []Key{{ID: "gai-1"}}
	const model = "gemini-text"
	before := time.Date(2026, 3, 8, 7, 45, 0, 0, time.UTC)
	reset := before.Add(15 * time.Minute)
	if err := store.Observe(keys[0], model, before, []Violation{{Window: "rpd", Limit: 7, Until: reset}}); err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			k, v, err := (Store{DataDir: dir}).Reserve(keys, model, reset)
			if err != nil {
				t.Error(err)
				return
			}
			if k.ID != "" {
				accepted.Add(1)
				return
			}
			if v.Window != "rpd" || !v.Until.Equal(reset.Add(23*time.Hour)) {
				t.Errorf("incorrect DST reset %+v", v)
			}
		}()
	}
	wg.Wait()
	if got := accepted.Load(); got != 7 {
		t.Fatalf("reserved %d, want 7", got)
	}
	if k, _, err := store.Reserve(keys, model, reset.Add(23*time.Hour)); err != nil || k != keys[0] {
		t.Fatalf("remained blocked after reset: %v, %v", k, err)
	}
}

func TestMinuteAndTokenBudgetsAndExpiration(t *testing.T) {
	store := Store{DataDir: t.TempDir()}
	now := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	keys := []Key{{ID: "gai-1"}}
	const model = "gemini-test"
	limits := []Violation{{Window: "rpm", Limit: 2, Until: now}, {Window: "tpm", Limit: 100, Until: now, ProjectWide: true}}
	if err := store.Observe(keys[0], model, now.Add(-time.Minute), limits); err != nil {
		t.Fatal(err)
	}
	for _, d := range []time.Duration{0, 10 * time.Second} {
		if k, _, err := store.Reserve(keys, model, now.Add(d)); err != nil || k.ID == "" {
			t.Fatalf("unexpected block %v %v", k, err)
		}
	}
	if _, v, err := store.Reserve(keys, model, now.Add(15*time.Second)); err != nil || v.Window != "rpm" {
		t.Fatalf("want rpm, got %+v %v", v, err)
	}
	if err := store.AddTokens(keys[0], model, now.Add(16*time.Second), 100); err != nil {
		t.Fatal(err)
	}
	if _, v, err := store.Reserve(keys, "gemini-other", now.Add(17*time.Second)); err != nil || v.Window != "tpm" {
		t.Fatalf("want aggregate tpm, got %+v %v", v, err)
	}
	if k, _, err := store.Reserve(keys, model, now.Add(78*time.Second)); err != nil || k.ID == "" {
		t.Fatalf("expected release: %v %v", k, err)
	}
	if err := store.Observe(keys[0], model, now, []Violation{{Window: "tpd", Limit: 1, Until: now}}); err != nil {
		t.Fatal(err)
	}
	if _, v, err := store.Reserve(keys, model, now.Add(time.Hour)); err != nil || v.Window != "tpd" {
		t.Fatalf("want tpd, got %+v %v", v, err)
	}
	if _, _, err := store.Reserve(keys, model, now.Add(limitLifetime)); err != nil {
		t.Fatal(err)
	}
	state, err := store.Load()
	if err != nil || len(state.Buckets[scopes(keys[0], model)[1]].Limits) > 0 {
		t.Fatal("old observed tier must expire")
	}
}

func TestOutOfOrderStreamsAndLocalUsageReport(t *testing.T) {
	store := Store{DataDir: t.TempDir()}
	key := Key{ID: "gai-1"}
	keys := []Key{key}
	const model = "gemini-test"
	now := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	if err := store.Observe(key, model, now, []Violation{{Window: "tpm", Limit: 100, Until: now}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Reserve(keys, model, now); err != nil {
		t.Fatal(err)
	}
	for _, seconds := range []int{20, 10, 0, 10} {
		if err := store.AddTokens(key, model, now.Add(time.Duration(seconds)*time.Second), 40); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	reports := st.Reports(keys, now.Add(30*time.Second))
	if len(reports) != 2 || reports[0].Model != "" || reports[1].Model != model ||
		reports[1].Limits["tpm"] != 100 || reports[1].Local["tpm"] != 160 ||
		reports[1].Local["rpd"] != 1 || reports[1].Reset != "2026-12-14T14:01:11Z" {
		t.Fatalf("unexpected report of overlapping streams: %+v", reports)
	}
	reports = st.Reports(keys, now.Add(2*time.Minute))
	if reports[1].Reset != "" || reports[1].Local["tpm"] != 0 || reports[1].Local["tpd"] != 160 {
		t.Fatalf("rolling window didn't expire: %+v", reports)
	}
	if rows := st.Reports(keys, now.Add(8*24*time.Hour)); len(rows) != 0 {
		t.Fatalf("stale quota report: %v", rows)
	}
}

func TestInvalidStateIsNotOverwritten(t *testing.T) {
	store := Store{DataDir: t.TempDir()}
	if err := os.MkdirAll(store.dir(), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.dir(), "google-ai-studio.json")
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Reserve([]Key{{ID: "gai-1"}}, "gemini-test", time.Now()); err == nil {
		t.Fatal("bad state should fail closed")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "broken" {
		t.Fatal("modified unreadable state")
	}
}
