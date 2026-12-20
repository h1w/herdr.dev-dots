#!/usr/bin/env python3
"""Offline opt-in test for herdr-pool run sandbox split routing.

Usage: python3 tests/split-proxy.e2e.py [path-to-herdr-pool]

Uses real bwrap/pasta sandboxes, a synthetic agy fixture, synthetic HOME/config,
and local authenticated SOCKS5 recorders without provider, DNS, TLS, or external
network access. Only hostname route selection is exercised: recorders answer HTTP
after SOCKS5 CONNECT. The general target is an .invalid name; the direct case
probes a local HTTP origin instead.
"""

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import json
import os
import shutil
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading

ROOT = Path(__file__).resolve().parents[1]
ACCOUNT_USER, ACCOUNT_PASS = "fixture-account-user", "fixture-account-pass"
SANDBOX_USER, SANDBOX_PASS = "fixture-sandbox-user", "fixture-sandbox-pass"
ACCOUNT_ID, MODEL = "agy-1", "fixture-model"
PROVIDER_HOST = "generativelanguage.googleapis.com"
GENERAL_HOST = "child.split-proxy.invalid"
SPACE_ID = "split-proxy-e2e"
MODES = ("http-connect", "socks5h", "plain-http")
SNAPSHOT = {"accounts": {ACCOUNT_ID: {"account_id": ACCOUNT_ID, "harness": "agy", "status": "ok",
    "plan_type": "plus", "limits": {"primary": {"five_hour": {"window": "5h", "remaining_percent": 99,
    "reset_time": "2030-01-01T00:00:00Z"}}}, "models": [{"id": MODEL, "name": "Fixture Model"}]}}}


def write(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(value if isinstance(value, str) else json.dumps(value) + "\n")


class Recorder(socketserver.ThreadingTCPServer):
    allow_reuse_address = daemon_threads = True

    def __init__(self, label, user, password):
        self.label, self.user, self.password = label, user.encode(), password.encode()
        self.events, self.lock = [], threading.Lock()
        super().__init__(("127.0.0.1", 0), RecorderHandler)
        threading.Thread(target=self.serve_forever, daemon=True).start()

    @property
    def port(self):
        return self.server_address[1]

    def snapshot(self):
        with self.lock:
            return list(self.events)


class RecorderHandler(socketserver.StreamRequestHandler):
    def read_exact(self, count):
        data = self.rfile.read(count)
        if len(data) != count:
            raise EOFError("short SOCKS5 message")
        return data

    def handle(self):
        server = self.server
        event = {"peer": server.label, "host": "", "port": 0, "path": None,
                 "auth": False, "error": None}
        with server.lock:
            server.events.append(event)
        try:
            self.request.settimeout(5)
            if self.read_exact(1) != b"\x05":
                raise RuntimeError("not SOCKS5")
            methods = self.read_exact(self.read_exact(1)[0])
            if 2 not in methods:
                event["error"] = "user/pass auth not offered"
                self.request.sendall(b"\x05\xff")
                return
            self.request.sendall(b"\x05\x02")
            version, ulen = self.read_exact(2)
            user = self.read_exact(ulen)
            password = self.read_exact(self.read_exact(1)[0])
            if version != 1 or user != server.user or password != server.password:
                event["error"] = "bad credentials"
                self.request.sendall(b"\x01\x01")
                return
            event["auth"] = True
            self.request.sendall(b"\x01\x00")
            req = self.read_exact(4)
            if req[:2] != b"\x05\x01":
                raise RuntimeError("not SOCKS5 CONNECT")
            if req[3] == 1:
                host = socket.inet_ntop(socket.AF_INET, self.read_exact(4))
            elif req[3] == 3:
                host = self.read_exact(self.read_exact(1)[0]).decode()
            else:
                raise RuntimeError("unsupported address type")
            event["host"] = host
            event["port"] = int.from_bytes(self.read_exact(2), "big")
            self.request.sendall(b"\x05\x00\x00\x01\x7f\x00\x00\x01\x00\x00")
            fields = self.rfile.readline().decode("latin1", "replace").split()
            while self.rfile.readline() not in (b"\r\n", b"\n", b""):
                pass
            event["path"] = fields[1] if len(fields) >= 2 else None
            body = f"peer={server.label};path={event['path']}".encode()
            header = b"HTTP/1.1 200 OK\r\nContent-Length: " + str(len(body)).encode()
            self.request.sendall(header + b"\r\nConnection: close\r\n\r\n" + body)
        except Exception as exc:
            event["error"] = event["error"] or str(exc)


class FakeHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_):
        pass

    def do_GET(self):
        if self.path == "/usage":
            body, kind = json.dumps(SNAPSHOT).encode(), "application/json"
        else:
            self.server.state["origin"].append(self.path)
            body, kind = f"peer=origin;path={self.path}".encode(), "text/plain"
        self.send_response(200)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(body)


def http_server(state):
    server = ThreadingHTTPServer(("127.0.0.1", 0), FakeHandler)
    server.state = state
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


