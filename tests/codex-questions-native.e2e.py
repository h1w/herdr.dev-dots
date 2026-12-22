#!/usr/bin/env python3
"""Native Codex parent/worker question regression test.

Usage: python3 tests/codex-questions-native.e2e.py [path-to-herdr-pool]

Compiles ./cmd/herdr-pool by default. Requires Linux, Go, bubblewrap, Node,
hc/herdr-core, the installed Codex CLI and Python zstandard for compressed
requests. Uses disposable paths and a loopback API with no live credentials.
"""

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from itertools import count
from pathlib import Path
from urllib.parse import urlsplit
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time


ROOT = Path(__file__).resolve().parents[1]
ACCOUNT, MODEL, SPACE_ID = "codex-1", "gpt-6-luna", "codex-questions"
TASK = "Choose a vegetable with the question tool."
QUESTION, ANSWER = "Pick a vegetable?", "Pepper"
OPTIONS = ["Carrot", ANSWER, "Lettuce"]
REPLY_MARKER = "send_user_message_question_reply"
QUESTION_CALL_ID = "call_qa"
MODEL_INFO = {
    "id": MODEL, "name": MODEL, "reasoning_levels": ["low"],
    "context_window": 128000, "max_output_tokens": 8192, "is_free": False,
}
TURN_DELAY, TIMEOUT = 10.0, 60.0


