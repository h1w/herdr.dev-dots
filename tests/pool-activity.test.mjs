import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const source = await readFile(new URL("../herdr/mods/pool-side/activity.js", import.meta.url), "utf8");
const context = vm.createContext({ console });
const calls = [];
let response = { state: "ended", revision: 1, now_ms: 10000 };
let execImpl = async () => ({ code: 0, stdout: JSON.stringify(response) });
let liveTerminals = [{ address: "vps/work519", created_ms: 1234, state: "live" }];
let visible = true;
const api = {
  closeOverlay: id => calls.push({ close: id }),
  exec: async (command, args, options) => { calls.push({ command, args, options }); return execImpl(command, args, options); },
  home: () => "/home/test",
  props: () => ({}),
  terminals: () => liveTerminals,
  theme: () => ({ background: "#fff", foreground: "#111", muted: "#555", dim: "#777", border: "#ddd", hover: "#eee", selected: "#eee", accent: "#06c", done: "#080", blocked: "#b00", input: "#ddd" }),
  window: () => ({ visible }),
};
const element = () => {
  const node = { items: [], events: {}, styles: new Set() };
  return new Proxy(node, { get(target, name, el) {
    if (name in target) return target[name];
    if (name === "id") return value => { target.key = value; return el; };
    if (name === "child") return child => { target.items.push(child); return el; };
    if (name === "children") return children => { target.items.push(...children); return el; };
    if (name === "when") return (condition, fn) => condition ? fn(el) : el;
    if (name === "tooltip") return value => { target.tooltipText = value; return el; };
    if (String(name).startsWith("on_")) return (...args) => { target.events[name] = args.at(-1); return el; };
    return () => el;
  } });
};
const shim = (exports) => new vm.SyntheticModule(Object.keys(exports), function () {
  for (const [key, value] of Object.entries(exports)) this.setExport(key, value);
}, { context });
const mod = new vm.SourceTextModule(source, { context });
await mod.link((name) => name === "gpui-kit" ? shim({ View: class {}, div: element, svg: () => element() }) :
  name === "gpui-base" ? shim({ h_flex: element, v_flex: element }) : shim(api));
await mod.evaluate();
const { activityArgs, activityStatus, countdown, eventText, default: PoolActivity } = mod.namespace;

test("activity reads are tied to the exact sidebar launch and optional revision", () => {
  assert.deepEqual(JSON.parse(JSON.stringify(activityArgs({
    activity: { run_id: "run-7", started_at: "2026-12-17T10:00:00Z" },
    id: "work519", created_ms: 1234,
  }, 8))), ["sessions", "--activity", JSON.stringify({
    run_id: "run-7", started_at: "2026-12-17T10:00:00Z", id: "work519", created_ms: 1234, client_status: true, after: 8,
  })]);
  assert.deepEqual(JSON.parse(JSON.stringify(activityArgs({
    activity: { run_id: "run-7", started_at: "2026-12-17T10:00:00Z" }, id: "work519", created_ms: 1234,
  }))), ["sessions", "--activity", JSON.stringify({
    run_id: "run-7", started_at: "2026-12-17T10:00:00Z", id: "work519", created_ms: 1234, client_status: true,
  })]);
});

test("signals distinguish streaming, blocked, and an error with an account cooldown", () => {
  const account = new Map([["key-1", { id: "key-1", label: "Google key 1", until_ms: 91_000 }]]);
  assert.equal(activityStatus("live", [{ kind: "streaming", account: "key-1" }], [], account, 0).compact, "Streaming · Google key 1");
  assert.equal(activityStatus("live", [{ kind: "blocked", reason: "All keys cooling down" }], [], account, 0).compact, "Blocked");
  const failed = activityStatus("live", [], [{ kind: "error", status: 503, account: "key-1", reason: "Google 503" }], account, 0);
  assert.match(failed.compact, /Failed · HTTP 503 · Google key 1 · 1m 31s/);
  assert.match(failed.detail, /Google 503 · Google key 1 cooling down 1m 31s/);
  assert.match(activityStatus("live", [], [], account, 0, { status: 503, until_ms: 38_000 }).compact,
    /^Model paused · 503 · all accounts · 38s · until \d\d:\d\d:38$/);
  assert.match(activityStatus("legacy", [], [], account, 0, { status: 429, until_ms: 37_100 }).compact,
    /^Shared rate limit · 429 · 38s · until \d\d:\d\d:38$/);
  assert.equal(countdown(1_049 * 60_000 + 47_000), "17h 29m");
  assert.match(eventText({ request: 8, attempt: 2, kind: "error", status: 503 }), /Request 8 · Failed · Retry 1 \(attempt 2\) · HTTP 503/);
  assert.match(eventText({ request: 8, attempt: 1, kind: "attempt" }), /Request 8 · Attempt 1/);
});

