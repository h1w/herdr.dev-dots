#!/usr/bin/env python3
"""Exercise the installed OpenCode CLI via a disposable Pool Space and local API.

Run python3 tests/commandcode-native.e2e.py [path-to-opencode] on Linux with
Go and bubblewrap installed. No login, live inference, or production vaults.
"""

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import pty
import select
import shutil
import subprocess
import sys
import tempfile
import termios
import threading
import time

ROOT = Path(__file__).resolve().parents[1]
ACCOUNT = "commandcode-1"
FIXTURE_KEY = "fixture-only-commandcode-key"
CHAT = "/chat/completions"
MESSAGES = "/messages"
RESPONSES = "/responses"


def model(name, path, efforts):
    return {"id": f"commandcode/{name}", "name": name, "group": "Command Code",
            "context_window": 128000, "max_output_tokens": 8192, "input_modalities": ["text", "image"],
            "supported_endpoints": [path], "reasoning_levels": efforts,
            "input_price_per_1m": 0.1, "output_price_per_1m": 0.5}


MODELS = [
    model("zai-org/GLM-Test:free", CHAT, ["off", "low", "high", "max"]),
    model("claude-test", MESSAGES, ["low", "medium", "high", "xhigh", "max"]),
    model("vendor/plain", CHAT, []),
    model("vendor/Resp@2026+test", RESPONSES, ["low", "high"]),
    model("deepseek/deepseek-v4.1-flash", CHAT, ["off", "low", "high", "max"]),
    model("z-ai/glm-5.3-flash", CHAT, ["low", "high", "max"]),
]


def write(path, obj):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(obj))


