import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const modDir = new URL("../herdr/mods/usage-bar/", import.meta.url);
const [barSource, machineSource, prioritySource, panelSource] = await Promise.all(
  ["main.js", "machine.js", "model-priority.js", "priority-panel.js"].map((file) => readFile(new URL(file, modDir), "utf8")),
);

const LOCAL_HOME = "/home/laptop";

function element(id) {
  const node = { key: id, items: [], events: {}, styles: new Set() };
  return new Proxy(node, {
    get(target, name, el) {
      if (name in target) return target[name];
      if (name === "id") return (value) => { target.key = value; return el; };
      if (name === "child") return (child) => { target.items.push(child); return el; };
      if (name === "children") return (children) => { target.items.push(...children); return el; };
      if (name === "trigger" || name === "content") return (child) => { target.items.push(child); return el; };
      if (name === "when") return (condition, fn) => condition ? fn(el) : el;
      if (name === "tooltip") return (value) => { target.tooltipText = value; target.styles.add(name); return el; };
      if (name === "disabled") return (value) => { target.disabled = value; return el; };
      if (name === "h") return (value) => { target.height = value; target.styles.add(name); return el; };
      if (name.startsWith("on_")) return (...args) => { target.events[name] = args.at(-1); return el; };
      return () => { target.styles.add(name); return el; };
    },
  });
}

function findNode(tree, id) {
  return typeof tree === "object" && tree &&
    (tree.key === id ? tree : tree.items.map((child) => findNode(child, id)).find(Boolean));
}

function hasText(tree, value) {
  return tree === value || (tree?.items?.some((child) => hasText(child, value)) ?? false);
}

function eventFor(tree, id, type) {
  const cb = findNode(tree, id)?.events[type];
  assert.equal(typeof cb, "function", `${id} binds ${type}`);
  return cb;
}

async function fixture(props = {}, { machine = null, spaceId = "local-space", folder = "/projects/repo" } = {}) {
  const tasks = [];
  const commands = [];
  const execCalls = [];
  const closedOverlays = [];
  const poolCalls = [];
  const inputState = (options = {}) => ({
    placeholder: options.placeholder ?? "",
    text: "",
    handlers: {},
    on(name, callback) { this.handlers[name] = callback; },
    set_value(value) { this.text = value; },
    set_placeholder(value) { this.placeholder = value; },
    value() { return this.text; },
    set_masked(value) { this.masked = value; },
    focus() { this.focused = true; },
  });
  const input = (state) => Object.assign(element(), { inputState: state });
  const poolHandler = {
    fn: async (args) => {
      poolCalls.push(args);
      return {};
    },
  };
  const api = {
    appHome: () => `${LOCAL_HOME}/.config/herdr-app`,
    checking: () => true,
    closeOverlay: (id) => closedOverlays.push(id),
    exec: async (bin, args, opts) => {
      execCalls.push({ bin, args, opts });
      return { code: 0, stdout: JSON.stringify({ launched: true }), stderr: "" };
    },
    home: () => LOCAL_HOME,
    nextCommand() {},
    notify() {},
    openOverlay() {},
    panes: () => [],
    pickFiles() {},
    pickFolder: async () => null,
    props: () => props,
    run: (command, args) => commands.push({ command, args }),
    setShared() {},
    settings() {},
    shared() {},
    machines: () => [],
    spaces: () => [{ id: spaceId, active: true, machine, folder }],
    theme: () => ({}),
    window: () => ({ visible: true }),
    writeTextFile() {},
  };
  const context = vm.createContext({ fetch: async () => ({ ok: true, json: async () => ({}) }) });
  const shim = (exports) => new vm.SyntheticModule(Object.keys(exports), function () {
    for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
  }, { context });
  const modMachine = new vm.SourceTextModule(machineSource, { context });
  const modPriority = new vm.SourceTextModule(prioritySource, { context });
  const modPanel = new vm.SourceTextModule(panelSource, { context });
  const modBar = new vm.SourceTextModule(barSource, { context });
  const deps = {
    "gpui-kit": shim({ View: class {}, div: element }),
    "gpui-base": shim({
      h_flex: element,
      v_flex: element,
      Input: { new: input },
      Textarea: { new: input },
      Popover: { new: element },
      Button: { new: element },
      Checkbox: { new: element },
      InputState: { new: inputState },
      TextareaState: { new: inputState },
      ScrollHandle: { new: () => ({ scroll_to_item() {} }) },
    }),
    herdr: shim(api),
    "./machine.js": modMachine,
    "./model-priority.js": modPriority,
    "./priority-panel.js": modPanel,
  };
  await modBar.link((name) => deps[name]);
  await modBar.evaluate();

  const cx = {
    focus_handle: () => ({}),
    notify() {},
    spawn: (fn) => {
      const p = Promise.resolve().then(() => fn(cx));
      tasks.push(p);
      return p;
    },
    timer: { after: (_ms, fn) => fn() },
  };

  const ViewClass = modBar.namespace.default;
  const view = new ViewClass();
  view.init?.(props, cx);
  view.overlayId = "overlay-1";
  if (view.target) {
    view.target.pool = (args) => poolHandler.fn(args);
  }
  const flush = async () => {
    while (tasks.length > 0) {
      await tasks.shift();
    }
  };
  return { view, cx, commands, execCalls, closedOverlays, poolCalls, poolHandler, flush };
}

