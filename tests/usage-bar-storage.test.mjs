import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const panelSource = await readFile(new URL("../herdr/mods/usage-bar/storage-panel.js", import.meta.url), "utf8");

function makeNode(tag, key = "") {
  const node = { tag, key, isChecked: false, isDisabled: false, items: [], handlers: {}, props: {} };
  const proxy = new Proxy(node, {
    get(target, prop) {
      if (prop in target) return target[prop];
      if (prop === "id") return (v) => { target.key = v; return proxy; };
      if (prop === "checked") return (v) => { target.isChecked = v; return proxy; };
      if (prop === "disabled") return (v) => { target.isDisabled = v; return proxy; };
      if (prop === "child") return (c) => { if (c != null) target.items.push(c); return proxy; };
      if (prop === "children") return (list) => { if (Array.isArray(list)) target.items.push(...list.filter((c) => c != null)); return proxy; };
      if (prop === "when") return (cond, fn) => { if (cond) fn(proxy); return proxy; };
      if (String(prop).startsWith("on_")) return (fn) => { target.handlers[prop] = fn; return proxy; };
      return () => proxy;
    },
  });
  return proxy;
}

const gpuiKit = {
  div: () => makeNode("div"),
};
const gpuiBase = {
  Checkbox: { new: (id) => makeNode("checkbox", id) },
  h_flex: () => makeNode("h_flex"),
  v_flex: () => makeNode("v_flex"),
};

async function loadModule() {
  const ctx = vm.createContext({});
  const mod = new vm.SourceTextModule(panelSource, { context: ctx });
  await mod.link((spec) => {
    const exports = spec === "gpui-kit" ? gpuiKit : spec === "gpui-base" ? gpuiBase : null;
    assert.ok(exports, `unexpected import ${spec}`);
    return new vm.SyntheticModule(Object.keys(exports), function () {
      for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
    }, { context: ctx });
  });
  await mod.evaluate();
  return mod.namespace;
}

function findById(node, id) {
  if (!node || typeof node !== "object") return null;
  if (node.key === id) return node;
  for (const child of node.items ?? []) {
    const hit = findById(child, id);
    if (hit) return hit;
  }
  return null;
}

function collectText(node, out = []) {
  if (typeof node === "string") out.push(node);
  else if (node && typeof node === "object") {
    for (const c of node.items ?? []) collectText(c, out);
  }
  return out;
}

const theme = {
  background: "#111", surface: "#181818", raised: "#222", hover: "#2a2a2a", selected: "#243040",
  border: "#333", input: "#444", foreground: "#eee", solid_foreground: "#fff",
  muted: "#999", dim: "#666", accent: "#4aa", solid: "#4aa", blocked: "#d44", done: "#4a4",
};