test("a slow new request stays waiting and shows the most recent unrecovered upstream failure", () => {
  const now = 200_000;
  const accounts = new Map([
    ["gai-15", { id: "gai-15", label: "GAI 15" }],
    ["gai-16", { id: "gai-16", label: "GAI 16" }],
  ]);
  const events = [
    { request: 53, attempt: 1, kind: "error", at_ms: now - 110_000, status: 429, account: "gai-15" },
    { request: 54, attempt: 1, kind: "error", at_ms: now - 100_000, status: 503, account: "gai-16" },
    { request: 55, attempt: 1, kind: "attempt", at_ms: now - 92_000, account: "gai-15" },
  ];
  const status = activityStatus("live", [
    { request: 55, attempt: 1, kind: "attempt", at_ms: now - 92_000, account: "gai-15" },
  ], events, accounts, now);
  assert.equal(status.tone, "warn", "a pending key is neither a success nor a confirmed outage");
  assert.match(status.compact, /Slow · #55 waiting 1m 32s/);
  assert.match(status.compact, /#54 HTTP 503 GAI 16/);
  assert.doesNotMatch(status.compact, /Pool retry|succeeded|ready/i, "a new OpenCode request is not a Pool retry");

  const retry = activityStatus("live", [
    { request: 54, attempt: 2, kind: "attempt", at_ms: now - 92_000, account: "gai-15" },
  ], events, accounts, now);
  assert.match(retry.compact, /Pool retry 1 · #54 waiting 1m 32s/);
  assert.doesNotMatch(retry.compact, /Pool retry 2|OpenCode #54/);

  const recovered = activityStatus("live", [
    { request: 56, attempt: 1, kind: "attempt", at_ms: now - 1000, account: "gai-15" },
  ], [
    { request: 54, attempt: 1, kind: "error", at_ms: now - 10_000, status: 503, account: "gai-16" },
    { request: 55, attempt: 1, kind: "success", at_ms: now - 2000, account: "gai-15" },
    { request: 56, attempt: 1, kind: "attempt", at_ms: now - 1000, account: "gai-15" },
  ], accounts, now);
  assert.doesNotMatch(recovered.compact, /#54 HTTP 503/, "a later request success recovers the prior failure for the summary");
});

test("latest terminal state follows oldest-to-newest snapshots including success and blocked", () => {
  const accounts = new Map();
  const afterSuccess = activityStatus("live", [], [
    { request: 1, kind: "error", status: 503, at_ms: 100 },
    { request: 2, kind: "success", at_ms: 200 },
  ], accounts, 300);
  assert.equal(afterSuccess.compact, "No eligible keys");
  assert.equal(afterSuccess.tone, "bad");

  const afterBlocked = activityStatus("live", [], [
    { request: 1, kind: "error", status: 503, at_ms: 100 },
    { request: 2, kind: "success", at_ms: 200 },
    { request: 3, kind: "blocked", status: 429, at_ms: 300, reason: "Cooling down" },
  ], accounts, 400);
  assert.match(afterBlocked.compact, /^Last request blocked/);

  const afterCanceled = activityStatus("live", [{ request: 4, attempt: 1, kind: "attempt", at_ms: 350 }], [
    { request: 1, kind: "error", status: 503, at_ms: 100 },
    { request: 2, kind: "canceled", at_ms: 200 },
    { request: 4, kind: "attempt", at_ms: 350 },
  ], accounts, 400);
  assert.doesNotMatch(afterCanceled.compact, /#1 HTTP 503/);
});

test("overlapping calls and a successful final slot cannot hide an exhausted pool or an active retry", () => {
  const now = 5000;
  const accounts = new Map([
    ["a", { label: "A", until_ms: 60_000 }],
    ["b", { label: "B", until_ms: 80_000 }],
  ]);
  const events = [
    { request: 1, attempt: 1, kind: "error", status: 503, account: "a" },
    { request: 1, attempt: 2, kind: "attempt", at_ms: now - 100, account: "b" },
    { request: 2, attempt: 1, kind: "success", account: "b" },
  ];
  assert.match(activityStatus("live", [events[1]], events, accounts, now).compact, /Pool retry 1 .*#1 HTTP 503 A/);
  const exhausted = activityStatus("live", [], events, accounts, now);
  assert.equal(exhausted.tone, "bad");
  assert.match(exhausted.compact, /^No keys ready · until/);
  assert.match(activityStatus("live", [], events, accounts, 62_000).compact, /^Idle · last success/);
  const paused = new Map([["a", { label: "A", reason: "No longer eligible" }]]);
  assert.equal(activityStatus("live", [], events, paused, now).compact, "No eligible keys");
});

test("local deadlines and transport failures are distinct from HTTP responses", () => {
  const deadline = { request: 5, attempt: 1, kind: "blocked", source: "deadline", status: 504, reason: "Initial response deadline reached" };
  const old = { ...deadline, source: undefined };
  for (const e of [old, deadline]) {
    const status = activityStatus("live", [], [e], new Map([["a", { until_ms: 20 }]]), 10);
    assert.match(status.compact, /#5 stopped · response time limit reached/);
    assert.doesNotMatch(status.compact, /No keys|HTTP 504/);
    assert.doesNotMatch(eventText(e), /HTTP 504/);
  }
  const error = { request: 2, attempt: 1, kind: "error", status: 502 };
  assert.match(eventText(error), /HTTP 502/);
  assert.match(eventText({ ...error, source: "network" }), /Network 502/);
  assert.match(eventText({ ...error, source: "stream", status: 503 }), /Stream 503/);
});

test("monitor binds polling to its captured machine and closes its overlay", async () => {
  calls.length = 0;
  response = { state: "ended", revision: 4, now_ms: 9000 };
  const monitor = new PoolActivity();
  const tasks = [];
  const cx = {
    spawn: task => tasks.push(task(cx)),
    sleep: async () => {},
    notify() {},
    timer: { every() {} },
  };
  monitor.init({ overlay: "overlay-7", session: {
    run_id: "run-7", started_at: "2026-12-17T10:00:00Z", id: "work519", created_ms: 1234,
    machine: "vps", provider: "Google AI Studio", pinned: false,
  }, agentName: "Helper", model: "fixed-model" }, cx);
  await tasks[0];
  assert.equal(calls[0].command, "sh");
  assert.equal(calls[0].options.on, "vps");
  assert.equal(calls[0].options.timeout, 8000);
  assert.deepEqual(JSON.parse(calls[0].args.at(-1)), {
    run_id: "run-7", started_at: "2026-12-17T10:00:00Z", id: "work519", created_ms: 1234, client_status: true,
  });
  assert.equal(monitor.state, "ended");
  monitor.close();
  assert.deepEqual(calls.at(-1), { close: "overlay-7" });
});

test("idle activity accepts membership changes without a new request revision", async (t) => {
  const monitor = new PoolActivity();
  monitor.session = { run_id: "run-7", started_at: "start", id: "work519", created_ms: 1234, machine: "vps" };
  const original = execImpl;
  t.after(() => { execImpl = original; });
  const sizes = [2, 3, 0, 1];
  const observed = [];
  execImpl = async () => {
    const n = sizes.shift();
    const reply = n === undefined ? { state: "ended" } : {
      state: "live", live_membership: true, revision: 0, active: [], events: [],
      accounts: Array.from({ length: n }, (_, i) => ({ id: "key-" + i })),
    };
    return { code: 0, stdout: JSON.stringify(reply) };
  };
  const cx = {
    spawn: callback => callback(cx),
    notify() {
      if (monitor.state === "live") observed.push(monitor.snapshot.accounts.length);
    },
  };
  monitor.start(cx);
  await monitor.reader;
  assert.deepEqual(observed, [2, 3, 0, 1]);
});

test("the OpenCode retry notice and the gateway deadline are independent of Pool retry counts", () => {
  const monitor = new PoolActivity();
  monitor.state = "live";
  monitor.session = { id: "helper" };
  const now = monitor.receivedAt = Date.now();
  const text = node => typeof node === "string" ? node : (node?.items ?? []).map(text).join(" ");
  monitor.snapshot = {
    now_ms: now, live_membership: true, requests: 55, attempts: 53, retries: 0, errors: 26, blocked: 2,
    accounts: [{ id: "key" }], active: [], events: [{ kind: "blocked", status: 503, request: 54 }],
    client_retry: { attempt: 5, until_ms: now + 13000 },
  };
  assert.match(text(monitor.render()), /Pool retries 0 .*OpenCode · attempt 5 · retry in 13s Older gateway/);
  monitor.snapshot.now_ms += 14000;
  assert.match(text(monitor.render()), /OpenCode · attempt 5 · retry due/);
  monitor.snapshot.client_retry = null;
  monitor.snapshot.initial_timeout_ms = 60000;
  monitor.snapshot.connect_timeout_ms = 15000;
  monitor.snapshot.active = [{ kind: "attempt", request: 55, attempt: 3, at_ms: now + 12_000, deadline_ms: now + 33000, account: "key" }];
  const fresh = text(monitor.render());
  assert.match(fresh, /Connect ≤ 15s · Initial timeout · 1m 00s total #55 · 19s left/);
  assert.doesNotMatch(fresh, /retry due|Older gateway/);
  Object.assign(monitor.snapshot, { initial_timeout_ms: 240000, attempt_timeout_ms: 120000, jev_paused_until_ms: now + 74000 });
  const separate = text(monitor.render());
  assert.match(separate, /Connect ≤ 15s · 2m 00s per key · Initial timeout · 4m 00s total #55 · 19s left/);
  assert.match(separate, /JEV skips this model for new workers · 1m 00s · until/);
  monitor.snapshot.jev_paused_until_ms = now;
  assert.doesNotMatch(text(monitor.render()), /JEV skips/);
  monitor.snapshot.active[0].kind = "streaming";
  assert.doesNotMatch(text(monitor.render()), /19s left|deadline reached/);
  monitor.state = "ended";
  assert.doesNotMatch(text(monitor.render()), /Initial timeout|Older gateway/);
});

test("live membership notices distinguish old pooled gateways, exclusions, pinned keys, and empty pools", () => {
  const monitor = new PoolActivity();
  monitor.state = "live";
  monitor.session = { id: "worker", pinned: false };
  monitor.model = "fixed-model";
  monitor.snapshot = {
    now_ms: Date.now(), live_membership: true, space_excluded: 1,
    accounts: [{ id: "eligible" }], active: [], events: [],
    initial_timeout_ms: 60_000, connect_timeout_ms: 15_000,
  };
  const text = node => typeof node === "string" ? node : (node?.items ?? []).map(text).join(" ");
  const findTooltip = (node, pattern) => typeof node?.tooltipText === "string" && node.tooltipText.includes(pattern) ? node
    : node?.items?.map(child => findTooltip(child, pattern)).find(Boolean);
  let tree = monitor.render();
  let rendered = text(tree);
  assert.match(rendered, /1 Pool key excluded by Space/);
  assert.doesNotMatch(rendered, /Fixed key list/);
  const accountHeader = findTooltip(tree, "Space → Allowed Accounts · choose Pool to include a key.");
  assert.ok(accountHeader, "the excluded count explains where to change Space policy");

  monitor.snapshot.live_membership = false;
  tree = monitor.render();
  rendered = text(tree);
  assert.match(rendered, /Fixed key list · relaunch worker to add keys/);
  assert.ok(findTooltip(tree, "fixed Pool key list"));
  assert.match(text(tree.items.find(node => node?.key === "pool-activity-membership-warning")), /Fixed key list · relaunch worker to add keys/);
  assert.match(text(tree.items.find(node => node?.key === "pool-activity-gateway-info")), /Initial timeout · 1m 00s total/);
  assert.match(rendered, /1 Pool key excluded by Space/, "membership warning and Space exclusion can be shown together");

  monitor.error = "Could not refresh activity. Retrying shortly.";
  rendered = text(monitor.render());
  assert.doesNotMatch(rendered, /Pool key excluded by Space/, "stale exclusions are hidden while reconnecting");
  assert.doesNotMatch(rendered, /Fixed key list/, "the fixed-list banner is hidden while reconnecting");
  monitor.error = null;

  monitor.session.pinned = true;
  rendered = text(monitor.render());
  assert.doesNotMatch(rendered, /Fixed key list|Pool key excluded by Space/);

  monitor.session.pinned = false;
  monitor.state = "legacy";
  monitor.snapshot.space_excluded = 2;
  rendered = text(monitor.render());
  assert.doesNotMatch(rendered, /Fixed key list|Pool keys excluded by Space/);

  monitor.state = "live";
  monitor.snapshot.live_membership = true;
  monitor.snapshot.space_excluded = 0;
  monitor.snapshot.accounts = [];
  rendered = text(monitor.render());
  assert.match(rendered, /No eligible accounts\./);
  assert.doesNotMatch(rendered, /Pool key excluded by Space/);
});

test("removed active IDs remain active without consuming current idle eligibility", () => {
  const monitor = new PoolActivity();
  monitor.state = "live";
  monitor.session = { id: "worker", pinned: false };
  monitor.model = "fixed-model";
  monitor.snapshot = {
    live_membership: true, accounts: [{ id: "current-a" }, { id: "current-b" }],
    active: [{ request: 7, attempt: 1, kind: "attempt", account: "removed-key", at_ms: Date.now() }],
    events: [],
  };
  const text = node => typeof node === "string" ? node : (node?.items ?? []).map(text).join(" ");
  const rendered = text(monitor.render());
  assert.match(rendered, /2 eligible · 1 active outside pool/);
  assert.match(rendered, /ACTIVE · OUTSIDE POOL/);
  assert.match(rendered, /#7 waiting/);
  assert.match(rendered, /removed-key/);

  monitor.session.pinned = true;
  const pinned = text(monitor.render());
  assert.match(pinned, /ACTIVE NOW/);
  assert.doesNotMatch(pinned, /active outside pool|ACTIVE · OUTSIDE POOL/);
  assert.match(pinned, /1 active/);
});

test("closing during a pending poll ignores its late active response and retry never overlaps", async () => {
  calls.length = 0;
  let release;
  execImpl = () => new Promise(resolve => { release = resolve; });
  const monitor = new PoolActivity();
  const tasks = [];
  const cx = { spawn: task => tasks.push(task(cx)), sleep: async () => {}, notify() {}, timer: { every() {} } };
  monitor.init({ overlay: "late-overlay", session: {
    run_id: "run-7", started_at: "2026-12-17T10:00:00Z", id: "work519", created_ms: 1234, machine: "vps",
  } }, cx);
  monitor.retry(cx);
  assert.equal(calls.length, 1);
  monitor.close();
  release({ code: 0, stdout: JSON.stringify({ state: "live", active: [{ kind: "streaming", account: "key-1" }] }) });
  await tasks[0];
  assert.equal(monitor.state, null);
  assert.equal(monitor.snapshot, null);
  assert.deepEqual(calls.at(-1), { close: "late-overlay" });
  execImpl = async () => ({ code: 0, stdout: JSON.stringify(response) });
});

test("overlay disposal cancels the activity reader and countdown exactly once", async () => {
  const canceled = [];
  const monitor = new PoolActivity();
  monitor.init({ session: { id: "work519", created_ms: 1234, machine: "vps" } }, {
    spawn: () => ({ cancel: () => canceled.push("reader") }),
    timer: { every: () => ({ cancel: () => canceled.push("timer") }) },
  });
  monitor.dispose();
  monitor.dispose();
  assert.deepEqual(canceled.sort(), ["reader", "timer"]);
  assert.equal(monitor.closed, true);
});

test("failed polls back off, clear stale account activity, and recover without overlap", async () => {
  calls.length = 0;
  let polls = 0;
  let backoff = 0;
  execImpl = async () => {
    polls++;
    if (polls === 1) return { code: 1, stdout: "" };
    const reply = polls === 2 ? { state: "unavailable" } : polls === 3
      ? { state: "live", live_membership: true, revision: 41, active: [], accounts: [], events: [] }
      : { state: "ended" };
    return { code: 0, stdout: JSON.stringify(reply) };
  };
  const monitor = new PoolActivity();
  monitor.session = { run_id: "run-7", started_at: "start", id: "work519", created_ms: 1234, machine: "vps" };
  monitor.state = "live";
  monitor.snapshot = { active: [{ kind: "streaming", account: "key-1" }], accounts: [{ id: "key-1" }] };
  const task = [];
  const cx = { spawn: callback => task.push(callback(cx)), sleep: async (ms) => {
    backoff += ms;
    assert.equal(monitor.snapshot.active.length, 0);
    assert.equal(monitor.snapshot.accounts.length, 0);
  }, notify() {} };
  monitor.start(cx);
  await task[0];
  assert.equal(polls, 4);
  assert.equal(backoff, 1200 + 2400);
  assert.equal(monitor.state, "ended");
  assert.deepEqual(calls.map(call => call.options?.timeout), [8000, 8000, 8000, 8000]);
  assert.deepEqual(calls.map(call => JSON.parse(call.args.at(-1)).after), [undefined, undefined, undefined, 41]);
  execImpl = async () => ({ code: 0, stdout: JSON.stringify(response) });
});

test("hidden monitors wait before polling and terminal identity changes discard late activity", async () => {
  calls.length = 0;
  visible = false;
  response = { state: "ended" };
  const monitor = new PoolActivity();
  const tasks = [];
  const cx = {
    spawn: task => tasks.push(task(cx)),
    sleep: async () => { assert.equal(calls.length, 0); visible = true; },
    notify() {}, timer: { every() {} },
  };
  monitor.init({ session: { run_id: "run", started_at: "start", id: "work519", created_ms: 1234, machine: "vps" } }, cx);
  await tasks[0];
  assert.equal(calls.length, 1);
  monitor.close();

  calls.length = 0;
  let release;
  execImpl = () => new Promise(resolve => { release = resolve; });
  const changed = new PoolActivity();
  const pending = [];
  const cx2 = { spawn: task => pending.push(task(cx2)), sleep: async () => {}, notify() {}, timer: { every() {} } };
  changed.init({ session: { run_id: "run", started_at: "start", id: "work519", created_ms: 1234, machine: "vps" } }, cx2);
  liveTerminals = [{ address: "vps/work519", created_ms: 9999, state: "live" }];
  release({ code: 0, stdout: JSON.stringify({ state: "live", active: [{ kind: "streaming", account: "key-1" }] }) });
  await pending[0];
  assert.equal(changed.state, "ended");
  assert.equal(changed.snapshot, null);
  changed.close();
  liveTerminals = [{ address: "vps/work519", created_ms: 1234, state: "live" }];
  visible = true;
  execImpl = async () => ({ code: 0, stdout: JSON.stringify(response) });
});

test("attempt history retains key changes and expands to every event", () => {
  const monitor = new PoolActivity();
  monitor.session = { id: "worker", provider: "Google AI Studio" };
  monitor.state = "live";
  monitor.snapshot = {
    live_membership: true,
    accounts: [{ id: "a", label: "Google AI Studio 12" }, { id: "b", label: "Google AI Studio 14" }],
    events: [
      { request: 1, attempt: 1, kind: "attempt", account: "a" },
      { request: 1, attempt: 1, kind: "error", status: 429, account: "a" },
      { request: 1, attempt: 2, kind: "attempt", account: "b" },
      { request: 1, attempt: 2, kind: "streaming", account: "b" },
      { request: 2, attempt: 0, kind: "blocked", status: 503, reason: "provider temporarily unavailable (503)", until_ms: 55000 },
      { request: 1, attempt: 2, kind: "success", account: "b" },
    ],
  };
  const find = (node, id) => node?.key === id ? node : node?.items?.map(child => find(child, id)).find(Boolean);
  const text = node => typeof node === "string" ? node : (node?.items ?? []).map(text).join(" ");
  const tree = monitor.render();
  const rows = find(tree, "pool-activity-attempts").items;
  assert.equal(rows.length, 3);
  assert.match(text(rows[0]), /#1 · retry 1 Succeeded GAI 14\s+From GAI 12/);
  assert.match(rows[0].tooltipText, /Google AI Studio 14 · From Google AI Studio 12/);
  assert.match(text(rows[1]), /#2 Blocked locally .*503 · until \d\d:\d\d:55/);
  assert.match(rows[1].tooltipText, /provider temporarily unavailable \(503\)/);
  assert.doesNotMatch(text(rows[1]), /HTTP 503/);
  assert.match(text(rows[2]), /#1 Failed · HTTP 429 GAI 12/);
  find(tree, "pool-activity-mode-1").events.on_click(null, { notify() {} });
  const allEvents = find(monitor.render(), "pool-activity-events").items;
  assert.equal(allEvents.length, 6);
  assert.match(text(allEvents[3]), /Started GAI 14\s+From GAI 12/);
});

test("All events keeps the historical attempt and live stream distinct while pending stays prominent", () => {
  const now = Date.now();
  const streamStart = now - 8000;
  const monitor = new PoolActivity();
  monitor.session = { id: "worker", provider: "Google AI Studio" };
  monitor.agentName = "Worker";
  monitor.model = "fixed-model";
  monitor.state = "live";
  monitor.receivedAt = now;
  monitor.snapshot = {
    now_ms: now, live_membership: true,
    accounts: [
      { id: "stream", label: "Google AI Studio project with a deliberately long account label" },
      { id: "pending", label: "Google AI Studio second project with another long account label" },
    ],
    active: [
      { request: 7, attempt: 1, kind: "streaming", account: "stream", at_ms: now - 5000 },
      { request: 8, attempt: 1, kind: "attempt", account: "pending", at_ms: now - 20_000 },
    ],
    events: [
      { request: 7, attempt: 1, kind: "attempt", account: "stream", at_ms: streamStart, duration_ms: 842 },
      { request: 7, attempt: 1, kind: "streaming", account: "stream", at_ms: now - 5000, duration_ms: 900 },
      { request: 8, attempt: 1, kind: "attempt", account: "pending", at_ms: now - 20_000 },
    ],
  };
  const find = (node, id) => node?.key === id ? node : node?.items?.map(child => find(child, id)).find(Boolean);
  const text = node => typeof node === "string" ? node : (node?.items ?? []).map(text).join(" ");
  const accounts = new Map(monitor.snapshot.accounts.map(account => [account.id, account]));
  const status = activityStatus("live", monitor.snapshot.active, monitor.snapshot.events, accounts, now);
  assert.match(status.compact, /^Slow · #8 waiting 20s · Streaming #7/);
  assert.doesNotMatch(status.compact, /deliberately long|another long/);

  const tree = monitor.render();
  find(tree, "pool-activity-mode-1").events.on_click(null, { notify() {} });
  const rows = find(monitor.render(), "pool-activity-events").items;
  const streamRow = rows.find(row => text(row).includes("#7 Streaming"));
  const attemptRow = rows.find(row => text(row).includes("#7 Started"));
  assert.ok(streamRow, "the streaming event retains its own live row");
  assert.ok(attemptRow, "the historical attempt retains its original row");
  assert.match(text(streamRow), /#7 Streaming .*5s/);
  assert.match(text(attemptRow), /#7 Started .*842ms/);
  assert.match(text(tree), /Active · Slow pending 20s/);
});

test("activity view shows provider state, usage, attempt sequence and legacy limits", () => {
  const monitor = new PoolActivity();
  monitor.session = { id: "work519", provider: "Google AI Studio" };
  monitor.agentName = "Worker";
  monitor.model = "fixed-model";
  monitor.state = "live";
  monitor.snapshot = {
    now_ms: Date.now(), live_membership: true, requests: 4, attempts: 4, retries: 1, errors: 1, blocked: 1,
    accounts: [{ id: "key-1", label: "Key one", usage: { rpd: 13, rpd_limit: 20, rpm: 1 } }],
    events: [{ at_ms: Date.now(), request: 3, attempt: 2, kind: "error", account: "key-1", status: 503, reason: "Google AI Studio temporarily unavailable (503)", duration_ms: 842 }],
    active: [],
  };
  const tree = monitor.render();
  const text = node => typeof node === "string" ? node : (node?.items ?? []).flatMap(child => [text(child)]).join(" ");
  const allText = text(tree);
  assert.match(allText, /Google AI Studio/);
  assert.match(allText, /OpenCode requests 4/);
  assert.match(allText, /Pool retries 1/);
  assert.match(allText, /13\/20 today/);
  assert.match(allText, /1 eligible/);
  assert.match(allText, /No observed cooldown/);
  assert.match(allText, /Older gateway · relaunch this worker for updated retries/);
  assert.match(allText, /#3 · retry 1 Failed · HTTP 503 Key one 842ms/);
  assert.match(allText, /LAST USED/);
  assert.match(allText, /Blocked 1/);
  assert.match(allText, /Pool activity · Worker/);
  assert.match(allText, /Temporarily unavailable/);
  assert.ok(tree.items);
  const tooltips = [];
  const collectTooltips = node => { if (node?.tooltipText) tooltips.push(node.tooltipText); for (const child of node?.items ?? []) collectTooltips(child); };
  collectTooltips(tree);
  assert.ok(tooltips.some(value => String(value).includes("Google AI Studio temporarily unavailable (503)")), "the timeline keeps its full failure reason in a tooltip");
  assert.ok(tooltips.some(value => String(value).includes("Local requests for this Google project · 1 in the last minute")), "usage explains its local scope");

  const now = Date.now();
  monitor.snapshot = {
    now_ms: now, accounts: [
      { id: "red", label: "Daily", reason: "RPD limit", until_ms: now + 9000000 },
      { id: "slow", label: "Timed out", reason: "Provider timeout (504)", until_ms: now + 15000 },
      { id: "ok", label: "Next key" },
      { id: "active", label: "Current", reason: "HTTP 429", until_ms: now + 25000 },
      { id: "unavailable", label: "Unavailable key", reason: "Credentials unavailable", until_ms: null },
    ],
    active: [{ kind: "attempt", request: 5, attempt: 2, account: "active", at_ms: now }],
    events: [],
  };
  const switching = text(monitor.render());
  assert.match(switching, /Pool retry 1 · #5 waiting .*Current/);
  assert.match(switching, /Current Active .*Next key No observed cooldown .*Timed out 504 cooldown .*Daily RPD limit .*Unavailable key Credentials unavailable/);
  assert.match(switching, /1 active · 1 eligible · 2 cooling · 1 unavailable/);
  monitor.snapshot.accounts.length = 2;
  monitor.snapshot.active = [];
  monitor.snapshot.events.push({ request: 5, attempt: 2, kind: "blocked", status: 504, until_ms: now + 15000 });
  assert.match(text(monitor.render()), /No keys ready · until \d\d:\d\d:\d\d · 504/);
  monitor.snapshot.now_ms += 16000;
  assert.match(text(monitor.render()), /Last request stopped · 504/);

  monitor.snapshot = {
    now_ms: Date.now(), requests: 4, attempts: 4, retries: 0, errors: 0,
    accounts: [{ id: "key-4", label: "GAI 4" }, { id: "key-5", label: "GAI 5" }],
    active: [
      { kind: "streaming", request: 4, attempt: 1, account: "key-4", at_ms: Date.now() - 2300 },
      { kind: "attempt", request: 5, attempt: 1, account: "key-5", at_ms: Date.now() - 1100 },
    ],
    events: [
      { at_ms: 5000, request: 1, attempt: 1, kind: "error", account: "key-4", status: 503 },
      { at_ms: 5000, request: 1, attempt: 1, kind: "error", account: "key-4", status: 503 },
      { at_ms: 5001, request: 2, attempt: 1, kind: "error", account: "key-5", status: 429 },
      { at_ms: 5002, request: 1, attempt: 2, kind: "attempt", account: "key-5" },
    ],
  };
  const inFlight = monitor.render();
  const activeText = text(inFlight);
  assert.match(activeText, /#5 waiting .*Streaming #4/);
  assert.match(activeText, /ACTIVE NOW/);
  assert.match(activeText, /GAI 4, GAI 5/);
  assert.match(activeText, /Active · Streaming · 2s/);
  assert.match(activeText, /Active · Pending · 1s/);
  assert.match(activeText, /#1 · retry 1 Started GAI 5\s+From GAI 4/);
  const ids = [];
  const visit = node => { if (typeof node?.key === "string" && node.key.startsWith("pool-activity-event-")) ids.push(node.key); for (const child of node?.items ?? []) visit(child); };
  monitor.allEvents = true;
  visit(monitor.render());
  assert.equal(ids.length, monitor.snapshot.events.length);
  assert.equal(new Set(ids).size, ids.length, "same-millisecond request events have unique timeline IDs");

  const waitStart = Date.now() - 92_000;
  monitor.receivedAt = Date.now();
  monitor.snapshot = {
    now_ms: Date.now(), initial_timeout_ms: 120_000,
    accounts: [{ id: "gai-15", label: "GAI 15" }, { id: "gai-16", label: "GAI 16" }],
    active: [{ request: 55, attempt: 1, kind: "attempt", account: "gai-15", at_ms: waitStart }],
    events: [
      { request: 54, attempt: 1, kind: "error", account: "gai-16", status: 503, at_ms: waitStart - 8000, duration_ms: 842 },
      { request: 55, attempt: 1, kind: "attempt", account: "gai-15", at_ms: waitStart },
    ],
  };
  const waitingTree = monitor.render();
  const waitingText = text(waitingTree);
  assert.match(waitingText, /Slow · #55 waiting 1m 32s · #54 HTTP 503 GAI 16/);
  assert.match(waitingText, /Initial timeout · 2m/);
  assert.match(waitingText, /#55 Waiting GAI 15 1m 32s/);
  const waitingTooltips = [];
  const collectWaitingTooltips = node => { if (node?.tooltipText) waitingTooltips.push(node.tooltipText); for (const child of node?.items ?? []) collectWaitingTooltips(child); };
  collectWaitingTooltips(waitingTree);
  assert.ok(waitingTooltips.some(value => String(value).includes("does not verify that the key is healthy")));

  const streamStart = Date.now() - 5000;
  monitor.receivedAt = Date.now();
  monitor.snapshot = {
    now_ms: Date.now(), accounts: [{ id: "gai-15", label: "GAI 15" }],
    active: [{ request: 56, attempt: 1, kind: "streaming", account: "gai-15", at_ms: streamStart }],
    events: [{ request: 56, attempt: 1, kind: "streaming", account: "gai-15", at_ms: streamStart }],
  };
  assert.match(text(monitor.render()), /#56 Streaming GAI 15 5s/);

  monitor.state = "legacy";
  monitor.snapshot = { now_ms: Date.now(), requests: 0, attempts: 0, retries: 0, errors: 0,
    shared_pause: { status: 429, until_ms: Date.now() + 38_000 },
    accounts: [{ id: "pool-key", label: "Shared key", usage: { rpd: 13, rpd_limit: 20 } }], events: [] };
  const legacyView = monitor.render();
  assert.match(text(legacyView), /This agent started before live tracking was available/);
  assert.match(text(legacyView), /ACTIVE ACCOUNT Unknown/);
  assert.doesNotMatch(text(legacyView), /Ready/);
  assert.match(text(legacyView), /Shared rate limit · 429/);
  assert.doesNotMatch(text(legacyView), /Requests|Retries/);
});
