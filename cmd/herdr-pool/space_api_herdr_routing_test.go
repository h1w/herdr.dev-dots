package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"herdr-pool/internal/hindroute"
)

const (
	spaceHerdrProvider = "fixture-herdr"
	spaceHerdrModel    = "fixture-herdr/vendor/model"
)

func TestSpaceAPIHerdrTogglesAtSelectionAndLiveGatewayBoundaries(t *testing.T) {
	var provider apiKeyProvider
	var folder string
	var (
		callsMu          sync.Mutex
		upstreamCalls    []string
		pauseMidFailover atomic.Bool
		return503Once    atomic.Bool
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsMu.Lock()
		upstreamCalls = append(upstreamCalls, r.Header.Get("Authorization"))
		callsMu.Unlock()
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected upstream path %q", r.URL.Path)
		}
		if pauseMidFailover.CompareAndSwap(true, false) {
			if err := spaceHerdrSetErr(folder, "space-b", "--api-pool-herdr="+provider.ID+"=false"); err != nil {
				t.Errorf("pause Space B during failover: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if return503Once.CompareAndSwap(true, false) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	p, reg, provider, folder := spaceHerdrFixture(t, upstream.URL)
	poolOne, poolTwo, poolThree, separate := provider.Prefix+"-pool-1", provider.Prefix+"-pool-2", provider.Prefix+"-pool-3", provider.Prefix+"-separate"
	globalDefaults, err := json.Marshal(reg.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	globalAPIKeys, err := os.ReadFile(filepath.Join(p.ConfigDir, provider.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}

	// Space A pauses this provider's Pool mode while keeping its separately
	// authorized account available to an explicitly pinned launch. Space B has
	// the same folder but inherits the unpaused global behavior.
	spaceHerdrSet(t, folder, "space-a", "--api-pool-herdr="+provider.ID+"=false")
	reg, err = loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	reg.setOpenCodeAPIAccounts(provider, mustLoadAPIKeys(t, p, provider))
	status := assemblePoolStatus(p, reg, nil, nil, nil)
	status.Profiles = []ProfileInfo{{ID: "opencode/dev", Harness: "opencode", Name: "dev", Enabled: true}}
	wsA := WorkspaceResolution{SpaceKey: folder, SpaceID: "space-a", explicitSpace: true}
	wsB := WorkspaceResolution{SpaceKey: folder, SpaceID: "space-b", explicitSpace: true}
	policyA := resolveWorkspacePolicy(reg, status.Profiles, wsA)
	policyB := resolveWorkspacePolicy(reg, status.Profiles, wsB)
	if got := policyA.ConfiguredAPIKeyModes[poolOne]; got != "pool" {
		t.Fatalf("configured mode for paused Pool account = %q, want pool (all modes %v)", got, policyA.ConfiguredAPIKeyModes)
	}
	if got := policyA.ConfiguredAPIKeyModes[poolThree]; got != "pool" {
		t.Fatalf("configured mode for third Pool account = %q, want pool (all modes %v)", got, policyA.ConfiguredAPIKeyModes)
	}
	if got := policyA.ConfiguredAPIKeyModes[separate]; got != "separate" {
		t.Fatalf("configured mode for Separate account = %q, want separate (all modes %v)", got, policyA.ConfiguredAPIKeyModes)
	}
	if policyA.EffectiveAPIKeyModes[poolOne] != "off" || policyA.EffectiveAPIKeyModes[separate] != "separate" {
		t.Fatalf("Space provider pause produced wrong effective modes: %v", policyA.EffectiveAPIKeyModes)
	}
	if slices.Contains(policyA.AllowedAccounts, poolOne) || slices.Contains(policyA.AllowedAccounts, poolTwo) || slices.Contains(policyA.AllowedAccounts, poolThree) ||
		!slices.Contains(policyA.AllowedAccounts, separate) {
		t.Fatalf("provider pause did not constrain use membership: %v", policyA.AllowedAccounts)
	}
	if !slices.Contains(policyB.AllowedAccounts, poolOne) || !slices.Contains(policyB.AllowedAccounts, poolTwo) || !slices.Contains(policyB.AllowedAccounts, poolThree) {
		t.Fatalf("inherited Space B lost provider Pool membership: %v", policyB.AllowedAccounts)
	}

	snaps := fetchAllQuotaSnapshots(status)
	catalogA := buildOrchestratorCatalog(reg, status, snaps, policyA, "opencode", "", nil, nil)
	catalogB := buildOrchestratorCatalog(reg, status, snaps, policyB, "opencode", "", nil, nil)
	modelsA := buildModelsByHarness(status, snaps, policyA, "opencode", nil)["opencode"]
	modelsB := buildModelsByHarness(status, snaps, policyB, "opencode", nil)["opencode"]
	availableA := append(slices.Clone(modelsA.Free), modelsA.Paid...)
	availableB := append(slices.Clone(modelsB.Free), modelsB.Paid...)
	if containsCatalogModel(catalogA.ModelsByHarness["opencode"], spaceHerdrModel) {
		t.Fatal("JEV/auto catalog exposed a provider-paused Pool model")
	}
	if slices.Contains(availableA, spaceHerdrModel) {
		t.Fatalf("available models exposed a provider-paused Pool model: %v", availableA)
	}
	if !containsCatalogModel(catalogB.ModelsByHarness["opencode"], spaceHerdrModel) {
		t.Fatalf("same-folder Space B lost its inherited Pool model: models=%+v modes=%v accounts=%v", catalogB.ModelsByHarness["opencode"], policyB.EffectiveAPIKeyModes, policyB.AllowedAccounts)
	}
	if !slices.Contains(availableB, spaceHerdrModel) {
		t.Fatalf("same-folder Space B lost its available Pool model: %v", availableB)
	}
	jevBackend := JevResolvedBackend{Provider: JevProviderTypesafe, Endpoint: "http://127.0.0.1:1", Model: "fixture-jev"}
	if _, err := selectWithJev(context.Background(), jevBackend, "select an API model", catalogA); err == nil || !strings.Contains(err.Error(), "no eligible harnesses/models/profiles") {
		t.Fatalf("JEV/auto selected from a Space with its Pool paused: err=%v catalog=%+v", err, catalogA.ModelsByHarness)
	}
	selectedB, err := selectWithJev(context.Background(), jevBackend, "select an API model", catalogB)
	if err != nil || selectedB.Harness != "opencode" || selectedB.Model != spaceHerdrModel {
		t.Fatalf("Space B JEV/auto selection = %+v, err=%v", selectedB, err)
	}
	rankedA, _, _ := rankAccountsForHarness(reg, status, snaps, policyA, "opencode", nil, nil)
	if slices.ContainsFunc(rankedA, func(a RankedAccount) bool {
		return a.AccountID == poolOne || a.AccountID == poolTwo || a.AccountID == poolThree
	}) {
		t.Fatalf("automatic account selection returned a paused Pool key: %+v", rankedA)
	}
	rankedB, _, _ := rankAccountsForHarness(reg, status, snaps, policyB, "opencode", nil, nil)
	if !slices.ContainsFunc(rankedB, func(a RankedAccount) bool {
		return a.AccountID == poolOne || a.AccountID == poolTwo || a.AccountID == poolThree
	}) {
		t.Fatalf("Space B automatic selection lost Pool keys: %+v", rankedB)
	}

	model := ModelInfoSnap{ID: spaceHerdrModel}
	pinned := newAPIRoute(p, wsA, reg, policyA, provider, separate, true, nil, model, "")
	if !slices.Equal(pinned.allowed, []string{separate}) {
		t.Fatalf("pinned direct launch should retain the permitted Separate account: %v", pinned.allowed)
	}
	base, token, closeGateway, err := startAPIGateway(pinned, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGateway()
	if got := spaceHerdrRequest(t, base, token); got != http.StatusOK {
		t.Fatalf("pinned direct gateway returned %d", got)
	}
	if got := recordedSpaceHerdrCalls(&callsMu, &upstreamCalls); !slices.Equal(got, []string{"Bearer fixture-secret-separate"}) {
		t.Fatalf("pinned gateway selected unexpected credentials: %v", got)
	}

	// Revoke the separately enabled account in Space A after the gateway is
	// active. A later request must re-read this exact Space ID, while Space B's
	// existing gateway remains usable despite sharing the folder.
	spaceHerdrSet(t, folder, "space-a", "--api-pool-herdr="+provider.ID+"=false", "--api-separate-herdr="+separate+"=false")
	pausedRegistry, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	pausedRegistry.setOpenCodeAPIAccounts(provider, mustLoadAPIKeys(t, p, provider))
	pausedPolicyA := resolveWorkspacePolicy(pausedRegistry, status.Profiles, wsA)
	if pausedPolicyA.EffectiveAPIKeyModes[separate] != "off" || slices.Contains(pausedPolicyA.AllowedAccounts, separate) {
		t.Fatalf("Space Separate pause left the account available: modes=%v accounts=%v", pausedPolicyA.EffectiveAPIKeyModes, pausedPolicyA.AllowedAccounts)
	}
	if got := spaceHerdrRequest(t, base, token); got != http.StatusForbidden {
		t.Fatalf("active pinned gateway ignored Space Separate pause: HTTP %d", got)
	}
	spaceBRoute := newAPIRoute(p, wsB, reg, policyB, provider, poolOne, false, nil, model, "")
	spaceBBase, spaceBToken, closeSpaceB, err := startAPIGateway(spaceBRoute, NetModeHost)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSpaceB()
	if got := spaceHerdrRequest(t, spaceBBase, spaceBToken); got != http.StatusOK {
		t.Fatalf("Space A toggle affected same-folder Space B gateway: HTTP %d", got)
	}

	// A normal 503 retries to another key while the Space stays enabled. The
	// third Pool key keeps a viable backup after the first key enters cooldown.
	startCount := len(recordedSpaceHerdrCalls(&callsMu, &upstreamCalls))
	return503Once.Store(true)
	if got := spaceHerdrRequest(t, spaceBBase, spaceBToken); got != http.StatusOK {
		t.Fatalf("positive control did not recover from the first 503: HTTP %d", got)
	}
	positiveCalls := recordedSpaceHerdrCalls(&callsMu, &upstreamCalls)
	if len(positiveCalls) != startCount+2 || positiveCalls[startCount] == positiveCalls[startCount+1] {
		t.Fatalf("positive control did not fail over to another Pool key: %v", positiveCalls[startCount:])
	}

	// During the next request, pause Space B after the first key's 503. The
	// retry must resolve the policy again before attempting another key.
	startCount = len(positiveCalls)
	pauseMidFailover.Store(true)
	statusCode, body := spaceHerdrRequestResponse(t, spaceBBase, spaceBToken)
	if statusCode != http.StatusForbidden || !strings.Contains(body, "No authorized API key for this model") {
		t.Fatalf("mid-failover pause returned %d %q, want explicit no-authorized-key denial", statusCode, body)
	}
	if got := recordedSpaceHerdrCalls(&callsMu, &upstreamCalls); len(got) != startCount+1 ||
		(got[startCount] != "Bearer fixture-secret-pool-1" && got[startCount] != "Bearer fixture-secret-pool-2" && got[startCount] != "Bearer fixture-secret-pool-3") {
		t.Fatalf("mid-failover pause allowed an extra attempt or used a non-Pool key: %v", got)
	}

	spaceHerdrSet(t, folder, "space-a", "--api-pool-herdr="+provider.ID+"=inherit", "--api-separate-herdr="+separate+"=inherit")
	regAfter, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	regAfter.setOpenCodeAPIAccounts(provider, mustLoadAPIKeys(t, p, provider))
	inheritedA := resolveWorkspacePolicy(regAfter, nil, wsA)
	if inheritedA.EffectiveAPIKeyModes[poolOne] != "pool" || inheritedA.EffectiveAPIKeyModes[separate] != "separate" {
		t.Fatalf("inherit did not restore global modes: %v", inheritedA.EffectiveAPIKeyModes)
	}
	if got := spaceHerdrRequest(t, base, token); got != http.StatusOK {
		t.Fatalf("active pinned gateway did not honor inherited Separate mode: HTTP %d", got)
	}

	apiKeysAfter, err := os.ReadFile(filepath.Join(p.ConfigDir, provider.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	defaultsAfter, err := json.Marshal(regAfter.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(globalDefaults, defaultsAfter) || !slices.Equal(globalAPIKeys, apiKeysAfter) {
		t.Fatal("Space-local Herdr toggles modified the global registry or API-key configuration")
	}
}

func spaceHerdrFixture(t *testing.T, baseURL string) (Paths, Registry, apiKeyProvider, string) {
	t.Helper()
	configDir, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HERDR_POOL_CONFIG_DIR", configDir)
	t.Setenv("HERDR_POOL_DATA_DIR", dataDir)
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("GOOGLE_GENERATIVE_AI_API_KEY", "")
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	registration, err := json.Marshal(map[string]any{"providers": []any{map[string]any{
		"id": spaceHerdrProvider, "label": "Fixture Herdr", "base_url": baseURL,
		"models": []any{map[string]any{"id": "vendor/model", "name": "Fixture model"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.ConfigDir, hindroute.ProvidersFile), registration, 0o600); err != nil {
		t.Fatal(err)
	}
	provider, err := registeredAPIKeyProvider(p, spaceHerdrProvider)
	if err != nil {
		t.Fatal(err)
	}
	reg := defaultRegistry()
	cfg := APIKeyConfig{PoolHerdrEnabled: boolPtr(true), Keys: []APIKeyEntry{
		{ID: provider.Prefix + "-pool-1", APIKey: "fixture-secret-pool-1", Enabled: true, AllowHerdr: true, PoolMode: "pool", EnabledModels: []string{spaceHerdrModel}},
		{ID: provider.Prefix + "-pool-2", APIKey: "fixture-secret-pool-2", Enabled: true, AllowHerdr: true, PoolMode: "pool", EnabledModels: []string{spaceHerdrModel}},
		{ID: provider.Prefix + "-pool-3", APIKey: "fixture-secret-pool-3", Enabled: true, AllowHerdr: true, PoolMode: "pool", EnabledModels: []string{spaceHerdrModel}},
		{ID: provider.Prefix + "-separate", APIKey: "fixture-secret-separate", Enabled: true, AllowHerdr: true, ManualOnly: true, PoolMode: "separate", SeparateHerdrEnabled: boolPtr(true), EnabledModels: []string{spaceHerdrModel}},
	}}
	reg.setOpenCodeAPIAccounts(provider, cfg)
	if err := saveAPIKeyConfig(p, provider, cfg); err != nil {
		t.Fatal(err)
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	if err := saveWorkerAPICatalog(p, provider, []ModelInfoSnap{{ID: spaceHerdrModel, Name: "Fixture model"}}); err != nil {
		t.Fatal(err)
	}
	return p, reg, provider, folder
}

func spaceHerdrSet(t *testing.T, folder, spaceID string, toggles ...string) {
	t.Helper()
	if err := spaceHerdrSetErr(folder, spaceID, toggles...); err != nil {
		t.Fatal(err)
	}
}

func spaceHerdrSetErr(folder, spaceID string, toggles ...string) error {
	args := []string{"set", folder, "--space-id=" + spaceID}
	args = append(args, toggles...)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--", "space"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("space set %s: %w: %s", spaceID, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func spaceHerdrRequest(t *testing.T, base, token string) int {
	t.Helper()
	code, _ := spaceHerdrRequestResponse(t, base, token)
	return code
}

func spaceHerdrRequestResponse(t *testing.T, base, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"vendor/model","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

func containsCatalogModel(models []OrchestratorModel, id string) bool {
	return slices.ContainsFunc(models, func(model OrchestratorModel) bool { return model.ID == id })
}

func recordedSpaceHerdrCalls(mu *sync.Mutex, calls *[]string) []string {
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(*calls)
}
