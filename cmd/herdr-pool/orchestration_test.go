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
	if m, _ := readZcodeProfileModel(zProf); m != "zai/GLM-5.3" {
		t.Fatalf("expected default zcode model zai/GLM-5.3, got %q", m)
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
