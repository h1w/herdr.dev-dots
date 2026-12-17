package main

import (
	"context"
	"encoding/json"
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

func TestNewHarnessesZcodeOpencodeKimi(t *testing.T) {
	tmp := t.TempDir()
	p := Paths{
		ConfigDir:    filepath.Join(tmp, "cfg"),
		LockFile:     filepath.Join(tmp, "cfg", ".lock"),
		DataDir:      filepath.Join(tmp, "data"),
		HarnessesDir: filepath.Join(tmp, "cfg", "harnesses"),
		VaultsDir:    filepath.Join(tmp, "data", "vaults"),
		SessionsDir:  filepath.Join(tmp, "data", "sessions"),
	}
	_ = os.MkdirAll(p.ConfigDir, 0o700)
	_ = os.MkdirAll(p.VaultsDir, 0o700)

	// 1. Container packing: 1 account per harness across all 5 harnesses fits into 1 single container!
	reg := defaultRegistry()
	for _, h := range []string{"agy", "codex", "zcode", "opencode", "kimi"} {
		reg.Accounts = append(reg.Accounts, Account{
			ID:         h + "-1",
			Harness:    h,
			Number:     1,
			Label:      strings.ToUpper(h) + " 1",
			ShowUsage:  true,
			AllowHerdr: true,
		})
	}
	plans, _ := computePlans(p, reg, "img-test")
	if len(plans) != 1 || len(plans[0].Slots) != 5 {
		t.Fatalf("expected 1 container packing all 5 harnesses, got %d containers with %d slots", len(plans), len(plans[0].Slots))
	}

	// 2. ZCODE: Normalize raw API key, merge into sandbox, strip apiKey on --edit-profile sync-back
	zNorm, _, err := normalizeZcodeOAuth([]byte("id.supersecret"))
	if err != nil || !strings.Contains(string(zNorm), "id.supersecret") {
		t.Fatalf("normalizeZcodeOAuth failed: err=%v out=%s", err, string(zNorm))
	}
	zVault := p.VaultPath("zcode-1")
	if err := writeVaultOAuth(zVault, "zcode", zNorm); err != nil {
		t.Fatal(err)
	}
	zProf := p.ProfileDir("zcode", "glm")
	if err := initZcodeProfileDir(zProf); err != nil {
		t.Fatal(err)
	}
	if m, effort := readZcodeProfileModel(zProf); m != "zai/GLM-5.3" || effort != "low" {
		t.Fatalf("expected ZCode profile zai/GLM-5.3 with low reasoning, got %q / %q", m, effort)
	}
	zLayout, err := buildZcodeSandboxLayout(SandboxBuildCtx{
		RealHome:    filepath.Join(tmp, "home"),
		ProfileDir:  zProf,
		VaultPath:   zVault,
		SessionDir:  filepath.Join(p.SessionsDir, "run-zcode"),
		EditProfile: true,
		BinPath:     "/bin/true",
	})
	if err != nil {
		t.Fatal(err)
	}
	zStaged := filepath.Join(zLayout.StateDir, "cli", "config.json")
	rawStaged, _ := os.ReadFile(zStaged)
	if !strings.Contains(string(rawStaged), "id.supersecret") {
		t.Fatalf("expected staged zcode config to contain vault apiKey, got: %s", string(rawStaged))
	}
	// Simulate user changing model during --edit-profile while apiKey is still in staged config
	updatedStaged := strings.Replace(string(rawStaged), "zai/GLM-5.3", "zai/GLM-5.4", 1)
	if err := os.WriteFile(zStaged, []byte(updatedStaged), 0o600); err != nil {
		t.Fatal(err)
	}
	syncSandboxFiles(p, zLayout.SyncFiles)
	gotProfCfg, _ := os.ReadFile(filepath.Join(zProf, "config.json"))
	if !strings.Contains(string(gotProfCfg), "zai/GLM-5.4") {
		t.Fatalf("expected updated model synced back to zcode profile, got: %s", string(gotProfCfg))
	}
	if strings.Contains(string(gotProfCfg), "id.supersecret") {
		t.Fatalf("SECURITY: apiKey leaked into zcode profile config.json: %s", string(gotProfCfg))
	}
	// Verify ZCode v0.18+ v2/provider_config.json & credential-secret staging + secret-stripped sync-back
	zProvPath := filepath.Join(zLayout.StateDir, "v2", "provider_config.json")
	zProvRaw, err := os.ReadFile(zProvPath)
	if err != nil {
		t.Fatalf("expected staged zcode v2/provider_config.json: %v", err)
	}
	if !strings.Contains(string(zProvRaw), `"templateId": "zai-api"`) || !strings.Contains(string(zProvRaw), `"zhipu-coding-plan-api-key"`) || !strings.Contains(string(zProvRaw), "id.supersecret") {
		t.Fatalf("unexpected zcode v2/provider_config.json: %s", string(zProvRaw))
	}
	if !strings.Contains(string(zProvRaw), `"modelId": "GLM-5.3"`) {
		t.Fatalf("expected default GLM-5.3 in v2/provider_config.json: %s", string(zProvRaw))
	}
	updatedProv := strings.Replace(string(zProvRaw), "GLM-5.3", "GLM-5.3-Flash", 1)
	if err := os.WriteFile(zProvPath, []byte(updatedProv), 0o600); err != nil {
		t.Fatal(err)
	}
	syncSandboxFiles(p, zLayout.SyncFiles)
	gotProfProv, _ := os.ReadFile(filepath.Join(zProf, "provider_config.json"))
	if !strings.Contains(string(gotProfProv), "GLM-5.3-Flash") {
		t.Fatalf("expected updated model synced back to zcode profile provider_config.json, got: %s", string(gotProfProv))
	}
	if strings.Contains(string(gotProfProv), "id.supersecret") {
		t.Fatalf("SECURITY: apiKey leaked into zcode profile provider_config.json: %s", string(gotProfProv))
	}
	if m, _ := readZcodeProfileModel(zProf); m != "zai/GLM-5.3-Flash" {
		t.Fatalf("expected readZcodeProfileModel to return zai/GLM-5.3-Flash, got %q", m)
	}
	if !strings.Contains(strings.Join(zLayout.ExtraEnv, "\n"), "ZCODE_CREDENTIAL_SECRET_FILE=") {
		t.Fatalf("expected ZCODE_CREDENTIAL_SECRET_FILE env var, got: %v", zLayout.ExtraEnv)
	}
	// Verify ZCode launch args use v0.18+ flags (--mode yolo, --prompt)
	zArgs := buildZcodeLaunchArgs(LaunchOpts{BinPath: "/usr/sbin/zcode", Autonomous: true, Model: "GLM-5.3-Flash", Resume: true, Task: "hello"})
	zArgsJoined := strings.Join(zArgs, " ")
	if !strings.Contains(zArgsJoined, "--mode yolo") || !strings.Contains(zArgsJoined, "--prompt hello") || strings.Contains(zArgsJoined, "--yolo") || strings.Contains(zArgsJoined, "--model") {
		t.Fatalf("unexpected zcode launch args: %v", zArgs)
	}

	// 3. OPENCODE: Normalize raw key, autonomous OPENCODE_PERMISSION, model reading
	ocNorm, _, err := normalizeOpencodeOAuth([]byte("oc_go_key_123"))
	if err != nil || !strings.Contains(string(ocNorm), "opencode-go") {
		t.Fatalf("normalizeOpencodeOAuth failed: err=%v out=%s", err, string(ocNorm))
	}
	ocVault := p.VaultPath("opencode-1")
	if err := writeVaultOAuth(ocVault, "opencode", ocNorm); err != nil {
		t.Fatal(err)
	}
	ocProf := p.ProfileDir("opencode", "dev")
	if err := initOpencodeProfileDir(ocProf); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(ocProf, "opencode.json"), []byte(`{"model":"opencode-go/claude-sonnet-4-5"}`+"\n"), 0o600)
	if m, _ := readOpencodeProfileModel(ocProf); m != "opencode-go/claude-sonnet-4-5" {
		t.Fatalf("unexpected opencode model: %q", m)
	}
	ocLayout, err := buildOpencodeSandboxLayout(SandboxBuildCtx{
		RealHome:    filepath.Join(tmp, "home"),
		ProfileDir:  ocProf,
		VaultPath:   ocVault,
		SessionDir:  filepath.Join(p.SessionsDir, "run-oc"),
		EditProfile: false,
		Autonomous:  true,
		BinPath:     "/bin/true",
	})
	if err != nil {
		t.Fatal(err)
	}
	envJoined := strings.Join(ocLayout.ExtraEnv, "\n")
	if !strings.Contains(envJoined, `OPENCODE_PERMISSION={"*":"allow"}`) || !strings.Contains(envJoined, "OPENCODE_GO_API_KEY=oc_go_key_123") {
		t.Fatalf("missing expected opencode env vars: %s", envJoined)
	}

	// 4. KIMI: OAuth file storage injection, model reading, wire.jsonl handoff extraction
	kNorm, _, err := normalizeKimiOAuth([]byte(`{"access_token":"k-acc","refresh_token":"k-ref","email":"u@kimi.test"}`))
	if err != nil {
		t.Fatalf("normalizeKimiOAuth failed: %v", err)
	}
	kVault := p.VaultPath("kimi-1")
	if err := writeVaultOAuth(kVault, "kimi", kNorm); err != nil {
		t.Fatal(err)
	}
	kProf := p.ProfileDir("kimi", "coder")
	if err := initKimiProfileDir(kProf); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(kProf, "config.toml"), []byte("default_model = \"kimi-k2.5\"\n"), 0o600)
	if m, _ := readKimiProfileModel(kProf); m != "kimi-k2.5" {
		t.Fatalf("unexpected kimi model: %q", m)
	}
	kSessDir := filepath.Join(p.SessionsDir, "run-kimi")
	kLayout, err := buildKimiSandboxLayout(SandboxBuildCtx{
		RealHome:    filepath.Join(tmp, "home"),
		ProfileDir:  kProf,
		VaultPath:   kVault,
		SessionDir:  kSessDir,
		EditProfile: false,
		Autonomous:  true,
		BinPath:     "/bin/true",
	})
	if err != nil {
		t.Fatal(err)
	}
	kStagedCfg, _ := os.ReadFile(filepath.Join(kLayout.StateDir, "config.toml"))
	if !strings.Contains(string(kStagedCfg), `storage = "file"`) {
		t.Fatalf("expected file-backed oauth block in staged kimi config.toml, got: %s", string(kStagedCfg))
	}
	wireDir := filepath.Join(kLayout.StateDir, "sessions", "ws1", "s1", "agents", "main")
	_ = os.MkdirAll(wireDir, 0o700)
	_ = os.WriteFile(filepath.Join(wireDir, "wire.jsonl"), []byte(`{"role":"assistant","text":"Implemented auth flow and tests."}`+"\n"), 0o600)
	summary, err := extractKimiHandoffSummary(filepath.Join(kSessDir, "state"), 2000)
	if err != nil || !strings.Contains(summary, "Implemented auth flow") {
		t.Fatalf("unexpected kimi handoff summary: err=%v summary=%q", err, summary)
	}
}

