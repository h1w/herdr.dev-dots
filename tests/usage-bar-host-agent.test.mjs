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
    release() { this.released = true; },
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

const openCodeDeveloper = { id: "opencode/developer", harness: "opencode", name: "developer" };

test("openProfileAsOrchestratorInTab builds exact host orchestrator args and tab titles", async () => {
  const f = await fixture();
  f.setSpace("space-host", "/projects/repo");
  f.view.accounts = [{ id: "oc-1", label: "Work OpenCode", harness: "opencode", allow_herdr: true }];

  f.view.openProfileAsOrchestratorInTab(openCodeDeveloper, "auto");
  let launch = f.commands.at(-1);
  assert.equal(launch.command, "tab.new");
  assert.equal(launch.args.name, "OPENCODE · developer");
  assert.equal(launch.args.folder, "/projects/repo");
  assert.equal(launch.args.space, "space-host");
  assert.equal(launch.args.focus, true);
  assert.deepEqual(JSON.parse(JSON.stringify(launch.args.argv)), [
    `${LOCAL_HOME}/.local/bin/herdr-pool`,
    "run",
    "--as-orchestrator",
    "--profile",
    "opencode/developer",
    "--autonomous",
    "--account",
    "auto",
    "--cwd",
    "/projects/repo",
    "--space",
    "/projects/repo",
    "--space-id",
    "space-host",
  ]);

  f.view.openProfileAsOrchestratorInTab(openCodeDeveloper, "oc-1", "Work OpenCode");
  launch = f.commands.at(-1);
  assert.equal(launch.args.name, "OPENCODE · developer (Work OpenCode)");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--account") + 1], "oc-1");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--profile") + 1], "opencode/developer");

  f.view.openProfileAsOrchestratorInTab(openCodeDeveloper, "oc-1");
  launch = f.commands.at(-1);
  assert.equal(launch.args.name, "OPENCODE · developer (Work OpenCode)",
    "an omitted account label is resolved from the loaded account");

  const before = f.commands.length;
  f.view.openProfileAsOrchestratorInTab({ id: "opencode/no-harness" });
  f.view.openProfileAsOrchestratorInTab({ harness: "opencode", name: "no-id" });
  f.view.openProfileAsOrchestratorInTab(null);
  assert.equal(f.commands.length, before, "invalid profiles do not launch");
});

