import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const modDir = new URL("../herdr/mods/usage-bar/", import.meta.url);
const [barSource, machineSource, prioritySource, panelSource] = await Promise.all(
  ["main.js", "machine.js", "model-priority.js", "priority-panel.js"].map((file) => readFile(new URL(file, modDir), "utf8")),
);
const sidebarSource = await readFile(new URL("../herdr/mods/pool-side/machine-scope.js", import.meta.url), "utf8");
const STREAMER = "http://127.0.0.1:18701";
const LOCAL_HOME = "/home/laptop";
const ok = (data) => ({ code: 0, stdout: JSON.stringify(data), stderr: "" });

function topology(label) {
  // Both machines deliberately use the same IDs, port and Space path.
  return {
    accounts: [{ id: "codex-1", label, active: true, container: "usage-streamer-1" }],
    containers: [{ name: "usage-streamer-1", base_url: STREAMER }],
    profiles: [{ id: "codex/developer", name: `${label} profile` }],
    spaces: { "/projects/repo": { has_overrides: label === "VPS" } },
  };
}

function quota(label) {
  return { accounts: { "codex-1": { status: "ok", models: [{ id: `${label}-model` }] } } };
}

// Capture the callbacks the mod binds to native elements without emulating GPUI layout.
function element(id) {
  const node = { key: id, items: [], events: {} };
  return new Proxy(node, {
    get(target, name, el) {
      if (name in target) return target[name];
      if (name === "id") return (value) => { target.key = value; return el; };
      if (name === "child") return (child) => { target.items.push(child); return el; };
      if (name === "children") return (children) => { target.items.push(...children); return el; };
      if (name === "when") return (condition, fn) => condition ? fn(el) : el;
      if (name.startsWith("on_")) return (...args) => { target.events[name] = args.at(-1); return el; };
      return () => el;
    },
  });
}

function eventFor(tree, id, type) {
  const find = (node) => typeof node === "object" && node &&
    (node.key === id ? node : node.items.map(find).find(Boolean));
  const cb = find(tree)?.events[type];
  assert.equal(typeof cb, "function", `${id} binds ${type}`);
  return cb;
}

