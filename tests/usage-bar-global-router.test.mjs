import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const modDir = new URL("../herdr/mods/usage-bar/", import.meta.url);
const [barSource, machineSource, prioritySource, panelSource, routerPanelSource] = await Promise.all(
  ["main.js", "machine.js", "model-priority.js", "priority-panel.js", "global-router-panel.js"]
    .map((file) => readFile(new URL(file, modDir), "utf8")),
);

const theme = {
  background: "#ffffff",
  surface: "#fafafa",
  selected: "#eeeeee",
  border: "#dddddd",
  foreground: "#111111",
  muted: "#777777",
  dim: "#999999",
  input: "#cccccc",
  accent: "#0066cc",
  popover: "#ffffff",
  hover: "#eeeeee",
  working: "#aa6600",
  blocked: "#cc0000",
  done: "#16a34a",
  solid: "#0066cc",
  solid_foreground: "#ffffff",
  raised: "#f2f2f2",
};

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
      if (name === "checked") return (value) => { target.checked = value; return el; };
      if (name === "selected") return (value) => { target.selected = value; return el; };
      if (name === "text_color") return (value) => { target.textColor = value; target.styles.add(name); return el; };
      if (name === "opacity") return (value) => { target.opacity = value; target.styles.add(name); return el; };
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

function baseStatus() {
  return {
    config: {
      version: 1,
      revision: 1,
      strict_jev: false,
      models: [
        {
          id: "deepseek-v4.1-flash-1214",
          name: "DeepSeek V4.1 Flash 1214",
          kind: "api_pool",
          enabled: true,
          strategy: "",
          tier: "auto",
          note: "",
          card_model: "",
          routes: [
            { provider: "go", model: "deepseek-v4.1-flash-1214", enabled: true },
            { provider: "zen", model: "deepseek-v4.1-flash-1214", enabled: true },
            { provider: "openrouter", model: "deepseek-v4.1-flash-1214", enabled: true },
          ],
        },
        {
          id: "native-gemini",
          name: "Native Gemini",
          kind: "native",
          enabled: false,
          strategy: "largest_first",
          tier: "paid",
          note: "",
          card_model: "",
          routes: [{ provider: "agy", model: "gemini-pro", enabled: true }],
        },
      ],
    },
    model_status: {
      "deepseek-v4.1-flash-1214": { ready: true, healthy_routes: 2, total_routes: 3, reason: "" },
      "native-gemini": { ready: false, healthy_routes: 0, total_routes: 1, reason: "No credentials" },
    },
    sources: {
      api_providers: [
        {
          id: "go", label: "OpenCode Go",
          models: [
            { id: "deepseek-v4.1-flash-1214", name: "DeepSeek V4.1 Flash 1214" },
            { id: "minimax-m2", name: "MiniMax M2" },
          ],
        },
        {
          id: "zen", label: "OpenCode Zen",
          models: [{ id: "glm-5", name: "GLM 5" }],
        },
        {
          id: "openrouter", label: "OpenRouter",
          models: [{ id: "anthropic/claude-x", name: "Claude X" }],
        },
      ],
      native_harnesses: [
        { harness: "agy", label: "AGY", models: [{ id: "gemini-3-pro", name: "Gemini 3 Pro" }] },
        { harness: "codex", label: "Codex", models: [{ id: "gpt-5", name: "GPT-5" }] },
      ],
    },
  };
}

function strictStatus(enabled, revision) {
  const status = baseStatus();
  status.config.revision = revision;
  status.config.strict_jev = enabled;
  return status;
}

function inputState(options = {}) {
  return {
    placeholder: options.placeholder ?? "",
    text: "",
    handlers: {},
    released: false,
    on(name, callback) { this.handlers[name] = callback; },
    set_value(value) { this.text = String(value ?? ""); },
    value() { return this.text; },
    set_masked(value) { this.masked = value; },
    focus() { this.focused = true; },
    release() { this.released = true; },
  };
}

function setInput(panel, input, value, cx) {
  input.set_value(value);
  input.handlers.change?.(null, cx);
}

async function panelFixture(initialStatus, { machine = null, allowChanges = () => true } = {}) {
  const tasks = [];
  const poolCalls = [];
  const tempWrites = [];
  const tempFiles = new Map();
  const execCalls = [];
  let tempCounter = 0;
  let notifications = 0;
  const stubs = { pool: null };
  const state = { status: initialStatus };

  const exec = async (command, args, options) => {
    execCalls.push({ command, args, options });
    if (command === "mktemp") {
      return { code: 0, stdout: `/tmp/gr-private-${++tempCounter}\n`, stderr: "" };
    }
    if (command === "rm" || command === "rmdir") return { code: 0, stdout: "", stderr: "" };
    throw new Error(`unexpected exec ${command}`);
  };
  const writeTextFile = async (path, content, mode) => {
    tempWrites.push({ path, content, mode });
    tempFiles.set(path, content);
  };
  const context = vm.createContext({ fetch: async () => ({ ok: true, json: async () => ({}) }) });
  const shim = (exports) => new vm.SyntheticModule(Object.keys(exports), function () {
    for (const [key, value] of Object.entries(exports)) this.setExport(key, value);
  }, { context });
  const mod = new vm.SourceTextModule(routerPanelSource, { context });
  const deps = {
    "gpui-kit": shim({ div: element }),
    "gpui-base": shim({
      h_flex: element,
      v_flex: element,
      Input: { new: (input) => Object.assign(element(), { inputState: input }) },
      Button: { new: element },
      Checkbox: { new: element },
      InputState: { new: inputState },
    }),
    herdr: shim({ exec, writeTextFile }),
  };
  await mod.link((name) => deps[name]);
  await mod.evaluate();
  const target = {
    machine,
    pool: async (args) => {
      const call = [...args];
      poolCalls.push(call);
      return stubs.pool ? stubs.pool(call) : state.status;
    },
  };
  const panel = new mod.namespace.GlobalRouterPanel(target, { allowChanges });
  const cx = {
    notify() { notifications++; },
    spawn(fn) {
      const task = Promise.resolve(fn(cx));
      tasks.push(task);
      return task;
    },
  };
  const flush = async () => {
    while (tasks.length) await tasks.shift();
  };
  const loadFirst = async () => {
    const task = panel.refresh(cx);
    await flush();
    return task;
  };
  return {
    panel, target, cx, stubs, state, poolCalls, tempWrites, tempFiles, execCalls, flush, loadFirst,
    notifications: () => notifications,
  };
}

