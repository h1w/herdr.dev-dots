//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	workerBrowserMountDir        = "/run/herdr-pool-browser"
	workerBrowserSocketPath      = "/run/herdr-pool-browser/b.sock"
	workerBrowserBinDir          = "/run/herdr-pool-browser/bin"
	workerBrowserClientName      = "herdr-pool-browser"
	workerBrowserMaxRequestBytes = 64 << 10
)

const workerBrowserClientScript = `#!/usr/bin/env python3
import json
import os
import socket
import sys

MAX_STDIN = 16384


def main():
    args = sys.argv[1:]
    sock_path = os.environ.get("HERDR_POOL_BROWSER_SOCKET", "")
    if not sock_path:
        sys.stderr.write("HERDR_POOL_BROWSER_SOCKET is not set\n")
        return 1
    payload = {"args": args}
    if len(args) >= 3 and args[0] == "type" and args[2] == "--stdin":
        raw = sys.stdin.buffer.read(MAX_STDIN + 1)
        if len(raw) > MAX_STDIN:
            sys.stderr.write("browser input from stdin is too large\n")
            return 1
        try:
            payload["input"] = raw.decode("utf-8")
        except UnicodeDecodeError:
            sys.stderr.write("browser input from stdin must be valid UTF-8\n")
            return 1
    data = (json.dumps(payload) + "\n").encode("utf-8")
    try:
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as s:
            s.settimeout(150)
            s.connect(sock_path)
            s.sendall(data)
            s.shutdown(socket.SHUT_WR)
            chunks = []
            while True:
                buf = s.recv(65536)
                if not buf:
                    break
                chunks.append(buf)
    except OSError as exc:
        sys.stderr.write(f"could not reach Pool browser bridge: {exc}\n")
        return 1
    try:
        resp = json.loads(b"".join(chunks).decode("utf-8"))
    except (ValueError, UnicodeDecodeError):
        sys.stderr.write("invalid response from Pool browser bridge\n")
        return 1
    out = resp.get("stdout", "")
    err = resp.get("stderr", "")
    if out:
        sys.stdout.write(out if out.endswith("\n") else out + "\n")
    if err:
        sys.stderr.write(err if err.endswith("\n") else err + "\n")
    code = resp.get("exit_code", 0 if resp.get("ok") else 1)
    return code if isinstance(code, int) else 1


if __name__ == "__main__":
    raise SystemExit(main())
`

type workerBrowserWireRequest struct {
	Args  []string `json:"args"`
	Input *string  `json:"input,omitempty"`
}

