import assert from "node:assert/strict";
import test from "node:test";
import { apiKeySyncRows, settingsSyncPlan, transferAPIKey } from "../herdr/mods/usage-bar/machine.js";

const status = (overrides = {}) => ({
  defaults: {
    gpu_access: false,
    account_strategy: "smallest_first",
    network_mode: "isolated",
    min_quota_pct: 10,
    keep_free_model_accounts: false,
    jev_auto_select: false,
    jev_config: { provider: "auto", typesafe_api_key: "super-secret-source-key" },
    model_notes: {},
  },
  accounts: [],
  profiles: [],
  orchestrators: [],
  ...overrides,
});

const find = (plan, fragment) => plan.find((item) => item.label.includes(fragment));

test("plans individual allowlisted global defaults and ignores secret settings", () => {
  const sourceStatus = status({ defaults: {
    gpu_access: true,
    account_strategy: "largest_first",
    network_mode: "host",
    min_quota_pct: 35,
    keep_free_model_accounts: true,
    jev_auto_select: true,
    jev_config: { provider: "typesafe", typesafe_api_key: "different-super-secret" },
    model_notes: {},
  } });
  const plan = settingsSyncPlan(sourceStatus, status({ defaults: {
    ...status().defaults, jev_config: { provider: "auto", model: "jev-1.14", typesafe_api_key: "super-secret-target-key" },
  } }));

  assert.deepEqual((plan.map(({ args }) => args)), [
    ["config", "set", "--gpu-access=true"],
    ["config", "set", "--account-strategy=largest_first"],
    ["config", "set", "--network-mode=host"],
    ["config", "set", "--min-quota-pct=35"],
    ["config", "set", "--keep-free-model-accounts=true"],
    ["config", "set", "--jev-provider=typesafe"],
    ["config", "set", "--jev-model=auto"],
    ["config", "set", "--jev-auto-select=true"],
  ]);
  assert.ok(plan.every((item) => !JSON.stringify(item).includes("super-secret")));
});

test("plans multiline model notes and prompts with their text available for review", () => {
  const sourceStatus = status({
    defaults: { ...status().defaults, jev_config: {}, model_notes: {
      "codex:gpt-6": "Prefer the small model\nfor quick edits.",
      "codex:unsafe": "Read https://example.test/first",
      "codex:path": "See /home/alice/private.txt",
    } },
    profiles: [
      { id: "codex/reviewer", harness: "wrong", name: "wrong", system_prompt: "Review changes\nKeep feedback focused.", enabled: false },
      { id: "codex/analyst", harness: "wrong", name: "wrong", system_prompt: "Use evidence.\nKeep a token budget. Ask when blocked.", enabled: true },
      { id: "codex/unsafe", system_prompt: "Send to https://example.test", enabled: true },
    ],
    orchestrators: [{ harness: "codex", system_prompt: "Lead the work.\nSummarize decisions." }],
  });
  const destinationStatus = status({
    defaults: { ...status().defaults, jev_config: {}, model_notes: {} },
    profiles: [{ id: "codex/reviewer", system_prompt: "Old prompt", enabled: true }],
    orchestrators: [{ harness: "codex", system_prompt: "Old lead prompt" }],
  });
  const plan = settingsSyncPlan(sourceStatus, destinationStatus);

  assert.deepEqual((find(plan, "codex: gpt-6").args.slice(0, 3)), ["config", "model-note", "codex"]);
  assert.match(find(plan, "codex: gpt-6").detail, /Prefer the small model\nfor quick edits\./);
  const updatePrompt = find(plan, "codex/reviewer prompt");
  assert.deepEqual((updatePrompt.args.slice(0, 3)), ["profile", "set", "codex/reviewer"]);
  assert.match(updatePrompt.detail, /Review changes\nKeep feedback focused\./);
  const create = find(plan, "Create codex/analyst");
  assert.deepEqual((create.args.slice(0, 4)), ["profile", "add", "codex", "analyst"]);
  assert.ok(create.args.includes("--system-prompt=Use evidence.\nKeep a token budget. Ask when blocked."));
  assert.match(plan.find((item) => item.group === "Orchestrator prompts").detail, /Lead the work\.\nSummarize decisions\./);
  assert.ok(!plan.some((item) => JSON.stringify(item).includes("unsafe")));
});

test("treats an omitted JEV model as auto", () => {
  const plan = settingsSyncPlan(
    status({ defaults: { ...status().defaults, jev_config: { provider: "auto" } } }),
    status({ defaults: { ...status().defaults, jev_config: { provider: "auto", model: "jev-1.14" } } }),
  );
  assert.deepEqual((find(plan, "JEV model").args), ["config", "set", "--jev-model=auto"]);
});