async function fixture(props = {}) {
  let active = [{ id: "local-space", active: true, machine: null, folder: "/projects/repo" }];
  let livePanes = [];
  const calls = [];
  const refs = new Map();
  const tasks = [];
  const overlays = [];
  const commands = [];
  const stubs = {
    status: (on) => ok(topology(on ? "VPS" : "Laptop")),
    remoteRequest: (url) => ({ code: 0, stderr: "", stdout: `${JSON.stringify(quota("VPS"))}\n200` }),
    stage: () => ({ code: 0, stderr: "", stdout: "/root/.local/share/herdr-pool-install/source.123abc/scripts/install-pool-headless.sh\n" }),
  };
  const api = {
    appHome: () => `${LOCAL_HOME}/.config/herdr-app`,
    checking: () => true,
    closeOverlay() {},
    exec: async (command, args, options) => {
      const on = options?.on ?? null;
      calls.push({ command, args, on });
      if (command === "curl") return stubs.remoteRequest(args.at(-1), on);
      if (command === "bash") return stubs.stage(args.at(-1));
      if (command === "sh") assert.equal(args[2], "herdr-pool");
      else assert.equal(command, `${LOCAL_HOME}/.local/bin/herdr-pool`);
      return stubs.status(on, command === "sh" ? args.slice(3) : args);
    },
    home: () => LOCAL_HOME,
    nextCommand() {},
    notify() {},
    openOverlay: (overlay) => overlays.push(overlay),
    panes: () => livePanes,
    pickFiles() {},
    props: () => props,
    run: (command, args) => commands.push({ command, args }),
    setShared: (key, value) => refs.set(key, value),
    settings() {},
    shared: (key) => refs.get(key),
    spaces: () => active,
    theme() {},
    window: () => ({ visible: true }),
    writeTextFile() {},
  };
  const fetch = async (url) => {
    calls.push({ fetch: url });
    return { ok: true, json: async () => quota("Laptop") };
  };
  const context = vm.createContext({ fetch });
  const shim = (exports) => new vm.SyntheticModule(Object.keys(exports), function () {
    for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
  }, { context });
  const machine = new vm.SourceTextModule(machineSource, { context });
  const priority = new vm.SourceTextModule(prioritySource, { context });
  const panel = new vm.SourceTextModule(panelSource, { context });
  const bar = new vm.SourceTextModule(barSource, { context });
  const deps = {
    "gpui-kit": shim({ View: class {}, div: () => element() }),
    "gpui-base": shim({
      h_flex: () => element(), v_flex: () => element(),
      Input: { new: () => element() }, Textarea: {}, Popover: {},
      Button: { new: element }, Checkbox: { new: element },
      InputState: { new: () => ({ on() {}, set_value() {}, set_masked() {} }) },
      TextareaState: { new: () => ({ on() {}, set_value() {} }) },
      ScrollHandle: { new: () => ({}) },
    }),
    herdr: shim(api),
    "./machine.js": machine,
    "./model-priority.js": priority,
    "./priority-panel.js": panel,
  };
  await panel.link((name) => deps[name]);
  await panel.evaluate();
  await bar.link((name) => deps[name]);
  await bar.evaluate();
  const cx = {
    focus_handle: () => ({}),
    timer: { after() {} },
    notify() {},
    spawn(fn) { tasks.push(fn(cx)); },
  };
  const view = new bar.namespace.default();
  view.init(props, cx);
  return {
    view, cx, calls, refs, stubs, tasks, overlays, commands,
    target: (on) => machine.namespace.createPoolMachine(on, { ...api, fetch }),
    select(on) {
      active = [{ id: on ? `${on}/space` : "local-space", active: true, machine: on, folder: "/projects/repo" }];
    },
    setPaneCwd(cwd) {
      active[0].tabs = [{ id: "working-tab" }];
      livePanes = [{ tab: "working-tab", cwd }];
    },
  };
}

test("the switch changes the source for accounts, profiles, models, and Space badges", async () => {
  const f = await fixture();
  await f.view.doRefreshAll(f.cx, false, true);
  assert.equal(f.view.accounts[0].label, "Laptop");
  assert.equal(f.view.profiles[0].name, "Laptop profile");
  assert.equal(f.view.snapshots["codex-1"].models[0].id, "Laptop-model");
  assert.ok(f.calls.some((c) => c.fetch === `${STREAMER}/usage`));

  f.select("vps");
  assert.equal(f.view.followSelectedMachine(f.cx), true);
  assert.equal(f.view.accounts.length, 0);
  assert.equal(f.view.profiles.length, 0);
  const start = f.calls.length;
  await f.tasks.at(-1);
  assert.equal(f.view.accounts[0].label, "VPS");
  assert.equal(f.view.profiles[0].name, "VPS profile");
  assert.equal(f.view.snapshots["codex-1"].models[0].id, "VPS-model");
  assert.equal(f.calls.filter((c) => c.fetch).length, 1, "server loopback was not fetched from the laptop");
  assert.equal(f.calls.at(-1).on, "vps");
  assert.equal(f.calls.at(-1).args.at(-1), `${STREAMER}/usage`);
  assert.equal(f.calls[start - 1].args.at(-1), "status", "switching only reads status");
  assert.equal(f.refs.get('herdrPool.spaceOverrides:"vps"')["/projects/repo"], true);
  assert.equal(f.refs.get("herdrPool.spaceOverrides:null")["/projects/repo"], undefined);

  f.view.openSettingsDialog("profiles");
  assert.equal(f.overlays.at(-1).props.machine, "vps");
  assert.equal(f.overlays.at(-1).props.profiles[0].name, "VPS profile");
  f.setPaneCwd("/tmp/linked-worktree");
  f.view.openOrchestratorInTab("codex");
  assert.equal(f.commands.at(-1).args.space, "vps/space");
  assert.equal(f.commands.at(-1).args.argv[0], "sh");
  const { argv } = f.commands.at(-1).args;
  assert.equal(argv[argv.indexOf("--cwd") + 1], "/tmp/linked-worktree");
  assert.equal(argv[argv.indexOf("--space") + 1], "/projects/repo");

  f.select(null);
  f.view.followSelectedMachine(f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.accounts[0].label, "Laptop");
});

