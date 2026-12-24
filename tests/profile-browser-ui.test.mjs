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

async function fixture(props = {}) {
  const tasks = [];
  const commands = [];
  const overlays = [];
  const poolCalls = [];
  const inputState = (options = {}) => ({
    placeholder: options.placeholder,
    text: "",
    handlers: {},
    on(name, callback) { this.handlers[name] = callback; },
    set_value(value) { this.text = value; },
    value() { return this.text; },
    set_masked(value) { this.masked = value; },
    focus() { this.focused = true; },
  });
  const input = (state) => Object.assign(element(), { inputState: state });
  const stubs = {
    pool: async (args) => {
      poolCalls.push(args);
      return {};
    },
  };
  const api = {
    appHome: () => `${LOCAL_HOME}/.config/herdr-app`,
    checking: () => true,
    closeOverlay() {},
    exec: async () => ({ code: 0, stdout: "{}", stderr: "" }),
    home: () => LOCAL_HOME,
    nextCommand() {},
    notify() {},
    openOverlay: (overlay) => overlays.push(overlay),
    panes: () => [],
    pickFiles() {},
    pickFolder: async () => null,
    props: () => props,
    run: (command, args) => commands.push({ command, args }),
    setShared() {},
    settings() {},
    shared() {},
    machines: () => [],
    spaces: () => [{ id: "local-space", active: true, machine: null, folder: "/projects/repo" }],
    theme: () => ({}),
    window: () => ({ visible: true }),
    writeTextFile() {},
  };
  const context = vm.createContext({ fetch: async () => ({ ok: true, json: async () => ({}) }) });
  const shim = (exports) => new vm.SyntheticModule(Object.keys(exports), function () {
    for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
  }, { context });
  const machine = new vm.SourceTextModule(machineSource, { context });
  const priority = new vm.SourceTextModule(prioritySource, { context });
  const panel = new vm.SourceTextModule(panelSource, { context });
  const bar = new vm.SourceTextModule(barSource, { context });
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
    async sleep() {},
    notify() {},
    spawn(fn) { const task = fn(cx); tasks.push(task); return task; },
  };
  const view = new bar.namespace.default();
  view.init(props, cx);
  view.target.pool = (args) => stubs.pool(args);
  return { view, cx, tasks, commands, overlays, poolCalls, stubs };
}

test("non-orchestrator profile defaults Allow Pool browser unchecked and hides BROWSER badge", async () => {
  const profile = { id: "codex/developer", harness: "codex", name: "developer", path: "/profiles/codex/developer" };
  const f = await fixture({ view: "profile-edit", profile });
  f.view.peLoading = false;
  const dialog = f.view.render(f.cx);
  const checkbox = findNode(dialog, "pe-allow-browser");
  assert.ok(checkbox, "pe-allow-browser checkbox is rendered");
  assert.ok(hasText(checkbox, "Allow Pool browser"));
  assert.ok(!hasText(checkbox, "✓"), "checkbox is unchecked when allow_browser is omitted");

  const settings = await fixture({ view: "settings", tab: "profiles", profiles: [profile] });
  const list = settings.view.render(settings.cx);
  assert.equal(findNode(list, "prof-browser-badge-codex/developer"), undefined);
});

test("profile row shows BROWSER badge when allow_browser is true for non-orchestrator", async () => {
  const profile = {
    id: "codex/developer",
    harness: "codex",
    name: "developer",
    allow_browser: true,
    path: "/profiles/codex/developer",
  };
  const settings = await fixture({ view: "settings", tab: "profiles", profiles: [profile] });
  const tree = settings.view.render(settings.cx);
  const badge = findNode(tree, "prof-browser-badge-codex/developer");
  assert.ok(badge, "BROWSER badge is rendered");
  assert.ok(hasText(badge, "BROWSER"));
  assert.equal(badge.tooltipText, "Pool browser enabled for this profile (separate cookies)");
  eventFor(tree, "prof-browser-badge-codex/developer", "on_click")(null, settings.cx);
  assert.equal(settings.overlays.at(-1)?.props?.view, "profile-edit");
  assert.equal(settings.overlays.at(-1)?.props?.subTab, "general");
});

