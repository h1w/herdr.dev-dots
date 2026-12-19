import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const root = new URL("../herdr/mods/pool-browser/", import.meta.url);
const source = await readFile(new URL("main.js", root), "utf8");

async function fixture(reply, { focus = "t9", terminals = [{ address: "t9", state: "live", created_ms: 123 }], spaces = [{ id: "space-a", active: true }] } = {}) {
  const calls = [], closed = [], notices = [], tasks = [];
  let liveTerminals = terminals;
  const api = {
    closeOverlay: id => closed.push(id),
    exec: async (...args) => { calls.push(args); return typeof reply === "function" ? reply() : reply; },
    focused: () => ({ terminal: focus }),
    home: () => "/home/test",
    props: () => ({ overlay: "overlay-7" }),
    spaces: () => spaces,
    terminals: () => liveTerminals,
    theme: () => ({}),
  };
  const ctx = vm.createContext({});
  const mod = new vm.SourceTextModule(source, { context: ctx });
  await mod.link(name => {
    if (name === "herdr") return new vm.SyntheticModule(Object.keys(api), function () {
      for (const [key, fn] of Object.entries(api)) this.setExport(key, fn);
    }, { context: ctx });
    if (name === "gpui-kit") return new vm.SyntheticModule(["View", "div"], function () {
      this.setExport("View", class {}); this.setExport("div", () => ({}));
    }, { context: ctx });
    if (name === "gpui-base") return new vm.SyntheticModule(["h_flex", "v_flex"], function () {
      this.setExport("h_flex", () => ({})); this.setExport("v_flex", () => ({}));
    }, { context: ctx });
    throw new Error(`unexpected import: ${name}`);
  });
  await mod.evaluate();
  const view = new mod.namespace.default();
  view.init();
  return { view, calls, closed, notices, setTerminals: items => { liveTerminals = items; }, cx: {
    notify: () => notices.push(true), spawn: task => tasks.push(task({ notify: () => notices.push(true) })),
  }, settle: async () => { await Promise.all(tasks); } };
}

test("manifest declares the compact Browser window", async () => {
  assert.deepEqual(JSON.parse(await readFile(new URL("mod.json", root), "utf8")), {
    place: "none", title: "Browser", overlay: { kind: "window", width: 404, height: 234 },
  });
});

test("applies a one-click page size to the captured local browser terminal", async () => {
  const f = await fixture({ code: 0, stdout: '{"state":"opened"}' });
  f.view.apply("iphone", f.cx);
  await f.settle();
  assert.equal(JSON.stringify(f.calls), JSON.stringify([["/home/test/.local/bin/herdr-pool", ["browser", "--from-view", JSON.stringify({
    id: "t9", created_ms: 123, space_id: "space-a", viewport: "iphone",
  })], { timeout: 15000 }]]));
  assert.equal(JSON.stringify(f.closed), JSON.stringify(["overlay-7"]));
});

test("malformed response and nonzero exit show a generic error", async () => {
  for (const reply of [{ code: 0, stdout: "not-json" }, { code: 1, stdout: '{"state":"opened"}' }]) {
    const f = await fixture(reply);
    f.view.apply("desktop", f.cx);
    await f.settle();
    assert.equal(f.view.error, true);
    assert.deepEqual(f.closed, []);
  }
});

test("stale, invalid, and remote terminals are not sent to the backend", async () => {
  const stale = await fixture({ code: 0, stdout: '{"state":"opened"}' });
  stale.setTerminals([{ address: "t9", state: "live", created_ms: 124 }]);
  stale.view.apply("desktop", stale.cx);
  await stale.settle();
  assert.equal(stale.calls.length, 0);
  assert.equal(stale.view.error, true);

  for (const terminals of [
    [{ address: "t9", state: "live", created_ms: 0 }],
    [{ address: "t9", state: "live", created_ms: 123, machine: "remote" }],
  ]) {
    const f = await fixture({ code: 0, stdout: '{"state":"opened"}' }, { terminals });
    f.view.apply("desktop", f.cx);
    await f.settle();
    assert.equal(f.view.target, null);
    assert.equal(f.calls.length, 0);
    assert.equal(f.view.error, true);
  }
});

test("missing target and denied response show only a generic error", async () => {
  const missing = await fixture({ code: 0, stdout: '{"state":"opened"}' }, { focus: null });
  missing.view.apply("desktop", missing.cx);
  await missing.settle();
  assert.equal(missing.view.error, true);
  assert.equal(missing.calls.length, 0);

  const f = await fixture({ code: 0, stdout: '{"state":"denied","message":"secret detail"}' });
  f.view.apply("desktop", f.cx);
  await f.settle();
  assert.equal(f.view.error, true);
  assert.deepEqual(f.closed, []);
  assert.equal(JSON.stringify(f.view).includes("secret detail"), false);
});
