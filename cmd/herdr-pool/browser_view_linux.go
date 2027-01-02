package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	"unicode/utf8"
)

type browserDesktop struct {
	Spaces []struct {
		ID      string
		Machine *string
		Tabs    []struct {
			Terminals []struct{ Pane, Terminal string }
		}
	}
}

// Use the orchestrator's actual desktop tab. Never guess based on keyboard
// focus: the user may have switched tabs while a request was in flight.
func (d browserDesktop) placement(m SessionMeta, view string) (pane string, beside bool) {
	for _, space := range d.Spaces {
		if space.ID != m.SpaceID || (space.Machine != nil && *space.Machine != "") {
			continue
		}
		for _, tab := range space.Tabs {
			var owner string
			found := false
			for _, t := range tab.Terminals {
				if t.Terminal == m.TerminalID {
					owner = t.Pane
				}
				if view != "" && t.Terminal == view {
					found = true
				}
			}
			if owner != "" {
				if pane != "" {
					return "", false
				}
				pane, beside = owner, found
			}
		}
	}
	return pane, beside
}

func browserDesktopCommand(ctx context.Context, result any, args ...string) error {
	cmd := exec.CommandContext(ctx, "herdr-app", args...)
	var out boundedBuffer
	cmd.Stdout = &out
	if cmd.Run() != nil || out.overflow || (result != nil && json.Unmarshal(out.Bytes(), result) != nil) {
		return errors.New("could not contact the local Herdr desktop")
	}
	return nil
}

func handleBrowserRequest(p Paths, q browserRequest, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return handleBrowserRequestWithContext(ctx, p, q)
}

func handleBrowserRequestWithContext(ctx context.Context, p Paths, q browserRequest) ([]byte, error) {
	m, err := q.session(ctx, p)
	if err != nil {
		return nil, err
	}
	args, err := browserAction(q.Args)
	if err != nil {
		return nil, err
	}
	if isBrowserTypeStdin(args) {
		if q.Input == nil {
			return nil, errors.New("browser type --stdin requires stdin input")
		}
		if len(*q.Input) > browserTypeStdinLimit || !utf8.ValidString(*q.Input) {
			return nil, errors.New("browser input from stdin must be bounded valid UTF-8")
		}
	} else if q.Input != nil {
		return nil, errNoBrowserAccess
	}
	home, err := os.UserHomeDir()
	if err != nil || !browserInstalled() {
		return nil, errors.New("Pool browser is not installed on this computer")
	}
	b, err := prepareBrowserPluginForSession(home, m)
	if err != nil {
		return nil, err
	}
	if !sessionLeaseActive(p, m) || !browserSessionEligible(p, m, m.SpaceID) {
		return nil, errNoBrowserAccess
	}
	owner := browserOwnerID(m)
	var view string
	var opened, headless bool
	if m.Orchestrator {
		view, opened, err = b.ensurePane(ctx, home, m, args[0])
	} else {
		view, opened, headless, err = b.ensureWorkerPane(ctx, home, m, args[0])
	}
	if err != nil {
		return nil, err
	}
	if !sessionLeaseActive(p, m) || !browserSessionEligible(p, m, m.SpaceID) {
		if opened {
			closeSessionBrowser(home, m)
		}
		return nil, errNoBrowserAccess
	}
	if args[0] == "status" {
		if headless && view == "" {
			return []byte("Ready. Background worker browser (no desktop pane)."), nil
		}
		if view == "" {
			return []byte("Ready. No browser pane open."), nil
		}
		return []byte("Browser pane open."), nil
	}
	if headless && args[0] == "show" {
		return nil, errors.New("background worker has no desktop tab to show a browser pane")
	}
	// Use a freshly opened pane's initial blank tab for its first URL.
	if opened && args[0] == "open" {
		args = []string{"open", args[len(args)-1]}
	}
	switch args[0] {
	case "show":
		return []byte("Browser pane open."), nil
	case "screenshot":
		return b.capture(ctx, p, m, args)
	default:
		if q.Input != nil {
			return b.runWithInput(ctx, owner, []byte(*q.Input), args...)
		}
		return b.run(ctx, owner, args...)
	}
}

func (b browserPlugin) capture(ctx context.Context, p Paths, m SessionMeta, args []string) ([]byte, error) {
	root := artifactDir(p, m)
	if info, err := os.Lstat(root); m.ExternalDataMount || err != nil || !info.IsDir() {
		return nil, errors.New("this session has no Pool artifact directory")
	}
	dir, err := os.MkdirTemp(root, "browser-")
	if err != nil {
		return nil, errors.New("could not create screenshot directory")
	}
	dest := filepath.Join(dir, "page.png")
	_, err = b.run(ctx, browserOwnerID(m), append(args, dest)...)
	if info, statErr := os.Lstat(dest); err != nil || statErr != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		_ = os.Remove(dest)
		_ = os.Remove(dir)
		if err != nil {
			return nil, err
		}
		return nil, errors.New("the browser did not produce a screenshot")
	}
	return []byte(filepath.Join(artifactMount, filepath.Base(dir), "page.png")), nil
}

