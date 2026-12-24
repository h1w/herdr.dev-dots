package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// These two adapters are private to the plugin's process tree. Upstream
// otherwise falls back to another agent when the tab's owner disappears,
// and its global settings can import personal logins and install agent hooks.
const browserCoreAdapter = `#!/bin/sh
set -eu
export PATH="$POOL_BROWSER_DESKTOP_PATH"
case "$1" in
  ls) [ "$#" = 2 ] && [ "$2" = --json ] || exit 1
      exec hc ls --json ;;
  send)
    [ "$#" = 3 ] && [ "$2" = "$POOL_BROWSER_OWNER" ] && [ -n "$POOL_BROWSER_VIEW" ] || exit 1
    exec "$HOME/.local/bin/herdr-pool" browser --deliver "$POOL_BROWSER_VIEW" "$2" "$3" ;;
  *) exit 1 ;;
esac
`

const browserAppAdapter = `#!/bin/sh
set -eu
export PATH="$POOL_BROWSER_DESKTOP_PATH"
case "$*" in
  ls|status) exec herdr-app "$@" ;;
  "do mod.open --name herdr-web-browser-settings") exec herdr-app do mod.open --name pool-browser ;;
  "do mod.open --name herdr-web-browser-theme"|"do mod.open --name herdr-web-browser-toast") exit 0 ;;
  *) exit 1 ;;
esac
`

func (b browserPlugin) environment(owner, view string) []string {
	env := browserPluginEnvironment(os.Environ(), b.env)
	path := os.Getenv("PATH")
	return append(env, "POOL_BROWSER_DESKTOP_PATH="+path, "POOL_BROWSER_OWNER="+owner,
		"POOL_BROWSER_VIEW="+view, "PATH="+filepath.Join(b.dir, "bin")+":"+path)
}

type browserPanelRequest struct {
	ID        string `json:"id"`
	SpaceID   string `json:"space_id"`
	CreatedMS int64  `json:"created_ms"`
	Viewport  string `json:"viewport"`
}

// Only the human's toolbar uses this path. Resolve the real owner from the
// view command and locked run. Ignore focus changes during an async action.
func (r browserPanelRequest) perform(p Paths, recipient, body string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var term struct {
		Address, State string
		CreatedMS      int64 `json:"created_ms"`
		Argv           []string
	}
	if !activityTerminalID.MatchString(r.ID) || !readCoreJSON(ctx, &term, "get", "--json", r.ID) || term.Address != r.ID || term.State != "live" || len(term.Argv) < 4 {
		return errNoBrowserAccess
	}
	argv := term.Argv[len(term.Argv)-4:]
	if filepath.Base(argv[0]) != "herdr-pool" || argv[1] != "browser" || argv[2] != "--view" || !validRunID(argv[3]) {
		return errNoBrowserAccess
	}
	m, err := loadSessionMeta(p.SessionDir(argv[3]))
	if err != nil || m.RunID != argv[3] {
		return errNoBrowserAccess
	}
	action := "viewport"
	if recipient != "" {
		if recipient != m.TerminalID || !strings.HasPrefix(body, "[herdr-web-browser] ") || len(body) > browserDraftMaxBody {
			return errNoBrowserAccess
		}
		action = "draft"
	} else if r.SpaceID != m.SpaceID || r.CreatedMS <= 0 || term.CreatedMS != r.CreatedMS {
		return errNoBrowserAccess
	}
	q := browserRequest{ID: m.TerminalID, SpaceID: m.SpaceID, RunID: m.RunID}
	if _, err := q.session(ctx, p); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil || !browserInstalled() {
		return errNoBrowserAccess
	}
	b, err := prepareBrowserPluginForSession(home, m)
	if err != nil {
		return err
	}
	if view, _, err := b.ensurePane(ctx, home, m, action); err != nil || view != r.ID {
		return errNoBrowserAccess
	}
	if recipient == "" {
		args, err := browserAction([]string{"viewport", r.Viewport})
		if err != nil {
			return err
		}
		_, err = b.run(ctx, m.TerminalID, args...)
		return err
	}
	// Never use hc send for toolbar actions. It appends Enter and can also
	// wait for the user to finish an existing draft before delivering.
	text, image, err := b.panelDraft(body)
	if err != nil {
		return err
	}
	if !sessionLeaseActive(p, m) {
		return errNoBrowserAccess
	}
	if image != nil {
		return b.pasteImage(ctx, p, m, image)
	}
	return pasteBrowserText(ctx, m.TerminalID, text)
}

var browserShotName = regexp.MustCompile(`^shot-[0-9]{15,20}\.png$`)

// Codex, Antigravity, ZCode and OpenCode read PNG data themselves on
// Ctrl+V. A focused-window paste could type into the browser or a different
// chat. Send just the native key to the exact terminal owning the view.
func (b browserPlugin) pasteImage(ctx context.Context, p Paths, m SessionMeta, image []byte) error {
	// All Spaces on a desktop share one system clipboard. Only one camera
	// handoff can be in flight, including the TUI's asynchronous read.
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(b.dir), "clipboard.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return errors.New("cannot lock the browser clipboard")
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another screenshot is being pasted, try again")
	}

	var copyPNG, readPNG *exec.Cmd
	switch {
	case os.Getenv("WAYLAND_DISPLAY") != "":
		copyPNG = exec.CommandContext(ctx, "wl-copy", "--type", "image/png")
		readPNG = exec.CommandContext(ctx, "wl-paste", "--no-newline", "--type", "image/png")
	case os.Getenv("DISPLAY") != "":
		copyPNG = exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-t", "image/png", "-in")
		readPNG = exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-t", "image/png", "-out")
	default:
		return errors.New("screenshot paste needs a local desktop")
	}
	if copyPNG.Err != nil || readPNG.Err != nil {
		return errors.New("install wl-clipboard on Wayland or xclip on X11 for screenshots")
	}
	copyPNG.Stdin = bytes.NewReader(image)
	if copyPNG.Run() != nil {
		return errors.New("could not copy the screenshot")
	}
	// A clipboard manager or a user copy may have replaced our selection.
	// Don't trigger an unrelated paste on failure or on a mismatched image.
	digest := sha256.New()
	expected := sha256.Sum256(image)
	readPNG.Stdout = digest
	if readPNG.Run() != nil || !bytes.Equal(digest.Sum(nil), expected[:]) {
		return errors.New("the clipboard changed before the screenshot could be pasted")
	}
	if !sessionLeaseActive(p, m) {
		return errNoBrowserAccess
	}
	if err := browserDesktopCommand(ctx, nil, "do", "terminal.send_key", "--terminal", m.TerminalID, "--keys", "ctrl-v"); err != nil {
		return errors.New("could not paste the screenshot into the owning chat")
	}
	select {
	case <-time.After(400 * time.Millisecond):
	case <-ctx.Done():
	}
	return nil
}
