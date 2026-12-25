package apipool

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testStore(t *testing.T) Store {
	t.Helper()
	return Store{DataDir: t.TempDir()}
}

func mustObserve(t *testing.T, s Store, provider, account, model string, at time.Time, status int, h http.Header) Block {
	t.Helper()
	b, err := s.Observe(provider, account, model, at, status, h)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustLoad(t *testing.T, s Store) Snapshot {
	t.Helper()
	snapshot, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestReserveLeastRecentlyUsedPerModelAndInputOrder(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for i, want := range []string{"a", "b", "a", "b"} {
		got, block, err := s.Reserve("compat", []string{"a", "b"}, "vendor/model", at.Add(time.Duration(i)*time.Second))
		if err != nil || got != want || block != (Block{}) {
			t.Fatalf("Reserve = (%q, %+v, %v), want %q", got, block, err, want)
		}
	}
	// Activity on one model must not change recency for another model.
	if got, _, err := s.Reserve("compat", []string{"a", "b"}, "other/model", at.Add(10*time.Second)); err != nil || got != "a" {
		t.Fatalf("other model first reservation = %q, %v", got, err)
	}
	if got, _, err := s.Reserve("compat", []string{"a", "b"}, "vendor/model", at.Add(11*time.Second)); err != nil || got != "a" {
		t.Fatalf("per-model LRU = %q, %v", got, err)
	}
	// An equal timestamp is an intentional tie; input order remains stable.
	if got, _, err := s.Reserve("compat", []string{"b", "a"}, "tied/model", at); err != nil || got != "b" {
		t.Fatalf("tie reservation = %q, %v", got, err)
	}
}

func TestReserveReturnsEarliestBlockOnlyWhenAllBlocked(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	short := mustObserve(t, s, "compat", "a", "m", at, 429, http.Header{"Retry-After": {"10"}})
	long := mustObserve(t, s, "compat", "b", "m", at, 429, http.Header{"Retry-After": {"20"}})
	if short.Until != at.Add(10*time.Second) || long.Until != at.Add(20*time.Second) {
		t.Fatalf("explicit short hints not honored: short=%v long=%v", short.Until, long.Until)
	}
	got, block, err := s.Reserve("compat", []string{"a", "b"}, "m", at.Add(time.Second))
	if err != nil || got != "" || block.Until != short.Until {
		t.Fatalf("all-blocked Reserve = (%q, %+v, %v)", got, block, err)
	}
	got, block, err = s.Reserve("compat", []string{"a", "b", "c"}, "m", at.Add(time.Second))
	if err != nil || got != "c" || block != (Block{}) {
		t.Fatalf("available Reserve = (%q, %+v, %v)", got, block, err)
	}
	if b := mustLoad(t, s).Blocked("compat", "a", "m", short.Until); b != (Block{}) {
		t.Fatalf("deadline is not exclusive: %+v", b)
	}
}

func TestKeyFailureDoesNotPauseAnotherRoute(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	for _, status := range []int{401, 402, 403, 408, 500, 502, 503, 504, 529} {
		id := fmt.Sprint(status)
		fail, err := s.ObserveKeyFailure("p", id, "m", at, status, nil)
		if err != nil || fail.Shared || fail.Status != status || !fail.Until.After(at) || !strings.Contains(fail.Reason(), id) {
			t.Fatalf("failure status %d = %+v, %v", status, fail, err)
		}
		snap := mustLoad(t, s)
		if got := snap.Blocked("p", id, "m", at); got != fail {
			t.Fatalf("lost failure state %d: %+v", status, got)
		}
		if snap.Blocked("p", "", "m", at) != (Block{}) ||
			snap.Blocked("p", id, "other", at) != (Block{}) ||
			snap.Blocked("other", id, "m", at) != (Block{}) ||
			snap.Blocked("p", id, "m", fail.Until) != (Block{}) {
			t.Fatalf("leaked scope for status %d", status)
		}
		if key, _, err := s.Reserve("p", []string{id, "ok"}, "m", at); err != nil || key != "ok" {
			t.Fatalf("selected %q after failure %d: %v", key, status, err)
		}
	}
	for _, status := range []int{0, 200, 400, 409, 429, 600} {
		if _, err := s.ObserveKeyFailure("p", "bad", "m", at, status, nil); err == nil {
			t.Fatalf("accepted non-key failure %d", status)
		}
	}
	if _, _, err := s.Reserve("p", []string{"ok"}, "m", at.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if accounts := mustLoad(t, s).providers["p"].Accounts; len(accounts) != 1 || accounts["ok"] == nil {
		t.Fatal("expired key failures were not pruned")
	}
}

func TestReserveUntriedRechecksAllEligibleResetsWithoutCycling(t *testing.T) {
	s := testStore(t)
	at := time.Now().UTC()
	ids := []string{"first", "second"}
	tried := map[string]bool{"first": true}
	first := mustObserve(t, s, "p", "first", "m", at, 429, http.Header{"Retry-After": {"5"}})
	second := mustObserve(t, s, "p", "second", "m", at, 429, http.Header{"Retry-After": {"30"}})
	check := func(at time.Time, wantID string, want Block) {
		t.Helper()
		id, blocked, err := s.ReserveUntried("p", ids, "m", at, tried)
		if err != nil || id != wantID || blocked != want {
			t.Fatalf("got %q, %+v, %v, want %q, %+v", id, blocked, err, wantID, want)
		}
	}
	check(at, "", first)
	// Another session extends the first key's cooldown while we are trying the second.
	mustObserve(t, s, "p", "first", "m", at, 429, http.Header{"Retry-After": {"45"}})
	check(at, "", second)
	check(at.Add(time.Minute), "second", Block{})
	tried["second"] = true
	check(at.Add(time.Minute), "", Block{})
}

func TestKeyFailureAndQuotaKeepLongestDeadline(t *testing.T) {
	s := testStore(t)
	at := time.Now().UTC()
	quota := mustObserve(t, s, "p", "k", "m", at, 429, http.Header{"Retry-After": {"90"}})
	brief, err := s.ObserveKeyFailure("p", "k", "m", at, 504, nil)
	if err != nil || brief != quota {
		t.Fatalf("short failure replaced quota: %+v, %v", brief, err)
	}
	var wg sync.WaitGroup
	for i := 1; i <= 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			headers := http.Header{"Retry-After": {fmt.Sprint(i * 10)}, "X-Private": {"never-on-disk"}}
			if _, err := s.ObserveKeyFailure("p", "k", "m", at, 503, headers); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	want := at.Add(120 * time.Second)
	if got := mustLoad(t, s).Blocked("p", "k", "m", at); got.Status != 503 || got.Shared || !got.Until.Equal(want) {
		t.Fatalf("lost longer key cooldown: %+v", got)
	}
	raw, err := os.ReadFile(s.path())
	if err != nil || strings.Contains(string(raw), "never-on-disk") {
		t.Fatalf("expected sanitized state, err=%v", err)
	}
}

func TestObserveHintsFallbackAndNoShortening(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	minute := mustObserve(t, s, "compat", "key", "m", at, 429, nil)
	if minute.Until != at.Add(time.Minute) || minute.Shared {
		t.Fatalf("safe 429 default = %+v", minute)
	}
	short := mustObserve(t, s, "compat", "key", "m", at.Add(time.Second), 429, http.Header{"Retry-After": {"2"}})
	if short.Until != minute.Until {
		t.Fatalf("short update shortened existing block: %+v", short)
	}
	dateAt := at.Add(2 * time.Minute)
	date := mustObserve(t, s, "compat", "date-key", "m", at, 429, http.Header{"Retry-After": {dateAt.Format(http.TimeFormat)}})
	if !date.Until.Equal(dateAt) {
		t.Fatalf("Retry-After date = %v, want %v", date.Until, dateAt)
	}
	caseInsensitive := mustObserve(t, s, "compat", "lowercase-header", "m", at, 429, http.Header{"retry-after": {"2"}})
	if caseInsensitive.Until != at.Add(2*time.Second) {
		t.Fatalf("case-insensitive Retry-After = %+v", caseInsensitive)
	}
	sec := mustObserve(t, s, "compat", "seconds", "m", at, 429, http.Header{"X-RateLimit-Reset": {fmt.Sprint(at.Unix() + 180)}})
	if sec.Until != at.Add(3*time.Minute) {
		t.Fatalf("epoch seconds = %v", sec.Until)
	}
	ms := mustObserve(t, s, "compat", "millis", "m", at, 429, http.Header{"X-RateLimit-Reset": {fmt.Sprint(at.UnixMilli() + 240000)}})
	if ms.Until != at.Add(4*time.Minute) {
		t.Fatalf("epoch milliseconds = %v", ms.Until)
	}
	for i, scope := range []string{"requests", "tokens", "project-tokens"} {
		duration := mustObserve(t, s, "compat", fmt.Sprintf("duration-%d", i), "m", at, 429, http.Header{
			"X-RateLimit-Remaining-" + scope: {"0"},
			"X-RateLimit-Reset-" + scope:     {"7s"},
		})
		if duration.Until != at.Add(7*time.Second) {
			t.Errorf("exhausted %s reset duration = %v", scope, duration.Until)
		}
	}
	ignored := mustObserve(t, s, "compat", "not-exhausted", "m", at, 429, http.Header{
		"X-RateLimit-Remaining-Requests": {"2"}, "X-RateLimit-Reset-Requests": {"9m"},
	})
	if ignored.Until != at.Add(time.Minute) {
		t.Fatalf("non-exhausted reset changed fallback: %+v", ignored)
	}
	if b, err := s.Observe("compat", "x", "m", at, 500, nil); err != nil || b != (Block{}) {
		t.Fatalf("ignored status = %+v, %v", b, err)
	}
}

func TestMillisecondResetPreservesSameSecondDeadline(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 0, 0, 0, 100_000_000, time.UTC)
	want := at.Truncate(time.Second).Add(950 * time.Millisecond)
	header := fmt.Sprint(want.UnixMilli())
	b := mustObserve(t, s, "openrouter", "account", "vendor/model:free", at, 429, http.Header{
		"X-RateLimit-Limit": {"10"}, "X-RateLimit-Remaining": {"0"}, "X-RateLimit-Reset": {header},
	})
	if !b.Shared || !b.Until.Equal(want) {
		t.Fatalf("millisecond reset = %+v, want %v", b, want)
	}
	snap := mustLoad(t, s)
	if got := snap.Blocked("openrouter", "another-account", "vendor/other:free", want.Add(-time.Millisecond)); got.Until != want {
		t.Fatalf("block before precise deadline = %+v", got)
	}
	if got := snap.Blocked("openrouter", "another-account", "vendor/other:free", want); got != (Block{}) {
		t.Fatalf("block persisted at precise deadline: %+v", got)
	}
}

func TestObserveScopesAndOpenRouterFreeProviderPause(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	plain := mustObserve(t, s, "openrouter", "one", "vendor/model:free", at, 429, nil)
	if plain.Shared {
		t.Fatal("free model without exhausted global evidence was shared")
	}
	if b := mustLoad(t, s).Blocked("openrouter", "two", "vendor/model:free", at); b != (Block{}) {
		t.Fatalf("account refusal leaked: %+v", b)
	}

	h := http.Header{
		"X-RateLimit-Limit":     {"20"},
		"X-RateLimit-Remaining": {"0"},
		"X-RateLimit-Reset":     {fmt.Sprint(at.UnixMilli() + 120000)},
	}
	shared := mustObserve(t, s, "openrouter", "one", "vendor/first:free", at, 429, h)
	if !shared.Shared || shared.Until != at.Add(2*time.Minute) {
		t.Fatalf("free shared result = %+v", shared)
	}
	snap := mustLoad(t, s)
	for _, account := range []string{"one", "two", "openrouter-free-1"} {
		if b := snap.Blocked("openrouter", account, "vendor/other:free", at); !b.Shared || b.Until != shared.Until {
			t.Errorf("cross-model free block for %q = %+v", account, b)
		}
	}
	if b := snap.Blocked("openrouter", "two", "vendor/paid", at); b != (Block{}) {
		t.Errorf("free block affected paid model: %+v", b)
	}
	if b := snap.Blocked("other-provider", "two", "vendor/other:free", at); b != (Block{}) {
		t.Errorf("free block crossed provider: %+v", b)
	}
	short := mustObserve(t, s, "openrouter", "two", "openrouter/free", at.Add(time.Second), 429, http.Header{
		"X-RateLimit-Limit": {"10"}, "X-RateLimit-Remaining": {"0"}, "X-RateLimit-Reset": {fmt.Sprint(at.Unix() + 30)},
	})
	if short.Until != shared.Until {
		t.Fatalf("short free update shortened provider-wide cooldown: %+v", short)
	}
}

func TestUnavailableIsProviderModelSharedAndShortHintWins(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	b := mustObserve(t, s, "compat", "a", "m", at, 503, http.Header{"Retry-After": {"5"}})
	if !b.Shared || b.Until != at.Add(5*time.Second) {
		t.Fatalf("503 short explicit hint = %+v", b)
	}
	snap := mustLoad(t, s)
	if got := snap.Blocked("compat", "b", "m", at); got != b {
		t.Fatalf("503 not shared across model accounts: %+v", got)
	}
	if got := snap.Blocked("compat", "a", "another", at); got != (Block{}) {
		t.Fatalf("503 crossed model: %+v", got)
	}
	if got := snap.Blocked("another-provider", "a", "m", at); got != (Block{}) {
		t.Fatalf("503 crossed provider: %+v", got)
	}
	defaulted := mustObserve(t, s, "openrouter", "free-account", "vendor/free:free", at, 503, nil)
	if !defaulted.Shared || defaulted.Until != at.Add(default503) {
		t.Fatalf("503 fallback = %+v", defaulted)
	}
	if got := mustLoad(t, s).Blocked("openrouter", "other-account", "vendor/other:free", at); got != (Block{}) {
		t.Fatalf("503 on free model became provider free pause: %+v", got)
	}
}

func TestPersistencePermissionsCorruptionAndSanitizedReason(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	b := mustObserve(t, s, "provider-secretless", "account-id", "vendor/model:free", at, 429, nil)
	if strings.Contains(b.Reason(), "vendor") || strings.Contains(b.Reason(), "account") || strings.Contains(b.Reason(), "provider-secretless") {
		t.Fatalf("unsanitized reason %q", b.Reason())
	}
	if got := mustLoad(t, s).Blocked("provider-secretless", "account-id", "vendor/model:free", at); got != b {
		t.Fatalf("persisted block = %+v, want %+v", got, b)
	}
	for path, mode := range map[string]os.FileMode{
		filepath.Join(s.dir(), ".openai-compatible.lock"): 0600,
		s.path(): 0600,
	} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("mode %s = %v, %v; want %o", path, info.Mode().Perm(), err, mode)
		}
	}
	if info, err := os.Stat(s.dir()); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("quota dir mode = %v, %v", info.Mode().Perm(), err)
	}
	if err := os.WriteFile(s.path(), []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(); err == nil {
		t.Fatal("corrupt state loaded without error")
	}
	if _, _, err := s.Reserve("provider", []string{"a"}, "m", at); err == nil {
		t.Fatal("corrupt state overwritten")
	}
}

