package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

type winsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

func isTerminalFd(fd uintptr) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

func isInteractiveTTY() bool {
	return isTerminalFd(os.Stdin.Fd()) && isTerminalFd(os.Stdout.Fd())
}

func openPTY() (*os.File, *os.File, error) {
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		_ = ptmx.Close()
		return nil, nil, fmt.Errorf("unlock pty: %w", errno)
	}
	var ptyno uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&ptyno))); errno != 0 {
		_ = ptmx.Close()
		return nil, nil, fmt.Errorf("query pty number: %w", errno)
	}
	ptsPath := fmt.Sprintf("/dev/pts/%d", ptyno)
	pts, err := os.OpenFile(ptsPath, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = ptmx.Close()
		return nil, nil, fmt.Errorf("open %s: %w", ptsPath, err)
	}
	return ptmx, pts, nil
}

func copyWinSize(srcFd, dstFd uintptr) {
	var ws winsize
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, srcFd, syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws))); errno != 0 {
		return
	}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, dstFd, syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
}

func makeRawTerminal(fd uintptr) (func(), error) {
	var orig syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&orig))); errno != 0 {
		return func() {}, errno
	}
	raw := orig
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Oflag &^= syscall.OPOST
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCSETS, uintptr(unsafe.Pointer(&raw))); errno != 0 {
		return func() {}, errno
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCSETS, uintptr(unsafe.Pointer(&orig)))
		})
	}, nil
}

// osc7501StartupFilter wraps a PTY output stream for TUI agents launched with an initial `--task`.
// Many TUI agents (such as OpenCode) emit an initial OSC 7501 `state=idle` while booting BEFORE
// submitting `--prompt` and transitioning to `state=working`. If `hc wait` runs right after
// `hc run --bg`, that spurious startup `idle` makes `hc wait` return immediately at `turn 0`.
//
// This filter drops any OSC 7501 `state=idle` sequences until the child emits its first
// `state=working` / `state=done` / `state=blocked` / `state=error` report, after which it
// switches to zero-overhead raw passthrough for the rest of the session.
type osc7501StartupFilter struct {
	dst         io.Writer
	passthrough bool
	inEsc       bool
	escBuf      []byte
}

func newOSC7501StartupFilter(dst io.Writer) *osc7501StartupFilter {
	return &osc7501StartupFilter{dst: dst}
}

const (
	osc7501Prefix     = "\x1b]7501;"
	osc7501MaxBufSize = 1024
)

