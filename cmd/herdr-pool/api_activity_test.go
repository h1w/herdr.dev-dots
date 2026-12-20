package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
)

func activityFixture(t *testing.T, route apiRoute) (Paths, SessionMeta, activityQuery) {
	t.Helper()
	p := route.paths
	p.SessionsDir = filepath.Join(t.TempDir(), strings.Repeat("long", 30), "sessions")
	now := time.Now().UTC()
	meta := SessionMeta{
		RunID: "run-monitor", TerminalID: "t42", StartedAt: now.Format(time.RFC3339),
		Harness: "opencode", Profile: "opencode/developer", AccountID: route.allowed[0],
		Model: route.model.ID, SpaceKey: route.ws.SpaceKey, SpaceID: route.ws.SpaceID, NetworkMode: NetModeIsolated,
		APIActivityProvider: route.provider.ID, Task: "private task", Cwd: "/private/path",
	}
	if !route.pinned {
		meta.APIPoolProvider = route.provider.ID
	}
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	q := activityQuery{RunID: meta.RunID, StartedAt: meta.StartedAt, ID: meta.TerminalID, CreatedMS: now.UnixMilli()}
	return p, meta, q
}

func TestAPIActivityWatchFailover(t *testing.T) {
	route, _, cfg := newGoogleRouteFixture(t)
	cfg.Keys[0].Label = "Research"
	cfg.Keys[2].Label = "bad label " + cfg.Keys[2].APIKey
	if err := saveAPIKeyConfig(route.paths, route.provider, cfg); err != nil {
		t.Fatal(err)
	}
	p, meta, q := activityFixture(t, route)
	a := newActivityMonitor(route)
	route.activity = a.record
	stop, err := a.listen(p.SessionDir(q.RunID), meta)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	path := filepath.Join(p.SessionDir(q.RunID), "activity.sock")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("private listener = %v, %v", info, err)
	}
	refs := []sidebarTerminal{{ID: q.ID, CreatedMS: q.CreatedMS}}
	row := collectSidebarSessions(p, refs)[q.ID]
	if row.Account != "gai-pool" || row.Activity == nil || row.Activity.Pinned || row.Activity.Legacy ||
		row.Activity.RunID != q.RunID || row.Activity.Provider != googleStudioKeys.Label {
		t.Fatalf("sidebar projection = %+v", row)
	}
	initial := sessionActivity(p, q)
	if initial.InitialTimeoutMS != apiGoogleResponseBudget.Milliseconds() ||
		initial.AttemptTimeoutMS != apiGoogleInitialResponseTimeout.Milliseconds() ||
		initial.ConnectTimeoutMS != apiConnectTimeout.Milliseconds() {
		t.Fatalf("gateway deadlines = %d/%d/%d ms", initial.ConnectTimeoutMS, initial.InitialTimeoutMS, initial.AttemptTimeoutMS)
	}
	if initial.State != "live" || !initial.LiveMembership || initial.Revision != 0 || len(initial.Accounts) != 3 || initial.Accounts[0].Label != "Research" || len(initial.Active) != 0 {
		t.Fatalf("initial = %+v", initial)
	}
	q.After = &initial.Revision
	updates := make(chan activitySnapshot, 1)
	go func() { updates <- sessionActivity(p, q) }()
	// Hold the second attempt open so we can inspect it before the provider
	// replies, then finish the same request through the regular gateway.
	gotSecond := make(chan struct{})
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	g := apiGateway{route: route, token: "hidden-token", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("x-goog-api-key") == cfg.Keys[0].APIKey {
			return fixtureReply(429, googleQuotaReply), nil
		}
		close(gotSecond)
		<-release
		return fixtureReply(200, "data: {}\n\n"), nil
	})}}
	done := make(chan int, 1)
	go func() { done <- callGoogleGateway(&g, googleTestPath, g.token).Code }()
	select {
	case <-gotSecond:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway never attempted the second project")
	}
	select {
	case got := <-updates:
		if got.State != "live" || got.Revision == 0 {
			t.Fatalf("change not received: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("new activity must wake a pending read before the refresh timeout")
	}
	q.After = nil
	live := sessionActivity(p, q)
	if live.Attempts != 2 || live.Requests != 1 || live.Errors != 1 || live.Retries != 1 ||
		len(live.Active) != 1 || live.Active[0].Account != "gai-3" || live.Active[0].Attempt != 2 {
		t.Fatalf("active fallback = %+v", live)
	}
	for _, row := range live.Accounts[:2] {
		if row.UntilMS <= live.NowMS || !strings.Contains(row.Reason, "RPD") ||
			row.Usage == nil || row.Usage.RPD != 1 || row.Usage.RPDLimit != 20 {
			t.Fatalf("grouped account state = %+v", row)
		}
	}
	if last := live.Accounts[2]; last.Label != "gai-3" || last.Reason != "" || last.UntilMS != 0 {
		t.Fatalf("healthy fallback = %+v", last)
	}
	finish()
	if status := <-done; status != 200 {
		t.Fatalf("response code = %d", status)
	}
	final := sessionActivity(p, q)
	if len(final.Active) != 0 || len(final.Events) != 5 || final.Events[1].Status != 429 ||
		final.Events[4].Kind != "success" || final.Events[4].Account != "gai-3" {
		t.Fatalf("finished = %+v", final)
	}
	raw, err := json.Marshal([]any{row, live, final})
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-", "private task", "/private/path", "gai-4", "gai-5", "gai-6", g.token, "QuotaFailure", "127.0.0.1", "api_key", "project:"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("activity leaked %q", secret)
		}
	}
}