class Fixture(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def send_body(self, data, kind="application/json"):
        raw = data.encode() if isinstance(data, str) else json.dumps(data).encode()
        self.send_response(200)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        if self.path != "/usage":
            return self.send_error(404)
        self.send_body({"accounts": {ACCOUNT: {
            "account_id": ACCOUNT, "harness": "opencode", "provider": "commandcode",
            "status": "ok", "limits": {}, "models": MODELS,
        }}})

    def do_POST(self):
        if self.path == "/systemone":
            if self.headers.get("Authorization") != "Bearer fixture-no-remote-key":
                return self.send_error(401)
            questions = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["questions"]
            answer = {}
            for name, question in questions.items():
                self.server.criteria[name] = question["criteria"]
                answer[name] = {"type": "choice", "confidence": 1, "choice": self.server.choices[name]}
            return self.send_body({"answers": answer})
        if self.headers.get("Authorization") != "Bearer " + FIXTURE_KEY:
            return self.send_error(401)
        payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        endpoint = self.path.removeprefix("/provider/v1")
        session = self.headers.get("CommandCode-Session-Id")
        effort = (payload.get("reasoning_effort") or payload.get("output_config", {}).get("effort")
                  or payload.get("reasoning", {}).get("effort"))
        conversation = json.dumps(payload.get("messages", []))
        reply = "TEST_REPLY_242"
        if "Check followup" in conversation and reply in conversation:
            reply = "FOLLOWUP_REPLY_572"
        if "Check resume" in conversation and "FOLLOWUP_REPLY_572" in conversation:
            reply = "RESUME_REPLY_365"
        self.server.calls.append((endpoint, payload["model"], effort, session, payload.get("stream"), bool(payload.get("tools"))))

        def event(kind, **kwargs):
            data = json.dumps({"type": kind, **kwargs})
            return f"event: {kind}\ndata: {data}\n\n"

        if endpoint == RESPONSES:
            msg = {"id": "msg_fixture", "type": "message", "role": "assistant", "status": "in_progress", "content": []}
            text = {"type": "output_text", "text": reply, "annotations": []}
            done = dict(msg, status="completed", content=[text])
            init = {"id": "resp_fixture", "object": "response", "model": payload["model"], "created_at": 1780000000,
                    "status": "in_progress", "output": []}
            end = dict(init, status="completed", output=[done], usage={"input_tokens": 10, "output_tokens": 3, "total_tokens": 13})
            if not payload.get("stream"):
                return self.send_body(end)
            assert "input" in payload and payload["reasoning"]["effort"] == effort
            ref = {"item_id": msg["id"], "output_index": 0, "content_index": 0}
            return self.send_body("".join((
                event("response.created", response=init),
                event("response.output_item.added", output_index=0, item=msg),
                event("response.content_part.added", **ref, part=dict(text, text="")),
                event("response.output_text.delta", **ref, delta=reply),
                event("response.output_text.done", **ref, text=reply),
                event("response.content_part.done", **ref, part=text),
                event("response.output_item.done", output_index=0, item=done),
                event("response.completed", response=end),
            )), "text/event-stream")
        if endpoint == CHAT:
            def chunk(delta, reason=None):
                return {"id": "chatcmpl-fixture", "object": "chat.completion.chunk", "created": 1780000000,
                        "model": payload["model"], "choices": [{"index": 0, "delta": delta, "finish_reason": reason}]}

            if not payload.get("stream"):
                return self.send_body({"id": "chatcmpl-fixture", "object": "chat.completion",
                                       "created": 1780000000, "model": payload["model"], "choices": [
                                           {"index": 0, "message": {"role": "assistant", "content": reply},
                                            "finish_reason": "stop"}]})
            chunks = (chunk({"role": "assistant", "content": reply}), chunk({}, "stop"))
            return self.send_body("".join(f"data: {json.dumps(c)}\n\n" for c in chunks) + "data: [DONE]\n\n",
                                  "text/event-stream")
        if endpoint != MESSAGES:
            return self.send_error(404)
        message = {"id": "msg_cc_fixture", "type": "message", "role": "assistant", "model": payload["model"],
                   "stop_reason": None, "stop_sequence": None, "content": [],
                   "usage": {"input_tokens": 10, "output_tokens": 0}}
        if not payload.get("stream"):
            message.update(content=[{"type": "text", "text": reply}], stop_reason="end_turn")
            return self.send_body(message)
        assert payload["thinking"]["type"] == "adaptive"

        self.send_body("".join((
            event("message_start", message=message),
            event("content_block_start", index=0, content_block={"type": "text", "text": ""}),
            event("content_block_delta", index=0, delta={"type": "text_delta", "text": reply}),
            event("content_block_stop", index=0),
            event("message_delta", delta={"stop_reason": "end_turn", "stop_sequence": None}, usage={"output_tokens": 5}),
            event("message_stop"),
        )), "text/event-stream")


def build(pool, root, port):
    # A test-only overlay keeps the production URL fixed, including for
    # workers opening a repository that sets arbitrary environment variables.
    original = ROOT / "shared/commandcode/model.go"
    replacement = root / "model.go"
    code = original.read_text()
    assert code.count("https://api.commandcode.ai") == 1
    replacement.write_text(code.replace("https://api.commandcode.ai", f"http://127.0.0.1:{port}"))
    jev = ROOT / "cmd/herdr-pool/jev.go"
    router = root / "jev.go"
    endpoint = "https://opencode.ai/inference/systemone/v1/systemone"
    assert jev.read_text().count(endpoint) == 1
    router.write_text(jev.read_text().replace(endpoint, f"http://127.0.0.1:{port}/systemone"))
    overlay = root / "overlay.json"
    write(overlay, {"Replace": {str(original): str(replacement), str(jev): str(router)}})
    subprocess.run(["go", "build", "-overlay", str(overlay), "-o", str(pool), "./cmd/herdr-pool"],
                   cwd=ROOT, timeout=180, check=True)


def interactive(pool, env, work, args, turns):
    """Run the actual OpenCode TUI on a fresh terminal like a Pool worker."""
    master, slave = pty.openpty()
    try:
        termios.tcsetwinsize(slave, (44, 162))
        with subprocess.Popen([pool, *args], env=dict(env, HC_TERMINAL_ID="fixture"),
                              cwd=work, stdin=slave, stdout=slave, stderr=slave) as proc:
            try:
                for prompt, expected in turns:
                    if prompt:
                        os.write(master, b"\x1b[200~" + prompt + b"\x1b[201~")
                        time.sleep(0.2)
                        os.write(master, b"\r")
                    output = bytearray()
                    deadline = time.monotonic() + 45
                    while expected not in output or b"7501;state=idle" not in output:
                        if select.select([master], [], [], 0.3)[0]:
                            output += os.read(master, 65536)
                        assert proc.poll() is None and time.monotonic() < deadline, (expected, output[-800:])
                    assert b"7501;state=working" in output and FIXTURE_KEY.encode() not in output
                # Close an idle native composer with EOF and drain the terminal
                # until the private server and its client have both exited.
                time.sleep(0.25)
                os.write(master, b"\x04")
                deadline = time.monotonic() + 15
                while proc.poll() is None and time.monotonic() < deadline:
                    if select.select([master], [], [], 0.1)[0]:
                        output += os.read(master, 65536)
                assert proc.poll() == 0, (proc.returncode, output[-600:])
            finally:
                if proc.poll() is None:
                    proc.kill()
    finally:
        os.close(slave)
        os.close(master)


def verify(pool, binary, root, server, selected, effort):
    work, home, data, config = (root / f for f in ("project with spaces", "home", "data", "config"))
    for d in (work, home):
        d.mkdir(parents=True)
    env = {"HOME": str(home), "PATH": os.environ["PATH"], "TERM": "xterm-256color",
           "HERDR_POOL_DATA_DIR": str(data), "HERDR_POOL_CONFIG_DIR": str(config),
           "HERDR_POOL_DISABLE_HINDSIGHT": "1"}

    def invoke(*args):
        result = subprocess.run([pool, *args], env=env, cwd=work, text=True, capture_output=True, timeout=90)
        if result.returncode:
            raise AssertionError((args[0], result.returncode, result.stderr[-1500:], result.stdout[-500:], server.calls))
        return result.stdout

    fid = selected["id"]
    # Also exercise two enabled models with different sets of efforts. The
    # mock System One backend selects a non-default variant from the catalog.
    multi = selected in MODELS[-2:]
    allowed = MODELS[-2:] if multi else [selected]
    enabled_models = [m["id"] for m in allowed]
    disabled = {m["id"]: ["max"] if multi else [e for e in m["reasoning_levels"] if e != effort] for m in allowed}
    # JEV selects the model and its exact allowed effort as a single option.
    server.choices = {"model": "opencode::" + fid + (f"@{effort}" if effort else "")}
    server.criteria = {}
    account = {"id": ACCOUNT, "harness": "opencode", "auth_provider": "commandcode", "number": 1,
               "allow_herdr": True, "show_usage": True, "enabled_models": enabled_models,
               "disabled_efforts": disabled}
    write(config / "accounts.json", {
        "version": 2, "base_port": server.server_port, "opencode_bin": str(binary), "accounts": [account],
        "defaults": {"jev_auto_select": True, "jev_config": {
            "provider": "opencode_zen", "opencode_api_key": "fixture-no-remote-key",
        }},
    })
    write(data / "vaults" / ACCOUNT / ".commandcode/auth.json", {"apiKey": FIXTURE_KEY})
    invoke("profile", "add", "opencode", "developer", "--enabled=false")
    invoke("status")
    profile = config / "harnesses/opencode/developer"
    source = {"mcp": {"servers": {}}, "model": "opencode/not-allowed"}
    write(profile / "opencode.json", source)
    (profile / ".hindsight-default-v1").touch()
    scope = ["--space", str(work), "--space-id", "cmdcode-test", "--cwd", str(work)]
    invoke("space", "set", str(work), "--space-id=cmdcode-test", "--use-default-profiles=false",
           "--allowed-profiles=opencode/developer", "--use-default-accounts=false", "--allowed-accounts=" + ACCOUNT)
    capacity = json.loads(invoke("available", *scope))
    assert "opencode" in capacity["available_harnesses"] and capacity["mode"] == "jev", capacity
    server.calls.clear()
    response = invoke("run", "--auto", "--account", "auto", "--autonomous", *scope,
                      "--task", "Reply with a short message without using tools.")
    assert "TEST_REPLY_242" in response, (response[-600:], server.calls)
    assert FIXTURE_KEY not in response
    meta_file, = (data / "sessions").glob("*/meta.json")
    meta = json.loads(meta_file.read_text())
    assert meta["model"] == fid and meta.get("effort") == effort, (meta["model"], meta.get("effort"))
    assert meta["account_id"] == ACCOUNT and meta["harness"] == "opencode"
    cfg_file = meta_file.parent / "state/opencode-cfg/opencode.json"
    cfg = json.loads(cfg_file.read_text())
    raw_id = fid.split("/", 1)[1]
    models = cfg["providers"]["commandcode"]["models"]
    assert set(models) == {m.split("/", 1)[1] for m in enabled_models}
    for item in allowed:
        native = models[item["id"].split("/", 1)[1]]
        levels = [v for v in item["reasoning_levels"] if v not in disabled[item["id"]]]
        assert [v["id"] for v in native["variants"]] == levels
    if multi:
        assert set(server.criteria) == {"model"}
        assert set(server.criteria["model"]) == {
            f"opencode::{item['id']}@{level}" for item in allowed
            for level in item["reasoning_levels"] if level not in disabled[item["id"]]
        }
    else:
        assert not server.criteria
    assert json.loads((profile / "opencode.json").read_text()) == source
    assert FIXTURE_KEY not in str(cfg) and FIXTURE_KEY not in str(meta)
    assert not (data / "vaults" / ACCOUNT / ".local/share/opencode/auth.json").exists()
    turns = [c[:3] for c in server.calls if c[4] and c[5]]
    expected = (selected["supported_endpoints"][0], raw_id, effort)
    assert turns == [expected] and all(c[1] in models and c[3] for c in server.calls), (expected, server.calls)
    print("Verified OpenCode selection and streaming", fid, effort, flush=True)
    if effort != "off":
        return
    server.calls.clear()
    args = ["run", "--auto", "--account", "auto", "--autonomous", *scope, "--task", "Check terminal"]
    interactive(pool, env, work, args, [(None, b"TEST_REPLY_242"), (b"Check followup", b"FOLLOWUP_REPLY_572")])
    tty_meta, = (p for p in (data / "sessions").glob("*/meta.json") if p != meta_file)
    initial = json.loads(tty_meta.read_text())
    assert initial["native_session_id"] and initial["model"] == fid and initial["effort"] == effort
    resume = ["run", "--resume", "--session-id", initial["run_id"], "--account", "auto",
              "--autonomous", *scope, "--task", "Check resume"]
    interactive(pool, env, work, resume, [(None, b"RESUME_REPLY_365")])
    assert json.loads(tty_meta.read_text())["native_session_id"] == initial["native_session_id"]
    # OpenCode may also generate a title without sending its regular tools.
    streams = [c for c in server.calls if c[4] and c[5]]
    assert [c[:3] for c in streams] == [expected] * 3, server.calls
    assert all(c[3] == initial["native_session_id"] for c in streams), server.calls
    print("Verified native TUI follow-up and resume with the same model, effort and session ID", flush=True)


def main():
    binary = Path(sys.argv[1] if len(sys.argv) > 1 else shutil.which("opencode")).resolve(strict=True)
    with ThreadingHTTPServer(("127.0.0.1", 0), Fixture) as server, tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        pool = root / "herdr-pool"
        server.calls = []
        threading.Thread(target=server.serve_forever, daemon=True).start()
        build(pool, root, server.server_port)
        for i, (selected, effort) in enumerate(((MODELS[3], "high"), (MODELS[0], "off"), (MODELS[0], "max"),
                                                 (MODELS[1], "xhigh"), (MODELS[2], None),
                                                 (MODELS[4], "high"), (MODELS[5], "high"))):
            verify(pool, binary, root / str(i), server, selected, effort)


if __name__ == "__main__":
    main()
