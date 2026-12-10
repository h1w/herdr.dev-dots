#!/usr/bin/env python3
"""Verify CLI -> disk -> running router, using only a local fake provider.

Run after building the CLI and router and pass their executable paths.
"""

import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def main(pool, router):
    entered_first = threading.Event()
    release_first = threading.Event()
    calls = []

    class Upstream(BaseHTTPRequestHandler):
        def do_POST(self):
            payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            model = payload["model"]
            calls.append((model, payload.get("reasoning_effort"), self.headers["Authorization"]))
            if model == "first":
                entered_first.set()
                if not release_first.wait(12):
                    self.send_error(504)
                    return
                self.send_error(503)
                return
            body = json.dumps({"model": model, "choices": []}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, fmt, *args):
            pass

    upstream = ThreadingHTTPServer(("127.0.0.1", 0), Upstream)
    threading.Thread(target=upstream.serve_forever, daemon=True).start()
    try:
        with tempfile.TemporaryDirectory() as tmp, ThreadPoolExecutor(max_workers=1) as executor:
            config = Path(tmp, "config")
            config.mkdir()
            config.joinpath("hindsight-api-providers.json").write_text(json.dumps({"providers": [{
                "id": "test-provider",
                "label": "Test Provider",
                "base_url": f"http://127.0.0.1:{upstream.server_port}/v1",
                "reasoning_format": "openai",
                "models": [
                    {"id": "first", "reasoning_levels": ["medium"]},
                    {"id": "old-backup"},
                    {"id": "new-first", "reasoning_levels": ["high"]},
                ],
            }]}))
            env = dict(os.environ, HOME=tmp, HERDR_POOL_CONFIG_DIR=str(config),
                       HERDR_POOL_DATA_DIR=str(Path(tmp, "data")))
            for name in ("OPENROUTER_API_KEY", "OPENCODE_ROUTER_MODELS"):
                env.pop(name, None)

            def cli(*args, stdin=None, expect=True):
                result = subprocess.run([pool, *args], input=stdin, env=env, text=True,
                                        capture_output=True, timeout=10)
                assert (result.returncode == 0) == expect, (args, result.stderr)
                assert "fixture-secret" not in result.stdout, "CLI exposed a key"
                return json.loads(result.stdout) if expect else result.stderr

            assert cli("api-keys", "providers") == {
                "providers": [
                    {"id": "google-ai-studio", "label": "Google AI Studio"},
                    {"id": "test-provider", "label": "Test Provider"},
                ],
            }
            cli("api-keys", "test-provider", "add", "--stdin", stdin="fixture-secret\n")
            google = cli("api-keys", "google-ai-studio", "add", "--stdin", stdin="fixture-secret\n")
            assert google["added"]["id"] == "gai-1"
            config.joinpath("google-ai-studio-models.json").write_text(json.dumps([
                {"id": "google/gemini-text", "name": "Gemini Text"},
            ]))
            original = cli("router", "models")
            assert original["revision"] == 0 and len(original["entries"]) == 19
            assert any(p["id"] == "test-provider" and p["available"] for p in original["providers"])
            studio = next(p for p in original["providers"] if p["id"] == "google-ai-studio")
            assert studio["available"] and studio["models"] == [{"id": "gemini-text", "name": "Gemini Text"}]

            def entry(model, enabled=True, effort=""):
                return dict(id=model, model=model, enabled=enabled, provider="test-provider", effort=effort)

            def save(revision, entries, expect=True):
                return cli("router", "set-models", f"--revision={revision}",
                           f"--entries-json={json.dumps(entries)}", expect=expect)

            first = entry("first", effort="medium")
            backup = entry("old-backup")
            new = entry("new-first", effort="high")
            rev = save(0, [first, backup])["revision"]

            with socket.socket() as reserve:
                reserve.bind(("127.0.0.1", 0))
                address = f"127.0.0.1:{reserve.getsockname()[1]}"
            url = "http://" + address
            request_body = json.dumps({"model": "opencode-free-pool", "messages": [
                {"role": "user", "content": "test"}
            ]}).encode()

            def api(path, body=None, timeout=4):
                request = urllib.request.Request(url + path, data=body)
                with urllib.request.urlopen(request, timeout=timeout) as response:
                    return json.load(response)

            with subprocess.Popen([router], env=dict(env, LISTEN_ADDR=address),
                                  stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True) as process:
                try:
                    for _ in range(60):
                        try:
                            status = api("/status")
                            break
                        except urllib.error.URLError:
                            if process.poll() is not None:
                                raise AssertionError(process.stderr.read())
                            time.sleep(0.05)
                    else:
                        raise AssertionError("router did not start")
                    assert status["model_priority_revision"] == rev
                    pending = executor.submit(api, "/v1/chat/completions", request_body, 12)
                    assert entered_first.wait(4), "initial request did not reach first model"
                    changed = save(rev, [new, first])["revision"]
                    save(rev, [backup], expect=False)
                    assert api("/v1/chat/completions", request_body)["model"] == "new-first"
                    assert api("/status")["model_priority_revision"] == changed
                    release_first.set()
                    assert pending.result()["model"] == "old-backup"
                    emptied = save(changed, [])["revision"]
                    assert api("/status")["model_priority_revision"] == emptied
                    try:
                        api("/v1/chat/completions", request_body)
                    except urllib.error.HTTPError as error:
                        assert error.code == 503, error.code
                    else:
                        raise AssertionError("an explicit empty list must not fall through to legacy defaults")
                    assert calls == [
                        ("first", "medium", "Bearer fixture-secret"),
                        ("new-first", "high", "Bearer fixture-secret"),
                        ("old-backup", None, "Bearer fixture-secret"),
                    ], calls
                finally:
                    release_first.set()
                    if process.poll() is None:
                        process.terminate()
                        try:
                            process.wait(3)
                        except subprocess.TimeoutExpired:
                            process.kill()
    finally:
        upstream.shutdown()
        upstream.server_close()
    print("Hindsight priority integration passed: migration, credential lookup, live edits, in-flight fallback, CAS, and explicit empty list")


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit(f"usage: {sys.argv[0]} <herdr-pool> <opencode-router>")
    main(*(str(Path(path).resolve()) for path in sys.argv[1:]))