func TestAPIActivityIsolationAndResume(t *testing.T) {
	route, _, _ := compatibleFixture(t, "fixture", "")
	route.allowed, route.pinned = route.allowed[:1], true
	p, meta, q := activityFixture(t, route)
	dir := p.SessionDir(meta.RunID)
	a := newActivityMonitor(route)
	stop, err := a.listen(dir, meta)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	row := collectSidebarSessions(p, []sidebarTerminal{{ID: q.ID, CreatedMS: q.CreatedMS}})[q.ID]
	if row.Activity == nil || !row.Activity.Pinned || row.Activity.Legacy || row.Activity.Provider != "Fixture" || row.Account != route.allowed[0] {
		t.Fatalf("pinned key row = %+v", row)
	}
	if got := sessionActivity(p, q); got.State != "live" || !got.LiveMembership || len(got.Accounts) != 1 {
		t.Fatalf("pinned activity = %+v", got)
	}
	for _, change := range []func(*activityQuery){
		func(q *activityQuery) { q.ID = "t99" },
		func(q *activityQuery) { q.RunID = "../run-monitor" },
		func(q *activityQuery) { q.StartedAt = "stale" },
		func(q *activityQuery) { q.CreatedMS += 5_000 },
	} {
		other := q
		change(&other)
		if got := sessionActivity(p, other); got.State == "live" || len(got.Accounts) != 0 {
			t.Fatalf("wrong launch received activity: %+v", got)
		}
	}
	meta.TerminalID = "t99"
	if err := saveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	if got := sessionActivity(p, q); got.State != "ended" {
		t.Fatalf("old poll attached to resume: %+v", got)
	}
	q.ID = meta.TerminalID
	if got := sessionActivity(p, q); got.State != "unavailable" {
		t.Fatalf("old socket returned for new launch: %+v", got)
	}
}

func TestAPIActivityHistoryAndStop(t *testing.T) {
	route, _, _ := compatibleFixture(t, "openrouter", "")
	p, meta, q := activityFixture(t, route)
	a := newActivityMonitor(route)
	stop, err := a.listen(p.SessionDir(q.RunID), meta)
	if err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceFunc(stop)
	defer stop()
	a.record(apiEvent{Request: 1, Attempt: 1, Account: "or-1", Kind: "attempt"})
	a.record(apiEvent{Request: 1, Attempt: 1, Account: "or-1", Kind: "streaming"})
	var wg sync.WaitGroup
	for i := range activityHistory {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := apiEvent{Request: uint64(i + 2), Attempt: 1, Account: "or-2", Kind: "attempt"}
			a.record(e)
			e.Kind = "success"
			a.record(e)
		}()
	}
	wg.Wait()
	got := sessionActivity(p, q)
	if len(got.Events) != activityHistory || len(got.Active) != 1 || got.Active[0].Request != 1 ||
		got.Active[0].Kind != "streaming" || got.Requests != 1+activityHistory || got.Requests != got.Attempts {
		t.Fatalf("active request or totals lost during rollover: %+v", got)
	}
	// A pending long poll must wake on shutdown even in a completely idle
	// session. Wait until it subscribed before closing the listener.
	q.After = &got.Revision
	pending := make(chan activitySnapshot, 1)
	go func() { pending <- sessionActivity(p, q) }()
	deadline := time.Now().Add(time.Second)
	for {
		a.mu.Lock()
		waiting := a.changed != nil
		a.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("monitor did not subscribe")
		}
		time.Sleep(time.Millisecond)
	}
	stop()
	select {
	case stopped := <-pending:
		if stopped.State != "ended" || len(stopped.Active) != 0 {
			t.Fatalf("watcher did not clear on stop: %+v", stopped)
		}
	case <-time.After(time.Second):
		t.Fatal("poll stuck on shutdown")
	}
	if _, err := os.Lstat(filepath.Join(p.SessionDir(q.RunID), "activity.sock")); !os.IsNotExist(err) {
		t.Errorf("socket cleanup = %v", err)
	}
	if got := sessionActivity(p, q); got.State != "unavailable" || len(got.Active) > 0 {
		t.Errorf("stale gateway state = %+v", got)
	}
}

