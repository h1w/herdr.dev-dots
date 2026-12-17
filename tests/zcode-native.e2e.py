#!/usr/bin/env python3
"""Exercise the installed official ZCode CLI through Pool with a local Coding Plan fixture.

Usage: python3 tests/zcode-native.e2e.py /path/to/herdr-pool [/path/to/zcode]
Requires Linux, Bubblewrap and the official ZCode terminal build. No login required.
"""

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shutil
import pty
import select
import sqlite3
import subprocess
import sys
import tempfile
import termios
import threading
import time
from contextlib import closing


FLASH = "GLM-5.3-Flash"


class Plan(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def send_body(self, body, content_type="application/json", status=200):
        data = body.encode()
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path != "/usage":
            self.send_error(404)
            return
        quota = {"remaining_percent": 99}
        account = {
            "account_id": "zcode-1", "harness": "zcode", "plan_type": "lite", "status": "ok",
            "limits": {"primary": {"five_hour": quota, "weekly": quota}},
            # Existing streamers return lowercase IDs without effort metadata.
            "models": [{"id": name.lower(), "name": name} for name in ("GLM-5.4", "GLM-5.3", FLASH)],
        }
        self.send_body(json.dumps({"accounts": {"zcode-1": account}}))

    def do_POST(self):
        if not self.path.split("?")[0].endswith("/messages"):
            self.send_error(404)
            return
        payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        messages = json.dumps(payload["messages"])
        continued = "POOL_FIRST_719" in messages
        if payload.get("stream"):
            self.server.calls.append((payload["model"], payload.get("output_config", {}).get("effort"), continued))
            if self.server.fail_once:
                self.server.fail_once = False
                self.send_body(json.dumps({"type": "error", "error": {
                    "code": "1113", "type": "invalid_request_error", "message": "POOL_TEST_FAILURE",
                }}), status=400)
                return
        else:
            # Interactive sessions can request a title outside the main turn.
            self.server.background.append(payload["model"])
        reply = "POOL_RESUMED_334" if continued else "POOL_FIRST_719"
        message = {
            "id": f"msg_{len(self.server.calls)}", "type": "message", "role": "assistant",
            "model": payload["model"], "stop_reason": None, "stop_sequence": None,
            "content": [], "usage": {"input_tokens": 10, "output_tokens": 0},
        }
        if not payload.get("stream"):
            message.update(content=[{"type": "text", "text": reply}], stop_reason="end_turn")
            self.send_body(json.dumps(message))
            return

        def event(kind, **kwargs):
            data = json.dumps({"type": kind, **kwargs})
            return f"event: {kind}\ndata: {data}\n\n"

        self.send_body("".join((
            event("message_start", message=message),
            event("content_block_start", index=0, content_block={"type": "text", "text": ""}),
            event("content_block_delta", index=0, delta={"type": "text_delta", "text": reply}),
            event("content_block_stop", index=0),
            event("message_delta", delta={"stop_reason": "end_turn", "stop_sequence": None},
                  usage={"output_tokens": 5}),
            event("message_stop"),
        )), "text/event-stream")


def write(path, obj):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(obj))


def interactive(pool, env, work, args, turns, size=(42, 162)):
    """Simulate Core's PTY and status events without accessing any Core socket."""
    master, slave = pty.openpty()
    try:
        termios.tcsetwinsize(slave, size)
        with subprocess.Popen([pool, *args], env=dict(env, HC_TERMINAL_ID="fixture"),
                              cwd=work, stdin=slave, stdout=slave, stderr=slave) as proc:
            try:
                for index, (payload, marker) in enumerate(turns):
                    if payload:
                        # Like hc send, commit a bracketed paste before Enter.
                        os.write(master, b"\x1b[200~" + payload + b"\x1b[201~")
                        time.sleep(0.2)
                        os.write(master, b"\r")
                    deadline = time.monotonic() + 90
                    output = bytearray()
                    state = b"error" if marker == b"POOL_TEST_FAILURE" else b"idle"
                    while b"\x1b]7501;state=" + state + b":app=zcode\x07" not in output:
                        if time.monotonic() > deadline:
                            raise AssertionError(("ZCode turn timed out", output[-500:]))
                        if not select.select([master], [], [], 1)[0]:
                            assert proc.poll() is None, (proc.returncode, output[-500:])
                            continue
                        chunk = os.read(master, 16384)
                        assert chunk and len(output) < (1 << 20), output[-500:]
                        output += chunk
                    if not index:
                        assert b"\x1b[?1049h" in output and b"\x1b[?2004h" in output
                        assert b"ZCode" in output and FLASH.encode() in output
                        if "--no-prompt" in args:
                            assert b"POOL_FIRST_719" in output and b"POOL_RESUMED_334" in output
                    if marker:
                        assert marker in output, output[-500:]
                        assert b"7501;state=working:app=zcode" in output
                # Exit an idle native composer. Keep draining the PTY while
                # the CLI waits for MCP processes and restores the terminal.
                os.write(master, b"\x03")
                time.sleep(0.25)
                os.write(master, b"\x03")
                deadline = time.monotonic() + 20
                while proc.poll() is None and time.monotonic() < deadline:
                    if select.select([master], [], [], 0.05)[0]:
                        output += os.read(master, 65536)
                assert proc.poll() == 0, (proc.returncode, output[-500:])
            finally:
                if proc.poll() is None:
                    proc.kill()
    finally:
        os.close(slave)
        os.close(master)