async function click(f, id) {
  const tree = f.panel.render(theme);
  eventFor(tree, id, "on_click")(null, f.cx);
  await f.flush();
}

async function addRouteByPicker(f, sourceId, modelId) {
  await click(f, "gr-route-source");
  await click(f, `gr-route-source-${sourceId}`);
  await click(f, "gr-route-model");
  await click(f, `gr-route-model-${modelId}`);
  await click(f, "gr-route-add");
}

test("renders Strict JEV banner, model badges, and toggles strict mode", async () => {
  const f = await panelFixture(baseStatus());
  await f.loadFirst();
  const tree = f.panel.render(theme);

  assert.ok(findNode(tree, "gr-strict-banner"));
  assert.ok(hasText(tree, "Strict Global Router (JEV & orchestrators · ignore legacy per-account checkboxes)"));
  assert.equal(findNode(tree, "gr-strict-toggle").checked, false);

  const deepseek = findNode(tree, "gr-model-deepseek-v4.1-flash-1214");
  assert.ok(deepseek);
  assert.ok(hasText(deepseek, "API POOL"));
  assert.ok(hasText(deepseek, "2/3 routes ready"));
  assert.ok(hasText(deepseek, "smallest_first"));
  assert.ok(hasText(deepseek, "default"));
  assert.ok(findNode(deepseek, "gr-expand-deepseek-v4.1-flash-1214"));
  assert.ok(findNode(deepseek, "gr-edit-deepseek-v4.1-flash-1214"));
  assert.ok(findNode(deepseek, "gr-delete-deepseek-v4.1-flash-1214"));

  const nativeRow = findNode(tree, "gr-model-native-gemini");
  assert.ok(nativeRow);
  assert.ok(hasText(nativeRow, "NATIVE"));
  assert.ok(hasText(nativeRow, "No credentials"));
  assert.ok(hasText(nativeRow, "largest_first"));
  assert.ok(hasText(nativeRow, "Disabled"));
  assert.equal(findNode(nativeRow, "gr-disabled-native-gemini").textColor, theme.dim);
  assert.ok(findNode(nativeRow, "gr-disabled-native-gemini").opacity < 1);

  f.stubs.pool = async (args) => args[1] === "set-strict" ? strictStatus(true, 2) : baseStatus();
  eventFor(tree, "gr-strict-toggle", "on_change")(true, f.cx);
  await f.flush();
  assert.deepEqual(f.poolCalls.at(-1), [
    "global-router", "set-strict", "--enabled=true", "--revision=1",
  ]);
  assert.equal(f.panel.status.config.strict_jev, true);
  let next = f.panel.render(theme);
  assert.equal(findNode(next, "gr-strict-toggle").checked, true);
  assert.ok(containsText(next, "Strict Global Router enabled."));

  f.stubs.pool = async () => strictStatus(false, 3);
  eventFor(next, "gr-strict-toggle", "on_change")(false, f.cx);
  await f.flush();
  assert.deepEqual(f.poolCalls.at(-1), [
    "global-router", "set-strict", "--enabled=false", "--revision=2",
  ]);
  assert.equal(f.panel.status.config.strict_jev, false);
});

test("toggling a model's master Enabled checkbox preserves its routes", async () => {
  const initial = baseStatus();
  const f = await panelFixture(initial);
  await f.loadFirst();

  const disabledStatus = baseStatus();
  disabledStatus.config.revision = 2;
  disabledStatus.config.models[0].enabled = false;
  f.stubs.pool = async (args) => args[1] === "toggle" ? disabledStatus : initial;

  let tree = f.panel.render(theme);
  eventFor(tree, "gr-toggle-deepseek-v4.1-flash-1214", "on_change")(false, f.cx);
  await f.flush();
  assert.deepEqual(f.poolCalls.at(-1), [
    "global-router", "toggle", "--id=deepseek-v4.1-flash-1214", "--enabled=false", "--revision=1",
  ]);
  assert.equal(f.panel.status.config.models[0].enabled, false);
  assert.equal(JSON.stringify(f.panel.status.config.models[0].routes),
    JSON.stringify(initial.config.models[0].routes));

  tree = f.panel.render(theme);
  const row = findNode(tree, "gr-model-deepseek-v4.1-flash-1214");
  assert.ok(row, "disabled model stays in the list");
  assert.ok(hasText(row, "Disabled"));
  assert.equal(findNode(row, "gr-toggle-deepseek-v4.1-flash-1214").checked, false);
  assert.ok(findNode(row, "gr-disabled-deepseek-v4.1-flash-1214"));

  const enabledStatus = baseStatus();
  enabledStatus.config.revision = 3;
  f.stubs.pool = async () => enabledStatus;
  eventFor(tree, "gr-toggle-deepseek-v4.1-flash-1214", "on_change")(true, f.cx);
  await f.flush();
  assert.deepEqual(f.poolCalls.at(-1), [
    "global-router", "toggle", "--id=deepseek-v4.1-flash-1214", "--enabled=true", "--revision=2",
  ]);
  assert.equal(f.panel.status.config.models[0].enabled, true);
  assert.equal(JSON.stringify(f.panel.status.config.models[0].routes),
    JSON.stringify(initial.config.models[0].routes));
});

