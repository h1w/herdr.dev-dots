//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func createTestWorkerProfile(t *testing.T, p Paths, harness, name string, allowBrowser bool) ProfileInfo {
	t.Helper()
	dir := p.ProfileDir(harness, name)
	meta := ProfileMeta{
		Harness:      harness,
		Name:         name,
		Enabled:      true,
		AllowBrowser: allowBrowser,
	}
	if err := saveProfileMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	info, err := loadProfileInfo(p, harness, name)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestProfileAllowBrowserDefaultsAndUpdates(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	dir := p.ProfileDir("codex", "dev")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := loadProfileInfo(p, "codex", "dev")
	if err != nil {
		t.Fatal(err)
	}
	if info.AllowBrowser {
		t.Fatal("expected AllowBrowser default to be false")
	}
	infoJSON, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(infoJSON), `"allow_browser":false`) {
		t.Fatalf("expected allow_browser:false in ProfileInfo JSON, got %s", infoJSON)
	}
	metaJSON, err := json.Marshal(ProfileMeta{Harness: "codex", Name: "dev", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(metaJSON), "allow_browser") {
		t.Fatalf("expected allow_browser omitted in ProfileMeta JSON when false, got %s", metaJSON)
	}

	reg := Registry{}
	updated, _, err := updateProfile(p, &reg, "codex", "dev", ProfileUpdateOpts{
		AllowBrowserSet: true,
		AllowBrowser:    true,
	})
	if err != nil || !updated.AllowBrowser {
		t.Fatalf("expected AllowBrowser=true, got %+v err=%v", updated, err)
	}

	// Unrelated update must preserve AllowBrowser.
	updated, _, err = updateProfile(p, &reg, "codex", "dev", ProfileUpdateOpts{
		SystemPromptSet: true,
		SystemPrompt:    "hello",
	})
	if err != nil || !updated.AllowBrowser {
		t.Fatalf("expected AllowBrowser preserved as true, got %+v err=%v", updated, err)
	}

	updated, _, err = updateProfile(p, &reg, "codex", "dev", ProfileUpdateOpts{
		AllowBrowserSet: true,
		AllowBrowser:    false,
	})
	if err != nil || updated.AllowBrowser {
		t.Fatalf("expected AllowBrowser=false, got %+v err=%v", updated, err)
	}
}

func TestPrepareBrowserPluginForSessionIsolatesProfiles(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "bp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })

	orch, err := prepareBrowserPlugin(home, "s1")
	if err != nil {
		t.Fatal(err)
	}
	orchSess, err := prepareBrowserPluginForSession(home, SessionMeta{
		SpaceID:      "s1",
		Orchestrator: true,
		Profile:      "orchestrator/codex",
	})
	if err != nil {
		t.Fatal(err)
	}
	if orchSess.dir != orch.dir {
		t.Fatalf("orchestrator session dir %q != space dir %q", orchSess.dir, orch.dir)
	}

	dev, err := prepareBrowserPluginForSession(home, SessionMeta{
		SpaceID: "s1",
		Profile: "codex/developer",
	})
	if err != nil {
		t.Fatal(err)
	}
	rev, err := prepareBrowserPluginForSession(home, SessionMeta{
		SpaceID: "s1",
		Profile: "codex/reviewer",
	})
	if err != nil {
		t.Fatal(err)
	}
	devS2, err := prepareBrowserPluginForSession(home, SessionMeta{
		SpaceID: "s2",
		Profile: "codex/developer",
	})
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]string{
		"orch":   orch.dir,
		"dev-s1": dev.dir,
		"rev-s1": rev.dir,
		"dev-s2": devS2.dir,
	}
	for k1, d1 := range seen {
		if len(filepath.Base(d1)) != 16 {
			t.Fatalf("%s dir basename not 16 hex chars: %q", k1, d1)
		}
		for k2, d2 := range seen {
			if k1 != k2 && d1 == d2 {
				t.Fatalf("expected distinct dirs for %s and %s, both %q", k1, k2, d1)
			}
		}
	}
}

