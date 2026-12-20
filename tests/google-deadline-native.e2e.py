#!/usr/bin/env python3
"""Exercise installed OpenCode through herdr-pool against a local Gemini fixture.

Usage: python3 tests/google-deadline-native.e2e.py [--scenario NAME] [path-to-opencode]

Run on Linux with Go, Bubblewrap and OpenCode installed. Fake Google keys,
a fake JEV endpoint and a loopback Gemini API are used. No login, host
profiles or live provider access are needed. If nested Bubblewrap is blocked,
run the test from the host.
"""

import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import select
import shutil
import socket
import subprocess
import tempfile
import threading
import time

ROOT = Path(__file__).resolve().parents[1]
MODEL_ID, OTHER_MODEL_ID = "google/gemini-test", "google/gemini-other"
RAW_MODEL, MODEL_CHOICE = "gemini-test", "opencode::google/gemini-test"
JEV_TOKEN = "fixture-no-remote-key"
TASK = "Reply with a short message without using tools."
FIXTURE_SLOW_KEY = "fixture-only-google-slow-key"
FIXTURE_KEY_A, FIXTURE_KEY_B = "fixture-only-google-key-a", "fixture-only-google-key-b"
SLOW_REPLY, FAST_REPLY, TITLE_REPLY = "GOOGLE_SLOW_REPLY_247", "GOOGLE_FAST_REPLY_918", "Fixture Google title"

# The old gateway canceled every attempt after 60 s. Wait past that limit so
# the regression distinguishes the extended per-key window from the old one.
SLOW_DELAY, FIRST_KEY_MIN_HOLD = 65, 110
RUN_TIMEOUTS = {"slow": 150, "failover": 300, "budget": 310, "outage": 90}


def write(path, obj):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(obj))


class FixtureServer(ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, address):
        super().__init__(address, Fixture)
        self.lock, self.stop_event = threading.Lock(), threading.Event()
        self.scenario, self.allowed = "slow", set()
        self.calls, self.criteria = [], {}

    def begin(self, scenario, keys):
        with self.lock:
            self.scenario, self.allowed = scenario, set(keys)
            self.calls, self.criteria = [], {}

    def snapshot(self, settle=0):
        deadline = time.monotonic() + settle
        while settle and time.monotonic() < deadline:
            with self.lock:
                if all(c["outcome"] != "pending" for c in self.calls):
                    break
            time.sleep(0.05)
        with self.lock:
            return ([{k: v for k, v in c.items() if k != "body"} for c in self.calls],
                    [c["body"] for c in self.calls])


