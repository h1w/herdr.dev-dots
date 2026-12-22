#!/usr/bin/env python3
"""Offline Linux regression test for Herdr cookie survival across cold start.

Uses the installed plugin and Chrome paths from scripts/install-browser.sh with
a fresh temporary HOME, loopback HTTP only, and no desktop, DBus, or keyring.
"""
import http.cookies
import http.server
import json
import os
from pathlib import Path
import select
import signal
import socket
import subprocess
import tempfile
import threading

EXPECTED = {
    "pool_persist": "persist-only-1",
    "pool_session": "session-only-1",
}


class CookieFixture(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path == "/set":
            body = b"<!DOCTYPE html><title>Cookie set</title>set"
            self.send_response(200)
            self.send_header("Set-Cookie", "pool_persist=persist-only-1; Path=/; HttpOnly; Max-Age=86400")
            self.send_header("Set-Cookie", "pool_session=session-only-1; Path=/; HttpOnly")
        elif path.startswith("/check/"):
            name = path.removeprefix("/check/")
            jar = http.cookies.SimpleCookie(self.headers.get("Cookie", ""))
            seen = {key: jar[key].value for key in EXPECTED if key in jar}
            self.server.results[name] = (seen == EXPECTED)
            body = b"<!DOCTYPE html><title>Cookie check</title>checked"
            self.send_response(200)
        else:
            body = b"not found"
            self.send_response(404)
        self.send_header("Content-Type", "text/html")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


def stop_with_sigterm(profile, chrome):
    # Only signal this fixture's Chrome. pidfd pins the verified process
    # even if it dies and the kernel reuses its PID during these checks.
    host, pid_text = os.readlink(profile / "SingletonLock").rsplit("-", 1)
    if host != socket.gethostname() or not pid_text.isdecimal():
        raise RuntimeError("Unexpected Chrome lock owner")
    pid = int(pid_text)
    pidfd = os.pidfd_open(pid)
    try:
        proc = Path(f"/proc/{pid}")
        args = (proc / "cmdline").read_bytes().split(b"\0")
        expected = f"--user-data-dir={profile.resolve()}".encode()
        if not (proc / "exe").samefile(chrome) or expected not in args or any(a.startswith(b"--type=") for a in args):
            raise RuntimeError("The Chrome process does not own this temporary profile")
        signal.pidfd_send_signal(pidfd, signal.SIGTERM)
        poller = select.poll()
        poller.register(pidfd, select.POLLIN)
        if not poller.poll(10000):
            raise RuntimeError("Temporary Chrome did not exit after SIGTERM")
    finally:
        os.close(pidfd)


def run(home: Path, server: http.server.ThreadingHTTPServer) -> None:
    root = Path.home() / ".local/share/herdr-pool-browser"
    plugin = root / "plugin"
    binary = plugin / "target/release/herdr-web-browser"
    chrome = root / "runtime/chrome-for-testing/chrome-linux64/chrome"
    if not (binary.is_file() and chrome.is_file()):
        raise SystemExit("Install the Pool browser first with scripts/install-browser.sh")

    state = home / "state"
    profile = state / "profile"
    (home / "config.toml").write_text(
        f'chrome_path = {json.dumps(str(chrome))}\ncontrol = "pipe"\n'
        'install_agents = false\nstop_when_idle = true\n')
    env = dict(HOME=str(home), PATH=os.defpath, LANG="C.UTF-8", TERM="xterm-256color",
               HERDR_PLUGIN_STATE_DIR=str(state), HERDR_PLUGIN_CONFIG_DIR=str(home),
               HERDR_PLUGIN_ROOT=str(plugin))
    base = f"http://127.0.0.1:{server.server_port}"

    def browser(*args, owner="test:first"):
        return subprocess.check_output([binary, "--owner", owner, *args], env=env, timeout=30, text=True)

    def check(name, owner):
        browser("open", f"{base}/check/{name}", owner=owner)
        assert server.results.get(name) is True, f"{name}: cookie check failed"
        print(f"{name}: ok")

    try:
        browser("open", f"{base}/set")
        check("initial", "test:first")
        browser("stop")
        check("clean", "test:second")
        stop_with_sigterm(profile, chrome)
        check("term", "test:third")
        browser("stop")

        # A first launch after upgrading has no per-Space marker. The installer
        # remembers GNOME even if Core restarts with no desktop variables.
        marker = state / "gnome-libsecret"
        assert not marker.exists()
        desktop = home / ".local/share/herdr-pool-browser/gnome-session"
        desktop.mkdir(parents=True)
        cookies = profile / "Default/Cookies"
        before = cookies.stat()
        early = dict(env, DBUS_SESSION_BUS_ADDRESS=f"unix:path={home}/missing-bus")

        def guarded(name, launch_env):
            result = subprocess.run([binary, "--owner", "test:cold", "open", f"{base}/check/{name}"],
                                    env=launch_env, text=True, capture_output=True, timeout=10)
            assert result.returncode and "keyring" in result.stderr, result.stderr
            assert cookies.stat().st_mtime_ns == before.st_mtime_ns and name not in server.results
            print(f"{name}: unavailable keyring left the profile untouched")

        guarded("upgrade", early)
        assert not marker.exists()
        desktop.rmdir()
        guarded("session", dict(early, XDG_SESSION_DESKTOP="gnome"))
        marker.touch()
        guarded("restart", early)
    finally:
        browser("stop")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="pool-cold-start-") as directory, \
            http.server.ThreadingHTTPServer(("127.0.0.1", 0), CookieFixture) as server:
        server.results = {}
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            run(Path(directory).resolve(), server)
        finally:
            server.shutdown()
