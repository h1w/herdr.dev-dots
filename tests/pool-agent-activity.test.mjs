import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const root = new URL("../herdr/mods/pool-side/", import.meta.url);
const [agentsSource, machineSource, activitySource] = await Promise.all(["agents.js", "machine-scope.js", "activity.js"].map(file => readFile(new URL(file, root), "utf8")));
const context = vm.createContext({ localStorage: { getItem: () => null, setItem() {} } });
const opened = [];
const commands = [];
const poolReads = [];
let currentSpaces = [];
let poolReply = "{}";
const terminal = { address: "vps/work519", created_ms: 1234, state: "live", argv: ["herdr-pool", "run"] };
const pinnedTerminal = { address: "vps/work520", created_ms: 1235, state: "live", argv: ["herdr-pool", "run"] };
let currentTerminals = [terminal];
const element = id => {
  const node = { key: id, items: [], events: {} };
  return new Proxy(node, { get(target, name, self) {
    if (name in target) return target[name];
    if (name === "id") return value => { target.key = value; return self; };
    if (name === "child") return value => { target.items.push(value); return self; };
    if (name === "children") return values => { target.items.push(...values); return self; };
    if (name === "when") return (condition, fn) => condition ? fn(self) : self;
    if (String(name).startsWith("on_")) return (...args) => { target.events[name] = args.at(-1); return self; };
    return () => self;
  } });
};
const api = {
  agents: () => [], terminals: () => currentTerminals, panes: () => [], focused: () => null,
  exec: async (cmd, args, options) => { poolReads.push({ cmd, args, options }); return { code: 0, stdout: poolReply }; }, home: () => "/home/test", hc: async () => ({ code: 0 }),
  notify: () => {},
  run: (command, args) => commands.push({ command, args }), shared: () => null, spaces: () => currentSpaces,
  setAgentOrder() {}, window: () => ({ visible: true }), layoutOptions: () => ({}),
  openOverlay: spec => opened.push(spec),
  closeOverlay() {}, theme: () => ({}),
};
const shim = exports => new vm.SyntheticModule(Object.keys(exports), function () {
  for (const [key, value] of Object.entries(exports)) this.setExport(key, value);
}, { context });
const machines = new vm.SourceTextModule(machineSource, { context });
const module = new vm.SourceTextModule(agentsSource, { context });
const dependencies = {
  "gpui-kit": shim({ div: element, image: () => element(), svg: () => element() }),
  "gpui-base": shim({ h_flex: element, v_flex: element }),
  herdr: shim(api),
  "./machine-scope.js": machines,
  "./activity.js": new vm.SourceTextModule(activitySource, { context }),
};
await machines.link(name => dependencies[name]);
await machines.evaluate();
await module.link(name => dependencies[name]);
await module.evaluate();
const { AgentList } = module.namespace;

const find = (tree, id) => tree?.key === id ? tree : tree?.items?.map(child => find(child, id)).find(Boolean);
const agent = { address: "vps/work519", pane: "pane-1", title: "Worker", program: { key: "opencode", name: "OpenCode" }, status: "working", focused: false, seq: 1 };
const activity = { run_id: "run-1", started_at: "2026-12-17T10:00:00Z", provider: "Google AI Studio", model: "fixed-model", pinned: false };
const theme = { dim: "#777", foreground: "#111", muted: "#555", hover: "#eee", selected: "#eee", working: "#0a0", done: "#080", idle: "#888", blocked: "#a00", input: "#ddd" };
const contextEvent = { stop_propagation() {} };