func TestMonthlyQuotaExclusionAndStrategies(t *testing.T) {
	reg := defaultRegistry()
	st := PoolStatus{
		Accounts: []AccountStatus{
			{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OPENCODE 1", AllowHerdr: true},
			{ID: "opencode-2", Harness: "opencode", Number: 2, Label: "OPENCODE 2", AllowHerdr: true},
			{ID: "opencode-3", Harness: "opencode", Number: 3, Label: "OPENCODE 3", AllowHerdr: true},
		},
	}
	mkSnap := func(id string, p5, pw, pm int, r5, rw, rm string) AccountQuotaSnap {
		var s AccountQuotaSnap
		s.AccountID = id
		s.Harness = "opencode"
		s.Status = "ok"
		s.PlanType = "go"
		s.Limits.Primary = &QuotaGroupSnap{
			FiveHour: &QuotaBucketSnap{Window: "5h", RemainingPercent: p5, ResetTime: r5},
			Weekly:   &QuotaBucketSnap{Window: "weekly", RemainingPercent: pw, ResetTime: rw},
			Monthly:  &QuotaBucketSnap{Window: "monthly", RemainingPercent: pm, ResetTime: rm},
		}
		return s
	}
	snaps := map[string]AccountQuotaSnap{
		"opencode-1": mkSnap("opencode-1", 100, 100, 0, "2026-12-07T16:00:00Z", "2026-12-14T00:00:00Z", "2026-12-18T00:00:00Z"),
		"opencode-2": mkSnap("opencode-2", 100, 100, 25, "2026-12-07T16:00:00Z", "2026-12-14T00:00:00Z", "2026-12-20T00:00:00Z"),
		"opencode-3": mkSnap("opencode-3", 100, 100, 80, "2026-12-07T16:00:00Z", "2026-12-14T00:00:00Z", "2026-12-22T00:00:00Z"),
	}

	// smallest_first: opencode-1 must be exhausted (monthly=0%, unlock reset = monthly reset);
	// opencode-2 (monthly=25%) must come before opencode-3 (monthly=80%).
	polSmall := ResolvedSpacePolicy{
		AccountStrategy: StrategySmallestFirst,
		MinQuotaPct:     0,
		AllowedAccounts: []string{"opencode-1", "opencode-2", "opencode-3"},
	}
	ranked, exhausted, earliestReset := rankAccountsForHarness(reg, st, snaps, polSmall, "opencode", nil, nil)
	if len(exhausted) != 1 || exhausted[0].AccountID != "opencode-1" {
		t.Fatalf("expected opencode-1 exhausted by monthly=0%%, got: %+v", exhausted)
	}
	if exhausted[0].ResetTime != "2026-12-18T00:00:00Z" || earliestReset != "2026-12-18T00:00:00Z" {
		t.Fatalf("expected unlock reset to use monthly reset time, got exhausted=%q earliest=%q", exhausted[0].ResetTime, earliestReset)
	}
	if len(ranked) != 2 || ranked[0].AccountID != "opencode-2" || ranked[1].AccountID != "opencode-3" {
		t.Fatalf("smallest_first should pick lower monthly first: %+v", ranked)
	}
	if ranked[0].MinPct != 25 || ranked[0].MonthlyPct != 25 {
		t.Fatalf("expected min_pct=25 monthly_pct=25, got %+v", ranked[0])
	}

	// largest_first: opencode-3 (monthly=80%) must come before opencode-2 (monthly=25%).
	polLarge := polSmall
	polLarge.AccountStrategy = StrategyLargestFirst
	rankedL, exhaustedL, _ := rankAccountsForHarness(reg, st, snaps, polLarge, "opencode", nil, nil)
	if len(exhaustedL) != 1 || len(rankedL) != 2 || rankedL[0].AccountID != "opencode-3" || rankedL[1].AccountID != "opencode-2" {
		t.Fatalf("largest_first should pick higher monthly first: ranked=%+v exhausted=%+v", rankedL, exhaustedL)
	}
}

func TestProfileEditRenameAndLegacyMigration(t *testing.T) {
	tmp := t.TempDir()
	p := Paths{
		ConfigDir:    filepath.Join(tmp, "cfg"),
		LockFile:     filepath.Join(tmp, "cfg", ".lock"),
		DataDir:      filepath.Join(tmp, "data"),
		HarnessesDir: filepath.Join(tmp, "cfg", "harnesses"),
		VaultsDir:    filepath.Join(tmp, "data", "vaults"),
		SessionsDir:  filepath.Join(tmp, "data", "sessions"),
	}

	// Create legacy profile.json containing only "description"
	oldDir := p.ProfileDir("agy", "old-agent")
	if err := initAgyProfileDir(oldDir); err != nil {
		t.Fatal(err)
	}
	legacyJSON := `{"harness":"agy","name":"old-agent","description":"legacy agent prompt","enabled":true}` + "\n"
	if err := os.WriteFile(filepath.Join(oldDir, "profile.json"), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := loadProfileInfo(p, "agy", "old-agent")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.SystemPrompt != "legacy agent prompt" {
		t.Fatalf("expected legacy description migrated to system_prompt, got %q", loaded.SystemPrompt)
	}

	// Create another profile to test collision guard
	otherDir := p.ProfileDir("agy", "existing")
	if err := initAgyProfileDir(otherDir); err != nil {
		t.Fatal(err)
	}

	reg := defaultRegistry()
	spKey := "/tmp/my-space"
	reg.Spaces[spKey] = SpacePolicy{
		UseDefaultProfiles: false,
		AllowedProfiles:    []string{"agy/old-agent", "agy/existing"},
		ProfileProxies: map[string]string{
			"agy/old-agent": SandboxProxyDirect,
		},
		UseDefaultAccounts: true,
	}

	// Collision rename must fail
	if _, _, err := updateProfile(p, &reg, "agy", "old-agent", ProfileUpdateOpts{NewName: "existing"}); err == nil {
		t.Fatalf("expected error when renaming to existing profile")
	}

	// Rename & update system prompt
	updated, regChanged, err := updateProfile(p, &reg, "agy", "old-agent", ProfileUpdateOpts{
		NewName:         "new-agent",
		SystemPromptSet: true,
		SystemPrompt:    "You are a strict Go code reviewer.\nAlways check error handling.",
	})
	if err != nil {
		t.Fatalf("updateProfile failed: %v", err)
	}
	if !regChanged {
		t.Fatalf("expected regChanged=true on space policy migration")
	}
	if updated.ID != "agy/new-agent" || updated.Name != "new-agent" || !strings.Contains(updated.SystemPrompt, "strict Go code reviewer") {
		t.Fatalf("unexpected updated profile: %+v", updated)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("expected old profile dir removed after rename")
	}
	newMetaRaw, err := os.ReadFile(filepath.Join(p.ProfileDir("agy", "new-agent"), "profile.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(newMetaRaw), `"description"`) {
		t.Fatalf("expected legacy description field to be removed from profile.json, got: %s", string(newMetaRaw))
	}
	if !strings.Contains(string(newMetaRaw), `"system_prompt"`) {
		t.Fatalf("expected system_prompt in profile.json, got: %s", string(newMetaRaw))
	}

	sp := reg.Spaces[spKey]
	if len(sp.AllowedProfiles) != 2 || sp.AllowedProfiles[0] != "agy/new-agent" || sp.AllowedProfiles[1] != "agy/existing" {
		t.Fatalf("expected AllowedProfiles migrated, got: %+v", sp.AllowedProfiles)
	}
	if sp.ProfileProxies["agy/new-agent"] != SandboxProxyDirect || sp.ProfileProxies["agy/old-agent"] != "" {
		t.Fatalf("expected ProfileProxies migrated, got: %+v", sp.ProfileProxies)
	}
}

func TestSystemPromptInjectionAllHarnesses(t *testing.T) {
	tmp := t.TempDir()
	realHome := filepath.Join(tmp, "home")
	p := Paths{
		ConfigDir:    filepath.Join(tmp, "cfg"),
		LockFile:     filepath.Join(tmp, "cfg", ".lock"),
		DataDir:      filepath.Join(tmp, "data"),
		HarnessesDir: filepath.Join(tmp, "cfg", "harnesses"),
		VaultsDir:    filepath.Join(tmp, "data", "vaults"),
		SessionsDir:  filepath.Join(tmp, "data", "sessions"),
	}
	prompt := "You are a specialized \"backend\" agent.\nFollow strict TDD."

	// 1. AGY: mounted RO at $HOME/.gemini/GEMINI.md without polluting profile/config
	agyProf := p.ProfileDir("agy", "be")
	if err := initAgyProfileDir(agyProf); err != nil {
		t.Fatal(err)
	}
	agyLayout, err := buildAgySandboxLayout(SandboxBuildCtx{
		RealHome:     realHome,
		ProfileDir:   agyProf,
		SystemPrompt: prompt,
		VaultPath:    filepath.Join(tmp, "vault-agy"),
		SessionDir:   filepath.Join(p.SessionsDir, "run-agy-sp"),
		EditProfile:  false,
		BinPath:      "/bin/true",
	})
	if err != nil {
		t.Fatal(err)
	}
	wantAgyDst := filepath.Join(realHome, ".gemini", "GEMINI.md")
	foundAgyMount := false
	for _, m := range agyLayout.Mounts {
		if m.Dst == wantAgyDst && m.ReadOnly {
			raw, rerr := os.ReadFile(m.Src)
			if rerr != nil || strings.TrimSpace(string(raw)) != prompt {
				t.Fatalf("unexpected agy staged prompt content: err=%v raw=%q", rerr, string(raw))
			}
			foundAgyMount = true
		}
	}
	if !foundAgyMount {
		t.Fatalf("expected RO mount at %s for AGY system prompt", wantAgyDst)
	}

	// 2. Codex: passed via -c developer_instructions=<toml-basic-string>
	codexArgs := buildCodexLaunchArgs(LaunchOpts{
		BinPath:      "/usr/bin/codex",
		Resume:       true,
		SystemPrompt: prompt,
		Task:         "continue",
	})
	joinedCodex := strings.Join(codexArgs, "\x00")
	wantCodexArg := `developer_instructions="You are a specialized \"backend\" agent.\nFollow strict TDD."`
	if !strings.Contains(joinedCodex, wantCodexArg) {
		t.Fatalf("expected codex args to contain %q, got: %#v", wantCodexArg, codexArgs)
	}

	// 3. ZCode and OpenCode use global AGENTS.md. Kimi uses the native
	// SYSTEM.md template and retains its separate global AGENTS.md.
	for _, tc := range []struct {
		name      string
		initFn    func(string) error
		buildFn   func(SandboxBuildCtx) (*SandboxLayout, error)
		agentsRel string
	}{
		{"zcode", initZcodeProfileDir, buildZcodeSandboxLayout, filepath.Join("state", "zcode", "AGENTS.md")},
		{"opencode", initOpencodeProfileDir, buildOpencodeSandboxLayout, filepath.Join("state", "opencode-cfg", "AGENTS.md")},
		{"kimi", initKimiProfileDir, buildKimiSandboxLayout, filepath.Join("state", "kimi-code", "SYSTEM.md")},
	} {
		profDir := p.ProfileDir(tc.name, "sp-test")
		if err := tc.initFn(profDir); err != nil {
			t.Fatalf("%s init: %v", tc.name, err)
		}
		// Pre-existing native instructions inside the profile.
		profAgents := filepath.Join(profDir, filepath.Base(tc.agentsRel))
		if err := os.WriteFile(profAgents, []byte("Custom profile rule\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sessDir := filepath.Join(p.SessionsDir, "run-"+tc.name+"-sp")
		layout, err := tc.buildFn(SandboxBuildCtx{
			RealHome:     realHome,
			ProfileDir:   profDir,
			SystemPrompt: prompt,
			VaultPath:    filepath.Join(tmp, "vault-"+tc.name),
			SessionDir:   sessDir,
			EditProfile:  true,
			BinPath:      "/bin/true",
		})
		if err != nil {
			t.Fatalf("%s build: %v", tc.name, err)
		}
		stagedAgents := filepath.Join(sessDir, tc.agentsRel)
		raw, err := os.ReadFile(stagedAgents)
		if err != nil {
			t.Fatalf("%s read staged AGENTS.md: %v", tc.name, err)
		}
		if !strings.Contains(string(raw), prompt) || !strings.Contains(string(raw), "Custom profile rule") {
			t.Fatalf("%s staged AGENTS.md missing prompt or custom rule: %s", tc.name, string(raw))
		}
		// Simulate user editing AGENTS.md during --edit-profile; injected prompt must NOT leak back
		edited := string(raw) + "\nAdded during edit\n"
		if err := os.WriteFile(stagedAgents, []byte(edited), 0o600); err != nil {
			t.Fatal(err)
		}
		syncSandboxFiles(p, layout.SyncFiles)
		synced, err := os.ReadFile(profAgents)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(synced), injectedPromptStartMarker) || strings.Contains(string(synced), "Follow strict TDD.") {
			t.Fatalf("%s: injected system prompt leaked back into profile AGENTS.md: %s", tc.name, string(synced))
		}
		if !strings.Contains(string(synced), "Custom profile rule") || !strings.Contains(string(synced), "Added during edit") {
			t.Fatalf("%s: user edits lost during sync-back: %s", tc.name, string(synced))
		}
	}
}

func TestKeepFreeModelAccountsPolicyAndRanking(t *testing.T) {
	reg := defaultRegistry()
	// Default global setting should be true even if nil in legacy accounts.json
	reg.Defaults.KeepFreeModelAccounts = nil
	polDefault := resolveSpacePolicy(reg, nil, "/tmp/space-free-default")
	if !polDefault.KeepFreeModelAccounts {
		t.Fatalf("expected default KeepFreeModelAccounts=true when unset, got false")
	}

	// Explicit global false inherited by spaces unless overridden
	reg.Defaults.KeepFreeModelAccounts = boolPtr(false)
	polGlobalOff := resolveSpacePolicy(reg, nil, "/tmp/space-free-off")
	if polGlobalOff.KeepFreeModelAccounts {
		t.Fatalf("expected inherited KeepFreeModelAccounts=false, got true")
	}

	// Per-space override to true
	spKey := canonicalPath("/tmp/space-free-override")
	reg.Spaces[spKey] = SpacePolicy{
		Label:                 "space-free-override",
		KeepFreeModelAccounts: "true",
		UseDefaultProfiles:    true,
		UseDefaultAccounts:    true,
	}
	polSpaceOn := resolveSpacePolicy(reg, nil, spKey)
	if !polSpaceOn.HasOverrides || !polSpaceOn.KeepFreeModelAccounts {
		t.Fatalf("expected per-space override KeepFreeModelAccounts=true + HasOverrides=true, got %+v", polSpaceOn)
	}

	// Ranking behavior: opencode-1 has monthly=0% + free models; opencode-2 has monthly=20%; opencode-3 has monthly=0% without free models.
	st := PoolStatus{
		Accounts: []AccountStatus{
			{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OPENCODE 1", AllowHerdr: true},
			{ID: "opencode-2", Harness: "opencode", Number: 2, Label: "OPENCODE 2", AllowHerdr: true},
			{ID: "opencode-3", Harness: "opencode", Number: 3, Label: "OPENCODE 3", AllowHerdr: true},
			{ID: "opencode-4", Harness: "opencode", Number: 4, Label: "OPENCODE 4", AllowHerdr: true},
		},
	}
	isFree := true
	isPaid := false
	snaps := map[string]AccountQuotaSnap{
		"opencode-1": {
			AccountID: "opencode-1",
			Harness:   "opencode",
			Status:    "ok",
			PlanType:  "go",
			Limits: AccountQuotaLimitsSnap{
				Primary: &QuotaGroupSnap{
					FiveHour: &QuotaBucketSnap{Window: "5h", RemainingPercent: 100},
					Weekly:   &QuotaBucketSnap{Window: "weekly", RemainingPercent: 100},
					Monthly:  &QuotaBucketSnap{Window: "monthly", RemainingPercent: 0, ResetTime: "2026-12-18T00:00:00Z"},
				},
			},
			Models: []ModelInfoSnap{
				{ID: "big-pickle", Name: "Big Pickle", Group: "OpenCode Zen · Free", IsFree: &isFree},
				{ID: "deepseek-v4.1-flash-free", Name: "DeepSeek Free", Group: "OpenCode Zen · Free", IsFree: &isFree},
				{ID: "claude-sonnet-4-5", Name: "Claude", Group: "OpenCode Go", IsFree: &isPaid},
			},
		},
		"opencode-2": {
			AccountID: "opencode-2",
			Harness:   "opencode",
			Status:    "ok",
			PlanType:  "go",
			Limits: AccountQuotaLimitsSnap{
				Primary: &QuotaGroupSnap{
					FiveHour: &QuotaBucketSnap{Window: "5h", RemainingPercent: 100},
					Weekly:   &QuotaBucketSnap{Window: "weekly", RemainingPercent: 100},
					Monthly:  &QuotaBucketSnap{Window: "monthly", RemainingPercent: 20},
				},
			},
			Models: []ModelInfoSnap{
				{ID: "big-pickle", Name: "Big Pickle", Group: "OpenCode Zen · Free", IsFree: &isFree},
			},
		},
		"opencode-3": {
			AccountID: "opencode-3",
			Harness:   "opencode",
			Status:    "ok",
			PlanType:  "go",
			Limits: AccountQuotaLimitsSnap{
				Primary: &QuotaGroupSnap{
					FiveHour: &QuotaBucketSnap{Window: "5h", RemainingPercent: 100},
					Weekly:   &QuotaBucketSnap{Window: "weekly", RemainingPercent: 100},
					Monthly:  &QuotaBucketSnap{Window: "monthly", RemainingPercent: 0, ResetTime: "2026-12-19T00:00:00Z"},
				},
			},
			Models: []ModelInfoSnap{
				{ID: "claude-sonnet-4-5", Name: "Claude", Group: "OpenCode Go", IsFree: &isPaid},
			},
		},
		"opencode-4": {
			AccountID: "opencode-4",
			Harness:   "opencode",
			Status:    "ok",
			PlanType:  "zen",
			Models: []ModelInfoSnap{
				{ID: "big-pickle", Name: "Big Pickle", Group: "OpenCode Zen · Free", IsFree: &isFree},
			},
		},
	}

	// KeepFreeModelAccounts = true: opencode-2 (paid) ranks first, then opencode-1 and opencode-4 (free_models_only), while opencode-3 (no free models) is exhausted.
	polKeep := ResolvedSpacePolicy{
		AccountStrategy:       StrategySmallestFirst,
		MinQuotaPct:           2,
		KeepFreeModelAccounts: true,
		AllowedAccounts:       []string{"opencode-1", "opencode-2", "opencode-3", "opencode-4"},
	}
	ranked, exhausted, earliest := rankAccountsForHarness(reg, st, snaps, polKeep, "opencode", nil, nil)
	if len(ranked) != 3 {
		t.Fatalf("expected 3 ranked accounts (1 paid + 2 free-only), got %+v (exhausted=%+v)", ranked, exhausted)
	}
	if ranked[0].AccountID != "opencode-2" || ranked[0].FreeModelsOnly {
		t.Fatalf("expected paid account opencode-2 ranked first, got %+v", ranked[0])
	}
	if ranked[1].AccountID != "opencode-1" || !ranked[1].FreeModelsOnly || len(ranked[1].FreeModels) != 2 || ranked[1].FreeModels[0] != "opencode/big-pickle" {
		t.Fatalf("expected opencode-1 as free_models_only with opencode/big-pickle, got %+v", ranked[1])
	}
	if ranked[2].AccountID != "opencode-4" || !ranked[2].FreeModelsOnly {
		t.Fatalf("expected primary-less zen account opencode-4 kept as free_models_only, got %+v", ranked[2])
	}
	if len(exhausted) != 1 || exhausted[0].AccountID != "opencode-3" {
		t.Fatalf("expected only opencode-3 exhausted, got %+v", exhausted)
	}
	if earliest != "2026-12-18T00:00:00Z" {
		t.Fatalf("expected earliestReset preserved as 2026-12-18T00:00:00Z, got %q", earliest)
	}

	// KeepFreeModelAccounts = false: opencode-1, opencode-3, opencode-4 all exhausted; only opencode-2 ranked.
	polSkip := polKeep
	polSkip.KeepFreeModelAccounts = false
	rankedOff, exhaustedOff, _ := rankAccountsForHarness(reg, st, snaps, polSkip, "opencode", nil, nil)
	if len(rankedOff) != 1 || rankedOff[0].AccountID != "opencode-2" {
		t.Fatalf("expected only opencode-2 when KeepFreeModelAccounts=false, got %+v", rankedOff)
	}
	if len(exhaustedOff) != 3 {
		t.Fatalf("expected 3 exhausted accounts when KeepFreeModelAccounts=false, got %+v", exhaustedOff)
	}
}

func TestCrossHarnessModelRoutingAndAgyThirdPartyQuota(t *testing.T) {
	reg := defaultRegistry()
	st := PoolStatus{
		Accounts: []AccountStatus{
			{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true},
			{ID: "agy-3", Harness: "agy", Number: 3, Label: "AGY 3", AllowHerdr: true},
			{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", AllowHerdr: true},
			{ID: "zcode-1", Harness: "zcode", Number: 1, Label: "ZCODE 1", AllowHerdr: true},
			{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OPENCODE 1", AllowHerdr: true},
		},
	}
	isFree := true
	isPaid := false
	snaps := map[string]AccountQuotaSnap{
		"agy-1": {
			AccountID: "agy-1",
			Harness:   "agy",
			Status:    "ok",
			Limits: AccountQuotaLimitsSnap{
				Primary:    &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 100}, Weekly: &QuotaBucketSnap{RemainingPercent: 2}},
				Gemini:     &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 100}, Weekly: &QuotaBucketSnap{RemainingPercent: 2}},
				ThirdParty: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 100}, Weekly: &QuotaBucketSnap{RemainingPercent: 50}},
			},
			Models: []ModelInfoSnap{
				{ID: "gemini-4-neon-high", Group: "Gemini"},
				{ID: "claude-opus-5-5-high", Group: "Claude & GPT"},
			},
		},
		"agy-3": {
			AccountID: "agy-3",
			Harness:   "agy",
			Status:    "ok",
			Limits: AccountQuotaLimitsSnap{
				Primary:    &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 40}, Weekly: &QuotaBucketSnap{RemainingPercent: 60}},
				Gemini:     &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 40}, Weekly: &QuotaBucketSnap{RemainingPercent: 60}},
				ThirdParty: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 100}, Weekly: &QuotaBucketSnap{RemainingPercent: 100}},
			},
			Models: []ModelInfoSnap{
				{ID: "gemini-4-neon-high", Group: "Gemini"},
				{ID: "claude-opus-5-5-high", Group: "Claude & GPT"},
			},
		},
		"codex-1": {
			AccountID: "codex-1",
			Harness:   "codex",
			Status:    "ok",
			PlanType:  "promax",
			Limits: AccountQuotaLimitsSnap{
				Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 100}, Weekly: &QuotaBucketSnap{RemainingPercent: 10}},
			},
			Models: []ModelInfoSnap{
				{ID: "gpt-6.2-sol"},
			},
		},
		"zcode-1": {
			AccountID: "zcode-1",
			Harness:   "zcode",
			Status:    "ok",
			PlanType:  "max",
			Limits: AccountQuotaLimitsSnap{
				Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 80}, Weekly: &QuotaBucketSnap{RemainingPercent: 45}},
			},
			Models: []ModelInfoSnap{
				{ID: "glm-5.4"},
			},
		},
		"opencode-1": {
			AccountID: "opencode-1",
			Harness:   "opencode",
			Status:    "ok",
			PlanType:  "go",
			Limits: AccountQuotaLimitsSnap{
				Primary: &QuotaGroupSnap{
					FiveHour: &QuotaBucketSnap{RemainingPercent: 100},
					Weekly:   &QuotaBucketSnap{RemainingPercent: 100},
					Monthly:  &QuotaBucketSnap{RemainingPercent: 0, ResetTime: "2026-12-18T00:00:00Z"},
				},
			},
			Models: []ModelInfoSnap{
				{ID: "big-pickle", Group: "OpenCode Zen · Free", IsFree: &isFree},
				{ID: "claude-sonnet-4-5", Group: "OpenCode Go", IsFree: &isPaid},
			},
		},
	}

	pol := ResolvedSpacePolicy{
		AccountStrategy:       StrategySmallestFirst,
		MinQuotaPct:           2,
		KeepFreeModelAccounts: true,
		AllowedProfiles:       []string{"agy/systems-dev", "codex/systems-dev", "zcode/systems-dev", "opencode/systems-dev", "agy/reviewer"},
		AllowedAccounts:       []string{"agy-1", "agy-3", "codex-1", "zcode-1", "opencode-1"},
	}

	// 1. Claude model on AGY uses third_party quota pool -> agy-1 (50% 3P) is eligible and picked first under smallest_first!
	cClaude, _, _ := rankCandidatesForModel(reg, st, snaps, pol, "", "systems-dev", "claude-opus-5-5-high", nil, nil)
	if len(cClaude) != 2 || cClaude[0].AccountID != "agy-1" || cClaude[0].QuotaPool != "third_party" || cClaude[0].ProfileID != "agy/systems-dev" {
		t.Fatalf("expected agy-1 via third_party pool first for claude-opus-5-5-high, got %+v", cClaude)
	}

	// 2. Gemini model on AGY uses gemini pool -> agy-1 (2% <= MinQuotaPct) is excluded, only agy-3 eligible!
	cGemini, exhGemini, _ := rankCandidatesForModel(reg, st, snaps, pol, "", "systems-dev", "gemini-4-neon-high", nil, nil)
	if len(cGemini) != 1 || cGemini[0].AccountID != "agy-3" || len(exhGemini) != 1 || exhGemini[0].AccountID != "agy-1" {
		t.Fatalf("expected only agy-3 eligible for gemini-4-neon-high, got ranked=%+v exh=%+v", cGemini, exhGemini)
	}

	// 3. Codex model routes to codex/systems-dev; ZCode prefixed model zai/glm-5.4 routes with the native canonical ID.
	cCodex, _, _ := rankCandidatesForModel(reg, st, snaps, pol, "", "systems-dev", "gpt-6.2-sol", nil, nil)
	if len(cCodex) != 1 || cCodex[0].Harness != "codex" || cCodex[0].ProfileID != "codex/systems-dev" {
		t.Fatalf("expected codex/systems-dev for gpt-6.2-sol, got %+v", cCodex)
	}
	cZcode, _, _ := rankCandidatesForModel(reg, st, snaps, pol, "", "systems-dev", "zai/GLM-5.4", nil, nil)
	if len(cZcode) != 1 || cZcode[0].Harness != "zcode" || cZcode[0].ResolvedModel != "GLM-5.4" {
		t.Fatalf("expected zcode/systems-dev with resolved glm-5.4, got %+v", cZcode)
	}

	// 4. Role restriction: reviewer is only allowed on agy -> gpt-6.2-sol for role reviewer must return empty!
	cDisallowedRole, _, _ := rankCandidatesForModel(reg, st, snaps, pol, "", "reviewer", "gpt-6.2-sol", nil, nil)
	if len(cDisallowedRole) != 0 {
		t.Fatalf("expected 0 candidates when codex/reviewer is not allowed, got %+v", cDisallowedRole)
	}

	// 5. OpenCode monthly=0%: bare free model "big-pickle" resolves to "opencode/big-pickle" (free_models_only),
	// while paid Go model "opencode-go/claude-sonnet-4-5" is rejected into exhausted!
	cFree, _, _ := rankCandidatesForModel(reg, st, snaps, pol, "", "systems-dev", "big-pickle", nil, nil)
	if len(cFree) != 1 || cFree[0].Harness != "opencode" || cFree[0].ResolvedModel != "opencode/big-pickle" || !cFree[0].FreeModelsOnly {
		t.Fatalf("expected opencode/big-pickle free fallback, got %+v", cFree)
	}
	cPaidOC, exhPaidOC, _ := rankCandidatesForModel(reg, st, snaps, pol, "", "systems-dev", "opencode-go/claude-sonnet-4-5", nil, nil)
	if len(cPaidOC) != 0 || len(exhPaidOC) != 1 {
		t.Fatalf("expected paid opencode-go model rejected when monthly=0%%, got ranked=%+v exh=%+v", cPaidOC, exhPaidOC)
	}

	// 6. Catalog includes agy 3P Claude models even if only agy-1 is allowed
	polAgy1Only := pol
	polAgy1Only.AllowedAccounts = []string{"agy-1", "opencode-1"}
	cat := buildModelsByHarness(st, snaps, polAgy1Only, "", nil)
	if len(cat["agy"].Paid) != 1 || cat["agy"].Paid[0] != "claude-opus-5-5-high" {
		t.Fatalf("expected agy-1 catalog to expose only healthy 3P claude model, got %+v", cat["agy"])
	}
	if len(cat["opencode"].Free) != 1 || cat["opencode"].Free[0] != "opencode/big-pickle" || len(cat["opencode"].Paid) != 0 {
		t.Fatalf("expected opencode-1 catalog to expose only free model, got %+v", cat["opencode"])
	}
}