class Fixture(BaseHTTPRequestHandler):

    def log_message(self, *_):
        pass

    def send_body(self, data, kind="application/json", status=200):
        raw = data.encode() if isinstance(data, str) else json.dumps(data).encode()
        self.send_response(status)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)
        self.wfile.flush()

    def send_gemini(self, reply):
        def candidate(text, finish=None):
            part = {"content": {"role": "model", "parts": [{"text": text}]}, "index": 0}
            return part | ({"finishReason": finish} if finish else {})
        usage = {"promptTokenCount": 12, "candidatesTokenCount": 3, "totalTokenCount": 15}
        if ":streamGenerateContent" in self.path:
            events = ({"candidates": [candidate(reply)], "modelVersion": RAW_MODEL},
                      {"candidates": [candidate("", "STOP")], "usageMetadata": usage,
                       "modelVersion": RAW_MODEL})
            return self.send_body("".join(f"data: {json.dumps(e)}\n\n" for e in events),
                                  "text/event-stream")
        self.send_body({"candidates": [candidate(reply, "STOP")], "usageMetadata": usage,
                        "modelVersion": RAW_MODEL})

    def answer_systemone(self, request):
        answers = {}
        with self.server.lock:
            for name, question in request.get("questions", {}).items():
                criteria = self.server.criteria[name] = question.get("criteria") or {}
                preferred = MODEL_CHOICE if name == "model" else "opencode/developer"
                choice = preferred if preferred in criteria else next(iter(criteria), "")
                answers[name] = {"type": "choice", "confidence": 1, "choice": choice}
        self.send_body({"answers": answers})

    def client_gone(self, timeout):
        if self.server.stop_event.is_set():
            return True
        try:
            return (bool(select.select([self.connection], [], [], timeout)[0]) and
                    self.connection.recv(1, socket.MSG_PEEK) == b"")
        except OSError:
            return True

    def wait_client(self, deadline):
        while time.monotonic() < deadline and not self.server.stop_event.is_set():
            remaining = deadline - time.monotonic()
            if remaining > 0 and self.client_gone(min(0.2, remaining)):
                return True
        return False

    def end_call(self, record, outcome):
        with self.server.lock:
            record.update(outcome=outcome, ended=time.monotonic())

    def add_call(self, kind, secret, raw, mode):
        record = {"key": secret, "kind": kind, "mode": mode, "path": self.path, "body": raw,
                  "started": time.monotonic(), "first_byte_at": None, "ended": None, "outcome": "pending"}
        self.server.calls.append(record)
        return record

    def finish_reply(self, record, reply):
        record["first_byte_at"] = time.monotonic()
        try:
            self.send_gemini(reply)
            outcome = "success"
        except OSError:
            outcome = "write_failed"
        self.end_call(record, outcome)

    def handle_primary(self, secret, raw):
        with self.server.lock:
            scenario = self.server.scenario
            attempt = 1 + sum(c["kind"] == "primary" for c in self.server.calls)
            if scenario == "outage":
                mode, reply = "unavailable", ""
            elif scenario == "slow":
                mode, reply = "slow", SLOW_REPLY
            elif scenario == "budget" or (scenario == "failover" and attempt == 1):
                mode, reply = "silent", ""
            else:
                mode, reply = "fast", FAST_REPLY
            record = self.add_call("primary", secret, raw, mode)
            print(f"{scenario} attempt {attempt} ({mode})", flush=True)
        if mode == "unavailable" and attempt <= 3:
            self.send_body({"error": {"code": 503, "status": "UNAVAILABLE", "message": "fixture-only reason"}},
                           status=503)
            return self.end_call(record, "503")
        if attempt > 2:
            # Fail a duplicate prompt promptly so the report includes its timing.
            self.send_body({"error": {"code": 400, "message": "Duplicate test prompt"}}, status=400)
            return self.end_call(record, "unexpected")
        if mode == "silent":
            gone = self.wait_client(record["started"] + 260)
            return self.end_call(record, "disconnected" if gone else "never_replied")
        if mode == "slow" and self.wait_client(record["started"] + SLOW_DELAY):
            return self.end_call(record, "canceled")
        self.finish_reply(record, reply)

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        if self.path == "/systemone":
            if self.headers.get("Authorization") != "Bearer " + JEV_TOKEN:
                return self.send_error(401)
            return self.answer_systemone(json.loads(raw))
        secret = self.headers.get("x-goog-api-key")
        if secret not in self.server.allowed:
            return self.send_error(401)
        if not self.path.startswith("/v1beta/models/"):
            return self.send_error(404)
        if json.loads(raw).get("tools"):
            return self.handle_primary(secret, raw)
        with self.server.lock:
            record = self.add_call("metadata", secret, raw, "metadata")
        self.finish_reply(record, TITLE_REPLY)


def build(pool, root, port):
    # Redirect provider endpoints and disable OpenCode model metadata downloads
    # in the disposable test binary; no production source is changed.
    replace = {}
    for rel, old, new in (
        ("internal/hindroute/config.go", "https://generativelanguage.googleapis.com/v1beta",
         f"http://127.0.0.1:{port}/v1beta"),
        ("cmd/herdr-pool/jev.go", "https://opencode.ai/inference/systemone/v1/systemone",
         f"http://127.0.0.1:{port}/systemone"),
        ("cmd/herdr-pool/harnesses_extra.go", '"OPENCODE_DISABLE_AUTOUPDATE=1",',
         '"OPENCODE_DISABLE_AUTOUPDATE=1",\n\t\t\t"OPENCODE_DISABLE_MODELS_FETCH=1",'),
    ):
        source = ROOT / rel
        code = source.read_text()
        assert code.count(old) == 1, rel
        override = root / (source.name + ".override")
        override.write_text(code.replace(old, new))
        replace[str(source)] = str(override)
    overlay = root / "overlay.json"
    write(overlay, {"Replace": replace})
    subprocess.run(["go", "build", "-overlay", str(overlay), "-o", str(pool), "./cmd/herdr-pool"],
                   cwd=ROOT, timeout=180, check=True)