func TestAPIActivitySharedCooldownAndLegacy(t *testing.T) {
	route, _, cfg := compatibleFixture(t, "openrouter", "")
	p, meta, q := activityFixture(t, route)
	store := apipool.Store{DataDir: p.DataDir}
	block, err := store.Observe(route.provider.ID, route.allowed[0], sampleAPIModel, time.Now(), 503, http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	meta.APIActivityProvider = ""
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	row := collectSidebarSessions(p, []sidebarTerminal{{ID: q.ID}})[q.ID]
	if row.Activity == nil || !row.Activity.Legacy {
		t.Fatalf("missing legacy signal: %+v", row)
	}
	got := sessionActivity(p, q)
	if got.State != "legacy" || got.InitialTimeoutMS != 0 || len(got.Active) != 0 || len(got.Events) != 0 || len(got.Accounts) != 2 ||
		got.SharedPause == nil || got.SharedPause.Status != 503 || got.SharedPause.UntilMS != block.Until.UnixMilli() {
		t.Fatalf("misleading legacy activity = %+v", got)
	}
	for _, k := range got.Accounts {
		if !strings.Contains(k.Reason, "503") || k.UntilMS != block.Until.UnixMilli() {
			t.Errorf("missing shared 503: %+v", k)
		}
	}
	// Revoking a key removes it from current membership without retaining an
	// unavailable row. Leave the unrelated manual-only key unchanged here.
	cfg.Keys[0].AllowHerdr = false
	if err := saveAPIKeyConfig(p, route.provider, cfg); err != nil {
		t.Fatal(err)
	}
	current := newActivityMonitor(route).snapshot(nil, nil)
	if rows := current.Accounts; len(rows) != 1 || rows[0].ID != "or-2" || rows[0].Reason == "No longer eligible" {
		t.Errorf("current eligibility should shrink the displayed pool without unavailable rows: %+v", rows)
	}
}

func TestAPIActivityRemovalKeepsInFlightAndHistory(t *testing.T) {
	route, _, cfg := compatibleFixture(t, "openrouter", "")
	p, meta, q := activityFixture(t, route)
	a := newActivityMonitor(route)
	stop, err := a.listen(p.SessionDir(q.RunID), meta)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	a.record(apiEvent{Request: 1, Attempt: 1, Account: route.allowed[0], Kind: "attempt"})
	// Remove the active key after its request began. Membership should shrink,
	// while the in-flight request and its recorded attempt remain visible.
	for i := range cfg.Keys {
		if cfg.Keys[i].ID == route.allowed[0] {
			cfg.Keys[i].AllowHerdr = false
		}
	}
	if err := saveAPIKeyConfig(p, route.provider, cfg); err != nil {
		t.Fatal(err)
	}
	got := sessionActivity(p, q)
	if len(got.Accounts) != len(route.allowed)-1 || slices.ContainsFunc(got.Accounts, func(row activityAccount) bool { return row.ID == route.allowed[0] }) {
		t.Fatalf("removed key still counted in current membership: %+v", got.Accounts)
	}
	if len(got.Active) != 1 || got.Active[0].Account != route.allowed[0] || len(got.Events) != 1 || got.Events[0].Account != route.allowed[0] {
		t.Fatalf("removal erased truthful in-flight/history: active=%+v events=%+v", got.Active, got.Events)
	}
}

func TestAPIActivitySpaceExclusionsWithOlderSocket(t *testing.T) {
	route, reg, _ := compatibleFixture(t, "fixture", "")
	p, meta, q := activityFixture(t, route)
	// The folder policy excludes one Pool key. A second Space with the same
	// folder uses a different list. The old gateway must still own its rows.
	meta.SpaceID = "another-space"
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	a := newActivityMonitor(route)
	if got := a.snapshot(nil, nil); !got.LiveMembership || got.SpaceExcluded != 1 || len(got.Accounts) != 2 {
		t.Fatalf("new gateway membership = %+v", got)
	}
	a.summary.LiveMembership = false
	stop, err := a.listen(p.SessionDir(meta.RunID), meta)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	check := func(excluded int) {
		t.Helper()
		got := sessionActivity(p, q)
		if got.State != "live" || got.LiveMembership || got.SpaceExcluded != excluded || len(got.Accounts) != 2 {
			t.Fatalf("older socket with %d Space exclusions = %+v", excluded, got)
		}
	}
	check(0) // The ID-based Space starts with the global list.
	sp := defaultSpacePolicy("test")
	sp.UseDefaultAccounts = false
	sp.AllowedAccounts = []string{route.allowed[0]}
	reg.Spaces[spaceIDPolicyKey(meta.SpaceID)] = sp
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	check(2)
}

func TestAPIActivityNewPoolMemberHonorsSharedCooldown(t *testing.T) {
	route, _, cfg := compatibleFixture(t, "openrouter", "")
	a := newActivityMonitor(route)
	store := apipool.Store{DataDir: route.paths.DataDir}
	block, err := store.Observe(route.provider.ID, route.allowed[0], sampleAPIModel, time.Now(), 503, http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Keys[0].AllowHerdr = false
	cfg.Keys[2].ManualOnly = false
	if err := saveAPIKeyConfig(route.paths, route.provider, cfg); err != nil {
		t.Fatal(err)
	}
	got := a.snapshot(nil, nil)
	if len(got.Accounts) != 2 || got.Accounts[0].ID != "or-2" || got.Accounts[1].ID != "or-3" ||
		got.SharedPause == nil || got.Accounts[1].UntilMS != block.Until.UnixMilli() {
		t.Fatalf("new Pool member missing or escaped the shared cooldown: %+v", got)
	}
}

func TestGoogleKeyFailureScopeAndProjectQuota(t *testing.T) {
	route, reg, _ := newGoogleRouteFixture(t)
	now := time.Now().UTC()
	failures := apipool.Store{DataDir: route.paths.DataDir}
	block, err := failures.ObserveKeyFailure(googleStudioKeys.ID, "gai-1", googleStudioModelID(route.model.ID), now, 504, nil)
	if err != nil {
		t.Fatal(err)
	}
	monitor := newActivityMonitor(route)
	got := monitor.snapshot(nil, nil)
	if got.SharedPause != nil || len(got.Accounts) != 3 || got.Accounts[0].UntilMS != block.Until.UnixMilli() ||
		got.Accounts[1].UntilMS != 0 || got.Accounts[2].UntilMS != 0 || !strings.Contains(got.Accounts[0].Reason, "504") {
		t.Fatalf("key-specific failure = %+v", got.Accounts)
	}
	st := assemblePoolStatus(route.paths, reg, nil, nil, nil)
	policy := resolveWorkspacePolicy(reg, nil, route.ws)
	policy.AllowedAccounts = route.allowed
	ranked, _, _ := rankCandidatesForModel(reg, st, fetchAllQuotaSnapshots(st), policy, "opencode", "", route.model.ID, nil, nil)
	if len(ranked) != 2 || ranked[0].AccountID == "gai-1" || ranked[1].AccountID == "gai-1" {
		t.Fatalf("wrong candidates after a timeout: %+v", ranked)
	}

	quota := geminiquota.Store{DataDir: route.paths.DataDir}
	key := geminiquota.Key{ID: "gai-1", Project: "a"}
	if err := quota.Observe(key, googleStudioModelID(route.model.ID), now, geminiquota.Parse429(now, nil, []byte(googleQuotaReply))); err != nil {
		t.Fatal(err)
	}
	got = monitor.snapshot(nil, nil)
	if got.Accounts[0].UntilMS <= block.Until.UnixMilli() || got.Accounts[0].UntilMS != got.Accounts[1].UntilMS ||
		got.Accounts[2].UntilMS != 0 || !strings.Contains(got.Accounts[0].Reason, "RPD") {
		t.Fatalf("longer project quota lost: %+v", got.Accounts)
	}
}

func TestAPIActivityGoogleUnavailableScope(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	store := geminiquota.Store{DataDir: route.paths.DataDir}
	now := time.Now()
	if _, err := store.ObserveUnavailable(geminiquota.Key{ID: "gai-1", Project: "a"}, route.model.ID, now, http.Header{"Retry-After": {"90"}}, nil); err != nil {
		t.Fatal(err)
	}
	a := newActivityMonitor(route)
	first := a.snapshot(nil, nil)
	rows := first.Accounts
	if first.SharedPause != nil || len(rows) != 3 || rows[0].UntilMS == 0 || rows[0].UntilMS != rows[1].UntilMS || rows[2].UntilMS != 0 {
		t.Fatalf("single project 503 = %+v", rows)
	}
	if _, err := store.ObserveUnavailable(geminiquota.Key{ID: "gai-3", Project: "b"}, route.model.ID, now, nil, nil); err != nil {
		t.Fatal(err)
	}
	second := a.snapshot(nil, nil)
	if pause := second.SharedPause; pause == nil || pause.Status != 503 || pause.UntilMS <= second.NowMS || pause.UntilMS >= rows[0].UntilMS {
		t.Fatalf("shared pause must be distinct from project Retry-After: %+v", pause)
	}
	for _, row := range second.Accounts {
		if row.UntilMS <= now.UnixMilli() || !strings.Contains(row.Reason, "503") {
			t.Errorf("model pause lost: %+v", row)
		}
	}
	route.activity = a.record
	g := apiGateway{route: route, token: "local", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("a client retry during a shared pause must not reach the provider")
		return nil, nil
	})}}
	for i := 0; i < 2; i++ {
		got := callGoogleGateway(&g, googleTestPath, g.token)
		if got.Code != 400 || got.Header().Get("X-Should-Retry") != "false" || got.Header().Get("Retry-After") != "" ||
			!strings.Contains(got.Body.String(), "503") {
			t.Fatalf("local block = %d, %s", got.Code, got.Body)
		}
	}
	paused := a.snapshot(nil, nil)
	if paused.Requests != 2 || paused.Blocked != 2 || paused.Errors != 0 || paused.Retries != 0 || paused.Attempts != 0 ||
		len(paused.Active) != 0 || len(paused.Events) != 2 || paused.Events[1].Status != 503 {
		t.Fatalf("client retries counted as provider failures: %+v", paused)
	}
}