func TestNestedSpacePolicyInheritance(t *testing.T) {
	reg := defaultRegistry()
	reg.Accounts = []Account{
		{ID: "agy-1", Harness: "agy", AllowHerdr: true},
		{ID: "zcode-1", Harness: "zcode", AllowHerdr: true},
		{ID: "opencode-1", Harness: "opencode", AllowHerdr: true},
	}
	parentKey := canonicalPath("/tmp/wrsr_parent_space")
	childKey := canonicalPath("/tmp/wrsr_parent_space/wrsr_port")
	otherKey := canonicalPath("/tmp/unrelated_space")

	reg.Spaces[parentKey] = SpacePolicy{
		Label:              "wrsr_parent_space",
		AccountStrategy:    "inherit",
		NetworkMode:        "inherit",
		SandboxProxy:       "inherit",
		UseDefaultProfiles: true,
		UseDefaultAccounts: false,
		AllowedAccounts:    []string{"opencode-1"},
	}

	// Child repo inside parent Space inherits parent's restricted AllowedAccounts
	polChild := resolveSpacePolicy(reg, nil, childKey)
	if polChild.InheritedFrom != parentKey {
		t.Fatalf("expected child Space policy inherited from %q, got %q", parentKey, polChild.InheritedFrom)
	}
	if !polChild.HasOverrides || polChild.UseDefaultAccounts || len(polChild.AllowedAccounts) != 1 || polChild.AllowedAccounts[0] != "opencode-1" {
		t.Fatalf("expected child to inherit allowed_accounts=[opencode-1], got %+v", polChild)
	}

	// Exact lookup (used by Space Settings UI) does NOT pretend child has direct overrides
	polExact := resolveSpacePolicyExact(reg, nil, childKey)
	if polExact.HasOverrides || polExact.InheritedFrom != "" || !polExact.UseDefaultAccounts {
		t.Fatalf("expected exact policy lookup on child to have no direct overrides, got %+v", polExact)
	}

	// Unrelated Space is unaffected
	polOther := resolveSpacePolicy(reg, nil, otherKey)
	if polOther.InheritedFrom != "" || len(polOther.AllowedAccounts) != 3 {
		t.Fatalf("expected unrelated Space to use default accounts, got %+v", polOther)
	}
}