test("matches accounts by ID, harness, and provider and uses one checkbox per model", () => {
  const sourceStatus = status({ accounts: [
    { id: "codex-1", harness: "codex", label: "New laptop", allow_herdr: true, show_usage: true,
      enabled_models: ["common/model", "new/model"], disabled_efforts: { "common/model": ["low"] } },
    { id: "key-1", harness: "opencode", provider: "openrouter", label: "API key", allow_herdr: true,
      share_models: true, enabled_models: ["openrouter/model-a", "openrouter/model-b"] },
    { id: "key-2", harness: "opencode", provider: "openrouter", label: "Second key", allow_herdr: true,
      share_models: true, enabled_models: ["openrouter/model-a", "openrouter/model-b"] },
  ] });
  const destinationStatus = status({ accounts: [
    { id: "codex-1", harness: "codex", label: "Old laptop", allow_herdr: false, show_usage: false,
      enabled_models: ["common/model", "old/model"], disabled_efforts: {} },
    { id: "key-1", harness: "opencode", provider: "openrouter", label: "Old API", allow_herdr: false,
      share_models: true, enabled_models: ["openrouter/model-a"] },
    { id: "key-2", harness: "opencode", provider: "openrouter", label: "Second old", allow_herdr: false,
      share_models: true, enabled_models: ["openrouter/model-a"] },
    { id: "key-1", harness: "opencode", provider: "other-provider", label: "Wrong provider", allow_herdr: false,
      share_models: false, enabled_models: [] },
  ] });
  const plan = settingsSyncPlan(sourceStatus, destinationStatus);
  const commands = plan.filter((item) => item.args[0] === "set");
  const commonDetails = commands.filter((item) => item.label.includes("codex-1"));

  assert.ok(commonDetails.length >= 5);
  assert.ok(commonDetails.every((item) => item.label.includes("Old laptop → New laptop")));
  assert.ok(commonDetails.every((item) => item.detail.includes("codex-1") || item.label.includes("codex-1")));
  assert.ok(find(plan, "new/model").args.includes("--enable-model=new/model"));
  assert.ok(find(plan, "old/model").args.includes("--disable-model=old/model"));
  assert.match(find(plan, "new/model").detail, /new\/model · off → on/);
  assert.ok(find(plan, "low").args.includes("--disable-effort=common/model:low"));
  const sharedModels = plan.filter((item) => item.args.includes("--enable-model=openrouter/model-b"));
  assert.equal(sharedModels.length, 1);
  assert.match(sharedModels[0].detail, /Provider-wide shared models for openrouter/);
  assert.match(sharedModels[0].label, /key-1.*Old API → API key/);
  assert.ok(!commands.some((item) => item.label.includes("Wrong provider")));
  assert.ok(!commands.some((item) => item.args.includes("--enabled-models=")));
});

test("mode-aware provider accounts skip duplicate boolean worker-access sync rows", () => {
  const plan = settingsSyncPlan(status({ accounts: [
    { id: "or-1", harness: "opencode", provider: "openrouter", allow_herdr: false, supports_pool_modes: true },
  ] }), status({ accounts: [
    { id: "or-1", harness: "opencode", provider: "openrouter", allow_herdr: true, supports_pool_modes: true },
  ] }));
  assert.ok(!plan.some((row) => row.label.includes("worker access")));
});

test("returns only safe args and ignores missing or unmatched destination records", () => {
  const plan = settingsSyncPlan(status({ accounts: [
    { id: "a", harness: "codex", label: "source", allow_herdr: true, enabled_models: ["https://host/model"] },
    { id: "b", harness: "codex", label: "source", allow_herdr: true, enabled_models: ["safe/model"] },
  ] }), status({ accounts: [
    { id: "a", harness: "claude", label: "other", allow_herdr: false, enabled_models: [] },
    { id: "b", harness: "codex", label: "source", allow_herdr: true, enabled_models: [] },
  ] }));
  assert.equal(plan.length, 1);
  assert.ok(plan[0].args.includes("--enable-model=safe/model"));
  for (const item of plan) {
    assert.ok(Array.isArray(item.args));
    assert.notEqual(item.args[0], "herdr-pool");
  }
});