// The view process holds an exclusive lock for its whole lifetime. A stale
// file from a crashed desktop cannot authorize a hidden browser command.
func (b browserPlugin) viewPath(run string) string {
	return filepath.Join(b.dir, "pool-view-"+run)
}

func (b browserPlugin) activeView(run string) string {
	f, err := os.Open(b.viewPath(run))
	if err != nil {
		return ""
	}
	defer f.Close()
	if !errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK) {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, 32))
	if err != nil || !activityTerminalID.Match(data) {
		return ""
	}
	return string(data)
}

func (b browserPlugin) ready(owner string) bool {
	sock, err := os.Lstat(filepath.Join(b.dir, "cdp.sock"))
	if err != nil || sock.Mode()&os.ModeSocket == 0 {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(b.dir, "state.json"))
	var state struct{ Tabs map[string]string }
	return err == nil && json.Unmarshal(raw, &state) == nil && state.Tabs[owner] != ""
}

// Serialize only opening and discovery. Never hold this lock while waiting
// for input from the user or a page to load.
func (b browserPlugin) ensurePane(ctx context.Context, home string, m SessionMeta, action string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	lock, err := os.OpenFile(filepath.Join(b.dir, "pool.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", false, errors.New("cannot open the Pool browser lock")
	}
	defer lock.Close()
	tick := time.NewTicker(80 * time.Millisecond)
	defer tick.Stop()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return "", false, errors.New("cannot lock the Pool browser")
		}
		select {
		case <-ctx.Done():
			return "", false, errors.New("the Pool browser is busy")
		case <-tick.C:
		}
	}
	var desktop browserDesktop
	if err := browserDesktopCommand(ctx, &desktop, "ls"); err != nil {
		return "", false, err
	}
	view := b.activeView(m.RunID)
	pane, beside := desktop.placement(m, view)
	if pane == "" {
		return "", false, errNoBrowserAccess
	}
	if view != "" && !beside {
		return "", false, errors.New("the browser pane is no longer beside this orchestrator")
	}
	if action == "status" {
		return view, false, nil
	}
	opened := view == ""
	if opened {
		if action != "show" && action != "open" {
			return "", false, errors.New("use herdr-pool browser open <url> or show first")
		}
		argv, _ := json.Marshal([]string{filepath.Join(home, ".local", "bin", "herdr-pool"), "browser", "--view", m.RunID})
		var split struct{ Terminal string }
		err := browserDesktopCommand(ctx, &split, "do", "pane.split", "--direction", "right", "--pane", pane, "--argv", string(argv))
		if err != nil || !activityTerminalID.MatchString(split.Terminal) {
			return "", false, errors.New("could not open a browser pane next to this chat")
		}
		view = split.Terminal
	}
	for b.activeView(m.RunID) != view || !b.ready(browserOwnerID(m)) {
		select {
		case <-ctx.Done():
			if opened {
				closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
				closeViewPane(closeCtx, m, view)
				closeCancel()
			}
			return "", false, errors.New("the browser pane did not start in time")
		case <-tick.C:
		}
	}
	if action == "show" {
		if err := browserDesktopCommand(ctx, nil, "do", "pane.focus", "--terminal", view); err != nil {
			return "", false, err
		}
	}
	return view, opened, nil
}

func (b browserPlugin) ensureWorkerPane(ctx context.Context, home string, m SessionMeta, action string) (view string, opened, headless bool, err error) {
	if m.TerminalID == "" {
		return "", false, true, nil
	}
	var desktop browserDesktop
	if lsErr := browserDesktopCommand(ctx, &desktop, "ls"); lsErr != nil {
		return "", false, false, lsErr
	}
	pane, _ := desktop.placement(m, "")
	if pane == "" {
		return "", false, true, nil
	}
	view, opened, err = b.ensurePane(ctx, home, m, action)
	return view, opened, false, err
}