func TestPerAccountDisabledModelsAndFailoverCornerCases(t *testing.T) {
	reg := defaultRegistry()
	reg.Accounts = []Account{
		{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", AllowHerdr: true},
		{
			ID:             "codex-2",
			Harness:        "codex",
			Number:         2,
			Label:          "CODEX 2",
			AllowHerdr:     true,
			DisabledModels: []string{"gpt-6.2-sol", "gpt-6.1-terra"}, // ONLY gpt-6-luna enabled!
		},
		{
			ID:             "codex-3",
			Harness:        "codex",
			Number:         3,
			Label:          "CODEX 3",
			AllowHerdr:     true,
			DisabledModels: []string{"gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna"}, // ALL disabled!
		},
	}
	profiles := []ProfileInfo{
		{ID: "codex/systems-dev", Harness: "codex", Name: "systems-dev", Enabled: true, SystemPrompt: "Systems dev"},
	}
	st := PoolStatus{
		Accounts: []AccountStatus{
			{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", AllowHerdr: true},
			{ID: "codex-2", Harness: "codex", Number: 2, Label: "CODEX 2", AllowHerdr: true, DisabledModels: reg.Accounts[1].DisabledModels},
			{ID: "codex-3", Harness: "codex", Number: 3, Label: "CODEX 3", AllowHerdr: true, DisabledModels: reg.Accounts[2].DisabledModels},
		},
		Profiles: profiles,
	}

	codexModels := []ModelInfoSnap{
		{ID: "gpt-6.2-sol", IsFree: boolPtr(false)},
		{ID: "gpt-6.1-terra", IsFree: boolPtr(false)},
		{ID: "gpt-6-luna", IsFree: boolPtr(false)},
	}
	snaps := map[string]AccountQuotaSnap{
		"codex-1": {
			AccountID: "codex-1", Harness: "codex", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 40}, Weekly: &QuotaBucketSnap{RemainingPercent: 50}}},
			Models: codexModels,
		},
		"codex-2": {
			AccountID: "codex-2", Harness: "codex", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 80}, Weekly: &QuotaBucketSnap{RemainingPercent: 80}}},
			Models: codexModels,
		},
		"codex-3": {
			AccountID: "codex-3", Harness: "codex", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 99}, Weekly: &QuotaBucketSnap{RemainingPercent: 99}}},
			Models: codexModels,
		},
	}

	pol := resolveSpacePolicy(reg, profiles, "/tmp/test-disabled-models")

	// 1. codex-3 (all models disabled) must be excluded from ranked even though quota is 99%
	ranked, exh, _ := rankAccountsForHarness(reg, st, snaps, pol, "codex", nil, map[string]int{})
	if len(ranked) != 2 {
		t.Fatalf("expected 2 ranked accounts (codex-1, codex-2; codex-3 disabled), got %d: %+v", len(ranked), ranked)
	}
	if len(exh) != 1 || exh[0].AccountID != "codex-3" || exh[0].Status != "disabled" {
		t.Fatalf("expected codex-3 in exhausted with status=disabled, got %+v", exh)
	}

	// 2. While codex-1 is healthy, orchestrator catalog sees all 3 models, and gpt-6.2-sol routes ONLY to codex-1
	cat1 := buildOrchestratorCatalog(reg, st, snaps, pol, "", "", nil, map[string]int{})
	if len(cat1.ModelsByHarness["codex"]) != 3 {
		t.Fatalf("expected 3 models while codex-1 healthy, got %+v", cat1.ModelsByHarness["codex"])
	}
	solCands, _, _ := rankCandidatesForModel(reg, st, snaps, pol, "", "systems-dev", "gpt-6.2-sol", nil, map[string]int{})
	if len(solCands) != 1 || solCands[0].AccountID != "codex-1" {
		t.Fatalf("expected gpt-6.2-sol to route ONLY to codex-1, got %+v", solCands)
	}

	// 3. CORNER CASE: codex-1 runs out of quota -> ONLY codex-2 (only gpt-6-luna enabled) survives!
	// Catalog MUST immediately shrink to ONLY gpt-6-luna; gpt-6.2-sol must have 0 candidates!
	snaps["codex-1"] = AccountQuotaSnap{
		AccountID: "codex-1", Harness: "codex", Status: "ok",
		Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 0}, Weekly: &QuotaBucketSnap{RemainingPercent: 0}}},
		Models: codexModels,
	}
	cat2 := buildOrchestratorCatalog(reg, st, snaps, pol, "", "", nil, map[string]int{})
	if len(cat2.ModelsByHarness["codex"]) != 1 || cat2.ModelsByHarness["codex"][0].ID != "gpt-6-luna" {
		t.Fatalf("expected codex catalog to shrink strictly to [gpt-6-luna] after codex-1 exhaustion, got %+v", cat2.ModelsByHarness["codex"])
	}
	solCandsAfter, _, _ := rankCandidatesForModel(reg, st, snaps, pol, "", "systems-dev", "gpt-6.2-sol", nil, map[string]int{})
	if len(solCandsAfter) != 0 {
		t.Fatalf("expected 0 candidates for disabled gpt-6.2-sol on surviving codex-2, got %+v", solCandsAfter)
	}
	lunaCandsAfter, _, _ := rankCandidatesForModel(reg, st, snaps, pol, "", "systems-dev", "gpt-6-luna", nil, map[string]int{})
	if len(lunaCandsAfter) != 1 || lunaCandsAfter[0].AccountID != "codex-2" {
		t.Fatalf("expected gpt-6-luna to pick codex-2, got %+v", lunaCandsAfter)
	}

	// 4. Space override can BOTH re-enable a globally disabled model AND disable a globally enabled model!
	spaceKey := canonicalPath("/tmp/test-space-model-override")
	reg.Spaces[spaceKey] = SpacePolicy{
		Label:              "test-space",
		UseDefaultProfiles: true,
		UseDefaultAccounts: true,
		AccountModelOverrides: map[string]AccountModelPolicy{
			"codex-2": {
				EnabledModels:  []string{"gpt-6.2-sol"}, // re-enable in this Space!
				DisabledModels: []string{"gpt-6-luna"},  // disable in this Space!
			},
		},
	}
	polSpace := resolveSpacePolicy(reg, profiles, spaceKey)
	catSpace := buildOrchestratorCatalog(reg, st, snaps, polSpace, "", "", nil, map[string]int{})
	if len(catSpace.ModelsByHarness["codex"]) != 1 || catSpace.ModelsByHarness["codex"][0].ID != "gpt-6.2-sol" {
		t.Fatalf("expected Space override to swap codex-2 to [gpt-6.2-sol], got %+v", catSpace.ModelsByHarness["codex"])
	}
}

