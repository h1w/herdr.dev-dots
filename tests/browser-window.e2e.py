#!/usr/bin/env python3
"""Live Linux browser test, using a local page and a disposable Chrome profile.

Run after scripts/install-browser.sh. No desktop, account or model is needed.
"""
import contextlib
import fcntl
import http.server
import json
import os
from pathlib import Path
import pty
import select
import struct
import subprocess
import tempfile
import termios
import threading
import time


class Fixture(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = b"""<!DOCTYPE html><title>Window test</title>
        <button onclick="this.textContent='done'">Click here</button>"""
        self.send_response(200)
        self.send_header("Content-Type", "text/html")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


@contextlib.contextmanager
def pane(binary, env, owner):
    master, slave = pty.openpty()
    view = None
    try:
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 30, 100, 800, 540))
        view = subprocess.Popen([binary, "--owner", owner, "view", "--close-on-exit"],
                                stdin=slave, stdout=slave, env=env, start_new_session=True)
        yield master, view
    finally:
        if view and view.poll() is None:
            os.write(master, b"\x11")
            try:
                view.wait(timeout=5)
            except subprocess.TimeoutExpired:
                view.terminate()
                view.wait(timeout=5)
        os.close(slave)
        os.close(master)


def run(home, url):
    root = Path.home() / ".local/share/herdr-pool-browser"
    plugin = root / "plugin"
    binary = plugin / "target/release/herdr-web-browser"
    chrome = root / "runtime/chrome-for-testing/chrome-linux64/chrome"
    if not (binary.is_file() and chrome.is_file()):
        raise SystemExit("Install the Pool browser first with scripts/install-browser.sh")
    first, second = "test:first", "test:second"
    state = home / "state"
    env = dict(HOME=str(home), PATH=os.defpath, LANG="C.UTF-8", TERM="xterm-256color",
               HERDR_PLUGIN_STATE_DIR=str(state), HERDR_PLUGIN_CONFIG_DIR=str(home),
               HERDR_PLUGIN_ROOT=str(plugin))
    (home / "config.toml").write_text(
        f'chrome_path = {json.dumps(str(chrome))}\ncontrol = "pipe"\n'
        'install_agents = false\nstop_when_idle = true\nview_renderer = "kitty"\n')

    def browser(*args, owner=first):
        return subprocess.check_output([binary, "--owner", owner, *args], env=env,
                                       timeout=30, text=True).strip()

    def targets():
        return json.loads((state / "state.json").read_text())["tabs"]

    def tabs():
        return json.loads(browser("--json", "tabs"))

    views = {}
    pages = {}

    def wait_for_pages(expected, previous):
        # Drain both terminals. A title alone does not mean Chrome is painting.
        # Kitty image placements for the page use alternating IDs 4711/4712.
        frame = b"\x1b_Ga=p,i=471"
        output = {owner: b"" for owner in expected}
        pending = set(expected)
        deadline = time.monotonic() + 15
        while pending and time.monotonic() < deadline:
            ready, _, _ = select.select([fd for fd, _ in views.values()], [], [], 0.1)
            for owner, (master, view) in views.items():
                if view.poll() is not None:
                    raise AssertionError(f"Browser pane exited with {view.returncode}")
                if master not in ready:
                    continue
                data = os.read(master, 65536)
                if owner not in pending or targets().get(owner) == previous.get(owner):
                    continue
                output[owner] = (output[owner] + data)[-500000:]
                if expected[owner].encode() in output[owner] and frame in output[owner]:
                    pending.remove(owner)
        if pending:
            raise AssertionError(f"No live frame or URL for {pending}, tabs={tabs()}")

    def recover():
        initial = len(tabs())
        old = targets()
        # Browser.close drops the connection but retains the panes' leases.
        # Closing the panes themselves would intentionally release them.
        browser("stop")
        wait_for_pages(pages, old)
        current = tabs()
        assert len(current) == initial, current
        for owner, address in pages.items():
            assert [t["url"] for t in current if t["owner"] == owner] == [address], current
            assert browser("eval", "document.visibilityState", owner=owner) == "visible"
            assert browser("eval", 'document.cookie.includes("fixture=active")', owner=owner) == "true"
            browser("click", "button", owner=owner)
            assert browser("eval", "document.querySelector('button').textContent", owner=owner) == "done"

    try:
        with contextlib.ExitStack() as stack:
            def open_view(owner, address):
                browser("open", address, owner=owner)
                views[owner] = stack.enter_context(pane(binary, env, owner))
                pages[owner] = address
                wait_for_pages({owner: address}, {})

            open_view(first, url)
            browser("eval", 'document.cookie="fixture=active;path=/";true')
            recover()
            recover()
            open_view(second, url.replace("/resume", "/second"))
            recover()
            browser("open", url, owner=second)
            pages[second] = url
            wait_for_pages({second: url}, {})
            recover()
            recover()
        print("Browser panes recovered after five restarts, including two at the same URL")
    finally:
        browser("stop")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="pool-window-") as directory, \
            http.server.ThreadingHTTPServer(("127.0.0.1", 0), Fixture) as server:
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            run(Path(directory), f"http://127.0.0.1:{server.server_port}/resume?x=3#page")
        finally:
            server.shutdown()
