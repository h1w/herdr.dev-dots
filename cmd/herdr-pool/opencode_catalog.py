"""Probe or warm a private OpenCode v2 server inside the worker sandbox."""

import base64
import contextlib
import http.client
import json
import os
import secrets
import signal
import subprocess
import sys
import threading
import time
import urllib.parse

DEFAULT_CATALOG_TIMEOUT = 5


class WarmFailure(Exception):
    pass


def valid_text(value):
    clean = "".join(ch if 32 <= ord(ch) < 127 else "?" for ch in str(value))
    return clean[:128]


def valid_id(value):
    return isinstance(value, str) and bool(value)


def requested_model(requested):
    target, _, variant = requested.strip().partition("#")
    return target.strip(), variant.strip()


def model_ready(models, requested):
    target, variant = requested_model(requested)
    return any(
        m["enabled"] and m["providerID"] + "/" + m["id"] == target
        and (variant in ("", "default") or any(v["id"] == variant for v in m["variants"]))
        for m in models or []
    )


def read_models(port, headers, timeout):
    with contextlib.closing(http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)) as client:
        client.request("GET", "/api/model", headers=headers)
        reply = client.getresponse()
        if reply.status != 200:
            raise RuntimeError("model list returned HTTP %d" % reply.status)
        data = json.load(reply)["data"]
    if not isinstance(data, list):
        raise ValueError("invalid catalog")

    # Ignore incomplete entries during activation. Provider settings and HTTP
    # headers must never be copied into the parent process.
    models = []
    for m in data:
        if not isinstance(m, dict) or not valid_id(m.get("id")) or not valid_id(m.get("providerID")):
            continue
        variants = m.get("variants") or []
        if not isinstance(m.get("enabled"), bool) or not isinstance(variants, list):
            continue
        models.append({
            "id": m["id"], "providerID": m["providerID"], "enabled": m["enabled"],
            "variants": [{"id": v["id"]} for v in variants if isinstance(v, dict) and valid_id(v.get("id"))],
        })
    return models


def catalog(port, password, requested, timeout=DEFAULT_CATALOG_TIMEOUT):
    auth = base64.b64encode(("opencode:" + password).encode()).decode()
    headers = {"Authorization": "Basic " + auth}
    # Provider plugins populate a fresh server's catalog asynchronously.
    # Poll the same process, in the same workspace; another provider can
    # publish its models first.
    deadline = time.monotonic() + timeout
    delay = 0.05
    models = None
    while (remaining := deadline - time.monotonic()) > 0:
        try:
            models = read_models(port, headers, remaining)
        except TimeoutError:
            if models is None:
                raise
            break  # Keep the last catalog for the exact rejection reason.
        if model_ready(models, requested):
            break
        time.sleep(min(delay, max(0, deadline - time.monotonic())))
        delay = min(delay * 2, 0.4)
    return models


def startup_timeout(*_):
    raise TimeoutError("OpenCode did not publish its local endpoint")


def discard_output(stream):
    # The server keeps stdout open for the lifetime of its ownership lease.
    # Drain it in fixed-size chunks so a long TUI session cannot accumulate it.
    while True:
        try:
            chunk = os.read(stream.fileno(), 65536)
        except OSError:
            return
        if not chunk:
            return


@contextlib.contextmanager
def private_server(binary, password):
    # A unique, short-lived, loopback-only server. Never attach to a user's
    # running service. Closing stdin shuts down OpenCode's stdio server.
    child = subprocess.Popen(
        [binary, "serve", "--stdio", "--hostname", "127.0.0.1", "--port", "0"],
        env=dict(os.environ, OPENCODE_PASSWORD=password),
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
    )
    try:
        signal.signal(signal.SIGALRM, startup_timeout)
        signal.alarm(10)
        try:
            line = child.stdout.readline(4096)
        finally:
            signal.alarm(0)
        if not line:
            raise RuntimeError("OpenCode exited before publishing its local endpoint")
        url = urllib.parse.urlsplit(json.loads(line)["url"])
        if url.scheme != "http" or url.hostname != "127.0.0.1" or not url.port:
            raise ValueError("invalid local endpoint")
        threading.Thread(target=discard_output, args=(child.stdout,), daemon=True).start()
        yield url.port
    finally:
        try:
            child.stdin.close()
        except OSError:
            pass
        try:
            child.wait(timeout=2)
        except subprocess.TimeoutExpired:
            child.kill()
            child.wait()


def preflight(binary, requested):
    password = secrets.token_urlsafe(32)
    with private_server(binary, password) as port:
        models = catalog(port, password, requested)
        print(json.dumps({"data": models}))
    return 0


def warm(binary, requested, tui_args):
    password = secrets.token_urlsafe(32)
    with private_server(binary, password) as port:
        models = catalog(port, password, requested)
        if not model_ready(models, requested):
            raise WarmFailure("OpenCode did not publish %s in its TUI server catalog" % valid_text(requested))
        url = "http://127.0.0.1:%d" % port
        env = dict(os.environ, OPENCODE_PASSWORD=password)
        tui = None
        try:
            # The TUI inherits this process's PTY and talks only to the warm
            # server. No signal forwarding: PTY Ctrl+C already reaches the TUI
            # as input, and external termination ends the sandbox namespace.
            tui = subprocess.Popen([binary, "--server", url] + list(tui_args), env=env)
            code = tui.wait()
            return code if code >= 0 else 128 - code
        finally:
            if tui is not None and tui.poll() is None:
                tui.terminate()
                try:
                    tui.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    tui.kill()
                    tui.wait()


def warm_mode_requested():
    return len(sys.argv) >= 5 and sys.argv[3] == "--warm" and sys.argv[4] == "--"


def main():
    if warm_mode_requested():
        return warm(sys.argv[1], sys.argv[2], sys.argv[5:])
    return preflight(sys.argv[1], sys.argv[2])


if __name__ == "__main__":
    try:
        code = main()
    except WarmFailure as failure:
        sys.stderr.write("OpenCode warm start: %s\n" % valid_text(failure))
        code = 1
    except (OSError, http.client.HTTPException, RuntimeError):
        if warm_mode_requested():
            sys.stderr.write("OpenCode warm start: private server unavailable\n")
            code = 1
        else:
            sys.exit("OpenCode's private model API is unavailable")
    except (KeyError, TypeError, ValueError):
        if warm_mode_requested():
            sys.stderr.write("OpenCode warm start: invalid response from the private server\n")
            code = 1
        else:
            sys.exit("Invalid response from OpenCode's private model API")
    sys.exit(code)