FIXTURE = r'''#!/bin/sh
if [ "$1" = "models" ]; then printf 'fixture-model\tFixture Model\n'; exit 0; fi
set -eu
. ./probe.conf
get() { curl -q --noproxy '' --silent --show-error --fail --max-time 5 "$@"; }
if [ "$offline" = 1 ]; then
  [ -z "${HTTP_PROXY:-}${HTTPS_PROXY:-}${ALL_PROXY:-}${http_proxy:-}${https_proxy:-}${all_proxy:-}" ] || exit 10
  if get "http://127.0.0.1:$general_port/offline" >/dev/null 2>&1; then exit 11; fi
  exit 0
fi
for mode in $modes; do
  tunnel=""
  case "$mode" in
    http-connect) proxy="$HTTPS_PROXY"; tunnel="--proxytunnel"; port=443 ;;
    socks5h) proxy="$ALL_PROXY"; port=443 ;;
    plain-http) proxy="$HTTP_PROXY"; port=80 ;;
  esac
  case "$proxy" in socks5://*) proxy="socks5h://${proxy#socks5://}" ;; esac
  # Never fall through to a real provider if the environment regresses.
  case "$proxy" in
    http://127.0.0.1:*|http://169.254.1.2:*|socks5h://127.0.0.1:*|socks5h://169.254.1.2:*|socks5h://*@127.0.0.1:*|socks5h://*@169.254.1.2:*) ;;
    *) exit 12 ;;
  esac
  get --proxy "$proxy" $tunnel "http://$provider_host:$port/probe/$case_name/provider/$mode" >/dev/null
  get --proxy "$proxy" $tunnel "http://$general_host:$general_port/probe/$case_name/general/$mode" >/dev/null
done
'''


def probe_sandbox():
    bwrap, pasta = shutil.which("bwrap"), shutil.which("pasta")
    if not bwrap:
        raise SystemExit("SKIP: bwrap not found in PATH; run on a bwrap-capable host")
    base = [bwrap, "--ro-bind", "/", "/", "--unshare-pid", "--die-with-parent", "--", "/bin/true"]
    result = subprocess.run(base, capture_output=True, text=True, timeout=5)
    if result.returncode:
        raise SystemExit(f"SKIP: bwrap unavailable: {result.stderr.strip()}")
    if not pasta:
        print("SKIP isolated: pasta not found in PATH")
        return False
    result = subprocess.run([pasta, "--quiet", "--config-net", "--no-map-gw",
                             "--map-host-loopback", "169.254.1.2", "--", *base],
                            capture_output=True, text=True, timeout=5)
    if result.returncode:
        print(f"SKIP isolated: {result.stderr.strip()}")
        return False
    return True


def build_pool(root):
    if len(sys.argv) == 2:
        return Path(sys.argv[1]).resolve(strict=True)
    if len(sys.argv) != 1:
        raise SystemExit(f"usage: {sys.argv[0]} [path-to-herdr-pool]")
    target = root / "herdr-pool"
    subprocess.run(["go", "build", "-o", str(target), "./cmd/herdr-pool"],
                   cwd=ROOT, timeout=180, check=True)
    return target


def setup(root, usage_port, account_port, sandbox_port):
    home, config, data = root / "home", root / "config", root / "data"
    space, work, stub_bin = root / "space", root / "work", root / "bin"
    for path in (home / ".local/bin", config, data, space, work, stub_bin):
        path.mkdir(parents=True, exist_ok=True)
    fixture, podman = home / ".local/bin/agy", stub_bin / "podman"
    write(fixture, FIXTURE)
    write(podman, "#!/bin/sh\n[ \"$1\" = ps ] && echo '[]' || exit 1\n")
    for executable in (fixture, podman):
        executable.chmod(0o755)
    for profile, proxy in (("global", "sandbox-proxy"), ("space", "same_as_account")):
        directory = config / "harnesses/agy" / profile
        write(directory / "profile.json", {"enabled": True, "sandbox_proxy": proxy})
        write(directory / "settings.json", {"model": MODEL})

    def proxy_entry(pid, user, password, port):
        return {"id": pid, "host": "127.0.0.1", "port": port, "username": user,
                "has_auth": True, "status": "ok", "created_at": "2026-01-01T00:00:00Z",
                "url": f"socks5://{user}:{password}@127.0.0.1:{port}"}

    write(config / "accounts.json", {
        "version": 2, "image": "localhost/usage-streamer:latest", "base_port": usage_port,
        "poll_interval": "10s", "agy_bin": str(fixture),
        "defaults": {"account_strategy": "smallest_first", "network_mode": "host",
                     "sandbox_proxy": "same_as_account", "min_quota_pct": 2,
                     "keep_free_model_accounts": True, "jev_auto_select": False},
        "proxies": [proxy_entry("account-proxy", ACCOUNT_USER, ACCOUNT_PASS, account_port),
                    proxy_entry("sandbox-proxy", SANDBOX_USER, SANDBOX_PASS, sandbox_port)],
        "accounts": [{"id": ACCOUNT_ID, "harness": "agy", "number": 1,
                      "label": "Fixture AGY 1", "show_usage": True, "allow_herdr": True,
                      "proxy_id": "account-proxy", "enabled_models": [MODEL],
                      "created_at": "2026-01-01T00:00:00Z"}],
        "spaces": {f"id:{SPACE_ID}": {
            "label": "Split e2e", "folder": str(space),
            "use_default_profiles": True, "use_default_accounts": True,
            "profile_proxies": {"agy/space": "sandbox-proxy"},
        }},
    })
    env = {"HOME": str(home), "LANG": "C.UTF-8", "TERM": "xterm-256color",
           "PATH": f"{stub_bin}:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
           "HERDR_POOL_CONFIG_DIR": str(config), "HERDR_POOL_DATA_DIR": str(data),
           "HERDR_POOL_DISABLE_HINDSIGHT": "1"}
    return space, work, env