func closeProfileWorkerBrowsers(p Paths, profileIDs ...string) {
	wanted := make(map[string]bool, len(profileIDs))
	for _, id := range profileIDs {
		if id != "" {
			wanted[id] = true
		}
	}
	if len(wanted) == 0 {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || !browserInstalled() {
		return
	}
	entries, err := os.ReadDir(p.SessionsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		m, err := loadSessionMeta(p.SessionDir(entry.Name()))
		if err != nil || m.Orchestrator || m.EndedAt != "" || !wanted[m.Profile] || !validRunID(m.RunID) {
			continue
		}
		stateDir, ok := browserStateDirForSession(home, m)
		if !ok {
			continue
		}
		if _, statErr := os.Lstat(stateDir); statErr != nil && !sessionLeaseActive(p, m) {
			continue
		}
		closeSessionBrowser(home, m)
	}
}

func closeViewPane(ctx context.Context, m SessionMeta, view string) {
	var desktop browserDesktop
	var viewPane string
	if browserDesktopCommand(ctx, &desktop, "ls") == nil {
		for _, space := range desktop.Spaces {
			if space.ID != m.SpaceID || (space.Machine != nil && *space.Machine != "") {
				continue
			}
			for _, tab := range space.Tabs {
				for _, t := range tab.Terminals {
					if t.Terminal == view {
						viewPane = t.Pane
					}
				}
			}
		}
	}
	if viewPane != "" {
		_ = browserDesktopCommand(ctx, nil, "do", "pane.close", "--pane", viewPane)
	} else {
		_ = exec.CommandContext(ctx, "hc", "kill", view).Run()
	}
}

func removeLockFileIfSame(f *os.File) {
	held, err := f.Stat()
	if err != nil {
		return
	}
	cur, err := os.Lstat(f.Name())
	if err != nil {
		return
	}
	if os.SameFile(held, cur) {
		_ = os.Remove(f.Name())
	}
}

func closeSessionBrowser(home string, m SessionMeta) {
	if home == "" || !browserInstalled() || m.SpaceID == "" || !validRunID(m.RunID) {
		return
	}
	stateDir, ok := browserStateDirForSession(home, m)
	if !ok {
		return
	}
	if info, err := os.Lstat(stateDir); err != nil || !info.IsDir() {
		return
	}
	b, err := prepareBrowserPluginForSession(home, m)
	if err != nil {
		return
	}
	owner := browserOwnerID(m)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	view := b.activeView(m.RunID)
	if view != "" {
		closeViewPane(ctx, m, view)
	}
	if view != "" || browserStateHasOwner(b, owner) {
		_, _ = b.run(ctx, owner, "close")
	}
}

func browserStateHasOwner(b browserPlugin, owner string) bool {
	if sock, err := os.Lstat(filepath.Join(b.dir, "cdp.sock")); err == nil && sock.Mode()&os.ModeSocket != 0 {
		return true
	}
	raw, err := os.ReadFile(filepath.Join(b.dir, "state.json"))
	if err != nil {
		return false
	}
	var state struct{ Tabs map[string]string }
	return json.Unmarshal(raw, &state) == nil && state.Tabs[owner] != ""
}

// The long-lived desktop pane owns startup. A short hc exec call would
// otherwise tear down the Chrome process group on returning to the sandbox.
func runBrowserView(p Paths, runID string) error {
	id := os.Getenv("HC_TERMINAL_ID")
	m, err := loadSessionMeta(p.SessionDir(runID))
	if err != nil || m.RunID != runID || id == m.TerminalID || !activityTerminalID.MatchString(id) {
		return errNoBrowserAccess
	}
	q := browserRequest{ID: m.TerminalID, RunID: runID, SpaceID: m.SpaceID}
	check, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if _, err := q.session(check, p); err != nil {
		return err
	}
	var desktop browserDesktop
	if err := browserDesktopCommand(check, &desktop, "ls"); err != nil {
		return err
	}
	if _, beside := desktop.placement(m, id); !beside {
		return errNoBrowserAccess
	}
	home, err := os.UserHomeDir()
	if err != nil || !browserInstalled() {
		return errors.New("Pool browser is unavailable")
	}
	b, err := prepareBrowserPluginForSession(home, m)
	if err != nil {
		return err
	}
	owner := browserOwnerID(m)
	view, err := os.OpenFile(b.viewPath(runID), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return errors.New("cannot register this browser pane")
	}
	defer view.Close()
	if syscall.Flock(int(view.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errors.New("this chat already has a browser pane")
	}
	defer removeLockFileIfSame(view)
	if err := view.Truncate(0); err != nil {
		return err
	}
	if _, err := view.WriteString(id); err != nil {
		return err
	}
	lease, err := os.Open(p.LeasePath(runID))
	if err != nil {
		return errNoBrowserAccess
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGTERM)
	defer cancel()
	go func() {
		defer lease.Close()
		for errors.Is(syscall.Flock(int(lease.Fd()), syscall.LOCK_SH), syscall.EINTR) {
		}
		cancel()
	}()
	// Desktop attaches after laying out a split (up to 100 ms before it
	// even requests the replay). The replay has text but no Kitty images.
	// Give the new viewer a chance to attach before the first full frame.
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(300 * time.Millisecond):
	}
	cmd := exec.CommandContext(ctx, b.exe, "--owner", owner, "view", "--close-on-exit")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Dir = b.dir
	cmd.Env = b.environment(owner, id)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGHUP) }
	cmd.WaitDelay = 4 * time.Second
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return errors.New("the Pool browser pane stopped unexpectedly")
	}
	return nil
}