test("eligible agent and helper right-click opens its own monitor without replacing left-click", () => {
  opened.length = 0;
  commands.length = 0;
  const list = new AgentList(null, false);
  list.changed[agent.address] = { at: 1 };
  const row = list.row(theme, agent, { label: "Worker", detail: null }, "OpenCode · fixed-model", [], 1000, true, false, false, activity);
  const pool = find(row, `pool-activity-${agent.address}`);
  assert.ok(pool);
  let poolStopped = false;
  pool.events.on_click(null, { stop_propagation() { poolStopped = true; } });
  assert.equal(poolStopped, true);
  assert.equal(opened.length, 1);
  let stopped = false;
  row.events.on_mouse_down(null, { stop_propagation() { stopped = true; } });
  assert.equal(stopped, true);
  assert.equal(opened[1].props.session.id, "work519");
  row.events.on_click();
  assert.deepEqual(JSON.parse(JSON.stringify(commands[0])), { command: "pane.focus", args: { pane: "pane-1" } });

  const helper = list.subRow(theme, agent.address, { terminal, status: "working", lines: ["└"] }, "OpenCode · fixed-model", null, new Map(), true, activity);
  const helperPool = find(helper, `pool-activity-${agent.address}`);
  assert.ok(helperPool);
  helperPool.events.on_click(null, { stop_propagation() {} });
  assert.equal(opened[2].props.session.id, "work519");
  helper.events.on_mouse_down(null, { stop_propagation() {} });
  assert.equal(opened[3].props.session.id, "work519");
  helper.events.on_click();
  assert.deepEqual(JSON.parse(JSON.stringify(commands[1])), { command: "terminal.peek", args: { terminal: agent.address } });

  const ineligible = list.row(theme, { ...agent, program: { key: "bash", name: "Bash" } }, { label: "Worker", detail: null }, "", [], 1000, true, false, false, null);
  assert.equal(ineligible.events.on_mouse_down, undefined);
  assert.equal(find(ineligible, `pool-activity-${agent.address}`), undefined);
});

test("browser control appears only for browser-enabled live local orchestrator in active local Space", async () => {
  currentSpaces = [{ id: "local-space", active: true, machine: null }];
  currentTerminals = [{ ...terminal, address: "work519", state: "live" }];
  poolReply = JSON.stringify({ work519: { harness: "opencode", profile: "whatever", browser: true }, worker: { browser: false } });
  const jobs = [];
  const cx = { timer: { every() {} }, notify() {}, spawn(fn) { jobs.push(fn(cx)); } };
  const list = new AgentList(cx, true);
  await Promise.all(jobs);
  const localAgent = { ...agent, address: "work519", space: "local-space" };
  list.changed[localAgent.address] = { at: 1 };
  const row = list.row(theme, localAgent, { label: "Orchestrator", detail: null }, null, [], 1000, true, false, false, null);
  const button = find(row, `browser-${localAgent.address}`);
  assert.ok(button);
  let stopped = false;
  const pending = [];
  poolReads.length = 0;
  poolReply = '{"state":"opened"}';
  button.events.on_click(null, { stop_propagation() { stopped = true; }, spawn(fn) { pending.push(fn()); } });
  await Promise.all(pending);
  assert.equal(stopped, true);
  assert.deepEqual(JSON.parse(poolReads.at(-1).args[2]), { id: "work519", created_ms: 1234, space_id: "local-space" });
  assert.equal(poolReads.at(-1).options.timeout, 28000);

  const worker = { ...localAgent, address: "worker" };
  currentTerminals = [...currentTerminals, { ...terminal, address: "worker", state: "live" }];
  list.changed[worker.address] = { at: 1 };
  const workerRow = list.row(theme, worker, { label: "Worker", detail: null }, null, [], 1000, true, false, false, null);
  assert.equal(find(workerRow, "browser-worker"), undefined);
  currentSpaces = [];
  currentTerminals = [terminal];
  poolReads.length = 0;
  poolReply = "{}";
});

