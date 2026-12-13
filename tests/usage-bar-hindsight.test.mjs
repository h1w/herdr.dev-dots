import assert from "node:assert/strict";
import test from "node:test";

import {
  ModelPriority, prioritySyncRow, modelMatches, reasoningOptions, moveEntry, insertionAt, firstRoute,
} from "../herdr/mods/usage-bar/model-priority.js";

const entries = [
  { id: "one", provider: "opencode-go", model: "go-1", enabled: true },
  { id: "two", provider: "new-api", model: "vendor/two", effort: "high", enabled: false },
  { id: "three", provider: "new-api", model: "vendor/three", enabled: true },
];
const providers = [
  { id: "opencode-go", label: "OpenCode Go", available: true, models: [{ id: "go-1", name: "Go 1" }] },
  { id: "new-api", label: "New API", available: true, models: [
    { id: "vendor/two", name: "Model Two", reasoning_levels: ["low", "high"] },
    { id: "vendor/three", name: "Model Three", reasoning_levels: ["medium"] },
  ] },
];
const modelList = (revision = 4, list = entries) => ({ revision, entries: list, providers });
const reply = (data) => ({ ok: true, json: async () => data });
const routerURL = "http://127.0.0.1:8787";

function fixture() {
  const calls = [];
  const f = {
    revision: 4,
    read: () => modelList(),
    readiness: () => ({ env_configured: false, can_start: true }),
    write: (list) => modelList(f.revision = 5, list),
    request: (path) => reply({ status: "ok", model_priority_revision: f.revision }),
  };
  const state = new ModelPriority({
    async pool(args) {
      calls.push(args);
      if (args[1] === "status") return f.readiness();
      if (args[1] === "models") return f.read();
      if (args[1] === "set-models") return f.write(JSON.parse(args[3].slice("--entries-json=".length)));
      assert.fail(`unexpected CLI call ${args}`);
    },
    async request(url, options) {
      assert.ok(url.startsWith(routerURL));
      const path = url.slice(routerURL.length);
      calls.push([options?.method ?? "GET", path]);
      return f.request(path);
    },
  }, routerURL);
  return { state, f, calls };
}

test("saves the full ordered list at the current revision and confirms it through router status", async () => {
  const { state, calls } = fixture();
  await state.refresh({ envFile: "/preview/.env" });
  assert.equal(state.activation().kind, "active");
  const next = [entries[2], entries[0], entries[1]];
  assert.equal(await state.save(next, { revision: 4 }), true);
  assert.ok(calls.some((args) => args.includes("--env-file=/preview/.env")));
  assert.deepEqual(calls.slice(-2), [
    ["router", "set-models", "--revision=4", "--entries-json=" + JSON.stringify(next)],
    ["GET", "/status"],
  ]);
  assert.deepEqual(state.snapshot.entries, next);
  assert.equal(state.activation().kind, "active");
});

test("disabling every model is still a settings save, even while the router is offline", async () => {
  const { state, f, calls } = fixture();
  await state.refresh();
  f.request = () => { throw new Error("offline"); };
  const disabled = entries.map((entry) => ({ ...entry, enabled: false }));
  assert.equal(await state.save(disabled), true);
  assert.deepEqual(state.snapshot.entries, disabled);
  assert.equal(state.activation().kind, "offline");
  assert.ok(calls.every((args) => !args.includes("stop") && !args.includes("restart")));
});

test("saves router policy while direct Hindsight bypasses it without claiming activation", async () => {
  const { state, f, calls } = fixture();
  f.readiness = () => ({ env_configured: true, env_detail: "Direct test", can_start: true });
  await state.refresh();
  assert.equal(state.canWrite, true);
  assert.equal(await state.save(entries.slice(1)), true);
  assert.equal(state.activation().kind, "bypass");
  assert.deepEqual(state.snapshot.entries, entries.slice(1));
  assert.ok(!calls.some((args) => args.includes("POST")));
});

test("readiness failure leaves the list editable without claiming activation", async () => {
  const { state, f } = fixture();
  f.readiness = () => { throw new Error("readiness unavailable"); };
  await state.refresh();
  assert.equal(state.canWrite, true);
  assert.equal(await state.save(entries.slice(1)), true);
  assert.equal(state.activation().kind, "unconfirmed");
  assert.match(state.readinessError, /readiness unavailable/);
});

test("write rejection keeps server entries and then adopts the authoritative conflict revision", async () => {
  const { state, f, calls } = fixture();
  await state.refresh();
  f.write = () => { throw new Error("revision conflict"); };
  f.read = () => modelList(6, entries.slice(1));
  assert.equal(await state.save(entries.slice(0, 1)), false);
  assert.match(state.saveError, /revision conflict/);
  assert.deepEqual(state.snapshot.entries, entries.slice(1));
  assert.equal(state.snapshot.revision, 6);
  assert.equal(await state.save(entries.slice(0, 1), { revision: 4 }), false);
  assert.equal(calls.filter((args) => args.includes("set-models")).length, 1);
});

test("a failing catalog or write does not replace the last authoritative list", async () => {
  const { state, f } = fixture();
  await state.refresh();
  f.write = () => { throw new Error("write denied"); };
  f.read = () => ({ entries: [] });
  assert.equal(await state.save([]), false);
  await state.refresh();
  assert.equal(state.snapshot.revision, 4);
  assert.deepEqual(state.snapshot.entries, entries);
  assert.match(state.saveError, /write denied/);
  assert.ok(state.catalogError);
});

