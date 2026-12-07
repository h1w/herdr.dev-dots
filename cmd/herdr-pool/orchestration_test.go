package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRankAccountsAgyAndCodexStrategies(t *testing.T) {
	reg := defaultRegistry()
	reg.Accounts = []Account{
		{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true},
		{ID: "agy-2", Harness: "agy", Number: 2, Label: "AGY 2", AllowHerdr: true},
		{ID: "agy-3", Harness: "agy", Number: 3, Label: "AGY 3", AllowHerdr: true},
		{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", AllowHerdr: true},
		{ID: "codex-2", Harness: "codex", Number: 2, Label: "CODEX 2", AllowHerdr: true},
		{ID: "codex-3", Harness: "codex", Number: 3, Label: "CODEX 3", AllowHerdr: true},
	}
	st := PoolStatus{
		Accounts: []AccountStatus{
			{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true},
			{ID: "agy-2", Harness: "agy", Number: 2, Label: "AGY 2", AllowHerdr: true},
			{ID: "agy-3", Harness: "agy", Number: 3, Label: "AGY 3", AllowHerdr: true},
			{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", AllowHerdr: true},
			{ID: "codex-2", Harness: "codex", Number: 2, Label: "CODEX 2", AllowHerdr: true},
			{ID: "codex-3", Harness: "codex", Number: 3, Label: "CODEX 3", AllowHerdr: true},
		},
	}
	mkSnap := func(id, harness, plan string, p5, pw int, reset string) AccountQuotaSnap {
		s := AccountQuotaSnap{
			AccountID: id,
			Harness:   harness,
			Status:    "ok",
			PlanType:  plan,
		}
		s.Limits.Primary = &QuotaGroupSnap{
			FiveHour: &QuotaBucketSnap{Window: "5h", RemainingPercent: p5, ResetTime: reset},
			Weekly:   &QuotaBucketSnap{Window: "weekly", RemainingPercent: pw, ResetTime: reset},
		}
		return s
	}
	snaps := map[string]AccountQuotaSnap{
		// AGY: agy-1 is exhausted (2%), agy-2 has 35%, agy-3 has 90%
		"agy-1": mkSnap("agy-1", "agy", "ultra", 2, 80, "2026-12-08T00:00:00Z"),
		"agy-2": mkSnap("agy-2", "agy", "ultra", 35, 70, "2026-12-08T01:00:00Z"),
		"agy-3": mkSnap("agy-3", "agy", "free", 90, 95, "2026-12-08T02:00:00Z"),
		// Codex: codex-1 is plus (90%), codex-2 is pro (40%), codex-3 is plus (25%)
		"codex-1": mkSnap("codex-1", "codex", "plus", 90, 90, ""),
		"codex-2": mkSnap("codex-2", "codex", "pro", 40, 80, ""),
		"codex-3": mkSnap("codex-3", "codex", "plus", 25, 60, ""),
	}

	// 1. AGY smallest_first: ignores plan_type completely, filters out exhausted agy-1, picks agy-2 (35%) before agy-3 (90%)
	polSmall := resolveSpacePolicy(reg, nil, "/tmp/demo")
	polSmall.AccountStrategy = StrategySmallestFirst
	agySmall, exh, reset := rankAccountsForHarness(reg, st, snaps, polSmall, "agy", nil, nil)
	if len(exh) != 1 || exh[0].AccountID != "agy-1" || reset != "2026-12-08T00:00:00Z" {
		t.Fatalf("expected agy-1 exhausted with reset, got exh=%+v reset=%q", exh, reset)
	}
	if len(agySmall) != 2 || agySmall[0].AccountID != "agy-2" || agySmall[1].AccountID != "agy-3" {
		t.Fatalf("AGY smallest_first wrong order: %+v", agySmall)
	}
	if agySmall[0].TierRank != 0 || agySmall[1].TierRank != 0 {
		t.Fatalf("AGY should have TierRank 0 (no tier factor), got %+v", agySmall)
	}

	// 2. AGY largest_first: picks agy-3 (90%) before agy-2 (35%)
	polLarge := polSmall
	polLarge.AccountStrategy = StrategyLargestFirst
	agyLarge, _, _ := rankAccountsForHarness(reg, st, snaps, polLarge, "agy", nil, nil)
	if len(agyLarge) != 2 || agyLarge[0].AccountID != "agy-3" || agyLarge[1].AccountID != "agy-2" {
		t.Fatalf("AGY largest_first wrong order: %+v", agyLarge)
	}

	// 3. Codex smallest_first: lower tier first (plus < pro), then smaller quota (codex-3 25% < codex-1 90% < codex-2 pro)
	codexSmall, _, _ := rankAccountsForHarness(reg, st, snaps, polSmall, "codex", nil, nil)
	if len(codexSmall) != 3 || codexSmall[0].AccountID != "codex-3" || codexSmall[1].AccountID != "codex-1" || codexSmall[2].AccountID != "codex-2" {
		t.Fatalf("Codex smallest_first wrong order: %+v", codexSmall)
	}

	// 4. Codex largest_first: higher tier first (pro > plus), then larger quota (codex-2 pro, codex-1 90%, codex-3 25%)
	codexLarge, _, _ := rankAccountsForHarness(reg, st, snaps, polLarge, "codex", nil, nil)
	if len(codexLarge) != 3 || codexLarge[0].AccountID != "codex-2" || codexLarge[1].AccountID != "codex-1" || codexLarge[2].AccountID != "codex-3" {
		t.Fatalf("Codex largest_first wrong order: %+v", codexLarge)
	}

	// 5. Active leases spread load: if codex-2 already has 1 active lease, largest_first prefers free codex-1 first
	codexLeased, _, _ := rankAccountsForHarness(reg, st, snaps, polLarge, "codex", nil, map[string]int{"codex-2": 1})
	if codexLeased[0].AccountID != "codex-1" {
		t.Fatalf("expected free codex-1 ahead of leased codex-2, got %+v", codexLeased)
	}
}

func TestSpacePolicyInheritanceAndOverrides(t *testing.T) {
	reg := defaultRegistry()
	reg.Defaults.AccountStrategy = StrategySmallestFirst
	reg.Defaults.NetworkMode = NetModeHost
	reg.Defaults.SandboxProxy = SandboxProxySameAsAccount
	reg.Accounts = []Account{
		{ID: "agy-1", Harness: "agy", Number: 1, AllowHerdr: true},
		{ID: "agy-2", Harness: "agy", Number: 2, AllowHerdr: false},
		{ID: "codex-1", Harness: "codex", Number: 1, AllowHerdr: true},
	}
	profiles := []ProfileInfo{
		{ID: "agy/default", Harness: "agy", Name: "default", Enabled: true},
		{ID: "agy/disabled", Harness: "agy", Name: "disabled", Enabled: false},
		{ID: "codex/rev", Harness: "codex", Name: "rev", Enabled: true},
	}

	// Default space (no override): inherits enabled profiles & allow_herdr accounts
	pol := resolveSpacePolicy(reg, profiles, "/tmp/space-default")
	if pol.HasOverrides || pol.AccountStrategy != StrategySmallestFirst || pol.NetworkMode != NetModeHost {
		t.Fatalf("unexpected default policy: %+v", pol)
	}
	if len(pol.AllowedProfiles) != 2 || len(pol.AllowedAccounts) != 2 {
		t.Fatalf("expected 2 enabled profiles and 2 allow_herdr accounts, got profiles=%v accounts=%v", pol.AllowedProfiles, pol.AllowedAccounts)
	}

	// Space with explicit overrides
	key := canonicalPath("/tmp/space-custom")
	reg.Spaces[key] = SpacePolicy{
		Label:              "custom",
		AccountStrategy:    StrategyLargestFirst,
		NetworkMode:        NetModeIsolated,
		SandboxProxy:       SandboxProxyDirect,
		UseDefaultProfiles: false,
		AllowedProfiles:    []string{"agy/default"},
		UseDefaultAccounts: false,
		AllowedAccounts:    []string{"agy-1"},
	}
	polCustom := resolveSpacePolicy(reg, profiles, key)
	if !polCustom.HasOverrides || polCustom.AccountStrategy != StrategyLargestFirst ||
		polCustom.NetworkMode != NetModeIsolated || polCustom.SandboxProxy != SandboxProxyDirect {
		t.Fatalf("unexpected custom policy: %+v", polCustom)
	}
	if len(polCustom.AllowedProfiles) != 1 || polCustom.AllowedProfiles[0] != "agy/default" {
		t.Fatalf("unexpected allowed profiles: %v", polCustom.AllowedProfiles)
	}
	if len(polCustom.AllowedAccounts) != 1 || polCustom.AllowedAccounts[0] != "agy-1" {
		t.Fatalf("unexpected allowed accounts: %v", polCustom.AllowedAccounts)
	}

	// Per-profile proxy inheritance & Space per-profile override
	reg.Proxies = []ProxyEntry{
		{ID: "proxy-1", URL: "socks5://1.2.3.4:1080", Host: "1.2.3.4", Port: 1080},
	}
	profilesWithProxy := []ProfileInfo{
		{ID: "agy/default", Harness: "agy", Name: "default", Enabled: true, SandboxProxy: SandboxProxySameAsAccount},
		{ID: "codex/rev", Harness: "codex", Name: "rev", Enabled: true, SandboxProxy: SandboxProxyDirect},
	}
	polBase := resolveSpacePolicy(reg, profilesWithProxy, "/tmp/space-base")
	if polBase.EffectiveProfileProxies["agy/default"] != SandboxProxySameAsAccount ||
		polBase.EffectiveProfileProxies["codex/rev"] != SandboxProxyDirect {
		t.Fatalf("expected profile global proxies inherited, got %+v", polBase.EffectiveProfileProxies)
	}
	spKey := canonicalPath("/tmp/space-ov")
	reg.Spaces[spKey] = SpacePolicy{
		UseDefaultProfiles: true,
		UseDefaultAccounts: true,
		ProfileProxies: map[string]string{
			"agy/default": "proxy-1",
		},
	}
	polOv := resolveSpacePolicy(reg, profilesWithProxy, spKey)
	if !polOv.HasOverrides ||
		polOv.EffectiveProfileProxies["agy/default"] != "proxy-1" ||
		polOv.EffectiveProfileProxies["codex/rev"] != SandboxProxyDirect {
		t.Fatalf("expected space per-profile proxy override, got %+v", polOv.EffectiveProfileProxies)
	}
}

func TestSplitProxyRouterDomainRouting(t *testing.T) {
	// Target HTTP server that echoes a marker
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "ok-from-target")
	}))
	defer targetSrv.Close()

	// Two upstream SOCKS5 servers with counters to verify split routing
	var apiHits atomic.Int32
	var generalHits atomic.Int32

	apiProxyAddr, closeAPI := startCountingSocks5(t, &apiHits)
	defer closeAPI()
	genProxyAddr, closeGen := startCountingSocks5(t, &generalHits)
	defer closeGen()

	router, err := startSplitProxyRouter(
		[]string{"googleapis.com", "openai.com"},
		"socks5://"+apiProxyAddr,
		"socks5://"+genProxyAddr,
	)
	if err != nil {
		t.Fatalf("start split proxy: %v", err)
	}
	defer router.Close()

	// 1. Verify routeProxyForHost logic directly
	if got := router.routeProxyForHost("api.openai.com"); got != "socks5://"+apiProxyAddr {
		t.Fatalf("api.openai.com routed to %q, want account proxy", got)
	}
	if got := router.routeProxyForHost("generativelanguage.googleapis.com"); got != "socks5://"+apiProxyAddr {
		t.Fatalf("googleapis.com routed to %q, want account proxy", got)
	}
	if got := router.routeProxyForHost("registry.npmjs.org"); got != "socks5://"+genProxyAddr {
		t.Fatalf("npmjs.org routed to %q, want sandbox proxy", got)
	}

	// 2. Live HTTP proxy request via router -> should go through generalHits (127.0.0.1 is not in apiDomains)
	proxyURL, _ := url.Parse("http://" + router.Addr())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(targetSrv.URL)
	if err != nil {
		t.Fatalf("HTTP via split proxy failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "ok-from-target" {
		t.Fatalf("unexpected body %q", string(body))
	}
	if generalHits.Load() != 1 || apiHits.Load() != 0 {
		t.Fatalf("expected generalHits=1 apiHits=0, got general=%d api=%d", generalHits.Load(), apiHits.Load())
	}

	// 3. Live SOCKS5 request via the SAME router port -> also routes through generalHits
	socksURL, _ := url.Parse("socks5://" + router.Addr())
	socksClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(socksURL)}}
	resp2, err := socksClient.Get(targetSrv.URL)
	if err != nil {
		t.Fatalf("SOCKS5 via split proxy failed: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if string(body2) != "ok-from-target" {
		t.Fatalf("unexpected socks body %q", string(body2))
	}
	if generalHits.Load() != 2 || apiHits.Load() != 0 {
		t.Fatalf("expected generalHits=2 apiHits=0, got general=%d api=%d", generalHits.Load(), apiHits.Load())
	}
}

