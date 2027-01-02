package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"herdr-pool/internal/geminiquota"
)

func TestGoogleRoutingPauseOnlyChangesJEVSelection(t *testing.T) {
	route, reg, _ := newGoogleRouteFixture(t)
	store := geminiquota.Store{DataDir: route.paths.DataDir}
	until, err := store.ObserveRoutingFailure(googleTestModel, time.Now(), []geminiquota.Key{{ID: "gai-1"}, {ID: "gai-3"}})
	if err != nil {
		t.Fatal(err)
	}
	st := assemblePoolStatus(route.paths, reg, nil, nil, nil)
	st.Profiles = []ProfileInfo{{ID: "opencode/developer", Harness: "opencode", Name: "developer", Enabled: true}}
	snaps := fetchAllQuotaSnapshots(st)
	policy := resolveWorkspacePolicy(reg, st.Profiles, route.ws)
	policy.AllowedProfiles = []string{"opencode/developer"}
	policy.AllowedAccounts = []string{"gai-1", "gai-2", "gai-3"}
	// Enable a sibling model on one key. The fixture shares the first model
	// across all keys unless the Space overrides that list.
	policy.EffectiveEnabledModels["gai-3"] = []string{googleTestModel, "google/gemini-other"}
	catalog := func(automatic bool) OrchestratorCatalog {
		policy.JevAutoSelect = automatic
		return buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	}
	has := func(cat OrchestratorCatalog, id string) bool {
		return slices.ContainsFunc(cat.ModelsByHarness["opencode"], func(m OrchestratorModel) bool { return m.ID == id })
	}
	if cat := catalog(true); has(cat, googleTestModel) || !has(cat, "google/gemini-other") {
		t.Fatalf("JEV must skip just the affected model: %+v", cat)
	}
	if cat := catalog(false); !has(cat, googleTestModel) {
		t.Fatalf("routing pause leaked into manual selection: %+v", cat)
	}
	policy.AllowedAccounts = []string{"gai-1"}
	if cat := catalog(true); len(cat.ModelsByHarness) != 0 || cat.EarliestResetTime != geminiquota.ResetTime(until) {
		t.Fatalf("missing JEV recovery time: %+v", cat)
	}
	if got := withGoogleJEVPauses(snaps, st.googleJEVUntil, until)["gai-1"]; len(got.ModelCooldowns) != 0 {
		t.Fatalf("expired routing pause survived: %+v", got)
	}
	// A longer key restriction must survive the shorter model hint.
	longer := ModelCooldown{ResetTime: geminiquota.ResetTime(until.Add(time.Hour)), Reason: "quota"}
	snap := snaps["gai-1"]
	snap.ModelCooldowns = map[string]ModelCooldown{googleTestModel: longer}
	snaps["gai-1"] = snap
	if got := withGoogleJEVPauses(snaps, st.googleJEVUntil, time.Now())["gai-1"].ModelCooldowns[googleTestModel]; got != longer {
		t.Fatalf("routing pause replaced a longer key restriction: %+v", got)
	}
}

func TestGoogleRoutingFailureNeedsIndependentProjectsAndNoRecovery(t *testing.T) {
	for _, tt := range []struct {
		name                        string
		sameProject, recover, pause bool
		status                      int
	}{
		{"unavailable", false, false, true, 503},
		{"upstream timeout", false, false, true, 504},
		{"same project", true, false, false, 503},
		{"successful rotation", false, true, false, 503},
		{"auth failure", false, false, false, 401},
		{"quota", false, false, false, 429},
	} {
		t.Run(tt.name, func(t *testing.T) {
			route, _, _ := newGoogleRouteFixture(t)
			if tt.sameProject {
				route.exclude["gai-3"] = true
			}
			calls := 0
			g := apiGateway{route: route, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
				calls++
				if tt.recover && calls == 3 {
					return fixtureReply(200, "data: {}\n\n"), nil
				}
				return fixtureReply(tt.status, "private"), nil
			})}}
			w := callGoogleGateway(&g, googleTestPath, g.token)
			if calls < 2 || (w.Code == 200) != tt.recover || strings.Contains(w.Body.String(), "private") {
				t.Fatalf("unexpected result after %d calls: HTTP %d %q", calls, w.Code, w.Body.String())
			}
			s := newActivityMonitor(route).snapshot(nil, nil)
			wantShared := tt.name == "unavailable"
			if (s.JEVPausedUntilMS > s.NowMS) != tt.pause || (s.SharedPause != nil) != wantShared || strings.Contains(w.Body.String(), "JEV") != tt.pause {
				t.Fatalf("wrong routing pause: %+v, %q", s, w.Body.String())
			}
			if wantShared && (s.SharedPause.Status != http.StatusServiceUnavailable || s.SharedPause.UntilMS <= s.NowMS) {
				t.Fatalf("503 shared pause not visible: %+v", s.SharedPause)
			}
		})
	}
}