test("StoragePanel formats bytes, renders breakdown & 14/7/3/1d presets, and executes confirmed cleanup", async () => {
  const { StoragePanel, formatStorageBytes } = await loadModule();
  assert.equal(formatStorageBytes(0), "0 B");
  assert.equal(formatStorageBytes(512 * 1024), "512 KB");
  assert.equal(formatStorageBytes(37 * 1024 * 1024), "37.0 MB");
  assert.equal(formatStorageBytes(67.1 * 1024 ** 3), "67.1 GB");

  const calls = [];
  const sampleSummary = {
    total_bytes: 35 * 1024 ** 3,
    worker_sessions: { count: 400, active_count: 2, bytes: 15 * 1024 ** 3 },
    orchestrator_state: { count: 8, active_count: 1, bytes: 18 * 1024 ** 3, artifacts_bytes: 10 * 1024 ** 3, state_bytes: 8 * 1024 ** 3 },
    profile_state: { count: 3, bytes: 2 * 1024 ** 3 },
    preview_cache: { count: 4, bytes: 40 * 1024 ** 2 },
    buckets: [
      { label: "14d", days: 14, worker_eligible: 100, worker_bytes: 4 * 1024 ** 3, orch_artifacts_files: 5, orch_artifacts_bytes: 2 * 1024 ** 3, orch_artifacts_in_kept_spaces_bytes: 1 * 1024 ** 3, orch_spaces_eligible: 2, orch_spaces_bytes: 3 * 1024 ** 3, profile_state_eligible: 1, profile_state_bytes: 500 * 1024 ** 2, preview_entries: 1, preview_bytes: 10 * 1024 ** 2 },
      { label: "7d", days: 7, worker_eligible: 250, worker_bytes: 10 * 1024 ** 3, orch_artifacts_files: 12, orch_artifacts_bytes: 6 * 1024 ** 3, orch_artifacts_in_kept_spaces_bytes: 3 * 1024 ** 3, orch_spaces_eligible: 4, orch_spaces_bytes: 5 * 1024 ** 3, profile_state_eligible: 2, profile_state_bytes: 1 * 1024 ** 3, preview_entries: 2, preview_bytes: 20 * 1024 ** 2 },
      { label: "3d", days: 3, worker_eligible: 320, worker_bytes: 12 * 1024 ** 3, orch_artifacts_files: 18, orch_artifacts_bytes: 8 * 1024 ** 3, orch_artifacts_in_kept_spaces_bytes: 4 * 1024 ** 3, orch_spaces_eligible: 5, orch_spaces_bytes: 7 * 1024 ** 3, profile_state_eligible: 2, profile_state_bytes: 1 * 1024 ** 3, preview_entries: 3, preview_bytes: 30 * 1024 ** 2 },
      { label: "1d", days: 1, worker_eligible: 380, worker_bytes: 14 * 1024 ** 3, orch_artifacts_files: 22, orch_artifacts_bytes: 9 * 1024 ** 3, orch_artifacts_in_kept_spaces_bytes: 5 * 1024 ** 3, orch_spaces_eligible: 6, orch_spaces_bytes: 9 * 1024 ** 3, profile_state_eligible: 3, profile_state_bytes: 2 * 1024 ** 3, preview_entries: 4, preview_bytes: 40 * 1024 ** 2 },
    ],
    spaces: [
      { key: "/repo/TestSim", label: "TestSim", worker_count: 150, worker_bytes: 6 * 1024 ** 3, orchestrator_bytes: 5 * 1024 ** 3, artifacts_bytes: 3 * 1024 ** 3, total_bytes: 11 * 1024 ** 3, active: true, last_activity: "2027-01-02T12:00:00Z" },
    ],
  };

  const target = {
    async pool(args) {
      calls.push(args);
      if (args[1] === "--summary") return sampleSummary;
      return { applied: true, removed: 250, orch_artifacts_removed: 12, previews_removed: 2, reclaimed_bytes: 16 * 1024 ** 3 };
    },
  };
  let notifies = 0;
  const makeStrictCx = () => {
    let valid = true;
    queueMicrotask(() => { valid = false; });
    const cx = {
      notify() {
        if (!valid) throw new Error("cx is no longer valid");
        notifies++;
      },
      spawn(fn) {
        const taskCx = { notify() { notifies++; }, spawn: (nested) => cx.spawn(nested) };
        return Promise.resolve().then(() => fn(taskCx));
      },
    };
    return cx;
  };
  const panel = new StoragePanel(target);
  await panel.refresh(makeStrictCx());
  assert.equal(calls.length, 1);
  assert.deepEqual([...calls[0]], ["gc", "--summary"]);
  assert.equal(panel.error, "");

  const tree = panel.render(theme);
  assert.ok(collectText(findById(tree, "storage-total-badge")).includes("35.0 GB"));
  for (const d of [14, 7, 3, 1]) {
    assert.ok(findById(tree, `storage-preset-${d}d`), `missing preset ${d}d`);
  }
  assert.ok(collectText(findById(tree, "storage-space-0")).includes("TestSim"));

  // Clicking 7d opens confirmation bar (does not immediately delete).
  findById(tree, "storage-preset-7d").handlers.on_click(null, makeStrictCx());
  assert.equal(calls.length, 1);
  assert.equal(panel.confirmDays, 7);

  const confirmTree = panel.render(theme);
  const applyBtn = findById(confirmTree, "storage-confirm-apply");
  assert.ok(applyBtn);
  await applyBtn.handlers.on_click(null, makeStrictCx());
  assert.equal(panel.error, "");

  // Confirm triggers gc --apply --max-age=7d with selected scopes, then refreshes summary.
  assert.equal(calls.length, 3);
  assert.equal(calls[1][0], "gc");
  assert.ok(calls[1].includes("--max-age=7d"));
  assert.ok(calls[1].includes("--include-workers=true"));
  assert.ok(calls[1].includes("--include-artifacts=true"));
  assert.ok(calls[1].includes("--include-orchestrators=false"));
  assert.ok(calls[1].includes("--include-previews=true"));
  assert.ok(calls[1].includes("--apply"));
  assert.deepEqual([...calls[2]], ["gc", "--summary"]);
  assert.match(panel.notice, /Freed 16\.0 GB/);
  assert.ok(notifies > 0);
});