test("creates a multi-provider api_pool model, reorders routes, and saves via a private file", async () => {
  const initial = baseStatus();
  initial.config.revision = 4;
  const f = await panelFixture(initial);
  await f.loadFirst();

  await click(f, "gr-add-model");
  let tree = f.panel.render(theme);
  assert.ok(findNode(tree, "gr-editor"));
  setInput(f.panel, f.panel.idInput, "multi-model", f.cx);
  setInput(f.panel, f.panel.nameInput, "Multi Model", f.cx);
  tree = f.panel.render(theme);
  assert.ok(hasText(tree, "api_pool"));
  assert.ok(hasText(tree, "Inherit (smallest_first)"));

  await addRouteByPicker(f, "go", "deepseek-v4.1-flash-1214");
  await addRouteByPicker(f, "zen", "glm-5");

  await click(f, "gr-route-source");
  await click(f, "gr-route-source-openrouter");
  setInput(f.panel, f.panel.customModelInput, "custom/model-v1", f.cx);
  await click(f, "gr-route-add");

  assert.equal(f.panel.draft.routes.length, 3);
  await click(f, "gr-route-down-0");
  await click(f, "gr-route-up-2");
  tree = f.panel.render(theme);
  eventFor(tree, "gr-route-enable-1", "on_change")(false, f.cx);
  await f.flush();
  assert.equal(JSON.stringify(f.panel.draft.routes), JSON.stringify([
    { provider: "zen", model: "glm-5", enabled: true },
    { provider: "openrouter", model: "custom/model-v1", enabled: false },
    { provider: "go", model: "deepseek-v4.1-flash-1214", enabled: true },
  ]));

  let savedPayload = null;
  let saveCall = null;
  f.stubs.pool = async (args) => {
    if (args[1] === "save") {
      saveCall = args;
      const fileArg = args.find((arg) => arg.startsWith("--file="));
      const path = fileArg.slice("--file=".length);
      savedPayload = JSON.parse(f.tempFiles.get(path));
      const status = baseStatus();
      status.config = { ...savedPayload, revision: savedPayload.revision + 1 };
      return status;
    }
    return initial;
  };

  tree = f.panel.render(theme);
  eventFor(tree, "gr-save", "on_click")(null, f.cx);
  await f.flush();

  assert.ok(saveCall, "save command was called");
  assert.equal(saveCall[0], "global-router");
  assert.equal(saveCall[1], "save");
  assert.equal(saveCall[2], "--revision=4");
  assert.equal(saveCall[3], "--file=/tmp/gr-private-1/global-router.json");
  assert.deepEqual(Object.keys(savedPayload).sort(), ["models", "revision", "strict_jev", "version"]);
  assert.equal(savedPayload.version, 1);
  assert.equal(savedPayload.revision, 4);
  assert.equal(savedPayload.strict_jev, false);
  assert.deepEqual(savedPayload.models.at(-1), {
    id: "multi-model",
    name: "Multi Model",
    kind: "api_pool",
    enabled: true,
    strategy: "",
    tier: "auto",
    note: "",
    card_model: "",
    routes: [
      { provider: "zen", model: "glm-5", enabled: true },
      { provider: "openrouter", model: "custom/model-v1", enabled: false },
      { provider: "go", model: "deepseek-v4.1-flash-1214", enabled: true },
    ],
  });
  assert.equal(f.panel.draft, null);
  assert.equal(f.panel.status.config.revision, 5);
  assert.ok(f.panel.status.config.models.some((model) => model.id === "multi-model"));
  assert.equal(f.tempWrites.length, 1);
  assert.equal(f.tempWrites[0].path, "/tmp/gr-private-1/global-router.json");
  assert.ok(f.execCalls.some((call) => call.command === "rm" &&
    call.args.includes("/tmp/gr-private-1/global-router.json")));
  assert.ok(f.execCalls.some((call) => call.command === "rmdir" && call.args.includes("/tmp/gr-private-1")));
  assert.ok(containsText(f.panel.render(theme), "Saved Global Router model Multi Model."));
});

