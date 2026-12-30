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
      if (name === "text_color") return (value) => { target.textColor = value; target.styles.add(name); return el; };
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

function findTooltip(tree, value) {
  return tree?.tooltipText === value ? tree : tree?.items?.map((child) => findTooltip(child, value)).find(Boolean);
}

function findTextColor(tree, value) {
  if (!tree || typeof tree !== "object") return null;
  if (tree.textColor === value) return tree;
  for (const child of tree.items ?? []) {
    const found = findTextColor(child, value);
    if (found) return found;
  }
  return null;
}

function collectIds(tree, prefix, out = []) {
  if (!tree || typeof tree !== "object") return out;
  if (typeof tree.key === "string" && tree.key.startsWith(prefix)) out.push(tree.key);
  for (const child of tree.items ?? []) collectIds(child, prefix, out);
  return out;
}

function eventFor(tree, id, type) {
  const cb = findNode(tree, id)?.events[type];
  assert.equal(typeof cb, "function", `${id} binds ${type}`);
  return cb;
}

async function fixture(props = {}) {
  let activeSpaces = [{ id: "local-space", active: true, machine: null, folder: "/projects/repo" }];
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
    spaces: () => activeSpaces,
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
    timer: { after() {}, every() {} },
    async sleep() {},
    notify() {},
    spawn(fn) { const task = fn(cx); tasks.push(task); return task; },
  };
  const view = new bar.namespace.default();
  view.init(props, cx);
  view.target.pool = (args) => {
    poolCalls.push(args);
    return Promise.resolve({});
  };
  return {
    view, cx, tasks, commands, overlays, poolCalls,
    setSpace(id, folder) {
      activeSpaces = [{ id, active: true, machine: null, folder }];
    },
  };
}

test("orchestratorAccounts includes allowed ZCode accounts for OpenCode and keeps native ZCode behavior", async () => {
  const f = await fixture();
  f.view.spaceIdPolicies = true;
  f.setSpace("space-z", "/projects/shared");
  f.view.accounts = [
    { id: "zcode-1", label: "ZCODE 1", harness: "zcode", allow_herdr: false },
    { id: "zcode-2", label: "ZCODE 2", harness: "zcode", allow_herdr: true },
    { id: "zcode-3", label: "ZCODE API", harness: "zcode", provider: "fixture-api", allow_herdr: true },
    { id: "zcode-4", label: "ZCODE AUTH", harness: "zcode", auth_provider: "commandcode", allow_herdr: true },
    { id: "oc-1", label: "OPENCODE 1", harness: "opencode", allow_herdr: true },
  ];
  f.view.updateLaunchModes({ "id:space-z": { allowed_accounts: ["zcode-1"] } });

  assert.deepEqual(
    [...f.view.orchestratorAccounts("opencode")].map((account) => account.id).sort(),
    ["oc-1", "zcode-1"],
    "OpenCode includes only the Space-allowed ZCode account and excludes ZCode accounts with provider/auth_provider",
  );
  assert.deepEqual(
    [...f.view.orchestratorAccounts("zcode")].map((account) => account.id),
    ["zcode-1"],
    "native ZCode launcher still follows the explicit Space allowlist",
  );

  f.view.updateLaunchModes({ "id:space-z": {} });
  assert.deepEqual(
    [...f.view.orchestratorAccounts("opencode")].map((account) => account.id).sort(),
    ["oc-1", "zcode-2"],
    "without an explicit Space list ZCode accounts follow account.allow_herdr",
  );
  assert.deepEqual(
    [...f.view.orchestratorAccounts("zcode")].map((account) => account.id),
    ["zcode-2", "zcode-3", "zcode-4"],
    "native ZCode launcher keeps its existing allow_herdr behavior without an explicit list",
  );
});