def rejected_resume(pool, env, work, args):
    """A stale native selection must fail before launching the UI or sending input."""
    master, slave = pty.openpty()
    try:
        with subprocess.Popen([pool, *args], env=dict(env, HC_TERMINAL_ID="fixture"),
                              cwd=work, stdin=slave, stdout=slave, stderr=slave) as proc:
            output = bytearray()
            deadline = time.monotonic() + 20
            try:
                while True:
                    if select.select([master], [], [], 0.1)[0]:
                        output += os.read(master, 16384)
                    elif proc.poll() is not None:
                        break
                    assert b"\x1b[?1049h" not in output and time.monotonic() < deadline
                assert proc.returncode != 0 and b"--handoff-from" in output, output[-500:]
            finally:
                if proc.poll() is None:
                    proc.kill()
    finally:
        os.close(slave)
        os.close(master)


def verify(pool, binary, root, server):
    home, data, config = root / "home", root / "data", root / "config"
    work, other = root / "project with spaces", root / "other"
    for folder in (home, work, other):
        folder.mkdir()
    env = {
        "HOME": str(home), "PATH": os.environ["PATH"], "TERM": "xterm-256color",
        "HERDR_POOL_DATA_DIR": str(data), "HERDR_POOL_CONFIG_DIR": str(config),
        "HERDR_POOL_DISABLE_HINDSIGHT": "1",
    }

    def invoke(*args, ok=True):
        result = subprocess.run([pool, *args], env=env, cwd=work, text=True, capture_output=True, timeout=90)
        if ok != (result.returncode == 0):
            raise AssertionError((args, result.returncode, result.stderr[-1000:]))
        return result.stdout

    port = server.server_port
    account = {
        "id": "zcode-1", "harness": "zcode", "number": 1, "allow_herdr": False, "show_usage": True,
        "enabled_models": [FLASH.lower()], "disabled_efforts": {FLASH.lower(): ["high", "max"]},
    }
    write(config / "accounts.json", {
        "version": 2, "base_port": port, "zcode_bin": str(binary), "accounts": [account],
        # A single eligible profile/model/effort exercises JEV's local selection path.
        "defaults": {"jev_auto_select": True, "jev_config": {
            "provider": "opencode_zen", "opencode_api_key": "fixture-no-remote-key",
        }},
    })
    write(data / "vaults/zcode-1/.zcode/cli/config.json", {"provider": {"zai": {
        "kind": "anthropic", "options": {
            "apiKey": "fixture-only", "baseURL": f"http://127.0.0.1:{port}/anthropic",
        },
    }}})
    invoke("profile", "add", "zcode", "developer", "--enabled=false")
    invoke("status")
    for profile in (config / "orchestrators/zcode", config / "harnesses/zcode/developer"):
        write(profile / "config.json", {"mcp": {"servers": {}}})
        (profile / ".hindsight-default-v1").touch()
        # A profile with a disabled default must never select the first provider model.
        write(profile / "provider_config.json", {"schemaVersion": 1, "config": {
            "modelConfigRules": {"providerModelRules": [
                {"providerId": "zai-api", "modelId": mid, "config": {"enabled": True}}
                for mid in ("glm-5.4", "GLM-5.4")
            ]},
            "defaultModelSelection": {
                "providerId": "zai-api", "modelId": "GLM-5.3", "options": {"reasoningLevel": "high"},
            },
        }})
    scope = ["--space", str(work), "--space-id", "qa-a", "--cwd", str(work)]
    flags = ["--use-default-profiles=false", "--allowed-profiles=zcode/developer",
             "--use-default-accounts=false", "--allowed-accounts=zcode-1"]
    invoke("space", "set", str(work), "--space-id=qa-a", *flags)
    assert "zcode" in json.loads(invoke("available", *scope))["available_harnesses"]
    assert "zcode" not in (json.loads(invoke("available", "--space", str(work), "--space-id=qa-b",
                                           "--cwd", str(work))).get("available_harnesses") or [])
    launch = ["run", "--orchestrator", "zcode", "--autonomous", "--account", "auto"]
    for target in ("auto", "zcode-1"):
        invoke(*launch[:-1], target, "--space", str(work), "--space-id", "qa-b", "--cwd", str(work),
               "--task", "Check globally disabled account", "--", "--json", ok=False)
    invoke(*launch, *scope, "--model", "GLM-5.4", "--task", "Check rejected model", "--", "--json", ok=False)
    invoke(*launch, *scope, "--effort", "high", "--task", "Check rejected effort", "--", "--json", ok=False)
    invoke("space", "set", str(work), "--space-id=qa-a", "--account-effort=zcode-1:glm-5.3-flash:low=disabled")
    invoke(*launch, *scope, "--task", "Check no enabled efforts", "--", "--json", ok=False)
    invoke("space", "set", str(work), "--space-id=qa-a", "--account-effort=zcode-1:glm-5.3-flash:low=inherit")
    assert not server.calls, server.calls
    first = invoke(*launch, *scope, "--task", "Check A", "--", "--json")
    resumed = invoke(*launch, *scope, "--resume", "--task", "Check A again", "--", "--json")
    initial_id = json.loads(first[first.index("{"):])["sessionId"]
    state = next((data / "orchestrator-state").glob("*/zcode/zcode"))
    provider = json.loads((state / "v2/provider_config.json").read_text())["config"]
    rules = [r for r in provider["modelConfigRules"]["providerModelRules"]
             if r["providerId"] == "zai-api" and r["config"].get("enabled")]
    assert [r["modelId"] for r in rules] == [FLASH]
    assert "POOL_FIRST_719" in first and "POOL_RESUMED_334" in resumed
    assert initial_id == json.loads(resumed[resumed.index("{"):])["sessionId"]
    # A CLI session can carry a different selection than today's Space policy.
    # This database is private to the fixture. The real CLI reads its stored selection on resume.
    db = state / "cli/db/db.sqlite"
    with closing(sqlite3.connect(db)) as conn, conn:
        old = {"providerId": "zai-api", "modelId": "GLM-5.4", "options": {"reasoningLevel": "max"}}
        updated = conn.execute("UPDATE session_entry SET data=? WHERE type=? AND session_id=?",
                               (json.dumps({"modelSelection": old}), "runtime/model_selection", initial_id))
        assert updated.rowcount > 0
    before = len(server.calls)
    result = subprocess.run([pool, *launch, *scope, "--resume", "--task", "Check obsolete session", "--", "--json"],
                            env=env, cwd=work, text=True, capture_output=True, timeout=90)
    after = server.calls[before:]
    assert (result.returncode != 0 and not after) or after == [(FLASH, "low", True)], (result.returncode, after)
    del server.calls[before:]
    invoke("space", "set", str(work), "--space-id=qa-b", *flags)
    separate = invoke(*launch, "--space", str(work), "--space-id", "qa-b", "--cwd", str(work),
                      "--task", "Check B", "--", "--json")
    assert initial_id not in separate and "POOL_FIRST_719" in separate
    invoke("space", "set", str(work), "--space-id=qa-a", f"--folder={other}")
    moved = json.loads(invoke("space", "get", str(work), "--space-id=qa-a"))
    assert moved["workspace"]["space_key"] == str(other)
    assert "zcode-1" in moved["policy"]["allowed_accounts"]
    assert "POOL_FIRST_719" in invoke(*launch, *scope, "--task", "Check folder", "--", "--json")
    runs = [json.loads(p.read_text()) for p in (data / "sessions").glob("*/meta.json")]
    assert any(r.get("space_id") == "qa-a" and r.get("orchestrator")
               and r["cwd"] == r["space_key"] == str(other) for r in runs)
    assert "POOL_FIRST_719" in invoke("run", "--auto", "--account", "auto", "--autonomous",
                                     *scope, "--task", "Check worker")
    assert server.calls == [(FLASH, "low", again) for again in [False, True, False, False, False]], server.calls
    print("ZCode native model, effort, context, Space identity, directory and JEV checks passed")

    first_turn = ["run", "--auto", "--account", "auto", "--autonomous", *scope, "--task", "Check terminal"]
    paste = b"Check a\nmultiline follow-up"
    interactive(pool, env, work, first_turn, [(None, b"POOL_FIRST_719"), (paste, b"POOL_RESUMED_334")])
    history = json.loads(invoke("history", "--space", str(other), "--space-id", "qa-a"))
    stopped = [r for r in history["sessions"] if r.get("can_resume")]
    assert len(stopped) == 1, history
    assert stopped[0]["model"] == FLASH and stopped[0]["effort"] == "low" and stopped[0]["jev_selected"]
    run_id = stopped[0]["run_id"]
    details = json.loads(invoke("history", "--space", str(other), "--space-id", "qa-a", "--session-id", run_id))
    assert "POOL_RESUMED_334" in details["summary"]
    assert "fixture-only" not in details["summary"] and "system-reminder" not in details["summary"]
    invoke("history", "--space", str(work), "--space-id", "qa-b", "--session-id", run_id, ok=False)
    meta = data / "sessions" / run_id / "meta.json"
    initial = json.loads(meta.read_text())
    assert initial["native_session_verified"] and initial["cwd"] == initial["space_key"] == str(work)
    assert initial["model"] == FLASH and initial["effort"] == "low"
    resume = ["run", "--resume", "--session-id", run_id, "--autonomous", "--account", "auto",
              "--space", str(other), "--space-id", "qa-a", "--cwd", str(work)]
    before = len(server.calls)
    interactive(pool, env, work, [*resume, "--no-prompt"],
                [(None, None), (b"Check context", b"POOL_RESUMED_334")])
    assert len(server.calls) == before + 1
    interactive(pool, env, work, [*resume, "--task", "Check resume with task"], [(None, b"POOL_RESUMED_334")])
    assert len(server.calls) == before + 2
    final = json.loads(meta.read_text())
    assert final["native_session_id"] == initial["native_session_id"] and final["jev_selected"]
    assert server.calls[-4:] == [(FLASH, "low", again) for again in [False, True, True, True]], server.calls
    assert all(model == FLASH for model in server.background)
    cli = meta.parent / "state/zcode/cli"
    records = cli / "rollout" / f"model-io-{initial['native_session_id']}.jsonl"
    with records.open() as stream:
        prompts = [event["request"]["messages"][-1]["content"] for event in map(json.loads, stream)
                   if event.get("querySource") == "main_turn"]
    # A paste and Enter in one TUI frame can carry the previous draft into
    # the next input. Checking only the number of turns misses that error.
    assert prompts == ["Check terminal", "Check a\nmultiline follow-up", "Check context",
                       "Check resume with task"], prompts
    ready = False
    starts = 0
    for path in sorted((cli / "log").glob("zcode-*.jsonl")):
        with path.open() as stream:
            for event in map(json.loads, stream):
                if event.get("sessionId") != initial["native_session_id"]:
                    continue
                if event.get("event") == "bootstrap.app.startup.started":
                    ready = False
                elif event.get("event") == "mcp.startup.completed":
                    ready = True
                elif event.get("event") == "turn.started":
                    assert ready, "first turn started without the native MCP catalog"
                    starts += 1
    assert starts == 4
    before = len(server.calls)
    for model, effort in (("GLM-5.4", "max"), (FLASH, "high")):
        # A picker change made after the last verified turn must not change
        # the worker's bound model or reasoning level on reopen.
        with closing(sqlite3.connect(cli / "db/db.sqlite")) as conn, conn:
            selection = {"providerId": "zai-api", "modelId": model, "options": {"reasoningLevel": effort}}
            result = conn.execute("UPDATE session_entry SET data=? WHERE type=? AND session_id=?",
                                  (json.dumps({"modelSelection": selection}), "runtime/model_selection",
                                   initial["native_session_id"]))
            assert result.rowcount == 1
        rejected_resume(pool, env, work, [*resume, "--task", "Must not reach the provider"])
    assert len(server.calls) == before
    print("ZCode native TUI, multiline input, Worker history and verified resume passed")

    # Keep the native composer usable after a failed provider call.
    server.fail_once = True
    interactive(pool, env, work, [*first_turn[:-1], "Check failed request"],
                [(None, b"POOL_TEST_FAILURE"), (b"Retry", b"POOL_FIRST_719")], size=(24, 80))
    assert server.calls[before:] == [(FLASH, "low", False)] * 2, server.calls[before:]
    print("ZCode error status and retry in the same 80-column terminal passed")


def main():
    if len(sys.argv) not in (2, 3):
        raise SystemExit(__doc__)
    pool = Path(sys.argv[1]).resolve(strict=True)
    zcode = sys.argv[2] if len(sys.argv) == 3 else shutil.which("zcode")
    if not zcode:
        raise SystemExit("Install the official ZCode CLI first")
    with tempfile.TemporaryDirectory(prefix="pool-zcode-") as directory, ThreadingHTTPServer(("127.0.0.1", 0), Plan) as server:
        server.calls = []
        server.background = []
        server.fail_once = False
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            verify(pool, Path(zcode).resolve(strict=True), Path(directory).resolve(), server)
        finally:
            server.shutdown()


if __name__ == "__main__":
    main()