def check_recorder(events, recorder, case, specs):
    expected = {}
    for role, (host, modes, general_port) in specs.items():
        for mode in modes:
            path = f"/probe/{case}/{role}/{mode}"
            port = general_port if role == "general" else (80 if mode == "plain-http" else 443)
            expected[path] = (host, port)
    paths = [event["path"] for event in events]
    assert len(paths) == len(expected) and set(paths) == set(expected), (
        case, recorder.label, events, expected)
    for event in events:
        assert event["peer"] == recorder.label and event["auth"] and not event["error"], event
        host, port = expected[event["path"]]
        assert (event["host"], event["port"]) == (host, port), (case, event)


def main():
    pasta_ok = probe_sandbox()
    with tempfile.TemporaryDirectory(prefix="herdr-split-e2e-") as tmp:
        root = Path(tmp)
        pool = build_pool(root)
        state = {"origin": []}
        usage, origin = http_server(state), http_server(state)
        account = Recorder("account", ACCOUNT_USER, ACCOUNT_PASS)
        sandbox = Recorder("sandbox", SANDBOX_USER, SANDBOX_PASS)
        try:
            space, work, env = setup(root, usage.server_port, account.port, sandbox.port)
            cases = [
                ("split-host", "host", "agy/global", None, "split", MODES, GENERAL_HOST, 80),
                ("same-account-host", "host", "agy/global", "same_as_account", "same", ("socks5h",), GENERAL_HOST, 80),
                ("direct-host", "host", "agy/global", "direct", "direct", MODES, "127.0.0.1", origin.server_port),
            ]
            if pasta_ok:
                cases.insert(1, ("split-isolated", "isolated", "agy/space", None, "split", MODES, GENERAL_HOST, 80))
                cases.append(("same-account-isolated", "isolated", "agy/global", "same_as_account", "same", ("socks5h",), GENERAL_HOST, 80))
            cases.append(("offline-host", "offline", "agy/global", None, "offline", (), "127.0.0.1", origin.server_port))
            for case, net, profile, proxy, kind, modes, general_host, general_port in cases:
                offline = kind == "offline"
                write(work / "probe.conf", "\n".join([
                    f"case_name={case}", f"provider_host={PROVIDER_HOST}",
                    f"general_host={general_host}", f"general_port={general_port}",
                    f"modes=\"{' '.join(modes)}\"", f"offline={int(offline)}", ""]))
                before = (len(account.snapshot()), len(sandbox.snapshot()), len(state["origin"]))
                args = [str(pool), "run", f"--profile={profile}", f"--account={ACCOUNT_ID}",
                        f"--space={space}", f"--space-id={SPACE_ID}", f"--cwd={work}",
                        f"--session-id=fixture-{case}", f"--net={net}",
                        "--task=split proxy fixture"]
                if proxy is not None:
                    args.append(f"--sandbox-proxy={proxy}")
                result = subprocess.run(args, env=env, stdin=subprocess.DEVNULL,
                                        capture_output=True, text=True, timeout=25)
                assert result.returncode == 0, (case, result.stdout, result.stderr)
                a = account.snapshot()[before[0]:]
                b = sandbox.snapshot()[before[1]:]
                o = state["origin"][before[2]:]
                if offline:
                    assert (len(a), len(b), len(o)) == (0, 0, 0), (case, a, b, o)
                elif kind == "split":
                    check_recorder(a, account, case, {"provider": (PROVIDER_HOST, modes, general_port)})
                    check_recorder(b, sandbox, case, {"general": (general_host, modes, general_port)})
                    assert len(o) == 0, (case, o)
                elif kind == "same":
                    check_recorder(a, account, case, {
                        "provider": (PROVIDER_HOST, modes, general_port),
                        "general": (general_host, modes, general_port)})
                    assert (len(b), len(o)) == (0, 0), (case, b, o)
                else:
                    check_recorder(a, account, case, {"provider": (PROVIDER_HOST, modes, general_port)})
                    assert len(b) == 0, (case, b)
                    assert len(o) == len(modes), (case, o)
                    assert set(o) == {f"/probe/{case}/general/{mode}" for mode in modes}, o
                print(f"PASS {case}", flush=True)
        finally:
            for server in (account, sandbox, usage, origin):
                server.shutdown()
                server.server_close()
    print("Split-proxy sandbox integration passed")


if __name__ == "__main__":
    main()
