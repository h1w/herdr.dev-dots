import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const root = new URL("../herdr/mods/pool-side/", import.meta.url);
const [agentsSource, machineSource, activitySource] = await Promise.all(["agents.js", "machine-scope.js", "activity.js"].map(file => readFile(new URL(file, root), "utf8")));
const context = vm.createContext({ localStorage: { getItem: () => null, setItem() {} } });
const opened = [];
const commands = [];
const terminal = { address: "vps/work519", created_ms: 1234, state: "live" };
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
  agents: () => [], terminals: () => [terminal], panes: () => [], focused: () => null,
  exec: async () => ({ code: 0, stdout: "{}" }), home: () => "/home/test", hc: async () => ({ code: 0 }),
  run: (command, args) => commands.push({ command, args }), shared: () => null, spaces: () => [],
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
const agent = { address: "vps/work519", pane: "pane-1", title: "Worker", status: "working", focused: false, seq: 1 };
const activity = { run_id: "run-1", started_at: "2026-12-17T10:00:00Z", provider: "Google AI Studio", model: "fixed-model", pinned: false };
const theme = { dim: "#777", foreground: "#111", muted: "#555", hover: "#eee", selected: "#eee", working: "#0a0", done: "#080", idle: "#888", blocked: "#a00", input: "#ddd" };
const contextEvent = { stop_propagation() {} };

test("eligible agent and helper right-click opens its own monitor without replacing left-click", () => {
  opened.length = 0;
  commands.length = 0;
  const list = new AgentList(null, false);
  list.changed[agent.address] = { at: 1 };
  const row = list.row(theme, agent, { label: "Worker", detail: null }, "OpenCode · fixed-model", [], 1000, true, false, false, activity);
  let stopped = false;
  row.events.on_mouse_down(null, { stop_propagation() { stopped = true; } });
  assert.equal(stopped, true);
  assert.equal(opened[0].props.session.id, "work519");
  row.events.on_click();
  assert.deepEqual(JSON.parse(JSON.stringify(commands[0])), { command: "pane.focus", args: { pane: "pane-1" } });

  const helper = list.subRow(theme, agent.address, { terminal, status: "working", lines: ["└"] }, "OpenCode · fixed-model", null, new Map(), true, activity);
  helper.events.on_mouse_down(null, { stop_propagation() {} });
  assert.equal(opened[1].props.session.id, "work519");
  helper.events.on_click();
  assert.deepEqual(JSON.parse(JSON.stringify(commands[1])), { command: "terminal.peek", args: { terminal: agent.address } });

  const ineligible = list.row(theme, agent, { label: "Worker", detail: null }, "", [], 1000, true, false, false, null);
  assert.equal(ineligible.events.on_mouse_down, undefined);
});

test("compact rail right-click opens a machine-bound monitor for an eligible terminal", () => {
  opened.length = 0;
  const list = new AgentList(null, false);
  list.changed[agent.address] = { at: 1 };
  list.poolDetails.set("vps", { activity: new Map([["work519", activity]]), labels: new Map([["work519", "fixed-model"]]) });
  const rail = list.rows(theme, true, "vps", [agent], [agent], [], false)[0];
  const row = find(rail, `agent-${agent.address}`);
  assert.equal(typeof row.events.on_mouse_down, "function");
  let stopped = false;
  row.events.on_mouse_down("right", { stop_propagation() { stopped = true; } });
  assert.equal(stopped, true);
  assert.equal(opened.length, 1);
  assert.equal(opened[0].kind, "window");
  assert.equal(opened[0].key, `pool-activity:${agent.address}`);
  assert.equal(opened[0].props.session.machine, "vps");
  assert.equal(opened[0].props.session.id, "work519");
});