func TestSanitizedOrchestratorCatalogLeaksZeroSecrets(t *testing.T) {
	tmp := t.TempDir()
	p := Paths{HarnessesDir: filepath.Join(tmp, "harnesses")}

	// Create real profile dirs with MCP configs containing secret URLs/tokens and skills
	agyDir := p.ProfileDir("agy", "re-cpp")
	if err := initAgyProfileDir(agyDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyDir, "config", "mcp_config.json"), []byte(`{
		"mcpServers": {
			"rea": { "command": "/secret/bin/rea", "env": { "SECRET_TOKEN": "top-secret-999" } },
			"hindsight": { "url": "http://10.0.0.5:8888/mcp", "headers": { "Authorization": "Bearer secret-hdr" } }
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(agyDir, "config", "skills", "cpp-re-workflow")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: cpp-re-workflow\ndescription: RE skill\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	codexDir := p.ProfileDir("codex", "reviewer")
	if err := initCodexProfileDir(codexDir); err != nil {
		t.Fatal(err)
	}

	reg := defaultRegistry()
	reg.Proxies = []ProxyEntry{
		{ID: "proxy-1", Label: "EU", Host: "198.51.100.42", Port: 1092, URL: "socks5://proxyuser:proxypass123@198.51.100.42:1092"},
	}
	reg.Accounts = []Account{
		{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true, ProxyID: "proxy-1"},
		{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", AllowHerdr: true, ProxyID: "proxy-1"},
		{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OC 1", AllowHerdr: false, ProxyID: "proxy-1"}, // not allowed!
	}
	profiles := []ProfileInfo{
		{ID: "agy/re-cpp", Harness: "agy", Name: "re-cpp", Enabled: true, SystemPrompt: "C++ Reverse Engineer", Path: agyDir},
		{ID: "codex/reviewer", Harness: "codex", Name: "reviewer", Enabled: true, SystemPrompt: "Code Reviewer", Path: codexDir},
		{ID: "opencode/systems-dev", Harness: "opencode", Name: "systems-dev", Enabled: true, SystemPrompt: "OpenCode Dev", Path: filepath.Join(tmp, "none")},
	}
	st := PoolStatus{
		Accounts: []AccountStatus{
			{ID: "agy-1", Harness: "agy", Number: 1, Label: "AGY 1", AllowHerdr: true, ProxyID: "proxy-1", VaultPath: "/secret/vault/agy-1"},
			{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", AllowHerdr: true, ProxyID: "proxy-1", VaultPath: "/secret/vault/codex-1"},
			{ID: "opencode-1", Harness: "opencode", Number: 1, Label: "OC 1", AllowHerdr: false, ProxyID: "proxy-1", VaultPath: "/secret/vault/opencode-1"},
		},
		Profiles: profiles,
	}
	snaps := map[string]AccountQuotaSnap{
		"agy-1": {
			AccountID: "agy-1", Harness: "agy", Status: "ok", Email: "private.user@example.com",
			Limits: AccountQuotaLimitsSnap{
				Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 80}},
				Gemini:  &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 80}},
			},
			Models: []ModelInfoSnap{{ID: "gemini-4-neon-high", IsFree: boolPtr(false)}},
		},
		"codex-1": {
			AccountID: "codex-1", Harness: "codex", Status: "ok", Email: "codex.user@example.com",
			Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 50}}},
			Models: []ModelInfoSnap{{ID: "gpt-6.2-sol", IsFree: boolPtr(false)}},
		},
		"opencode-1": {
			AccountID: "opencode-1", Harness: "opencode", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{Monthly: &QuotaBucketSnap{RemainingPercent: 0}}},
			Models: []ModelInfoSnap{
				{ID: "big-pickle", IsFree: boolPtr(true)},
				{ID: "jev-1.13-free", Type: "decision", IsFree: boolPtr(true)},
			},
		},
	}

	pol := resolveSpacePolicy(reg, profiles, "/tmp/sanitized-space")
	cat := buildOrchestratorCatalog(reg, st, snaps, pol, "", "", nil, map[string]int{})

	if !cat.JevAutoSelect {
		t.Fatalf("expected jev_auto_select default true")
	}
	// Only agy and codex should appear (opencode-1 has allow_herdr=false)
	if len(cat.ModelsByHarness) != 2 || len(cat.ProfilesByHarness) != 2 {
		t.Fatalf("expected exactly 2 active harnesses (agy, codex), got models=%+v profiles=%+v", cat.ModelsByHarness, cat.ProfilesByHarness)
	}
	if _, ok := cat.ModelsByHarness["opencode"]; ok {
		t.Fatalf("disallowed harness opencode must not appear in catalog")
	}

	rawBytes, err := json.Marshal(cat)
	if err != nil {
		t.Fatal(err)
	}
	rawStr := string(rawBytes)
	forbiddenSubstrings := []string{
		"proxyuser", "proxypass123", "198.51.100.42", "1092", "socks5",
		"private.user@example.com", "codex.user@example.com",
		"/secret/vault", "/secret/bin/rea", "top-secret-999", "secret-hdr", "10.0.0.5",
		"agy-1", "codex-1", "five_hour", "weekly",
	}
	for _, bad := range forbiddenSubstrings {
		if strings.Contains(rawStr, bad) {
			t.Fatalf("sanitized orchestrator catalog leaked forbidden string %q in JSON: %s", bad, rawStr)
		}
	}

	// Verify profile includes skills & MCP names (without configs)
	agyProfs := cat.ProfilesByHarness["agy"]
	if len(agyProfs) != 1 || agyProfs[0].ID != "agy/re-cpp" {
		t.Fatalf("unexpected agy profiles: %+v", agyProfs)
	}
	if len(agyProfs[0].Skills) != 1 || agyProfs[0].Skills[0] != "cpp-re-workflow" {
		t.Fatalf("expected skill [cpp-re-workflow], got %+v", agyProfs[0].Skills)
	}
	if len(agyProfs[0].MCPServers) != 2 || agyProfs[0].MCPServers[0] != "hindsight" || agyProfs[0].MCPServers[1] != "rea" {
		t.Fatalf("expected MCP servers [hindsight, rea], got %+v", agyProfs[0].MCPServers)
	}

	// Verify decision models (jev-1.13-free) are filtered out even when opencode is enabled
	reg.Accounts[2].AllowHerdr = true
	polWithOC := resolveSpacePolicy(reg, profiles, "/tmp/sanitized-space-oc")
	catOC := buildOrchestratorCatalog(reg, st, snaps, polWithOC, "", "", nil, map[string]int{})
	ocMods := catOC.ModelsByHarness["opencode"]
	if len(ocMods) != 1 || ocMods[0].ID != "opencode/big-pickle" || !ocMods[0].Free {
		t.Fatalf("expected decision model jev-1.13-free excluded and only opencode/big-pickle remaining, got %+v", ocMods)
	}
}

func TestJevSelectionCoherenceAndSanitizedConfig(t *testing.T) {
	// 1. Verify global JEV toggle defaults to true and per-Space override works
	reg := defaultRegistry()
	reg.Defaults.JevConfig = JevConfig{
		Provider:    JevProviderTypesafe,
		TypesafeKey: "ts_live_supersecretkey9876",
		OpencodeKey: "oc_live_anothersecret1234",
	}
	pub := sanitizeGlobalDefaultsForPublic(normalizeGlobalDefaults(reg.Defaults, reg.Proxies))
	if pub.JevConfig.TypesafeKey != "" || pub.JevConfig.OpencodeKey != "" {
		t.Fatalf("public defaults leaked raw JEV API keys: %+v", pub.JevConfig)
	}
	if !pub.JevConfig.HasTypesafeKey || !pub.JevConfig.HasOpencodeKey || pub.JevConfig.TypesafeKeyMasked == "" {
		t.Fatalf("expected masked key presence indicators, got %+v", pub.JevConfig)
	}

	spaceOff := canonicalPath("/tmp/jev-space-off")
	reg.Spaces[spaceOff] = SpacePolicy{JevAutoSelect: "false", UseDefaultProfiles: true, UseDefaultAccounts: true}
	if polDef := resolveSpacePolicy(reg, nil, "/tmp/jev-space-default"); !polDef.JevAutoSelect {
		t.Fatalf("expected global default jev_auto_select=true")
	}
	if polOff := resolveSpacePolicy(reg, nil, spaceOff); polOff.JevAutoSelect {
		t.Fatalf("expected space override jev_auto_select=false")
	}

	// 2. Test JEV System One client with cross-harness conflict -> automatic Call 2 refinement!
	var callCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&callCount, 1)
		var req JevSystemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-jev-key" {
			http.Error(w, "unauthorized", 401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// Call 1 returns a cross-harness disagreement: profile=agy/re-cpp (0.99), model=codex::gpt-6.2-sol (0.95)
			_ = json.NewEncoder(w).Encode(JevSystemOneResponse{
				Model: req.Model,
				Answers: map[string]JevSystemOneAnswer{
					"profile": {
						Type:       "choice",
						Choice:     "agy/re-cpp",
						Confidence: 0.99,
						Probabilities: map[string]float64{
							"agy/re-cpp":     0.99,
							"codex/reviewer": 0.01,
						},
					},
					"model": {
						Type:       "choice",
						Choice:     "codex::gpt-6.2-sol",
						Confidence: 0.95,
						Probabilities: map[string]float64{
							"codex::gpt-6.2-sol":         0.95,
							"agy::claude-opus-5-5-high":  0.03,
							"agy::gemini-4-hydrogen-low": 0.02,
						},
					},
				},
			})
			return
		}
		// Call 2 is constrained strictly to agy models!
		if _, hasCodex := req.Questions["model"].Criteria["codex::gpt-6.2-sol"]; hasCodex {
			t.Errorf("expected Call 2 to constrain models strictly to winning harness agy, got %+v", req.Questions["model"].Criteria)
		}
		_ = json.NewEncoder(w).Encode(JevSystemOneResponse{
			Model: req.Model,
			Answers: map[string]JevSystemOneAnswer{
				"model": {
					Type:       "choice",
					Choice:     "agy::claude-opus-5-5-high",
					Confidence: 0.92,
					Probabilities: map[string]float64{
						"agy::claude-opus-5-5-high":  0.92,
						"agy::gemini-4-hydrogen-low": 0.08,
					},
				},
			},
		})
	}))
	defer srv.Close()

	catalog := OrchestratorCatalog{
		JevAutoSelect: true,
		ModelsByHarness: map[string][]OrchestratorModel{
			"agy": {
				{ID: "claude-opus-5-5-high", Free: false},
				{ID: "gemini-4-hydrogen-low", Free: false},
			},
			"codex": {
				{ID: "gpt-6.2-sol", Free: false},
			},
		},
		ProfilesByHarness: map[string][]OrchestratorProfile{
			"agy":   {{ID: "agy/re-cpp", Name: "re-cpp", SystemPrompt: "C++ RE with REA MCP", Skills: []string{"cpp-re-workflow"}, MCPServers: []string{"rea"}}},
			"codex": {{ID: "codex/reviewer", Name: "reviewer", SystemPrompt: "Code Reviewer", Skills: []string{}, MCPServers: []string{"context7"}}},
		},
	}

	backend := JevResolvedBackend{
		Provider: JevProviderTypesafe,
		Endpoint: srv.URL,
		Model:    "jev-1.14.0",
		apiKey:   "test-jev-key",
	}
	sel, err := selectWithJev(context.Background(), backend, "Decompile the C++ vtable in libgame.so using REA MCP", catalog)
	if err != nil {
		t.Fatalf("selectWithJev failed: %v", err)
	}
	if sel.Harness != "agy" || sel.Profile != "agy/re-cpp" || sel.Model != "claude-opus-5-5-high" || sel.Free {
		t.Fatalf("unexpected JEV selection result: %+v", sel)
	}
	if sel.Calls != 2 || atomic.LoadInt32(&callCount) != 2 {
		t.Fatalf("expected 2 JEV calls for cross-harness refinement, got %d", sel.Calls)
	}
}

func TestReasoningLevelsCatalogJevEffortAndLaunchArgs(t *testing.T) {
	// 1. Codex launch args include -c model_reasoning_effort=...
	cdxArgs := buildCodexLaunchArgs(LaunchOpts{
		BinPath:    "/usr/bin/codex",
		Autonomous: true,
		Model:      "gpt-6.2-sol",
		Effort:     "high",
		Task:       "hello",
	})
	joinedCdx := strings.Join(cdxArgs, " ")
	if !strings.Contains(joinedCdx, `-c model_reasoning_effort="high"`) {
		t.Fatalf("expected codex args to include -c model_reasoning_effort=\"high\", got %v", cdxArgs)
	}

	// 2. OpenCode model#effort formatting
	if got := formatOpencodeModelWithEffort("opencode/deepseek-v4.1-flash-free", "max"); got != "opencode/deepseek-v4.1-flash-free#max" {
		t.Fatalf("unexpected opencode effort model: %q", got)
	}
	if got := formatOpencodeModelWithEffort("opencode/deepseek-v4.1-flash-free#low", "max"); got != "opencode/deepseek-v4.1-flash-free#low" {
		t.Fatalf("expected explicit #variant to be preserved, got %q", got)
	}

	// 3. JEV selects effort when chosen model exposes reasoning_levels
	var effortCalled int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JevSystemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, hasEffort := req.Questions["effort"]; hasEffort {
			atomic.AddInt32(&effortCalled, 1)
			_ = json.NewEncoder(w).Encode(JevSystemOneResponse{
				Model: req.Model,
				Answers: map[string]JevSystemOneAnswer{
					"effort": {
						Type:          "choice",
						Choice:        "high",
						Confidence:    0.88,
						Probabilities: map[string]float64{"low": 0.05, "medium": 0.07, "high": 0.88},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(JevSystemOneResponse{
			Model: req.Model,
			Answers: map[string]JevSystemOneAnswer{
				"model": {
					Type:          "choice",
					Choice:        "codex::gpt-6.2-sol",
					Confidence:    0.95,
					Probabilities: map[string]float64{"codex::gpt-6.2-sol": 0.95, "codex::gpt-6-luna": 0.05},
				},
			},
		})
	}))
	defer srv.Close()

	cat := OrchestratorCatalog{
		JevAutoSelect: true,
		ModelsByHarness: map[string][]OrchestratorModel{
			"codex": {
				{ID: "gpt-6.2-sol", Free: false, ReasoningLevels: []string{"low", "medium", "high"}},
				{ID: "gpt-6-luna", Free: false, ReasoningLevels: []string{"low", "medium"}},
			},
		},
		ProfilesByHarness: map[string][]OrchestratorProfile{
			"codex": {{ID: "codex/reviewer", Name: "reviewer", SystemPrompt: "Reviewer", Skills: []string{}, MCPServers: []string{}}},
		},
	}
	sel, err := selectWithJev(context.Background(), JevResolvedBackend{
		Provider: JevProviderTypesafe,
		Endpoint: srv.URL,
		Model:    "jev-1.14.0",
		apiKey:   "k",
	}, "Perform a deep security audit of our authentication middleware", cat)
	if err != nil {
		t.Fatalf("selectWithJev failed: %v", err)
	}
	if sel.Model != "gpt-6.2-sol" || sel.Effort != "high" || sel.EffortConfidence < 0.8 || atomic.LoadInt32(&effortCalled) != 1 {
		t.Fatalf("expected effort=high via JEV, got %+v (effortCalled=%d)", sel, effortCalled)
	}
}

func TestPerModelDisabledEffortsAndMultiAccountFailover(t *testing.T) {
	reg := defaultRegistry()
	reg.Accounts = []Account{
		{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", AllowHerdr: true},
		{
			ID:         "codex-2",
			Harness:    "codex",
			Number:     2,
			Label:      "CODEX 2",
			AllowHerdr: true,
			DisabledEfforts: map[string][]string{
				"gpt-6.2-sol": {"high", "ultra"},
			},
		},
		{
			ID:         "codex-3",
			Harness:    "codex",
			Number:     3,
			Label:      "CODEX 3",
			AllowHerdr: true,
			DisabledEfforts: map[string][]string{
				"gpt-6.2-sol": {"low", "medium", "high", "ultra"}, // ALL efforts disabled!
			},
		},
	}
	profiles := []ProfileInfo{
		{ID: "codex/systems-dev", Harness: "codex", Name: "systems-dev", Enabled: true},
	}
	st := PoolStatus{
		Accounts: []AccountStatus{
			{ID: "codex-1", Harness: "codex", Number: 1, Label: "CODEX 1", AllowHerdr: true},
			{ID: "codex-2", Harness: "codex", Number: 2, Label: "CODEX 2", AllowHerdr: true, DisabledEfforts: reg.Accounts[1].DisabledEfforts},
			{ID: "codex-3", Harness: "codex", Number: 3, Label: "CODEX 3", AllowHerdr: true, DisabledEfforts: reg.Accounts[2].DisabledEfforts},
		},
		Profiles: profiles,
	}
	models := []ModelInfoSnap{
		{ID: "gpt-6.2-sol", IsFree: boolPtr(false), ReasoningDefault: "low", ReasoningLevels: []string{"low", "medium", "high", "ultra"}},
	}
	snaps := map[string]AccountQuotaSnap{
		"codex-1": {
			AccountID: "codex-1", Harness: "codex", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 40}}},
			Models: models,
		},
		"codex-2": {
			AccountID: "codex-2", Harness: "codex", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 80}}},
			Models: models,
		},
		"codex-3": {
			AccountID: "codex-3", Harness: "codex", Status: "ok",
			Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 99}}},
			Models: models,
		},
	}

	pol := resolveSpacePolicy(reg, profiles, "/tmp/test-effort-toggles")

	// 1. codex-3 (all efforts disabled on its only model) must be excluded from ranked
	ranked, exh, _ := rankAccountsForHarness(reg, st, snaps, pol, "codex", nil, map[string]int{})
	if len(ranked) != 2 || len(exh) != 1 || exh[0].AccountID != "codex-3" || exh[0].Status != "disabled" {
		t.Fatalf("expected codex-3 disabled when all efforts turned off, got ranked=%+v exh=%+v", ranked, exh)
	}

	// 2. While codex-1 is healthy, union exposes all 4 efforts, and requesting ultra routes ONLY to codex-1
	cat1 := buildOrchestratorCatalog(reg, st, snaps, pol, "", "", nil, map[string]int{})
	if got := strings.Join(cat1.ModelsByHarness["codex"][0].ReasoningLevels, ","); got != "low,medium,high,ultra" {
		t.Fatalf("expected union reasoning_levels=low,medium,high,ultra, got %q", got)
	}
	ultraCands, _, _ := rankCandidatesForModelWithEffort(reg, st, snaps, pol, "", "systems-dev", "gpt-6.2-sol", "ultra", nil, map[string]int{})
	if len(ultraCands) != 1 || ultraCands[0].AccountID != "codex-1" {
		t.Fatalf("expected ultra to route ONLY to codex-1, got %+v", ultraCands)
	}

	// 3. codex-1 runs out of quota -> only codex-2 survives -> reasoning_levels MUST shrink to [low, medium]
	snaps["codex-1"] = AccountQuotaSnap{
		AccountID: "codex-1", Harness: "codex", Status: "ok",
		Limits: AccountQuotaLimitsSnap{Primary: &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 0}}},
		Models: models,
	}
	cat2 := buildOrchestratorCatalog(reg, st, snaps, pol, "", "", nil, map[string]int{})
	if got := strings.Join(cat2.ModelsByHarness["codex"][0].ReasoningLevels, ","); got != "low,medium" {
		t.Fatalf("expected surviving codex-2 catalog reasoning_levels=low,medium, got %q", got)
	}
	ultraAfter, _, _ := rankCandidatesForModelWithEffort(reg, st, snaps, pol, "", "systems-dev", "gpt-6.2-sol", "ultra", nil, map[string]int{})
	if len(ultraAfter) != 0 {
		t.Fatalf("expected 0 candidates for disabled effort ultra after codex-1 exhaustion, got %+v", ultraAfter)
	}

	// 4. Space override can re-enable ultra and disable low on codex-2!
	spKey := canonicalPath("/tmp/test-space-effort-override")
	reg.Spaces[spKey] = SpacePolicy{
		Label:              "eff-space",
		UseDefaultProfiles: true,
		UseDefaultAccounts: true,
		AccountModelOverrides: map[string]AccountModelPolicy{
			"codex-2": {
				EnabledEfforts:  map[string][]string{"gpt-6.2-sol": {"ultra"}},
				DisabledEfforts: map[string][]string{"gpt-6.2-sol": {"low"}},
			},
		},
	}
	polSp := resolveSpacePolicy(reg, profiles, spKey)
	catSp := buildOrchestratorCatalog(reg, st, snaps, polSp, "", "", nil, map[string]int{})
	if got := strings.Join(catSp.ModelsByHarness["codex"][0].ReasoningLevels, ","); got != "medium,ultra" {
		t.Fatalf("expected Space override reasoning_levels=medium,ultra, got %q", got)
	}
}
