#!/usr/bin/env python3
"""Verify CLI -> disk -> running router, using only a local fake provider.

Run after building the CLI and router and pass their executable paths.
Add --opencode to also exercise a native, sandboxed OpenCode v2 installation.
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


def main(pool, router, check_opencode=False):
    entered_first = threading.Event()
    release_first = threading.Event()
    calls = []
    catalog_auth = []
    discovered = "vendor/Model:discovered"

    class Upstream(BaseHTTPRequestHandler):
        def do_GET(self):
            assert self.path == "/v1/models", self.path
            catalog_auth.append(self.headers["Authorization"])
            body = json.dumps({"object": "list", "data": [{"id": discovered, "object": "model"}]}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(body)

        def do_POST(self):
            assert self.path == "/v1/chat/completions", self.path
            payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            model = payload["model"]
            calls.append((model, payload.get("reasoning_effort"), self.headers["Authorization"]))
            if model == "limited" and self.headers["Authorization"] == "Bearer fixture-manual-key":
                self.send_response(429)
                self.send_header("Retry-After", "90")
                self.end_headers()
                return
            if model == "first":
                entered_first.set()
                if not release_first.wait(12):
                    self.send_error(504)
                    return
                self.send_error(503)
                return
            if payload.get("stream"):
                base = {"id": "chatcmpl-fixture", "object": "chat.completion.chunk", "model": model, "created": 1}
                chunks = [
                    {"delta": {"role": "assistant", "content": "MANUAL_MODEL_OK"}, "finish_reason": None},
                    {"delta": {}, "finish_reason": "stop"},
                ]
                body = "".join(
                    f"data: {json.dumps(dict(base, choices=[dict(chunk, index=0)]))}\n\n"
                    for chunk in chunks
                ).encode() + b"data: [DONE]\n\n"
            else:
                body = json.dumps({"model": model, "choices": []}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream" if payload.get("stream") else "application/json")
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
                       HERDR_POOL_DATA_DIR=str(Path(tmp, "data")), HERDR_POOL_DISABLE_HINDSIGHT="1")
            for name in ("OPENROUTER_API_KEY", "OPENCODE_ROUTER_MODELS", "HERDR_POOL_SPACE",
                         "HERDR_POOL_SPACE_ID", "HERDR_POOL_SESSION_ID", "HC_TERMINAL_ID"):
                env.pop(name, None)

            def cli(*args, stdin=None, expect=True):
                result = subprocess.run([pool, *args], input=stdin, env=env, text=True,
                                        capture_output=True, timeout=10)
                assert (result.returncode == 0) == expect, (args, result.stderr)
                for secret in ("fixture-secret", "fixture-manual-key", "fixture-extra-key"):
                    assert secret not in (result.stdout + result.stderr), "CLI exposed a key"
                return json.loads(result.stdout) if expect else result.stderr

            providers = {p["id"]: p for p in cli("api-keys", "providers")["providers"]}
            assert providers["google-ai-studio"]["label"] == "Google AI Studio"
            assert providers["test-provider"]["label"] == "Test Provider"
            assert providers["test-provider"]["base_url"] == f"http://127.0.0.1:{upstream.server_port}/v1"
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

                    base_url = f"http://127.0.0.1:{upstream.server_port}/v1"
                    added = cli("api-keys", "add-provider", "--label=Manual API", f"--base-url={base_url}")
                    provider = added["provider"]["id"]
                    assert added["provider"]["base_url"] == base_url
                    assert added["config"]["keys"] == [] and "added" not in added["config"]
                    assert not config.joinpath(f"{provider}.json").exists()
                    assert cli("api-keys", provider, "list")["keys"] == []
                    assert added["config"]["pool_herdr_enabled"] is True
                    cli("api-keys", provider, "pool-herdr", "--enabled=false")
                    assert cli("api-keys", provider, "list")["pool_herdr_enabled"] is False
                    empty_catalog = next(p for p in cli("router", "models")["providers"] if p["id"] == provider)
                    assert not empty_catalog["available"]
                    first_key = cli("api-keys", provider, "add", "--stdin", stdin="fixture-manual-key\n")["added"]
                    assert first_key["enabled"] and first_key["pool_mode"] == "pool" and not first_key.get("allow_herdr")
                    resumed = cli("api-keys", provider, "pool-herdr", "--enabled=true")["keys"][0]
                    assert resumed["enabled"] and resumed["allow_herdr"] and not resumed.get("manual_only")
                    key = first_key["id"]
                    extra = cli("api-keys", provider, "add", "--stdin", stdin="fixture-extra-key\n")
                    extra_key = extra["added"]["id"]
                    cli("api-keys", provider, "set", extra_key, "--enabled=false")
                    model = "vendor/Model:manual"
                    cli("api-keys", provider, "add-model", f"--id={model}")
                    assert cli("api-keys", "providers")["custom_model_discovery"] is True
                    assert cli("api-keys", provider, "models", key)["models"] == 1
                    assert catalog_auth == ["Bearer fixture-manual-key"]
                    catalog = next(p for p in cli("router", "models")["providers"] if p["id"] == provider)
                    assert catalog["available"] and {m["id"] for m in catalog["models"]} == {model, discovered}, catalog

                    # The worker account and the Hindsight route use the same
                    # credential but their opt-in switches are independent.
                    worker_id = f"{provider}/{discovered}"
                    status = cli("set", key, "--allow-herdr=true", f"--enable-model={worker_id}")
                    account = next(a for a in status["accounts"] if a["id"] == key)
                    assert account["allow_herdr"] and account["harness"] == "opencode"
                    assert worker_id in account["enabled_models"]
                    assert {m["id"] for m in account["catalog_models"]} == {worker_id, f"{provider}/{model}"}
                    revision = save(emptied, [dict(id="manual", model=model, enabled=True, provider=provider)])["revision"]
                    assert api("/v1/chat/completions", request_body)["model"] == model
                    assert calls[-1] == (model, None, "Bearer fixture-manual-key")
                    revision = save(revision, [dict(id="discovered", model=discovered, enabled=True, provider=provider)])["revision"]
                    assert api("/v1/chat/completions", request_body)["model"] == discovered
                    cli("api-keys", provider, "set", key, "--enabled=false")
                    account = next(a for a in cli("status")["accounts"] if a["id"] == key)
                    assert account["allow_herdr"], account
                    hit_count = len(calls)
                    try:
                        api("/v1/chat/completions", request_body)
                    except urllib.error.HTTPError as error:
                        assert error.code == 503, error.code
                    else:
                        raise AssertionError("a Herdr-only API key must not serve Hindsight")
                    assert len(calls) == hit_count
                    if check_opencode:
                        workspace = Path(tmp, "opencode-smoke")
                        workspace.mkdir()
                        cli("profile", "add", "opencode", "smoke", "--sandbox-proxy=direct")
                        cli("space", "set", str(workspace), "--jev-auto-select=false", "--network-mode=host",
                            "--sandbox-proxy=direct", "--use-default-accounts=false", f"--allowed-accounts={key}")
                        run = subprocess.run([pool, "run", "--profile=opencode/smoke", "--account=auto",
                                              f"--space={workspace}", f"--cwd={workspace}", f"--model={worker_id}",
                                              "--autonomous=false", "--task=Reply with a short greeting."],
                                             env=env, stdin=subprocess.DEVNULL, capture_output=True,
                                             text=True, timeout=70)
                        assert "fixture-manual-key" not in run.stdout + run.stderr
                        assert run.returncode == 0, (run.stdout, run.stderr)
                        assert "MANUAL_MODEL_OK" in run.stdout, (run.stdout, run.stderr)
                        assert len(calls) > hit_count
                        assert all(call == (discovered, None, "Bearer fixture-manual-key") for call in calls[hit_count:])
                        print("Native OpenCode called the discovered model using the custom base URL and key")

                    # Hindsight can opt into a Separate key. An actual 429 from
                    # it reaches Pool status and is skipped on the next call.
                    cli("api-keys", provider, "add-model", "--id=limited")
                    cli("api-keys", provider, "set", key, "--pool-mode=separate", "--enabled=true")
                    save(revision, [dict(id="limited", model="limited", enabled=True, provider=provider)])
                    before_limit = len(calls)
                    for _ in range(2):
                        try:
                            api("/v1/chat/completions", request_body)
                        except urllib.error.HTTPError as error:
                            assert error.code == 503, error.code
                        else:
                            raise AssertionError("an exhausted key should not generate responses")
                    assert len(calls) == before_limit + 1 and calls[-1][0] == "limited"
                    account = next(a for a in cli("status")["accounts"] if a["id"] == key)
                    blocked = account["model_cooldowns"][f"{provider}/limited"]
                    assert account["manual_only"] and "429" in blocked["reason"] and blocked["reset_time"]
                    cli("api-keys", provider, "set", extra_key, "--pool-mode=off", "--enabled=true")
                    assert api("/v1/chat/completions", request_body)["model"] == "limited"
                    assert calls[-1] == ("limited", None, "Bearer fixture-extra-key")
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
    print("Hindsight priority integration passed, including custom API discovery, manual models and independent key access")


if __name__ == "__main__":
    if len(sys.argv) not in (3, 4) or (len(sys.argv) == 4 and sys.argv[3] != "--opencode"):
        sys.exit(f"usage: {sys.argv[0]} <herdr-pool> <opencode-router> [--opencode]")
    main(*(str(Path(path).resolve()) for path in sys.argv[1:3]), check_opencode=len(sys.argv) == 4)