def write(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(value if isinstance(value, str) else json.dumps(value))


def content_text(item):
    content = item.get("content", "")
    if isinstance(content, str):
        return content
    return "".join(part.get("text", "") for part in content if isinstance(part, dict))


def developer_text(payload):
    return "\n".join(
        content_text(item) for item in payload.get("input", [])
        if item.get("role") == "developer"
    )


def item_text(item):
    if item.get("role") == "user":
        return content_text(item)
    output = item.get("output")
    if isinstance(output, str):
        return output
    if output is not None:
        return json.dumps(output, ensure_ascii=False)
    return ""


def notice_prefix(worker):
    return f"Herdr Pool worker {worker} needs input."


def inspect_command(worker):
    return f"hc --skill >/dev/null && hc get {worker} && hc read --lines 0 {worker}"


def keys_and_read(worker, keys, delay):
    return f"hc keys {worker} {keys} && sleep {delay} && hc read --lines 0 {worker}"


def assistant_message(text, ident):
    return {
        "id": ident, "type": "message", "role": "assistant", "status": "completed",
        "content": [{"type": "output_text", "text": text, "annotations": []}],
    }


def question_call():
    arguments = {"questions": [{"title": QUESTION, "options": OPTIONS}]}
    return {
        "type": "function_call", "name": "request_user_input_async", "id": "fc_fixture",
        "call_id": QUESTION_CALL_ID, "arguments": json.dumps(arguments),
    }


def custom_tool_call(command, sequence):
    return {
        "type": "custom_tool_call", "name": "exec", "namespace": "functions",
        "call_id": f"call_parent_{sequence}", "id": f"ct_parent_{sequence}",
        "input": "text(await tools.exec_command({cmd:" + json.dumps(command) + "}))",
    }


class State:
    def __init__(self):
        self.stop = threading.Event()
        self.issued = threading.Event()
        self.accepted = threading.Event()
        self.notice = threading.Event()
        self.replied = threading.Event()
        self.numbers = count(1)
        self.worker = ""
        self.questions = 0
        self.question_request = None
        self.answer_request = None
        self.answer_item = None
        self.accepted_seen = False
        self.actions = []
        self.notice_counts = []
        self.notice_info = None
        self.parent_instructions = None


class DummyAPI(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def send_body(self, body, content_type="application/json", status=200):
        raw = body.encode() if isinstance(body, str) else json.dumps(body).encode()
        try:
            self.send_response(status)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def send_events(self, item):
        state = self.server.state
        response = {
            "id": f"resp_{next(state.numbers)}", "object": "response", "model": MODEL,
            "created_at": int(time.time()), "status": "in_progress", "output": [],
        }
        empty = {
            "function_call": {"arguments": ""},
            "custom_tool_call": {"input": ""},
            "message": {"content": []},
        }[item["type"]]
        added = {**item, **empty}

        def event(kind, **kwargs):
            return f"event: {kind}\ndata: {json.dumps(dict(type=kind, **kwargs))}\n\n"

        done = dict(
            response, status="completed", output=[item],
            usage={"input_tokens": 30, "output_tokens": 10, "total_tokens": 40},
        )
        self.send_body(
            event("response.created", response=response)
            + event("response.output_item.added", output_index=0, item=added)
            + event("response.output_item.done", output_index=0, item=item)
            + event("response.completed", response=done),
            "text/event-stream",
        )

    def do_GET(self):
        path = urlsplit(self.path).path
        if path == "/usage":
            quota = {"remaining_percent": 99}
            account = {
                "account_id": ACCOUNT, "harness": "codex", "plan_type": "pro", "status": "ok",
                "limits": {"primary": {"five_hour": quota, "weekly": quota}},
                "models": [MODEL_INFO],
            }
            return self.send_body({"accounts": {ACCOUNT: account}})
        if path in ("/parent/v1/models", "/worker/v1/models"):
            return self.send_body({"data": [MODEL_INFO]})
        self.send_body({}, status=404)

    def do_POST(self):
        length = self.headers.get("Content-Length")
        if not length:
            return self.send_body({}, status=404)
        raw = self.rfile.read(int(length))
        if (self.headers.get("Content-Encoding") or "").lower() == "zstd":
            import zstandard

            raw = zstandard.ZstdDecompressor().stream_reader(raw).read()
        payload = json.loads(raw)
        handler = {
            "/parent/v1/responses": self.parent_response,
            "/worker/v1/responses": self.worker_response,
        }.get(urlsplit(self.path).path)
        if not handler:
            return self.send_body({}, status=404)
        return handler(payload)

    def worker_response(self, payload):
        state = self.server.state
        items = payload.get("input", [])
        last = items[-1] if items else {}
        text = item_text(last)
        if (
            state.question_request is None
            and last.get("role") == "user"
            and TASK in text
            and "Generate a concise" not in text
        ):
            state.question_request = payload
            state.questions += 1
            state.issued.set()
            item = question_call()
        else:
            reply = next(
                (
                    entry for entry in items
                    if entry.get("role") == "user"
                    and f"<{REPLY_MARKER}>" in content_text(entry)
                ),
                None,
            )
            if reply is not None and state.answer_item is None:
                state.answer_item = reply
                state.answer_request = payload
                state.replied.set()
            item = assistant_message("VEGETABLE_DONE", f"msg_{next(state.numbers)}")
            if (
                last.get("type") == "function_call_output"
                and last.get("call_id") == QUESTION_CALL_ID
                and "accepted" in text
                and not state.accepted_seen
            ):
                state.accepted_seen = True
                state.accepted.set()
                state.stop.wait(TURN_DELAY)
        self.send_events(item)

    def parent_response(self, payload):
        state = self.server.state
        items = payload.get("input", [])
        last = items[-1] if items else {}
        text, worker = item_text(last), state.worker
        prefix = notice_prefix(worker) if worker else ""
        notice_items = [
            item for item in items
            if isinstance(item, dict)
            and item.get("role") == "user"
            and prefix
            and content_text(item).startswith(prefix)
        ]
        state.notice_counts.append(len(notice_items))
        if notice_items:
            state.notice_info = content_text(notice_items[0]), notice_items[0]["role"]
            state.notice.set()
        if worker and last.get("role") == "user" and text.startswith(prefix):
            state.parent_instructions = developer_text(payload)
            command = inspect_command(worker)
        elif "Queued follow-up inputs" in text and (
            "shift+← to answer" in text or "shift+left to answer" in text
        ):
            command = keys_and_read(worker, "shift+left", "0.4")
        elif "enter submit" in text and ANSWER in text and "Carrot" in text:
            command = keys_and_read(worker, "down enter", "0.6")
        else:
            command = None
        if command:
            state.actions.append(command)
            item = custom_tool_call(command, next(state.numbers))
        else:
            item = assistant_message("QUESTION_HANDLED", f"msg_{next(state.numbers)}")
        self.send_events(item)


def build_pool(root):
    if len(sys.argv) == 2:
        return Path(sys.argv[1]).resolve(strict=True)
    target = root / "herdr-pool"
    subprocess.run(
        ["go", "build", "-o", str(target), "./cmd/herdr-pool"],
        cwd=ROOT, timeout=180, check=True,
    )
    return target


def install_tools(bin_dir, pool_binary):
    for name in ("hc", "herdr-core", "node"):
        source = shutil.which(name)
        assert source, f"{name} not found on PATH"
        shutil.copyfile(Path(source).resolve(strict=True), bin_dir / name)
        (bin_dir / name).chmod(0o755)
    codex = shutil.which("codex")
    assert codex, "codex not found on PATH"
    codex_dir = Path(codex).resolve(strict=True).parent
    for source in codex_dir.glob("codex*"):
        if source.is_file():
            shutil.copy2(source, bin_dir / source.name)
    assert (bin_dir / "codex").exists(), f"codex not installed from {codex_dir}"
    shutil.copyfile(pool_binary, bin_dir / "herdr-pool")
    (bin_dir / "herdr-pool").chmod(0o755)
    return bin_dir / "codex"


def codex_config(base_url, work):
    return (
        f'model = "{MODEL}"\nmodel_provider = "fixture"\n'
        "check_for_update_on_startup = false\n"
        'approval_policy = "never"\nsandbox_mode = "danger-full-access"\n'
        "[tui]\nscreen_reader_detection_done = true\n"
        "[model_providers.fixture]\n"
        f'name = "Fixture"\nbase_url = "{base_url}"\nwire_api = "responses"\n'
        f"[projects.{json.dumps(str(work))}]\ntrust_level = \"trusted\"\n"
    )


def status_parts(info):
    status = info.get("status")
    if isinstance(status, dict):
        return status.get("state"), status.get("app")
    return status, None


def wait_for(label, predicate, timeout, diagnostics, interval=0.25):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            value = predicate()
            if value:
                return value
            last = value
        except Exception as exc:
            last = repr(exc)
        time.sleep(interval)
    raise AssertionError(f"timed out waiting for {label} (last={last!r}): {diagnostics()}")


def verify(pool_binary, root, server):
    state = server.state
    home, work = root / "home", root / "project"
    config = home / ".config/herdr-pool"
    data = home / ".local/share/herdr-pool"
    bin_dir, runtime = home / ".local/bin", root / "run"
    for folder in (home, work, config, data, bin_dir, runtime):
        folder.mkdir(parents=True, exist_ok=True)
        folder.chmod(0o700)
    codex_bin = install_tools(bin_dir, pool_binary)
    port = server.server_port
    env = {
        "HOME": str(home), "PATH": f"{bin_dir}:{os.environ['PATH']}",
        "SHELL": "/bin/bash", "TERM": "xterm-256color", "LANG": "C.UTF-8",
        "XDG_RUNTIME_DIR": str(runtime), "XDG_CONFIG_HOME": str(home / ".config"),
        "XDG_DATA_HOME": str(home / ".local/share"),
        "XDG_STATE_HOME": str(home / ".local/state"),
        "XDG_CACHE_HOME": str(home / ".cache"),
        "HC_SESSION": "test-" + root.name, "HERDR_POOL_DISABLE_HINDSIGHT": "1",
        "HERDR_POOL_SPACE": str(work), "HERDR_POOL_SPACE_ID": SPACE_ID,
    }

    def invoke(*command, timeout=30, check=True):
        result = subprocess.run(
            [str(part) for part in command], env=env, cwd=work,
            capture_output=True, text=True, timeout=timeout,
        )
        if check and result.returncode:
            raise AssertionError(
                (command, result.returncode, result.stdout[-600:], result.stderr[-1600:])
            )
        return result

    def pool(*args, **kwargs):
        return invoke(pool_binary, *args, **kwargs).stdout

    def hc(*args, **kwargs):
        return invoke("hc", *args, **kwargs).stdout

    def get_info(terminal):
        return json.loads(hc("get", "--json", terminal))

    worker = parent = None

    def diagnostics():
        details = {
            "actions": state.actions, "notice_counts": state.notice_counts,
            "questions": state.questions, "accepted": state.accepted.is_set(),
        }
        for name, terminal in (("worker", worker), ("parent", parent)):
            if terminal:
                try:
                    details[name] = get_info(terminal)
                except Exception as exc:
                    details[name] = repr(exc)
        if worker:
            try:
                details["worker_screen"] = hc(
                    "read", "--lines", "0", worker, timeout=10
                )[-1200:]
            except Exception as exc:
                details["worker_screen"] = repr(exc)
        return json.dumps(details, ensure_ascii=False)

    try:
        write(
            config / "accounts.json",
            {
                "version": 2, "base_port": port, "codex_bin": str(codex_bin),
                "accounts": [{
                    "id": ACCOUNT, "harness": "codex", "number": 1, "show_usage": True,
                    "allow_herdr": True, "enabled_models": [MODEL],
                }],
                "defaults": {
                    "jev_auto_select": True, "network_mode": "host",
                    "jev_config": {
                        "provider": "opencode_zen",
                        "opencode_api_key": "fixture-no-remote-key",
                    },
                },
            },
        )
        write(
            data / "vaults" / ACCOUNT / ".codex/auth.json",
            {"OPENAI_API_KEY": "fixture-for-offline"},
        )
        skill = ROOT / "skills/herdr-pool-orchestrator/SKILL.md"
        write(config / "orchestrator-skill/SKILL.md", skill.read_text())
        pool("profile", "add", "codex", "developer", "--enabled=true")
        pool("status")
        profile = config / "harnesses/codex/developer"
        orchestrator = config / "orchestrators/codex"
        for path, role in ((profile, "worker"), (orchestrator, "parent")):
            write(path / "config.toml", codex_config(f"http://127.0.0.1:{port}/{role}/v1", work))
            (path / ".hindsight-default-v1").touch()
        pool(
            "space", "set", str(work), f"--space-id={SPACE_ID}",
            "--use-default-profiles=false", "--allowed-profiles=codex/developer",
            "--use-default-accounts=false", f"--allowed-accounts={ACCOUNT}",
        )
        hc("--skill")

        def launch(name, arguments):
            output = hc(
                "run", "--bg", "--no-notify", "--name", name, "--cwd", str(work),
                "--", "herdr-pool", "run", *arguments,
            )
            address = json.loads(output)["address"]
            assert re.fullmatch(r"t[0-9a-z]+", address), output
            return address

        parent = launch(
            "question-parent",
            [
                "--orchestrator", "codex", "--account", "auto", "--autonomous",
                "--space", str(work), "--space-id", SPACE_ID, "--cwd", str(work),
            ],
        )

        def parent_ready():
            info = get_info(parent)
            return info if (
                info.get("state") == "live" and status_parts(info)[1] == "codex"
            ) else None

        wait_for("parent Codex terminal", parent_ready, 30, diagnostics)
        env["HC_TERMINAL_ID"] = parent
        capacity = json.loads(pool("available", "--space", str(work), "--cwd", str(work)))
        assert capacity.get("mode") == "jev", capacity
        assert "codex" in (capacity.get("available_harnesses") or []), capacity
        worker = launch(
            "question-worker",
            [
                "--auto", "--account", "auto", "--autonomous", "--space", str(work),
                "--space-id", SPACE_ID, "--cwd", str(work), "--task", TASK,
            ],
        )
        state.worker = worker
        assert state.issued.wait(30), diagnostics()
        assert state.questions == 1, diagnostics()
        assert state.accepted.wait(30), f"Codex did not accept request_user_input_async: {diagnostics()}"

        def blocked_queue():
            info = get_info(worker)
            if info.get("state") != "live" or status_parts(info) != ("blocked", "codex"):
                return None
            screen = hc("read", "--lines", "0", worker, timeout=10)
            if (
                "Queued follow-up inputs" in screen
                and "question" in screen
                and ("shift+← to answer" in screen or "shift+left to answer" in screen)
            ):
                return screen
            return None

        wait_for("worker Core blocked with queued Codex question", blocked_queue, 45, diagnostics)
        assert state.notice.wait(45), f"worker notice did not reach parent: {diagnostics()}"
        assert state.replied.wait(TIMEOUT), f"worker reply did not reach Responses API: {diagnostics()}"
        assert state.answer_request is not state.question_request
        assert state.answer_item.get("role") == "user"
        reply_text = content_text(state.answer_item)
        body = reply_text.partition(f"<{REPLY_MARKER}>")[2]
        content, closing, _ = body.partition(f"</{REPLY_MARKER}>")
        assert closing, reply_text
        replies = json.loads(content)
        assert [(item["question"], item["answer"]) for item in replies] == [(QUESTION, ANSWER)], replies

        def worker_unblocked():
            info = get_info(worker)
            return info if (
                info.get("state") == "live" and status_parts(info)[0] != "blocked"
            ) else None

        wait_for("worker Core state after answer", worker_unblocked, 45, diagnostics)
        assert state.notice_counts and max(state.notice_counts) == 1, state.notice_counts
        # Inspect actual model input for the parent turn that handled the
        # notice. A successful answer alone only exercises the scripted API.
        worker_instructions = developer_text(state.question_request)
        for marker in (
            "Herdr Pool orchestrator policy", "hc wait --children any",
            "git worktree remove without --force", "Report evidence for each requested outcome",
            "sign in with credentials and MFA codes authorized by the user for that site",
            "herdr-pool browser type <id> --stdin",
            "herdr-pool-orchestrator/SKILL.md",
        ):
            assert state.parent_instructions.count(marker) == 1, marker
            assert marker not in worker_instructions, marker
        # Both older Pool browser prompts contained this phrase with different casing.
        assert "let the user enter credentials" not in state.parent_instructions.casefold()
        notice_text, role = state.notice_info
        assert role == "user" and notice_text.startswith(notice_prefix(worker))
        assert QUESTION not in notice_text, notice_text
        assert all(option not in notice_text for option in OPTIONS), notice_text
        assert state.actions == [
            inspect_command(worker),
            keys_and_read(worker, "shift+left", "0.4"),
            keys_and_read(worker, "down enter", "0.6"),
        ], state.actions
        print(
            f"Verified native Codex question flow for {worker}: blocked queue, one fixed notice, "
            f"native controls replied with {ANSWER!r}.",
            flush=True,
        )
    finally:
        try:
            for terminal in filter(None, (worker, parent)):
                invoke("hc", "kill", terminal, check=False, timeout=15)
        finally:
            invoke("hc", "server", "stop", check=False, timeout=20)


def main():
    if len(sys.argv) > 2:
        raise SystemExit(__doc__)
    with tempfile.TemporaryDirectory(prefix="qa-cdx-", dir="/tmp") as directory:
        root = Path(directory).resolve()
        pool_binary = build_pool(root)
        with ThreadingHTTPServer(("127.0.0.1", 0), DummyAPI) as server:
            server.state = State()
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                verify(pool_binary, root, server)
            finally:
                server.state.stop.set()
                server.shutdown()


if __name__ == "__main__":
    main()
