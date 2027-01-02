package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestLiveSpacePoolMembershipTracksGlobalAndLocalChanges(t *testing.T) {
	const spaceID = "space-live-membership"
	var (
		folder string
		cfg    APIKeyConfig
		mu     sync.Mutex
		calls  []string
	)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		i := slices.IndexFunc(cfg.Keys, func(k APIKeyEntry) bool { return k.APIKey == secret })
		if i < 0 || i > 2 {
			t.Error("unexpected credential reached upstream")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		calls = append(calls, cfg.Keys[i].ID)
		mu.Unlock()
		if i == 1 {
			// Choosing Pool in the Space dialog issues this exact edit.
			if err := spaceHerdrSetErr(folder, spaceID, "--api-key-mode="+cfg.Keys[2].ID+"=pool"); err != nil {
				t.Errorf("include new key during failover: %v", err)
			}
		}
		if i < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	p, _, provider, folder := spaceHerdrFixture(t, "http://"+upstream.Listener.Addr().String())
	cfg = mustLoadAPIKeys(t, p, provider)
	upstream.Start()
	first, second, third := cfg.Keys[0].ID, cfg.Keys[1].ID, cfg.Keys[2].ID
	saveKeys := func(c APIKeyConfig) {
		t.Helper()
		if err := saveAPIKeyConfig(p, provider, c); err != nil {
			t.Fatal(err)
		}
	}
	before := cfg
	before.Keys = slices.Delete(slices.Clone(cfg.Keys), 2, 3) // Keep the manual-only account.
	saveKeys(before)
	list := "--allowed-accounts=" + first + "," + second
	spaceHerdrSet(t, folder, spaceID, "--use-default-accounts=false", list)
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	startRoute := func(id string) apiRoute {
		ws := WorkspaceResolution{SpaceKey: folder, SpaceID: id, explicitSpace: true}
		return newAPIRoute(p, ws, reg, resolveWorkspacePolicy(reg, nil, ws), provider, first, false, nil, ModelInfoSnap{ID: spaceHerdrModel}, "")
	}
	inherited := newActivityMonitor(startRoute("same-folder-inherited"))
	route := startRoute(spaceID)
	monitor := newActivityMonitor(route)
	route.activity = monitor.record
	sessionPaths, meta, q := activityFixture(t, route)
	stopActivity, err := monitor.listen(sessionPaths.SessionDir(meta.RunID), meta)
	if err != nil {
		t.Fatal(err)
	}
	defer stopActivity()
	baseURL, token, stopGateway, err := startAPIGateway(route, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer stopGateway()

	check := func(s activitySnapshot, excluded int, want ...string) {
		t.Helper()
		var ids []string
		for _, row := range s.Accounts {
			ids = append(ids, row.ID)
		}
		if s.State != "live" || !s.LiveMembership || s.SpaceExcluded != excluded || !slices.Equal(ids, want) {
			t.Fatalf("membership %v (%d excluded, %s), want %v (%d excluded)", ids, s.SpaceExcluded, s.State, want, excluded)
		}
		raw, err := json.Marshal(s)
		if err != nil || strings.Contains(string(raw), "fixture-secret-") || strings.Contains(string(raw), token) {
			t.Fatal("invalid or sensitive activity payload")
		}
	}
	check(sessionActivity(sessionPaths, q), 0, first, second)
	check(inherited.snapshot(nil, nil), 0, first, second)
	saveKeys(cfg)
	check(sessionActivity(sessionPaths, q), 1, first, second)
	check(inherited.snapshot(nil, nil), 0, first, second, third)

	// A single request gets two 503s, then succeeds on the newly listed key.
	if code, body := spaceHerdrRequestResponse(t, baseURL, token); code != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("same-request fallback = %d %q", code, body)
	}
	if got := recordedSpaceHerdrCalls(&mu, &calls); !slices.Equal(got, []string{first, second, third}) {
		t.Fatalf("unexpected upstream attempts: %v", got)
	}
	three := sessionActivity(sessionPaths, q)
	check(three, 0, first, second, third)
	if three.Requests != 1 || three.Attempts != 3 || three.Retries != 2 || len(three.Events) == 0 {
		t.Fatalf("unexpected request/attempt/retry counts: %d/%d/%d", three.Requests, three.Attempts, three.Retries)
	}
	if last := three.Events[len(three.Events)-1]; last.Kind != "success" || last.Account != third {
		t.Fatalf("last attempt = %+v", last)
	}

	spaceHerdrSet(t, folder, spaceID, list)
	check(sessionActivity(sessionPaths, q), 1, first, second)
	check(inherited.snapshot(nil, nil), 0, first, second, third)
	spaceHerdrRequest(t, baseURL, token)
	if got := recordedSpaceHerdrCalls(&mu, &calls); slices.Contains(got[3:], third) {
		t.Fatalf("removed key reused: %v", got)
	}
	saveKeys(before)
	check(inherited.snapshot(nil, nil), 0, first, second)
}

func TestAPIRouteFailsClosedWhenPersistedRegistryDisappears(t *testing.T) {
	route, reg, _ := newGoogleRouteFixture(t)
	if ids, _, err := route.credentials(); err != nil || len(ids) == 0 {
		t.Fatalf("initial space credentials = %v, err=%v", ids, err)
	}
	// Removing accounts.json must fail closed rather than falling back to defaults.
	if err := os.Remove(route.paths.RegistryFile); err != nil {
		t.Fatal(err)
	}
	if ids, _, err := route.credentials(); err == nil || len(ids) != 0 {
		t.Fatalf("missing persisted registry fell back to global defaults: %v, err=%v", ids, err)
	}
	// Restoring the persisted registry with a Space live edit works again.
	sp := defaultSpacePolicy("live edit")
	sp.UseDefaultAccounts = false
	sp.AllowedAccounts = []string{"gai-1"}
	reg.Spaces[route.ws.SpaceKey] = sp
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	if ids, _, err := route.credentials(); err != nil || !slices.Equal(ids, []string{"gai-1"}) {
		t.Fatalf("restored Space live edit = %v, err=%v", ids, err)
	}
}