test("creates native harness models with smallest_first and largest_first strategies", async () => {
  for (const strategy of ["smallest_first", "largest_first"]) {
    const initial = baseStatus();
    initial.config.revision = 10;
    const f = await panelFixture(initial);
    await f.loadFirst();

    await click(f, "gr-add-model");
    setInput(f.panel, f.panel.idInput, `native-${strategy}`, f.cx);
    setInput(f.panel, f.panel.nameInput, `Native ${strategy}`, f.cx);
    let tree = f.panel.render(theme);
    eventFor(tree, "gr-kind", "on_click")(null, f.cx);
    await f.flush();
    tree = f.panel.render(theme);
    assert.ok(findNode(tree, "gr-kind-api_pool"));
    assert.ok(findNode(tree, "gr-kind-native"));
    eventFor(tree, "gr-kind-native", "on_click")(null, f.cx);
    await f.flush();

    await click(f, "gr-strategy");
    tree = f.panel.render(theme);
    assert.ok(findNode(tree, "gr-strategy-inherit"));
    assert.ok(findNode(tree, "gr-strategy-smallest_first"));
    assert.ok(findNode(tree, "gr-strategy-largest_first"));
    await click(f, `gr-strategy-${strategy}`);

    await click(f, "gr-tier");
    await click(f, "gr-tier-paid");
    setInput(f.panel, f.panel.noteInput, "JEV note", f.cx);
    setInput(f.panel, f.panel.cardModelInput, "card-alias", f.cx);

    await click(f, "gr-route-source");
    tree = f.panel.render(theme);
    assert.ok(findNode(tree, "gr-route-source-codex"), "native harness choices are listed");
    await click(f, "gr-route-source-codex");
    await click(f, "gr-route-model");
    await click(f, "gr-route-model-gpt-5");
    await click(f, "gr-route-add");

    let saved = null;
    f.stubs.pool = async (args) => {
      if (args[1] === "save") {
        const path = args.find((arg) => arg.startsWith("--file=")).slice("--file=".length);
        saved = JSON.parse(f.tempFiles.get(path));
        const status = baseStatus();
        status.config = { ...saved, revision: saved.revision + 1 };
        return status;
      }
      return initial;
    };
    tree = f.panel.render(theme);
    eventFor(tree, "gr-save", "on_click")(null, f.cx);
    await f.flush();
    assert.ok(saved);
    assert.deepEqual(saved.models.at(-1), {
      id: `native-${strategy}`,
      name: `Native ${strategy}`,
      kind: "native",
      enabled: true,
      strategy,
      tier: "paid",
      note: "JEV note",
      card_model: "card-alias",
      routes: [{ harness: "codex", model: "gpt-5", enabled: true }],
    });
  }
});

test("deletes a model and displays revision conflict and write errors cleanly", async () => {
  // Successful delete.
  const initial = baseStatus();
  initial.config.revision = 7;
  const f = await panelFixture(initial);
  await f.loadFirst();
  const afterDelete = baseStatus();
  afterDelete.config.revision = 8;
  afterDelete.config.models = afterDelete.config.models.filter((model) => model.id !== "native-gemini");
  f.stubs.pool = async (args) => args[1] === "remove" ? afterDelete : initial;
  let tree = f.panel.render(theme);
  eventFor(tree, "gr-delete-native-gemini", "on_click")(null, f.cx);
  await f.flush();
  assert.deepEqual(f.poolCalls.at(-1), [
    "global-router", "remove", "--id=native-gemini", "--revision=7",
  ]);
  assert.equal(f.panel.status.config.models.length, 1);
  assert.ok(hasText(f.panel.render(theme), "Deleted Global Router model Native Gemini."));

  // Save revision conflict reloads the latest revision and keeps the draft for retry.
  const conflicted = baseStatus();
  conflicted.config.revision = 10;
  const c = await panelFixture(conflicted);
  await c.loadFirst();
  tree = c.panel.render(theme);
  eventFor(tree, "gr-edit-deepseek-v4.1-flash-1214", "on_click")(null, c.cx);
  await c.flush();
  setInput(c.panel, c.panel.nameInput, "Renamed DeepSeek", c.cx);
  const latest = baseStatus();
  latest.config.revision = 11;
  latest.config.models[0].name = "Other Change";
  let statusReads = 0;
  c.stubs.pool = async (args) => {
    if (args[1] === "save") {
      throw new Error("global router revision conflict (expected 10, current 11); reload with global-router status");
    }
    if (args[1] === "status") statusReads++;
    return latest;
  };
  tree = c.panel.render(theme);
  eventFor(tree, "gr-save", "on_click")(null, c.cx);
  await c.flush();
  const saveCall = c.poolCalls.find((call) => call[1] === "save");
  assert.ok(saveCall);
  assert.equal(saveCall[2], "--revision=10");
  assert.ok(saveCall[3].startsWith("--file="));
  assert.ok(statusReads >= 1);
  assert.match(c.panel.error, /Could not save Global Router model/);
  assert.match(c.panel.error, /revision conflict/);
  assert.equal(c.panel.status.config.revision, 11);
  assert.ok(c.panel.draft, "draft stays open after a conflict");
  assert.equal(c.panel.draft.revision, 11, "draft adopts the refreshed revision");
  assert.equal(c.panel.draft.name, "Renamed DeepSeek");
  assert.match(c.panel.notice, /Reloaded the latest Global Router settings/);
  tree = c.panel.render(theme);
  assert.ok(containsText(tree, "Could not save Global Router model"));
  assert.ok(containsText(tree, "revision conflict"));
  assert.ok(containsText(tree, "Reloaded the latest Global Router settings after a revision conflict."));

  // A failing delete keeps the authoritative list and displays the error.
  const failed = await panelFixture(baseStatus());
  await failed.loadFirst();
  failed.stubs.pool = async (args) => {
    if (args[1] === "remove") throw new Error("remove denied by backend");
    return baseStatus();
  };
  tree = failed.panel.render(theme);
  eventFor(tree, "gr-delete-native-gemini", "on_click")(null, failed.cx);
  await failed.flush();
  assert.match(failed.panel.error, /Could not delete Native Gemini/);
  assert.match(failed.panel.error, /remove denied by backend/);
  assert.equal(failed.panel.status.config.models.length, 2);
  assert.ok(containsText(failed.panel.render(theme), "remove denied by backend"));
});

test("validates the model form and renders remote machines read-only", async () => {
  const f = await panelFixture(baseStatus());
  await f.loadFirst();
  await click(f, "gr-add-model");
  await click(f, "gr-save");
  assert.match(f.panel.formError, /Model ID is required/);
  assert.ok(containsText(f.panel.render(theme), "Model ID is required"));

  const remote = await panelFixture(baseStatus(), { machine: "devbox" });
  await remote.loadFirst();
  const tree = remote.panel.render(theme);
  assert.ok(hasText(tree,
    "Global Router settings can only be edited on this computer. Open Router on the local machine to make changes."));
  assert.equal(findNode(tree, "gr-strict-toggle").disabled, true);
  assert.equal(findNode(tree, "gr-add-model").disabled, true);
  assert.equal(findNode(tree, "gr-delete-native-gemini").disabled, true);
  assert.equal(findNode(tree, "gr-model-deepseek-v4.1-flash-1214") !== undefined, true);
});