test("orchestrator launcher renders regular agent profiles with host launch controls", async () => {
  const accounts = [
    { id: "zcode-1", label: "ZCODE 1", harness: "zcode", allow_herdr: true },
    { id: "oc-1", label: "OPENCODE 1", harness: "opencode", allow_herdr: true },
    {
      id: "key-sep", label: "Separate Key", harness: "opencode", provider: "google-ai-studio",
      allow_herdr: true, manual_only: true, enabled_models: ["google/m1"], catalog_models: [{ id: "google/m1" }],
    },
    {
      id: "key-pool", label: "Pool Key", harness: "opencode", provider: "openrouter",
      allow_herdr: true, enabled_models: ["openrouter/m1"], catalog_models: [{ id: "openrouter/m1" }],
    },
  ];
  const profiles = [
    { id: "opencode/zeta", harness: "opencode", name: "zeta", sandbox_proxy: "direct" },
    openCodeDeveloper,
    { id: "codex/reviewer", harness: "codex", name: "reviewer" },
  ];
  const orchestrators = [{ id: "orchestrator/opencode", harness: "opencode", name: "orchestrator", orchestrator: true }];
  const f = await fixture({
    view: "orchestrator-launcher",
    accounts,
    orchestrators,
    profiles,
    snapshots: { "oc-1": { status: "ok", email: "dev@example.com", limits: { primary: { weekly: { remaining_percent: 80 } } } } },
  });

  let tree = f.view.renderOrchestratorLauncher(f.cx);
  assert.ok(findNode(tree, "orch-launcher-profiles-title"));
  assert.ok(hasText(tree, "Agent Profiles (Host mode · own prompt, MCP & skills)"));
  assert.ok(findNode(tree, "orch-card-opencode"), "existing System Orchestrators stay rendered");

  const cardIds = collectIds(tree, "orch-card-prof-");
  assert.deepEqual(cardIds, [
    "orch-card-prof-codex/reviewer",
    "orch-card-prof-opencode/developer",
    "orch-card-prof-opencode/zeta",
  ], "profiles are sorted deterministically by harness then profile name");

  const developerCard = findNode(tree, "orch-card-prof-opencode/developer");
  assert.ok(hasText(developerCard, "OPENCODE · developer"));
  assert.ok(hasText(developerCard, "4 accs"));
  assert.ok(hasText(developerCard, "Same as account"));
  assert.ok(hasText(findNode(tree, "orch-card-prof-opencode/zeta"), "Direct"),
    "profile proxy label is shown on the card");

  const chipIds = collectIds(tree, "orch-launch-prof-acc-");
  assert.equal(new Set(chipIds).size, chipIds.length, "host profile account chips use unique GPUI IDs");
  const developerChips = collectIds(developerCard, "orch-launch-prof-acc-");
  assert.deepEqual(developerChips, [
    "orch-launch-prof-acc-opencode/developer-oc-1",
    "orch-launch-prof-acc-opencode/developer-key-pool",
    "orch-launch-prof-acc-opencode/developer-key-sep",
    "orch-launch-prof-acc-opencode/developer-zcode-1",
  ]);
  assert.equal(findNode(tree, "orch-launch-acc-opencode-zcode-1").tooltipText,
    "Launch OPENCODE Orchestrator on ZCODE 1", "system card chip IDs and tooltips are unchanged");

  const zcodeChip = findNode(tree, "orch-launch-prof-acc-opencode/developer-zcode-1");
  assert.ok(zcodeChip, "OpenCode host profiles include allowed ZCode accounts");
  assert.equal(zcodeChip.tooltipText, "Launch OPENCODE · developer (Host) on ZCODE 1");
  const separateChip = findNode(tree, "orch-launch-prof-acc-opencode/developer-key-sep");
  assert.ok(separateChip);
  assert.ok(hasText(separateChip, "Separate"), "Separate API keys are rendered and labeled");

  eventFor(tree, "orch-launch-prof-acc-opencode/developer-zcode-1", "on_click")(null, f.cx);
  let launch = f.commands.at(-1);
  assert.equal(launch.command, "tab.new");
  assert.equal(launch.args.name, "OPENCODE · developer (ZCODE 1)");
  assert.deepEqual(JSON.parse(JSON.stringify(launch.args.argv.slice(1, 10))), [
    "run", "--as-orchestrator", "--profile", "opencode/developer", "--autonomous", "--account", "zcode-1",
    "--cwd", "/projects/repo",
  ]);

  eventFor(tree, "orch-launch-prof-auto-opencode/developer", "on_click")(null, f.cx);
  launch = f.commands.at(-1);
  assert.equal(launch.args.name, "OPENCODE · developer");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--account") + 1], "auto");

  eventFor(tree, "orch-launch-prof-edit-opencode/developer", "on_click")(null, f.cx);
  const editOverlay = f.overlays.at(-1);
  assert.equal(editOverlay.props.view, "profile-edit");
  assert.equal(editOverlay.props.profile.id, "opencode/developer");
  assert.equal(editOverlay.props.subTab, "general");

  f.view.orchAccountSearch.set_value("zcode");
  tree = f.view.renderOrchestratorLauncher(f.cx);
  assert.ok(findNode(tree, "orch-launch-prof-acc-opencode/developer-zcode-1"));
  assert.equal(findNode(tree, "orch-launch-prof-acc-opencode/developer-oc-1"), undefined);
  assert.equal(findNode(tree, "orch-launch-prof-acc-opencode/developer-key-sep"), undefined);
  assert.ok(hasText(findNode(tree, "orch-card-prof-opencode/developer"), "1/4 accs"));

  f.view.orchAccountSearch.set_value("does-not-match");
  tree = f.view.renderOrchestratorLauncher(f.cx);
  assert.ok(hasText(findNode(tree, "orch-card-prof-opencode/developer"), "No matching accounts."));
});