test("orchestrator launcher uses the card harness for ZCode chips and unique GPUI IDs", async () => {
  const accounts = [
    { id: "zcode-1", label: "ZCODE 1", harness: "zcode", allow_herdr: true },
    { id: "oc-1", label: "OPENCODE 1", harness: "opencode", allow_herdr: true },
  ];
  const orchestrators = [
    { id: "orchestrator/zcode", harness: "zcode", name: "orchestrator", orchestrator: true },
    { id: "orchestrator/opencode", harness: "opencode", name: "orchestrator", orchestrator: true },
  ];
  const f = await fixture({ view: "orchestrator-launcher", accounts, orchestrators });
  const tree = f.view.renderOrchestratorLauncher(f.cx);

  const chipIds = collectIds(tree, "orch-launch-acc-");
  assert.equal(new Set(chipIds).size, chipIds.length, "every orchestrator account chip has a unique GPUI element ID");
  assert.ok(chipIds.includes("orch-launch-acc-zcode-zcode-1"));
  assert.ok(chipIds.includes("orch-launch-acc-opencode-zcode-1"));
  assert.equal(findNode(tree, "orch-launch-acc-zcode-1"), undefined, "old unscoped chip ID is not rendered");

  const opencodeChip = findNode(tree, "orch-launch-acc-opencode-zcode-1");
  assert.ok(opencodeChip);
  assert.equal(opencodeChip.tooltipText, "Launch OPENCODE Orchestrator on ZCODE 1");
  eventFor(tree, "orch-launch-acc-opencode-zcode-1", "on_click")(null, f.cx);
  let launch = f.commands.at(-1);
  assert.equal(launch.command, "tab.new");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--orchestrator") + 1], "opencode");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--account") + 1], "zcode-1");

  const zcodeChip = findNode(tree, "orch-launch-acc-zcode-zcode-1");
  assert.ok(zcodeChip);
  assert.equal(zcodeChip.tooltipText, "Launch ZCODE Orchestrator on ZCODE 1");
  eventFor(tree, "orch-launch-acc-zcode-zcode-1", "on_click")(null, f.cx);
  launch = f.commands.at(-1);
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--orchestrator") + 1], "zcode");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--account") + 1], "zcode-1");
});

test("OpenCode profile setup picker includes ZCode accounts and launches them as the chosen account", async () => {
  const profile = { id: "opencode/developer", harness: "opencode", name: "developer" };
  const f = await fixture({
    view: "settings",
    tab: "profiles",
    profiles: [profile],
    accounts: [
      { id: "zcode-1", label: "ZCODE 1", harness: "zcode", allow_herdr: true },
      { id: "zcode-api", label: "ZCODE API", harness: "zcode", provider: "fixture-api", allow_herdr: true },
      { id: "zcode-auth", label: "ZCODE AUTH", harness: "zcode", auth_provider: "commandcode", allow_herdr: true },
      { id: "oc-1", label: "OPENCODE 1", harness: "opencode", allow_herdr: true },
      { id: "oc-key", label: "OPENCODE KEY", harness: "opencode", provider: "openrouter", allow_herdr: true },
    ],
  });
  let tree = f.view.render(f.cx);
  eventFor(tree, `prof-acc-pop-${profile.id}`, "on_open_change")(true, f.cx);
  tree = f.view.render(f.cx);

  assert.ok(findNode(tree, `prof-acc-opt-${profile.id}-oc-1`));
  assert.ok(findNode(tree, `prof-acc-opt-${profile.id}-zcode-1`));
  assert.equal(findNode(tree, `prof-acc-opt-${profile.id}-zcode-api`), undefined);
  assert.equal(findNode(tree, `prof-acc-opt-${profile.id}-zcode-auth`), undefined);
  assert.equal(findNode(tree, `prof-acc-opt-${profile.id}-oc-key`), undefined);

  eventFor(tree, `prof-acc-opt-${profile.id}-zcode-1`, "on_click")(null, f.cx);
  const launch = f.commands.at(-1);
  assert.equal(launch.command, "tab.new");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--profile") + 1], profile.id);
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--account") + 1], "zcode-1");
});

test("Hindsight priority badge and OpenCode model tier badges render ZCODE cleanly", async () => {
  const f = await fixture({ view: "settings", tab: "hindsight" });
  const panel = f.view.hsPanel;
  const entry = { id: "zc", provider: "zcode", model: "glm-5.3", enabled: true };
  panel.state.snapshot = {
    revision: 3,
    entries: [entry],
    providers: [{ id: "zcode", label: "ZCode", available: true, models: [{ id: "glm-5.3", name: "GLM 5.3" }] }],
  };
  const lightTheme = { background: "#ffffff", border: "#ddd" };
  const row = panel.renderRow(lightTheme, entry, 0, "", null);
  assert.ok(hasText(row, "ZCODE"));
  assert.ok(findTooltip(row, "ZCode (Z.AI GLM)"));
  assert.ok(!hasText(row, "ZEN"), "ZCode is not mislabeled as OpenCode Zen");
  assert.ok(findTextColor(row, "#0369a1"), "ZCode badge uses a darker foreground on light themes");

  const zcodeModel = { id: "glm-5.3", _fid: "glm-5.3" };
  const nativeTree = f.view.renderGlobalModelEditor({}, { id: "zcode-1", harness: "zcode" }, [zcodeModel]);
  assert.ok(hasText(nativeTree, "ZCODE"));

  const opencodeTree = f.view.renderGlobalModelEditor({}, { id: "oc-1", harness: "opencode" }, [
    { id: "zcode/glm-5.3", _fid: "zcode/glm-5.3" },
    { id: "zcode/glm-5.3-free", _fid: "zcode/glm-5.3-free", is_free: true },
  ]);
  assert.ok(hasText(opencodeTree, "ZCODE"));
  assert.ok(hasText(opencodeTree, "ZCODE FREE"));
  assert.ok(!hasText(opencodeTree, "ZEN"));

  const customTree = f.view.renderGlobalModelEditor({}, { id: "custom-1", harness: "opencode", provider: "custom-api" }, [
    { id: "zcode/glm-5.3", _fid: "zcode/glm-5.3" },
  ]);
  assert.ok(!hasText(customTree, "ZCODE"), "an explicit custom API provider keeps its own badge");
});