async function mainFixture(props = {}, options = {}) {
  let activeSpaces = [{ id: "local-space", active: true, machine: null, folder: "/projects/repo" }];
  const tasks = [];
  const commands = [];
  const poolCalls = [];
  const tempWrites = [];
  const inputStates = [];
  const context = vm.createContext({ fetch: async () => ({ ok: true, json: async () => ({}) }) });
  const shim = (exports) => new vm.SyntheticModule(Object.keys(exports), function () {
    for (const [key, value] of Object.entries(exports)) this.setExport(key, value);
  }, { context });
  const input = (state) => Object.assign(element(), { inputState: state });
  const newInputState = (options = {}) => {
    const state = inputState(options);
    inputStates.push(state);
    return state;
  };
  const remoteStatus = baseStatus();
  remoteStatus.config.revision = 30;
  remoteStatus.config.models = [{
    ...remoteStatus.config.models[0],
    id: "remote-model",
    name: "Remote Model",
  }];
  const exec = async (command, args, execOptions) => {
    const allArgs = command === "sh" ? args.slice(3) : args;
    if (allArgs[0] === "global-router" && allArgs[1] === "status") {
      poolCalls.push({ args: [...allArgs], on: execOptions?.on ?? null });
      let status = execOptions?.on ? remoteStatus : baseStatus();
      if (!execOptions?.on && options.strictJev != null) {
        status = { ...status, config: { ...status.config, strict_jev: options.strictJev } };
      }
      return { code: 0, stdout: JSON.stringify(status), stderr: "" };
    }
    if (allArgs[0] === "mktemp") return { code: 0, stdout: "/tmp/gr-private-main\n", stderr: "" };
    if (allArgs[0] === "rm" || allArgs[0] === "rmdir") return { code: 0, stdout: "", stderr: "" };
    return { code: 0, stdout: "{}", stderr: "" };
  };
  const api = {
    appHome: () => "/home/laptop/.config/herdr-app",
    checking: () => true,
    closeOverlay() {},
    exec,
    home: () => "/home/laptop",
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
    machines: () => [{ name: "devbox" }],
    spaces: () => activeSpaces,
    theme: () => theme,
    window: () => ({ visible: true }),
    writeTextFile: async (path, content) => { tempWrites.push({ path, content }); },
  };
  const machine = new vm.SourceTextModule(machineSource, { context });
  const priority = new vm.SourceTextModule(prioritySource, { context });
  const priorityPanel = new vm.SourceTextModule(panelSource, { context });
  const routerPanel = new vm.SourceTextModule(routerPanelSource, { context });
  const bar = new vm.SourceTextModule(barSource, {
    context,
    importModuleDynamically: async (specifier) => {
      if (specifier === "./global-router-panel.js") return routerPanel;
      throw new Error(`Unexpected dynamic import ${specifier}`);
    },
  });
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
      InputState: { new: newInputState },
      TextareaState: { new: newInputState },
      ScrollHandle: { new: () => ({ scroll_to_item() {} }) },
    }),
    herdr: shim(api),
    "./machine.js": machine,
    "./model-priority.js": priority,
    "./priority-panel.js": priorityPanel,
  };
  await routerPanel.link((name) => name === "herdr" ? deps.herdr :
    name === "gpui-kit" ? deps["gpui-kit"] :
    name === "gpui-base" ? deps["gpui-base"] : deps[name]);
  await routerPanel.evaluate();
  await priorityPanel.link((name) => deps[name]);
  await priorityPanel.evaluate();
  await bar.link((name) => deps[name]);
  await bar.evaluate();

  const cx = {
    focus_handle: () => ({}),
    notify() {},
    spawn(fn) { const task = fn(cx); tasks.push(task); return task; },
    timer: { after() {}, every() {} },
    async sleep() {},
  };
  const ViewClass = bar.namespace.default;
  const view = new ViewClass();
  view.init(props, cx);
  const flush = async () => {
    for (let pas = 0; pas < 4; pas++) {
      while (tasks.length) await tasks.shift();
      await Promise.resolve();
    }
  };
  return {
    view, cx, tasks, commands, poolCalls, tempWrites, inputStates, flush,
    selectMachine(machineName) {
      activeSpaces = [{
        id: machineName ? `${machineName}/space` : "local-space",
        active: true,
        machine: machineName,
        folder: "/projects/repo",
      }];
    },
  };
}

test("Settings Router tab lazy-loads the panel, refreshes on machine switch, and releases on close", async () => {
  const f = await mainFixture({ view: "settings", tab: "accounts" });
  let tree = f.view.render(f.cx);
  assert.ok(findNode(tree, "settings-tab-router"));
  assert.equal(f.poolCalls.length, 0, "status is not loaded before the Router tab is selected");

  eventFor(tree, "settings-tab-router", "on_click")(null, f.cx);
  await f.view.globalRouterPanelLoading;
  await f.flush();
  assert.equal(f.view.settingsTab, "router");
  assert.ok(f.view.globalRouterPanel);
  assert.equal(f.poolCalls.length, 1);
  assert.deepEqual(f.poolCalls[0], { args: ["global-router", "status"], on: null });
  tree = f.view.render(f.cx);
  assert.ok(findNode(tree, "gr-panel"));
  assert.ok(hasText(tree, "Global Router"));
  assert.ok(findNode(tree, "gr-model-deepseek-v4.1-flash-1214"));

  f.selectMachine("devbox");
  assert.equal(f.view.followSelectedMachine(f.cx), true);
  await f.view.globalRouterPanelLoading;
  await f.flush();
  assert.equal(f.poolCalls.at(-1).on, "devbox");
  assert.ok(f.view.globalRouterPanel.status.config.models.some((model) => model.id === "remote-model"));
  tree = f.view.render(f.cx);
  assert.ok(findNode(tree, "gr-model-remote-model"));
  assert.ok(findNode(tree, "gr-remote-note"));

  await f.view.close();
  assert.ok(f.view.globalRouterPanel.inputs.every((input) => input.released));
});