func TestExistingStateMissingRequiredFieldsIsRejectedWithoutOverwrite(t *testing.T) {
	for _, contents := range []string{"{}", "null", `{"version":1}`} {
		t.Run(contents, func(t *testing.T) {
			s := testStore(t)
			if err := os.MkdirAll(s.dir(), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(s.path(), []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Load(); err == nil {
				t.Fatal("Load accepted existing state with missing required fields")
			}
			if _, _, err := s.Reserve("compat", []string{"account"}, "model", time.Unix(1, 0)); err == nil {
				t.Fatal("Reserve accepted existing state with missing required fields")
			}
			if _, err := s.Observe("compat", "account", "model", time.Unix(1, 0), 429, nil); err == nil {
				t.Fatal("Observe accepted existing state with missing required fields")
			}
			got, err := os.ReadFile(s.path())
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != contents {
				t.Fatalf("existing corrupt file was overwritten: %q", got)
			}
		})
	}
}

func TestConcurrentReservationsObservationsAndSnapshots(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers*3)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("account-%02d", i)
			if _, err := s.Observe("compat", id, "vendor/model", at, 429, http.Header{"Retry-After": {"90"}}); err != nil {
				errCh <- err
				return
			}
			if _, _, err := s.Reserve("compat", []string{id}, "other/model", at); err != nil {
				errCh <- err
				return
			}
			if _, err := s.Load(); err != nil {
				errCh <- err
			}
		}(i)
	}
	// Identical caller timestamps remain deterministic under serialization: a
	// tie always goes to the first ID in the caller's order.
	const ties = 8
	tieResults := make(chan string, ties)
	for i := 0; i < ties; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, _, err := s.Reserve("compat", []string{"tie-a", "tie-b"}, "tie-model", at)
			if err != nil {
				errCh <- err
				return
			}
			tieResults <- id
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	close(tieResults)
	counts := map[string]int{}
	for id := range tieResults {
		counts[id]++
	}
	if counts["tie-a"] != ties/2 || counts["tie-b"] != ties/2 {
		t.Errorf("identical timestamp reservations did not rotate fairly: %v", counts)
	}
	snap := mustLoad(t, s)
	for i := 0; i < workers; i++ {
		id := fmt.Sprintf("account-%02d", i)
		if b := snap.Blocked("compat", id, "vendor/model", at); b.Until != at.Add(90*time.Second) {
			t.Errorf("lost concurrent observation for %s: %+v", id, b)
		}
	}
}