test("untouched default_terminal shows OS default and launches via tab.new", async () => {
  const { view, cx, commands, execCalls } = await fixture({
    view: "settings",
    tab: "profiles",
    defaults: { default_terminal: "" },
    systemTerminal: { default: "ptyxis", available: ["ptyxis", "ghostty"] },
    profiles: [{ id: "codex/dev", harness: "codex", name: "dev" }],
  });

  assert.equal(view.defaultTerminalInput.value(), "");
  assert.equal(view.defaultTerminalInput.placeholder, "OS default (ptyxis)");

  const tree = view.renderSettingsDialog(cx);
  assert.equal(hasText(tree, "OS default (ptyxis)"), true);

  view.openOrchestratorInTab("codex", "auto");
  view.openProfileInTab({ id: "codex/dev", harness: "codex", name: "dev" }, "auto");
  view.openTerminalSession();
  view.workerHistoryOpen = true;
  view.workerHistoryContextKey = view.workerHistoryContext().key;
  view.workerHistoryRequest = 1;
  view.workerHistorySessions = [{ run_id: "run-123456", harness: "codex", profile: "codex/dev", can_resume: true, active: false }];
  view.resumeWorkerHistorySession(view.workerHistorySessions[0], view.workerHistoryContextKey, 1);

  assert.equal(execCalls.length, 0);
  assert.equal(commands.length, 4);
  for (const call of commands) {
    assert.equal(call.command, "tab.new");
  }
});

test("saving custom terminal calls config set and routes only external terminal launches to open-terminal", async () => {
  const { view, cx, commands, execCalls, closedOverlays, poolCalls, poolHandler, flush } = await fixture({
    view: "settings",
    tab: "profiles",
    defaults: { default_terminal: "" },
    systemTerminal: { default: "ptyxis", available: ["ptyxis", "ghostty"] },
    profiles: [{ id: "codex/dev", harness: "codex", name: "dev" }],
  });

  poolHandler.fn = async (args) => {
    poolCalls.push(args);
    return {
      defaults: { default_terminal: "ghostty" },
      system_terminal: { default: "ptyxis", available: ["ptyxis", "ghostty"] },
    };
  };

  view.defaultTerminalInput.set_value("ghostty");
  view.defaultTerminalInput.handlers.change(null, cx);
  const tree = view.renderSettingsDialog(cx);
  eventFor(tree, "g-terminal-save", "on_click")(null, cx);
  await flush();

  assert.equal(JSON.stringify(poolCalls), JSON.stringify([["config", "set", "--default-terminal=ghostty"]]));
  assert.equal(view.defaults.default_terminal, "ghostty");

  view.openOrchestratorInTab("codex", "auto");
  view.openProfileInTab({ id: "codex/dev", harness: "codex", name: "dev" }, "auto");
  view.openTerminalSession();
  view.workerHistoryOpen = true;
  view.workerHistoryContextKey = view.workerHistoryContext().key;
  view.workerHistoryRequest = 1;
  view.workerHistorySessions = [{ run_id: "run-abcdef", harness: "codex", profile: "codex/dev", can_resume: true, active: false }];
  view.resumeWorkerHistorySession(view.workerHistorySessions[0], view.workerHistoryContextKey, 1);

  const tabCalls = commands.filter((c) => c.command === "tab.new");
  assert.equal(tabCalls.length, 3);
  assert.ok(tabCalls[1].args.argv.includes("--space"));
  assert.ok(tabCalls[1].args.argv.includes("--space-id"));
  assert.equal(execCalls.length, 1);
  assert.equal(execCalls[0].bin, `${LOCAL_HOME}/.local/bin/herdr-pool`);
  assert.equal(execCalls[0].args[0], "open-terminal");
  assert.equal(closedOverlays.length, 4);
});

test("reset to OS default calls config set default and restores tab.new", async () => {
  const { view, cx, commands, execCalls, poolCalls, poolHandler, flush } = await fixture({
    view: "settings",
    tab: "profiles",
    defaults: { default_terminal: "ghostty" },
    systemTerminal: { default: "ptyxis", available: ["ptyxis", "ghostty"] },
  });

  poolHandler.fn = async (args) => {
    poolCalls.push(args);
    return {
      defaults: { default_terminal: "" },
      system_terminal: { default: "ptyxis", available: ["ptyxis", "ghostty"] },
    };
  };

  const tree = view.renderSettingsDialog(cx);
  eventFor(tree, "g-terminal-reset", "on_click")(null, cx);
  await flush();

  assert.equal(JSON.stringify(poolCalls), JSON.stringify([["config", "set", "--default-terminal=default"]]));
  assert.equal(view.defaultTerminalInput.value(), "");
  assert.equal(view.defaults.default_terminal, "");

  view.openTerminalSession();
  assert.equal(execCalls.length, 0);
  assert.equal(commands.filter((c) => c.command === "tab.new").length, 1);
});

test("remote machine always uses tab.new even with default_terminal configured", async () => {
  const { view, commands, execCalls } = await fixture(
    {
      view: "settings",
      tab: "profiles",
      machine: "devbox",
      defaults: { default_terminal: "ghostty" },
      systemTerminal: { default: "ptyxis", available: ["ptyxis", "ghostty"] },
    },
    { machine: "devbox", spaceId: "remote-space", folder: "/srv/app" },
  );

  view.openTerminalSession();
  assert.equal(execCalls.length, 0);
  assert.equal(commands.length, 1);
  assert.equal(commands[0].command, "tab.new");
});