test("the remote sidebar refresh recognizes the real pooled and pinned activity JSON", async () => {
  opened.length = 0;
  currentSpaces = [{ active: true, machine: "vps" }];
  currentTerminals = [terminal, pinnedTerminal];
  const pooledActivity = { run_id: "run-pooled", started_at: "2026-12-17T10:00:00Z", provider: "Google AI Studio", pinned: false };
  const pinnedActivity = { run_id: "run-pinned", started_at: "2026-12-17T10:01:00Z", provider: "Google AI Studio", pinned: true };
  poolReply = `{"work519":{"harness":"opencode","profile":"developer","account":"gai-pool","model":"google/gemini-3.6-flash","browser":true,"activity":{"run_id":"run-pooled","started_at":"2026-12-17T10:00:00Z","provider":"Google AI Studio","pinned":false}},"work520":{"harness":"opencode","profile":"developer","account":"GAI 1","model":"google/gemini-3.6-flash","activity":{"run_id":"run-pinned","started_at":"2026-12-17T10:01:00Z","provider":"Google AI Studio","pinned":true}}}`;
  const sidebarJSON = JSON.parse(poolReply);
  assert.deepEqual(Object.keys(sidebarJSON.work519), ["harness", "profile", "account", "model", "browser", "activity"]);
  assert.deepEqual(Object.keys(sidebarJSON.work519.activity), ["run_id", "started_at", "provider", "pinned"]);
  assert.equal(sidebarJSON.work519.activity.pinned, false);
  assert.equal(sidebarJSON.work520.activity.pinned, true);
  poolReads.length = 0;
  const jobs = [];
  const cx = { timer: { every() {} }, notify() {}, spawn(fn) { jobs.push(fn(cx)); } };
  const list = new AgentList(cx, true);
  await jobs[0];
  const loaded = list.poolDetails.get("vps");
  assert.deepEqual([...loaded.browser], ["work519"]);
  assert.deepEqual([...loaded.activity.keys()].sort(), ["work519", "work520"]);
  assert.deepEqual(JSON.parse(JSON.stringify(loaded.activity.get("work519"))), { ...pooledActivity, model: "google/gemini-3.6-flash" });
  assert.deepEqual(JSON.parse(JSON.stringify(loaded.activity.get("work520"))), { ...pinnedActivity, model: "google/gemini-3.6-flash" });
  const pooledButton = find(list.subRow(theme, agent.address, { terminal, status: "working", lines: ["└"] }, null, null, new Map(), true, loaded.activity.get("work519")), `pool-activity-${agent.address}`);
  const pinnedAddress = pinnedTerminal.address;
  const pinnedButton = find(list.subRow(theme, agent.address, { terminal: pinnedTerminal, status: "working", lines: ["└"] }, null, null, new Map(), true, loaded.activity.get("work520")), `pool-activity-${pinnedAddress}`);
  assert.ok(pooledButton);
  assert.ok(pinnedButton);
  pooledButton.events.on_click(null, { stop_propagation() {} });
  pinnedButton.events.on_click(null, { stop_propagation() {} });
  assert.equal(opened[0].props.session.pinned, false);
  assert.equal(opened[1].props.session.pinned, true);
  assert.equal(opened[0].props.session.machine, "vps");
  assert.equal(opened[1].props.session.machine, "vps");
  assert.equal(jobs.length, 1);
  assert.equal(poolReads.length, 1);
  assert.equal(poolReads[0].options.on, "vps");
  assert.deepEqual(JSON.parse(poolReads[0].args.at(-1)).map(ref => ref.id), ["work519", "work520"]);
  currentSpaces = [];
  currentTerminals = [terminal];
  poolReply = "{}";
});

test("nested helpers with a wrapped command use exact session identity without exposing arguments", async () => {
  opened.length = 0;
  poolReads.length = 0;
  currentSpaces = [{ active: true, machine: "vps" }];
  const wrapped = { ...terminal, parent: "vps/lead", program: { key: "opencode" }, argv: ["env", "private-argument", "wrapper"] };
  currentTerminals = [
    wrapped,
    { ...wrapped, address: "vps/shell", program: { key: "bash" }, argv: ["bash"] },
    { ...wrapped, address: "vps/stopped", state: "finished" },
    { ...wrapped, address: "other/remote" },
    { ...wrapped, address: "vps/unrelated", parent: null },
  ];
  poolReply = JSON.stringify({ work519: { harness: "opencode", profile: "developer", account: "gai-pool", model: "fixed-model", activity } });
  const jobs = [];
  const cx = { timer: { every() {} }, notify() {}, spawn(fn) { jobs.push(fn(cx)); } };
  const list = new AgentList(cx, true);
  await Promise.all(jobs);
  assert.deepEqual(JSON.parse(poolReads[0].args.at(-1)), [{ id: "work519", created_ms: 1234 }]);
  const data = list.poolDetails.get("vps");
  assert.deepEqual([...data.activity.keys()], ["work519"]);
  const row = list.subRow(theme, "vps/lead", { terminal: wrapped, status: "working", lines: ["└"] },
    data.labels.get("work519"), null, new Map(), true, data.activity.get("work519"));
  row.events.on_mouse_down("right", contextEvent);
  assert.equal(opened[0].props.session.run_id, activity.run_id);
  assert.equal(opened[0].props.session.id, "work519");
  currentSpaces = [];
  currentTerminals = [terminal];
  poolReply = "{}";
});