func fourKeyGoogleRoute(t *testing.T) apiRoute {
	t.Helper()
	route, reg, _ := newGoogleRouteFixture(t)
	sp := reg.Spaces[route.ws.SpaceKey]
	sp.AllowedAccounts = append(sp.AllowedAccounts, "gai-5")
	reg.Spaces[route.ws.SpaceKey] = sp
	if err := saveRegistry(route.paths, reg); err != nil {
		t.Fatal(err)
	}
	return route
}

func TestGoogleQuotaIsNotEvidenceOfModelOutage(t *testing.T) {
	route := fourKeyGoogleRoute(t)
	codes := []int{503, 429, 504, 200}
	g := apiGateway{route: route, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
		status := codes[0]
		codes = codes[1:]
		return fixtureReply(status, "data: {}\n\n"), nil
	})}}
	w := callGoogleGateway(&g, googleTestPath, g.token)
	s := newActivityMonitor(route).snapshot(nil, nil)
	if len(codes) != 0 || w.Code != 200 || s.JEVPausedUntilMS != 0 {
		t.Fatalf("quota wrongly counted toward outage cutoff: HTTP %d, %d untried", w.Code, len(codes))
	}
}

func TestGoogleOutageStopsBeforeTryingEveryKey(t *testing.T) {
	for _, status := range []int{503, 504, 401, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			route := fourKeyGoogleRoute(t)
			monitor := newActivityMonitor(route)
			route.activity = monitor.record
			calls := 0
			g := apiGateway{route: route, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
				calls++
				return fixtureReply(status, "private"), nil
			})}}
			w := callGoogleGateway(&g, googleTestPath, g.token)
			body := w.Body.String()
			if w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" || strings.Contains(body, "private") {
				t.Fatalf("unexpected terminal response: %d %q", w.Code, body)
			}
			s := monitor.snapshot(nil, nil)
			if len(s.Accounts) != 4 {
				t.Fatalf("test needs four eligible accounts, got %d", len(s.Accounts))
			}
			if status == 401 || status == 429 {
				// Two of the four keys share quota.
				if calls != map[int]int{401: 4, 429: 3}[status] || s.JEVPausedUntilMS != 0 || !strings.Contains(body, "Pool exhausted") {
					t.Fatalf("unrelated key errors counted as outage: %d attempts, %q", calls, body)
				}
				return
			}
			if calls != 3 || !strings.Contains(body, "temporarily unavailable after 3 attempts (last HTTP") ||
				strings.Contains(body, "exhausted") || !strings.Contains(body, "JEV will skip") ||
				s.JEVPausedUntilMS <= s.NowMS || len(s.Active) != 0 || s.Errors != 3 {
				t.Fatalf("wrong outage handling: %d attempts, %q, %+v", calls, body, s)
			}
			if status == http.StatusServiceUnavailable {
				// Shared Google 503 visibility pauses the whole model, including
				// keys this worker did not attempt.
				for _, row := range s.Accounts {
					if row.UntilMS <= s.NowMS || !strings.Contains(row.Reason, "503") {
						t.Fatalf("shared 503 pause missing for %+v", row)
					}
				}
				return
			}
			for _, row := range s.Accounts {
				if row.UntilMS == 0 {
					return
				}
			}
			t.Fatal("account that was never attempted was put on cooldown")
		})
	}
}