function providerStatus() {
  const status = baseStatus();
  status.sources.api_providers.push(
    {
      id: "google-ai-studio", label: "Google AI Studio",
      models: [{ id: "gemini-2.5-flash", name: "Gemini 2.5 Flash" }],
    },
    {
      id: "zcode", label: "ZCode (Z.AI GLM)",
      models: [{ id: "GLM-5.3", name: "GLM-5.3" }],
    },
    {
      id: "commandcode", label: "Command Code",
      models: [{ id: "vendor/Model", name: "Command Code Model" }],
    },
  );
  return status;
}

test("imports and seeds Global Router models from providers", async () => {
  const initial = providerStatus();
  initial.config.revision = 20;
  const f = await panelFixture(initial);
  await f.loadFirst();
  let tree = f.panel.render(theme);
  const seedButton = findNode(tree, "gr-seed");
  assert.ok(seedButton);
  assert.ok(hasText(seedButton, "Import / Seed from providers"));

  const seeded = providerStatus();
  seeded.config.revision = 21;
  seeded.config.strict_jev = true;
  seeded.config.models = [
    ...seeded.config.models,
    {
      id: "gemini-2-5-flash",
      name: "Gemini 2.5 Flash",
      kind: "api_pool",
      enabled: true,
      strategy: "smallest_first",
      tier: "auto",
      note: "",
      card_model: "",
      routes: [{ provider: "google-ai-studio", model: "gemini-2.5-flash", enabled: true }],
    },
  ];
  f.stubs.pool = async (args) => args[1] === "seed" ? seeded : initial;
  eventFor(tree, "gr-seed", "on_click")(null, f.cx);
  await f.flush();
  assert.deepEqual(f.poolCalls.at(-1), ["global-router", "seed", "--apply"]);
  assert.ok(f.panel.status.config.models.some((m) => m.id === "gemini-2-5-flash"));
  tree = f.panel.render(theme);
  assert.ok(containsText(tree, "Imported Global Router models from providers."));
});

test("creates Google AI Studio, ZCode, and Command Code routes with protocol hints", async () => {
  const cases = [
    {
      provider: "google-ai-studio", model: "gemini-2.5-flash", prefix: "Google",
      hint: "All enabled Google AI Studio keys auto-rotate with quota_project",
    },
    {
      provider: "zcode", model: "GLM-5.3", prefix: "ZCode",
      hint: "All enabled ZCode accounts auto-rotate",
    },
    {
      provider: "commandcode", model: "vendor/Model", prefix: "Command Code",
      hint: "All enabled Command Code accounts auto-rotate",
    },
  ];
  for (const item of cases) {
    const initial = providerStatus();
    initial.config.revision = 30;
    const f = await panelFixture(initial);
    await f.loadFirst();
    await click(f, "gr-add-model");
    setInput(f.panel, f.panel.idInput, `route-${item.provider}`, f.cx);
    setInput(f.panel, f.panel.nameInput, `${item.prefix} Route`, f.cx);
    await addRouteByPicker(f, item.provider, item.model);
    assert.equal(f.panel.draft.routes.length, 1);
    assert.equal(JSON.stringify(f.panel.draft.routes[0]),
      JSON.stringify({ provider: item.provider, model: item.model, enabled: true }));
    let tree = f.panel.render(theme);
    assert.ok(findNode(tree, "gr-protocol-hint"));
    assert.ok(containsText(tree, item.hint));

    let saved = null;
    f.stubs.pool = async (args) => {
      if (args[1] === "save") {
        const path = args.find((arg) => arg.startsWith("--file=")).slice("--file=".length);
        saved = JSON.parse(f.tempFiles.get(path));
        const status = providerStatus();
        status.config = { ...saved, revision: saved.revision + 1 };
        return status;
      }
      return initial;
    };
    tree = f.panel.render(theme);
    eventFor(tree, "gr-save", "on_click")(null, f.cx);
    await f.flush();
    assert.ok(saved);
    assert.equal(JSON.stringify(saved.models.at(-1).routes),
      JSON.stringify([{ provider: item.provider, model: item.model, enabled: true }]));
  }
});