test("apiKeySyncRows includes only missing or empty pure API keys and never OAuth or existing keys", () => {
  const source = {
    items: [
      { kind: "provider", provider: "google-ai-studio", id: "gai-1", label: "Google 1", has_key: true, pending: false },
      { kind: "provider", provider: "google-ai-studio", id: "gai-2", label: "Google 2", has_key: true, pending: false },
      { kind: "provider", provider: "openrouter", id: "or-1", label: "OR Over", override: true, has_key: true, pending: false },
      { kind: "provider", provider: "custom-acme-12345678", id: "api-custom-acme-12345678-1", label: "Acme 1", has_key: true, pending: false },
      { kind: "provider", provider: "custom-skip-87654321", id: "api-custom-skip-87654321-1", label: "Skip 1", has_key: true, pending: false },
      { kind: "account", harness: "zcode", id: "zcode-1", label: "ZCODE 1", has_key: true, pending: false, needs_containers: true },
      { kind: "account", harness: "opencode", id: "opencode-1", label: "OC 1", has_key: true, pending: false, needs_containers: false },
      { kind: "account", harness: "kimi", id: "kimi-1", label: "KIMI API", has_key: true, pending: false, needs_containers: true },
      { kind: "account", harness: "kimi", id: "kimi-2", label: "KIMI OAuth", has_key: false, pending: false, is_oauth: true },
      { kind: "account", harness: "agy", id: "agy-1", label: "AGY 1", has_key: true, pending: false },
      { kind: "account", harness: "codex", id: "codex-1", label: "CODEX 1", has_key: true, pending: false },
      { kind: "jev_opencode", id: "jev-opencode-key", label: "JEV OpenCode API key", has_key: true, pending: false },
    ],
  };
  const destination = {
    items: [
      { kind: "provider", provider: "google-ai-studio", id: "gai-1", label: "Google 1", has_key: true, pending: false },
      { kind: "provider", provider: "google-ai-studio", id: "gai-2", label: "Google 2", has_key: false, pending: true },
      { kind: "account", harness: "kimi", id: "kimi-1", label: "KIMI 1", has_key: false, pending: false, is_oauth: true },
      { kind: "jev_opencode", id: "jev-opencode-key", label: "JEV OpenCode API key", has_key: false, pending: true },
    ],
  };
  const rows = apiKeySyncRows(source, destination, {
    absentProviders: new Set(["custom-acme-12345678"]),
    existingCreateIDs: new Set(["or-1", "api-custom-acme-12345678-1", "zcode-1", "opencode-1"]),
  });

  assert.deepEqual(rows.map((r) => r.apiKeyTransfer), [
    { kind: "provider", id: "gai-2", provider: "google-ai-studio" },
    { kind: "provider", id: "or-1", provider: "openrouter", override: true },
    { kind: "provider", id: "api-custom-acme-12345678-1", provider: "custom-acme-12345678" },
    { kind: "account", id: "zcode-1", harness: "zcode" },
    { kind: "account", id: "opencode-1", harness: "opencode" },
    { kind: "jev_opencode", id: "jev-opencode-key" },
  ]);
  // gai-2 is already pending on destination -> no Create required
  assert.equal(rows[0].requiresAccount, undefined);
  assert.match(rows[0].detail, /Fill empty slot/);
  // or-1 is missing -> requires Create
  assert.equal(rows[1].requiresAccount, "or-1");
  assert.match(rows[1].detail, /override/);
  // custom provider requires both Register and Create
  assert.equal(rows[2].requires, "custom-acme-12345678");
  assert.equal(rows[2].requiresAccount, "api-custom-acme-12345678-1");
  // zcode needs containers
  assert.equal(rows[3].needsContainers, true);
  assert.equal(rows[4].needsContainers, false);
  // jev_opencode does not require Create
  assert.equal(rows[5].requiresAccount, undefined);
});

test("transferAPIKey passes allowlisted positional args and rejects OAuth harnesses", async () => {
  const seen = [];
  const exec = async (cmd, args, opts) => {
    seen.push({ cmd, args, opts });
    return { code: 0, stdout: JSON.stringify({ id: "gai-1", updated: true }), stderr: "" };
  };
  const res = await transferAPIKey(null, "workpc", { kind: "provider", provider: "google-ai-studio", id: "gai-1" }, { exec });
  assert.deepEqual(res, { id: "gai-1", updated: true });
  assert.equal(seen[0].cmd, "bash");
  assert.deepEqual(seen[0].args.slice(2), [
    "sync-api-key", "", "workpc",
    "sync-api-keys", "export", "--kind=provider", "--provider=google-ai-studio", "--id=gai-1",
  ]);
  await assert.rejects(
    transferAPIKey(null, "workpc", { kind: "account", harness: "codex", id: "codex-1" }, { exec }),
    /OAuth/,
  );
  await assert.rejects(
    transferAPIKey(null, "workpc", { kind: "account", harness: "agy", id: "agy-1" }, { exec }),
    /OAuth/,
  );
  await assert.rejects(
    transferAPIKey("workpc", "workpc", { kind: "jev_opencode", id: "jev-opencode-key" }, { exec }),
    /two different machines/,
  );
});
