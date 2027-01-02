import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const root = new URL("../herdr/mods/pool-side/", import.meta.url);
const read = file => readFile(new URL(file, root), "utf8");
const source = await read("link.js");
const terminal = { address: "t5", state: "live", created_ms: 12345 };
const click = {
  source: { terminal: terminal.address, space: "space-a", machine: null },
  link: { kind: "file", raw: "/mnt/data/report%20v1.json", path: null },
};

async function fixture(reply, openCode = 0, activeSpace = { id: "space-a", active: true, machine: null }) {
  const calls = [], notices = [], overlays = [];
  const api = {
    home: () => "/home/test",
    terminals: () => [terminal],
    spaces: () => [activeSpace],
    notify: notice => notices.push(notice),
    openOverlay: spec => overlays.push(spec),
    exec: async (cmd, args) => {
      calls.push([cmd, ...args]);
      if (cmd === "xdg-open") return { code: openCode };
      return { code: 0, stdout: JSON.stringify(reply) };
    },
  };
  const ctx = vm.createContext({});
  const mod = new vm.SourceTextModule(source, { context: ctx });
  await mod.link(name => {
    assert.equal(name, "herdr");
    return new vm.SyntheticModule(Object.keys(api), function () {
      for (const [key, fn] of Object.entries(api)) this.setExport(key, fn);
    }, { context: ctx });
  });
  await mod.evaluate();
  return { calls, notices, overlays, handle: mod.namespace.handleLink };
}

test("main layout handles sandbox downloads and leaves ordinary paths and web links alone", async () => {
  const { link_handlers } = JSON.parse(await read("mod.json"));
  const layout = JSON.parse(await read("../../layouts/main-usage.json"));
  assert.ok(layout.link_handlers.includes("pool-side"));
  const matches = (kind, raw) => link_handlers.some(rule => rule.kind === kind
    && new RegExp(rule.pattern.replace(/^\(\?i\)/, ""), rule.pattern.startsWith("(?i)") ? "i" : "").test(raw));
  assert.ok(matches("file", click.link.raw));
  assert.ok(matches("url", "sandbox:/mnt/data/catalog.json"));
  assert.ok(matches("url", "sandbox:/project/renders/clip.mp4"));
  assert.ok(matches("url", "https://example.org"));
  assert.ok(matches("url", "http://example.org"));
  assert.ok(!matches("file", "/home/user/mnt/data/catalog.json"));
  assert.ok(!matches("file", "/mnt/data-other/file"));
});

test("active local orchestrator reuses Pool browser for raw HTTP URL", async () => {
  const { handle, calls, notices } = await fixture({ state: "opened" });
  assert.equal(await handle({ source: click.source, link: { kind: "url", raw: "https://example.org/a?b=1" } }), "handled");
  assert.deepEqual(calls, [["/home/test/.local/bin/herdr-pool", "browser", "--from-herdr", JSON.stringify({
    id: "t5", created_ms: 12345, space_id: "space-a", url: "https://example.org/a?b=1",
  })]]);
  assert.equal(notices.length, 0);
});

test("browser route passes for ineligible sources, pass replies, old Pool and errors", async () => {
  const url = { kind: "url", raw: "http://example.org" };
  for (const [source, activeSpace] of [
    [{ ...click.source, machine: "remote" }, { id: "space-a", active: true }],
    [{ ...click.source, space: "space-b" }, { id: "space-a", active: true }],
    [click.source, { id: "space-a", active: true, machine: "remote" }],
    [{ ...click.source, terminal: "worker" }, { id: "space-a", active: true }],
  ]) {
    const f = await fixture({ state: "opened" }, 0, activeSpace);
    assert.equal(await f.handle({ source, link: url }), "pass");
    assert.equal(f.calls.length, 0);
  }
  for (const reply of [{ state: "pass" }, { state: "error" }, undefined]) {
    const f = await fixture(reply);
    assert.equal(await f.handle({ source: click.source, link: url }), reply?.state === "error" ? "handled" : "pass");
    assert.equal(f.notices.some(n => JSON.stringify(n).includes(url.raw)), false);
  }
});

test("resolves the clicked terminal and passes exactly one preview path to the opener", async () => {
  const path = "/home/test/.cache/herdr-pool/previews/abc/отчёт $(1).json";
  const { calls, notices, handle } = await fixture({ state: "ready", path });
  assert.equal(await handle(click), "handled");
  assert.deepEqual(calls, [
    ["/home/test/.local/bin/herdr-pool", "sessions", "--artifact", JSON.stringify({
      id: terminal.address, created_ms: terminal.created_ms, space_id: "space-a", raw: click.link.raw,
    })],
    ["xdg-open", path],
  ]);
  assert.equal(notices.length, 0);
});

test("remote, missing and unrelated terminals never open a local Pool preview", async () => {
  const { calls, notices, handle } = await fixture({ state: "pass" });
  for (const source of [{ machine: "remote", terminal: "t5" }, { terminal: "server/t5" }, { terminal: "t8" }]) {
    assert.equal(await handle({ ...click, source }), "pass");
  }
  assert.equal(calls.length, 0);
  assert.equal(await handle(click), "pass");
  assert.equal(calls.length, 1);
  assert.equal(notices.length, 0);
});

test("a missing or blocked file, invalid response or failed opener shows an error", async () => {
  for (const reply of [{ state: "missing" }, { state: "invalid" }, { state: "ready", path: "relative" }, undefined, { state: "ready", path: "/file" }]) {
    const { handle, calls, notices } = await fixture(reply, 1);
    assert.equal(await handle(click), "handled");
    assert.equal(notices.length, 1);
    assert.equal(notices[0].level, "error");
    assert.equal(calls.length, reply?.path === "/file" ? 2 : 1);
  }
});

test("ambiguous wrapped sandbox link opens a pointer chooser popup", async () => {
  const choices = [
    { name: "TestSim-33-BankShoulder.mp4", raw: "sandbox:/mnt/data/TestSim-33-BankShoulder.mp4" },
    { name: "TestSim-33-SideBySide.mp4", raw: "sandbox:/mnt/data/TestSim-33-SideBySide.mp4" },
  ];
  const { handle, overlays, notices } = await fixture({ state: "choices", choices });
  assert.equal(await handle({ source: click.source, link: { kind: "url", raw: "sandbox:/mnt/data/TestSim-33-" } }), "handled");
  assert.equal(notices.length, 0);
  assert.equal(overlays.length, 1);
  assert.equal(overlays[0].kind, "popup");
  assert.equal(overlays[0].at, "pointer");
  assert.equal(JSON.stringify(overlays[0].props.artifactChooser.choices), JSON.stringify(choices));
});