func (f *osc7501StartupFilter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if f.passthrough {
		return f.dst.Write(p)
	}

	written := len(p)
	i := 0
	for i < len(p) {
		if f.passthrough {
			if _, err := f.dst.Write(p[i:]); err != nil {
				return written, err
			}
			return written, nil
		}

		if !f.inEsc {
			idx := bytes.IndexByte(p[i:], 0x1b)
			if idx < 0 {
				if _, err := f.dst.Write(p[i:]); err != nil {
					return written, err
				}
				return written, nil
			}
			if idx > 0 {
				if _, err := f.dst.Write(p[i : i+idx]); err != nil {
					return written, err
				}
			}
			f.inEsc = true
			f.escBuf = append(f.escBuf[:0], 0x1b)
			i += idx + 1
			continue
		}

		b := p[i]
		i++
		f.escBuf = append(f.escBuf, b)

		// Verify prefix matches "\x1b]7501;" as early as possible so CSI/other OSC never stall
		if len(f.escBuf) <= len(osc7501Prefix) {
			if !strings.HasPrefix(osc7501Prefix, string(f.escBuf)) {
				if err := f.flushEsc(); err != nil {
					return written, err
				}
			}
			continue
		}

		// We are inside "\x1b]7501;..." — check for BEL (0x07) or ST ("\x1b\\")
		var payload []byte
		terminated := false
		if b == 0x07 {
			payload = f.escBuf[len(osc7501Prefix) : len(f.escBuf)-1]
			terminated = true
		} else if len(f.escBuf) >= len(osc7501Prefix)+2 && f.escBuf[len(f.escBuf)-2] == 0x1b && b == '\\' {
			payload = f.escBuf[len(osc7501Prefix) : len(f.escBuf)-2]
			terminated = true
		} else if len(f.escBuf) >= osc7501MaxBufSize {
			// Safety cap: flush abnormally long sequence untouched
			if err := f.flushEsc(); err != nil {
				return written, err
			}
			continue
		}

		if !terminated {
			continue
		}

		stateVal := parseOSC7501State(string(payload))
		switch stateVal {
		case "idle":
			// Suppress spurious startup idle before the child starts working on the initial task
			f.inEsc = false
			f.escBuf = f.escBuf[:0]
		case "working", "done", "blocked", "error":
			// Child has taken over OSC 7501 lifecycle; forward and permanently latch passthrough
			f.passthrough = true
			if err := f.flushEsc(); err != nil {
				return written, err
			}
		default:
			if err := f.flushEsc(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (f *osc7501StartupFilter) Flush() error {
	if f.inEsc && len(f.escBuf) > 0 {
		return f.flushEsc()
	}
	return nil
}

func (f *osc7501StartupFilter) flushEsc() error {
	f.inEsc = false
	if len(f.escBuf) == 0 {
		return nil
	}
	_, err := f.dst.Write(f.escBuf)
	f.escBuf = f.escBuf[:0]
	return err
}

func parseOSC7501State(payload string) string {
	// Root OSC 7501 payload is colon-separated key=value pairs, e.g. "state=idle:app=opencode".
	// Ignore sub-records that have an id prefix or query payloads starting with "?".
	if strings.HasPrefix(payload, "?") {
		return ""
	}
	for _, part := range strings.Split(payload, ":") {
		if strings.HasPrefix(part, "id=") {
			return ""
		}
	}
	for _, part := range strings.Split(payload, ":") {
		if strings.HasPrefix(part, "state=") {
			return strings.TrimSpace(strings.TrimPrefix(part, "state="))
		}
	}
	return ""
}

// A native TUI without OSC 7501 support can provide a lifecycle observer.
// Output remains byte-for-byte the child's own terminal. The PTY reader calls
// observeOutput and a separate goroutine runs monitor until the child exits.
type ptyObserver interface {
	observeOutput([]byte)
	monitor(input io.Writer, stop <-chan struct{}) error
}

// runCommandWithOSC7501StartupFilter runs cmd inside a transparent PTY that suppresses
// startup OSC 7501 `state=idle` reports until the child emits `state=working` (or done/blocked/error),
// while emitting an immediate initial `state=working` so `hc wait` never wakes up early on boot.
func runCommandWithOSC7501StartupFilter(cmd *exec.Cmd, appName string, observer ptyObserver, onTick func()) (int, error) {
	ptmx, pts, err := openPTY()
	if err != nil {
		return 1, err
	}
	defer ptmx.Close()

	copyWinSize(os.Stdout.Fd(), ptmx.Fd())
	restoreTTY, rawErr := makeRawTerminal(os.Stdin.Fd())
	if rawErr == nil {
		defer restoreTTY()
	}

	// Emit initial working status before starting bwrap so `hc wait` blocks immediately on launch
	if appName != "" {
		_, _ = fmt.Fprintf(os.Stdout, "\x1b]7501;state=working:app=%s\x07", appName)
	}

	cmd.Stdin = pts
	cmd.Stdout = pts
	cmd.Stderr = pts
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}

	if err := cmd.Start(); err != nil {
		_ = pts.Close()
		return 1, err
	}
	// Close slave fd in parent so reads from ptmx receive EOF when child exits
	_ = pts.Close()

	// Forward window resize events transparently
	winchCh := make(chan os.Signal, 4)
	signal.Notify(winchCh, syscall.SIGWINCH)
	stopCh := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopCh:
				return
			case <-winchCh:
				copyWinSize(os.Stdout.Fd(), ptmx.Fd())
			}
		}
	}()

	// Forward termination signals to child process group
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for {
			select {
			case <-stopCh:
				return
			case sig := <-sigCh:
				if cmd.Process != nil {
					_ = cmd.Process.Signal(sig)
				}
			}
		}
	}()

	var observed chan error
	if observer != nil {
		observed = make(chan error, 1)
		go func() {
			err := observer.monitor(ptmx, stopCh)
			if err != nil {
				_ = cmd.Process.Signal(syscall.SIGTERM)
			}
			observed <- err
		}()
	}

	// Periodic sync callback (OAuth / profile files)
	if onTick != nil {
		go func() {
			onTick()
		}()
	}

	// Forward stdin -> ptmx (user keystrokes, hc send, terminal query responses)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := os.Stdin.Read(buf)
			if n > 0 {
				if _, werr := ptmx.Write(buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	// Forward ptmx -> OSC 7501 startup-idle filter -> stdout
	filter := newOSC7501StartupFilter(os.Stdout)
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		buf := make([]byte, 8192)
		for {
			n, rerr := ptmx.Read(buf)
			if n > 0 {
				if observer != nil {
					_, _ = os.Stdout.Write(buf[:n])
					observer.observeOutput(buf[:n])
				} else {
					_, _ = filter.Write(buf[:n])
				}
			}
			if rerr != nil {
				_ = filter.Flush()
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	close(stopCh)
	signal.Stop(winchCh)
	signal.Stop(sigCh)

	// Wait for output goroutine to drain remaining bytes from PTY
	<-outDone
	if observed != nil {
		if err := <-observed; err != nil {
			return 1, err
		}
	}

	exitCode := 0
	if waitErr != nil {
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}
	return exitCode, nil
}