test("late replies cannot overwrite the selected machine, including A → B → A", async () => {
  const f = await fixture();
  let reply;
  f.stubs.status = () => new Promise((resolve) => { reply = resolve; });
  const pending = f.view.doRefreshAll(f.cx, false, true);
  f.stubs.status = (on) => ok(topology(on ? "VPS" : "Laptop"));
  f.select("vps");
  f.view.followSelectedMachine(f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.accounts[0].label, "VPS");
  f.select(null);
  f.view.followSelectedMachine(f.cx);
  await f.tasks.at(-1);
  reply(ok(topology("Stale laptop")));
  await pending;
  assert.equal(f.view.accounts[0].label, "Laptop");
  assert.equal(f.view.snapshots["codex-1"].models[0].id, "Laptop-model");
});

test("a missing or disconnected remote Pool does not fall back to local data", async () => {
  const f = await fixture();
  await f.view.doRefreshAll(f.cx, false, true);
  f.stubs.status = () => { throw new Error("unreachable"); };
  f.select("vps");
  f.view.followSelectedMachine(f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.loadedPool, false);
  assert.match(f.view.poolError, /vps: unreachable/);
  assert.equal(f.view.accounts.length, 0);
  assert.equal(f.calls.filter((c) => c.fetch).length, 1);
  f.stubs.status = () => ok(topology("VPS"));
  await f.view.doRefreshAll(f.cx, false, true);
  assert.equal(f.view.accounts[0].label, "VPS");
  assert.equal(f.view.poolError, "");
});

test("remote loopback requests preserve status and do not send credentials or use local fetch", async () => {
  const f = await fixture();
  const target = f.target("vps");
  f.stubs.remoteRequest = () => ({ code: 0, stderr: "", stdout: '{"error":"busy"}\n429' });
  const response = await target.request(`${STREAMER}/models/refresh?account=codex-1`, { method: "POST" });
  assert.equal(response.status, 429);
  assert.equal(response.ok, false);
  assert.equal((await response.json()).error, "busy");
  assert.ok(f.calls[0].args.includes("POST"));
  await assert.rejects(target.request("http://127.0.0.1:18701.example.org/usage"), /loopback/);
  await assert.rejects(target.request(`${STREAMER}/auth/submit`, { body: "test-secret" }), /without a body/);
  assert.equal(f.calls.length, 1);
});

test("the sidebar shows only the selected machine's Spaces and agents", async () => {
  const { machineSpaces, machineTerminals, selectedMachine } = await import(
    `data:text/javascript;base64,${Buffer.from(sidebarSource).toString("base64")}`
  );
  const spaces = [
    { id: "local", machine: null, folder: "/same" },
    { id: "vps/space", machine: "vps", folder: "/same", active: true },
    { id: "vps2/space", machine: "vps2", folder: "/same" },
  ];
  assert.deepEqual(machineSpaces(spaces).map((s) => s.id), ["vps/space"]);
  const terminals = ["t1", "vps/t1", "vps2/t1"].map((address) => ({ address }));
  assert.deepEqual(machineTerminals(terminals, selectedMachine(spaces)), [{ address: "vps/t1" }]);
  assert.deepEqual(machineSpaces(spaces, null).map((s) => s.id), ["local"]);
  assert.deepEqual(machineTerminals(terminals, null), [{ address: "t1" }]);
});

