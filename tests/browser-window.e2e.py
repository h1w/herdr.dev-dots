#!/usr/bin/env python3
"""Live Linux browser test, using a local page and a disposable Chrome profile.

Run after scripts/install-browser.sh. Default checks need no desktop or network.
"""
import argparse
import contextlib
import fcntl
import http.server
import json
import os
from pathlib import Path
import pty
import re
import select
import struct
import subprocess
import tempfile
import termios
import threading
import time


class Fixture(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/login":
            body = b"""<!DOCTYPE html><title>Login fixture</title>
            <form onsubmit="event.preventDefault(); if (this.email.value == 'tester@example.test'
              && this.pass.value == 'test-only:&amp;42' && this.otp.value == '615042') {
                document.title = 'Signed in'; this.replaceWith('Signed in') }">
              <input name="email" placeholder="Email">
              <input type="password" name="pass">
              <input autocomplete="one-time-code" name="otp" placeholder="Code">
              <button>Continue</button>
            </form>
            <a href="/detail" target="_blank">Details</a>
            <input id="unmarked"><input id="disabled" disabled>"""
        elif self.path == "/detail":
            body = b"""<!DOCTYPE html><title>Detail fixture</title><button>Details only</button>"""
        elif self.path == "/widgets" and self.server.widgets:
            # Only the providers' public testing keys. No real challenge or form submission.
            body = b"""<!DOCTYPE html><title>Test widgets</title><style>body{margin:0}</style>
            <script>
            function onGoogle(){document.body.dataset.google = 'ok'}
            function onCloudflare(){document.body.dataset.cloudflare = 'ok'}
            document.addEventListener('load', e => {
              if (e.target.matches?.('.g-recaptcha iframe[src*="/recaptcha/"]'))
                document.body.dataset.googleReady = 'yes'
            }, true)
            </script>
            <div class="g-recaptcha" data-sitekey="6LeIxAcTAAAAAJcZVRqyHh71UMIEGNQ_MXjiZKhI" data-callback="onGoogle"></div>
            <div class="cf-turnstile" data-sitekey="1x00000000000000000000AA" data-callback="onCloudflare"></div>
            <script src="https://www.google.com/recaptcha/api.js?hl=en" async defer></script>
            <script src="https://challenges.cloudflare.com/turnstile/v0/api.js" async defer></script>"""
        else:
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


def run(home, url, options):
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
    if options.no_vulkan:
        # A missing ICD must still leave usable, painted panes.
        env["VK_DRIVER_FILES"] = str(home / "missing-vulkan-driver.json")
    if options.window:
        env.update({k: os.environ[k] for k in ("DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR",
                                             "XAUTHORITY", "XDG_SESSION_TYPE", "DBUS_SESSION_BUS_ADDRESS")
                    if k in os.environ})
    (home / "config.toml").write_text(
        f'chrome_path = {json.dumps(str(chrome))}\ncontrol = "pipe"\n'
        'install_agents = false\nstop_when_idle = true\nview_renderer = "kitty"\n')

    def browser(*args, owner=first, stdin=None):
        return subprocess.check_output([binary, "--owner", owner, *args], env=env,
                                       input=stdin, timeout=30, text=True).strip()

    def targets():
        return json.loads((state / "state.json").read_text())["tabs"]

    def tabs(owner=first):
        return json.loads(browser("--json", "tabs", "--pool-tabs", owner=owner))

    def count_targets():
        return json.loads(browser("--json", "status"))["tabs"]

    def check_desktop():
        metrics = json.loads(browser("eval", """JSON.stringify({
          ua:navigator.userAgent, screen:[screen.width, screen.height], focus:document.hasFocus(),
          gl:!!document.createElement('canvas').getContext('webgl2')
        })"""))
        assert "HeadlessChrome" not in metrics["ua"] and "Chrome/" in metrics["ua"], metrics
        assert min(metrics["screen"]) > 1 and metrics["focus"], metrics
        if options.require_webgl:
            assert metrics["gl"], metrics
        return metrics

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
            observed = {owner: {"frames": output[owner].count(frame),
                                "url": expected[owner].encode() in output[owner]} for owner in pending}
            raise AssertionError(f"No live frame or URL, observed={observed}, tabs={tabs()}")

    def recover(mode=None):
        initial = count_targets()
        old = targets()
        # Browser.close drops the connection but retains the panes' leases.
        # Closing the panes themselves would intentionally release them.
        if mode:
            # Ctrl+E triggers the same action as the window button.
            os.write(views[first][0], b"\x05")
        else:
            browser("stop")
        wait_for_pages(pages, old)
        if mode:
            assert json.loads(browser("--json", "status"))["mode"] == mode
        assert count_targets() == initial, targets()
        for owner, address in pages.items():
            current = tabs(owner)
            assert [(t["owner"], t["url"], t["mine"]) for t in current] == [(owner, address, True)], current
            assert browser("eval", "document.visibilityState", owner=owner) == "visible"
            assert browser("eval", 'document.cookie.includes("fixture=active")', owner=owner) == "true"
            browser("click", "button", owner=owner)
            assert browser("eval", "document.querySelector('button').textContent", owner=owner) == "done"

    def check_tabs():
        master, view = views[first]
        base = url.split("/resume")[0]
        other = targets()[second]
        original = targets()[first]

        def wait_until(condition):
            # Keep draining Kitty data so the pane can redraw during the checks.
            deadline = time.monotonic() + 12
            received = bytearray()
            while time.monotonic() < deadline:
                assert view.poll() is None, view.returncode
                if select.select([master], [], [], 0.05)[0]:
                    received.extend(os.read(master, 65536))
                if condition(received):
                    return
            raise AssertionError(f"Tab change not visible, tabs={tabs()}")

        def active(index, count):
            snap = json.loads(browser("--json", "snapshot"))
            assert (snap["active_tab"], len(snap["tabs"])) == (index, count), snap["tabs"]
            return snap

        def key(data):
            os.write(master, data)

        def click(col, button=0):
            key(f"\x1b[<{button};{col};1M\x1b[<{button};{col};1m".encode())

        def bookmarks():
            return json.loads((state / "state.json").read_text()).get("bookmarks", [])

        browser("open", "--pool-tabs", "--new-tab", base + "/login")
        wait_until(lambda data: b"Login fixture" in data and b"Window test" in data
                   and (base + "/login").encode() in data)
        login = targets()[first]
        assert login not in (original, other)
        assert [t["mine"] for t in tabs()] == [False, True]
        assert [t["owner"] for t in tabs(second)] == [second]
        for action in ("tab", "close-tab"):
            result = subprocess.run([binary, "--owner", second, action, "--pool-tabs", "2"],
                                    env=env, capture_output=True, timeout=10)
            assert result.returncode != 0 and targets()[second] == other
        # A click in the first title must change the page seen by the orchestrator.
        click(4)
        wait_until(lambda _: targets()[first] == original)
        assert active(1, 2)["url"] == url
        assert "Active tab 1 of 2" in browser("snapshot")
        # Drag over "http" in the address, then copy via the terminal clipboard protocol.
        key(b"\x1b[<0;16;3M\x1b[<32;20;3M\x1b[<0;20;3m\x03")
        wait_until(lambda data: b"\x1b]52;c;aHR0cA==\x07" in data)
        key(b"\x04")  # Ctrl+D
        wait_until(lambda _: [b["url"] for b in bookmarks()] == [url])
        key(b"\x04")
        wait_until(lambda _: not bookmarks())
        # A command in the other direction must update the rendered address.
        browser("tab", "--pool-tabs", "2")
        wait_until(lambda data: (base + "/login").encode() in data)
        # Numeric IDs from the preceding tab must never receive a secret.
        stale = subprocess.run([binary, "--owner", first, "type", "--stdin", "--", "1"],
                               env=env, input=b"old-tab", capture_output=True, timeout=10)
        assert stale.returncode and b"old-tab" not in stale.stderr
        snap = active(2, 2)
        email, password, code = [str(x["ref"]) for x in snap["items"][:3]]
        browser("type", "--", email, "tester@example.test")
        disabled = subprocess.run([binary, "--owner", first, "type", "--stdin", "--", "#disabled"],
                                  env=env, input=b"wrong-field", capture_output=True, timeout=10)
        assert disabled.returncode and "wrong-field" not in browser("--json", "snapshot")
        browser("type", "--stdin", "--", "#unmarked", stdin="synthetic-code")
        assert "synthetic-code" not in browser("--json", "snapshot")
        browser("type", "--stdin", "--", "#unmarked", stdin="")
        assert browser("eval", 'document.querySelector("#unmarked").value === ""') == "true"
        for target, value in ((password, "test-only:&42"), (code, "615042")):
            response = browser("type", "--stdin", "--", target, stdin=value)
            assert value not in response and value not in browser("--json", "snapshot")
        browser("type", "--stdin", "--submit", "--", code, stdin="615042")
        assert "Signed in" in browser("text")
        # Real target=_blank links must become selectable in this pane only.
        browser("click", "a")
        wait_until(lambda data: b"Detail fixture" in data)
        assert [t["title"] for t in tabs()] == ["Window test", "Signed in", "Detail fixture"]
        click(52)
        wait_until(lambda _: targets()[first] not in (login, original))
        assert active(3, 3)["url"] == base + "/detail"
        assert "Details only" in browser("text")
        key(b"\x10")  # Ctrl+P
        wait_until(lambda _: targets()[first] == login)
        assert active(2, 3)["title"] == "Signed in"
        key(b"\x0e")  # Ctrl+N
        wait_until(lambda _: targets()[first] not in (login, original))
        key(b"\x17")  # Ctrl+W
        wait_until(lambda data: targets()[first] == login and (base + "/login").encode() in data)
        assert active(2, 2)["title"] == "Signed in"
        click(50)  # + after two 24-column tabs
        wait_until(lambda data: "\x1b]2;Browser · New tab\x07".encode() in data
                   and targets()[first] != login)
        blank = active(3, 3)
        assert blank["url"] == "about:blank" and blank["tabs"][-1] == "New tab"
        key(b"example.test/word\x17")  # Ctrl+W edits a nonempty address.
        wait_until(lambda data: b"example.test/" in re.sub(rb"\x1b\[[0-9;]*m", b"", data))
        assert active(3, 3)["url"] == "about:blank"
        click(71)  # × on the third tab
        wait_until(lambda _: targets()[first] == login)
        key(b"\x14")  # Ctrl+T while the pane has focus
        wait_until(lambda data: b"New tab" in data and targets()[first] != login)
        click(52, 1)  # middle click the blank tab
        wait_until(lambda _: targets()[first] == login)
        browser("close-tab", "--pool-tabs")
        wait_until(lambda _: targets()[first] == original)
        assert active(1, 1)["url"] == url
        assert targets()[second] == other
        assert len(tabs(second)) == 1
        print("Pane clicks, address selection, bookmarks, keyboard, CLI, popup, login, snapshots and owner isolation passed")

    def check_tab_recovery():
        extra = url.split("/resume")[0] + "/detail"
        # Repeatedly replace a freshly closed tab by a new target at the
        # same URL. Even if the title stays the same, the frame must be live.
        for attempt in range(4):
            if attempt:
                browser("close-tab", "--pool-tabs")
            browser("open", "--pool-tabs", "--new-tab", extra)
            wait_for_pages({first: extra}, {})
            assert [(t["url"], t["mine"]) for t in tabs()] == [(url, False), (extra, True)]
        old = targets()
        browser("stop")
        wait_for_pages({first: extra, second: pages[second]}, old)
        assert [(t["url"], t["mine"]) for t in tabs()] == [(url, False), (extra, True)], tabs()
        assert [t["url"] for t in tabs(second)] == [pages[second]]
        browser("close-tab", "--pool-tabs")
        wait_for_pages({first: url}, old)
        assert [t["url"] for t in tabs()] == [url]
        print("Active and background tabs survived a Chrome restart")

    def check_widgets():
        address = url.split("/resume")[0] + "/widgets"
        browser("open", address)
        wait_for_pages({first: address}, {})
        master = views[first][0]

        def wait_until(condition):
            end = time.monotonic() + 30
            while time.monotonic() < end:
                # Keep the view painting while waiting for the two external scripts.
                if select.select([master], [], [], 0.1)[0]:
                    os.read(master, 65536)
                if browser("eval", condition) == "true":
                    return
            raise AssertionError(f"Test widget did not become ready: {condition}")

        wait_until("document.body.dataset.cloudflare === 'ok' && document.body.dataset.googleReady === 'yes'")
        # A PTY click on the Google test checkbox in this fixed-size local fixture.
        os.write(master, b"\x1b[<0;4;7M\x1b[<0;4;7m")
        wait_until("document.body.dataset.google === 'ok'")
        print("Cloudflare Turnstile and Google reCAPTCHA test widgets reported success in the pane")

    try:
        with contextlib.ExitStack() as stack:
            def open_view(owner, address):
                browser("open", address, owner=owner)
                views[owner] = stack.enter_context(pane(binary, env, owner))
                pages[owner] = address
                wait_for_pages({owner: address}, {})

            open_view(first, url)
            metrics = check_desktop()
            print("Embedded Chrome", metrics["screen"], "WebGL 2", metrics["gl"])
            browser("eval", 'document.cookie="fixture=active;path=/";true')
            if options.window:
                recover("headed")
                window = check_desktop()
                assert metrics["ua"] == window["ua"], (metrics, window)
                recover("headless")  # legacy config name for the pane
                assert check_desktop()["ua"] == window["ua"]
                print("Window and pane share desktop Chrome and retained the session cookie")
            if options.widgets:
                check_widgets()
                browser("open", url)
                wait_for_pages({first: url}, {})
            recover()
            recover()
            open_view(second, url.replace("/resume", "/second"))
            check_tabs()
            check_tab_recovery()
            recover()
            browser("open", url, owner=second)
            pages[second] = url
            wait_for_pages({second: url}, {})
            recover()
            recover()
            browser("close-tab", "--pool-tabs", owner=second)
            assert [tab["url"] for tab in tabs(second)] == ["about:blank"]
            assert [tab["url"] for tab in tabs()] == [url]
        print("Browser panes recovered after six restarts, including two at the same URL")
    finally:
        browser("stop")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--window", action="store_true", help="also open a real Chrome window on the current display")
    graphics = parser.add_mutually_exclusive_group()
    graphics.add_argument("--require-webgl", action="store_true", help="require working WebGL 2 in Chrome")
    graphics.add_argument("--no-vulkan", action="store_true", help="exercise the pane without an installed Vulkan driver")
    parser.add_argument("--widgets", action="store_true", help="load Google's and Cloudflare's public test widgets online")
    options = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="pool-window-") as directory, \
            http.server.ThreadingHTTPServer(("127.0.0.1", 0), Fixture) as server:
        server.widgets = options.widgets
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            run(Path(directory), f"http://127.0.0.1:{server.server_port}/resume?x=3#page", options)
        finally:
            server.shutdown()