func TestBrowserSessionEligibleWorkerLiveToggle(t *testing.T) {
	p, orchMeta, _, _ := browserFixture(t)
	createTestWorkerProfile(t, p, "codex", "developer", false)

	worker := SessionMeta{
		RunID:       "run-worker-1",
		TerminalID:  "t5",
		SpaceKey:    "/dev/project",
		SpaceID:     "s1",
		StartedAt:   time.Unix(1700000000, 0).UTC().Format(time.RFC3339),
		Harness:     "codex",
		Profile:     "codex/developer",
		AccountID:   "test",
		NetworkMode: NetModeHost,
	}
	if err := saveSessionMeta(p.SessionDir(worker.RunID), worker); err != nil {
		t.Fatal(err)
	}
	lock, err := writeLease(p, LeaseEntry{
		RunID:     worker.RunID,
		Profile:   worker.Profile,
		Harness:   worker.Harness,
		AccountID: worker.AccountID,
		SpaceKey:  worker.SpaceKey,
		StartedAt: worker.StartedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	ref := sidebarTerminal{ID: "t5", SpaceID: "s1", CreatedMS: 1700000000123}
	if browserSessionEligible(p, worker, "s1") {
		t.Fatal("worker with allow_browser=false must not be eligible")
	}

	reg := Registry{}
	// Flip allow_browser=true live.
	if _, _, err := updateProfile(p, &reg, "codex", "developer", ProfileUpdateOpts{
		AllowBrowserSet: true,
		AllowBrowser:    true,
	}); err != nil {
		t.Fatal(err)
	}
	if !browserSessionEligible(p, worker, "s1") {
		t.Fatal("worker with allow_browser=true on host net must be eligible")
	}
	workerIso := worker
	workerIso.NetworkMode = NetModeIsolated
	if !browserSessionEligible(p, workerIso, "s1") {
		t.Fatal("worker with allow_browser=true on isolated net must be eligible")
	}
	workerOffline := worker
	workerOffline.NetworkMode = NetModeOffline
	if browserSessionEligible(p, workerOffline, "s1") {
		t.Fatal("worker on offline net must not be eligible")
	}
	// Sidebar reflects worker eligibility live (using a newer StartedAt than orchMeta so it wins correlation).
	worker.StartedAt = time.Unix(1700000010, 0).UTC().Format(time.RFC3339)
	if err := saveSessionMeta(p.SessionDir(worker.RunID), worker); err != nil {
		t.Fatal(err)
	}
	if !collectSidebarSessions(p, []sidebarTerminal{ref})["t5"].Browser {
		t.Fatal("expected sidebar Browser=true for opted-in worker")
	}

	// Flip allow_browser=false live -> immediately ineligible.
	if _, _, err := updateProfile(p, &reg, "codex", "developer", ProfileUpdateOpts{
		AllowBrowserSet: true,
		AllowBrowser:    false,
	}); err != nil {
		t.Fatal(err)
	}
	if browserSessionEligible(p, worker, "s1") {
		t.Fatal("worker became ineligible after flipping allow_browser=false")
	}

	// Mismatched harness/profile must be rejected.
	mismatch := worker
	mismatch.Profile = "claude/developer"
	createTestWorkerProfile(t, p, "claude", "developer", true)
	if browserSessionEligible(p, mismatch, "s1") {
		t.Fatal("worker with mismatched harness/profile must not be eligible")
	}

	// Orchestrator rules unchanged.
	if !browserSessionEligible(p, orchMeta, "s1") {
		t.Fatal("orchestrator on host net should stay eligible")
	}
	orchIso := orchMeta
	orchIso.NetworkMode = NetModeIsolated
	if browserSessionEligible(p, orchIso, "s1") {
		t.Fatal("orchestrator on isolated net must remain ineligible")
	}
}

func TestCloseProfileWorkerBrowsersClosesActiveSession(t *testing.T) {
	p, _, _, _ := browserFixture(t)
	home := os.Getenv("HOME")
	logPath := filepath.Join(home, "events.log")
	bin := filepath.Join(home, ".local", "bin")
	paths := browserPaths(home)
	if err := os.WriteFile(filepath.Join(bin, "herdr-app"), []byte(`#!/bin/sh
echo "app $*" >>"`+logPath+`"
if [ "$1" = ls ]; then
  echo '{"spaces":[{"id":"s1","tabs":[{"terminals":[{"terminal":"t5","pane":"p1"},{"terminal":"t6","pane":"p2"}]}]}]}'
fi
exit 0
`), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.exe, []byte(`#!/bin/sh
echo "plugin $*" >>"`+logPath+`"
exit 0
`), 0o700); err != nil {
		t.Fatal(err)
	}

	target := SessionMeta{
		RunID:       "run-dev-1",
		TerminalID:  "t5",
		SpaceID:     "s1",
		Harness:     "codex",
		Profile:     "codex/dev",
		NetworkMode: NetModeHost,
	}
	other := SessionMeta{
		RunID:       "run-other-1",
		TerminalID:  "t9",
		SpaceID:     "s1",
		Harness:     "codex",
		Profile:     "codex/other",
		NetworkMode: NetModeHost,
	}
	for _, m := range []SessionMeta{target, other} {
		if err := saveSessionMeta(p.SessionDir(m.RunID), m); err != nil {
			t.Fatal(err)
		}
	}

	bTarget, err := prepareBrowserPluginForSession(home, target)
	if err != nil {
		t.Fatal(err)
	}
	vf, err := os.Create(bTarget.viewPath(target.RunID))
	if err != nil {
		t.Fatal(err)
	}
	defer vf.Close()
	if _, err := vf.WriteString("t6"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(vf.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(bTarget.dir, "cdp.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	bOther, err := prepareBrowserPluginForSession(home, other)
	if err != nil {
		t.Fatal(err)
	}
	lOther, err := net.Listen("unix", filepath.Join(bOther.dir, "cdp.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lOther.Close()

	// Session with no browser state dir must NOT have one created on disk.
	unused := SessionMeta{
		RunID:       "run-dev-unused",
		TerminalID:  "t11",
		SpaceID:     "s2",
		Harness:     "codex",
		Profile:     "codex/dev",
		NetworkMode: NetModeHost,
	}
	if err := saveSessionMeta(p.SessionDir(unused.RunID), unused); err != nil {
		t.Fatal(err)
	}
	unusedDir, ok := browserStateDirForSession(home, unused)
	if !ok {
		t.Fatal("expected state dir path for unused session")
	}

	closeProfileWorkerBrowsers(p, "codex/dev")

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	if !strings.Contains(log, "app do pane.close --pane p2") {
		t.Fatalf("expected pane.close for view pane p2, got:\n%s", log)
	}
	if !strings.Contains(log, "plugin --owner t5 close") {
		t.Fatalf("expected plugin close for owner t5, got:\n%s", log)
	}
	if strings.Contains(log, "--owner t9") {
		t.Fatalf("should not close unrelated profile browser, got:\n%s", log)
	}
	if _, err := os.Lstat(unusedDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unused session state dir should not have been created: %s (err=%v)", unusedDir, err)
	}
}

func TestWorkerBrowserBridgeRoundTripAndHeadless(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	p, _, _, _ := browserFixture(t)
	home := os.Getenv("HOME")
	createTestWorkerProfile(t, p, "codex", "researcher", false)

	worker := SessionMeta{
		RunID:       "run-bg-worker",
		TerminalID:  "", // headless --bg worker
		SpaceKey:    "/dev/project",
		SpaceID:     "s1",
		StartedAt:   time.Unix(1700000000, 0).UTC().Format(time.RFC3339),
		Harness:     "codex",
		Profile:     "codex/researcher",
		AccountID:   "test",
		NetworkMode: NetModeHost,
	}
	if err := saveSessionMeta(p.SessionDir(worker.RunID), worker); err != nil {
		t.Fatal(err)
	}
	lock, err := writeLease(p, LeaseEntry{
		RunID:     worker.RunID,
		Profile:   worker.Profile,
		Harness:   worker.Harness,
		AccountID: worker.AccountID,
		SpaceKey:  worker.SpaceKey,
		StartedAt: worker.StartedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := mountArtifacts(p, worker, &SandboxLayout{}); err != nil {
		t.Fatal(err)
	}

	paths := browserPaths(home)
	stdinLog := filepath.Join(home, "stdin.log")
	if err := os.WriteFile(paths.exe, []byte(`#!/bin/sh
printf '%s\n' "$@"
if [ "$3" = screenshot ]; then
  for dest in "$@"; do :; done
  printf image > "$dest"
fi
if [ "$3" = type ] && [ "$4" = --stdin ]; then
  cat >"`+stdinLog+`"
fi
`), 0o700); err != nil {
		t.Fatal(err)
	}

	bridge, err := startWorkerBrowserBridge(home, p, worker)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	runClient := func(stdin string, args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(filepath.Join(bridge.binDir, workerBrowserClientName), args...)
		cmd.Env = append(os.Environ(), "HERDR_POOL_BROWSER_SOCKET="+bridge.sockPath)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var out, errBuf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errBuf
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatal(err)
			}
		}
		return out.String(), errBuf.String(), code
	}

	// Help always works.
	if out, _, code := runClient("", "help"); code != 0 || !strings.Contains(out, "herdr-pool browser") {
		t.Fatalf("help failed: code=%d out=%q", code, out)
	}
	// Disabled initially.
	if _, errOut, code := runClient("", "status"); code == 0 || !strings.Contains(errOut, errNoBrowserAccess.Error()) {
		t.Fatalf("expected denied when allow_browser=false: code=%d err=%q", code, errOut)
	}

	// Flip allow_browser=true live without restarting bridge.
	reg := Registry{}
	if _, _, err := updateProfile(p, &reg, "codex", "researcher", ProfileUpdateOpts{
		AllowBrowserSet: true,
		AllowBrowser:    true,
	}); err != nil {
		t.Fatal(err)
	}

	if out, errOut, code := runClient("", "status"); code != 0 || !strings.Contains(out, "Background worker browser") {
		t.Fatalf("status failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if _, errOut, code := runClient("", "show"); code == 0 || !strings.Contains(errOut, "background worker has no desktop tab") {
		t.Fatalf("show should fail for bg worker: code=%d err=%q", code, errOut)
	}
	if out, errOut, code := runClient("", "open", "https://example.org/"); code != 0 || !strings.Contains(out, "--owner\n"+worker.RunID+"\nopen\nhttps://example.org/") {
		t.Fatalf("open failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if _, errOut, code := runClient("s3cr3t-pw", "type", "#pw", "--stdin"); code != 0 {
		t.Fatalf("type --stdin failed: code=%d err=%q", code, errOut)
	}
	if got, err := os.ReadFile(stdinLog); err != nil || string(got) != "s3cr3t-pw" {
		t.Fatalf("stdin mismatch: %q err=%v", got, err)
	}
	if out, errOut, code := runClient("", "screenshot"); code != 0 || !strings.HasPrefix(out, "/mnt/data/browser-") || !strings.HasSuffix(strings.TrimSpace(out), "/page.png") {
		t.Fatalf("screenshot failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Flip allow_browser=false live -> immediately rejected again.
	if _, _, err := updateProfile(p, &reg, "codex", "researcher", ProfileUpdateOpts{
		AllowBrowserSet: true,
		AllowBrowser:    false,
	}); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code := runClient("", "snapshot"); code == 0 || !strings.Contains(errOut, errNoBrowserAccess.Error()) {
		t.Fatalf("expected denied after disabling allow_browser: code=%d err=%q", code, errOut)
	}
}

func TestWorkerBrowserBridgeVisibleTabWorker(t *testing.T) {
	p, _, q, _ := browserFixture(t)
	home := os.Getenv("HOME")
	createTestWorkerProfile(t, p, "codex", "dev", true)

	worker := SessionMeta{
		RunID:       "run-worker-vis",
		TerminalID:  "t5",
		SpaceKey:    "/dev/project",
		SpaceID:     "s1",
		StartedAt:   time.Unix(1700000000, 0).UTC().Format(time.RFC3339),
		Harness:     "codex",
		Profile:     "codex/dev",
		AccountID:   "test",
		NetworkMode: NetModeHost,
	}
	if err := saveSessionMeta(p.SessionDir(worker.RunID), worker); err != nil {
		t.Fatal(err)
	}
	lock, err := writeLease(p, LeaseEntry{
		RunID:     worker.RunID,
		Profile:   worker.Profile,
		Harness:   worker.Harness,
		AccountID: worker.AccountID,
		SpaceKey:  worker.SpaceKey,
		StartedAt: worker.StartedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	q.RunID = worker.RunID
	b, err := prepareBrowserPluginForSession(home, worker)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(b.viewPath(worker.RunID))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("t6"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(b.dir, "cdp.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.WriteFile(filepath.Join(b.dir, "state.json"), []byte(`{"tabs":{"t5":"abc"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	q.Args = []string{"status"}
	got, err := handleBrowserRequest(p, q, time.Second)
	if err != nil || string(got) != "Browser pane open." {
		t.Fatalf("visible worker status got %q err=%v", got, err)
	}
	q.Args = []string{"open", "https://example.org/"}
	got, err = handleBrowserRequest(p, q, time.Second)
	if err != nil || string(got) != "--owner\nt5\nopen\nhttps://example.org/" {
		t.Fatalf("visible worker open got %q err=%v", got, err)
	}
}

func TestWorkerBrowserSandboxBwrap(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap unavailable")
	}
	p, _ := testOrchestratorPaths(t)
	home := t.TempDir()
	ws := WorkspaceResolution{SpaceKey: home, Cwd: home}
	poolExe := filepath.Join(home, ".local", "bin", "herdr-pool")
	if err := os.MkdirAll(filepath.Dir(poolExe), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(poolExe, []byte("secret"), 0o700); err != nil {
		t.Fatal(err)
	}
	sentinels := []string{
		filepath.Join(p.SessionsDir, "sentinel"),
		filepath.Join(p.LeasesDir, "sentinel"),
		filepath.Join(browserPaths(home).state, "sentinel"),
		filepath.Join(home, ".config", "herdr-app", "herdr-app.sock"),
	}
	for _, s := range sentinels {
		if err := os.MkdirAll(filepath.Dir(s), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s, []byte("sentinel"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bridge, err := startWorkerBrowserBridge(home, p, SessionMeta{
		RunID:   "run-bwrap-test",
		SpaceID: "s1",
		Profile: "codex/dev",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	layout := &SandboxLayout{
		Mounts: bridge.sandboxMounts(),
	}
	envVars := append([]string{"HOME=" + home, "PATH=/usr/local/bin:/usr/bin:/bin"}, bridge.sandboxEnv("/usr/local/bin:/usr/bin:/bin")...)
	args := buildBwrapArgs(home, p, ws, NetModeHost, layout, nil, nil, envVars, []string{"/bin/sh", "-ec", `
test "$(command -v herdr-pool-browser)" = "/run/herdr-pool-browser/bin/herdr-pool-browser"
test "$HERDR_POOL_BROWSER_SOCKET" = "/run/herdr-pool-browser/b.sock"
test -S "$HERDR_POOL_BROWSER_SOCKET"
test ! -x "$HOME/.local/bin/herdr-pool"
test -z "$HC_SOCKET$HC_TERMINAL_SOCKET$HERDR_POOL_ORCHESTRATOR"
test ! -e "` + sentinels[0] + `"
test ! -e "` + sentinels[1] + `"
test ! -e "` + sentinels[2] + `"
test ! -e "` + sentinels[3] + `"`})
	// Filter /etc/ld.so.cache if deleted/unavailable in a nested test sandbox (mirrors TestCodexResolvedBinaryRunsInsideBwrap).
	filtered := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--ro-bind-try" && i+2 < len(args) && args[i+1] == "/etc/ld.so.cache" {
			i += 2
			continue
		}
		filtered = append(filtered, args[i])
	}
	data, err := exec.Command("bwrap", filtered...).CombinedOutput()
	if err != nil && (strings.Contains(string(data), "Operation not permitted") || strings.Contains(string(data), "No permissions to create")) {
		t.Skipf("bwrap unavailable: %s", data)
	}
	if err != nil {
		t.Fatalf("bwrap check failed: %v\n%s", err, data)
	}
}

func TestAppendWorkerBrowserPromptHint(t *testing.T) {
	got := appendWorkerBrowserPromptHint("")
	if !strings.Contains(got, "herdr-pool-browser") {
		t.Fatalf("expected hint in empty prompt, got %q", got)
	}
	custom := appendWorkerBrowserPromptHint("Custom instructions.")
	if !strings.HasPrefix(custom, "Custom instructions.\n\n") || !strings.Contains(custom, "herdr-pool-browser") {
		t.Fatalf("unexpected custom prompt: %q", custom)
	}
	if again := appendWorkerBrowserPromptHint(custom); again != custom {
		t.Fatalf("hint not idempotent: %q", again)
	}
}

func TestWorkerBrowserBridgeCloseCleansUpAfterHandlerFailure(t *testing.T) {
	p, _, _, _ := browserFixture(t)
	home := os.Getenv("HOME")
	logPath := filepath.Join(home, "cleanup.log")
	paths := browserPaths(home)
	if err := os.WriteFile(paths.exe, []byte("#!/bin/sh\necho \"plugin $*\" >>\""+logPath+"\"\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	worker := SessionMeta{
		RunID:       "run-fail-cleanup",
		TerminalID:  "t5",
		SpaceID:     "s1",
		Harness:     "codex",
		Profile:     "codex/dev",
		NetworkMode: NetModeHost,
	}
	b, err := prepareBrowserPluginForSession(home, worker)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(b.dir, "cdp.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	bridge, err := startWorkerBrowserBridgeWithHandler(home, p, worker, func(Paths, browserRequest, time.Duration) ([]byte, error) {
		return nil, errors.New("simulated open timeout")
	})
	if err != nil {
		t.Fatal(err)
	}
	tempDir := bridge.tempDir

	conn, err := net.Dial("unix", bridge.sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte(`{"args":["open","https://example.org/"]}` + "\n")); err != nil {
		t.Fatal(err)
	}
	_ = conn.(*net.UnixConn).CloseWrite()
	raw, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "simulated open timeout") {
		t.Fatalf("unexpected response: %s", raw)
	}

	bridge.Close()
	if _, err := os.Stat(tempDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected tempDir removed after Close, err=%v", err)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "plugin --owner t5 close") {
		t.Fatalf("expected cleanup close even after failed handler, got:\n%s", logged)
	}
}

func TestWorkerBrowserBridgeAbuseAndConcurrencyLimits(t *testing.T) {
	p, _, _, _ := browserFixture(t)
	home := os.Getenv("HOME")
	createTestWorkerProfile(t, p, "codex", "researcher", true)
	worker := SessionMeta{
		RunID:       "run-bg-abuse",
		TerminalID:  "",
		SpaceKey:    "/dev/project",
		SpaceID:     "s1",
		StartedAt:   time.Unix(1700000000, 0).UTC().Format(time.RFC3339),
		Harness:     "codex",
		Profile:     "codex/researcher",
		AccountID:   "test",
		NetworkMode: NetModeHost,
	}
	if err := saveSessionMeta(p.SessionDir(worker.RunID), worker); err != nil {
		t.Fatal(err)
	}
	lock, err := writeLease(p, LeaseEntry{
		RunID:     worker.RunID,
		Profile:   worker.Profile,
		Harness:   worker.Harness,
		AccountID: worker.AccountID,
		SpaceKey:  worker.SpaceKey,
		StartedAt: worker.StartedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	bridge, err := startWorkerBrowserBridge(home, p, worker)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	sendRaw := func(payload []byte) workerBrowserWireResponse {
		t.Helper()
		conn, err := net.Dial("unix", bridge.sockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = conn.Write(payload)
		_ = conn.(*net.UnixConn).CloseWrite()
		raw, err := io.ReadAll(conn)
		if err != nil {
			t.Fatal(err)
		}
		var resp workerBrowserWireResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("bad JSON response %q: %v", raw, err)
		}
		return resp
	}

	// Oversized payload >= 64 KiB.
	if resp := sendRaw(bytes.Repeat([]byte("a"), workerBrowserMaxRequestBytes)); resp.OK || resp.ExitCode == 0 || !strings.Contains(resp.Stderr, "too large") {
		t.Fatalf("expected oversized rejection, got %+v", resp)
	}
	// Invalid JSON.
	if resp := sendRaw([]byte("{not-json")); resp.OK || resp.ExitCode == 0 || !strings.Contains(resp.Stderr, "invalid browser request") {
		t.Fatalf("expected invalid JSON rejection, got %+v", resp)
	}
	// type --stdin > 16 KiB.
	bigInput := strings.Repeat("x", browserTypeStdinLimit+1)
	bigPayload, _ := json.Marshal(workerBrowserWireRequest{Args: []string{"type", "#pw", "--stdin"}, Input: &bigInput})
	if resp := sendRaw(bigPayload); resp.OK || resp.ExitCode == 0 {
		t.Fatalf("expected >16 KiB type --stdin rejection, got %+v", resp)
	}
	// type --stdin invalid UTF-8 (via raw JSON escaping not possible, test \xff byte inside JSON).
	badUTF8Payload := append([]byte(`{"args":["type","#pw","--stdin"],"input":"`), 0xff, '"', '}')
	if resp := sendRaw(badUTF8Payload); resp.OK || resp.ExitCode == 0 {
		t.Fatalf("expected invalid UTF-8 rejection, got %+v", resp)
	}

	// Concurrency flood rejection.
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	floodBridge, err := startWorkerBrowserBridgeWithHandler(home, p, worker, func(Paths, browserRequest, time.Duration) ([]byte, error) {
		started <- struct{}{}
		<-release
		return []byte("ok"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer floodBridge.Close()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := net.Dial("unix", floodBridge.sockPath)
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = conn.Write([]byte(`{"args":["status"]}`))
			_ = conn.(*net.UnixConn).CloseWrite()
			_, _ = io.ReadAll(conn)
		}()
	}
	for i := 0; i < 4; i++ {
		<-started
	}
	conn, err := net.Dial("unix", floodBridge.sockPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte(`{"args":["status"]}`))
	_ = conn.(*net.UnixConn).CloseWrite()
	raw, err := io.ReadAll(conn)
	_ = conn.Close()
	close(release)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	var resp workerBrowserWireResponse
	if err := json.Unmarshal(raw, &resp); err != nil || resp.OK || !strings.Contains(resp.Stderr, "too many concurrent browser requests") {
		t.Fatalf("expected concurrency rejection, got %q err=%v", raw, err)
	}
}

func TestEnsureWorkerPanePropagatesDesktopError(t *testing.T) {
	p, _, _, _ := browserFixture(t)
	home := os.Getenv("HOME")
	bin := filepath.Join(home, ".local", "bin")
	if err := os.WriteFile(filepath.Join(bin, "herdr-app"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	createTestWorkerProfile(t, p, "codex", "dev", true)
	worker := SessionMeta{
		RunID:       "run-worker-lserr",
		TerminalID:  "t5",
		SpaceKey:    "/dev/project",
		SpaceID:     "s1",
		StartedAt:   time.Unix(1700000000, 0).UTC().Format(time.RFC3339),
		Harness:     "codex",
		Profile:     "codex/dev",
		AccountID:   "test",
		NetworkMode: NetModeHost,
	}
	b, err := prepareBrowserPluginForSession(home, worker)
	if err != nil {
		t.Fatal(err)
	}
	_, _, headless, err := b.ensureWorkerPane(context.Background(), home, worker, "open")
	if err == nil {
		t.Fatal("expected herdr-app ls error to propagate")
	}
	if headless {
		t.Fatal("must not silently downgrade to headless when herdr-app ls fails")
	}
}

func TestHandleBrowserRequestTOCTOUClosesOpenedPane(t *testing.T) {
	p, _, q, _ := browserFixture(t)
	home := os.Getenv("HOME")
	bin := filepath.Join(home, ".local", "bin")
	logPath := filepath.Join(home, "toctou.log")
	createTestWorkerProfile(t, p, "codex", "dev", true)
	worker := SessionMeta{
		RunID:       "run-worker-toctou",
		TerminalID:  "t5",
		SpaceKey:    "/dev/project",
		SpaceID:     "s1",
		StartedAt:   time.Unix(1700000000, 0).UTC().Format(time.RFC3339),
		Harness:     "codex",
		Profile:     "codex/dev",
		AccountID:   "test",
		NetworkMode: NetModeHost,
	}
	if err := saveSessionMeta(p.SessionDir(worker.RunID), worker); err != nil {
		t.Fatal(err)
	}
	lock, err := writeLease(p, LeaseEntry{
		RunID:     worker.RunID,
		Profile:   worker.Profile,
		Harness:   worker.Harness,
		AccountID: worker.AccountID,
		SpaceKey:  worker.SpaceKey,
		StartedAt: worker.StartedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	b, err := prepareBrowserPluginForSession(home, worker)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(b.dir, "cdp.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.WriteFile(filepath.Join(b.dir, "state.json"), []byte(`{"tabs":{"t5":"abc"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	paths := browserPaths(home)
	if err := os.WriteFile(paths.exe, []byte("#!/bin/sh\necho \"plugin $*\" >>\""+logPath+"\"\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Simulate allow_browser being revoked right as pane.split runs.
	profilePath := filepath.Join(p.ProfileDir("codex", "dev"), "profile.json")
	if err := os.WriteFile(filepath.Join(bin, "herdr-app"), []byte(`#!/bin/sh
echo "app $*" >>"`+logPath+`"
if [ "$1" = ls ]; then
  echo '{"spaces":[{"id":"s1","tabs":[{"terminals":[{"terminal":"t5","pane":"p1"}]}]}]}'
  exit 0
fi
if [ "$1" = do ] && [ "$2" = pane.split ]; then
  printf '{"harness":"codex","name":"dev","enabled":true,"allow_browser":false}\n' >"`+profilePath+`"
  echo '{"terminal":"t6"}'
  exit 0
fi
exit 0
`), 0o700); err != nil {
		t.Fatal(err)
	}
	// Create the view lock file so ensurePane sees view t6 as active right after split.
	vf, err := os.Create(b.viewPath(worker.RunID))
	if err != nil {
		t.Fatal(err)
	}
	defer vf.Close()
	if _, err := vf.WriteString("t6"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(vf.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	// Clear view path first? Actually ensurePane only opens if activeView == "".
	// Use a small helper inside pane.split? Better: revoke during wait via background goroutine.
	_ = vf.Close()
	_ = os.Remove(b.viewPath(worker.RunID))
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(logPath); err == nil && strings.Contains(string(raw), "pane.split") {
				f, err := os.Create(b.viewPath(worker.RunID))
				if err == nil {
					_, _ = f.WriteString("t6")
					_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
					t.Cleanup(func() { _ = f.Close() })
				}
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
	}()

	q.RunID = worker.RunID
	q.Args = []string{"open", "https://example.org/"}
	_, err = handleBrowserRequest(p, q, 3*time.Second)
	if !errors.Is(err, errNoBrowserAccess) {
		t.Fatalf("expected errNoBrowserAccess on TOCTOU revoke, got %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "plugin --owner t5 close") {
		t.Fatalf("expected opened browser closed on TOCTOU revoke, got:\n%s", raw)
	}
}

func TestWorkerBrowserBridgeCloseWaitsAndCancelsInFlight(t *testing.T) {
	p, _, _, _ := browserFixture(t)
	home := os.Getenv("HOME")
	worker := SessionMeta{
		RunID:       "run-wait-close",
		TerminalID:  "t5",
		SpaceID:     "s1",
		Harness:     "codex",
		Profile:     "codex/dev",
		NetworkMode: NetModeHost,
	}
	entered := make(chan struct{})
	ctxCanceled := make(chan struct{})
	handlerDone := make(chan struct{})
	bridge, err := startWorkerBrowserBridgeWithContextHandler(home, p, worker, func(ctx context.Context, _ Paths, _ browserRequest) ([]byte, error) {
		close(entered)
		<-ctx.Done()
		close(ctxCanceled)
		time.Sleep(30 * time.Millisecond)
		close(handlerDone)
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	tempDir := bridge.tempDir
	conn, err := net.Dial("unix", bridge.sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(`{"args":["status"]}`))
	_ = conn.(*net.UnixConn).CloseWrite()

	<-entered
	bridge.Close()

	select {
	case <-ctxCanceled:
	default:
		t.Fatal("expected Close() to cancel in-flight handler context")
	}
	select {
	case <-handlerDone:
	default:
		t.Fatal("expected Close() to wait for in-flight serveConn handler to finish")
	}
	if _, err := os.Stat(tempDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected tempDir removed after Close, err=%v", err)
	}
}
