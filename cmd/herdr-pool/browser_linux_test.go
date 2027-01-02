package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func browserFixture(t *testing.T) (Paths, SessionMeta, browserRequest, *os.File) {
	t.Helper()
	p, _ := testOrchestratorPaths(t)
	home, err := os.MkdirTemp("/tmp", "hb-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("HOME", home)
	bin := filepath.Join(home, ".local", "bin")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	paths := browserPaths(home)
	for path, body := range map[string]string{
		paths.chrome: "exit 0",
		paths.exe: `printf '%s\n' "$@"
if [ "$3" = screenshot ];then for dest in "$@"; do :; done; printf image > "$dest"; fi`,
		filepath.Join(bin, "hc"): `case "$1 $2 $3" in
  "get --json t5") echo '{"address":"t5","state":"live","created_ms":1700000000123,"cols":85,"rows":41}' ;;
  "get --json t6") echo '{"address":"t6","state":"live","created_ms":1700000001123,"argv":["herdr-pool","browser","--view","run-test"]}' ;;
  "connect  ") cat "$HOME/attach-fixture"; cat >"$HOME/draft-transfer" ;;
  *) exit 1 ;;
esac`,
		filepath.Join(bin, "herdr-app"): `if [ "$*" = "do terminal.send_key --terminal t5 --keys ctrl-v" ]; then
  echo ctrl-v >>"$HOME/pressed"
  exit 0
fi
[ "$1" = ls ] || exit 2
echo '{"spaces":[{"id":"s1","tabs":[{"terminals":[{"terminal":"t5","pane":"p1"},{"terminal":"t6","pane":"p2"}]}]}]}'`,
		filepath.Join(bin, "wl-copy"): `[ "$*" = "--type image/png" ] || exit 1
cat >"$HOME/clipboard.png"`,
		filepath.Join(bin, "wl-paste"): `[ "$*" = "--no-newline --type image/png" ] || exit 1
if [ "$REPLACED" = yes ]; then echo stale; else cat "$HOME/clipboard.png"; fi`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	m := SessionMeta{RunID: "run-test", TerminalID: "t5", SpaceKey: "/dev/project", SpaceID: "s1",
		StartedAt: time.Unix(1700000000, 0).UTC().Format(time.RFC3339), Orchestrator: true,
		Harness: "codex", Profile: "orchestrator/codex", AccountID: "test", NetworkMode: NetModeHost}
	if err := saveSessionMeta(p.SessionDir(m.RunID), m); err != nil {
		t.Fatal(err)
	}
	f, err := writeLease(p, LeaseEntry{RunID: m.RunID, Profile: m.Profile, Harness: m.Harness,
		AccountID: m.AccountID, SpaceKey: m.SpaceKey, StartedAt: m.StartedAt})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return p, m, browserRequest{ID: "t5", SpaceID: "s1", RunID: m.RunID, Args: []string{"status"}}, f
}

func TestBrowserRequiresLiveLocalOrchestrator(t *testing.T) {
	p, m, q, lock := browserFixture(t)
	ctx := context.Background()
	if got, err := q.session(ctx, p); err != nil || got.RunID != m.RunID {
		t.Fatalf("real run rejected %v %v", got, err)
	}
	click := q
	click.RunID = ""
	click.CreatedMS = 1700000000123
	if _, err := click.session(ctx, p); err != nil {
		t.Fatal(err)
	}
	ref := sidebarTerminal{ID: q.ID, SpaceID: q.SpaceID, CreatedMS: click.CreatedMS}
	enabled := func() bool { return collectSidebarSessions(p, []sidebarTerminal{ref})[q.ID].Browser }
	if !enabled() {
		t.Fatal("missing local orchestrator control")
	}
	for _, bad := range []browserRequest{
		{ID: q.ID, SpaceID: "other"}, {ID: "t4", SpaceID: q.SpaceID},
		{ID: q.ID, SpaceID: q.SpaceID, RunID: "missing"}, {ID: q.ID, SpaceID: q.SpaceID, CreatedMS: click.CreatedMS - 1},
		{ID: q.ID, SpaceID: q.SpaceID, RunID: "../run-test"}, {ID: "remote/t5", SpaceID: q.SpaceID},
	} {
		if _, err := bad.session(ctx, p); !errors.Is(err, errNoBrowserAccess) {
			t.Errorf("accepted wrong session %+v", bad)
		}
	}
	t.Setenv("HERDR_POOL_ORCHESTRATOR", "1")
	t.Setenv("HERDR_POOL_RUN_ID", m.RunID)
	t.Setenv("HC_TERMINAL_ID", m.TerminalID)
	t.Setenv("HERDR_POOL_SPACE_ID", m.SpaceID)
	for _, change := range []func(*SessionMeta){
		func(m *SessionMeta) { m.Orchestrator = false },
		func(m *SessionMeta) { m.EditProfile = true },
		func(m *SessionMeta) { m.Profile = "codex/developer" },
		func(m *SessionMeta) { m.EndedAt = "ended" },
		func(m *SessionMeta) { m.NetworkMode = NetModeOffline },
		func(m *SessionMeta) { m.NetworkMode = NetModeIsolated },
		func(m *SessionMeta) { m.AccountID = "wrong" },
		func(m *SessionMeta) { m.SpaceKey = "/other" },
		func(m *SessionMeta) { m.StartedAt = "2001-01-01T00:00:00Z" },
	} {
		bad := m
		change(&bad)
		if err := saveSessionMeta(p.SessionDir(m.RunID), bad); err != nil {
			t.Fatal(err)
		}
		if _, err := q.session(ctx, p); !errors.Is(err, errNoBrowserAccess) || enabled() {
			t.Fatalf("accepted ineligible session %+v", bad)
		}
		if !q.matches(p, bad) || !sessionLeaseActive(p, bad) {
			if !errors.Is(relayBrowserRequest(p, q.Args), errNoBrowserAccess) {
				t.Fatal("environment flag alone granted access")
			}
		}
	}
	if err := saveSessionMeta(p.SessionDir(m.RunID), m); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.session(ctx, p); !errors.Is(err, errNoBrowserAccess) || enabled() {
		t.Fatal("unlocked lease accepted")
	}
}

func TestBrowserCommandsCannotSelectOtherOwnersOrHostFiles(t *testing.T) {
	for _, args := range [][]string{nil, {"open", "javascript:x"}, {"open", "//example.org"}, {"open", "file:///etc/hosts"},
		{"open", "https://user:pass@example.org"}, {"open", "https://example.org\\@example.net"}, {"open", "http://test/\n"},
		{"open", "https://example.org", "--other"}, {"type", "1", "value", "--owner"}, {"snapshot", "--tab", "2"},
		{"open", "https://user:pass@example.org", "--new-tab"}, {"open", "--new-tab", "file:///etc/hosts"},
		{"tabs", "--owner"}, {"tabs", "1"}, {"tab"}, {"tab", "0"}, {"tab", "-1"}, {"tab", "1.5"}, {"tab", "--owner"},
		{"tab", "4294967296"}, {"tab", "1", "--owner", "t9"}, {"close-tab", "0"}, {"close-tab", "--all"}, {"close-tab", "1", "2"},
		{"screenshot", "/tmp/demo"}, {"click", "--owner", "t1"}, {"eval", "document.title"}, {"import-logins", "--all"},
		{"viewport", "custom"}, {"dialog", "accept", "x"}, {"--owner", "t1"}, {"wait", "\x00"}, {"close", "--all"}} {
		if _, err := browserAction(args); err == nil {
			t.Errorf("unexpected action %q", args)
		}
	}
	for _, test := range []struct{ in, out []string }{
		{[]string{"type", "1", "--owner", "--submit"}, []string{"type", "--submit", "--", "1", "--owner"}},
		{[]string{"find", "--tab"}, []string{"find", "--", "--tab"}},
		{[]string{"open", "https://example.org/?q=a+b&mark=%20#here"}, []string{"open", "https://example.org/?q=a+b&mark=%20#here"}},
		{[]string{"open", "https://example.org/", "--new-tab"}, []string{"open", "--pool-tabs", "--new-tab", "https://example.org/"}},
		{[]string{"open", "--new-tab", "http://localhost:3000/"}, []string{"open", "--pool-tabs", "--new-tab", "http://localhost:3000/"}},
		{[]string{"tabs"}, []string{"tabs", "--pool-tabs"}},
		{[]string{"tab", "2"}, []string{"tab", "--pool-tabs", "2"}},
		{[]string{"close-tab"}, []string{"close-tab", "--pool-tabs"}},
		{[]string{"close-tab", "3"}, []string{"close-tab", "--pool-tabs", "3"}},
	} {
		got, err := browserAction(test.in)
		if err != nil || !reflect.DeepEqual(got, test.out) {
			t.Errorf("%v => %v %v", test.in, got, err)
		}
	}
}

func TestBrowserPlacementIsLocalAndTabBound(t *testing.T) {
	m := SessionMeta{SpaceID: "a", TerminalID: "t1"}
	var desktop browserDesktop
	if err := json.Unmarshal([]byte(`{"spaces":[{"id":"a","machine":"remote","tabs":[{"terminals":[{"terminal":"t1","pane":"remote"}]}]},
 {"id":"a","machine":null,"tabs":[{"terminals":[{"terminal":"t1","pane":"p1"},{"terminal":"t2","pane":"p2"}]},{"terminals":[{"terminal":"t3","pane":"p3"}]}]}]}`), &desktop); err != nil {
		t.Fatal(err)
	}
	if pane, ok := desktop.placement(m, "t2"); pane != "p1" || !ok {
		t.Fatalf("incorrect pane %q", pane)
	}
	if _, ok := desktop.placement(m, "t3"); ok {
		t.Fatal("matched browser in another tab")
	}
	m.SpaceID = "missing"
	if pane, _ := desktop.placement(m, ""); pane != "" {
		t.Fatal("guessed a fallback terminal")
	}
}

func TestBrowserUsesVisiblePaneAndSandboxArtifacts(t *testing.T) {
	p, m, q, _ := browserFixture(t)
	request := func(args ...string) (string, error) {
		q.Args = args
		data, err := handleBrowserRequest(p, q, time.Second)
		return string(data), err
	}
	if _, err := request("snapshot"); err == nil {
		t.Fatal("read without an open pane")
	}
	b, err := prepareBrowserPlugin(os.Getenv("HOME"), m.SpaceID)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(b.viewPath(m.RunID))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("t6"); err != nil {
		t.Fatal(err)
	}
	if b.activeView(m.RunID) != "" {
		t.Fatal("stale view accepted")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(b.dir, "cdp.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.WriteFile(filepath.Join(b.dir, "state.json"), []byte(`{"tabs":{"t5":"abc"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := request("open", "https://example.org/"); err != nil || got != "--owner\nt5\nopen\nhttps://example.org/" {
		t.Fatalf("open got %q %v", got, err)
	}
	for _, action := range [][]string{{"tabs"}, {"tab", "2"}, {"close-tab", "1"}, {"open", "https://example.org/next", "--new-tab"}} {
		args, err := browserAction(action)
		if err != nil {
			t.Fatal(err)
		}
		want := "--owner\nt5\n" + strings.Join(args, "\n")
		if got, err := request(action...); err != nil || got != want {
			t.Fatalf("scoped tab operation %v got %q %v", action, got, err)
		}
	}
	if err := mountArtifacts(p, m, &SandboxLayout{}); err != nil {
		t.Fatal(err)
	}
	name, err := request("screenshot", "--full")
	if err != nil || !strings.HasPrefix(name, "/mnt/data/browser-") || !strings.HasSuffix(name, "/page.png") {
		t.Fatalf("shot %q %v", name, err)
	}
	if raw, err := os.ReadFile(filepath.Join(artifactDir(p, m), strings.TrimPrefix(name, artifactMount))); err != nil || string(raw) != "image" {
		t.Fatal("missing screenshot")
	}
	t.Run("toolbar", func(t *testing.T) {
		pane := browserPanelRequest{ID: "t6", CreatedMS: 1700000001123, SpaceID: m.SpaceID, Viewport: "iphone"}
		if err := pane.perform(p, "", ""); err != nil {
			t.Fatal(err)
		}
		if err := pane.perform(p, "t7", "[herdr-web-browser] text"); !errors.Is(err, errNoBrowserAccess) {
			t.Fatal("allowed sending to another agent")
		}
		for _, invalid := range []browserPanelRequest{
			{ID: "t6", CreatedMS: pane.CreatedMS - 1, SpaceID: pane.SpaceID, Viewport: "desktop"},
			{ID: "t6", CreatedMS: pane.CreatedMS, SpaceID: "other", Viewport: "iphone"},
			{ID: "t6", CreatedMS: pane.CreatedMS, SpaceID: pane.SpaceID, Viewport: "--tab"},
		} {
			if invalid.perform(p, "", "") == nil {
				t.Fatalf("invalid viewport request %+v", invalid)
			}
		}
		home := os.Getenv("HOME")
		t.Setenv("WAYLAND_DISPLAY", "test-desktop")
		t.Setenv("REPLACED", "")
		image := draftPNG(t, 12, 8)
		hostFile := writeDraftShot(t, b, "shot-001234567890123.png", image)
		body := "[herdr-web-browser] screenshot of https://example.org/ saved to " + hostFile + " (read the image file to view it)"
		if err := pane.perform(p, m.TerminalID, body); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(home, "clipboard.png"))
		if err != nil || !bytes.Equal(got, image) {
			t.Fatalf("wrong clipboard content, %v", err)
		}
		t.Setenv("REPLACED", "yes")
		if pane.perform(p, m.TerminalID, body) == nil {
			t.Fatal("attempted to paste replaced clipboard content")
		}
		// Ctrl+K adds a multiline bracketed paste. It must not use a
		// clipboard, submit with Enter or change the owner's dimensions.
		response := []byte("{\"id\":1,\"result\":{}}\n")
		response = append(response, frameFixture(0, attachFrameData, []byte(`{"id":2,"result":{"channel":9}}`))...)
		response = append(response, frameFixture(9, attachFrameClose, nil)...)
		if err := os.WriteFile(filepath.Join(home, "attach-fixture"), response, 0600); err != nil {
			t.Fatal(err)
		}
		text := "[herdr-web-browser] element from https://example.org/ " + browserUntrusted + "\n```\nselector: #a\nrole: button\ntext: Пример\n```"
		if err := pane.perform(p, m.TerminalID, text); err != nil {
			t.Fatal(err)
		}
		wire, err := os.ReadFile(filepath.Join(home, "draft-transfer"))
		if err != nil {
			t.Fatal(err)
		}
		c := &framedAttach{r: bufio.NewReader(bytes.NewReader(wire))}
		if hello, err := c.r.ReadString('\n'); err != nil || !strings.Contains(hello, `"framed":true`) {
			t.Fatal("missing hello")
		}
		ch, kind, attach, err := c.readFrame()
		if err != nil || ch != 0 || kind != attachFrameData || !bytes.Contains(attach, []byte(`"terminal":"t5"`)) ||
			!bytes.Contains(attach, []byte(`"cols":85`)) || !bytes.Contains(attach, []byte(`"rows":41`)) {
			t.Fatalf("bad attach %s", attach)
		}
		ch, kind, got, err = c.readFrame()
		if err != nil || ch != 9 || kind != attachFrameData || !bytes.Equal(got, bracketedPaste(text)) {
			t.Fatal("did not paste exactly the selected text")
		}
		if ch, kind, payload, err := c.readFrame(); err != nil || ch != 9 || kind != attachFrameClose || len(payload) != 0 || c.r.Buffered() != 0 {
			t.Fatal("unexpected keystroke or missing close")
		}
		if pressed, err := os.ReadFile(filepath.Join(home, "pressed")); err != nil || string(pressed) != "ctrl-v\n" {
			t.Fatal("expected only the camera's one Ctrl+V")
		}
	})
	m.ExternalDataMount = true
	if err := saveSessionMeta(p.SessionDir(m.RunID), m); err != nil {
		t.Fatal(err)
	}
	if _, err := request("screenshot"); err == nil {
		t.Fatal("wrote to external mount")
	}
}

func TestBrowserWorkerMounts(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	home := t.TempDir()
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv("HERDR_APP_HOME", filepath.Join(home, ".config", "herdr-app"))
	ws := WorkspaceResolution{SpaceKey: home, Cwd: home}
	paths := browserPaths(home)
	alias := filepath.Join(home, "alias")
	if err := os.MkdirAll(paths.state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(paths.state, alias); err != nil {
		t.Fatal(err)
	}
	for _, denied := range []string{paths.exe, filepath.Dir(paths.plugin), paths.chrome, filepath.Dir(paths.state), paths.state,
		alias, filepath.Join(paths.state, "a", "cdp.sock"), p.SessionsDir, p.LeasesDir,
		filepath.Join(home, ".config", "herdr-app"), filepath.Join(runtime, "herdr-core")} {
		if checkBrowserMounts(home, p, ws, false, []string{denied}, nil) == nil || checkBrowserMounts(home, p, ws, false, nil, []string{denied}) == nil {
			t.Fatalf("permitted %s", denied)
		}
	}
	if err := checkBrowserMounts(home, p, ws, false, []string{p.MCPDir}, []string{filepath.Join(home, ".cache", "ms-playwright")}); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap unavailable")
	}
	for _, path := range []string{filepath.Join(paths.state, "private"), paths.exe, paths.chrome, filepath.Join(home, ".local/bin/herdr-pool")} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("private"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	args := buildBwrapArgs(home, p, ws, NetModeHost, &SandboxLayout{}, nil, nil, []string{"HOME=" + home}, []string{"/bin/sh", "-ec", `
test ! -x "$HOME/.local/bin/herdr-pool"
test ! -e "$HOME/.local/state/herdr-pool-browser"
test ! -e "$HOME/.local/share/herdr-pool-browser"
test -z "$HC_SOCKET$HC_TERMINAL_SOCKET$HERDR_PLUGIN_STATE_DIR$HERDR_POOL_ORCHESTRATOR"`})
	data, err := exec.Command("bwrap", args...).CombinedOutput()
	if err != nil && (strings.Contains(string(data), "Operation not permitted") || strings.Contains(string(data), "No permissions to create")) {
		t.Skipf("bwrap unavailable %s", data)
	}
	if err != nil {
		t.Fatalf("%v %s", err, data)
	}
}

func TestRemoveLockFileIfSame(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pool-view-test")
	f1, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f1.Close()

	// Replace the file at path with a new inode before f1 exits.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	f2, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()

	removeLockFileIfSame(f1)
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected replacement lockfile to remain intact, err=%v", err)
	}

	removeLockFileIfSame(f2)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected matching lockfile to be removed, err=%v", err)
	}
}

func TestEnsurePaneClosesOrphanedPaneOnTimeout(t *testing.T) {
	p, m, _, _ := browserFixture(t)
	home := os.Getenv("HOME")
	bin := filepath.Join(home, ".local", "bin")
	logPath := filepath.Join(home, "orphan.log")
	if err := os.WriteFile(filepath.Join(bin, "herdr-app"), []byte(`#!/bin/sh
echo "app $*" >>"`+logPath+`"
if [ "$1" = ls ]; then
  echo '{"spaces":[{"id":"s1","tabs":[{"terminals":[{"terminal":"t5","pane":"p1"},{"terminal":"t6","pane":"p2"}]}]}]}'
  exit 0
fi
if [ "$1" = do ] && [ "$2" = pane.split ]; then
  echo '{"terminal":"t6"}'
  exit 0
fi
exit 0
`), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := prepareBrowserPlugin(home, m.SpaceID)
	if err != nil {
		t.Fatal(err)
	}
	// Very short context timeout so readiness poll immediately times out after pane.split.
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, _, err := b.ensurePane(ctx, home, m, "open"); err == nil {
		t.Fatal("expected timeout error from ensurePane")
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "app do pane.close --pane p2") {
		t.Fatalf("expected orphaned pane p2 closed on readiness timeout, got:\n%s", raw)
	}
	_ = p
}