def verify(pool, binary, root, server, keys, scenario):
    home, data, config = root / "home", root / "data", root / "config"
    work = root / "project with spaces"
    for directory in (home, work):
        directory.mkdir(parents=True)
    env = {"HOME": str(home), "PATH": os.environ["PATH"], "TERM": "xterm-256color",
           "HERDR_POOL_DATA_DIR": str(data), "HERDR_POOL_CONFIG_DIR": str(config),
           "HERDR_POOL_DISABLE_HINDSIGHT": "1"}
    secrets = [secret for _, secret in keys]
    ids = [key_id for key_id, _ in keys]

    def invoke(*args, timeout=90):
        result = subprocess.run([pool, *args], env=env, cwd=work, stdin=subprocess.DEVNULL,
                                text=True, capture_output=True, timeout=timeout)
        if result.returncode:
            raise AssertionError((args[0], result.returncode, result.stderr[-1500:],
                                  result.stdout[-500:], server.snapshot()[0]))
        return result.stdout

    write(config / "accounts.json", {
        "version": 2, "base_port": server.server_port, "opencode_bin": str(binary), "accounts": [],
        "defaults": {"jev_auto_select": True, "jev_config": {
            "provider": "opencode_zen", "opencode_api_key": JEV_TOKEN}},
    })
    # Add profile and Space before keys so background model-card maintenance
    # sees no active route and performs no network I/O.
    invoke("profile", "add", "opencode", "developer", "--enabled=false")
    profile = config / "harnesses/opencode/developer"
    write(profile / "opencode.json", {"mcp": {"servers": {}}, "model": "opencode/not-allowed"})
    (profile / ".hindsight-default-v1").touch()
    scope = ["--space", str(work), "--space-id", "google-test", "--cwd", str(work)]
    invoke("space", "set", str(work), "--space-id=google-test", "--use-default-profiles=false",
           "--allowed-profiles=opencode/developer", "--use-default-accounts=false",
           "--allowed-accounts=" + ",".join(ids))
    write(config / "google-ai-studio.json", {"keys": [
        {"id": key_id, "label": "Google Test " + key_id, "api_key": secret, "enabled": True,
         "allow_herdr": True, "pool_mode": "pool", "enabled_models": [MODEL_ID, OTHER_MODEL_ID]}
        for key_id, secret in keys
    ]})
    write(config / "google-ai-studio-models.json", [
        {"id": m, "name": n, "context_window": 32768, "max_output_tokens": 4096}
        for m, n in ((MODEL_ID, "Gemini Test"), (OTHER_MODEL_ID, "Gemini Other"))])
    capacity = json.loads(invoke("available", *scope))
    assert capacity["mode"] == "jev" and "opencode" in capacity["available_harnesses"], capacity
    server.begin(scenario, secrets)
    try:
        result = subprocess.run(
            [pool, "run", "--auto", "--account", "auto", "--autonomous", *scope, "--task", TASK],
            env=env, cwd=work, stdin=subprocess.DEVNULL, text=True, capture_output=True,
            timeout=RUN_TIMEOUTS[scenario])
    except subprocess.TimeoutExpired as exc:
        raise AssertionError((scenario, "OpenCode did not exit", server.snapshot()[0],
                              (exc.stderr or b"")[-500:])) from exc
    calls, bodies = server.snapshot(3)
    assert result.returncode == (1 if scenario in ("budget", "outage") else 0), (
        result.returncode, result.stdout[-1500:], result.stderr[-1500:], calls)
    assert all(secret not in result.stdout + result.stderr for secret in secrets)
    assert MODEL_CHOICE in server.criteria.get("model", {}), server.criteria
    primary = [i for i, call in enumerate(calls) if call["kind"] == "primary"]
    metadata = [call for call in calls if call["kind"] == "metadata"]
    assert all(call["outcome"] == "success" and call["ended"] - call["started"] < 5
               for call in metadata), metadata
    if scenario == "slow":
        assert len(primary) == 1, calls
        call = calls[primary[0]]
        assert (call["mode"], call["outcome"], call["key"]) == ("slow", "success", secrets[0]), call
        assert call["first_byte_at"] - call["started"] > 60, call
        assert result.stdout.count(SLOW_REPLY) == 1, result.stdout[-800:]
        print("Verified a Google reply whose first byte takes >60 s succeeds", flush=True)
        return

    if scenario == "outage":
        assert len(primary) == len({calls[i]["key"] for i in primary}) == 3, calls
        assert all(calls[i]["outcome"] == "503" for i in primary), calls
        assert "last HTTP 503" in result.stderr and "fixture-only reason" not in result.stderr
        # A successful title call must not clear the task's routing pause.
        assert "JEV will skip this model" in result.stderr, result.stderr[-500:]
        run_id, = [p.parent.name for p in (data / "sessions").glob("run-*/meta.json")]
        server.begin("handoff", secrets)
        reply = invoke("run", "--auto", "--account", "auto", "--autonomous", *scope,
                       "--handoff-from", run_id, "--task", "Finish the saved task after the outage.")
        calls, _ = server.snapshot(3)
        main_call, = [c for c in calls if c["kind"] == "primary"]
        assert MODEL_CHOICE not in server.criteria.get("model", {}), server.criteria
        assert "gemini-other:" in main_call["path"] and reply.count(FAST_REPLY) == 1, calls
        print("Verified three 503s, no fourth attempt and a successful JEV handoff to another model", flush=True)
        return

    assert len(primary) == 2, calls
    first, second = calls[primary[0]], calls[primary[1]]
    assert (first["mode"], first["outcome"], first["first_byte_at"]) == ("silent", "disconnected", None), first
    assert first["key"] != second["key"] and first["path"] == second["path"], (first, second)
    assert bodies[primary[0]] == bodies[primary[1]], "failover changed the request"
    assert FIRST_KEY_MIN_HOLD < second["started"] - first["started"] < 130, (first, second)
    if scenario == "failover":
        assert (second["mode"], second["outcome"]) == ("fast", "success"), second
        assert second["first_byte_at"] - second["started"] < 5, second
        assert result.stdout.count(FAST_REPLY) == 1, result.stdout[-800:]
        print("Verified a silent first Google key fails over to a fast second key", flush=True)
        return

    # Three eligible keys, but only two full silent attempts fit the budget.
    # The untried key could still serve this model without the JEV pause.
    assert second["outcome"] == "disconnected" and second["first_byte_at"] is None, second
    assert 230 < second["ended"] - first["started"] < 250, (first, second)
    assert "JEV will skip this model" in result.stderr + result.stdout, result.stderr[-500:]
    quotas = json.loads(invoke("api-keys", "google-ai-studio", "quotas"))
    assert RAW_MODEL in quotas["jev_paused_until"], quotas
    catalog = json.loads(invoke("available", "--full", *scope))
    models = [m["id"] for m in catalog["models_by_harness"]["opencode"]]
    assert models == [OTHER_MODEL_ID], models
    print("Verified the 240 s cap, no third submission and a JEV pause for only the failed model", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("opencode", nargs="?", default=shutil.which("opencode"))
    parser.add_argument("--scenario", choices=RUN_TIMEOUTS, help="run a single scenario")
    args = parser.parse_args()
    if not args.opencode:
        raise SystemExit("Install OpenCode first")
    binary = Path(args.opencode).resolve(strict=True)
    keys = [("gai-1", FIXTURE_KEY_A), ("gai-2", FIXTURE_KEY_B), ("gai-3", FIXTURE_SLOW_KEY)]
    scenarios = {"slow": [("gai-1", FIXTURE_SLOW_KEY)], "failover": keys[:2], "budget": keys,
                 "outage": keys + [("gai-4", "fixture-only-google-key-4")]}
    with tempfile.TemporaryDirectory(prefix="pool-google-deadline-") as tmp:
        root = Path(tmp)
        pool = root / "herdr-pool"
        with FixtureServer(("127.0.0.1", 0)) as server:
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                build(pool, root, server.server_port)
                for scenario, accounts in scenarios.items():
                    if not args.scenario or args.scenario == scenario:
                        verify(pool, binary, root / scenario, server, accounts, scenario)
            finally:
                server.stop_event.set()
                server.shutdown()


if __name__ == "__main__":
    main()