test("an overlapping pre-save refresh cannot overwrite the saved revision or active status", async () => {
  const { state, f } = fixture();
  await state.refresh();
  let resolveRead;
  f.read = () => new Promise((resolve) => { resolveRead = resolve; });
  const slowPoll = state.refresh();
  assert.equal(await state.save(entries.slice(1)), true);
  resolveRead(modelList());
  await slowPoll;
  assert.equal(state.snapshot.revision, 5);
  assert.equal(state.activation().kind, "active");
});

test("a live old router does not claim the saved order is active", async () => {
  const { state, f } = fixture();
  await state.refresh();
  f.request = (path) => path === "/status"
    ? reply({ status: "ok" }) : { ok: false, status: 501 };
  assert.equal(await state.save(entries.slice(1)), true);
  assert.equal(state.snapshot.revision, 5);
  assert.equal(state.activation().kind, "unconfirmed");
  f.request = () => reply({ status: "ok", model_priority_revision: 5 });
  await state.refresh({ includeModels: false });
  assert.equal(state.activation().kind, "active");
});

test("catalog search includes ids and display names beyond the first page", () => {
  const list = Array.from({ length: 278 }, (_, i) => ({ id: `vendor/m-${i}`, name: `Catalog Model ${i}` }));
  assert.equal(modelMatches(list, "vendor/m-277")[0].id, "vendor/m-277");
  assert.equal(modelMatches(list, "catalog 277")[0].id, "vendor/m-277");
  assert.deepEqual(reasoningOptions(providers[1].models[0]), ["", "low", "high"]);
  assert.deepEqual(reasoningOptions(providers[0].models[0]), [""]);
});

test("drag computes an insertion before/after row midpoint and rejects clipped or outside drops", () => {
  const bounds = { x: 10, y: 20, width: 100, height: 120 };
  const viewport = { x: 0, y: 35, width: 120, height: 100 };
  const at = (x, y) => insertionAt({ x, y }, bounds, viewport, 40, 3);
  assert.equal(at(20, 50), 1);
  assert.equal(at(20, 70), 1);
  assert.equal(at(20, 95), 2);
  assert.equal(at(20, 130), 3);
  assert.equal(at(20, 23), null);
  assert.equal(at(115, 85), null);
  assert.equal(at(20, 138), null);
  assert.deepEqual(moveEntry(entries, "one", 3).map((entry) => entry.id), ["two", "three", "one"]);
  assert.deepEqual(moveEntry(entries, "three", 0).map((entry) => entry.id), ["three", "one", "two"]);
  assert.equal(moveEntry(entries, "two", 2), entries);
  assert.equal(moveEntry(entries, "two", null), entries);
});

test("first attempt skips blocked runtime rows and stale runtime only yields configured priority", () => {
  const snapshot = modelList(5, entries.map((entry) => ({ ...entry, enabled: true })));
  const status = (blocked) => ({ model_priority_revision: 5, chat_pool: [
    { id: "one", status: blocked }, { id: "two", status: "degraded" }, { id: "three", status: "ready" },
  ] });
  for (const blocked of ["cooldown", "no_key", "no_accounts", "unknown_provider"]) {
    assert.deepEqual(firstRoute(snapshot, status(blocked)), { id: "two", label: "First attempt" });
  }
  assert.deepEqual(firstRoute(snapshot, { ...status("cooldown"), model_priority_revision: 4 }),
    { id: "one", label: "First priority" });
  assert.deepEqual(firstRoute(snapshot, status("ready"), true), { id: "one", label: "First priority" });
  assert.equal(firstRoute(snapshot, { model_priority_revision: 5, chat_pool: [
    { id: "one", status: "cooldown" }, { id: "two", status: "no_key" }, { id: "three", status: "no_accounts" },
  ] }), null);
});

test("a router policy error is not an active acknowledgment even at the expected revision", async () => {
  const { state, f } = fixture();
  f.request = () => reply({ status: "ok", model_priority_revision: 4, model_priority_error: "bad policy" });
  await state.refresh();
  assert.equal(state.activation().kind, "error");
});


test("a malformed catalog cannot replace a known-good list", async () => {
  const { state, f } = fixture();
  await state.refresh();
  f.read = () => ({ ...modelList(5), providers: [{ id: "bad", models: null }] });
  await state.refresh();
  assert.equal(state.snapshot.revision, 4);
  assert.match(state.catalogError, /Invalid model priority/);
});

test("priority sync uses destination revision and only ordered model settings", () => {
  const source = modelList(9, entries.map(e => ({ ...e, extra: "private" })));
  const target = modelList(5, [...entries].reverse());
  const row = prioritySyncRow(source, target);
  assert.deepEqual(row.args.slice(0, 3), ["router", "set-models", "--revision=5"]);
  assert.ok(!row.args[3].includes("private"));
  assert.match(row.detail, /vendor\/two · high \(off\)/);
  assert.equal(prioritySyncRow(source, modelList(3)), null);
  assert.equal(prioritySyncRow(modelList(2, []), target), null);
});

test("priority sync handles an empty reasoning catalog and missing models before writing", () => {
  const source = modelList(9, [
    { ...entries[0], effort: "max" },
    { ...entries[1], model: "missing" },
  ]);
  const destination = modelList(3, [entries[2], { ...entries[0], id: "local" }]);
  const row = prioritySyncRow(source, destination);
  assert.match(row.warning, /missing/);
  assert.match(row.warning, /max/);
  const applied = JSON.parse(row.args[3].slice("--entries-json=".length));
  assert.deepEqual(applied.map(e => e.id), ["local", "three"]);
  assert.equal(applied[0].effort, "");
  assert.equal(prioritySyncRow(source, modelList(4, applied)).args, undefined);
});