test("orchestrator launcher disables host Launch Auto when only Separate keys exist", async () => {
  const separate = {
    id: "key-sep", label: "Separate Key", harness: "opencode", provider: "google-ai-studio",
    allow_herdr: true, manual_only: true, enabled_models: ["google/m1"], catalog_models: [{ id: "google/m1" }],
  };
  const f = await fixture({
    view: "orchestrator-launcher",
    accounts: [separate],
    orchestrators: [{ id: "orchestrator/opencode", harness: "opencode", name: "orchestrator", orchestrator: true }],
    profiles: [openCodeDeveloper],
  });
  const tree = f.view.renderOrchestratorLauncher(f.cx);
  const auto = findNode(tree, "orch-launch-prof-auto-opencode/developer");
  assert.ok(auto);
  assert.equal(auto.events.on_click, undefined);
  assert.equal(auto.tooltipText, "Only Separate keys are enabled. Choose one below.");
  assert.ok(hasText(findNode(tree, "orch-launch-prof-acc-opencode/developer-key-sep"), "Separate"));
});

test("profiles tab adds a compact Host split button and account picker without breaking Open tab setup", async () => {
  const accounts = [
    { id: "zcode-1", label: "ZCODE 1", harness: "zcode", allow_herdr: true },
    { id: "oc-1", label: "OpenCode 1", harness: "opencode", allow_herdr: true },
    {
      id: "key-sep", label: "Separate Key", harness: "opencode", provider: "google-ai-studio",
      allow_herdr: true, manual_only: true, enabled_models: ["google/m1"], catalog_models: [{ id: "google/m1" }],
    },
    {
      id: "key-pool", label: "Pool Key", harness: "opencode", provider: "openrouter",
      allow_herdr: true, enabled_models: ["openrouter/m1"], catalog_models: [{ id: "openrouter/m1" }],
    },
  ];
  const orchestrator = { id: "orchestrator/opencode", harness: "opencode", name: "orchestrator", orchestrator: true };
  const f = await fixture({
    view: "settings",
    tab: "profiles",
    profiles: [orchestrator, openCodeDeveloper],
    orchestrators: [orchestrator],
    accounts,
  });

  let tree = f.view.render(f.cx);
  const hostBtn = findNode(tree, `prof-host-${openCodeDeveloper.id}`);
  assert.ok(hostBtn);
  assert.ok(hasText(hostBtn, "⚡ Host"));
  assert.equal(findNode(tree, `prof-host-${orchestrator.id}`), undefined,
    "system orchestrators do not get a duplicate Host button");
  assert.ok(findNode(tree, `prof-open-${openCodeDeveloper.id}`), "existing Open tab button remains");
  assert.ok(findNode(tree, `prof-acc-pop-${openCodeDeveloper.id}`), "existing setup tab account popover remains");
  assert.ok(findNode(tree, `prof-host-arrow-${openCodeDeveloper.id}`));

  eventFor(tree, `prof-host-${openCodeDeveloper.id}`, "on_click")(null, f.cx);
  let launch = f.commands.at(-1);
  assert.equal(launch.command, "tab.new");
  assert.deepEqual(JSON.parse(JSON.stringify(launch.args.argv.slice(1, 10))), [
    "run", "--as-orchestrator", "--profile", "opencode/developer", "--autonomous", "--account", "auto",
    "--cwd", "/projects/repo",
  ]);

  eventFor(tree, `prof-open-${openCodeDeveloper.id}`, "on_click")(null, f.cx);
  launch = f.commands.at(-1);
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--edit-profile")], "--edit-profile");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--profile") + 1], "opencode/developer");
  assert.equal(launch.args.argv.includes("--as-orchestrator"), false);

  eventFor(f.view.render(f.cx), `prof-acc-pop-${openCodeDeveloper.id}`, "on_open_change")(true, f.cx);
  tree = f.view.render(f.cx);
  assert.ok(findNode(tree, `prof-acc-opt-${openCodeDeveloper.id}-oc-1`));
  assert.equal(findNode(tree, `prof-acc-opt-${openCodeDeveloper.id}-key-sep`), undefined,
    "setup tab account picker still excludes API-key accounts");
  eventFor(tree, `prof-acc-opt-${openCodeDeveloper.id}-oc-1`, "on_click")(null, f.cx);
  launch = f.commands.at(-1);
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--edit-profile")], "--edit-profile");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--account") + 1], "oc-1");

  tree = f.view.render(f.cx);
  eventFor(tree, `prof-host-pop-${openCodeDeveloper.id}`, "on_open_change")(true, f.cx);
  tree = f.view.render(f.cx);
  assert.ok(findNode(tree, `prof-host-search-${openCodeDeveloper.id}`));
  assert.ok(findNode(tree, `prof-host-auto-${openCodeDeveloper.id}`));
  assert.ok(findNode(tree, `prof-host-opt-${openCodeDeveloper.id}-zcode-1`));
  assert.ok(findNode(tree, `prof-host-opt-${openCodeDeveloper.id}-oc-1`));
  assert.ok(hasText(findNode(tree, `prof-host-opt-${openCodeDeveloper.id}-key-sep`), "Separate"));
  assert.ok(findNode(tree, `prof-host-opt-${openCodeDeveloper.id}-key-pool`));

  f.view.profileHostSearch.set_value("zcode");
  tree = f.view.render(f.cx);
  assert.ok(findNode(tree, `prof-host-opt-${openCodeDeveloper.id}-zcode-1`));
  assert.equal(findNode(tree, `prof-host-opt-${openCodeDeveloper.id}-oc-1`), undefined);
  assert.ok(findNode(tree, `prof-host-search-clear-${openCodeDeveloper.id}`));

  eventFor(tree, `prof-host-opt-${openCodeDeveloper.id}-zcode-1`, "on_click")(null, f.cx);
  launch = f.commands.at(-1);
  assert.equal(launch.args.name, "OPENCODE · developer (ZCODE 1)");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--as-orchestrator")], "--as-orchestrator");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--account") + 1], "zcode-1");
  assert.equal(f.view.profileHostPickerId, null);
  assert.equal(f.view.profileHostSearch.value(), "");
});