func TestAPIActivityModelHandoff(t *testing.T) {
	route, _, _ := newGoogleRouteFixture(t)
	p, meta, q := activityFixture(t, route)
	meta.ParentRunID, meta.JevSelected = "previous-worker", true
	meta.SpaceID = "space-matching"
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	parent := meta
	parent.RunID, parent.ParentRunID, parent.TerminalID = meta.ParentRunID, "", "t41"
	parent.EndedAt, parent.Model = meta.StartedAt, "google/previous-model"
	read := func(m SessionMeta) string {
		t.Helper()
		if err := saveSessionMeta(p.SessionDir(meta.ParentRunID), m); err != nil {
			t.Fatal(err)
		}
		row := collectSidebarSessions(p, []sidebarTerminal{{ID: q.ID, CreatedMS: q.CreatedMS}})[q.ID]
		if row.Activity == nil || !row.Activity.JEV || row.Activity.Pinned || row.Model != route.model.ID {
			t.Fatalf("unexpected handoff details: %+v", row)
		}
		return row.Activity.PreviousModel
	}
	if got := read(parent); got != parent.Model {
		t.Fatalf("previous model = %q", got)
	}
	for _, change := range []func(*SessionMeta){
		func(m *SessionMeta) { m.Model = meta.Model },
		func(m *SessionMeta) { m.SpaceID = "unrelated" },
		func(m *SessionMeta) { m.Cwd += "-other" },
		func(m *SessionMeta) { m.RunID = "unrelated" },
		func(m *SessionMeta) { m.Orchestrator = true },
	} {
		other := parent
		change(&other)
		if got := read(other); got != "" {
			t.Errorf("unverified handoff model = %q", got)
		}
	}
}