test("PriorityPanel hides manual model addition for the ZCode managed catalog", async () => {
  const f = await fixture({ view: "settings", tab: "hindsight" });
  const panel = f.view.hsPanel;
  panel.state.snapshot = {
    revision: 4,
    entries: [],
    providers: [
      { id: "zcode", label: "ZCode", available: true, models: [{ id: "glm-5.3", name: "GLM 5.3" }] },
      { id: "zen", label: "OpenCode Zen", available: true, models: [{ id: "opencode/zen", name: "Zen" }] },
    ],
  };
  const theme = {
    background: "#fff", selected: "#eee", border: "#ddd", foreground: "#111", muted: "#777",
    input: "#ccc", accent: "#06c", surface: "#fff", popover: "#fff", hover: "#eee", working: "#a60", blocked: "#c00",
  };
  panel.draft = { revision: 4, original: null, provider: "zcode", model: "glm-5.3", effort: "", position: "first" };
  let editor = panel.renderEditor(theme);
  eventFor(editor, "hs-field-model", "on_click")(null, f.cx);
  editor = panel.renderEditor(theme);
  assert.ok(hasText(editor, "GLM 5.3"));
  assert.equal(findNode(editor, "hs-model-add-manual"), undefined, "ZCode has no manual add-manual-model action");

  panel.draft = { revision: 4, original: null, provider: "zen", model: "", effort: "", position: "first" };
  panel.picker = "";
  editor = panel.renderEditor(theme);
  eventFor(editor, "hs-field-model", "on_click")(null, f.cx);
  editor = panel.renderEditor(theme);
  assert.ok(findNode(editor, "hs-model-add-manual"), "regular providers keep manual model addition");
});

test("usage popup offers an OpenCode orchestrator launch button for ZCode accounts", async () => {
  const account = { id: "zcode-1", label: "ZCODE 1", harness: "zcode", allow_herdr: true };
  const f = await fixture({ view: "popup", account, snapshot: { status: "ok", models: [] } });
  const tree = f.view.render(f.cx);

  const zcodeBtn = findNode(tree, "usage-popup-launch-orch");
  assert.ok(zcodeBtn);
  assert.ok(hasText(zcodeBtn, "⚡ Orchestrator"));
  assert.equal(zcodeBtn.tooltipText, "Launch sandboxed ZCODE Orchestrator using ZCODE 1 in active Space");

  const opencodeBtn = findNode(tree, "usage-popup-launch-opencode-orch");
  assert.ok(opencodeBtn, "ZCode accounts expose the secondary OpenCode orchestrator launch button");
  assert.ok(hasText(opencodeBtn, "⚡ OpenCode"));
  assert.equal(opencodeBtn.tooltipText, "Launch sandboxed OPENCODE Orchestrator using ZCODE 1 in active Space");

  eventFor(tree, "usage-popup-launch-opencode-orch", "on_click")(null, f.cx);
  let launch = f.commands.at(-1);
  assert.equal(launch.command, "tab.new");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--orchestrator") + 1], "opencode");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--account") + 1], "zcode-1");

  eventFor(tree, "usage-popup-launch-orch", "on_click")(null, f.cx);
  launch = f.commands.at(-1);
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--orchestrator") + 1], "zcode");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--account") + 1], "zcode-1");

  const apiAccount = { id: "zcode-2", label: "ZCODE API", harness: "zcode", provider: "fixture-api" };
  const apiPopup = await fixture({ view: "popup", account: apiAccount, snapshot: { status: "ok", models: [] } });
  const apiTree = apiPopup.view.render(apiPopup.cx);
  assert.ok(findNode(apiTree, "usage-popup-launch-orch"));
  assert.equal(findNode(apiTree, "usage-popup-launch-opencode-orch"), undefined,
    "ZCode accounts with provider/auth_provider do not get the OpenCode launch shortcut");
});