test("profiles tab Host button opens the picker for Separate-only keys and disables when no accounts exist", async () => {
  const separate = {
    id: "key-sep", label: "Separate Key", harness: "opencode", provider: "google-ai-studio",
    allow_herdr: true, manual_only: true, enabled_models: ["google/m1"], catalog_models: [{ id: "google/m1" }],
  };
  const onlySeparate = await fixture({
    view: "settings", tab: "profiles", profiles: [openCodeDeveloper], accounts: [separate],
  });
  let tree = onlySeparate.view.render(onlySeparate.cx);
  const btn = findNode(tree, `prof-host-${openCodeDeveloper.id}`);
  assert.equal(btn.tooltipText, "Only Separate keys are enabled. Choose one from the list.");
  const before = onlySeparate.commands.length;
  eventFor(tree, `prof-host-${openCodeDeveloper.id}`, "on_click")(null, onlySeparate.cx);
  assert.equal(onlySeparate.commands.length, before, "Separate-only keys open the picker instead of launching Auto");
  assert.equal(onlySeparate.view.profileHostPickerId, openCodeDeveloper.id);
  tree = onlySeparate.view.render(onlySeparate.cx);
  assert.equal(findNode(tree, `prof-host-auto-${openCodeDeveloper.id}`), undefined);
  assert.ok(hasText(findNode(tree, `prof-host-opt-${openCodeDeveloper.id}-key-sep`), "Separate"));
  eventFor(tree, `prof-host-opt-${openCodeDeveloper.id}-key-sep`, "on_click")(null, onlySeparate.cx);
  assert.equal(onlySeparate.commands.at(-1).args.argv[onlySeparate.commands.at(-1).args.argv.indexOf("--account") + 1], "key-sep");

  const noAccounts = await fixture({
    view: "settings",
    tab: "profiles",
    profiles: [{ id: "codex/developer", harness: "codex", name: "developer" }],
    accounts: [],
  });
  tree = noAccounts.view.render(noAccounts.cx);
  const disabled = findNode(tree, "prof-host-codex/developer");
  assert.ok(disabled);
  assert.equal(disabled.events.on_click, undefined);
  assert.equal(disabled.tooltipText, "No CODEX accounts added yet — add one in Settings → Accounts.");
});
