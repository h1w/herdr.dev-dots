package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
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

// Drop the startup idle emitted before an initial task. For interactive Pool
// sessions also observe subsequent root reports (including split BEL/ST frames).
// A frame callback can defer a report while a question is on screen.
type osc7501StartupFilter struct {
	dst     io.Writer
	startup bool
	onState func(state string, frame []byte) bool
	pending []byte
}

func newOSC7501StartupFilter(dst io.Writer) *osc7501StartupFilter {
	return &osc7501StartupFilter{dst: dst, startup: true}
}

const (
	osc7501Prefix     = "\x1b]7501;"
	osc7501MaxBufSize = 4096
)

func (f *osc7501StartupFilter) Write(p []byte) (int, error) {
	n := len(p)
	if len(f.pending) != 0 {
		p = append(f.pending, p...)
		f.pending = nil
	}
	prefix := []byte(osc7501Prefix)
	for len(p) > 0 {
		if !f.startup && f.onState == nil {
			_, err := f.dst.Write(p)
			return n, err
		}
		i := bytes.Index(p, prefix)
		if i < 0 {
			// A partial prefix can straddle two PTY reads. Pass through
			// unrelated CSI/OSC and regular text in a single write.
			i = len(p)
			if j := bytes.LastIndexByte(p, '\x1b'); j >= 0 && bytes.HasPrefix(prefix, p[j:]) {
				i = j
			}
		}
		if i > 0 {
			if _, err := f.dst.Write(p[:i]); err != nil {
				return n, err
			}
			p = p[i:]
		}
		if len(p) < len(prefix) {
			break
		}
		end := bytes.IndexAny(p[len(prefix):], "\x07\x1b")
		if end < 0 || (end+len(prefix)+1 == len(p) && p[len(p)-1] == '\x1b') {
			if len(p) < osc7501MaxBufSize {
				break
			}
			// Never retain unbounded output from an unterminated frame.
			_, err := f.dst.Write(p)
			return n, err
		}
		end += len(prefix)
		size := end + 1
		valid := p[end] == '\x07'
		if !valid {
			if p[end+1] == '\\' {
				size++
				valid = true
			} else {
				// A new escape aborts this malformed report.
				size = end
			}
		}
		pass := true
		if valid && size <= osc7501MaxBufSize {
			state := parseOSC7501State(string(p[len(prefix):end]))
			switch state {
			case "idle", "working", "done", "blocked", "error":
				if f.startup && state == "idle" {
					pass = false
				} else {
					f.startup = false
					if f.onState != nil {
						pass = f.onState(state, p[:size])
					}
				}
			}
		} else if valid && f.startup {
			pass = false
		}
		if pass {
			if _, err := f.dst.Write(p[:size]); err != nil {
				return n, err
			}
		}
		p = p[size:]
	}
	f.pending = bytes.Clone(p)
	return n, nil
}

func (f *osc7501StartupFilter) Flush() error {
	if len(f.pending) == 0 {
		return nil
	}
	_, err := f.dst.Write(f.pending)
	f.pending = nil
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

// Only paste text into the composer. Reject terminal controls, including
// anything that could terminate a bracketed paste or submit a separate line.
func normalizeTerminalTask(task string) (string, error) {
	task = strings.ReplaceAll(strings.ReplaceAll(task, "\r\n", "\n"), "\r", "\n")
	if len(task) > 64<<10 || !utf8.ValidString(task) || strings.IndexFunc(task, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t'
	}) >= 0 {
		return "", errors.New("invalid or oversized terminal task")
	}
	return task, nil
}

// OpenTUI commits the paste asynchronously. Sending Enter in the same
// batch can leave the draft in the next prompt, including a /resume command.
func submitTerminalPrompt(input io.Writer, text string, stop <-chan struct{}) error {
	if _, err := io.WriteString(input, "\x1b[200~"+text+"\x1b[201~"); err != nil {
		return err
	}
	select {
	case <-stop:
		return nil
	case <-time.After(150 * time.Millisecond):
		_, err := io.WriteString(input, "\r")
		return err
	}
}

// An interactive TUI can provide a startup or lifecycle observer.
// Output remains byte-for-byte the child's own terminal. The PTY reader calls
// observeOutput and a separate goroutine runs monitor until the child exits.
type ptyObserver interface {
	observeOutput([]byte)
	monitor(input io.Writer, stop <-chan struct{}) error
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Use a transparent PTY for interactive Pool sessions. Only a launch with
// an initial task starts out working and suppresses premature idle reports.
func runInteractiveTerminal(cmd *exec.Cmd, output *terminalQuestions, observer ptyObserver) (int, error) {
	defer output.Close()
	ptmx, pts, err := openPTY()
	if err != nil {
		return 1, err
	}
	defer ptmx.Close()
	ptmxWriter := &lockedWriter{w: ptmx}

	copyWinSize(os.Stdout.Fd(), ptmx.Fd())
	restoreTTY, rawErr := makeRawTerminal(os.Stdin.Fd())
	if rawErr == nil {
		defer restoreTTY()
	}

	// Emit initial working status before starting bwrap so `hc wait` blocks immediately on launch
	if output.filter.startup {
		_, _ = fmt.Fprintf(os.Stdout, "\x1b]7501;state=working:app=%s\x07", terminalApp(output.meta.Harness))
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

	pid := cmd.Process.Pid
	var procMu sync.Mutex
	procExited := false
	signalProcGroup := func(sig syscall.Signal) {
		procMu.Lock()
		defer procMu.Unlock()
		if procExited || pid <= 0 {
			return
		}
		_ = syscall.Kill(-pid, sig)
	}

	// Forward window resize events transparently
	winchCh := make(chan os.Signal, 4)
	signal.Notify(winchCh, syscall.SIGWINCH)
	defer signal.Stop(winchCh)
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
	defer signal.Stop(sigCh)
	go func() {
		for {
			select {
			case <-stopCh:
				return
			case sig := <-sigCh:
				if s, ok := sig.(syscall.Signal); ok {
					signalProcGroup(s)
				}
			}
		}
	}()

	var observed chan error
	if observer != nil {
		observed = make(chan error, 1)
		go func() {
			err := observer.monitor(ptmxWriter, stopCh)
			if err != nil {
				signalProcGroup(syscall.SIGTERM)
			}
			observed <- err
		}()
	}

	// Forward stdin -> ptmx (user keystrokes, hc send, terminal query responses)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := os.Stdin.Read(buf)
			if n > 0 {
				if _, werr := ptmxWriter.Write(buf[:n]); werr != nil {
					return
				}
				output.afterInput()
			}
			if rerr != nil {
				return
			}
		}
	}()

	// Forward output without waiting on screen inspection or parent delivery.
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		buf := make([]byte, 8192)
		for {
			n, rerr := ptmx.Read(buf)
			if n > 0 {
				_, _ = output.Write(buf[:n])
				if observer != nil {
					observer.observeOutput(buf[:n])
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	procMu.Lock()
	procExited = true
	procMu.Unlock()
	close(stopCh)

	// Wait briefly for output goroutine to drain remaining bytes from PTY.
	// If an orphan still holds the slave FD open, close ptmx to unblock Read.
	select {
	case <-outDone:
	case <-time.After(500 * time.Millisecond):
		_ = ptmx.Close()
		<-outDone
	}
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