test("host-mode orchestrators launched with --as-orchestrator --profile are recognized as orchestrator sessions", async () => {
  poolReads.length = 0;
  currentSpaces = [{ active: true, machine: "vps" }];
  currentTerminals = [
    {
      address: "vps/host519",
      created_ms: 4242,
      state: "live",
      cwd: "/fallback/cwd",
      argv: [
        "/usr/local/bin/herdr-pool", "run", "--as-orchestrator", "--profile", "opencode/developer",
        "--autonomous", "--account", "zcode-1", "--cwd", "/projects/repo",
        "--space", "/projects/repo", "--space-id", "space-host",
      ],
    },
    {
      address: "vps/host520",
      created_ms: 4243,
      state: "live",
      cwd: "/fallback/cwd",
      argv: ["herdr-pool", "run", "--as-orchestrator", "--profile=codex/reviewer", "--autonomous", "--", "--orchestrator", "agy"],
    },
  ];
  const jobs = [];
  const cx = { timer: { every() {} }, notify() {}, spawn(fn) { jobs.push(fn(cx)); } };
  const list = new AgentList(cx, true);
  await Promise.all(jobs);
  assert.deepEqual(JSON.parse(poolReads[0].args.at(-1)), [
    { id: "host519", created_ms: 4242, orchestrator: "opencode", space_id: "space-host", cwd: "/projects/repo" },
    { id: "host520", created_ms: 4243, orchestrator: "codex", cwd: "/fallback/cwd" },
  ]);
  assert.equal(list.poolBusy.size, 0);
  currentSpaces = [];
  currentTerminals = [terminal];
  poolReply = "{}";
});

test("compact rail right-click opens a machine-bound monitor for an eligible terminal", () => {
  opened.length = 0;
  commands.length = 0;
  const list = new AgentList(null, false);
  list.changed[agent.address] = { at: 1 };
  list.poolDetails.set("vps", { activity: new Map([["work519", activity]]), labels: new Map([["work519", "fixed-model"]]) });
  const rail = list.rows(theme, true, "vps", [agent], [agent], [], false)[0];
  const row = find(rail, `agent-${agent.address}`);
  assert.equal(typeof row.events.on_mouse_down, "function");
  const shortcut = find(rail, `pool-activity-${agent.address}`);
  assert.ok(shortcut);
  shortcut.events.on_click(null, { stop_propagation() {} });
  assert.equal(opened.length, 1);
  assert.equal(commands.length, 0, "the shortcut does not focus the terminal");
  let stopped = false;
  row.events.on_mouse_down("right", { stop_propagation() { stopped = true; } });
  assert.equal(stopped, true);
  assert.equal(opened.length, 2);
  assert.equal(opened[0].kind, "dialog");
  assert.equal(opened[0].modal, false);
  assert.equal(opened[0].key, `pool-activity:${agent.address}`);
  assert.equal(opened[0].props.session.machine, "vps");
  assert.equal(opened[0].props.session.id, "work519");
});

test("sidebar displays live Global Router upstream route line under the session metadata", async () => {
  poolReads.length = 0;
  currentSpaces = [{ active: true, machine: "vps" }];
  currentTerminals = [terminal];
  poolReply = JSON.stringify({
    work519: {
      harness: "opencode",
      profile: "Orchestrator",
      account: "Global Router",
      model: "herdr-pool/deepseek-v4.1-flash-1214",
      model_label: "DeepSeek V4.1 Flash 1214",
      activity,
      active_route: {
        provider: "OpenCode Go",
        model: "deepseek-v4.1-flash",
        account: "OC 1",
        state: "streaming",
      },
    },
  });
  const jobs = [];
  const cx = { timer: { every() {} }, notify() {}, spawn(fn) { jobs.push(fn(cx)); } };
  const list = new AgentList(cx, true);
  await Promise.all(jobs);

  const data = list.poolDetails.get("vps");
  assert.equal(data.routes.get("work519")?.text, "→ OpenCode Go · deepseek-v4.1-flash (OC 1)");
  assert.equal(data.routes.get("work519")?.active, true);

  list.changed[agent.address] = { at: 1 };
  const rendered = list.row(
    theme, agent, { label: "Lead", detail: "Lead" }, data.labels.get("work519"),
    [], 2, true, false, false, data.activity.get("work519"), data.routes.get("work519"),
  );
  const textNodes = [];
  const collectText = node => {
    if (typeof node === "string") textNodes.push(node);
    else if (Array.isArray(node?.items)) for (const c of node.items) collectText(c);
  };
  collectText(rendered);
  assert.ok(textNodes.includes("→ OpenCode Go · deepseek-v4.1-flash (OC 1)"), `missing live route in ${JSON.stringify(textNodes)}`);
  assert.ok(textNodes.includes("OPENCODE · Orchestrator (Global Router) · DeepSeek V4.1 Flash 1214"), `missing session label in ${JSON.stringify(textNodes)}`);

  currentSpaces = [];
  poolReply = "{}";
});
