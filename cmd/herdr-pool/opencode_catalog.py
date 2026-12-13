"""Read a cold OpenCode v2 catalog inside the worker's preflight sandbox."""

import base64
import contextlib
import http.client
import json
import os
import secrets
import signal
import subprocess
import sys
import time
import urllib.parse


def valid_id(value):
    return isinstance(value, str) and bool(value)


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


def catalog(port, password, requested):
    target, _, variant = requested.strip().partition("#")
    variant = variant.strip()
    auth = base64.b64encode(("opencode:" + password).encode()).decode()
    headers = {"Authorization": "Basic " + auth}
    # A new standalone CLI starts a new server. Poll the same process, in
    # the same workspace. Another provider can publish its models first.
    deadline = time.monotonic() + 5
    delay = 0.05
    models = None
    while (remaining := deadline - time.monotonic()) > 0:
        try:
            models = read_models(port, headers, remaining)
        except TimeoutError:
            if models is None:
                raise
            break  # Keep the last catalog for the exact rejection reason.
        if any(
            m["enabled"] and m["providerID"] + "/" + m["id"] == target
            and (variant in ("", "default") or any(v["id"] == variant for v in m["variants"]))
            for m in models
        ):
            break
        time.sleep(min(delay, max(0, deadline - time.monotonic())))
        delay = min(delay * 2, 0.4)
    return models


def startup_timeout(*_):
    raise TimeoutError("OpenCode did not publish its local endpoint")


def main():
    # A unique, short-lived, loopback-only server. Never attach to a user's
    # running service. Closing stdin shuts down OpenCode's stdio server.
    password = secrets.token_urlsafe(32)
    child = subprocess.Popen(
        [sys.argv[1], "serve", "--stdio", "--hostname", "127.0.0.1", "--port", "0"],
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
        print(json.dumps({"data": catalog(url.port, password, sys.argv[2])}))
    finally:
        child.stdin.close()
        try:
            child.wait(timeout=2)
        except subprocess.TimeoutExpired:
            child.kill()
            child.wait()


if __name__ == "__main__":
    try:
        main()
    except (OSError, http.client.HTTPException, RuntimeError):
        sys.exit("OpenCode's private model API is unavailable")
    except (KeyError, TypeError, ValueError):
        sys.exit("Invalid response from OpenCode's private model API")
