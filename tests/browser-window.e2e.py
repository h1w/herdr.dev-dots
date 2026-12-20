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
import select
import struct
import subprocess
import tempfile
import termios
import threading
import time


class Fixture(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/widgets" and self.server.widgets:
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

    def browser(*args, owner=first):
        return subprocess.check_output([binary, "--owner", owner, *args], env=env,
                                       timeout=30, text=True).strip()

    def targets():
        return json.loads((state / "state.json").read_text())["tabs"]

    def tabs():
        return json.loads(browser("--json", "tabs"))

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
            raise AssertionError(f"No live frame or URL for {pending}, tabs={tabs()}")

    def recover(mode=None):
        initial = len(tabs())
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
        current = tabs()
        assert len(current) == initial, current
        for owner, address in pages.items():
            assert [t["url"] for t in current if t["owner"] == owner] == [address], current
            assert browser("eval", "document.visibilityState", owner=owner) == "visible"
            assert browser("eval", 'document.cookie.includes("fixture=active")', owner=owner) == "true"
            browser("click", "button", owner=owner)
            assert browser("eval", "document.querySelector('button').textContent", owner=owner) == "done"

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
        os.write(master, b"\x1b[<0;4;5M\x1b[<0;4;5m")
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
