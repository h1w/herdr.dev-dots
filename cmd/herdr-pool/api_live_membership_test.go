package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func mutateLiveSpaceAllowedAccounts(p Paths, spaceID string, mutate func([]string) []string) error {
	reg, err := loadRegistry(p)
	if err != nil {
		return err
	}
	key := spaceIDPolicyKey(spaceID)
	policy, ok := reg.Spaces[key]
	if !ok {
		return fmt.Errorf("Space policy %q is missing", spaceID)
	}
	policy.AllowedAccounts = mutate(slices.Clone(policy.AllowedAccounts))
	reg.Spaces[key] = policy
	return saveRegistry(p, reg)
}

func TestLiveSpacePoolMembershipTracksGlobalAndLocalChanges(t *testing.T) {
	const spaceID = "space-live-membership"
	var (
		cfg           APIKeyConfig
		paths         Paths
		forceRetry    atomic.Bool
		localAddition atomic.Bool
		keysMu        sync.Mutex
		upstreamKeys  []string
	)
	keyIDs := map[string]string{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
		}
		secret := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		keyID, ok := keyIDs[secret]
		if !ok {
			t.Errorf("unknown credential reached upstream")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		keysMu.Lock()
		upstreamKeys = append(upstreamKeys, keyID)
		keysMu.Unlock()
		if forceRetry.Load() && keyID != "loop-03" {
			if keyID == "loop-02" && localAddition.CompareAndSwap(false, true) {
				if err := mutateLiveSpaceAllowedAccounts(paths, spaceID, func(ids []string) []string {
					return append(ids, "loop-03")
				}); err != nil {
					t.Errorf("add key 3 to the Space during the upstream response: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	route, cfg := failoverLoopbackFixture(t, upstream.URL, 2)
	paths = route.paths
	for _, key := range cfg.Keys {
		keyIDs[key.APIKey] = key.ID
	}
	reg, err := loadRegistry(route.paths)
	if err != nil {
		t.Fatal(err)
	}
	reg.setOpenCodeAPIAccounts(route.provider, cfg)
	policy := defaultSpacePolicy("live membership fixture")
	policy.UseDefaultAccounts = false
	policy.AllowedAccounts = []string{cfg.Keys[0].ID, cfg.Keys[1].ID}
	reg.Spaces[spaceIDPolicyKey(spaceID)] = policy
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}

	ws := WorkspaceResolution{SpaceKey: route.ws.SpaceKey, SpaceID: spaceID, explicitSpace: true}
	model := ModelInfoSnap{ID: route.provider.ID + "/" + sampleAPIModel}
	route = newAPIRoute(route.paths, ws, reg, resolveWorkspacePolicy(reg, nil, ws), route.provider, cfg.Keys[0].ID, false, nil, model, "")
	if !slices.Equal(route.allowed, []string{cfg.Keys[0].ID, cfg.Keys[1].ID}) {
		t.Fatalf("initial route = %v, want the two explicitly allowed keys", route.allowed)
	}
	monitor := newActivityMonitor(route)
	route.activity = monitor.record
	p, meta, q := activityFixture(t, route)
	meta.SpaceID = spaceID
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	stopActivity, err := monitor.listen(p.SessionDir(meta.RunID), meta)
	if err != nil {
		t.Fatal(err)
	}
	defer stopActivity()
	baseURL, token, stopGateway, err := startAPIGateway(route, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer stopGateway()

	call := func() (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, baseURL+"/chat/completions", strings.NewReader(sampleAPIRequest))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatalf("gateway request: %v", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read gateway response: %v", err)
		}
		return resp.StatusCode, string(body)
	}
	activity := func() activitySnapshot {
		t.Helper()
		got := sessionActivity(p, q)
		if got.State != "live" {
			t.Fatalf("live socket state = %q", got.State)
		}
		return got
	}
	assertNoSecrets := func(snapshots ...activitySnapshot) {
		t.Helper()
		raw, err := json.Marshal(snapshots)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"test-loop-01", "test-loop-02", "synthetic-secret-gamma", token, "private task", "/private/path"} {
			if strings.Contains(string(raw), secret) {
				t.Errorf("activity leaked %q", secret)
			}
		}
	}

	initial := activity()
	if len(initial.Accounts) != 2 {
		t.Fatalf("initial idle activity has %d keys, want 2: %+v", len(initial.Accounts), initial.Accounts)
	}

	third := APIKeyEntry{
		ID: "loop-03", Label: "Fixture Gamma", APIKey: "synthetic-secret-gamma",
		Enabled: true, AllowHerdr: true,
		EnabledModels: []string{route.provider.ID + "/" + sampleAPIModel},
	}
	cfg.Keys = append(cfg.Keys, third)
	keyIDs[third.APIKey] = third.ID
	if err := saveAPIKeyConfig(route.paths, route.provider, cfg); err != nil {
		t.Fatal(err)
	}
	globalAddition := activity()
	if len(globalAddition.Accounts) != 2 || slices.ContainsFunc(globalAddition.Accounts, func(a activityAccount) bool { return a.ID == third.ID }) {
		t.Fatalf("global addition bypassed the custom Space list: %+v", globalAddition.Accounts)
	}

	status, body := call()
	if status != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("request while key 3 is global-only = %d %q", status, body)
	}
	keysMu.Lock()
	firstRequestKeys := slices.Clone(upstreamKeys)
	keysMu.Unlock()
	if !slices.Equal(firstRequestKeys, []string{cfg.Keys[0].ID}) {
		t.Fatalf("keys reached before local inclusion = %v, want only the first original key", firstRequestKeys)
	}
	stillTwo := activity()
	if len(stillTwo.Accounts) != 2 || stillTwo.Requests != 1 || stillTwo.Attempts != 1 {
		t.Fatalf("idle activity after global addition = %+v", stillTwo)
	}
	assertNoSecrets(initial, globalAddition, stillTwo)

	forceRetry.Store(true)
	status, body = call()
	if !localAddition.Load() {
		t.Fatal("the second key did not update the Space list while returning its 503")
	}
	regAfterRetry, err := loadRegistry(route.paths)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(regAfterRetry.Spaces[spaceIDPolicyKey(spaceID)].AllowedAccounts, "loop-03") {
		t.Fatal("the synchronous fixture edit did not persist key 3 in the Space list")
	}
	if status != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("same-request fallback after local inclusion = %d %q", status, body)
	}
	keysMu.Lock()
	trafficKeys := slices.Clone(upstreamKeys)
	keysMu.Unlock()
	wantTraffic := []string{cfg.Keys[0].ID, cfg.Keys[0].ID, cfg.Keys[1].ID, third.ID}
	if !slices.Equal(trafficKeys, wantTraffic) {
		t.Fatalf("upstream sequence = %v, want %v", trafficKeys, wantTraffic)
	}
	three := activity()
	if len(three.Accounts) != 3 || !slices.ContainsFunc(three.Accounts, func(a activityAccount) bool { return a.ID == third.ID }) ||
		three.Requests != 2 || three.Attempts != 4 {
		t.Fatalf("idle activity after local inclusion = %+v", three)
	}
	if last := three.Events[len(three.Events)-1]; last.Kind != "success" || last.Account != third.ID {
		t.Fatalf("same-request fallback event = %+v", last)
	}

	if err := mutateLiveSpaceAllowedAccounts(route.paths, spaceID, func(ids []string) []string {
		return slices.DeleteFunc(ids, func(id string) bool { return id == third.ID })
	}); err != nil {
		t.Fatal(err)
	}
	two := activity()
	if len(two.Accounts) != 2 || slices.ContainsFunc(two.Accounts, func(a activityAccount) bool { return a.ID == third.ID }) {
		t.Fatalf("idle activity after local removal = %+v", two.Accounts)
	}
	status, body = call()
	if status == http.StatusOK || strings.Contains(body, "synthetic-secret") {
		t.Fatalf("request after local removal = %d %q", status, body)
	}
	keysMu.Lock()
	finalTrafficKeys := slices.Clone(upstreamKeys)
	keysMu.Unlock()
	if !slices.Equal(finalTrafficKeys, trafficKeys) {
		t.Fatalf("removed key still received traffic: %v", finalTrafficKeys)
	}
	assertNoSecrets(three, two)
}
