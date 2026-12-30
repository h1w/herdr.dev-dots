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

function findTooltip(tree, value) {
  return tree?.tooltipText === value ? tree : tree?.items?.map((child) => findTooltip(child, value)).find(Boolean);
}

function hasText(tree, value) {
  return tree === value || (tree?.items?.some((child) => hasText(child, value)) ?? false);
}

function containsText(tree, value) {
  return typeof tree === "string" ? tree.includes(value) :
    (typeof tree?.tooltipText === "string" && tree.tooltipText.includes(value)) ||
    (tree?.items?.some((child) => containsText(child, value)) ?? false);
}

function eventFor(tree, id, type) {
  const cb = findNode(tree, id)?.events[type];
  assert.equal(typeof cb, "function", `${id} binds ${type}`);
  return cb;
}

function expandAPIKeyCard(view, cx, provider, scope = "shared") {
  const card = view.renderAPIKeyCard({}, (id) => element(id), provider, scope);
  eventFor(card, `api-key-card-toggle-${provider}-${scope}`, "on_click")(null, cx);
  return view.renderAPIKeyCard({}, (id) => element(id), provider, scope);
}

function expandSpaceAPIProvider(view, cx, provider) {
  const tree = view.render(cx);
  eventFor(tree, `sp-api-provider-toggle-${provider}`, "on_click")(null, cx);
  return view.render(cx);
}

async function fixture(props = {}) {
  let active = [{ id: "local-space", active: true, machine: null, folder: "/projects/repo" }];
  let livePanes = [];
  let windowVisible = true;
  const calls = [];
  const refs = new Map();
  const tasks = [];
  const overlays = [];
  const closedOverlays = [];
  const commands = [];
  const notifications = [];
  const writes = [];
  const built = [];
  const build = (id) => {
    const node = element(id);
    built.push(node);
    return node;
  };
  const input = (state) => Object.assign(build(), { inputState: state });
  const inputState = (options = {}) => ({ placeholder: options.placeholder, text: "", handlers: {},
    on(name, callback) { this.handlers[name] = callback; },
    set_value(value) { this.text = value; }, value() { return this.text; }, set_masked(value) { this.masked = value; }, focus() { this.focused = true; } });
  const stubs = {
    status: (on) => ok(topology(on ? "VPS" : "Laptop")),
    remoteRequest: (url) => ({ code: 0, stderr: "", stdout: `${JSON.stringify(quota("VPS"))}\n200` }),
    stage: () => ({ code: 0, stderr: "", stdout: "/root/.local/share/herdr-pool-install/source.123abc/scripts/install-pool-headless.sh\n" }),
    pickFolder: async () => null,
  };
  const api = {
    appHome: () => `${LOCAL_HOME}/.config/herdr-app`,
    checking: () => true,
    closeOverlay: (id) => closedOverlays.push(id),
    exec: async (command, args, options) => {
      const on = options?.on ?? null;
      calls.push({ command, args, on });
      if (command === "mktemp") return { code: 0, stdout: "/tmp/private-key-dir\n", stderr: "" };
      if (command === "rm" || command === "rmdir") return { code: 0, stdout: "", stderr: "" };
      if (command === "xdg-open") return { code: 0, stdout: "", stderr: "" };
      if (command === "curl") return stubs.remoteRequest(args.at(-1), on);
      if (command === "bash") {
        if (args[2] === "sync-api-key" && stubs.transferAPIKey) return stubs.transferAPIKey(args);
        return stubs.stage(args.at(-1));
      }
      if (command === "sh") assert.equal(args[2], "herdr-pool");
      else assert.equal(command, `${LOCAL_HOME}/.local/bin/herdr-pool`);
      return stubs.status(on, command === "sh" ? args.slice(3) : args);
    },
    home: () => LOCAL_HOME,
    nextCommand() {},
    notify: (message) => notifications.push(message),
    openOverlay: (overlay) => overlays.push(overlay),
    panes: () => livePanes,
    pickFiles() {},
    pickFolder: async (options) => { calls.push({ pickFolder: options }); return stubs.pickFolder(options); },
    props: () => props,
    run: (command, args) => commands.push({ command, args }),
    setShared: (key, value) => refs.set(key, value),
    settings() {},
    shared: (key) => refs.get(key),
    machines: () => [{ name: "vps" }, { name: "office" }],
    spaces: () => active,
    theme: () => ({}),
    window: () => ({ visible: windowVisible }),
    writeTextFile: (path, content, mode) => { writes.push({ path, content, mode }); },
  };
  const fetch = async (url, options) => {
    calls.push({ fetch: url });
    if (stubs.fetch) return stubs.fetch(url, options);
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
    "gpui-kit": shim({ View: class {}, div: build }),
    "gpui-base": shim({
      h_flex: build, v_flex: build,
      Input: { new: input }, Textarea: { new: input }, Popover: { new: build },
      Button: { new: build }, Checkbox: { new: build },
      InputState: { new: inputState }, TextareaState: { new: inputState },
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
  return {
    view, cx, built, calls, refs, stubs, tasks, overlays, closedOverlays, commands, notifications, writes, machineMod: machine.namespace,
    target: (on) => machine.namespace.createPoolMachine(on, { ...api, fetch }),
    select(on) {
      active = [{ id: on ? `${on}/space` : "local-space", active: true, machine: on, folder: "/projects/repo" }];
    },
    setPaneCwd(cwd) {
      active[0].tabs = [{ id: "working-tab" }];
      livePanes = [{ tab: "working-tab", cwd }];
    },
    setSpace(id, folder, machine = null) {
      active = [{ id, active: true, machine, folder }];
    },
    setPanes(tabs, panes) {
      active[0].tabs = tabs;
      livePanes = panes;
    },
    setVisible(value) {
      windowVisible = value;
    },
  };
}

const commandCodeAccount = {
  id: "commandcode-1", harness: "opencode", auth_provider: "commandcode", label: "Command Code 1",
  base_url: STREAMER, allow_herdr: true, active: true,
};
const commandCodeHarnesses = [{
  id: "opencode", label: "OpenCode", input_kind: "api_key",
  account_providers: [{ id: "commandcode", label: "Command Code", input_kind: "api_key" }],
}];

test("Command Code is advertised for OAuth accounts and imports, never a separate harness", async () => {
  const { view, cx } = await fixture({ view: "settings", tab: "accounts", harnesses: commandCodeHarnesses });
  let choice;
  view.addAccount = (_cx, value) => { choice = value; };
  view.addHarnessMenu = "account";
  eventFor(view.render(cx), "add-account-commandcode", "on_click")(null, cx);
  assert.equal(choice, "commandcode");
  view.addHarnessMenu = "profile";
  assert.ok(!findNode(view.renderAddHarnessMenu({}, "profile", () => {}), "add-profile-commandcode"));
  view.harnesses = [{ id: "opencode", label: "OpenCode" }];
  view.addHarnessMenu = "account";
  assert.ok(!findNode(view.render(cx), "add-account-commandcode"), "old Pool");

  const imp = await fixture({ view: "import", harnesses: commandCodeHarnesses });
  eventFor(imp.view.render(imp.cx), "import-harness-commandcode", "on_click")(null, imp.cx);
  assert.equal(imp.view.importHarness, "commandcode");
  assert.equal(imp.view.keyInput.masked, true);
  imp.view.keyInput.set_value("cc-fake-key");
  imp.stubs.status = () => ok({ added: commandCodeAccount });
  imp.view.submitImport(imp.cx);
  await Promise.all(imp.tasks);
  assert.equal(imp.view.importError, "");
  const args = imp.calls.find(c => c.args?.[0] === "import").args;
  assert.deepEqual([...args], ["import", "commandcode", "--file", "/tmp/private-key-dir/auth", "--delete-source"]);
  assert.ok(!JSON.stringify(imp.calls).includes("cc-fake-key"));
});

test("Command Code sign-in verifies the slot before accepting a masked API key", async () => {
  const { view, cx, tasks, stubs, notifications } = await fixture({ view: "auth", account: commandCodeAccount });
  assert.equal(view.input.masked, true);
  const ready = { input_kind: "api_key", account_id: commandCodeAccount.id, auth_provider: "commandcode" };
  const response = data => ({ ok: true, json: async () => data });
  for (const bad of [{ auth_provider: undefined }, { account_id: "commandcode-2" }, { input_kind: "code" }]) {
    stubs.fetch = () => response({ ...ready, ...bad });
    view.startAuth(cx);
    await Promise.all(tasks);
    assert.equal(view.authPhase, "error");
  }
  const requests = [];
  stubs.fetch = (url, options) => {
    requests.push([url, JSON.parse(options.body)]);
    return response(url.endsWith("/start") ? ready : { status: "ok" });
  };
  view.startAuth(cx);
  await Promise.all(tasks);
  assert.equal(view.authPhase, "awaiting_input");
  view.input.set_value("fixture-only");
  view.submitAuth(cx);
  await Promise.all(tasks);
  assert.equal(view.authPhase, "done");
  assert.equal(requests[1][0], STREAMER + "/auth/submit");
  assert.equal(requests[1][1].account_id, "commandcode-1");
  assert.equal(requests[1][1].value, "fixture-only");
  assert.ok(!JSON.stringify(notifications).includes("fixture-only"));
});

test("Command Code models retain their vendor namespace, case, and exact efforts in the editor", async () => {
  const { view, cx } = await fixture({ view: "settings", tab: "accounts", accounts: [commandCodeAccount] });
  const id = "commandcode/vendor/GLM-Test:free";
  const models = [{ id, _fid: id, group: "Command Code", reasoning_levels: ["off", "low", "max"] }];
  const tree = view.renderGlobalModelEditor({}, commandCodeAccount, models);
  assert.ok(hasText(tree, "COMMAND CODE"));
  assert.ok(!hasText(tree, "ZEN"));
  assert.ok(!findNode(tree, "settings-eff-commandcode-1-0-medium"));
  let clicked;
  view.toggleAccountEffortGlobal = (_cx, a, mid, level) => { clicked = [a.id, mid, level]; };
  eventFor(tree, "settings-eff-commandcode-1-0-off", "on_click")(null, { ...cx, stop_propagation() {} });
  assert.deepEqual(clicked, [commandCodeAccount.id, id, "off"]);
  view.snapshots[commandCodeAccount.id] = { status: "ok", provider: "commandcode", plan_type: "individual-goat", remaining_credits: 4.5, models };
  assert.ok(containsText(view.render(cx), "GOAT · $4.50 credits"));

  view.snapshots[commandCodeAccount.id] = {
    status: "ok",
    provider: "commandcode",
    email: "dev@example.com",
    plan_type: "individual-goat",
    remaining_credits: 34.99,
    limits: {
      primary: {
        five_hour: { id: "cc_5h", window: "5h", remaining_percent: 100 },
        weekly: { id: "cc_weekly", window: "weekly", remaining_percent: 100 },
        monthly: { id: "cc_monthly", window: "monthly", remaining_percent: 50, reset_time: "2027-01-18T02:24:40Z" },
      },
    },
    models,
  };
  assert.ok(containsText(view.render(cx), "5h 100% · W 100% · M 50% · GOAT · $34.99 credits"));
  const barAccount = { ...commandCodeAccount, show_usage: true };
  const barView = await fixture({ view: "bar" });
  barView.view.accounts = [barAccount];
  barView.view.snapshots[barAccount.id] = view.snapshots[commandCodeAccount.id];
  const pill = findNode(barView.view.render(barView.cx), "usage-pill-commandcode-1");
  assert.ok(containsText(pill, "5h") && containsText(pill, "W") && containsText(pill, "M") && containsText(pill, "50%"));
  const orchView = await fixture({ view: "orchestrator", accounts: [barAccount] });
  orchView.view.accounts = [barAccount];
  orchView.view.snapshots[barAccount.id] = view.snapshots[commandCodeAccount.id];
  assert.ok(containsText(orchView.view.renderOrchestratorLauncher(orchView.cx), "5h 100% · W 100% · M 50%"));

  const priority = view.hsPanel;
  priority.state.snapshot = { revision: 1, entries: [], providers: [{ id: "commandcode", label: "Command Code", available: true,
    models: [{ id: "reflection/beam-contributor:free", reasoning_levels: ["off", "xhigh", "max"] }] }] };
  priority.draft = { revision: 1, original: null, provider: "commandcode", model: "reflection/beam-contributor:free", effort: "xhigh", position: "first" };
  const theme = { background: "#fff", selected: "#eee", border: "#ddd", foreground: "#111", muted: "#777", input: "#ccc", accent: "#06c", surface: "#fff", popover: "#fff", hover: "#eee", working: "#a60", blocked: "#c00" };
  let editor = priority.renderEditor(theme);
  eventFor(editor, "hs-field-model", "on_click")(null, cx);
  editor = priority.renderEditor(theme);
  assert.ok(!findNode(editor, "hs-model-add-manual"), "manual model addition is hidden for Command Code while model picker is open");
  assert.ok(hasText(editor, "reflection/beam-contributor:free"));
  assert.ok(hasText(editor, "Xhigh"));
});

test("Hindsight provider picker opens as a controlled popup and selection closes without clearing the current provider draft", async () => {
  const { view, cx } = await fixture({ view: "settings", tab: "hindsight", ...topology("Laptop") });
  const panel = view.hsPanel;
  panel.state.snapshot = { revision: 3, entries: [], providers: [
    { id: "commandcode", label: "Command Code", available: true, models: [{ id: "reflection/beam-contributor:free" }] },
    { id: "openrouter", label: "OpenRouter", available: false, models: [{ id: "openrouter/new-model" }] },
  ] };
  panel.draft = { revision: 3, original: null, provider: "commandcode", model: "reflection/beam-contributor:free", effort: "max", position: "first" };
  const theme = { background: "#fff", selected: "#eee", border: "#ddd", foreground: "#111", muted: "#777", input: "#ccc", accent: "#06c", surface: "#fff", popover: "#fff", hover: "#eee", working: "#a60", blocked: "#c00" };
  let editor = panel.renderEditor(theme);
  eventFor(editor, "hs-provider-menu", "on_open_change")(true, cx);
  editor = panel.renderEditor(theme);
  assert.ok(findNode(editor, "hs-provider-options"));
  assert.ok(findNode(editor, "hs-provider-commandcode"));
  assert.ok(findNode(editor, "hs-provider-openrouter"));
  assert.ok(!findNode(editor, "hs-choice-provider-commandcode"), "provider options are not also rendered inline");
  panel.picker = "model";
  eventFor(editor, "hs-provider-menu", "on_open_change")(false, cx);
  assert.equal(panel.picker, "model", "closing the provider popup preserves a different active picker");
  panel.picker = "";
  panel.addingModel = true;
  eventFor(editor, "hs-provider-menu", "on_open_change")(true, cx);
  assert.equal(panel.picker, "", "provider popup cannot open while a model is being added");
  panel.addingModel = false;
  eventFor(editor, "hs-provider-menu", "on_open_change")(true, cx);
  editor = panel.renderEditor(theme);
  eventFor(editor, "hs-provider-commandcode", "on_click")(null, cx);
  assert.equal(panel.picker, "");
  assert.equal(panel.draft.model, "reflection/beam-contributor:free");
  assert.equal(panel.draft.effort, "max");
  editor = panel.renderEditor(theme);
  assert.ok(!findNode(editor, "hs-provider-options"), "choosing a provider closes the popup");

  eventFor(editor, "hs-field-model", "on_click")(null, cx);
  editor = panel.renderEditor(theme);
  assert.ok(!findNode(editor, "hs-model-add-manual"), "Command Code has no manual add action in its open model picker");
  eventFor(editor, "hs-provider-menu", "on_open_change")(true, cx);
  editor = panel.renderEditor(theme);
  eventFor(editor, "hs-provider-openrouter", "on_click")(null, cx);
  assert.equal(panel.draft.model, "");
  assert.equal(panel.draft.effort, "");
  editor = panel.renderEditor(theme);
  eventFor(editor, "hs-field-model", "on_click")(null, cx);
  editor = panel.renderEditor(theme);
  assert.ok(findNode(editor, "hs-model-add-manual"), "normal providers retain manual model addition in the open model picker");
});

test("Hindsight priority rows keep a visible provider badge for disabled and colliding model IDs", async () => {
  const { view } = await fixture({ view: "settings", ...topology("Laptop") });
  const panel = view.hsPanel;
  const entries = [
    { id: "go", provider: "go", model: "openrouter/google/foo", enabled: false },
    { id: "zen", provider: "zen", model: "google/foo", enabled: true },
    { id: "google", provider: "google-ai-studio", model: "openrouter/foo", enabled: true },
    { id: "openrouter", provider: "openrouter", model: "google/foo", enabled: true },
    { id: "custom", provider: "custom-provider", model: "custom/model", enabled: true },
    { id: "missing", provider: "catalog-missing-id", model: "vendor/model", enabled: true },
    { id: "cc", provider: "commandcode", model: "reflection/beam-contributor:free", enabled: true },
  ];
  const longProviderName = "A Very Long Custom Provider Name For Catalog";
  panel.state.snapshot = {
    providers: [
      { id: "go", label: "OpenCode Go", available: true, models: [{ id: entries[0].model, name: "A model name long enough to truncate in the row" }] },
      { id: "zen", label: "OpenCode Zen", available: true, models: [{ id: entries[1].model }] },
      { id: "google-ai-studio", label: "Google AI Studio", available: true, models: [{ id: entries[2].model }] },
      { id: "openrouter", label: "OpenRouter", available: true, models: [{ id: entries[3].model }] },
      { id: "custom-provider", label: longProviderName, available: false, models: [{ id: entries[4].model }] },
    ],
    entries,
  };
  const theme = { background: "#ffffff" };
  const rows = entries.map((entry, index) => panel.renderRow(theme, entry, index,
    index === 0 ? "First priority" : "", { status: "cooldown", cooldown_sec: 12, last_error: "Temporary provider error" }));
  const labels = ["GO", "ZEN", "GOOGLE", "OR", longProviderName.toUpperCase(), "CATALOG-MISSING-ID", "COMMAND CODE"];
  const titles = ["OpenCode Go", "OpenCode Zen", "Google AI Studio", "OpenRouter", "A Very Long Custom Provider Name For Catalog (custom-provider)", "catalog-missing-id", "Command Code"];

  rows.forEach((row, index) => {
    assert.ok(hasText(row, labels[index]), `row ${entries[index].id} shows its provider badge`);
    assert.ok(findTooltip(row, titles[index]), `row ${entries[index].id} exposes the full provider name`);
    assert.equal(findTooltip(row, entries[index].model)?.tooltipText, entries[index].model,
      `row ${entries[index].id} preserves the model ID tooltip`);
    assert.equal(findNode(row, `hs-priority-row-${entries[index].id}`).height, 42);
  });
  assert.equal(findNode(rows[0], "hs-enable-go").disabled, true, "disabled rows still render badges");
  assert.ok(hasText(rows[0], "First priority · Cooldown 12s"));
  assert.ok(findTooltip(rows[0], "First priority · Cooldown 12s · Temporary provider error"));
  assert.ok(hasText(rows[4], longProviderName.toUpperCase()), "long custom labels remain available to the bounded badge renderer");
  assert.ok(!hasText(rows[1], "GOOGLE"), "Zen does not inherit Google from its model ID");
  assert.ok(!hasText(rows[1], "OR"), "Zen does not inherit OpenRouter from its model ID");
});

test("Settings constructs only the selected tab and keeps the proxy input state", async () => {
  const { view, cx, built } = await fixture({ view: "settings", ...topology("Laptop") });
  view.refreshAPIKeyConfigs = () => {};
  const proxyInput = view.proxyInput;
  proxyInput.set_value("socks5://proxy.test:1080");

  const render = () => { built.length = 0; return view.render(cx); };
  const has = (id) => built.some((node) => node.key === id);
  let tree = render();
  assert.ok(findNode(tree, "settings-accounts-list"));
  assert.ok(!built.some((node) => node.inputState === proxyInput));

  eventFor(tree, "settings-tab-proxies", "on_click")(null, cx);
  tree = render();
  assert.ok(!has("settings-accounts-list"));
  assert.ok(built.some((node) => node.inputState === proxyInput));

  eventFor(tree, "settings-tab-profiles", "on_click")(null, cx);
  tree = render();
  assert.ok(!has("settings-accounts-list"));
  assert.ok(!built.some((node) => node.inputState === proxyInput));

  eventFor(tree, "settings-tab-proxies", "on_click")(null, cx);
  render();
  assert.ok(built.some((node) => node.inputState === proxyInput));
  assert.equal(view.proxyInput.value(), "socks5://proxy.test:1080");
});

test("closed Settings proxy pickers do not construct account-by-proxy option rows", async () => {
  const accounts = Array.from({ length: 6 }, (_, i) => ({ id: `acc-${i}`, harness: "codex", active: true }));
  const proxies = Array.from({ length: 8 }, (_, i) => ({ id: `px-${i}`, status: "ok", host: "proxy.test", port: 1080 + i }));
  const { view, cx, built } = await fixture({ view: "settings", accounts, proxies });
  const rowsBuilt = () => built.filter((node) => /^proxy-opt-account-acc-\d+-px-\d+$/.test(node.key)).length;
  const render = () => { built.length = 0; return view.render(cx); };
  let tree = render();
  assert.equal(rowsBuilt(), 0);

  eventFor(tree, "proxy-popover-account-acc-0", "on_open_change")(true, cx);
  tree = render();
  assert.equal(rowsBuilt(), proxies.length);
  let selected;
  view.assignAccountProxy = (_cx, acc, value) => { selected = [acc.id, value]; };
  eventFor(tree, "proxy-opt-account-acc-0-px-1", "on_click")(null, cx);
  assert.deepEqual(selected, ["acc-0", "px-1"]);
  eventFor(tree, "proxy-popover-account-acc-0", "on_open_change")(false, cx);
  render();
  assert.equal(rowsBuilt(), 0);
});

test("Space policy reads, writes, resets and model notes stay scoped to the Space ID", async () => {
  const f = await fixture({ view: "space-policy", space: { id: "space-42", name: "Project", folder: "/work/project" } });
  const calls = [];
  f.view.target.pool = async (args) => {
    calls.push(args);
    return { workspace: { space_key: "/work/project", space_id: "space-42" }, policy: {}, defaults: {} };
  };
  f.view.loadSpacePolicy(f.cx);
  await f.tasks.at(-1);
  assert.deepEqual(JSON.parse(JSON.stringify(calls[0])), ["space", "get", "/work/project", "--space-id=space-42"]);

  f.view.saveSpacePolicy(f.cx, ["--network-mode=offline"]);
  await f.tasks.at(-1);
  assert.deepEqual(JSON.parse(JSON.stringify(calls[1])), ["space", "set", "/work/project", "--space-id=space-42", "--label=Project", "--network-mode=offline"]);

  f.view.resetSpacePolicy(f.cx);
  await f.tasks.at(-1);
  assert.deepEqual(JSON.parse(JSON.stringify(calls[2])), ["space", "reset", "/work/project", "--space-id=space-42"]);

  f.view.editingModelNoteTarget = { harness: "codex", fid: "model-x" };
  f.view.modelNoteInput.set_value("Prefer code review");
  f.view.saveSpaceModelNote(f.cx);
  await f.tasks.at(-1);
  assert.deepEqual(JSON.parse(JSON.stringify(calls[3])), ["space", "model-note", "/work/project", "codex", "model-x", "--space-id=space-42", "--note=Prefer code review"]);
});

test("Space folder editor saves, clears and adopts only within the confirmed Space ID", async () => {
  const f = await fixture({ view: "space-policy", space: { id: "space-42", name: "Project", folder: "/work/project" } });
  const calls = [];
  f.view.workspace = { space_key: "/work/project", space_id: "space-42" };
  f.view.policy = { legacy_policy_available: true };
  f.view.target.pool = async (args) => {
    calls.push(args);
    return { workspace: { space_key: args.find((arg) => arg.startsWith("--folder="))?.slice(9) || "/work/project", space_id: "space-42" }, policy: {} };
  };

  f.view.startEditSpaceFolder(f.cx);
  f.view.spFolderInput.set_value("/work/alternate");
  f.view.saveSpaceFolder(f.cx);
  await f.tasks.at(-1);
  assert.deepEqual(JSON.parse(JSON.stringify(calls[0])), ["space", "set", "/work/project", "--space-id=space-42", "--folder=/work/alternate"]);

  f.view.saveSpaceFolder(f.cx, { clear: true });
  await f.tasks.at(-1);
  assert.deepEqual(JSON.parse(JSON.stringify(calls[1])), ["space", "set", "/work/project", "--space-id=space-42", "--folder="]);

  f.view.saveSpaceFolder(f.cx, { adopt: true });
  await f.tasks.at(-1);
  assert.deepEqual(JSON.parse(JSON.stringify(calls[2])), ["space", "set", "/work/project", "--space-id=space-42", "--adopt-folder-policy"]);
});

test("Space policy refuses an old Pool response without a matching Space ID", async () => {
  const f = await fixture({ view: "space-policy", space: { id: "space-42", name: "Project", folder: "/work/project" } });
  f.view.target.pool = async () => ({ workspace: { space_key: "/work/project" }, policy: {} });
  f.view.loadSpacePolicy(f.cx);
  await f.tasks.at(-1);
  assert.match(f.view.spError, /does not support Space ID policies/);
  assert.equal(f.view.workspace, null);
  f.view.saveSpacePolicy(f.cx, ["--network-mode=offline"]);
  assert.equal(f.tasks.length, 1, "no unscoped write is started");
});

test("Space policy saves refresh legacy-folder adoption availability", async () => {
  const f = await fixture({ view: "space-policy", space: { id: "space-42", name: "Project", folder: "/work/project" } });
  f.view.workspace = { space_key: "/work/project", space_id: "space-42" };
  f.view.legacyPolicyAvailable = true;
  f.view.target.pool = async () => ({ policy: {}, legacy_policy_available: false,
    workspace: { space_key: "/work/project", space_id: "space-42" } });
  f.view.resetSpacePolicy(f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.legacyPolicyAvailable, false);
  assert.equal(f.view.workspace.space_id, "space-42");

  f.view.target.pool = async () => ({ policy: { legacy_policy_available: true },
    workspace: { space_key: "/work/project", space_id: "space-42" } });
  f.view.saveSpacePolicy(f.cx, ["--network-mode=offline"]);
  await f.tasks.at(-1);
  assert.equal(f.view.legacyPolicyAvailable, true);
});

test("launcher key modes follow Space ID when two Spaces share the same folder", async () => {
  const key = { id: "key-1", provider: "google-ai-studio", harness: "opencode", allow_herdr: true, enabled_models: ["m"] };
  const f = await fixture();
  f.view.spaceIdPolicies = true;
  f.view.accounts = [key];
  f.view.updateLaunchModes({
    "id:space-a": { effective_api_key_modes: { "key-1": "off" } },
    "id:space-b": { effective_api_key_modes: { "key-1": "separate" } },
    "/projects/shared": { effective_api_key_modes: { "key-1": "pool" } },
  });
  f.setSpace("space-a", "/projects/shared");
  assert.deepEqual([...f.view.orchestratorAccounts("opencode")], []);
  f.setSpace("space-b", "/projects/shared");
  assert.equal(f.view.orchestratorAccounts("opencode")[0].manual_only, true);
});

test("the ZCode launcher follows an explicit Space allowlist without changing other native accounts", async () => {
  const f = await fixture();
  f.view.spaceIdPolicies = true;
  f.setSpace("space-z", "/projects/shared");
  f.view.accounts = [
    { id: "zcode-1", harness: "zcode", allow_herdr: false },
    { id: "zcode-2", harness: "zcode", allow_herdr: true },
    { id: "agy-1", harness: "agy", allow_herdr: false },
  ];
  f.view.updateLaunchModes({ "id:space-z": { allowed_accounts: ["zcode-1"] } });
  assert.deepEqual([...f.view.orchestratorAccounts("zcode")].map((account) => account.id), ["zcode-1"]);
  assert.deepEqual([...f.view.orchestratorAccounts("agy")].map((account) => account.id), ["agy-1"],
    "other native launchers keep their existing behavior");

  f.view.updateLaunchModes({ "id:space-z": {} });
  assert.deepEqual([...f.view.orchestratorAccounts("zcode")].map((account) => account.id), ["zcode-2"],
    "without an explicit Space list ZCode follows account.allow_herdr");
});

test("Separate Google keys allow a pinned orchestrator and do not enable Auto", async () => {
  const key = { id: "gai-2", label: "Reserved", provider: "google-ai-studio", harness: "opencode",
    allow_herdr: true, manual_only: true, enabled_models: ["google/example"], catalog_models: [{ id: "google/example" }] };
  const off = { ...key, id: "gai-3", allow_herdr: false, manual_only: false };
  const profile = { id: "orchestrator/opencode", harness: "opencode", name: "orchestrator", orchestrator: true };
  const accounts = [key, off];
  const f = await fixture({ view: "orchestrator-launcher" });
  f.stubs.status = () => ok({ accounts, containers: [] });
  f.view.reloadOrchestratorLauncher(f.cx);
  await f.tasks.at(-1);
  let tree = f.view.renderOrchestratorLauncher(f.cx);
  assert.equal(findNode(tree, "orch-launch-auto-opencode").events.on_click, undefined);
  assert.equal(findNode(tree, "orch-launch-acc-opencode-gai-3"), undefined);
  assert.ok(hasText(findNode(tree, "orch-launch-acc-opencode-gai-2"), "Separate"));
  eventFor(tree, "orch-launch-acc-opencode-gai-2", "on_click")(null, f.cx);
  const args = f.commands.at(-1).args.argv;
  assert.equal(args[args.indexOf("--account") + 1], key.id);
  f.view.accounts = [...accounts, { ...key, id: "gai-1", manual_only: false }];
  eventFor(f.view.renderOrchestratorLauncher(f.cx), "orch-launch-auto-opencode", "on_click");

  const settings = await fixture({ view: "settings", tab: "profiles", accounts, orchestrators: [profile] });
  eventFor(settings.view.render(settings.cx), "prof-open-" + profile.id, "on_click")(null, settings.cx);
  tree = settings.view.render(settings.cx);
  assert.equal(findNode(tree, "prof-acc-auto-" + profile.id), undefined);
  assert.ok(hasText(findNode(tree, "prof-acc-opt-" + profile.id + "-gai-2"), "Separate"));
  assert.equal(findNode(tree, "prof-acc-opt-" + profile.id + "-gai-3"), undefined);
});

test("controlled menus rebuild options on open and keep their original selection actions", async () => {
  const account = { id: "codex-1", label: "Codex", harness: "codex", active: true };
  const profile = { id: "codex/dev", name: "dev", harness: "codex" };
  const proxy = { id: "px", status: "ok", host: "proxy.test", port: 1080 };
  const settings = await fixture({ view: "settings", tab: "profiles", accounts: [account], profiles: [profile], proxies: [proxy] });
  const space = await fixture({ view: "space-policy" });
  Object.assign(space.view, { spLoading: false, profiles: [profile], proxies: [proxy] });
  let selected;
  settings.view.startAddProfile = (_cx, harness) => { selected = [harness]; };
  settings.view.openProfileInTab = (pr, accountID) => { selected = [pr.id, accountID]; };
  settings.view.editAPIKey = (_cx, _provider, _scope, key, _verb, arg) => { selected = [key.id, arg]; };
  space.view.saveSpacePolicy = (_cx, args) => { selected = [...args]; };

  for (const [f, render, menu, row, expected] of [
    [settings, () => settings.view.render(settings.cx), "add-profile-menu", "add-profile-codex", [account.harness]],
    [settings, () => settings.view.render(settings.cx), "prof-acc-pop-codex/dev", "prof-acc-opt-codex/dev-codex-1", [profile.id, account.id]],
    [settings, () => settings.view.renderAPIKeyRow({}, "openrouter", "shared", { id: "key" }), "api-key-px-pop-openrouter-shared-key", "api-key-px-opt-openrouter-shared-key-px", ["key", "--proxy=px"]],
    [space, () => space.view.render(space.cx), "sp-prof-px-pop-codex/dev", "sppx-codex/dev-px", ["--profile-proxy=codex/dev=px"]],
  ]) {
    f.built.length = 0;
    let tree = render();
    assert.ok(!f.built.some((node) => node.key === row), `${row} was constructed while closed`);
    eventFor(tree, menu, "on_open_change")(true, f.cx);
    tree = render();
    eventFor(tree, row, "on_click")(null, f.cx);
    assert.deepEqual(selected, expected);
    eventFor(tree, menu, "on_open_change")(false, f.cx);
    assert.ok(!findNode(render(), row));
  }
});

test("Profile Editor skips loading and inactive tab layouts while retaining its draft", async () => {
  const { view, cx, built } = await fixture({ view: "profile-edit" });
  view.peInspection = { mcp_servers: [{ name: "server" }], skills: [{ name: "skill" }] };
  const nameInput = view.peNameInput;
  nameInput.set_value("unsaved-name");
  const mcpInput = view.peMcpJsonInput;
  mcpInput.set_value('{"command":"unsaved"}');
  view.peEditingMcpName = "__new__";
  const render = () => { built.length = 0; return view.render(cx); };
  const bodies = () => built.filter((node) => ["pe-general-scroll", "pe-mcp-list", "pe-skills-list"].includes(node.key)).map((node) => node.key);

  render();
  assert.deepEqual(bodies(), []);
  view.peLoading = false;
  let tree = render();
  assert.deepEqual(bodies(), ["pe-general-scroll"]);
  assert.ok(!built.some((node) => node.inputState === mcpInput));
  eventFor(tree, "pe-tab-mcp", "on_click")(null, cx);
  tree = render();
  assert.deepEqual(bodies(), ["pe-mcp-list"]);
  assert.ok(findNode(tree, "pe-mcp-row-server"));
  assert.ok(built.some((node) => node.inputState === mcpInput));
  assert.equal(view.peMcpJsonInput.value(), '{"command":"unsaved"}');
  eventFor(tree, "pe-tab-skills", "on_click")(null, cx);
  tree = render();
  assert.deepEqual(bodies(), ["pe-skills-list"]);
  assert.ok(findNode(tree, "pe-skill-row-skill"));
  eventFor(tree, "pe-tab-general", "on_click")(null, cx);
  render();
  assert.ok(built.some((node) => node.inputState === nameInput));
  assert.equal(view.peNameInput.value(), "unsaved-name");
});

test("Hindsight constructs router account stats only while shown", async () => {
  const { view, cx, built } = await fixture({ view: "settings", tab: "hindsight" });
  view.hsPriority.runtime.data = { status: "ok", accounts: [{ id: "router-account" }] };
  const render = () => { built.length = 0; return view.render(cx); };
  const builtStats = () => built.some((node) => node.key === "hs-acc-router-account");
  let tree = render();
  assert.equal(builtStats(), false);
  eventFor(tree, "hs-stats-btn", "on_click")(null, cx);
  tree = render();
  assert.ok(findNode(tree, "hs-acc-router-account"));
  eventFor(tree, "hs-stats-btn", "on_click")(null, cx);
  render();
  assert.equal(builtStats(), false);
});

test("Hindsight Add model registers raw IDs for the selected Go and Zen providers without saving the draft", async () => {
  const f = await fixture({ view: "settings", tab: "hindsight" });
  const state = f.view.hsPriority;
  const panel = f.view.hsPanel;
  const providers = ["go", "zen"].map((id) => ({
    id, label: id, available: true, models: [],
  }));
  state.snapshot = { revision: 17, entries: [], providers };
  const refreshes = [];
  const readiness = { env_configured: true };
  state.readiness = readiness;
  state.readModels = async () => {
    refreshes.push(panel.draft.provider);
    return { ...state.snapshot, providers: state.snapshot.providers.map((provider) => ({
      ...provider,
      models: provider.id === panel.draft.provider ? [{ id: `${provider.id}/manual` }] : provider.models,
    })) };
  };
  const writes = [];
  state.save = async (...args) => { writes.push(args); return true; };
  f.stubs.status = (_on, args) => {
    if (args[0] === "api-keys" && args[2] === "add-model") return ok({});
    return ok({});
  };

  for (const provider of providers) {
    panel.beginEditor(null, f.cx);
    if (provider.id === "zen") {
      let editor = panel.renderEditor({});
      eventFor(editor, "hs-provider-menu", "on_open_change")(true, f.cx);
      editor = panel.renderEditor({});
      eventFor(editor, "hs-provider-zen", "on_click")(null, f.cx);
    }
    const editor = panel.renderEditor({});
    eventFor(editor, "hs-field-model", "on_click")(null, f.cx);
    panel.manualModelInput?.set_value(`  ${provider.id}/manual  `);
    const tree = panel.renderEditor({});
    assert.ok(findNode(tree, "hs-model-manual-id"));
    eventFor(tree, "hs-model-add-manual", "on_click")(null, f.cx);
    await f.tasks.at(-1);
    assert.ok(f.calls.some((call) => call.args?.join(" ") ===
      `api-keys ${provider.id} add-model --id=${provider.id}/manual`));
    assert.equal(panel.draft.provider, provider.id);
    assert.equal(panel.draft.model, `${provider.id}/manual`);
    assert.equal(panel.draft.revision, 17);
    assert.equal(refreshes.at(-1), provider.id);
    assert.equal(state.readiness, readiness);
  }
  assert.deepEqual(writes, [], "adding a catalog model must not save the priority draft");
});

test("Limits builds filter options only for the open account without changing model counts", async () => {
  let tierReads = 0;
  const group = { toString() { tierReads++; return "OpenRouter"; } };
  const account = { id: "oc", harness: "opencode", active: true, disabled_models: ["openrouter/paid"], catalog_models: [
    { id: "openrouter/free", group, is_free: true }, { id: "openrouter/paid", group },
  ] };
  const { view, cx, built } = await fixture({ view: "limits", accounts: [account] });
  const render = () => { built.length = 0; tierReads = 0; return view.render(cx); };
  const toggle = "limits-acc-models-btn-oc";
  let tree = render();
  assert.ok(findNode(tree, toggle).items.includes("Models 1/2"));
  assert.equal(tierReads, 0);

  eventFor(tree, toggle, "on_click")(null, cx);
  tree = render();
  assert.ok(tierReads > 0);
  assert.ok(findNode(tree, "limits-acc-mod-oc-1"));
  eventFor(tree, "limits-mod-filter-oc-or_free", "on_click")(null, cx);
  tree = render();
  assert.ok(findNode(tree, "limits-acc-mod-oc-0"));
  assert.ok(!findNode(tree, "limits-acc-mod-oc-1"));

  eventFor(tree, toggle, "on_click")(null, cx);
  tree = render();
  assert.ok(findNode(tree, toggle).items.includes("Models 1/2"));
  assert.equal(tierReads, 0);
});

test("OAuth account search covers all pages by name and ID and resets on switching accounts", async () => {
  const { view, cx } = await fixture({ view: "settings", tab: "accounts" });
  const account = commandCodeAccount;
  const models = Array.from({ length: 114 }, (_, i) => {
    const id = i === 113 ? "commandcode/zai-org/GLM-5.4" : "commandcode/model-" + i;
    return { id, _fid: id, name: i === 113 ? "Zeta Reasoner" : "Example", is_free: i === 3 };
  });
  const render = () => view.renderGlobalModelEditor({}, account, models);
  const search = (value) => {
    view.settingsModelSearch.set_value(value);
    view.settingsModelSearch.handlers.change(null, cx);
    return render();
  };
  const input = findNode(render(), "settings-model-search-commandcode-1");
  assert.equal(input.inputState, view.settingsModelSearch);
  assert.equal(findNode(render(), "settings-model-add-commandcode"), undefined);
  view.catalogPageIndex = 2;
  let tree = search("  GLM-5.4  ");
  assert.equal(view.catalogPageIndex, 0);
  assert.ok(hasText(tree, "1 of 114"));
  const match = "settings-acc-mod-commandcode-1-commandcode/zai-org/GLM-5.4-0";
  assert.ok(findNode(tree, match));
  assert.ok(findNode(search("reasoner ZETA"), match));
  eventFor(tree, "settings-mod-filter-commandcode-1-free", "on_click")(null, cx);
  assert.ok(containsText(render(), "No matching models"));
  eventFor(render(), "settings-model-clear-commandcode-1", "on_click")(null, cx);
  assert.equal(view.settingsModelSearch.value(), "");
  assert.equal(view.settingsModelsFilter, "free");
  assert.ok(findNode(render(), "settings-acc-mod-commandcode-1-commandcode/model-3-0"));
  search("glm");
  const z = { id: "zcode-1", harness: "zcode", label: "ZCode" };
  eventFor(view.renderModelsToggle({}, z, { models, enabled: 0 }), "settings-acc-models-zcode-1", "on_click")(null, cx);
  assert.equal(view.settingsModelSearch.value(), "");
  assert.equal(view.settingsModelsFilter, "all");
  assert.ok(findNode(view.renderGlobalModelEditor({}, z, models), "settings-model-search-zcode-1"));
});

test("the 475-model Accounts catalog builds one page, but search and bulk actions still use the full list", async () => {
  const { view, cx, built } = await fixture({ view: "settings" });
  const account = { id: "or-1", label: "Fixture", harness: "opencode", provider: "openrouter" };
  const models = Array.from({ length: 475 }, (_, i) => ({ id: `provider/model-${i}`, _fid: `provider/model-${i}` }));
  let search = "";
  view.settingsModelSearch = { value: () => search };
  const render = () => {
    built.length = 0;
    return view.renderGlobalModelEditor({}, account, models);
  };
  const rows = () => built.filter((el) => el.key?.startsWith("settings-acc-mod-or-1-provider/"));
  let tree = render();
  assert.equal(rows().length, 32);
  assert.ok(findNode(tree, "settings-acc-mod-or-1-provider/model-0-0"));
  assert.equal(findNode(tree, "settings-mod-or-1-page-prev").events.on_click, undefined);
  eventFor(tree, "settings-mod-or-1-page-next", "on_click")(null, cx);
  tree = render();
  assert.equal(rows().length, 32);
  assert.ok(findNode(tree, "settings-acc-mod-or-1-provider/model-32-32"));
  assert.equal(findNode(tree, "settings-acc-mod-or-1-provider/model-0-0"), undefined);

  let bulk;
  view.setAccountAllModelsGlobal = (_cx, acc, enabled, ids) => { bulk = [acc.id, enabled, ids.length]; };
  eventFor(tree, "settings-acc-mod-allon-or-1", "on_click")(null, cx);
  assert.deepEqual(bulk, ["or-1", true, 475]);

  search = "model-474";
  tree = render();
  assert.equal(rows().length, 1, "search can find a model outside the previous page");
  assert.ok(findNode(tree, "settings-acc-mod-or-1-provider/model-474-0"));
  assert.equal(findNode(tree, "settings-mod-or-1-page-next"), undefined);
});

test("the popup catalog pages across groups with stable row identities", async () => {
  const account = { id: "oc", label: "Fixture", harness: "opencode", active: true };
  const snapshot = { status: "ok", models: Array.from({ length: 45 }, (_, i) => ({
    id: `provider/model-${i}`, group: i < 16 ? "First" : "Second",
  })) };
  const { view, cx, built } = await fixture({ view: "popup", account, snapshot });
  view.popupTab = "models";
  const render = () => { built.length = 0; return view.render(cx); };
  const rows = () => built.filter((el) => el.key?.startsWith("popup-model-row-"));
  let tree = render();
  assert.equal(rows().length, 32);
  assert.ok(findNode(tree, "popup-model-group-0"));
  assert.ok(findNode(tree, "popup-model-group-1"));

  eventFor(tree, "popup-models-page-next", "on_click")(null, cx);
  tree = render();
  assert.equal(rows().length, 13);
  assert.ok(findNode(tree, "popup-model-row-32-provider/model-32"));
  assert.equal(findNode(tree, "popup-model-group-0"), undefined);
  assert.ok(findNode(tree, "popup-model-group-1"));
  assert.equal(findNode(tree, "popup-models-page-next").events.on_click, undefined);
});

test("redrawing Accounts never reads raw catalogs for its API-key rows", async () => {
  let readingAllowed = true;
  let reads = 0;
  const catalog = Array.from({ length: 475 }, (_, i) => ({
    get id() {
      assert.equal(readingAllowed, true, "raw catalog IDs may be read on data updates, not in render");
      reads++;
      return `openrouter/provider/model-${i}`;
    },
  }));
  const account = { id: "or-1", label: "Fixture", harness: "opencode", provider: "openrouter",
    enabled_models: ["openrouter/provider/model-3"], catalog_models: catalog };
  const { view, cx } = await fixture({ view: "settings", accounts: [account] });
  view.apiKeyConfigs.openrouter = { keys: [{ id: account.id, label: account.label, key_masked: "mock", enabled: true }] };
  expandAPIKeyCard(view, cx, "openrouter");
  assert.ok(reads >= catalog.length, "catalog prepared during init");
  readingAllowed = false;
  const render = () => view.renderSettingsDialog(cx);
  const badge = "settings-acc-models-or-1";
  for (let i = 0; i < 4; i++) {
    assert.ok(findNode(render(), badge).items.includes("Models 1/475"));
  }

  // A checkbox update reuses the normalized catalog, but refreshes the count.
  view.accounts = [{ ...account, enabled_models: ["openrouter/provider/model-3", "openrouter/provider/model-4"] }];
  assert.ok(findNode(render(), badge).items.includes("Models 2/475"));
  eventFor(render(), badge, "on_click")(null, cx);
  assert.ok(findNode(render(), "settings-acc-mod-or-1-openrouter/provider/model-0-0"));

  // A refresh replaces the catalog, including duplicates and hidden decision models.
  view.accounts = [{ ...account, catalog_models: [
    { id: "openrouter/provider/model-3" }, { id: "OpenRouter/provider/MODEL-3" }, { id: "jev-hidden" },
  ] }];
  assert.ok(findNode(render(), badge).items.includes("Models 1/1"));
});

test("an older status without catalog_models uses the newly loaded snapshot", async () => {
  const account = { id: "or-1", label: "Fixture", harness: "opencode", provider: "openrouter",
    enabled_models: ["openrouter/provider/two"] };
  const { view, cx } = await fixture({ view: "settings", accounts: [account] });
  const key = { id: account.id, label: account.label, key_masked: "mock", enabled: true };
  const modelsButton = () => findNode(view.renderAPIKeyRow({}, "openrouter", "shared", key), "settings-acc-models-or-1");
  assert.ok(modelsButton().items.includes("Models"));
  view.snapshots = { "or-1": { models: [{ id: "openrouter/provider/one" }, { id: "openrouter/provider/two" }] } };
  assert.ok(modelsButton().items.includes("Models 1/2"));
  view.snapshots = {};
  assert.ok(modelsButton().items.includes("Models"));
});

test("settings error text leaves the account list scrollable and retains the full error", async () => {
  const settings = { view: "settings", ...topology("Laptop") };
  const error = "container unreachable";
  settings.snapshots = { "codex-1": { status: "offline", error } };
  const { view, cx } = await fixture(settings);
  const tree = view.renderSettingsDialog(cx);
  const list = findNode(tree, "settings-accounts-list");
  const detail = findNode(list, "settings-err-text-codex-1");
  assert.ok(list.styles.has("overflow_y_scroll"));
  assert.deepEqual(detail.items, [error]);
  assert.equal(detail.styles.has("overflow_y_scroll"), false);
  assert.equal(detail.events.on_scroll_wheel, undefined);
  let copied;
  view.copyErrorText = (_cx, id, text) => { copied = [id, text]; };
  eventFor(tree, "settings-err-copy-codex-1", "on_click")(null, cx);
  assert.deepEqual(copied, ["codex-1", error]);

  const modelList = view.nestedScrollBox("models", 220, element());
  let stopped = false;
  modelList.events.on_scroll_wheel(null, { stop_propagation() { stopped = true; } });
  assert.equal(stopped, true);
});

test("repair shows partially recovered accounts without hiding the command error", async () => {
  const { view, cx, calls, tasks, stubs, notifications, commands } =
    await fixture({ view: "settings", machine: "vps" });
  stubs.status = (_on, args) => args[0] === "reconcile"
    ? { code: 1, stderr: "usage-streamer-2 still unreachable" }
    : ok(topology("VPS"));
  view.reconcileContainers(cx);
  await tasks.at(-1);
  assert.equal(view.settingsError, "vps: usage-streamer-2 still unreachable");
  assert.equal(view.snapshots["codex-1"].status, "ok");
  assert.deepEqual(notifications, []);
  assert.deepEqual(calls.map((call) => call.args.at(-1)), ["reconcile", "status", `${STREAMER}/usage`]);
  assert.equal(commands.at(-1).command, "usage-bar.sync");
});

test("repair does not show success when an older CLI leaves the container offline", async () => {
  const { view, cx, stubs, tasks, notifications } = await fixture({ view: "settings", machine: "vps" });
  stubs.remoteRequest = () => ({ code: 7 });
  view.reconcileContainers(cx);
  await tasks.at(-1);
  assert.equal(view.settingsError, "Still unreachable: usage-streamer-1");
  assert.deepEqual(notifications, []);
});

test("startup repair failure does not hide healthy accounts", async () => {
  const f = await fixture();
  f.stubs.status = (_on, args) => args[0] === "reconcile"
    ? { code: 1, stderr: "usage-streamer-2 still unreachable" }
    : ok(topology("Laptop"));
  await f.view.doRefreshAll(f.cx, false, true, true);
  assert.equal(f.view.poolError, "usage-streamer-2 still unreachable");
  assert.equal(f.view.loadedPool, true);
  assert.equal(f.view.snapshots["codex-1"].status, "ok");
});

test("unchanged settings polls are coalesced and do not redraw or republish Space badges", async () => {
  const f = await fixture({ view: "settings", machine: "vps" });
  let redraws = 0;
  const publications = [];
  f.cx.notify = () => { redraws++; };
  const set = f.refs.set.bind(f.refs);
  f.refs.set = (key, value) => { publications.push(Object.keys(value)); return set(key, value); };
  const poll = async () => {
    f.view.reloadSettings(f.cx);
    await f.tasks.at(-1);
  };
  await poll();
  assert.equal(redraws, 1);
  assert.deepEqual(publications, [["/projects/repo"]]);

  let resolveStatus;
  f.stubs.status = () => new Promise((resolve) => { resolveStatus = resolve; });
  const pending = poll();
  const calls = f.calls.length;
  f.view.reloadSettings(f.cx);
  assert.equal(f.calls.length, calls, "a slow request is not duplicated by another tick");
  resolveStatus(ok(topology("VPS")));
  await pending;
  assert.equal(redraws, 1);
  assert.equal(publications.length, 1);

  f.stubs.status = () => {
    const changed = topology("VPS");
    changed.spaces = {};
    return ok(changed);
  };
  f.stubs.remoteRequest = () => ({ code: 0, stdout: `${JSON.stringify(quota("Updated quota"))}\n200` });
  await poll();
  assert.deepEqual(publications, [["/projects/repo"], []]);
  assert.equal(redraws, 2);
  assert.equal(f.view.snapshots["codex-1"].models[0].id, "Updated quota-model");
});

test("a settings poll does not put back accounts changed while it was waiting", async () => {
  const f = await fixture({ view: "settings", ...topology("Laptop") });
  let resolveStatus;
  f.stubs.status = () => new Promise((resolve) => { resolveStatus = resolve; });
  f.view.reloadSettings(f.cx);
  f.view.accounts = [];
  resolveStatus(ok(topology("Laptop")));
  await f.tasks.at(-1);
  assert.equal(f.view.accounts.length, 0);
  assert.equal(f.view.settingsReloading, false);
});

test("settings poll quotas without rereading topology and skip quotas on the proxy tab", async () => {
  const f = await fixture({ view: "settings", machine: "vps" });
  f.view.reloadSettings(f.cx);
  await f.tasks.at(-1);
  for (let i = 0; i < 3; i++) {
    f.view.reloadSettings(f.cx, false, { background: true });
    await f.tasks.at(-1);
  }
  assert.equal(f.calls.filter((call) => call.args.at(-1) === "status").length, 1);
  assert.equal(f.calls.filter((call) => call.args.at(-1) === STREAMER + "/usage").length, 4);

  f.view.settingsTab = "proxies";
  const calls = f.calls.length;
  f.view.reloadSettings(f.cx, false, { background: true });
  assert.equal(f.calls.length, calls);
  f.view.settingsTopologyReadAt -= 31000;
  f.view.reloadSettings(f.cx, false, { background: true });
  await f.tasks.at(-1);
  assert.deepEqual(f.calls.slice(calls).map((call) => call.args.at(-1)), ["status"]);
});

test("routine footer and limits refreshes do not animate or redraw unchanged data", async () => {
  const f = await fixture();
  let redraws = 0;
  f.cx.notify = () => { redraws++; };
  await f.view.doRefreshAll(f.cx, false, true);
  redraws = 0;
  await f.view.doRefreshAll(f.cx, false, true);
  assert.equal(redraws, 0);
  await f.view.doRefreshAll(f.cx, true, true);
  assert.equal(redraws, 2, "manual refresh still shows and clears activity");

  const limits = await fixture({ view: "limits" });
  limits.cx.notify = () => { redraws++; };
  limits.view.reloadLimits(limits.cx, false);
  await limits.tasks.at(-1);
  redraws = 0;
  limits.view.reloadLimits(limits.cx, false);
  await limits.tasks.at(-1);
  assert.equal(redraws, 0);
});

test("a manual popup refresh is queued behind a quiet background read", async () => {
  const account = { ...topology("Laptop").accounts[0], usage_url: STREAMER + "/usage?account=codex-1" };
  const snapshot = { status: "ok", account_id: account.id, account_name: account.label, harness: "codex" };
  const f = await fixture({ view: "popup", account, snapshot });
  let redraws = 0;
  let done;
  f.cx.notify = () => { redraws++; };
  const requests = [];
  f.view.target.request = (url) => {
    requests.push(url);
    if (requests.length === 1) return new Promise((resolve) => { done = resolve; });
    return Promise.resolve({ ok: true, json: async () => snapshot });
  };
  f.view.refreshPopup(f.cx, false);
  f.view.refreshPopup(f.cx, true);
  assert.equal(redraws, 0);
  assert.equal(requests.length, 1);
  done({ ok: true, json: async () => snapshot });
  await f.tasks[0];
  await f.tasks[1];
  assert.deepEqual(requests, [account.usage_url, account.usage_url + "&refresh=1"]);
  assert.equal(redraws, 2, "only the queued manual refresh shows activity");
});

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
  assert.equal(argv[argv.indexOf("--space") + 1], "/tmp/linked-worktree");

  f.select(null);
  f.view.followSelectedMachine(f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.accounts[0].label, "Laptop");
});

test("launchers follow the selected pane and keep orchestrator Space routing separate", async () => {
  for (const machine of [null, "vps"]) {
    const f = await fixture();
    f.select(machine);
    if (f.view.followSelectedMachine(f.cx)) await f.tasks.at(-1);
    const tabs = [{ id: "previous" }, { id: "current", active: true }];
    const panes = [
      { tab: "other-space", cwd: "/different-space", focused: true },
      { tab: "previous", cwd: "/first-terminal" },
      { tab: "current", cwd: "/first-split" },
      { tab: "current", focused: true, cwd: "/selected-project" },
    ];
    for (const [count, want] of [[4, "/selected-project"], [3, "/first-split"], [2, "/first-terminal"]]) {
      f.setPanes(tabs, panes.slice(0, count));
      f.view.openOrchestratorInTab("codex");
      const { argv, folder } = f.commands.at(-1).args;
      assert.equal(folder, want);
      assert.equal(argv[argv.indexOf("--cwd") + 1], want);
      assert.equal(argv[argv.indexOf("--space") + 1], "/first-terminal");
      assert.equal(argv[argv.indexOf("--space-id") + 1], machine ? "vps/space" : "local-space");
      f.view.openProfileInTab({ id: "codex/example", harness: "codex", name: "example" });
      const editor = f.commands.at(-1).args;
      assert.equal(editor.folder, want);
      assert.ok(editor.argv.includes("--edit-profile"));
      assert.equal(editor.argv[editor.argv.indexOf("--cwd") + 1], want);
    }
  }
});

test("an ID-scoped Space resolves its live project over an inherited creation folder", async () => {
  const f = await fixture();
  f.view.spaceIdPolicies = true;
  f.setSpace("live-space", "/inherited/other-project");
  f.setPanes([{ id: "first" }, { id: "second", active: true }], [
    { tab: "other-space", cwd: "/other/space", focused: true },
    { tab: "first", cwd: "/live/project" },
    { tab: "second", cwd: "/live/split" },
    { tab: "second", focused: true, cwd: "/live/focused" },
  ]);
  const launch = () => {
    f.view.openOrchestratorInTab("codex");
    const { argv, folder } = f.commands.at(-1).args;
    return { argv, folder, cwd: argv[argv.indexOf("--cwd") + 1], space: argv[argv.indexOf("--space") + 1] };
  };

  let got = launch();
  assert.equal(got.cwd, "/live/focused");
  assert.equal(got.space, "/live/project");
  assert.equal(got.folder, "/live/focused");
  assert.equal(got.argv[got.argv.indexOf("--space-id") + 1], "live-space");

  // A cd in the first terminal is picked up even while the other tab has focus.
  f.setPanes([{ id: "first" }, { id: "second", active: true }], [
    { tab: "first", cwd: null },
    { tab: "first", cwd: "/live/moved" },
    { tab: "second", focused: true, cwd: "/live/focused" },
  ]);
  assert.equal(launch().space, "/live/moved");
  assert.equal(f.view.workerHistoryContext().folder, "/live/moved");

  // A saved folder override controls both launch paths.
  f.view.updateLaunchModes({ "id:live-space": { folder: "/saved/project" } });
  got = launch();
  assert.equal(got.cwd, "/saved/project");
  assert.equal(got.space, "/saved/project");

  // Clearing it returns to the first terminal's current directory.
  f.view.updateLaunchModes({ "id:live-space": {} });
  got = launch();
  assert.equal(got.space, "/live/moved");
  assert.equal(got.cwd, "/live/focused");

  // With no live terminal the native folder remains the fallback.
  f.setPanes([], []);
  got = launch();
  assert.equal(got.space, "/inherited/other-project");
  assert.equal(got.cwd, "/inherited/other-project");
});

test("saved Space folder overrides fresh orchestrator args and worker history scans", async () => {
  const launcher = await fixture();
  launcher.view.spaceIdPolicies = true;
  launcher.view.updateLaunchModes({ "id:local-space": {
    folder: "/saved/project", allowed_accounts: ["zcode-1"],
    effective_enabled_models: { "key-1": ["private/model"] }, effective_model_notes: { codex: { model: "private note" } },
  } });
  assert.deepEqual(JSON.parse(JSON.stringify(launcher.view.spaceStatus)), {
    "id:local-space": { folder: "/saved/project", allowed_accounts: ["zcode-1"] },
  }, "launcher props keep only folder and native account launch decisions");
  launcher.setPaneCwd("/tmp/live-pane");
  launcher.view.openOrchestratorInTab("codex");
  const launch = launcher.commands.at(-1).args;
  assert.equal(launch.folder, "/saved/project");
  assert.equal(launch.argv[launch.argv.indexOf("--cwd") + 1], "/saved/project");
  assert.equal(launch.argv[launch.argv.indexOf("--space") + 1], "/saved/project");

  launcher.view.openOrchestratorLauncher();
  const history = await fixture(launcher.overlays.at(-1).props);
  assert.equal(history.view.spaceIdPolicies, true);
  assert.equal(history.view.spaceStatus["id:local-space"].folder, "/saved/project");
  const requests = [];
  history.view.target.pool = async (args) => {
    requests.push(Array.from(args));
    return args.includes("--session-id") ? { task: "saved task" } : {
      sessions: [{ run_id: "old-run", harness: "codex", profile: "codex/developer", title: "Older run",
        model: "test-model", effort: "high", jev_selected: true,
        started_at: "2026-12-17T10:00:00Z", active: false, can_resume: true }],
      total: 1, profiles: ["codex/developer"], unassigned_total: 1,
    };
  };
  history.view.workerHistoryUnassigned = true;
  let tree = history.view.render(history.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, history.cx);
  await history.tasks.at(-1);
  assert.equal(requests[0][2], "/saved/project", "legacy scan uses the effective Space folder");
  assert.ok(requests[0].includes("--unassigned"));
  tree = history.view.render(history.cx);
  assert.ok(containsText(tree, "test-model · high · JEV"));
  eventFor(tree, "worker-history-details-old-run", "on_click")(null, history.cx);
  await history.tasks.at(-1);
  assert.equal(requests[1][2], "/saved/project", "details keep the history folder context");
  assert.ok(requests[1].includes("--unassigned"));
  tree = history.view.render(history.cx);
  eventFor(tree, "worker-history-resume-old-run", "on_click")(null, history.cx);
  const resume = history.commands.at(-1).args;
  assert.equal(resume.folder, "/saved/project");
  assert.equal(resume.argv[resume.argv.indexOf("--space") + 1], "/saved/project");
});

test("remote Space folder status refresh is machine-local and legacy backends keep path filtering", async () => {
  const f = await fixture();
  f.view.spaceIdPolicies = true;
  f.view.spaceStatus = { "id:local-space": { folder: "/local/saved" } };
  f.stubs.status = (on) => ok({ ...topology("VPS"), space_id_policies: true,
    spaces: { "id:vps/space": { folder: "/remote/saved" } } });
  f.select("vps");
  f.view.followSelectedMachine(f.cx);
  await f.tasks.at(-1);
  f.setPaneCwd("/remote/live");
  f.view.openOrchestratorInTab("codex");
  const args = f.commands.at(-1).args.argv;
  assert.equal(args[args.indexOf("--cwd") + 1], "/remote/saved");
  assert.equal(args[args.indexOf("--space") + 1], "/remote/saved");

  const old = await fixture({ view: "orchestrator-launcher", machine: "vps" });
  old.select("vps");
  const key = { id: "legacy-key", provider: "google-ai-studio", harness: "opencode", allow_herdr: true,
    enabled_models: ["m"] };
  old.view.applyPoolTopology({ spaces: { "/projects/repo": {
    effective_api_key_modes: { "legacy-key": "off" },
  } } }, [key], []);
  assert.equal(old.view.spaceIdPolicies, false);
  assert.deepEqual([...old.view.orchestratorAccounts("opencode")], [],
    "an old remote status keeps its exact path restriction for an ID-bearing Space");

  old.setPanes([{ id: "first" }, { id: "worktree", active: true }], [
    { tab: "first", cwd: "/remote/project" },
    { tab: "worktree", cwd: "/remote/worktree", focused: true },
  ]);
  old.view.updateLaunchModes({
    "/projects/repo": { effective_api_key_modes: { "legacy-key": "pool" } },
    "/remote/project": { effective_api_key_modes: { "legacy-key": "off" } },
    "/remote/worktree": { effective_api_key_modes: { "legacy-key": "pool" } },
  });
  old.view.openOrchestratorInTab("opencode");
  const argv = old.commands.at(-1).args.argv;
  assert.equal(argv[argv.indexOf("--space") + 1], "/remote/project");
  assert.deepEqual([...old.view.orchestratorAccounts("opencode")], [],
    "legacy account filtering uses the same path as --space");
});

test("folder Browse uses the native picker locally and stays manual on remote machines", async () => {
  const local = await fixture({ view: "space-policy", space: { id: "local-space", folder: "/projects/repo" } });
  let pickerPrompt;
  local.stubs.pickFolder = async (options) => { pickerPrompt = options.prompt; return "/picked/folder"; };
  local.view.spFolderEditing = true;
  local.view.spLoading = false;
  local.view.workspace = { space_key: "/projects/repo", space_id: "local-space" };
  local.view.policy = {};
  let tree = local.view.render(local.cx);
  assert.ok(findNode(tree, "sp-folder-input"));
  assert.ok(findNode(tree, "sp-folder-save"));
  assert.ok(findNode(tree, "sp-folder-cancel"));
  assert.ok(findNode(tree, "sp-folder-browse"));
  assert.ok(hasText(tree, "Automatic"));
  assert.equal(findNode(tree, "sp-folder-clear"), undefined, "no saved override, no clear action");

  const cleared = [];
  local.view.target.pool = async (args) => {
    cleared.push(Array.from(args));
    return { workspace: { space_key: "/projects/repo", space_id: "local-space" }, policy: {} };
  };
  local.view.policy = { folder: "/saved/project" };
  tree = local.view.render(local.cx);
  assert.ok(hasText(tree, "Saved"));
  assert.ok(findTooltip(tree, "Clear the saved folder and use /projects/repo"));
  eventFor(tree, "sp-folder-clear", "on_click")(null, local.cx);
  await local.tasks.at(-1);
  assert.deepEqual(cleared, [["space", "set", "/projects/repo", "--space-id=local-space", "--folder="]]);

  local.view.spFolderEditing = true;
  tree = local.view.render(local.cx);
  assert.ok(hasText(tree, "Automatic"));
  assert.equal(findNode(tree, "sp-folder-clear"), undefined);
  eventFor(tree, "sp-folder-browse", "on_click")(null, local.cx);
  await local.tasks.at(-1);
  assert.equal(pickerPrompt, "Select folder");
  assert.equal(local.view.spFolderInput.value(), "/picked/folder");
  let focused = false;
  local.view.handle = { focus() { focused = true; } };
  tree = local.view.render(local.cx);
  eventFor(tree, "space-policy-dialog", "on_key_down")({ key: "escape" }, {
    ...local.cx, stop_propagation() {},
  });
  assert.equal(local.view.spFolderEditing, false);
  assert.equal(focused, true, "Escape cancels editing and returns focus to the dialog");

  const stale = await fixture({ view: "space-policy", space: { id: "local-space", folder: "/projects/repo" } });
  stale.view.spFolderEditing = true;
  stale.view.handle = { focus() {} };
  let resolveFolder;
  stale.stubs.pickFolder = () => new Promise((resolve) => { resolveFolder = resolve; });
  stale.view.browseSpaceFolder(stale.cx);
  stale.view.cancelEditSpaceFolder(stale.cx);
  resolveFolder("/stale/result");
  await stale.tasks.at(-1);
  assert.equal(stale.view.spFolderInput.value(), "", "a canceled edit ignores the picker result");

  const closed = await fixture({ view: "space-policy", space: { id: "local-space", folder: "/projects/repo" } });
  closed.view.spFolderEditing = true;
  let resolveClosedFolder;
  closed.stubs.pickFolder = () => new Promise((resolve) => { resolveClosedFolder = resolve; });
  closed.view.browseSpaceFolder(closed.cx);
  const pendingPicker = closed.tasks.at(-1);
  await closed.view.close();
  resolveClosedFolder("/closed/result");
  await pendingPicker;
  assert.equal(closed.view.spFolderInput.value(), "", "a closed dialog ignores the picker result");

  const remote = await fixture({ view: "space-policy", machine: "vps", space: { id: "vps/space", machine: "vps", folder: "/projects/repo" } });
  remote.view.spFolderEditing = true;
  remote.view.spLoading = false;
  remote.view.workspace = { space_key: "/projects/repo", space_id: "vps/space" };
  remote.view.policy = {};
  const remoteTree = remote.view.render(remote.cx);
  assert.equal(findNode(remoteTree, "sp-folder-browse"), undefined);
  assert.ok(findNode(remoteTree, "sp-folder-input"));
  await remote.view.browseSpaceFolder(remote.cx);
  assert.equal(remote.calls.some((call) => call.pickFolder), false);
});

test("worker history loads only on demand and resumes a local session in its Space", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  let historyCalls = 0;
  f.view.target.pool = async (args) => {
    historyCalls++;
    assert.equal(JSON.stringify(args), JSON.stringify(["history", "--space", "/projects/other-pane", "--space-id", "local-space",
      "--limit", "30", "--offset", "0"]));
    return { sessions: [{ run_id: "run-1", harness: "codex", profile: "codex/developer", model: "gpt-test",
      title: "Inspect the launch flow", started_at: "2026-12-17T10:00:00Z", active: false,
      worktree: "present", branch: "feature/history", can_resume: true }], total: 1, profiles: ["codex/developer"] };
  };

  f.setPaneCwd("/projects/other-pane");
  let tree = f.view.render(f.cx);
  assert.equal(historyCalls, 0, "opening the launcher does not request history");
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(historyCalls, 1);
  assert.equal(f.view.workerHistorySessions.length, 1, JSON.stringify({
    open: f.view.workerHistoryOpen, loaded: f.view.workerHistoryLoaded, error: f.view.workerHistoryError,
    key: f.view.workerHistoryContextKey, machine: f.view.target.machine,
  }));
  f.view.orchError = "Orchestrator status is unavailable";
  tree = f.view.render(f.cx);
  assert.equal(findNode(tree, "orch-launcher-list"), undefined, "history replaces the launch list in the main scroll area");
  assert.ok(findNode(tree, "worker-history-panel").styles.has("flex_1"));
  assert.ok(hasText(tree, "Worker history"));
  assert.ok(!containsText(tree, "Launch Team Lead Orchestrator"));
  assert.ok(containsText(tree, "Space folder: /projects/other-pane"));
  assert.ok(!containsText(tree, "/projects/repo"), "history labels the live Space folder, not the inherited creation folder");
  assert.ok(!containsText(tree, "SANDBOXED"));
  assert.ok(!containsText(tree, "Click Launch Auto"));
  assert.ok(!containsText(tree, "Orchestrator status is unavailable"));
  assert.ok(containsText(tree, "Resume opens the saved chat without sending a message."));
  assert.ok(hasText(tree, "Inspect the launch flow"));
  assert.ok(containsText(tree, "feature/history"));
  assert.ok(containsText(tree, "Dec"), "older sessions show a date as well as a time");
  eventFor(tree, "worker-history-resume-run-1", "on_click")(null, f.cx);
  const command = f.commands.at(-1);
  assert.equal(command.command, "tab.new");
  assert.equal(command.args.folder, "/projects/other-pane");
  assert.equal(command.args.space, "local-space");
  const argv = command.args.argv;
  assert.equal(argv[0], `${LOCAL_HOME}/.local/bin/herdr-pool`);
  assert.equal(JSON.stringify(Array.from(argv.slice(1))), JSON.stringify(["run", "--resume", "--session-id", "run-1", "--no-prompt", "--account", "auto",
    "--autonomous", "--space", "/projects/other-pane", "--space-id", "local-space"]));
  assert.equal(argv.includes("--cwd"), false);
  assert.equal(argv.includes("--prompt"), false);
  assert.equal(command.args.name, "codex/developer · run-1");
  eventFor(tree, "worker-history-resume-run-1", "on_click")(null, f.cx);
  assert.equal(f.commands.length, 1, "repeated clicks cannot open duplicate resume tabs");
});

test("worker history requests carry remote routing, exact profile filters, and no refresh polling", async () => {
  const f = await fixture({ view: "orchestrator-launcher", machine: "vps" });
  f.select("vps");
  const requests = [];
  f.stubs.status = (on, args) => {
    if (args?.[0] === "history") {
      requests.push({ on, args: Array.from(args) });
      return ok({ sessions: Array.from({ length: 10 }, (_, index) => ({
        run_id: `remote-${index + 1}`, harness: "codex", profile: "codex/developer", title: "Remote worker",
        started_at: "2026-12-16T08:30:00Z", can_resume: true, worktree: "restorable", branch: "worker/fix",
      })), total: 17, profiles: ["codex/developer", "opencode/reviewer"] });
    }
    return ok(topology("VPS"));
  };
  let tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-profile-menu", "on_open_change")(true, f.cx);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-profile-codex/developer", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(requests[0].on, "vps");
  assert.equal(JSON.stringify(requests[0].args), JSON.stringify(["history", "--space", "/projects/repo", "--space-id", "vps/space",
    "--limit", "30", "--offset", "0"]));
  assert.equal(JSON.stringify(requests[1].args), JSON.stringify(["history", "--space", "/projects/repo", "--space-id", "vps/space",
    "--limit", "30", "--offset", "0", "--profile", "codex/developer"]));
  tree = f.view.render(f.cx);
  assert.ok(containsText(tree, "10 of 17"));
  assert.ok(hasText(tree, "Will restore worktree"));
  eventFor(tree, "worker-history-resume-remote-1", "on_click")(null, f.cx);
  const resume = f.commands.at(-1).args;
  assert.equal(resume.folder, "/projects/repo");
  assert.equal(resume.space, "vps/space");
  assert.equal(resume.argv[0], "sh");
  assert.equal(resume.argv[resume.argv.indexOf("--session-id") + 1], "remote-1");
  assert.equal(resume.argv.includes("--cwd"), false);
  assert.equal(resume.argv.includes("--prompt"), false);
  f.view.reloadOrchestratorLauncher(f.cx);
  await f.tasks.at(-1);
  assert.equal(requests.length, 2, "launcher refresh never reloads Worker history");
});

test("worker history details remain available for locked sessions without exposing task text in argv", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  const requests = [];
  f.view.target.pool = async (args) => {
    requests.push(Array.from(args));
    return args.includes("--session-id")
      ? { task: "Review this saved task", summary: "The task stopped because its checkout is gone." }
      : { sessions: [{ run_id: "locked-1", title: "Missing checkout", profile: "opencode/reviewer", can_resume: false,
          worktree: "missing", reason: "worktree is unavailable" }], total: 1, profiles: ["opencode/reviewer"] };
  };
  let tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  assert.equal(findNode(tree, "worker-history-resume-locked-1"), undefined);
  const lockedRow = findNode(tree, "worker-history-row-locked-1");
  assert.ok(containsText(lockedRow, "Worktree unavailable"));
  assert.ok(!containsText(lockedRow, "Worktree unavailable · worktree is unavailable"));
  eventFor(tree, "worker-history-details-locked-1", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  assert.ok(hasText(tree, "Review this saved task"));
  assert.ok(hasText(tree, "The task stopped because its checkout is gone."));
  assert.equal(JSON.stringify(requests[1]), JSON.stringify(["history", "--space", "/projects/repo", "--space-id", "local-space",
    "--session-id", "locked-1"]));
  assert.ok(!requests.flat().includes("Review this saved task"));
});

test("worker history and details ignore replies after the active Space changes", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  let finish;
  f.view.target.pool = () => new Promise((resolve) => { finish = resolve; });
  const tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  const pending = f.tasks.at(-1);
  f.setSpace("other-space", "/other-space");
  f.view.render(f.cx);
  finish({ sessions: [{ run_id: "stale", title: "Wrong Space", can_resume: true }], total: 1, profiles: [] });
  await pending;
  assert.equal(f.view.workerHistorySessions.length, 0);
  assert.equal(f.view.workerHistoryOpen, false);
});

test("worker history rejects a resume click from an older same-machine Space render", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  f.view.target.pool = async () => ({ sessions: [{ run_id: "old-space-run", title: "Old Space", can_resume: true }],
    total: 1, profiles: [] });
  let tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  f.setSpace("new-space", "/new-space");
  eventFor(tree, "worker-history-resume-old-space-run", "on_click")(null, f.cx);
  assert.equal(f.commands.length, 0, "stale rows cannot launch into the newly selected Space");
});

test("worker history retries errors and closes without applying a pending page", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  let pageReply;
  let calls = 0;
  f.view.target.pool = async (args) => {
    if (args.includes("--offset") && args[args.indexOf("--offset") + 1] !== "0") {
      return new Promise((resolve) => { pageReply = resolve; });
    }
    calls++;
    if (calls === 1) throw new Error("History temporarily unavailable");
    return calls === 2
      ? { sessions: [{ run_id: "page-1", title: "First page", can_resume: true }], total: 2, profiles: [] }
      : { sessions: [], total: 0, profiles: [] };
  };
  let tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  assert.ok(hasText(tree, "History temporarily unavailable"));
  eventFor(tree, "worker-history-refresh", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-load-more", "on_click")(null, f.cx);
  const pendingPage = f.tasks.at(-1);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  pageReply({ sessions: [{ run_id: "page-1" }, { run_id: "stale-page" }], total: 2, profiles: [] });
  await pendingPage;
  assert.equal(f.view.workerHistorySessions.length, 0, "closing clears loaded rows and ignores pending pages");
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.ok(hasText(f.view.render(f.cx), "No saved worker chats in this Space yet"));
});

test("worker history de-duplicates overlapping pages and replaces rows after direct profile selection", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  f.view.target.pool = async (args) => {
    const profile = args.at(-1) === "opencode/reviewer" ? "opencode/reviewer" : "codex/developer";
    if (args.includes("--profile")) return { sessions: [{ run_id: "filtered", profile, title: "Filtered result" }], total: 1,
      profiles: ["codex/developer", "opencode/reviewer"] };
    if (args[args.indexOf("--offset") + 1] === "1") return { sessions: [
      { run_id: "page-1", title: "Duplicate from prior page" }, { run_id: "page-2", title: "Second page" },
    ], total: 32, profiles: ["codex/developer", "opencode/reviewer"] };
    return { sessions: [{ run_id: "page-1", title: "First page" }], total: 32,
      profiles: ["codex/developer", "opencode/reviewer"] };
  };
  let tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-load-more", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.workerHistorySessions.length, 2);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-profile-menu", "on_open_change")(true, f.cx);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-profile-opencode/reviewer", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.workerHistorySessions.length, 1);
  assert.equal(f.view.workerHistorySessions[0].run_id, "filtered");
});

test("worker history filter and refresh invalidate pending or displayed session details", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  let staleDetails;
  let listCalls = 0;
  f.view.target.pool = async (args) => {
    if (args.includes("--session-id")) {
      if (args.at(-1) === "old-session") return new Promise((resolve) => { staleDetails = resolve; });
      return { task: "Current details", summary: "Current summary" };
    }
    listCalls++;
    const filtered = args.includes("--profile");
    return { sessions: [{ run_id: filtered ? "new-session" : "old-session", title: filtered ? "New" : "Old",
      profile: filtered ? "opencode/reviewer" : "codex/developer", can_resume: true }], total: 1,
      profiles: ["codex/developer", "opencode/reviewer"] };
  };
  let tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-details-old-session", "on_click")(null, f.cx);
  const pendingDetails = f.tasks.at(-1);

  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-profile-menu", "on_open_change")(true, f.cx);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-profile-opencode/reviewer", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  staleDetails({ task: "Old details", summary: "Stale" });
  await pendingDetails;
  assert.equal(f.view.workerHistoryDetails, null, "filtering discards details from the prior session list");

  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-details-new-session", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.ok(f.view.workerHistoryDetails?.task);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-refresh", "on_click")(null, f.cx);
  assert.equal(f.view.workerHistoryDetails, null, "refresh clears the previously displayed details immediately");
  await f.tasks.at(-1);
  assert.equal(listCalls, 3);
});

test("worker history omits an unavailable Space ID", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  f.setSpace("", "/projects/repo");
  let args;
  f.view.target.pool = async (value) => {
    args = Array.from(value);
    return { sessions: [], total: 0, profiles: [] };
  };
  const tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(JSON.stringify(args), JSON.stringify(["history", "--space", "/projects/repo", "--limit", "30", "--offset", "0"]));
});

test("worker history separates unassigned older runs for Spaces sharing a folder", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  f.setSpace("space-a", "/projects/shared");
  const requests = [];
  f.view.target.pool = async (args) => {
    requests.push(Array.from(args));
    if (args.includes("--session-id")) return { task: "Older task", summary: "Saved before Space assignment." };
    if (args.includes("--unassigned")) {
      if (args[args.indexOf("--offset") + 1] !== "0") {
        return { sessions: [{ run_id: "older-page-2", title: "Second older run" }], total: 31,
          profiles: ["codex/developer"], unassigned_total: 3 };
      }
      return { sessions: Array.from({ length: 30 }, (_, index) => ({
        run_id: index === 0 ? "older-run" : `older-run-${index}`, title: index === 0 ? "Unassigned run" : "Older chat",
        can_resume: true,
      })), total: 31, profiles: ["codex/developer"], unassigned_total: 3 };
    }
    return { sessions: [{ run_id: "space-run", title: "This Space run", can_resume: true }], total: 1,
      profiles: ["codex/developer"], unassigned_total: 3 };
  };

  let tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  assert.ok(hasText(tree, "This Space"));
  assert.ok(hasText(tree, "Older runs (3)"));
  assert.equal(JSON.stringify(requests[0]), JSON.stringify(["history", "--space", "/projects/shared", "--space-id", "space-a",
    "--limit", "30", "--offset", "0"]));

  eventFor(tree, "worker-history-profile-menu", "on_open_change")(true, f.cx);
  tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-profile-codex/developer", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  assert.equal(requests[1].at(-1), "codex/developer", "profiles remain directly selectable in This Space");

  eventFor(tree, "worker-history-scope-unassigned", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.workerHistoryUnassigned, true);
  tree = f.view.render(f.cx);
  assert.ok(hasText(tree, "Older runs share this folder. Resume links a chat to this Space."));
  assert.ok(hasText(tree, "Unassigned run"));
  assert.equal(f.view.workerHistoryProfile, "", "switching scope resets the profile filter");
  assert.equal(JSON.stringify(requests[2]), JSON.stringify(["history", "--space", "/projects/shared", "--space-id", "space-a",
    "--unassigned", "--limit", "30", "--offset", "0"]));

  eventFor(tree, "worker-history-load-more", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(JSON.stringify(requests[3]), JSON.stringify(["history", "--space", "/projects/shared", "--space-id", "space-a",
    "--unassigned", "--limit", "30", "--offset", "30"]));
  tree = f.view.render(f.cx);

  eventFor(tree, "worker-history-details-older-run", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(JSON.stringify(requests[4]), JSON.stringify(["history", "--space", "/projects/shared", "--space-id", "space-a",
    "--unassigned", "--session-id", "older-run"]));
  assert.ok(hasText(f.view.render(f.cx), "Older task"));

  tree = f.view.render(f.cx);
  const staleThisSpaceClick = eventFor(tree, "worker-history-scope-space", "on_click");
  const staleDetailsClick = eventFor(tree, "worker-history-details-older-run", "on_click");
  eventFor(tree, "worker-history-scope-space", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  const requestsAfterBack = requests.length;
  staleThisSpaceClick(null, f.cx);
  staleDetailsClick(null, f.cx);
  assert.equal(requests.length, requestsAfterBack, "stale older controls cannot change scope or request details after returning to This Space");
  tree = f.view.render(f.cx);
  assert.ok(hasText(tree, "This Space run"));
  assert.ok(!containsText(tree, "Unassigned run"), "switching scope clears older rows");
  assert.equal(f.view.workerHistoryDetails, null, "switching scope clears older details");
  assert.equal(JSON.stringify(requests[5]), JSON.stringify(["history", "--space", "/projects/shared", "--space-id", "space-a",
    "--limit", "30", "--offset", "0"]));

  f.setSpace("space-b", "/projects/shared");
  f.view.render(f.cx);
  assert.equal(f.view.workerHistoryOpen, false, "a different Space ID in the same folder resets the picker");
  assert.equal(f.view.workerHistoryUnassigned, false);
  assert.equal(f.view.workerHistoryUnassignedTotal, 0);
  assert.equal(f.view.workerHistorySessions.length, 0);
});

test("worker history tab names use the unique suffix of realistic run IDs", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  const runId = "run-20261217-070807-7e4a24";
  f.view.target.pool = async () => ({ sessions: [{ run_id: runId, harness: "codex", profile: "codex/developer",
    title: "Private task text", active: false, can_resume: true, worktree: "present" }], total: 1, profiles: [] });
  let tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  eventFor(tree, `worker-history-resume-${runId}`, "on_click")(null, f.cx);
  assert.equal(f.commands.at(-1).args.name, "codex/developer · 7e4a24");
  assert.ok(!f.commands.at(-1).args.name.includes("Private task text"));
});

test("active worker rows stay readable without a duplicate running reason or Resume action", async () => {
  const f = await fixture({ view: "orchestrator-launcher" });
  const active = { run_id: "active-run", harness: "codex", profile: "codex/developer", title: "Current worker",
    active: true, can_resume: false, worktree: "present", reason: "worker is still running" };
  f.view.target.pool = async () => ({ sessions: [active],
    total: 1, profiles: [] });
  let tree = f.view.render(f.cx);
  eventFor(tree, "worker-history-toggle", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  const row = findNode(tree, "worker-history-row-active-run");
  assert.ok(hasText(row, "Active"));
  assert.ok(!containsText(row, "worker is still running"));
  assert.equal(findNode(tree, "worker-history-resume-active-run"), undefined);
  f.view.workerHistorySessions[0].can_resume = true;
  f.view.resumeWorkerHistorySession({ ...active, can_resume: true }, f.view.workerHistoryContextKey, f.view.workerHistoryRequest);
  assert.equal(f.commands.length, 0);
});

test("the sidebar gear opens policy with the Space's live folder at click and ID-scoped badge", async () => {
  const source = await readFile(new URL("../herdr/mods/pool-side/spaces.js", import.meta.url), "utf8");
  const context = vm.createContext({});
  const shim = (exports) => new vm.SyntheticModule(Object.keys(exports), function () {
    for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
  }, { context });
  let overlay;
  let panes = [{ tab: "old", cwd: "/old" }, { tab: "tab", cwd: "/other" }, { tab: "tab", cwd: "/live", focused: true }];
  const api = {
    home: () => LOCAL_HOME,
    spaces: () => [], machines() {}, run() {}, exec() {}, hc() {}, watchFolder() {}, window() {}, setShared() {},
    panes: () => panes,
    openOverlay: (value) => { overlay = value; }, checking: () => true, layoutOptions: () => ({}),
    shared: (key) => key === 'herdrPool.spaceOverrides:"vps"' ? { "id:s": true, "/repo": true, "/old": true } : {},
  };
  const deps = {
    "gpui-kit": shim({ div: element, svg: element }), "gpui-base": shim({ v_flex: element, h_flex: element }),
    herdr: shim(api), "./machine-scope.js": new vm.SourceTextModule(sidebarSource, { context }),
  };
  const mod = new vm.SourceTextModule(source, { context });
  await mod.link(name => deps[name]);
  await mod.evaluate();
  const list = new mod.namespace.SpaceList({}, false);
  for (const [folder, tree] of [["/repo", false], ["/linked", true], ["", false]]) {
    const w = { id: "s", name: "Example", folder, machine: "vps", tabs: [{ id: "old" }, { id: "tab", active: true }] };
    const row = list.row({ w, i: 0, tree }, {}, "", -1, [w]);
    const id = "space-policy-btn-s";
    assert.equal(findNode(row, id).tooltipText.includes("custom override"), true);
    // A cd after the row was drawn is still what the gear opens with.
    panes = [{ tab: "old", cwd: "/old-after-cd" }, { tab: "tab", cwd: "/other" }];
    eventFor(row, id, "on_click")(null, { stop_propagation() {} });
    assert.equal(overlay.props.view, "space-policy");
    assert.equal(overlay.props.machine, "vps");
    assert.equal(overlay.props.space.folder, "/old-after-cd");
  }
  panes = [];
  const noLive = { id: "s", name: "Example", folder: "/repo", machine: "vps", tabs: [] };
  const noLiveRow = list.row({ w: noLive, i: 0, tree: false }, {}, "", -1, [noLive]);
  eventFor(noLiveRow, "space-policy-btn-s", "on_click")(null, { stop_propagation() {} });
  assert.equal(overlay.props.space.folder, "/repo", "no live terminal falls back to the native folder");
  const noFolder = { id: "e", name: "Empty", folder: "", machine: "vps", tabs: [] };
  const noFolderRow = list.row({ w: noFolder, i: 0, tree: false }, {}, "", -1, [noFolder]);
  eventFor(noFolderRow, "space-policy-btn-e", "on_click")(null, { stop_propagation() {} });
  assert.equal(overlay.props.space.folder, ".", "no live terminal or native folder uses the machine fallback");

  panes = [{ tab: "first", cwd: "/old" }];
  const legacy = { id: "", name: "Legacy", machine: "vps", folder: "/inherited", tabs: [{ id: "first" }] };
  list.shown.add(legacy.id);
  const legacyRow = list.row(list.ordered([legacy], [])[0], {}, "", -1, [legacy]);
  assert.ok(findNode(legacyRow, "space-policy-btn-").tooltipText.includes("custom override"));
  eventFor(legacyRow, "space-policy-btn-", "on_click")(null, { stop_propagation() {} });
  assert.equal(overlay.props.space.folder, "/old");
});

test("the gear for an empty Space never edits another Space's active pane", async () => {
  for (const [machine, folder] of [[null, LOCAL_HOME], ["vps", "."]]) {
    const f = await fixture({ view: "space-policy", machine, space: { id: "inactive", folder: "" } });
    f.setPaneCwd("/other-space");
    f.view.loadSpacePolicy(f.cx);
    await f.tasks.at(-1);
    const call = f.calls.find((c) => c.args?.includes("space") && c.args.includes("get"));
    assert.equal(call.on, machine);
    assert.equal(call.args[call.args.indexOf("space") + 2], folder);
    assert.equal(call.args.at(-1), "--space-id=inactive");
  }
});

test("both launch pickers respect Space key modes without changing the Accounts view", async () => {
  const key = { label: "Example", harness: "opencode", allow_herdr: true, enabled_models: ["m"] };
  const accounts = [
    { ...key, id: "gai-1", provider: "google-ai-studio" },
    { ...key, id: "or-1", provider: "openrouter" },
    { ...key, id: "vendor-1", provider: "custom-api" },
  ];
  const profile = { id: "orchestrator/opencode", harness: "opencode", name: "orchestrator", orchestrator: true };
  const spaces = {
    "id:local-space": {
      has_overrides: true,
      effective_api_key_modes: { "gai-1": "off", "or-1": "separate", "vendor-1": "pool" },
      effective_disabled_models: { "vendor-1": ["M"] },
    },
    "/live": { effective_api_key_modes: { "gai-1": "pool", "or-1": "pool", "vendor-1": "pool" } },
  };
  const st = { accounts, containers: [], spaces, space_id_policies: true, orchestrators: [profile] };
  const bar = await fixture();
  bar.stubs.status = () => ok(st);
  await bar.view.doRefreshAll(bar.cx, false, true);
  bar.view.openOrchestratorLauncher();
  const f = await fixture(bar.overlays.at(-1).props);
  f.setPaneCwd("/live");
  let tree = f.view.render(f.cx);
  assert.equal(findNode(tree, "orch-launch-acc-opencode-gai-1"), undefined);
  assert.equal(findNode(tree, "orch-launch-acc-opencode-vendor-1"), undefined);
  assert.equal(findNode(tree, "orch-launch-auto-opencode").events.on_click, undefined);
  assert.ok(hasText(findNode(tree, "orch-launch-acc-opencode-or-1"), "Separate"));
  eventFor(tree, "orch-launch-acc-opencode-or-1", "on_click")(null, f.cx);
  const args = f.commands.at(-1).args.argv;
  assert.equal(args[args.indexOf("--account") + 1], "or-1");
  assert.equal(args[args.indexOf("--space") + 1], "/live");

  bar.view.openSettingsDialog("profiles");
  const settings = await fixture(bar.overlays.at(-1).props);
  eventFor(settings.view.render(settings.cx), "prof-open-" + profile.id, "on_click")(null, settings.cx);
  tree = settings.view.render(settings.cx);
  assert.equal(findNode(tree, "prof-acc-auto-" + profile.id), undefined);
  assert.equal(findNode(tree, "prof-acc-opt-" + profile.id + "-gai-1"), undefined);
  assert.ok(hasText(findNode(tree, "prof-acc-opt-" + profile.id + "-or-1"), "Separate"));
  assert.equal(settings.view.accounts[1].manual_only, undefined);
  assert.equal(settings.view.accounts[0].allow_herdr, true);

  // An incomplete modern map cannot authorize a missing key.
  settings.setSpace("", "/projects/repo");
  settings.view.updateLaunchModes({ "/projects/repo": { effective_api_key_modes: { "or-1": "separate" } } });
  assert.deepEqual([...settings.view.orchestratorAccounts("opencode")].map((a) => a.id), ["or-1"]);

  // An old custom allowlist can still exclude every key. Resetting it restores Auto.
  settings.stubs.status = () => ok({ ...st, spaces: { "/projects/repo": { allowed_accounts: [] } } });
  settings.view.reloadSettings(settings.cx);
  await settings.tasks.at(-1);
  assert.equal(findNode(settings.view.render(settings.cx), "prof-open-" + profile.id).events.on_click, undefined);
  f.stubs.status = () => ok({ ...st, spaces: {} });
  f.view.reloadOrchestratorLauncher(f.cx);
  await f.tasks.at(-1);
  tree = f.view.render(f.cx);
  eventFor(tree, "orch-launch-auto-opencode", "on_click");
  assert.ok(findNode(tree, "orch-launch-acc-opencode-gai-1"));
  assert.ok(!hasText(findNode(tree, "orch-launch-acc-opencode-or-1"), "Separate"));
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

test("the sidebar shows Pool launch details for orchestrators and nested workers", async () => {
  const agentSource = await readFile(new URL("../herdr/mods/pool-side/agents.js", import.meta.url), "utf8");
  const activitySource = await readFile(new URL("../herdr/mods/pool-side/activity.js", import.meta.url), "utf8");
  let machine = "vps";
  const calls = [];
  const jobs = [];
  const data = (id, rest) => ({ address: `vps/${id}`, state: "live", ...rest });
  const parent = data("t1", { space_name: "Remote project", space: "vps/space", tab: "tab", status: "working",
    argv: ["/bin/sh", "-c", "exec …", "herdr-pool", "run", "--orchestrator", "codex", "--cwd", "/project", "--space-id", "vps/space"] });
  const worker = data("t2", { name: "worker", parent: parent.address, argv: ["herdr-pool", "run", "--auto"], status: "working" });
  let workerSession = { harness: "opencode", profile: "reviewer", model: "provider/model" };
  const plain = data("t3", { name: "plain shell", parent: parent.address, argv: ["bash"], status: "idle" });
  const tab = { id: parent.tab, named: true, name: "CODEX · Orchestrator (stale tab label)" };
  const agentSpace = { tabs: [tab] };
  const api = {
    agents: () => [parent],
    terminals: () => [parent, worker, plain, { ...parent, address: "t1" }],
    panes: () => [], focused: () => null, shared() {}, hc() {}, run() {}, setAgentOrder() {},
    openOverlay() {}, closeOverlay() {}, theme: () => ({}), notify() {},
    spaces: () => [{ active: true, machine }], window: () => ({ visible: true }),
    layoutOptions: () => ({}), home: () => LOCAL_HOME,
    exec: async (cmd, args, { on }) => {
      calls.push({ cmd, on, refs: JSON.parse(args.at(-1)) });
      return ok(on ? {
        t1: { harness: "codex", profile: "Orchestrator", account: "CODEX 1", model: "gpt-6.2-sol", effort: "high" },
        t2: workerSession,
      } : {});
    },
  };
  const context = vm.createContext({ localStorage: { getItem() {}, setItem() {} } });
  const shim = (exports) => new vm.SyntheticModule(Object.keys(exports), function () {
    for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
  }, { context });
  const deps = {
    "gpui-kit": shim({ div: element, svg: element, image: element }),
    "gpui-base": shim({ h_flex: element, v_flex: element }),
    herdr: shim(api),
    "./machine-scope.js": new vm.SourceTextModule(sidebarSource, { context }),
    "./activity.js": new vm.SourceTextModule(activitySource, { context }),
  };
  const mod = new vm.SourceTextModule(agentSource, { context });
  await mod.link(name => deps[name]);
  await mod.evaluate();
  const cx = { timer: { every() {} }, notify() {}, spawn(fn) { jobs.push(fn(cx)); } };
  const list = new mod.namespace.AgentList(cx, true);
  await jobs.at(-1);
  assert.deepEqual(calls, [{ cmd: "sh", on: "vps", refs: [
    { id: "t1", orchestrator: "codex", space_id: "vps/space", cwd: "/project" }, { id: "t2" },
  ] }]);
  const rows = list.rows({}, false, "vps", [parent], [parent], [agentSpace], false);
  const rowText = (node) => typeof node === "string" ? node : node?.items.map(rowText).join(" ");
  assert.match(rowText(rows[1]), /Remote project CODEX · Orchestrator \(CODEX 1\) · gpt-6.2-sol · high/);
  assert.doesNotMatch(rowText(rows[1]), /stale tab label/);
  assert.match(rowText(rows[2]), /worker OPENCODE · reviewer · provider\/model/);
  assert.match(rowText(rows[3]), /plain shell/);
  assert.doesNotMatch(rowText(rows[3]), /OPENCODE|CODEX/);

  // An existing worker picks up the pool label on the next sidebar refresh.
  assert.equal(list.poolDetails.get(machine).activity.size, 0);
  const activity = { run_id: "test-run", started_at: "2026-12-17T10:00:00Z", provider: "Google AI Studio" };
  workerSession = { harness: "opencode", profile: "developer", account: "gai-pool", model: "google/gemini-3.6-flash", activity };
  list.refreshPoolDetails(cx);
  await jobs.at(-1);
  const updated = list.rows({}, false, "vps", [parent], [parent], [agentSpace], false);
  assert.equal(list.poolDetails.get(machine).activity.get("t2").model, workerSession.model);
  assert.match(rowText(updated[2]), /worker OPENCODE · developer \(gai-pool\) · google\/gemini-3\.6-flash/);

  workerSession = { ...workerSession, account: "Example pool", model: "custom-example-1234abcd/acme/flash", model_label: "acme/flash" };
  list.refreshPoolDetails(cx);
  await jobs.at(-1);
  const custom = list.rows({}, false, "vps", [parent], [parent], [agentSpace], false);
  assert.equal(list.poolDetails.get(machine).activity.get("t2").model, workerSession.model_label);
  assert.match(rowText(custom[2]), /developer \(Example pool\) · acme\/flash/);
  assert.doesNotMatch(rowText(custom[2]), /custom-example-1234abcd/);

  // The same terminal ID on a different machine cannot inherit these labels.
  machine = null;
  const local = { ...parent, address: "t1" };
  const localRows = list.rows({}, false, null, [local], [local], [agentSpace], false);
  assert.doesNotMatch(rowText(localRows[1]), /gpt-6\.2-sol/);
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
    if (args[1] === "providers") return ok({ custom_model_discovery: true,
      providers: [{ id: "new-api", label: "New API", base_url: "https://api.example.test/v1" }] });
    return ok({ keys: [] });
  };
  f.view.refreshAPIKeyConfigs(f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.extraAPIKeyProviders[0].label, "New API");
  assert.equal(f.view.extraAPIKeyProviders[0].base_url, "https://api.example.test/v1");
  assert.equal(f.view.customAPIModelDiscovery, true);
  assert.ok(f.view.apiKeyForms["new-api-shared"]);
  assert.equal(f.view.apiKeyForms["new-api-override"], undefined);
  assert.ok(f.calls.some((c) => c.args.slice(-3).join(" ") === "api-keys new-api list"));
  assert.ok(f.calls.some((c) => c.args.slice(-3).join(" ") === "api-keys openrouter list"));
  assert.ok(f.calls.some((c) => c.args.slice(-3).join(" ") === "api-keys typesafe list"));
});

test("custom providers open the model editor from the shared key row", async () => {
  const f = await fixture({ view: "settings", machine: "vps" });
  const provider = { id: "custom-api", label: "Custom API", base_url: "https://api.example.test/v1" };
  const key = { id: "custom-1", enabled: true, allow_herdr: true, proxy_id: "px", note: "team" };
  f.view.extraAPIKeyProviders = [provider];
  f.view.customAPIModelDiscovery = true;
  f.view.apiKeyConfigs[provider.id] = { keys: [key], share_models: false };
  f.view.ensureAPIKeyForm(provider.id, "shared", provider.label);
  f.view.accounts = [{ ...key, provider: provider.id, harness: "opencode", catalog_models: [{ id: "provider/model" }] }];
  const row = f.view.renderAPIKeyRow({}, provider.id, "shared", key);
  assert.ok(findNode(row, "api-key-hindsight-custom-api-shared-custom-1"));
  assert.ok(findNode(row, "settings-acc-models-custom-1"));
  assert.ok(findNode(row, "api-key-note-custom-api-shared-custom-1"));
  assert.ok(findNode(row, "api-key-px-pop-custom-api-shared-custom-1"));
  eventFor(row, "settings-acc-models-custom-1", "on_click")(null, f.cx);
  const editor = f.view.renderAPIKeyRow({}, provider.id, "shared", key);
  assert.ok(findNode(editor, "settings-model-id-custom-api"));
  assert.ok(findNode(editor, "settings-model-add-custom-api"));
  assert.ok(findNode(editor, "settings-mod-refresh-custom-1"));
  expandAPIKeyCard(f.view, f.cx, provider.id);
  const card = f.view.renderAPIKeyCard({}, (id) => element(id), provider.id, "shared");
  assert.ok(findNode(card, "custom-api-catalog-refresh"));
  assert.ok(findNode(card, "api-key-base-url-custom-api").items.includes(provider.base_url));
  f.view.customAPIModelDiscovery = false;
  assert.equal(findNode(f.view.renderAPIKeyCard({}, (id) => element(id), provider.id, "shared"),
    "custom-api-catalog-refresh"), undefined, "do not call an older Pool CLI that has no custom discovery");
  assert.ok(findNode(f.view.renderAPIKeyRow({}, provider.id, "shared", key), "settings-model-add-custom-api"));
});

test("custom API model badges use the registered provider and not OpenCode or model metadata", async () => {
  const { view, cx } = await fixture({ view: "settings" });
  const provider = { id: "custom-sandbox-ai", label: "Sandbox.ai" };
  const key = { id: "custom-1", enabled: true };
  const models = [
    { id: `${provider.id}/vendor/manual` },
    { id: `${provider.id}/google/discovered`, group: "Google AI Studio" },
    { id: `${provider.id}/opencode-go/free`, group: "OpenCode Go", is_free: true },
  ];
  view.extraAPIKeyProviders = [provider];
  view.accounts = [{ ...key, provider: provider.id, harness: "opencode", share_models: true, catalog_models: models }];
  const render = () => view.renderAPIKeyRow({}, provider.id, "shared", key);
  eventFor(render(), "settings-acc-models-custom-1", "on_click")(null, cx);
  let tree = render();
  for (const [index, model] of models.entries()) {
    const row = findNode(tree, `settings-acc-mod-${key.id}-${model.id}-${index}`);
    assert.ok(hasText(row, model.is_free ? "SANDBOX.AI FREE" : "SANDBOX.AI"), model.id);
  }
  for (const label of ["ZEN", "ZEN FREE", "GO", "GO FREE", "GOOGLE"]) assert.ok(!hasText(tree, label));

  eventFor(tree, "settings-mod-filter-custom-1-free", "on_click")(null, cx);
  tree = render();
  assert.ok(hasText(tree, models[2].id));
  assert.ok(!hasText(tree, models[0].id));
  assert.ok(!hasText(tree, models[1].id));
});

test("built-in provider badges and OpenCode Go/Zen tiers are unchanged", async () => {
  const { view } = await fixture({ view: "settings" });
  const cases = [
    [undefined, "opencode/paid", "ZEN"],
    [undefined, "opencode/free", "ZEN FREE", true],
    [undefined, "opencode-go/paid", "GO"],
    [undefined, "opencode-go/free", "GO FREE", true],
    ["openrouter", "openrouter/paid", "OR"],
    ["openrouter", "openrouter/free", "OR FREE", true],
    ["google-ai-studio", "google/gemini-text", "GOOGLE"],
  ];
  for (const [provider, id, label, is_free] of cases) {
    const account = { id: "fixture", harness: "opencode", provider };
    const tree = view.renderGlobalModelEditor({}, account, [{ id, _fid: id, is_free }]);
    assert.ok(hasText(findNode(tree, `settings-acc-mod-fixture-${id}-0`), label), id);
  }
});

test("the popup never assigns Zen to a custom API key without provider discovery", async () => {
  const account = { id: "custom-1", harness: "opencode", provider: "custom-sandbox-ai",
    catalog_models: [{ id: "custom-sandbox-ai/vendor/model" }] };
  const { view } = await fixture({ view: "popup", account });
  const tree = view.renderPopupModels({}, { status: "ok" });
  const row = findNode(tree, "popup-model-row-0-custom-sandbox-ai/vendor/model");
  assert.ok(hasText(row, "API"));
  assert.ok(!hasText(row, "ZEN"));
});

test("the launcher recognizes custom API keys without Accounts provider discovery", async () => {
  const provider = "custom-fixture-api";
  const model = { id: `${provider}/vendor/fixture` };
  const key = { id: "eligible-key", label: "Fixture 1", harness: "opencode", provider,
    allow_herdr: true, enabled_models: [model.id], catalog_models: [model] };
  const disabled = { ...key, id: "disabled-key", allow_herdr: false };
  const unselected = { ...key, id: "empty-selection-key", enabled_models: [] };
  const accounts = [key, disabled, unselected, { id: "oauth", label: "OAuth", harness: "opencode" }];
  const f = await fixture({ view: "orchestrator-launcher" });
  f.stubs.status = () => ok({ accounts, containers: [] });
  f.view.reloadOrchestratorLauncher(f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.extraAPIKeyProviders, undefined);
  assert.equal(f.view.snapshots[key.id].status, "ok");
  assert.equal(f.view.snapshots[key.id].models[0].id, model.id);
  const tree = f.view.renderOrchestratorLauncher(f.cx);
  assert.ok(findNode(tree, "orch-launch-acc-opencode-eligible-key"));
  assert.ok(findNode(tree, "orch-launch-acc-opencode-eligible-key").items.some((child) => child.items?.includes("API key")));
  assert.ok(findNode(tree, "orch-launch-acc-opencode-oauth"));
  assert.equal(findNode(tree, "orch-launch-acc-opencode-disabled-key"), undefined);
  assert.equal(findNode(tree, "orch-launch-acc-opencode-empty-selection-key"), undefined);
  eventFor(tree, "orch-launch-acc-opencode-eligible-key", "on_click")(null, f.cx);
  const launch = f.commands.at(-1);
  assert.equal(launch.command, "tab.new");
  assert.equal(launch.args.argv[launch.args.argv.indexOf("--account") + 1], key.id);
});

test("opening an empty custom model list fetches through that key and refreshes the other rows", async () => {
  const f = await fixture({ view: "settings", machine: "vps" });
  const provider = { id: "custom-api", label: "Custom API", base_url: "https://api.example.test/v1" };
  const keys = [1, 2].map((n) => ({ id: `custom-${n}`, label: `Custom ${n}`, enabled: true }));
  const accounts = keys.map((key) => ({ ...key, provider: provider.id, harness: "opencode",
    share_models: true, allow_herdr: false, enabled_models: [], catalog_models: [] }));
  f.view.extraAPIKeyProviders = [provider];
  f.view.customAPIModelDiscovery = true;
  f.view.apiKeyConfigs[provider.id] = { keys, share_models: true };
  f.view.ensureAPIKeyForm(provider.id, "shared", provider.label);
  f.view.ensureAPIModelInput(provider.id);
  f.view.accounts = accounts;
  f.view.refreshHindsightStatus = () => {};
  const model = { id: "custom-api/vendor/Exact:tag" };
  const commands = [];
  f.stubs.status = (on, args) => {
    assert.equal(on, "vps");
    commands.push(Array.from(args));
    if (args[0] === "api-keys") return ok({ models: 1 });
    return ok({ accounts: accounts.map((a) => ({ ...a, catalog_models: [model] })) });
  };
  const row = () => f.view.renderAPIKeyRow({}, provider.id, "shared", keys[1]);
  eventFor(row(), "settings-acc-models-custom-2", "on_click")(null, f.cx);
  assert.ok(findNode(row(), "settings-model-id-custom-api"), "manual entry stays available during discovery");
  await f.tasks.at(-1);
  assert.deepEqual(commands[0], ["api-keys", provider.id, "models", "custom-2"]);
  assert.ok(f.view.accounts.every((a) => a.catalog_models[0].id === model.id && !a.allow_herdr && !a.enabled_models.length));
  assert.ok(findNode(row(), "settings-acc-models-custom-2").items.includes("Shared models 0/1"));

  f.stubs.status = (_on, args) => {
    commands.push(Array.from(args));
    return { code: 1, stderr: "catalog temporarily unavailable", stdout: "" };
  };
  expandAPIKeyCard(f.view, f.cx, provider.id);
  const card = f.view.renderAPIKeyCard({}, (id) => element(id), provider.id, "shared");
  eventFor(card, "custom-api-catalog-refresh", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.deepEqual(commands.at(-1), ["api-keys", provider.id, "models"]);
  assert.match(f.view.apiKeyErrors[provider.id], /catalog temporarily unavailable/);
  assert.equal(f.view.accounts[0].catalog_models[0].id, model.id);
  assert.ok(findNode(row(), "settings-model-add-custom-api"), "manual entry stays available on error");
});

test("Accounts can create an empty provider card on the selected machine", async () => {
  const f = await fixture({ view: "settings", machine: "vps" });
  f.view.customAPIProviderName.set_value("Custom API");
  f.view.customAPIProviderBaseURL.set_value("https://api.example.test/v1");
  f.stubs.status = (_on, args) => {
    if (args[1] === "add-provider") return ok({
      provider: { id: "custom-api", label: "Custom API", base_url: "https://api.example.test/v1" },
      config: { keys: [], share_models: true },
    });
    return ok({});
  };
  f.view.addCustomAPIProvider(f.cx);
  await f.tasks.at(-1);
  const addCall = f.calls.find((call) => call.args?.includes("add-provider"));
  assert.equal(addCall?.on, "vps");
  assert.deepEqual(Array.from(addCall.args.slice(-4)),
    ["api-keys", "add-provider", "--label=Custom API", "--base-url=https://api.example.test/v1"]);
  assert.ok(!f.calls.some((call) => call.command === "mktemp"));
  assert.equal(f.view.apiKeyConfigs["custom-api"].keys.length, 0);
  assert.ok(f.view.apiKeyForms["custom-api-shared"]);
  assert.equal(f.view.extraAPIKeyProviders[0].label, "Custom API");
  assert.equal(f.view.customAPIProviderName.value(), "");
});

test("manual provider model IDs use the CLI and refresh Accounts and Hindsight catalogs", async () => {
  const f = await fixture({ view: "settings", machine: "vps" });
  f.view.showRemoteSetupHint = () => false;
  const provider = { id: "custom-api", label: "Custom API", base_url: "https://api.example.test/v1" };
  f.view.extraAPIKeyProviders = [provider];
  let modelID = "  vendor/raw-model  ";
  f.view.customAPIModelInputs = new Map([[provider.id, { value: () => modelID, set_value: (value) => { modelID = value; } }]]);
  let hindsightRefresh = false;
  f.view.hsPriority.readRuntime = async () => {};
  f.view.refreshHindsightStatus = (_cx, forceModels) => { hindsightRefresh = forceModels; };
  f.stubs.status = (_on, args) => {
    if (args[0] === "api-keys" && args[2] === "add-model") return ok({});
    if (args[0] === "status") return ok({ accounts: [] });
    return ok({});
  };
  f.view.addAPIKeyModel(f.cx, provider.id);
  await f.tasks.at(-1);
  assert.ok(f.calls.some((call) => call.args?.includes("--id=vendor/raw-model")));
  assert.ok(hindsightRefresh, f.view.apiKeyErrors[provider.id] || "Hindsight catalog was not refreshed");
  assert.equal(modelID, "");
});

test("Google AI Studio is discovered and refreshes the new key's model catalog", async () => {
  const f = await fixture({ view: "settings" });
  const google = { id: "google-ai-studio", label: "Google AI Studio" };
  const key = { id: "gai-1", enabled: true };
  const account = { ...key, provider: google.id, harness: "opencode", catalog_models: [{ id: "google/gemini-text" }] };
  f.stubs.status = (_on, args) => {
    if (args[1] === "providers") return ok({ providers: [google] });
    if (args[2] === "models") return ok({ models: 1 });
    if (args[0] === "status") return ok({ accounts: [account] });
    return ok({ keys: [] });
  };
  f.view.refreshAPIKeyConfigs(f.cx);
  await f.tasks.at(-1);
  assert.ok(f.view.apiKeyForms["google-ai-studio-shared"]);
  expandAPIKeyCard(f.view, f.cx, google.id);
  assert.ok(findNode(f.view.renderAPIKeyCard({}, (id) => element(id), google.id, "shared"), "google-ai-studio-catalog-refresh"));

  f.view.hsPriority.readRuntime = async () => {};
  let refreshedHindsight = false;
  f.view.refreshHindsightStatus = (_cx, forceModels) => { refreshedHindsight = forceModels; };
  f.view.updateAPIKeys(f.cx, google.id, async () => ({ keys: [key], added: key }));
  await f.tasks.at(-1);
  assert.ok(f.calls.some((c) => c.args?.join(" ") === "api-keys google-ai-studio models gai-1"));
  assert.equal(f.view.accounts[0].catalog_models[0].id, "google/gemini-text");
  assert.equal(f.view.apiKeyConfigs[google.id].keys[0].id, key.id);
  assert.ok(refreshedHindsight);
});

test("API key note controls save and clear only the selected account's display note", async () => {
  const f = await fixture({ view: "settings" });
  let value = "";
  f.view.apiKeyNoteInput = { set_value: (text) => { value = text; }, value: () => value };
  let routingRefreshes = 0;
  f.view.hsPriority.readRuntime = async () => { routingRefreshes++; };
  f.view.refreshHindsightStatus = () => { routingRefreshes++; };
  for (const [provider, scope, id] of [
    ["openrouter", "shared", "or-1"],
    ["openrouter", "override", "or-2"],
    ["google-ai-studio", "shared", "gai-1"],
    ["typesafe", "shared", "ts-1"],
    ["typesafe", "override", "ts-2"],
  ]) {
    let key = { id, label: id, enabled: true };
    const renderRow = () => f.view.renderAPIKeyRow({}, provider, scope, key);
    const set = ["api-keys", provider, "set", id];
    f.stubs.status = (_on, args) => {
      assert.deepEqual(Array.from(args.slice(0, 4)), set);
      assert.equal(args.includes("--override"), scope === "override");
      key = { ...key, note: args[4].slice("--note=".length) };
      return ok(scope === "override" ? { override_keys: [key] } : { keys: [key] });
    };
    const rowID = `${provider}-${scope}-${id}`;
    eventFor(renderRow(), `api-key-note-${rowID}`, "on_click")(null, f.cx);
    value = "  Владелец · owner@example.test  ";
    eventFor(renderRow(), `api-key-note-save-${rowID}`, "on_click")(null, f.cx);
    await f.tasks.at(-1);
    assert.equal(f.view.apiKeyErrors[provider], "");
    assert.equal(f.view.editingAPIKeyNote, null);
    assert.equal(findNode(renderRow(), `api-key-note-text-${rowID}`).items[0], "Note: Владелец · owner@example.test");
    eventFor(renderRow(), `api-key-note-${rowID}`, "on_click")(null, f.cx);
    assert.equal(value, key.note);
    eventFor(renderRow(), `api-key-note-clear-${rowID}`, "on_click")(null, f.cx);
    await f.tasks.at(-1);
    assert.equal(key.note, "");
    assert.equal(findNode(renderRow(), `api-key-note-text-${rowID}`), undefined);
  }
  assert.equal(f.calls.length, 10);
  assert.equal(routingRefreshes, 0);
  assert.equal(f.commands.length, 0);
  assert.equal(findNode(f.view.renderAPIKeyRow({}, "other-provider", "shared", { id: "other-1" }), "api-key-note-other-provider-shared-other-1"), undefined);
});

test("Google project editor saves and clears only the quota project, and shows active model cooldowns", async () => {
  const f = await fixture({ view: "settings" });
  const now = Date.now();
  const key = { id: "gai-1", enabled: true, quota_project: "old-project" };
  f.view.accounts = [{ id: key.id, model_cooldowns: {
    "google/gemini-2.5-pro": { reset_time: new Date(now + 60000).toISOString(), reason: "rate limit" },
    "google/gemini-expired": { reset_time: new Date(now - 60000).toISOString(), reason: "old" },
  } }];
  let command;
  f.view.updateAPIKeys = (_cx, provider, update) => {
    assert.equal(provider, "google-ai-studio");
    command = update();
  };
  f.view.target.pool = async (args) => { f.calls.push({ args }); return {}; };
  f.view.editQuotaProject(f.cx, key);
  f.view.quotaProjectInput.set_value(" new-project ");
  f.view.saveQuotaProject(f.cx, key);
  await command;
  assert.deepEqual(Array.from(f.calls.at(-1).args), ["api-keys", "google-ai-studio", "set", "gai-1", "--quota-project=new-project"]);
  f.view.saveQuotaProject(f.cx, key, true);
  await command;
  assert.deepEqual(Array.from(f.calls.at(-1).args), ["api-keys", "google-ai-studio", "set", "gai-1", "--quota-project="]);

  const row = f.view.renderAPIKeyRow({}, "google-ai-studio", "shared", key);
  assert.ok(findNode(row, "api-key-project-google-ai-studio-shared-gai-1"));
  const cooldown = findNode(row, "api-key-cooldowns-google-ai-studio-shared-gai-1");
  assert.ok(cooldown);
  assert.ok(cooldown.items.some((text) => text.includes("gemini-2.5-pro")));
  assert.ok(!cooldown.items.some((text) => text.includes("gemini-expired")));
  assert.equal(findNode(f.view.renderAPIKeyRow({}, "openrouter", "shared", { id: "or-1" }), "api-key-project-openrouter-shared-or-1"), undefined);
});

test("Google API keys distinguish observed project limits from local activity", async () => {
  const f = await fixture({ view: "settings" });
  const key = { id: "gai-1", enabled: true };
  const model = { model: "gemini-text", observed_limits: { rpd: 20 }, local_usage: { rpd: 4, tpd: 150 } };
  f.view.accounts = [{ id: key.id, quota_usage: [{ local_usage: { rpd: 7 } }, model] }];
  const quota = () => findNode(f.view.renderAPIKeyRow({}, "google-ai-studio", "shared", key), "api-key-cooldowns-google-ai-studio-shared-gai-1");
  assert.ok(quota().items.some((line) => line.includes("gemini-text · Google limit 20 RPD · Pool 4 RPD, 150 TPD")));
  model.reset_time = new Date(Date.now() + 7200000).toISOString();
  model.reason = "Google AI Studio Free Tier RPD limit 20";
  assert.ok(quota().items.some((line) => line.includes("gemini-text · Free Tier RPD limit 20 · resets in")));
  model.reset_time = new Date(Date.now() - 60000).toISOString();
  assert.ok(!quota().items.some((line) => line.includes("resets in")));
  f.view.accounts = [{ id: key.id, model_cooldowns: { "google/gemini-text": { reset_time: "", reason: "quota state unavailable" } } }];
  assert.ok(quota().items.includes("quota state unavailable"));
  f.view.accounts[0].model_cooldowns["google/gemini-text"] = {
    reset_time: new Date(Date.now() + 20000).toISOString(), reason: "temporarily unavailable (503)",
  };
  assert.ok(quota().items.some((line) => /503\) · resets in \d+s/.test(line)));
});

test("shared provider cooldowns format active resets, hide expired rows, and deduplicate unscheduled errors", async () => {
  const f = await fixture({ view: "settings" });
  const provider = "openrouter";
  const reset = new Date(Date.now() + 80 * 60000).toISOString();
  const key = { id: "or-1", enabled: true };
  f.view.accounts = [{ id: key.id, provider, model_cooldowns: {
    "openrouter/vendor/model": { reset_time: reset, reason: "rate limit" },
    "openrouter/expired": { reset_time: new Date(Date.now() - 60000).toISOString(), reason: "old" },
    "openrouter/error-a": { reset_time: "", reason: "Cooldown state unavailable" },
    "openrouter/error-b": { reset_time: "", reason: "Cooldown state unavailable" },
    "other/model": { reset_time: new Date(Date.now() + 60000).toISOString(), reason: "other" },
  } }];
  const cooldown = findNode(f.view.renderAPIKeyRow({}, provider, "shared", key),
    "api-key-cooldowns-openrouter-shared-or-1");
  assert.ok(cooldown);
  assert.match(cooldown.tooltipText, /vendor\/model · rate limit · resets in \d+h \d+m \(\d\d:\d\d:\d\d\)/);
  assert.doesNotMatch(cooldown.tooltipText, /openrouter\/vendor\/model|T\d\d:/);
  assert.match(cooldown.tooltipText, /other\/model · other/);
  assert.doesNotMatch(cooldown.tooltipText, /expired|· old/);
  assert.equal((cooldown.tooltipText.match(/Cooldown state unavailable/g) ?? []).length, 1);
});

test("Google project editor rejects invalid input before the CLI and keeps failed saves editable", async () => {
  const f = await fixture({ view: "settings" });
  const key = { id: "gai-1", enabled: true, quota_project: "old-project" };
  f.view.apiKeyConfigs["google-ai-studio"] = { keys: [key] };
  const focusCx = { ...f.cx, timer: { after: (_delay, callback) => callback() } };
  f.view.editQuotaProject(focusCx, key);
  assert.equal(f.view.quotaProjectInput.focused, true);

  f.view.quotaProjectInput.set_value("AIzaSyFakeSecretValue1234567890");
  const callsBefore = f.calls.length;
  f.view.saveQuotaProject(f.cx, key);
  assert.equal(f.calls.length, callsBefore);
  assert.equal(f.view.editingQuotaProjectId, key.id);
  assert.equal(f.view.quotaProjectInput.value(), "AIzaSyFakeSecretValue1234567890");
  assert.equal(f.view.apiKeyErrors["google-ai-studio"].includes("AIza"), false);

  f.view.apiKeyBusy = true;
  f.view.quotaProjectInput.set_value("valid-project");
  f.view.saveQuotaProject(f.cx, key);
  assert.equal(f.view.editingQuotaProjectId, key.id);
  assert.equal(f.calls.length, callsBefore);
  f.view.apiKeyBusy = false;

  f.view.target.pool = async (args) => {
    f.calls.push({ args });
    throw new Error("fixture CLI failure");
  };
  f.view.quotaProjectInput.handlers.submit(null, f.cx);
  await f.tasks.at(-1);
  assert.deepEqual(Array.from(f.calls.at(-1).args), ["api-keys", "google-ai-studio", "set", "gai-1", "--quota-project=valid-project"]);
  assert.equal(f.view.editingQuotaProjectId, key.id);
  assert.equal(f.view.quotaProjectInput.value(), "valid-project");
  assert.match(f.view.apiKeyErrors["google-ai-studio"], /fixture CLI failure/);
});

test("shared OpenRouter and Google key rows separate notes and delete from routing controls", async () => {
  const { view } = await fixture({ view: "settings" });
  view.apiKeyConfigs["google-ai-studio"] = { supports_pool_modes: true };
  for (const [provider, id] of [["openrouter", "or-1"], ["google-ai-studio", "gai-1"]]) {
    const row = view.renderAPIKeyRow({}, provider, "shared", { id, enabled: true, allow_herdr: true, note: "Work account" },
      new Map([[id, { successes: 12345, errors: 6789, rate_limits: 100 }]]));
    const rowID = `${provider}-shared-${id}`;
    const identity = findNode(row, `api-key-identity-${rowID}`);
    const routing = findNode(row, `api-key-routing-${rowID}`);
    for (const action of ["copy", "note", "del"]) {
      assert.ok(findNode(identity, `api-key-${action}-${rowID}`));
      assert.ok(!findNode(routing, `api-key-${action}-${rowID}`));
    }
    const routingActions = provider === "google-ai-studio" ? ["herdr", "hindsight", "px-pop"] : ["chk", "hindsight", "px-pop"];
    for (const action of routingActions) {
      const actionID = action === "herdr" ? `api-key-herdr-${provider}-${id}` : `api-key-${action}-${rowID}`;
      assert.ok(findNode(routing, actionID), `${provider} ${action}`);
      assert.equal(findNode(identity, `api-key-${action}-${rowID}`), undefined);
    }
    if (provider === "google-ai-studio") {
      assert.equal(findNode(row, `api-key-chk-${id}`), undefined);
    }
    assert.ok(findNode(routing, `settings-acc-models-${id}`));
  }
});

test("Google AI Studio segmented Herdr control reflects apiKeyConfigs truth, stable indicators, and plain tooltips", async () => {
  const f = await fixture({ view: "settings" });
  const keys = [
    { id: "gai-pool", label: "Pool Key", allow_herdr: true, manual_only: false, enabled: true },
    { id: "gai-sep", label: "Sep Key", allow_herdr: true, manual_only: true, enabled: false },
    { id: "gai-off", label: "Off Key", allow_herdr: false, manual_only: true, enabled: true },
  ];
  // Stale status accounts must not override apiKeyConfigs.
  f.view.accounts = [
    { id: "gai-pool", provider: "google-ai-studio", harness: "opencode", allow_herdr: false },
    { id: "gai-sep", provider: "google-ai-studio", harness: "opencode", allow_herdr: false, model_cooldowns: { "google/gemini-2.5-pro": { reset_time: new Date(Date.now() + 60000).toISOString(), reason: "rate limit" } } },
    { id: "gai-off", provider: "google-ai-studio", harness: "opencode", allow_herdr: true },
  ];
  f.view.apiKeyConfigs["google-ai-studio"] = { keys, supports_pool_modes: true };

  const expected = [
    [keys[0], "pool"],
    [keys[1], "separate"],
    [keys[2], "off"],
  ];
  for (const [key, activeMode] of expected) {
    const row = f.view.renderAPIKeyRow({}, "google-ai-studio", "shared", key);
    for (const mode of ["pool", "separate", "off"]) {
      const seg = findNode(row, `api-key-pool-google-ai-studio-${key.id}-${mode}`);
      assert.ok(seg, `${key.id} missing segment ${mode}`);
      assert.equal(seg.items.length, 2, "fixed check slot keeps segment width stable");
      assert.equal(hasText(seg, "✓"), mode === activeMode, `${key.id} indicator on ${mode}`);
    }
    assert.match(findNode(row, `api-key-pool-google-ai-studio-${key.id}-pool`).tooltipText, /JEV and automatic routing/i);
    assert.match(findNode(row, `api-key-pool-google-ai-studio-${key.id}-separate`).tooltipText, /Manual only · skipped by JEV and Auto\. Pick this key in OpenCode Orchestrator\./);
    assert.match(findNode(row, `api-key-pool-google-ai-studio-${key.id}-off`).tooltipText, /unavailable to Herdr/i);
    const hindsightTip = findNode(row, `api-key-hindsight-google-ai-studio-shared-${key.id}`).tooltipText;
    assert.match(hindsightTip, /independently of Herdr.*same Google project quota/i);
  }
  const cooldownTip = findNode(f.view.renderAPIKeyRow({}, "google-ai-studio", "shared", keys[1]), "api-key-cooldowns-google-ai-studio-shared-gai-sep").tooltipText;
  assert.match(cooldownTip, /other clients.*may not be reflected/i);

  // Other providers keep the binary Herdr checkbox.
  const orRow = f.view.renderAPIKeyRow({}, "openrouter", "shared", { id: "or-1", enabled: true, allow_herdr: true });
  assert.ok(findNode(orRow, "api-key-chk-openrouter-shared-or-1"));
  assert.equal(findNode(orRow, "api-key-herdr-openrouter-shared-or-1"), undefined);
});

test("Google AI Studio card places compact dot filters under input with concise hint and empty states", async () => {
  const f = await fixture({ view: "settings" });
  const google = { id: "google-ai-studio", label: "Google AI Studio" };
  f.view.extraAPIKeyProviders = [google];
  f.view.ensureAPIKeyForm(google.id, "shared", google.label);

  const renderCard = () => f.view.renderAPIKeyCard({}, (id) => element(id), google.id, "shared");

  // Unloaded state before initial api-keys list completes.
  let card = expandAPIKeyCard(f.view, f.cx, google.id);
  assert.ok(findNode(card, "google-ai-studio-empty"));
  assert.equal(findNode(card, "google-ai-studio-pool-filters"), undefined);

  // An enabled empty provider has no pool switch or paused-state hint.
  f.view.apiKeyConfigs[google.id] = { keys: [], supports_pool_modes: true, pool_herdr_enabled: true };
  card = renderCard();
  assert.equal(findNode(card, "google-ai-studio-pool-hint"), undefined);
  assert.equal(findNode(card, "google-ai-studio-pool-herdr"), undefined);

  // A paused empty provider keeps the preference visible as one short hint.
  f.view.apiKeyConfigs[google.id] = { keys: [], supports_pool_modes: true, pool_herdr_enabled: false };
  card = renderCard();
  assert.ok(findNode(card, "google-ai-studio-empty"));
  assert.ok(containsText(findNode(card, "google-ai-studio-pool-hint"), "Herdr paused for Pool"));
  assert.equal(findNode(card, "google-ai-studio-pool-herdr"), undefined);
  assert.equal(findNode(card, "google-ai-studio-pool-filters"), undefined);

  // Non-empty counts, mode dots, and filtering.
  f.view.apiKeyConfigs[google.id] = {
    supports_pool_modes: true,
    keys: [
      { id: "gai-1", label: "G1", allow_herdr: true, manual_only: false, enabled: true },
      { id: "gai-2", label: "G2", allow_herdr: true, enabled: true },
      { id: "gai-3", label: "G3", allow_herdr: true, manual_only: true, enabled: false },
    ],
  };
  card = renderCard();
  const filterBar = findNode(card, "google-ai-studio-pool-filters");
  assert.ok(filterBar.styles.has("flex_wrap"));
  assert.ok(findNode(filterBar, "google-ai-studio-pool-hint"));
  assert.ok(hasText(findNode(filterBar, "google-ai-studio-filter-all"), "All (3)"));
  for (const [mode, count] of [["pool", 2], ["separate", 1], ["off", 0]]) {
    const pill = findNode(filterBar, `google-ai-studio-filter-${mode}`);
    assert.ok(hasText(pill, `${mode[0].toUpperCase()}${mode.slice(1)} (${count})`));
    assert.ok(pill.items.some((item) => item?.styles?.has("rounded_full")), `${mode} filter includes mode dot`);
  }
  assert.ok(findNode(card, "api-key-google-ai-studio-shared-gai-1"));
  assert.ok(findNode(card, "api-key-google-ai-studio-shared-gai-2"));
  assert.ok(findNode(card, "api-key-google-ai-studio-shared-gai-3"));

  eventFor(card, "google-ai-studio-filter-pool", "on_click")(null, f.cx);
  card = renderCard();
  assert.ok(findNode(card, "api-key-google-ai-studio-shared-gai-1"));
  assert.ok(findNode(card, "api-key-google-ai-studio-shared-gai-2"));
  assert.equal(findNode(card, "api-key-google-ai-studio-shared-gai-3"), undefined);

  eventFor(card, "google-ai-studio-filter-separate", "on_click")(null, f.cx);
  card = renderCard();
  assert.equal(findNode(card, "api-key-google-ai-studio-shared-gai-1"), undefined);
  assert.ok(findNode(card, "api-key-google-ai-studio-shared-gai-3"));

  eventFor(card, "google-ai-studio-filter-off", "on_click")(null, f.cx);
  card = renderCard();
  assert.equal(findNode(card, "api-key-google-ai-studio-shared-gai-1"), undefined);
  assert.equal(findNode(card, "api-key-google-ai-studio-shared-gai-3"), undefined);
  assert.ok(findNode(card, "google-ai-studio-filter-empty"));
  eventFor(card, "google-ai-studio-filter-reset", "on_click")(null, f.cx);
  card = renderCard();
  assert.ok(findNode(card, "api-key-google-ai-studio-shared-gai-1"));
  assert.ok(findNode(card, "api-key-google-ai-studio-shared-gai-3"));
});

test("API-key card scopes collapse independently and skip hidden controls and rows", async () => {
  const f = await fixture({ view: "settings" });
  const provider = "openrouter";
  f.view.apiKeyConfigs[provider] = {
    keys: [{ id: "shared-key", label: "Shared", key_masked: "••42", pool_mode: "pool", enabled: true, allow_herdr: true }],
    override_keys: [{ id: "service-key", label: "Service", key_masked: "••19", enabled: true }],
    override_enabled: false,
    share_models: true,
    supports_pool_modes: true,
    pool_herdr_enabled: true,
  };
  f.view.ensureAPIKeyForm(provider, "shared", "OpenRouter");
  f.view.ensureAPIKeyForm(provider, "override", "OpenRouter");
  f.view.apiKeyErrors[provider] = "synthetic refresh error";
  const render = (scope) => f.view.renderAPIKeyCard({}, (id) => element(id), provider, scope,
    scope === "override" ? { source: "runtime", keys: [{ label: "Selected", key_masked: "••42" }] } : null);
  let shared = render("shared");
  let override = render("override");
  const sharedHeader = findNode(shared, "api-key-card-toggle-openrouter-shared");
  assert.ok(sharedHeader);
  assert.ok(sharedHeader.styles.has("tab_index") && sharedHeader.styles.has("role"),
    "the disclosure header is a focusable GPUI button for native Enter/Space activation");
  assert.ok(hasText(shared, "OpenRouter (1)"));
  assert.ok(hasText(shared, "synthetic refresh error"), "errors stay visible while collapsed");
  assert.equal(findNode(shared, "api-key-openrouter-shared-shared-key"), undefined);
  assert.equal(findNode(shared, "openrouter-share-models"), undefined, "model controls are omitted while collapsed");
  assert.equal(findNode(override, "api-key-openrouter-override-service-key"), undefined);
  assert.equal(hasText(override, "Selected · ••42"), false,
    "service-only selected key badges are omitted while collapsed");

  eventFor(shared, "api-key-card-toggle-openrouter-shared", "on_click")(null, f.cx);
  f.built.length = 0;
  shared = render("shared");
  assert.ok(findNode(shared, "api-key-openrouter-shared-shared-key"));
  assert.ok(findNode(shared, "openrouter-share-models"));
  assert.equal(f.built.filter((node) => node.key === "openrouter-pool-herdr").length, 1,
    "the shared provider Pool checkbox is constructed once, even when expanded");
  assert.equal(findNode(shared, "api-key-openrouter-override-service-key"), undefined,
    "opening shared keys does not open service scope");
  eventFor(override, "api-key-card-toggle-openrouter-override", "on_click")(null, f.cx);
  override = render("override");
  assert.equal(f.view.apiKeyCardExpanded["openrouter:shared"], true,
    "expanding a second scope leaves the first scope open");
  eventFor(shared, "api-key-card-toggle-openrouter-shared", "on_click")(null, f.cx);
  assert.equal(f.view.apiKeyCardExpanded["openrouter:shared"], false, "the single GPUI click action folds the section");
  assert.equal(f.view.apiKeyCardExpanded["openrouter:override"], true,
    "folding the shared scope leaves the override scope open");
  assert.ok(findNode(override, "api-key-openrouter-override-service-key"));
  assert.ok(hasText(override, "Selected · ••42"), "expanded service scope restores its selected key details");
  assert.equal(findNode(override, "api-key-herdr-openrouter-override-service-key"), undefined,
    "service-only key scopes do not gain another Herdr control");

  const empty = "custom-empty";
  f.view.extraAPIKeyProviders = [{ id: empty, label: "Empty provider" }];
  f.view.apiKeyConfigs[empty] = { keys: [], supports_pool_modes: true, pool_herdr_enabled: false };
  f.view.ensureAPIKeyForm(empty, "shared", "Empty provider");
  const emptyCard = f.view.renderAPIKeyCard({}, (id) => element(id), empty, "shared");
  assert.ok(findNode(emptyCard, `api-key-expand-add-${empty}-shared`), "empty providers keep a one-click add affordance in the header");
  assert.ok(hasText(emptyCard, "Herdr paused for Pool"), "paused hint stays visible without a Pool checkbox at zero members");
  assert.equal(findNode(emptyCard, `${empty}-pool-herdr`), undefined);

  const reopened = await fixture({ view: "settings" });
  assert.equal(reopened.view.apiKeyCardExpanded["openrouter:shared"], undefined,
    "reopening Settings resets all provider scopes to collapsed");
});

test("shared provider Pool controls keep filters, actions, and add choices provider scoped", async () => {
  const f = await fixture({ view: "settings" });
  const custom = "custom-acme-12345678";
  const rows = {
    openrouter: [{ id: "same-key", allow_herdr: true, enabled: true }],
    [custom]: [{ id: "same-key", allow_herdr: true, manual_only: true, enabled: true }],
  };
  f.view.extraAPIKeyProviders = [{ id: custom, label: "Acme", base_url: "https://api.acme.test/v1" }];
  f.view.apiKeyPoolFilters[custom] = "all";
  for (const provider of ["openrouter", custom]) {
    f.view.apiKeyConfigs[provider] = { keys: rows[provider], supports_pool_modes: true };
    f.view.ensureAPIKeyForm(provider, "shared", provider);
  }
  const card = (provider) => f.view.renderAPIKeyCard({}, (id) => element(id), provider, "shared");
  expandAPIKeyCard(f.view, f.cx, "openrouter");
  expandAPIKeyCard(f.view, f.cx, custom);
  const render = () => element("provider-cards").children([card("openrouter"), card(custom)]);
  let tree = render();
  assert.ok(findNode(tree, "api-key-pool-openrouter-same-key-pool"));
  assert.ok(findNode(tree, `api-key-pool-${custom}-same-key-separate`));
  assert.ok(findNode(tree, "api-key-openrouter-shared-same-key"));
  assert.ok(findNode(tree, `api-key-${custom}-shared-same-key`));
  assert.ok(containsText(findNode(tree, "openrouter-pool-hint"), "Separate is manual only"));
  assert.equal(containsText(findNode(tree, "openrouter-pool-hint"), "New Pool keys follow this setting"), false,
    "older mode-aware backends do not imply that a Pool preference switch exists");
  assert.equal(findNode(tree, "openrouter-pool-herdr"), undefined);
  assert.ok(hasText(findNode(tree, "openrouter-filter-pool"), "Pool (1)"));
  assert.ok(hasText(findNode(tree, `${custom}-filter-separate`), "Separate (1)"));

  eventFor(tree, "openrouter-filter-separate", "on_click")(null, f.cx);
  tree = render();
  assert.ok(findNode(tree, "openrouter-filter-empty"));
  assert.ok(findNode(tree, `api-key-${custom}-shared-same-key`), "custom provider filter remains independent");
  eventFor(tree, "openrouter-filter-all", "on_click")(null, f.cx);
  tree = render();

  const writes = [];
  const pending = [];
  f.view.updateAPIKeys = (_cx, provider, update, options) => {
    writes.push({ provider, options });
    pending.push(Promise.resolve().then(update).then((result) => {
      options?.onSuccess?.(result);
      return result;
    }));
  };
  f.view.target.pool = async (args) => { writes.push({ args: [...args] }); return {}; };
  tree = render();
  eventFor(tree, "api-key-pool-openrouter-same-key-separate", "on_click")(null, f.cx);
  await pending.pop();
  assert.equal(JSON.stringify(writes.slice(-2)), JSON.stringify([
    { provider: "openrouter", options: { reloadRouter: false } },
    { args: ["api-keys", "openrouter", "set", "same-key", "--pool-mode=separate"] },
  ]));

  const form = f.view.apiKeyForms[`${custom}-shared`];
  f.view.apiKeyConfigs[custom].keys = [];
  f.view.apiKeyPoolFilters[custom] = "off";
  form.input.set_value("fixture-only-custom-key");
  tree = render();
  eventFor(tree, `${custom}-shared-api-key-menu`, "on_open_change")(true, f.cx);
  const settings = f.view.render(f.cx);
  eventFor(settings, "usage-settings-dialog", "on_key_down")({ key: "escape" }, { ...f.cx, stop_propagation() {} });
  assert.equal(f.view.apiKeyAddMenus[custom], undefined);
  tree = render();
  eventFor(tree, `${custom}-shared-api-key-menu`, "on_open_change")(true, f.cx);
  eventFor(render(), `${custom}-shared-api-key-add-separate`, "on_click")(null, f.cx);
  await pending.pop();
  const addArgs = writes.findLast((entry) => entry.args?.[2] === "add")?.args;
  assert.ok(addArgs.includes("--pool-mode=separate"));
  assert.ok(!addArgs.some((arg) => arg.startsWith("--enabled=")));
  assert.equal(f.view.apiKeyPoolFilters[custom], "all");
  assert.equal(f.view.apiKeyPoolFilters.openrouter, "all");

  f.view.apiKeyConfigs[custom].keys = [];
  f.view.apiKeyPoolFilters[custom] = "off";
  form.input.set_value("fixture-only-custom-key");
  form.input.handlers.submit(null, f.cx);
  await pending.pop();
  const enterArgs = writes.findLast((entry) => entry.args?.[2] === "add")?.args;
  assert.ok(enterArgs.includes("--pool-mode=pool"));
  assert.equal(f.view.apiKeyPoolFilters[custom], "all");
});

test("Google pool mode clicks update atomically without router reload, respect busy/errors, and keep Hindsight independent", async () => {
  const f = await fixture({ view: "settings" });
  const google = { id: "google-ai-studio", label: "Google AI Studio" };
  f.view.extraAPIKeyProviders = [google];
  f.view.ensureAPIKeyForm(google.id, "shared", google.label);
  let keys = [
    { id: "gai-1", label: "G1", allow_herdr: true, manual_only: false, enabled: true, note: "owner", quota_project: "proj-a", pending: true, proxy_id: "px-1" },
    { id: "gai-2", label: "G2", allow_herdr: false, enabled: false },
  ];
  f.view.apiKeyConfigs[google.id] = { keys, supports_pool_modes: true };
  let runtimeReloads = 0;
  let hindsightRefreshes = 0;
  f.view.hsPriority.readRuntime = async () => { runtimeReloads++; };
  f.view.refreshHindsightStatus = () => { hindsightRefreshes++; };

  f.stubs.status = (_on, args) => {
    if (args[0] === "api-keys" && args[1] === "google-ai-studio" && args[2] === "set") {
      const id = args[3];
      const flag = args[4];
      keys = keys.map((k) => {
        if (k.id !== id) return k;
        if (flag === "--pool-mode=pool") return { ...k, allow_herdr: true, manual_only: false };
        if (flag === "--pool-mode=separate") return { ...k, allow_herdr: true, manual_only: true };
        if (flag === "--pool-mode=off") return { ...k, allow_herdr: false, manual_only: false };
        if (flag.startsWith("--enabled=")) return { ...k, enabled: flag === "--enabled=true" };
        return k;
      });
      return ok({ keys, supports_pool_modes: true });
    }
    if (args[0] === "api-keys" && args[1] === "google-ai-studio" && args[2] === "list") {
      return ok({ keys, supports_pool_modes: true });
    }
    if (args[0] === "api-keys" && args[1] === "providers") return ok({ providers: [google] });
    if (args[0] === "status") return ok({ accounts: [] });
    return ok({ keys: [] });
  };

  const renderCard = () => f.view.renderAPIKeyCard({}, (id) => element(id), google.id, "shared");
  expandAPIKeyCard(f.view, f.cx, google.id);

  // Single-click Pool -> Separate: atomic set with reloadRouter: false (no sidecar restart).
  eventFor(renderCard(), "api-key-pool-google-ai-studio-gai-1-separate", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.ok(f.calls.some((c) => c.args?.join(" ") === "api-keys google-ai-studio set gai-1 --pool-mode=separate"));
  assert.equal(runtimeReloads, 0);
  assert.equal(hindsightRefreshes, 0);
  let card = renderCard();
  assert.ok(hasText(findNode(card, "google-ai-studio-filter-pool"), "Pool (0)"));
  assert.ok(hasText(findNode(card, "google-ai-studio-filter-separate"), "Separate (1)"));
  assert.ok(hasText(findNode(card, "api-key-pool-google-ai-studio-gai-1-separate"), "✓"));

  // Clicking already-active mode is a no-op.
  const callsBeforeActiveClick = f.calls.length;
  eventFor(card, "api-key-pool-google-ai-studio-gai-1-separate", "on_click")(null, f.cx);
  assert.equal(f.calls.length, callsBeforeActiveClick);

  // Hindsight checkbox remains independent of pool mode.
  eventFor(card, "api-key-hindsight-google-ai-studio-shared-gai-1", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.ok(f.calls.some((c) => c.args?.join(" ") === "api-keys google-ai-studio set gai-1 --enabled=false"));
  assert.equal(runtimeReloads, 1, "Hindsight toggle still reloads router as before");
  assert.equal(hindsightRefreshes, 1);
  card = renderCard();
  assert.ok(hasText(findNode(card, "api-key-pool-google-ai-studio-gai-1-separate"), "✓"), "pool mode unchanged by Hindsight toggle");

  // Pool mode Off preserves Hindsight enabled, Note, Project, pending, and proxy.
  eventFor(card, "api-key-pool-google-ai-studio-gai-1-off", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(runtimeReloads, 1);
  assert.equal(hindsightRefreshes, 1);
  card = renderCard();
  assert.ok(hasText(findNode(card, "api-key-pool-google-ai-studio-gai-1-off"), "✓"));
  assert.equal(f.view.apiKeyConfigs[google.id].keys[0].enabled, false);
  assert.ok(findNode(card, "api-key-note-text-google-ai-studio-shared-gai-1"));
  assert.ok(hasText(findNode(card, "api-key-project-google-ai-studio-shared-gai-1"), "proj-a"));
  assert.ok(hasText(findNode(card, "api-key-copy-google-ai-studio-shared-gai-1"), "Needs local key"));

  // Busy disables pool mode clicks.
  f.view.apiKeyBusy = true;
  const busyCard = renderCard();
  assert.equal(findNode(busyCard, "api-key-pool-google-ai-studio-gai-1-pool").events.on_click, undefined);
  const callsBeforeBusy = f.calls.length;
  f.view.setAPIKeyPoolMode(f.cx, "google-ai-studio", keys[0], "pool");
  assert.equal(f.calls.length, callsBeforeBusy);
  f.view.apiKeyBusy = false;

  // CLI failure preserves previous state and surfaces error.
  const baseStub = f.stubs.status;
  f.stubs.status = (_on, args) => args[2] === "set"
    ? { code: 1, stderr: "pool mode failed", stdout: "" }
    : baseStub(_on, args);
  eventFor(renderCard(), "api-key-pool-google-ai-studio-gai-1-pool", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.match(f.view.apiKeyErrors[google.id], /pool mode failed/);
  assert.ok(hasText(findNode(renderCard(), "api-key-pool-google-ai-studio-gai-1-off"), "✓"));
  assert.equal(f.view.apiKeyBusy, false);

  // Fresh data from refreshAPIKeyConfigs updates UI state and counts.
  keys = [
    { id: "gai-1", label: "G1", allow_herdr: true, manual_only: false, enabled: false },
    { id: "gai-2", label: "G2", allow_herdr: true, manual_only: true, enabled: true },
  ];
  f.stubs.status = baseStub;
  f.view.refreshAPIKeyConfigs(f.cx);
  await f.tasks.at(-1);
  card = renderCard();
  assert.ok(hasText(findNode(card, "google-ai-studio-filter-pool"), "Pool (1)"));
  assert.ok(hasText(findNode(card, "google-ai-studio-filter-separate"), "Separate (1)"));
  assert.ok(hasText(findNode(card, "google-ai-studio-filter-off"), "Off (0)"));
  assert.ok(hasText(findNode(card, "api-key-pool-google-ai-studio-gai-1-pool"), "✓"));
  assert.ok(hasText(findNode(card, "api-key-pool-google-ai-studio-gai-2-separate"), "✓"));

  // Adding a new Google key while filtered away from Pool resets filter to All so it is visible.
  f.view.apiKeyPoolFilters["google-ai-studio"] = "off";
  f.view.apiKeyForms["google-ai-studio-shared"].input.set_value("fixture-google-key-value");
  f.stubs.status = (_on, args) => {
    if (args[2] === "add") {
      const added = { id: "gai-3", label: "G3", allow_herdr: true, manual_only: false, enabled: true };
      keys = [...keys, added];
      return ok({ keys, added, supports_pool_modes: true });
    }
    return baseStub(_on, args);
  };
  f.view.addAPIKey(f.cx, google.id, "shared");
  await f.tasks.at(-1);
  card = renderCard();
  assert.equal(f.view.apiKeyPoolFilters["google-ai-studio"], "all");
  assert.ok(findNode(card, "api-key-google-ai-studio-shared-gai-3"));
  assert.ok(hasText(findNode(card, "api-key-pool-google-ai-studio-gai-3-pool"), "✓"));
});

test("shared Herdr switches preserve configured modes, filters, and Hindsight", async () => {
  const f = await fixture({ view: "settings" });
  const provider = "google-ai-studio";
  f.view.extraAPIKeyProviders = [{ id: provider, label: "Google AI Studio" }];
  f.view.ensureAPIKeyForm(provider, "shared", "Google AI Studio");
  let keys = [
    { id: "pool-1", pool_mode: "pool", allow_herdr: true, enabled: true },
    { id: "separate-1", pool_mode: "separate", allow_herdr: true, separate_herdr_enabled: true, enabled: true },
    { id: "off-1", pool_mode: "off", allow_herdr: false, separate_herdr_enabled: true, enabled: true },
  ];
  let poolHerdrEnabled = true;
  f.view.apiKeyConfigs[provider] = { keys, supports_pool_modes: true, pool_herdr_enabled: poolHerdrEnabled };
  let runtimeReloads = 0;
  f.view.hsPriority.readRuntime = async () => { runtimeReloads++; };
  f.view.refreshHindsightStatus = () => {};
  const config = () => ({ keys, supports_pool_modes: true, pool_herdr_enabled: poolHerdrEnabled });
  f.stubs.status = (_on, args) => {
    if (args[0] === "api-keys" && args[1] === provider && args[2] === "pool-herdr") {
      poolHerdrEnabled = args[3] === "--enabled=true";
      keys = keys.map((key) => key.pool_mode === "pool"
        ? { ...key, allow_herdr: poolHerdrEnabled } : key);
      return ok(config());
    }
    if (args[0] === "api-keys" && args[1] === provider && args[2] === "set") {
      const id = args[3];
      const flag = args[4];
      keys = keys.map((key) => {
        if (key.id !== id) return key;
        if (flag.startsWith("--separate-herdr=")) {
          const enabled = flag === "--separate-herdr=true";
          return { ...key, separate_herdr_enabled: enabled, allow_herdr: enabled };
        }
        if (flag.startsWith("--pool-mode=")) {
          const mode = flag.slice("--pool-mode=".length);
          const separateEnabled = key.separate_herdr_enabled ?? (poolHerdrEnabled || key.pool_mode !== "pool");
          return { ...key, pool_mode: mode,
            allow_herdr: mode === "off" ? false : mode === "pool" ? poolHerdrEnabled : separateEnabled,
            ...(mode === "separate" ? { separate_herdr_enabled: separateEnabled } : {}) };
        }
        return key;
      });
      return ok(config());
    }
    if (args[0] === "api-keys" && args[1] === provider && args[2] === "add") {
      const added = { id: "new-1", pool_mode: "pool", allow_herdr: poolHerdrEnabled, enabled: true };
      keys = [...keys, added];
      return ok({ ...config(), added });
    }
    if (args[0] === "api-keys" && args[1] === provider && args[2] === "list") return ok(config());
    if (args[0] === "api-keys" && args[1] === "providers") return ok({ providers: [] });
    if (args[0] === "status") return ok({ accounts: [], containers: [] });
    return ok({});
  };
  const render = () => f.view.renderAPIKeyCard({}, (id) => element(id), provider, "shared");
  expandAPIKeyCard(f.view, f.cx, provider);
  const originalUpdate = f.view.updateAPIKeys.bind(f.view);
  const updateOptions = [];
  f.view.updateAPIKeys = (cx, targetProvider, update, options) => {
    if (targetProvider === provider) updateOptions.push(options);
    return originalUpdate(cx, targetProvider, update, options);
  };

  let card = render();
  assert.ok(containsText(findNode(card, provider + "-pool-herdr"), "Herdr for Pool (1)"));
  assert.ok(containsText(findNode(card, provider + "-pool-hint"), "New Pool keys follow this setting"));
  assert.ok(containsText(findNode(card, provider + "-pool-hint"), "custom Space lists"));
  assert.equal(findNode(card, "api-key-separate-herdr-" + provider + "-pool-1"), undefined);
  assert.ok(findNode(card, "api-key-separate-herdr-" + provider + "-separate-1"));
  assert.equal(findNode(card, "api-key-separate-herdr-" + provider + "-off-1"), undefined);
  assert.equal(findNode(card, provider + "-pool-bulk"), undefined);
  assert.equal(findNode(card, provider + "-bulk-pool-confirm"), undefined);

  // The provider preference remains visible while the current filter hides every Pool row.
  eventFor(card, provider + "-filter-separate", "on_click")(null, f.cx);
  card = render();
  assert.ok(findNode(card, "api-key-" + provider + "-shared-separate-1"));
  assert.ok(containsText(findNode(card, provider + "-pool-herdr"), "Herdr for Pool (1)"));
  eventFor(card, provider + "-pool-herdr", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(updateOptions.at(-1)?.reloadRouter, false, "pool access toggle does not reload Hindsight");
  assert.ok(f.calls.some((call) => call.args?.join(" ") === "api-keys " + provider + " pool-herdr --enabled=false"));
  assert.equal(f.view.apiKeyConfigs[provider].pool_herdr_enabled, false);
  assert.equal(f.view.apiKeyConfigs[provider].keys[0].pool_mode, "pool", "pausing access preserves Pool membership");
  assert.equal(f.view.apiKeyConfigs[provider].keys[0].allow_herdr, false, "allow_herdr reports effective access");
  card = render();
  assert.ok(hasText(findNode(card, provider + "-filter-pool"), "Pool (1)"));
  assert.ok(containsText(findNode(card, provider + "-pool-hint"), "Herdr paused for Pool"));

  // The Separate checkbox writes only its preference and never changes Hindsight or mode counts.
  eventFor(card, "api-key-separate-herdr-" + provider + "-separate-1", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(updateOptions.at(-1)?.reloadRouter, false, "Separate access toggle does not reload Hindsight");
  assert.ok(f.calls.some((call) => call.args?.join(" ") ===
    "api-keys " + provider + " set separate-1 --separate-herdr=false"));
  assert.equal(f.view.apiKeyConfigs[provider].keys[1].pool_mode, "separate");
  assert.equal(f.view.apiKeyConfigs[provider].keys[1].separate_herdr_enabled, false);
  assert.equal(f.view.apiKeyConfigs[provider].keys[1].enabled, true);
  assert.ok(hasText(findNode(render(), provider + "-filter-separate"), "Separate (1)"));
  assert.equal(runtimeReloads, 0);

  // Off to Separate delegates saved preference handling to the CLI with only the mode flag.
  f.view.apiKeyPoolFilters[provider] = "all";
  eventFor(render(), "api-key-pool-" + provider + "-off-1-separate", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.ok(f.calls.some((call) => call.args?.join(" ") ===
    "api-keys " + provider + " set off-1 --pool-mode=separate --expect-pool-mode=off"));
  assert.equal(f.view.apiKeyConfigs[provider].keys[2].separate_herdr_enabled, true);

  // If a captured Separate checkbox becomes stale, the current configured mode prevents the write.
  const staleCheckbox = eventFor(render(), "api-key-separate-herdr-" + provider + "-separate-1", "on_click");
  keys = keys.map((key) => key.id === "separate-1" ? { ...key, pool_mode: "pool" } : key);
  f.view.apiKeyConfigs[provider].keys = keys;
  const callsBeforeStale = f.calls.length;
  staleCheckbox(null, f.cx);
  assert.equal(f.calls.length, callsBeforeStale);
  assert.match(f.view.apiKeyErrors[provider], /no longer Separate/);

  // Per-key mode changes remain available on paused pools and are decided by the CLI.
  f.view.apiKeyPoolFilters[provider] = "all";
  eventFor(render(), "api-key-pool-" + provider + "-pool-1-separate", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.ok(f.calls.some((call) => call.args?.join(" ") ===
    "api-keys " + provider + " set pool-1 --pool-mode=separate --expect-pool-mode=pool"));

  // Busy and error paths retain the saved provider preference.
  f.view.apiKeyConfigs[provider].keys = keys.map((key) => key.id === "pool-1"
    ? { ...key, pool_mode: "pool" } : key);
  f.view.apiKeyBusy = true;
  const busyCard = render();
  const callsBeforeBusy = f.calls.length;
  eventFor(busyCard, provider + "-pool-herdr", "on_click")(null, f.cx);
  f.view.setPoolHerdrEnabled(f.cx, provider, true);
  assert.equal(f.calls.length, callsBeforeBusy);
  f.view.apiKeyBusy = false;
  const baseStatus = f.stubs.status;
  f.stubs.status = (_on, args) => args[2] === "pool-herdr"
    ? { code: 1, stderr: "pool preference failed", stdout: "" } : baseStatus(_on, args);
  eventFor(render(), provider + "-pool-herdr", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.match(f.view.apiKeyErrors[provider], /pool preference failed/);
  assert.equal(f.view.apiKeyConfigs[provider].pool_herdr_enabled, false);

  // A new key joins configured Pool and follows the saved paused preference.
  f.stubs.status = baseStatus;
  f.view.apiKeyPoolFilters[provider] = "off";
  f.view.apiKeyForms[provider + "-shared"].input.set_value("synthetic-key-value");
  card = render();
  eventFor(card, provider + "-shared-api-key-menu", "on_open_change")(true, f.cx);
  card = render();
  assert.equal(findNode(card, provider + "-pool-hint"), undefined,
    "the add menu carries the paused hint while open to avoid a duplicate");
  assert.ok(containsText(findNode(card, provider + "-shared-api-key-menu"), "new Pool keys stay paused"));
  eventFor(card, provider + "-shared-api-key-add", "on_click")(null, f.cx);
  await f.tasks.at(-1);
  assert.equal(f.view.apiKeyPoolFilters[provider], "all");
  assert.equal(f.view.apiKeyConfigs[provider].keys.at(-1).pool_mode, "pool");
  assert.equal(f.view.apiKeyConfigs[provider].keys.at(-1).allow_herdr, false);

  // Zero configured Pool members show one paused hint and no provider checkbox.
  f.view.apiKeyConfigs[provider].keys = f.view.apiKeyConfigs[provider].keys.map((key) => ({
    ...key, pool_mode: key.pool_mode === "pool" ? "off" : key.pool_mode,
  }));
  card = render();
  assert.equal(findNode(card, provider + "-pool-herdr"), undefined);
  assert.ok(containsText(findNode(card, provider + "-pool-hint"), "Herdr paused for Pool"));
  assert.equal(findNode(card, provider + "-pool-hint").items.length, 1, "paused status appears once");
  assert.equal(containsText(card, "new Pool keys stay paused"), true);

  // Older binaries retain the per-key mode selector without any new Herdr switches.
  f.view.apiKeyConfigs[provider] = {
    keys: [{ id: "old-separate", allow_herdr: true, manual_only: true }],
    supports_pool_modes: true,
  };
  card = render();
  assert.ok(findNode(card, "api-key-pool-" + provider + "-old-separate-separate"));
  assert.equal(findNode(card, provider + "-pool-herdr"), undefined);
  assert.equal(findNode(card, "api-key-separate-herdr-" + provider + "-old-separate"), undefined);
  assert.equal(findNode(card, provider + "-pool-bulk"), undefined);

  // OpenRouter and registered OpenAI-compatible providers use the same supported controls.
  const custom = "custom-acme-12345678";
  f.view.extraAPIKeyProviders.push({ id: custom, label: "Acme" });
  for (const sharedProvider of ["openrouter", custom]) {
    f.view.ensureAPIKeyForm(sharedProvider, "shared", sharedProvider);
    f.view.apiKeyConfigs[sharedProvider] = {
      keys: [
        { id: "pool-key", pool_mode: "pool", allow_herdr: true },
        { id: "separate-key", pool_mode: "separate", allow_herdr: true, separate_herdr_enabled: true },
      ],
      supports_pool_modes: true,
      pool_herdr_enabled: true,
    };
    expandAPIKeyCard(f.view, f.cx, sharedProvider);
    const sharedCard = f.view.renderAPIKeyCard({}, (id) => element(id), sharedProvider, "shared");
    assert.ok(findNode(sharedCard, sharedProvider + "-pool-herdr"));
    assert.ok(findNode(sharedCard, "api-key-separate-herdr-" + sharedProvider + "-separate-key"));
  }
});

test("Google add menu saves the chosen mode with the key, Enter defaults to pool", async () => {
  const { view, cx, stubs, tasks, calls } = await fixture({ view: "settings" });
  const provider = "google-ai-studio";
  view.ensureAPIKeyForm(provider, "shared", "Google AI Studio");
  view.apiKeyConfigs[provider] = { keys: [], supports_pool_modes: true };
  view.hsPriority.readRuntime = async () => {};
  view.refreshHindsightStatus = () => {};
  const form = view.apiKeyForms[provider + "-shared"];
  const id = "google-ai-studio-shared-api-key";
  const render = () => view.renderAPIKeyCard({}, (id) => element(id), provider, "shared");
  expandAPIKeyCard(view, cx, provider);
  const writes = [];
  stubs.status = (_, args) => {
    if (args[0] === "status") return ok({ accounts: [] });
    writes.push(args);
    return ok({ keys: [], supports_pool_modes: true });
  };
  for (const mode of ["separate", "off", "pool", "enter"]) {
    form.input.set_value("fixture-only-google-key");
    const card = render();
    if (mode === "enter") form.input.handlers.submit(null, cx);
    else if (mode === "pool") eventFor(card, id + "-add", "on_click")(null, cx);
    else {
      eventFor(card, id + "-menu", "on_open_change")(true, cx);
      eventFor(render(), id + "-add-" + mode, "on_click")(null, cx);
    }
    await tasks.at(-1);
    assert.equal(view.apiKeyAddMenus[provider], false);
    assert.equal(form.input.value(), "");
    assert.equal(writes.length, 1);
    assert.deepEqual([...writes.pop()], ["api-keys", provider, "add", "--file", "/tmp/private-key-dir/key",
      "--pool-mode=" + (mode === "enter" ? "pool" : mode)]);
  }
  assert.ok(!JSON.stringify(calls).includes("fixture-only-google-key"));
});

test("API model sharing offers a global checkbox and an independent three-way Space choice", async () => {
  const f = await fixture({ view: "settings" });
  f.view.apiKeyConfigs.openrouter = { share_models: true, keys: [] };
  const calls = [];
  f.view.updateAPIKeys = async (_cx, _provider, update, options) => {
    assert.equal(options.reloadRouter, false);
    await update();
  };
  f.stubs.status = (_on, args) => {
    calls.push(Array.from(args));
    return ok({});
  };
  expandAPIKeyCard(f.view, f.cx, "openrouter");
  const card = f.view.renderAPIKeyCard({}, (id) => element(id), "openrouter", "shared");
  await eventFor(card, "openrouter-share-models", "on_click")(null, f.cx);
  assert.deepEqual(calls, [["api-keys", "openrouter", "share-models", "--enabled=false"]]);

  f.view.accounts = [{ provider: "openrouter" }, { provider: "google-ai-studio" }];
  f.view.policy = {
    global_api_model_sharing: { openrouter: true, "google-ai-studio": false },
    raw_policy: { api_model_sharing: { "google-ai-studio": true } },
  };
  const segment = (id, name, active, onClick) => element(id).child(name).child(active).on_click(onClick);
  const space = f.view.renderSpaceAPIModelSharing({}, segment, "openrouter");
  assert.deepEqual(findNode(space, "sp-api-model-sharing-openrouter-inherit").items, ["Inherit (shared)", true]);
  const googleSharing = f.view.renderSpaceAPIModelSharing({}, segment, "google-ai-studio");
  assert.deepEqual(findNode(googleSharing, "sp-api-model-sharing-google-ai-studio-shared").items, ["Shared", true]);
  const policyWrites = [];
  f.view.saveSpacePolicy = (_cx, args) => policyWrites.push(Array.from(args));
  eventFor(space, "sp-api-model-sharing-openrouter-separate", "on_click")(null, f.cx);
  eventFor(googleSharing, "sp-api-model-sharing-google-ai-studio-inherit", "on_click")(null, f.cx);
  assert.deepEqual(policyWrites, [["--api-model-sharing=openrouter=separate"], ["--api-model-sharing=google-ai-studio=inherit"]]);
});

test("Space API model sharing includes discovered custom providers", async () => {
  const f = await fixture({ view: "settings" });
  f.view.accounts = [{ provider: "custom-api", provider_label: "Custom API" }];
  f.view.policy = {
    global_api_model_sharing: { "custom-api": true },
    raw_policy: { api_model_sharing: {} },
  };
  const segment = (id, name, active, onClick) => element(id).child(name).child(active).on_click(onClick);
  const space = f.view.renderSpaceAPIModelSharing({}, segment, "custom-api");
  assert.ok(findNode(space, "sp-api-model-sharing-custom-api-inherit"));
  const writes = [];
  f.view.saveSpacePolicy = (_cx, args) => writes.push(Array.from(args));
  eventFor(space, "sp-api-model-sharing-custom-api-separate", "on_click")(null, f.cx);
  assert.deepEqual(writes, [["--api-model-sharing=custom-api=separate"]]);
});

test("Space API key modes are grouped, bounded by global modes, and inherit per key", async () => {
  const f = await fixture({ view: "space-policy" });
  const customProvider = "custom-acme";
  f.view.spLoading = false;
  f.view.accounts = [
    { id: "gai-pool", label: "Studio pool", provider: "google-ai-studio", provider_label: "Google AI Studio", harness: "opencode", allow_herdr: true, manual_only: false,
      quota_usage: [{ model: "google/gemini-test", reason: "Rate limited", reset_time: new Date(Date.now() + 3600000).toISOString() }] },
    { id: "gai-separate", label: "Studio separate", provider: "google-ai-studio", provider_label: "Google AI Studio", harness: "opencode", allow_herdr: true, manual_only: true },
    { id: "gai-off", label: "Studio off", provider: "google-ai-studio", provider_label: "Google AI Studio", harness: "opencode", allow_herdr: false, manual_only: false },
    { id: "acme-key", label: "Acme key", provider: customProvider, provider_label: "Acme AI", harness: "opencode", allow_herdr: true, manual_only: false,
      model_cooldowns: { "custom-acme/model": { reason: "Rate limited", reset_time: new Date(Date.now() + 3600000).toISOString() } } },
  ];
  f.view.policy = {
    has_overrides: true,
    configured_api_key_modes: { "gai-pool": "pool", "gai-separate": "separate", "gai-off": "off", "acme-key": "pool" },
    effective_api_key_modes: { "gai-pool": "pool", "gai-separate": "separate", "gai-off": "off", "acme-key": "pool" },
    allowed_accounts: ["gai-pool", "gai-off"],
    raw_policy: { use_default_accounts: false, allowed_accounts: ["gai-pool", "gai-separate", "gai-off", "hidden-key"], api_key_modes: { "gai-separate": "off", "hidden-key": "separate" } },
  };
  f.view.defaults = {};
  f.view.profiles = [];
  f.view.proxies = [];
  f.view.containers = [];
  const writes = [];
  f.view.saveSpacePolicy = (_cx, args) => writes.push(Array.from(args));

  const render = () => { f.built.length = 0; return f.view.render(f.cx); };
  let tree = expandSpaceAPIProvider(f.view, f.cx, "google-ai-studio");
  tree = expandSpaceAPIProvider(f.view, f.cx, customProvider);
  assert.ok(findNode(tree, "sp-api-provider-google-ai-studio"));
  assert.ok(findNode(tree, "sp-api-provider-custom-acme"));
  assert.ok(hasText(findNode(tree, "sp-api-provider-google-ai-studio"), "Google AI Studio (3)"));
  assert.ok(hasText(findNode(tree, "sp-api-provider-custom-acme"), "Acme AI (1)"),
    "Space get provider labels work without Accounts provider discovery");
  assert.ok(hasText(findNode(tree, "sp-api-filter-google-ai-studio-all"), "All (3)"));
  assert.ok(hasText(findNode(tree, "sp-api-filter-google-ai-studio-pool"), "Pool (1)"));
  assert.ok(hasText(findNode(tree, "sp-api-filter-google-ai-studio-separate"), "Separate (1)"));
  assert.ok(hasText(findNode(tree, "sp-api-filter-google-ai-studio-off"), "Off (1)"));
  assert.ok(findNode(tree, "sp-api-key-mode-gai-pool-pool"));
  assert.ok(findNode(tree, "sp-api-key-mode-gai-separate-separate"));
  assert.ok(findNode(tree, "sp-api-key-mode-gai-off-off"));
  assert.ok(findNode(tree, "sp-api-quota-gai-pool"), "Google project quota hints appear when limited");
  assert.ok(findNode(tree, "sp-api-quota-acme-key"), "custom provider cooldown hints appear when limited");
  assert.equal(findNode(tree, "sp-chk-acc-gai-separate"), undefined,
    "modern API key rows use the mode segment instead of the legacy checkbox");
  assert.ok(findTooltip(tree, "Global Accounts default is Separate (manual-only). You can promote this key to Pool in this Space."));
  assert.ok(findTooltip(tree, "Global API key settings disable Herdr access for this key."));
  assert.ok(findNode(tree, "sp-api-key-mode-gai-separate-pool").events.on_click,
    "global Separate can be promoted to Pool in a Space");
  assert.equal(findNode(tree, "sp-api-key-mode-gai-off-separate").events.on_click, undefined,
    "global Off cannot be enabled in a Space");
  assert.equal(findNode(tree, "sp-api-key-mode-gai-off-pool").events.on_click, undefined,
    "global Off cannot be promoted to Pool in a Space");
  assert.equal(findNode(tree, "sp-chk-acc-gai-pool"), undefined);
  assert.ok(findNode(tree, "sp-api-key-inherit-gai-separate"), "local per-key overrides can be cleared");

  eventFor(tree, "sp-api-key-mode-gai-pool-separate", "on_click")(null, f.cx);
  eventFor(tree, "sp-api-key-mode-gai-separate-pool", "on_click")(null, f.cx);
  eventFor(tree, "sp-api-key-inherit-gai-separate", "on_click")(null, f.cx);
  eventFor(tree, "sp-api-filter-google-ai-studio-off", "on_click")(null, f.cx);
  tree = render();
  assert.deepEqual(writes, [
    ["--api-key-mode=gai-pool=separate"],
    ["--api-key-mode=gai-separate=pool"],
    ["--api-key-mode=gai-separate=inherit"],
  ]);
  assert.ok(writes.every((args) => !args.some((arg) => arg.startsWith("--allowed-accounts="))),
    "per-key edits leave the full custom allowlist, including hidden IDs, to the CLI transaction");
  assert.equal(findNode(tree, "sp-acc-gai-pool"), undefined, "provider mode filters show effective Off keys only");
  assert.ok(findNode(tree, "sp-acc-gai-off"));
  assert.ok(!findNode(tree, "sp-api-key-mode-gai-pool-pool"), "a filtered key row is not rendered");
  eventFor(tree, "sp-api-filter-custom-acme-off", "on_click")(null, f.cx);
  tree = render();
  assert.ok(findNode(tree, "sp-api-filter-empty-custom-acme"), "empty Space filters explain why no rows are shown");
});

test("Space API key Herdr preferences keep configured modes visible through global pauses", async () => {
  const f = await fixture({ view: "space-policy" });
  const provider = "google-ai-studio";
  f.view.spLoading = false;
  f.view.accounts = [
    { id: "pool-key", label: "Pool key", provider, provider_label: "Google AI Studio", harness: "opencode",
      allow_herdr: false, herdr_paused: true, manual_only: false },
    { id: "separate-key", label: "Separate key", provider, provider_label: "Google AI Studio", harness: "opencode",
      allow_herdr: false, herdr_paused: true, manual_only: true },
    { id: "separate-ready", label: "Separate ready", provider, provider_label: "Google AI Studio", harness: "opencode",
      allow_herdr: true, herdr_paused: false, manual_only: true },
    { id: "off-key", label: "Off key", provider, provider_label: "Google AI Studio", harness: "opencode",
      pool_mode: "off", allow_herdr: false, manual_only: false },
    { id: "pending-key", label: "Pending key", provider, provider_label: "Google AI Studio", harness: "opencode",
      pending: true, allow_herdr: false, herdr_paused: true, manual_only: false },
  ];
  f.view.policy = {
    configured_api_key_modes: { "pool-key": "pool", "separate-key": "separate", "separate-ready": "separate", "off-key": "off", "pending-key": "off" },
    effective_api_key_modes: { "pool-key": "off", "separate-key": "off", "separate-ready": "separate", "off-key": "off", "pending-key": "off" },
    raw_policy: { use_default_accounts: true, allowed_accounts: [], api_pool_herdr_enabled: {}, api_separate_herdr_enabled: { "separate-key": false } },
  };
  f.view.defaults = {};
  f.view.profiles = [];
  f.view.proxies = [];
  f.view.containers = [];
  const writes = [];
  f.view.saveSpacePolicy = (_cx, args) => writes.push(Array.from(args));

  let tree = f.view.render(f.cx);
  const providerHeader = findNode(tree, `sp-api-provider-${provider}`);
  assert.ok(hasText(providerHeader, "Google AI Studio (5)"));
  assert.ok(hasText(providerHeader, "Herdr for Pool (1)"), "local preference is visible in the compact provider header");
  assert.ok(hasText(providerHeader, "Global Pool paused"), "global pause remains visible even when local preference allows access");
  assert.ok(hasText(providerHeader, "Global Separate paused (1)"), "the provider header counts paused Separate keys, not all Separate keys");
  assert.equal(findNode(tree, "sp-acc-pool-key"), undefined, "collapsed keys are not built");
  eventFor(tree, `sp-api-provider-toggle-${provider}`, "on_click")(null, f.cx);
  tree = f.view.render(f.cx);
  assert.ok(hasText(findNode(tree, `sp-api-filter-${provider}-pool`), "Pool (1)"), "counts use configured modes before pauses");
  assert.ok(findNode(tree, "sp-api-key-mode-pool-key-pool"), "configured Pool stays readable while effective access is paused");
  assert.ok(hasText(findNode(tree, "sp-api-global-pool-key"), "Global Pool paused"));
  assert.ok(hasText(findNode(tree, "sp-api-global-separate-key"), "Global Separate paused"),
    "pause label follows global mode even when the Space mode matches it");
  assert.ok(findNode(tree, "sp-api-key-mode-pool-key-separate").events.on_click,
    "a paused global Pool key can prepare a local Separate mode");
  assert.ok(findNode(tree, "sp-api-key-mode-separate-key-pool").events.on_click,
    "a paused global Separate key can prepare a local Pool mode while remaining paused globally");
  assert.equal(findNode(tree, "sp-api-key-mode-pending-key-separate").events.on_click, undefined,
    "a paused pending key does not inherit the mode inference");
  assert.equal(findNode(tree, "sp-api-separate-herdr-off-key"), undefined, "Off keys never get a local Herdr control");
  assert.ok(hasText(findNode(tree, "sp-api-separate-herdr-separate-key"), "Herdr"),
    "the Separate key gets the concise per-key Herdr label");
  assert.equal(hasText(findNode(tree, `sp-api-pool-herdr-${provider}`), "✓"), false,
    "the inherited Pool control shows the paused global state");
  eventFor(tree, "sp-api-key-mode-pool-key-separate", "on_click")(null, f.cx);
  eventFor(tree, `sp-api-pool-herdr-${provider}`, "on_click")(null, f.cx);
  eventFor(tree, "sp-api-separate-herdr-separate-key", "on_click")(null, f.cx);
  assert.deepEqual(writes, [
    ["--api-key-mode=pool-key=separate"],
    ["--api-separate-herdr=separate-key=true"],
  ], "an inherited globally paused Pool control issues no write");
  assert.deepEqual([...f.view.orchestratorAccounts("opencode")], [], "local preference changes do not override global pauses");

  const refreshedAccounts = f.view.accounts.map((account) => ({ ...account, herdr_paused: false }));
  const refreshedPolicy = { ...f.view.policy, raw_policy: { ...f.view.policy.raw_policy,
    api_pool_herdr_enabled: { [provider]: false }, api_separate_herdr_enabled: { "separate-key": true } } };
  f.view.applySpacePolicyResponse({ accounts: refreshedAccounts, policy: refreshedPolicy });
  assert.equal(f.view.accounts[0].herdr_paused, false, "policy refresh replaces the stale account snapshot");
  assert.equal(f.view.spAPIKeyProviderExpanded[provider], true, "refreshes and saves preserve disclosure state");
  tree = f.view.render(f.cx);
  assert.ok(hasText(findNode(tree, `sp-api-provider-${provider}`), "Space Pool paused"),
    "an explicit Space pause stays visible with the global list");
  assert.equal(hasText(findNode(tree, `sp-api-pool-herdr-${provider}`), "✓"), false,
    "an explicit Space pause takes precedence over the global indicator");
  eventFor(tree, `sp-api-pool-herdr-${provider}`, "on_click")(null, f.cx);
  assert.deepEqual(writes.at(-1), ["--api-pool-herdr=google-ai-studio=true"],
    "the control can clear an explicit pause with the global list");

  const secondSpace = await fixture({ view: "space-policy", space: { id: "other-space", name: "Other Space" } });
  secondSpace.view.spLoading = false;
  secondSpace.view.accounts = f.view.accounts;
  secondSpace.view.policy = f.view.policy;
  secondSpace.view.defaults = {};
  secondSpace.view.profiles = [];
  secondSpace.view.proxies = [];
  secondSpace.view.containers = [];
  assert.equal(secondSpace.view.spAPIKeyProviderExpanded[provider], undefined, "another Space starts collapsed independently");
});

test("Space Policy renders all accounts once and prepares model summaries off render", async () => {
  const f = await fixture({ view: "space-policy" });
  f.view.spLoading = false;
  f.view.profiles = [];
  f.view.proxies = [];
  f.view.containers = [];
  const accountSpecs = [
    ["google-ai-studio", 32, 58], ["openrouter", 2, 932],
    ["custom-164", 28, 164], ["custom-272", 8, 272], ["custom-tiny", 4, 2],
  ];
  let catalogReads = 0;
  let catalogIterations = 0;
  f.view.accounts = [];
  const modes = {};
  for (const [provider, count, modelCount] of accountSpecs) {
    for (let accountIndex = 0; accountIndex < count; accountIndex++) {
      const id = `${provider}-${accountIndex}`;
      modes[id] = "pool";
      const catalogData = Array.from({ length: modelCount }, (_, modelIndex) => ({
        is_free: modelIndex === 0,
        get id() { catalogReads++; return `${provider}/model-${modelIndex}`; },
      }));
      const catalog_models = new Proxy(catalogData, {
        get(target, property, receiver) {
          if (property === Symbol.iterator) {
            catalogIterations++;
            return target[Symbol.iterator].bind(target);
          }
          return Reflect.get(target, property, receiver);
        },
      });
      f.view.accounts.push({
        id, label: id, provider, provider_label: provider, harness: "opencode", allow_herdr: true,
        enabled_models: [`${provider}/model-0`], catalog_models,
      });
    }
  }
  f.view.accounts.push(...Array.from({ length: 8 }, (_, index) => ({
    id: `ordinary-${index}`, label: `Ordinary ${index}`, harness: "codex", allow_herdr: true,
    enabled_models: ["codex/model"], catalog_models: [{ id: "codex/model", is_free: true }],
  })));
  f.view.policy = {
    effective_api_key_modes: modes,
    effective_disabled_models: {},
    raw_policy: { use_default_accounts: true, allowed_accounts: [], account_model_overrides: {} },
  };
  f.view.defaults = {};

  const render = () => { f.built.length = 0; return f.view.render(f.cx); };
  let tree = render();
  const accountIDs = new Set(f.view.accounts.map((account) => `sp-acc-${account.id}`));
  const renderedAccounts = () => new Set(f.built.filter((node) => accountIDs.has(node.key)).map((node) => node.key));
  assert.equal(renderedAccounts().size, 8, "collapsed provider lists skip all 74 API key account rows");
  assert.equal(findNode(tree, "sp-api-filter-google-ai-studio-all"), undefined,
    "collapsed Space providers do not construct filter bars");
  assert.equal(findNode(tree, "sp-accounts-pager"), undefined, "Space Policy has no separate accounts pager");
  assert.equal(catalogReads, 0, "collapsed account rows do not inspect model IDs");
  for (const [provider] of accountSpecs) tree = expandSpaceAPIProvider(f.view, f.cx, provider);
  assert.equal(renderedAccounts().size, 82, "expanded provider lists render every account once");
  assert.ok(hasText(findNode(tree, "sp-api-filter-google-ai-studio-all"), "All (32)"));
  assert.ok(hasText(findNode(tree, "sp-api-filter-openrouter-pool"), "Pool (2)"));
  assert.equal(catalogReads, 0, "first render does not pre-normalize any model catalog");
  f.view.prepareSpacePolicyModelSummaries(f.cx);
  await f.tasks.at(-1);
  tree = render();
  assert.ok(findNode(tree, "sp-acc-models-btn-custom-272-0").items.includes("Models 1/272"),
    "background summaries preserve collapsed enabled and total counts");
  assert.ok(containsText(findNode(tree, "sp-acc-ordinary-0"), "1 free"),
    "background summaries preserve free model counts");
  assert.equal(catalogIterations, 74, "background summaries normalize each large key catalog once");
  const normalizedCatalogCount = catalogIterations;
  const policyWrites = [];
  f.view.saveSpacePolicy = (_cx, args) => policyWrites.push(Array.from(args));
  eventFor(tree, "sp-api-key-mode-google-ai-studio-0-separate", "on_click")(null, f.cx);
  tree = render();
  assert.deepEqual(policyWrites, [["--api-key-mode=google-ai-studio-0=separate"]]);
  assert.equal(renderedAccounts().size, 82, "changing a key mode does not duplicate account rows");
  assert.equal(catalogIterations, normalizedCatalogCount, "changing a key mode does not normalize model catalogs again");
  const target = "custom-272-0";
  eventFor(tree, `sp-acc-models-btn-${target}`, "on_click")(null, f.cx);
  tree = render();
  assert.equal(new Set(f.built.filter((node) => node.key?.startsWith(`sp-acc-mod-${target}-`)).map((node) => node.key)).size, 32,
    "expanded model detail renders only the current model page");
  assert.ok(catalogReads > 0);
  assert.equal(catalogIterations, normalizedCatalogCount, "expansion reuses background model details");
  let allModelIDs;
  f.view.setAccountAllModelsSpace = (_cx, acc, enabled, ids) => { allModelIDs = [acc.id, enabled, ids]; };
  eventFor(tree, `sp-acc-mod-allon-${target}`, "on_click")(null, f.cx);
  assert.equal(allModelIDs[0], target);
  assert.equal(allModelIDs[1], true);
  assert.equal(allModelIDs[2].length, 272, "bulk operations still cover the full catalog");
  render();
  assert.equal(catalogIterations, normalizedCatalogCount, "repeated renders reuse normalized catalogs");

  const replacementCatalog = Array.from({ length: 4 }, (_, index) => ({ id: `custom-272/replacement-${index}` }));
  f.view.accounts = f.view.accounts.map((account) => account.id === target
    ? { ...account, catalog_models: replacementCatalog, enabled_models: replacementCatalog.map((model) => model.id) }
    : account);
  tree = render();
  assert.ok(findNode(tree, `sp-acc-models-btn-${target}`).items.includes("Models 4/4"),
    "replacing an account catalog invalidates expanded model statistics");
  f.view.policy = { ...f.view.policy, effective_disabled_models: { [target]: ["custom-272/replacement-0"] } };
  f.view.spModelDetailsCache = new Map();
  f.view.spModelSummaryPending = true;
  const readsBeforePolicyUpdate = catalogReads;
  tree = render();
  assert.ok(findNode(tree, `sp-acc-models-loading-${target}`),
    "an expanded row waits for its prioritized background refresh instead of rescanning during render");
  assert.equal(catalogReads, readsBeforePolicyUpdate);
  f.view.prepareSpacePolicyModelSummaries(f.cx);
  await f.tasks.at(-1);
  tree = render();
  assert.ok(findNode(tree, `sp-acc-models-btn-${target}`).items.includes("Models 3/4"),
    "replacing policy data invalidates cached enabled counts");
});

test("clicking an active effective Space key mode does not pin or replace a local restriction", async () => {
  const f = await fixture({ view: "space-policy" });
  f.view.spLoading = false;
  f.view.accounts = [
    { id: "global-separate", label: "Global Separate", provider: "google-ai-studio", provider_label: "Google AI Studio", harness: "opencode", allow_herdr: true, manual_only: true },
    { id: "global-off", label: "Global Off", provider: "google-ai-studio", provider_label: "Google AI Studio", harness: "opencode", allow_herdr: false, manual_only: false },
    { id: "excluded-separate", label: "Excluded Separate", provider: "google-ai-studio", provider_label: "Google AI Studio", harness: "opencode", allow_herdr: true, manual_only: false },
    { id: "separate-local-off", label: "Separate with local Off", provider: "google-ai-studio", provider_label: "Google AI Studio", harness: "opencode", allow_herdr: true, manual_only: true },
  ];
  f.view.policy = {
    effective_api_key_modes: {
      "global-separate": "separate", "global-off": "off", "excluded-separate": "off", "separate-local-off": "off",
    },
    allowed_accounts: ["global-separate", "global-off", "separate-local-off"],
    raw_policy: {
      use_default_accounts: false,
      allowed_accounts: ["global-separate", "global-off", "separate-local-off"],
      api_key_modes: { "excluded-separate": "separate", "separate-local-off": "off" },
    },
  };
  f.view.defaults = {};
  f.view.profiles = [];
  f.view.proxies = [];
  f.view.containers = [];
  const writes = [];
  f.view.saveSpacePolicy = (_cx, args) => writes.push(Array.from(args));
  const tree = expandSpaceAPIProvider(f.view, f.cx, "google-ai-studio");

  assert.equal(findNode(tree, "sp-api-key-mode-global-separate-separate").events.on_click, undefined,
    "an inherited global Separate value stays inherited when clicked");
  assert.equal(findNode(tree, "sp-api-key-mode-global-off-off").events.on_click, undefined,
    "an inherited global Off value stays inherited when clicked");
  assert.equal(findNode(tree, "sp-api-key-mode-excluded-separate-off").events.on_click, undefined,
    "clicking effective Off does not replace a local Separate restriction while excluded");
  assert.ok(findNode(tree, "sp-api-key-mode-separate-local-off-pool").events.on_click,
    "a globally Separate key with local Off can still be switched to Pool in Space");
  assert.equal(findNode(tree, "sp-api-key-mode-global-off-pool").events.on_click, undefined,
    "a globally Off key cannot be promoted to Pool");
  assert.ok(findTooltip(tree, "Enable this key in global Accounts first."),
    "disabled buttons describe the global Off bound");
  assert.deepEqual(writes, []);
});

test("a Space keeps paused members when switching to a custom account list, without granting access", async () => {
  const { view, cx } = await fixture({ view: "space-policy" });
  const key = { provider: "openrouter", harness: "opencode", allow_herdr: false, herdr_paused: true };
  view.spLoading = false;
  view.accounts = [
    { ...key, id: "or-1", label: "Pool" },
    { ...key, id: "or-2", label: "Separate", manual_only: true },
    { ...key, id: "or-3", label: "Off", herdr_paused: false },
    { ...key, id: "or-4", label: "Pending", pending: true },
  ];
  view.policy = {
    effective_api_key_modes: Object.fromEntries(view.accounts.map(a => [a.id, "off"])),
    raw_policy: { use_default_accounts: true, api_key_modes: { "or-1": "separate" } },
    allowed_accounts: [],
  };
  const writes = [];
  view.saveSpacePolicy = (_cx, args) => writes.push(Array.from(args));
  const tree = expandSpaceAPIProvider(view, cx, "openrouter");
  assert.ok(hasText(findNode(tree, "sp-api-global-or-1"), "Global Pool paused"));
  assert.ok(hasText(findNode(tree, "sp-api-global-or-2"), "Global Separate paused"));
  assert.ok(hasText(findNode(tree, "sp-api-global-or-3"), "Global Off"));
  assert.equal(findNode(tree, "sp-api-key-mode-or-1-pool").events.on_click, undefined);
  assert.equal(findNode(tree, "sp-api-key-mode-or-2-separate").events.on_click, undefined);
  assert.deepEqual([...view.orchestratorAccounts("opencode")], []);
  eventFor(tree, "sp-def-accs", "on_click")(null, cx);
  assert.deepEqual(writes, [["--use-default-accounts=false", "--allowed-accounts=or-1,or-2"]]);
});

test("a custom Space shows new Pool keys outside its account list and admits them individually", async () => {
  const { view, cx } = await fixture({ view: "space-policy" });
  const provider = "custom-dl-new";
  const key = { provider, provider_label: "dl.new", harness: "opencode", allow_herdr: true };
  view.spLoading = false;
  view.accounts = [
    ...[1, 2, 3].map(n => ({ ...key, id: `dl-${n}`, label: `dl.new ${n}` })),
    { ...key, id: "separate", manual_only: true },
    { ...key, id: "off", allow_herdr: false },
    { ...key, id: "pending", pending: true },
  ];
  const modes = { "dl-1": "pool", "dl-2": "pool", "dl-3": "off" };
  view.policy = { configured_api_key_modes: modes, effective_api_key_modes: modes,
    raw_policy: { use_default_accounts: false, allowed_accounts: ["dl-1", "dl-2"] } };
  const header = () => findNode(view.render(cx), `sp-api-provider-${provider}`);
  assert.ok(hasText(header(), "Herdr for Pool (2)"));
  assert.ok(hasText(header(), "1 Pool key excluded"));
  assert.equal(findNode(header(), "sp-acc-dl-3"), undefined);
  const writes = [];
  view.saveSpacePolicy = (_cx, args) => writes.push(Array.from(args));
  const tree = expandSpaceAPIProvider(view, cx, provider);
  eventFor(tree, "sp-api-key-mode-dl-3-pool", "on_click")(null, cx);
  assert.deepEqual(writes, [["--api-key-mode=dl-3=pool"]]);
  view.policy.raw_policy.allowed_accounts.push("dl-3");
  modes["dl-3"] = "pool";
  assert.ok(hasText(header(), "Herdr for Pool (3)"));
  assert.equal(hasText(header(), "1 Pool key excluded"), false);
  view.policy.raw_policy.allowed_accounts = ["dl-1"];
  assert.ok(hasText(header(), "2 Pool keys excluded"));
  view.policy.raw_policy.use_default_accounts = true;
  assert.equal(hasText(header(), "2 Pool keys excluded"), false);
});

test("older Space policy responses omit API key mode controls", async () => {
  const f = await fixture({ view: "space-policy" });
  f.view.spLoading = false;
  f.view.accounts = [{ id: "gai-legacy", label: "Legacy key", provider: "google-ai-studio", harness: "opencode", allow_herdr: true }];
  f.view.policy = {
    allowed_accounts: ["gai-legacy"], global_api_model_sharing: { "google-ai-studio": true },
    raw_policy: { use_default_accounts: true, allowed_accounts: [] },
  };
  f.view.defaults = {};
  f.view.profiles = [];
  f.view.proxies = [];
  f.view.containers = [];
  const tree = f.view.render(f.cx);
  assert.ok(findNode(tree, "sp-api-provider-google-ai-studio"), "recognized legacy API keys are still grouped");
  assert.equal(findNode(tree, "sp-acc-gai-legacy"), undefined, "legacy API key rows start collapsed too");
  assert.equal(findNode(tree, "sp-api-model-sharing-google-ai-studio-inherit"), undefined,
    "legacy model-sharing controls are omitted until the provider is expanded");
  const expanded = expandSpaceAPIProvider(f.view, f.cx, "google-ai-studio");
  assert.ok(findNode(expanded, "sp-acc-gai-legacy"));
  assert.ok(findNode(expanded, "sp-api-model-sharing-google-ai-studio-inherit"),
    "older CLI responses retain provider-level API model sharing controls on expansion");
  assert.ok(findNode(expanded, "sp-chk-acc-gai-legacy"), "legacy account membership remains editable");
  assert.equal(findNode(tree, "sp-api-key-mode-gai-legacy-pool"), undefined);
  assert.equal(findNode(expanded, "sp-api-pool-herdr-google-ai-studio"), undefined,
    "older CLI responses never show local Herdr flags they cannot save");
});

test("switching defaults to a custom account list preserves locally Off keys for per-key inherit", async () => {
  const f = await fixture({ view: "space-policy" });
  f.view.spLoading = false;
  f.view.accounts = ["gai-1", "gai-2", "gai-3", "gai-pending"].map((id) => ({
    id, label: id, provider: "google-ai-studio", provider_label: "Google AI Studio", harness: "opencode",
    allow_herdr: true, manual_only: false, pending: id === "gai-pending",
  }));
  f.view.policy = {
    has_overrides: true,
    effective_api_key_modes: { "gai-1": "off", "gai-2": "pool", "gai-3": "pool", "gai-pending": "off" },
    allowed_accounts: ["gai-2", "gai-3"],
    raw_policy: { use_default_accounts: true, allowed_accounts: [], api_key_modes: { "gai-1": "off" } },
  };
  f.view.defaults = {};
  f.view.profiles = [];
  f.view.proxies = [];
  f.view.containers = [];
  const writes = [];
  f.view.saveSpacePolicy = (_cx, args) => writes.push(Array.from(args));

  let tree = expandSpaceAPIProvider(f.view, f.cx, "google-ai-studio");
  assert.ok(hasText(findNode(tree, "sp-def-accs"), "Use global account list"));
  eventFor(tree, "sp-def-accs", "on_click")(null, f.cx);
  assert.deepEqual(writes[0], ["--use-default-accounts=false", "--allowed-accounts=gai-1,gai-2,gai-3"]);
  f.view.policy.raw_policy.use_default_accounts = false;
  f.view.policy.raw_policy.allowed_accounts = ["gai-1", "gai-2", "gai-3"];
  tree = f.view.render(f.cx);
  assert.ok(findNode(tree, "sp-api-key-list-gai-1"), "explicit-list membership stays independent of the Off restriction");
  eventFor(tree, "sp-api-key-inherit-gai-1", "on_click")(null, f.cx);
  assert.deepEqual(writes[1], ["--api-key-mode=gai-1=inherit"]);
});

test("the global account list keeps saved Space Pool pauses dormant until a custom list returns", async () => {
  const f = await fixture({ view: "space-policy" });
  const providerA = "custom-dl-new";
  const providerB = "custom-runcomputer";
  const key = (provider, id, extra = {}) => ({
    id, label: id, provider, provider_label: provider, harness: "opencode",
    allow_herdr: true, manual_only: false, ...extra,
  });
  f.view.spLoading = false;
  f.view.accounts = [
    key(providerA, "a-pool"), key(providerA, "a-sep", { manual_only: true }),
    key(providerA, "a-off-local"), key(providerB, "b-new-pool"),
  ];
  f.view.policy = {
    configured_api_key_modes: { "a-pool": "pool", "a-sep": "separate", "a-off-local": "off", "b-new-pool": "pool" },
    effective_api_key_modes: { "a-pool": "off", "a-sep": "separate", "a-off-local": "off", "b-new-pool": "off" },
    allowed_accounts: ["a-sep"],
    raw_policy: {
      use_default_accounts: false,
      allowed_accounts: ["a-pool", "a-sep", "a-off-local", "gone-old"],
      api_key_modes: { "a-off-local": "off" },
      api_pool_herdr_enabled: { [providerA]: false },
    },
  };
  f.view.defaults = {};
  f.view.profiles = [];
  f.view.proxies = [];
  f.view.containers = [];
  const writes = [];
  f.view.saveSpacePolicy = (_cx, args) => writes.push(Array.from(args));

  expandSpaceAPIProvider(f.view, f.cx, providerA);
  let tree = expandSpaceAPIProvider(f.view, f.cx, providerB);
  assert.ok(hasText(findNode(tree, `sp-api-provider-${providerA}`), "Space Pool paused"));
  assert.equal(hasText(findNode(tree, `sp-api-pool-herdr-${providerA}`), "✓"), false,
    "a custom list shows its saved local Pool pause");

  eventFor(tree, "sp-def-accs", "on_click")(null, f.cx);
  assert.deepEqual(writes[0], ["--use-default-accounts=true"]);
  // The backend moves the custom-list pause into its dormant map.
  f.view.policy.raw_policy.use_default_accounts = true;
  f.view.policy.raw_policy.has_saved_account_list = true;
  f.view.policy.raw_policy.api_pool_herdr_enabled = {};
  f.view.policy.raw_policy.dormant_api_pool_herdr_enabled = { [providerA]: false };
  tree = f.view.render(f.cx);
  assert.equal(hasText(findNode(tree, `sp-api-provider-${providerA}`), "Space Pool paused"), false,
    "the global list makes the saved local pause dormant");
  assert.ok(hasText(findNode(tree, `sp-api-pool-herdr-${providerA}`), "✓"),
    "the provider switch follows inherited global access");
  assert.ok(findNode(tree, "sp-api-key-mode-a-off-local-off"),
    "independent local Off restrictions still apply with the global list");
  assert.ok(findNode(tree, "sp-api-provider-custom-runcomputer"),
    "providers added after the Space was saved join the global list");
  eventFor(tree, `sp-api-pool-herdr-${providerA}`, "on_click")(null, f.cx);
  assert.deepEqual(writes[1], ["--api-pool-herdr=custom-dl-new=false"],
    "an explicit pause is still available with the global list");

  eventFor(tree, "sp-def-accs", "on_click")(null, f.cx);
  assert.deepEqual(writes[2], ["--use-default-accounts=false", "--allowed-accounts=a-pool,a-sep,a-off-local"],
    "switching back restores the Space's saved list, not a new global snapshot");
  f.view.policy.raw_policy.use_default_accounts = false;
  f.view.policy.raw_policy.api_pool_herdr_enabled = { [providerA]: false };
  delete f.view.policy.raw_policy.dormant_api_pool_herdr_enabled;
  tree = f.view.render(f.cx);
  assert.ok(hasText(findNode(tree, `sp-api-provider-${providerA}`), "Space Pool paused"),
    "the saved local pause returns with the custom list");
  eventFor(tree, `sp-api-pool-herdr-${providerA}`, "on_click")(null, f.cx);
  assert.deepEqual(writes[3], ["--api-pool-herdr=custom-dl-new=true"],
    "the custom list makes the provider Pool control editable again");

  // A saved list whose IDs are all gone restores as empty instead of reviving
  // every unrelated global account.
  f.view.policy.raw_policy.use_default_accounts = true;
  f.view.policy.raw_policy.allowed_accounts = ["gone-1", "gone-2"];
  tree = f.view.render(f.cx);
  eventFor(tree, "sp-def-accs", "on_click")(null, f.cx);
  assert.deepEqual(writes[4], ["--use-default-accounts=false", "--allowed-accounts=none"]);
  // Empty custom membership is saved even if no provider was paused.
  delete f.view.policy.raw_policy.api_pool_herdr_enabled;
  delete f.view.policy.raw_policy.allowed_accounts;
  tree = f.view.render(f.cx);
  eventFor(tree, "sp-def-accs", "on_click")(null, f.cx);
  assert.deepEqual(writes[5], ["--use-default-accounts=false", "--allowed-accounts=none"],
    "an explicitly empty custom list stays empty");
});

test("Space custom provider model refresh uses Space status and skips Hindsight refresh", async () => {
  const f = await fixture({ view: "space-policy" });
  const account = { id: "acme-key", label: "Acme key", provider: "custom-acme", provider_label: "Acme AI", harness: "opencode" };
  f.view.accounts = [account];
  f.view.customAPIModelDiscovery = false;
  let hindsightRefreshes = 0;
  f.view.refreshHindsightStatus = () => { hindsightRefreshes++; };
  const calls = [];
  f.view.target.pool = async (args) => {
    calls.push(Array.from(args));
    if (args[0] === "status") return { accounts: [{ ...account, catalog_models: [{ id: "acme/model" }] }] };
    return {};
  };

  assert.equal(f.view.canRefreshAccountModelCatalog(account), true);
  f.view.refreshAccountModels(f.cx, account);
  await f.tasks.at(-1);
  assert.deepEqual(calls, [["api-keys", "custom-acme", "models", "acme-key"], ["status"]]);
  assert.equal(f.view.accounts[0].catalog_models[0].id, "acme/model");
  assert.equal(hindsightRefreshes, 0);
});

test("withdrawn free model disappears from refreshed JEV options while its paid twin stays unselected", async () => {
  const f = await fixture({ view: "settings", tab: "accounts" });
  const free = "openrouter/vendor/model:free";
  const paid = "openrouter/vendor/model";
  const account = { id: "or-withdrawn", provider: "openrouter", harness: "opencode", active: true,
    enabled_models: [free], catalog_models: [{ id: free }, { id: paid }] };
  f.view.accounts = [account];
  f.view.apiKeyConfigs.openrouter = { keys: [{ id: account.id, label: "Fixture", key_masked: "mock", enabled: true }] };
  expandAPIKeyCard(f.view, f.cx, "openrouter");
  const response = () => findNode(f.view.render(f.cx), "settings-acc-models-or-withdrawn");
  assert.ok(response().items.includes("Models 1/2"));
  f.view.accounts = [{ ...account, catalog_models: [{ id: paid }] }];
  assert.ok(response().items.includes("Models 0/1"));
  assert.deepEqual(f.view.accounts[0].enabled_models, [free], "saved selection is preserved and paid twin stays unselected");
});

test("launchers require a listed model for a key, including Space selections and restored free IDs", async () => {
  const f = await fixture();
  f.view.spaceIdPolicies = true;
  f.setSpace("withdrawn", "/projects/repo");
  const free = "openrouter/vendor/model:free";
  const paid = "openrouter/vendor/model";
  const account = { id: "or-key", provider: "openrouter", harness: "opencode", allow_herdr: true, enabled_models: [free] };
  const shown = (ids, policy) => {
    f.view.accounts = [{ ...account, catalog_models: ids.map((id) => ({ id })) }];
    f.view.updateLaunchModes(policy ? { "id:withdrawn": policy } : {});
    return f.view.orchestratorAccounts("opencode").length;
  };
  for (const policy of [undefined, { effective_enabled_models: { "or-key": [free] } }]) {
    assert.equal(shown([paid, free], policy), 1);
    assert.equal(shown([paid], policy), 0);
    assert.equal(shown([], policy), 0);
    assert.equal(shown([free], policy), 1);
  }
  assert.equal(shown([paid], { effective_enabled_models: { "or-key": [paid] } }), 1);
  assert.deepEqual(account.enabled_models, [free]);
});

test("successful local OAuth model refresh schedules one quiet JEV cards refresh", async () => {
  const f = await fixture({ view: "settings", tab: "accounts" });
  const account = { id: "oauth-withdrawn", label: "OAuth account", harness: "codex", base_url: "http://streamer" };
  f.view.accounts = [account];
  const calls = [];
  f.view.target.machine = null;
  f.view.target.pool = async (args) => {
    calls.push(Array.from(args));
    if (args[0] === "jev") throw new Error("maintenance unavailable");
    return {};
  };
  f.view.target.request = async () => ({ ok: true, json: async () => ({ account_id: account.id, models: [{ id: "codex/new" }] }) });
  f.view.refreshAccountModels(f.cx, account);
  await Promise.all(f.tasks);
  assert.deepEqual(calls, [["jev", "cards", "refresh", "--background", "--due"]]);
  assert.equal(f.view.snapshots[account.id].models[0].id, "codex/new");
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

async function syncFixture() {
  const { view, cx, stubs, tasks, select } = await fixture({ view: "settings", ...topology("Laptop") });
  const local = { gpu_access: true, min_quota_pct: 25 };
  const remote = { gpu_access: false, min_quota_pct: 10 };
  const writes = [];
  stubs.status = (on, args) => {
    if (args[0] === "api-keys" && args[1] === "providers") return ok({ providers: [] });
    if (args[0] === "api-keys" && args[2] === "list") return ok({ keys: [] });
    if (args[0] === "sync-api-keys" && args[1] === "list") return ok({ items: [] });
    if (args[0] === "router") return ok({ revision: 1, entries: [], providers: [] });
    if (args[0] !== "status") writes.push([on, ...args]);
    return ok({ defaults: on ? remote : local, accounts: [], profiles: [] });
  };
  const click = async id => {
    eventFor(view.render(cx), id, "on_click")(null, cx);
    while (tasks.length) await tasks.shift();
  };
  await click("settings-tab-sync");
  return { view, cx, click, local, remote, writes, select, stubs };
}

test("Sync previews both machines and sends only the checked setting to the selected destination", async () => {
  const { view, cx, click, writes } = await syncFixture();
  await click("sync-compare");
  assert.equal(writes.length, 0);
  assert.equal(view.syncPreview.rows.length, 2);
  assert.ok(!findNode(view.render(cx), "sync-apply").events.on_click);
  const index = view.syncPreview.rows.findIndex(row => row.args.includes("--min-quota-pct=25"));
  await click(`sync-item-${index}`);
  await click("sync-apply");
  assert.deepEqual(writes, [["vps", "config", "set", "--min-quota-pct=25"]]);
  await click("sync-reverse");
  assert.equal(view.syncPreview, null);
  await click("sync-compare");
  const reverse = view.syncPreview.rows.findIndex(row => row.args.includes("--min-quota-pct=10"));
  view.reloadSettings = view.refreshAPIKeyConfigs = view.refreshJevStatus = () => {};
  await click(`sync-item-${reverse}`);
  await click("sync-apply");
  assert.deepEqual(writes.at(-1), [null, "config", "set", "--min-quota-pct=10"]);
});

test("Sync stops before writing if a checked difference disappears", async () => {
  const { view, click, writes, remote, local } = await syncFixture();
  await click("sync-compare");
  await click("sync-item-0");
  Object.assign(remote, local);
  await click("sync-apply");
  assert.match(view.syncMessage, /Settings changed/);
  assert.equal(writes.length, 0);
});

test("Sync reports partial completion and refreshes the comparison on failure", async () => {
  const { view, click, writes, stubs } = await syncFixture();
  await click("sync-compare");
  await click("sync-item-0");
  await click("sync-item-1");
  const original = stubs.status;
  stubs.status = (on, args) => args[0] !== "status" && writes.length
    ? { code: 1, stderr: "connection lost" } : original(on, args);
  await click("sync-apply");
  assert.ok(view.syncPreview.rows.every(row => !row.checked));
  assert.match(view.syncMessage, /1 of 2 confirmed.*connection lost/);
});

test("Sync copies individual API settings without forwarding key material", async () => {
  const { view } = await syncFixture();
  const machine = enabled => ({ pool: async args => {
    assert.equal(args.join(" "), "api-keys openrouter list");
    return { keys: [{ id: "or-1", enabled, label: "Team", key_masked: "private", api_key: "private" }] };
  } });
  const rows = await view.readKeySettings(machine(true), machine(false), "openrouter");
  assert.equal(rows.length, 1);
  assert.equal(rows[0].args.join(" "), "api-keys openrouter set or-1 --enabled=true");
  assert.ok(!JSON.stringify(rows).includes("private"));
});

test("Sync preserves paused memberships and Separate access without changing Hindsight or legacy mode flags", async () => {
  const { view } = await syncFixture();
  const source = [
    { id: "or-1", pool_mode: "pool", enabled: true },
    { id: "or-2", pool_mode: "separate", manual_only: true, separate_herdr_enabled: false, enabled: true },
    { id: "or-3", pool_mode: "separate", manual_only: true, enabled: false, allow_herdr: true },
    { id: "or-4", pool_mode: "off", enabled: true },
  ];
  const destination = [
    { id: "or-1", pool_mode: "pool", enabled: true, allow_herdr: true },
    { id: "or-2", pool_mode: "pool", enabled: true, allow_herdr: true, pending: true },
    { id: "or-3", pool_mode: "separate", manual_only: true, separate_herdr_enabled: false, enabled: false },
    source[3],
  ];
  const machine = (keys, pool_herdr_enabled) => ({ pool: async () => ({ keys, supports_pool_modes: true, pool_herdr_enabled }) });
  const compare = (src, dst, warnings = new Set()) =>
    view.readKeySettings(src, dst, "openrouter", new Set(), [], null, warnings);
  const rows = await compare(machine(source, false), machine(destination, true));
  assert.deepEqual(Array.from(rows, r => r.args.join(" ")), [
    "api-keys openrouter pool-herdr --enabled=false",
    "api-keys openrouter set or-2 --pool-mode=separate --separate-herdr=false --expect-pool-mode=pool",
    "api-keys openrouter set or-3 --separate-herdr=true",
  ]);
  assert.equal((await compare(machine(source, false), machine(source, false))).length, 0);
  const warnings = new Set();
  const legacy = await compare(machine(source.slice(0, 2), false), machine([]), warnings);
  assert.equal(legacy.length, 0);
  assert.match([...warnings].join(), /paused/);
  const legacyOff = machine(source.slice(0, 2).map(key => ({ id: key.id, enabled: true })));
  assert.equal((await compare(machine(source.slice(0, 2), false), legacyOff)).length, 0,
    "an older destination cannot represent paused modes and must leave existing Off keys alone");
  const created = await compare(machine(source.slice(1, 2), false), machine([], false));
  const payload = JSON.parse(created[0].args[1].slice("--json=".length));
  assert.equal(payload.pool_mode, "separate");
  assert.equal(payload.allow_herdr, false);
  assert.equal(payload.separate_herdr_enabled, false);
});

test("Sync applies a requested pool pause before importing a paused member and never selects it implicitly", async () => {
  const { view, cx, click, stubs, writes } = await syncFixture();
  const fallback = stubs.status;
  const key = { id: "or-1", label: "Local", pool_mode: "pool", enabled: true, key_masked: "private" };
  const source = { supports_pool_modes: true, pool_herdr_enabled: false, keys: [key] };
  const dest = { supports_pool_modes: true, pool_herdr_enabled: true, keys: [] };
  stubs.status = (on, args) => {
    if (args[0] === "status") return ok({ accounts: [] });
    if (args[0] === "api-keys" && args[1] === "openrouter") {
      if (args[2] === "list") return ok(on ? dest : source);
      assert.equal(on, "vps");
      writes.push(args.join(" "));
      dest.pool_herdr_enabled = false;
      return ok(dest);
    }
    if (args[0] === "sync-account") {
      const payload = JSON.parse(args[1].slice("--json=".length));
      assert.equal(payload.pool_mode, "pool");
      assert.equal(payload.allow_herdr, false);
      assert.equal(dest.pool_herdr_enabled, false);
      writes.push(args[0]);
      dest.keys.push({ ...key, pending: true });
      return ok({ id: key.id, created: true });
    }
    return fallback(on, args);
  };
  await click("sync-compare");
  assert.ok(!JSON.stringify(view.syncPreview).includes("private"));
  await click("sync-create-all");
  assert.equal(findNode(view.render(cx), "sync-apply").events.on_click, undefined);
  const switchIndex = view.syncPreview.rows.findIndex(row => row.args?.[2] === "pool-herdr");
  assert.ok(!view.syncPreview.rows[switchIndex].checked);
  await click(`sync-item-${switchIndex}`);
  await click("sync-apply");
  assert.deepEqual(writes, ["api-keys openrouter pool-herdr --enabled=false", "sync-account"]);
  assert.equal(view.syncFailed, false);
});

test("Sync never fills an active pending slot with a paused key before applying the pause", async () => {
  for (const mode of ["pool", "separate"]) {
    const { view, cx, click, stubs, writes } = await syncFixture();
    const fallback = stubs.status;
    const item = { kind: "provider", provider: "openrouter", id: "or-1", label: "Fixture" };
    const key = { ...item, pool_mode: mode, enabled: true };
    let legacy = true, active = true, pending = true;
    stubs.status = (on, args) => {
      if (args[0] === "status") return ok({ accounts: [] });
      if (args[0] === "sync-api-keys") return ok({
        supports_herdr_switches: !on || !legacy,
        items: [on ? { ...item, pending, has_key: !pending, allow_herdr: active } :
          { ...item, has_key: true, herdr_paused: true }],
      });
      if (args[0] === "api-keys" && args[1] === "openrouter") {
        if (args[2] === "list") return ok({
          supports_pool_modes: true,
          pool_herdr_enabled: on && legacy ? undefined : mode === "separate" || (on ? active : false),
          keys: [on ? { ...key, allow_herdr: active, pending } : key],
        });
        assert.ok(on);
        writes.push(args.at(-1));
        active = false;
        return ok({});
      }
      return fallback(on, args);
    };
    stubs.transferAPIKey = () => {
      assert.equal(active, false);
      writes.push("transfer");
      pending = false;
      return ok({ id: item.id, updated: true });
    };
    await click("sync-compare");
    assert.ok(!view.syncPreview.rows.some(row => row.apiKeyTransfer));
    assert.match(view.syncPreview.warning, /paused API keys/);
    legacy = false;
    await click("sync-compare");
    await click("sync-api-keys-all");
    assert.equal(findNode(view.render(cx), "sync-apply").events.on_click, undefined);
    const pause = view.syncPreview.rows.findIndex(row => row.keyAccess || row.pausePool);
    assert.equal(Boolean(view.syncPreview.rows[pause].checked), false);
    await click(`sync-item-${pause}`);
    await click("sync-apply");
    assert.deepEqual(writes, [mode === "pool" ? "--enabled=false" : "--separate-herdr=false", "transfer"]);
    assert.equal(view.syncFailed, false);
  }
});

test("Sync refuses stale Pool membership changes after the destination resumes its pool", async () => {
  const { view, click, stubs, writes } = await syncFixture();
  const fallback = stubs.status;
  const key = { id: "or-1", label: "Local", pool_mode: "pool", enabled: true };
  const dest = { supports_pool_modes: true, pool_herdr_enabled: false, keys: [{ ...key, pool_mode: "off" }] };
  stubs.status = (on, args) => {
    if (args[0] === "status") return ok({ accounts: [] });
    if (args.join(" ") === "api-keys openrouter list") {
      return ok(on ? dest : { supports_pool_modes: true, pool_herdr_enabled: false, keys: [key] });
    }
    return fallback(on, args);
  };
  await click("sync-compare");
  assert.equal(view.syncPreview.rows.length, 1);
  await click("sync-item-0");
  dest.pool_herdr_enabled = true;
  await click("sync-apply");
  assert.match(view.syncMessage, /Settings changed/);
  assert.equal(writes.length, 0);
});

test("Older Pool keeps Google access controls without promoting Separate keys on sync", async () => {
  const { view, cx, calls } = await fixture({ view: "settings" });
  const provider = "google-ai-studio";
  const pooled = { id: "gai-1", enabled: true, allow_herdr: true };
  const off = { id: "gai-1", enabled: true };
  const separate = { ...pooled, manual_only: true };
  view.ensureAPIKeyForm(provider, "shared", "Google AI Studio");
  view.apiKeyConfigs[provider] = { keys: [off] };
  expandAPIKeyCard(view, cx, provider);
  const card = view.renderAPIKeyCard({}, (id) => element(id), provider, "shared");
  assert.ok(findNode(card, "api-key-chk-google-ai-studio-shared-gai-1"));
  assert.equal(findNode(card, "google-ai-studio-pool-filters"), undefined);
  assert.equal(findNode(card, "google-ai-studio-shared-api-key-menu"), undefined);
  view.ensureAPIKeyForm("openrouter", "shared", "OpenRouter");
  view.apiKeyConfigs.openrouter = { keys: [] };
  const callsBefore = calls.length;
  view.addAPIKey(cx, "openrouter", "shared", "separate");
  assert.equal(calls.length, callsBefore);
  assert.match(view.apiKeyErrors.openrouter, /Update Herdr Pool/);
  const warnings = new Set();
  const legacy = keys => ({ pool: async () => ({ keys }) });
  const source = key => ({ pool: async () => ({ keys: [key], supports_pool_modes: true }) });
  const compare = (key, keys) => view.readKeySettings(source(key), legacy(keys), provider, new Set(), [], null, warnings);
  assert.equal((await compare(pooled, [off]))[0].args.join(" "), "set gai-1 --allow-herdr=true");
  assert.equal((await compare(off, [pooled]))[0].args.join(" "), "set gai-1 --allow-herdr=false");
  assert.equal(warnings.size, 0);
  assert.equal((await compare(separate, [off])).length, 0);
  assert.equal((await compare(separate, [])).length, 0);
  assert.match([...warnings].join(), /Update.*Separate/);
  assert.equal((await compare(pooled, [{ ...off, pending: true }])).length, 0);
  assert.match([...warnings].join(), /pending Google keys/);
});

test("Google Sync copies Herdr mode separately from Hindsight, including pending slots", async () => {
  const { view } = await syncFixture();
  const machine = keys => ({ pool: async () => ({ keys, supports_pool_modes: true }) });
  const pooled = { id: "gai-1", allow_herdr: true, enabled: true, key_masked: "private" };
  const separate = { ...pooled, manual_only: true, enabled: false };
  const off = { ...pooled, allow_herdr: false, pending: true };
  const compare = (source, target) => view.readKeySettings(machine([source]), machine(target ? [target] : []), "google-ai-studio");
  const rows = await compare(separate, off);
  assert.equal(rows.length, 2);
  assert.equal(rows[0].args.join(" "), "api-keys google-ai-studio set gai-1 --pool-mode=separate");
  assert.match(rows[0].detail, /off → separate/);
  assert.equal(rows[1].args.at(-1), "--enabled=false");
  assert.equal((await compare(pooled, separate))[0].args.at(-1), "--pool-mode=pool");
  assert.equal((await compare(off, pooled))[0].args.at(-1), "--pool-mode=off");
  assert.equal((await compare(separate, separate)).length, 0);
  const [create] = await compare(separate);
  assert.equal(create.args[0], "sync-account");
  const payload = JSON.parse(create.args[1].slice("--json=".length));
  assert.equal(payload.allow_herdr, true);
  assert.equal(payload.manual_only, true);
  assert.equal(payload.enabled, false);
  assert.ok(!JSON.stringify([...rows, create]).includes("private"));
  const stale = { ...pooled, provider: "google-ai-studio", number: 1 };
  const [disabled] = await view.readKeySettings(machine([off]), machine([]), "google-ai-studio", new Set(), [stale]);
  assert.equal(JSON.parse(disabled.args[1].slice("--json=".length)).allow_herdr, false);
});

test("shared OpenRouter and registered provider keys sync Pool modes separately from Hindsight", async () => {
  const { view } = await syncFixture();
  const machine = keys => ({ pool: async () => ({ keys, supports_pool_modes: true }) });
  for (const provider of ["openrouter", "custom-acme-12345678"]) {
    const source = { id: `${provider}-1`, allow_herdr: true, manual_only: true, enabled: true };
    const target = { ...source, manual_only: false, enabled: false };
    const rows = await view.readKeySettings(machine([source]), machine([target]), provider);
    assert.equal(rows[0].args.join(" "), `api-keys ${provider} set ${source.id} --pool-mode=separate`);
    assert.equal(rows[1].args.at(-1), "--enabled=true");
  }
});

test("registered provider sync warns instead of promoting Separate on an older Pool", async () => {
  const { view } = await syncFixture();
  const source = { id: "custom-acme-1", allow_herdr: true, manual_only: true };
  const from = { pool: async () => ({ keys: [source], supports_pool_modes: true }) };
  const to = { pool: async () => ({ keys: [{ id: source.id, allow_herdr: false }] }) };
  const warnings = new Set();
  const rows = await view.readKeySettings(from, to, "custom-acme-12345678", new Set(), [], null, warnings);
  assert.equal(rows.length, 0);
  assert.match([...warnings].join(), /Separate/);
});

test("legacy source access syncs both directions without duplicate access rows or silent Separate demotion", async () => {
  const { view } = await syncFixture();
  const oldSource = keys => ({ pool: async () => ({ keys }) });
  const newDestination = keys => ({ pool: async () => ({ keys, supports_pool_modes: true }) });
  const oldAccount = { id: "or-1", provider: "openrouter", harness: "opencode", allow_herdr: false };
  const offRows = await view.readKeySettings(
    oldSource([{ id: "or-1", allow_herdr: false, enabled: true }]),
    newDestination([{ id: "or-1", allow_herdr: true, enabled: true }]), "openrouter");
  assert.equal(offRows[0].args.at(-1), "--pool-mode=off");

  const separate = { id: "or-1", allow_herdr: true, manual_only: true, enabled: true };
  const warnings = new Set();
  const separateRows = await view.readKeySettings(
    oldSource([{ id: "or-1", allow_herdr: true, enabled: true }]),
    newDestination([separate]), "openrouter", new Set(), [oldAccount], null, warnings);
  assert.equal(separateRows.length, 0);
  assert.match([...warnings].join(), /cannot represent Separate/);
});

test("mode-aware Off creation ignores a stale account snapshot when key flags are omitted", async () => {
  const { view } = await syncFixture();
  const source = { pool: async () => ({ keys: [{ id: "or-1", enabled: true }], supports_pool_modes: true }) };
  const destination = { pool: async () => ({ keys: [], supports_pool_modes: true }) };
  const [row] = await view.readKeySettings(source, destination, "openrouter", new Set(), [
    { id: "or-1", provider: "openrouter", harness: "opencode", allow_herdr: true },
  ]);
  const payload = JSON.parse(row.args[1].slice("--json=".length));
  assert.equal(payload.allow_herdr, false);
  assert.equal(payload.manual_only, undefined);
});

test("new-provider registration preserves Separate only when the destination advertises pool modes", async () => {
  const { view } = await syncFixture();
  const source = { id: "custom-acme-1", allow_herdr: true, manual_only: true, enabled: true };
  const from = { pool: async () => ({ keys: [source], supports_pool_modes: true }) };
  const to = { pool: async () => { throw new Error("synthetic destination should not be queried"); } };
  const registration = { supports_pool_modes: true };
  const supported = await view.readKeySettings(from, to, "custom-acme-12345678", new Set(), [], registration);
  assert.equal(supported[0].args[0], "sync-account");
  assert.equal(JSON.parse(supported[0].args[1].slice("--json=".length)).manual_only, true);

  registration.supports_pool_modes = false;
  const warnings = new Set();
  const older = await view.readKeySettings(from, to, "custom-acme-12345678", new Set(), [], registration, warnings);
  assert.equal(older.length, 0);
  assert.match([...warnings].join(), /Separate/);
});

test("Sync can copy remote to remote, clears previous selections and never writes to the source", async () => {
  const { view, cx, click, writes, stubs } = await syncFixture();
  await click("sync-compare");
  await click("sync-item-0");
  await click("sync-from-1");
  assert.equal(view.syncPreview, null);
  assert.ok(!findNode(view.render(cx), "sync-compare"));
  await click("sync-to-2");
  const original = stubs.status;
  stubs.status = (on, args) => args[0] === "status" ? ok({ defaults: { gpu_access: on === "vps" } }) : original(on, args);
  await click("sync-compare");
  assert.ok(!findNode(view.render(cx), "sync-apply").events.on_click);
  await click("sync-item-0");
  await click("sync-apply");
  assert.deepEqual(writes, [["office", "config", "set", "--gpu-access=true"]]);
});

test("the footer Sync button opens the Sync tab directly", async () => {
  const { view, cx, overlays } = await fixture({ view: "bar" });
  eventFor(view.render(cx), "usage-sync-btn", "on_click")(null, cx);
  assert.equal(overlays.at(-1).props.tab, "sync");
});

test("Sync skips pending accounts without offering key input or opening a terminal", async () => {
  const { view, cx, commands } = await fixture({ view: "settings", tab: "sync" });
  const accounts = ["codex", "agy", "opencode", "kimi", "zcode"].map(harness =>
    ({ id: harness + "-1", harness, number: 1, label: harness, vault_path: "private-vault" }));
  let created = false;
  const machine = source => ({ pool: async args => {
    if (args[0] === "status") return { accounts: source ? [...accounts, { id: "or-1", provider: "openrouter", harness: "opencode" }] : created ? accounts.map(a => ({...a, pending:true})) : [] };
    if (args[1] === "providers") return { providers: [] };
    if (args[0] === "router") return { revision: 1, entries: [], providers: [] };
    if (args[0] === "sync-api-keys" && args[1] === "list") return { items: [] };
    assert.equal(args[2], "list");
    return { keys: (source || created) && args[1] === "openrouter"
      ? [{ id: "or-1", label: "Team", pending: !source, key_masked: "private-mask" }] : [] };
  } });
  const first = await view.readSyncPlan(machine(true), machine(false));
  assert.equal(first.rows.filter(r => r.args[0] === "sync-account").length, 6);
  assert.doesNotMatch(JSON.stringify(first.rows), /private-mask|private-vault/);
  created = true;
  const plan = await view.readSyncPlan(machine(true), machine(false));
  assert.equal(plan.rows.length, 0);
  assert.equal(plan.missingCount, 0);
  assert.equal(plan.missing.length, 0);
  view.syncPreview = plan;
  const tree = view.render(cx);
  for (const id of ["sync-setup-keys", "sync-key-all", "sync-key-0"]) assert.ok(!findNode(tree, id));
  assert.equal(commands.length, 0);
});

test("one checked missing account keeps its number and settings, then reads back from the destination", async () => {
  const { click, view, stubs } = await syncFixture();
  const accounts = [1, 2].map(number => ({ number, harness: "codex", id: "codex-" + number,
    label: "Account " + number, show_usage: true, allow_herdr: false, enabled_models: ["m"],
    disabled_efforts: { m: ["low"] }, vault_path: "never-copy" }));
  const saved = [];
  let reconciles = 0;
  const original = stubs.status;
  stubs.status = (on, args) => {
    if (args[0] === "status") return ok({accounts: on ? saved : accounts});
    if (args[0] === "sync-account") {
      assert.equal(on, "vps");
      const data = JSON.parse(args[1].slice(7));
      assert.ok(!args[1].includes("never-copy"));
      saved.push(data);
      return ok({created:true, id:data.id});
    }
    if (args[0] === "reconcile") {
      assert.equal(on, "vps");
      reconciles++;
      return ok({});
    }
    return original(on, args);
  };
  await click("sync-compare");
  await click("sync-create-all");
  await click("sync-item-0");
  await click("sync-apply");
  assert.deepEqual(saved.map(a => a.id), ["codex-2"]);
  assert.deepEqual(saved[0].disabled_efforts, { m: ["low"] });
  assert.equal(reconciles, 1);
  assert.match(view.syncMessage, /1 of 1 changes verified/);
  assert.equal(view.syncPreview.rows[0].accountID, "codex-1");
});

test("Sync verifies the saved priority order even when a new catalog offers more routes", async () => {
  const { view, click, stubs } = await syncFixture();
  const base = stubs.status;
  const routes = ["first", "later", "absent"].map(model => ({ id: model, model, provider: "go", enabled: true }));
  let saved;
  stubs.status = (on, args) => {
    if (args[0] === "status") return ok({accounts: []});
    if (args[0] !== "router") return base(on, args);
    if (args[1] === "set-models") {
      saved = JSON.parse(args[3].slice("--entries-json=".length));
      assert.equal(saved.length, 1);
      return ok({});
    }
    const models = saved ? [{id:"first"}, {id:"later"}] : [{id:"first"}];
    return ok({ revision: saved ? 2 : 1, entries: on ? saved || [] : routes,
      providers: [{id:"go", available:true, models}] });
  };
  await click("sync-compare");
  await click("sync-item-0");
  await click("sync-apply");
  assert.equal(view.syncFailed, false);
  assert.match(view.syncMessage, /1 of 1 changes verified/);
  assert.equal(view.syncPreview.rows[0].expectedRoutes.length, 2);
});

test("Sync all API keys checkbox copies only missing/empty API keys in order and skips OAuth accounts", async () => {
  const { view, cx, click, stubs } = await syncFixture();
  const dstAccounts = [
    { id: "or-1", harness: "opencode", provider: "openrouter", number: 1, label: "OpenRouter 1", allow_herdr: true, pending: true },
    { id: "gai-1", harness: "opencode", provider: "google-ai-studio", number: 1, label: "Google 1", allow_herdr: true },
  ];
  const dstKeys = {
    openrouter: [{ id: "or-1", label: "OpenRouter 1", enabled: true, pending: true }],
    "google-ai-studio": [{ id: "gai-1", label: "Google 1", enabled: true, pending: false }],
  };
  const dstAPIItems = [
    { kind: "provider", provider: "openrouter", id: "or-1", label: "OpenRouter 1", has_key: false, pending: true },
    { kind: "provider", provider: "google-ai-studio", id: "gai-1", label: "Google 1", has_key: true, pending: false },
    { kind: "jev_opencode", id: "jev-opencode-key", label: "JEV OpenCode API key", has_key: false, pending: true },
  ];
  const srcAccounts = [
    { id: "agy-1", harness: "agy", number: 1, label: "AGY 1", show_usage: true, allow_herdr: true },
    { id: "codex-1", harness: "codex", number: 1, label: "CODEX 1", show_usage: true, allow_herdr: true },
    { id: "zcode-1", harness: "zcode", number: 1, label: "ZCODE 1", show_usage: true, allow_herdr: true },
    { id: "or-1", harness: "opencode", provider: "openrouter", number: 1, label: "OpenRouter 1", allow_herdr: true },
    { id: "gai-1", harness: "opencode", provider: "google-ai-studio", number: 1, label: "Google 1", allow_herdr: true },
    { id: "gai-2", harness: "opencode", provider: "google-ai-studio", number: 2, label: "Google 2", allow_herdr: true },
  ];
  const srcAPIItems = [
    { kind: "provider", provider: "openrouter", id: "or-1", label: "OpenRouter 1", has_key: true, pending: false },
    { kind: "provider", provider: "google-ai-studio", id: "gai-1", label: "Google 1", has_key: true, pending: false },
    { kind: "provider", provider: "google-ai-studio", id: "gai-2", label: "Google 2", has_key: true, pending: false },
    { kind: "account", harness: "zcode", id: "zcode-1", label: "ZCODE 1", has_key: true, pending: false, needs_containers: true },
    { kind: "jev_opencode", id: "jev-opencode-key", label: "JEV OpenCode API key", has_key: true, pending: false },
  ];
  const log = [];
  const base = stubs.status;
  stubs.status = (on, args) => {
    if (args[0] === "status") return ok({ accounts: on ? dstAccounts : srcAccounts });
    if (args[0] === "api-keys" && args[1] === "providers") return ok({ providers: [] });
    if (args[0] === "api-keys" && args[2] === "list") {
      const prov = args[1];
      if (!on) {
        if (prov === "openrouter") return ok({ keys: [{ id: "or-1", label: "OpenRouter 1", enabled: true }] });
        if (prov === "google-ai-studio") return ok({ keys: [{ id: "gai-1", label: "Google 1", enabled: true }, { id: "gai-2", label: "Google 2", enabled: true }] });
        return ok({ keys: [] });
      }
      return ok({ keys: dstKeys[prov] || [] });
    }
    if (args[0] === "sync-api-keys" && args[1] === "list") return ok({ items: on ? dstAPIItems : srcAPIItems });
    if (args[0] === "sync-account") {
      const data = JSON.parse(args[1].slice(7));
      log.push(["create", data.id]);
      if (data.provider) {
        (dstKeys[data.provider] ||= []).push({ id: data.id, label: data.label, enabled: data.enabled, pending: true });
        dstAccounts.push({ ...data, pending: true });
        dstAPIItems.push({ kind: "provider", provider: data.provider, id: data.id, label: data.label, has_key: false, pending: true });
      } else {
        dstAccounts.push({ ...data, pending: true });
        dstAPIItems.push({ kind: "account", harness: data.harness, id: data.id, label: data.label, has_key: false, pending: true });
      }
      return ok({ created: true, id: data.id });
    }
    if (args[0] === "reconcile") {
      log.push(["reconcile"]);
      return ok({});
    }
    return base(on, args);
  };
  stubs.transferAPIKey = (args) => {
    const idArg = args.find((a) => a.startsWith("--id="));
    const id = idArg ? idArg.slice(5) : "jev-opencode-key";
    log.push(["transfer", args[3], args[4], id]);
    const item = dstAPIItems.find((i) => i.id === id);
    if (item) { item.has_key = true; item.pending = false; }
    for (const list of Object.values(dstKeys)) {
      const k = list.find((e) => e.id === id);
      if (k) k.pending = false;
    }
    return ok({ id, updated: true });
  };

  await click("sync-compare");
  const keyRows = view.syncPreview.rows.filter((r) => r.apiKeyTransfer);
  // gai-1 already exists with a key on destination, agy-1 and codex-1 are OAuth -> only 4 keys offered
  assert.deepEqual([...keyRows.map((r) => r.apiKeyTransfer.id)], ["or-1", "gai-2", "zcode-1", "jev-opencode-key"]);
  assert.ok(view.syncPreview.rows.every((r) => !r.checked), "all checkboxes start unchecked");

  // Toggle Sync all API keys on -> checks 4 keys + auto-checks ONLY gai-2 and zcode-1 Create rows (NOT agy-1 or codex-1!)
  await click("sync-api-keys-all");
  const checkedIDs = [...view.syncPreview.rows.filter((r) => r.checked).map((r) => r.accountID || `key:${r.apiKeyTransfer.id}`)];
  assert.deepEqual(checkedIDs, ["zcode-1", "gai-2", "key:or-1", "key:gai-2", "key:zcode-1", "key:jev-opencode-key"]);

  // Toggling Sync all API keys off cleanly clears the auto-checked Create rows too
  await click("sync-api-keys-all");
  assert.equal(view.syncPreview.rows.filter((r) => r.checked).length, 0);

  // Re-check Sync all API keys, then manually uncheck Create zcode-1 -> Apply must be blocked with clear message
  await click("sync-api-keys-all");
  const zcodeCreateIdx = view.syncPreview.rows.findIndex((r) => r.accountID === "zcode-1");
  await click(`sync-item-${zcodeCreateIdx}`);
  const blockedTree = view.render(cx);
  assert.equal(findNode(blockedTree, "sync-apply").events.on_click, undefined);
  assert.ok(hasText(blockedTree, "Select Create for zcode-1 before copying its API key."));

  // Re-check Create zcode-1 and Apply -> Creates run before transfers, then reconcile runs once!
  await click(`sync-item-${zcodeCreateIdx}`);
  await click("sync-apply");
  assert.equal(view.syncFailed, false);
  assert.match(view.syncMessage, /6 of 6 changes verified/);
  assert.deepEqual(log, [
    ["create", "zcode-1"],
    ["create", "gai-2"],
    ["transfer", "", "vps", "or-1"],
    ["transfer", "", "vps", "gai-2"],
    ["transfer", "", "vps", "zcode-1"],
    ["transfer", "", "vps", "jev-opencode-key"],
    ["reconcile"],
  ]);
  // OAuth accounts agy-1 and codex-1 were never created or copied
  assert.deepEqual([...view.syncPreview.rows.filter((r) => r.apiKeyTransfer)], []);
  assert.deepEqual([...view.syncPreview.rows.filter((r) => r.accountID).map((r) => r.accountID)], ["agy-1", "codex-1"]);
});

test("Sync degrades gracefully with a warning when an older Pool CLI lacks sync-api-keys", async () => {
  const { view, click, stubs } = await syncFixture();
  const base = stubs.status;
  stubs.status = (on, args) => {
    if (args[0] === "sync-api-keys") return { code: 2, stderr: "unknown command" };
    return base(on, args);
  };
  await click("sync-compare");
  assert.equal(view.syncFailed, false);
  assert.match(view.syncPreview.warning, /Update Herdr Pool/);
  assert.equal(view.syncPreview.rows.length, 2);
});

test("Sync offers Command Code setup and key transfer only to a compatible destination", async () => {
  const { view, click, stubs, writes } = await syncFixture();
  const base = stubs.status;
  const destination = { harnesses: [{ id: "opencode" }], accounts: [] };
  const key = { kind: "account", harness: "opencode", auth_provider: "commandcode", id: commandCodeAccount.id, has_key: true };
  stubs.status = (on, args) => {
    if (args[0] === "status") return ok(on ? destination : { accounts: [commandCodeAccount], harnesses: commandCodeHarnesses });
    if (args[0] === "sync-api-keys") return ok({ items: on ? [] : [key] });
    return base(on, args);
  };
  await click("sync-compare");
  assert.match(view.syncPreview.warning, /Update Herdr Pool/);
  assert.ok(!view.syncPreview.rows.some(r => r.accountID || r.apiKeyTransfer));
  destination.harnesses = commandCodeHarnesses;
  await click("sync-compare");
  assert.ok(view.syncPreview.rows.some(r => r.accountID === key.id));
  assert.ok(view.syncPreview.rows.some(r => r.apiKeyTransfer?.id === key.id && r.requiresAccount === key.id));
  destination.accounts = [{ id: key.id, harness: "opencode" }];
  await click("sync-compare");
  assert.match(view.syncPreview.warning, /different provider/);
  assert.ok(!view.syncPreview.rows.some(r => r.accountID || r.apiKeyTransfer));
  assert.equal(writes.length, 0);
});

test("Command Code API keys sync as OpenCode accounts with auth-provider identity", async () => {
  const { machineMod } = await fixture();
  const ccAccount = { id: "commandcode-1", harness: "opencode", auth_provider: "commandcode", label: "Command Code Account" };
  const row = machineMod.createAccountRow(ccAccount, null, null, false, false);
  const parsedArgs = JSON.parse(row.args[1].slice(7));
  assert.equal(parsedArgs.auth_provider, "commandcode");
  assert.equal(parsedArgs.harness, "opencode");

  // Invalid Command Code identities are rejected.
  const invalidAccount = { id: "commandcode-bad", harness: "agy", auth_provider: "commandcode", label: "Bad" };
  assert.throws(() => machineMod.createAccountRow(invalidAccount, null, null, false, false), /Invalid Command Code account identity/);
  assert.throws(() => machineMod.createAccountRow({ ...ccAccount, id: "commandcode-0" }, null, null, false, false), /Invalid Command Code account identity/);
  assert.throws(() => machineMod.createAccountRow({ ...ccAccount, id: "commandcode-01" }, null, null, false, false), /Invalid Command Code account identity/);
  assert.throws(() => machineMod.createAccountRow(ccAccount, "openrouter", { id: "commandcode-1" }, false, false), /Invalid Command Code account identity/);
  assert.throws(() => machineMod.createAccountRow({ ...ccAccount, provider: "openrouter" }, null, null, false, false), /Invalid Command Code account identity/);

  // Account matching in settingsSyncPlan distinguishes destinations by auth_provider.
  const source = { accounts: [{ id: "commandcode-1", harness: "opencode", auth_provider: "commandcode", label: "New Label" }] };
  const destinationMatch = { accounts: [{ id: "commandcode-1", harness: "opencode", auth_provider: "commandcode", label: "Old Label" }] };
  const destinationMismatch = { accounts: [{ id: "commandcode-1", harness: "opencode", label: "Ordinary OpenCode" }] };

  const planMatch = machineMod.settingsSyncPlan(source, destinationMatch);
  assert.equal(planMatch.length, 1, "matches account with same auth_provider");

  const planMismatch = machineMod.settingsSyncPlan(source, destinationMismatch);
  assert.equal(planMismatch.length, 0, "does not match ordinary opencode account with commandcode account");

  // Command Code account key rows are transferable and retain provider identity.
  const sourceKeys = { items: [{ kind: "account", harness: "opencode", auth_provider: "commandcode", id: "commandcode-1", has_key: true }] };
  const syncRows = machineMod.apiKeySyncRows(sourceKeys, { items: [] });
  assert.equal(syncRows.length, 1, "Command Code accounts support API key sync transfers");
  assert.deepEqual({ ...syncRows[0].apiKeyTransfer }, {
    kind: "account", harness: "opencode", auth_provider: "commandcode", id: "commandcode-1",
  });
  assert.equal(machineMod.apiKeySyncRows(sourceKeys, { items: [{ kind: "account", harness: "opencode", id: "commandcode-1", has_key: false }] }).length, 0,
    "an ordinary OpenCode destination with the same ID suppresses the transfer");
  assert.equal(machineMod.apiKeySyncRows({ items: [{ kind: "provider", provider: "openrouter", id: "commandcode-1", auth_provider: "commandcode", has_key: true }] }, { items: [] }).length, 0,
    "shared API providers cannot carry account auth_provider metadata");

  let invocation;
  await machineMod.transferAPIKey("source", "destination", syncRows[0].apiKeyTransfer, {
    exec: async (...args) => { invocation = args; return { code: 0, stdout: '{"id":"commandcode-1","updated":true}', stderr: "" }; },
  });
  assert.deepEqual(Array.from(invocation[1].slice(5)), ["sync-api-keys", "export", "--kind=account", "--id=commandcode-1"],
    "the export command identifies Command Code through the account record without an unsupported flag");
  await assert.rejects(() => machineMod.transferAPIKey("source", "destination", {
    kind: "account", harness: "agy", auth_provider: "commandcode", id: "commandcode-1",
  }, { exec: async () => assert.fail("invalid destination identity must be rejected before transfer") }), /Invalid account auth provider/);
});

test("JEV model knowledge panel renders source state, coverage, errors and limits", async () => {
  const f = await fixture({ view: "settings", tab: "jev" });
  const soon = new Date(Date.now() + 90 * 60_000).toISOString();
  const before = new Date(Date.now() - 5 * 60_000).toISOString();
  f.view.jevCardsKnown = true;
  f.view.jevCards = {
    enabled_models: 14,
    running: true,
    sources: [
      { id: "modelsdev", configured: true, full: 8, partial: 2, missing: 1, pending: 1, last_success: before, next_check: soon },
      { id: "benchlm", configured: false, full: 0, partial: 0, missing: 0, pending: 0,
        error: "BenchLM key missing", used: 5, limit: 20, reset_at: soon },
      { id: "aa", configured: true, full: 10, partial: 0, missing: 0, pending: 0, used: 1, limit: 10 },
    ],
  };
  const tree = f.view.render(f.cx);
  assert.ok(findNode(tree, "jev-cards-panel"));
  assert.ok(findNode(tree, "jev-cards-source-modelsdev"));
  assert.ok(hasText(tree, "Models.dev"));
  assert.ok(hasText(tree, "BenchLM"));
  assert.ok(hasText(tree, "Artificial Analysis"));
  assert.ok(hasText(tree, "14 enabled models"));
  assert.ok(hasText(tree, "Refreshing…"));
  assert.ok(hasText(tree, "8 full · 2 partial · 1 missing · 1 pending"));
  assert.ok(containsText(tree, "5 / 20"));
  assert.ok(containsText(tree, "resets in"));
  assert.ok(containsText(tree, "BenchLM key missing"));
  assert.ok(hasText(tree, "Key needed"));
  assert.ok(hasText(tree, "Key saved"));
  assert.ok(hasText(tree, "Built in"));
  assert.ok(containsText(tree, "next check"));
  assert.ok(containsText(tree, "last success"));
  assert.ok(containsText(tree, "Coverage shows"));
  assert.ok(findNode(tree, "jev-cards-refresh-btn"));
  assert.equal(findNode(tree, "jev-cards-key-benchlm"), undefined);
  assert.equal(findNode(tree, "jev-cards-key-aa"), undefined);
  f.view.target.pool = async () => ({ cards: f.view.jevCards });
  eventFor(tree, "jev-cards-manage-keys", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.equal(f.view.settingsTab, "credentials");
  assert.ok(findNode(f.view.render(f.cx), "jev-cards-key-benchlm"));
});

test("global Model Info shows read-only automatic matches with filters and search", async () => {
  const f = await fixture({ view: "settings" });
  const requests = [];
  f.view.target.pool = async (args) => {
    requests.push([...args]);
    if (args[1] === "priority") return { revision: 1, entries: [], providers: [] };
    if (args[2] === "aliases") return { aliases: [
      { source:"benchlm", from:"vendor/model@2026-06-04", to:"mapped/model", origin:"jev", active:true, status:"partial", version:"v1" },
      { source:"aa", from:"vendor/missing@2026-06-04", to:"", automatic:"attempted/model", reason:"conflicting_releases", origin:"auto", active:true, status:"missing", version:"v2" },
      { source:"aa", from:"deepseek/r1@2026-01-01", to:"public/deepseek-r1", origin:"jev", active:true, status:"full", version:"v4" },
      { source:"benchlm", from:"vendor/direct-no-reference", to:"vendor/direct-no-reference", origin:"auto", active:true, status:"missing", version:"v8" },
      { source:"aa", from:"vendor/jev-no-reference", to:"public/jev-no-reference", origin:"jev", active:true, status:"missing", version:"v9" },
      { source:"modelsdev", from:"provider/model", to:"provider/model", origin:"auto", active:true, status:"full", version:"v5" },
      { source:"modelsdev", from:"harness::local-model", to:"", automatic:"provider/local-model", origin:"auto", active:true, status:"partial", version:"v3" },
      { source:"benchlm", from:"old/custom", to:"hidden/model", origin:"custom", active:true, status:"full", version:"v6" },
      { source:"aa", from:"old/builtin", to:"hidden/builtin", origin:"builtin", active:true, status:"full", version:"v7" },
    ] };
    return { cards: { sources: [
      { id: "modelsdev", configured: true }, { id: "benchlm", configured: false }, { id: "aa", configured: true },
    ] } };
  };
  const settings = f.view.render(f.cx);
  eventFor(settings, "settings-tab-credentials", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.deepEqual(requests, [["jev", "status"], ["jev", "priority", "--scope=cards"], ["jev", "cards", "aliases"]]);
  const tree = f.view.render(f.cx);
  assert.ok(hasText(tree, "Model source API keys"));
  assert.ok(containsText(tree, "excluded from Sync"));
  assert.ok(containsText(tree, "Models.dev is built in"));
  assert.equal(findNode(tree, "jev-cards-key-modelsdev"), undefined);
  assert.equal(findNode(tree, "jev-cards-refresh-btn"), undefined);
  for (const id of ["benchlm", "aa"]) {
    const input = findNode(tree, `jev-cards-key-${id}`).inputState;
    assert.equal(input.masked, true);
    assert.equal(input.value(), "");
  }
  assert.ok(hasText(findNode(tree, "jev-cards-save-benchlm"), "Save"));
  assert.equal(findNode(tree, "jev-cards-clear-benchlm"), undefined);
  assert.ok(hasText(findNode(tree, "jev-cards-save-aa"), "Replace"));
  assert.ok(hasText(findNode(tree, "jev-cards-clear-aa"), "Clear"));
  assert.ok(findNode(tree, "jev-cards-account-benchlm"));
  assert.ok(findNode(tree, "jev-cards-account-aa"));
  assert.ok(containsText(tree, "vendor/model@2026-06-04 → mapped/model"));
  assert.ok(containsText(tree, "JEV match · Partial scores"));
  assert.ok(findNode(tree, "jev-alias-row-aa-v4"), "JEV matches are shown by default");
  assert.equal(findNode(tree, "jev-alias-to"), undefined);
  for (const id of ["jev-alias-edit-aa-v4", "jev-alias-disable-aa-v4", "jev-alias-reset-aa-v4", "jev-alias-save-aa-v4"]) assert.equal(findNode(tree, id), undefined);
  assert.deepEqual(requests.filter((a) => a[2] === "aliases").map((a) => a.length), [3], "viewing and filtering matches does not mutate them");

  eventFor(tree, "jev-alias-filter-jev", "on_click")(null, f.cx);
  let filtered = f.view.render(f.cx);
  assert.ok(findNode(filtered, "jev-alias-row-aa-v4"));
  assert.ok(findNode(filtered, "jev-alias-row-benchlm-v1"));
  assert.equal(findNode(filtered, "jev-alias-row-aa-v2"), undefined);
  eventFor(filtered, "jev-alias-filter-unmatched", "on_click")(null, f.cx);
  filtered = f.view.render(f.cx);
  assert.ok(findNode(filtered, "jev-alias-row-aa-v2"));
  assert.ok(findNode(filtered, "jev-alias-row-modelsdev-v3"));
  assert.equal(findNode(filtered, "jev-alias-row-benchlm-v8"), undefined, "direct matches with no reference stay out of Unmatched");
  assert.ok(findNode(filtered, "jev-alias-row-aa-v9") === undefined, "JEV matches with no reference stay out of Unmatched");
  assert.ok(containsText(filtered, "Unmatched · No scores · Multiple releases"));
  assert.equal(containsText(findNode(filtered, "jev-alias-row-aa-v2"), "→ attempted/model"), false, "attempted IDs are not shown as confirmed destinations");
  assert.equal(findNode(filtered, "jev-alias-row-modelsdev-v5"), undefined, "exact direct IDs are not unresolved");
  eventFor(filtered, "jev-alias-filter-all", "on_click")(null, f.cx);
  filtered = f.view.render(f.cx);
  assert.ok(findNode(filtered, "jev-alias-row-modelsdev-v5"));
  assert.ok(findNode(filtered, "jev-alias-row-benchlm-v8"));
  assert.ok(containsText(findNode(filtered, "jev-alias-row-benchlm-v8"), "Direct ID · No scores"));
  assert.ok(findNode(filtered, "jev-alias-row-aa-v9"));
  assert.equal(findNode(filtered, "jev-alias-row-benchlm-v6"), undefined, "legacy custom mappings are hidden");
  assert.equal(findNode(filtered, "jev-alias-row-aa-v7"), undefined, "legacy builtin mappings are hidden");
  f.view.jevAliasSearch.set_value("deepseek");
  f.view.jevAliasSearch.handlers.change(null, f.cx);
  filtered = f.view.render(f.cx);
  assert.ok(findNode(filtered, "jev-alias-row-aa-v4"));
  assert.equal(findNode(filtered, "jev-alias-row-modelsdev-v5"), undefined);
  assert.equal(requests.some((a) => a[3] === "set" || a[3] === "reset" || a[3] === "disable"), false);
  eventFor(tree, "jev-cards-account-benchlm", "on_click")(null, f.cx);
  assert.ok(f.calls.some((call) => call.command === "xdg-open" && call.args[0] === "https://data.benchlm.ai/account"));
  eventFor(tree, "jev-cards-account-aa", "on_click")(null, f.cx);
  assert.ok(f.calls.some((call) => call.command === "xdg-open" && call.args[0] === "https://artificialanalysis.ai/api-key-management-redirect"));
});

test("remote Model Info match list remains read-only and does not call local alias CLI", async () => {
  const f = await fixture({ view: "settings", tab: "credentials", machine: "VPS" });
  const calls = [];
  f.view.target.machine = "VPS";
  f.view.target.pool = async (args) => { calls.push([...args]); return {}; };
  f.view.jevAliases = [{ source:"aa", from:"vendor/model@2026-06-04", version:"v1", active:true, origin:"jev", status:"full" }];
  f.view.jevAliasesLoaded = true;
  const tree = f.view.render(f.cx);
  assert.equal(findNode(tree, "jev-aliases-list"), undefined);
  assert.equal(findNode(tree, "jev-alias-to"), undefined);
  assert.deepEqual(calls, []);
});

test("Model Info can retry an initial status error without showing raw command output", async () => {
  const f = await fixture({ view: "settings", tab: "credentials" });
  f.view.target.pool = async () => { throw new Error("unfiltered command output"); };
  f.view.refreshJevStatus(f.cx);
  await Promise.all(f.tasks);
  const error = f.view.render(f.cx);
  assert.ok(containsText(error, "Could not load model sources"));
  assert.ok(!containsText(error, "unfiltered command output"));
  f.view.target.pool = async () => ({ cards: { sources: [{ id: "aa", configured: false }] } });
  eventFor(error, "jev-cards-retry", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  const loaded = f.view.render(f.cx);
  assert.equal(findNode(loaded, "jev-cards-retry"), undefined);
  assert.ok(findNode(loaded, "jev-cards-key-aa"));
  assert.ok(hasText(findNode(loaded, "jev-cards-source-aa"), "Not set"));
});

test("JEV model knowledge refresh keeps the newest reply and reuses status polling", async () => {
  const f = await fixture({ view: "settings", tab: "jev" });
  const pending = [];
  f.view.target.pool = (args) => new Promise((resolve) => pending.push({ args: [...args], resolve }));
  f.view.refreshJevStatus(f.cx);
  f.view.refreshJevCards(f.cx);
  assert.deepEqual(pending.map((call) => call.args), [
    ["jev", "status"],
    ["jev", "cards", "refresh", "--background"],
  ]);
  pending[0].resolve({ cards: { enabled_models: 1, sources: [{ id: "modelsdev", full: 1 }] } });
  await Promise.resolve();
  pending[1].resolve({ enabled_models: 2, sources: [{ id: "modelsdev", full: 2 }] });
  await Promise.all(f.tasks);
  assert.equal(f.view.jevCards.enabled_models, 2);
  assert.equal(f.view.jevCards.sources[0].full, 2, "the older status reply cannot replace the cards command reply");

  f.view.refreshJevStatus(f.cx);
  assert.equal(pending.length, 3);
  pending[2].resolve({ cards: { enabled_models: 3, sources: [{ id: "aa", full: 3 }] } });
  await Promise.all(f.tasks);
  assert.equal(f.view.jevCards.enabled_models, 3);
  assert.equal(f.view.jevCards.sources[0].id, "aa");
});

test("JEV model source keys are staged privately, never in argv, and cleaned up", async () => {
  const f = await fixture({ view: "settings", tab: "credentials" });
  f.view.jevCards = { sources: [{ id: "benchlm", configured: false }] };
  const calls = [];
  f.view.target.pool = async (args) => {
    calls.push([...args]);
    return { enabled_models: 3, sources: [{ id: "benchlm", configured: true, full: 3 }] };
  };
  const input = f.view.jevCardsKeyInputs.benchlm;
  assert.equal(input.masked, true);
  input.set_value("  bench-secret  ");
  eventFor(f.view.render(f.cx), "jev-cards-save-benchlm", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.deepEqual(calls, [["jev", "cards", "set-key", "benchlm", "--file", "/tmp/private-key-dir/key"]]);
  assert.ok(!JSON.stringify(calls).includes("bench-secret"));
  assert.deepEqual(f.writes, [{ path: "/tmp/private-key-dir/key", content: "bench-secret", mode: null }]);
  assert.equal(input.value(), "");
  assert.equal(f.view.jevCards.sources[0].configured, true);
  assert.ok(hasText(findNode(f.view.render(f.cx), "jev-cards-save-benchlm"), "Replace"));
  assert.match(f.view.jevCardsNotice, /BenchLM key saved locally/);
  const execs = f.calls.filter((call) => ["mktemp", "rm", "rmdir"].includes(call.command))
    .map((call) => [call.command, Array.from(call.args)]);
  assert.deepEqual(execs, [
    ["mktemp", ["-d"]],
    ["rm", ["-f", "--", "/tmp/private-key-dir/key"]],
    ["rmdir", ["--", "/tmp/private-key-dir"]],
  ]);
});

test("JEV model source key errors hide the pasted secret and keep it for retry", async () => {
  const f = await fixture({ view: "settings", tab: "credentials" });
  f.view.target.pool = async () => { throw new Error("rejected bench-secret"); };
  const input = f.view.jevCardsKeyInputs.benchlm;
  input.set_value("bench-secret");
  f.view.saveJevCardsKey(f.cx, "benchlm");
  await Promise.all(f.tasks);
  assert.match(f.view.jevCardsError, /rejected/);
  assert.ok(!f.view.jevCardsError.includes("bench-secret"));
  assert.match(f.view.jevCardsError, /••••/);
  assert.equal(input.value(), "bench-secret");
  assert.ok(f.calls.some((call) => call.command === "rm" && call.args.includes("/tmp/private-key-dir/key")));
});

test("Model Info accepts Enter to replace a key, rejects empty input, and clears that source alone", async () => {
  const f = await fixture({ view: "settings", tab: "credentials" });
  const calls = [];
  const cards = (aa) => ({ enabled_models: 1, sources: [{ id: "benchlm", configured: true }, { id: "aa", configured: aa }] });
  f.view.jevCards = cards(true);
  f.view.target.pool = async (args) => {
    calls.push([...args]);
    return cards(args[2] !== "clear-key");
  };
  const input = findNode(f.view.render(f.cx), "jev-cards-key-aa").inputState;
  input.set_value("aa-secret");
  input.handlers.submit(null, f.cx);
  await Promise.all(f.tasks);
  assert.equal(input.value(), "");
  assert.ok(containsText(f.view.render(f.cx), "Artificial Analysis key saved locally"));
  input.handlers.submit(null, f.cx);
  assert.match(f.view.jevCardsError, /Paste your Artificial Analysis API key/);
  assert.equal(f.view.jevCardsNotice, "");
  eventFor(f.view.render(f.cx), "jev-cards-clear-aa", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.deepEqual(calls, [
    ["jev", "cards", "set-key", "aa", "--file", "/tmp/private-key-dir/key"],
    ["jev", "cards", "clear-key", "aa"],
  ]);
  const tree = f.view.render(f.cx);
  assert.equal(findNode(tree, "jev-cards-clear-aa"), undefined);
  assert.ok(findNode(tree, "jev-cards-clear-benchlm"));
  assert.ok(containsText(tree, "Artificial Analysis key cleared"));
});

test("JEV model source key controls stay on the local machine", async () => {
  const f = await fixture({ view: "settings", tab: "credentials", machine: "VPS" });
  f.select("VPS");
  f.view.target = f.target("VPS");
  f.view.jevCardsKnown = true;
  f.view.jevCards = { enabled_models: 1, sources: [{ id: "benchlm", configured: false }] };
  const tree = f.view.render(f.cx);
  assert.equal(findNode(tree, "jev-cards-key-benchlm"), undefined);
  assert.equal(findNode(tree, "jev-cards-save-benchlm"), undefined);
  assert.equal(findNode(tree, "jev-cards-account-benchlm"), undefined);
  assert.ok(containsText(tree, "stored on the local machine"));

  const calls = [];
  f.view.target.pool = async (args) => { calls.push([...args]); return {}; };
  f.view.jevCardsKeyInputs.benchlm.set_value("remote-secret");
  f.view.saveJevCardsKey(f.cx, "benchlm");
  await Promise.all(f.tasks);
  assert.deepEqual(calls, []);
  assert.ok(f.notifications.some((note) => /Save model source key on VPS/.test(note.title)));
  assert.ok(!JSON.stringify(f.notifications).includes("remote-secret"));
});

test("JEV model knowledge panel stays compatible when the CLI omits cards", async () => {
  const f = await fixture({ view: "settings", tab: "jev" });
  f.view.target.pool = async () => ({ ready: true, effective_provider: "typesafe", effective_model: "jev-1.14.0" });
  f.view.refreshJevStatus(f.cx);
  await Promise.all(f.tasks);
  assert.equal(f.view.jevCards, null);
  assert.equal(f.view.jevCardsKnown, true);
  const tree = f.view.render(f.cx);
  assert.ok(containsText(tree, "Update Herdr Pool"));
  assert.equal(findNode(tree, "jev-cards-key-benchlm"), undefined);
  eventFor(tree, "settings-tab-credentials", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  const credentials = f.view.render(f.cx);
  assert.ok(containsText(credentials, "Update Herdr Pool"));
  assert.equal(findNode(credentials, "jev-cards-key-aa"), undefined);
});

test("usage-bar model notes are private from JEV while API key notes stay unchanged", async () => {
  const settings = await fixture({ view: "settings", tab: "accounts" });
  assert.match(settings.view.modelNoteInput.placeholder, /private from JEV/i);
  assert.doesNotMatch(settings.view.modelNoteInput.placeholder, /JEV \/ Orchestrator/);
  const space = await fixture({ view: "space-policy", space: { id: "space-1", name: "Project", folder: "/projects/repo" } });
  assert.match(space.view.modelNoteInput.placeholder, /private from JEV/i);
  assert.doesNotMatch(space.view.modelNoteInput.placeholder, /JEV \/ Orchestrator/);

  const account = {
    id: "acc-1", harness: "codex", label: "Codex", allow_herdr: true,
    enabled_models: ["model-1"], disabled_models: [], disabled_efforts: {},
    catalog_models: [{ id: "model-1", _fid: "model-1" }],
  };
  const f = await fixture({ view: "settings", tab: "accounts", accounts: [account] });
  f.view.defaults = { ...f.view.defaults, model_notes: { "codex:model-1": "Keep for reviews" } };
  const tree = f.view.renderGlobalModelEditor({}, account, account.catalog_models);
  const noteBtn = findNode(tree, `settings-mod-note-btn-${account.id}-0`);
  assert.match(noteBtn.tooltipText, /private from JEV/i);
  assert.match(noteBtn.tooltipText, /Keep for reviews/);
  assert.doesNotMatch(noteBtn.tooltipText, /prioritized by JEV|routing note/i);
  assert.ok(containsText(tree, "notes are private from JEV"));
  assert.ok(!containsText(tree, "prioritized by JEV"));

  const keyRow = f.view.renderAPIKeyRow({}, "openrouter", "shared", { id: "key-1", label: "Key", enabled: true });
  assert.equal(
    findNode(keyRow, "api-key-note-openrouter-shared-key-1").tooltipText,
    "Personal note for this key. Does not affect routing."
  );
});

test("footer refreshes due JEV cards at startup and every 15 minutes only when supported and visible", async () => {
  const f = await fixture();
  const cardsCalls = [];
  f.view.target.pool = async (args) => {
    if (args[0] === "jev") { cardsCalls.push([...args]); return { enabled_models: 0, sources: [] }; }
    if (args[0] === "reconcile" || args[0] === "status") {
      return { supports_model_cards: true, accounts: [], containers: [] };
    }
    return {};
  };

  f.view.bootAndRefresh(f.cx);
  await Promise.all(f.tasks);
  assert.equal(f.view.supportsModelCards, true);
  assert.deepEqual(cardsCalls, [["jev", "cards", "refresh", "--due", "--background"]]);

  const scheduled = [];
  f.view.scheduleModelCardsAutoRefresh({ timer: { every(ms, cb) { scheduled.push([ms, cb]); } } });
  assert.equal(scheduled.length, 1);
  assert.equal(scheduled[0][0], 15 * 60 * 1000);
  f.view.modelCardsLastRefreshAt = 0;
  scheduled[0][1](f.cx);
  await Promise.all(f.tasks);
  assert.equal(cardsCalls.length, 2, "the 15-minute timer asks the Pool for due work");

  f.setVisible(false);
  f.view.modelCardsLastRefreshAt = 0;
  f.view.refreshDueJevCards(f.cx);
  await Promise.all(f.tasks);
  assert.equal(cardsCalls.length, 2, "a hidden footer does not refresh");

  f.setVisible(true);
  f.view.target = f.target("VPS");
  f.view.modelCardsLastRefreshAt = 0;
  f.view.refreshDueJevCards(f.cx);
  await Promise.all(f.tasks);
  assert.equal(cardsCalls.length, 2, "a remote target does not refresh cards");

  f.view.target = f.target(null);
  f.view.supportsModelCards = false;
  f.view.modelCardsLastRefreshAt = 0;
  f.view.refreshDueJevCards(f.cx);
  await Promise.all(f.tasks);
  assert.equal(cardsCalls.length, 2, "an older Pool without supports_model_cards is skipped");
});

test("a rejected account switch reloads the same target and shows the committed value", async () => {
  const account = {
    id: "acc-1", harness: "codex", label: "Codex", show_usage: false, allow_herdr: false,
    enabled_models: ["model-1"], catalog_models: [{ id: "model-1" }],
  };
  const f = await fixture({ view: "settings", tab: "accounts", accounts: [account] });
  const calls = [];
  f.view.target.pool = async (args) => {
    calls.push([...args]);
    if (args[0] === "set") throw new Error("Pool write failed");
    if (args[0] === "status") return { accounts: [{ ...account, show_usage: true }], containers: [] };
    return {};
  };

  f.view.toggleAccountFlag(f.cx, account, "show_usage", true);
  await Promise.all(f.tasks);
  assert.deepEqual(calls, [["set", "acc-1", "--show-usage=true"], ["status"]]);
  assert.equal(f.view.accounts.find((row) => row.id === "acc-1").show_usage, true);
  assert.match(f.view.settingsError, /Pool write failed/);
  assert.match(f.view.settingsError, /now shows the requested value/);
  assert.ok(hasText(findNode(f.view.render(f.cx), "chk-usage-acc-1"), "✓"), "the reloaded value renders without reopening");

  f.view.target.pool = async (args) => {
    calls.push([...args]);
    if (args[0] === "set") return { accounts: [{ ...account, show_usage: true, allow_herdr: true }], containers: [] };
    return {};
  };
  f.view.toggleAccountFlag(f.cx, { ...account, show_usage: true }, "allow_herdr", true);
  await Promise.all(f.tasks);
  assert.equal(f.view.settingsError, "", "a later successful action clears the obsolete warning");
});

test("a rejected account switch does not apply a reload from a replaced target", async () => {
  const account = { id: "acc-1", harness: "codex", label: "Codex", show_usage: false, allow_herdr: false,
    enabled_models: [], catalog_models: [] };
  const f = await fixture({ view: "settings", tab: "accounts", accounts: [account] });
  let resolveStatus;
  let statusStarted;
  const started = new Promise((resolve) => { statusStarted = resolve; });
  f.view.target.pool = async (args) => {
    if (args[0] === "set") throw new Error("write failed");
    if (args[0] === "status") {
      statusStarted();
      return new Promise((resolve) => { resolveStatus = resolve; });
    }
    return {};
  };

  f.view.toggleAccountFlag(f.cx, account, "allow_herdr", true);
  await started;
  f.view.target = f.target("VPS");
  resolveStatus({ accounts: [{ ...account, allow_herdr: true }], containers: [] });
  await Promise.all(f.tasks);
  assert.equal(f.view.accounts.find((row) => row.id === "acc-1").allow_herdr, false);
  assert.match(f.view.settingsError, /write failed/);
  assert.match(f.view.settingsError, /Pool target changed/);
});

test("Info controls open a model info overlay without taking over row actions", async () => {
  const stopCx = (cx, state) => ({ ...cx, stop_propagation() { state.stopped = true; } });

  const account = { id: "oc", label: "Fixture", harness: "opencode", active: true };
  const popup = await fixture({ view: "popup", account, snapshot: { status: "ok", models: [] } });
  let copied = null;
  popup.view.copyModelId = (_cx, id) => { copied = id; };
  const row = popup.view.renderPopupModelRow({}, { id: "provider/model", group: "OpenRouter" }, 0, new Set());
  assert.equal(typeof row.events.on_click, "function", "the row keeps its copy action");
  const popupState = { stopped: false };
  eventFor(row, "popup-model-info-0-provider/model", "on_click")(null, stopCx(popup.cx, popupState));
  assert.equal(popupState.stopped, true, "Info stops the row copy action");
  assert.equal(copied, null);
  assert.equal(popup.overlays.at(-1).props.view, "model-info");
  assert.equal(popup.overlays.at(-1).props.harness, "opencode");
  assert.equal(popup.overlays.at(-1).props.model, "provider/model");
  assert.deepEqual(JSON.parse(JSON.stringify(popup.overlays.at(-1).props.account)), { id: "oc", label: "Fixture" });
  assert.equal(popup.overlays.at(-1).props.scope, "global");
  assert.equal(popup.overlays.at(-1).props.space, null);
  row.events.on_click(null, popup.cx);
  assert.equal(copied, "provider/model", "the row copy action still works");

  const apiAccount = { id: "or-1", label: "OpenRouter key", harness: "opencode", provider: "openrouter" };
  const settings = await fixture({ view: "settings", tab: "accounts", accounts: [apiAccount] });
  const models = [{ id: "openrouter/vendor/model", _fid: "openrouter/vendor/model" }];
  const editor = settings.view.renderGlobalModelEditor({}, apiAccount, models);
  assert.ok(findNode(editor, `settings-mod-note-btn-${apiAccount.id}-0`), "the Note action remains");
  const settingsState = { stopped: false };
  eventFor(editor, `settings-mod-info-${apiAccount.id}-0`, "on_click")(null, stopCx(settings.cx, settingsState));
  assert.equal(settingsState.stopped, true);
  assert.equal(settings.overlays.at(-1).props.account.id, "or-1");
  assert.equal(settings.overlays.at(-1).props.model, "openrouter/vendor/model");
  assert.equal(settings.overlays.at(-1).props.scope, "global");
});

test("Info controls in Limits and Space editors carry the row model and Space scope", async () => {
  const limitsAccount = {
    id: "oc", harness: "opencode", active: true, disabled_models: [],
    catalog_models: [{ id: "openrouter/free", group: "OpenRouter", is_free: true }],
  };
  const limits = await fixture({ view: "limits", accounts: [limitsAccount] });
  let tree = limits.view.render(limits.cx);
  eventFor(tree, "limits-acc-models-btn-oc", "on_click")(null, limits.cx);
  tree = limits.view.render(limits.cx);
  assert.ok(findNode(tree, "limits-mod-copy-oc-0"), "the Copy action remains");
  eventFor(tree, "limits-mod-info-oc-0", "on_click")(null, { ...limits.cx, stop_propagation() {} });
  assert.equal(limits.overlays.at(-1).props.model, "openrouter/free");
  assert.equal(limits.overlays.at(-1).props.scope, "global");

  const space = await fixture({
    view: "space-policy",
    space: { id: "space-42", name: "Project", folder: "/work/project" },
  });
  space.view.spLoading = false;
  space.view.spaceInfo = { id: "space-42", name: "Project", folder: "/work/project" };
  space.view.accounts = [{
    id: "sp-1", label: "Space key", harness: "opencode", provider: "openrouter",
    provider_label: "OpenRouter", allow_herdr: true,
    catalog_models: [{ id: "openrouter/vendor/model" }],
  }];
  space.view.policy = {
    effective_api_key_modes: { "sp-1": "pool" },
    allowed_accounts: ["sp-1"],
    effective_disabled_models: {},
    raw_policy: { use_default_accounts: true, allowed_accounts: [], account_model_overrides: {} },
  };
  space.view.defaults = {};
  space.view.profiles = [];
  space.view.proxies = [];
  space.view.containers = [];
  tree = expandSpaceAPIProvider(space.view, space.cx, "openrouter");
  eventFor(tree, "sp-acc-models-btn-sp-1", "on_click")(null, space.cx);
  tree = space.view.render(space.cx);
  assert.ok(findNode(tree, "sp-mod-note-btn-sp-1-0"), "the Note action remains");
  eventFor(tree, "sp-mod-info-sp-1-0", "on_click")(null, { ...space.cx, stop_propagation() {} });
  const opened = space.overlays.at(-1).props;
  assert.equal(opened.view, "model-info");
  assert.equal(opened.scope, "space");
  assert.deepEqual(JSON.parse(JSON.stringify(opened.space)), { id: "space-42", folder: "/work/project" });
});

test("model info queries its captured machine once, with Space flags only in Space scope", async () => {
  const card = { harness: "opencode", model: "provider/model", provider: "openrouter", scope: "space",
    enabled: true, available: true, ref: { tools: "1", json: "?" }, base: {}, options: [], sources: [] };
  const scoped = await fixture({
    view: "model-info", machine: "VPS", harness: "opencode", model: "provider/model",
    account: { id: "oc", label: "Fixture" }, scope: "space",
    space: { id: "space-42", folder: "/work/project" },
  });
  const calls = [];
  scoped.view.target.pool = async (args) => { calls.push(Array.from(args)); return card; };
  scoped.view.render(scoped.cx);
  assert.deepEqual(calls, [], "rendering does not query the Pool");
  scoped.view.loadModelInfo(scoped.cx);
  await Promise.all(scoped.tasks);
  assert.deepEqual(calls, [[
    "jev", "cards", "show", "--harness", "opencode", "--model", "provider/model",
    "--account", "oc", "--space", "/work/project", "--space-id", "space-42",
  ]]);
  assert.equal(scoped.view.target.machine, "VPS");
  scoped.view.render(scoped.cx);
  assert.equal(calls.length, 1, "a redraw reuses the loaded card");

  const global = await fixture({
    view: "model-info", harness: "codex", model: "codex/gpt",
    account: { id: "codex-1", label: "Codex" }, scope: "global",
  });
  const globalCalls = [];
  global.view.target.pool = async (args) => { globalCalls.push(Array.from(args)); return { ...card, scope: "global" }; };
  global.view.loadModelInfo(global.cx);
  await Promise.all(global.tasks);
  assert.deepEqual(globalCalls, [[
    "jev", "cards", "show", "--harness", "codex", "--model", "codex/gpt", "--account", "codex-1",
  ]]);
});

test("model info renders a compact card with verbatim metrics, zeroes, effort chips and source freshness", async () => {
  const f = await fixture({
    view: "model-info", machine: "VPS", harness: "opencode", model: "provider/model",
    account: { id: "oc", label: "Fixture" }, scope: "space", space: { id: "space-42", folder: "/work/project" },
  });
  const checked = new Date(Date.now() - 5 * 60_000).toISOString();
  const next = new Date(Date.now() + 90 * 60_000).toISOString();
  const longCriterion = "harness=opencode | model=provider/model | pricing=paid | reasoning_levels=[low, medium, high]";
  f.view.target.pool = async () => ({
    harness: "opencode", model: "provider/model", provider: "openrouter",
    canonical: "vendor/model-2026", release: "2026-01", scope: "space",
    enabled: false, available: true, fixed_effort: "",
    ref: { tools: "1", json: "0" },
    base: { code: "62.5", agent: "~50.5", reason: "57.2*", follow: "?" },
    options: [
      { key: "provider/model", criterion: longCriterion, effort: "", tier: "?", ctx: 0, in: "62.5", out: "~50.5",
        image: "?", aa5: "57.2*", fc2: 0 },
      { key: "provider/model@off", criterion: longCriterion, effort: "off", tier: "free", image: "0" },
      { key: "provider/model@high", criterion: "quality", effort: "high", tier: "paid", ctx: 200000, in: 2, out: 8 },
    ],
    sources: [
      { id: "modelsdev", configured: true, status: "full", alias: "public/model-id", checked, next_check: next },
      { id: "benchlm", configured: false, status: "missing", error: "BenchLM key missing" },
    ],
  });
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  const tree = f.view.render(f.cx);
  const cell = (id) => findNode(tree, id).items.at(-1).items[0];

  // Header: model id title, one context line, short facts, status badge.
  assert.ok(hasText(findNode(tree, "model-info-title"), "provider/model"));
  assert.ok(hasText(findNode(tree, "model-info-context"), "VPS · Fixture · Space /work/project (space-42)"));
  const facts = findNode(tree, "model-info-facts");
  for (const value of ["opencode", "openrouter", "vendor/model-2026", "2026-01"]) assert.ok(hasText(facts, value));
  assert.ok(hasText(findNode(tree, "model-info-preview"), "Preview · disabled"));
  assert.ok(containsText(findNode(tree, "model-info-preview"), "disabled on this account"));
  assert.equal(findNode(tree, "model-info-status"), undefined);

  // Capabilities and base scores share one row; strings stay verbatim.
  assert.equal(cell("model-info-ref-tools"), "yes");
  assert.equal(cell("model-info-ref-json"), "no");
  assert.equal(cell("model-info-base-code"), "62.5");
  assert.equal(cell("model-info-base-agent"), "~50.5");
  assert.equal(cell("model-info-base-reason"), "57.2*");
  assert.equal(cell("model-info-base-follow"), "?");
  assert.ok(containsText(findNode(tree, "model-info-scores"), "~ estimated"));

  // Horizontal effort chips: Auto and Off are distinct; Auto is selected first.
  assert.ok(hasText(findNode(tree, "model-info-option-provider/model"), "Auto"));
  assert.ok(hasText(findNode(tree, "model-info-option-provider/model@off"), "Off"));
  assert.ok(hasText(findNode(tree, "model-info-option-provider/model@high"), "high"));
  assert.ok(containsText(findNode(tree, "model-info-effort-hint"), "automatic (no override)"));
  assert.equal(cell("model-info-tier"), "?");
  assert.equal(cell("model-info-ctx"), "0");
  assert.equal(cell("model-info-in"), "62.5");
  assert.equal(cell("model-info-out"), "~50.5");
  assert.equal(cell("model-info-image"), "?");
  assert.equal(cell("model-info-aa5"), "57.2*");
  assert.equal(cell("model-info-fc2"), "0");

  // The criterion appears once, in the single selected JSON object.
  const countText = (node, value) => typeof node === "string" ? (node.includes(value) ? 1 : 0)
    : (node?.items ?? []).reduce((sum, child) => sum + countText(child, value), 0);
  assert.equal(countText(tree, "pricing=paid"), 1, "no criterion repeated per option");
  assert.equal(countText(tree, "Tools"), 1);

  // Sources: one compact line each, flagging only the unusual state.
  const modelsdev = findNode(tree, "model-info-source-modelsdev");
  assert.ok(containsText(modelsdev, "alias · public/model-id"));
  assert.ok(containsText(modelsdev, "checked 5m ago"));
  assert.ok(containsText(modelsdev, "next check in"));
  assert.ok(!containsText(modelsdev, "configured"), "configured sources do not repeat the flag");
  const benchlm = findNode(tree, "model-info-source-benchlm");
  assert.ok(containsText(benchlm, "not configured"));
  assert.ok(containsText(benchlm, "BenchLM key missing"));

  // Sections keep their height inside the scroll area; no redundant footer.
  for (const id of ["model-info-header", "model-info-scores", "model-info-effort", "model-info-sources"]) {
    assert.ok(findNode(tree, id).styles.has("flex_none"), `${id} does not shrink`);
  }
  assert.ok(findNode(tree, "model-info-scroll").styles.has("overflow_y_scroll"));
  assert.equal(findNode(tree, "model-info-back"), undefined);
  assert.ok(!findNode(tree, "model-info-title").styles.has("truncate"), "long model ids wrap");

  const copied = [];
  const copyCx = { ...f.cx, write_to_clipboard: (text) => copied.push(text) };
  eventFor(tree, "model-info-copy", "on_click")(null, copyCx);
  assert.deepEqual(JSON.parse(copied[0]), { "provider/model": longCriterion });
  assert.ok(containsText(findNode(tree, "model-info-json"), '"provider/model": '));
  eventFor(tree, "model-info-option-provider/model@high", "on_click")(null, f.cx);
  const selected = f.view.render(f.cx);
  assert.ok(containsText(findNode(selected, "model-info-effort-hint"), "Effort override: high"));
  assert.equal(findNode(selected, "model-info-ctx").items.at(-1).items[0], "200000");
  eventFor(selected, "model-info-copy", "on_click")(null, copyCx);
  assert.deepEqual(JSON.parse(copied[1]), { "provider/model@high": "quality" });
  eventFor(selected, "model-info-option-provider/model@off", "on_click")(null, f.cx);
  const off = f.view.render(f.cx);
  assert.ok(containsText(findNode(off, "model-info-effort-hint"), "explicitly off"));
  assert.equal(findNode(off, "model-info-image").items.at(-1).items[0], "no");
});

test("Fill missing edits eligible fields with flat numeric scoped patches and protects stale replies", async () => {
  const f = await fixture({ view: "model-info", harness: "codex", model: "codex/gpt", account: { id: "acct" }, scope: "space", space: { id: "sp", folder: "/p" } });
  f.view.target.pool = async () => ({ harness: "codex", model: "codex/gpt", enabled: true, available: false, fill_version: "v1", ref: { tools: "?", json: "1" }, base: { code: "?", agent: 0, reason: "?", follow: "?" }, manual: ["follow"], options: [{ key: "k", effort: "high", aa5: "?", fc2: "?", manual: ["aa5"] }], sources: [] });
  f.view.loadModelInfo(f.cx); await Promise.all(f.tasks);
  const tree = f.view.render(f.cx);
  eventFor(tree, "model-info-fill-toggle", "on_click")(null, f.cx);
  const opened = f.view.render(f.cx);
  assert.ok(findNode(opened, "model-info-fill-tools")); assert.equal(findNode(opened, "model-info-fill-json"), undefined);
  assert.equal(findNode(opened, "model-info-fill-agent"), undefined); assert.ok(findNode(opened, "model-info-fill-aa5"));
  assert.ok(findNode(opened, "model-info-fill-fc2"), "FC2 is editable for codex with an effort"); assert.ok(containsText(findNode(opened, "model-info-fill"), "Manual"));
  f.view.setModelInfoFill("code", "0"); f.view.setModelInfoFill("tools", "1"); f.view.setModelInfoFill("follow", null);
  let call; f.view.target.pool = async (args) => { call = [...args]; return { harness: "codex", model: "codex/gpt", enabled: true, fill_version: "v2", ref: {}, base: {}, options: [], sources: [] }; };
  await f.view.saveModelInfoFill(f.cx);
  assert.deepEqual(call, ["jev", "cards", "fill", "--harness", "codex", "--model", "codex/gpt", "--account", "acct", "--space", "/p", "--space-id", "sp", "--version", "v1", "--effort", "high", "--values", JSON.stringify({ tools: 1, code: 0, follow: null })]);
});

test("Fill missing rejects invalid patches and ignores stale save responses", async () => {
  const f = await fixture({ view: "model-info", harness: "opencode", model: "m", account: { id: "a" } });
  f.view.target.pool = async () => ({ harness: "opencode", model: "m", enabled: true, fill_version: "v", ref: { tools: "?" }, base: { code: "?" }, options: [{ key: "k", effort: "high" }], sources: [] });
  f.view.loadModelInfo(f.cx); await Promise.all(f.tasks); let calls = 0;
  f.view.target.pool = async () => { calls++; return {}; };
  f.view.setModelInfoFill("code", "101"); f.view.setModelInfoFill("tools", "1"); await f.view.saveModelInfoFill(f.cx); assert.equal(calls, 0);
  f.view.setModelInfoFill("code", "0"); let resolve; f.view.target.pool = () => { calls++; return new Promise((r) => { resolve = r; }); };
  const saving = f.view.saveModelInfoFill(f.cx); assert.equal(f.view.miFillBusy, true); f.view.miSelectedOption = "other";
  resolve({ harness: "opencode", model: "m", enabled: true, fill_version: "v2", base: { code: "99" } }); await saving;
  assert.equal(f.view.miCard.base.code, "?");
});

test("Fill missing popup opens on demand, edits omitted effort metrics, validates and clears manual values", async () => {
  const f = await fixture({ view: "model-info", harness: "codex", model: "codex/gpt", account: { id: "a" } });
  f.view.target.pool = async () => ({ harness: "codex", model: "codex/gpt", enabled: true, fill_version: "v1", fixed_effort: "high",
    ref: { tools: "?", json: "0" }, base: { code: "?", agent: "0", reason: "?", follow: "?" }, manual: ["follow"],
    options: [{ key: "k", effort: "high", manual: ["aa5"] }, { key: "low", effort: "low", aa5: 0, fc2: 0 }], sources: [] });
  f.view.loadModelInfo(f.cx); await Promise.all(f.tasks);
  let tree = f.view.render(f.cx);
  assert.equal(findNode(tree, "model-info-fill"), undefined, "editor starts closed");
  assert.ok(findNode(tree, "model-info-fill-toggle"));
  assert.ok(containsText(findNode(tree, "model-info-scores"), "Manual: follow"));
  assert.ok(containsText(findNode(tree, "model-info-effort"), "Manual for high: aa5"));
  eventFor(tree, "model-info-fill-toggle", "on_click")(null, f.cx);
  tree = f.view.render(f.cx);
  assert.ok(findNode(tree, "model-info-fill-aa5"), "omitted AA5 is unknown and editable");
  assert.ok(findNode(tree, "model-info-fill-fc2"), "omitted FC2 is unknown and editable at the fixed effort");
  assert.ok(findNode(tree, "model-info-fill-tools-yes"));
  assert.equal(findNode(tree, "model-info-fill-tools").items.some((item) => item.key === "model-info-fill-tools-input"), false, "flags have no numeric input");
  eventFor(tree, "model-info-fill-aa5-clear", "on_click")(null, f.cx);
  assert.ok(Object.hasOwn(f.view.miFillDraft, "aa5"), "clearing a manual value is a pending delete");
  eventFor(f.view.render(f.cx), "model-info-fill-cancel", "on_click")(null, f.cx);
  assert.equal(f.view.miFillOpen, false);

  eventFor(f.view.render(f.cx), "model-info-fill-toggle", "on_click")(null, f.cx);
  f.view.setModelInfoFill("aa5", "bad");
  tree = f.view.render(f.cx);
  assert.equal(findNode(tree, "model-info-fill-save").events.on_click, undefined, "invalid draft disables save");
});

test("Fill missing does not offer a fixed-level edit for non-Codex FC2 or automatic zeroes", async () => {
  const f = await fixture({ view: "model-info", harness: "opencode", model: "m", account: { id: "a" } });
  f.view.target.pool = async () => ({ harness: "opencode", model: "m", enabled: true, fill_version: "v", fixed_effort: "high",
    ref: {}, base: {}, options: [{ key: "k", effort: "high", aa5: 0, fc2: 0 }], sources: [] });
  f.view.loadModelInfo(f.cx); await Promise.all(f.tasks);
  assert.equal(findNode(f.view.render(f.cx), "model-info-fill-toggle"), undefined);
});

test("Fill missing uses the host task context to redraw after save, retry and clear", async () => {
  const f = await fixture({ view: "model-info", harness: "agy", model: "gpt-6-high", account: { id: "a" } });
  const original = {
    harness: "agy", model: "gpt-6-high", enabled: true, available: true, fill_version: "v1", fixed_effort: "high",
    ref: { tools: "0", json: "1" }, base: { code: "~80*", reason: "?", agent: "0", follow: "91" },
    sources: [], options: [{ key: "k", effort: "", criterion: "mode(?)" }],
  };
  f.view.target.pool = async () => original;
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  const click = (id) => eventFor(f.view.render(f.cx), "model-info-fill-" + id, "on_click")(null, f.cx);
  click("toggle");
  assert.deepEqual(Object.keys(f.view.miFillInputs), ["reason", "aa5"]);
  const input = f.view.miFillInputs.reason;
  input.set_value("72,5");
  input.handlers.change(null, f.cx);
  let notifications = 0;
  const pending = [];
  // The host invalidates the click context as soon as the callback returns.
  f.cx.spawn = (fn) => pending.push(fn({ notify() { notifications++; } }));
  f.view.target.pool = async () => { throw new Error("refresh in progress"); };
  click("save");
  assert.equal(pending.length, 1);
  await pending.pop();
  assert.equal(f.view.miFillBusy, false);
  assert.ok(containsText(f.view.render(f.cx), "refresh in progress"));
  assert.equal(f.view.miFillInputs.reason.value(), "72,5");
  f.view.target.pool = async (args) => {
    assert.equal(args[args.indexOf("--effort") + 1], "");
    assert.deepEqual(JSON.parse(args.at(-1)), { reason: 72.5 });
    return { ...original, fill_version: "v2", base: { ...original.base, reason: "72.5" }, manual: ["reason"] };
  };
  click("save");
  await pending.pop();
  assert.equal(notifications, 2);
  assert.equal(f.view.miFillOpen, false);
  assert.equal(f.view.miCard.base.reason, "72.5");
  click("toggle");
  assert.equal(f.view.miFillInputs.reason.value(), "72.5");
  click("reason-clear");
  assert.equal(f.view.miFillInputs.reason.value(), "");
  f.view.target.pool = async (args) => {
    assert.deepEqual(JSON.parse(args.at(-1)), { reason: null });
    return original;
  };
  click("save");
  await pending.pop();
  assert.equal(f.view.miCard.base.reason, "?");
  assert.equal(f.view.miFillBusy, false);
  assert.equal(notifications, 3);
});

test("Fill missing cancel and effort changes reset numeric input state when reopened", async () => {
  const f = await fixture({ view: "model-info", harness: "codex", model: "m", account: { id: "a" } });
  f.view.target.pool = async () => ({ harness: "codex", model: "m", enabled: true, fill_version: "v", options: [
    { key: "low", effort: "low", aa5: "?" }, { key: "high", effort: "high", aa5: "?" },
  ], ref: {}, base: {}, sources: [] });
  f.view.loadModelInfo(f.cx); await Promise.all(f.tasks);
  let tree = f.view.render(f.cx);
  eventFor(tree, "model-info-fill-toggle", "on_click")(null, f.cx);
  let opened = f.view.render(f.cx);
  const input = f.view.miFillInputs.aa5;
  input.set_value("37"); input.handlers.change(null, f.cx);
  assert.equal(f.view.miFillDraft.aa5, "37");
  f.view.cancelModelInfoFill(f.cx);
  assert.equal(f.view.miFillOpen, false);
  eventFor(f.view.render(f.cx), "model-info-option-high", "on_click")(null, f.cx);
  tree = f.view.render(f.cx);
  eventFor(tree, "model-info-fill-toggle", "on_click")(null, f.cx);
  opened = f.view.render(f.cx);
  assert.equal(f.view.miFillInputs.aa5.value(), "", "unknown effort starts empty after reopening");
  assert.equal(Object.hasOwn(f.view.miFillDraft, "aa5"), false);
  assert.ok(containsText(findNode(opened, "model-info-fill"), "high"));
});

test("model info marks enabled cards and a fixed effort without a preview badge", async () => {
  const f = await fixture({
    view: "model-info", harness: "codex", model: "codex/gpt", account: { id: "codex-1", label: "Codex" },
  });
  f.view.target.pool = async () => ({
    harness: "codex", model: "codex/gpt", provider: "openai", scope: "global", enabled: true, available: true,
    fixed_effort: "medium", ref: {}, base: {},
    options: [
      { key: "codex/gpt", criterion: "auto", effort: "" },
      { key: "codex/gpt@medium", criterion: "medium", effort: "medium" },
    ],
    sources: [],
  });
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  const tree = f.view.render(f.cx);
  assert.ok(hasText(findNode(tree, "model-info-status"), "Enabled"));
  assert.equal(findNode(tree, "model-info-preview"), undefined);
  assert.ok(hasText(findNode(tree, "model-info-context"), "This computer · Codex · Global"));
  assert.ok(hasText(findNode(tree, "model-info-option-codex/gpt@medium"), "medium · fixed"));
  assert.ok(findNode(tree, "model-info-option-codex/gpt@medium").styles.has("font_medium"), "fixed effort starts selected");
  assert.equal(findNode(tree, "model-info-ref-tools").items.at(-1).items[0], "?");
  assert.ok(containsText(tree, "No knowledge sources reported."));
});

test("DeepSeek source explanations distinguish release and effort coverage", async () => {
  const f = await fixture({ view: "model-info", harness: "opencode", model: "deepseek/deepseek-r1", account: { id: "ds" } });
  f.view.target.pool = async () => ({
    harness: "opencode", model: "deepseek/deepseek-r1", provider: "deepseek", enabled: true, available: true,
    ref: {}, base: {}, options: [
      { key: "deepseek/deepseek-r1", criterion: "default", effort: "" },
      { key: "deepseek/deepseek-r1@off", criterion: "off", effort: "off" },
      { key: "deepseek/deepseek-r1@low", criterion: "low", effort: "low" },
      { key: "deepseek/deepseek-r1@medium", criterion: "medium", effort: "medium", aa5: 68 },
      { key: "deepseek/deepseek-r1@high", criterion: "high", effort: "high", aa5: "72.1" },
      { key: "deepseek/deepseek-r1@xhigh", criterion: "xhigh", effort: "xhigh", aa5: 74 },
      { key: "deepseek/deepseek-r1@max", criterion: "max", effort: "max" },
      { key: "deepseek/deepseek-r1@minimal", criterion: "minimal", effort: "minimal", aa5: 65 },
    ],
    sources: [
      { id: "benchlm", configured: true, status: "partial", reason: "release_mismatch", source_release: "2025-12-01" },
      { id: "aa", configured: true, status: "partial", available_efforts: ["minimal", "high", "xhigh"] },
      { id: "modelsdev", configured: true, status: "partial", reason: "no_matching_effort", available_efforts: ["low", "high"] },
      { id: "aa-old-cache", configured: true, status: "partial", available_efforts: ["minimal", "xhigh"] },
    ],
  });
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  let tree = f.view.render(f.cx);
  assert.ok(containsText(findNode(tree, "model-info-source-benchlm"), "Catalog and benchmark dates differ"));
  assert.ok(containsText(findNode(tree, "model-info-source-benchlm"), "source release 2025-12-01"));
  assert.ok(containsText(findNode(tree, "model-info-source-aa"), "AA scores available for minimal, medium, high, xhigh efforts."));
  assert.ok(!containsText(findNode(tree, "model-info-source-modelsdev"), "Scores available"), "Models.dev capabilities do not imply measured effort scores");

  for (const [id, expected] of [["deepseek/deepseek-r1@off", "explicitly off"], ["deepseek/deepseek-r1@low", "Effort override: low"], ["deepseek/deepseek-r1", "automatic (no override)"]]) {
    eventFor(tree, `model-info-option-${id}`, "on_click")(null, f.cx);
    tree = f.view.render(f.cx);
    assert.ok(containsText(findNode(tree, "model-info-effort-hint"), expected));
    assert.ok(containsText(findNode(tree, "model-info-source-aa"), "AA scores available for minimal, medium, high, xhigh efforts."));
  }
  eventFor(tree, "model-info-option-deepseek/deepseek-r1@high", "on_click")(null, f.cx);
  tree = f.view.render(f.cx);
  assert.ok(!containsText(findNode(tree, "model-info-source-aa"), "AA scores available"));
  assert.ok(!containsText(findNode(tree, "model-info-source-modelsdev"), "No score matches this effort"));

  const fixed = await fixture({ view: "model-info", harness: "opencode", model: "deepseek/deepseek-r1", account: { id: "ds" } });
  fixed.view.target.pool = async () => ({
    harness: "opencode", model: "deepseek/deepseek-r1", provider: "deepseek", enabled: true, available: true,
    fixed_effort: "high", ref: {}, base: {},
    options: [{ key: "deepseek/deepseek-r1@high", criterion: "high", effort: "high", aa5: 72 }],
    sources: [{ id: "aa", configured: true, status: "partial", available_efforts: ["high"] }],
  });
  fixed.view.loadModelInfo(fixed.cx);
  await Promise.all(fixed.tasks);
  assert.ok(!containsText(findNode(fixed.view.render(fixed.cx), "model-info-source-aa"), "AA scores available"));

  const zero = await fixture({ view: "model-info", harness: "opencode", model: "deepseek/deepseek-r1", account: { id: "ds" } });
  zero.view.target.pool = async () => ({
    harness: "opencode", model: "deepseek/deepseek-r1", enabled: true, available: true, fixed_effort: "high",
    options: [{ key: "deepseek/deepseek-r1@high", criterion: "high", effort: "high", aa5: 0 }],
    sources: [{ id: "aa", configured: true, reason: "no_matching_effort", available_efforts: ["high"] }],
  });
  zero.view.loadModelInfo(zero.cx);
  await Promise.all(zero.tasks);
  assert.ok(!containsText(findNode(zero.view.render(zero.cx), "model-info-source-aa"), "No score matches this effort"));

  const unknown = await fixture({ view: "model-info", harness: "opencode", model: "deepseek/deepseek-r1", account: { id: "ds" } });
  unknown.view.target.pool = async () => ({
    harness: "opencode", model: "deepseek/deepseek-r1", enabled: true, available: true, fixed_effort: "high",
    options: [{ key: "deepseek/deepseek-r1@high", criterion: "high", effort: "high", aa5: null }],
    sources: [{ id: "aa", configured: true, reason: "no_matching_effort", available_efforts: ["high"] }],
  });
  unknown.view.loadModelInfo(unknown.cx);
  await Promise.all(unknown.tasks);
  assert.ok(containsText(findNode(unknown.view.render(unknown.cx), "model-info-source-aa"), "AA scores available for high effort."));
});

test("Model Info uses the custom provider's display name while preserving launch IDs and criteria", async () => {
  const model = "custom-old-id/creator/example-1214";
  const f = await fixture({ view: "model-info", harness: "opencode", model, account: { id: "oc" } });
  f.view.target.pool = async () => ({ harness: "opencode", model, provider: "custom-old-id", provider_label: "Sandbase.ai",
    enabled: true, available: true, options: [{ key: "opencode::" + model, criterion: "mode(?)", effort: "" }] });
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  const tree = f.view.render(f.cx);
  assert.ok(containsText(findNode(tree, "model-info-title"), "Sandbase.ai/creator/example-1214"));
  assert.ok(containsText(findNode(tree, "model-info-facts"), "Sandbase.ai"));
  assert.ok(containsText(findNode(tree, "model-info-json"), "opencode::" + model));
  assert.ok(f.view.modelInfoArgs().includes(model));
});

test("Model Info describes unmatched IDs as missing benchmark entries", async () => {
  const f = await fixture({ view: "model-info", harness: "opencode", model: "google/gemini-2.5-flash-lite", account: { id: "oc" } });
  f.view.target.pool = async () => ({ harness: "opencode", model: "google/gemini-2.5-flash-lite", enabled: true, available: true,
    options: [{ key: "google/gemini-2.5-flash-lite", criterion: "default", effort: "" }],
    sources: [{ id: "benchlm", configured: true, status: "missing", reason: "not_listed" }] });
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  const source = findNode(f.view.render(f.cx), "model-info-source-benchlm");
  assert.ok(containsText(source, "This ID has no listed benchmark entry"));
  assert.ok(!containsText(source, "Model is not listed"));
});

test("Model Info renders bounded public publication references separately from JEV source scores", async () => {
  const f = await fixture({ view: "model-info", harness: "opencode", model: "vendor/model", account: { id: "oc" } });
  f.view.target.pool = async () => ({ harness: "opencode", model: "vendor/model", release: "2026-10-17", enabled: true, available: true,
    options: [{ key: "vendor/model", criterion: "default", effort: "" }],
    sources: [{ id: "benchlm", configured: true, status: "partial", source_release: "2026-10-17", published: [
      { key: "reflection-beam", release: "2026-10-16", base: { code: { value: 31.3, estimated: true }, agent: { value: 51.4, sensitive: true } } },
      { key: "unknown-effort", release: "2026-10-16", base: { code: 0 } },
      ...Array.from({ length: 14 }, (_, i) => ({ key: `extra-${i}`, release: "2026-10-16", effort: "max" })),
    ] }] });
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  const source = findNode(f.view.render(f.cx), "model-info-source-benchlm");
  assert.ok(containsText(source, "Reference only · excluded from JEV"));
  assert.ok(containsText(source, "reflection-beam · 2026-10-16"));
  assert.ok(containsText(source, "code ~31.3"));
  assert.ok(containsText(source, "agent 51.4*"));
  assert.ok(containsText(source, "Catalog and benchmark dates differ"));
  assert.equal((findNode(source, "model-info-published-benchlm").items.join("\n").match(/Catalog and benchmark dates differ/g) ?? []).length, 1);
  assert.ok(containsText(source, "unknown-effort · 2026-10-16"));
  assert.ok(containsText(source, "code 0"));
  assert.ok(!containsText(source, "extra-11"), "publication list is capped at twelve entries");
  assert.ok(!containsText(source, "extra-12"));
});

test("Model Info publication references keep source-specific metrics, flags, and bounded scroll", async () => {
  const f = await fixture({ view: "model-info", harness: "opencode", model: "vendor/model", account: { id: "oc" } });
  f.view.target.pool = async () => ({ harness: "opencode", model: "vendor/model", release: "2026-08-20", enabled: true, available: true,
    options: [{ key: "vendor/model", criterion: "default", effort: "" }],
    sources: [
      { id: "benchlm", configured: true, status: "missing", reason: "release_mismatch", published: [
        { key: "reflection-beam", release: "2026-08-18", base: {
          code: { value: 0, estimated: true, sensitive: true }, agent: { value: 51.4 },
          reason: { value: 17, estimated: true }, follow: { value: 8, sensitive: true },
        }, aa5: 99 },
        { key: "INVALID_SLUG", release: "2026-08-18", base: { code: 10 } },
        { key: "aa-only", release: "2026-08-18", aa5: 22 },
      ] },
      { id: "aa", configured: true, status: "partial", published: [
        { key: "glm-5-3", release: "2026-08-18", effort: "max", aa5: { value: 32, estimated: true, sensitive: true }, base: { code: 99 } },
        { key: "glm-zero", release: "2026-08-18", aa5: 0 },
      ] },
    ] });
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  const tree = f.view.render(f.cx);
  const bench = findNode(tree, "model-info-source-benchlm");
  const aa = findNode(tree, "model-info-source-aa");
  assert.ok(containsText(bench, "code ~0*"));
  assert.ok(containsText(bench, "agent 51.4"));
  assert.ok(containsText(bench, "reason ~17"));
  assert.ok(containsText(bench, "follow 8*"));
  assert.ok(!containsText(bench, "AA5"));
  assert.ok(!containsText(bench, "aa-only"));
  assert.ok(hasText(findNode(bench, "model-info-source-benchlm").items[1], "reference"));
  assert.equal(findNode(bench, "model-info-published-benchlm").styles.has("overflow_y_scroll"), true);
  assert.ok(!containsText(bench, "not_listed"));
  assert.ok(!containsText(bench, "INVALID_SLUG"));
  const benchDetail = findNode(bench, "model-info-published-benchlm");
  assert.equal((benchDetail.items.join("\n").match(/Catalog and benchmark dates differ/g) ?? []).length, 0, "release mismatch reason is not duplicated in the reference list");
  assert.ok(containsText(bench, "Catalog and benchmark dates differ"), "source reason carries one date mismatch statement");
  assert.ok(containsText(aa, "AA5 ~32*"));
  assert.ok(containsText(aa, "AA5 0"));
  assert.ok(containsText(aa, "effort unspecified"));
  assert.ok(!containsText(aa, "code 99"));
  assert.ok(findNode(bench, "model-info-source-benchlm").items[2].items.some((node) => node.styles.has("overflow_y_scroll")), "reference list scrolls within the source detail row");

  const aaMissingEffort = await fixture({ view: "model-info", harness: "opencode", model: "vendor/model", account: { id: "oc" } });
  aaMissingEffort.view.target.pool = async () => ({ harness: "opencode", model: "vendor/model", release: "2026-08-18", enabled: true, available: true,
    options: [{ key: "vendor/model", criterion: "default", effort: "" }],
    sources: [{ id: "aa", configured: true, status: "partial", published: [{ key: "glm-5-3", release: "2026-08-18", aa5: 32 }] }] });
  aaMissingEffort.view.loadModelInfo(aaMissingEffort.cx);
  await Promise.all(aaMissingEffort.tasks);
  assert.ok(containsText(findNode(aaMissingEffort.view.render(aaMissingEffort.cx), "model-info-source-aa"), "effort unspecified"));
});

test("model info shows a graceful state for unsupported commands, errors and absent cards", async () => {
  const f = await fixture({
    view: "model-info", harness: "opencode", model: "provider/model", account: { id: "oc" },
  });
  f.view.target.pool = async () => { throw new Error("unknown command: jev cards show"); };
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  let tree = f.view.render(f.cx);
  assert.ok(findNode(tree, "model-info-error"));
  assert.ok(containsText(tree, "not available on this Pool version"));

  f.view.target.pool = async () => { throw new Error("connection refused"); };
  eventFor(tree, "model-info-retry", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  tree = f.view.render(f.cx);
  assert.ok(containsText(tree, "Could not load model info."));
  assert.ok(containsText(tree, "connection refused"));

  f.view.target.pool = async () => null;
  eventFor(tree, "model-info-retry", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  tree = f.view.render(f.cx);
  assert.ok(findNode(tree, "model-info-empty"));
  assert.ok(containsText(tree, "No model card"));
});

test("model info closes with Escape and Close", async () => {
  const f = await fixture({
    view: "model-info", overlay: "overlay-9", harness: "opencode", model: "provider/model",
    account: { id: "oc" },
  });
  f.view.target.pool = async () => ({ harness: "opencode", model: "provider/model", provider: "openrouter",
    scope: "global", enabled: true, available: true, ref: {}, base: {}, options: [], sources: [] });
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  let tree = f.view.render(f.cx);
  eventFor(tree, "usage-model-info-dialog", "on_key_down")({ key: "escape" }, { ...f.cx, stop_propagation() {} });
  eventFor(tree, "model-info-close", "on_click")(null, f.cx);
  assert.deepEqual(f.closedOverlays, ["overlay-9", "overlay-9"]);
});

test("model info shows the effort embedded in an AGY model ID without adding an override", async () => {
  const model = "gemini-4-neon-high";
  const f = await fixture({ view: "model-info", harness: "agy", model, account: { id: "agy-1" } });
  f.view.target.pool = async () => ({
    harness: "agy", model, provider: "agy", enabled: true, available: true, fixed_effort: "high",
    options: [{ key: "agy::gemini-4-neon-high", criterion: "mode(aa5=0 fc2=?)", effort: "", aa5: 0 }],
  });
  f.view.loadModelInfo(f.cx);
  await Promise.all(f.tasks);
  const tree = f.view.render(f.cx);
  assert.ok(hasText(findNode(tree, "model-info-option-agy::gemini-4-neon-high"), "high · fixed"));
  assert.ok(containsText(findNode(tree, "model-info-effort-hint"), "No override is sent"));
  assert.equal(findNode(tree, "model-info-aa5").items.at(-1).items[0], "0");
  assert.deepEqual(JSON.parse(f.view.modelInfoFragment()), { "agy::gemini-4-neon-high": "mode(aa5=0 fc2=?)" });
});

test("a missing account after reload cannot confirm a successful disable", async () => {
  const account = { id: "gone", harness: "codex", label: "Codex", show_usage: true, allow_herdr: true };
  const f = await fixture({ view: "settings", tab: "accounts", accounts: [account] });
  f.view.target.pool = async (args) => {
    if (args[0] === "set") throw new Error("could not update");
    return { accounts: [], containers: [] };
  };
  f.view.toggleAccountFlag(f.cx, account, "show_usage", false);
  await Promise.all(f.tasks);
  assert.match(f.view.settingsError, /Could not verify the current setting/);
  assert.doesNotMatch(f.view.settingsError, /now shows the requested value/);
});

test("Accounts shows the JEV checkbox only for eligible native OpenCode accounts and updates allow_jev", async () => {
  const accounts = [
    { id: "opencode-1", harness: "opencode", label: "OpenCode 1", show_usage: true, allow_herdr: true, allow_jev: true, active: true },
    { id: "opencode-2", harness: "opencode", label: "OpenCode 2", show_usage: true, allow_herdr: true, allow_jev: false, active: true },
    { id: "commandcode-1", harness: "opencode", auth_provider: "commandcode", label: "Command Code", show_usage: true, allow_herdr: true, active: true },
    { id: "codex-1", harness: "codex", label: "Codex", show_usage: true, allow_herdr: true, active: true },
  ];
  const f = await fixture({ view: "settings", tab: "accounts", accounts });
  let tree = f.view.render(f.cx);
  const enabled = findNode(tree, "chk-jev-opencode-1");
  assert.ok(enabled, "eligible OpenCode account renders a JEV checkbox");
  assert.ok(hasText(enabled, "JEV"));
  assert.ok(hasText(enabled, "✓"));
  assert.match(enabled.tooltipText, /JEV/);
  const disabled = findNode(tree, "chk-jev-opencode-2");
  assert.ok(disabled, "explicit allow_jev=false still renders the JEV checkbox unchecked");
  assert.ok(!hasText(disabled, "✓"));
  assert.equal(findNode(tree, "chk-jev-commandcode-1"), undefined, "Command Code has no JEV checkbox");
  assert.equal(findNode(tree, "chk-jev-codex-1"), undefined, "non-OpenCode accounts have no JEV checkbox");

  const calls = [];
  f.view.target.pool = async (args) => {
    calls.push([...args]);
    return {
      accounts: accounts.map((account) => account.id === "opencode-1" ? { ...account, allow_jev: false } : account),
      containers: [],
    };
  };
  eventFor(tree, "chk-jev-opencode-1", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.deepEqual(calls, [["set", "opencode-1", "--allow-jev=false"]]);
  tree = f.view.render(f.cx);
  assert.ok(!hasText(findNode(tree, "chk-jev-opencode-1"), "✓"), "reloaded allow_jev value renders unchecked");
});

test("TypeSafe key rows label the existing Enabled checkbox as JEV with a tooltip", async () => {
  const f = await fixture({ view: "settings", tab: "accounts" });
  const row = f.view.renderAPIKeyRow({}, "typesafe", "shared", {
    id: "ts-1", label: "TypeSafe", enabled: true, key_masked: "••••",
  });
  const checkbox = findNode(row, "api-key-chk-typesafe-shared-ts-1");
  assert.ok(checkbox);
  assert.ok(hasText(checkbox, "JEV"));
  assert.match(checkbox.tooltipText, /JEV/);
  assert.ok(hasText(checkbox, "✓"));

  const edits = [];
  f.view.editAPIKey = (_cx, provider, scope, key, action, flag) => {
    edits.push([provider, scope, key.id, action, flag]);
  };
  eventFor(checkbox, "api-key-chk-typesafe-shared-ts-1", "on_click")(null, f.cx);
  assert.deepEqual(edits, [["typesafe", "shared", "ts-1", "set", "--enabled=false"]]);

  const otherRow = f.view.renderAPIKeyRow({}, "openrouter", "shared", {
    id: "or-1", label: "OpenRouter", enabled: true, allow_herdr: true,
  });
  const otherCheckbox = findNode(otherRow, "api-key-chk-openrouter-shared-or-1");
  assert.ok(otherCheckbox);
  assert.ok(hasText(otherCheckbox, "Herdr"));
  assert.ok(!hasText(otherCheckbox, "JEV"));
  assert.doesNotMatch(otherCheckbox.tooltipText || "", /JEV/);
});

test("JEV Router and Model Info use two independent priority lists without effort, manual entry, or Hindsight runtime calls", async () => {
  const f = await fixture({ view: "settings", tab: "jev" });
  const routerRequests = [];
  const poolCalls = [];
  f.view.target.request = async (url) => {
    routerRequests.push(url);
    throw new Error("JEV must not call Hindsight router HTTP");
  };
  const makeProviders = () => [
    { id: "typesafe", label: "TypeSafe API", available: false, models: [{ id: "jev-1.14.0", name: "jev-1.14.0", reasoning_levels: ["low", "high"] }] },
    { id: "opencode_zen", label: "OpenCode Zen", available: true, models: [{ id: "jev-1.13-free", name: "jev-1.13-free" }, { id: "jev-1.14", name: "jev-1.14" }] },
    { id: "opencode_go", label: "OpenCode Go", available: true, models: [{ id: "jev-1.14", name: "jev-1.14" }] },
  ];
  const stateByScope = {
    router: {
      revision: 3,
      entries: [
        { id: "r1", provider: "typesafe", model: "jev-1.14.0", enabled: true },
        { id: "r2", provider: "opencode_zen", model: "jev-1.13-free", enabled: true },
      ],
    },
    cards: {
      revision: 1,
      entries: [
        { id: "c1", provider: "opencode_zen", model: "jev-1.13-free", enabled: true },
      ],
    },
  };
  f.view.target.pool = async (args) => {
    poolCalls.push([...args]);
    if (args[0] === "jev" && args[1] === "status") {
      return { ready: true, effective_provider: "opencode_zen", effective_model: "jev-1.13-free", cards: { sources: [{ id: "modelsdev", configured: true }] } };
    }
    if (args[0] === "jev" && args[1] === "priority") {
      const scope = args.find((a) => a.startsWith("--scope="))?.split("=")[1];
      return { revision: stateByScope[scope].revision, entries: stateByScope[scope].entries, providers: makeProviders() };
    }
    if (args[0] === "jev" && args[1] === "set-priority") {
      const scope = args.find((a) => a.startsWith("--scope="))?.split("=")[1];
      const rev = Number(args.find((a) => a.startsWith("--revision="))?.split("=")[1]);
      const entries = JSON.parse(args.find((a) => a.startsWith("--entries-json=")).slice("--entries-json=".length));
      assert.equal(rev, stateByScope[scope].revision);
      for (const e of entries) assert.equal("effort" in e, false);
      stateByScope[scope] = { revision: rev + 1, entries };
      return { revision: stateByScope[scope].revision, entries: stateByScope[scope].entries, providers: makeProviders() };
    }
    if (args[0] === "jev" && args[1] === "test") {
      return args.includes("--cards")
        ? { ok: true, provider: "opencode_zen", model: "jev-1.13-free", latency_ms: 19 }
        : { ok: true, provider: "opencode_zen", model: "jev-1.13-free", latency_ms: 25, choice: "opencode::m" };
    }
    if (args[0] === "jev" && args[1] === "cards" && args[2] === "aliases") return { aliases: [] };
    return {};
  };

  f.view.selectSettingsTab("jev", f.cx);
  await Promise.all(f.tasks);

  // No Hindsight router status or HTTP calls, no old primary provider/model controls.
  assert.deepEqual(routerRequests, []);
  assert.equal(poolCalls.some((c) => c[0] === "router"), false);
  assert.ok(poolCalls.some((c) => c[0] === "jev" && c[1] === "priority" && c[2] === "--scope=router" && !c.includes("--refresh")));

  let tree = f.view.render(f.cx);
  assert.equal(findNode(tree, "jev-prov-auto"), undefined);
  assert.equal(findNode(tree, "jev-mod-auto"), undefined);
  assert.equal(findNode(tree, "jev-model-refresh"), undefined);
  assert.ok(findNode(tree, "jev-tab-global-enable"));
  assert.ok(findNode(tree, "jev-test-btn"));
  assert.ok(findNode(tree, "jev-px-auto"));
  assert.ok(findNode(tree, "jev-router-priority-list"));
  // First available skips unavailable typesafe r1 and highlights opencode_zen r2.
  assert.ok(containsText(tree, "First available: OpenCode Zen · jev-1.13-free · v3"));

  // Test button in JEV Router calls ["jev", "test"].
  eventFor(tree, "jev-test-btn", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.ok(poolCalls.some((c) => c[0] === "jev" && c[1] === "test" && !c.includes("--cards")));

  // Explicit catalog refresh adds "--refresh".
  eventFor(f.view.render(f.cx), "jev-router-refresh-catalog", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.ok(poolCalls.some((c) => c[0] === "jev" && c[1] === "priority" && c[2] === "--scope=router" && c[3] === "--refresh"));

  // Add model on JEV Router: no effort selector, no manual chat-model entry.
  eventFor(f.view.render(f.cx), "jev-router-add-model", "on_click")(null, f.cx);
  let editorTree = f.view.render(f.cx);
  assert.equal(findNode(editorTree, "jev-router-field-reasoning"), undefined);
  eventFor(editorTree, "jev-router-field-model", "on_click")(null, f.cx);
  let choicesTree = f.view.render(f.cx);
  assert.equal(findNode(choicesTree, "jev-router-model-manual-id"), undefined);
  eventFor(choicesTree, "jev-router-provider-menu", "on_open_change")(true, f.cx);
  eventFor(f.view.render(f.cx), "jev-router-provider-opencode_go", "on_click")(null, f.cx);
  eventFor(f.view.render(f.cx), "jev-router-field-model", "on_click")(null, f.cx);
  eventFor(f.view.render(f.cx), "jev-router-model-jev-1.14", "on_click")(null, f.cx);
  eventFor(f.view.render(f.cx), "jev-router-editor-save", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.equal(stateByScope.router.revision, 4);
  assert.equal(stateByScope.router.entries.length, 3);
  assert.equal(stateByScope.cards.revision, 1);

  // Switch to Model Info and verify independent cards list, drag reorder, disable, remove, and test --cards.
  eventFor(f.view.render(f.cx), "settings-tab-credentials", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.ok(poolCalls.some((c) => c[0] === "jev" && c[1] === "priority" && c[2] === "--scope=cards" && !c.includes("--refresh")));

  let cardsTree = f.view.render(f.cx);
  assert.ok(findNode(cardsTree, "jev-card-test-btn"));
  assert.ok(findNode(cardsTree, "jev-cards-priority-list"));
  assert.ok(containsText(cardsTree, "First available: OpenCode Zen · jev-1.13-free · v1"));

  eventFor(cardsTree, "jev-card-test-btn", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.ok(poolCalls.some((c) => c[0] === "jev" && c[1] === "test" && c[2] === "--cards"));
  assert.ok(containsText(findNode(f.view.render(f.cx), "jev-card-backend-notice"), "Backend OK · opencode_zen · jev-1.13-free · 19ms"));

  // Add second entry on cards, then drag-reorder via grip, toggle enable, and remove.
  eventFor(f.view.render(f.cx), "jev-cards-add-model", "on_click")(null, f.cx);
  eventFor(f.view.render(f.cx), "jev-cards-provider-menu", "on_open_change")(true, f.cx);
  eventFor(f.view.render(f.cx), "jev-cards-provider-opencode_go", "on_click")(null, f.cx);
  eventFor(f.view.render(f.cx), "jev-cards-field-model", "on_click")(null, f.cx);
  eventFor(f.view.render(f.cx), "jev-cards-model-jev-1.14", "on_click")(null, f.cx);
  eventFor(f.view.render(f.cx), "jev-cards-editor-save", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.equal(stateByScope.cards.entries.length, 2);
  const secondId = stateByScope.cards.entries[1].id;

  // Drag second entry to top using grip + list window mouse handlers.
  cardsTree = f.view.render(f.cx);
  eventFor(cardsTree, "credentials-tab-scroll", "on_window_mouse_move")({ bounds: { x: 0, y: 0, width: 700, height: 500 } }, f.cx);
  eventFor(cardsTree, `jev-cards-grip-${secondId}`, "on_mouse_down")({ position: { x: 10, y: 60 } }, f.cx);
  eventFor(cardsTree, "jev-cards-priority-list", "on_window_mouse_move")({ pressed_button: "left", position: { x: 10, y: 5 }, bounds: { x: 0, y: 0, width: 700, height: 84 } }, f.cx);
  eventFor(cardsTree, "jev-cards-priority-list", "on_window_mouse_up")({ position: { x: 10, y: 5 }, bounds: { x: 0, y: 0, width: 700, height: 84 } }, f.cx);
  await Promise.all(f.tasks);
  assert.equal(stateByScope.cards.entries[0].id, secondId);
  assert.equal(stateByScope.cards.revision, 3);

  // Disable top entry and verify first available falls back to c1.
  eventFor(f.view.render(f.cx), `jev-cards-enable-${secondId}`, "on_change")(false, f.cx);
  await Promise.all(f.tasks);
  assert.equal(stateByScope.cards.entries[0].enabled, false);
  assert.ok(containsText(f.view.render(f.cx), "First available: OpenCode Zen · jev-1.13-free · v4"));

  // Remove disabled entry via Edit -> Remove.
  eventFor(f.view.render(f.cx), `jev-cards-edit-${secondId}`, "on_click")(null, f.cx);
  eventFor(f.view.render(f.cx), "jev-cards-editor-remove", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.equal(stateByScope.cards.entries.length, 1);
  assert.equal(stateByScope.router.revision, 4);

  // Close cleanly releases GPUI InputStates.
  await f.view.close();
});

test("JEV Router prompts save independent multiline drafts, clear fields, and reset on machine changes", async () => {
  const f = await fixture({ view: "settings", tab: "jev" });
  const calls = [];
  let config = { profile_prompt: "Saved profile\nline two", model_prompt: "Saved model" };
  f.view.target.pool = async (args) => {
    calls.push([...args]);
    if (args[0] === "jev" && args[1] === "status") return { ready: true };
    if (args[0] === "config" && args[1] === "set") {
      for (const arg of args.slice(2)) {
        const [k, ...v] = arg.slice(2).split("=");
        if (k === "jev-profile-prompt") config.profile_prompt = v.join("=");
        if (k === "jev-model-prompt") config.model_prompt = v.join("=");
      }
      return { defaults: { jev_config: { ...config } } };
    }
    if (args[0] === "jev" && args[1] === "priority") return { revision: 1, entries: [], providers: [] };
    return {};
  };
  f.view.defaults = { jev_config: { ...config } };
  f.view.reconcileJevPromptDefaults(f.view.defaults, true);
  f.view.selectSettingsTab("jev", f.cx); await Promise.all(f.tasks);
  assert.equal(f.view.jevProfilePromptInput.value(), "Saved profile\nline two");
  assert.equal(f.view.jevModelPromptInput.value(), "Saved model");
  const tree = f.view.render(f.cx);
  assert.ok(containsText(tree, "Leave blank to use defaults"));
  assert.ok(containsText(tree, "highest=1"));
  f.view.jevProfilePromptInput.set_value("Prefer a matching harness.\nKeep the profile concise.");
  f.view.jevProfilePromptInput.handlers.change(null, f.cx);
  f.view.jevModelPromptInput.set_value("Use the task's model needs.\nChoose effort accordingly.");
  f.view.jevModelPromptInput.handlers.change(null, f.cx);
  let fail = true;
  const originalPool = f.view.target.pool;
  f.view.target.pool = async (args) => { if (args[0] === "config" && fail) throw new Error("save failed"); return originalPool(args); };
  eventFor(f.view.render(f.cx), "jev-prompts-save", "on_click")(null, f.cx); await Promise.all(f.tasks);
  assert.equal(f.view.jevPromptDirty.profile, true);
  assert.match(f.view.jevPromptError, /save failed/);
  fail = false;
  eventFor(f.view.render(f.cx), "jev-prompts-save", "on_click")(null, f.cx); await Promise.all(f.tasks);
  assert.equal(f.view.jevPromptError, "");
  assert.equal(config.profile_prompt, "Prefer a matching harness.\nKeep the profile concise.");
  assert.equal(config.model_prompt, "Use the task's model needs.\nChoose effort accordingly.");
  const set = calls.find((c) => c[0] === "config" && c[1] === "set");
  assert.equal(set.length, 4);
  f.view.jevProfilePromptInput.set_value(""); f.view.jevProfilePromptInput.handlers.change(null, f.cx);
  eventFor(f.view.render(f.cx), "jev-prompts-save", "on_click")(null, f.cx); await Promise.all(f.tasks);
  assert.equal(config.profile_prompt, ""); assert.match(config.model_prompt, /Choose effort/);
  assert.deepEqual(calls.at(-1), ["config", "set", "--jev-profile-prompt="]);
  f.view.jevModelPromptInput.set_value("unsaved machine draft"); f.view.jevModelPromptInput.handlers.change(null, f.cx);
  f.select("VPS"); f.view.followSelectedMachine(f.cx);
  assert.equal(f.view.jevModelPromptInput.value(), "");
  assert.equal(f.view.jevPromptDirty.model, false);
  assert.ok(containsText(f.view.render(f.cx), "Read only"));
  await f.view.close();
});

test("JEV Router retains edits during save and discards to the latest saved values", async () => {
  const f = await fixture({ view: "settings", tab: "jev" });
  let finish;
  const pending = new Promise((resolve) => { finish = resolve; });
  const input = f.view.jevModelPromptInput;
  const edit = (value) => {
    input.set_value(value);
    input.handlers.change(null, f.cx);
  };
  f.view.target.pool = async () => pending;
  edit("only when tier=free");
  f.view.saveJevPrompts(f.cx);
  edit("");
  assert.equal(containsText(f.view.render(f.cx), "highest=1"), false);
  finish({ defaults: { jev_config: { model_prompt: "only when tier=free" } } });
  await Promise.all(f.tasks);
  assert.equal(input.value(), "");
  assert.ok(f.view.jevPromptDirty.model);
  const defaults = { jev_config: { profile_prompt: "new role", model_prompt: "updated settings" } };
  f.view.applyPoolTopology({ defaults }, [], []);
  assert.equal(f.view.jevProfilePromptInput.value(), "new role");
  assert.equal(input.value(), "");
  eventFor(f.view.render(f.cx), "jev-prompts-reset", "on_click")(null, f.cx);
  assert.equal(input.value(), "updated settings");
  assert.equal(f.view.jevPromptDirty.model, false);
  await f.view.close();
});

test("JEV priority rolls back to server revision on save failure and keeps remote read-only", async () => {
  const f = await fixture({ view: "settings", tab: "credentials" });
  const serverSnapshot = {
    revision: 7,
    entries: [{ id: "c1", provider: "opencode_zen", model: "jev-1.13-free", enabled: true }],
    providers: [{ id: "opencode_zen", label: "OpenCode Zen", available: true, models: [{ id: "jev-1.13-free" }] }],
  };
  let failSave = true;
  f.view.target.pool = async (args) => {
    if (args[1] === "priority") return serverSnapshot;
    if (args[1] === "set-priority" && failSave) {
      serverSnapshot.revision = 8;
      serverSnapshot.entries = [{ id: "c1", provider: "opencode_zen", model: "jev-1.13-free", enabled: false }];
      throw new Error("revision mismatch");
    }
    return {};
  };

  f.view.selectSettingsTab("credentials", f.cx);
  await Promise.all(f.tasks);
  assert.equal(f.view.jevCardsPriority.snapshot.revision, 7);

  // Toggle fails -> saveError shown and snapshot resyncs to server revision 8.
  eventFor(f.view.render(f.cx), "jev-cards-enable-c1", "on_change")(false, f.cx);
  await Promise.all(f.tasks);
  assert.match(f.view.jevCardsPriority.saveError, /revision mismatch/);
  assert.equal(f.view.jevCardsPriority.snapshot.revision, 8);
  assert.equal(f.view.jevCardsPriority.snapshot.entries[0].enabled, false);
  assert.ok(containsText(f.view.render(f.cx), "No available enabled model · v8"));

  // Remote machine is read-only: controls disabled, Test hidden, mutators no-op.
  f.select("VPS");
  f.view.followSelectedMachine(f.cx);
  const remoteCalls = [];
  f.view.target.pool = async (args) => {
    remoteCalls.push([...args]);
    if (args[1] === "priority") return serverSnapshot;
    return {};
  };
  f.view.refreshJevPriority(f.cx, "cards");
  await Promise.all(f.tasks);
  const remoteTree = f.view.render(f.cx);
  assert.equal(findNode(remoteTree, "jev-card-test-btn"), undefined);
  assert.ok(containsText(remoteTree, "Remote settings are read only"));
  assert.equal(findNode(remoteTree, "jev-cards-add-model").disabled, true);
  assert.equal(findNode(remoteTree, "jev-cards-refresh-catalog").disabled, true);
  assert.equal(remoteCalls.some((c) => c[1] === "set-priority" || c[1] === "test"), false);

  await f.view.close();
});

test("JEV priority ignores stale A>B>A save replies, refreshes on credential/proxy changes, clears stale test results, and rejects unsupported models", async () => {
  const f = await fixture({ view: "settings", tab: "jev" });
  const makeProviders = (tsAvail = false) => [
    { id: "typesafe", label: "TypeSafe API", available: tsAvail, models: [{ id: "jev-1.14.0", name: "jev-1.14.0", reasoning_levels: ["high"] }] },
    { id: "opencode_zen", label: "OpenCode Zen", available: true, models: [{ id: "jev-1.13-free", name: "jev-1.13-free" }] },
  ];
  let tsAvail = false;
  let pendingSave = null;
  let currentRev = 1;
  const currentEntries = [
    { id: "r1", provider: "typesafe", model: "jev-1.14.0", enabled: true },
    { id: "r2", provider: "opencode_zen", model: "jev-1.13-free", enabled: true },
  ];
  const calls = [];
  const mockPool = async (args) => {
    calls.push([...args]);
    if (args[0] === "jev" && args[1] === "status") {
      return { ready: true, effective_provider: tsAvail ? "typesafe" : "opencode_zen", effective_model: tsAvail ? "jev-1.14.0" : "jev-1.13-free" };
    }
    if (args[0] === "jev" && args[1] === "priority") {
      return { revision: currentRev, entries: [...currentEntries], providers: makeProviders(tsAvail) };
    }
    if (args[0] === "jev" && args[1] === "set-priority") {
      if (pendingSave) return pendingSave();
      const rev = Number(args.find((a) => a.startsWith("--revision="))?.split("=")[1]);
      const entries = JSON.parse(args.find((a) => a.startsWith("--entries-json=")).slice("--entries-json=".length));
      currentRev = rev + 1;
      currentEntries.splice(0, currentEntries.length, ...entries);
      return { revision: currentRev, entries: [...currentEntries], providers: makeProviders(tsAvail) };
    }
    if (args[0] === "jev" && args[1] === "test") {
      return { ok: true, provider: "opencode_zen", model: "jev-1.13-free", latency_ms: 15, choice: "opencode::m" };
    }
    if (args[0] === "config" && args[1] === "set") {
      tsAvail = true;
      return { defaults: { jev_auto_select: true, jev_config: { proxy_id: "direct" } } };
    }
    if (args[0] === "api-keys") return { keys: [{ id: "ts-1", enabled: true }] };
    return {};
  };
  f.view.target.pool = mockPool;

  f.view.selectSettingsTab("jev", f.cx);
  await Promise.all(f.tasks);

  // Unsupported model/effort cannot be saved via JEV ModelPriority.save.
  const rejected = await f.view.jevRouterPriority.save([
    { id: "bad", provider: "typesafe", model: "manual-unsupported", effort: "high", enabled: true },
  ]);
  assert.equal(rejected, false);
  assert.match(f.view.jevRouterPriority.saveError, /Unsupported model/);
  assert.equal(calls.some((c) => c[1] === "set-priority"), false);

  // Run Test, then reorder -> outdated Test result is cleared.
  eventFor(f.view.render(f.cx), "jev-test-btn", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.match(f.view.jevNotice, /JEV OK/);
  eventFor(f.view.render(f.cx), "jev-router-up-r2", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.equal(f.view.jevNotice, "");
  assert.equal(f.view.jevTestResult, null);
  eventFor(f.view.render(f.cx), "jev-router-up-r1", "on_click")(null, f.cx);
  await Promise.all(f.tasks);

  // Changing proxy/OC account/credentials refreshes loaded JEV priority availability.
  eventFor(f.view.render(f.cx), "jev-px-direct", "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.ok(containsText(f.view.render(f.cx), "First available: TypeSafe API · jev-1.14.0"));

  // A > B > A race on ModelPriority.save: old A save resolving/rejecting/finally cannot clobber new A.
  let resolveOldSave;
  pendingSave = () => new Promise((resolve) => { resolveOldSave = resolve; });
  const oldSavePromise = f.view.jevRouterPriority.save([...currentEntries]);
  // Switch A -> B -> A while oldSavePromise is in flight.
  f.select("VPS");
  f.view.followSelectedMachine(f.cx);
  f.select(null);
  f.view.followSelectedMachine(f.cx);
  const newASnapshot = {
    revision: 99,
    entries: [{ id: "fresh", provider: "opencode_zen", model: "jev-1.13-free", enabled: true }],
    providers: makeProviders(true),
  };
  f.view.jevRouterPriority.acceptSnapshot(newASnapshot);
  f.view.jevRouterPriority.saving = true;

  // Old A save resolves with stale revision 2 -> must be ignored (including finally not clearing new A's saving).
  resolveOldSave({
    revision: 2,
    entries: [{ id: "stale", provider: "typesafe", model: "jev-1.14.0", enabled: true }],
    providers: makeProviders(false),
  });
  assert.equal(await oldSavePromise, false);
  assert.equal(f.view.jevRouterPriority.snapshot.revision, 99);
  assert.equal(f.view.jevRouterPriority.snapshot.entries[0].id, "fresh");
  assert.equal(f.view.jevRouterPriority.saving, true);
  f.view.jevRouterPriority.saving = false;

  // Also verify A > B > A rejection does not set saveError or overwrite new A.
  f.view.jevRouterPriority.target.pool = mockPool;
  let rejectOldSave;
  pendingSave = () => new Promise((_resolve, reject) => { rejectOldSave = reject; });
  const oldRejectPromise = f.view.jevRouterPriority.save(newASnapshot.entries);
  f.select("VPS");
  f.view.followSelectedMachine(f.cx);
  f.select(null);
  f.view.followSelectedMachine(f.cx);
  f.view.jevRouterPriority.acceptSnapshot(newASnapshot);
  rejectOldSave(new Error("stale failure"));
  assert.equal(await oldRejectPromise, false);
  assert.equal(f.view.jevRouterPriority.saveError, "");
  assert.equal(f.view.jevRouterPriority.snapshot.revision, 99);

  await f.view.close();
});

test("custom OpenAI-compatible providers can be edited (name & base URL) and deleted with confirmation", async () => {
  const customId = "custom-apaid-runcomputer-a2e0bc50";
  const f = await fixture({ view: "settings", tab: "accounts" });
  f.view.extraAPIKeyProviders = [
    { id: "google-ai-studio", label: "Google AI Studio", base_url: "https://generativelanguage.googleapis.com/v1beta/openai", editable: false },
    { id: customId, label: "apaid runcomputer", base_url: "https://api.runcomputer.id/v1", editable: true },
  ];
  f.view.ensureAPIKeyForm("google-ai-studio", "shared", "Google AI Studio");
  f.view.ensureAPIKeyForm(customId, "shared", "apaid runcomputer");
  f.view.apiKeyConfigs["google-ai-studio"] = { keys: [], supports_pool_modes: true, pool_herdr_enabled: true };
  f.view.apiKeyConfigs[customId] = {
    keys: [{ id: `api-${customId}-1`, label: "apaid runcomputer 1", key_masked: "rc_liv••••5c97", enabled: true, allow_herdr: true, pool_mode: "pool" }],
    supports_pool_modes: true,
    pool_herdr_enabled: true,
    share_models: true,
  };
  f.view.hsPriority.readRuntime = async () => ({});

  const poolCalls = [];
  f.view.target.pool = async (args) => {
    poolCalls.push(args);
    if (args[0] === "api-keys" && args[1] === "set-provider") {
      return {
        provider: { id: customId, label: "runcomputer paid", base_url: "https://api.new.runcomputer.id/v1" },
        config: {
          keys: [{ id: `api-${customId}-1`, label: "runcomputer paid 1", key_masked: "rc_liv••••5c97", enabled: true, allow_herdr: true, pool_mode: "pool" }],
          supports_pool_modes: true,
          pool_herdr_enabled: true,
          share_models: true,
        },
      };
    }
    if (args[0] === "api-keys" && args[1] === "remove-provider") {
      return { removed: customId };
    }
    if (args[0] === "status") return { accounts: [], containers: [] };
    return {};
  };

  let tree = f.view.render(f.cx);
  // Built-in providers cannot be edited or deleted.
  assert.equal(findNode(tree, "api-provider-edit-openrouter"), undefined);
  assert.equal(findNode(tree, "api-provider-del-openrouter"), undefined);
  assert.equal(findNode(tree, "api-provider-edit-typesafe"), undefined);
  assert.equal(findNode(tree, "api-provider-edit-google-ai-studio"), undefined);
  assert.equal(findNode(tree, "api-provider-del-google-ai-studio"), undefined);
  // Custom provider shows Edit and Delete controls.
  assert.ok(findNode(tree, `api-provider-edit-${customId}`));
  assert.ok(findNode(tree, `api-provider-del-${customId}`));

  // Open inline edit form, update name and Base URL, and save.
  eventFor(tree, `api-provider-edit-${customId}`, "on_click")(null, f.cx);
  tree = f.view.render(f.cx);
  assert.ok(findNode(tree, `api-provider-edit-form-${customId}`));
  assert.equal(f.view.editAPIProviderName.value(), "apaid runcomputer");
  assert.equal(f.view.editAPIProviderBaseURL.value(), "https://api.runcomputer.id/v1");

  f.view.editAPIProviderName.set_value("runcomputer paid");
  f.view.editAPIProviderBaseURL.set_value("https://api.new.runcomputer.id/v1");
  eventFor(tree, `api-provider-edit-save-${customId}`, "on_click")(null, f.cx);
  await Promise.all(f.tasks);

  assert.ok(poolCalls.some((c) =>
    c[0] === "api-keys" && c[1] === "set-provider" && c[2] === customId &&
    c.includes("--label=runcomputer paid") && c.includes("--base-url=https://api.new.runcomputer.id/v1")
  ));
  assert.equal(f.view.editingAPIProviderId, null);
  tree = f.view.render(f.cx);
  assert.ok(hasText(findNode(tree, `api-key-base-url-${customId}`), "https://api.new.runcomputer.id/v1"));
  assert.ok(hasText(findNode(tree, `api-key-card-toggle-${customId}-shared`), "runcomputer paid (1)"));

  // Delete requires two-step confirmation.
  eventFor(tree, `api-provider-del-${customId}`, "on_click")(null, f.cx);
  assert.equal(f.view.confirmDeleteAPIProviderId, customId);
  assert.equal(poolCalls.some((c) => c[1] === "remove-provider"), false);
  tree = f.view.render(f.cx);
  assert.ok(hasText(findNode(tree, `api-provider-del-${customId}`), "Confirm?"));

  eventFor(tree, `api-provider-del-${customId}`, "on_click")(null, f.cx);
  await Promise.all(f.tasks);
  assert.ok(poolCalls.some((c) => c[0] === "api-keys" && c[1] === "remove-provider" && c[2] === customId));
  assert.equal(f.view.extraAPIKeyProviders.some((p) => p.id === customId), false);
  assert.equal(findNode(f.view.render(f.cx), `api-provider-edit-${customId}`), undefined);
  await f.view.close();
});

test("profile and orchestrator account pickers sort alphabetically, scroll, and filter by search", async () => {
  const mkKey = (id, label, provider, manualOnly = false) => ({
    id,
    label,
    provider,
    harness: "opencode",
    allow_herdr: true,
    manual_only: manualOnly,
    enabled_models: [`${provider}/m1`],
    catalog_models: [{ id: `${provider}/m1` }],
  });
  const accounts = [
    mkKey("th-1", "tokenharbor.ai 1", "custom-th"),
    mkKey("dl-10", "dl.new 10", "custom-dl"),
    mkKey("gai-2", "Google AI Studio 2", "google-ai-studio"),
    mkKey("dl-2", "dl.new 2", "custom-dl"),
    mkKey("rc-2", "runcomputer.id 2", "custom-rc", true),
    mkKey("or-1", "OpenRouter 1", "openrouter"),
    mkKey("gai-1", "Google AI Studio 1", "google-ai-studio"),
  ];
  const orchProfile = { id: "orchestrator/opencode", harness: "opencode", name: "orchestrator", orchestrator: true };

  // 1. Settings -> Profiles popover: natural alphabetical order, scrollable list, and search.
  const settings = await fixture({ view: "settings", tab: "profiles", accounts, orchestrators: [orchProfile] });
  let launched = null;
  settings.view.openProfileInTab = (pr, accId) => { launched = [pr.id, accId]; };

  let tree = settings.view.render(settings.cx);
  eventFor(tree, `prof-acc-pop-${orchProfile.id}`, "on_open_change")(true, settings.cx);
  tree = settings.view.render(settings.cx);

  const listNode = findNode(tree, `prof-acc-list-${orchProfile.id}`);
  assert.ok(listNode, "account popover should contain a bounded scrollable list");
  assert.ok(findNode(tree, `prof-acc-search-${orchProfile.id}`), "account popover should include a search input");

  const optionIds = (listNode.items ?? []).map((n) => n?.key).filter((k) => typeof k === "string" && k.startsWith(`prof-acc-opt-${orchProfile.id}-`));
  assert.deepEqual(optionIds, [
    `prof-acc-opt-${orchProfile.id}-dl-2`,
    `prof-acc-opt-${orchProfile.id}-dl-10`,
    `prof-acc-opt-${orchProfile.id}-gai-1`,
    `prof-acc-opt-${orchProfile.id}-gai-2`,
    `prof-acc-opt-${orchProfile.id}-or-1`,
    `prof-acc-opt-${orchProfile.id}-rc-2`,
    `prof-acc-opt-${orchProfile.id}-th-1`,
  ]);

  // Filter by provider/label substring.
  settings.view.profileAccSearch.set_value("runcomputer");
  tree = settings.view.render(settings.cx);
  const filteredList = findNode(tree, `prof-acc-list-${orchProfile.id}`);
  const filteredIds = (filteredList.items ?? []).map((n) => n?.key).filter((k) => typeof k === "string" && k.startsWith(`prof-acc-opt-${orchProfile.id}-`));
  assert.deepEqual(filteredIds, [`prof-acc-opt-${orchProfile.id}-rc-2`]);
  assert.ok(findNode(tree, `prof-acc-search-clear-${orchProfile.id}`));

  // Clicking a filtered item launches that account and clears search.
  eventFor(tree, `prof-acc-opt-${orchProfile.id}-rc-2`, "on_click")(null, settings.cx);
  assert.deepEqual(launched, [orchProfile.id, "rc-2"]);
  assert.equal(settings.view.profileAccSearch.value(), "");

  // Reopen and verify non-matching query shows empty message and clear button resets.
  eventFor(settings.view.render(settings.cx), `prof-acc-pop-${orchProfile.id}`, "on_open_change")(true, settings.cx);
  settings.view.profileAccSearch.set_value("nonexistent-provider");
  tree = settings.view.render(settings.cx);
  assert.ok(containsText(findNode(tree, `prof-acc-list-${orchProfile.id}`), "No matching accounts."));
  eventFor(tree, `prof-acc-search-clear-${orchProfile.id}`, "on_click")(null, settings.cx);
  assert.equal(settings.view.profileAccSearch.value(), "");

  // 2. Orchestrator launcher modal: alphabetical order + search filtering.
  const launcher = await fixture({ view: "orchestrator-launcher", accounts, orchestrators: [orchProfile] });
  let orchTree = launcher.view.renderOrchestratorLauncher(launcher.cx);
  assert.ok(findNode(orchTree, "orch-launcher-search"));
  const card = findNode(orchTree, "orch-card-opencode");
  const chipIds = [];
  const walkChips = (node) => {
    if (!node || typeof node !== "object") return;
    if (typeof node.key === "string" && node.key.startsWith("orch-launch-acc-opencode-")) chipIds.push(node.key);
    for (const child of node.items ?? []) walkChips(child);
  };
  walkChips(card);
  assert.deepEqual(chipIds, [
    "orch-launch-acc-opencode-dl-2",
    "orch-launch-acc-opencode-dl-10",
    "orch-launch-acc-opencode-gai-1",
    "orch-launch-acc-opencode-gai-2",
    "orch-launch-acc-opencode-or-1",
    "orch-launch-acc-opencode-rc-2",
    "orch-launch-acc-opencode-th-1",
  ]);

  launcher.view.orchAccountSearch.set_value("google");
  orchTree = launcher.view.renderOrchestratorLauncher(launcher.cx);
  assert.ok(findNode(orchTree, "orch-launch-acc-opencode-gai-1"));
  assert.ok(findNode(orchTree, "orch-launch-acc-opencode-gai-2"));
  assert.equal(findNode(orchTree, "orch-launch-acc-opencode-th-1"), undefined);
  assert.ok(findNode(orchTree, "orch-launcher-search-clear"));

  // Space Pool promotion clears manual_only in orchestratorAccounts and enables Launch Auto.
  const promotedLauncher = await fixture({
    view: "orchestrator-launcher",
    accounts: [mkKey("rc-paid-2", "runcomputer paid 2", "custom-rc-paid", true)],
    orchestrators: [orchProfile],
  });
  promotedLauncher.view.updateLaunchModes({
    "/projects/repo": {
      allowed_accounts: ["rc-paid-2"],
      effective_api_key_modes: { "rc-paid-2": "pool" },
    },
  });
  const promotedTree = promotedLauncher.view.renderOrchestratorLauncher(promotedLauncher.cx);
  assert.ok(findNode(promotedTree, "orch-launch-acc-opencode-rc-paid-2"));
  assert.equal(hasText(findNode(promotedTree, "orch-launch-acc-opencode-rc-paid-2"), "Separate"), false,
    "Space-promoted Pool key does not show Separate badge");
  assert.ok(findNode(promotedTree, "orch-launch-auto-opencode").events.on_click,
    "Space-promoted Pool key enables Launch Auto");

  await settings.view.close();
  await launcher.view.close();
  await promotedLauncher.view.close();
});