test("Accounts tab shows Global Router badge and hides legacy Pool/Separate controls when Strict JEV is active", async () => {
  const f = await mainFixture({ view: "settings", tab: "accounts" }, { strictJev: true });
  let tree = f.view.render(f.cx);
  assert.ok(findNode(tree, "settings-tab-router"));
  f.view.selectSettingsTab("accounts", f.cx);
  await f.flush();
  assert.equal(f.view.globalRouterStrictJev, true);
  tree = f.view.render(f.cx);
  const badge = findNode(tree, "global-router-managed-badge");
  assert.ok(badge);
  assert.ok(hasText(badge, "Routing managed by Global Router"));

  // Legacy Pool/Separate bulk filtering and per-key mode controls disappear.
  f.view.apiKeyConfigs = {
    openrouter: {
      supports_pool_modes: true,
      share_models: true,
      keys: [{ id: "or-1", label: "OpenRouter One", enabled: true, allow_herdr: true, pool_mode: "pool" }],
      override_keys: [],
    },
  };
  const actionBtn = (id) => element(id);
  f.view.apiKeyCardExpanded = { "openrouter:shared": true };
  const card = f.view.renderAPIKeyCard(theme, actionBtn, "openrouter", "shared");
  assert.equal(findNode(card, "openrouter-pool-filters"), undefined);
  assert.equal(findNode(card, "api-key-pool-seg-openrouter-or-1"), undefined);
  assert.equal(findNode(card, "or-not-present"), undefined);

  // When Strict JEV is off/unset, legacy controls remain available.
  f.view.globalRouterStrictJev = false;
  const legacyCard = f.view.renderAPIKeyCard(theme, actionBtn, "openrouter", "shared");
  assert.ok(findNode(legacyCard, "openrouter-pool-filters"));
  assert.ok(findNode(legacyCard, "api-key-pool-seg-openrouter-or-1"));
});

test("quick search across all providers, auto-slug, mixed commandcode/zcode, and per-route reasoning override", async () => {
  const initial = providerStatus();
  initial.config.revision = 40;
  initial.sources.api_providers.find((p) => p.id === "commandcode").models.push(
    { id: "deepseek/deepseek-v4.1-flash-1214", name: "DeepSeek V4.1 Flash", reasoning_levels: ["low", "high", "max"] },
    { id: "claude-sonnet-5-5", name: "Claude Sonnet 5.5" },
  );
  initial.sources.api_providers.find((p) => p.id === "go").models[0].reasoning_levels = ["low", "medium", "high"];
  const f = await panelFixture(initial);
  await f.loadFirst();

  await click(f, "gr-add-model");
  setInput(f.panel, f.panel.quickSearchInput, "deepseek 1214", f.cx);
  let tree = f.panel.render(theme);
  assert.ok(findNode(tree, "gr-quick-results"));
  assert.ok(findNode(tree, "gr-quick-add-go-deepseek-v4.1-flash-1214"));
  assert.ok(findNode(tree, "gr-quick-add-commandcode-deepseek/deepseek-v4.1-flash-1214"));

  // Adding first route from quick search auto-fills Display Name and ID slug.
  await click(f, "gr-quick-add-go-deepseek-v4.1-flash-1214");
  assert.equal(f.panel.draft.id, "deepseek-v4.1-flash-1214");
  assert.equal(f.panel.draft.name, "DeepSeek V4.1 Flash 1214");

  // Mixing Command Code chat model + ZCode works smoothly.
  await click(f, "gr-quick-add-commandcode-deepseek/deepseek-v4.1-flash-1214");
  setInput(f.panel, f.panel.quickSearchInput, "GLM-5.3", f.cx);
  await click(f, "gr-quick-add-zcode-GLM-5.3");
  assert.equal(f.panel.draft.routes.length, 3);

  // Mixing Google AI Studio or Anthropic-only Command Code Claude is blocked upfront.
  setInput(f.panel, f.panel.quickSearchInput, "gemini-2.5-flash", f.cx);
  tree = f.panel.render(theme);
  assert.equal(findNode(tree, "gr-quick-add-google-ai-studio-gemini-2.5-flash").disabled, true);
  setInput(f.panel, f.panel.quickSearchInput, "claude-sonnet-5-5", f.cx);
  tree = f.panel.render(theme);
  assert.equal(findNode(tree, "gr-quick-add-commandcode-claude-sonnet-5-5").disabled, true);

  // Set per-route reasoning override on route 1 (Command Code -> off) and keep route 0 as Auto.
  await click(f, "gr-route-effort-1");
  tree = f.panel.render(theme);
  assert.ok(findNode(tree, "gr-route-effort-options-1"));
  assert.ok(containsText(tree, "low, high, max"));
  await click(f, "gr-route-effort-1-off");
  assert.equal(f.panel.draft.routes[1].effort, "off");

  // Update slug to avoid colliding with baseStatus existing ID.
  setInput(f.panel, f.panel.idInput, "deepseek-mixed-1214", f.cx);
  let saved = null;
  f.stubs.pool = async (args) => {
    if (args[1] === "save") {
      const path = args.find((arg) => arg.startsWith("--file=")).slice("--file=".length);
      saved = JSON.parse(f.tempFiles.get(path));
      const status = providerStatus();
      status.config = { ...saved, revision: saved.revision + 1 };
      return status;
    }
    return initial;
  };
  await click(f, "gr-save");
  assert.ok(saved);
  assert.deepEqual(saved.models.at(-1).routes, [
    { provider: "go", model: "deepseek-v4.1-flash-1214", enabled: true },
    { provider: "commandcode", model: "deepseek/deepseek-v4.1-flash-1214", effort: "off", enabled: true },
    { provider: "zcode", model: "GLM-5.3", enabled: true },
  ]);
});

test("native AGY effort-suffix routes render unified efforts pill and default marker", async () => {
  const status = baseStatus();
  status.config.models.push({
    id: "claude-sonnet-5.5",
    name: "Claude Sonnet 5.5",
    kind: "native",
    enabled: true,
    strategy: "",
    tier: "auto",
    note: "",
    card_model: "",
    routes: [
      { harness: "agy", model: "claude-sonnet-5-5-high", enabled: true },
      { harness: "agy", model: "claude-sonnet-5-5-low", enabled: true },
      { harness: "agy", model: "claude-sonnet-5-5-medium", enabled: true },
    ],
  });
  const f = await panelFixture(status);
  await f.loadFirst();
  let tree = f.panel.render(theme);
  const pill = findNode(tree, "gr-efforts-claude-sonnet-5.5");
  assert.ok(pill);
  assert.ok(hasText(pill, "efforts: low · medium · high"));
  await click(f, "gr-expand-claude-sonnet-5.5");
  tree = f.panel.render(theme);
  const expanded = findNode(tree, "gr-routes-claude-sonnet-5.5");
  assert.ok(expanded);
  assert.ok(containsText(expanded, "high · default"));
  assert.ok(containsText(expanded, "medium"));
  assert.ok(containsText(expanded, "low"));
});