test("toggling Allow Pool browser sends live profile set and updates state and notice", async () => {
  const profile = { id: "codex/developer", harness: "codex", name: "developer", allow_browser: false };
  const f = await fixture({ view: "profile-edit", profile });
  f.view.peLoading = false;
  f.stubs.pool = async (args) => {
    f.poolCalls.push(args);
    const enabled = args.includes("--allow-browser=true");
    return { profile: { ...profile, allow_browser: enabled } };
  };

  let tree = f.view.render(f.cx);
  eventFor(tree, "pe-allow-browser", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.deepEqual([...f.poolCalls[0]], ["profile", "set", "codex/developer", "--allow-browser=true"]);
  assert.equal(f.view.peAllowBrowser, true);
  assert.equal(f.view.peProfile.allow_browser, true);
  assert.match(f.view.peNotice, /Browser enabled live for codex\/developer/);
  assert.ok(f.commands.some((c) => c.command === "usage-bar.sync"));

  tree = f.view.render(f.cx);
  assert.ok(hasText(findNode(tree, "pe-allow-browser"), "✓"));

  eventFor(tree, "pe-allow-browser", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.deepEqual([...f.poolCalls[1]], ["profile", "set", "codex/developer", "--allow-browser=false"]);
  assert.equal(f.view.peAllowBrowser, false);
  assert.equal(f.view.peProfile.allow_browser, false);
  assert.match(f.view.peNotice, /Browser disabled live for codex\/developer/);
});

test("Save General preserves --allow-browser flag for non-orchestrator profiles", async () => {
  const profile = { id: "codex/developer", harness: "codex", name: "developer", allow_browser: true };
  const f = await fixture({ view: "profile-edit", profile });
  f.view.peLoading = false;
  f.stubs.pool = async (args) => {
    f.poolCalls.push(args);
    return { profile: { ...profile, allow_browser: true } };
  };

  const tree = f.view.render(f.cx);
  eventFor(tree, "pe-save-general", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.deepEqual([...f.poolCalls[0]], [
    "profile",
    "set",
    "codex/developer",
    "--name=developer",
    "--system-prompt=",
    "--extra-ro=none",
    "--extra-rw=none",
    "--allow-browser=true",
  ]);
  assert.equal(f.view.peAllowBrowser, true);
});

test("orchestrator profile does not render Allow Pool browser checkbox or BROWSER badge", async () => {
  const profile = {
    id: "orchestrator/codex",
    harness: "codex",
    name: "orchestrator",
    orchestrator: true,
    allow_browser: true,
    path: "/profiles/orchestrator/codex",
  };
  const f = await fixture({ view: "profile-edit", profile });
  f.view.peLoading = false;
  const dialog = f.view.render(f.cx);
  assert.equal(findNode(dialog, "pe-allow-browser"), undefined);

  const settings = await fixture({ view: "settings", tab: "profiles", orchestrators: [profile] });
  const list = settings.view.render(settings.cx);
  assert.equal(findNode(list, "prof-browser-badge-orchestrator/codex"), undefined);
});

test("toggleProfileEditBrowser preserves state and clears peBusy when profile set fails", async () => {
  const profile = { id: "codex/developer", harness: "codex", name: "developer", allow_browser: false };
  const f = await fixture({ view: "profile-edit", profile });
  f.view.peLoading = false;
  f.view.peInspection = { profile };
  f.stubs.pool = async (args) => {
    f.poolCalls.push(args);
    throw new Error("boom: backend unavailable");
  };

  const tree = f.view.render(f.cx);
  eventFor(tree, "pe-allow-browser", "on_click")(null, f.cx);
  await Promise.all(f.tasks);

  assert.deepEqual([...f.poolCalls[0]], ["profile", "set", "codex/developer", "--allow-browser=true"]);
  assert.equal(f.view.peAllowBrowser, false);
  assert.equal(f.view.peProfile.allow_browser, false);
  assert.equal(f.view.peInspection.profile.allow_browser, false);
  assert.match(f.view.peError, /boom: backend unavailable/);
  assert.equal(f.view.peBusy, false);
  assert.equal(f.view.peBusyLabel, "");
});