func startCountingSocks5(t *testing.T, counter *atomic.Int32) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			counter.Add(1)
			go handleMinimalSocks5Conn(c, "", "")
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func TestSandboxLayoutAndSyncBack(t *testing.T) {
	tmp := t.TempDir()
	p := Paths{
		ConfigDir:    filepath.Join(tmp, "cfg"),
		RegistryFile: filepath.Join(tmp, "cfg", "accounts.json"),
		LockFile:     filepath.Join(tmp, "cfg", ".lock"),
		HarnessesDir: filepath.Join(tmp, "cfg", "harnesses"),
		DataDir:      filepath.Join(tmp, "data"),
		VaultsDir:    filepath.Join(tmp, "data", "vaults"),
		LeasesDir:    filepath.Join(tmp, "data", "leases"),
		SessionsDir:  filepath.Join(tmp, "data", "sessions"),
	}
	for _, d := range []string{p.ConfigDir, p.HarnessesDir, p.VaultsDir, p.LeasesDir, p.SessionsDir} {
		_ = os.MkdirAll(d, 0o700)
	}

	profDir := p.ProfileDir("codex", "rev")
	vaultDir := p.VaultPath("codex-1")
	sessDir := p.SessionDir("run-test-1")

	if err := writeVaultOAuth(vaultDir, "codex", []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"old-tok"}}`+"\n")); err != nil {
		t.Fatalf("writeVaultOAuth: %v", err)
	}

	layout, err := buildCodexSandboxLayout(SandboxBuildCtx{
		RealHome:    "/home/tester",
		ProfileDir:  profDir,
		VaultPath:   vaultDir,
		SessionDir:  sessDir,
		EditProfile: true,
		BinPath:     "/usr/sbin/codex",
	})
	if err != nil {
		t.Fatalf("buildCodexSandboxLayout: %v", err)
	}

	// Simulate atomic rename inside sandbox updating both auth.json and config.toml
	runAuth := filepath.Join(layout.StateDir, "auth.json")
	runCfg := filepath.Join(layout.StateDir, "config.toml")
	if err := os.WriteFile(runAuth+".new", []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"refreshed-tok"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(runAuth+".new", runAuth); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runCfg, []byte("model = \"o3\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	syncSandboxFiles(p, layout.SyncFiles)

	// Vault should have refreshed token; profile should have updated config.toml and NO auth.json!
	gotVault, err := os.ReadFile(filepath.Join(vaultDir, ".codex", "auth.json"))
	if err != nil || string(gotVault) != `{"auth_mode":"chatgpt","tokens":{"access_token":"refreshed-tok"}}`+"\n" {
		t.Fatalf("vault oauth not synced back: %q err=%v", string(gotVault), err)
	}
	gotProfCfg, err := os.ReadFile(filepath.Join(profDir, "config.toml"))
	if err != nil || string(gotProfCfg) != "model = \"o3\"\n" {
		t.Fatalf("profile config.toml not synced back: %q err=%v", string(gotProfCfg), err)
	}
	if _, err := os.Stat(filepath.Join(profDir, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("OAuth token leaked into profile dir!")
	}
}

func TestProfileModelDetectionAndTrustedPaths(t *testing.T) {
	if got := planTierRank("codex", "promax"); got != 65 {
		t.Fatalf("expected codex promax tier rank 65, got %d", got)
	}

	tmp := t.TempDir()
	p := Paths{
		ConfigDir:    filepath.Join(tmp, "cfg"),
		DataDir:      filepath.Join(tmp, "data"),
		HarnessesDir: filepath.Join(tmp, "cfg", "harnesses"),
		SessionsDir:  filepath.Join(tmp, "data", "sessions"),
	}

	// AGY profile with default model
	agyDir := p.ProfileDir("agy", "coder")
	if err := initAgyProfileDir(agyDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyDir, "settings.json"), []byte(`{"model":"Gemini 4 Neon (High)","effort":"high"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agyInfo, err := loadProfileInfo(p, "agy", "coder")
	if err != nil {
		t.Fatal(err)
	}
	if agyInfo.DefaultModel != "Gemini 4 Neon (High)" || agyInfo.ReasoningEffort != "high" {
		t.Fatalf("unexpected agy model info: %+v", agyInfo)
	}

	// Staged non-edit layout injects trustedWorkspaces without touching original profile
	wtPath := filepath.Join(tmp, "worktrees", "repo", "feat-1")
	layout, err := buildAgySandboxLayout(SandboxBuildCtx{
		RealHome:     filepath.Join(tmp, "home"),
		ProfileDir:   agyDir,
		VaultPath:    filepath.Join(tmp, "vault"),
		SessionDir:   filepath.Join(tmp, "sess-agy"),
		EditProfile:  false,
		BinPath:      "/bin/true",
		TrustedPaths: []string{wtPath},
	})
	if err != nil {
		t.Fatal(err)
	}
	stagedRaw, err := os.ReadFile(filepath.Join(layout.StateDir, "settings.json"))
	if err != nil || !strings.Contains(string(stagedRaw), wtPath) {
		t.Fatalf("expected staged agy settings.json to contain %s, got: %s", wtPath, string(stagedRaw))
	}
	origRaw, _ := os.ReadFile(filepath.Join(agyDir, "settings.json"))
	if strings.Contains(string(origRaw), wtPath) {
		t.Fatalf("ephemeral worktree leaked into profile settings.json")
	}

	// Codex profile with default model & effort
	codexDir := p.ProfileDir("codex", "reviewer")
	if err := initCodexProfileDir(codexDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte("model = \"gpt-5.3-codex\"\nmodel_reasoning_effort = \"high\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	codexInfo, err := loadProfileInfo(p, "codex", "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	if codexInfo.DefaultModel != "gpt-5.3-codex" || codexInfo.ReasoningEffort != "high" {
		t.Fatalf("unexpected codex model info: %+v", codexInfo)
	}
}