test("a missing remote Pool offers installation in the captured remote Space", async () => {
  const f = await fixture();
  f.stubs.status = () => ({ code: 127, stdout: "", stderr: "HERDR_POOL_PROGRAM_NOT_INSTALLED\n" });
  f.select("vps");
  f.view.followSelectedMachine(f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.poolMissing, true);
  assert.match(f.view.poolError, /not installed on vps/);
  f.view.openSettingsDialog();
  assert.equal(f.overlays.at(-1).props.poolMissing, true);
  assert.equal(f.calls.some((c) => c.command === "bash"), false);

  f.view.installRemotePool(f.cx);
  await f.tasks.at(-1);
  const upload = f.calls.find((c) => c.command === "bash");
  // The local stager transfers via hc. The installer runs in the remote Space.
  assert.equal(upload.on, null);
  assert.equal(upload.args.at(-1), "vps");
  assert.equal(f.commands.at(-1).command, "tab.new");
  assert.equal(f.commands.at(-1).args.space, "vps/space");
  assert.match(f.commands.at(-1).args.argv.at(-1), /\/install-pool-headless\.sh$/);
});

test("Accounts discover shared cards for extra registered providers on the selected machine", async () => {
  const f = await fixture({ view: "settings", machine: "vps" });
  f.stubs.status = (on, args) => {
    assert.equal(on, "vps");
    if (args[1] === "providers") return ok({ providers: [{ id: "new-api", label: "New API" }] });
    return ok({ keys: [] });
  };
  f.view.refreshAPIKeyConfigs(f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.extraAPIKeyProviders[0].label, "New API");
  assert.ok(f.view.apiKeyForms["new-api-shared"]);
  assert.equal(f.view.apiKeyForms["new-api-override"], undefined);
  assert.ok(f.calls.some((c) => c.args.slice(-3).join(" ") === "api-keys new-api list"));
  assert.ok(f.calls.some((c) => c.args.slice(-3).join(" ") === "api-keys openrouter list"));
  assert.ok(f.calls.some((c) => c.args.slice(-3).join(" ") === "api-keys typesafe list"));
});

test("native grip handlers mark insertion during motion and save exactly once on a valid release", async () => {
  const f = await fixture({ view: "settings", tab: "hindsight" });
  const state = f.view.hsPriority;
  state.snapshot = {
    revision: 3,
    providers: [{ id: "p", label: "Provider", available: true, models: [] }],
    entries: ["a", "b", "c"].map((id) => ({ id, model: id, provider: "p", enabled: true })),
  };
  const writes = [];
  state.target = {
    async pool(args) {
      assert.deepEqual(Array.from(args.slice(0, 3)), ["router", "set-models", "--revision=3"]);
      const next = JSON.parse(args[3].slice("--entries-json=".length));
      writes.push(next.map((row) => row.id));
      return { ...state.snapshot, revision: 4, entries: next };
    },
    async request() {
      return replyStatus(4);
    },
  };
  const panel = f.view.hsPanel;
  const tree = panel.render({});
  const scroll = panel.observeViewport(element("scroll"));
  const list = { x: 10, y: 30, width: 400, height: 126 };
  const viewport = { x: 0, y: 15, width: 440, height: 180 };
  const coords = (x, y) => ({ position: { x, y }, bounds: list, pressed_button: "left" });
  const down = eventFor(tree, "hs-grip-a", "on_mouse_down");
  const move = eventFor(tree, "hs-priority-list", "on_window_mouse_move");
  const up = eventFor(tree, "hs-priority-list", "on_window_mouse_up");
  eventFor(scroll, "scroll", "on_window_mouse_move")({ bounds: viewport }, f.cx);
  down(coords(20, 50), f.cx);
  move(coords(50, 150), f.cx);
  assert.equal(panel.drag.slot, 3, "the rendered insertion slot is after the last row");
  assert.deepEqual(writes, [], "motion does not save");
  up(coords(450, 150), f.cx);
  assert.equal(panel.drag, null);
  assert.deepEqual(writes, [], "releasing outside the viewport cancels");

  down(coords(20, 50), f.cx);
  move(coords(50, 150), f.cx);
  up(coords(50, 150), f.cx);
  await f.tasks.at(-1);
  assert.deepEqual(writes, [["b", "c", "a"]]);
  assert.deepEqual(state.snapshot.entries.map((row) => row.id), ["b", "c", "a"]);
});

function replyStatus(revision) {
  return { ok: true, json: async () => ({ status: "ok", model_priority_revision: revision }) };
}