func TestReserveObserveInitializesElidedAccountMaps(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	if id, _, err := s.Reserve("compat", []string{"account"}, "reserved-model", at); err != nil || id != "account" {
		t.Fatalf("initial reservation = %q, %v", id, err)
	}
	if _, err := s.Observe("compat", "account", "observed-model", at, 429, nil); err != nil {
		t.Fatalf("Observe after reservation: %v", err)
	}
	if got := mustLoad(t, s).Blocked("compat", "account", "observed-model", at); got.Until != at.Add(time.Minute) {
		t.Fatalf("observed block = %+v", got)
	}
}

func TestEqualTimestampReservationRotatesThreeAccounts(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	counts := map[string]int{}
	for i := 0; i < 9; i++ {
		id, _, err := s.Reserve("compat", []string{"a", "b", "c"}, "model", at)
		if err != nil {
			t.Fatal(err)
		}
		counts[id]++
	}
	for _, id := range []string{"a", "b", "c"} {
		if counts[id] != 3 {
			t.Errorf("equal-time allocations = %v, want three for %s", counts, id)
		}
	}
}

func TestReserveDoesNotChmodExistingQuotaDirectory(t *testing.T) {
	s := testStore(t)
	if err := os.MkdirAll(s.dir(), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(s.dir(), 0750); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve("compat", []string{"a"}, "m", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(s.dir())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0750 {
		t.Fatalf("existing quota directory mode changed to %o", info.Mode().Perm())
	}
}

func TestPruneStaleRecencyWithinActiveAccount(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, _, err := s.Reserve("compat", []string{"account"}, "stale-model", at); err != nil {
		t.Fatal(err)
	}
	activeAt := at.Add(25 * 24 * time.Hour)
	mustObserve(t, s, "compat", "account", "active-model", activeAt, 429, http.Header{"Retry-After": {"2591999"}})
	reserveAt := at.Add(31 * 24 * time.Hour)
	if _, _, err := s.Reserve("compat", []string{"account"}, "new-model", reserveAt); err != nil {
		t.Fatal(err)
	}
	snap := mustLoad(t, s)
	a := snap.providers["compat"].Accounts["account"]
	if _, ok := a.LastUsed["stale-model"]; ok {
		t.Fatalf("stale model recency retained in active account: %v", a.LastUsed)
	}
	if b := snap.Blocked("compat", "account", "active-model", reserveAt); b.Until.IsZero() {
		t.Fatal("active model cooldown was lost while pruning recency")
	}
}

func TestReasonZeroBlock(t *testing.T) {
	if got := (Block{}).Reason(); got != "" {
		t.Fatalf("zero block reason = %q", got)
	}
}

func TestQuotaResetHeadersOverrideFiveMinuteFallback(t *testing.T) {
	s := testStore(t)
	at := time.Date(2026, 12, 25, 0, 12, 57, 0, time.UTC)
	monday := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)

	dlBlock, err := s.ObserveKeyFailure("custom-dl-new", "dl-1", "deepseek/v4.1", at, http.StatusPaymentRequired, http.Header{
		"x-dl-quota-resets-at": {"2026-12-28T00:00:00.000Z"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !dlBlock.Until.Equal(monday) {
		t.Fatalf("402 x-dl-quota-resets-at = %v, want %v (not 5m fallback)", dlBlock.Until, monday)
	}
	snap := mustLoad(t, s)
	if got := snap.Blocked("custom-dl-new", "dl-1", "deepseek/v4.1", at.Add(6*time.Minute)); !got.Until.Equal(monday) {
		t.Fatalf("402 cooldown expired prematurely after 6m: %+v", got)
	}
	if got := snap.Blocked("custom-dl-new", "dl-1", "deepseek/v4.1", monday); got != (Block{}) {
		t.Fatalf("402 cooldown still active at reset timestamp: %+v", got)
	}

	// RFC3339 and RateLimit-Reset relative headers also work on 403/429.
	rfcReset := at.Add(2 * time.Hour)
	for name, hdr := range map[string]http.Header{
		"x-quota-resets-at":     {"X-Quota-Resets-At": {rfcReset.Format(time.RFC3339Nano)}},
		"x-quota-reset":         {"X-Quota-Reset": {rfcReset.Format(time.RFC3339)}},
		"x-ratelimit-reset-iso": {"X-RateLimit-Reset": {rfcReset.Format(time.RFC3339)}},
		"retry-after-rfc3339":   {"Retry-After": {rfcReset.Format(time.RFC3339)}},
	} {
		b, err := s.ObserveKeyFailure("compat", name, "m", at, http.StatusForbidden, hdr)
		if err != nil || !b.Until.Equal(rfcReset) {
			t.Fatalf("%s = %+v (err=%v), want %v", name, b, err, rfcReset)
		}
		b429 := mustObserve(t, s, "compat", name+"-429", "m", at, http.StatusTooManyRequests, hdr)
		if !b429.Until.Equal(rfcReset) {
			t.Fatalf("%s 429 = %+v, want %v", name, b429, rfcReset)
		}
	}

	rlRelative := mustObserve(t, s, "compat", "rl-rel", "m", at, http.StatusTooManyRequests, http.Header{"RateLimit-Reset": {"120"}})
	if !rlRelative.Until.Equal(at.Add(120 * time.Second)) {
		t.Fatalf("RateLimit-Reset relative = %+v", rlRelative)
	}

	// Past or over-maxLifetime timestamps safely fall back to the 5m 402 delay.
	past, err := s.ObserveKeyFailure("compat", "past", "m", at, http.StatusPaymentRequired, http.Header{
		"x-dl-quota-resets-at": {at.Add(-time.Minute).Format(time.RFC3339)},
	})
	if err != nil || !past.Until.Equal(at.Add(5*time.Minute)) {
		t.Fatalf("past reset header = %+v (err=%v), want +5m", past, err)
	}
	tooFar, err := s.ObserveKeyFailure("compat", "far", "m", at, http.StatusPaymentRequired, http.Header{
		"x-dl-quota-resets-at": {at.Add(maxLifetime + time.Hour).Format(time.RFC3339)},
	})
	if err != nil || !tooFar.Until.Equal(at.Add(5*time.Minute)) {
		t.Fatalf("beyond-maxLifetime reset header = %+v (err=%v), want +5m", tooFar, err)
	}
}