test("sorts alphabetically, paginates at 50 per page, and filters large model lists", async () => {
  const status = baseStatus();
  status.config.models = Array.from({ length: 65 }, (_, idx) => {
    const num = 65 - idx;
    return {
      id: `model-${String(num).padStart(2, "0")}`,
      name: `Model ${String(num).padStart(2, "0")}`,
      kind: "api_pool",
      enabled: true,
      strategy: "",
      tier: "auto",
      note: "",
      card_model: "",
      routes: [{ provider: "go", model: `m-${num}`, enabled: true }],
    };
  });
  const f = await panelFixture(status);
  await f.loadFirst();
  let tree = f.panel.render(theme);
  const listNode = findNode(tree, "gr-model-list");
  assert.ok(listNode);
  assert.equal(listNode.items[0].key, "gr-model-model-01", "models are sorted alphabetically");
  assert.equal(listNode.items[49].key, "gr-model-model-50", "page 1 renders up to 50 models");
  assert.ok(findNode(tree, "gr-list-tools"));
  assert.equal(findNode(tree, "gr-model-model-51"), undefined, "page 1 caps rendered rows at 50");
  await click(f, "gr-page-next");
  tree = f.panel.render(theme);
  assert.equal(findNode(tree, "gr-model-model-50"), undefined);
  assert.ok(findNode(tree, "gr-model-model-51"));
  assert.ok(findNode(tree, "gr-model-model-65"));
  setInput(f.panel, f.panel.listSearchInput, "model-65", f.cx);
  tree = f.panel.render(theme);
  assert.ok(findNode(tree, "gr-model-model-65"));
  assert.equal(findNode(tree, "gr-model-model-51"), undefined);
});

test("displays missing-from-catalog warning badge and per-route status in Expand", async () => {
  const status = baseStatus();
  status.model_status["deepseek-v4.1-flash-1214"] = {
    ready: true,
    healthy_routes: 2,
    total_routes: 3,
    missing_routes: 1,
    reason: "",
    route_status: [
      { ready: true, missing: false, reason: "" },
      { ready: false, missing: true, reason: "not in provider catalog" },
      { ready: true, missing: false, reason: "" },
    ],
  };
  const f = await panelFixture(status);
  await f.loadFirst();
  let tree = f.panel.render(theme);
  const miss = findNode(tree, "gr-missing-deepseek-v4.1-flash-1214");
  assert.ok(miss);
  assert.ok(hasText(miss, "1 missing"));
  await click(f, "gr-expand-deepseek-v4.1-flash-1214");
  tree = f.panel.render(theme);
  const expanded = findNode(tree, "gr-routes-deepseek-v4.1-flash-1214");
  assert.ok(containsText(expanded, "missing from catalog"));
  assert.ok(containsText(expanded, "ready"));
});

test("orchestrator launcher renders Global Router chips for orchestrators and host profiles", async () => {
  const f = await mainFixture({ view: "orchestrator-launcher" });
  f.view.profiles = [
    { id: "opencode/orchestrator", harness: "opencode", name: "orchestrator", orchestrator: true, enabled: true },
    { id: "opencode/developer", harness: "opencode", name: "developer", orchestrator: false, enabled: true },
    { id: "agy/orchestrator", harness: "agy", name: "orchestrator", orchestrator: true, enabled: true },
  ];
  f.view.orchGlobalRouter = baseStatus();
  f.view.orchGlobalRouter.config.models[1].enabled = true;
  const launched = [];
  f.view.launchPoolTarget = (target) => launched.push(target);

  const tree = f.view.render(f.cx);
  const ocChip = findNode(tree, "orch-launch-gr-opencode-deepseek-v4.1-flash-1214");
  const profChip = findNode(tree, "orch-launch-prof-gr-opencode/developer-deepseek-v4.1-flash-1214");
  const agyChip = findNode(tree, "orch-launch-gr-agy-native-gemini");
  assert.ok(ocChip, "OpenCode Orchestrator shows Global Router api_pool chip");
  assert.ok(profChip, "Host profile shows Global Router api_pool chip");
  assert.ok(agyChip, "AGY Orchestrator shows Global Router native chip");

  eventFor(tree, "orch-launch-gr-opencode-deepseek-v4.1-flash-1214", "on_click")(null, f.cx);
  eventFor(tree, "orch-launch-prof-gr-opencode/developer-deepseek-v4.1-flash-1214", "on_click")(null, f.cx);
  eventFor(tree, "orch-launch-gr-agy-native-gemini", "on_click")(null, f.cx);

  assert.equal(launched.length, 3);
  assert.ok(launched[0].poolArgs.includes("--orchestrator"));
  assert.ok(launched[0].poolArgs.includes("herdr-pool/deepseek-v4.1-flash-1214"));
  assert.ok(launched[1].poolArgs.includes("--as-orchestrator"));
  assert.ok(launched[1].poolArgs.includes("opencode/developer"));
  assert.ok(launched[1].poolArgs.includes("herdr-pool/deepseek-v4.1-flash-1214"));
  assert.ok(launched[2].poolArgs.includes("--orchestrator"));
  assert.ok(launched[2].poolArgs.includes("native-gemini"));
});