type workerBrowserWireResponse struct {
	OK       bool   `json:"ok"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	ExitCode int    `json:"exit_code"`
}

type workerBrowserBridge struct {
	tempDir     string
	sockPath    string
	binDir      string
	listener    net.Listener
	home        string
	p           Paths
	meta        SessionMeta
	handleCtxFn func(ctx context.Context, p Paths, q browserRequest) ([]byte, error)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu   sync.Mutex
	used bool
	sem  chan struct{}
	done chan struct{}
	once sync.Once
}

func startWorkerBrowserBridge(home string, p Paths, meta SessionMeta) (*workerBrowserBridge, error) {
	return startWorkerBrowserBridgeWithContextHandler(home, p, meta, handleBrowserRequestWithContext)
}

func startWorkerBrowserBridgeWithHandler(
	home string,
	p Paths,
	meta SessionMeta,
	handler func(p Paths, q browserRequest, timeout time.Duration) ([]byte, error),
) (*workerBrowserBridge, error) {
	if handler == nil {
		return startWorkerBrowserBridgeWithContextHandler(home, p, meta, handleBrowserRequestWithContext)
	}
	return startWorkerBrowserBridgeWithContextHandler(home, p, meta, func(_ context.Context, p Paths, q browserRequest) ([]byte, error) {
		return handler(p, q, 140*time.Second)
	})
}

func startWorkerBrowserBridgeWithContextHandler(
	home string,
	p Paths,
	meta SessionMeta,
	handler func(ctx context.Context, p Paths, q browserRequest) ([]byte, error),
) (*workerBrowserBridge, error) {
	if !validRunID(meta.RunID) {
		return nil, errors.New("worker browser bridge requires a valid run ID")
	}
	if handler == nil {
		handler = handleBrowserRequestWithContext
	}
	tempDir, err := os.MkdirTemp("/tmp", "hpb-")
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		_ = os.RemoveAll(tempDir)
	}
	if err := os.Chmod(tempDir, 0o700); err != nil {
		cleanup()
		return nil, err
	}
	binDir := filepath.Join(tempDir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		cleanup()
		return nil, err
	}
	clientPath := filepath.Join(binDir, workerBrowserClientName)
	if err := os.WriteFile(clientPath, []byte(workerBrowserClientScript), 0o755); err != nil {
		cleanup()
		return nil, err
	}
	sockPath := filepath.Join(tempDir, "b.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		cleanup()
		return nil, err
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = listener.Close()
		cleanup()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &workerBrowserBridge{
		tempDir:     tempDir,
		sockPath:    sockPath,
		binDir:      binDir,
		listener:    listener,
		home:        home,
		p:           p,
		meta:        meta,
		handleCtxFn: handler,
		ctx:         ctx,
		cancel:      cancel,
		sem:         make(chan struct{}, 4),
		done:        make(chan struct{}),
	}
	go w.acceptLoop()
	return w, nil
}

func (w *workerBrowserBridge) acceptLoop() {
	defer close(w.done)
	for {
		conn, err := w.listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		select {
		case w.sem <- struct{}{}:
			w.wg.Add(1)
			go func(c net.Conn) {
				defer w.wg.Done()
				defer func() { <-w.sem }()
				w.serveConn(c)
			}(conn)
		default:
			_ = conn.SetDeadline(time.Now().Add(20 * time.Millisecond))
			w.writeResp(conn, workerBrowserWireResponse{OK: false, Stderr: "too many concurrent browser requests", ExitCode: 1})
			if uc, ok := conn.(*net.UnixConn); ok {
				_ = uc.CloseWrite()
			}
			var drain [4096]byte
			_, _ = conn.Read(drain[:])
			_ = conn.Close()
		}
	}
}

func (w *workerBrowserBridge) serveConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(150 * time.Second))
	raw, err := io.ReadAll(io.LimitReader(conn, workerBrowserMaxRequestBytes))
	if err != nil || len(raw) >= workerBrowserMaxRequestBytes {
		w.writeResp(conn, workerBrowserWireResponse{OK: false, Stderr: "browser request too large", ExitCode: 1})
		return
	}
	if !utf8.Valid(raw) {
		w.writeResp(conn, workerBrowserWireResponse{OK: false, Stderr: "invalid UTF-8 browser request", ExitCode: 1})
		return
	}
	var req workerBrowserWireRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		w.writeResp(conn, workerBrowserWireResponse{OK: false, Stderr: "invalid browser request", ExitCode: 1})
		return
	}
	if len(req.Args) == 0 || req.Args[0] == "help" || req.Args[0] == "--help" || req.Args[0] == "-h" {
		w.writeResp(conn, workerBrowserWireResponse{OK: true, Stdout: browserHelp, ExitCode: 0})
		return
	}
	q := browserRequest{
		ID:      w.meta.TerminalID,
		SpaceID: w.meta.SpaceID,
		RunID:   w.meta.RunID,
		Args:    req.Args,
		Input:   req.Input,
	}
	if req.Args[0] != "status" {
		w.mu.Lock()
		w.used = true
		w.mu.Unlock()
	}
	if w.ctx.Err() != nil {
		w.writeResp(conn, workerBrowserWireResponse{OK: false, Stderr: "browser bridge closing", ExitCode: 1})
		return
	}
	reqCtx, reqCancel := context.WithTimeout(w.ctx, 140*time.Second)
	defer reqCancel()
	out, err := w.handleCtxFn(reqCtx, w.p, q)
	if err != nil {
		w.writeResp(conn, workerBrowserWireResponse{OK: false, Stderr: err.Error(), ExitCode: 1})
		return
	}
	w.writeResp(conn, workerBrowserWireResponse{OK: true, Stdout: string(out), ExitCode: 0})
}

func (w *workerBrowserBridge) writeResp(conn net.Conn, resp workerBrowserWireResponse) {
	b, err := json.Marshal(resp)
	if err != nil {
		return
	}
	b = append(b, '\n')
	_, _ = conn.Write(b)
}

func (w *workerBrowserBridge) sandboxMounts() []SandboxMount {
	return []SandboxMount{
		{Src: w.sockPath, Dst: workerBrowserSocketPath, ReadOnly: false},
		{Src: w.binDir, Dst: workerBrowserBinDir, ReadOnly: true},
	}
}

func (w *workerBrowserBridge) sandboxEnv(currentPath string) []string {
	pathVal := workerBrowserBinDir
	if strings.TrimSpace(currentPath) != "" {
		pathVal = workerBrowserBinDir + ":" + currentPath
	}
	return []string{
		"PATH=" + pathVal,
		"HERDR_POOL_BROWSER_SOCKET=" + workerBrowserSocketPath,
	}
}

func (w *workerBrowserBridge) Close() {
	if w == nil {
		return
	}
	w.once.Do(func() {
		w.cancel()
		_ = w.listener.Close()
		<-w.done
		w.wg.Wait()
		w.mu.Lock()
		used := w.used
		w.mu.Unlock()
		if used {
			closeSessionBrowser(w.home, w.meta)
		}
		_ = os.RemoveAll(w.tempDir)
	})
}
