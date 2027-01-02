import { View, div } from "gpui-kit";
import { h_flex, v_flex, InputState, Input, TextareaState, Textarea, Popover, ScrollHandle } from "gpui-base";
import {
  appHome,
  checking,
  closeOverlay,
  exec,
  home,
  machines,
  nextCommand,
  notify,
  openOverlay,
  panes,
  pickFiles,
  pickFolder,
  props,
  run,
  setShared,
  settings,
  shared,
  spaces,
  theme,
  window,
  writeTextFile,
} from "herdr";
import { apiKeyPoolMode, apiKeySyncRows, createAccountRow, settingsSyncPlan, createPoolMachine, machineStorageKey, selectedMachine, stageRemotePool, syncDependencyError, transferAPIKey } from "./machine.js";
import { ModelPriority, prioritySyncRow, routesSaved } from "./model-priority.js";
import { PriorityPanel } from "./priority-panel.js";

function activeSpace() {
  return spaces().find((s) => s.active);
}

// Match place() in pool-side. Read panes once so the Space folder and the
// focused worktree come from the same snapshot, even during a tab switch.
function terminalFolders(space) {
  const tabs = space?.tabs ?? [];
  const ids = new Set(tabs.map((tab) => tab.id));
  const own = ids.size ? (panes() ?? []).filter((p) => p.cwd && ids.has(p.tab)) : [];
  const folder = own[0]?.cwd || space?.folder || (space?.machine ? "" : home());
  const selected = tabs.find((tab) => tab.active);
  const candidates = selected ? own.filter((p) => p.tab === selected.id) : own;
  const current = candidates.find((p) => p.focused) ?? candidates[0];
  return { folder, cwd: current?.cwd || folder };
}

async function withPrivateTempFile(filename, content, errMsg, fn) {
  const temp = await exec("mktemp", ["-d"], { timeout: 5000 });
  const dir = (temp.stdout || "").trim();
  if (temp.code !== 0 || !dir.startsWith("/")) {
    throw new Error(errMsg);
  }
  const path = `${dir}/${filename}`;
  try {
    // exec has no stdin. Stage the secret in the 0700 directory made by
    // mktemp so it never appears in process arguments.
    await writeTextFile(path, content, null);
    return await fn(path);
  } finally {
    await exec("rm", ["-f", "--", path], { timeout: 5000 }).catch(() => {});
    await exec("rmdir", ["--", dir], { timeout: 5000 }).catch(() => {});
  }
}

function hasLaunchModel(key, enabled, disabled) {
  const selected = makeDisabledModelSet(enabled);
  const blocked = makeDisabledModelSet(disabled);
  for (const id of blocked) selected.delete(id);
  if (!selected.size) return false;
  // Older Pool versions can omit the catalog. A saved choice on its own
  // must not keep a key in the launcher once its model has disappeared.
  if (!Array.isArray(key.catalog_models)) return true;
  return catalogModelsForAccount(key).some((m) =>
    selected.has(m._fid.toLowerCase()) && !isModelDisabledInSet(blocked, key.harness, m, m._fid));
}

// Only pass the launch decision to the two pickers. Account objects stay
// global for Accounts, Sync and profile setup, even on a restricted Space.
function launchKeyModes(spacesMap, accounts) {
  const keys = accounts.filter(isAPIKeyAccount);
  const bySpace = Object.create(null);
  for (const [folder, policy] of Object.entries(spacesMap ?? {})) {
    const modes = Object.create(null);
    const allowed = Array.isArray(policy.allowed_accounts) ? new Set(policy.allowed_accounts) : null;
    const hasKeyModes = Object.hasOwn(policy, "effective_api_key_modes");
    for (const key of keys) {
      const id = key.id;
      const enabled = policy.effective_enabled_models?.[id] ?? key.enabled_models;
      const hasModels = hasLaunchModel(key, enabled, policy.effective_disabled_models?.[id]);
      modes[id] = !hasModels || (allowed && !allowed.has(id)) ? "off"
        : hasKeyModes ? policy.effective_api_key_modes?.[id] ?? "off" : apiKeyPoolMode(key);
    }
    bySpace[folder] = modes;
  }
  return bySpace;
}

function launchSpacePolicies(spacesMap) {
  const result = Object.create(null);
  for (const [key, policy] of Object.entries(spacesMap ?? {})) {
    const launchPolicy = {};
    if (typeof policy?.folder === "string" && policy.folder) launchPolicy.folder = policy.folder;
    if (Array.isArray(policy?.allowed_accounts)) launchPolicy.allowed_accounts = [...policy.allowed_accounts];
    if (Object.keys(launchPolicy).length) result[key] = launchPolicy;
  }
  return result;
}

function publishSpaceOverrides(spacesMap, machine) {
  try {
    const out = Object.create(null);
    for (const [k, v] of Object.entries(spacesMap ?? {})) {
      if (v && v.has_overrides) out[k] = true;
    }
    const key = machineStorageKey("herdrPool.spaceOverrides", machine);
    const prev = shared(key);
    const paths = Object.keys(out);
    // Shared writes invalidate other mod views, including the sidebar.
    if (prev && Object.keys(prev).length === paths.length &&
        paths.every((path) => prev[path] === true)) return;
    setShared(key, out);
  } catch (_e) {}
}

function strategyLabel(v) {
  if (v === "largest_first") return "Largest first";
  if (v === "smallest_first") return "Smallest first";
  return "Default";
}

function networkModeLabel(v) {
  if (v === "isolated") return "Isolated (pasta)";
  if (v === "offline") return "Offline";
  if (v === "host") return "Host";
  return "Default";
}

function proxyCountryLabel(country) {
  const code = String(country || "").trim().toUpperCase();
  if (!/^[A-Z]{2}$/.test(code)) return code;
  const flag = String.fromCodePoint(...Array.from(code, (letter) => 0x1f1e6 + letter.charCodeAt(0) - 65));
  return `${flag} ${code}`;
}

function proxyAddressLabel(proxy) {
  const country = proxyCountryLabel(proxy.country);
  const address = proxy.exit_ip || `${proxy.host}:${proxy.port}`;
  return [country, address].filter(Boolean).join(" ");
}

function sandboxProxyLabel(v, proxies) {
  if (!v || v === "same_as_account") return "Same as account";
  if (v === "direct") return "Direct";
  if (v === "inherit") return "Default";
  const pr = (proxies ?? []).find((x) => x.id === v);
  if (pr) return proxyAddressLabel(pr);
  return v;
}

function promptPreview(text) {
  return String(text || "").replace(/\s+/g, " ").trim();
}

function modelNoteKey(harness, modelId) {
  const h = String(harness || "").toLowerCase().trim();
  const m = String(modelId || "").toLowerCase().trim();
  if (!m) return "";
  return h ? `${h}:${m}` : m;
}

function lookupModelNote(notesMap, harness, m, fid) {
  if (!notesMap || typeof notesMap !== "object") return "";
  const cands = [
    modelNoteKey(harness, fid),
    modelNoteKey(harness, m?.id),
    String(fid || "").toLowerCase().trim(),
    String(m?.id || "").toLowerCase().trim(),
  ];
  for (const k of cands) {
    if (!k) continue;
    const v = String(notesMap[k] || "").trim();
    if (v && v !== "__clear__") return v;
  }
  return "";
}

function hasSpaceModelNoteOverride(rawNotesMap, harness, m, fid) {
  if (!rawNotesMap || typeof rawNotesMap !== "object") return false;
  const cands = [modelNoteKey(harness, fid), modelNoteKey(harness, m?.id)];
  return cands.some((k) => Boolean(k && rawNotesMap[k] != null && String(rawNotesMap[k]).trim() !== ""));
}

function poolMachine(machine) {
  return createPoolMachine(machine, { exec, fetch, home });
}

const HINDSIGHT_URL = "http://127.0.0.1:8888";
const HINDSIGHT_UI_URL = "http://127.0.0.1:9999";
const OPENCODE_ROUTER_URL = "http://127.0.0.1:8787";
// Pool status includes the whole machine's topology and model catalogs, and
// invokes Podman. Quotas can stay live without starting that command each tick.
const DIALOG_TOPOLOGY_POLL_MS = 30000;
// Knowledge sources change slowly; the Pool refreshes only sources that are due.
const MODEL_CARDS_REFRESH_MS = 15 * 60 * 1000;
// Native virtual-list rows cannot attach the per-row toggle, effort, and note
// handlers these catalogs need. Bound the interactive rows built per frame.
const MODEL_PAGE_SIZE = 32;

function clamp01(v) {
  const n = Number(v);
  if (!Number.isFinite(n)) return 0;
  return Math.max(0, Math.min(1, n));
}

function pctColor(pct, t) {
  if (pct == null) return t.dim;
  if (pct <= 15) return t.blocked;
  if (pct <= 40) return t.working;
  return t.done;
}

function formatReset(iso) {
  if (!iso || iso.startsWith("1970-01-01")) return "full";
  const ms = Date.parse(iso) - Date.now();
  if (!Number.isFinite(ms)) return "";
  if (ms <= 0) return "resetting";
  const totalMin = Math.floor(ms / 60000);
  const days = Math.floor(totalMin / (60 * 24));
  const hours = Math.floor((totalMin % (60 * 24)) / 60);
  const mins = totalMin % 60;
  if (days > 0) return `${days}d ${hours}h`;
  if (hours > 0) return `${hours}h ${mins}m`;
  return `${Math.max(1, mins)}m`;
}

function formatClock(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  const ss = String(d.getSeconds()).padStart(2, "0");
  return `${hh}:${mm}:${ss}`;
}

const JEV_CARD_SOURCE_LABELS = Object.freeze({
  modelsdev: "Models.dev",
  benchlm: "BenchLM",
  aa: "Artificial Analysis",
});
const JEV_CARD_KEY_SOURCES = Object.freeze(["benchlm", "aa"]);
const JEV_CARD_ACCOUNT_URLS = Object.freeze({
  benchlm: "https://data.benchlm.ai/account",
  aa: "https://artificialanalysis.ai/api-key-management-redirect",
});

function jevCardSourceLabel(id) {
  return JEV_CARD_SOURCE_LABELS[id] ?? String(id || "Source");
}

function normalizeJevCards(cards) {
  if (!cards || typeof cards !== "object" || Array.isArray(cards)) return null;
  const enabled = Number(cards.enabled_models);
  return {
    ...cards,
    enabled_models: Number.isFinite(enabled) ? enabled : 0,
    running: cards.running === true,
    sources: Array.isArray(cards.sources)
      ? cards.sources.filter((source) => source && typeof source === "object" && source.id)
      : [],
  };
}

function jevCardCoverage(source) {
  const parts = [];
  for (const key of ["full", "partial", "missing", "pending"]) {
    const count = Number(source?.[key]);
    if (Number.isFinite(count) && count > 0) parts.push(`${count} ${key}`);
  }
  return parts.join(" · ");
}

function jevCardLimit(source) {
  const limit = Number(source?.limit);
  if (!Number.isFinite(limit) || limit <= 0) return "";
  const used = Number(source?.used);
  const usage = Number.isFinite(used) ? `${used} / ${limit}` : `${limit} limit`;
  const reset = source?.reset_at ? formatUntil(source.reset_at) : "";
  const resetText = reset === "due" ? "reset due" : reset ? `resets in ${reset}` : "";
  return resetText ? `${usage} · ${resetText}` : usage;
}

// Model info comes from `herdr-pool jev cards show` when the user clicks an
// Info control. Values are kept verbatim: a source may report "62.5",
// "~50.5", "57.2*" or "?", and 0 is a real value rather than "unknown".
function modelInfoRaw(value) {
  if (value == null) return "";
  if (typeof value === "string") return value;
  if (typeof value === "number") return Number.isFinite(value) ? String(value) : "";
  if (typeof value === "boolean") return value ? "true" : "false";
  return String(value);
}

function modelInfoHas(value) {
  return value !== undefined && value !== null && value !== "";
}

function modelInfoOrUnknown(value) {
  const text = modelInfoRaw(value);
  return text === "" ? "?" : text;
}

function modelInfoEffortLabel(value) {
  const text = modelInfoRaw(value);
  // An empty effort is automatic selection (no override), which is different
  // from an explicit "off" option.
  if (text === "") return "Auto";
  return text.trim().toLowerCase() === "off" ? "Off" : text;
}

function modelInfoEffortHint(value, fixed = "") {
  const text = modelInfoRaw(value);
  if (!text && fixed) return `The model ID fixes reasoning at ${fixed}. No override is sent.`;
  if (text === "") return "Auto: automatic (no override), no effort is sent";
  if (text.trim().toLowerCase() === "off") return "Off: reasoning effort explicitly off";
  return `Effort override: ${text}`;
}

// Tools, JSON and image support are "1" / "0" / "?"; show them as words.
function modelInfoFlag(value) {
  const text = modelInfoRaw(value);
  if (text === "1") return "yes";
  if (text === "0") return "no";
  return text === "" ? "?" : text;
}

function normalizeModelInfoOption(option, index) {
  if (!option || typeof option !== "object") return null;
  const key = modelInfoRaw(option.key);
  return {
    _id: key || `option-${index + 1}`,
    key,
    criterion: modelInfoRaw(option.criterion),
    effort: modelInfoRaw(option.effort),
    tier: modelInfoRaw(option.tier),
    ctx: option.ctx,
    in: option.in,
    out: option.out,
    image: option.image,
    aa5: option.aa5,
    fc2: option.fc2,
    manual: Array.isArray(option.manual) ? option.manual.filter((x) => typeof x === "string") : [],
  };
}

function normalizeModelInfoSource(source) {
  if (!source || typeof source !== "object" || !source.id) return null;
  const validDate = (value) => typeof value === "string" && /^\d{4}-\d{2}-\d{2}$/.test(value) &&
    (() => { const date = new Date(`${value}T00:00:00Z`); return !Number.isNaN(date.getTime()) && date.toISOString().slice(0, 10) === value; })();
  const effortValues = ["non-reasoning", "reasoning", "off", "minimal", "low", "medium", "high", "xhigh", "max"];
  const score = (value) => {
    const raw = typeof value === "number" ? { value } : value;
    return raw && typeof raw === "object" && typeof raw.value === "number" && Number.isFinite(raw.value) && raw.value >= 0 && raw.value <= 100
      ? { value: raw.value, estimated: raw.estimated === true, sensitive: raw.sensitive === true }
      : null;
  };
  const published = Array.isArray(source.published) ? source.published.slice(0, 12).flatMap((item) => {
    if (!item || typeof item !== "object" || typeof item.key !== "string" ||
        !/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(item.key) || item.key.length > 200 || !validDate(item.release) ||
        (item.effort !== undefined && !effortValues.includes(item.effort))) return [];
    const base = item.base && typeof item.base === "object" && !Array.isArray(item.base)
      ? Object.fromEntries(["code", "agent", "reason", "follow"].flatMap((key) => {
        const value = score(item.base[key]); return value ? [[key, value]] : [];
      })) : {};
    const aa5 = score(item.aa5);
    if (item.aa5 !== undefined && !aa5 && !Object.keys(base).length) return [];
    if (!Object.keys(base).length && !aa5) return [];
    return [{ key: item.key, release: item.release, ...(item.effort === undefined ? {} : { effort: item.effort }), base, ...(aa5 ? { aa5 } : {}) }];
  }) : [];
  return {
    id: modelInfoRaw(source.id),
    alias: modelInfoRaw(source.alias),
    configured: source.configured === true,
    status: modelInfoRaw(source.status),
    checked: modelInfoRaw(source.checked),
    next_check: modelInfoRaw(source.next_check),
    as_of: modelInfoRaw(source.as_of),
    method: modelInfoRaw(source.method),
    attribution: modelInfoRaw(source.attribution),
    error: modelInfoRaw(source.error),
    reason: ["release_mismatch", "creator_mismatch", "no_scores", "no_matching_effort", "not_listed", "no_release", "no_effort", "no_reference", "private_model", "rolling_id", "unverified", "conflicting_releases", "no_candidate", "match_failed", "match_declined"].includes(source.reason) ? source.reason : "",
    source_release: /^\d{4}-\d{2}-\d{2}$/.test(source.source_release || "") ? source.source_release : "",
    available_efforts: Array.isArray(source.available_efforts) ? source.available_efforts.filter((effort) => ["minimal", "low", "medium", "high", "xhigh", "max", "off"].includes(effort)) : [],
    published,
  };
}

function normalizeModelInfoCard(card) {
  if (!card || typeof card !== "object" || Array.isArray(card)) return null;
  const ref = card.ref && typeof card.ref === "object" ? card.ref : {};
  const base = card.base && typeof card.base === "object" ? card.base : {};
  return {
    harness: modelInfoRaw(card.harness),
    model: modelInfoRaw(card.model),
    provider: modelInfoRaw(card.provider),
    provider_label: modelInfoRaw(card.provider_label),
    canonical: modelInfoRaw(card.canonical),
    release: modelInfoRaw(card.release),
    scope: card.scope === "space" ? "space" : "global",
    enabled: card.enabled === true,
    available: card.available === true,
    fill_version: typeof card.fill_version === "string" && card.fill_version ? card.fill_version : "",
    manual: Array.isArray(card.manual) ? card.manual.filter((x) => typeof x === "string") : [],
    fixed_effort: modelInfoRaw(card.fixed_effort),
    ref: { tools: modelInfoRaw(ref.tools), json: modelInfoRaw(ref.json) },
    base: {
      code: modelInfoRaw(base.code),
      agent: modelInfoRaw(base.agent),
      reason: modelInfoRaw(base.reason),
      follow: modelInfoRaw(base.follow),
    },
    options: Array.isArray(card.options)
      ? card.options.map(normalizeModelInfoOption).filter(Boolean)
      : [],
    sources: Array.isArray(card.sources)
      ? card.sources.map(normalizeModelInfoSource).filter(Boolean)
      : [],
  };
}

function formatAgo(iso) {
  const ts = Date.parse(iso);
  if (!Number.isFinite(ts)) return "";
  const minutes = Math.max(0, Math.floor((Date.now() - ts) / 60000));
  if (minutes < 1) return "just now";
  const days = Math.floor(minutes / 1440);
  const hours = Math.floor((minutes % 1440) / 60);
  const rest = minutes % 60;
  if (days > 0) return `${days}d ${hours}h ago`;
  if (hours > 0) return `${hours}h ${rest}m ago`;
  return `${rest}m ago`;
}

function formatUntil(iso) {
  const ts = Date.parse(iso);
  if (!Number.isFinite(ts)) return "";
  return ts <= Date.now() ? "due" : formatReset(iso);
}

/** @param {string | undefined} iso */
function formatWorkerHistoryDate(iso) {
  if (!iso) return "";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  return date.toLocaleString(undefined, {
    month: "short", day: "numeric", year: "numeric", hour: "numeric", minute: "2-digit",
  });
}

/** @param {{ can_resume?: boolean, worktree?: string, reason?: string }} session */
function workerHistoryStatus(session) {
  const reason = typeof session.reason === "string" ? session.reason.replace(/\s+/g, " ").trim() : "";
  if (session.active) return "";
  if (session.can_resume && session.worktree === "restorable") return "Will restore worktree";
  if (session.worktree === "missing") {
    const detail = reason.replace(/^.*worktree\s+(?:is\s+)?(?:missing|unavailable)\b[\s:·,-]*/i, "")
      .replace(/^[\s.:·,-]+/, "").trim();
    return detail ? `Worktree unavailable · ${detail}` : "Worktree unavailable";
  }
  if (!session.can_resume) return reason || "Resume unavailable";
  return session.worktree === "present" ? "Ready" : "Resumable";
}

function formatRelativeReset(iso) {
  const seconds = Math.max(1, Math.ceil((Date.parse(iso) - Date.now()) / 1000));
  return `${seconds < 60 ? `${seconds}s` : formatReset(iso)} (${formatClock(iso)})`;
}

function googleQuotaLines(account) {
  const active = [];
  const known = [];
  const usage = [];
  const seen = new Set();
  const metrics = (values) => ["rpd", "rpm", "tpm", "tpd"]
    .filter((name) => Number.isFinite(values?.[name]) && values[name] > 0)
    .map((name) => `${values[name]} ${name.toUpperCase()}`).join(", ");
  for (const row of account?.quota_usage ?? []) {
    const name = row.model || "Project";
    const limits = metrics(row.observed_limits);
    const local = metrics(row.local_usage);
    const limited = row.reset_time && Date.parse(row.reset_time) > Date.now();
    if (limited) {
      const reason = (row.reason || "Limited").replace(/^Google AI Studio (project )?/, "");
      active.push(`${name} · ${reason} · resets in ${formatRelativeReset(row.reset_time)}`);
      seen.add(row.model || "*");
    }
    if ((limits && !limited) || local) {
      const parts = [name, limits && `Google limit ${limits}`, local && `Pool ${local}`];
      (limits ? known : usage).push(parts.filter(Boolean).join(" · "));
    }
  }
  for (const [id, cd] of Object.entries(account?.model_cooldowns ?? {})) {
    if (!id.startsWith("google/") || !cd || seen.has("*")) continue;
    if (!cd.reset_time && cd.reason) return [cd.reason];
    const name = id.slice("google/".length);
    if (!seen.has(name) && Date.parse(cd.reset_time) > Date.now()) {
      active.push(`${name} · ${cd.reason || "Limited"} · resets in ${formatRelativeReset(cd.reset_time)}`);
    }
  }
  return [...active, ...known, ...usage];
}

function modelCooldownLines(account) {
  const rows = Object.entries(account?.model_cooldowns ?? {})
    .filter(([, cooldown]) => {
      if (!cooldown) return false;
      const reset = Date.parse(cooldown.reset_time);
      return Number.isFinite(reset) ? reset > Date.now() : Boolean(cooldown.reason);
    });
  const unscheduledReasons = new Set(rows
    .filter(([, cooldown]) => !Number.isFinite(Date.parse(cooldown.reset_time)))
    .map(([, cooldown]) => cooldown.reason || "Limited"));
  return [
    ...rows.filter(([, cooldown]) => Number.isFinite(Date.parse(cooldown.reset_time)))
      .map(([model, cooldown]) => {
        const name = account.provider && model.startsWith(`${account.provider}/`)
          ? model.slice(account.provider.length + 1) : model;
        return `${name} · ${cooldown.reason || "Limited"} · resets in ${formatRelativeReset(cooldown.reset_time)}`;
      }),
    ...[...unscheduledReasons].map((reason) => `Cooldown · ${reason}`),
  ];
}

function formatContextTokens(n) {
  const v = Number(n);
  if (!Number.isFinite(v) || v <= 0) return "";
  if (v >= 1000000) {
    const m = v / 1000000;
    const rounded = Math.abs(m - Math.round(m)) < 0.06 ? String(Math.round(m)) : m.toFixed(1);
    return `${rounded}M`;
  }
  if (v >= 1000) {
    return `${Math.round(v / 1000)}K`;
  }
  return String(Math.round(v));
}

function formatTokenPrice(p) {
  const v = Number(p);
  if (!Number.isFinite(v)) return "";
  if (v === 0) return "$0";
  if (v >= 10) return `$${Number(v.toFixed(1))}`;
  if (v >= 0.1) return `$${Number(v.toFixed(2))}`;
  return `$${Number(v.toFixed(3))}`;
}

function formatModelCostShort(m) {
  const hasIn = m?.input_price_per_1m != null;
  const hasOut = m?.output_price_per_1m != null;
  if (!hasIn && !hasOut) return "";
  const inStr = hasIn ? formatTokenPrice(m.input_price_per_1m) : "?";
  const outStr = hasOut ? formatTokenPrice(m.output_price_per_1m) : "?";
  return `${inStr}/${outStr} /1M`;
}

function formatModelTooltip(m) {
  const parts = [];
  if (m?.name && m?.id && m.name !== m.id) {
    parts.push(`${m.name} (${m.id})`);
  } else if (m?.id || m?.name) {
    parts.push(m.id || m.name);
  }
  if (m?.is_free === true) {
    parts.push("Free ($0 / 1M tokens)");
  } else if (m?.input_price_per_1m != null || m?.output_price_per_1m != null) {
    const costBits = [];
    if (m.input_price_per_1m != null) costBits.push(`In ${formatTokenPrice(m.input_price_per_1m)}/1M`);
    if (m.output_price_per_1m != null) costBits.push(`Out ${formatTokenPrice(m.output_price_per_1m)}/1M`);
    if (m.cache_read_per_1m != null && m.cache_read_per_1m > 0) {
      costBits.push(`Cache ${formatTokenPrice(m.cache_read_per_1m)}/1M`);
    }
    if (m.cost_note) costBits.push(m.cost_note);
    parts.push(costBits.join(" · "));
  } else if (m?.cost_note) {
    parts.push(m.cost_note);
  }
  const limBits = [];
  if (m?.context_window > 0) limBits.push(`Context: ${formatContextTokens(m.context_window)}`);
  if (m?.max_output_tokens > 0) limBits.push(`Max out: ${formatContextTokens(m.max_output_tokens)}`);
  if (m?.reasoning_default) limBits.push(`Default reasoning: ${m.reasoning_default}`);
  if (Array.isArray(m?.reasoning_levels) && m.reasoning_levels.length > 0) {
    limBits.push(`Reasoning levels: ${m.reasoning_levels.join(" · ")}`);
  }
  if (limBits.length > 0) parts.push(limBits.join(" · "));
  if (m?.description) parts.push(m.description);
  parts.push("Click to copy model ID");
  return parts.join("\n");
}

function formatReasoningLevels(m) {
  if (!Array.isArray(m?.reasoning_levels) || m.reasoning_levels.length === 0) return "";
  return m.reasoning_levels.join(" · ");
}

function isDecisionModel(m) {
  const typ = String(m?.type || "").trim().toLowerCase();
  if (typ === "decision") return true;
  const id = String(m?.id || "").trim().toLowerCase();
  return id.startsWith("jev-") || id.includes("/jev-");
}

function formatPoolModelId(harness, m) {
  const id = String(m?.id || "").trim();
  if (!id) return "";
  if (String(harness || "").toLowerCase() === "opencode" && !id.includes("/")) {
    const grp = String(m?.group || "").trim().toLowerCase();
    if (grp === "opencode go") return `opencode-go/${id}`;
    return `opencode/${id}`;
  }
  return id;
}

function modelTierBadge(account, m, providerLabel) {
  const h = String(account?.harness || "").toLowerCase();
  const provider = account?.provider;
  const isFree = m?.is_free === true;
  const fid = String(m?._fid || m?.id || "").trim().toLowerCase();
  const zcodeBadge = () => isFree
    ? { key: "zcode_free", label: "ZCODE FREE", bg: "#16a34a22", border: "#22c55e66", fg: "#22c55e" }
    : { key: "zcode", label: "ZCODE", bg: "#0284c722", border: "#0ea5e966", fg: "#38bdf8" };
  if (h === "zcode") return zcodeBadge();
  if (h === "opencode") {
    // The harness runs both OpenCode's catalog and independent API providers.
    // An API-key account's provider takes precedence over model IDs and groups.
    if (isCustomAPIKeyProvider(provider)) {
      const label = (providerLabel || "API").toUpperCase();
      return isFree
        ? { key: "api", label: `${label} FREE`, bg: "#16a34a22", border: "#22c55e66", fg: "#22c55e" }
        : { key: "api", label, bg: "#94a3b822", border: "#94a3b866", fg: "#94a3b8" };
    }
    if (!provider && (account?.auth_provider === "zcode" || fid.startsWith("zcode/"))) {
      return zcodeBadge();
    }
    const grp = String(m?.group || "").trim().toLowerCase();
    if (!provider && (account?.auth_provider === "commandcode" || fid.startsWith("commandcode/"))) {
      return isFree
        ? { key: "free", label: "COMMAND CODE FREE", bg: "#16a34a22", border: "#22c55e66", fg: "#22c55e" }
        : { key: "commandcode", label: "COMMAND CODE", bg: "#0d948822", border: "#14b8a666", fg: "#14b8a6" };
    }
    if (provider === "openrouter" || (!provider && (grp === "openrouter" || fid.startsWith("openrouter/")))) {
      return isFree
        ? { key: "or_free", label: "OR FREE", bg: "#16a34a22", border: "#22c55e66", fg: "#22c55e" }
        : { key: "or", label: "OR", bg: "#a855f722", border: "#a855f766", fg: "#c084fc" };
    }
    if (provider === GOOGLE_STUDIO || (!provider && (grp === "google ai studio" || fid.startsWith("google/")))) {
      return { key: "google", label: "GOOGLE", bg: "#3b82f622", border: "#3b82f666", fg: "#60a5fa" };
    }
    const isGo = grp === "opencode go" || fid.startsWith("opencode-go/");
    if (isGo) {
      return isFree
        ? { key: "go_free", label: "GO FREE", bg: "#16a34a22", border: "#22c55e66", fg: "#22c55e" }
        : { key: "go", label: "GO", bg: "#3b82f622", border: "#3b82f666", fg: "#60a5fa" };
    }
    return isFree
      ? { key: "zen_free", label: "ZEN FREE", bg: "#16a34a22", border: "#22c55e66", fg: "#22c55e" }
      : { key: "zen", label: "ZEN", bg: "#a855f722", border: "#a855f766", fg: "#c084fc" };
  }
  if (isFree) {
    return { key: "free", label: "FREE", bg: "#16a34a22", border: "#22c55e66", fg: "#22c55e" };
  }
  return null;
}

function renderTierBadgeEl(badge) {
  if (!badge) return null;
  return div()
    .px(5)
    .py(1)
    .rounded(4)
    .bg(badge.bg)
    .border_1()
    .border_color(badge.border)
    .text_size(9)
    .font_semibold()
    .text_color(badge.fg)
    .flex_none()
    .when(Boolean(badge.title || badge.key === "api"), (el) => el.tooltip(badge.title || badge.label))
    .when(badge.key === "api", (el) => el.max_w(120).truncate())
    .child(badge.label);
}

function renderPriorityProviderBadge(entry, provider, t) {
  const id = String(entry?.provider || "");
  const model = { id: String(entry?.model || "") };
  let badge;
  if (id === "go" || id === "opencode_go") {
    badge = modelTierBadge({ harness: "opencode" }, { group: "OpenCode Go" });
  } else if (id === "zen" || id === "opencode_zen") {
    badge = modelTierBadge({ harness: "opencode" }, { group: "OpenCode Zen" });
  } else if (id === "commandcode") {
    badge = modelTierBadge({ harness: "opencode", auth_provider: id }, model);
    badge.title = "Command Code";
  } else if (id === "zcode") {
    badge = modelTierBadge({ harness: "zcode" }, model);
    badge.title = "ZCode (Z.AI GLM)";
  } else if (id === GOOGLE_STUDIO || id === "openrouter") {
    badge = modelTierBadge({ harness: "opencode", provider: id }, model);
  } else {
    const fullName = String(provider?.label || (id === "typesafe" ? "TypeSafe API" : id) || "Unknown provider").trim();
    badge = modelTierBadge({ harness: "opencode", provider: id || "unknown" }, model, fullName);
    badge.title = id && id !== fullName ? `${fullName} (${id})` : fullName;
  }
  badge.title ||= ({ go: "OpenCode Go", opencode_go: "OpenCode Go", zen: "OpenCode Zen", opencode_zen: "OpenCode Zen",
    zcode: "ZCode (Z.AI GLM)", typesafe: "TypeSafe API", [GOOGLE_STUDIO]: "Google AI Studio", openrouter: "OpenRouter" })[id] ||
    provider?.label || id || "Unknown provider";
  const background = String(t?.background || "");
  const rgb = background.match(/^#([\da-f]{3}|[\da-f]{6})$/i)?.[1];
  const channels = rgb ? (rgb.length === 3 ? [...rgb].map((c) => parseInt(c + c, 16)) :
    [0, 2, 4].map((i) => parseInt(rgb.slice(i, i + 2), 16))) : null;
  if (channels && (0.2126 * channels[0] + 0.7152 * channels[1] + 0.0722 * channels[2]) / 255 > 0.6) {
    badge.fg = badge.key === "google" || badge.key === "go" ? "#1d4ed8" :
      badge.key === "commandcode" ? "#0f766e" :
      badge.key === "zcode" ? "#0369a1" : badge.key === "zcode_free" ? "#166534" :
      badge.key === "api" ? "#334155" : "#6b21a8";
  }
  return renderTierBadgeEl(badge);
}

function modelFilterOptions(account, models) {
  const list = Array.isArray(models) ? models : [];
  const h = String(account?.harness || "").toLowerCase();
  if (h === "opencode" && account?.auth_provider !== "commandcode" && !isCustomAPIKeyProvider(account?.provider)) {
    const counts = { go: 0, go_free: 0, zen: 0, zen_free: 0, or: 0, or_free: 0, google: 0, zcode: 0, zcode_free: 0 };
    for (const m of list) {
      const b = modelTierBadge(account, m);
      if (b && counts[b.key] !== undefined) counts[b.key]++;
    }
    const opts = [{ key: "all", label: `All (${list.length})` }];
    if (counts.go > 0) opts.push({ key: "go", label: `Go (${counts.go})` });
    if (counts.go_free > 0) opts.push({ key: "go_free", label: `Go Free (${counts.go_free})` });
    if (counts.zen > 0) opts.push({ key: "zen", label: `Zen (${counts.zen})` });
    if (counts.zen_free > 0) opts.push({ key: "zen_free", label: `Zen Free (${counts.zen_free})` });
    if (counts.or > 0) opts.push({ key: "or", label: `OpenRouter (${counts.or})` });
    if (counts.or_free > 0) opts.push({ key: "or_free", label: `OpenRouter Free (${counts.or_free})` });
    if (counts.google > 0) opts.push({ key: "google", label: `Google AI Studio (${counts.google})` });
    if (counts.zcode > 0) opts.push({ key: "zcode", label: `ZCode (${counts.zcode})` });
    if (counts.zcode_free > 0) opts.push({ key: "zcode_free", label: `ZCode Free (${counts.zcode_free})` });
    return opts.length > 2 ? opts : [];
  }
  const freeCount = list.filter((m) => m?.is_free === true).length;
  if (freeCount > 0 && freeCount < list.length) {
    return [
      { key: "all", label: `All (${list.length})` },
      { key: "free", label: `Free (${freeCount})` },
    ];
  }
  return [];
}

function filterModelsByKey(account, models, filterKey) {
  const list = Array.isArray(models) ? models : [];
  if (!filterKey || filterKey === "all") return list;
  if (filterKey === "free") return list.filter((m) => m?.is_free === true);
  return list.filter((m) => modelTierBadge(account, m)?.key === filterKey);
}

const EMPTY_MODEL_CATALOG = [];
const normalizedModelCatalogs = new WeakMap();

function catalogModelsForAccount(acc, snap) {
  const list = acc?.catalog_models ?? snap?.models;
  if (!Array.isArray(list) || list.length === 0) return EMPTY_MODEL_CATALOG;
  const harness = String(acc?.harness || snap?.harness || "").toLowerCase();
  // Pool reads replace their JSON arrays. Other changes to an account or
  // snapshot can reuse the same catalog without copying every model again.
  let byHarness = normalizedModelCatalogs.get(list);
  if (!byHarness) normalizedModelCatalogs.set(list, byHarness = new Map());
  if (byHarness.has(harness)) return byHarness.get(harness);
  const seen = new Set();
  const out = [];
  for (const m of list) {
    if (!m || !m.id || isDecisionModel(m)) continue;
    const fid = formatPoolModelId(harness, m);
    if (!fid) continue;
    const key = fid.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    out.push({ ...m, _fid: fid });
  }
  byHarness.set(harness, out);
  return out;
}

const GOOGLE_STUDIO = "google-ai-studio";
const WORKER_KEY_LABELS = new Map([["openrouter", "OpenRouter"], [GOOGLE_STUDIO, "Google AI Studio"]]);
const API_KEY_POOL_MODES = [
  {
    mode: "pool",
    label: "Pool",
    color: () => PROXY_COLORS.green,
    activeBg: () => "#16a34a22",
    tooltip: "JEV and automatic routing can use this key. Project limits still apply.",
  },
  {
    mode: "separate",
    label: "Separate",
    color: (t) => t.accent,
    activeBg: (t) => t.selected,
    tooltip: "Manual only · skipped by JEV and Auto. Pick this key in OpenCode Orchestrator.",
  },
  {
    mode: "off",
    label: "Off",
    color: (t) => t.muted,
    activeBg: (t) => t.raised,
    tooltip: "Unavailable to Herdr. The Hindsight checkbox still applies.",
  },
];

function isWorkerKeyProvider(provider) {
  return WORKER_KEY_LABELS.has(provider);
}

function isCustomAPIKeyProvider(provider) {
  return Boolean(provider) && !isWorkerKeyProvider(provider);
}

function isAPIKeyAccount(account) {
  // Pool exposes API-key accounts as OpenCode accounts with a provider ID.
  // The key-card discovery list is only populated in Accounts settings.
  return isWorkerKeyProvider(account?.provider) || (account?.harness === "opencode" && Boolean(account.provider));
}

function compareNatural(a, b) {
  const sa = String(a || "").toLowerCase();
  const sb = String(b || "").toLowerCase();
  if (sa === sb) return 0;
  const pa = sa.split(/(\d+)/);
  const pb = sb.split(/(\d+)/);
  const len = Math.min(pa.length, pb.length);
  for (let i = 0; i < len; i++) {
    if (pa[i] === pb[i]) continue;
    const da = pa[i] !== "" && /^\d+$/.test(pa[i]);
    const db = pb[i] !== "" && /^\d+$/.test(pb[i]);
    if (da && db) {
      const na = Number(pa[i]);
      const nb = Number(pb[i]);
      if (na !== nb) return na - nb;
      if (pa[i].length !== pb[i].length) return pa[i].length - pb[i].length;
    }
    return pa[i] < pb[i] ? -1 : 1;
  }
  return pa.length - pb.length;
}

function compareAccountLabels(a, b) {
  const cmp = compareNatural(a?.label || a?.id || "", b?.label || b?.id || "");
  return cmp !== 0 ? cmp : compareNatural(a?.id || "", b?.id || "");
}

function accountMatchesSearch(account, terms, snapshot = null) {
  if (!terms || terms.length === 0) return true;
  const haystack = [
    account?.label,
    account?.id,
    account?.provider,
    account?.provider_label,
    account?.note,
    account?.manual_only ? "separate" : "",
    snapshot?.email,
  ]
    .filter(Boolean)
    .join(" ")
    .toLowerCase();
  return terms.every((term) => haystack.includes(term));
}

function canRefreshAccountModels(acc) {
  return isWorkerKeyProvider(acc?.provider) || Boolean(acc?.id && acc?.base_url);
}

function makeDisabledModelSet(list) {
  const set = new Set();
  if (Array.isArray(list)) {
    for (const s of list) {
      const k = String(s || "").trim().toLowerCase();
      if (k) set.add(k);
    }
  }
  return set;
}

function globalDisabledModelSet(account, models) {
  if (!Array.isArray(account?.enabled_models)) return makeDisabledModelSet(account?.disabled_models);
  const enabled = makeDisabledModelSet(account.enabled_models);
  return makeDisabledModelSet(models.filter((m) => !enabled.has(m._fid.toLowerCase())).map((m) => m._fid));
}

function isModelDisabledInSet(disabledSet, harness, m, fid) {
  if (!disabledSet || disabledSet.size === 0) return false;
  const raw = String(m?.id || "").trim().toLowerCase();
  const full = String(fid || formatPoolModelId(harness, m)).trim().toLowerCase();
  if (full && disabledSet.has(full)) return true;
  if (raw && disabledSet.has(raw)) return true;
  return false;
}

function modelSelection(account, models) {
  const disabled = globalDisabledModelSet(account, models);
  let enabled = 0;
  for (const model of models) {
    if (!isModelDisabledInSet(disabled, account.harness, model, model._fid)) enabled++;
  }
  return { models, disabled, enabled };
}

function spacePolicyModelDetailDeps(account, snapshot, policy) {
  return [
    account, snapshot, account.catalog_models ?? snapshot?.models, account.harness, policy,
    policy?.effective_disabled_models?.[account.id], policy?.effective_enabled_models?.[account.id],
    account.enabled_models, account.disabled_models,
    policy?.effective_disabled_efforts?.[account.id], account.disabled_efforts,
  ];
}

const EMPTY_MODEL_SELECTION = { models: EMPTY_MODEL_CATALOG, disabled: new Set(), enabled: 0 };

function getDisabledEffortsForModel(disabledEffortsMap, harness, m, fid) {
  const out = new Set();
  if (!disabledEffortsMap || typeof disabledEffortsMap !== "object") return out;
  const raw = String(m?.id || "").trim().toLowerCase();
  const full = String(fid || formatPoolModelId(harness, m)).trim().toLowerCase();
  for (const [k, lvls] of Object.entries(disabledEffortsMap)) {
    const kl = String(k || "").trim().toLowerCase();
    if (!kl || !Array.isArray(lvls)) continue;
    if (kl === full || kl === raw) {
      for (const lv of lvls) {
        const el = String(lv || "").trim().toLowerCase();
        if (el) out.add(el);
      }
    }
  }
  return out;
}

function primaryLimits(snap) {
  const p = snap?.limits?.primary;
  if (p && (p.five_hour || p.weekly || p.monthly)) return p;
  const g = snap?.limits?.gemini;
  if (g && (g.five_hour || g.weekly || g.monthly)) return g;
  const c = snap?.limits?.codex;
  if (c && (c.five_hour || c.weekly || c.monthly)) return c;
  const tp = snap?.limits?.third_party;
  if (tp && (tp.five_hour || tp.weekly || tp.monthly)) return tp;
  return null;
}

function bucketShortLabel(bucket, fallback = "") {
  const w = String(bucket?.window || "").trim().toLowerCase();
  if (!w) return fallback;
  if (w === "weekly" || w === "7d" || w === "1w") return "W";
  if (w === "monthly" || w === "30d" || w === "1m") return "M";
  return w;
}

function bucketLongLabel(bucket, fallback = "") {
  const w = String(bucket?.window || "").trim().toLowerCase();
  if (w === "5h") return "5-hour window";
  if (w === "weekly" || w === "7d" || w === "1w") return "Weekly window";
  if (w === "monthly" || w === "30d" || w === "1m") return "Monthly allowance";
  const name = String(bucket?.name || "").trim();
  if (name) return name;
  return w || fallback;
}

function extractSnapshotGroups(snap, harness) {
  const groups = [];
  if (!snap) return groups;
  if (harness === "agy") {
    if (snap.limits?.gemini) {
      const b = [snap.limits.gemini.five_hour, snap.limits.gemini.weekly, snap.limits.gemini.monthly].filter(Boolean);
      if (b.length > 0) groups.push({ title: "Gemini Models", buckets: b });
    }
    if (snap.limits?.third_party) {
      const b = [snap.limits.third_party.five_hour, snap.limits.third_party.weekly, snap.limits.third_party.monthly].filter(Boolean);
      if (b.length > 0) groups.push({ title: "Claude & GPT Models", buckets: b });
    }
    return groups;
  }
  if (Array.isArray(snap.groups) && snap.groups.some((g) => Array.isArray(g?.buckets) && g.buckets.length > 0)) {
    for (const g of snap.groups) {
      if (!Array.isArray(g?.buckets) || g.buckets.length === 0) continue;
      const baseTitle = g.name || harnessBadgeLabel(harness);
      const title = baseTitle === "Codex" && snap.plan_type ? `Codex (${snap.plan_type})` : baseTitle;
      groups.push({ title, buckets: g.buckets });
    }
    return groups;
  }
  if (snap.limits?.codex || snap.limits?.primary) {
    const d = snap.limits.codex || snap.limits.primary;
    const b = [d.five_hour, d.weekly, d.monthly].filter(Boolean);
    if (b.length > 0) {
      const label = harnessBadgeLabel(harness);
      groups.push({
        title: snap.plan_type ? `${label} (${snap.plan_type})` : label,
        buckets: b,
      });
    }
  }
  return groups;
}

function miniBar(fraction, width, height, color, trackColor) {
  const fill = Math.round(width * clamp01(fraction));
  const bar = div().w(width).h(height).rounded(height / 2).bg(trackColor).flex_none();
  if (fill <= 0) return bar;
  return bar.child(div().w(fill).h(height).rounded(height / 2).bg(color));
}

const PROXY_COLORS = {
  gray: "#71717a",
  green: "#22c55e",
  yellow: "#eab308",
  red: "#ef4444",
};

function proxyIndicator(proxy, isChecking) {
  if (isChecking || !proxy || proxy.status === "unchecked" || proxy.status === "checking") {
    return {
      color: PROXY_COLORS.gray,
      key: "gray",
      badgeText: isChecking ? "checking…" : "unchecked",
      tooltip: isChecking ? "Checking exit IP & ping…" : "Not checked yet",
    };
  }
  if (proxy.status === "ok") {
    const ping = proxy.ping_ms ? `${proxy.ping_ms} ms` : "ok";
    const ipPart = proxy.exit_ip ? `IP ${proxy.exit_ip}${proxy.country ? ` (${proxy.country})` : ""}` : "reachable";
    return {
      color: PROXY_COLORS.green,
      key: "green",
      badgeText: ping,
      tooltip: `Healthy · ${ipPart} · ${ping}`,
    };
  }
  if (proxy.status === "slow") {
    const ping = proxy.ping_ms ? `${proxy.ping_ms} ms` : "slow";
    const ipPart = proxy.exit_ip ? `IP ${proxy.exit_ip}${proxy.country ? ` (${proxy.country})` : ""}` : "reachable";
    return {
      color: PROXY_COLORS.yellow,
      key: "yellow",
      badgeText: ping,
      tooltip: `Slow proxy · ${ipPart} · ${ping}`,
    };
  }
  return {
    color: PROXY_COLORS.red,
    key: "red",
    badgeText: "failed",
    tooltip: `Failed: ${proxy.last_error || "unreachable"}`,
  };
}

const DEFAULT_HARNESSES = [
  { id: "agy", label: "AGY", input_kind: "code" },
  { id: "codex", label: "CODEX", input_kind: "callback_url" },
  { id: "zcode", label: "ZCODE", input_kind: "api_key" },
  { id: "opencode", label: "OPENCODE", input_kind: "api_key" },
  { id: "kimi", label: "KIMI", input_kind: "device_code" },
];

// Additional credential types are offered only by a matching Pool version.
// Profile and orchestrator menus continue to list executable harnesses.
function accountProviderOptions(harnesses) {
  return (harnesses ?? DEFAULT_HARNESSES).flatMap((h) => {
    const providers = h.id === "opencode" && Array.isArray(h.account_providers)
      ? h.account_providers.filter((p) => p?.id === "commandcode" && p.input_kind === "api_key")
      : [];
    return [h, ...providers];
  });
}

function commandCodeBalance(snap) {
  if (snap?.provider !== "commandcode") return "";
  return Number.isFinite(snap.remaining_credits) ? `$${snap.remaining_credits.toFixed(2)} credits` : "Connected";
}

function accountPlanLabel(snap) {
  const plan = snap?.plan_type || "";
  if (snap?.provider !== "commandcode") return plan;
  return plan.replace(/^individual-/, "").replace(/-v1$/, "").toUpperCase();
}

function harnessBadgeLabel(harness) {
  if (harness === "commandcode") return "COMMAND CODE";
  if (harness === "agy") return "AGY";
  if (harness === "codex") return "CODEX";
  if (harness === "zcode") return "ZCODE";
  if (harness === "opencode") return "OPENCODE";
  if (harness === "kimi") return "KIMI";
  return String(harness || "").toUpperCase();
}

function harnessDisplayName(harness) {
  if (harness === "commandcode") return "Command Code";
  if (harness === "agy") return "AGY (Antigravity)";
  if (harness === "codex") return "Codex (ChatGPT)";
  if (harness === "zcode") return "ZCode (Z.AI GLM)";
  if (harness === "opencode") return "OpenCode";
  if (harness === "kimi") return "Kimi Code";
  return harnessBadgeLabel(harness);
}

function defaultInputKindForHarness(harness) {
  if (harness === "commandcode") return "api_key";
  if (harness === "codex") return "callback_url";
  if (harness === "zcode" || harness === "opencode") return "api_key";
  if (harness === "kimi") return "device_code";
  return "code";
}

async function fetchAccountSnapshot(target, account, forceRefresh) {
  if (!account?.usage_url) {
    return {
      account_id: account?.id ?? "",
      account_name: account?.label ?? account?.id ?? "",
      harness: account?.harness ?? "",
      status: account?.active ? "offline" : "idle",
      error: account?.active ? "container not assigned" : "paused",
    };
  }
  const url = forceRefresh
    ? `${account.usage_url}${account.usage_url.includes("?") ? "&" : "?"}refresh=1`
    : account.usage_url;
  try {
    const res = await target.request(url);
    if (!res.ok) {
      return {
        account_id: account.id,
        account_name: account.label,
        harness: account.harness,
        status: "error",
        error: `HTTP ${res.status}`,
      };
    }
    const data = await res.json();
    return {
      ...data,
      account_id: data.account_id || account.id,
      account_name: data.account_name || account.label,
      harness: data.harness || account.harness,
    };
  } catch (_err) {
    return {
      account_id: account.id,
      account_name: account.label,
      harness: account.harness,
      status: "offline",
      error: "container unreachable",
    };
  }
}

async function fetchAllSnapshots(target, containers, accounts, forceRefresh, customProviders = []) {
  const out = {};
  const providerLabels = new Map(customProviders.map(({ id, label }) => [id, label]));
  const byContainer = new Map();
  for (const c of containers ?? []) {
    byContainer.set(c.name, c);
  }

  // Fetch 1 HTTP request per active container to get all its slots at once.
  const containerPromises = (containers ?? []).map(async (c) => {
    const url = forceRefresh ? `${c.base_url}/usage?refresh=1` : `${c.base_url}/usage`;
    try {
      const res = await target.request(url);
      if (!res.ok) {
        return { name: c.name, error: `HTTP ${res.status}`, accounts: null };
      }
      const data = await res.json();
      return { name: c.name, error: null, accounts: data?.accounts ?? null };
    } catch (_e) {
      return { name: c.name, error: "container unreachable", accounts: null };
    }
  });

  const results = await Promise.all(containerPromises);
  const byName = new Map(results.map((r) => [r.name, r]));

  for (const acc of accounts ?? []) {
    if (isAPIKeyAccount(acc)) {
      out[acc.id] = {
        account_id: acc.id, account_name: acc.label, harness: acc.harness,
        status: acc.catalog_models?.length ? "ok" : "No model catalog",
        models: acc.catalog_models ?? [],
        plan_type: WORKER_KEY_LABELS.get(acc.provider) || providerLabels.get(acc.provider) || acc.provider,
      };
      continue;
    }
    if (!acc.active || !acc.container) {
      out[acc.id] = {
        account_id: acc.id,
        account_name: acc.label,
        harness: acc.harness,
        status: "idle",
      };
      continue;
    }
    const cr = byName.get(acc.container);
    if (cr?.accounts && cr.accounts[acc.id]) {
      const snap = cr.accounts[acc.id];
      out[acc.id] = {
        ...snap,
        account_id: snap.account_id || acc.id,
        account_name: snap.account_name || acc.label,
        harness: snap.harness || acc.harness,
      };
    } else {
      out[acc.id] = {
        account_id: acc.id,
        account_name: acc.label,
        harness: acc.harness,
        status: cr?.error === "container unreachable" ? "offline" : "error",
        error: cr?.error || "slot missing",
      };
    }
  }
  return out;
}

export default class UsageBar extends View {
  get accounts() { return this.accountRows; }
  set accounts(rows) {
    this.accountRows = rows;
    if (this.view === "settings") this.prepareSettingsAccountModels();
  }

  get snapshots() { return this.accountSnapshots; }
  set snapshots(snapshots) {
    this.accountSnapshots = snapshots;
    if (this.view === "settings" && this.settingsModelsUseSnapshots) this.prepareSettingsAccountModels();
  }

  prepareSettingsAccountModels() {
    // Both topology updates and returned quota snapshots enter here, outside
    // GPUI's draw callback. Even a closed API-key row only needs its counts.
    const previous = this.settingsAccountModels;
    const summaries = new Map();
    let usesSnapshots = false;
    for (const account of this.accountRows ?? []) {
      if (account.catalog_models == null) usesSnapshots = true;
      const snap = this.accountSnapshots?.[account.id];
      const models = catalogModelsForAccount(account, snap);
      const existing = previous?.get(account.id);
      if (existing?.account === account && existing.models === models) {
        summaries.set(account.id, existing);
      } else {
        summaries.set(account.id, { account, ...modelSelection(account, models) });
      }
    }
    this.settingsAccountModels = summaries;
    this.settingsModelsUseSnapshots = usesSnapshots;
  }

  init(_props, cx) {
    const p = props() ?? {};
    this.view = p.view ?? "bar";
    const machine = p.machine !== undefined ? p.machine
      : this.view === "space-policy" && p.space?.machine !== undefined ? p.space.machine
      : selectedMachine(spaces());
    this.target = poolMachine(machine);
    this.launchModes = p.launchModes ?? {};
    this.spaceStatus = p.spaceStatus ?? {};
    this.spaceIdPolicies = p.spaceIdPolicies === true;
    this.overlayId = p.overlay ?? null;
    this.modelsScrollHandle = null;
    this.refreshingModelCatalogs = new Set();
    this.autoModelCatalogAttempts = new Set();
    this.catalogPageIndex = 0;
    this.proxyListScrollHandle = null;

    if (this.view === "auth") {
      this.account = p.account ?? null;
      this.authPhase = "starting"; // "starting" | "awaiting_input" | "submitting" | "done" | "error"
      this.inputKind = defaultInputKindForHarness(this.account?.auth_provider || this.account?.harness);
      this.authUrl = "";
      this.userCode = "";
      this.authHint = "";
      this.authError = "";
      this.copied = false;
      this.inputValue = "";
      this.inputFocused = false;
      this.handle = cx.focus_handle();
      const placeholder =
        this.inputKind === "callback_url"
          ? "Paste http://localhost:1455/auth/callback?code=..."
          : this.inputKind === "api_key"
            ? "Paste API key (or JSON config)..."
            : this.inputKind === "device_code"
              ? "Optional: paste API key (or leave empty after browser approval)"
              : "Paste authorization code...";
      this.input = InputState.new({ placeholder });
      if (this.account?.auth_provider === "commandcode") this.input.set_masked(true);
      this.input.on("change", (_e, cx) => {
        this.inputValue = this.input.value();
        cx.notify();
      });
      this.input.on("submit", (_e, cx) => this.submitAuth(cx));
      this.input.on("focus", (_e, cx) => {
        this.inputFocused = true;
        cx.notify();
      });
      this.input.on("blur", (_e, cx) => {
        this.inputFocused = false;
        cx.notify();
      });

      if (!checking()) {
        this.startAuth(cx);
      }
      return;
    }

    if (this.view === "import") {
      this.targetAccount = p.targetAccount ?? null;
      this.harnesses = Array.isArray(p.harnesses) && p.harnesses.length > 0 ? p.harnesses : DEFAULT_HARNESSES;
      this.importHarness = this.targetAccount?.auth_provider || this.targetAccount?.harness || p.harness || "agy";
      this.importFilePath = "";
      this.importJson = "";
      this.importBusy = false;
      this.importError = "";
      this.pathFocused = false;
      this.jsonFocused = false;
      this.handle = cx.focus_handle();

      this.pathInput = InputState.new({
        placeholder: "Path to OAuth file (e.g. ~/Downloads/auth.json) or click Choose file…",
      });
      this.pathInput.on("change", (_e, cx) => {
        this.importFilePath = this.pathInput.value();
        cx.notify();
      });
      this.pathInput.on("focus", (_e, cx) => {
        this.pathFocused = true;
        cx.notify();
      });
      this.pathInput.on("blur", (_e, cx) => {
        this.pathFocused = false;
        cx.notify();
      });

      this.keyInput = InputState.new({ placeholder: "Paste Command Code API key or apiKey JSON" });
      this.keyInput.set_masked(true);
      this.jsonInput = TextareaState.new({
        placeholder: "Or paste OAuth JSON content here…",
        rows: 6,
      });
      this.jsonInput.on("change", (_e, cx) => {
        this.importJson = this.jsonInput.value();
        cx.notify();
      });
      this.jsonInput.on("focus", (_e, cx) => {
        this.jsonFocused = true;
        cx.notify();
      });
      this.jsonInput.on("blur", (_e, cx) => {
        this.jsonFocused = false;
        cx.notify();
      });
      return;
    }

    if (this.view === "profile-edit") {
      this.handle = cx.focus_handle();
      this.peProfile = p.profile ?? null;
      this.peTab = p.subTab || "general"; // "general" | "mcp" | "skills"
      this.peLoading = true;
      this.peBusy = false;
      this.peBusyLabel = "";
      this.peError = "";
      this.peNotice = "";
      this.peInspection = null;

      this.peNameValue = this.peProfile?.name || "";
      this.pePromptValue = this.peProfile?.system_prompt || "";
      this.peExtraROValue = Array.isArray(this.peProfile?.extra_ro_paths) ? this.peProfile.extra_ro_paths.join(", ") : "";
      this.peExtraRWValue = Array.isArray(this.peProfile?.extra_rw_paths) ? this.peProfile.extra_rw_paths.join(", ") : "";
      this.peAllowBrowser = Boolean(this.peProfile?.allow_browser);
      this.peNameFocused = false;
      this.pePromptFocused = false;
      this.peExtraROFocused = false;
      this.peExtraRWFocused = false;

      this.peNameInput = InputState.new({ placeholder: "Profile name (lowercase letters, digits, - or _)" });
      this.peNameInput.set_value(this.peNameValue);
      this.peNameInput.on("change", (_e, cx) => {
        this.peNameValue = this.peNameInput.value();
        cx.notify();
      });
      this.peNameInput.on("focus", (_e, cx) => { this.peNameFocused = true; cx.notify(); });
      this.peNameInput.on("blur", (_e, cx) => { this.peNameFocused = false; cx.notify(); });

      this.pePromptInput = TextareaState.new({ placeholder: "System prompt applied inside the harness…", rows: 8 });
      this.pePromptInput.set_value(this.pePromptValue);
      this.pePromptInput.on("change", (_e, cx) => {
        this.pePromptValue = this.pePromptInput.value();
        cx.notify();
      });
      this.pePromptInput.on("focus", (_e, cx) => { this.pePromptFocused = true; cx.notify(); });
      this.pePromptInput.on("blur", (_e, cx) => { this.pePromptFocused = false; cx.notify(); });

      this.peExtraROInput = InputState.new({ placeholder: "Optional extra read-only host paths (comma-separated)" });
      this.peExtraROInput.set_value(this.peExtraROValue);
      this.peExtraROInput.on("change", (_e, cx) => {
        this.peExtraROValue = this.peExtraROInput.value();
        cx.notify();
      });
      this.peExtraROInput.on("focus", (_e, cx) => { this.peExtraROFocused = true; cx.notify(); });
      this.peExtraROInput.on("blur", (_e, cx) => { this.peExtraROFocused = false; cx.notify(); });

      this.peExtraRWInput = InputState.new({ placeholder: "Optional extra read-write cache paths (comma-separated, e.g. ~/.cache/rea)" });
      this.peExtraRWInput.set_value(this.peExtraRWValue);
      this.peExtraRWInput.on("change", (_e, cx) => {
        this.peExtraRWValue = this.peExtraRWInput.value();
        cx.notify();
      });
      this.peExtraRWInput.on("focus", (_e, cx) => { this.peExtraRWFocused = true; cx.notify(); });
      this.peExtraRWInput.on("blur", (_e, cx) => { this.peExtraRWFocused = false; cx.notify(); });

      // MCP editor state
      this.peEditingMcpName = null; // string | "__new__" | null
      this.peMcpNameValue = "";
      this.peMcpJsonValue = "";
      this.peMcpNameFocused = false;
      this.peMcpJsonFocused = false;
      this.peConfirmDeleteMcp = null;
      this.peConfirmDeleteSkill = null;

      this.peMcpNameInput = InputState.new({ placeholder: "MCP server name (e.g. context7, hindsight, rea)" });
      this.peMcpNameInput.on("change", (_e, cx) => {
        this.peMcpNameValue = this.peMcpNameInput.value();
        cx.notify();
      });
      this.peMcpNameInput.on("focus", (_e, cx) => { this.peMcpNameFocused = true; cx.notify(); });
      this.peMcpNameInput.on("blur", (_e, cx) => { this.peMcpNameFocused = false; cx.notify(); });

      this.peMcpJsonInput = TextareaState.new({ placeholder: "{\n  \"command\": \"/usr/bin/node\",\n  \"args\": [\"...\"]\n}", rows: 10 });
      this.peMcpJsonInput.on("change", (_e, cx) => {
        this.peMcpJsonValue = this.peMcpJsonInput.value();
        cx.notify();
      });
      this.peMcpJsonInput.on("focus", (_e, cx) => { this.peMcpJsonFocused = true; cx.notify(); });
      this.peMcpJsonInput.on("blur", (_e, cx) => { this.peMcpJsonFocused = false; cx.notify(); });

      if (!checking()) {
        this.loadProfileInspection(cx);
      }
      return;
    }

    if (this.view === "space-policy") {
      this.handle = cx.focus_handle();
      this.spaceInfo = p.space ?? { id: "", name: "Space", folder: terminalFolders(activeSpace()).folder };
      this.workspace = null;
      this.policy = null;
      this.defaults = { account_strategy: "smallest_first", network_mode: "host", sandbox_proxy: "same_as_account" };
      this.profiles = [];
      this.accounts = [];
      this.proxies = [];
      this.containers = [];
      this.snapshots = {};
      this.spBusy = false;
      this.spLoading = true;
      this.spError = "";
      this.spFolderEditing = false;
      this.spFolderValue = "";
      this.legacyPolicyAvailable = false;
      this.spFolderBrowseRequest = 0;
      this.spFolderInput = InputState.new({ placeholder: "/absolute/path/on/this/machine" });
      this.spFolderInput.on("change", (_e, cx) => {
        this.spFolderValue = this.spFolderInput.value();
        cx.notify();
      });
      this.spFolderInput.on("submit", (_e, cx) => this.saveSpaceFolder(cx));
      this.spProfileProxyPickerId = null;
      this.spAPIKeyProviderFilters = Object.create(null);
      this.spAPIKeyProviderExpanded = Object.create(null);
      this.spExpandedAccountModelsId = null;
      this.spModelsFilter = "all";
      this.modelsScrollHandle = ScrollHandle.new();
      this.editingModelNoteKey = null; // `${acc.id}::${fid}`
      this.editingModelNoteTarget = null; // { harness, fid }
      this.modelNoteValue = "";
      this.modelNoteFocused = false;
      this.modelNoteInput = InputState.new({
        placeholder: "Personal note, private from JEV (e.g. Use ONLY for code review or small tasks)",
      });
      this.modelNoteInput.on("change", (_e, cx) => {
        this.modelNoteValue = this.modelNoteInput.value();
        cx.notify();
      });
      this.modelNoteInput.on("submit", (_e, cx) => this.saveSpaceModelNote(cx));
      this.modelNoteInput.on("focus", (_e, cx) => {
        this.modelNoteFocused = true;
        cx.notify();
      });
      this.modelNoteInput.on("blur", (_e, cx) => {
        this.modelNoteFocused = false;
        cx.notify();
      });

      if (!checking()) {
        this.loadSpacePolicy(cx);
      }
      return;
    }

    if (this.view === "model-info") {
      this.handle = cx.focus_handle();
      const account = p.account && typeof p.account === "object" ? p.account : null;
      const space = p.space && typeof p.space === "object" ? p.space : null;
      this.miAccount = account ? { id: String(account.id || ""), label: String(account.label || "") } : null;
      this.miHarness = String(p.harness || "");
      this.miModel = String(p.model || "");
      this.miModelName = String(p.modelName || "");
      this.miScope = p.scope === "space" ? "space" : "global";
      this.miSpace = space ? { id: String(space.id || ""), folder: String(space.folder || "") } : null;
      this.miCard = null;
      this.miLoading = false;
      this.miError = "";
      this.miRequest = 0;
      this.miSelectedOption = "";
      this.miFillInputs = {};
      this.miFillDraft = {};
      this.miFillBusy = false;
      this.miFillError = "";
      this.miFillRequest = 0;
      this.miFillOpen = false;
      this.miCopied = false;
      this.miCopyTimer = 0;
      if (!checking()) this.loadModelInfo(cx);
      return;
    }

    if (this.view === "settings") {
      this.handle = cx.focus_handle();
      this.settingsTab = p.tab || "accounts";
      this.globalRouterPanel = null;
      this.globalRouterPanelLoading = null;
      this.globalRouterPanelError = "";
      this.storagePanel = null;
      this.storagePanelLoading = null;
      this.storagePanelError = "";
      this.globalRouterStrictJev = p.globalRouterStrictJev === true;
      this.harnesses = Array.isArray(p.harnesses) && p.harnesses.length > 0
        ? p.harnesses
        : DEFAULT_HARNESSES;
      this.accounts = Array.isArray(p.accounts) ? p.accounts : [];
      this.containers = Array.isArray(p.containers) ? p.containers : [];
      this.proxies = Array.isArray(p.proxies) ? p.proxies : [];
      this.profiles = Array.isArray(p.profiles) ? p.profiles : [];
      this.orchestrators = Array.isArray(p.orchestrators) ? p.orchestrators : [];
      this.defaults = p.defaults ?? {
        account_strategy: "smallest_first",
        network_mode: "host",
        sandbox_proxy: "same_as_account",
      };
      this.systemTerminal = p.systemTerminal ?? { default: "", available: [] };
      this.defaultTerminalDirty = false;
      this.defaultTerminalDraft = String(this.defaults?.default_terminal || "").trim();
      this.defaultTerminalInput = InputState.new({
        placeholder: this.defaultTerminalPlaceholder(),
      });
      this.defaultTerminalInput.set_value(this.defaultTerminalDraft);
      this.defaultTerminalInput.on("change", (_e, cx) => {
        this.defaultTerminalDraft = this.defaultTerminalInput.value();
        this.defaultTerminalDirty = true;
        cx.notify();
      });
      this.defaultTerminalInput.on("submit", (_e, cx) => this.saveDefaultTerminal(cx));
      this.snapshots = p.snapshots ?? {};
      this.busy = false;
      this.busyLabel = "";
      this.settingsError = "";
      this.settingsReloading = false;
      this.poolMissing = Boolean(p.poolMissing);
      this.stagingPool = false;
      this.poolInstallError = "";
      this.confirmDeleteId = null;
      this.confirmDeleteProfileId = null;
      this.copiedErrorId = null;
      this.expandedAccountModelsId = null;
      this.settingsModelSearch = InputState.new({ placeholder: "Find a model…" });
      this.settingsModelSearch.on("change", (_e, cx) => {
        this.catalogPageIndex = 0;
        this.modelsScrollHandle?.scroll_to_item(0);
        cx.notify();
      });
      this.editingModelNoteKey = null;
      this.editingModelNoteTarget = null;
      this.modelNoteValue = "";
      this.modelNoteFocused = false;
      this.modelNoteInput = InputState.new({
        placeholder: "Personal note, private from JEV (e.g. Use ONLY for code review or complex tasks)",
      });
      this.modelNoteInput.on("change", (_e, cx) => {
        this.modelNoteValue = this.modelNoteInput.value();
        cx.notify();
      });
      this.modelNoteInput.on("submit", (_e, cx) => this.saveGlobalModelNote(cx));
      this.modelNoteInput.on("focus", (_e, cx) => {
        this.modelNoteFocused = true;
        cx.notify();
      });
      this.modelNoteInput.on("blur", (_e, cx) => {
        this.modelNoteFocused = false;
        cx.notify();
      });

      // JEV Smart Router tab state
      this.jevStatus = null;
      this.jevPromptFocus = "";
      this.jevPromptError = "";
      this.jevPromptSaved = { profile: "", model: "" };
      this.jevPromptDraft = { profile: "", model: "" };
      this.jevPromptDirty = { profile: false, model: false };
      this.jevProfilePromptInput = TextareaState.new({ placeholder: "Optional profile and harness guidance…", rows: 4 });
      this.jevModelPromptInput = TextareaState.new({ placeholder: "Optional model and effort guidance…", rows: 4 });
      for (const [key, input] of [["profile", this.jevProfilePromptInput], ["model", this.jevModelPromptInput]]) {
        input.on("focus", (_e, cx) => { this.jevPromptFocus = key; cx.notify(); });
        input.on("blur", (_e, cx) => { if (this.jevPromptFocus === key) this.jevPromptFocus = ""; cx.notify(); });
        input.on("change", (_e, cx) => {
          this.jevPromptError = "";
          this.jevPromptDraft[key] = input.value();
          this.jevPromptDirty[key] = this.jevPromptDraft[key] !== this.jevPromptSaved[key];
          cx.notify();
        });
      }
      this.reconcileJevPromptDefaults(this.defaults);
      this.jevStatusSeq = 0;
      this.jevTesting = false;
      this.jevTestSeq = 0;
      this.jevTestResult = null;
      this.jevError = "";
      this.jevNotice = "";
      this.jevCardTesting = false;
      this.jevCardTestSeq = 0;
      this.jevCardTestResult = null;
      this.jevCardError = "";
      this.jevCardNotice = "";
      const jevStatusText = (status, firstEntry, providers) => {
        const version = status.revision == null ? "" : ` · v${status.revision}`;
        if (status.kind === "saving") return "Saving model priority…";
        if (status.kind === "error" || status.revision == null) {
          return status.kind === "error" ? "Model priority unavailable" : "Loading model priority…";
        }
        if (!firstEntry) return `No available enabled model${version}`;
        const prov = providers.find((p) => p.id === firstEntry.provider);
        const provName = prov?.label || firstEntry.provider;
        const modelName = prov?.models.find((m) => m.id === firstEntry.model)?.name || firstEntry.model;
        return `First available: ${provName} · ${modelName}${version}`;
      };
      this.jevRouterPriority = new ModelPriority(this.target, "", { jevScope: "router" });
      this.jevRouterPanel = new PriorityPanel(
        this.jevRouterPriority,
        () => !this.busy && !this.jevTesting && !this.jevCardTesting && !this.target.machine &&
          this.settingsTab === "jev" && selectedMachine(spaces()) === this.target.machine,
        renderPriorityProviderBadge,
        {
          idPrefix: "jev-router",
          title: "JEV Router model priority",
          subtitle: "Drag to reorder. The first enabled model with credentials runs first.",
          showEffort: false,
          allowManualModel: false,
          onRefreshCatalog: (cx) => this.refreshJevPriority(cx, "router", { refreshCatalog: true }),
          onSaved: (cx) => this.refreshJevStatus(cx),
          noCredentialsText: "No enabled model has available provider credentials.",
          footerNote: "Saved immediately",
          statusText: jevStatusText,
          onBeforeSave: () => {
            ++this.jevTestSeq;
            this.jevTestResult = null;
            this.jevNotice = "";
            this.jevError = "";
          },
        },
      );
      this.jevCardsPriority = new ModelPriority(this.target, "", { jevScope: "cards" });
      this.jevCardsPanel = new PriorityPanel(
        this.jevCardsPriority,
        () => !this.busy && !this.jevTesting && !this.jevCardTesting && !this.target.machine &&
          this.settingsTab === "credentials" && selectedMachine(spaces()) === this.target.machine,
        renderPriorityProviderBadge,
        {
          idPrefix: "jev-cards",
          title: "Model priority",
          subtitle: "Drag to reorder. The first enabled model with credentials runs first.",
          showEffort: false,
          allowManualModel: false,
          onRefreshCatalog: (cx) => this.refreshJevPriority(cx, "cards", { refreshCatalog: true }),
          onSaved: (cx) => {
            this.refreshJevStatus(cx);
          },
          noCredentialsText: "No enabled model has available provider credentials.",
          footerNote: "Saved immediately",
          statusText: jevStatusText,
          onBeforeSave: () => {
            ++this.jevCardTestSeq;
            this.jevCardTestResult = null;
            this.jevCardNotice = "";
            this.jevCardError = "";
          },
        },
      );
      this.jevOpencodeKeyValue = "";
      this.jevOpencodeKeyFocused = false;
      this.jevOpencodeKeyInput = InputState.new({
        placeholder: "Optional OpenCode Zen/Go API key (leave empty to auto-use connected account)",
      });
      this.jevOpencodeKeyInput.on("change", (_e, cx) => {
        this.jevOpencodeKeyValue = this.jevOpencodeKeyInput.value();
        cx.notify();
      });
      this.jevOpencodeKeyInput.on("submit", (_e, cx) => this.saveJevOpencodeKey(cx));
      this.jevOpencodeKeyInput.on("focus", (_e, cx) => {
        this.jevOpencodeKeyFocused = true;
        cx.notify();
      });
      this.jevOpencodeKeyInput.on("blur", (_e, cx) => {
        this.jevOpencodeKeyFocused = false;
        cx.notify();
      });

      // Model knowledge sources: the status reply owns the counts, while
      // commands that return a cards object replace it only when still current.
      this.jevCards = null;
      this.jevCardsKnown = false;
      this.jevCardsLoadFailed = false;
      this.jevCardsDataSeq = 0;
      this.jevCardsAction = 0;
      this.jevCardsBusy = false;
      this.jevCardsError = "";
      this.jevCardsNotice = "";
      this.jevAliases = [];
      this.jevAliasesLoaded = false;
      this.jevAliasesLoading = false;
      this.jevAliasesError = "";
      this.jevAliasesWarning = "";
      this.jevAliasesSeq = 0;
      this.jevAliasFilter = "JEV";
      this.jevAliasSearch = InputState.new({ placeholder: "Search models…" });
      this.jevAliasSearch.on("change", (_e, cx) => cx.notify());
      this.jevCardsKeyInputs = Object.create(null);
      this.jevCardsKeyFocused = Object.create(null);
      for (const id of JEV_CARD_KEY_SOURCES) {
        const input = InputState.new({
          placeholder: `Paste ${jevCardSourceLabel(id)} API key`,
        });
        if (typeof input.set_masked === "function") input.set_masked(true);
        input.on("submit", (_e, cx) => this.saveJevCardsKey(cx, id));
        input.on("focus", (_e, cx) => {
          this.jevCardsKeyFocused[id] = true;
          cx.notify();
        });
        input.on("blur", (_e, cx) => {
          this.jevCardsKeyFocused[id] = false;
          cx.notify();
        });
        this.jevCardsKeyInputs[id] = input;
      }

      this.checkingProxyIds = new Set();
      this.settingsModelsFilter = "all";
      this.modelsScrollHandle = ScrollHandle.new();
      this.proxyListScrollHandle = ScrollHandle.new();
      this.proxyPickerAccountId = null;
      this.proxyPoolCollapsed = false;
      this.proxyInputValue = "";
      this.proxyInputFocused = false;
      this.proxyError = "";
      this.addingProxy = false;
      this.proxyInput = InputState.new({
        placeholder: "socks5://[user:pass@]host:port  or  host:port[:user:pass]",
      });
      this.proxyInput.on("change", (_e, cx) => {
        this.proxyInputValue = this.proxyInput.value();
        cx.notify();
      });
      this.proxyInput.on("submit", (_e, cx) => this.addProxy(cx));
      this.proxyInput.on("focus", (_e, cx) => {
        this.proxyInputFocused = true;
        cx.notify();
      });
      this.proxyInput.on("blur", (_e, cx) => {
        this.proxyInputFocused = false;
        cx.notify();
      });

      this.editingProxyId = null;
      this.savingProxyEdit = false;
      this.proxyEditUrlValue = "";
      this.proxyEditLabelValue = "";
      this.proxyEditUrlFocused = false;
      this.proxyEditLabelFocused = false;
      this.proxyEditNotice = "";
      this.proxyEditUrlInput = InputState.new({
        placeholder: "socks5://[user:pass@]host:port  or  host:port[:user:pass]",
      });
      this.proxyEditUrlInput.on("change", (_e, cx) => {
        this.proxyEditUrlValue = this.proxyEditUrlInput.value();
        cx.notify();
      });
      this.proxyEditUrlInput.on("submit", (_e, cx) => this.saveEditProxy(cx));
      this.proxyEditUrlInput.on("focus", (_e, cx) => {
        this.proxyEditUrlFocused = true;
        cx.notify();
      });
      this.proxyEditUrlInput.on("blur", (_e, cx) => {
        this.proxyEditUrlFocused = false;
        cx.notify();
      });
      this.proxyEditLabelInput = InputState.new({
        placeholder: "Optional label (e.g. NL Fast)",
      });
      this.proxyEditLabelInput.on("change", (_e, cx) => {
        this.proxyEditLabelValue = this.proxyEditLabelInput.value();
        cx.notify();
      });
      this.proxyEditLabelInput.on("submit", (_e, cx) => this.saveEditProxy(cx));
      this.proxyEditLabelInput.on("focus", (_e, cx) => {
        this.proxyEditLabelFocused = true;
        cx.notify();
      });
      this.proxyEditLabelInput.on("blur", (_e, cx) => {
        this.proxyEditLabelFocused = false;
        cx.notify();
      });

      this.addingProfileHarness = null;
      this.editingProfile = null;
      this.profileHarnessFilter = "all";
      this.profileNameValue = "";

      // Hindsight & opencode-router tab state
      this.hsBusy = false;
      this.hsBusyLabel = "";
      this.hsError = "";
      this.hsNotice = "";
      this.hsContainerStatus = null; // { compose_file, env_file, router_container, hindsight_container }
      this.hsHealthOk = false;
      this.hsPriority = new ModelPriority(this.target, OPENCODE_ROUTER_URL);
      this.hsPanel = new PriorityPanel(
        this.hsPriority,
        () => !this.hsBusy && !this.apiKeyBusy &&
          this.settingsTab === "hindsight" && selectedMachine(spaces()) === this.target.machine,
        renderPriorityProviderBadge,
      );
      this.hsRefreshing = false;
      this.hsShowStats = false;
      this.hsTestResult = null;
      this.extraAPIKeyProviders = [];
      this.apiKeyConfigs = Object.create(null);
      this.apiKeyErrors = Object.create(null);
      this.apiKeyDiscoveryWarning = "";
      this.customAPIModelDiscovery = false;
      this.apiKeyBusy = false;
      this.apiKeyRefresh = 0;
      this.apiKeyForms = {};
      this.customAPIProviderName = InputState.new({ placeholder: "Provider name" });
      this.customAPIProviderBaseURL = InputState.new({ placeholder: "Base URL (e.g. https://api.example.com/v1)" });
      this.editingAPIProviderId = null;
      this.confirmDeleteAPIProviderId = null;
      this.editAPIProviderNameFocused = false;
      this.editAPIProviderBaseURLFocused = false;
      this.editAPIProviderName = InputState.new({ placeholder: "Provider name" });
      this.editAPIProviderName.on("submit", (_e, cx) => this.saveAPIProviderEdit(cx));
      this.editAPIProviderName.on("focus", (_e, cx) => {
        this.editAPIProviderNameFocused = true;
        cx.notify();
      });
      this.editAPIProviderName.on("blur", (_e, cx) => {
        this.editAPIProviderNameFocused = false;
        cx.notify();
      });
      this.editAPIProviderBaseURL = InputState.new({ placeholder: "Base URL (e.g. https://api.example.com/v1)" });
      this.editAPIProviderBaseURL.on("submit", (_e, cx) => this.saveAPIProviderEdit(cx));
      this.editAPIProviderBaseURL.on("focus", (_e, cx) => {
        this.editAPIProviderBaseURLFocused = true;
        cx.notify();
      });
      this.editAPIProviderBaseURL.on("blur", (_e, cx) => {
        this.editAPIProviderBaseURLFocused = false;
        cx.notify();
      });
      this.customAPIModelInputs = new Map();
      this.ensureAPIModelInput("openrouter");
      this.apiKeyProxyPickerId = null;
      this.apiKeyConfirmDeleteId = null;
      this.apiKeyPoolFilters = Object.create(null);
      this.apiKeyCardExpanded = Object.create(null);
      this.apiKeyAddMenus = Object.create(null);
      this.editingAPIKeyNote = null;
      this.apiKeyNoteFocused = false;
      this.apiKeyNoteInput = InputState.new({ placeholder: "Email, phone number, or any note…" });
      this.apiKeyNoteInput.on("submit", (_e, cx) => this.saveAPIKeyNote(cx));
      this.apiKeyNoteInput.on("focus", (_e, cx) => {
        this.apiKeyNoteFocused = true;
        cx.notify();
      });
      this.apiKeyNoteInput.on("blur", (_e, cx) => {
        this.apiKeyNoteFocused = false;
        cx.notify();
      });
      this.editingQuotaProjectId = null;
      this.quotaProjectInput = InputState.new({ placeholder: "Google project alias" });
      this.quotaProjectInput.on("submit", (_e, cx) => {
        const key = this.apiKeyConfigs[GOOGLE_STUDIO]?.keys?.find((item) => item.id === this.editingQuotaProjectId);
        if (key) this.saveQuotaProject(cx, key);
      });
      this.copyingAPIKeyId = null;
      this.copiedAPIKeyId = null;
      for (const [provider, label] of [["openrouter", "OpenRouter"], ["typesafe", "TypeSafe"]]) {
        for (const scope of ["shared", "override"]) this.ensureAPIKeyForm(provider, scope, label);
      }
      this.profilePromptValue = "";
      this.profileNameFocused = false;
      this.profilePromptFocused = false;
      this.profileError = "";
      this.profileAccountChoice = {};
      this.profileAccPickerId = null;
      this.profileAccSearchFocused = false;
      this.profileAccSearch = InputState.new({ placeholder: "Search account / provider…" });
      this.profileAccSearch.on("change", (_e, cx) => cx.notify());
      this.profileAccSearch.on("focus", (_e, cx) => {
        this.profileAccSearchFocused = true;
        cx.notify();
      });
      this.profileAccSearch.on("blur", (_e, cx) => {
        this.profileAccSearchFocused = false;
        cx.notify();
      });
      this.profileHostPickerId = null;
      this.profileHostSearchFocused = false;
      this.profileHostSearch = InputState.new({ placeholder: "Search account / provider…" });
      this.profileHostSearch.on("change", (_e, cx) => cx.notify());
      this.profileHostSearch.on("focus", (_e, cx) => {
        this.profileHostSearchFocused = true;
        cx.notify();
      });
      this.profileHostSearch.on("blur", (_e, cx) => {
        this.profileHostSearchFocused = false;
        cx.notify();
      });
      this.profileProxyPickerId = null;
      this.profileNameInput = InputState.new({
        placeholder: "Profile name (e.g. developer, reviewer)",
      });
      this.profileNameInput.on("change", (_e, cx) => {
        this.profileNameValue = this.profileNameInput.value();
        cx.notify();
      });
      this.profileNameInput.on("submit", (_e, cx) => this.submitProfileForm(cx));
      this.profileNameInput.on("focus", (_e, cx) => {
        this.profileNameFocused = true;
        cx.notify();
      });
      this.profileNameInput.on("blur", (_e, cx) => {
        this.profileNameFocused = false;
        cx.notify();
      });
      this.profilePromptInput = TextareaState.new({
        placeholder: "System prompt applied inside the harness (optional)…",
        rows: 4,
      });
      this.profilePromptInput.on("change", (_e, cx) => {
        this.profilePromptValue = this.profilePromptInput.value();
        cx.notify();
      });
      this.profilePromptInput.on("focus", (_e, cx) => {
        this.profilePromptFocused = true;
        cx.notify();
      });
      this.profilePromptInput.on("blur", (_e, cx) => {
        this.profilePromptFocused = false;
        cx.notify();
      });

      if (!checking()) {
        this.reloadSettings(cx, false);
        if (!this.poolMissing) {
          this.refreshAPIKeyConfigs(cx);
          this.refreshHindsightStatus(cx);
          this.refreshJevStatus(cx);
          if (this.settingsTab === "jev") this.refreshJevPriority(cx, "router");
          if (this.settingsTab === "credentials") {
            this.refreshJevPriority(cx, "cards");
            this.refreshJevAliases(cx);
          }
          if (this.settingsTab === "router") this.loadGlobalRouter(cx);
          if (this.settingsTab === "storage") this.loadStoragePanel(cx);
          if (this.settingsTab === "accounts") this.loadGlobalRouterStrictStatus(cx);
        }
        cx.timer.every(5000, (cx) => {
          if (
            window()?.visible === false ||
            this.busy ||
            this.hsBusy ||
            this.storagePanel?.cleaning ||
            this.jevTesting ||
            this.jevCardTesting ||
            this.jevRouterPriority?.saving ||
            this.jevCardsPriority?.saving ||
            this.apiKeyBusy ||
            this.editingAPIProviderId ||
            this.editAPIProviderNameFocused ||
            this.editAPIProviderBaseURLFocused ||
            this.confirmDeleteAPIProviderId ||
            this.apiKeyNoteFocused ||
            this.editingQuotaProjectId ||
            this.modelNoteFocused ||
            this.profileNameFocused ||
            this.profilePromptFocused ||
            this.profileAccSearchFocused ||
            this.profileHostSearchFocused ||
            this.proxyInputFocused ||
            Object.values(this.apiKeyForms).some((form) => form.focused) ||
            this.jevOpencodeKeyFocused ||
            this.jevCardsBusy ||
            Object.values(this.jevCardsKeyFocused ?? {}).some(Boolean) ||
            this.addHarnessMenu ||
            this.proxyPickerAccountId ||
            this.editingProxyId ||
            this.savingProxyEdit ||
            this.profileAccPickerId ||
            this.profileHostPickerId ||
            this.profileProxyPickerId ||
            this.apiKeyProxyPickerId ||
            Object.values(this.apiKeyAddMenus).some(Boolean) ||
            this.addingProfileHarness ||
            this.editingProfile
          ) {
            return;
          }
          if (this.poolMissing) {
            this.reloadSettings(cx, false, { background: true });
          } else if (this.settingsTab === "hindsight") {
            this.refreshHindsightStatus(cx);
          } else if (this.settingsTab === "jev" || this.settingsTab === "credentials") {
            this.refreshJevStatus(cx);
          } else {
            this.reloadSettings(cx, false, { background: true });
          }
        });
      }
      return;
    }

    if (this.view === "orchestrator-launcher") {
      this.handle = cx.focus_handle();
      this.harnesses = Array.isArray(p.harnesses) && p.harnesses.length > 0 ? p.harnesses : DEFAULT_HARNESSES;
      this.accounts = Array.isArray(p.accounts) ? p.accounts : [];
      this.containers = Array.isArray(p.containers) ? p.containers : [];
      this.proxies = Array.isArray(p.proxies) ? p.proxies : [];
      this.profiles = Array.isArray(p.profiles) ? p.profiles : [];
      this.orchestrators = Array.isArray(p.orchestrators) ? p.orchestrators : [];
      this.defaults = p.defaults ?? {
        account_strategy: "smallest_first",
        network_mode: "host",
        sandbox_proxy: "same_as_account",
      };
      this.systemTerminal = p.systemTerminal ?? { default: "", available: [] };
      this.snapshots = p.snapshots ?? {};
      this.orchLoading = false;
      this.orchError = "";
      this.orchAccountSearch = InputState.new({ placeholder: "Filter Global Router models, accounts / providers…" });
      this.orchAccountSearch.on("change", (_e, cx) => cx.notify());
      this.workerHistoryOpen = false;
      this.workerHistoryLoading = false;
      this.workerHistoryLoaded = false;
      this.workerHistoryError = "";
      this.workerHistorySessions = [];
      this.workerHistoryProfiles = [];
      this.workerHistoryTotal = 0;
      this.workerHistoryUnassigned = false;
      this.workerHistoryUnassignedTotal = 0;
      this.workerHistoryProfile = "";
      this.workerHistoryProfilePickerOpen = false;
      this.workerHistoryDetailsId = "";
      this.workerHistoryDetails = null;
      this.workerHistoryDetailsLoading = false;
      this.workerHistoryLaunchingId = "";
      this.workerHistoryRequest = 0;
      this.workerHistoryDetailsRequest = 0;
      this.workerHistoryContextKey = null;
      if (!checking()) {
        this.reloadOrchestratorLauncher(cx);
      }
      return;
    }

    if (this.view === "limits") {
      this.handle = cx.focus_handle();
      this.harnesses = Array.isArray(p.harnesses) && p.harnesses.length > 0 ? p.harnesses : DEFAULT_HARNESSES;
      this.accounts = Array.isArray(p.accounts) ? p.accounts : [];
      this.containers = Array.isArray(p.containers) ? p.containers : [];
      this.proxies = Array.isArray(p.proxies) ? p.proxies : [];
      this.profiles = Array.isArray(p.profiles) ? p.profiles : [];
      this.orchestrators = Array.isArray(p.orchestrators) ? p.orchestrators : [];
      this.defaults = p.defaults ?? {
        account_strategy: "smallest_first",
        network_mode: "host",
        sandbox_proxy: "same_as_account",
      };
      this.snapshots = p.snapshots ?? {};
      this.limitsRefreshing = false;
      this.limitsError = "";
      this.limitsExpandedAccountModelsId = null;
      this.limitsModelsFilter = "all";
      this.modelsScrollHandle = ScrollHandle.new();
      this.copiedModelId = null;
      this.busy = false;
      this.busyLabel = "";
      this.settingsError = "";

      if (!checking()) {
        this.reloadLimits(cx, false);
        cx.timer.every(10000, (cx) => {
          if (window()?.visible === false || this.limitsRefreshing || this.busy) return;
          this.reloadLimits(cx, false, { background: true });
        });
      }
      return;
    }

    if (this.view === "popup") {
      this.account = p.account ?? null;
      this.snapshot = p.snapshot ?? {
        account_id: this.account?.id ?? "",
        account_name: this.account?.label ?? "",
        harness: this.account?.harness ?? "",
        status: "loading",
      };
      this.pollMs = Number(p.pollMs) >= 3000 ? Number(p.pollMs) : 10000;
      this.refreshing = false;
      this.popupBusy = false;
      this.popupTab = "limits"; // "limits" | "models"
      this.popupModelsFilter = "all"; // "all" | "free"
      this.copiedModelId = null;
      if (!checking()) {
        if (!p.snapshot) this.refreshPopup(cx, false);
        cx.timer.every(this.pollMs, (cx) => {
          if (window()?.visible === false) return;
          this.refreshPopup(cx, false);
        });
      }
      return;
    }

    // Main footer bar
    this.pollMs = Number(p.pollMs) >= 3000 ? Number(p.pollMs) : 10000;
    this.resetBarData();
    this.barScrollHandle = ScrollHandle.new();
    this.barLastOverflow = false;
    this.barLastViewW = 0;

    if (checking()) return;

    // Keep the existing local startup repair. Merely opening a remote Space
    // should read its Pool, not change its containers.
    this.bootAndRefresh(cx);

    cx.timer.every(250, (cx) => {
      if (window()?.visible !== false) this.followSelectedMachine(cx);
    });
    cx.timer.every(this.pollMs, (cx) => {
      if (window()?.visible === false || this.followSelectedMachine(cx)) return;
      this.refreshAll(cx, false, Boolean(this.target.machine));
    });
    this.scheduleModelCardsAutoRefresh(cx);

    cx.spawn(async (cx) => {
      for (;;) {
        const cmd = await nextCommand();
        this.followSelectedMachine(cx);
        if (cmd === "sync") {
          await this.doRefreshAll(cx, false, true);
        } else if (cmd === "refresh") {
          await this.doRefreshAll(cx, true, true, this.target.machine === null);
        } else if (cmd === "settings") {
          this.openSettingsDialog("accounts");
        } else if (cmd === "settings-sync") {
          this.openSettingsDialog("sync");
        } else if (cmd === "limits") {
          this.openLimitsDialog();
        } else if (cmd === "profiles") {
          this.openSettingsDialog("profiles");
        } else if (cmd === "orchestrator") {
          this.openOrchestratorLauncher();
        } else if (cmd === "import") {
          this.openImportDialog({ harness: "agy" });
        }
      }
    });
  }

  resetBarData() {
    this.harnesses = DEFAULT_HARNESSES;
    this.launchModes = {};
    this.spaceStatus = {};
    this.spaceIdPolicies = false;
    this.accounts = [];
    this.containers = [];
    this.proxies = [];
    this.profiles = [];
    this.orchestrators = [];
    this.defaults = {
      account_strategy: "smallest_first",
      network_mode: "host",
      sandbox_proxy: "same_as_account",
    };
    this.systemTerminal = { default: "", available: [] };
    this.snapshots = {};
    this.poolError = "";
    this.poolMissing = false;
    this.loadedPool = false;
    this.refreshing = false;
    this.barRefreshVisible = false;
    this.refreshStartedAt = 0;
    this.barRefresh = null;
    this.barScrollIndex = 0;
    this.supportsModelCards = false;
    this.modelCardsRefreshing = false;
    this.modelCardsLastRefreshAt = 0;
  }

  followSelectedMachine(cx) {
    const machine = selectedMachine(spaces());
    if (machine === this.target.machine) return false;
    this.target = poolMachine(machine);
    if (this.view === "settings") {
      this.jevPromptFocus = "";
      this.jevPromptError = "";
      this.reconcileJevPromptDefaults({ jev_config: {} }, true);
    }
    this.jevRouterPanel?.cancelDrag(cx);
    this.jevCardsPanel?.cancelDrag(cx);
    this.jevRouterPriority?.setTarget(this.target);
    this.jevCardsPriority?.setTarget(this.target);
    this.globalRouterPanel?.setTarget(this.target);
    this.resetBarData();
    cx.notify();
    this.refreshAll(cx, false, true);
    if (this.view === "settings" && this.settingsTab === "router") this.loadGlobalRouter(cx);
    return true;
  }

  async close() {
    if (this.view === "model-info") {
      ++this.miRequest;
      ++this.miFillRequest;
      this.resetModelInfoFill();
    }
    this.spFolderBrowseRequest = (this.spFolderBrowseRequest ?? 0) + 1;
    this.hsPanel?.close();
    this.jevRouterPanel?.close();
    this.jevCardsPanel?.close();
    this.globalRouterPanel?.close();
    if (this.barScrollHandle) {
      try {
        this.barScrollHandle.release();
      } catch (_e) {}
    }
    if (this.modelsScrollHandle) {
      try {
        this.modelsScrollHandle.release();
      } catch (_e) {}
    }
    if (this.proxyListScrollHandle) {
      try {
        this.proxyListScrollHandle.release();
      } catch (_e) {}
    }
    if (this.input) {
      try {
        this.input.release();
      } catch (_e) {}
    }
    if (this.pathInput) {
      try {
        this.pathInput.release();
      } catch (_e) {}
    }
    this.keyInput?.release();
    if (this.jsonInput) {
      try {
        this.jsonInput.release();
      } catch (_e) {}
    }
    if (this.proxyInput) {
      try {
        this.proxyInput.release();
      } catch (_e) {}
    }
    if (this.proxyEditUrlInput) {
      try {
        this.proxyEditUrlInput.release();
      } catch (_e) {}
    }
    if (this.proxyEditLabelInput) {
      try {
        this.proxyEditLabelInput.release();
      } catch (_e) {}
    }
    if (this.profileNameInput) {
      try {
        this.profileNameInput.release();
      } catch (_e) {}
    }
    if (this.profilePromptInput) {
      try {
        this.profilePromptInput.release();
      } catch (_e) {}
    }
    for (const form of Object.values(this.apiKeyForms ?? {})) {
      try {
        form.input.release();
      } catch (_e) {}
    }
    if (this.jevOpencodeKeyInput) {
      try {
        this.jevOpencodeKeyInput.release();
      } catch (_e) {}
    }
    for (const input of Object.values(this.jevCardsKeyInputs ?? {})) {
      try {
        input.release();
      } catch (_e) {}
    }
    for (const st of [
      this.apiKeyNoteInput,
      this.quotaProjectInput,
      this.customAPIProviderName,
      this.customAPIProviderBaseURL,
      ...(this.customAPIModelInputs?.values() ?? []),
      this.modelNoteInput,
      this.settingsModelSearch,
      this.peNameInput,
      this.pePromptInput,
      this.peExtraROInput,
      this.peExtraRWInput,
      this.peMcpNameInput,
      this.peMcpJsonInput,
      this.orchAccountSearch,
      this.profileAccSearch,
      this.profileHostSearch,
    ]) {
      if (st) {
        try {
          st.release();
        } catch (_e) {}
      }
    }
    if (
      this.view === "auth" &&
      !this.target.machine &&
      (this.authPhase === "starting" || this.authPhase === "awaiting_input") &&
      this.account?.base_url
    ) {
      try {
        await fetch(`${this.account.base_url}/auth/cancel`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            account_id: this.account.id,
            harness: this.account.harness,
          }),
        });
      } catch (_e) {}
    }
  }

  openLimitsDialog() {
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      width: 0.75,
      height: 0.75,
      props: {
        view: "limits",
        machine: this.target.machine,
        harnesses: this.harnesses,
        accounts: this.accounts,
        containers: this.containers,
        proxies: this.proxies,
        profiles: this.profiles,
        orchestrators: this.orchestrators,
        defaults: this.defaults,
        snapshots: this.snapshots,
      },
    });
  }

  openOrchestratorLauncher() {
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      width: 0.75,
      height: 0.75,
      props: {
        view: "orchestrator-launcher",
        machine: this.target.machine,
        launchModes: this.launchModes,
        spaceStatus: this.spaceStatus,
        spaceIdPolicies: this.spaceIdPolicies,
        harnesses: this.harnesses,
        accounts: this.accounts,
        containers: this.containers,
        proxies: this.proxies,
        profiles: this.profiles,
        orchestrators: this.orchestrators,
        defaults: this.defaults,
        systemTerminal: this.systemTerminal,
        snapshots: this.snapshots,
      },
    });
  }

  reloadOrchestratorLauncher(cx) {
    if (this.orchLoading) return;
    this.orchLoading = true;
    this.orchError = "";
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["status"]);
        this.applyPoolTopology(st, ...this.poolRows(st));
        try {
          const space = activeSpace();
          const { folder } = this.spaceFolders(space);
          const grArgs = ["global-router", "status"];
          if (folder) grArgs.push("--space", folder);
          if (space?.id) grArgs.push(`--space-id=${space.id}`);
          const gr = await this.target.pool(grArgs);
          if (gr && typeof gr === "object" && gr.config) this.orchGlobalRouter = gr;
        } catch (_grErr) {
          // Optional on older Pool binaries.
        }
        this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false, this.extraAPIKeyProviders);
      } catch (err) {
        this.orchError = String(err?.message || err);
      } finally {
        this.orchLoading = false;
        cx.notify();
      }
    });
  }

  orchestratorGlobalRouterModels(harness) {
    const gr = this.orchGlobalRouter;
    const models = gr?.config?.models;
    if (!Array.isArray(models) || !models.length) return [];
    const targetHarness = String(harness || "").toLowerCase();
    const space = activeSpace();
    const spacePolicy = space?.id && this.spaceIdPolicies
      ? this.spaceStatus?.[`id:${space.id}`]
      : this.spaceStatus?.[this.spaceFolders(space).folder];
    const overrides = spacePolicy?.effective_global_router_overrides ?? {};
    const statusMap = gr.model_status ?? {};
    const out = [];
    for (const m of models) {
      const enabled = Object.hasOwn(overrides, m.id) ? Boolean(overrides[m.id]) : m.enabled !== false;
      if (!enabled) continue;
      if (targetHarness === "opencode") {
        if (m.kind !== "api_pool") continue;
        out.push({
          id: m.id,
          name: m.name || m.id,
          launchModel: `herdr-pool/${m.id}`,
          status: statusMap[m.id] ?? null,
        });
      } else {
        if (m.kind !== "native") continue;
        const matchesHarness = (m.routes ?? []).some((r) =>
          r.enabled !== false && String(r.harness || r.provider || "").toLowerCase() === targetHarness
        );
        if (!matchesHarness) continue;
        out.push({
          id: m.id,
          name: m.name || m.id,
          launchModel: m.id,
          status: statusMap[m.id] ?? null,
        });
      }
    }
    out.sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: "base", numeric: true }));
    return out;
  }

  workerHistoryContext() {
    const space = activeSpace();
    const machine = space?.machine ?? null;
    const { folder } = this.spaceFolders(space);
    return { machine, space, folder, key: JSON.stringify([machine, space?.id ?? "", folder]) };
  }

  spaceFolders(space) {
    if (space?.id && this.spaceIdPolicies && (space.machine ?? null) === this.target.machine) {
      const saved = this.spaceStatus?.[`id:${space.id}`]?.folder;
      if (typeof saved === "string" && saved) return { folder: saved, cwd: saved };
    }
    return terminalFolders(space);
  }

  resetWorkerHistoryResults({ resetScope = false, resetFilter = false } = {}) {
    this.workerHistoryRequest++;
    this.workerHistoryDetailsRequest++;
    this.workerHistoryLoading = false;
    this.workerHistoryLoaded = false;
    this.workerHistoryError = "";
    this.workerHistorySessions = [];
    this.workerHistoryProfiles = [];
    this.workerHistoryTotal = 0;
    this.workerHistoryProfilePickerOpen = false;
    this.workerHistoryDetailsId = "";
    this.workerHistoryDetails = null;
    this.workerHistoryDetailsLoading = false;
    this.workerHistoryLaunchingId = "";
    if (resetFilter) this.workerHistoryProfile = "";
    if (resetScope) {
      this.workerHistoryUnassigned = false;
      this.workerHistoryUnassignedTotal = 0;
    }
  }

  syncWorkerHistoryContext(context = this.workerHistoryContext()) {
    if (this.workerHistoryContextKey === null) {
      this.workerHistoryContextKey = context.key;
      return;
    }
    if (this.workerHistoryContextKey === context.key) return;
    this.workerHistoryContextKey = context.key;
    this.workerHistoryOpen = false;
    this.resetWorkerHistoryResults({ resetScope: true, resetFilter: true });
  }

  workerHistoryContextIsCurrent(context) {
    const current = this.workerHistoryContext();
    return context.key === current.key && context.machine === this.target.machine &&
      current.machine === this.target.machine && this.workerHistoryContextKey === context.key;
  }

  workerHistoryEventIsCurrent(contextKey, request = null) {
    const context = this.workerHistoryContext();
    return contextKey === this.workerHistoryContextKey && context.key === contextKey && context.machine === this.target.machine &&
      (request == null || request === this.workerHistoryRequest);
  }

  toggleWorkerHistory(cx, contextKey, request) {
    if (!this.workerHistoryEventIsCurrent(contextKey, request)) return;
    this.syncWorkerHistoryContext();
    this.workerHistoryOpen = !this.workerHistoryOpen;
    if (this.workerHistoryOpen && !this.workerHistoryLoaded) this.loadWorkerHistory(cx, false, contextKey, request);
    if (!this.workerHistoryOpen) {
      this.resetWorkerHistoryResults({ resetScope: true, resetFilter: true });
    }
    cx.notify();
  }

  selectWorkerHistoryScope(cx, unassigned, contextKey, request) {
    if (!this.workerHistoryEventIsCurrent(contextKey, request) || !this.workerHistoryOpen ||
        this.workerHistoryUnassigned === unassigned) return;
    this.resetWorkerHistoryResults({ resetFilter: true });
    this.workerHistoryUnassigned = unassigned;
    this.loadWorkerHistory(cx, false, contextKey, this.workerHistoryRequest);
  }

  selectWorkerHistoryProfile(cx, profile, contextKey, request) {
    if (!this.workerHistoryEventIsCurrent(contextKey, request) || !this.workerHistoryOpen ||
        (!(this.workerHistoryProfiles ?? []).includes(profile) && profile !== "")) return;
    this.workerHistoryProfile = profile;
    this.workerHistoryProfilePickerOpen = false;
    this.workerHistoryDetailsId = "";
    this.workerHistoryDetails = null;
    this.workerHistorySessions = [];
    this.workerHistoryLoaded = false;
    this.loadWorkerHistory(cx, false, contextKey, request);
  }

  loadWorkerHistory(cx, append = false, contextKey = this.workerHistoryContextKey, expectedRequest = this.workerHistoryRequest) {
    if (!this.workerHistoryEventIsCurrent(contextKey, expectedRequest) || !this.workerHistoryOpen || append && this.workerHistoryLoading) return;
    this.syncWorkerHistoryContext();
    const context = this.workerHistoryContext();
    if (!this.workerHistoryOpen || context.machine !== this.target.machine || !context.space) {
      this.workerHistoryError = "Select a Space on this machine to view worker history.";
      cx.notify();
      return;
    }
    const request = ++this.workerHistoryRequest;
    if (!append) {
      this.workerHistoryDetailsRequest++;
      this.workerHistoryDetailsId = "";
      this.workerHistoryDetails = null;
      this.workerHistoryDetailsLoading = false;
    }
    const offset = append ? this.workerHistorySessions.length : 0;
    const args = ["history", "--space", context.folder];
    if (context.space.id) args.push("--space-id", context.space.id);
    if (this.workerHistoryUnassigned) args.push("--unassigned");
    args.push("--limit", "30", "--offset", String(offset));
    if (this.workerHistoryProfile) args.push("--profile", this.workerHistoryProfile);
    this.workerHistoryLoading = true;
    this.workerHistoryError = "";
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const result = await this.target.pool(args);
        if (request !== this.workerHistoryRequest || !this.workerHistoryContextIsCurrent(context) || !this.workerHistoryOpen) return;
        const sessions = Array.isArray(result?.sessions) ? result.sessions : [];
        if (append) {
          const byId = new Map(this.workerHistorySessions.map((session) => [session.run_id, session]));
          for (const session of sessions) byId.set(session.run_id, session);
          this.workerHistorySessions = [...byId.values()];
        } else {
          this.workerHistorySessions = sessions;
        }
        this.workerHistoryTotal = Number.isFinite(result?.total) ? result.total : this.workerHistorySessions.length;
        this.workerHistoryProfiles = Array.isArray(result?.profiles) ? result.profiles : [];
        this.workerHistoryUnassignedTotal = Number.isFinite(result?.unassigned_total) ? result.unassigned_total : 0;
        this.workerHistoryLoaded = true;
      } catch (err) {
        if (request !== this.workerHistoryRequest || !this.workerHistoryContextIsCurrent(context)) return;
        this.workerHistoryError = String(err?.message || err);
      } finally {
        if (request === this.workerHistoryRequest && this.workerHistoryContextIsCurrent(context)) {
          this.workerHistoryLoading = false;
          cx.notify();
        }
      }
    });
  }

  toggleWorkerHistoryDetails(cx, session, contextKey, request) {
    if (!this.workerHistoryEventIsCurrent(contextKey, request) || !this.workerHistoryOpen || !session?.run_id ||
        !this.workerHistorySessions.some((row) => row.run_id === session.run_id)) return;
    if (this.workerHistoryDetailsId === session.run_id && this.workerHistoryDetails) {
      this.workerHistoryDetailsRequest++;
      this.workerHistoryDetailsId = "";
      this.workerHistoryDetails = null;
      this.workerHistoryDetailsLoading = false;
      cx.notify();
      return;
    }
    this.syncWorkerHistoryContext();
    const context = this.workerHistoryContext();
    if (context.machine !== this.target.machine || !context.space) return;
    const detailsRequest = ++this.workerHistoryDetailsRequest;
    this.workerHistoryDetailsId = session.run_id;
    this.workerHistoryDetails = null;
    this.workerHistoryDetailsLoading = true;
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const args = ["history", "--space", context.folder];
        if (context.space.id) args.push("--space-id", context.space.id);
        if (this.workerHistoryUnassigned) args.push("--unassigned");
        args.push("--session-id", session.run_id);
        const details = await this.target.pool(args);
        if (detailsRequest !== this.workerHistoryDetailsRequest || !this.workerHistoryContextIsCurrent(context) || !this.workerHistoryOpen) return;
        const bounded = (value) => typeof value === "string" ? value.slice(0, 5000) : "";
        this.workerHistoryDetails = { task: bounded(details?.task), summary: bounded(details?.summary) };
      } catch (err) {
        if (detailsRequest !== this.workerHistoryDetailsRequest || !this.workerHistoryContextIsCurrent(context)) return;
        this.workerHistoryDetails = { error: String(err?.message || err).slice(0, 1000) };
      } finally {
        if (detailsRequest === this.workerHistoryDetailsRequest && this.workerHistoryContextIsCurrent(context)) {
          this.workerHistoryDetailsLoading = false;
          cx.notify();
        }
      }
    });
  }

  resumeWorkerHistorySession(session, contextKey, request) {
    if (!this.workerHistoryEventIsCurrent(contextKey, request) || !this.workerHistoryOpen || session?.active ||
        !session?.can_resume || !session.run_id ||
        this.workerHistoryLaunchingId === session.run_id ||
        !this.workerHistorySessions.some((row) => row.run_id === session.run_id && row.can_resume && !row.active)) return;
    this.syncWorkerHistoryContext();
    const context = this.workerHistoryContext();
    if (context.machine !== this.target.machine || !context.space) return;
    const args = ["run", "--resume", "--session-id", session.run_id, "--no-prompt", "--account", "auto",
      "--autonomous", "--space", context.folder];
    if (context.space.id) args.push("--space-id", context.space.id);
    this.workerHistoryLaunchingId = session.run_id;
    try {
      this.launchPoolTarget({
        name: `${session.profile || harnessBadgeLabel(session.harness)} · ${session.run_id.slice(-6)}`,
        cwd: context.folder,
        spaceId: context.space.id || "",
        poolArgs: args,
        useExternal: false,
      });
    } catch (err) {
      this.workerHistoryLaunchingId = "";
      throw err;
    }
  }

  reloadLimits(cx, forceRefresh = false, { background = false } = {}) {
    if (this.limitsRefreshInFlight) {
      if (forceRefresh) this.limitsRefreshQueued = true;
      return;
    }
    this.limitsRefreshInFlight = true;
    if (forceRefresh) {
      this.limitsRefreshing = true;
      this.limitsError = "";
      cx.notify();
    }

    cx.spawn(async (cx) => {
      let changed = false;
      try {
        const readTopology = !background || !this.limitsTopologyReadAt ||
          Date.now() - this.limitsTopologyReadAt >= DIALOG_TOPOLOGY_POLL_MS;
        const st = readTopology ? await this.target.pool(["status"]) : null;
        const [accounts, containers] = st ? this.poolRows(st) : [this.accounts, this.containers];
        const snapshots = await fetchAllSnapshots(this.target, containers, accounts, forceRefresh, this.extraAPIKeyProviders);
        if (st) {
          this.limitsTopologyReadAt = Date.now();
          changed = this.applyPoolTopology(st, accounts, containers);
        }
        changed = this.replacePolled("snapshots", snapshots) || changed;
        changed = this.replacePolled("limitsError", "") || changed;
        if (forceRefresh) run("usage-bar.sync");
      } catch (err) {
        changed = this.replacePolled("limitsError", String(err?.message || err));
      } finally {
        this.limitsRefreshInFlight = false;
        this.limitsRefreshing = false;
        if (forceRefresh || changed) cx.notify();
        if (this.limitsRefreshQueued) {
          this.limitsRefreshQueued = false;
          this.reloadLimits(cx, true);
        }
      }
    });
  }

  openSettingsDialog(tab = "accounts") {
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      width: 0.75,
      height: 0.75,
      props: {
        view: "settings",
        machine: this.target.machine,
        launchModes: this.launchModes,
        spaceStatus: this.spaceStatus,
        spaceIdPolicies: this.spaceIdPolicies,
        poolMissing: Boolean(this.poolMissing),
        tab,
        harnesses: this.harnesses,
        accounts: this.accounts,
        containers: this.containers,
        proxies: this.proxies,
        profiles: this.profiles,
        orchestrators: this.orchestrators,
        defaults: this.defaults,
        systemTerminal: this.systemTerminal,
        snapshots: this.snapshots,
      },
    });
  }

  openProfileEditDialog(profile, subTab = "general") {
    if (!profile) return;
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      modal: false,
      width: 0.75,
      height: 0.75,
      props: {
        view: "profile-edit",
        machine: this.target.machine,
        profile,
        subTab,
      },
    });
  }

  openAuthDialog(account) {
    if (this.showRemoteSetupHint("Sign in")) return;
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      modal: false,
      width: 520,
      height: 360,
      props: {
        view: "auth",
        machine: this.target.machine,
        account,
      },
    });
  }

  openImportDialog(opts = {}) {
    if (this.showRemoteSetupHint("Import OAuth")) return;
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      modal: false,
      width: 600,
      height: 500,
      props: {
        view: "import",
        machine: this.target.machine,
        harnesses: this.harnesses,
        harness: opts.harness || opts.targetAccount?.harness || "agy",
        targetAccount: opts.targetAccount || null,
      },
    });
  }

  bootAndRefresh(cx) {
    const target = this.target;
    cx.spawn(async (cx) => {
      if (this.target !== target) return;
      await this.doRefreshAll(cx, false, true, !target.machine);
      if (this.target === target) this.refreshDueJevCards(cx);
    });
  }

  scheduleModelCardsAutoRefresh(cx) {
    cx.timer.every(MODEL_CARDS_REFRESH_MS, (cx) => this.refreshDueJevCards(cx));
  }

  refreshDueJevCards(cx) {
    // Cards are machine-local knowledge, so only the local footer target asks
    // the Pool for due work. Older Pool versions simply do not advertise them.
    if (this.target.machine) return;
    if (window()?.visible === false) return;
    if (this.supportsModelCards !== true) return;
    if (this.modelCardsRefreshing) return;
    if (Date.now() - (this.modelCardsLastRefreshAt ?? 0) < MODEL_CARDS_REFRESH_MS - 60000) return;
    this.modelCardsLastRefreshAt = Date.now();
    this.modelCardsRefreshing = true;
    const target = this.target;
    cx.spawn(async () => {
      try {
        await target.pool(["jev", "cards", "refresh", "--due", "--background"]);
      } catch (_err) {
        // Automatic refresh is best-effort and stays off the UI path.
      } finally {
        this.modelCardsRefreshing = false;
      }
    });
  }

  replacePolled(key, value) {
    const previous = this[key];
    if (previous === value || (previous && value && typeof previous === "object" &&
        typeof value === "object" && JSON.stringify(previous) === JSON.stringify(value))) return false;
    this[key] = value;
    return true;
  }

  poolRows(st) {
    return [Array.isArray(st.accounts) ? st.accounts : [], Array.isArray(st.containers) ? st.containers : []];
  }

  updateLaunchModes(spacesMap) {
    let changed = this.replacePolled("spaceStatus", launchSpacePolicies(spacesMap));
    publishSpaceOverrides(spacesMap, this.target.machine);
    changed = this.replacePolled("launchModes", launchKeyModes(spacesMap, this.accounts)) || changed;
    return changed;
  }

  orchestratorAccounts(harness) {
    const space = activeSpace();
    const policyKey = this.spaceIdPolicies && space?.id
      ? `id:${space.id}`
      : this.spaceFolders(space).folder.replace(/\/+$/, "") || "/";
    const policy = this.spaceStatus?.[policyKey];
    const modes = this.launchModes[policyKey];
    const result = [];
    for (const account of this.accounts) {
      const isZCodeForOpenCode = harness === "opencode" && account.harness === "zcode" &&
        !account.provider && !account.auth_provider;
      if (account.harness !== harness && !isZCodeForOpenCode) continue;
      if (!isAPIKeyAccount(account)) {
        if (account.harness === "zcode" || account.auth_provider === "commandcode") {
          const allowed = this.spaceIdPolicies && Array.isArray(policy?.allowed_accounts)
            ? policy.allowed_accounts.includes(account.id)
            : account.allow_herdr === true;
          if (!allowed) continue;
        }
        result.push(account);
        continue;
      }
      if (account.pending || !account.allow_herdr) continue;
      const mode = modes?.[account.id] ?? (hasLaunchModel(account, account.enabled_models) ? apiKeyPoolMode(account) : "off");
      if (mode === "pool" || mode === "separate") {
        result.push({ ...account, manual_only: mode === "separate" });
      }
    }
    result.sort(compareAccountLabels);
    return result;
  }

  applyPoolTopology(st, accounts, containers) {
    if (typeof st.supports_model_cards === "boolean") this.supportsModelCards = st.supports_model_cards;
    let changed = this.replacePolled("accounts", accounts);
    changed = this.replacePolled("containers", containers) || changed;
    changed = this.replacePolled("spaceIdPolicies", st.space_id_policies === true) || changed;
    for (const key of ["harnesses", "proxies", "profiles", "orchestrators"]) {
      if (Array.isArray(st[key]) && (key !== "harnesses" || st[key].length > 0)) {
        changed = this.replacePolled(key, st[key]) || changed;
      }
    }
    if (st.defaults) {
      changed = this.replacePolled("defaults", st.defaults) || changed;
      this.reconcileJevPromptDefaults(st.defaults);
    }
    if (st.system_terminal && typeof st.system_terminal === "object") {
      changed = this.replacePolled("systemTerminal", st.system_terminal) || changed;
    }
    this.reconcileDefaultTerminalInput(this.defaults, this.systemTerminal);
    changed = this.updateLaunchModes(st.spaces ?? {}) || changed;
    return changed;
  }

  defaultTerminalPlaceholder(systemTerminal = this.systemTerminal) {
    const detected = String(systemTerminal?.default || "").trim();
    return detected ? `OS default (${detected})` : "OS default";
  }

  reconcileDefaultTerminalInput(defaults = this.defaults, systemTerminal = this.systemTerminal, force = false) {
    if (this.view !== "settings" || !this.defaultTerminalInput) return;
    const next = String(defaults?.default_terminal || "").trim();
    if (!force && this.defaultTerminalDirty && this.defaultTerminalDraft !== next) return;
    this.defaultTerminalDraft = next;
    this.defaultTerminalDirty = false;
    if (this.defaultTerminalInput.value() !== next) {
      this.defaultTerminalInput.set_value(next);
    }
    const placeholder = this.defaultTerminalPlaceholder(systemTerminal);
    if (typeof this.defaultTerminalInput.set_placeholder === "function") {
      this.defaultTerminalInput.set_placeholder(placeholder);
    } else {
      this.defaultTerminalInput.placeholder = placeholder;
    }
  }

  saveDefaultTerminal(cx, explicitValue = null) {
    const raw = explicitValue !== null
      ? String(explicitValue)
      : String(this.defaultTerminalInput?.value() ?? this.defaultTerminalDraft ?? "");
    const value = raw.trim();
    if (value === "" || ["default", "os", "os_default", "reset", "none"].includes(value.toLowerCase())) {
      this.resetDefaultTerminal(cx);
      return;
    }
    this.defaultTerminalDraft = value;
    this.defaultTerminalDirty = false;
    if (this.defaultTerminalInput && this.defaultTerminalInput.value() !== value) {
      this.defaultTerminalInput.set_value(value);
    }
    this.updateGlobalDefault(cx, "default-terminal", value);
  }

  resetDefaultTerminal(cx) {
    this.defaultTerminalDraft = "";
    this.defaultTerminalDirty = false;
    if (this.defaultTerminalInput) this.defaultTerminalInput.set_value("");
    this.updateGlobalDefault(cx, "default-terminal", "default");
  }

  reconcileJevPromptDefaults(defaults = this.defaults, force = false) {
    if (this.view !== "settings" || !defaults?.jev_config) return;
    for (const [key, input] of [["profile", this.jevProfilePromptInput], ["model", this.jevModelPromptInput]]) {
      const field = defaults.jev_config[key + "_prompt"];
      const value = typeof field === "string" ? field : "";
      this.jevPromptSaved[key] = value;
      // Refresh the reset value without replacing edits made during a request.
      if (!force && this.jevPromptDirty[key] && this.jevPromptDraft[key] !== value) continue;
      this.jevPromptDraft[key] = value;
      this.jevPromptDirty[key] = false;
      if (input.value() !== value) input.set_value(value);
    }
  }

  async doRefreshAll(cx, forceRefresh, reloadTopology, doReconcile = false) {
    const now = Date.now();
    if (this.refreshing && now - this.refreshStartedAt < 30000) return;
    const target = this.target;
    const refresh = {};
    const isCurrent = () => this.barRefresh === refresh &&
      target.machine === selectedMachine(spaces());
    if (target.machine !== selectedMachine(spaces())) return;
    this.barRefresh = refresh;
    this.refreshing = true;
    this.refreshStartedAt = now;
    const showActivity = forceRefresh || !this.loadedPool;
    this.barRefreshVisible = showActivity;
    if (showActivity) cx.notify();
    let changed = false;
    try {
      let st = null;
      let repairError = "";
      if (reloadTopology || !this.loadedPool) {
        if (doReconcile) {
          try {
            st = await target.pool(["reconcile"]);
          } catch (err) {
            repairError = String(err?.message || err);
          }
        }
        if (!st) st = await target.pool(["status"]);
      }
      if (!isCurrent()) return;
      const [accounts, containers] = st ? this.poolRows(st) : [this.accounts, this.containers];
      const snapshots = await fetchAllSnapshots(target, containers, accounts, forceRefresh, this.extraAPIKeyProviders);
      if (!isCurrent()) return;
      if (st) changed = this.applyPoolTopology(st, accounts, containers);
      changed = this.replacePolled("snapshots", snapshots) || changed;
      changed = this.replacePolled("poolError", repairError) || changed;
      this.loadedPool = true;
    } catch (err) {
      if (!isCurrent()) return;
      this.resetBarData();
      this.poolError = String(err?.message || err);
      this.poolMissing = Boolean(err?.poolMissing);
      publishSpaceOverrides({}, target.machine);
      cx.notify();
    } finally {
      if (this.barRefresh === refresh) {
        this.barRefresh = null;
        this.refreshing = false;
        this.barRefreshVisible = false;
        if (showActivity || changed) cx.notify();
      }
    }
  }

  refreshAll(cx, forceRefresh, reloadTopology = false, doReconcile = false) {
    const target = this.target;
    cx.spawn((cx) => {
      if (this.target === target) return this.doRefreshAll(cx, forceRefresh, reloadTopology, doReconcile);
    });
  }

  // --- Settings actions ---

  reloadSettings(cx, doReconcile = false, { background = false } = {}) {
    if (this.settingsReloading) return;
    const readTopology = !background || this.poolMissing || !this.settingsTopologyReadAt ||
      Date.now() - this.settingsTopologyReadAt >= DIALOG_TOPOLOGY_POLL_MS;
    const readUsage = this.settingsTab === "accounts" || this.settingsTab === "profiles";
    if (!readTopology && !readUsage) return;
    this.settingsReloading = true;
    const previousAccounts = this.accounts;
    const previousSnapshots = this.snapshots;
    cx.spawn(async (cx) => {
      let changed = false;
      try {
        const st = readTopology ? await this.target.pool([doReconcile ? "reconcile" : "status"]) : null;
        const [accounts, containers] = st ? this.poolRows(st) : [this.accounts, this.containers];
        const snapshots = readUsage ? await fetchAllSnapshots(this.target, containers, accounts, false, this.extraAPIKeyProviders) : null;
        if (this.busy || this.apiKeyBusy || this.accounts !== previousAccounts ||
            this.snapshots !== previousSnapshots) return;
        const wasMissing = this.poolMissing;
        if (st) {
          this.settingsTopologyReadAt = Date.now();
          changed = this.applyPoolTopology(st, accounts, containers);
          changed = this.replacePolled("settingsError", "") || changed;
          changed = this.replacePolled("poolMissing", false) || changed;
        }
        if (snapshots) changed = this.replacePolled("snapshots", snapshots) || changed;
        if (wasMissing) {
          this.refreshAPIKeyConfigs(cx);
          this.refreshJevStatus(cx);
          this.refreshHindsightStatus(cx);
          run("usage-bar.sync");
        }
      } catch (err) {
        changed = this.replacePolled("settingsError", String(err?.message || err));
        changed = this.replacePolled("poolMissing", Boolean(err?.poolMissing)) || changed;
      } finally {
        this.settingsReloading = false;
        if (changed) cx.notify();
      }
    });
  }

  installRemotePool(cx) {
    const target = this.target;
    const space = activeSpace();
    if (!this.poolMissing || this.stagingPool || !target.machine || space?.machine !== target.machine) return;
    this.stagingPool = true;
    this.poolInstallError = "";
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const path = await stageRemotePool(target.machine, { exec, appHome });
        if (!spaces().some((s) => s.id === space.id && s.machine === target.machine)) {
          throw new Error(`Reopen a Space on ${target.label} and retry.`);
        }
        run("tab.new", {
          name: "Install Herdr Pool",
          space: space.id,
          argv: ["bash", "-c",
            'bash "$1"; result=$?; if [ "$result" -ne 0 ]; then printf "\\nPool install failed (exit %s). See the output above.\\n" "$result"; fi; exec bash -i',
            "install-herdr-pool", path],
          focus: selectedMachine(spaces()) === target.machine,
        });
        if (this.overlayId) closeOverlay(this.overlayId);
      } catch (err) {
        this.poolInstallError = String(err?.message || err);
      } finally {
        this.stagingPool = false;
        cx.notify();
      }
    });
  }

  reconcileContainers(cx) {
    if (this.busy) return;
    this.busy = true;
    this.busyLabel = "Repairing containers…";
    this.settingsError = "";
    this.confirmDeleteId = null;
    this.proxyPickerAccountId = null;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        let st;
        try {
          st = await this.target.pool(["reconcile"]);
        } catch (err) {
          // A repair may fix some containers before failing on another.
          this.settingsError = String(err?.message || err);
          st = await this.target.pool(["status"]);
        }
        this.applyPoolTopology(st, ...this.poolRows(st));
        this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false);
        run("usage-bar.sync");
        if (this.settingsError) return;
        // Older remote CLI versions can return success for a stale Podman state.
        const offline = [...new Set(this.accounts
          .filter((acc) => acc.container && this.snapshots[acc.id]?.status === "offline")
          .map((acc) => acc.container))];
        if (offline.length) {
          this.settingsError = `Still unreachable: ${offline.join(", ")}`;
          return;
        }
        notify({
          title: "Containers reconciled",
          body: `${this.containers.length} usage-streamer container${this.containers.length === 1 ? "" : "s"} checked.`,
          level: "info",
        });
      } catch (err) {
        this.settingsError ||= String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  // --- Profile & Global Defaults actions ---

  updateGlobalDefault(cx, flagName, value) {
    if (this.busy) return;
    this.profileProxyPickerId = null;
    this.busy = true;
    this.busyLabel = "Saving defaults…";
    this.profileError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["config", "set", `--${flagName}=${value}`]);
        if (st.defaults) this.defaults = st.defaults;
        if (st.system_terminal && typeof st.system_terminal === "object") this.systemTerminal = st.system_terminal;
        if (flagName === "default-terminal") {
          this.reconcileDefaultTerminalInput(this.defaults, this.systemTerminal, true);
        }
        if (Array.isArray(st.profiles)) this.profiles = st.profiles;
        if (Array.isArray(st.orchestrators)) this.orchestrators = st.orchestrators;
        if (st.spaces) publishSpaceOverrides(st.spaces, this.target.machine);
        run("usage-bar.sync");
        if (flagName === "jev-auto-select") {
          this.refreshJevStatus(cx);
        }
      } catch (err) {
        this.profileError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  beginJevCardsRequest() {
    return ++this.jevCardsDataSeq;
  }

  applyJevCards(cards, cx = null) {
    const next = normalizeJevCards(cards);
    const knownChanged = !this.jevCardsKnown;
    this.jevCardsKnown = true;
    this.jevCardsLoadFailed = false;
    const changed = this.replacePolled("jevCards", next);
    if (changed || knownChanged) cx?.notify();
    return changed;
  }

  applyJevCardsReply(seq, cards, cx = null) {
    if (seq !== this.jevCardsDataSeq) return false;
    return this.applyJevCards(cards, cx);
  }

  refreshJevStatus(cx) {
    // A cards command owns the freshest reply while it runs. Do not start a
    // status poll that could return an older cards object afterwards.
    if (this.jevRefreshing || this.jevCardsBusy) return;
    const seq = this.beginJevCardsRequest();
    const statusSeq = ++this.jevStatusSeq;
    const targetMachine = this.target.machine;
    this.jevRefreshing = true;
    cx.spawn(async (cx) => {
      try {
        const rep = await this.target.pool(["jev", "status"]);
        if (targetMachine !== this.target.machine || statusSeq !== this.jevStatusSeq) return;
        if (this.replacePolled("jevStatus", rep)) cx.notify();
        const wasRefreshing = this.jevCards?.running;
        this.applyJevCardsReply(seq, rep?.cards, cx);
        if (this.settingsTab === "credentials" && this.jevAliasesLoaded &&
            !this.jevAliasesLoading && !rep?.cards?.running && wasRefreshing) {
          this.refreshJevAliases(cx, { force: true });
        }
      } catch (_err) {
        if (targetMachine === this.target.machine && seq === this.jevCardsDataSeq && !this.jevCardsKnown && !this.jevCardsLoadFailed) {
          this.jevCardsLoadFailed = true;
          cx.notify();
        }
      } finally {
        this.jevRefreshing = false;
      }
    });
  }

  saveJevPrompts(cx) {
    if (this.busy || this.target.machine) return;
    const keys = ["profile", "model"].filter((key) => this.jevPromptDirty[key]);
    if (!keys.length) return;
    const values = Object.fromEntries(keys.map((key) => [key, this.jevPromptDraft[key]]));
    const target = this.target;
    this.busy = true;
    this.busyLabel = "Saving JEV prompts…";
    this.jevPromptError = "";
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const flags = keys.map((key) => `--jev-${key}-prompt=${values[key]}`);
        const st = await target.pool(["config", "set", ...flags]);
        if (target !== this.target) return;
        if (!st.defaults?.jev_config) throw new Error("Could not verify the saved JEV prompts.");
        this.defaults = st.defaults;
        for (const key of keys) {
          this.jevPromptDirty[key] = this.jevPromptDraft[key] !== values[key];
        }
        this.reconcileJevPromptDefaults(st.defaults);
        if (st.spaces) publishSpaceOverrides(st.spaces, target.machine);
        run("usage-bar.sync");
      } catch (err) {
        if (target === this.target) this.jevPromptError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  refreshJevPriority(cx, scope, { refreshCatalog = false } = {}) {
    const priority = scope === "cards" ? this.jevCardsPriority : this.jevRouterPriority;
    const panel = scope === "cards" ? this.jevCardsPanel : this.jevRouterPanel;
    if (!priority || priority.saving) return Promise.resolve();
    if (!refreshCatalog && (panel?.draft || panel?.drag)) return Promise.resolve();
    return cx.spawn(async (cx) => {
      await priority.refresh({ refreshCatalog });
      cx.notify();
    });
  }

  refreshLoadedJevPriorities(cx) {
    const tasks = [];
    if (this.settingsTab === "jev" || this.jevRouterPriority?.snapshot) {
      tasks.push(this.refreshJevPriority(cx, "router"));
    }
    if (this.settingsTab === "credentials" || this.jevCardsPriority?.snapshot) {
      tasks.push(this.refreshJevPriority(cx, "cards"));
    }
    return Promise.all(tasks);
  }

  refreshJevAliases(cx, { force = false } = {}) {
    if (this.target.machine || this.jevAliasesLoading || (this.jevAliasesLoaded && !force)) return;
    const seq = ++this.jevAliasesSeq;
    this.jevAliasesLoading = true;
    this.jevAliasesError = "";
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const reply = await this.target.pool(["jev", "cards", "aliases"]);
        if (seq !== this.jevAliasesSeq) return;
        if (!Array.isArray(reply?.aliases)) throw new Error("Update Herdr Pool to view automatic model matches.");
        this.jevAliases = reply.aliases;
        this.jevAliasesWarning = typeof reply?.warning === "string" ? reply.warning : "";
        this.jevAliasesLoaded = true;
      } catch (err) {
        if (seq === this.jevAliasesSeq) this.jevAliasesError = String(err?.message || "Could not load model aliases.");
      } finally {
        if (seq === this.jevAliasesSeq) {
          this.jevAliasesLoading = false;
          cx.notify();
        }
      }
    });
  }

  renderJevAliases(t, actionBtn) {
    const panel = v_flex().id("jev-cards-aliases").w_full().flex_shrink_0().gap(7).p(10).rounded(7).bg(t.surface).border_1().border_color(t.border)
      .child(div().text_size(12).font_semibold().text_color(t.foreground).child("Automatic model matches"))
      .child(div().text_size(10.5).text_color(t.muted).child("Exact IDs match directly. JEV checks other names against public catalogs. Matches never change the launch model."));
    if (this.jevAliasesError) panel.child(div().text_size(10).text_color(t.blocked).child(this.jevAliasesError));
    if (this.jevAliasesWarning) panel.child(div().text_size(10).text_color(t.muted).child(this.jevAliasesWarning));
    if (!this.jevAliasesLoaded) {
      return panel.child(actionBtn("jev-aliases-load", this.jevAliasesLoading ? "Loading…" : "Load matches", false, this.jevAliasesLoading,
        (_e, cx) => this.refreshJevAliases(cx)));
    }

    const rows = [...(this.jevAliases || [])].sort((a, b) => {
      const rank = (row) => row.origin === "jev" ? 0 : 1;
      return rank(a) - rank(b) || String(a.source).localeCompare(String(b.source)) || String(a.from).localeCompare(String(b.from));
    });
    const query = this.jevAliasSearch.value().trim().toLowerCase();
    const filteredRows = rows.filter((row) => {
      if (this.jevAliasFilter === "JEV" && row.origin !== "jev") return false;
      if (this.jevAliasFilter === "Unmatched" && !(row.origin === "auto" && !row.to)) return false;
      if (row.origin !== "jev" && row.origin !== "auto") return false;
      return !query || `${jevCardSourceLabel(row.source)} ${row.source} ${row.from} ${row.to || ""} ${row.status} ${row.origin} ${row.reason || ""}`.toLowerCase().includes(query);
    });
    const filters = ["JEV", "Unmatched", "All"].map((filter) => actionBtn(
      `jev-alias-filter-${filter.toLowerCase()}`, filter, this.jevAliasFilter === filter, false,
      (_e, cx) => { this.jevAliasFilter = filter; cx.notify(); }
    ));
    panel.child(h_flex().w_full().gap(5).items_center().children(filters)
      .child(Input.new(this.jevAliasSearch).id("jev-alias-search").flex_1().min_w(0).h(27).px(7).rounded(5).border_1().border_color(t.input).bg(t.background).text_color(t.foreground).text_size(10.5))
      .child(actionBtn("jev-aliases-reload", "Reload", false, this.jevAliasesLoading, (_e, cx) => this.refreshJevAliases(cx, { force: true }))));
    if (!filteredRows.length) {
      panel.child(div().p(10).text_size(10).text_color(t.muted).child(query ? "No models match this search." : "No models in this view."));
    }
    panel.child(v_flex().id("jev-aliases-list").w_full().gap(5).children(filteredRows.map((row) => {
      const id = `${row.source}-${row.version}`;
      const matchType = row.origin === "jev" ? "JEV match" : row.to ? "Direct ID" : "Unmatched";
      const destination = row.to;
      const rowText = `${jevCardSourceLabel(row.source)} · ${row.from}${destination ? ` → ${destination}` : ""}`;
      const status = row.source === "modelsdev"
        ? row.status === "missing" ? "No reference" : row.status === "partial" ? "Partial reference" : row.status === "full" ? "Reference available" : "Reference status unavailable"
        : row.status === "missing" ? "No scores" : row.status === "partial" ? "Partial scores" : row.status === "full" ? "Scores available" : "Score status unavailable";
      const reasons = {
        conflicting_releases: "Multiple releases",
        no_candidate: "No public candidate",
        rolling_id: "Rolling ID",
        release_mismatch: "Different release",
        no_matching_effort: "No matching effort",
        no_scores: "No scores",
        not_listed: "No benchmark entry",
        no_release: "No matching release",
        no_effort: "No matching effort",
        no_reference: "No public reference",
        creator_mismatch: "Creator could not be matched",
        private_model: "No public match",
        match_failed: "Match check failed",
        match_declined: "No confirmed match",
        unverified: "Unverified match",
      };
      const reason = row.reason ? reasons[row.reason] || "Additional match details available" : "";
      return v_flex().id(`jev-alias-row-${id}`).w_full().gap(4).p(7).rounded(5).bg(t.background).border_1().border_color(t.border)
        .child(div().w_full().min_w(0).text_size(11).text_color(t.foreground).tooltip(rowText).child(rowText))
        .child(div().text_size(10).text_color(t.muted).child(`${matchType} · ${status}${reason ? ` · ${reason}` : ""}`));
    })));
    return panel;
  }

  refreshJevCards(cx) {
    if (this.jevCardsBusy) return;
    const action = ++this.jevCardsAction;
    const seq = this.beginJevCardsRequest();
    this.jevCardsBusy = true;
    this.jevCardsError = "";
    this.jevCardsNotice = "";
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const cards = await this.target.pool(["jev", "cards", "refresh", "--background"]);
        if (seq !== this.jevCardsDataSeq) return;
        this.applyJevCards(cards, cx);
        this.jevCardsNotice = "Model knowledge refresh started.";
      } catch (err) {
        if (seq === this.jevCardsDataSeq) this.jevCardsError = String(err?.message || err);
      } finally {
        if (action === this.jevCardsAction) {
          this.jevCardsBusy = false;
          cx.notify();
        }
      }
    });
  }

  jevCardsErrorMessage(err, secret) {
    let message = String(err?.message || err || "Model source key update failed.");
    if (secret) message = message.split(secret).join("••••");
    return message;
  }

  saveJevCardsKey(cx, id) {
    if (!JEV_CARD_KEY_SOURCES.includes(id)) return;
    // Source keys are machine-local credentials; a remote Space only reads
    // the status this machine reports.
    if (this.showRemoteSetupHint("Save model source key")) return;
    if (this.jevCardsBusy) return;
    const input = this.jevCardsKeyInputs?.[id];
    const raw = String(input?.value() ?? "").trim();
    if (!raw) {
      this.jevCardsNotice = "";
      this.jevCardsError = `Paste your ${jevCardSourceLabel(id)} API key first.`;
      cx.notify();
      return;
    }
    const action = ++this.jevCardsAction;
    const seq = this.beginJevCardsRequest();
    this.jevCardsBusy = true;
    this.jevCardsError = "";
    this.jevCardsNotice = "";
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const cards = await withPrivateTempFile("key", raw, "Could not create a private model source key file.", (path) =>
          this.target.pool(["jev", "cards", "set-key", id, "--file", path])
        );
        if (seq !== this.jevCardsDataSeq) return;
        this.applyJevCards(cards, cx);
        input.set_value("");
        this.jevCardsNotice = `${jevCardSourceLabel(id)} key saved locally.`;
      } catch (err) {
        if (seq === this.jevCardsDataSeq) this.jevCardsError = this.jevCardsErrorMessage(err, raw);
      } finally {
        if (action === this.jevCardsAction) {
          this.jevCardsBusy = false;
          cx.notify();
        }
      }
    });
  }

  clearJevCardsKey(cx, id) {
    if (!JEV_CARD_KEY_SOURCES.includes(id)) return;
    if (this.showRemoteSetupHint("Clear model source key")) return;
    if (this.jevCardsBusy) return;
    const action = ++this.jevCardsAction;
    const seq = this.beginJevCardsRequest();
    this.jevCardsBusy = true;
    this.jevCardsError = "";
    this.jevCardsNotice = "";
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const cards = await this.target.pool(["jev", "cards", "clear-key", id]);
        if (seq !== this.jevCardsDataSeq) return;
        this.applyJevCards(cards, cx);
        this.jevCardsKeyInputs?.[id]?.set_value("");
        this.jevCardsNotice = `${jevCardSourceLabel(id)} key cleared.`;
      } catch (err) {
        if (seq === this.jevCardsDataSeq) this.jevCardsError = String(err?.message || err);
      } finally {
        if (action === this.jevCardsAction) {
          this.jevCardsBusy = false;
          cx.notify();
        }
      }
    });
  }

  // --- Model info preview ---

  openModelInfo(account, model, { space = null, harness: harnessOverride = "" } = {}) {
    const harness = String(harnessOverride || account?.harness || "");
    const modelId = String(model?._fid || formatPoolModelId(harness, model) || "").trim();
    if (!account?.id || !harness || !modelId) return;
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      width: 0.75,
      height: 0.75,
      props: {
        view: "model-info",
        machine: this.target.machine,
        harness,
        model: modelId,
        modelName: String(model?.name || ""),
        account: { id: account.id, label: account.label || account.id },
        scope: space ? "space" : "global",
        space: space ? { id: space.id || "", folder: this.spaceFolders(space).folder } : null,
      },
    });
  }

  modelInfoArgs() {
    const args = [
      "jev", "cards", "show",
      "--harness", this.miHarness,
      "--model", this.miModel,
      "--account", this.miAccount?.id ?? "",
    ];
    if (this.miScope === "space") {
      if (this.miSpace?.folder) args.push("--space", this.miSpace.folder);
      if (this.miSpace?.id) args.push("--space-id", this.miSpace.id);
    }
    return args;
  }

  loadModelInfo(cx) {
    if (!this.miAccount?.id || !this.miHarness || !this.miModel) {
      this.miCard = null;
      this.miLoading = false;
      this.miError = "Open model info from a model row to see its card.";
      cx.notify();
      return;
    }
    const request = ++this.miRequest;
    ++this.miFillRequest;
    this.miFillBusy = false;
    this.resetModelInfoFill();
    this.miLoading = true;
    this.miError = "";
    this.miCard = null;
    this.miCopied = false;
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const card = normalizeModelInfoCard(await this.target.pool(this.modelInfoArgs()));
        if (request !== this.miRequest) return;
        this.miCard = card;
        this.selectInitialModelInfoOption();
      } catch (err) {
        if (request !== this.miRequest) return;
        this.miCard = null;
        this.miError = String(err?.message || err);
      } finally {
        if (request === this.miRequest) {
          this.miLoading = false;
          cx.notify();
        }
      }
    });
  }

  selectInitialModelInfoOption() {
    const options = this.miCard?.options ?? [];
    const fixed = String(this.miCard?.fixed_effort || "").trim().toLowerCase();
    const match = fixed
      ? options.find((option) => String(option.effort || "").trim().toLowerCase() === fixed)
      : null;
    this.miSelectedOption = (match ?? options[0])?._id ?? "";
  }

  selectModelInfoOption(cx, id) {
    if (this.miFillBusy || this.miSelectedOption === id) return;
    if (!this.miCard?.options.some((option) => option._id === id)) return;
    this.miSelectedOption = id;
    this.resetModelInfoFill();
    this.miCopied = false;
    cx.notify();
  }

  modelInfoFillFields() {
    const card = this.miCard;
    const option = this.selectedModelInfoOption();
    if (!card?.fill_version || !card.enabled || !option) return [];
    const fields = [];
    const add = (field, label, current, marked, type = "number") => {
      const manual = marked.includes(field);
      if (current === "?" || current == null || manual) fields.push({ field, label, current, manual, type });
    };
    add("tools", "Tools", card.ref.tools, card.manual, "flag");
    add("json", "JSON", card.ref.json, card.manual, "flag");
    for (const field of ["code", "agent", "reason", "follow"]) {
      add(field, field[0].toUpperCase() + field.slice(1), card.base[field], card.manual);
    }
    if (option.effort || card.fixed_effort) {
      add("aa5", "AA5", option.aa5, option.manual);
      if (card.harness === "codex") add("fc2", "FC2", option.fc2, option.manual);
    }
    return fields;
  }

  resetModelInfoFill() {
    this.miFillOpen = false;
    this.miFillDraft = {};
    this.miFillError = "";
    for (const input of Object.values(this.miFillInputs ?? {})) {
      try { input.release?.(); } catch (_e) {}
    }
    this.miFillInputs = {};
  }

  setModelInfoFill(field, value) {
    if (this.miFillBusy) return;
    this.miFillError = "";
    const item = this.modelInfoFillFields().find((item) => item.field === field);
    if (!item) return;
    if (value == null || String(value).trim() === "") {
      if (item.manual) this.miFillDraft[field] = null;
      else delete this.miFillDraft[field];
    } else if (item.manual && String(value) === String(item.current)) {
      delete this.miFillDraft[field];
    } else {
      this.miFillDraft[field] = value;
    }
  }

  openModelInfoFill(cx) {
    if (this.miFillBusy || this.miFillOpen) return;
    this.resetModelInfoFill();
    for (const item of this.modelInfoFillFields()) {
      if (item.type !== "number") continue;
      const input = InputState.new({ placeholder: "0–100" });
      input.set_value(item.manual ? String(item.current) : "");
      input.on("change", (_e, cx) => {
        if (input !== this.miFillInputs[item.field]) return;
        this.setModelInfoFill(item.field, input.value());
        cx.notify();
      });
      input.on("submit", (_e, cx) => {
        if (input === this.miFillInputs[item.field]) this.saveModelInfoFill(cx);
      });
      this.miFillInputs[item.field] = input;
    }
    this.miFillOpen = true;
    cx.notify();
  }

  cancelModelInfoFill(cx) {
    if (this.miFillBusy) return;
    this.resetModelInfoFill();
    cx.notify();
  }

  modelInfoFillPatch(fields) {
    const patch = {};
    for (const { field, type, manual } of fields) {
      if (!Object.hasOwn(this.miFillDraft, field)) continue;
      const value = this.miFillDraft[field];
      if (value === null && manual) {
        patch[field] = null;
        continue;
      }
      const text = String(value).trim().replace(",", ".");
      if (type === "flag" ? !/^[01]$/.test(text) : !/^\d+(?:\.\d+)?$/.test(text) || Number(text) > 100) return null;
      patch[field] = Number(text);
    }
    return patch;
  }

  saveModelInfoFill(cx) {
    const patch = this.modelInfoFillPatch(this.modelInfoFillFields());
    if (!patch || !Object.keys(patch).length || this.miFillBusy) return;
    const request = ++this.miFillRequest;
    const target = this.target;
    const selected = this.miSelectedOption;
    const scope = this.modelInfoArgs().slice(3);
    const args = ["jev", "cards", "fill", ...scope, "--version", this.miCard.fill_version,
      "--effort", this.selectedModelInfoOption().effort, "--values", JSON.stringify(patch)];
    const current = () => request === this.miFillRequest && selected === this.miSelectedOption &&
      target === this.target && JSON.stringify(scope) === JSON.stringify(this.modelInfoArgs().slice(3));
    this.miFillBusy = true;
    this.miFillError = "";
    cx.notify();
    return cx.spawn(async (cx) => {
      try {
        const card = normalizeModelInfoCard(await target.pool(args));
        if (!current()) return;
        if (!card || card.model !== this.miModel || card.harness !== this.miHarness) {
          throw new Error("Unexpected model card response. Reopen this card to check the saved values.");
        }
        this.miCard = card;
        this.miCopied = false;
        this.resetModelInfoFill();
        if (!this.selectedModelInfoOption()) this.selectInitialModelInfoOption();
      } catch (err) {
        if (current()) this.miFillError = String(err?.message || err);
      } finally {
        if (request === this.miFillRequest) {
          this.miFillBusy = false;
          cx.notify();
        }
      }
    });
  }

  selectedModelInfoOption() {
    return (this.miCard?.options ?? []).find((option) => option._id === this.miSelectedOption) ?? null;
  }

  modelInfoFragment() {
    const option = this.selectedModelInfoOption();
    if (!option?.key) return "";
    // Same shape as questions.model.criteria: { [option key]: criterion }.
    return JSON.stringify({ [option.key]: option.criterion }, null, 2);
  }

  copyModelInfoFragment(cx) {
    const text = this.modelInfoFragment();
    if (!text || typeof cx?.write_to_clipboard !== "function") return;
    try {
      cx.write_to_clipboard(text);
      this.miCopied = true;
      cx.notify();
      const timer = ++this.miCopyTimer;
      cx.timer.after(1500, (cx) => {
        if (this.miCopyTimer !== timer) return;
        this.miCopied = false;
        cx.notify();
      });
    } catch (_e) {}
  }

  saveJevConfig(cx, flags, noticeText = "") {
    if (this.busy) return;
    const targetMachine = this.target.machine;
    const statusSeq = ++this.jevStatusSeq;
    this.busy = true;
    this.busyLabel = "Saving JEV settings…";
    this.jevError = "";
    this.jevNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["config", "set", ...flags]);
        if (targetMachine !== this.target.machine) return;
        if (st.defaults) this.defaults = st.defaults;
        if (st.spaces) publishSpaceOverrides(st.spaces, this.target.machine);
        const rep = await this.target.pool(["jev", "status"]);
        if (targetMachine !== this.target.machine || statusSeq !== this.jevStatusSeq) return;
        this.jevStatus = rep;
        if (flags.some((f) => /^--jev-(opencode-key|account|proxy)=/.test(f))) {
          ++this.jevTestSeq;
          ++this.jevCardTestSeq;
          this.jevTestResult = null;
          this.jevCardTestResult = null;
          this.jevCardNotice = "";
          this.jevCardError = "";
        }
        await this.refreshLoadedJevPriorities(cx);
        if (noticeText) this.jevNotice = noticeText;
        run("usage-bar.sync");
      } catch (err) {
        if (targetMachine !== this.target.machine) return;
        this.jevError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  saveJevOpencodeKey(cx) {
    if (this.showRemoteSetupHint("Add API key")) return;
    const val = (this.jevOpencodeKeyInput?.value() ?? this.jevOpencodeKeyValue ?? "").trim();
    if (!val) {
      this.jevError = "Paste an OpenCode API key first, or click Clear to use your connected OpenCode account.";
      cx.notify();
      return;
    }
    this.jevOpencodeKeyValue = "";
    this.jevOpencodeKeyInput?.set_value("");
    this.saveJevConfig(cx, [`--jev-opencode-key=${val}`], "OpenCode JEV API key saved.");
  }

  testJevRouter(cx) {
    if (this.jevTesting) return;
    const targetMachine = this.target.machine;
    const seq = ++this.jevTestSeq;
    const statusSeq = ++this.jevStatusSeq;
    this.jevTesting = true;
    this.jevError = "";
    this.jevNotice = "";
    this.jevTestResult = null;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool(["jev", "test"]);
        if (targetMachine !== this.target.machine || seq !== this.jevTestSeq) return;
        this.jevTestResult = res;
        if (res?.status && statusSeq === this.jevStatusSeq) this.jevStatus = res.status;
        if (res?.ok) {
          this.jevNotice = `JEV OK · ${res.provider} · ${res.model} · ${res.latency_ms}ms (choice: ${res.choice})`;
        } else {
          this.jevError = res?.error || "JEV test failed";
        }
      } catch (err) {
        if (targetMachine !== this.target.machine || seq !== this.jevTestSeq) return;
        this.jevError = String(err?.message || err);
      } finally {
        if (seq === this.jevTestSeq) this.jevTesting = false;
        cx.notify();
      }
    });
  }

  testJevCardBackend(cx) {
    if (this.target.machine || this.jevCardTesting) return;
    const targetMachine = this.target.machine;
    const seq = ++this.jevCardTestSeq;
    const statusSeq = ++this.jevStatusSeq;
    this.jevCardTesting = true;
    this.jevCardError = "";
    this.jevCardNotice = "";
    this.jevCardTestResult = null;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool(["jev", "test", "--cards"]);
        if (targetMachine !== this.target.machine || seq !== this.jevCardTestSeq) return;
        this.jevCardTestResult = res;
        if (res?.status && statusSeq === this.jevStatusSeq) this.jevStatus = res.status;
        if (res?.ok) {
          this.jevCardNotice = `Backend OK · ${res.provider} · ${res.model} · ${res.latency_ms}ms`;
        } else {
          this.jevCardError = res?.error || "Model matching JEV test failed";
        }
      } catch (err) {
        if (targetMachine !== this.target.machine || seq !== this.jevCardTestSeq) return;
        this.jevCardError = String(err?.message || err);
      } finally {
        if (seq === this.jevCardTestSeq) this.jevCardTesting = false;
        cx.notify();
      }
    });
  }

  toggleAccountModelGlobal(cx, account, modelId, nextEnabled) {
    if (this.busy || !account?.id || !modelId) return;
    this.busy = true;
    this.busyLabel = `Updating models for ${account.label}…`;
    this.settingsError = "";
    cx.notify();

    const flagArg = nextEnabled ? `--enable-model=${modelId}` : `--disable-model=${modelId}`;
    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["set", account.id, flagArg]);
        if (Array.isArray(st.accounts)) this.accounts = st.accounts;
        if (st.spaces) this.updateLaunchModes(st.spaces);
        run("usage-bar.sync");
      } catch (err) {
        this.settingsError = String(err?.message || err);
        if (this.view === "limits") this.limitsError = this.settingsError;
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  setAccountAllModelsGlobal(cx, account, enableAll, allModelIds) {
    if (this.busy || !account?.id) return;
    this.busy = true;
    this.busyLabel = `Updating models for ${account.label}…`;
    this.settingsError = "";
    cx.notify();

    const flagArg = enableAll
      ? `--enable-model=${allModelIds.join(",")}`
      : "--enabled-models=";
    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["set", account.id, flagArg]);
        if (Array.isArray(st.accounts)) this.accounts = st.accounts;
        if (st.spaces) this.updateLaunchModes(st.spaces);
        run("usage-bar.sync");
      } catch (err) {
        this.settingsError = String(err?.message || err);
        if (this.view === "limits") this.limitsError = this.settingsError;
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  togglePopupModelGlobal(cx, modelId, nextEnabled) {
    if (this.popupBusy || !this.account?.id || !modelId) return;
    this.popupBusy = true;
    cx.notify();

    const flagArg = nextEnabled ? `--enable-model=${modelId}` : `--disable-model=${modelId}`;
    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["set", this.account.id, flagArg]);
        const updated = (st.accounts ?? []).find((a) => a.id === this.account.id);
        if (updated) this.account = updated;
        run("usage-bar.sync");
      } catch (_err) {
      } finally {
        this.popupBusy = false;
        cx.notify();
      }
    });
  }

  toggleAccountEffortGlobal(cx, account, modelId, effort, nextEnabled) {
    if (this.busy || !account?.id || !modelId || !effort) return;
    this.busy = true;
    this.busyLabel = `Updating ${modelId} (${effort})…`;
    this.settingsError = "";
    cx.notify();

    const flagArg = nextEnabled ? `--enable-effort=${modelId}:${effort}` : `--disable-effort=${modelId}:${effort}`;
    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["set", account.id, flagArg]);
        if (Array.isArray(st.accounts)) this.accounts = st.accounts;
        if (st.spaces) this.updateLaunchModes(st.spaces);
        run("usage-bar.sync");
      } catch (err) {
        this.settingsError = String(err?.message || err);
        if (this.view === "limits") this.limitsError = this.settingsError;
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  togglePopupEffortGlobal(cx, modelId, effort, nextEnabled) {
    if (this.popupBusy || !this.account?.id || !modelId || !effort) return;
    this.popupBusy = true;
    cx.notify();

    const flagArg = nextEnabled ? `--enable-effort=${modelId}:${effort}` : `--disable-effort=${modelId}:${effort}`;
    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["set", this.account.id, flagArg]);
        const updated = (st.accounts ?? []).find((a) => a.id === this.account.id);
        if (updated) this.account = updated;
        run("usage-bar.sync");
      } catch (_err) {
      } finally {
        this.popupBusy = false;
        cx.notify();
      }
    });
  }

  renderEffortChips(t, idPrefix, levels, disabledSet, globalDisabledSet, busy, onToggle) {
    if (!Array.isArray(levels) || levels.length === 0) return null;
    return h_flex()
      .gap(4)
      .items_center()
      .flex_wrap()
      .children(
        levels.map((rawLv) => {
          const lv = String(rawLv || "").trim().toLowerCase();
          const enabled = !disabledSet.has(lv);
          const hasGlobalRef = globalDisabledSet instanceof Set;
          const globEnabled = hasGlobalRef ? !globalDisabledSet.has(lv) : enabled;
          const isOverride = hasGlobalRef && enabled !== globEnabled;
          const tip = hasGlobalRef
            ? isOverride
              ? `Reasoning effort "${lv}": ${enabled ? "enabled" : "disabled"} (Space override; global: ${globEnabled ? "enabled" : "disabled"}). Click to toggle.`
              : `Reasoning effort "${lv}": ${enabled ? "enabled" : "disabled"} (inheriting global). Click to toggle.`
            : `Reasoning effort "${lv}": ${enabled ? "enabled" : "disabled"} globally on this account. Click to toggle.`;
          return h_flex()
            .id(`${idPrefix}-${lv}`)
            .h(18)
            .px(5)
            .items_center()
            .flex_none()
            .rounded(4)
            .border_1()
            .border_color(enabled ? t.accent : t.border)
            .bg(enabled ? t.selected : t.background)
            .text_size(9)
            .font_medium()
            .text_color(enabled ? t.foreground : t.dim)
            .when(!enabled, (el) => el.opacity(0.45))
            .when(!busy, (el) =>
              el
                .cursor_pointer()
                .hover((s) => s.bg(t.hover).text_color(t.foreground))
                .on_click((_e, cx) => {
                  cx.stop_propagation();
                  onToggle(cx, lv, !enabled);
                })
            )
            .tooltip(tip)
            .child(isOverride ? `${lv}*` : lv);
        })
      );
  }

  enableAllPopupModelsGlobal(cx) {
    if (this.popupBusy || !this.account?.id) return;
    this.popupBusy = true;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const models = catalogModelsForAccount(this.account, this.snapshot);
        const st = await this.target.pool(["set", this.account.id, `--enable-model=${models.map((m) => m._fid).join(",")}`]);
        const updated = (st.accounts ?? []).find((a) => a.id === this.account.id);
        if (updated) this.account = updated;
        run("usage-bar.sync");
      } catch (_err) {
      } finally {
        this.popupBusy = false;
        cx.notify();
      }
    });
  }

  assignProfileProxy(cx, profile, proxyVal) {
    this.profileProxyPickerId = null;
    if (this.busy || !profile) {
      cx.notify();
      return;
    }
    const cur = profile.sandbox_proxy || "same_as_account";
    if (cur === proxyVal) {
      cx.notify();
      return;
    }
    this.busy = true;
    this.busyLabel = `Updating proxy for ${profile.name}…`;
    this.profileError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const isOrch = Boolean(profile.orchestrator);
        const cmd = isOrch
          ? ["orchestrator", "set", profile.harness, `--sandbox-proxy=${proxyVal}`]
          : ["profile", "set", profile.id, `--sandbox-proxy=${proxyVal}`];
        const res = await this.target.pool(cmd);
        if (Array.isArray(res.profiles)) this.profiles = res.profiles;
        if (Array.isArray(res.orchestrators)) this.orchestrators = res.orchestrators;
        if (res.spaces) publishSpaceOverrides(res.spaces, this.target.machine);
        run("usage-bar.sync");
      } catch (err) {
        this.profileError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  startAddProfile(cx, harness) {
    this.addingProfileHarness = harness;
    this.editingProfile = null;
    this.profileNameValue = "";
    this.profilePromptValue = "";
    this.profileError = "";
    this.confirmDeleteProfileId = null;
    this.profileAccPickerId = null;
    this.profileHostPickerId = null;
    this.profileHostSearch?.set_value("");
    this.profileProxyPickerId = null;
    this.profileNameInput?.set_value("");
    this.profilePromptInput?.set_value("");
    cx.notify();
    cx.timer.after(30, () => this.profileNameInput?.focus());
  }

  startEditProfile(cx, profile) {
    if (!profile) return;
    this.editingProfile = profile;
    this.addingProfileHarness = null;
    this.profileNameValue = profile.name || "";
    this.profilePromptValue = profile.system_prompt || "";
    this.profileError = "";
    this.confirmDeleteProfileId = null;
    this.profileAccPickerId = null;
    this.profileHostPickerId = null;
    this.profileHostSearch?.set_value("");
    this.profileProxyPickerId = null;
    this.profileNameInput?.set_value(this.profileNameValue);
    this.profilePromptInput?.set_value(this.profilePromptValue);
    cx.notify();
    cx.timer.after(30, () => this.profilePromptInput?.focus());
  }

  cancelProfileForm(cx) {
    this.addingProfileHarness = null;
    this.editingProfile = null;
    this.profileError = "";
    cx.notify();
  }

  submitProfileForm(cx) {
    if (this.editingProfile) {
      this.submitEditProfile(cx);
    } else if (this.addingProfileHarness) {
      this.submitAddProfile(cx);
    }
  }

  submitAddProfile(cx) {
    if (this.busy || !this.addingProfileHarness) return;
    const name = (this.profileNameInput?.value() ?? this.profileNameValue ?? "").trim();
    const systemPrompt = (this.profilePromptInput?.value() ?? this.profilePromptValue ?? "").trim();
    if (!name) {
      this.profileError = "Enter a profile name (lowercase letters, digits, - or _).";
      this.profileNameInput?.focus();
      cx.notify();
      return;
    }

    const harness = this.addingProfileHarness;
    this.busy = true;
    this.busyLabel = `Creating ${harness}/${name}…`;
    this.profileError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const args = ["profile", "add", harness, name];
        if (systemPrompt) args.push(`--system-prompt=${systemPrompt}`);
        const res = await this.target.pool(args);
        if (Array.isArray(res.profiles)) this.profiles = res.profiles;
        if (res.defaults) this.defaults = res.defaults;
        this.addingProfileHarness = null;
        this.profileNameValue = "";
        this.profilePromptValue = "";
        run("usage-bar.sync");
        notify({
          title: `Profile ${harness}/${name} created`,
          body: "Click Open tab to configure skills & MCP interactively.",
          level: "info",
        });
      } catch (err) {
        this.profileError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  submitEditProfile(cx) {
    if (this.busy || !this.editingProfile) return;
    const target = this.editingProfile;
    const name = (this.profileNameInput?.value() ?? this.profileNameValue ?? "").trim();
    const systemPrompt = (this.profilePromptInput?.value() ?? this.profilePromptValue ?? "").trim();
    if (!name) {
      this.profileError = "Enter a profile name (lowercase letters, digits, - or _).";
      this.profileNameInput?.focus();
      cx.notify();
      return;
    }

    this.busy = true;
    this.busyLabel = `Saving ${target.id}…`;
    this.profileError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const args = ["profile", "set", target.id, `--name=${name}`, `--system-prompt=${systemPrompt}`];
        const res = await this.target.pool(args);
        if (Array.isArray(res.profiles)) this.profiles = res.profiles;
        if (res.defaults) this.defaults = res.defaults;
        if (res.spaces) publishSpaceOverrides(res.spaces, this.target.machine);
        this.editingProfile = null;
        this.profileNameValue = "";
        this.profilePromptValue = "";
        run("usage-bar.sync");
        notify({
          title: `Profile ${res.profile?.id || `${target.harness}/${name}`} saved`,
          body: systemPrompt ? "System prompt will be applied inside the harness on launch." : "Profile updated.",
          level: "info",
        });
      } catch (err) {
        this.profileError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  toggleProfileEnabled(cx, profile) {
    if (this.busy || !profile) return;
    this.busy = true;
    this.busyLabel = `Updating ${profile.id}…`;
    this.profileError = "";
    this.confirmDeleteProfileId = null;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool(["profile", "set", profile.id, `--enabled=${!profile.enabled}`]);
        if (Array.isArray(res.profiles)) this.profiles = res.profiles;
        run("usage-bar.sync");
      } catch (err) {
        this.profileError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  deleteProfile(cx, profile) {
    if (this.busy || !profile) return;
    if (this.confirmDeleteProfileId !== profile.id) {
      this.confirmDeleteProfileId = profile.id;
      cx.notify();
      return;
    }
    this.confirmDeleteProfileId = null;
    this.busy = true;
    this.busyLabel = `Deleting ${profile.id}…`;
    this.profileError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["profile", "remove", profile.id]);
        if (this.editingProfile?.id === profile.id) {
          this.editingProfile = null;
        }
        if (Array.isArray(st.profiles)) this.profiles = st.profiles;
        if (st.spaces) publishSpaceOverrides(st.spaces, this.target.machine);
        run("usage-bar.sync");
      } catch (err) {
        this.profileError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  selectedAccountForProfile(profile) {
    const chosen = this.profileAccountChoice?.[profile.id];
    const matching = this.accounts.filter((a) => a.harness === profile.harness &&
      !isAPIKeyAccount(a));
    if (chosen && matching.some((a) => a.id === chosen)) return chosen;
    const authed = matching.find((a) => this.snapshots[a.id]?.status === "ok");
    return authed?.id || matching[0]?.id || "auto";
  }

  showRemoteSetupHint(action) {
    if (!this.target.machine) return false;
    notify({ title: `${action} on ${this.target.label}`, body: "Set up credentials on that machine.", level: "info" });
    return true;
  }

  /**
   * Launch a terminal, orchestrator, profile editor, or worker history resume in either
   * the configured external terminal emulator (local only) or a built-in Herdr tab.
   */
  launchPoolTarget({ name, cwd, spaceId = "", poolArgs = null, argv = null, useExternal = true }) {
    const customTerm = String(this.defaults?.default_terminal || "").trim();
    const launchArgv = Array.isArray(argv)
      ? argv
      : Array.isArray(poolArgs)
        ? this.target.programArgs("herdr-pool", poolArgs)
        : [];
    const shouldExternal = useExternal && !this.target.machine && customTerm !== "";
    if (shouldExternal) {
      const localPoolBin = `${home()}/.local/bin/herdr-pool`;
      const openArgs = ["open-terminal"];
      if (cwd) openArgs.push("--cwd", cwd);
      if (name) openArgs.push("--title", name);
      if (launchArgv.length > 0) openArgs.push("--", ...launchArgv);
      const promise = exec(localPoolBin, openArgs, { timeout: 10000 });
      if (promise && typeof promise.then === "function") {
        promise
          .then((res) => {
            if (res && res.code !== 0) {
              const msg = String(res.stderr || res.stdout || `herdr-pool open-terminal exited ${res.code}`).trim();
              notify({ title: "Could not open external terminal", body: msg, level: "error" });
            }
          })
          .catch((err) => {
            notify({ title: "Could not open external terminal", body: String(err?.message || err), level: "error" });
          });
      }
      if (this.overlayId) closeOverlay(this.overlayId);
      return;
    }
    run("tab.new", {
      name,
      folder: cwd,
      ...(spaceId ? { space: spaceId } : {}),
      ...(launchArgv.length > 0 ? { argv: launchArgv } : {}),
      focus: true,
    });
    if (this.overlayId) closeOverlay(this.overlayId);
  }

  /** Open a fresh shell terminal in the active Space's working directory. */
  openTerminalSession() {
    const space = activeSpace();
    if ((space?.machine ?? null) !== this.target.machine) return;
    const { cwd } = this.spaceFolders(space);
    this.launchPoolTarget({
      name: "Terminal",
      cwd,
      spaceId: space?.id || "",
    });
  }

  openOrchestratorInTab(harnessOrProfile, explicitAccId = "auto", explicitAccLabel = "", explicitModel = "") {
    const harness = typeof harnessOrProfile === "string" ? harnessOrProfile : harnessOrProfile?.harness;
    if (!harness) return;
    const accId = explicitAccId || "auto";
    const space = activeSpace();
    if ((space?.machine ?? null) !== this.target.machine) return;
    const { folder: spaceFolder, cwd } = this.spaceFolders(space);
    let accLabel = explicitAccLabel;
    if (!accLabel && accId !== "auto") {
      const found = (this.accounts ?? []).find((a) => a.id === accId);
      if (found?.label) accLabel = found.label;
    }
    const args = [
      "run",
      "--orchestrator",
      harness,
      "--autonomous",
      "--account",
      accId,
      "--cwd",
      cwd,
    ];
    if (explicitModel) args.push("--model", explicitModel);
    if (spaceFolder) args.push("--space", spaceFolder);
    if (space?.id) args.push("--space-id", space.id);
    this.launchPoolTarget({
      name: accLabel
        ? `${harnessBadgeLabel(harness)} · Orchestrator (${accLabel})`
        : `${harnessBadgeLabel(harness)} · Orchestrator`,
      cwd,
      spaceId: space?.id || "",
      poolArgs: args,
      useExternal: false,
    });
  }

  openProfileAsOrchestratorInTab(profile, explicitAccId = "auto", explicitAccLabel = "", explicitModel = "") {
    if (!profile?.id || !profile?.harness) return;
    const accId = explicitAccId || "auto";
    const space = activeSpace();
    if ((space?.machine ?? null) !== this.target.machine) return;
    const { folder: spaceFolder, cwd } = this.spaceFolders(space);
    let accLabel = explicitAccLabel;
    if (!accLabel && accId !== "auto") {
      const found = (this.accounts ?? []).find((a) => a.id === accId);
      if (found?.label) accLabel = found.label;
    }
    const args = [
      "run",
      "--as-orchestrator",
      "--profile",
      profile.id,
      "--autonomous",
      "--account",
      accId,
      "--cwd",
      cwd,
    ];
    if (explicitModel) args.push("--model", explicitModel);
    if (spaceFolder) args.push("--space", spaceFolder);
    if (space?.id) args.push("--space-id", space.id);
    this.launchPoolTarget({
      name: accLabel
        ? `${harnessBadgeLabel(profile.harness)} · ${profile.name} (${accLabel})`
        : `${harnessBadgeLabel(profile.harness)} · ${profile.name}`,
      cwd,
      spaceId: space?.id || "",
      poolArgs: args,
      useExternal: false,
    });
  }

  openProfileInTab(profile, explicitAccId = "auto") {
    if (!profile) return;
    if (profile.orchestrator) {
      this.openOrchestratorInTab(profile, explicitAccId);
      return;
    }
    const accId = explicitAccId || "auto";
    const space = activeSpace();
    if ((space?.machine ?? null) !== this.target.machine) return;
    const { folder: spaceFolder } = this.spaceFolders(space);
    const folder = terminalFolders(space).cwd;
    const args = [
      "run",
      "--edit-profile",
      "--autonomous",
      "--profile",
      profile.id,
      "--account",
      accId,
      "--cwd",
      folder,
    ];
    if (spaceFolder) args.push("--space", spaceFolder);
    if (space?.id) args.push("--space-id", space.id);
    this.launchPoolTarget({
      name: `${harnessBadgeLabel(profile.harness)} · ${profile.name}`,
      cwd: folder,
      spaceId: space?.id || "",
      poolArgs: args,
      useExternal: false,
    });
  }

  openProfileFolder(cx, profile) {
    if (!profile?.path) return;
    if (this.target.machine) {
      const space = activeSpace();
      if (space?.machine !== this.target.machine) return;
      run("tab.new", { name: `dir: ${profile.path}`, space: space.id, folder: profile.path, focus: true });
      return;
    }
    cx.spawn(async () => {
      try {
        await exec("xdg-open", [profile.path], { timeout: 10000 });
      } catch (_e) {
        run("tab.new", {
          name: `dir: ${profile.name}`,
          folder: profile.path,
          focus: true,
        });
      }
    });
  }

  syncHcTemplates(cx) {
    if (this.busy) return;
    this.busy = true;
    this.busyLabel = "Syncing hc templates…";
    this.profileError = "";
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool(["sync-templates"]);
        const count = Array.isArray(res.synced) ? res.synced.length : 0;
        notify({
          title: "hc templates synced",
          body: `${count} profile template${count === 1 ? "" : "s"} written to ~/.config/herdr-core/templates`,
          level: "info",
        });
      } catch (err) {
        this.profileError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  // --- Profile Edit modal actions (General + MCP + Skills) ---

  loadProfileInspection(cx) {
    if (!this.peProfile?.id) {
      this.peLoading = false;
      this.peError = "No profile selected.";
      cx.notify();
      return;
    }
    this.peLoading = true;
    this.peError = "";
    cx.notify();

    const isOrch = Boolean(this.peProfile.orchestrator);
    const targetId = isOrch ? this.peProfile.harness : this.peProfile.id;
    cx.spawn(async (cx) => {
      try {
        const insp = await this.target.pool(isOrch ? ["orchestrator", "inspect", targetId] : ["profile", "inspect", targetId]);
        this.peInspection = insp;
        if (insp?.profile) {
          this.peProfile = insp.profile;
          this.peNameValue = insp.profile.name || "";
          this.pePromptValue = insp.profile.system_prompt || "";
          this.peExtraROValue = Array.isArray(insp.profile.extra_ro_paths) ? insp.profile.extra_ro_paths.join(", ") : "";
          this.peExtraRWValue = Array.isArray(insp.profile.extra_rw_paths) ? insp.profile.extra_rw_paths.join(", ") : "";
          this.peAllowBrowser = Boolean(insp.profile.allow_browser);
          this.peNameInput?.set_value(this.peNameValue);
          this.pePromptInput?.set_value(this.pePromptValue);
          this.peExtraROInput?.set_value(this.peExtraROValue);
          this.peExtraRWInput?.set_value(this.peExtraRWValue);
        }
        this.peError = "";
      } catch (err) {
        this.peError = String(err?.message || err);
      } finally {
        this.peLoading = false;
        cx.notify();
      }
    });
  }

  toggleProfileEditBrowser(cx) {
    if (this.peBusy || !this.peProfile?.id || this.peProfile.orchestrator) return;
    const next = !this.peAllowBrowser;
    const targetId = this.peProfile.id;
    this.peBusy = true;
    this.peBusyLabel = next ? "Enabling Pool browser…" : "Disabling Pool browser…";
    this.peError = "";
    this.peNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool(["profile", "set", targetId, `--allow-browser=${String(next)}`]);
        if (res?.profile) {
          this.peProfile = res.profile;
        } else {
          this.peProfile = { ...this.peProfile, allow_browser: next };
        }
        if (this.peInspection?.profile) {
          this.peInspection = { ...this.peInspection, profile: this.peProfile };
        }
        this.peAllowBrowser = Boolean(this.peProfile?.allow_browser);
        this.peNotice = this.peAllowBrowser
          ? `Browser enabled live for ${this.peProfile.id}`
          : `Browser disabled live for ${this.peProfile.id}`;
        run("usage-bar.sync");
      } catch (err) {
        this.peError = String(err?.message || err);
      } finally {
        this.peBusy = false;
        this.peBusyLabel = "";
        cx.notify();
      }
    });
  }

  saveProfileEditGeneral(cx) {
    if (this.peBusy || !this.peProfile?.id) return;
    const isOrch = Boolean(this.peProfile.orchestrator);
    const name = (this.peNameInput?.value() ?? this.peNameValue ?? "").trim();
    const systemPrompt = (this.pePromptInput?.value() ?? this.pePromptValue ?? "").trim();
    const extraRO = (this.peExtraROInput?.value() ?? this.peExtraROValue ?? "").trim();
    const extraRW = (this.peExtraRWInput?.value() ?? this.peExtraRWValue ?? "").trim();
    if (!isOrch && !name) {
      this.peError = "Enter a profile name (lowercase letters, digits, - or _).";
      this.peNameInput?.focus();
      cx.notify();
      return;
    }

    const oldId = this.peProfile.id;
    const orchHarness = this.peProfile.harness;
    this.peBusy = true;
    this.peBusyLabel = isOrch ? "Saving orchestrator…" : "Saving profile…";
    this.peError = "";
    this.peNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const args = isOrch
          ? [
              "orchestrator",
              "set",
              orchHarness,
              `--system-prompt=${systemPrompt}`,
              `--extra-ro=${extraRO || "none"}`,
              `--extra-rw=${extraRW || "none"}`,
            ]
          : [
              "profile",
              "set",
              oldId,
              `--name=${name}`,
              `--system-prompt=${systemPrompt}`,
              `--extra-ro=${extraRO || "none"}`,
              `--extra-rw=${extraRW || "none"}`,
              `--allow-browser=${this.peAllowBrowser ? "true" : "false"}`,
            ];
        const res = await this.target.pool(args);
        if (isOrch && res?.orchestrator) {
          this.peProfile = res.orchestrator;
        } else if (res?.profile) {
          this.peProfile = res.profile;
        }
        const insp = await this.target.pool(
          isOrch ? ["orchestrator", "inspect", orchHarness] : ["profile", "inspect", this.peProfile.id]
        );
        this.peInspection = insp;
        if (insp?.profile) {
          this.peProfile = insp.profile;
          this.peAllowBrowser = Boolean(insp.profile.allow_browser);
        }
        this.peNotice = `Saved ${this.peProfile.id}`;
        run("usage-bar.sync");
      } catch (err) {
        this.peError = String(err?.message || err);
      } finally {
        this.peBusy = false;
        this.peBusyLabel = "";
        cx.notify();
      }
    });
  }

  resetOrchestratorPrompt(cx) {
    if (this.peBusy || !this.peProfile?.orchestrator) return;
    const orchHarness = this.peProfile.harness;
    this.peBusy = true;
    this.peBusyLabel = "Restoring default Team Lead prompt…";
    this.peError = "";
    this.peNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        await this.target.pool(["orchestrator", "reset-prompt", orchHarness]);
        const insp = await this.target.pool(["orchestrator", "inspect", orchHarness]);
        this.peInspection = insp;
        if (insp?.profile) {
          this.peProfile = insp.profile;
          this.pePromptValue = insp.profile.system_prompt || "";
          this.pePromptInput?.set_value(this.pePromptValue);
        }
        this.peNotice = "Restored default Team Lead system prompt";
        run("usage-bar.sync");
      } catch (err) {
        this.peError = String(err?.message || err);
      } finally {
        this.peBusy = false;
        this.peBusyLabel = "";
        cx.notify();
      }
    });
  }

  defaultMcpTemplateForHarness(harness) {
    if (harness === "opencode") {
      return JSON.stringify(
        {
          type: "local",
          command: ["/usr/bin/node", "/path/to/server.js"],
          environment: {},
        },
        null,
        2
      );
    }
    return JSON.stringify(
      {
        command: "/usr/bin/node",
        args: ["/path/to/server.js"],
        env: {},
      },
      null,
      2
    );
  }

  startAddMcpServer(cx) {
    this.peEditingMcpName = "__new__";
    this.peMcpNameValue = "";
    this.peMcpJsonValue = this.defaultMcpTemplateForHarness(this.peProfile?.harness);
    this.peConfirmDeleteMcp = null;
    this.peError = "";
    this.peNotice = "";
    this.peMcpNameInput?.set_value("");
    this.peMcpJsonInput?.set_value(this.peMcpJsonValue);
    cx.notify();
    cx.timer.after(30, () => this.peMcpNameInput?.focus());
  }

  startEditMcpServer(cx, srv) {
    if (!srv) return;
    this.peEditingMcpName = srv.name;
    this.peMcpNameValue = srv.name;
    this.peMcpJsonValue = srv.raw_json || JSON.stringify(srv.config || {}, null, 2);
    this.peConfirmDeleteMcp = null;
    this.peError = "";
    this.peNotice = "";
    this.peMcpNameInput?.set_value(this.peMcpNameValue);
    this.peMcpJsonInput?.set_value(this.peMcpJsonValue);
    cx.notify();
    cx.timer.after(30, () => this.peMcpJsonInput?.focus());
  }

  cancelMcpEdit(cx) {
    this.peEditingMcpName = null;
    this.peMcpNameValue = "";
    this.peMcpJsonValue = "";
    this.peError = "";
    cx.notify();
  }

  formatMcpJson(cx) {
    const raw = (this.peMcpJsonInput?.value() ?? this.peMcpJsonValue ?? "").trim();
    try {
      const parsed = JSON.parse(raw);
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
        this.peError = "MCP server config must be a JSON object ({ ... }).";
        cx.notify();
        return;
      }
      const pretty = JSON.stringify(parsed, null, 2);
      this.peMcpJsonValue = pretty;
      this.peMcpJsonInput?.set_value(pretty);
      this.peError = "";
      cx.notify();
    } catch (err) {
      this.peError = `Invalid JSON: ${err?.message || err}`;
      cx.notify();
    }
  }

  saveMcpServer(cx) {
    if (this.peBusy || !this.peProfile?.id || !this.peEditingMcpName) return;
    const isNew = this.peEditingMcpName === "__new__";
    const srvName = isNew
      ? (this.peMcpNameInput?.value() ?? this.peMcpNameValue ?? "").trim()
      : this.peEditingMcpName;
    const rawJson = (this.peMcpJsonInput?.value() ?? this.peMcpJsonValue ?? "").trim();

    if (!srvName) {
      this.peError = "Enter an MCP server name (letters, digits, ., -, _).";
      this.peMcpNameInput?.focus();
      cx.notify();
      return;
    }
    let parsed;
    try {
      parsed = JSON.parse(rawJson);
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
        throw new Error("Root value must be a JSON object");
      }
    } catch (err) {
      this.peError = `Invalid JSON: ${err?.message || err}`;
      this.peMcpJsonInput?.focus();
      cx.notify();
      return;
    }

    const normalizedJson = JSON.stringify(parsed);
    const isOrch = Boolean(this.peProfile.orchestrator);
    const targetId = isOrch ? this.peProfile.harness : this.peProfile.id;
    this.peBusy = true;
    this.peBusyLabel = `Saving MCP "${srvName}"…`;
    this.peError = "";
    this.peNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool([isOrch ? "orchestrator" : "profile", "mcp", "set", targetId, srvName, "--json", normalizedJson]);
        if (res?.inspection) {
          this.peInspection = res.inspection;
          if (res.inspection.profile) this.peProfile = res.inspection.profile;
        }
        this.peEditingMcpName = null;
        this.peMcpNameValue = "";
        this.peMcpJsonValue = "";
        this.peNotice = `Saved MCP server "${srvName}"`;
        run("usage-bar.sync");
      } catch (err) {
        this.peError = String(err?.message || err);
      } finally {
        this.peBusy = false;
        this.peBusyLabel = "";
        cx.notify();
      }
    });
  }

  deleteMcpServer(cx, srvName) {
    if (this.peBusy || !this.peProfile?.id || !srvName) return;
    if (this.peConfirmDeleteMcp !== srvName) {
      this.peConfirmDeleteMcp = srvName;
      this.peConfirmDeleteSkill = null;
      cx.notify();
      return;
    }
    this.peConfirmDeleteMcp = null;
    const isOrch = Boolean(this.peProfile.orchestrator);
    const targetId = isOrch ? this.peProfile.harness : this.peProfile.id;
    this.peBusy = true;
    this.peBusyLabel = `Deleting MCP "${srvName}"…`;
    this.peError = "";
    this.peNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool([isOrch ? "orchestrator" : "profile", "mcp", "remove", targetId, srvName]);
        if (res?.inspection) {
          this.peInspection = res.inspection;
          if (res.inspection.profile) this.peProfile = res.inspection.profile;
        }
        if (this.peEditingMcpName === srvName) {
          this.peEditingMcpName = null;
        }
        this.peNotice = `Removed MCP server "${srvName}"`;
        run("usage-bar.sync");
      } catch (err) {
        this.peError = String(err?.message || err);
      } finally {
        this.peBusy = false;
        this.peBusyLabel = "";
        cx.notify();
      }
    });
  }

  deleteProfileSkill(cx, skillName) {
    if (this.peBusy || !this.peProfile?.id || !skillName) return;
    if (this.peProfile.orchestrator && skillName === "herdr-pool-orchestrator") {
      this.peError = "Built-in herdr-pool-orchestrator skill cannot be removed from a system orchestrator.";
      cx.notify();
      return;
    }
    if (this.peConfirmDeleteSkill !== skillName) {
      this.peConfirmDeleteSkill = skillName;
      this.peConfirmDeleteMcp = null;
      cx.notify();
      return;
    }
    this.peConfirmDeleteSkill = null;
    const isOrch = Boolean(this.peProfile.orchestrator);
    const targetId = isOrch ? this.peProfile.harness : this.peProfile.id;
    this.peBusy = true;
    this.peBusyLabel = `Removing skill "${skillName}"…`;
    this.peError = "";
    this.peNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool([isOrch ? "orchestrator" : "profile", "skill", "remove", targetId, skillName]);
        if (res?.inspection) {
          this.peInspection = res.inspection;
          if (res.inspection.profile) this.peProfile = res.inspection.profile;
        }
        this.peNotice = `Removed skill "${skillName}"`;
        run("usage-bar.sync");
      } catch (err) {
        this.peError = String(err?.message || err);
      } finally {
        this.peBusy = false;
        this.peBusyLabel = "";
        cx.notify();
      }
    });
  }

  // --- Hindsight & opencode-router actions ---

  refreshHindsightStatus(cx, forceModels = false) {
    if (forceModels) this.hsForceModels = true;
    if (this.hsRefreshing) return;
    this.hsRefreshing = true;
    cx.spawn(async (cx) => {
      try {
        const service = this.target.program("herdr-hindsight", ["status"], { timeout: 10000 })
          .then((res) => res.code === 0 ? JSON.parse(res.stdout) : null).catch(() => null);
        const health = this.target.request(`${HINDSIGHT_URL}/health`)
          .then((res) => res.ok).catch(() => false);
        this.hsContainerStatus = await service;
        const includeModels = this.hsForceModels ||
          (this.settingsTab === "hindsight" && !this.hsPanel.draft && !this.hsPanel.drag);
        this.hsForceModels = false;
        const status = this.hsPriority.refresh({ envFile: this.hsContainerStatus?.env_file, includeModels });
        this.hsHealthOk = await health;
        await status;
      } finally {
        this.hsRefreshing = false;
        if (this.hsForceModels) this.refreshHindsightStatus(cx, true);
        cx.notify();
      }
    });
  }

  ensureAPIKeyForm(provider, scope, label, reset = false) {
    const id = `${provider}-${scope}`;
    if (this.apiKeyForms[id] && !reset) return;
    const prevValue = reset && this.apiKeyForms[id]?.input ? this.apiKeyForms[id].input.value() : "";
    const placeholder = `Paste ${label} ${scope === "override" ? "override key" : "API key"}`;
    const form = { input: InputState.new({ placeholder }), focused: false };
    form.input.set_masked(true);
    if (prevValue) form.input.set_value(prevValue);
    form.input.on("submit", (_e, cx) => this.addAPIKey(cx, provider, scope));
    form.input.on("focus", (_e, cx) => {
      form.focused = true;
      cx.notify();
    });
    form.input.on("blur", (_e, cx) => {
      form.focused = false;
      cx.notify();
    });
    this.apiKeyForms[id] = form;
  }

  refreshAPIKeyConfigs(cx) {
    if (this.apiKeyBusy) return;
    const refresh = ++this.apiKeyRefresh;
    cx.spawn(async (cx) => {
      const current = () => refresh === this.apiKeyRefresh && !this.apiKeyBusy;
      const load = async (provider) => {
        try {
          const cfg = await this.target.pool(["api-keys", provider, "list"]);
          if (current()) {
            if (!this.apiKeyConfigs[provider]) this.apiKeyErrors[provider] = "";
            this.apiKeyConfigs[provider] = cfg;
          }
        } catch (err) {
          if (!this.apiKeyConfigs[provider] && current()) {
            this.apiKeyErrors[provider] = String(err?.message || err);
          }
        }
      };
      const discover = async () => {
        try {
          const data = await this.target.pool(["api-keys", "providers"]);
          if (!current() || !Array.isArray(data?.providers)) return;
          this.apiKeyDiscoveryWarning = typeof data.warning === "string" ? data.warning : "";
          this.customAPIModelDiscovery = data.custom_model_discovery === true;
          const providers = new Map();
          for (const { id, label, base_url, editable } of data.providers) {
            if (!/^[a-z][a-z0-9-]{0,47}$/.test(id) || id === "openrouter" || id === "typesafe") continue;
            providers.set(id, {
              id,
              label: label || id,
              ...(base_url ? { base_url } : {}),
              editable: editable !== false && id !== GOOGLE_STUDIO,
            });
          }
          this.extraAPIKeyProviders = [...providers.values()];
          for (const { id, label } of this.extraAPIKeyProviders) {
            this.ensureAPIKeyForm(id, "shared", label);
            this.ensureAPIModelInput(id);
          }
          await Promise.all(this.extraAPIKeyProviders.map(({ id }) => load(id)));
        } catch (_e) {
          // Older Pool versions have no provider discovery. Their cards still load.
        }
      };
      await Promise.all([load("openrouter"), load("typesafe"), discover()]);
      cx.notify();
    });
  }

  isAPIKeyWorkerProvider(provider) {
    return isWorkerKeyProvider(provider) || (this.extraAPIKeyProviders ?? []).some((item) => item.id === provider) ||
      (this.view === "space-policy" && (this.accounts ?? []).some((account) =>
        account.provider === provider && Boolean(account.provider_label)));
  }

  apiKeyProviderLabel(provider) {
    return WORKER_KEY_LABELS.get(provider) || this.extraAPIKeyProviders?.find((item) => item.id === provider)?.label ||
      this.accounts?.find((account) => account.provider === provider)?.provider_label;
  }

  canRefreshAccountModelCatalog(account) {
    return this.isAPIKeyWorkerProvider(account?.provider)
      ? this.canDiscoverAPIModels(account.provider) ||
        (this.view === "space-policy" && Boolean(account?.provider_label))
      : canRefreshAccountModels(account);
  }

  canDiscoverAPIModels(provider) {
    return isWorkerKeyProvider(provider) || (this.customAPIModelDiscovery && this.isAPIKeyWorkerProvider(provider));
  }

  modelCatalogKey(account) {
    return this.isAPIKeyWorkerProvider(account?.provider) ? account.provider : account?.id;
  }

  ensureAPIModelInput(provider) {
    this.customAPIModelInputs ??= new Map();
    if (!this.customAPIModelInputs.has(provider)) {
      this.customAPIModelInputs.set(provider, InputState.new({ placeholder: "Raw model ID (e.g. vendor/model-name)" }));
    }
    return this.customAPIModelInputs.get(provider);
  }

  addCustomAPIProvider(cx) {
    if (this.apiKeyBusy) return;
    const label = this.customAPIProviderName.value().trim();
    const baseURL = this.customAPIProviderBaseURL.value().trim();
    if (!label || !baseURL) {
      this.apiKeyErrors["add-provider"] = "Enter a provider name and Base URL.";
      cx.notify();
      return;
    }
    this.apiKeyBusy = true;
    this.apiKeyErrors["add-provider"] = "";
    ++this.apiKeyRefresh;
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const result = await this.target.pool(["api-keys", "add-provider", `--label=${label}`, `--base-url=${baseURL}`]);
        const provider = result?.provider;
        if (!provider?.id) throw new Error("Herdr Pool returned an invalid provider response.");
        this.apiKeyConfigs[provider.id] = result.config ?? {};
        this.extraAPIKeyProviders = [...this.extraAPIKeyProviders.filter((item) => item.id !== provider.id), {
          id: provider.id, label: provider.label || label, base_url: provider.base_url || baseURL, editable: true,
        }];
        this.ensureAPIKeyForm(provider.id, "shared", provider.label || label);
        this.ensureAPIModelInput(provider.id);
        this.customAPIProviderName.set_value("");
        this.customAPIProviderBaseURL.set_value("");
        this.refreshHindsightStatus(cx, true);
      } catch (err) {
        this.apiKeyErrors["add-provider"] = String(err?.message || err);
      } finally {
        this.apiKeyBusy = false;
        cx.notify();
      }
    });
  }

  startEditAPIProvider(cx, provider) {
    if (this.apiKeyBusy) return;
    if (this.editingAPIProviderId === provider) {
      this.cancelEditAPIProvider(cx);
      return;
    }
    const registration = (this.extraAPIKeyProviders ?? []).find((item) => item.id === provider);
    if (!registration || provider === GOOGLE_STUDIO) return;
    this.apiKeyCardExpanded ??= Object.create(null);
    this.apiKeyCardExpanded[`${provider}:shared`] = true;
    this.editingAPIProviderId = provider;
    this.confirmDeleteAPIProviderId = null;
    this.apiKeyErrors[provider] = "";
    this.editAPIProviderName.set_value(registration.label || "");
    this.editAPIProviderBaseURL.set_value(registration.base_url || "");
    cx.notify();
  }

  cancelEditAPIProvider(cx) {
    const provider = this.editingAPIProviderId;
    this.editingAPIProviderId = null;
    this.editAPIProviderNameFocused = false;
    this.editAPIProviderBaseURLFocused = false;
    if (provider && this.apiKeyErrors[provider]) this.apiKeyErrors[provider] = "";
    cx.notify();
  }

  saveAPIProviderEdit(cx) {
    const provider = this.editingAPIProviderId;
    if (!provider || this.apiKeyBusy) return;
    const label = this.editAPIProviderName.value().trim();
    const baseURL = this.editAPIProviderBaseURL.value().trim();
    if (!label || !baseURL) {
      this.apiKeyErrors[provider] = "Enter a provider name and Base URL.";
      cx.notify();
      return;
    }
    this.apiKeyBusy = true;
    this.apiKeyErrors[provider] = "";
    ++this.apiKeyRefresh;
    cx.notify();
    cx.spawn(async (cx) => {
      let changed = false;
      try {
        const result = await this.target.pool(["api-keys", "set-provider", provider, `--label=${label}`, `--base-url=${baseURL}`]);
        const updated = result?.provider;
        if (!updated?.id) throw new Error("Herdr Pool returned an invalid provider response.");
        const nextLabel = updated.label || label;
        const nextURL = updated.base_url || baseURL;
        this.extraAPIKeyProviders = (this.extraAPIKeyProviders ?? []).map((item) =>
          item.id === provider ? { ...item, label: nextLabel, base_url: nextURL } : item
        );
        if (result.config) this.apiKeyConfigs[provider] = result.config;
        this.ensureAPIKeyForm(provider, "shared", nextLabel, true);
        this.editingAPIProviderId = null;
        this.editAPIProviderNameFocused = false;
        this.editAPIProviderBaseURLFocused = false;
        this.confirmDeleteAPIProviderId = null;
        changed = true;
        const status = await this.target.pool(["status"]);
        if (Array.isArray(status.accounts)) this.accounts = status.accounts;
        if (Array.isArray(status.containers)) this.containers = status.containers;
        if (status.spaces) this.updateLaunchModes(status.spaces);
        this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false, this.extraAPIKeyProviders);
        run("usage-bar.sync");
      } catch (err) {
        this.apiKeyErrors[provider] = String(err?.message || err);
      } finally {
        if (changed) {
          await this.hsPriority.readRuntime("/admin/reload", { method: "POST" }).catch(() => {});
          this.refreshHindsightStatus(cx, true);
        }
        this.apiKeyBusy = false;
        cx.notify();
      }
    });
  }

  removeAPIProvider(cx, provider) {
    if (!provider || provider === GOOGLE_STUDIO || this.apiKeyBusy) return;
    if (this.confirmDeleteAPIProviderId !== provider) {
      this.confirmDeleteAPIProviderId = provider;
      if (this.editingAPIProviderId === provider) this.editingAPIProviderId = null;
      cx.notify();
      return;
    }
    this.apiKeyBusy = true;
    this.apiKeyErrors[provider] = "";
    this.confirmDeleteAPIProviderId = null;
    ++this.apiKeyRefresh;
    cx.notify();
    cx.spawn(async (cx) => {
      let changed = false;
      try {
        await this.target.pool(["api-keys", "remove-provider", provider]);
        this.extraAPIKeyProviders = (this.extraAPIKeyProviders ?? []).filter((item) => item.id !== provider);
        delete this.apiKeyConfigs[provider];
        delete this.apiKeyErrors[provider];
        delete this.apiKeyForms[`${provider}-shared`];
        this.customAPIModelInputs?.delete(provider);
        if (this.editingAPIProviderId === provider) this.editingAPIProviderId = null;
        changed = true;
        const status = await this.target.pool(["status"]);
        if (Array.isArray(status.accounts)) this.accounts = status.accounts;
        if (Array.isArray(status.containers)) this.containers = status.containers;
        if (status.spaces) this.updateLaunchModes(status.spaces);
        this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false, this.extraAPIKeyProviders);
        run("usage-bar.sync");
      } catch (err) {
        this.apiKeyErrors[provider] = String(err?.message || err);
      } finally {
        if (changed) {
          await this.hsPriority.readRuntime("/admin/reload", { method: "POST" }).catch(() => {});
          this.refreshHindsightStatus(cx, true);
        }
        this.apiKeyBusy = false;
        cx.notify();
      }
    });
  }

  addAPIKeyModel(cx, provider) {
    if (this.apiKeyBusy) return;
    const input = this.ensureAPIModelInput(provider);
    const id = input.value().trim();
    if (!id) {
      this.apiKeyErrors[provider] = "Enter a model ID first.";
      cx.notify();
      return;
    }
    this.apiKeyBusy = true;
    this.apiKeyErrors[provider] = "";
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        await this.target.pool(["api-keys", provider, "add-model", `--id=${id}`]);
        input.set_value("");
        const status = await this.target.pool(["status"]);
        if (Array.isArray(status.accounts)) this.accounts = status.accounts;
        if (Array.isArray(status.containers)) this.containers = status.containers;
        if (status.spaces) this.updateLaunchModes(status.spaces);
        this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false, this.extraAPIKeyProviders);
        run("usage-bar.sync");
        await this.hsPriority.readRuntime("/admin/reload", { method: "POST" }).catch(() => {});
        this.refreshHindsightStatus(cx, true);
      } catch (err) {
        this.apiKeyErrors[provider] = String(err?.message || err);
      } finally {
        this.apiKeyBusy = false;
        cx.notify();
      }
    });
  }

  updateAPIKeys(cx, provider, update, { noteOnly = false, reloadRouter = true, onSuccess = null } = {}) {
    if (this.apiKeyBusy || this.hsPriority.saving) return;
    this.apiKeyBusy = true;
    ++this.apiKeyRefresh;
    this.apiKeyErrors[provider] = "";
    this.apiKeyConfirmDeleteId = null;
    this.apiKeyProxyPickerId = null;
    cx.notify();

    cx.spawn(async (cx) => {
      let changed = false;
      try {
        const config = await update();
        this.apiKeyConfigs[provider] = config;
        onSuccess?.();
        if (noteOnly) {
          this.cancelAPIKeyNote(cx);
          return;
        }
        changed = true;
        if (this.isAPIKeyWorkerProvider(provider)) {
          if (provider !== "openrouter" && config.added?.id && this.canDiscoverAPIModels(provider)) {
            try {
              await this.target.pool(["api-keys", provider, "models", config.added.id]);
            } catch (err) {
              this.apiKeyErrors[provider] = `Key saved. Could not load models: ${err?.message || err}`;
            }
          }
          const status = await this.target.pool(["status"]);
          if (Array.isArray(status.accounts)) this.accounts = status.accounts;
          if (Array.isArray(status.containers)) this.containers = status.containers;
          if (status.spaces) this.updateLaunchModes(status.spaces);
          this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false, this.extraAPIKeyProviders);
          run("usage-bar.sync");
        } else if (provider === "typesafe") {
          this.jevStatus = await this.target.pool(["jev", "status"]);
          await this.refreshLoadedJevPriorities(cx);
        }
      } catch (err) {
        this.apiKeyErrors[provider] = String(err?.message || err);
      } finally {
        if (changed && reloadRouter && provider !== "typesafe") {
          await this.hsPriority.readRuntime("/admin/reload", { method: "POST" });
          this.refreshHindsightStatus(cx, true);
        }
        this.apiKeyBusy = false;
        cx.notify();
      }
    });
  }

  addAPIKey(cx, provider, scope, mode = "pool") {
    if (this.showRemoteSetupHint("Add API key")) return;
    if (this.apiKeyBusy) return;
    const config = this.apiKeyConfigs[provider] ?? {};
    const supportsMode = scope === "shared" && (config.supports_pool_modes === true ||
      typeof config.pool_herdr_enabled === "boolean");
    if (supportsMode) this.apiKeyAddMenus[provider] = false;
    if (scope === "shared" && !supportsMode && mode !== "pool") {
      this.apiKeyErrors[provider] = "Update Herdr Pool on this machine to choose a mode before adding a key.";
      cx.notify();
      return;
    }
    const form = this.apiKeyForms[`${provider}-${scope}`];
    const raw = form.input.value().trim();
    if (!raw) {
      this.apiKeyErrors[provider] = "Paste an API key first.";
      form.input.focus();
      cx.notify();
      return;
    }
    this.updateAPIKeys(cx, provider, () =>
      withPrivateTempFile("key", raw, "Could not create a private API key input file.", async (path) => {
        const args = ["api-keys", provider, "add", "--file", path];
        if (supportsMode) args.push(`--pool-mode=${mode}`);
        if (scope === "override") args.push("--override");
        if (this.isAPIKeyWorkerProvider(provider)) {
          const proxy = (this.proxies ?? []).find((p) => p.status === "ok") ?? this.proxies?.[0];
          if (proxy) args.push(`--proxy=${proxy.id}`);
        }
        const cfg = await this.target.pool(args);
        form.input.set_value("");
        return cfg;
      }), {
      onSuccess: () => {
        if (supportsMode && (this.apiKeyPoolFilters[provider] ?? "all") !== "all") {
          this.apiKeyPoolFilters[provider] = "all";
        }
      },
    });
  }

  setAPIKeyPoolMode(cx, provider, key, mode) {
    if (this.apiKeyBusy || this.busy || this.hsPriority?.saving) return;
    if (!API_KEY_POOL_MODES.some((opt) => opt.mode === mode)) return;
    const config = this.apiKeyConfigs[provider] ?? {};
    if (!(config.supports_pool_modes === true || typeof config.pool_herdr_enabled === "boolean") ||
        apiKeyPoolMode(key) === mode) return;
    const currentKey = config.keys?.find((item) => item.id === key.id);
    if (!currentKey || apiKeyPoolMode(currentKey) !== apiKeyPoolMode(key)) {
      this.apiKeyErrors[provider] = "This key's Herdr mode changed. Refresh the key list before changing it again.";
      cx.notify();
      return;
    }
    const expected = typeof config.pool_herdr_enabled === "boolean"
      ? [`--expect-pool-mode=${apiKeyPoolMode(currentKey)}`] : [];
    this.updateAPIKeys(
      cx,
      provider,
      () => this.target.pool(["api-keys", provider, "set", key.id, `--pool-mode=${mode}`, ...expected]),
      { reloadRouter: false }
    );
  }

  setPoolHerdrEnabled(cx, provider, enabled) {
    if (this.apiKeyBusy || this.busy || this.hsPriority?.saving) return;
    const config = this.apiKeyConfigs[provider];
    if (typeof config?.pool_herdr_enabled !== "boolean" || config.pool_herdr_enabled === enabled) return;
    this.updateAPIKeys(cx, provider,
      () => this.target.pool(["api-keys", provider, "pool-herdr", `--enabled=${enabled}`]),
      { reloadRouter: false });
  }

  setSeparateHerdrEnabled(cx, provider, key, enabled, expectedEnabled) {
    if (this.apiKeyBusy || this.busy || this.hsPriority?.saving) return;
    const config = this.apiKeyConfigs[provider];
    if (typeof config?.pool_herdr_enabled !== "boolean") return;
    const currentKey = config.keys?.find((item) => item.id === key.id);
    if (!currentKey || apiKeyPoolMode(currentKey) !== "separate") {
      this.apiKeyErrors[provider] = "This key is no longer Separate. Refresh the key list before changing Herdr access.";
      cx.notify();
      return;
    }
    const currentEnabled = typeof currentKey.separate_herdr_enabled === "boolean"
      ? currentKey.separate_herdr_enabled
      : currentKey.allow_herdr === true;
    const renderedEnabled = typeof key.separate_herdr_enabled === "boolean"
      ? key.separate_herdr_enabled
      : key.allow_herdr === true;
    if (currentEnabled !== (expectedEnabled ?? renderedEnabled)) {
      this.apiKeyErrors[provider] = "This key's Herdr setting changed. Refresh the key list before changing it again.";
      cx.notify();
      return;
    }
    if (currentEnabled === enabled) return;
    this.updateAPIKeys(cx, provider,
      () => this.target.pool(["api-keys", provider, "set", currentKey.id, `--separate-herdr=${enabled}`]),
      { reloadRouter: false });
  }

  editAPIKey(cx, provider, scope, key, action, ...flags) {
    if (this.apiKeyBusy) return;
    const rowID = `${provider}-${scope}-${key.id}`;
    if (action === "remove" && this.apiKeyConfirmDeleteId !== rowID) {
      this.apiKeyConfirmDeleteId = rowID;
      cx.notify();
      return;
    }
    if (scope === "override") flags.push("--override");
    this.updateAPIKeys(cx, provider, () => this.target.pool(["api-keys", provider, action, key.id, ...flags]));
  }

  startAPIKeyNote(cx, provider, scope, key) {
    if (this.apiKeyBusy) return;
    this.editingAPIKeyNote = { provider, scope, id: key.id };
    this.apiKeyNoteInput.set_value(key.note || "");
    cx.notify();
    cx.timer.after(30, () => this.apiKeyNoteInput.focus());
  }

  cancelAPIKeyNote(cx) {
    this.editingAPIKeyNote = null;
    this.apiKeyNoteFocused = false;
    this.apiKeyNoteInput.set_value("");
    cx.notify();
  }

  saveAPIKeyNote(cx, clear = false) {
    if (!this.editingAPIKeyNote) return;
    const { provider, scope, id } = this.editingAPIKeyNote;
    const note = clear ? "" : this.apiKeyNoteInput.value().trim();
    const args = ["api-keys", provider, "set", id, `--note=${note}`];
    if (scope === "override") args.push("--override");
    this.updateAPIKeys(cx, provider, () => this.target.pool(args), { noteOnly: true });
  }

  editQuotaProject(cx, key) {
    this.editingQuotaProjectId = key.id;
    this.quotaProjectInput.set_value(key.quota_project || "");
    cx.notify();
    cx.timer.after(30, () => this.quotaProjectInput.focus());
  }

  saveQuotaProject(cx, key, clear = false) {
    if (this.apiKeyBusy || this.hsPriority.saving) return;
    const value = clear ? "" : this.quotaProjectInput.value().trim();
    if (value !== "" && !/^[a-z0-9][a-z0-9.-]{0,62}$/.test(value)) {
      this.apiKeyErrors[GOOGLE_STUDIO] = "Use a lowercase Google project alias (up to 63 characters).";
      cx.notify();
      return;
    }
    this.updateAPIKeys(cx, GOOGLE_STUDIO, () => this.target.pool([
      "api-keys", GOOGLE_STUDIO, "set", key.id, `--quota-project=${value}`,
    ]), { onSuccess: () => { this.editingQuotaProjectId = null; } });
  }

  refreshAccountModels(cx, acc) {
    const key = this.modelCatalogKey(acc);
    const apiProvider = this.isAPIKeyWorkerProvider(acc.provider);
    if (!this.canRefreshAccountModelCatalog(acc) || this.refreshingModelCatalogs.has(key)) return;
    this.refreshingModelCatalogs.add(key);
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        if (apiProvider) {
          const args = ["api-keys", acc.provider, "models"];
          if (acc.provider !== "openrouter" && acc.id) args.push(acc.id);
          await this.target.pool(args);
          const status = await this.target.pool(["status"]);
          const catalogs = new Map((status.accounts ?? [])
            .filter((a) => a.provider === acc.provider)
            .map((a) => [a.id, a.catalog_models]));
          const update = (a) => catalogs.has(a?.id) ? { ...a, catalog_models: catalogs.get(a.id) } : a;
          if (this.accounts) this.accounts = this.accounts.map(update);
          if (this.view === "space-policy") this.prepareSpacePolicyModelSummaries(cx);
          if (this.view === "popup") this.account = update(this.account);
          if (this.apiKeyErrors) this.apiKeyErrors[acc.provider] = "";
          if (this.view === "settings") this.refreshHindsightStatus(cx, true);
        } else {
          const url = `${acc.base_url}/models/refresh?account=${encodeURIComponent(acc.id)}`;
          const res = await this.target.request(url, { method: "POST" });
          const data = await res.json().catch(() => null);
          if (!res.ok) throw new Error(data?.error || `HTTP ${res.status}`);
          if (data?.account_id !== acc.id || !Array.isArray(data.models)) {
            throw new Error("Usage streamer returned an invalid model catalog.");
          }
          const update = (snap) => ({
            ...snap, models: data.models, models_updated_at: data.models_updated_at, models_error: "",
          });
          if (this.view === "popup") {
            this.snapshot = update(this.snapshot);
          } else {
            this.snapshots = { ...this.snapshots, [acc.id]: update(this.snapshots[acc.id]) };
            if (this.view === "space-policy") this.prepareSpacePolicyModelSummaries(cx);
          }
          if (!this.target.machine) this.target.pool(["jev", "cards", "refresh", "--background", "--due"]).catch(() => {});
        }
        run("usage-bar.sync");
        notify({ title: "Models refreshed", body: acc.label || WORKER_KEY_LABELS.get(acc.provider), level: "success" });
      } catch (err) {
        const message = String(err?.message || err);
        if (apiProvider && this.apiKeyErrors) this.apiKeyErrors[acc.provider] = `Could not refresh models: ${message}`;
        notify({ title: "Could not refresh models", body: message, level: "error" });
      } finally {
        this.refreshingModelCatalogs.delete(key);
        cx.notify();
      }
    });
  }

  copyAPIKey(cx, provider, scope, key, rowID = `${provider}-${scope}-${key.id}`) {
    if (this.copyingAPIKeyId) return;
    this.copyingAPIKeyId = rowID;
    this.copiedAPIKeyId = null;
    this.apiKeyErrors[provider] = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const args = ["api-keys", provider, "reveal", key.id];
        if (scope === "override") args.push("--override");
        const { api_key: secret } = await this.target.pool(args);
        if (typeof secret !== "string" || !secret) throw new Error("Missing API key");
        cx.write_to_clipboard(secret);
        this.copiedAPIKeyId = rowID;
        cx.timer.after(2000, (cx) => {
          if (this.copiedAPIKeyId === rowID) {
            this.copiedAPIKeyId = null;
            cx.notify();
          }
        });
      } catch (_err) {
        this.apiKeyErrors[provider] = "Could not copy the API key.";
      } finally {
        this.copyingAPIKeyId = null;
        cx.notify();
      }
    });
  }

  runHindsightAction(cx, action, label) {
    if (this.hsBusy || this.hsPriority.saving) return;
    this.hsBusy = true;
    this.hsBusyLabel = label;
    this.hsError = "";
    this.hsNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.program("herdr-hindsight", [action], { timeout: 180000 });
        if (res.code !== 0) {
          throw new Error((res.stderr || res.stdout || `herdr-hindsight ${action} exited ${res.code}`).trim());
        }
        this.hsNotice = `Hindsight stack: ${action} completed`;
      } catch (err) {
        this.hsError = String(err?.message || err);
      } finally {
        this.hsBusy = false;
        this.hsBusyLabel = "";
        this.refreshHindsightStatus(cx);
        cx.notify();
      }
    });
  }

  testOpencodeRouter(cx) {
    if (this.hsBusy || this.hsPriority.saving) return;
    this.hsBusy = true;
    this.hsBusyLabel = "Testing model priority…";
    this.hsError = "";
    this.hsNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        // Use curl with explicit 45s max-time so Herdr's short default fetch timeout
        // does not prematurely abort a multi-model failover probe.
        const res = await this.target.exec(
          "curl",
          ["-sS", "--max-time", "45", "-X", "POST", `${OPENCODE_ROUTER_URL}/admin/test`],
          { timeout: 50000 }
        );
        if (res.code !== 0) {
          throw new Error((res.stderr || res.stdout || `curl exited ${res.code}`).trim());
        }
        const data = JSON.parse((res.stdout || "{}").trim());
        this.hsTestResult = data;
        if (data?.ok) {
          this.hsNotice = `Test OK via ${data.account_id} · ${data.model}`;
        } else {
          this.hsError = data?.error || "No enabled model succeeded";
        }
      } catch (err) {
        this.hsError = `Router unreachable: ${err?.message || err}`;
      } finally {
        this.hsBusy = false;
        this.hsBusyLabel = "";
        this.refreshHindsightStatus(cx);
        cx.notify();
      }
    });
  }

  resetOpencodeCooldowns(cx) {
    if (this.hsBusy || this.hsPriority.saving) return;
    this.hsBusy = true;
    this.hsBusyLabel = "Resetting cooldowns…";
    this.hsError = "";
    this.hsNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const r = await this.target.request(`${OPENCODE_ROUTER_URL}/admin/reset-cooldowns`, { method: "POST" });
        const data = await r.json();
        this.hsNotice = `Cleared ${data?.cleared ?? 0} cooldown${(data?.cleared ?? 0) === 1 ? "" : "s"}`;
      } catch (err) {
        this.hsError = `Router unreachable: ${err?.message || err}`;
      } finally {
        this.hsBusy = false;
        this.hsBusyLabel = "";
        this.refreshHindsightStatus(cx);
        cx.notify();
      }
    });
  }

  openHindsightWebUI(cx) {
    if (this.target.machine) {
      notify({ title: `Hindsight UI is on ${this.target.label}`, body: "Open it on that machine.", level: "info" });
      return;
    }
    cx.spawn(async () => {
      try {
        await exec("xdg-open", [HINDSIGHT_UI_URL], { timeout: 10000 });
      } catch (_e) {}
    });
  }

  // --- Space Policy actions ---

  spacePolicyModelDetails(account, snapshot) {
    const policy = this.policy;
    const deps = spacePolicyModelDetailDeps(account, snapshot, policy);
    this.spModelDetailsCache ??= new Map();
    const cached = this.spModelDetailsCache.get(account.id);
    if (cached?.deps.every((value, index) => value === deps[index])) return cached.details;

    const models = catalogModelsForAccount(account, snapshot);
    const effectiveDisabled = makeDisabledModelSet(policy?.effective_disabled_models?.[account.id]);
    const allowlist = policy?.effective_enabled_models?.[account.id] ?? account.enabled_models;
    if (Array.isArray(allowlist)) {
      const allowlistDisabled = globalDisabledModelSet({ enabled_models: allowlist }, models);
      for (const id of allowlistDisabled) effectiveDisabled.add(id);
    }
    const details = {
      models,
      effectiveDisabled,
      globalDisabled: globalDisabledModelSet(account, models),
      effectiveDisabledEfforts: policy?.effective_disabled_efforts?.[account.id] ?? {},
      globalDisabledEfforts: account.disabled_efforts ?? {},
      enabledCount: 0,
      freeCount: 0,
      filterOptions: null,
      filteredModels: new Map(),
    };
    for (const model of models) {
      if (!isModelDisabledInSet(effectiveDisabled, account.harness, model, model._fid)) details.enabledCount++;
      if (model?.is_free === true) details.freeCount++;
    }
    const entry = { deps, details };
    this.spModelDetailsCache.set(account.id, entry);
    return details;
  }

  spacePolicyCachedModelDetails(account, snapshot) {
    const entry = this.spModelDetailsCache?.get(account.id);
    const deps = spacePolicyModelDetailDeps(account, snapshot, this.policy);
    return entry?.deps.every((value, index) => value === deps[index]) ? entry.details : null;
  }

  prepareSpacePolicyModelSummaries(cx) {
    const accounts = this.accounts ?? [];
    const snapshots = this.snapshots ?? {};
    const policy = this.policy;
    const previous = this.spModelSummaryDeps;
    if (previous?.accounts === accounts && previous.snapshots === snapshots && previous.policy === policy) return;
    const request = (this.spModelSummaryRequest ?? 0) + 1;
    this.spModelSummaryRequest = request;
    this.spModelSummaryDeps = { accounts, snapshots, policy };
    this.spModelDetailsCache = new Map();
    this.spModelSummaryPending = true;
    cx.spawn(async (taskCx) => {
      const isCurrent = () => this.spModelSummaryRequest === request &&
        this.accounts === accounts && this.snapshots === snapshots && this.policy === policy;
      let modelsSinceYield = 0;
      const priorityId = this.spExpandedAccountModelsId;
      const priorityAccount = accounts.find((account) => account.id === priorityId);
      const orderedAccounts = priorityAccount
        ? [priorityAccount, ...accounts.filter((account) => account !== priorityAccount)]
        : accounts;
      for (const account of orderedAccounts) {
        const snapshot = snapshots[account.id];
        const details = this.spacePolicyModelDetails(account, snapshot);
        modelsSinceYield += details.models.length;
        if (account === priorityAccount) {
          taskCx.notify();
          await taskCx.sleep(1);
          if (!isCurrent()) return;
          modelsSinceYield = 0;
        }
        if (modelsSinceYield >= 384) {
          await taskCx.sleep(1);
          if (!isCurrent()) return;
          modelsSinceYield = 0;
        }
      }
      if (isCurrent()) {
        this.spModelSummaryPending = false;
        taskCx.notify();
      }
    });
  }

  applySpacePolicyResponse(res, cx = null) {
    if (res.workspace) this.workspace = res.workspace;
    if (res.policy) this.policy = res.policy;
    if (res.global_router && typeof res.global_router === "object" && res.global_router.config) {
      this.spGlobalRouter = res.global_router;
    }
    // `space set` may return fresh accounts alongside policy. Keep global
    // mode and pause badges aligned with successful policy saves.
    if (Array.isArray(res.accounts)) this.accounts = res.accounts;
    if (res.defaults) this.defaults = res.defaults;
    if (res.spaces) this.updateLaunchModes(res.spaces);
    if (cx && this.accounts?.length && this.policy !== this.spModelSummaryDeps?.policy) {
      this.prepareSpacePolicyModelSummaries(cx);
    }
    if (Object.hasOwn(res, "legacy_policy_available") || Object.hasOwn(res.policy ?? {}, "legacy_policy_available")) {
      this.legacyPolicyAvailable = Boolean(res.legacy_policy_available ?? res.policy?.legacy_policy_available);
    }
  }

  startEditModelNote(cx, rowKey, harness, fid, currentNote) {
    this.editingModelNoteKey = rowKey;
    this.editingModelNoteTarget = { harness, fid };
    this.modelNoteValue = currentNote || "";
    this.modelNoteInput?.set_value(this.modelNoteValue);
    cx.notify();
    cx.timer.after(30, () => this.modelNoteInput?.focus());
  }

  cancelEditModelNote(cx) {
    this.editingModelNoteKey = null;
    this.editingModelNoteTarget = null;
    this.modelNoteValue = "";
    cx.notify();
  }

  saveGlobalModelNote(cx, clearNote = false) {
    if (this.busy || !this.editingModelNoteTarget) return;
    const { harness, fid } = this.editingModelNoteTarget;
    const note = clearNote ? "" : (this.modelNoteInput?.value() ?? this.modelNoteValue ?? "").trim();
    this.busy = true;
    this.busyLabel = "Saving model note…";
    this.settingsError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const args = clearNote || !note
          ? ["config", "model-note", harness, fid, "--clear"]
          : ["config", "model-note", harness, fid, `--note=${note}`];
        const st = await this.target.pool(args);
        if (st.defaults) this.defaults = st.defaults;
        if (st.spaces) publishSpaceOverrides(st.spaces, this.target.machine);
        this.editingModelNoteKey = null;
        this.editingModelNoteTarget = null;
        this.modelNoteValue = "";
        run("usage-bar.sync");
      } catch (err) {
        this.settingsError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  saveSpaceModelNote(cx, mode = "save") {
    if (this.spBusy || !this.workspace?.space_key || !this.editingModelNoteTarget) return;
    const { harness, fid } = this.editingModelNoteTarget;
    const key = this.spaceInfo?.folder || (this.target.machine ? "." : home());
    const note = (this.modelNoteInput?.value() ?? this.modelNoteValue ?? "").trim();
    this.spBusy = true;
    this.spError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const args = ["space", "model-note", key, harness, fid];
        if (this.spaceInfo?.id) args.push(`--space-id=${this.spaceInfo.id}`);
        if (mode === "inherit") {
          args.push("--inherit");
        } else if (mode === "clear" || !note) {
          args.push("--clear");
        } else {
          args.push(`--note=${note}`);
        }
        const res = await this.target.pool(args);
        this.applySpacePolicyResponse(res, cx);
        this.editingModelNoteKey = null;
        this.editingModelNoteTarget = null;
        this.modelNoteValue = "";
        run("usage-bar.sync");
      } catch (err) {
        this.spError = String(err?.message || err);
      } finally {
        this.spBusy = false;
        cx.notify();
      }
    });
  }

  setAccountAllModelsSpace(cx, acc, enableAll, allModelIds) {
    if (!acc || !Array.isArray(allModelIds) || allModelIds.length === 0) return;
    const state = enableAll ? "enabled" : "disabled";
    const pairs = allModelIds.map((fid) => `${acc.id}:${fid}=${state}`).join(",");
    this.saveSpacePolicy(cx, [`--account-model=${pairs}`]);
  }

  loadSpacePolicy(cx) {
    // The gear can belong to a different Space than the active terminal. Its
    // stable Space ID selects policy; the folder is only a target-side fallback.
    const folder = this.spaceInfo?.folder || (this.target.machine ? "." : home());
    cx.spawn(async (cx) => {
      try {
        const args = ["space", "get", folder];
        if (this.spaceInfo?.id) args.push(`--space-id=${this.spaceInfo.id}`);
        const res = await this.target.pool(args);
        if (this.spaceInfo?.id && res.workspace?.space_id !== this.spaceInfo.id) {
          throw new Error("This Pool version does not support Space ID policies. Update Pool before editing this Space.");
        }
        this.applySpacePolicyResponse(res);
        this.workspace = res.workspace ?? { space_key: folder, cwd: folder };
        this.profiles = Array.isArray(res.profiles) ? res.profiles : [];
        this.accounts = Array.isArray(res.accounts) ? res.accounts : [];
        this.proxies = Array.isArray(res.proxies) ? res.proxies : [];
        this.containers = Array.isArray(res.containers) ? res.containers : [];
        this.spError = "";
        this.spLoading = false;
        this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false);
        this.prepareSpacePolicyModelSummaries(cx);
        cx.notify();
      } catch (err) {
        this.spError = String(err?.message || err);
        this.spLoading = false;
        cx.notify();
      }
    });
  }

  saveSpacePolicy(cx, extraFlags) {
    if (this.spBusy || !this.workspace?.space_key) return;
    if (this.spaceInfo?.id && this.workspace?.space_id !== this.spaceInfo.id) {
      this.spError = "This Pool version does not support Space ID policies. Update Pool before editing this Space.";
      cx.notify();
      return;
    }
    this.spProfileProxyPickerId = null;
    this.spBusy = true;
    this.spError = "";
    cx.notify();

    const key = this.spaceInfo?.folder || (this.target.machine ? "." : home());
    const args = ["space", "set", key];
    if (this.spaceInfo?.id) args.push(`--space-id=${this.spaceInfo.id}`);
    if (this.spaceInfo?.name) args.push(`--label=${this.spaceInfo.name}`);
    args.push(...extraFlags);

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool(args);
        this.applySpacePolicyResponse(res, cx);
        run("usage-bar.sync");
      } catch (err) {
        this.spError = String(err?.message || err);
      } finally {
        this.spBusy = false;
        cx.notify();
      }
    });
  }

  setSpaceAPIKeyHerdrEnabled(cx, flag, id, enabled) {
    if (this.spBusy) return;
    this.saveSpacePolicy(cx, [`--${flag}=${id}=${enabled}`]);
  }

  resetSpacePolicy(cx) {
    if (this.spBusy || !this.workspace?.space_key) return;
    if (this.spaceInfo?.id && this.workspace?.space_id !== this.spaceInfo.id) {
      this.spError = "This Pool version does not support Space ID policies. Update Pool before editing this Space.";
      cx.notify();
      return;
    }
    this.spProfileProxyPickerId = null;
    this.spBusy = true;
    this.spError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const key = this.spaceInfo?.folder || (this.target.machine ? "." : home());
        const args = ["space", "reset", key];
        if (this.spaceInfo?.id) args.push(`--space-id=${this.spaceInfo.id}`);
        const res = await this.target.pool(args);
        this.applySpacePolicyResponse(res, cx);
        run("usage-bar.sync");
      } catch (err) {
        this.spError = String(err?.message || err);
      } finally {
        this.spBusy = false;
        cx.notify();
      }
    });
  }

  startEditSpaceFolder(cx) {
    if (this.spBusy || !this.workspace?.space_id || this.workspace.space_id !== this.spaceInfo?.id) return;
    this.spFolderEditing = true;
    this.spFolderBrowseRequest++;
    this.spFolderValue = this.policy?.folder || this.workspace.space_key || "";
    this.spFolderInput?.set_value(this.spFolderValue);
    cx.notify();
    cx.timer.after(30, () => { if (this.spFolderEditing) this.spFolderInput?.focus(); });
  }

  cancelEditSpaceFolder(cx) {
    this.spFolderEditing = false;
    this.spFolderBrowseRequest++;
    this.spFolderValue = "";
    this.handle?.focus();
    cx.notify();
  }

  browseSpaceFolder(clickCx) {
    if (this.target.machine || !this.spFolderEditing) return;
    const request = ++this.spFolderBrowseRequest;
    clickCx.spawn(async (cx) => {
      try {
        const folder = await pickFolder({ prompt: "Select folder" });
        if (request !== this.spFolderBrowseRequest || !this.spFolderEditing || !folder) return;
        this.spFolderValue = folder;
        this.spFolderInput?.set_value(folder);
        this.spError = "";
        this.spFolderInput?.focus();
      } catch (err) {
        if (request !== this.spFolderBrowseRequest || !this.spFolderEditing) return;
        this.spError = String(err?.message || err);
      } finally {
        if (request === this.spFolderBrowseRequest && this.spFolderEditing) cx.notify();
      }
    });
  }

  saveSpaceFolder(cx, { clear = false, adopt = false } = {}) {
    if (this.spBusy || !this.workspace?.space_key || this.workspace?.space_id !== this.spaceInfo?.id) return;
    const folder = (this.spFolderInput?.value() ?? this.spFolderValue ?? "").trim();
    if (!clear && !adopt && !folder) {
      this.spError = "Enter an absolute folder path.";
      cx.notify();
      return;
    }
    this.spBusy = true;
    this.spFolderBrowseRequest++;
    this.spError = "";
    cx.notify();
    const fallback = this.spaceInfo?.folder || (this.target.machine ? "." : home());
    const args = ["space", "set", fallback, `--space-id=${this.spaceInfo.id}`];
    if (clear) args.push("--folder=");
    else if (!adopt) args.push(`--folder=${folder}`);
    if (adopt) args.push("--adopt-folder-policy");
    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool(args);
        if (res.workspace?.space_id !== this.spaceInfo.id) {
          throw new Error("Pool did not confirm this Space ID. The folder was not changed.");
        }
        this.applySpacePolicyResponse(res, cx);
        this.spFolderEditing = false;
        this.spFolderValue = "";
        run("usage-bar.sync");
      } catch (err) {
        this.spError = String(err?.message || err);
      } finally {
        this.spBusy = false;
        cx.notify();
      }
    });
  }

  nestedScrollBox(id, maxH, content, handle = null) {
    let scrollEl = div().id(id).w_full().max_h(maxH).overflow_y_scroll().child(content);
    if (handle) {
      scrollEl = scrollEl.track_scroll(handle);
    }
    return div()
      .w_full()
      .on_scroll_wheel((_e, cx) => {
        if (handle) {
          const ch = handle.content_size?.()?.height ?? 0;
          const vh = handle.viewport_size?.()?.height ?? 0;
          if (ch === 0 || ch > vh + 1) {
            cx.stop_propagation();
          }
        } else {
          cx.stop_propagation();
        }
      })
      .child(scrollEl);
  }

  catalogPage(total) {
    const last = Math.max(0, Math.ceil(total / MODEL_PAGE_SIZE) - 1);
    const index = Math.min(this.catalogPageIndex, last);
    const start = index * MODEL_PAGE_SIZE;
    return { index, last, start, end: Math.min(total, start + MODEL_PAGE_SIZE), total };
  }

  catalogScrollId(id, page) {
    return page.index ? `${id}-page-${page.index}` : id;
  }

  renderCatalogPager(t, id, page) {
    const step = (direction, label, title) => {
      const next = page.index + direction;
      const active = next >= 0 && next <= page.last;
      return h_flex().id(`${id}-page-${direction < 0 ? "prev" : "next"}`)
        .h(20).px(7).items_center().rounded(4).border_1().border_color(t.border)
        .bg(t.surface).text_size(10).text_color(active ? t.foreground : t.dim)
        .tooltip(title)
        .when(active, (el) => el.cursor_pointer().hover((s) => s.bg(t.hover)).on_click((_e, cx) => {
          this.catalogPageIndex = next;
          this.modelsScrollHandle?.scroll_to_item(0);
          cx.notify();
        }))
        .child(label);
    };
    return h_flex().items_center().justify_between().gap(6)
      .child(div().text_size(10).text_color(t.dim).child(`${page.start + 1}–${page.end} of ${page.total} models`))
      .child(h_flex().items_center().gap(4)
        .child(step(-1, "‹", "Previous models"))
        .child(step(1, "›", "Next models")));
  }

  addProxy(cx) {
    if (this.addingProxy) return;
    const raw = (this.proxyInput?.value() ?? this.proxyInputValue ?? "").trim();
    if (!raw) {
      this.proxyError = "Enter a SOCKS5 proxy (e.g. socks5://user:pass@1.2.3.4:1080 or 1.2.3.4:1080).";
      this.proxyInput?.focus();
      cx.notify();
      return;
    }

    this.addingProxy = true;
    this.proxyError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      let addedId = null;
      try {
        const res = await this.target.pool(["proxy", "add", raw, "--no-check"]);
        if (Array.isArray(res.proxies)) this.proxies = res.proxies;
        if (Array.isArray(res.accounts)) this.accounts = res.accounts;
        if (Array.isArray(res.containers)) this.containers = res.containers;
        this.proxyInputValue = "";
        this.proxyInput?.set_value("");
        addedId = res.added?.id || null;
        if (addedId) {
          this.checkingProxyIds.add(addedId);
        }
        run("usage-bar.sync");
      } catch (err) {
        this.proxyError = String(err?.message || err);
      } finally {
        this.addingProxy = false;
        cx.notify();
      }

      if (addedId) {
        this.checkProxy(cx, addedId);
      }
    });
  }

  checkProxy(cx, proxyId) {
    if (!proxyId) return;
    this.checkingProxyIds.add(proxyId);
    this.proxyError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool(["proxy", "check", proxyId]);
        if (Array.isArray(res.proxies)) this.proxies = res.proxies;
        if (Array.isArray(res.accounts)) this.accounts = res.accounts;
        if (Array.isArray(res.containers)) this.containers = res.containers;
        run("usage-bar.sync");
      } catch (err) {
        this.proxyError = String(err?.message || err);
      } finally {
        this.checkingProxyIds.delete(proxyId);
        cx.notify();
      }
    });
  }

  checkAllProxies(cx) {
    if (!this.proxies || this.proxies.length === 0) return;
    const ids = this.proxies.map((p) => p.id);
    for (const id of ids) {
      this.checkingProxyIds.add(id);
    }
    this.proxyError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool(["proxy", "check", "--all"]);
        if (Array.isArray(res.proxies)) this.proxies = res.proxies;
        if (Array.isArray(res.accounts)) this.accounts = res.accounts;
        if (Array.isArray(res.containers)) this.containers = res.containers;
        run("usage-bar.sync");
      } catch (err) {
        this.proxyError = String(err?.message || err);
      } finally {
        for (const id of ids) {
          this.checkingProxyIds.delete(id);
        }
        cx.notify();
      }
    });
  }

  startEditProxy(cx, proxy) {
    if (!proxy || this.savingProxyEdit) return;
    this.editingProxyId = proxy.id;
    this.proxyError = "";
    this.proxyEditNotice = "";
    const curUrl = proxy.url || `${proxy.host}:${proxy.port}`;
    const curLabel = proxy.label || "";
    this.proxyEditUrlValue = curUrl;
    this.proxyEditLabelValue = curLabel;
    this.proxyEditUrlInput?.set_value(curUrl);
    this.proxyEditLabelInput?.set_value(curLabel);
    this.proxyEditUrlInput?.focus();
    cx.notify();
  }

  cancelEditProxy(cx) {
    this.editingProxyId = null;
    this.proxyError = "";
    cx.notify();
  }

  saveEditProxy(cx) {
    if (this.savingProxyEdit || !this.editingProxyId) return;
    const targetId = this.editingProxyId;
    const rawUrl = (this.proxyEditUrlInput?.value() ?? this.proxyEditUrlValue ?? "").trim();
    const rawLabel = (this.proxyEditLabelInput?.value() ?? this.proxyEditLabelValue ?? "").trim();
    if (!rawUrl) {
      this.proxyError = "Proxy address cannot be empty.";
      this.proxyEditUrlInput?.focus();
      cx.notify();
      return;
    }

    this.savingProxyEdit = true;
    this.busy = true;
    this.busyLabel = "Updating proxy & applying to accounts…";
    this.proxyError = "";
    this.proxyEditNotice = "";
    cx.notify();

    cx.spawn(async (cx) => {
      let shouldCheck = false;
      try {
        const res = await this.target.pool([
          "proxy",
          "edit",
          targetId,
          rawUrl,
          `--label=${rawLabel}`,
          "--no-check",
        ]);
        if (Array.isArray(res.proxies)) this.proxies = res.proxies;
        if (Array.isArray(res.accounts)) this.accounts = res.accounts;
        if (Array.isArray(res.containers)) this.containers = res.containers;
        this.editingProxyId = null;
        shouldCheck = Boolean(res.url_changed);
        if (shouldCheck) {
          this.checkingProxyIds.add(targetId);
        }
        const parts = [];
        if (res.affected_accounts > 0) parts.push(`${res.affected_accounts} account${res.affected_accounts === 1 ? "" : "s"}`);
        if (res.affected_profiles > 0) parts.push(`${res.affected_profiles} profile${res.affected_profiles === 1 ? "" : "s"}`);
        this.proxyEditNotice = parts.length > 0
          ? `Updated proxy and applied to ${parts.join(" & ")}${res.reconciled ? " (containers reconciled)" : ""}.`
          : "Updated proxy.";
        if (res.reconciled) {
          this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false, this.extraAPIKeyProviders);
        }
        run("usage-bar.sync");
      } catch (err) {
        this.proxyError = String(err?.message || err);
      } finally {
        this.savingProxyEdit = false;
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }

      if (shouldCheck) {
        this.checkProxy(cx, targetId);
      }
    });
  }

  removeProxy(cx, proxy) {
    if (this.busy || !proxy) return;
    if (this.editingProxyId === proxy.id) {
      this.editingProxyId = null;
    }
    this.busy = true;
    this.busyLabel = `Removing ${proxy.host}:${proxy.port}…`;
    this.proxyError = "";
    this.proxyPickerAccountId = null;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["proxy", "remove", proxy.id]);
        this.proxies = Array.isArray(st.proxies) ? st.proxies : [];
        this.accounts = Array.isArray(st.accounts) ? st.accounts : [];
        this.containers = Array.isArray(st.containers) ? st.containers : [];
        this.checkingProxyIds.delete(proxy.id);
          this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false, this.extraAPIKeyProviders);
        run("usage-bar.sync");
      } catch (err) {
        this.proxyError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  copyErrorText(cx, accId, text) {
    if (!text) return;
    try {
      cx.write_to_clipboard(text);
      this.copiedErrorId = accId;
      cx.notify();
      cx.timer.after(2000, (cx) => {
        if (this.copiedErrorId === accId) {
          this.copiedErrorId = null;
          cx.notify();
        }
      });
    } catch (_e) {
      cx.spawn(async (cx) => {
        try {
          await exec("wl-copy", ["--", text]);
          this.copiedErrorId = accId;
          cx.notify();
          cx.timer.after(2000, (cx) => {
            if (this.copiedErrorId === accId) {
              this.copiedErrorId = null;
              cx.notify();
            }
          });
        } catch (_err) {}
      });
    }
  }

  assignAccountProxy(cx, account, proxyId) {
    this.proxyPickerAccountId = null;
    const nextId = proxyId || "";
    const curId = account.proxy_id || "";
    if (nextId === curId) {
      cx.notify();
      return;
    }
    if (this.busy) {
      cx.notify();
      return;
    }

    this.busy = true;
    this.busyLabel = `Updating proxy for ${account.label}…`;
    this.settingsError = "";
    this.confirmDeleteId = null;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["set", account.id, `--proxy=${nextId || "none"}`]);
        this.accounts = Array.isArray(st.accounts) ? st.accounts : [];
        this.containers = Array.isArray(st.containers) ? st.containers : [];
        if (Array.isArray(st.proxies)) this.proxies = st.proxies;
        this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false);
        run("usage-bar.sync");
      } catch (err) {
        this.settingsError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  addAccount(cx, harness) {
    if (this.busy) return;
    this.busy = true;
    this.busyLabel = `Adding ${harnessBadgeLabel(harness)}…`;
    this.settingsError = "";
    this.confirmDeleteId = null;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await this.target.pool(["add", harness]);
        this.accounts = Array.isArray(res.accounts) ? res.accounts : [];
        this.containers = Array.isArray(res.containers) ? res.containers : [];
        if (Array.isArray(res.proxies)) this.proxies = res.proxies;
        this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false);
        run("usage-bar.sync");
        const added = res.added;
        if (added) {
          notify({
            title: `${added.label} added`,
            body: added.container
              ? `Assigned to ${added.container}. Click Sign in to authorize.`
              : "Account created.",
            level: "info",
          });
        }
      } catch (err) {
        this.settingsError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  toggleAccountFlag(cx, account, flagName, nextValue) {
    if (this.busy) return;
    const target = this.target;
    this.busy = true;
    this.busyLabel = `Updating ${account.label}…`;
    this.settingsError = "";
    this.confirmDeleteId = null;
    cx.notify();

    const flagArg = flagName === "show_usage"
      ? `--show-usage=${nextValue ? "true" : "false"}`
      : flagName === "allow_jev"
      ? `--allow-jev=${nextValue ? "true" : "false"}`
      : `--allow-herdr=${nextValue ? "true" : "false"}`;

    cx.spawn(async (cx) => {
      try {
        const st = await target.pool(["set", account.id, flagArg]);
        if (this.target !== target) return;
        this.accounts = Array.isArray(st.accounts) ? st.accounts : [];
        this.containers = Array.isArray(st.containers) ? st.containers : [];
        if (Array.isArray(st.proxies)) this.proxies = st.proxies;
        const snapshots = await fetchAllSnapshots(target, this.containers, this.accounts, false);
        if (this.target !== target) return;
        this.snapshots = snapshots;
        this.settingsError = "";
        if (flagName === "allow_jev") this.refreshLoadedJevPriorities(cx);
        run("usage-bar.sync");
      } catch (err) {
        const message = String(err?.message || err);
        let detail = "";
        if (this.target === target) {
          try {
            // The write can commit before its reply fails. Re-read the same
            // target so the switch shows the value the Pool actually has.
            const st = await target.pool(["status"]);
            if (this.target === target) {
              const [accounts, containers] = this.poolRows(st);
              this.applyPoolTopology(st, accounts, containers);
              const current = (this.accounts ?? []).find((row) => row.id === account.id);
              if (!current || typeof current[flagName] !== "boolean") {
                detail = `Could not verify the current setting for ${account.label}.`;
              } else {
                detail = current[flagName] === Boolean(nextValue)
                  ? `Reloaded status: ${account.label} now shows the requested value.`
                  : `Reloaded status: ${account.label} still shows the previous value.`;
              }
            } else {
              detail = "Pool target changed; account status was not reloaded.";
            }
          } catch (reloadErr) {
            detail = `Could not reload account status: ${String(reloadErr?.message || reloadErr)}`;
          }
        } else {
          detail = "Pool target changed; account status was not reloaded.";
        }
        this.settingsError = [message, detail].filter(Boolean).join(" · ");
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  deleteAccount(cx, account) {
    if (this.busy) return;
    if (this.confirmDeleteId !== account.id) {
      this.confirmDeleteId = account.id;
      cx.notify();
      return;
    }

    this.busy = true;
    this.busyLabel = `Deleting ${account.label} & OAuth…`;
    this.settingsError = "";
    this.confirmDeleteId = null;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const st = await this.target.pool(["remove", account.id]);
        this.accounts = Array.isArray(st.accounts) ? st.accounts : [];
        this.containers = Array.isArray(st.containers) ? st.containers : [];
        if (Array.isArray(st.proxies)) this.proxies = st.proxies;
        this.snapshots = await fetchAllSnapshots(this.target, this.containers, this.accounts, false);
        run("usage-bar.sync");
        notify({
          title: `${account.label} deleted`,
          body: "Account and its OAuth session files were permanently removed.",
          level: "info",
        });
      } catch (err) {
        this.settingsError = String(err?.message || err);
      } finally {
        this.busy = false;
        this.busyLabel = "";
        cx.notify();
      }
    });
  }

  // --- Auth dialog actions ---

  startAuth(cx) {
    if (this.target.machine) {
      this.authPhase = "error";
      this.authError = `Sign in on ${this.target.label}.`;
      cx.notify();
      return;
    }
    const base = this.account?.base_url;
    if (!base) {
      this.authPhase = "error";
      this.authError = "Account has no active container. Enable Usage or Herdr first.";
      cx.notify();
      return;
    }
    this.authPhase = "starting";
    this.authError = "";
    this.authUrl = "";
    this.authHint = "";
    this.copied = false;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await fetch(`${base}/auth/start`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            account_id: this.account.id,
            harness: this.account.harness,
          }),
        });
        const data = await res.json();
        if (this.account.auth_provider === "commandcode") {
          if (data?.auth_provider !== "commandcode" || data?.account_id !== this.account.id || data?.input_kind !== "api_key") {
            this.authPhase = "error";
            this.authError = "Could not verify the Command Code account. Refresh accounts and check the usage-streamer version.";
            cx.notify();
            return;
          }
        }
        const kind = data?.input_kind || defaultInputKindForHarness(this.account.harness);
        if (!res.ok || (kind !== "api_key" && !data?.url)) {
          this.authPhase = "error";
          this.authError = data?.error || `HTTP ${res.status}`;
          cx.notify();
          return;
        }
        this.authUrl = data.url || "";
        this.inputKind = kind;
        this.userCode = data.user_code || "";
        this.authHint = data.hint || "";
        this.authPhase = "awaiting_input";
        cx.notify();

        if (this.authUrl && kind !== "api_key") {
          exec("xdg-open", [this.authUrl]).catch(() => {});
        }
        this.input?.focus();
        cx.timer.after(400, () => this.input?.focus());
      } catch (_err) {
        this.authPhase = "error";
        this.authError = `Could not reach ${this.account.container || "container"}.`;
        cx.notify();
      }
    });
  }

  submitAuth(cx) {
    if (this.target.machine || this.authPhase !== "awaiting_input") return;
    const value = (this.input?.value() ?? this.inputValue ?? "").trim();
    if (!value && this.inputKind !== "device_code") {
      this.authError =
        this.inputKind === "callback_url"
          ? "Paste the localhost callback URL from your browser address bar first."
          : this.inputKind === "api_key"
            ? "Paste your API key (or JSON credentials) first."
            : "Paste the authorization code from the browser first.";
      this.input?.focus();
      cx.notify();
      return;
    }

    const base = this.account?.base_url;
    this.authPhase = "submitting";
    this.authError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await fetch(`${base}/auth/submit`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            account_id: this.account.id,
            harness: this.account.harness,
            auth_provider: this.account.auth_provider,
            value,
          }),
        });
        const data = await res.json();
        if (!res.ok || data?.status !== "ok") {
          this.authPhase = "error";
          this.authError = data?.error || `Sign-in failed (HTTP ${res.status})`;
          cx.notify();
          return;
        }
        this.authPhase = "done";
        run("usage-bar.sync");
        notify({
          title: `${this.account?.label || this.account?.id} signed in`,
          body: this.account?.auth_provider === "commandcode"
            ? "Command Code key saved in the account vault. Models are loading."
            : "OAuth session saved in account vault. Usage limits updated.",
          level: "success",
        });
        if (this.overlayId) closeOverlay(this.overlayId);
      } catch (_err) {
        this.authPhase = "error";
        this.authError = "Failed to send response to container.";
        cx.notify();
      }
    });
  }

  cancelAuth() {
    const base = this.account?.base_url;
    if (base && !this.target.machine) {
      fetch(`${base}/auth/cancel`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          account_id: this.account.id,
          harness: this.account.harness,
        }),
      }).catch(() => {});
    }
    this.authPhase = "done";
    if (this.overlayId) closeOverlay(this.overlayId);
  }

  copyAuthUrl(cx) {
    if (!this.authUrl) return;
    cx.spawn(async (cx) => {
      try {
        await exec("wl-copy", ["--", this.authUrl]);
        this.copied = true;
        cx.notify();
        cx.timer.after(2000, (cx) => {
          this.copied = false;
          cx.notify();
        });
      } catch (_e) {}
    });
  }

  // --- Import OAuth dialog actions ---

  chooseOAuthFile(cx) {
    if (this.importBusy) return;
    this.importError = "";
    cx.spawn(async (cx) => {
      try {
        const picked = await pickFiles({ prompt: "Select OAuth file", multiple: false });
        if (Array.isArray(picked) && picked.length > 0 && picked[0]) {
          this.importFilePath = picked[0];
          this.pathInput?.set_value(picked[0]);
          cx.notify();
        }
      } catch (err) {
        this.importError = String(err?.message || err);
        cx.notify();
      }
    });
  }

  pasteClipboardToImport(cx) {
    if (this.importBusy) return;
    this.importError = "";
    cx.spawn(async (cx) => {
      try {
        let res = await exec("wl-paste", ["--no-newline"], { timeout: 5000 });
        if (res.code !== 0) {
          res = await exec("wl-paste", [], { timeout: 5000 });
        }
        if (res.code !== 0 || !res.stdout) {
          this.importError = "Clipboard is empty or wl-paste unavailable.";
          cx.notify();
          return;
        }
        const text = res.stdout.trim();
        if (this.importHarness === "commandcode") {
          this.keyInput.set_value(text);
        } else {
          this.importJson = text;
          this.jsonInput?.set_value(text);
        }
        cx.notify();
      } catch (err) {
        this.importError = String(err?.message || err);
        cx.notify();
      }
    });
  }

  submitImport(cx) {
    if (this.importBusy || this.showRemoteSetupHint("Import OAuth")) return;
    const isCommandCode = this.importHarness === "commandcode";
    const rawJson = (isCommandCode ? this.keyInput.value() : (this.jsonInput?.value() ?? this.importJson ?? "")).trim();
    const filePath = (this.pathInput?.value() ?? this.importFilePath ?? "").trim();
    if (!rawJson && !filePath) {
      this.importError = isCommandCode ? "Select a file or paste a Command Code API key." : "Select an OAuth file or paste its JSON content first.";
      cx.notify();
      return;
    }

    this.importBusy = true;
    this.importError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        if (rawJson && !isCommandCode) {
          // Validate JSON client-side for immediate feedback before writing temp file.
          let parsed;
          try {
            parsed = JSON.parse(rawJson);
          } catch (_e) {
            throw new Error("Pasted text is not valid JSON.");
          }
          if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
            throw new Error("OAuth content must be a JSON object.");
          }
        }
        const runImport = (sourcePath, deleteSource) => {
          const args = this.targetAccount
            ? ["set-auth", this.targetAccount.id, "--file", sourcePath]
            : ["import", this.importHarness, "--file", sourcePath];
          if (deleteSource) args.push("--delete-source");
          return this.target.pool(args);
        };
        const res = rawJson
          ? await withPrivateTempFile("auth", rawJson, "Could not create a private import directory.", (path) => runImport(path, true))
          : await runImport(filePath, false);
        run("usage-bar.sync");

        const acc = this.targetAccount ? res.account || this.targetAccount : res.added;
        const label = acc?.label || acc?.id || harnessBadgeLabel(this.importHarness);
        const emailSuffix = res.email ? ` (${res.email})` : "";
        notify({
          title: `${label} ready`,
          body: isCommandCode ? "Command Code key imported. Checking access and loading models." : `OAuth credentials imported${emailSuffix}. Limits will update automatically.`,
          level: "success",
        });
        if (this.overlayId) closeOverlay(this.overlayId);
      } catch (err) {
        this.importError = String(err?.message || err);
      } finally {
        this.importBusy = false;
        cx.notify();
      }
    });
  }

  // --- Popup actions ---

  refreshPopup(cx, forceRefresh) {
    if (!this.account) return;
    if (this.popupRefreshInFlight) {
      if (forceRefresh) this.popupRefreshQueued = true;
      return;
    }
    this.popupRefreshInFlight = true;
    if (forceRefresh) {
      this.refreshing = true;
      cx.notify();
    }
    cx.spawn(async (cx) => {
      let changed = false;
      try {
        changed = this.replacePolled("snapshot", await fetchAccountSnapshot(this.target, this.account, forceRefresh));
        if (forceRefresh) {
          run("usage-bar.sync");
        }
      } finally {
        this.popupRefreshInFlight = false;
        this.refreshing = false;
        if (forceRefresh || changed) cx.notify();
        if (this.popupRefreshQueued) {
          this.popupRefreshQueued = false;
          this.refreshPopup(cx, true);
        }
      }
    });
  }

  copyModelId(cx, modelId) {
    if (!modelId) return;
    try {
      cx.write_to_clipboard(modelId);
      this.copiedModelId = modelId;
      cx.notify();
      cx.timer.after(1500, (cx) => {
        if (this.copiedModelId === modelId) {
          this.copiedModelId = null;
          cx.notify();
        }
      });
    } catch (_e) {}
  }

  // --- Render helpers ---

  renderBucketMetric(t, label, bucket) {
    if (!bucket) return null;
    const pct = bucket.remaining_percent ?? Math.round(clamp01(bucket.remaining_fraction) * 100);
    const color = pctColor(pct, t);
    return h_flex()
      .gap(4)
      .items_center()
      .flex_none()
      .child(div().text_color(t.dim).text_size(10.5).child(label))
      .child(miniBar(bucket.remaining_fraction, 22, 4, color, t.border))
      .child(div().text_color(color).font_medium().text_size(11).child(`${pct}%`));
  }

  renderPill(t, account) {
    const snap = this.snapshots[account.id] ?? {
      account_id: account.id,
      account_name: account.label,
      harness: account.harness,
      status: "loading",
    };
    const name = account.label || snap.account_name || account.id;
    const limits = primaryLimits(snap);
    const status = snap.status || "loading";

    let dotColor = t.dim;
    let tooltipText = `${name} (${account.container || "idle"})`;

    if (status === "ok" && limits) {
      const p5 = limits.five_hour?.remaining_percent ?? 100;
      const pw = limits.weekly?.remaining_percent ?? 100;
      const pm = limits.monthly?.remaining_percent ?? 100;
      dotColor = pctColor(Math.min(p5, pw, pm), t);
      const grpLabel =
        account.harness === "agy"
          ? snap?.limits?.gemini
            ? "Gemini"
            : "3P"
          : snap.plan_type
            ? `${harnessBadgeLabel(account.auth_provider || account.harness)} (${accountPlanLabel(snap)})`
            : harnessBadgeLabel(account.auth_provider || account.harness);
      const r5 = limits.five_hour
        ? `${bucketShortLabel(limits.five_hour, "5h")} ${p5}% (${formatReset(limits.five_hour.reset_time)})`
        : "";
      const rw = limits.weekly
        ? `${bucketShortLabel(limits.weekly, "W")} ${pw}% (${formatReset(limits.weekly.reset_time)})`
        : "";
      const rm = limits.monthly
        ? `${bucketShortLabel(limits.monthly, "M")} ${pm}% (${formatReset(limits.monthly.reset_time)})`
        : "";
      const tp = account.harness === "agy" && snap?.limits?.gemini ? snap?.limits?.third_party : null;
      const tpStr = tp
        ? ` | Claude/GPT: 5h ${tp.five_hour?.remaining_percent ?? "-"}% · W ${tp.weekly?.remaining_percent ?? "-"}%`
        : "";
      const herdrTag = account.allow_herdr ? " · Herdr ON" : " · Herdr OFF";
      const proxyTag = account.proxy_id
        ? ` · Proxy ${account.proxy_exit_ip || account.proxy_host || account.proxy_id}${account.proxy_ping_ms ? ` (${account.proxy_ping_ms}ms)` : ""}`
        : "";
      const emailTag = snap.email ? ` (${snap.email})` : "";
      tooltipText = `${name}${emailTag} · ${grpLabel}: ${[r5, rw, rm].filter(Boolean).join(" · ")}${tpStr} [${account.container}${proxyTag}${herdrTag}]`;
    } else if (status === "ok" && commandCodeBalance(snap)) {
      dotColor = t.done;
      tooltipText = [name, accountPlanLabel(snap), commandCodeBalance(snap)].filter(Boolean).join(" · ");
    } else if (status === "unauthenticated") {
      dotColor = t.working;
      tooltipText = account.auth_provider === "commandcode"
        ? `${name} · Click to sign in with your API key`
        : `${name}: click to sign in via browser (${account.container || ""})`;
    } else if (status === "offline" || status === "error") {
      dotColor = t.blocked;
      tooltipText = `${name}: ${snap.error || status}`;
    }

    const pill = h_flex()
      .id(`usage-pill-${account.id}`)
      .h(20)
      .px(8)
      .gap(6)
      .items_center()
      .flex_none()
      .rounded(5)
      .bg(t.surface)
      .border_1()
      .border_color(t.border)
      .hover((s) => s.bg(t.hover))
      .cursor_pointer()
      .tooltip(tooltipText)
      .on_mouse_down("left", (e) => {
        if (status === "unauthenticated") {
          this.openAuthDialog(account);
          return;
        }
        const isAgyMulti =
          account.harness === "agy" &&
          Boolean(snap?.limits?.gemini) &&
          Boolean(snap?.limits?.third_party);
        const nonAgyGroups = Array.isArray(snap?.groups)
          ? snap.groups.filter((g) => Array.isArray(g?.buckets) && g.buckets.length > 0)
          : [];
        const nonAgyBucketCount = nonAgyGroups.reduce((sum, g) => sum + g.buckets.length, 0);
        const hasExtraGroups =
          account.harness !== "agy" && (nonAgyGroups.length > 1 || nonAgyBucketCount > 2);
        const singleBucketOnly =
          !isAgyMulti &&
          !hasExtraGroups &&
          Boolean(limits?.five_hour) !== Boolean(limits?.weekly);
        const zoom = Number(settings()?.zoom) || 1;
        const popupWidth = 396;
        let popupHeight = 230;
        if (status === "ok") {
          const hasModels = Array.isArray(snap?.models) && snap.models.length > 0;
          if (isAgyMulti || hasExtraGroups || hasModels) {
            popupHeight = 396;
          } else if (singleBucketOnly) {
            popupHeight = 290;
          } else {
            popupHeight = 320;
          }
        }
        const renderedHeight = Math.ceil(popupHeight * zoom);
        // Footer bar is 28px high and pill is 20px centered inside it => bounds.y - 4*zoom is footer top edge.
        const barTopY = e?.bounds
          ? Math.floor(e.bounds.y - 4 * zoom)
          : Math.floor((e?.position?.y ?? renderedHeight + 40) - 14 * zoom);
        const popupX = Math.max(8, Math.round(e?.bounds ? e.bounds.x : (e?.position?.x ?? 12)));
        const popupY = Math.max(8, barTopY - renderedHeight - Math.ceil(6 * zoom));
        openOverlay({
          mod: "usage-bar",
          kind: "popup",
          width: popupWidth,
          height: popupHeight,
          at: { x: popupX, y: popupY },
          props: {
            view: "popup",
            machine: this.target.machine,
            account,
            snapshot: snap,
            pollMs: this.pollMs,
          },
        });
      })
      .child(div().size(6).rounded_full().bg(dotColor).flex_none())
      .child(div().text_color(t.foreground).font_medium().text_size(11).flex_none().child(name));

    if (status === "ok" && limits) {
      const metrics = [
        this.renderBucketMetric(t, bucketShortLabel(limits.five_hour, "5h"), limits.five_hour),
        this.renderBucketMetric(t, bucketShortLabel(limits.weekly, "W"), limits.weekly),
        this.renderBucketMetric(t, bucketShortLabel(limits.monthly, "M"), limits.monthly),
      ].filter(Boolean);
      const items = [];
      for (let i = 0; i < metrics.length; i++) {
        if (i > 0) items.push(div().text_color(t.dim).text_size(10).child("·"));
        items.push(metrics[i]);
      }
      return pill.children(items);
    }

    if (status === "ok" && commandCodeBalance(snap)) {
      return pill.child(div().text_color(t.muted).text_size(10.5).child(commandCodeBalance(snap)));
    }
    if (status === "unauthenticated") {
      return pill.child(div().text_color(t.working).text_size(10.5).child("sign in"));
    }
    if (status === "loading") {
      return pill.child(div().text_color(t.dim).text_size(10.5).child("..."));
    }
    return pill.child(
      div().text_color(t.dim).text_size(10.5).child(status === "offline" ? "offline" : "err")
    );
  }

  scrollBarPills(cx, visibleCount, delta) {
    if (!this.barScrollHandle || visibleCount <= 1) return;
    const contentW = this.barScrollHandle.content_size?.()?.width ?? 0;
    const viewW = this.barScrollHandle.viewport_size?.()?.width ?? 0;
    if (contentW > 0 && viewW > 0 && contentW <= viewW + 1) return;
    const curOffX = this.barScrollHandle.offset?.()?.x ?? 0;
    if (contentW > viewW && viewW > 0) {
      const approxIdx = Math.round((curOffX / Math.max(1, contentW - viewW)) * (visibleCount - 1));
      if (delta > 0 && this.barScrollIndex < approxIdx) this.barScrollIndex = approxIdx;
      if (delta < 0 && this.barScrollIndex > approxIdx) this.barScrollIndex = approxIdx;
    }
    const next = Math.max(0, Math.min(visibleCount - 1, this.barScrollIndex + delta));
    this.barScrollIndex = next;
    this.barScrollHandle.scroll_to_item(next);
    cx.notify();
  }

  renderBar(_cx) {
    const t = theme();
    const visibleAccounts = this.accounts.filter((a) => a.show_usage);
    const latestUpdated = visibleAccounts
      .map((a) => this.snapshots[a.id]?.updated_at)
      .filter(Boolean)
      .sort()
      .pop();

    const containerSummary = this.containers
      .map((c) => `${c.name}: ${(c.slots || []).join(", ")}`)
      .join(" | ");

    const contentW = this.barScrollHandle?.content_size?.()?.width ?? 0;
    const viewW = this.barScrollHandle?.viewport_size?.()?.width ?? 0;
    const offX = this.barScrollHandle?.offset?.()?.x ?? 0;
    const isOverflowing = visibleAccounts.length > 0 && contentW > 0 && viewW > 0 && contentW > viewW + 2;
    const canScrollLeft = isOverflowing && offX > 1;
    const canScrollRight = isOverflowing && offX + viewW < contentW - 1;

    const scrollBtn = (id, label, enabled, delta) =>
      h_flex()
        .id(id)
        .h(20)
        .w(16)
        .items_center()
        .justify_center()
        .flex_none()
        .rounded(4)
        .bg(t.surface)
        .border_1()
        .border_color(t.border)
        .text_size(11)
        .text_color(enabled ? t.muted : t.dim)
        .when(!enabled, (el) => el.opacity(0.4))
        .when(enabled, (el) =>
          el
            .cursor_pointer()
            .hover((s) => s.bg(t.hover).text_color(t.foreground))
            .on_click((_e, cx) => this.scrollBarPills(cx, visibleAccounts.length, delta))
        )
        .child(label);

    return h_flex()
      .size_full()
      .px(8)
      .gap(8)
      .items_center()
      .overflow_hidden()
      .bg(t.chrome)
      .border_t(1)
      .border_color(t.border)
      .text_size(11.5)
      .text_color(t.muted)
      .child(
        h_flex()
          .id("usage-settings-btn")
          .h(20)
          .px(6)
          .items_center()
          .justify_center()
          .rounded(5)
          .bg(t.surface)
          .border_1()
          .border_color(t.border)
          .text_size(12)
          .text_color(t.muted)
          .hover((s) => s.bg(t.hover).text_color(t.foreground))
          .cursor_pointer()
          .flex_none()
          .tooltip("Manage accounts, proxies & profiles")
          .on_click(() => this.openSettingsDialog())
          .child("⚙")
      )
      .child(
        h_flex().id("usage-sync-btn").h(20).px(7).items_center().flex_none()
          .rounded(5).bg(t.surface).border_1().border_color(t.border)
          .text_size(11).font_semibold().text_color(t.foreground)
          .hover((el) => el.bg(t.hover)).cursor_pointer()
          .tooltip("Copy selected settings between machines")
          .on_click(() => this.openSettingsDialog("sync"))
          .child("⇄ Sync")
      )
      .child(
        h_flex()
          .id("usage-open-terminal-btn")
          .h(20)
          .px(7)
          .items_center()
          .justify_center()
          .rounded(5)
          .bg(t.surface)
          .border_1()
          .border_color(t.border)
          .text_size(10)
          .font_semibold()
          .text_color(t.foreground)
          .hover((s) => s.bg(t.hover))
          .cursor_pointer()
          .flex_none()
          .tooltip("Open a terminal in the active Space")
          .on_click(() => this.openTerminalSession())
          .child(">_ TERM")
      )
      .child(
        h_flex()
          .id("usage-limits-overview-btn")
          .h(20)
          .px(7)
          .items_center()
          .justify_center()
          .rounded(5)
          .bg(t.surface)
          .border_1()
          .border_color(t.border)
          .text_size(10)
          .font_semibold()
          .text_color(t.muted)
          .hover((s) => s.bg(t.hover).text_color(t.foreground))
          .cursor_pointer()
          .flex_none()
          .tooltip("Open all accounts & limits overview (grouped alphabetically by service)")
          .on_click(() => this.openLimitsDialog())
          .child("LIMITS")
      )
      .child(
        h_flex()
          .id("usage-orchestrator-launch-btn")
          .h(20)
          .px(7)
          .gap(4)
          .items_center()
          .justify_center()
          .rounded(5)
          .bg(t.surface)
          .border_1()
          .border_color(t.accent)
          .text_size(10)
          .font_semibold()
          .text_color(t.accent)
          .hover((s) => s.bg(t.selected).text_color(t.foreground))
          .cursor_pointer()
          .flex_none()
          .tooltip("Quick-launch a sandboxed Team Lead Orchestrator (choose harness & account)")
          .on_click(() => this.openOrchestratorLauncher())
          .child("⚡ ORCHESTRATOR")
      )
      .when(isOverflowing, (el) => el.child(scrollBtn("usage-bar-scroll-left", "‹", canScrollLeft, -1)))
      .child(
        h_flex()
          .id("usage-bar-pills-scroll")
          .flex_1()
          .min_w(0)
          .h_full()
          .gap(8)
          .items_center()
          .overflow_x_scroll()
          .track_scroll(this.barScrollHandle)
          .on_size_change((sz, cx) => {
            const w = Math.round(sz?.width ?? 0);
            const cw = this.barScrollHandle?.content_size?.()?.width ?? 0;
            const vw = this.barScrollHandle?.viewport_size?.()?.width ?? 0;
            const ov = cw > 0 && vw > 0 && cw > vw + 2;
            if (w !== this.barLastViewW || ov !== this.barLastOverflow) {
              this.barLastViewW = w;
              this.barLastOverflow = ov;
              cx.notify();
            }
          })
          .on_scroll_wheel((e, cx) => {
            if (visibleAccounts.length <= 1) return;
            const dx = e?.delta?.x ?? 0;
            const dy = e?.delta?.y ?? 0;
            if (Math.abs(dy) > Math.abs(dx) && Math.abs(dy) > 0.5) {
              // Convert vertical mouse wheel into horizontal stepping across limit pills
              this.scrollBarPills(cx, visibleAccounts.length, dy < 0 ? 1 : -1);
            } else {
              // Refresh overflow chevrons after native horizontal scroll
              cx.notify();
            }
          })
          .when(visibleAccounts.length > 0, (el) =>
            el.children(visibleAccounts.map((a) => this.renderPill(t, a)))
          )
          .when(visibleAccounts.length === 0 && this.loadedPool && !this.poolError, (el) =>
            el.child(
              h_flex()
                .id("usage-empty-add")
                .h(20)
                .px(8)
                .items_center()
                .flex_none()
                .rounded(5)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .text_size(11)
                .text_color(t.muted)
                .hover((s) => s.bg(t.hover).text_color(t.foreground))
                .cursor_pointer()
                .on_click(() => this.openSettingsDialog())
                .child("+ Add account")
            )
          )
          .when(Boolean(this.poolError), (el) =>
            el.child(
              div()
                .flex_none()
                .text_size(10.5)
                .text_color(t.blocked)
                .tooltip(this.poolError)
                .child(this.poolMissing
                  ? `Pool not installed on ${this.target.label} (click ⚙)`
                  : this.loadedPool
                    ? "Container repair failed (click ⚙)"
                    : `Pool unavailable on ${this.target.label} (click ⚙)`)
            )
          )
          .when(this.refreshing && !this.loadedPool, (el) =>
            el.child(div().flex_none().text_size(10.5).text_color(t.dim).child(`Loading Pool on ${this.target.label}…`))
          )
      )
      .when(isOverflowing, (el) => el.child(scrollBtn("usage-bar-scroll-right", "›", canScrollRight, 1)))
      .when(this.containers.length > 0, (el) =>
        el.child(
          div()
            .px(5)
            .py(1)
            .rounded(4)
            .text_size(10)
            .text_color(t.dim)
            .flex_none()
            .tooltip(containerSummary || "Managed podman containers")
            .child(`${this.containers.length} box${this.containers.length === 1 ? "" : "es"}`)
        )
      )
      .when(Boolean(latestUpdated), (el) =>
        el.child(
          div()
            .text_size(10.5)
            .text_color(t.dim)
            .flex_none()
            .child(formatClock(latestUpdated))
        )
      )
      .child(
        h_flex()
          .id("usage-refresh-all")
          .h(20)
          .px(7)
          .items_center()
          .flex_none()
          .rounded(5)
          .text_size(11)
          .text_color(this.barRefreshVisible ? t.accent : t.dim)
          .hover((s) => s.bg(t.hover).text_color(t.foreground))
          .cursor_pointer()
          .tooltip("Reconcile & refresh all usage streamers now")
          .on_click((_e, cx) => this.refreshAll(cx, true, true, true))
          .child(this.barRefreshVisible ? "…" : "↻")
      );
  }

  renderCheckbox(t, id, checked, label, tooltipText, disabled, onToggle) {
    return h_flex()
      .id(id)
      .gap(6)
      .px(6)
      .py(3)
      .items_center()
      .flex_none()
      .rounded(5)
      .hover((s) => (disabled ? s : s.bg(t.hover)))
      .cursor_pointer()
      .tooltip(tooltipText)
      .on_click((e, cx) => {
        if (!disabled) onToggle(e, cx);
      })
      .child(
        h_flex()
          .size(14)
          .items_center()
          .justify_center()
          .rounded(3)
          .border_1()
          .border_color(checked ? t.accent : t.input)
          .bg(checked ? t.accent : t.background)
          .text_color(checked ? t.solid_foreground : t.dim)
          .text_size(10)
          .font_semibold()
          .child(checked ? "✓" : "")
      )
      .child(
        div()
          .text_size(11)
          .text_color(checked ? t.foreground : t.dim)
          .child(label)
      );
  }

  renderProxyPoolsSection(t) {
    const proxies = Array.isArray(this.proxies) ? this.proxies : [];
    const okCount = proxies.filter(
      (p) => !this.checkingProxyIds.has(p.id) && (p.status === "ok" || p.status === "slow")
    ).length;
    const anyChecking = this.checkingProxyIds.size > 0;
    const countBadge =
      proxies.length === 0
        ? "0 proxies"
        : anyChecking
          ? `${proxies.length} · checking…`
          : `${okCount}/${proxies.length} online`;

    const usageByProxy = new Map();
    for (const acc of this.accounts) {
      if (!acc.proxy_id) continue;
      if (!usageByProxy.has(acc.proxy_id)) usageByProxy.set(acc.proxy_id, []);
      usageByProxy.get(acc.proxy_id).push(acc.label);
    }
    const profilesByProxy = new Map();
    for (const prof of this.profiles ?? []) {
      if (!prof?.sandbox_proxy) continue;
      if (!profilesByProxy.has(prof.sandbox_proxy)) profilesByProxy.set(prof.sandbox_proxy, []);
      profilesByProxy.get(prof.sandbox_proxy).push(prof.id || `${prof.harness}/${prof.name}`);
    }

    const renderProxyRow = (pr) => {
      const isChecking = this.checkingProxyIds.has(pr.id);
      const isEditing = this.editingProxyId === pr.id;
      const ind = proxyIndicator(pr, isChecking);
      const usedBy = usageByProxy.get(pr.id) || [];
      const usedByProfiles = profilesByProxy.get(pr.id) || [];
      const hostPort = `${pr.host}:${pr.port}`;
      const usageParts = [];
      if (usedBy.length > 0) usageParts.push(`${usedBy.length} acc`);
      if (usedByProfiles.length > 0) usageParts.push(`${usedByProfiles.length} prof`);
      const usageTipParts = [];
      if (usedBy.length > 0) usageTipParts.push(`Accounts: ${usedBy.join(", ")}`);
      if (usedByProfiles.length > 0) usageTipParts.push(`Profiles: ${usedByProfiles.join(", ")}`);

      return v_flex()
        .id(`proxy-pool-row-${pr.id}`)
        .px(8)
        .py(5)
        .gap(6)
        .rounded(6)
        .bg(t.background)
        .border_1()
        .border_color(isEditing ? t.accent : t.border)
        .child(
          h_flex()
            .gap(8)
            .items_center()
            .child(
              div()
                .size(8)
                .rounded_full()
                .bg(ind.color)
                .flex_none()
                .tooltip(ind.tooltip)
            )
            .child(
              h_flex()
                .flex_1()
                .min_w(0)
                .gap(6)
                .items_center()
                .overflow_hidden()
                .child(
                  div()
                    .text_size(11.5)
                    .font_medium()
                    .text_color(t.foreground)
                    .flex_none()
                    .child(pr.label ? `${pr.label} (${hostPort})` : hostPort)
                )
                .when(Boolean(pr.has_auth), (el) =>
                  el.child(
                    div()
                      .px(4)
                      .py(1)
                      .rounded(3)
                      .bg(t.surface)
                      .border_1()
                      .border_color(t.border)
                      .text_size(9)
                      .text_color(t.dim)
                      .flex_none()
                      .tooltip(pr.username ? `Auth user: ${pr.username}` : "Authenticated SOCKS5")
                      .child("AUTH")
                  )
                )
                .when(!isChecking && Boolean(pr.exit_ip), (el) =>
                  el
                    .child(div().text_size(10.5).text_color(t.dim).flex_none().child("→"))
                    .child(
                      div()
                        .text_size(11)
                        .font_medium()
                        .text_color(t.muted)
                        .flex_none()
                        .child(pr.exit_ip)
                    )
                    .when(Boolean(pr.country), (cEl) =>
                      cEl.child(
                        div()
                          .px(4)
                          .py(1)
                          .rounded(3)
                          .bg(t.surface)
                          .border_1()
                          .border_color(t.border)
                          .text_size(9.5)
                          .font_medium()
                          .text_color(t.muted)
                          .flex_none()
                          .child(proxyCountryLabel(pr.country))
                      )
                    )
                )
                .when(!isChecking && pr.status === "error" && Boolean(pr.last_error), (el) =>
                  el.child(
                    div()
                      .text_size(10.5)
                      .text_color(PROXY_COLORS.red)
                      .tooltip(pr.last_error)
                      .child(pr.last_error)
                  )
                )
                .when(isChecking, (el) =>
                  el.child(div().text_size(10.5).text_color(t.dim).child("checking IP & ping…"))
                )
            )
            .when(usageParts.length > 0, (el) =>
              el.child(
                div()
                  .px(5)
                  .py(1)
                  .rounded(4)
                  .bg(t.surface)
                  .border_1()
                  .border_color(t.border)
                  .text_size(9.5)
                  .text_color(t.muted)
                  .flex_none()
                  .tooltip(usageTipParts.join(" · "))
                  .child(usageParts.join(" · "))
              )
            )
            .child(
              div()
                .px(6)
                .py(2)
                .rounded(4)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .text_size(10.5)
                .font_medium()
                .text_color(ind.color)
                .flex_none()
                .tooltip(ind.tooltip)
                .child(ind.badgeText)
            )
            .child(
              h_flex()
                .id(`proxy-edit-${pr.id}`)
                .h(22)
                .px(7)
                .items_center()
                .justify_center()
                .rounded(4)
                .border_1()
                .border_color(isEditing ? t.accent : t.border)
                .bg(isEditing ? t.selected : t.raised)
                .text_size(10)
                .text_color(isEditing ? t.foreground : t.muted)
                .flex_none()
                .when(this.savingProxyEdit || this.busy, (el) => el.opacity(0.5))
                .when(!this.savingProxyEdit && !this.busy, (el) =>
                  el
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) => (isEditing ? this.cancelEditProxy(cx) : this.startEditProxy(cx, pr)))
                )
                .tooltip("Edit proxy address/credentials or label (applies to all linked accounts & profiles)")
                .child(isEditing ? "Cancel" : "Edit")
            )
            .child(
              h_flex()
                .id(`proxy-check-${pr.id}`)
                .h(22)
                .px(6)
                .items_center()
                .justify_center()
                .rounded(4)
                .border_1()
                .border_color(t.border)
                .bg(t.raised)
                .text_size(11)
                .text_color(isChecking ? t.dim : t.muted)
                .flex_none()
                .when(isChecking, (el) => el.opacity(0.5))
                .when(!isChecking, (el) =>
                  el
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) => this.checkProxy(cx, pr.id))
                )
                .tooltip("Re-check exit IP and ping")
                .child(isChecking ? "…" : "↻")
            )
            .child(
              h_flex()
                .id(`proxy-del-${pr.id}`)
                .h(22)
                .px(6)
                .items_center()
                .justify_center()
                .rounded(4)
                .border_1()
                .border_color(t.border)
                .bg(t.raised)
                .text_size(11)
                .text_color(t.dim)
                .flex_none()
                .when(this.busy, (el) => el.opacity(0.5))
                .when(!this.busy, (el) =>
                  el
                    .cursor_pointer()
                    .hover((s) => s.border_color(PROXY_COLORS.red).text_color(PROXY_COLORS.red))
                    .on_click((_e, cx) => this.removeProxy(cx, pr))
                )
                .tooltip(
                  usedBy.length > 0
                    ? `Remove proxy (${usedBy.join(", ")} will switch to Direct)`
                    : "Remove proxy from pool"
                )
                .child("×")
            )
        )
        .when(isEditing, (el) =>
          el.child(
            v_flex()
              .pt(6)
              .gap(6)
              .border_t(1)
              .border_color(t.border)
              .child(
                h_flex()
                  .gap(6)
                  .items_center()
                  .child(
                    Input.new(this.proxyEditUrlInput)
                      .flex_1()
                      .h(27)
                      .px(8)
                      .rounded(5)
                      .border_1()
                      .border_color(this.proxyEditUrlFocused ? t.accent : t.input)
                      .bg(t.surface)
                      .text_size(11)
                      .text_color(t.foreground)
                  )
                  .child(
                    Input.new(this.proxyEditLabelInput)
                      .w(150)
                      .flex_none()
                      .h(27)
                      .px(8)
                      .rounded(5)
                      .border_1()
                      .border_color(this.proxyEditLabelFocused ? t.accent : t.input)
                      .bg(t.surface)
                      .text_size(11)
                      .text_color(t.foreground)
                  )
              )
              .child(
                h_flex()
                  .items_center()
                  .justify_between()
                  .gap(8)
                  .child(
                    div()
                      .flex_1()
                      .min_w(0)
                      .text_size(10)
                      .text_color(t.dim)
                      .child(
                        usageTipParts.length > 0
                          ? `Applies automatically to linked ${usageTipParts.join(" · ")} and reconciles containers.`
                          : "Edit SOCKS5 URL (socks5://[user:pass@]host:port or host:port[:user:pass]) and optional label."
                      )
                  )
                  .child(
                    h_flex()
                      .gap(6)
                      .items_center()
                      .flex_none()
                      .child(
                        h_flex()
                          .id(`proxy-edit-cancel-${pr.id}`)
                          .h(24)
                          .px(9)
                          .items_center()
                          .rounded(5)
                          .border_1()
                          .border_color(t.border)
                          .bg(t.surface)
                          .text_size(10.5)
                          .text_color(t.muted)
                          .cursor_pointer()
                          .hover((s) => s.bg(t.hover).text_color(t.foreground))
                          .on_click((_e, cx) => this.cancelEditProxy(cx))
                          .child("Cancel")
                      )
                      .child(
                        h_flex()
                          .id(`proxy-edit-save-${pr.id}`)
                          .h(24)
                          .px(10)
                          .items_center()
                          .rounded(5)
                          .border_1()
                          .border_color(t.solid)
                          .bg(t.solid)
                          .text_size(10.5)
                          .font_medium()
                          .text_color(t.solid_foreground)
                          .when(this.savingProxyEdit, (bEl) => bEl.opacity(0.5))
                          .when(!this.savingProxyEdit, (bEl) =>
                            bEl
                              .cursor_pointer()
                              .hover((s) => s.opacity(0.88))
                              .on_click((_e, cx) => this.saveEditProxy(cx))
                          )
                          .child(this.savingProxyEdit ? "Saving…" : "Save & Apply")
                      )
                  )
              )
          )
        );
    };

    return v_flex()
      .p(10)
      .gap(8)
      .rounded(8)
      .bg(t.surface)
      .border_1()
      .border_color(t.border)
      .child(
        h_flex()
          .items_center()
          .justify_between()
          .child(
            h_flex()
              .id("proxy-pools-toggle")
              .gap(6)
              .items_center()
              .cursor_pointer()
              .on_click((_e, cx) => {
                this.proxyPoolCollapsed = !this.proxyPoolCollapsed;
                cx.notify();
              })
              .child(
                div()
                  .text_size(11)
                  .text_color(t.dim)
                  .child(this.proxyPoolCollapsed ? "▸" : "▾")
              )
              .child(div().text_size(12.5).font_semibold().text_color(t.foreground).child("Proxy Pools"))
              .child(
                div()
                  .px(5)
                  .py(1)
                  .rounded(4)
                  .bg(t.background)
                  .border_1()
                  .border_color(t.border)
                  .text_size(9.5)
                  .text_color(t.dim)
                  .child("SOCKS5")
              )
              .child(
                div()
                  .px(5)
                  .py(1)
                  .rounded(4)
                  .bg(t.background)
                  .text_size(9.5)
                  .text_color(t.muted)
                  .child(countBadge)
              )
          )
          .when(proxies.length > 0, (el) =>
            el.child(
              h_flex()
                .id("proxy-check-all-btn")
                .h(22)
                .px(8)
                .gap(4)
                .items_center()
                .rounded(5)
                .border_1()
                .border_color(t.border)
                .bg(t.raised)
                .text_size(10.5)
                .text_color(anyChecking ? t.dim : t.muted)
                .when(anyChecking, (bEl) => bEl.opacity(0.6))
                .when(!anyChecking, (bEl) =>
                  bEl
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) => this.checkAllProxies(cx))
                )
                .tooltip("Check IP & ping for all SOCKS5 proxies")
                .child(anyChecking ? "Checking…" : "↻ Check all")
            )
          )
      )
      .when(!this.proxyPoolCollapsed, (el) =>
        el
          .child(
            h_flex()
              .gap(6)
              .items_center()
              .child(
                Input.new(this.proxyInput)
                  .flex_1()
                  .h(28)
                  .px(9)
                  .rounded(6)
                  .border_1()
                  .border_color(this.proxyInputFocused ? t.accent : t.input)
                  .bg(t.background)
                  .text_size(11.5)
                  .text_color(t.foreground)
              )
              .child(
                h_flex()
                  .id("proxy-add-btn")
                  .h(28)
                  .px(10)
                  .items_center()
                  .rounded(6)
                  .border_1()
                  .border_color(t.solid)
                  .bg(t.solid)
                  .text_color(t.solid_foreground)
                  .text_size(11.5)
                  .font_medium()
                  .flex_none()
                  .when(this.addingProxy, (bEl) => bEl.opacity(0.5))
                  .when(!this.addingProxy, (bEl) =>
                    bEl
                      .cursor_pointer()
                      .hover((s) => s.opacity(0.88))
                      .on_click((_e, cx) => this.addProxy(cx))
                  )
                  .child(this.addingProxy ? "Adding…" : "+ Add SOCKS5")
              )
          )
          .when(Boolean(this.proxyError), (errEl) =>
            errEl.child(
              div()
                .px(8)
                .py(5)
                .rounded(5)
                .bg(t.background)
                .border_1()
                .border_color(PROXY_COLORS.red)
                .text_size(10.5)
                .text_color(PROXY_COLORS.red)
                .child(this.proxyError)
            )
          )
          .when(Boolean(this.proxyEditNotice), (noteEl) =>
            noteEl.child(
              div()
                .px(8)
                .py(5)
                .rounded(5)
                .bg(t.background)
                .border_1()
                .border_color(t.accent)
                .text_size(10.5)
                .text_color(t.accent)
                .child(this.proxyEditNotice)
            )
          )
          .when(proxies.length === 0, (emptyEl) =>
            emptyEl.child(
              div()
                .py(4)
                .text_size(11)
                .text_color(t.dim)
                .child("No SOCKS5 proxies added yet. Paste a proxy above to test its exit IP & ping.")
            )
          )
          .when(proxies.length > 0, (listEl) =>
            listEl.child(
              this.nestedScrollBox(
                "settings-proxy-list",
                320,
                v_flex().w_full().gap(4).children(proxies.map(renderProxyRow)),
                this.proxyListScrollHandle
              )
            )
          )
      );
  }

  renderAccountProxyPicker(t, acc) {
    return this.renderProxyPicker(t, acc.id, acc.label, acc.proxy_id || "", false,
      (cx, value) => this.assignAccountProxy(cx, acc, value));
  }

  renderProxyPicker(t, id, label, value, isProfile, assign) {
    const proxies = Array.isArray(this.proxies) ? this.proxies : [];
    const assigned = proxies.find((p) => p.id === value);
    const isOpen = (isProfile ? this.profileProxyPickerId : this.proxyPickerAccountId) === id;
    const assignedInd = assigned ? proxyIndicator(assigned, this.checkingProxyIds.has(assigned.id)) : null;
    const triggerLabel = assigned ? proxyAddressLabel(assigned)
      : isProfile ? sandboxProxyLabel(value, proxies) : "Direct";
    const triggerTooltip = assigned ? `Proxy: ${assigned.host}:${assigned.port} · ${assignedInd.tooltip}` : triggerLabel;
    const pickerKey = `${isProfile ? "profile" : "account"}-${id}`;

    const triggerBtn = h_flex()
      .h(24)
      .px(7)
      .gap(5)
      .items_center()
      .rounded(5)
      .border_1()
      .border_color(isOpen ? t.accent : assigned ? t.input : t.border)
      .bg(isOpen ? t.selected : t.raised)
      .hover((s) => (this.busy ? s : s.bg(t.hover)))
      .cursor_pointer()
      .flex_none()
      .tooltip(triggerTooltip)
      .when(Boolean(assignedInd), (el) =>
        el.child(div().size(7).rounded_full().bg(assignedInd.color).flex_none())
      )
      .when(!assignedInd, (el) =>
        el.child(
          div()
            .size(7)
            .rounded_full()
            .border_1()
            .border_color(t.dim)
            .flex_none()
        )
      )
      .child(
        div()
          .text_size(10.5)
          .font_medium()
          .text_color(assigned ? t.foreground : t.muted)
          .child(triggerLabel)
      )
      .child(div().text_size(9.5).text_color(t.dim).child("▾"));

    const anyChecking = this.checkingProxyIds.size > 0;
    const specialOption = (optionValue, title, detail) => {
      const isDirectSelected = value === optionValue;
      return h_flex()
        .id(`proxy-opt-${pickerKey}-${optionValue || "direct"}`)
        .px(9)
        .py(7)
        .gap(8)
        .items_center()
        .rounded(6)
        .border_1()
        .border_color(isDirectSelected ? t.accent : t.border)
        .bg(isDirectSelected ? t.selected : t.surface)
        .hover((s) => s.bg(isDirectSelected ? t.selected : t.hover))
        .cursor_pointer()
        .on_click((_e, cx) => assign(cx, optionValue))
        .child(
          div()
            .size(8)
            .rounded_full()
            .border_1()
            .border_color(isDirectSelected ? t.accent : t.dim)
            .flex_none()
        )
        .child(
          v_flex()
            .flex_1()
            .gap(1)
            .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child(title))
            .child(div().text_size(10).text_color(t.dim).child(detail))
        )
        .when(isDirectSelected, (el) =>
          el.child(div().text_size(12).font_semibold().text_color(t.accent).child("✓"))
        );
    };

    const renderProxyOption = (pr) => {
      const isSelected = value === pr.id;
      const isChecking = this.checkingProxyIds.has(pr.id);
      const ind = proxyIndicator(pr, isChecking);
      const hostPort = `${pr.host}:${pr.port}`;
      const others = this.accounts
        .filter((a) => a.proxy_id === pr.id && (isProfile || a.id !== id))
        .map((a) => a.label);
      const primaryTitle = pr.exit_ip || hostPort;
      const subParts = [];
      if (pr.exit_ip) subParts.push(hostPort);
      if (pr.label) subParts.push(pr.label);
      if (!isChecking && pr.status === "error" && pr.last_error) subParts.push(pr.last_error);
      if (others.length > 0) subParts.push(`used by ${others.join(", ")}`);
      const subtitle = subParts.join(" · ") || "SOCKS5 proxy";

      return h_flex()
        .id(`proxy-opt-${pickerKey}-${pr.id}`)
        .px(9)
        .py(7)
        .gap(8)
        .items_center()
        .rounded(6)
        .border_1()
        .border_color(isSelected ? t.accent : t.border)
        .bg(isSelected ? t.selected : t.surface)
        .hover((s) => s.bg(isSelected ? t.selected : t.hover))
        .cursor_pointer()
        .tooltip(ind.tooltip)
        .on_click((_e, cx) => assign(cx, pr.id))
        .child(div().size(8).rounded_full().bg(ind.color).flex_none())
        .child(
          v_flex()
            .flex_1()
            .min_w(0)
            .gap(2)
            .overflow_hidden()
            .child(
              h_flex()
                .gap(5)
                .items_center()
                .child(
                  div()
                    .text_size(11.5)
                    .font_semibold()
                    .text_color(t.foreground)
                    .child(primaryTitle)
                )
                .when(Boolean(pr.country), (el) =>
                  el.child(
                    div()
                      .px(4)
                      .py(1)
                      .rounded(3)
                      .bg(t.background)
                      .border_1()
                      .border_color(t.border)
                      .text_size(9.5)
                      .font_medium()
                      .text_color(t.muted)
                      .child(proxyCountryLabel(pr.country))
                  )
                )
                .when(Boolean(pr.has_auth), (el) =>
                  el.child(
                    div()
                      .px(4)
                      .py(1)
                      .rounded(3)
                      .bg(t.background)
                      .text_size(9)
                      .text_color(t.dim)
                      .child("AUTH")
                  )
                )
            )
            .child(
              div()
                .text_size(10)
                .text_color(pr.status === "error" && !isChecking ? PROXY_COLORS.red : t.dim)
                .child(subtitle)
            )
        )
        .child(
          h_flex()
            .gap(6)
            .items_center()
            .flex_none()
            .child(
              div()
                .px(5)
                .py(1)
                .rounded(4)
                .bg(t.background)
                .border_1()
                .border_color(t.border)
                .text_size(10)
                .font_medium()
                .text_color(ind.color)
                .child(ind.badgeText)
            )
            .when(isSelected, (el) =>
              el.child(div().text_size(12).font_semibold().text_color(t.accent).child("✓"))
            )
        );
    };

    const renderContent = () => v_flex()
      .w(360)
      .p(8)
      .gap(6)
      .rounded(8)
      .bg(t.popover)
      .border_1()
      .border_color(t.border)
      .shadow_lg()
      .text_color(t.foreground)
      .child(
        h_flex()
          .items_center()
          .justify_between()
          .px(2)
          .child(
            div()
              .text_size(11.5)
              .font_semibold()
              .text_color(t.foreground)
              .child(`Proxy · ${label}`)
          )
          .when(proxies.length > 0, (el) =>
            el.child(
              h_flex()
                .id(`proxy-picker-recheck-${pickerKey}`)
                .px(6)
                .py(2)
                .rounded(4)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .text_size(10)
                .text_color(anyChecking ? t.dim : t.muted)
                .when(!anyChecking, (bEl) =>
                  bEl
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) => this.checkAllProxies(cx))
                )
                .child(anyChecking ? "Checking…" : "↻ Check all")
            )
          )
      )
      .when(isProfile, (el) => el.child(specialOption("same_as_account", "Same as account (default)", "Use the selected account’s proxy")))
      .child(specialOption(isProfile ? "direct" : "", "Direct (no proxy)",
        isProfile ? "Sandbox connects directly; harness keeps the account proxy" : "Use host network directly"))
      .when(proxies.length === 0, (el) =>
        el.child(
          div()
            .px(8)
            .py(10)
            .rounded(6)
            .bg(t.surface)
            .text_size(10.5)
            .text_color(t.dim)
            .child("No SOCKS5 proxies in pool yet. Add one in Proxy Pools above.")
        )
      )
      .when(proxies.length > 0, (el) =>
        el.child(
          div()
            .w_full()
            .on_scroll_wheel((_e, cx) => { cx?.stop_propagation?.(); })
            .child(
              v_flex()
                .id(`proxy-picker-list-${pickerKey}`)
                .gap(4)
                .max_h(240)
                .overflow_y_scroll()
                .children(proxies.map(renderProxyOption))
            )
        )
      );

    return Popover.new(`proxy-popover-${pickerKey}`)
      .anchor("top_right")
      .open(isOpen)
      .overlay_closable(true)
      .on_open_change((open, cx) => {
        if (this.busy && open) return;
        if (isProfile) {
          this.profileProxyPickerId = open ? id : null;
          if (open) {
            this.profileAccPickerId = null;
            this.profileHostPickerId = null;
            this.profileHostSearch?.set_value("");
          }
        } else {
          this.proxyPickerAccountId = open ? id : null;
        }
        cx.notify();
      })
      .trigger(triggerBtn)
      // Keep the content slot present for the native trigger, but build only the open menu.
      .content(isOpen ? renderContent() : div());
  }

  renderAddHarnessMenu(t, kind, add) {
    const id = `add-${kind}`;
    const open = this.addHarnessMenu === kind;
    return Popover.new(`${id}-menu`)
      .anchor("bottom_left")
      .open(open)
      .overlay_closable(true)
      .on_open_change((next, cx) => {
        if (this.busy && next) return;
        this.addHarnessMenu = next ? kind : null;
        cx.notify();
      })
      .trigger(h_flex().id(id).h(28).px(11).items_center().rounded(6).bg(t.solid)
        .text_color(t.solid_foreground).text_size(11.5).font_medium()
        .when(this.busy, (el) => el.opacity(0.5))
        .when(!this.busy, (el) => el.cursor_pointer().hover((s) => s.opacity(0.88)))
        .child(`+ Add ${kind} ▾`))
      .content(open ? v_flex().w(180).p(6).gap(2).rounded(7).bg(t.popover)
        .border_1().border_color(t.border).shadow_lg()
        .children((kind === "account" ? accountProviderOptions(this.harnesses) : this.harnesses).map((h) => h_flex().id(`${id}-${h.id}`)
          .px(8).py(6).rounded(4).text_size(11.5).text_color(t.foreground)
          .when(!this.busy, (el) => el.cursor_pointer().hover((s) => s.bg(t.hover))
            .on_click((_e, cx) => {
              this.addHarnessMenu = null;
              add(cx, h.id);
              cx.notify();
            }))
          .child(h.label))) : div());
  }

  renderProfilesTab(t, actionBtn) {
    const segBtn = (id, label, active, onClick) =>
      h_flex()
        .id(id)
        .h(24)
        .px(9)
        .items_center()
        .rounded(5)
        .border_1()
        .border_color(active ? t.accent : t.border)
        .bg(active ? t.selected : t.background)
        .text_size(11)
        .text_color(active ? t.foreground : t.muted)
        .when(!this.busy, (el) => el.cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground)).on_click(onClick))
        .child(label);

    const curStrategy = this.defaults?.account_strategy || "smallest_first";
    const curNet = this.defaults?.network_mode || "host";
    const curKeepFree = this.defaults?.keep_free_model_accounts !== false;
    const curJevAuto = this.defaults?.jev_auto_select !== false;

    const defaultsCard = v_flex()
      .w_full()
      .flex_shrink_0()
      .overflow_hidden()
      .p(10)
      .gap(7)
      .rounded(7)
      .bg(t.surface)
      .border_1()
      .border_color(t.border)
      .child(
        div()
          .text_size(11)
          .font_semibold()
          .text_color(t.muted)
          .child("Global Sandbox Defaults (inherited by Spaces unless overridden)")
      )
      .child(
        h_flex()
          .gap(6)
          .items_center()
          .flex_wrap()
          .child(div().w(125).flex_none().text_size(11).text_color(t.dim).child("Account strategy:"))
          .child(
            segBtn("g-strat-small", "Smallest first", curStrategy === "smallest_first", (_e, cx) =>
              this.updateGlobalDefault(cx, "account-strategy", "smallest_first")
            )
          )
          .child(
            segBtn("g-strat-large", "Largest first", curStrategy === "largest_first", (_e, cx) =>
              this.updateGlobalDefault(cx, "account-strategy", "largest_first")
            )
          )
      )
      .child(
        h_flex()
          .gap(6)
          .items_center()
          .flex_wrap()
          .child(div().w(125).flex_none().text_size(11).text_color(t.dim).child("Sandbox network:"))
          .child(
            segBtn("g-net-host", "Host", curNet === "host", (_e, cx) =>
              this.updateGlobalDefault(cx, "network-mode", "host")
            )
          )
          .child(
            segBtn("g-net-iso", "Isolated (pasta)", curNet === "isolated", (_e, cx) =>
              this.updateGlobalDefault(cx, "network-mode", "isolated")
            )
          )
          .child(
            segBtn("g-net-off", "Offline", curNet === "offline", (_e, cx) =>
              this.updateGlobalDefault(cx, "network-mode", "offline")
            )
          )
      )
      .child(
        h_flex()
          .gap(6)
          .items_center()
          .flex_wrap()
          .child(div().w(125).flex_none().text_size(11).text_color(t.dim).child("Free models:"))
          .child(
            this.renderCheckbox(
              t,
              "g-keep-free-models",
              curKeepFree,
              "Keep exhausted accounts with free models",
              "Do not ignore accounts with 0% paid quota when they still offer free models (e.g. OpenCode Zen Free)",
              this.busy,
              (_e, cx) => this.updateGlobalDefault(cx, "keep-free-model-accounts", String(!curKeepFree))
            )
          )
      )
      .child(
        h_flex()
          .gap(6)
          .items_center()
          .flex_wrap()
          .child(div().w(125).flex_none().text_size(11).text_color(t.dim).child("JEV router:"))
          .child(
            this.renderCheckbox(
              t,
              "g-jev-auto-select",
              curJevAuto,
              "JEV auto-select profile & model",
              "Let TypeSafe JEV choose the best profile and model for each task from the sanitized Space catalog (overrideable per Space)",
              this.busy,
              (_e, cx) => this.updateGlobalDefault(cx, "jev-auto-select", String(!curJevAuto))
            )
          )
          .child(
            segBtn("g-jev-open-tab", "Configure JEV…", false, (_e, cx) => this.selectSettingsTab("jev", cx))
          )
      )
      .child(
        (() => {
          const curTerm = String(this.defaults?.default_terminal || "").trim();
          const detectedTerm = String(this.systemTerminal?.default || "").trim();
          const availableTerms = Array.isArray(this.systemTerminal?.available) ? this.systemTerminal.available : [];
          const osLabel = detectedTerm ? `OS default (${detectedTerm})` : "OS default";
          const statusLabel = curTerm || osLabel;
          return v_flex()
            .w_full()
            .gap(5)
            .child(
              h_flex()
                .w_full()
                .gap(6)
                .items_center()
                .flex_wrap()
                .child(div().w(125).flex_none().text_size(11).text_color(t.dim).child("Default terminal:"))
                .child(
                  div()
                    .w(240)
                    .min_w(160)
                    .child(Input.new(this.defaultTerminalInput).text_size(11))
                )
                .child(
                  segBtn("g-terminal-save", "Save", false, (_e, cx) => this.saveDefaultTerminal(cx))
                )
                .child(
                  segBtn("g-terminal-reset", "Reset to OS default", false, (_e, cx) =>
                    this.resetDefaultTerminal(cx)
                  )
                )
                .child(
                  div()
                    .id("g-terminal-status")
                    .px(6)
                    .py(2)
                    .rounded(4)
                    .bg(t.raised)
                    .border_1()
                    .border_color(t.border)
                    .text_size(10)
                    .text_color(curTerm ? t.accent : t.muted)
                    .child(statusLabel)
                )
            )
            .child(
              h_flex()
                .w_full()
                .gap(5)
                .items_center()
                .flex_wrap()
                .child(div().w(125).flex_none())
                .child(
                  segBtn("g-terminal-preset-default", "OS default", curTerm === "", (_e, cx) =>
                    this.resetDefaultTerminal(cx)
                  )
                )
                .children(
                  availableTerms.map((term) =>
                    segBtn(`g-terminal-preset-${term}`, term, curTerm === term, (_e, cx) =>
                      this.saveDefaultTerminal(cx, term)
                    )
                  )
                )
                .child(
                  segBtn("g-terminal-open-now", ">_ Open", false, () => this.openTerminalSession())
                )
            );
        })()
      );

    const renderProfileRow = (pr) => {
      const isOrch = Boolean(pr.orchestrator);
      const isConfirming = !isOrch && this.confirmDeleteProfileId === pr.id;
      const isEditing = this.editingProfile?.id === pr.id;
      const isAccOpen = this.profileAccPickerId === pr.id;
      const matchingAccs = isOrch ? this.orchestratorAccounts(pr.harness)
        : isAccOpen ? this.accounts.filter((a) => (
            a.harness === pr.harness ||
            (pr.harness === "opencode" && a.harness === "zcode" && !a.provider && !a.auth_provider)
          ) && !isAPIKeyAccount(a)).sort(compareAccountLabels) : [];
      const manualOnly = isOrch && matchingAccs.length > 0 && matchingAccs.every((a) => a.manual_only);
      const noKeys = isOrch && pr.harness === "opencode" && matchingAccs.length === 0;
      const isHostOpen = !isOrch && this.profileHostPickerId === pr.id;
      const hostAccs = !isOrch ? this.orchestratorAccounts(pr.harness) : [];
      const hostManualOnly = hostAccs.length > 0 && hostAccs.every((a) => a.manual_only);
      const canHostAuto = hostAccs.some((a) => !a.manual_only);
      const hostUnavailable = hostAccs.length === 0;
      const hostUnavailableTip = pr.harness === "opencode" && this.accounts.some(isAPIKeyAccount)
        ? "No OpenCode accounts available for Host mode. Check the keys and models allowed in this Space."
        : `No ${harnessBadgeLabel(pr.harness)} accounts added yet — add one in Settings → Accounts.`;
      const preview = promptPreview(pr.system_prompt);
      const profileProxyPopover = this.renderProxyPicker(t, pr.id, pr.name, pr.sandbox_proxy || "same_as_account", true,
        (cx, value) => this.assignProfileProxy(cx, pr, value));

      const accQuery = isAccOpen ? (this.profileAccSearch?.value() || "").trim().toLowerCase() : "";
      const accTerms = accQuery ? accQuery.split(/\s+/).filter(Boolean) : [];
      const filteredAccs = isAccOpen
        ? (accTerms.length > 0
          ? matchingAccs.filter((a) => accountMatchesSearch(a, accTerms, this.snapshots?.[a.id]))
          : matchingAccs)
        : [];
      const showAutoOpt = !manualOnly && !noKeys && (accTerms.length === 0 ||
        accTerms.every((term) => "auto best quota strategy".includes(term)));
      const hostQuery = isHostOpen ? (this.profileHostSearch?.value() || "").trim().toLowerCase() : "";
      const hostTerms = hostQuery ? hostQuery.split(/\s+/).filter(Boolean) : [];
      const filteredHostAccs = isHostOpen
        ? (hostTerms.length > 0
          ? hostAccs.filter((a) => accountMatchesSearch(a, hostTerms, this.snapshots?.[a.id]))
          : hostAccs)
        : [];
      const showHostAutoOpt = canHostAuto && (hostTerms.length === 0 ||
        hostTerms.every((term) => "auto best quota strategy".includes(term)));

      const openAsPopover = Popover.new(`prof-acc-pop-${pr.id}`)
        .open(isAccOpen)
        .on_open_change((open, cx) => {
          this.profileAccPickerId = open ? pr.id : null;
          this.profileAccSearch?.set_value("");
          if (open) {
            this.profileHostPickerId = null;
            this.profileHostSearch?.set_value("");
            this.profileAccSearch?.focus?.();
          }
          cx.notify();
        })
        .anchor("bottom_right")
        .trigger(
          h_flex()
            .id(`prof-acc-btn-${pr.id}`)
            .h(24)
            .px(6)
            .items_center()
            .justify_center()
            .rounded_r(5)
            .border_l(1)
            .border_color(t.background)
            .bg(t.solid)
            .text_color(t.solid_foreground)
            .text_size(9.5)
            .cursor_pointer()
            .hover((s) => s.opacity(0.88))
            .tooltip("Open tab using a specific account")
            .child("▾")
        )
        .content(isAccOpen ?
          v_flex()
            .w(260)
            .p(6)
            .gap(4)
            .rounded(7)
            .bg(t.popover)
            .border_1()
            .border_color(t.border)
            .shadow_lg()
            .child(
              h_flex()
                .w_full()
                .items_center()
                .justify_between()
                .px(4)
                .py(2)
                .child(
                  div()
                    .text_size(10)
                    .font_semibold()
                    .text_color(t.dim)
                    .child(isOrch ? "Launch orchestrator as…" : "Open setup tab as…")
                )
                .when(matchingAccs.length > 0, (el) =>
                  el.child(
                    div()
                      .text_size(9.5)
                      .text_color(t.dim)
                      .child(accTerms.length > 0 ? `${filteredAccs.length}/${matchingAccs.length}` : String(matchingAccs.length))
                  )
                )
            )
            .when(Boolean(this.profileAccSearch) && (matchingAccs.length > 0 || Boolean(accQuery)), (el) =>
              el.child(
                h_flex()
                  .w_full()
                  .gap(4)
                  .items_center()
                  .child(
                    Input.new(this.profileAccSearch)
                      .id(`prof-acc-search-${pr.id}`)
                      .flex_1()
                      .min_w(0)
                      .h(24)
                      .px(7)
                      .rounded(4)
                      .border_1()
                      .border_color(this.profileAccSearchFocused ? t.accent : t.input)
                      .bg(t.background)
                      .text_color(t.foreground)
                      .text_size(10.5)
                  )
                  .when(Boolean(accQuery), (row) =>
                    row.child(
                      h_flex()
                        .id(`prof-acc-search-clear-${pr.id}`)
                        .h(24)
                        .px(6)
                        .items_center()
                        .rounded(4)
                        .bg(t.raised)
                        .border_1()
                        .border_color(t.border)
                        .text_size(10)
                        .text_color(t.muted)
                        .cursor_pointer()
                        .hover((s) => s.bg(t.hover).text_color(t.foreground))
                        .on_click((_e, cx) => {
                          this.profileAccSearch?.set_value("");
                          this.profileAccSearch?.focus?.();
                          cx.notify();
                        })
                        .child("×")
                    )
                  )
              )
            )
            .when(showAutoOpt, (el) => el.child(
              h_flex()
                .id(`prof-acc-auto-${pr.id}`)
                .px(8)
                .py(5)
                .rounded(5)
                .bg(t.popover)
                .text_size(11)
                .font_medium()
                .text_color(t.foreground)
                .cursor_pointer()
                .hover((s) => s.bg(t.hover))
                .on_click((_e, cx) => {
                  this.profileAccPickerId = null;
                  this.profileAccSearch?.set_value("");
                  cx.notify();
                  this.openProfileInTab(pr, "auto");
                })
                .child(isOrch ? "Auto (best quota)" : "Auto (by strategy)")
            ))
            .child(
              div()
                .w_full()
                .on_scroll_wheel((_e, cx) => { cx?.stop_propagation?.(); })
                .child(
                  v_flex()
                    .id(`prof-acc-list-${pr.id}`)
                    .w_full()
                    .max_h(280)
                    .overflow_y_scroll()
                    .gap(2)
                    .when(matchingAccs.length === 0, (el) =>
                      el.child(div().px(8).py(5).text_size(10.5).text_color(t.dim).child(noKeys ? "No accounts in this Space" : "No accounts yet"))
                    )
                    .when(matchingAccs.length > 0 && filteredAccs.length === 0, (el) =>
                      el.child(div().px(8).py(5).text_size(10.5).text_color(t.dim).child("No matching accounts."))
                    )
                    .children(
                      filteredAccs.map((a) =>
                        h_flex()
                          .id(`prof-acc-opt-${pr.id}-${a.id}`)
                          .w_full()
                      .px(8)
                      .py(5)
                      .rounded(5)
                      .bg(t.popover)
                      .text_size(11)
                      .text_color(t.foreground)
                      .cursor_pointer()
                      .hover((s) => s.bg(t.hover))
                      .on_click((_e, cx) => {
                        this.profileAccPickerId = null;
                        this.profileAccSearch?.set_value("");
                        cx.notify();
                        this.openProfileInTab(pr, a.id);
                      })
                      .child(div().min_w(0).flex_1().truncate().tooltip(a.label || a.id).child(a.label))
                      .when(a.manual_only, (el) => el.gap(5).child(
                        div().flex_none().text_size(10).text_color(t.accent).child("Separate")))
                  )
                )
              )
            )
          : div());

      const openSplitBtn = h_flex()
        .items_center()
        .flex_none()
        .child(
          h_flex()
            .id(`prof-open-${pr.id}`)
            .h(24)
            .px(8)
            .items_center()
            .flex_none()
            .rounded_l(5)
            .bg(t.solid)
            .text_color(t.solid_foreground)
            .text_size(10.5)
            .font_medium()
            .when(noKeys, (el) => el.opacity(0.5).tooltip("Check the keys and models allowed in this Space"))
            .when(!noKeys, (el) => el.cursor_pointer().hover((s) => s.opacity(0.88))
              .tooltip(manualOnly ? "Choose a separate key for this launch" : isOrch
                ? `Launch sandboxed ${harnessBadgeLabel(pr.harness)} Team Lead Orchestrator in active Space using Auto account`
                : "Open this profile in a new Herdr sandbox tab using Auto strategy (--edit-profile)")
              .on_click((_e, cx) => {
                if (!manualOnly) return this.openProfileInTab(pr, "auto");
                this.profileAccPickerId = pr.id;
                this.profileHostPickerId = null;
                this.profileHostSearch?.set_value("");
                this.profileAccSearch?.set_value("");
                this.profileAccSearch?.focus?.();
                cx.notify();
              }))
            .child(manualOnly ? "Choose key" : "Open tab")
        )
        .child(openAsPopover);

      const hostAsPopover = isOrch
        ? null
        : Popover.new(`prof-host-pop-${pr.id}`)
            .open(isHostOpen)
            .on_open_change((open, cx) => {
              this.profileHostPickerId = open ? pr.id : null;
              this.profileHostSearch?.set_value("");
              if (open) {
                this.profileAccPickerId = null;
                this.profileAccSearch?.set_value("");
                this.profileProxyPickerId = null;
                this.profileHostSearch?.focus?.();
              }
              cx.notify();
            })
            .anchor("bottom_right")
            .trigger(
              h_flex()
                .id(`prof-host-arrow-${pr.id}`)
                .h(24)
                .px(6)
                .items_center()
                .justify_center()
                .flex_none()
                .rounded_r(5)
                .border_1()
                .border_color(t.border)
                .bg(t.solid)
                .text_color(t.solid_foreground)
                .text_size(9.5)
                .cursor_pointer()
                .hover((s) => s.opacity(0.88))
                .tooltip("Launch Host orchestrator using a specific account")
                .child("▾")
            )
            .content(isHostOpen
              ? v_flex()
                  .w(260)
                  .p(6)
                  .gap(4)
                  .rounded(7)
                  .bg(t.popover)
                  .border_1()
                  .border_color(t.border)
                  .shadow_lg()
                  .child(
                    h_flex()
                      .w_full()
                      .items_center()
                      .justify_between()
                      .px(4)
                      .py(2)
                      .child(
                        div()
                          .text_size(10)
                          .font_semibold()
                          .text_color(t.dim)
                          .child("Launch Host orchestrator as…")
                      )
                      .when(hostAccs.length > 0, (el) =>
                        el.child(
                          div()
                            .text_size(9.5)
                            .text_color(t.dim)
                            .child(hostTerms.length > 0 ? `${filteredHostAccs.length}/${hostAccs.length}` : String(hostAccs.length))
                        )
                      )
                  )
                  .when(Boolean(this.profileHostSearch) && (hostAccs.length > 0 || Boolean(hostQuery)), (el) =>
                    el.child(
                      h_flex()
                        .w_full()
                        .gap(4)
                        .items_center()
                        .child(
                          Input.new(this.profileHostSearch)
                            .id(`prof-host-search-${pr.id}`)
                            .flex_1()
                            .min_w(0)
                            .h(24)
                            .px(7)
                            .rounded(4)
                            .border_1()
                            .border_color(this.profileHostSearchFocused ? t.accent : t.input)
                            .bg(t.background)
                            .text_color(t.foreground)
                            .text_size(10.5)
                        )
                        .when(Boolean(hostQuery), (row) =>
                          row.child(
                            h_flex()
                              .id(`prof-host-search-clear-${pr.id}`)
                              .h(24)
                              .px(6)
                              .items_center()
                              .rounded(4)
                              .bg(t.raised)
                              .border_1()
                              .border_color(t.border)
                              .text_size(10)
                              .text_color(t.muted)
                              .cursor_pointer()
                              .hover((s) => s.bg(t.hover).text_color(t.foreground))
                              .on_click((_e, cx) => {
                                this.profileHostSearch?.set_value("");
                                this.profileHostSearch?.focus?.();
                                cx.notify();
                              })
                              .child("×")
                          )
                        )
                    )
                  )
                  .when(showHostAutoOpt, (el) => el.child(
                    h_flex()
                      .id(`prof-host-auto-${pr.id}`)
                      .px(8)
                      .py(5)
                      .rounded(5)
                      .bg(t.popover)
                      .text_size(11)
                      .font_medium()
                      .text_color(t.foreground)
                      .cursor_pointer()
                      .hover((s) => s.bg(t.hover))
                      .on_click((_e, cx) => {
                        this.profileHostPickerId = null;
                        this.profileHostSearch?.set_value("");
                        cx.notify();
                        this.openProfileAsOrchestratorInTab(pr, "auto");
                      })
                      .child("Auto (best quota)")
                  ))
                  .child(
                    div()
                      .w_full()
                      .on_scroll_wheel((_e, cx) => { cx?.stop_propagation?.(); })
                      .child(
                        v_flex()
                          .id(`prof-host-list-${pr.id}`)
                          .w_full()
                          .max_h(280)
                          .overflow_y_scroll()
                          .gap(2)
                          .when(hostAccs.length === 0, (el) =>
                            el.child(div().px(8).py(5).text_size(10.5).text_color(t.dim).child(hostUnavailableTip))
                          )
                          .when(hostAccs.length > 0 && filteredHostAccs.length === 0, (el) =>
                            el.child(div().px(8).py(5).text_size(10.5).text_color(t.dim).child("No matching accounts."))
                          )
                          .children(
                            filteredHostAccs.map((a) =>
                              h_flex()
                                .id(`prof-host-opt-${pr.id}-${a.id}`)
                                .w_full()
                            .px(8)
                            .py(5)
                            .rounded(5)
                            .bg(t.popover)
                            .text_size(11)
                            .text_color(t.foreground)
                            .cursor_pointer()
                            .hover((s) => s.bg(t.hover))
                            .on_click((_e, cx) => {
                              this.profileHostPickerId = null;
                              this.profileHostSearch?.set_value("");
                              cx.notify();
                              this.openProfileAsOrchestratorInTab(pr, a.id, a.label);
                            })
                            .child(div().min_w(0).flex_1().truncate().tooltip(a.label || a.id).child(a.label))
                            .when(a.manual_only, (el) => el.gap(5).child(
                              div().flex_none().text_size(10).text_color(t.accent).child("Separate")))
                        )
                      )
                    )
                  )
              : div());
      const hostSplitBtn = !isOrch
        ? h_flex()
            .items_center()
            .flex_none()
            .child(
              h_flex()
                .id(`prof-host-${pr.id}`)
                .h(24)
                .px(8)
                .items_center()
                .flex_none()
                .rounded_l(5)
                .border_1()
                .border_color(t.border)
                .bg(t.raised)
                .text_color(t.foreground)
                .text_size(10.5)
                .font_medium()
                .when(hostUnavailable, (el) => el.opacity(0.5).tooltip(hostUnavailableTip))
                .when(hostManualOnly, (el) => el.cursor_pointer().hover((s) => s.bg(t.hover))
                  .tooltip("Only Separate keys are enabled. Choose one from the list.")
                  .on_click((_e, cx) => {
                    this.profileHostPickerId = pr.id;
                    this.profileAccPickerId = null;
                    this.profileProxyPickerId = null;
                    this.profileHostSearch?.set_value("");
                    this.profileHostSearch?.focus?.();
                    cx.notify();
                  }))
                .when(canHostAuto, (el) => el.cursor_pointer().hover((s) => s.bg(t.hover))
                  .tooltip(`Launch ${harnessBadgeLabel(pr.harness)} · ${pr.name} as Host orchestrator using Auto account`)
                  .on_click(() => this.openProfileAsOrchestratorInTab(pr, "auto")))
                .child("⚡ Host")
            )
            .child(hostAsPopover)
        : null;

      return h_flex()
        .id(`profile-row-${pr.id}`)
        .w_full()
        .min_w(0)
        .flex_shrink_0()
        .overflow_hidden()
        .px(10)
        .py(8)
        .gap(8)
        .items_center()
        .rounded(7)
        .bg(t.surface)
        .border_1()
        .border_color(isEditing ? t.accent : isOrch ? t.accent : t.border)
        .when(!isOrch, (el) =>
          el.child(
            this.renderCheckbox(
              t,
              `chk-prof-${pr.id}`,
              Boolean(pr.enabled),
              "",
              "Enable this profile globally for Spaces using defaults",
              this.busy,
              (_e, cx) => this.toggleProfileEnabled(cx, pr)
            )
          )
        )
        .when(isOrch, (el) =>
          el.child(
            h_flex()
              .w(18)
              .h(18)
              .flex_none()
              .items_center()
              .justify_center()
              .rounded(4)
              .bg(t.selected)
              .border_1()
              .border_color(t.accent)
              .text_size(10)
              .text_color(t.accent)
              .tooltip("Built-in System Orchestrator — always isolated from worker pool & JEV (cannot be toggled or deleted)")
              .child("⚡")
          )
        )
        .child(
          v_flex()
            .flex_1()
            .min_w(0)
            .overflow_hidden()
            .gap(2)
            .child(
              h_flex()
                .gap(6)
                .items_center()
                .min_w(0)
                .child(div().text_size(12.5).font_semibold().text_color(t.foreground).truncate().child(pr.name))
                .child(
                  div()
                    .px(5)
                    .py(1)
                    .rounded(4)
                    .bg(t.background)
                    .border_1()
                    .border_color(t.border)
                    .text_size(9.5)
                    .text_color(t.dim)
                    .flex_none()
                    .child(harnessBadgeLabel(pr.harness))
                )
                .when(isOrch, (el) =>
                  el.child(
                    div()
                      .px(5)
                      .py(1)
                      .rounded(4)
                      .bg(t.selected)
                      .border_1()
                      .border_color(t.accent)
                      .text_size(9.5)
                      .font_semibold()
                      .text_color(t.accent)
                      .flex_none()
                      .tooltip("System profile: never visible to worker pool, JEV router, or Space worker allowlists")
                      .child("SYSTEM")
                  )
                )
                .when(!isOrch && Boolean(pr.allow_browser), (el) =>
                  el.child(
                    div()
                      .id(`prof-browser-badge-${pr.id}`)
                      .px(5)
                      .py(1)
                      .rounded(4)
                      .bg(t.background)
                      .border_1()
                      .border_color(t.border)
                      .text_size(9.5)
                      .text_color(t.muted)
                      .flex_none()
                      .cursor_pointer()
                      .hover((s) => s.border_color(t.accent).text_color(t.foreground))
                      .tooltip("Pool browser enabled for this profile (separate cookies)")
                      .on_click(() => this.openProfileEditDialog(pr, "general"))
                      .child("BROWSER")
                  )
                )
                .when((pr.mcp_count || 0) > 0, (el) =>
                  el.child(
                    div()
                      .id(`prof-mcp-badge-${pr.id}`)
                      .px(5)
                      .py(1)
                      .rounded(4)
                      .bg(t.background)
                      .border_1()
                      .border_color(t.border)
                      .text_size(9.5)
                      .text_color(t.muted)
                      .flex_none()
                      .cursor_pointer()
                      .hover((s) => s.border_color(t.accent).text_color(t.foreground))
                      .tooltip("View & edit installed MCP servers")
                      .on_click(() => this.openProfileEditDialog(pr, "mcp"))
                      .child(`${pr.mcp_count} MCP`)
                  )
                )
                .when((pr.skill_count || 0) > 0, (el) =>
                  el.child(
                    div()
                      .id(`prof-skill-badge-${pr.id}`)
                      .px(5)
                      .py(1)
                      .rounded(4)
                      .bg(t.background)
                      .border_1()
                      .border_color(t.border)
                      .text_size(9.5)
                      .text_color(t.muted)
                      .flex_none()
                      .cursor_pointer()
                      .hover((s) => s.border_color(t.accent).text_color(t.foreground))
                      .tooltip("View & manage installed skills")
                      .on_click(() => this.openProfileEditDialog(pr, "skills"))
                      .child(`${pr.skill_count} ${pr.skill_count === 1 ? "skill" : "skills"}`)
                  )
                )
            )
            .child(
              div()
                .text_size(10.5)
                .text_color(preview ? t.muted : t.dim)
                .truncate()
                .when(Boolean(pr.system_prompt), (el) => el.tooltip(pr.system_prompt))
                .child(preview || pr.path)
            )
        )
        .child(
          h_flex()
            .gap(4)
            .items_center()
            .flex_none()
            .child(profileProxyPopover)
            .when(!isOrch, (el) => el.child(hostSplitBtn))
            .child(openSplitBtn)
            .child(
              h_flex()
                .id(`prof-edit-${pr.id}`)
                .h(24)
                .px(7)
                .items_center()
                .flex_none()
                .rounded(5)
                .border_1()
                .border_color(isEditing ? t.accent : t.border)
                .bg(isEditing ? t.selected : t.raised)
                .text_color(isEditing ? t.foreground : t.muted)
                .text_size(10.5)
                .cursor_pointer()
                .hover((s) => s.bg(t.hover).text_color(t.foreground))
                .tooltip(`Edit profile, MCP servers & skills for ${pr.name}`)
                .on_click(() => this.openProfileEditDialog(pr, "general"))
                .child("Edit")
            )
            .child(
              h_flex()
                .id(`prof-dir-${pr.id}`)
                .h(24)
                .px(7)
                .items_center()
                .flex_none()
                .rounded(5)
                .border_1()
                .border_color(t.border)
                .bg(t.raised)
                .text_color(t.muted)
                .text_size(10.5)
                .cursor_pointer()
                .hover((s) => s.bg(t.hover).text_color(t.foreground))
                .tooltip(`Open folder: ${pr.path}`)
                .on_click((_e, cx) => this.openProfileFolder(cx, pr))
                .child("Dir")
            )
            .when(!isOrch, (el) =>
              el.child(
                h_flex()
                  .id(`prof-del-${pr.id}`)
                  .h(24)
                  .px(8)
                  .items_center()
                  .flex_none()
                  .rounded(5)
                  .border_1()
                  .border_color(isConfirming ? t.blocked : t.border)
                  .bg(isConfirming ? t.blocked : t.raised)
                  .text_color(isConfirming ? t.solid_foreground : t.dim)
                  .text_size(11)
                  .font_medium()
                  .cursor_pointer()
                  .hover((s) =>
                    isConfirming ? s.opacity(0.9) : s.border_color(t.blocked).text_color(t.blocked)
                  )
                  .on_click((_e, cx) => this.deleteProfile(cx, pr))
                  .child(isConfirming ? "Confirm?" : "×")
              )
            )
        );
    };

    const isEditForm = Boolean(this.editingProfile);
    const formHarness = this.editingProfile?.harness || this.addingProfileHarness;
    const profileForm = formHarness
      ? v_flex()
          .w_full()
          .flex_shrink_0()
          .overflow_hidden()
          .p(10)
          .gap(7)
          .rounded(7)
          .bg(t.surface)
          .border_1()
          .border_color(t.accent)
          .child(
            div()
              .text_size(11.5)
              .font_semibold()
              .text_color(t.foreground)
              .child(
                isEditForm
                  ? `Edit ${harnessBadgeLabel(formHarness)} Profile · ${this.editingProfile.name}`
                  : `New ${harnessBadgeLabel(formHarness)} Profile`
              )
          )
          .child(
            h_flex()
              .w_full()
              .gap(6)
              .items_center()
              .child(
                Input.new(this.profileNameInput)
                  .flex_1()
                  .min_w(0)
                  .h(28)
                  .px(9)
                  .rounded(6)
                  .border_1()
                  .border_color(this.profileNameFocused ? t.accent : t.input)
                  .bg(t.background)
                  .text_color(t.foreground)
                  .text_size(11.5)
              )
              .child(
                actionBtn(
                  "prof-form-ok",
                  isEditForm ? "Save" : "Create",
                  true,
                  this.busy,
                  (_e, cx) => this.submitProfileForm(cx)
                )
              )
              .child(actionBtn("prof-form-cancel", "Cancel", false, false, (_e, cx) => this.cancelProfileForm(cx)))
          )
          .child(
            v_flex()
              .w_full()
              .gap(4)
              .child(
                div()
                  .text_size(10.5)
                  .text_color(t.muted)
                  .child("System prompt (applied inside the harness)")
              )
              .child(
                Textarea.new(this.profilePromptInput)
                  .w_full()
                  .h(96)
                  .p(8)
                  .rounded(6)
                  .border_1()
                  .border_color(this.profilePromptFocused ? t.accent : t.input)
                  .bg(t.background)
                  .text_color(t.foreground)
                  .text_size(11.5)
              )
          )
      : null;

    return v_flex()
      .w_full()
      .flex_1()
      .min_h(0)
      .min_w(0)
      .overflow_hidden()
      .gap(10)
      .child(defaultsCard)
      .child(
        h_flex()
          .w_full()
          .flex_shrink_0()
          .gap(6)
          .items_center()
          .flex_wrap()
          .child(this.renderAddHarnessMenu(t, "profile", (cx, harness) => this.startAddProfile(cx, harness)))
          .child(
            actionBtn("sync-hc-tpl-btn", "Sync hc templates", false, this.busy, (_e, cx) =>
              this.syncHcTemplates(cx)
            )
          )
          .child(div().flex_1())
          .when(this.busy, (el) =>
            el.child(div().text_size(11).text_color(t.accent).child(this.busyLabel || "Working…"))
          )
      )
      .when(Boolean(profileForm), (el) => el.child(profileForm))
      .when(Boolean(this.profileError), (el) =>
        el.child(
          div()
            .flex_shrink_0()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.blocked)
            .text_size(11)
            .text_color(t.blocked)
            .child(this.profileError)
        )
      )
      .child(
        (() => {
          const allOrchs = Array.isArray(this.orchestrators) ? this.orchestrators : [];
          const presentHarnesses = [
            ...new Set([...allOrchs.map((x) => x.harness), ...this.profiles.map((x) => x.harness)]),
          ];
          if (presentHarnesses.length <= 1) return div().flex_shrink_0();
          const curFilter = this.profileHarnessFilter || "all";
          return h_flex()
            .w_full()
            .flex_shrink_0()
            .gap(5)
            .items_center()
            .flex_wrap()
            .child(
              segBtn("prof-flt-all", `All (${this.profiles.length})`, curFilter === "all", (_e, cx) => {
                this.profileHarnessFilter = "all";
                cx.notify();
              })
            )
            .children(
              presentHarnesses.map((hid) => {
                const cnt = this.profiles.filter((x) => x.harness === hid).length;
                return segBtn(`prof-flt-${hid}`, `${harnessBadgeLabel(hid)} (${cnt})`, curFilter === hid, (_e, cx) => {
                  this.profileHarnessFilter = hid;
                  cx.notify();
                });
              })
            );
        })()
      )
      .child(
        (() => {
          const curFilter = this.profileHarnessFilter || "all";
          const allOrchs = Array.isArray(this.orchestrators) ? this.orchestrators : [];
          const visibleOrchs =
            curFilter === "all" ? allOrchs : allOrchs.filter((x) => x.harness === curFilter);
          const visibleWorkers =
            curFilter === "all"
              ? this.profiles
              : this.profiles.filter((x) => x.harness === curFilter);
          return div()
            .id("settings-profiles-list")
            .w_full()
            .flex_1()
            .min_h(0)
            .overflow_y_scroll()
            .child(
              v_flex()
                .w_full()
                .gap(6)
                .pb(4)
                .when(visibleOrchs.length > 0, (el) =>
                  el
                    .child(
                      h_flex()
                        .w_full()
                        .items_center()
                        .justify_between()
                        .pt(2)
                        .child(
                          div()
                            .text_size(10.5)
                            .font_semibold()
                            .text_color(t.accent)
                            .child("System Orchestrators (Team Lead sandboxes — excluded from worker pool & JEV)")
                        )
                    )
                    .children(visibleOrchs.map(renderProfileRow))
                )
                .child(
                  h_flex()
                    .w_full()
                    .items_center()
                    .justify_between()
                    .pt(visibleOrchs.length > 0 ? 6 : 2)
                    .child(
                      div()
                        .text_size(10.5)
                        .font_semibold()
                        .text_color(t.dim)
                        .child(`Worker Profiles (${visibleWorkers.length})`)
                    )
                )
                .when(this.profiles.length === 0, (el) =>
                  el.child(
                    v_flex()
                      .w_full()
                      .items_center()
                      .justify_center()
                      .gap(4)
                      .py(20)
                      .child(div().text_size(12.5).text_color(t.muted).child("No worker profiles yet"))
                      .child(
                        div()
                          .text_size(11)
                          .text_color(t.dim)
                          .child("Create a worker profile above, then click Open tab to configure its skills & MCP.")
                      )
                  )
                )
                .when(visibleWorkers.length > 0, (el) => el.children(visibleWorkers.map(renderProfileRow)))
            );
        })()
      );
  }

  renderProfileEditDialog(cx) {
    const t = theme();
    const pr = this.peProfile ?? { id: "", harness: "agy", name: "profile", path: "" };
    const isOrch = Boolean(pr.orchestrator);
    const insp = this.peInspection;
    const mcpServers = Array.isArray(insp?.mcp_servers) ? insp.mcp_servers : [];
    const skills = Array.isArray(insp?.skills) ? insp.skills : [];

    const btn = (id, label, primary, disabled, onClick) =>
      h_flex()
        .id(id)
        .h(26)
        .px(10)
        .items_center()
        .justify_center()
        .flex_none()
        .rounded(6)
        .bg(primary ? t.solid : t.raised)
        .border_1()
        .border_color(primary ? t.solid : t.border)
        .text_color(primary ? t.solid_foreground : t.foreground)
        .text_size(11)
        .font_medium()
        .when(disabled, (el) => el.opacity(0.45))
        .when(!disabled, (el) =>
          el
            .cursor_pointer()
            .hover((s) => (primary ? s.opacity(0.88) : s.bg(t.hover)))
            .on_click(onClick)
        )
        .child(label);

    const subTabBtn = (id, label, count) => {
      const active = this.peTab === id;
      return h_flex()
        .id(`pe-tab-${id}`)
        .h(26)
        .px(11)
        .gap(6)
        .items_center()
        .rounded(6)
        .border_1()
        .border_color(active ? t.accent : t.border)
        .bg(active ? t.selected : t.surface)
        .text_size(11.5)
        .font_medium()
        .text_color(active ? t.foreground : t.muted)
        .cursor_pointer()
        .hover((s) => s.bg(t.hover).text_color(t.foreground))
        .on_click((_e, cx) => {
          this.peTab = id;
          this.peConfirmDeleteMcp = null;
          this.peConfirmDeleteSkill = null;
          this.peError = "";
          cx.notify();
        })
        .child(label)
        .when(count != null, (el) =>
          el.child(
            div()
              .px(5)
              .py(1)
              .rounded(4)
              .bg(t.background)
              .text_size(9.5)
              .text_color(active ? t.foreground : t.dim)
              .child(String(count))
          )
        );
    };

    const renderGeneralTab = () => div()
      .id("pe-general-scroll")
      .w_full()
      .flex_1()
      .min_h(0)
      .overflow_y_scroll()
      .child(
        v_flex()
          .w_full()
          .gap(10)
          .pb(4)
          .when(!isOrch, (el) =>
            el.child(
              v_flex()
                .w_full()
                .flex_shrink_0()
                .gap(4)
                .child(div().text_size(11).font_medium().text_color(t.muted).child("Profile name"))
                .child(
                  Input.new(this.peNameInput)
                    .w_full()
                    .h(30)
                    .px(9)
                    .rounded(6)
                    .border_1()
                    .border_color(this.peNameFocused ? t.accent : t.input)
                    .bg(t.background)
                    .text_color(t.foreground)
                    .text_size(12)
                )
            )
          )
          .when(isOrch, (el) =>
            el.child(
              div()
                .w_full()
                .flex_shrink_0()
                .px(10)
                .py(7)
                .rounded(6)
                .bg(t.surface)
                .border_1()
                .border_color(t.accent)
                .text_size(11)
                .text_color(t.muted)
                .child(
                  "Built-in System Orchestrator — runs isolated from host harnesses with full Space, worktrees, hc, herdr-app & herdr-pool access. Never visible to worker pool or JEV."
                )
            )
          )
          .child(
            v_flex()
              .w_full()
              .flex_shrink_0()
              .gap(4)
              .child(
                div()
                  .text_size(11)
                  .font_medium()
                  .text_color(t.muted)
                  .child("System prompt (automatically injected inside the harness on launch)")
              )
              .child(
                Textarea.new(this.pePromptInput)
                  .w_full()
                  .h(180)
                  .p(9)
                  .rounded(6)
                  .border_1()
                  .border_color(this.pePromptFocused ? t.accent : t.input)
                  .bg(t.background)
                  .text_color(t.foreground)
                  .text_size(11.5)
              )
          )
          .child(
            v_flex()
              .w_full()
              .flex_shrink_0()
              .gap(4)
              .child(
                div()
                  .text_size(11)
                  .font_medium()
                  .text_color(t.muted)
                  .child("Extra Read-Only host paths (comma-separated, optional)")
              )
              .child(
                Input.new(this.peExtraROInput)
                  .w_full()
                  .h(28)
                  .px(9)
                  .rounded(6)
                  .border_1()
                  .border_color(this.peExtraROFocused ? t.accent : t.input)
                  .bg(t.background)
                  .text_color(t.foreground)
                  .text_size(11)
              )
          )
          .child(
            v_flex()
              .w_full()
              .flex_shrink_0()
              .gap(4)
              .child(
                div()
                  .text_size(11)
                  .font_medium()
                  .text_color(t.muted)
                  .child("Extra Read-Write cache paths (comma-separated, e.g. ~/.cache/rea, ~/.cargo/registry)")
              )
              .child(
                Input.new(this.peExtraRWInput)
                  .w_full()
                  .h(28)
                  .px(9)
                  .rounded(6)
                  .border_1()
                  .border_color(this.peExtraRWFocused ? t.accent : t.input)
                  .bg(t.background)
                  .text_color(t.foreground)
                  .text_size(11)
              )
          )
          .when(!isOrch, (el) =>
            el.child(
              v_flex()
                .w_full()
                .flex_shrink_0()
                .gap(2)
                .child(
                  this.renderCheckbox(
                    t,
                    "pe-allow-browser",
                    Boolean(this.peAllowBrowser),
                    "Allow Pool browser",
                    "Toggle Pool browser for agents on this profile",
                    this.peBusy,
                    (_e, cx) => this.toggleProfileEditBrowser(cx)
                  )
                )
                .child(
                  div()
                    .pl(26)
                    .text_size(10.5)
                    .text_color(t.dim)
                    .child("Disabled by default. Toggle live for agents on this profile (separate persistent cookies per profile).")
                )
            )
          )
          .child(
            h_flex()
              .w_full()
              .flex_shrink_0()
              .pt(4)
              .gap(8)
              .items_center()
              .child(
                btn("pe-save-general", "Save General", true, this.peBusy, (_e, cx) =>
                  this.saveProfileEditGeneral(cx)
                )
              )
              .when(isOrch, (el) =>
                el.child(
                  btn("pe-reset-prompt", "Reset default Team Lead prompt", false, this.peBusy, (_e, cx) =>
                    this.resetOrchestratorPrompt(cx)
                  )
                )
              )
              .child(
                div()
                  .text_size(10.5)
                  .text_color(t.dim)
                  .truncate()
                  .child(pr.path ? `Path: ${pr.path}` : "")
              )
          )
      );

    const renderMcpEditorCard = () =>
        v_flex()
          .w_full()
          .flex_shrink_0()
          .p(10)
          .gap(7)
          .rounded(7)
          .bg(t.surface)
          .border_1()
          .border_color(t.accent)
          .child(
            h_flex()
              .w_full()
              .items_center()
              .justify_between()
              .child(
                div()
                  .text_size(11.5)
                  .font_semibold()
                  .text_color(t.foreground)
                  .child(
                    this.peEditingMcpName === "__new__"
                      ? `Add MCP Server (${harnessBadgeLabel(pr.harness)})`
                      : `Edit MCP Server · ${this.peEditingMcpName}`
                  )
              )
              .child(
                h_flex()
                  .gap(5)
                  .items_center()
                  .child(btn("pe-mcp-fmt", "Format JSON", false, this.peBusy, (_e, cx) => this.formatMcpJson(cx)))
                  .child(btn("pe-mcp-save", "Save MCP", true, this.peBusy, (_e, cx) => this.saveMcpServer(cx)))
                  .child(btn("pe-mcp-cancel", "Cancel", false, false, (_e, cx) => this.cancelMcpEdit(cx)))
              )
          )
          .when(this.peEditingMcpName === "__new__", (el) =>
            el.child(
              Input.new(this.peMcpNameInput)
                .w_full()
                .h(28)
                .px(9)
                .rounded(6)
                .border_1()
                .border_color(this.peMcpNameFocused ? t.accent : t.input)
                .bg(t.background)
                .text_color(t.foreground)
                .text_size(11.5)
            )
          )
          .child(
            div()
              .text_size(10)
              .text_color(t.dim)
              .child(
                pr.harness === "codex"
                  ? "JSON object for this server (automatically synced to [mcp_servers.<name>] in config.toml)"
                  : pr.harness === "opencode"
                  ? "JSON object written under mcp.servers.<name> in opencode.json"
                  : "JSON object written under mcpServers.<name>"
              )
          )
          .child(
            Textarea.new(this.peMcpJsonInput)
              .w_full()
              .h(185)
              .p(8)
              .rounded(6)
              .border_1()
              .border_color(this.peMcpJsonFocused ? t.accent : t.input)
              .bg(t.background)
              .text_color(t.foreground)
              .text_size(11)
          );

    const renderMcpTab = () => v_flex()
      .w_full()
      .flex_1()
      .min_h(0)
      .gap(8)
      .child(
        h_flex()
          .w_full()
          .gap(8)
          .items_center()
          .justify_between()
          .child(
            div()
              .flex_1()
              .min_w(0)
              .text_size(10.5)
              .text_color(t.dim)
              .truncate()
              .tooltip(insp?.mcp_file || "")
              .child(insp?.mcp_file ? `Config: ${insp.mcp_file}` : "")
          )
          .child(
            btn("pe-add-mcp-btn", "+ Add MCP server", true, this.peBusy, (_e, cx) => this.startAddMcpServer(cx))
          )
      )
      .when(Boolean(this.peEditingMcpName), (el) => el.child(renderMcpEditorCard()))
      .child(
        div()
          .id("pe-mcp-list")
          .w_full()
          .flex_1()
          .min_h(0)
          .overflow_y_scroll()
          .child(
            v_flex()
              .w_full()
              .gap(6)
              .pb(4)
              .when(mcpServers.length === 0, (el) =>
                el.child(
                  v_flex()
                    .w_full()
                    .py(28)
                    .items_center()
                    .justify_center()
                    .gap(4)
                    .child(div().text_size(12).text_color(t.muted).child("No MCP servers installed in this profile"))
                    .child(div().text_size(10.5).text_color(t.dim).child("Click + Add MCP server above to configure one."))
                )
              )
              .children(
                mcpServers.map((srv) => {
                  const isEditingThis = this.peEditingMcpName === srv.name;
                  const isConfirming = this.peConfirmDeleteMcp === srv.name;
                  return h_flex()
                    .id(`pe-mcp-row-${srv.name}`)
                    .w_full()
                    .min_w(0)
                    .flex_shrink_0()
                    .px(10)
                    .py(8)
                    .gap(8)
                    .items_center()
                    .rounded(7)
                    .bg(t.surface)
                    .border_1()
                    .border_color(isEditingThis ? t.accent : t.border)
                    .child(
                      v_flex()
                        .flex_1()
                        .min_w(0)
                        .gap(2)
                        .child(
                          h_flex()
                            .gap(6)
                            .items_center()
                            .child(div().text_size(12).font_semibold().text_color(t.foreground).truncate().child(srv.name))
                            .child(
                              div()
                                .px(5)
                                .py(1)
                                .rounded(4)
                                .bg(t.background)
                                .border_1()
                                .border_color(t.border)
                                .text_size(9.5)
                                .text_color(t.dim)
                                .flex_none()
                                .child(srv.transport || "mcp")
                            )
                        )
                        .child(
                          div()
                            .text_size(10.5)
                            .text_color(t.muted)
                            .truncate()
                            .tooltip(srv.raw_json || srv.summary || "")
                            .child(srv.summary || "(configured)")
                        )
                    )
                    .child(
                      h_flex()
                        .gap(5)
                        .items_center()
                        .flex_none()
                        .child(
                          h_flex()
                            .id(`pe-mcp-edit-${srv.name}`)
                            .h(24)
                            .px(8)
                            .items_center()
                            .rounded(5)
                            .border_1()
                            .border_color(isEditingThis ? t.accent : t.border)
                            .bg(isEditingThis ? t.selected : t.raised)
                            .text_color(isEditingThis ? t.foreground : t.muted)
                            .text_size(10.5)
                            .cursor_pointer()
                            .hover((s) => s.bg(t.hover).text_color(t.foreground))
                            .on_click((_e, cx) =>
                              isEditingThis ? this.cancelMcpEdit(cx) : this.startEditMcpServer(cx, srv)
                            )
                            .child(isEditingThis ? "Close" : "Edit JSON")
                        )
                        .child(
                          h_flex()
                            .id(`pe-mcp-del-${srv.name}`)
                            .h(24)
                            .px(8)
                            .items_center()
                            .rounded(5)
                            .border_1()
                            .border_color(isConfirming ? t.blocked : t.border)
                            .bg(isConfirming ? t.blocked : t.raised)
                            .text_color(isConfirming ? t.solid_foreground : t.dim)
                            .text_size(10.5)
                            .font_medium()
                            .cursor_pointer()
                            .hover((s) =>
                              isConfirming ? s.opacity(0.9) : s.border_color(t.blocked).text_color(t.blocked)
                            )
                            .tooltip(isConfirming ? `Click again to delete MCP server "${srv.name}"` : `Delete MCP server "${srv.name}"`)
                            .on_click((_e, cx) => this.deleteMcpServer(cx, srv.name))
                            .child(isConfirming ? "Confirm delete?" : "×")
                        )
                    );
                })
              )
          )
      );

    const renderSkillsTab = () => v_flex()
      .w_full()
      .flex_1()
      .min_h(0)
      .gap(8)
      .child(
        div()
          .w_full()
          .flex_shrink_0()
          .text_size(10.5)
          .text_color(t.dim)
          .truncate()
          .tooltip(insp?.skills_dir || "")
          .child(insp?.skills_dir ? `Skills dir: ${insp.skills_dir}` : "")
      )
      .child(
        div()
          .id("pe-skills-list")
          .w_full()
          .flex_1()
          .min_h(0)
          .overflow_y_scroll()
          .child(
            v_flex()
              .w_full()
              .gap(6)
              .pb(4)
              .when(skills.length === 0, (el) =>
                el.child(
                  v_flex()
                    .w_full()
                    .py(28)
                    .items_center()
                    .justify_center()
                    .gap(4)
                    .child(div().text_size(12).text_color(t.muted).child("No skills installed in this profile"))
                    .child(div().text_size(10.5).text_color(t.dim).child("Add skills via folder or `herdr-pool profile skill link`."))
                )
              )
              .children(
                skills.map((sk) => {
                  const isConfirming = this.peConfirmDeleteSkill === sk.name;
                  return h_flex()
                    .id(`pe-skill-row-${sk.name}`)
                    .w_full()
                    .min_w(0)
                    .flex_shrink_0()
                    .px(10)
                    .py(8)
                    .gap(8)
                    .items_center()
                    .rounded(7)
                    .bg(t.surface)
                    .border_1()
                    .border_color(t.border)
                    .child(
                      v_flex()
                        .flex_1()
                        .min_w(0)
                        .gap(2)
                        .child(
                          h_flex()
                            .gap(6)
                            .items_center()
                            .child(div().text_size(12).font_semibold().text_color(t.foreground).truncate().child(sk.name))
                            .child(
                              div()
                                .px(5)
                                .py(1)
                                .rounded(4)
                                .bg(t.background)
                                .border_1()
                                .border_color(t.border)
                                .text_size(9.5)
                                .text_color(t.dim)
                                .flex_none()
                                .tooltip(sk.is_symlink ? `Shared symlink -> ${sk.target}` : `Local skill at ${sk.path}`)
                                .child(sk.is_symlink ? "shared link" : "local")
                            )
                        )
                        .child(
                          div()
                            .text_size(10.5)
                            .text_color(sk.description ? t.muted : t.dim)
                            .truncate()
                            .tooltip(sk.description || sk.path)
                            .child(sk.description || sk.path)
                        )
                    )
                    .when(isOrch && sk.name === "herdr-pool-orchestrator", (el) =>
                      el.child(
                        div()
                          .px(7)
                          .py(2)
                          .rounded(5)
                          .bg(t.selected)
                          .border_1()
                          .border_color(t.accent)
                          .text_size(9.5)
                          .font_semibold()
                          .text_color(t.accent)
                          .flex_none()
                          .tooltip("Built-in orchestrator skill (managed automatically)")
                          .child("built-in")
                      )
                    )
                    .when(!(isOrch && sk.name === "herdr-pool-orchestrator"), (el) =>
                      el.child(
                        h_flex()
                          .id(`pe-skill-del-${sk.name}`)
                          .h(24)
                          .px(8)
                          .items_center()
                          .flex_none()
                          .rounded(5)
                          .border_1()
                          .border_color(isConfirming ? t.blocked : t.border)
                          .bg(isConfirming ? t.blocked : t.raised)
                          .text_color(isConfirming ? t.solid_foreground : t.dim)
                          .text_size(10.5)
                          .font_medium()
                          .cursor_pointer()
                          .hover((s) =>
                            isConfirming ? s.opacity(0.9) : s.border_color(t.blocked).text_color(t.blocked)
                          )
                          .tooltip(
                            isConfirming
                              ? sk.is_symlink
                                ? `Click again to unlink "${sk.name}" from this profile (shared source stays intact)`
                                : `Click again to permanently delete skill "${sk.name}" from this profile`
                              : `Remove skill "${sk.name}"`
                          )
                          .on_click((_e, cx) => this.deleteProfileSkill(cx, sk.name))
                          .child(isConfirming ? "Confirm delete?" : "×")
                      )
                    );
                })
              )
          )
      );

    return v_flex()
      .id("profile-edit-dialog")
      .track_focus(this.handle)
      .on_key_down((e, cx) => {
        if (e.key === "escape") {
          if (this.peConfirmDeleteMcp || this.peConfirmDeleteSkill) {
            this.peConfirmDeleteMcp = null;
            this.peConfirmDeleteSkill = null;
            cx.notify();
          } else if (this.peEditingMcpName) {
            this.cancelMcpEdit(cx);
          } else if (this.overlayId) {
            closeOverlay(this.overlayId);
          }
          cx.stop_propagation();
        }
      })
      .size_full()
      .overflow_hidden()
      .p(16)
      .gap(10)
      .bg(t.popover)
      .text_color(t.foreground)
      .child(
        v_flex()
          .w_full()
          .gap(8)
          .child(
            h_flex()
              .w_full()
              .items_center()
              .justify_between()
              .child(
                h_flex()
                  .gap(8)
                  .items_center()
                  .child(
                    div()
                      .text_size(14.5)
                      .font_semibold()
                      .child(isOrch ? `System Orchestrator · ${harnessBadgeLabel(pr.harness)}` : `Profile · ${pr.name}`)
                  )
                  .child(
                    div()
                      .px(6)
                      .py(1)
                      .rounded(4)
                      .bg(t.surface)
                      .border_1()
                      .border_color(t.border)
                      .text_size(10)
                      .text_color(t.dim)
                      .child(harnessBadgeLabel(pr.harness))
                  )
                  .when(isOrch, (el) =>
                    el.child(
                      div()
                        .px(6)
                        .py(1)
                        .rounded(4)
                        .bg(t.selected)
                        .border_1()
                        .border_color(t.accent)
                        .text_size(9.5)
                        .font_semibold()
                        .text_color(t.accent)
                        .child("SYSTEM")
                    )
                  )
              )
              .child(
                h_flex()
                  .gap(8)
                  .items_center()
                  .child(btn("pe-open-dir", "Open folder", false, !pr.path, (_e, cx) => this.openProfileFolder(cx, pr)))
                  .child(div().text_size(11).text_color(t.dim).child("Esc"))
              )
          )
          .child(
            h_flex()
              .w_full()
              .gap(6)
              .items_center()
              .child(subTabBtn("general", "General", null))
              .child(subTabBtn("mcp", "MCP Servers", mcpServers.length))
              .child(subTabBtn("skills", "Skills", skills.length))
              .child(div().flex_1())
              .when(this.peBusy, (el) =>
                el.child(div().text_size(11).text_color(t.accent).child(this.peBusyLabel || "Working…"))
              )
          )
      )
      .when(Boolean(this.peError), (el) =>
        el.child(
          div()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.blocked)
            .text_size(11)
            .text_color(t.blocked)
            .child(this.peError)
        )
      )
      .when(Boolean(this.peNotice) && !this.peError, (el) =>
        el.child(
          div()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.done)
            .text_size(11)
            .text_color(t.done)
            .child(this.peNotice)
        )
      )
      .when(this.peLoading, (el) =>
        el.child(
          v_flex()
            .flex_1()
            .items_center()
            .justify_center()
            .child(div().text_size(12).text_color(t.dim).child("Loading profile configuration…"))
        )
      )
      .when(!this.peLoading && this.peTab === "general", (el) => el.child(renderGeneralTab()))
      .when(!this.peLoading && this.peTab === "mcp", (el) => el.child(renderMcpTab()))
      .when(!this.peLoading && this.peTab === "skills", (el) => el.child(renderSkillsTab()))
      .child(
        h_flex()
          .pt(8)
          .border_t(1)
          .border_color(t.border)
          .items_center()
          .justify_between()
          .child(
            div()
              .text_size(10.5)
              .text_color(t.dim)
              .child(
                this.peTab === "skills"
                  ? "Removing a shared-link skill unlinks it from this profile only"
                  : this.peTab === "mcp"
                  ? "All deletions require 2-click confirmation · Changes apply on next launch"
                  : "Changes apply on next sandbox launch"
              )
          )
          .child(
            btn("pe-done-btn", "Done", false, false, () => {
              if (this.overlayId) closeOverlay(this.overlayId);
            })
          )
      );
  }

  renderProxyAddressBadge(t, entry, editing = false, open = false) {
    const proxy = (this.proxies ?? []).find((p) => p.id === entry.proxy_id);
    const indicator = proxy ? proxyIndicator(proxy, this.checkingProxyIds.has(proxy.id)) : null;
    const label = proxy ? proxyAddressLabel(proxy) : entry.proxy_host || entry.proxy_id || "Direct";
    const tooltip = proxy ? `Proxy: ${proxy.host}:${proxy.port} · ${indicator.tooltip}` : label;
    return h_flex()
      .h(24)
      .px(7)
      .gap(5)
      .items_center()
      .flex_none()
      .rounded(5)
      .border_1()
      .border_color(open ? t.accent : proxy ? t.input : t.border)
      .bg(open ? t.selected : t.raised)
      .text_size(10.5)
      .font_medium()
      .text_color(entry.proxy_id || entry.proxy_host ? t.foreground : t.muted)
      .tooltip(tooltip)
      .when(Boolean(indicator), (el) => el.child(div().size(7).rounded_full().bg(indicator.color).flex_none()))
      .child(label)
      .when(editing, (el) =>
        el.cursor_pointer().hover((s) => s.bg(t.hover))
          .child(div().text_size(9.5).text_color(t.dim).child("▾"))
      );
  }

  renderPoolModeControl(t, provider, k) {
    const mode = apiKeyPoolMode(k);
    const disabled = Boolean(this.apiKeyBusy || this.busy || this.hsPriority?.saving);
    return h_flex()
      .id(`api-key-herdr-${provider}-${k.id}`)
      .gap(6)
      .items_center()
      .flex_none()
      .when(disabled, (el) => el.opacity(0.55))
      .child(div().text_size(11).font_medium().text_color(mode === "off" ? t.muted : t.foreground).child("Mode"))
      .child(this.renderAPIKeyModeSegment(t, `api-key-pool-seg-${provider}-${k.id}`, mode,
        (_e, cx, nextMode) => this.setAPIKeyPoolMode(cx, provider, k, nextMode), {
          disabled,
          buttonPrefix: `api-key-pool-${provider}-${k.id}`,
          poolPaused: this.apiKeyConfigs[provider]?.pool_herdr_enabled === false,
        }));
  }

  renderSeparateHerdrControl(t, provider, k) {
    const enabled = typeof k.separate_herdr_enabled === "boolean"
      ? k.separate_herdr_enabled
      : k.allow_herdr === true;
    return this.renderCheckbox(t, `api-key-separate-herdr-${provider}-${k.id}`, enabled, "Herdr",
      "Allow this Separate key in OpenCode Orchestrator. Separate keys remain unavailable to JEV and Auto.",
      this.apiKeyBusy || this.busy || this.hsPriority?.saving,
      (_e, cx) => this.setSeparateHerdrEnabled(cx, provider, k, !enabled, enabled));
  }

  renderAPIKeyModeSegment(t, id, mode, onSelect, {
    disabled = false, buttonPrefix = id, globalMode = null, poolPaused = false,
  } = {}) {
    return h_flex().id(id).h(24).p(1).gap(2).items_center().rounded(5)
      .border_1().border_color(t.border).bg(t.surface).when(disabled, (el) => el.opacity(0.55))
      .children(API_KEY_POOL_MODES.map((opt) => {
        const active = mode === opt.mode;
        const isBlocked = globalMode === "off" && opt.mode !== "off";
        const modeColor = opt.color(t);
        return h_flex().id(`${buttonPrefix}-${opt.mode}`).h(20).px(6).gap(3).items_center().flex_none()
          .rounded(4).border_1().border_color(active ? modeColor : t.surface)
          .bg(active ? opt.activeBg(t) : t.surface).text_size(10).font_medium()
          .text_color(active ? t.foreground : t.muted)
          .tooltip(!isBlocked ? (poolPaused && opt.mode === "pool"
            ? "Herdr is paused for Pool. New Pool keys stay paused."
            : opt.tooltip)
            : "Enable this key in global Accounts first.")
          .when(isBlocked && !active, (el) => el.opacity(0.5))
          .when(!disabled && !isBlocked && (!active || globalMode === null), (el) => el
            .when(!active, (button) => button.cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground)))
            .on_click((_e, cx) => onSelect(_e, cx, opt.mode)))
          .child(h_flex().w(9).items_center().justify_center().flex_none().text_size(9.5)
            .font_semibold().text_color(modeColor).child(active ? "✓" : ""))
          .child(opt.label);
      }));
  }

  renderAPIKeyModeFilter(t, id, label, count, active, color, onClick, tooltip, showDot = Boolean(color)) {
    return h_flex().id(id).h(22).px(8).gap(5).items_center().flex_none().rounded(5)
      .border_1().border_color(active ? (color || t.accent) : t.border)
      .bg(active ? t.selected : t.background).text_size(10).font_medium()
      .text_color(active ? t.foreground : t.muted).cursor_pointer()
      .hover((s) => s.bg(active ? t.selected : t.hover).text_color(t.foreground))
      .tooltip(tooltip).on_click(onClick)
      .when(showDot, (el) => el.child(div().size(6).rounded_full().bg(color || t.muted).flex_none()))
      .child(`${label} (${count})`);
  }

  renderAPIKeyDisclosureHeader(t, id, label, expanded, onToggle) {
    const action = `${expanded ? "Collapse" : "Expand"} ${label}`;
    // GPUI's focusable button role routes Enter and Space through on_click.
    return h_flex().id(id).flex_1().min_w(0).h(28).px(3).gap(6).items_center().rounded(4)
      .text_color(t.foreground).cursor_pointer().hover((s) => s.bg(t.hover))
      .role("button").tab_index(0).accessibility_label(`${action} API keys`).tooltip(`${action} API keys`)
      .on_click(onToggle)
      .child(div().text_size(13.5).text_color(t.muted).flex_none().child(expanded ? "⌄" : "›"))
      .child(div().min_w(0).flex_1().text_size(11.5).font_semibold().truncate().child(label));
  }

  renderAPIKeyRow(t, provider, scope, k, liveById) {
    const rowID = `${provider}-${scope}-${k.id}`;
    const live = liveById?.get(k.id);
    const isConfirming = this.apiKeyConfirmDeleteId === rowID;
    const isPxOpen = this.apiKeyProxyPickerId === rowID;
    const workerKey = this.isAPIKeyWorkerProvider(provider) && scope === "shared";
    const prepared = workerKey ? this.settingsAccountModels?.get(k.id) : null;
    const modelInfo = prepared?.account.provider === provider ? prepared : EMPTY_MODEL_SELECTION;
    const acc = workerKey
      ? modelInfo.account ?? { id: k.id, label: k.label, harness: "opencode", provider, allow_herdr: k.allow_herdr,
          share_models: this.apiKeyConfigs[provider]?.share_models }
      : null;
    const modelsOpen = acc && this.expandedAccountModelsId === acc.id;
    const copying = this.copyingAPIKeyId === rowID;
    const copied = this.copiedAPIKeyId === rowID;
    const canNote = this.isAPIKeyWorkerProvider(provider) || provider === "typesafe";
    const editingNote = this.editingAPIKeyNote?.id === k.id &&
      this.editingAPIKeyNote.provider === provider && this.editingAPIKeyNote.scope === scope;
    const googleKey = provider === GOOGLE_STUDIO && scope === "shared";
    const keyConfig = this.apiKeyConfigs[provider] ?? {};
    const strictManaged = this.globalRouterStrictJev === true;
    const poolModeKey = !strictManaged && scope === "shared" && (keyConfig.supports_pool_modes === true ||
      typeof keyConfig.pool_herdr_enabled === "boolean");
    const editingQuotaProject = googleKey && this.editingQuotaProjectId === k.id;
    const quotaLines = googleKey ? googleQuotaLines(this.accounts.find((account) => account.id === k.id &&
      (account.provider === provider || account.provider == null))) : [];
    const cooldownLines = !googleKey && workerKey
      ? modelCooldownLines(this.accounts.find((account) => account.id === k.id && account.provider === provider)) : [];

    const pxPopover = Popover.new(`api-key-px-pop-${rowID}`)
      .open(isPxOpen)
      .on_open_change((open, cx) => {
        this.apiKeyProxyPickerId = open ? rowID : null;
        cx.notify();
      })
      .anchor("bottom_right")
      .trigger(this.renderProxyAddressBadge(t, k, true, isPxOpen).id(`api-key-px-btn-${rowID}`))
      .content(isPxOpen ?
        v_flex()
          .w(250)
          .p(6)
          .gap(2)
          .rounded(7)
          .bg(t.popover)
          .border_1()
          .border_color(t.border)
          .child(
            h_flex()
              .id(`api-key-px-direct-${rowID}`)
              .px(8)
              .py(5)
              .rounded(5)
              .bg(!k.proxy_id ? t.selected : t.popover)
              .text_size(11)
              .text_color(t.foreground)
              .cursor_pointer()
              .hover((s) => s.bg(t.hover))
              .on_click((_e, cx) => this.editAPIKey(cx, provider, scope, k, "set", "--proxy=none"))
              .child("Direct (no proxy)")
          )
          .children(
            (this.proxies ?? []).map((px) => {
              const ind = proxyIndicator(px, this.checkingProxyIds.has(px.id));
              return h_flex()
                .id(`api-key-px-opt-${rowID}-${px.id}`)
                .px(8)
                .py(5)
                .gap(6)
                .items_center()
                .rounded(5)
                .bg(k.proxy_id === px.id ? t.selected : t.popover)
                .text_size(11)
                .text_color(t.foreground)
                .cursor_pointer()
                .hover((s) => s.bg(t.hover))
                .tooltip(ind.tooltip)
                .on_click((_e, cx) => this.editAPIKey(cx, provider, scope, k, "set", `--proxy=${px.id}`))
                .child(div().size(6).rounded_full().bg(ind.color).flex_none())
                .child(div().flex_1().truncate().child(proxyAddressLabel(px)));
            })
          )
        : div());

    const showPoolModes = poolModeKey;
    const usageToggle = showPoolModes ? null : this.renderCheckbox(
      t,
      `api-key-chk-${rowID}`,
      acc ? Boolean(acc.allow_herdr) : Boolean(k.enabled),
      acc ? "Herdr" : provider === "typesafe" ? "JEV" : "",
      googleKey && k.pending ? "Update Herdr Pool to change access before filling a pending key"
        : acc ? "Allow Herdr agents to use this key via OpenCode"
        : provider === "typesafe" ? "Allow JEV Router and Model Info to use this TypeSafe key"
        : "Enable or disable this API key",
      this.apiKeyBusy || this.busy || (googleKey && k.pending),
      (_e, cx) => acc ? this.toggleAccountFlag(cx, acc, "allow_herdr", !acc.allow_herdr)
        : this.editAPIKey(cx, provider, scope, k, "set", `--enabled=${!k.enabled}`)
    );
    const identity = h_flex()
      .id(`api-key-identity-${rowID}`)
      .w_full().min_w(0).gap(8).items_center()
      .when(!acc, (el) => el.child(usageToggle))
      .child(div().min_w(0).truncate().tooltip(k.label || k.id)
        .text_size(11.5).font_semibold().text_color(t.foreground).child(k.label || k.id))
      .child(
        div()
          .id(`api-key-copy-${rowID}`)
          .flex_none()
          .px(5)
          .py(1)
          .rounded(4)
          .bg(t.surface)
          .border_1()
          .border_color(t.border)
          .text_size(9.5)
          .text_color(copied ? t.accent : t.muted)
          .when(!k.pending, el => el.cursor_pointer()
            .hover((s) => s.bg(t.hover).text_color(t.foreground))
            .tooltip("Copy full API key")
            .on_click((_e, cx) => this.copyAPIKey(cx, provider, scope, k, rowID)))
          .child(k.pending ? "Needs local key" : copying ? "Copying…" : copied ? "Copied" : k.key_masked || "••••")
      )
      .when(canNote, (el) => el.child(
          h_flex().id(`api-key-note-${rowID}`).h(18).px(5).flex_none().items_center()
          .rounded(3).border_1().border_color(editingNote || k.note ? t.accent : t.border)
          .bg(editingNote ? t.selected : t.background).text_size(9)
          .text_color(editingNote || k.note ? t.accent : t.dim)
          .tooltip(k.note || "Personal note for this key. Does not affect routing.")
          .when(!this.apiKeyBusy, (btn) => btn.cursor_pointer()
            .hover((s) => s.bg(t.hover).text_color(t.foreground))
            .on_click((_e, cx) => editingNote
              ? this.cancelAPIKeyNote(cx)
              : this.startAPIKeyNote(cx, provider, scope, k)))
          .child(k.note ? "✎ Note" : "+ Note")
      ))
      .when(googleKey, (el) => el.child(
        h_flex().id(`api-key-project-${rowID}`).h(18).px(5).flex_none().items_center()
          .rounded(3).border_1().border_color(editingQuotaProject || k.quota_project ? t.accent : t.border)
          .bg(editingQuotaProject ? t.selected : t.background).text_size(9)
          .text_color(editingQuotaProject || k.quota_project ? t.accent : t.dim)
          .max_w(100).truncate().tooltip(k.quota_project
            ? `${k.quota_project} · Set the same ID for keys sharing one Google project`
            : "Set the same ID for keys sharing one Google project")
          .when(!this.apiKeyBusy && !editingQuotaProject, (btn) => btn.cursor_pointer()
            .hover((s) => s.bg(t.hover).text_color(t.foreground))
            .on_click((_e, cx) => this.editQuotaProject(cx, k)))
          .child(k.quota_project || "+ Project")
      ))
      .child(div().flex_1().min_w(0))
      .when(Boolean(live), (e2) =>
        e2.child(
          div()
            .min_w(0).truncate()
            .text_size(10)
            .text_color(t.muted)
            .child(`ok ${live.successes ?? 0} · err ${live.errors ?? 0} · 429 ${live.rate_limits ?? 0}`)
        )
      )
      .when(!acc, (el) => el.child(pxPopover))
      .child(
        h_flex()
          .id(`api-key-del-${rowID}`)
          .h(22)
          .px(7)
          .items_center()
          .flex_none()
          .rounded(5)
          .border_1()
          .border_color(isConfirming ? t.blocked : t.border)
          .bg(isConfirming ? t.blocked : t.raised)
          .text_color(isConfirming ? t.solid_foreground : t.dim)
          .text_size(10)
          .font_medium()
          .cursor_pointer()
          .hover((s) =>
            isConfirming ? s.opacity(0.9) : s.border_color(t.blocked).text_color(t.blocked)
          )
          .on_click((_e, cx) => this.editAPIKey(cx, provider, scope, k, "remove"))
          .child(isConfirming ? "Confirm?" : "×")
      );
    const row = v_flex()
      .id(`api-key-${rowID}`).w_full().min_w(0).flex_shrink_0().px(8).py(6).gap(4)
      .rounded(5).bg(t.background)
      .child(identity)
      .when(Boolean(acc), (el) => el.child(
        h_flex().id(`api-key-routing-${rowID}`).w_full().min_w(0).flex_wrap().gap(8).items_center()
          .child(showPoolModes ? this.renderPoolModeControl(t, provider, k) : usageToggle)
          .when(showPoolModes && typeof this.apiKeyConfigs[provider]?.pool_herdr_enabled === "boolean" &&
            apiKeyPoolMode(k) === "separate", (row) => row.child(this.renderSeparateHerdrControl(t, provider, k)))
          .child(this.renderModelsToggle(t, acc, modelInfo))
          .child(this.renderCheckbox(
            t, `api-key-hindsight-${rowID}`, Boolean(k.enabled), "Hindsight",
            googleKey
              ? "Allow Hindsight to use this shared key independently of Herdr pool mode. Hindsight requests count toward the same Google project quota."
              : "Allow Hindsight to use this shared key independently of Herdr",
            this.apiKeyBusy || this.busy,
            (_e, cx) => this.editAPIKey(cx, provider, scope, k, "set", `--enabled=${!k.enabled}`)
          ))
          .child(div().flex_1().min_w(0))
          .child(pxPopover)
      ));
    return v_flex().w_full().gap(4).child(row)
      .when(canNote && Boolean(k.note) && !editingNote, (el) => el.child(
        div().id(`api-key-note-text-${rowID}`).w_full().px(10).truncate()
          .text_size(10).text_color(t.muted).tooltip(k.note).child(`Note: ${k.note}`)
      ))
      .when(editingNote, (el) => el.child(this.renderAPIKeyNoteEditor(t, k, rowID)))
      .when(editingQuotaProject, (el) => el.child(
        h_flex().w_full().px(8).gap(4).items_center()
          .child(Input.new(this.quotaProjectInput).flex_1().min_w(0).h(23).px(7).rounded(4).border_1()
            .border_color(t.input).bg(t.background).text_color(t.foreground).text_size(10))
          .child(this.renderQuotaProjectButton(t, k, rowID, "Save", true, (_e, cx) => this.saveQuotaProject(cx, k)))
          .when(Boolean(k.quota_project), el => el.child(this.renderQuotaProjectButton(t, k, rowID, "Clear", false, (_e, cx) => this.saveQuotaProject(cx, k, true))))
          .child(this.renderQuotaProjectButton(t, k, rowID, "Cancel", false, (_e, cx) => { this.editingQuotaProjectId = null; cx.notify(); }))
      ))
      .when(quotaLines.length > 0, (el) => el.child(
        div().id(`api-key-cooldowns-${rowID}`).w_full().px(10).truncate().text_size(9.5).text_color(t.muted)
          .tooltip([...quotaLines, "Herdr Pool counts local requests and reported input tokens, including Hindsight. Usage by other clients on the same project may not be reflected, and quotas do not change pool membership."].join("\n"))
          .child(quotaLines[0] + (quotaLines.length > 1 ? ` · +${quotaLines.length - 1} more` : ""))
      ))
      .when(cooldownLines.length > 0, (el) => el.child(
        div().id(`api-key-cooldowns-${rowID}`).w_full().px(10).truncate().text_size(9.5).text_color(t.muted)
          .tooltip(cooldownLines.join("\n"))
          .child(cooldownLines[0] + (cooldownLines.length > 1 ? ` · +${cooldownLines.length - 1} more` : ""))
      ))
      .when(Boolean(modelsOpen), (el) => el.child(this.renderGlobalModelEditor(t, acc, modelInfo.models, modelInfo)));
  }

  renderQuotaProjectButton(t, key, rowID, label, primary, onClick) {
    return h_flex().id(`api-key-project-${label.toLowerCase()}-${rowID}`).h(20).px(6).items_center().rounded(4)
      .border_1().border_color(primary ? t.solid : t.border).bg(primary ? t.solid : t.background)
      .text_size(9.5).text_color(primary ? t.solid_foreground : t.muted)
      .when(this.apiKeyBusy, el => el.opacity(0.5))
      .when(!this.apiKeyBusy, el => el.cursor_pointer().on_click(onClick)).child(label);
  }

  renderAPIKeyNoteEditor(t, key, rowID) {
    const button = (op, label, primary, onClick) => h_flex()
      .id(`api-key-note-${op}-${rowID}`).h(20).px(7).items_center().rounded(4)
      .border_1().border_color(primary ? t.solid : t.border).bg(primary ? t.solid : t.background)
      .text_size(9.5).text_color(primary ? t.solid_foreground : t.muted)
      .when(this.apiKeyBusy, (el) => el.opacity(0.5))
      .when(!this.apiKeyBusy, (el) => el.cursor_pointer().hover((s) => s.opacity(0.88)).on_click(onClick))
      .child(label);
    return v_flex().w_full().px(8).py(4).gap(4)
      .child(Input.new(this.apiKeyNoteInput).w_full().h(24).px(7).rounded(4).border_1()
        .border_color(this.apiKeyNoteFocused ? t.accent : t.input)
        .bg(t.background).text_color(t.foreground).text_size(10.5))
      .child(h_flex().gap(4).items_center()
        .child(button("save", "Save", true, (_e, cx) => this.saveAPIKeyNote(cx)))
        .when(Boolean(key.note), (el) =>
          el.child(button("clear", "Clear", false, (_e, cx) => this.saveAPIKeyNote(cx, true))))
        .child(button("cancel", "Cancel", false, (_e, cx) => this.cancelAPIKeyNote(cx))));
  }

  renderPoolModeAddKey(t, id, provider) {
    const disabled = this.apiKeyBusy || this.busy || this.hsPriority.saving || !this.apiKeyConfigs[provider];
    const poolPaused = this.apiKeyConfigs[provider]?.pool_herdr_enabled === false;
    const open = this.apiKeyAddMenus[provider] && !disabled;
    const add = (mode) => (_e, cx) => this.addAPIKey(cx, provider, "shared", mode);
    const menu = Popover.new(`${id}-menu`)
      .open(open).on_open_change((show, cx) => {
        this.apiKeyAddMenus[provider] = show && !disabled;
        cx.notify();
      })
      .anchor("bottom_right")
      .trigger(h_flex().id(`${id}-choices`).h(28).px(8).items_center().rounded_r(6)
        .bg(t.solid).text_color(t.solid_foreground).text_size(10).border_l(1).border_color(t.surface)
        .tooltip("Choose another Herdr mode before saving the key")
        .when(!disabled, (el) => el.cursor_pointer().hover((s) => s.opacity(0.88))).child("▾"))
      .content(open ? v_flex().w(214).p(5).gap(2).rounded(7).border_1().border_color(t.border).bg(t.popover)
        .children(API_KEY_POOL_MODES.slice(1).map((opt) =>
          h_flex().id(`${id}-add-${opt.mode}`).w_full().h(28).items_center().px(7).gap(7).rounded(4)
            .text_size(11).text_color(t.foreground).cursor_pointer().hover((s) => s.bg(t.hover))
            .tooltip(opt.tooltip).on_click(add(opt.mode))
            .child(div().size(6).flex_none().rounded_full().bg(opt.color(t)))
            .child(opt.mode === "separate" ? "Add as Separate" : "Add with Herdr off")))
        .child(div().px(7).py(4).text_size(10).text_color(t.muted)
          .child(poolPaused ? "Herdr is paused for Pool · new Pool keys stay paused" : "Hindsight starts enabled.")) : div());
    return h_flex().items_center().flex_none().when(disabled, (el) => el.opacity(0.5))
      .child(h_flex().id(`${id}-add`).h(28).px(10).items_center().rounded_l(6).bg(t.solid)
        .text_color(t.solid_foreground).text_size(11.5).font_medium()
        .tooltip(poolPaused ? "Add to Pool while Herdr is paused for this provider." : "Add to Herdr Pool with Hindsight enabled")
        .when(!disabled, (el) => el.cursor_pointer().hover((s) => s.opacity(0.88)).on_click(add("pool")))
        .child("+ Add to Pool"))
      .child(menu);
  }

  renderPoolModeList(t, provider, keys, error, hasConfig) {
    const counts = { all: keys.length, pool: 0, separate: 0, off: 0 };
    for (const key of keys) counts[apiKeyPoolMode(key)]++;
    const poolHerdrSupported = typeof this.apiKeyConfigs[provider]?.pool_herdr_enabled === "boolean";
    const poolHerdrEnabled = poolHerdrSupported ? this.apiKeyConfigs[provider].pool_herdr_enabled : null;
    const poolPaused = poolHerdrEnabled === false;
    const filter = this.apiKeyPoolFilters[provider] ?? "all";
    const activeFilter = ["all", "pool", "separate", "off"].includes(filter)
      ? filter
      : "all";
    const visibleKeys = activeFilter === "all"
      ? keys
      : keys.filter((key) => apiKeyPoolMode(key) === activeFilter);
    const filterItems = [
      { key: "all", label: "All", count: counts.all, color: null, tooltip: "Show all keys regardless of Herdr pool mode." },
      ...API_KEY_POOL_MODES.map((opt) => ({
        key: opt.mode, label: opt.label, count: counts[opt.mode], color: opt.color(t), tooltip: opt.tooltip,
      })),
    ];
    const addMenuShowsPausedHint = poolPaused && Boolean(this.apiKeyAddMenus[provider]);
    const hintText = addMenuShowsPausedHint ? null
      : poolPaused ? "Herdr paused for Pool · new Pool keys stay paused"
      : poolHerdrSupported && counts.pool > 0 ? "New Pool keys follow this setting · Check custom Space lists"
        : !poolHerdrSupported && keys.length > 0 ? "Separate is manual only" : null;
    const hint = hintText ? div()
      .id(`${provider}-pool-hint`)
      .min_w(0)
      .text_size(10)
      .text_color(t.muted)
      .flex_none()
      .tooltip("Add new keys to custom Space lists separately. Separate keys require manual selection. Hindsight has its own switch.")
      .child(hintText) : null;
    const bar = keys.length > 0
      ? h_flex()
          .id(`${provider}-pool-filters`)
          .w_full()
          .py(1)
          .gap(6)
          .items_center()
          .flex_wrap()
          .children(
            filterItems.map((item) => {
              const active = activeFilter === item.key;
              return this.renderAPIKeyModeFilter(t, `${provider}-filter-${item.key}`, item.label, item.count,
                active, item.color, (_e, cx) => {
                  this.apiKeyPoolFilters[provider] = item.key;
                  cx.notify();
                }, item.tooltip, item.key !== "all");
            })
          )
          .child(div().flex_1().min_w(0))
          .when(Boolean(hint), (el) => el.child(hint))
      : null;

    let empty = null;
    if (keys.length === 0) {
      empty = h_flex()
        .id(`${provider}-empty`)
        .w_full()
        .px(8)
        .py(6)
        .gap(8)
        .items_center()
        .justify_between()
        .flex_wrap()
        .rounded(5)
        .bg(t.background)
        .child(div().text_size(10.5).text_color(t.muted).child(!hasConfig && !error ? `Loading ${provider} keys…` : `No ${provider} keys yet.`))
        .when(Boolean(hint), (el) => el.child(hint));
    } else if (visibleKeys.length === 0) {
      const activeMeta = filterItems.find((item) => item.key === activeFilter) ?? filterItems[0];
      empty = h_flex()
        .id(`${provider}-filter-empty`)
        .w_full()
        .px(8)
        .py(6)
        .gap(8)
        .items_center()
        .justify_between()
        .rounded(5)
        .bg(t.background)
        .child(div().text_size(10.5).text_color(t.muted).child(`No keys in ${activeMeta.label}.`))
        .child(
          h_flex()
            .id(`${provider}-filter-reset`)
            .h(22)
            .px(8)
            .items_center()
            .flex_none()
            .rounded(4)
            .border_1()
            .border_color(t.border)
            .bg(t.surface)
            .text_size(10)
            .text_color(t.muted)
            .cursor_pointer()
            .hover((s) => s.bg(t.hover).text_color(t.foreground))
            .on_click((_e, cx) => {
              this.apiKeyPoolFilters[provider] = "all";
              cx.notify();
            })
            .child(`Show all (${keys.length})`)
        );
    }

    return { bar, empty, visibleKeys, poolCount: counts.pool };
  }

  renderAPIKeyCard(t, actionBtn, provider, scope, status = null) {
    const shared = scope === "shared";
    const strictManaged = this.globalRouterStrictJev === true;
    const hasConfig = Object.hasOwn(this.apiKeyConfigs, provider) && this.apiKeyConfigs[provider] != null;
    const view = this.apiKeyConfigs[provider] ?? {};
    const keys = (shared ? view.keys : view.override_keys) ?? [];
    const supportsPoolHerdr = typeof view.pool_herdr_enabled === "boolean";
    const legacyGoogle = shared && provider === GOOGLE_STUDIO && hasConfig &&
      !view.supports_pool_modes && !supportsPoolHerdr;
    this.apiKeyCardExpanded ??= Object.create(null);
    const cardKey = `${provider}:${scope}`;
    const expanded = this.apiKeyCardExpanded[cardKey] === true;
    const poolList = !strictManaged && expanded && shared && ((provider === GOOGLE_STUDIO && !legacyGoogle) ||
      view.supports_pool_modes === true || supportsPoolHerdr)
      ? this.renderPoolModeList(t, provider, keys, this.apiKeyErrors[provider], hasConfig)
      : null;
    const visibleKeys = poolList ? poolList.visibleKeys : expanded ? keys : [];
    const override = Boolean(view.override_enabled);
    const error = this.apiKeyErrors[provider];
    const form = this.apiKeyForms[`${provider}-${scope}`];
    const registration = this.extraAPIKeyProviders.find((item) => item.id === provider);
    const isEditableProvider = shared && Boolean(registration) && provider !== GOOGLE_STUDIO && registration.editable !== false;
    const isEditingProvider = isEditableProvider && this.editingAPIProviderId === provider;
    const isConfirmingDeleteProvider = isEditableProvider && this.confirmDeleteAPIProviderId === provider;
    const endpoint = shared && provider !== GOOGLE_STUDIO ? registration?.base_url : "";
    const label = provider === "openrouter" ? "OpenRouter" : provider === "typesafe" ? "TypeSafe"
      : registration?.label || provider;
    const service = provider === "typesafe" ? "JEV" : "Hindsight";
    const id = `${provider}-${scope}-api-key`;
    const mode = status?.source === "env"
      ? "Environment fallback"
      : override ? `${service} override` : "Shared keys from Accounts";
    const selected = expanded && !shared
      ? status?.keys ?? (override ? [] : view.keys?.filter((key) => key.enabled)) ?? []
      : [];
    const message = shared
      ? (override ? `${service} override is on` : `Shared with ${service}`)
      : `${mode}${status?.inactive ? ` · ${status.inactive}` : ""}`;
    let poolCount = poolList?.poolCount ?? 0;
    if (shared && supportsPoolHerdr && !expanded) {
      for (const key of keys) if (apiKeyPoolMode(key) === "pool") poolCount++;
    }
    const showPoolHerdr = !strictManaged && shared && supportsPoolHerdr && poolCount > 0;
    const liveById = expanded && provider === "openrouter"
      ? new Map((this.hsPriority.runtime.data?.openrouter_accounts ?? []).map((entry) => [entry.id, entry]))
      : undefined;

    return v_flex()
      .w_full().flex_shrink_0().p(10).gap(7).rounded(7).bg(t.surface).border_1().border_color(isEditingProvider ? t.accent : t.border)
      .child(
        h_flex().w_full().items_center().gap(7)
          .child(this.renderAPIKeyDisclosureHeader(t, `api-key-card-toggle-${provider}-${scope}`,
            shared ? `${label} (${keys.length})` : provider === "openrouter" ? `OpenRouter · Hindsight override keys (${keys.length})` : `${label} · JEV override keys (${keys.length})`,
            expanded, (_e, cx) => {
              this.apiKeyCardExpanded[cardKey] = !expanded;
              cx.notify();
            }))
          .child(div().text_size(10).text_color(t.muted).child(message))
          .when(!strictManaged && shared && supportsPoolHerdr && view.pool_herdr_enabled === false, (el) => el.child(
            div().id(`${provider}-pool-paused-hint`).px(5).py(2).rounded(4).bg(t.raised).flex_none()
              .text_size(9).text_color(t.muted).tooltip("New Pool keys stay paused until Herdr for Pool is enabled.")
              .child("Herdr paused for Pool")))
          .when(!expanded && keys.length === 0, (el) => el.child(h_flex().id(`api-key-expand-add-${provider}-${scope}`).h(23).px(6)
            .items_center().flex_none().rounded(4).text_size(10).text_color(t.muted).cursor_pointer()
            .hover((s) => s.bg(t.hover).text_color(t.foreground)).tooltip("Expand to add an API key")
            .on_click((_e, cx) => {
              this.apiKeyCardExpanded[cardKey] = true;
              cx.notify();
            }).child("+ Add key")))
          .when(expanded && shared && this.canDiscoverAPIModels(provider) && (isWorkerKeyProvider(provider) || keys.length > 0), (el) => el.child(
            this.renderAccountModelRefresh(t, `${provider}-catalog-refresh`, { provider, label })
          ))
          .when(showPoolHerdr, (el) => el.child(this.renderCheckbox(t, `${provider}-pool-herdr`, view.pool_herdr_enabled,
            `Herdr for Pool (${poolCount})`, "Pause or enable Herdr access for keys configured in Pool. Separate and Hindsight settings are unchanged.",
            this.apiKeyBusy || this.busy || this.hsPriority?.saving || !hasConfig,
            (_e, cx) => this.setPoolHerdrEnabled(cx, provider, !view.pool_herdr_enabled))))
          .when(isEditableProvider, (el) => el
            .child(
              h_flex()
                .id(`api-provider-edit-${provider}`)
                .h(22)
                .px(7)
                .items_center()
                .flex_none()
                .rounded(5)
                .border_1()
                .border_color(isEditingProvider ? t.accent : t.border)
                .bg(isEditingProvider ? t.selected : t.raised)
                .text_color(isEditingProvider ? t.accent : t.muted)
                .text_size(10)
                .font_medium()
                .when(this.apiKeyBusy, (btn) => btn.opacity(0.5))
                .when(!this.apiKeyBusy, (btn) => btn
                  .cursor_pointer()
                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                  .tooltip("Rename provider or edit Base URL")
                  .on_click((_e, cx) => this.startEditAPIProvider(cx, provider)))
                .child(isEditingProvider ? "Editing" : "Edit")
            )
            .child(
              h_flex()
                .id(`api-provider-del-${provider}`)
                .h(22)
                .px(7)
                .items_center()
                .flex_none()
                .rounded(5)
                .border_1()
                .border_color(isConfirmingDeleteProvider ? t.blocked : t.border)
                .bg(isConfirmingDeleteProvider ? t.blocked : t.raised)
                .text_color(isConfirmingDeleteProvider ? t.solid_foreground : t.dim)
                .text_size(10)
                .font_medium()
                .when(this.apiKeyBusy, (btn) => btn.opacity(0.5))
                .when(!this.apiKeyBusy, (btn) => btn
                  .cursor_pointer()
                  .hover((s) =>
                    isConfirmingDeleteProvider ? s.opacity(0.9) : s.border_color(t.blocked).text_color(t.blocked)
                  )
                  .tooltip(keys.length > 0
                    ? `Delete provider and its ${keys.length} ${keys.length === 1 ? "key" : "keys"}`
                    : "Delete provider")
                  .on_click((_e, cx) => this.removeAPIProvider(cx, provider)))
                .child(isConfirmingDeleteProvider ? "Confirm?" : "×")
            )
          )
      )
      .when(isEditingProvider, (el) => el.child(
        v_flex()
          .id(`api-provider-edit-form-${provider}`)
          .w_full()
          .gap(6)
          .p(8)
          .rounded(6)
          .bg(t.background)
          .border_1()
          .border_color(t.accent)
          .child(
            h_flex()
              .w_full()
              .gap(6)
              .flex_wrap()
              .child(
                Input.new(this.editAPIProviderName)
                  .id(`api-provider-edit-name-${provider}`)
                  .flex_1()
                  .min_w(110)
                  .h(26)
                  .px(7)
                  .rounded(5)
                  .border_1()
                  .border_color(this.editAPIProviderNameFocused ? t.accent : t.input)
                  .bg(t.surface)
                  .text_color(t.foreground)
                  .text_size(10.5)
              )
              .child(
                Input.new(this.editAPIProviderBaseURL)
                  .id(`api-provider-edit-url-${provider}`)
                  .flex_1()
                  .min_w(180)
                  .h(26)
                  .px(7)
                  .rounded(5)
                  .border_1()
                  .border_color(this.editAPIProviderBaseURLFocused ? t.accent : t.input)
                  .bg(t.surface)
                  .text_color(t.foreground)
                  .text_size(10.5)
              )
          )
          .child(
            h_flex()
              .w_full()
              .items_center()
              .justify_between()
              .gap(8)
              .child(
                div()
                  .flex_1()
                  .min_w(0)
                  .text_size(10)
                  .text_color(t.dim)
                  .child("Edit provider name or OpenAI-compatible Base URL.")
              )
              .child(
                h_flex()
                  .gap(6)
                  .items_center()
                  .flex_none()
                  .child(
                    h_flex()
                      .id(`api-provider-edit-cancel-${provider}`)
                      .h(24)
                      .px(9)
                      .items_center()
                      .rounded(5)
                      .border_1()
                      .border_color(t.border)
                      .bg(t.surface)
                      .text_size(10.5)
                      .text_color(t.muted)
                      .cursor_pointer()
                      .hover((s) => s.bg(t.hover).text_color(t.foreground))
                      .on_click((_e, cx) => this.cancelEditAPIProvider(cx))
                      .child("Cancel")
                  )
                  .child(
                    h_flex()
                      .id(`api-provider-edit-save-${provider}`)
                      .h(24)
                      .px(10)
                      .items_center()
                      .rounded(5)
                      .bg(t.solid)
                      .text_size(10.5)
                      .font_medium()
                      .text_color(t.solid_foreground)
                      .when(this.apiKeyBusy, (btn) => btn.opacity(0.5))
                      .when(!this.apiKeyBusy, (btn) => btn
                        .cursor_pointer()
                        .hover((s) => s.opacity(0.88))
                        .on_click((_e, cx) => this.saveAPIProviderEdit(cx)))
                      .child("Save")
                  )
              )
          )
      ))
      .when(expanded && Boolean(endpoint) && !isEditingProvider, (el) => el.child(div().id(`api-key-base-url-${provider}`).min_w(0).truncate().tooltip(endpoint)
        .text_size(10).text_color(t.muted).child(endpoint)))
      .when(expanded && shared && typeof view.share_models === "boolean", (el) => el.child(
        this.renderCheckbox(t, `${provider}-share-models`, view.share_models, "Share model selection across keys",
          "Use one OpenCode model list for this provider. Spaces can override this. Hindsight is unaffected.",
          this.apiKeyBusy || this.busy, (_e, cx) => this.updateAPIKeys(cx, provider, () =>
            this.target.pool(["api-keys", provider, "share-models", `--enabled=${!view.share_models}`]),
          { reloadRouter: false }))
      ))
      .when(expanded && !shared && selected.length > 0 && !override, (el) =>
        el.child(h_flex().w_full().gap(5).flex_wrap().children(selected.map((key) =>
          div().px(5).py(2).rounded(4).bg(t.background).border_1().border_color(t.border)
            .text_size(10).text_color(t.muted).child(`${key.label || key.id} · ${key.key_masked}`)
        )))
      )
      .when(expanded && !shared && override && !keys.some((key) => key.enabled), (el) =>
        el.child(div().text_size(10.5).text_color(t.blocked)
          .child("No enabled override keys. Shared keys will not be used."))
      )
      .when(expanded && !shared && !override && status && selected.length === 0, (el) =>
        el.child(div().text_size(10.5).text_color(t.dim).child("No enabled shared keys. Add one in Accounts or set an override here."))
      )
      .when(expanded && !shared && (keys.length > 0 || override), (el) => el.child(
        this.renderCheckbox(t, `${id}-toggle`, override, `Use ${service} override`,
          "Replace the shared key set for this service only", this.apiKeyBusy,
          (_e, cx) => this.updateAPIKeys(cx, provider, () =>
            this.target.pool(["api-keys", provider, "override", `--enabled=${!override}`])))
      ))
      .when(expanded, (el) => el.child(
        h_flex().w_full().gap(6).items_center()
          .child(Input.new(form.input).flex_1().min_w(0).h(26).px(8).rounded(6).border_1()
            .border_color(form.focused ? t.accent : t.input).bg(t.background).text_color(t.foreground).text_size(11))
          .child(poolList ? this.renderPoolModeAddKey(t, id, provider)
            : actionBtn(`${id}-add`, !shared && !override ? "Add & use override" : "+ Add key", true, this.apiKeyBusy,
              (_e, cx) => this.addAPIKey(cx, provider, scope)))
      ))
      .when(Boolean(error), (el) => el.child(div().text_size(10.5).text_color(t.blocked).child(error)))
      .when(legacyGoogle && !strictManaged, (el) => el.child(div().text_size(10.5).text_color(t.muted)
        .child("Update Herdr Pool on this machine to use Pool, Separate and Off.")))
      .when(expanded && Boolean(poolList?.bar), (el) => el.child(poolList.bar))
      .when(expanded && Boolean(poolList?.empty), (el) => el.child(poolList.empty))
      .when(expanded, (el) => el.children(visibleKeys.map((key) => this.renderAPIKeyRow(t, provider, scope, key, liveById))));
  }

  renderSharedAPIKeys(t, actionBtn) {
    const openrouter = this.apiKeyConfigs.openrouter;
    const readiness = this.hsPriority.readiness;
    const runtime = this.hsPriority.runtime.data;
    const override = openrouter?.override_enabled || openrouter?.override_keys?.length > 0;
    return v_flex().w_full().flex_shrink_0().pt(10).gap(7).border_t(1).border_color(t.border)
      .child(div().text_size(12.5).font_semibold().text_color(t.foreground).child("API Keys"))
      .when(Boolean(this.apiKeyDiscoveryWarning), (el) => el.child(
        div().text_size(10.5).text_color(t.blocked).child(this.apiKeyDiscoveryWarning)))
      .child(v_flex().w_full().gap(6).p(8).rounded(6).bg(t.surface).border_1().border_color(t.border)
        .child(div().text_size(11).font_semibold().text_color(t.foreground).child("Add OpenAI-compatible provider"))
        .child(h_flex().w_full().gap(6).flex_wrap()
          .child(Input.new(this.customAPIProviderName).flex_1().min_w(110).h(26).px(7).rounded(5).border_1().border_color(t.input).bg(t.background).text_size(10.5))
          .child(Input.new(this.customAPIProviderBaseURL).flex_1().min_w(180).h(26).px(7).rounded(5).border_1().border_color(t.input).bg(t.background).text_size(10.5)))
        .child(div().text_size(10.5).text_color(t.muted).child("Add API keys on the provider card after creating it."))
        .child(actionBtn("custom-api-provider-add", "+ Add provider", true, this.apiKeyBusy,
          (_e, cx) => this.addCustomAPIProvider(cx)))
        .when(Boolean(this.apiKeyErrors["add-provider"]), (el) => el.child(div().text_size(10.5).text_color(t.blocked).child(this.apiKeyErrors["add-provider"]))))
      .child(this.renderAPIKeyCard(t, actionBtn, "openrouter", "shared"))
      .when(Boolean(override), (el) => el.child(this.renderAPIKeyCard(t, actionBtn, "openrouter", "override", {
        source: runtime?.openrouter_source ?? readiness?.openrouter_source,
        keys: runtime?.openrouter_accounts ?? readiness?.openrouter_keys,
      })))
      .child(this.renderAPIKeyCard(t, actionBtn, "typesafe", "shared"))
      .children(this.extraAPIKeyProviders.map(({ id }) => this.renderAPIKeyCard(t, actionBtn, id, "shared")));
  }

  renderHindsightTab(t, actionBtn) {
    const hsState = this.hsContainerStatus?.hindsight_container || "unknown";
    const rtState = this.hsContainerStatus?.router_container || "unknown";
    const rt = this.hsPriority.runtime.data;
    const rd = this.hsPriority.readiness;
    const canStart = rd?.can_start !== false;
    const busy = this.hsBusy || this.hsPriority.saving;
    const rtOnline = rt?.status === "ok";
    const hsOnline = this.hsHealthOk;
    const accounts = Array.isArray(rt?.accounts) ? rt.accounts : [];
    const attempts = Array.isArray(this.hsTestResult?.attempts) ? this.hsTestResult.attempts : [];

    const pill = (text, color) =>
      h_flex()
        .px(6)
        .py(1)
        .gap(4)
        .items_center()
        .flex_none()
        .rounded(4)
        .bg(t.background)
        .border_1()
        .border_color(t.border)
        .child(div().size(6).rounded_full().bg(color).flex_none())
        .child(div().text_size(10).text_color(t.foreground).child(text));

    const hsColor = hsOnline ? t.done : hsState === "running" ? t.working : t.dim;
    const hsLabel = hsOnline ? "Hindsight · healthy" : hsState === "running" ? "Hindsight · starting" : `Hindsight · ${hsState}`;
    const rtColor = rtOnline ? t.done : rtState === "running" ? t.working : t.dim;
    const rtLabel = rtOnline ? "Router · healthy" : `Router · ${rtState}`;

    const stackCard = v_flex()
      .w_full()
      .flex_shrink_0()
      .p(10)
      .gap(8)
      .rounded(7)
      .bg(t.surface)
      .border_1()
      .border_color(t.border)
      .child(
        h_flex()
          .w_full()
          .gap(6)
          .items_center()
          .justify_between()
          .flex_wrap()
          .child(
            h_flex()
              .gap(6)
              .items_center()
              .flex_wrap()
              .child(pill(hsLabel, hsColor))
              .child(pill(rtLabel, rtColor))
          )
          .child(
            div()
              .text_size(10)
              .text_color(t.dim)
              .child("MCP: http://127.0.0.1:8888/mcp/")
          )
      )
      .child(
        h_flex()
          .w_full()
          .gap(6)
          .items_center()
          .flex_wrap()
          .child(
            actionBtn("hs-start-btn", "Start", true, busy || !canStart, (_e, cx) =>
              this.runHindsightAction(cx, "start", "Starting Hindsight + opencode-router…")
            )
          )
          .child(
            actionBtn("hs-restart-btn", "Restart", false, busy || !canStart, (_e, cx) =>
              this.runHindsightAction(cx, "restart", "Restarting stack…")
            )
          )
          .child(
            actionBtn("hs-stop-btn", "Stop", false, busy, (_e, cx) =>
              this.runHindsightAction(cx, "stop", "Stopping stack…")
            )
          )
          .child(
            actionBtn("hs-webui-btn", "Web UI (:9999)", false, !hsOnline, (_e, cx) =>
              this.openHindsightWebUI(cx)
            )
          )
          .child(
            actionBtn("hs-test-btn", "Test pool", false, busy || !rtOnline, (_e, cx) =>
              this.testOpencodeRouter(cx)
            )
          )
          .child(
            actionBtn("hs-reset-cd-btn", "Reset cooldowns", false, busy || !rtOnline, (_e, cx) =>
              this.resetOpencodeCooldowns(cx)
            )
          )
          .child(
            actionBtn("hs-refresh-btn", "↻", false, busy, (_e, cx) =>
              this.refreshHindsightStatus(cx, true)
            )
          )
      )
      .when(Boolean(rd && !rd.can_start), (el) =>
        el.child(
          div()
            .px(8)
            .py(5)
            .rounded(5)
            .bg(t.background)
            .border_1()
            .border_color(t.blocked)
            .text_size(10.5)
            .text_color(t.blocked)
            .child(rd.block_reason || "Hindsight cannot start without an available LLM source.")
        )
      )
      .when(rtOnline, (el) =>
        el.child(
          h_flex()
            .w_full()
            .gap(12)
            .items_center()
            .flex_wrap()
            .text_size(10.5)
            .text_color(t.muted)
            .child(div().child(`Requests: ${rt.total_requests ?? 0}`))
            .child(div().child(`Fallbacks: ${rt.total_fallbacks ?? 0}`))
            .child(div().child(`Failures: ${rt.total_failures ?? 0}`))
            .when(Boolean(rt.last_model), (e2) =>
              e2.child(div().text_color(t.done).child(`Last OK: ${rt.last_account || "?"} · ${rt.last_model}`))
            )
        )
      );

    const renderAccountsCard = () => v_flex()
      .w_full()
      .flex_shrink_0()
      .p(10)
      .gap(6)
      .rounded(7)
      .bg(t.surface)
      .border_1()
      .border_color(t.border)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child(`OpenCode Accounts in Router (${accounts.length})`))
          .child(div().text_size(10).text_color(t.dim).child("Auto-synced from Herdr Pool vaults"))
      )
      .when(!rtOnline, (el) =>
        el.child(div().text_size(11).text_color(t.dim).child("Start the stack above to inspect live router accounts."))
      )
      .when(rtOnline && accounts.length === 0, (el) =>
        el.child(div().text_size(11).text_color(t.blocked).child("No authorized OpenCode accounts found. Add and sign in an OPENCODE account in the Accounts tab."))
      )
      .when(rtOnline && accounts.length > 0, (el) =>
        el.children(
          accounts.map((a) =>
            h_flex()
              .id(`hs-acc-${a.id}`)
              .w_full()
              .flex_shrink_0()
              .px(8)
              .py(6)
              .gap(8)
              .items_center()
              .rounded(5)
              .bg(t.background)
              .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child(a.label || a.id))
              .child(this.renderProxyAddressBadge(t, a))
              .child(div().flex_1())
              .child(
                div()
                  .text_size(10)
                  .text_color(t.muted)
                  .child(`ok ${a.successes ?? 0} · err ${a.errors ?? 0} · 429 ${a.rate_limits ?? 0}`)
              )
          )
        )
      );

    const traceCard =
      attempts.length > 0
        ? v_flex()
            .w_full()
            .flex_shrink_0()
            .p(10)
            .gap(4)
            .rounded(7)
            .bg(t.surface)
            .border_1()
            .border_color(t.border)
            .child(div().text_size(11).font_semibold().text_color(t.muted).child(`Last Pool Test Trace (${attempts.length} attempts)`))
            .children(
              attempts.map((a, idx) =>
                h_flex()
                  .id(`hs-tr-${idx}`)
                  .w_full()
                  .flex_shrink_0()
                  .gap(6)
                  .items_center()
                  .text_size(10)
                  .child(div().text_color(t.dim).child(a.account_id || "?"))
                  .child(div().text_color(t.foreground).child(`${a.endpoint}:${a.model}`))
                  .child(
                    div()
                      .flex_1()
                      .truncate()
                      .text_color(a.error ? t.blocked : t.done)
                      .child(a.error ? a.error : `HTTP ${a.status_code} (${a.latency_ms}ms)`)
                  )
              )
            )
        : null;

    return v_flex()
      .w_full()
      .flex_1()
      .min_h(0)
      .min_w(0)
      .overflow_hidden()
      .gap(8)
      .when(this.hsBusy, (el) =>
        el.child(div().flex_shrink_0().text_size(11).text_color(t.accent).child(this.hsBusyLabel || "Working…"))
      )
      .when(Boolean(this.hsError), (el) =>
        el.child(
          div()
            .flex_shrink_0()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.blocked)
            .text_size(11)
            .text_color(t.blocked)
            .child(this.hsError)
        )
      )
      .when(Boolean(this.hsNotice) && !this.hsError, (el) =>
        el.child(
          div()
            .flex_shrink_0()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.done)
            .text_size(11)
            .text_color(t.done)
            .child(this.hsNotice)
        )
      )
      .child(
        this.hsPanel.observeViewport(div()
          .id("settings-hindsight-scroll")
          .w_full()
          .flex_1()
          .min_h(0)
          .overflow_y_scroll())
          .child(
            v_flex()
              .w_full()
              .gap(8)
              .pb(4)
              .child(stackCard)
              .child(this.hsPanel.render(t))
              .when(rtOnline || this.hsShowStats, (el) => el.child(
                actionBtn("hs-stats-btn", this.hsShowStats ? "Hide router account stats" : "Show router account stats",
                  false, false, (_e, cx) => { this.hsShowStats = !this.hsShowStats; cx.notify(); })
              ))
              .when(this.hsShowStats, (el) => el.child(renderAccountsCard()))
              .when(Boolean(traceCard), (el) => el.child(traceCard))
          )
      );
  }

  renderJevCardsSource(t, source, actionBtn) {
    const credentials = this.settingsTab === "credentials";
    const local = !this.target.machine;
    const id = String(source?.id || "");
    const label = jevCardSourceLabel(id);
    const keyed = JEV_CARD_KEY_SOURCES.includes(id);
    const configured = source?.configured === true;
    const coverage = jevCardCoverage(source);
    const detail = [
      source?.last_success ? `last success ${formatAgo(source.last_success)}` : "",
      source?.next_check ? `next check ${formatUntil(source.next_check)}` : "",
      jevCardLimit(source),
    ].filter(Boolean).join(" · ");
    const chip = (text, color = t.muted) =>
      div().px(5).py(1).rounded(4).bg(t.background).text_size(9).text_color(color).child(text);
    const input = this.jevCardsKeyInputs?.[id];
    const focused = this.jevCardsKeyFocused?.[id] === true;
    return v_flex()
      .id(`jev-cards-source-${id}`)
      .w_full()
      .gap(credentials ? 6 : 4)
      .p(8)
      .rounded(6)
      .bg(t.background)
      .border_1()
      .border_color(source?.error ? t.blocked : t.border)
      .child(
        h_flex()
          .w_full()
          .gap(6)
          .items_center()
          .flex_wrap()
          .child(div().text_size(credentials ? 12 : 10.5).font_semibold().text_color(t.foreground).child(label))
          .child(!keyed ? chip("Built in")
            : configured ? chip("Key saved", t.done)
            : credentials ? chip("Not set")
            : chip("Key needed", t.working))
          .when(Boolean(source?.error), (el) => el.child(chip("Error", t.blocked)))
          .when(credentials, (el) => el.child(
            div().text_size(10.5).text_color(t.muted).child(id === "benchlm"
              ? "Coding, agent tasks, reasoning and instruction following"
              : "Intelligence Index by reasoning level")
          ))
          .child(div().flex_1())
          .when(credentials && local && Boolean(JEV_CARD_ACCOUNT_URLS[id]), (el) => el.child(
            h_flex()
              .id(`jev-cards-account-${id}`)
              .h(22)
              .px(7)
              .items_center()
              .rounded(3)
              .border_1()
              .border_color(t.border)
              .bg(t.surface)
              .text_size(10.5)
              .text_color(t.muted)
              .cursor_pointer()
              .hover((s) => s.bg(t.hover).text_color(t.foreground))
              .tooltip(`Open ${label} account`)
              .on_click(() => {
                exec("xdg-open", [JEV_CARD_ACCOUNT_URLS[id]], { timeout: 10000 }).catch(() => {});
              })
              .child("Get key ↗")
          ))
          .when(!credentials && Boolean(coverage), (el) => el.child(div().text_size(9.5).text_color(t.muted).child(coverage)))
      )
      .when(!credentials && Boolean(detail), (el) => el.child(div().text_size(9).text_color(t.dim).child(detail)))
      .when(Boolean(source?.error), (el) => el.child(
        div().text_size(9.5).text_color(t.blocked).child(String(source.error))
      ))
      .when(credentials && keyed && local && Boolean(input), (el) => el.child(
        h_flex()
          .w_full()
          .gap(6)
          .items_center()
          .child(
            Input.new(input)
              .id(`jev-cards-key-${id}`)
              .flex_1()
              .min_w(0)
              .h(28)
              .px(7)
              .rounded(5)
              .border_1()
              .border_color(focused ? t.accent : t.input)
              .bg(t.surface)
              .text_color(t.foreground)
              .text_size(11.5)
          )
          .child(actionBtn(`jev-cards-save-${id}`, configured ? "Replace" : "Save", true, this.jevCardsBusy, (_e, cx) =>
            this.saveJevCardsKey(cx, id)
          ))
          .when(configured, (row) => row.child(
            actionBtn(`jev-cards-clear-${id}`, "Clear", false, this.jevCardsBusy, (_e, cx) =>
              this.clearJevCardsKey(cx, id)
            ).tooltip(`Remove the ${label} key and its cached scores`)
          ))
      ));
  }

  renderJevCardsPanel(t, actionBtn) {
    const cards = this.jevCards;
    const credentials = this.settingsTab === "credentials";
    const sources = Array.isArray(cards?.sources) ? cards.sources : [];
    const visibleSources = credentials ? sources.filter((source) => JEV_CARD_KEY_SOURCES.includes(source.id)) : sources;
    const count = Number(cards?.enabled_models);
    const summary = cards ? `${Number.isFinite(count) ? count : 0} enabled model${count === 1 ? "" : "s"}` : "";
    const panel = v_flex()
      .id("jev-cards-panel")
      .w_full()
      .flex_shrink_0()
      .p(10)
      .gap(8)
      .rounded(7)
      .bg(t.surface)
      .border_1()
      .border_color(t.border)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .gap(8)
          .child(
            h_flex()
              .gap(6)
              .items_center()
              .flex_wrap()
              .child(div().text_size(12).font_semibold().text_color(t.foreground)
                .child(credentials ? "Model source API keys" : "Model Knowledge Sources"))
              .when(!credentials && Boolean(summary), (el) => el.child(div().text_size(9.5).text_color(t.dim).child(summary)))
              .when(Boolean(cards?.running), (el) => el.child(
                div().px(5).py(1).rounded(4).bg(t.selected).text_size(9).text_color(t.accent).child("Refreshing…")
              ))
          )
          .when(!credentials, (el) => el.child(
            h_flex().gap(6).items_center()
              .child(actionBtn("jev-cards-manage-keys", "Manage keys", false, false,
                (_e, cx) => this.selectSettingsTab("credentials", cx)))
              .child(actionBtn("jev-cards-refresh-btn", this.jevCardsBusy ? "Refreshing…" : "Refresh", false,
                this.jevCardsBusy || !cards || cards.running, (_e, cx) => this.refreshJevCards(cx))
                .tooltip("Refresh enabled models now. This can use source API quota."))
          ))
      );

    if (!cards && this.jevCardsLoadFailed) {
      panel.child(h_flex().gap(8).items_center()
        .child(div().text_size(10.5).text_color(t.blocked).child("Could not load model sources from Herdr Pool."))
        .child(actionBtn("jev-cards-retry", "Retry", false, false, (_e, cx) => this.refreshJevStatus(cx))));
    } else if (!cards) {
      panel.child(
        div()
          .text_size(10.5)
          .text_color(t.dim)
          .child(this.jevCardsKnown
            ? "Model knowledge sources are unavailable. Update Herdr Pool on this machine to manage them."
            : "Loading model knowledge sources…")
      );
    } else {
      panel.child(
        div()
          .text_size(10.5)
          .text_color(t.muted)
          .child(credentials
            ? this.target.machine
              ? "Source keys are stored on the local machine. Open Model Info on that computer to change them."
              : "Both keys are optional. Models.dev is built in and needs no key."
            : "Coverage shows how completely each source describes your enabled models.")
      );
      if (!visibleSources.length) {
        panel.child(div().text_size(10.5).text_color(t.dim).child("No model knowledge sources reported."));
      } else {
        for (const source of visibleSources) panel.child(this.renderJevCardsSource(t, source, actionBtn));
      }
    }

    if (this.jevCardsError) {
      panel.child(
        div()
          .px(8)
          .py(5)
          .rounded(5)
          .bg(t.background)
          .border_1()
          .border_color(t.blocked)
          .text_size(10.5)
          .text_color(t.blocked)
          .child(this.jevCardsError)
      );
    }
    if (this.jevCardsNotice) {
      panel.child(
        div()
          .px(8)
          .py(5)
          .rounded(5)
          .bg(t.background)
          .border_1()
          .border_color(t.done)
          .text_size(10.5)
          .text_color(t.done)
          .child(this.jevCardsNotice)
      );
    }
    return panel;
  }

  renderJevCardPrioritySection(t, actionBtn) {
    const remote = Boolean(this.target.machine);
    return v_flex()
      .id("jev-card-priority-section")
      .w_full()
      .flex_shrink_0()
      .gap(7)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .gap(8)
          .child(div().text_size(12).font_semibold().text_color(t.foreground).child("Model matching JEV priority"))
          .when(!remote, (el) => el.child(
            actionBtn("jev-card-test-btn", this.jevCardTesting ? "Testing…" : "Test JEV", true,
              this.busy || this.jevCardTesting || this.jevCardsPriority.saving, (_e, cx) => this.testJevCardBackend(cx))
          ))
      )
      .when(Boolean(this.jevCardError), (el) => el.child(
        div()
          .id("jev-card-backend-error")
          .px(8)
          .py(5)
          .rounded(5)
          .bg(t.surface)
          .border_1()
          .border_color(t.blocked)
          .text_size(10.5)
          .text_color(t.blocked)
          .child(this.jevCardError)
      ))
      .when(Boolean(this.jevCardNotice), (el) => el.child(
        div()
          .id("jev-card-backend-notice")
          .px(8)
          .py(5)
          .rounded(5)
          .bg(t.surface)
          .border_1()
          .border_color(PROXY_COLORS.green)
          .text_size(10.5)
          .text_color(PROXY_COLORS.green)
          .child(this.jevCardNotice)
      ))
      .child(this.jevCardsPanel.render(t))
      .when(remote, (el) => el.child(
        div().text_size(10).text_color(t.muted).child("Remote settings are read only. Open Model Info on this computer to change JEV priority.")
      ));
  }

  renderJevPrompts(t, actionBtn) {
    const dirty = this.jevPromptDirty.profile || this.jevPromptDirty.model;
    const remote = Boolean(this.target.machine);
    const disabled = this.busy || !dirty || remote;
    const field = (key, input, height) => {
      if (remote) {
        return div().w_full().p(8).rounded(6).bg(t.background).text_size(11.5)
          .text_color(t.foreground).child(this.jevPromptSaved[key] || "Default");
      }
      return Textarea.new(input).w_full().h(height).p(8).rounded(6).border_1()
        .border_color(this.jevPromptFocus === key ? t.accent : t.input)
        .bg(t.background).text_color(t.foreground).text_size(11.5);
    };
    return v_flex().w_full().p(10).gap(8).rounded(7).bg(t.surface).border_1().border_color(t.border)
      .flex_shrink_0()
      .child(h_flex().w_full().items_center().justify_between()
        .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child("Routing prompts"))
        .child(div().text_size(10).text_color(dirty ? t.accent : t.muted)
          .child(remote ? "Read only" : dirty ? "Unsaved changes" : "Saved")))
      .child(div().text_size(10.5).text_color(t.muted).child("Only JEV Router receives these instructions. Leave blank to use defaults."))
      .child(div().text_size(11).text_color(t.dim).child("Profile prompt · profile and harness"))
      .child(field("profile", this.jevProfilePromptInput, 72))
      .child(div().text_size(11).text_color(t.dim).child("Model prompt · model and reasoning effort"))
      .child(field("model", this.jevModelPromptInput, 124))
      .when(Boolean(this.jevPromptDraft.model.trim()), (el) => el.child(
        div().text_size(10.5).text_color(t.muted)
          .child("For free models, highest=1 marks the highest available effort. All listed levels stay selectable.")))
      .when(Boolean(this.jevPromptError), (el) => el.child(
        div().text_size(11).text_color(t.blocked).child(this.jevPromptError)))
      .when(!remote, (el) => el.child(h_flex().gap(6)
        .child(actionBtn("jev-prompts-save", "Save prompts", true, disabled, (_e, cx) => this.saveJevPrompts(cx)))
        .child(actionBtn("jev-prompts-reset", "Discard changes", false, disabled, (_e, cx) => {
          this.jevPromptError = "";
          this.reconcileJevPromptDefaults(this.defaults, true);
          cx.notify();
        }))));
  }

  renderJevTab(t, actionBtn) {
    const defs = this.defaults ?? {};
    const cfg = defs.jev_config ?? {};
    const rep = this.jevStatus ?? {};
    const curEnabled = defs.jev_auto_select !== false;
    const curAccount = cfg.account_id || "";
    const curProxy = cfg.proxy_id || "auto";
    const opencodeAccounts = (this.accounts ?? []).filter((a) => a.harness === "opencode" && !a.auth_provider && !a.provider && !a.pending && a.allow_jev !== false);

    const segBtn = (id, label, active, onClick) =>
      h_flex()
        .id(id)
        .h(24)
        .px(9)
        .items_center()
        .rounded(5)
        .border_1()
        .border_color(active ? t.accent : t.border)
        .bg(active ? t.selected : t.background)
        .text_size(11)
        .text_color(active ? t.foreground : t.muted)
        .when(!this.busy && !this.jevTesting, (el) =>
          el.cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground)).on_click(onClick)
        )
        .child(label);

    const statusDotColor = rep.ready ? PROXY_COLORS.green : PROXY_COLORS.red;
    const statusSummary = rep.ready
      ? `Active: ${rep.effective_provider || "?"} · ${rep.effective_model || "?"} (${rep.source || "configured"})`
      : rep.error || "Checking JEV status…";

    return this.jevRouterPanel.observeViewport(
      v_flex()
        .id("jev-tab-scroll")
        .w_full()
        .flex_1()
        .min_h(0)
        .overflow_y_scroll())
      .gap(10)
      .pb(4)
      .child(
        v_flex()
          .w_full()
          .flex_shrink_0()
          .p(10)
          .gap(8)
          .rounded(7)
          .bg(t.surface)
          .border_1()
          .border_color(t.border)
          .child(
            h_flex()
              .w_full()
              .items_center()
              .justify_between()
              .gap(8)
              .child(
                h_flex()
                  .gap(7)
                  .items_center()
                  .child(div().size(8).rounded_full().bg(statusDotColor).flex_none())
                  .child(div().text_size(12).font_semibold().text_color(t.foreground).child("JEV Router"))
              )
              .child(
                h_flex()
                  .gap(6)
                  .items_center()
                  .child(
                    actionBtn("jev-test-btn", this.jevTesting ? "Testing…" : "Test JEV", true, this.busy || this.jevTesting || this.jevRouterPriority.saving, (_e, cx) =>
                      this.testJevRouter(cx)
                    )
                  )
              )
          )
          .child(
            div()
              .text_size(10.5)
              .text_color(rep.ready ? t.muted : PROXY_COLORS.red)
              .child(statusSummary)
          )
          .child(
            this.renderCheckbox(
              t,
              "jev-tab-global-enable",
              curEnabled,
              "Enable JEV automatic profile & model selection globally (default: On)",
              "When enabled, orchestrators ask JEV to choose the best profile and model from the sanitized catalog. Can be overridden per Space.",
              this.busy,
              (_e, cx) => this.saveJevConfig(cx, [`--jev-auto-select=${!curEnabled}`])
            )
          )
      )
      .when(Boolean(this.jevError), (el) =>
        el.child(
          div()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.blocked)
            .text_size(11)
            .text_color(t.blocked)
            .child(this.jevError)
        )
      )
      .when(Boolean(this.jevNotice), (el) =>
        el.child(
          div()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(PROXY_COLORS.green)
            .text_size(11)
            .text_color(PROXY_COLORS.green)
            .child(this.jevNotice)
        )
      )
      .child(this.jevRouterPanel.render(t))
      .child(this.renderJevPrompts(t, actionBtn))
      .child(
        v_flex()
          .w_full()
          .flex_shrink_0()
          .p(10)
          .gap(8)
          .rounded(7)
          .bg(t.surface)
          .border_1()
          .border_color(t.border)
          .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child("Account & Proxy"))
          .when(opencodeAccounts.length > 0 || Boolean(curAccount), (el) =>
            el.child(
              h_flex()
                .gap(6)
                .items_center()
                .flex_wrap()
                .child(div().w(90).flex_none().text_size(11).text_color(t.dim).child("OC account:"))
                .child(segBtn("jev-acc-auto", "Auto", curAccount === "", (_e, cx) => this.saveJevConfig(cx, ["--jev-account=auto"])))
                .children(
                  opencodeAccounts.map((a) =>
                    segBtn(`jev-acc-${a.id}`, a.label, curAccount === a.id, (_e, cx) =>
                      this.saveJevConfig(cx, [`--jev-account=${a.id}`])
                    )
                  )
                )
            )
          )
          .child(
            h_flex()
              .gap(6)
              .items_center()
              .flex_wrap()
              .child(div().w(90).flex_none().text_size(11).text_color(t.dim).child("Proxy:"))
              .child(segBtn("jev-px-auto", "Auto (key/account)", curProxy === "auto", (_e, cx) => this.saveJevConfig(cx, ["--jev-proxy=auto"])))
              .child(segBtn("jev-px-direct", "Direct", curProxy === "direct", (_e, cx) => this.saveJevConfig(cx, ["--jev-proxy=direct"])))
              .children(
                (this.proxies ?? []).map((px) =>
                  segBtn(`jev-px-${px.id}`, px.label || `${px.host}:${px.port}`, curProxy === px.id, (_e, cx) =>
                    this.saveJevConfig(cx, [`--jev-proxy=${px.id}`])
                  )
                )
              )
          )
      )
      .child(this.renderAPIKeyCard(t, actionBtn, "typesafe", "override", this.jevStatus ? {
        source: rep.typesafe_source,
        keys: rep.typesafe_keys,
        inactive: "",
      } : null))
      .child(
        v_flex()
          .w_full()
          .flex_shrink_0()
          .p(10)
          .gap(8)
          .rounded(7)
          .bg(t.surface)
          .border_1()
          .border_color(t.border)
          .child(
            h_flex()
              .w_full()
              .items_center()
              .justify_between()
              .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child("OpenCode key override for both JEV lists"))
              .child(
                div()
                  .text_size(10)
                  .text_color(cfg.has_opencode_key ? PROXY_COLORS.green : t.dim)
                  .child(
                    cfg.has_opencode_key
                      ? `Saved: ${cfg.opencode_key_masked || "configured"}`
                      : opencodeAccounts.length > 0
                      ? "Auto-using connected OpenCode account"
                      : "Not set"
                  )
              )
          )
          .child(
            h_flex()
              .w_full()
              .gap(6)
              .items_center()
              .child(
                Input.new(this.jevOpencodeKeyInput)
                  .flex_1()
                  .min_w(0)
                  .h(26)
                  .px(8)
                  .rounded(6)
                  .border_1()
                  .border_color(this.jevOpencodeKeyFocused ? t.accent : t.input)
                  .bg(t.background)
                  .text_color(t.foreground)
                  .text_size(11)
              )
              .child(actionBtn("jev-oc-save", "Save", true, this.busy, (_e, cx) => this.saveJevOpencodeKey(cx)))
              .when(Boolean(cfg.has_opencode_key), (el) =>
                el.child(
                  actionBtn("jev-oc-clear", "Clear", false, this.busy, (_e, cx) =>
                    this.saveJevConfig(cx, ["--jev-opencode-key=none"], "OpenCode JEV key cleared (using connected account).")
                  )
                )
              )
          )
          .child(
            div()
              .text_size(10)
              .text_color(t.dim)
              .child("In Auto mode, JEV prefers enabled TypeSafe keys. If none are available, it uses OpenCode Zen.")
          )
      )
      .child(this.renderJevCardsPanel(t, actionBtn));
  }

  renderSpaceAPIModelSharing(t, segBtn, provider) {
    const global = this.policy?.global_api_model_sharing ?? {};
    const overrides = this.policy?.raw_policy?.api_model_sharing ?? {};
    const controls = (id) => {
      const setting = overrides[id];
      const mode = setting === undefined ? "inherit" : setting ? "shared" : "separate";
      return h_flex().gap(4).items_center().flex_wrap()
        .child(div().text_size(9).text_color(t.dim).child("Models"))
        .children([
          ["inherit", `Inherit (${global[id] ? "shared" : "per key"})`],
          ["shared", "Shared"],
          ["separate", "Per key"],
        ].map(([value, name]) =>
          segBtn(`sp-api-model-sharing-${id}-${value}`, name, mode === value, (_e, cx) =>
            this.saveSpacePolicy(cx, [`--api-model-sharing=${id}=${value}`]))));
    };
    return Object.hasOwn(global, provider) ? controls(provider) : null;
  }

  renderSpacePolicyDialog(cx) {
    const t = theme();
    const raw = this.policy?.raw_policy ?? {
      account_strategy: "inherit",
      network_mode: "inherit",
      sandbox_proxy: "inherit",
      keep_free_model_accounts: "inherit",
      jev_auto_select: "inherit",
      strict_global_router: "inherit",
      use_default_profiles: true,
      allowed_profiles: [],
      use_default_accounts: true,
      allowed_accounts: [],
      account_model_overrides: {},
    };
    const defs = this.defaults ?? {};
    const rawKeepFree = raw.keep_free_model_accounts || "inherit";
    const globalKeepFree = defs.keep_free_model_accounts !== false;
    const effKeepFree =
      this.policy?.keep_free_model_accounts !== undefined
        ? Boolean(this.policy.keep_free_model_accounts)
        : rawKeepFree === "true"
        ? true
        : rawKeepFree === "false"
        ? false
        : globalKeepFree;
    const rawJevAuto = raw.jev_auto_select || "inherit";
    const globalJevAuto = defs.jev_auto_select !== false;
    const effJevAuto =
      this.policy?.jev_auto_select !== undefined
        ? Boolean(this.policy.jev_auto_select)
        : rawJevAuto === "true"
        ? true
        : rawJevAuto === "false"
        ? false
        : globalJevAuto;
    const rawStrictGR = raw.strict_global_router || this.policy?.strict_global_router || "inherit";
    const globalStrictGR = this.spGlobalRouter?.config?.strict_jev === true;
    const effStrictGR =
      rawStrictGR === "true"
        ? true
        : rawStrictGR === "false"
        ? false
        : globalStrictGR;

    const segBtn = (id, label, active, onClick) =>
      h_flex()
        .id(id)
        .h(24)
        .px(9)
        .items_center()
        .rounded(5)
        .border_1()
        .border_color(active ? t.accent : t.border)
        .bg(active ? t.selected : t.background)
        .text_size(11)
        .text_color(active ? t.foreground : t.muted)
        .when(!this.spBusy, (el) => el.cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground)).on_click(onClick))
        .child(label);

    const allowedProfSet = new Set(this.policy?.allowed_profiles ?? []);
    const hasConfiguredAPIKeyModes = Object.hasOwn(this.policy ?? {}, "configured_api_key_modes");
    const hasSpaceAPIKeyModes = hasConfiguredAPIKeyModes || Object.hasOwn(this.policy ?? {}, "effective_api_key_modes");
    // Pausing Herdr must not remove keys from the list when switching from
    // inherited to custom accounts. The global access check still applies.
    let cachedGlobalBaseAccountIDs;
    const globalBaseAccountIDs = () => cachedGlobalBaseAccountIDs ??= [...new Set(
      this.accounts.filter((account) => !account.pending &&
        (account.allow_herdr === true || account.herdr_paused === true)).map((account) => account.id)
    )];
    const usesGlobalAccountList = raw.use_default_accounts !== false;
    let cachedAllowedAccSet;
    const allowedAccSet = () => cachedAllowedAccSet ??= new Set(!usesGlobalAccountList
      ? raw.allowed_accounts ?? []
      : hasSpaceAPIKeyModes
        ? globalBaseAccountIDs()
        : this.policy?.allowed_accounts ?? []);
    const rawProfileProxies = raw.profile_proxies ?? {};
    const effectiveAPIKeyModes = this.policy?.effective_api_key_modes ?? {};
    const configuredAPIKeyModes = this.policy?.configured_api_key_modes ?? effectiveAPIKeyModes;
    const rawAPIKeyModes = raw.api_key_modes ?? {};
    const rawPoolHerdr = raw.api_pool_herdr_enabled ?? {};
    const rawSeparateHerdr = raw.api_separate_herdr_enabled ?? {};
    const globalKeyMode = (acc) => {
      if (hasConfiguredAPIKeyModes && acc.herdr_paused === true && !acc.pending &&
          !["pool", "separate", "off"].includes(acc.pool_mode)) {
        return acc.manual_only === true ? "separate" : "pool";
      }
      return apiKeyPoolMode(acc);
    };
    this.spAPIKeyProviderFilters ??= Object.create(null);
    this.spAPIKeyProviderExpanded ??= Object.create(null);
    const accountDisplayRows = [];
    const apiGroups = new Map();
    for (const acc of this.accounts) {
      if (!isAPIKeyAccount(acc)) {
        accountDisplayRows.push(acc);
        continue;
      }
      if (!apiGroups.has(acc.provider)) apiGroups.set(acc.provider, []);
      apiGroups.get(acc.provider).push(acc);
    }
    for (const [provider, accounts] of apiGroups) {
      const label = accounts.find((acc) => acc.provider_label)?.provider_label ||
        this.apiKeyProviderLabel(provider) || provider;
      const counts = { all: accounts.length, pool: 0, separate: 0, off: 0 };
      let globalPoolPaused = false;
      let globalSeparatePausedCount = 0;
      let excludedPoolKeys = 0;
      for (const acc of accounts) {
        const mode = configuredAPIKeyModes[acc.id];
        if (Object.hasOwn(counts, mode)) counts[mode]++;
        if (hasSpaceAPIKeyModes && raw.use_default_accounts === false && !acc.pending &&
            !allowedAccSet().has(acc.id) && globalKeyMode(acc) === "pool") excludedPoolKeys++;
        if (acc.herdr_paused === true) {
          if (acc.manual_only === true) globalSeparatePausedCount++;
          else globalPoolPaused = true;
        }
      }
      const filter = this.spAPIKeyProviderFilters[provider] ?? "all";
      const expanded = this.spAPIKeyProviderExpanded[provider] === true;
      const visible = !expanded || !hasSpaceAPIKeyModes || filter === "all"
        ? accounts
        : accounts.filter((acc) => configuredAPIKeyModes[acc.id] === filter);
      accountDisplayRows.push({ spaceAPIProvider: provider, label, counts, expanded, globalPoolPaused, globalSeparatePausedCount, excludedPoolKeys });
      if (expanded) accountDisplayRows.push(...visible);
    }

    const renderSpaceProfileProxy = (pr) => {
      const globalProxy = pr.sandbox_proxy || "same_as_account";
      const overrideVal = rawProfileProxies[pr.id] || "inherit";
      const isOpen = this.spProfileProxyPickerId === pr.id;
      const effVal = overrideVal === "inherit" ? globalProxy : overrideVal;
      const pxEntry = (this.proxies ?? []).find((x) => x.id === effVal);
      const dotColor = pxEntry ? proxyIndicator(pxEntry, false).color : null;
      const btnText =
        overrideVal === "inherit"
          ? `Default (${sandboxProxyLabel(globalProxy, this.proxies)})`
          : sandboxProxyLabel(overrideVal, this.proxies);

      return Popover.new(`sp-prof-px-pop-${pr.id}`)
        .open(isOpen)
        .on_open_change((open, cx) => {
          this.spProfileProxyPickerId = open ? pr.id : null;
          cx.notify();
        })
        .anchor("bottom_right")
        .trigger(
          h_flex()
            .id(`sp-prof-px-btn-${pr.id}`)
            .h(22)
            .px(7)
            .gap(4)
            .items_center()
            .flex_none()
            .rounded(5)
            .border_1()
            .border_color(isOpen ? t.accent : overrideVal !== "inherit" ? t.accent : t.border)
            .bg(t.surface)
            .text_size(10)
            .text_color(overrideVal !== "inherit" ? t.foreground : t.muted)
            .cursor_pointer()
            .hover((s) => s.bg(t.hover).text_color(t.foreground))
            .tooltip(
              overrideVal === "inherit"
                ? `Using profile's global proxy: ${sandboxProxyLabel(globalProxy, this.proxies)}`
                : `Space override proxy for ${pr.name}: ${sandboxProxyLabel(overrideVal, this.proxies)}`
            )
            .when(Boolean(dotColor), (el) => el.child(div().size(6).rounded_full().bg(dotColor).flex_none()))
            .child(div().max_w(145).truncate().child(btnText))
            .child(div().text_size(8.5).text_color(t.dim).child("▾"))
        )
        .content(isOpen ?
          v_flex()
            .w(235)
            .p(6)
            .gap(2)
            .rounded(7)
            .bg(t.popover)
            .border_1()
            .border_color(t.border)
            .child(
              h_flex()
                .id(`sppx-inh-${pr.id}`)
                .px(8)
                .py(5)
                .rounded(5)
                .bg(overrideVal === "inherit" ? t.selected : t.popover)
                .text_size(11)
                .text_color(t.foreground)
                .cursor_pointer()
                .hover((s) => s.bg(t.hover))
                .on_click((_e, cx) => this.saveSpacePolicy(cx, [`--profile-proxy=${pr.id}=inherit`]))
                .child(`Default (${sandboxProxyLabel(globalProxy, this.proxies)})`)
            )
            .child(
              h_flex()
                .id(`sppx-same-${pr.id}`)
                .px(8)
                .py(5)
                .rounded(5)
                .bg(overrideVal === "same_as_account" ? t.selected : t.popover)
                .text_size(11)
                .text_color(t.foreground)
                .cursor_pointer()
                .hover((s) => s.bg(t.hover))
                .on_click((_e, cx) => this.saveSpacePolicy(cx, [`--profile-proxy=${pr.id}=same_as_account`]))
                .child("Same as account")
            )
            .child(
              h_flex()
                .id(`sppx-direct-${pr.id}`)
                .px(8)
                .py(5)
                .rounded(5)
                .bg(overrideVal === "direct" ? t.selected : t.popover)
                .text_size(11)
                .text_color(t.foreground)
                .cursor_pointer()
                .hover((s) => s.bg(t.hover))
                .on_click((_e, cx) => this.saveSpacePolicy(cx, [`--profile-proxy=${pr.id}=direct`]))
                .child("Direct (split harness proxy)")
            )
            .children(
              (this.proxies ?? []).map((px) => {
                const ind = proxyIndicator(px, false);
                return h_flex()
                  .id(`sppx-${pr.id}-${px.id}`)
                  .px(8)
                  .py(5)
                  .gap(6)
                  .items_center()
                  .rounded(5)
                  .bg(overrideVal === px.id ? t.selected : t.popover)
                  .text_size(11)
                  .text_color(t.foreground)
                  .cursor_pointer()
                  .hover((s) => s.bg(t.hover))
                  .on_click((_e, cx) => this.saveSpacePolicy(cx, [`--profile-proxy=${pr.id}=${px.id}`]))
                  .child(div().size(6).rounded_full().bg(ind.color).flex_none())
                  .child(div().flex_1().truncate().child(px.label || `${px.host}:${px.port}`));
              })
            )
          : div());
    };

    const toggleProfileAllowed = (cx, profId) => {
      const next = new Set(allowedProfSet);
      if (next.has(profId)) next.delete(profId);
      else next.add(profId);
      const val = next.size > 0 ? [...next].join(",") : "none";
      this.saveSpacePolicy(cx, ["--use-default-profiles=false", `--allowed-profiles=${val}`]);
    };

    const toggleAccountAllowed = (cx, accId) => {
      const next = new Set(allowedAccSet());
      if (next.has(accId)) next.delete(accId);
      else next.add(accId);
      const val = next.size > 0 ? [...next].join(",") : "none";
      this.saveSpacePolicy(cx, ["--use-default-accounts=false", `--allowed-accounts=${val}`]);
    };

    return v_flex()
      .id("space-policy-dialog")
      .track_focus(this.handle)
      .on_mouse_down_out((_e, cx) => {
        if (this.spProfileProxyPickerId) return;
        if (this.overlayId) {
          closeOverlay(this.overlayId);
          cx.stop_propagation();
        }
      })
      .on_key_down((e, cx) => {
        if (e.key === "escape") {
          if (this.spFolderEditing) {
            this.cancelEditSpaceFolder(cx);
          } else if (this.spProfileProxyPickerId) {
            this.spProfileProxyPickerId = null;
            cx.notify();
          } else if (this.overlayId) {
            closeOverlay(this.overlayId);
          }
          cx.stop_propagation();
        }
      })
      .size_full()
      .overflow_hidden()
      .p(16)
      .gap(10)
      .bg(t.popover)
      .text_color(t.foreground)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .gap(8)
          .child(
            v_flex()
              .flex_1()
              .min_w(0)
              .overflow_hidden()
              .child(
                div()
                  .text_size(14.5)
                  .font_semibold()
                  .truncate()
                  .child(`Space Policy · ${this.spaceInfo?.name || "Space"} · ${this.target.label}`)
              )
          )
          .child(
            h_flex()
              .gap(8)
              .items_center()
              .when(Boolean(this.policy?.has_overrides), (el) =>
                el.child(
                  h_flex()
                    .id("sp-reset-btn")
                    .h(24)
                    .px(8)
                    .items_center()
                    .rounded(5)
                    .border_1()
                    .border_color(t.border)
                    .bg(t.raised)
                    .text_size(11)
                    .text_color(t.muted)
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) => this.resetSpacePolicy(cx))
                    .child("Reset to defaults")
                )
              )
              .child(div().text_size(11).text_color(t.dim).child("Esc"))
          )
      )
      .when(Boolean(this.spError), (el) =>
        el.child(
          div()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.blocked)
            .text_size(11)
            .text_color(t.blocked)
            .child(this.spError)
        )
      )
      .when(this.spLoading, (el) =>
        el.child(
          v_flex()
            .flex_1()
            .items_center()
            .justify_center()
            .child(div().text_size(12).text_color(t.dim).child("Loading space policy…"))
        )
      )
      .when(!this.spLoading, (el) =>
        el.child(
          div()
            .id("space-policy-scroll")
            .w_full()
            .flex_1()
            .min_h(0)
            .overflow_y_scroll()
            .child(
              v_flex()
                .w_full()
                .gap(10)
                .pb(4)
                .child(
                  v_flex()
                    .w_full()
                    .flex_shrink_0()
                    .p(10)
                    .gap(7)
                    .rounded(7)
                    .bg(t.surface)
                    .border_1()
                    .border_color(t.border)
                    .child(
                      h_flex().w_full().items_center().justify_between().gap(8)
                        .child(h_flex().items_center().gap(8)
                          .child(div().text_size(11.5).font_semibold().child("Space folder"))
                          .child(div().text_size(10.5).text_color(t.muted)
                            .child(this.policy?.folder ? "Saved" : "Automatic")
                            .tooltip(this.policy?.folder
                              ? "New orchestrators start in the saved folder."
                              : "Follows the first terminal in this Space when available."))
                        )
                        .when(!this.spFolderEditing, (el) => el.child(
                          h_flex().id("sp-folder-edit").h(23).px(8).items_center().rounded(5)
                            .border_1().border_color(t.border).bg(t.raised).text_size(10.5)
                            .text_color(t.foreground).cursor_pointer().hover((s) => s.bg(t.hover))
                            .on_click((_e, cx) => this.startEditSpaceFolder(cx)).child("Edit")
                        ))
                    )
                    .when(!this.spFolderEditing, (el) => el.child(
                      div().w_full().text_size(11).text_color(t.muted).truncate()
                        .tooltip(this.workspace?.space_key || "")
                        .child(this.workspace?.space_key || "Loading folder…")
                    ))
                    .when(this.spFolderEditing, (el) => el.child(
                      v_flex().w_full().gap(6)
                        .child(Input.new(this.spFolderInput).id("sp-folder-input").w_full().h(27).px(8)
                          .rounded(5).border_1().border_color(t.input).bg(t.background).text_size(11))
                        .child(h_flex().w_full().gap(6).items_center().flex_wrap()
                          .when(!this.target.machine, (row) => row.child(
                            h_flex().id("sp-folder-browse").h(24).px(9).items_center().rounded(5)
                              .border_1().border_color(t.border).bg(t.raised).text_color(t.foreground)
                              .text_size(10.5).cursor_pointer().on_click((_e, cx) => this.browseSpaceFolder(cx))
                              .child("Browse")
                          ))
                          .child(
                            h_flex().id("sp-folder-save").h(24).px(9).items_center().rounded(5)
                              .bg(t.solid).text_color(t.solid_foreground).text_size(10.5).font_medium()
                              .cursor_pointer().on_click((_e, cx) => this.saveSpaceFolder(cx)).child("Save")
                          )
                          .child(
                            h_flex().id("sp-folder-cancel").h(24).px(9).items_center().rounded(5)
                              .border_1().border_color(t.border).bg(t.raised).text_color(t.muted)
                              .text_size(10.5).cursor_pointer().on_click((_e, cx) => this.cancelEditSpaceFolder(cx))
                              .child("Cancel")
                          )
                          .when(Boolean(this.policy?.folder), (row) => row.child(
                            h_flex().id("sp-folder-clear").h(24).px(9).items_center().rounded(5)
                              .border_1().border_color(t.border).bg(t.raised).text_color(t.muted)
                              .text_size(10.5).cursor_pointer().on_click((_e, cx) => this.saveSpaceFolder(cx, { clear: true }))
                              .tooltip(`Clear the saved folder and use ${this.spaceInfo?.folder || (this.target.machine ? "." : home())}`)
                              .child("Use automatic folder")
                          ))
                          .when(this.legacyPolicyAvailable, (row) => row.child(
                            h_flex().id("sp-folder-adopt").h(24).px(9).items_center().rounded(5)
                              .border_1().border_color(t.border).bg(t.raised).text_color(t.accent)
                              .text_size(10.5).cursor_pointer().on_click((_e, cx) => this.saveSpaceFolder(cx, { adopt: true }))
                              .tooltip("Copy the existing exact-folder rules into this Space ID")
                              .child("Adopt folder rules")
                          ))
                        )
                    ))
                    .child(div().w_full().text_size(10.5).text_color(t.dim)
                      .child("Reopen the orchestrator to change its folder. New workers use the latest Space settings."))
                )
                .child(
                  v_flex()
                    .w_full()
                    .flex_shrink_0()
                    .overflow_hidden()
                    .p(10)
                    .gap(8)
                .rounded(7)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .child(
                  h_flex()
                    .gap(5)
                    .items_center()
                    .flex_wrap()
                    .child(div().w(118).flex_none().text_size(11).text_color(t.muted).child("Account strategy:"))
                    .child(
                      segBtn(
                        "sp-strat-inh",
                        "Default",
                        (raw.account_strategy || "inherit") === "inherit",
                        (_e, cx) => this.saveSpacePolicy(cx, ["--account-strategy=inherit"])
                      ).tooltip(`Inherit global default: ${strategyLabel(defs.account_strategy)}`)
                    )
                    .child(
                      segBtn("sp-strat-sm", "Smallest first", raw.account_strategy === "smallest_first", (_e, cx) =>
                        this.saveSpacePolicy(cx, ["--account-strategy=smallest_first"])
                      )
                    )
                    .child(
                      segBtn("sp-strat-lg", "Largest first", raw.account_strategy === "largest_first", (_e, cx) =>
                        this.saveSpacePolicy(cx, ["--account-strategy=largest_first"])
                      )
                    )
                )
                .child(
                  h_flex()
                    .gap(5)
                    .items_center()
                    .flex_wrap()
                    .child(div().w(118).flex_none().text_size(11).text_color(t.muted).child("Sandbox network:"))
                    .child(
                      segBtn(
                        "sp-net-inh",
                        "Default",
                        (raw.network_mode || "inherit") === "inherit",
                        (_e, cx) => this.saveSpacePolicy(cx, ["--network-mode=inherit"])
                      ).tooltip(`Inherit global default: ${networkModeLabel(defs.network_mode)}`)
                    )
                    .child(
                      segBtn("sp-net-host", "Host", raw.network_mode === "host", (_e, cx) =>
                        this.saveSpacePolicy(cx, ["--network-mode=host"])
                      )
                    )
                    .child(
                      segBtn("sp-net-iso", "Isolated", raw.network_mode === "isolated", (_e, cx) =>
                        this.saveSpacePolicy(cx, ["--network-mode=isolated"])
                      )
                    )
                    .child(
                      segBtn("sp-net-off", "Offline", raw.network_mode === "offline", (_e, cx) =>
                        this.saveSpacePolicy(cx, ["--network-mode=offline"])
                      )
                    )
                )
                .child(
                  h_flex()
                    .gap(6)
                    .items_center()
                    .flex_wrap()
                    .child(div().w(118).flex_none().text_size(11).text_color(t.muted).child("Free models:"))
                    .child(
                      this.renderCheckbox(
                        t,
                        "sp-keep-free-models",
                        effKeepFree,
                        "Keep exhausted accounts with free models",
                        rawKeepFree === "inherit"
                          ? `Inheriting global default (${globalKeepFree ? "On" : "Off"}). Click to override for this Space.`
                          : "Space override active. Click to toggle.",
                        this.spBusy,
                        (_e, cx) =>
                          this.saveSpacePolicy(cx, [`--keep-free-model-accounts=${effKeepFree ? "false" : "true"}`])
                      )
                    )
                    .when(rawKeepFree === "inherit", (el) =>
                      el.child(
                        div()
                          .px(6)
                          .py(2)
                          .rounded(4)
                          .bg(t.background)
                          .border_1()
                          .border_color(t.border)
                          .text_size(10)
                          .text_color(t.dim)
                          .child(`Default (${globalKeepFree ? "On" : "Off"})`)
                      )
                    )
                    .when(rawKeepFree !== "inherit", (el) =>
                      el.child(
                        segBtn("sp-keep-free-reset", "Use default", false, (_e, cx) =>
                          this.saveSpacePolicy(cx, ["--keep-free-model-accounts=inherit"])
                        ).tooltip(`Revert to global default: ${globalKeepFree ? "On" : "Off"}`)
                      )
                    )
                )
                .child(
                  h_flex()
                    .gap(6)
                    .items_center()
                    .flex_wrap()
                    .child(div().w(118).flex_none().text_size(11).text_color(t.muted).child("JEV router:"))
                    .child(
                      this.renderCheckbox(
                        t,
                        "sp-jev-auto-select",
                        effJevAuto,
                        "JEV auto-select profile & model",
                        rawJevAuto === "inherit"
                          ? `Inheriting global default (${globalJevAuto ? "On" : "Off"}). Click to override for this Space.`
                          : "Space override active. Click to toggle.",
                        this.spBusy,
                        (_e, cx) =>
                          this.saveSpacePolicy(cx, [`--jev-auto-select=${effJevAuto ? "false" : "true"}`])
                      )
                    )
                    .when(rawJevAuto === "inherit", (el) =>
                      el.child(
                        div()
                          .px(6)
                          .py(2)
                          .rounded(4)
                          .bg(t.background)
                          .border_1()
                          .border_color(t.border)
                          .text_size(10)
                          .text_color(t.dim)
                          .child(`Default (${globalJevAuto ? "On" : "Off"})`)
                      )
                    )
                    .when(rawJevAuto !== "inherit", (el) =>
                      el.child(
                        segBtn("sp-jev-auto-reset", "Use default", false, (_e, cx) =>
                          this.saveSpacePolicy(cx, ["--jev-auto-select=inherit"])
                        ).tooltip(`Revert to global default: ${globalJevAuto ? "On" : "Off"}`)
                      )
                    )
                )
                .child(
                  h_flex()
                    .gap(6)
                    .items_center()
                    .flex_wrap()
                    .child(div().w(118).flex_none().text_size(11).text_color(t.muted).child("Global Router:"))
                    .child(
                      this.renderCheckbox(
                        t,
                        "sp-strict-global-router",
                        effStrictGR,
                        "Strict Global Router (JEV & orchestrators)",
                        rawStrictGR === "inherit"
                          ? `Inheriting global default (${globalStrictGR ? "On" : "Off"}). Click to override for this Space.`
                          : "Space override active. Click to toggle.",
                        this.spBusy,
                        (_e, cx) =>
                          this.saveSpacePolicy(cx, [`--strict-global-router=${effStrictGR ? "false" : "true"}`])
                      )
                    )
                    .when(rawStrictGR === "inherit", (el) =>
                      el.child(
                        div()
                          .px(6)
                          .py(2)
                          .rounded(4)
                          .bg(t.background)
                          .border_1()
                          .border_color(t.border)
                          .text_size(10)
                          .text_color(t.dim)
                          .child(`Default (${globalStrictGR ? "On" : "Off"})`)
                      )
                    )
                    .when(rawStrictGR !== "inherit", (el) =>
                      el.child(
                        segBtn("sp-strict-gr-reset", "Use default", false, (_e, cx) =>
                          this.saveSpacePolicy(cx, ["--strict-global-router=inherit"])
                        ).tooltip(`Revert to global default: ${globalStrictGR ? "On" : "Off"}`)
                      )
                    )
                )
            )
            .child(
              v_flex()
                .p(10)
                .gap(8)
                .rounded(7)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .child(
                  h_flex()
                    .items_center()
                    .justify_between()
                    .child(div().text_size(12).font_semibold().child("Allowed Profiles"))
                    .child(
                      this.renderCheckbox(
                        t,
                        "sp-def-profs",
                        Boolean(raw.use_default_profiles),
                        "Use global defaults",
                        "Allow all globally enabled profiles",
                        this.spBusy,
                        (_e, cx) => {
                          const next = !raw.use_default_profiles;
                          if (next) {
                            this.saveSpacePolicy(cx, ["--use-default-profiles=true"]);
                          } else {
                            const cur = this.policy?.allowed_profiles ?? [];
                            this.saveSpacePolicy(cx, [
                              "--use-default-profiles=false",
                              `--allowed-profiles=${cur.length ? cur.join(",") : "none"}`,
                            ]);
                          }
                        }
                      )
                    )
                )
                .when(this.profiles.length === 0, (el) =>
                  el.child(div().text_size(11).text_color(t.dim).child("No profiles created yet (open Settings → Profiles)."))
                )
                .when(this.profiles.length > 0, (el) =>
                  el.child(
                    v_flex()
                      .gap(5)
                      .children(
                        this.profiles.map((pr) =>
                          h_flex()
                            .id(`sp-prof-${pr.id}`)
                            .px(8)
                            .py(5)
                            .gap(8)
                            .items_center()
                            .rounded(5)
                            .bg(t.background)
                            .child(
                              this.renderCheckbox(
                                t,
                                `sp-chk-prof-${pr.id}`,
                                allowedProfSet.has(pr.id),
                                `${harnessBadgeLabel(pr.harness)} / ${pr.name}`,
                                promptPreview(pr.system_prompt) || pr.path,
                                this.spBusy,
                                (_e, cx) => toggleProfileAllowed(cx, pr.id)
                              )
                            )
                            .child(
                              div()
                                .flex_1()
                                .min_w(0)
                                .text_size(10.5)
                                .text_color(t.dim)
                                .truncate()
                                .child(promptPreview(pr.system_prompt))
                            )
                            .child(renderSpaceProfileProxy(pr))
                        )
                      )
                  )
                )
            )
            .when(Boolean(this.spGlobalRouter?.config?.models?.length), (el) => {
              const grCfg = this.spGlobalRouter.config;
              const grStatusMap = this.spGlobalRouter.model_status ?? {};
              const grOverrides = this.policy?.effective_global_router_overrides ?? raw.global_router_model_overrides ?? {};
              const overrideKeys = Object.keys(grOverrides);
              const grModels = [...grCfg.models].sort((a, b) =>
                String(a.name || a.id || "").localeCompare(String(b.name || b.id || ""), undefined, { sensitivity: "base", numeric: true })
              );
              const enabledInSpace = grModels.filter((m) =>
                Object.hasOwn(grOverrides, m.id) ? Boolean(grOverrides[m.id]) : m.enabled !== false
              ).length;
              return el.child(
                v_flex()
                  .id("sp-global-router-card")
                  .w_full()
                  .flex_shrink_0()
                  .p(10)
                  .gap(7)
                  .rounded(7)
                  .bg(t.surface)
                  .border_1()
                  .border_color(t.border)
                  .child(
                    h_flex()
                      .w_full()
                      .items_center()
                      .justify_between()
                      .gap(8)
                      .child(
                        h_flex()
                          .gap(6)
                          .items_center()
                          .flex_wrap()
                          .child(div().text_size(12).font_semibold().child("Global Router Models"))
                          .child(div().text_size(10.5).text_color(t.muted).child(`${enabledInSpace}/${grModels.length} enabled in this Space`))
                          .when(effStrictGR, (row) => row.child(
                            div().px(5).py(1).rounded(4).bg(t.selected).border_1().border_color(t.accent)
                              .text_size(9.5).text_color(t.accent).child("Strict ON")
                          ))
                          .when(!effStrictGR, (row) => row.child(
                            div().px(5).py(1).rounded(4).bg(t.background).border_1().border_color(t.border)
                              .text_size(9.5).text_color(t.dim).child("Strict OFF · legacy per-account models apply")
                          ))
                      )
                      .when(overrideKeys.length > 0, (row) => row.child(
                        h_flex()
                          .id("sp-global-router-reset")
                          .h(22)
                          .px(7)
                          .items_center()
                          .rounded(4)
                          .border_1()
                          .border_color(t.border)
                          .bg(t.raised)
                          .text_size(10)
                          .text_color(t.muted)
                          .cursor_pointer()
                          .hover((s) => s.bg(t.hover).text_color(t.foreground))
                          .on_click((_e, cx) => this.saveSpacePolicy(cx, ["--reset-global-router-models"]))
                          .child(`Reset overrides (${overrideKeys.length})`)
                      ))
                  )
                  .child(
                    div()
                      .text_size(10.5)
                      .text_color(t.dim)
                      .child("Toggle which Global Router models are available in this Space. Add or edit routes in Settings → Router.")
                  )
                  .child(
                    v_flex()
                      .id("sp-global-router-list")
                      .w_full()
                      .gap(4)
                      .children(grModels.map((model) => {
                        const globalOn = model.enabled !== false;
                        const hasOverride = Object.hasOwn(grOverrides, model.id);
                        const effectiveOn = hasOverride ? Boolean(grOverrides[model.id]) : globalOn;
                        const ms = grStatusMap[model.id];
                        const nextOn = !effectiveOn;
                        const nextArg = nextOn === globalOn ? "inherit" : (nextOn ? "enabled" : "disabled");
                        return h_flex()
                          .id(`sp-gr-model-${model.id}`)
                          .w_full()
                          .gap(6)
                          .items_center()
                          .px(7)
                          .py(5)
                          .rounded(5)
                          .bg(t.background)
                          .border_1()
                          .border_color(hasOverride ? t.accent : t.border)
                          .child(
                            this.renderCheckbox(
                              t,
                              `sp-gr-toggle-${model.id}`,
                              effectiveOn,
                              model.name || model.id,
                              hasOverride
                                ? `Overridden for this Space (global default: ${globalOn ? "enabled" : "disabled"})`
                                : `Inherited from Global Router (${globalOn ? "enabled" : "disabled"})`,
                              this.spBusy,
                              (_e, cx) => this.saveSpacePolicy(cx, [`--global-router-model=${model.id}=${nextArg}`])
                            )
                          )
                          .child(div().flex_1().min_w(0))
                          .child(
                            div().px(5).py(1).rounded(4).bg(t.surface).border_1().border_color(t.border)
                              .text_size(9).font_semibold().text_color(model.kind === "native" ? t.accent : t.muted)
                              .child(model.kind === "native" ? "NATIVE" : "API POOL")
                          )
                          .when(Boolean(ms && ms.healthy_routes != null && ms.total_routes != null), (row) => row.child(
                            div().text_size(9.5).text_color(ms.ready ? t.done : t.working)
                              .child(`${ms.healthy_routes}/${ms.total_routes} ready`)
                          ))
                          .when(Boolean(ms?.missing_routes > 0), (row) => row.child(
                            div().px(4).py(1).rounded(4).bg(t.surface).border_1().border_color(t.working)
                              .text_size(9).text_color(t.working).child(`${ms.missing_routes} missing`)
                          ))
                          .when(hasOverride, (row) => row.child(
                            h_flex()
                              .id(`sp-gr-reset-${model.id}`)
                              .h(20)
                              .px(6)
                              .items_center()
                              .rounded(4)
                              .bg(t.selected)
                              .border_1()
                              .border_color(t.border)
                              .text_size(9.5)
                              .text_color(t.accent)
                              .cursor_pointer()
                              .tooltip("Reset this model to inherit the Global Router setting")
                              .on_click((_e, cx) => this.saveSpacePolicy(cx, [`--global-router-model=${model.id}=inherit`]))
                              .child("Reset")
                          ));
                      }))
                  )
              );
            })
            .child(
              v_flex()
                .p(10)
                .gap(8)
                .rounded(7)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .child(
                  h_flex()
                    .items_center()
                    .justify_between()
                    .child(div().text_size(12).font_semibold().child("Allowed Accounts"))
                    .child(
                      this.renderCheckbox(
                        t,
                        "sp-def-accs",
                        usesGlobalAccountList,
                        "Use global account list",
                        "Include new global accounts and inherit Pool access. Custom Pool pauses return with the custom list. Per-key modes still apply.",
                        this.spBusy,
                        (_e, cx) => {
                          if (!usesGlobalAccountList) {
                            this.saveSpacePolicy(cx, ["--use-default-accounts=true"]);
                          } else {
                            // Keep a saved custom list, including one whose keys
                            // have all been deleted. Seed new lists from global access.
                            const known = new Set(this.accounts.map((account) => account.id));
                            const saved = raw.allowed_accounts ?? [];
                            const hasSaved = raw.has_saved_account_list || saved.length > 0;
                            const restored = hasSaved ? saved.filter((id) => known.has(id)) : globalBaseAccountIDs();
                            this.saveSpacePolicy(cx, [
                              "--use-default-accounts=false",
                              `--allowed-accounts=${restored.length ? restored.join(",") : "none"}`,
                            ]);
                          }
                        }
                      )
                    )
                )
                .when(this.accounts.length === 0, (el) =>
                  el.child(div().text_size(11).text_color(t.dim).child("No accounts added yet."))
                )
                .when(this.accounts.length > 0, (el) =>
                  el.child(
                    v_flex()
                      .gap(5)
                      .children(
                        accountDisplayRows.map((entry) => {
                          if (entry?.spaceAPIProvider) {
                            const { spaceAPIProvider: provider, label, counts, expanded, globalPoolPaused, globalSeparatePausedCount, excludedPoolKeys } = entry;
                            const filter = this.spAPIKeyProviderFilters[provider] ?? "all";
                            const filterItems = hasSpaceAPIKeyModes ? [
                              { key: "all", label: "All" },
                              ...API_KEY_POOL_MODES.map(({ mode, label: modeLabel, color }) => ({ key: mode, label: modeLabel, color: color(t) })),
                            ] : [];
                            const pausedHere = rawPoolHerdr[provider] === false;
                            const inheritedPoolPaused = usesGlobalAccountList && !pausedHere && globalPoolPaused;
                            const poolHerdrEnabled = !pausedHere && !inheritedPoolPaused;
                            const poolHerdrTooltip = inheritedPoolPaused
                              ? "Resume Pool access in Global Accounts to enable it here."
                              : "Allow Herdr to use Pool keys in this Space. Global Accounts pauses still apply.";
                            const providerHeader = h_flex().w_full().gap(6).items_center().flex_wrap()
                              .child(this.renderAPIKeyDisclosureHeader(t, `sp-api-provider-toggle-${provider}`,
                                `${label} (${counts.all})`, expanded, (_e, cx) => {
                                  this.spAPIKeyProviderExpanded[provider] = !expanded;
                                  cx.notify();
                                }))
                              .when(excludedPoolKeys > 0, (row) => row.child(div().px(5).py(2).rounded(4).bg(t.raised)
                                .text_size(9).text_color(t.muted)
                                .tooltip("This Space uses a custom account list. Expand the provider and choose Pool on a key to include it.")
                                .child(`${excludedPoolKeys} Pool ${excludedPoolKeys === 1 ? "key" : "keys"} excluded`)))
                              .when(rawPoolHerdr[provider] === false, (row) => row.child(div().px(5).py(2).rounded(4).bg(t.raised)
                                .text_size(9).text_color(t.muted).tooltip("This Space pauses Herdr access for Pool keys.")
                                .child("Space Pool paused")))
                              .when(globalPoolPaused, (row) => row.child(div().px(5).py(2).rounded(4).bg(t.raised)
                                .text_size(9).text_color(t.muted).tooltip("Global Accounts settings pause Herdr access for Pool keys in this provider.")
                                .child("Global Pool paused")))
                              .when(globalSeparatePausedCount > 0, (row) => row.child(div().px(5).py(2).rounded(4).bg(t.raised)
                                .text_size(9).text_color(t.muted).tooltip("Global Accounts settings pause Herdr access for Separate keys in this provider.")
                                .child(`Global Separate paused (${globalSeparatePausedCount})`)))
                              .when(hasConfiguredAPIKeyModes && counts.pool > 0, (row) => row.child(this.renderCheckbox(
                                t, `sp-api-pool-herdr-${provider}`, poolHerdrEnabled, `Herdr for Pool (${counts.pool})`,
                                poolHerdrTooltip,
                                this.spBusy || inheritedPoolPaused,
                                (_e, cx) => this.setSpaceAPIKeyHerdrEnabled(cx, "api-pool-herdr", provider, !poolHerdrEnabled)
                              )));
                            return v_flex().id(`sp-api-provider-${provider}`).w_full().gap(4).pt(4)
                              .child(providerHeader)
                              .when(expanded && hasSpaceAPIKeyModes, (group) => group.child(h_flex().w_full().gap(6).items_center().flex_wrap()
                                .children(filterItems.map((item) => {
                                  const active = filter === item.key;
                                  return this.renderAPIKeyModeFilter(t, `sp-api-filter-${provider}-${item.key}`,
                                    item.label, counts[item.key], active, item.color,
                                    (_e, cx) => {
                                      this.spAPIKeyProviderFilters[provider] = item.key;
                                      cx.notify();
                                    },
                                    `Show ${item.key === "all" ? "all" : item.key} keys for ${label}.`, item.key !== "all");
                                }))))
                              .when(expanded, (group) => group.child(this.renderSpaceAPIModelSharing(t, segBtn, provider)))
                              .when(expanded && hasSpaceAPIKeyModes && counts[filter] === 0, (el) => el.child(div().id(`sp-api-filter-empty-${provider}`)
                                .w_full().px(7).py(3).text_size(10).text_color(t.dim)
                                .child(`No API keys in ${filter === "all" ? "this provider" : filter + " mode"}.`)));
                          }
                          const acc = entry;
                          const apiKeyAccount = isAPIKeyAccount(acc);
                          const modernKey = hasSpaceAPIKeyModes && apiKeyAccount;
                          const snap = this.snapshots[acc.id];
                          const lim = primaryLimits(snap);
                          const isModelsOpen = this.spExpandedAccountModelsId === acc.id;
                          const cachedModelDetails = this.spacePolicyCachedModelDetails(acc, snap);
                          const modelDetails = isModelsOpen && !cachedModelDetails && !this.spModelSummaryPending
                            ? this.spacePolicyModelDetails(acc, snap)
                            : cachedModelDetails;
                          const accModels = modelDetails?.models ?? EMPTY_MODEL_CATALOG;
                          const effDisSet = modelDetails?.effectiveDisabled;
                          const globDisSet = modelDetails?.globalDisabled;
                          const effDisEffortsMap = modelDetails?.effectiveDisabledEfforts ?? {};
                          const globDisEffortsMap = modelDetails?.globalDisabledEfforts ?? {};
                          const accOv = raw.account_model_overrides?.[acc.id];
                          const sharesModels = this.policy?.effective_api_model_sharing?.[acc.provider] === true;
                          const modelOv = sharesModels ? this.policy?.effective_api_model_overrides?.[acc.provider] : accOv;
                          const hasEffortOv = Boolean(
                            Object.keys(accOv?.disabled_efforts ?? {}).length > 0 ||
                            Object.keys(accOv?.enabled_efforts ?? {}).length > 0
                          );
                          const hasModelOv = Boolean(
                            (modelOv?.disabled_models?.length || 0) > 0 ||
                            (modelOv?.enabled_models?.length || 0) > 0 ||
                            hasEffortOv
                          );
                          const enabledCount = modelDetails?.enabledCount ?? null;

                          const qParts = [];
                          if (lim?.five_hour) qParts.push(`5h ${lim.five_hour.remaining_percent}%`);
                          if (lim?.weekly) qParts.push(`W ${lim.weekly.remaining_percent}%`);
                          if (lim?.monthly) qParts.push(`M ${lim.monthly.remaining_percent}%`);
                          if (modelDetails?.freeCount > 0) qParts.push(`${modelDetails.freeCount} free`);
                          if (snap?.plan_type && !apiKeyAccount) qParts.push(accountPlanLabel(snap));
                          const globalAPIKeyMode = apiKeyAccount ? globalKeyMode(acc) : null;
                          const globallyOff = globalAPIKeyMode === "off";
                          const globallySeparate = globalAPIKeyMode === "separate";
                          const paused = acc.herdr_paused === true;
                          const localAPIKeyMode = rawAPIKeyModes[acc.id];
                          const configuredAPIKeyMode = configuredAPIKeyModes[acc.id] ?? effectiveAPIKeyModes[acc.id];
                          const inCustomList = raw.use_default_accounts !== true && allowedAccSet().has(acc.id);
                          const customListExcluded = hasSpaceAPIKeyModes && raw.use_default_accounts === false && !inCustomList;
                          const apiQuotaLines = acc.provider === GOOGLE_STUDIO
                            ? googleQuotaLines(acc) : modernKey ? modelCooldownLines(acc) : [];
                          const detail = qParts.join(" · ") || snap?.status || "";

                          return v_flex()
                            .id(`sp-acc-${acc.id}`)
                            .px(8)
                            .py(5)
                            .gap(6)
                            .rounded(5)
                            .bg(t.background)
                            .child(
                              h_flex()
                                .w_full()
                                .gap(5)
                                .items_center()
                                .flex_wrap()
                                .when(modernKey, (el) =>
                                  el.child(div().id(`sp-api-key-label-${acc.id}`).w(145).flex_none().text_size(11)
                                    .font_medium().text_color(t.foreground).truncate().tooltip(acc.label).child(acc.label)))
                                .when(!modernKey, (el) =>
                                  el.child(this.renderCheckbox(
                                    t,
                                    `sp-chk-acc-${acc.id}`,
                                    allowedAccSet().has(acc.id),
                                    acc.label,
                                    `Base account list membership only. ${detail || ""}`,
                                    this.spBusy || globallyOff,
                                    (_e, cx) => toggleAccountAllowed(cx, acc.id)
                                  )))
                                .when(!modernKey, (el) => el.child(
                                  div()
                                    .flex_1()
                                    .min_w(0)
                                    .text_size(10.5)
                                    .text_color(t.dim)
                                    .truncate()
                                    .child(detail)
                                ))
                                .when(modernKey, (el) =>
                                  el.child(this.renderAPIKeyModeSegment(t, `sp-api-key-seg-${acc.id}`, configuredAPIKeyMode,
                                    (_e, cx, mode) => this.saveSpacePolicy(cx, [`--api-key-mode=${acc.id}=${mode}`]), {
                                      disabled: this.spBusy,
                                      buttonPrefix: `sp-api-key-mode-${acc.id}`,
                                      globalMode: globalAPIKeyMode,
                                    }))
                                    .when(hasConfiguredAPIKeyModes && configuredAPIKeyMode === "separate", (row) => {
                                      const separateHerdrEnabled = rawSeparateHerdr[acc.id] !== false;
                                      return row.child(this.renderCheckbox(t, `sp-api-separate-herdr-${acc.id}`, separateHerdrEnabled,
                                        "Herdr", "Personal Herdr preference for this Separate key. Global Accounts pauses still restrict access; this setting does not grant access.",
                                        this.spBusy,
                                        (_e, cx) => this.setSpaceAPIKeyHerdrEnabled(cx, "api-separate-herdr", acc.id, !separateHerdrEnabled)));
                                    })
                                    .when(localAPIKeyMode === "pool" || localAPIKeyMode === "separate" || localAPIKeyMode === "off", (row) =>
                                      row.child(h_flex().id(`sp-api-key-inherit-${acc.id}`).h(22).px(7).items_center().rounded(4)
                                        .border_1().border_color(t.border).bg(t.background).text_size(9.5).text_color(t.muted)
                                        .tooltip("Remove this Space override and inherit the effective global and account-list mode")
                                        .when(!this.spBusy, (button) => button.cursor_pointer().hover((s) => s.bg(t.hover))
                                          .on_click((_e, cx) => this.saveSpacePolicy(cx, [`--api-key-mode=${acc.id}=inherit`])))
                                        .when(this.spBusy, (button) => button.opacity(0.5)).child("Inherit")))
                                    .when(paused || globallyOff || globallySeparate, (row) =>
                                      row.child(div().id(`sp-api-global-${acc.id}`).px(5).py(2).flex_none().rounded(4)
                                        .bg(globallyOff ? t.blocked : t.raised).text_size(9).text_color(globallyOff ? t.solid_foreground : t.muted)
                                        .tooltip(paused ? (acc.manual_only
                                          ? "Global Accounts settings pause Herdr access for this Separate key."
                                          : "Global Accounts settings pause Herdr access for this Pool key.")
                                          : globallyOff ? "Global API key settings disable Herdr access for this key."
                                          : "Global Accounts default is Separate (manual-only). You can promote this key to Pool in this Space.")
                                        .child(paused ? (acc.manual_only ? "Global Separate paused" : "Global Pool paused")
                                          : globallyOff ? "Global Off" : "Global Separate")))
                                )
                                .when(modernKey && raw.use_default_accounts === false, (el) =>
                                  el.child(h_flex().id(`sp-api-key-list-${acc.id}`).h(22).px(6).items_center().rounded(4)
                                    .border_1().border_color(customListExcluded ? t.accent : t.border)
                                    .bg(customListExcluded ? t.selected : t.background).text_size(9.5)
                                    .text_color(customListExcluded ? t.foreground : t.muted)
                                    .tooltip(customListExcluded
                                      ? "Click to include this key in the Space account list. Pool or Separate also adds it."
                                      : "Click to exclude this key from the Space account list and keep its local settings.")
                                    .when(!this.spBusy, (button) => button.cursor_pointer().hover((s) => s.bg(t.hover))
                                      .on_click((_e, cx) => toggleAccountAllowed(cx, acc.id)))
                                    .when(this.spBusy, (button) => button.opacity(0.5))
                                    .child(customListExcluded ? "Excluded" : "Listed")))
                                .when(modernKey, (el) => el.child(div().flex_1().min_w(0)))
                                .when(accModels.length > 0 || this.canRefreshAccountModelCatalog(acc), (el) =>
                                  el.child(
                                    h_flex()
                                      .id(`sp-acc-models-btn-${acc.id}`)
                                      .h(22)
                                      .px(7)
                                      .gap(4)
                                      .items_center()
                                      .flex_none()
                                      .rounded(5)
                                      .border_1()
                                      .border_color(isModelsOpen || hasModelOv ? t.accent : t.border)
                                      .bg(isModelsOpen ? t.selected : t.surface)
                                      .text_size(10)
                                      .text_color(hasModelOv || enabledCount < accModels.length ? t.foreground : t.muted)
                                      .cursor_pointer()
                                      .hover((s) => s.bg(t.hover).text_color(t.foreground))
                                      .tooltip("Enable or disable specific models on this account for this Space")
                                      .on_click((_e, cx) => {
                                        this.spExpandedAccountModelsId = isModelsOpen ? null : acc.id;
                                        this.spModelsFilter = "all";
                                        this.catalogPageIndex = 0;
                                        cx.notify();
                                      })
                                      .child(`Models${accModels.length > 0 && modelDetails ? ` ${enabledCount}/${accModels.length}` : ""}${hasModelOv ? " *" : ""}`)
                                      .child(div().text_size(8.5).text_color(t.dim).child(isModelsOpen ? "▴" : "▾"))
                                  )
                                )
                            )
                            .when(modernKey && apiQuotaLines.length > 0, (el) =>
                              el.child(div().id(`sp-api-quota-${acc.id}`).w_full().pl(152).truncate()
                                .text_size(9.5).text_color(t.dim).tooltip(apiQuotaLines.join("\n"))
                                .child(apiQuotaLines[0] + (apiQuotaLines.length > 1 ? ` · +${apiQuotaLines.length - 1} more` : ""))))
                            .when(isModelsOpen && modelDetails, (el) => {
                              const providerLabel = this.apiKeyProviderLabel(acc.provider);
                              const spFilterOpts = modelDetails.filterOptions ??= modelFilterOptions(acc, accModels);
                              const spActiveFilter = spFilterOpts.some((o) => o.key === this.spModelsFilter)
                                ? this.spModelsFilter
                                : "all";
                              if (!modelDetails.filteredModels.has(spActiveFilter)) {
                                modelDetails.filteredModels.set(spActiveFilter, filterModelsByKey(acc, accModels, spActiveFilter));
                              }
                              const spVisibleModels = modelDetails.filteredModels.get(spActiveFilter);
                              const page = this.catalogPage(spVisibleModels.length);
                              return el.child(
                                v_flex()
                                  .p(7)
                                  .gap(5)
                                  .rounded(5)
                                  .bg(t.surface)
                                  .border_1()
                                  .border_color(t.border)
                                  .child(
                                    h_flex()
                                      .items_center()
                                      .justify_between()
                                      .gap(6)
                                      .child(
                                        div().min_w(0).flex_1()
                                          .text_size(10)
                                          .text_color(t.dim)
                                          .child(`${sharesModels ? `Shared models · ${providerLabel || acc.label || acc.provider}` : `Space models for ${acc.label}`} (${enabledCount}/${accModels.length} enabled)`)
                                      )
                                      .child(
                                        h_flex()
                                          .gap(4)
                                          .items_center()
                                          .flex_none()
                                          .when(this.canRefreshAccountModelCatalog(acc), (e2) =>
                                            e2.child(this.renderAccountModelRefresh(t, `sp-mod-refresh-${acc.id}`, acc))
                                          )
                                          .when(accModels.length > 0, (e2) => e2
                                          .child(
                                            segBtn(`sp-acc-mod-allon-${acc.id}`, "All on", false, (_e, cx) =>
                                              this.setAccountAllModelsSpace(
                                                cx,
                                                acc,
                                                true,
                                                accModels.map((m) => m._fid)
                                              )
                                            )
                                          )
                                          .child(
                                            segBtn(`sp-acc-mod-alloff-${acc.id}`, "All off", false, (_e, cx) =>
                                              this.setAccountAllModelsSpace(
                                                cx,
                                                acc,
                                                false,
                                                accModels.map((m) => m._fid)
                                              )
                                            )
                                          )
                                          )
                                          .when(hasModelOv, (e2) =>
                                            e2.child(
                                              segBtn(`sp-acc-mod-reset-${acc.id}`, "Use global", false, (_e, cx) =>
                                                this.saveSpacePolicy(cx, [`--reset-account-models=${acc.id}`])
                                              )
                                            )
                                          )
                                      )
                                  )
                                  .when(accModels.length === 0, (e2) =>
                                    e2.child(div().text_size(10.5).text_color(t.dim).child("No models reported yet."))
                                  )
                                  .when(spFilterOpts.length > 0, (fEl) =>
                                    fEl.child(
                                      h_flex()
                                        .gap(4)
                                        .items_center()
                                        .flex_wrap()
                                        .children(
                                          spFilterOpts.map((opt) =>
                                            h_flex()
                                              .id(`sp-mod-filter-${acc.id}-${opt.key}`)
                                              .h(20)
                                              .px(6)
                                              .items_center()
                                              .rounded(4)
                                              .border_1()
                                              .border_color(spActiveFilter === opt.key ? t.accent : t.border)
                                              .bg(spActiveFilter === opt.key ? t.selected : t.background)
                                              .text_size(9.5)
                                              .text_color(spActiveFilter === opt.key ? t.foreground : t.muted)
                                              .cursor_pointer()
                                              .hover((s) => s.bg(t.hover).text_color(t.foreground))
                                              .on_click((_e, cx) => {
                                                this.spModelsFilter = opt.key;
                                                this.catalogPageIndex = 0;
                                                cx.notify();
                                              })
                                              .child(opt.label)
                                          )
                                        )
                                    )
                                  )
                                  .when(page.last > 0, (e2) => e2.child(this.renderCatalogPager(t, `sp-mod-${acc.id}`, page)))
                                  .child(
                                    this.nestedScrollBox(
                                      this.catalogScrollId(`sp-acc-mod-scroll-${acc.id}`, page),
                                      220,
                                      v_flex()
                                        .w_full()
                                        .gap(3)
                                        .children(
                                          spVisibleModels.slice(page.start, page.end).map((m, index) => {
                                              const mIdx = page.start + index;
                                              const effEnabled = !isModelDisabledInSet(effDisSet, acc.harness, m, m._fid);
                                              const globEnabled = !isModelDisabledInSet(globDisSet, acc.harness, m, m._fid);
                                              const differsFromGlobal = effEnabled !== globEnabled;
                                              const lvls = Array.isArray(m.reasoning_levels) ? m.reasoning_levels : [];
                                              const effDisLvls = getDisabledEffortsForModel(effDisEffortsMap, acc.harness, m, m._fid);
                                              const globDisLvls = getDisabledEffortsForModel(globDisEffortsMap, acc.harness, m, m._fid);
                                              const tierBadge = modelTierBadge(acc, m, providerLabel);
                                              const effNote = lookupModelNote(this.policy?.effective_model_notes, acc.harness, m, m._fid);
                                              const globNote = lookupModelNote(this.defaults?.model_notes, acc.harness, m, m._fid);
                                              const hasNoteOv = hasSpaceModelNoteOverride(raw.model_notes, acc.harness, m, m._fid);
                                              const noteRowKey = `sp::${acc.id}::${m._fid}`;
                                              const isEditingNote = this.editingModelNoteKey === noteRowKey;
                                              return v_flex()
                                                .id(`sp-acc-mod-${acc.id}-${m._fid}-${mIdx}`)
                                                .px(6)
                                                .py(4)
                                                .gap(4)
                                                .rounded(4)
                                                .bg(t.background)
                                                .child(
                                                  h_flex()
                                                    .gap(6)
                                                    .items_center()
                                                    .child(
                                                      this.renderCheckbox(
                                                        t,
                                                        `sp-chk-mod-${acc.id}-${mIdx}`,
                                                        effEnabled,
                                                        m._fid,
                                                        differsFromGlobal
                                                          ? `Space override (global default: ${globEnabled ? "enabled" : "disabled"})`
                                                          : `Inheriting global (${globEnabled ? "enabled" : "disabled"})`,
                                                        this.spBusy,
                                                        (_e, cx) =>
                                                          this.saveSpacePolicy(cx, [
                                                            `--account-model=${acc.id}:${m._fid}=${effEnabled ? "disabled" : "enabled"}`,
                                                          ])
                                                      )
                                                    )
                                                    .child(div().flex_1())
                                                    .when(Boolean(tierBadge), (e3) => e3.child(renderTierBadgeEl(tierBadge)))
                                                    .child(this.renderModelInfoButton(t, `sp-mod-info-${acc.id}-${mIdx}`, acc, m, { space: this.spaceInfo }))
                                                    .when(differsFromGlobal, (e3) =>
                                                      e3.child(
                                                        div()
                                                          .px(4)
                                                          .py(1)
                                                          .rounded(3)
                                                          .bg(t.selected)
                                                          .text_size(9)
                                                          .text_color(t.accent)
                                                          .child("override")
                                                      )
                                                    )
                                                    .child(
                                                      h_flex()
                                                        .id(`sp-mod-note-btn-${acc.id}-${mIdx}`)
                                                        .h(18)
                                                        .px(5)
                                                        .items_center()
                                                        .rounded(3)
                                                        .border_1()
                                                        .border_color(isEditingNote || effNote ? t.accent : t.border)
                                                        .bg(isEditingNote ? t.selected : t.surface)
                                                        .text_size(9)
                                                        .text_color(isEditingNote || effNote ? t.accent : t.dim)
                                                        .cursor_pointer()
                                                        .hover((s) => s.bg(t.hover).text_color(t.foreground))
                                                        .tooltip(
                                                          effNote
                                                            ? `Personal note, private from JEV: ${effNote}`
                                                            : "Add a personal note, private from JEV (Space override)"
                                                        )
                                                        .on_click((_e, cx) =>
                                                          isEditingNote
                                                            ? this.cancelEditModelNote(cx)
                                                            : this.startEditModelNote(cx, noteRowKey, acc.harness, m._fid, effNote)
                                                        )
                                                        .child(effNote ? "✎ Note" : "+ Note")
                                                    )
                                                )
                                                .when(Boolean(effNote) && !isEditingNote, (e3) =>
                                                  e3.child(
                                                    h_flex()
                                                      .pl(24)
                                                      .gap(5)
                                                      .items_center()
                                                      .child(
                                                        div()
                                                          .flex_1()
                                                          .min_w(0)
                                                          .truncate()
                                                          .text_size(9.5)
                                                          .text_color(t.muted)
                                                          .tooltip(effNote)
                                                          .child(`Note: ${effNote}`)
                                                      )
                                                      .when(hasNoteOv, (e4) =>
                                                        e4.child(
                                                          div()
                                                            .px(4)
                                                            .py(1)
                                                            .rounded(3)
                                                            .bg(t.selected)
                                                            .text_size(8.5)
                                                            .text_color(t.accent)
                                                            .child("space note")
                                                        )
                                                      )
                                                  )
                                                )
                                                .when(isEditingNote, (e3) =>
                                                  e3.child(
                                                    v_flex()
                                                      .pl(24)
                                                      .pt(2)
                                                      .gap(4)
                                                      .child(
                                                        Input.new(this.modelNoteInput)
                                                          .w_full()
                                                          .h(24)
                                                          .px(7)
                                                          .rounded(4)
                                                          .border_1()
                                                          .border_color(this.modelNoteFocused ? t.accent : t.input)
                                                          .bg(t.surface)
                                                          .text_color(t.foreground)
                                                          .text_size(10.5)
                                                      )
                                                      .child(
                                                        h_flex()
                                                          .gap(4)
                                                          .items_center()
                                                          .child(
                                                            segBtn(`sp-note-save-${acc.id}-${mIdx}`, "Save", true, (_e, cx) =>
                                                              this.saveSpaceModelNote(cx, "save")
                                                            )
                                                          )
                                                          .when(Boolean(effNote || globNote), (e4) =>
                                                            e4.child(
                                                              segBtn(`sp-note-clr-${acc.id}-${mIdx}`, "Clear", false, (_e, cx) =>
                                                                this.saveSpaceModelNote(cx, "clear")
                                                              )
                                                            )
                                                          )
                                                          .when(hasNoteOv, (e4) =>
                                                            e4.child(
                                                              segBtn(`sp-note-inh-${acc.id}-${mIdx}`, "Use global", false, (_e, cx) =>
                                                                this.saveSpaceModelNote(cx, "inherit")
                                                              )
                                                            )
                                                          )
                                                          .child(
                                                            segBtn(`sp-note-cancel-${acc.id}-${mIdx}`, "Cancel", false, (_e, cx) =>
                                                              this.cancelEditModelNote(cx)
                                                            )
                                                          )
                                                      )
                                                  )
                                                )
                                                .when(lvls.length > 0 && effEnabled, (e3) =>
                                                  e3.child(
                                                    h_flex()
                                                      .pl(24)
                                                      .gap(5)
                                                      .items_center()
                                                      .child(div().text_size(9).text_color(t.dim).child("Effort:"))
                                                      .child(
                                                        this.renderEffortChips(
                                                          t,
                                                          `sp-eff-${acc.id}-${mIdx}`,
                                                          lvls,
                                                          effDisLvls,
                                                          globDisLvls,
                                                          this.spBusy,
                                                          (cx, lv, nextOn) =>
                                                            this.saveSpacePolicy(cx, [
                                                              `--account-effort=${acc.id}:${m._fid}:${lv}=${nextOn ? "enabled" : "disabled"}`,
                                                            ])
                                                        )
                                                      )
                                                  )
                                                );
                                            }),
                                          ),
                                      this.modelsScrollHandle
                                    )
                                  )
                              );
                            })
                            .when(isModelsOpen && !modelDetails, (el) => el.child(
                              div().id(`sp-acc-models-loading-${acc.id}`).px(10).py(7).text_size(10).text_color(t.dim)
                                .child("Preparing model settings…")));
                        })
                      )
                  )
                )
            )
          )
        )
      )
      .child(
        h_flex()
          .pt(8)
          .border_t(1)
          .border_color(t.border)
          .items_center()
          .justify_between()
          .child(div().text_size(10.5).text_color(t.dim).child("Changes apply only to this Space. Hindsight uses global settings."))
          .child(
            h_flex()
              .id("sp-done-btn")
              .h(28)
              .px(12)
              .items_center()
              .rounded(6)
              .border_1()
              .border_color(t.input)
              .bg(t.raised)
              .text_size(11.5)
              .font_medium()
              .cursor_pointer()
              .hover((s) => s.opacity(0.88))
              .on_click(() => {
                if (this.overlayId) closeOverlay(this.overlayId);
              })
              .child("Done")
          )
      );
  }

  renderModelRefreshButton(t, id, key, onClick, tooltip) {
    const refreshing = this.refreshingModelCatalogs.has(key);
    return h_flex()
      .id(id).h(20).px(6).items_center().flex_none().rounded(4).border_1()
      .border_color(t.border).bg(t.surface).text_size(9.5).text_color(t.muted)
      .tooltip(tooltip)
      .when(refreshing, (el) => el.opacity(0.65))
      .when(!refreshing, (el) => el.cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground)).on_click(onClick))
      .child(refreshing ? "Refreshing…" : "Refresh models");
  }

  renderAccountModelRefresh(t, id, acc) {
    return this.renderModelRefreshButton(t, id, this.modelCatalogKey(acc),
      (_e, cx) => this.refreshAccountModels(cx, acc),
      "Fetch the latest model list from the provider without changing model selections");
  }

  renderModelInfoButton(t, id, account, model, { space = null, harness = "" } = {}) {
    return h_flex()
      .id(id)
      .h(18)
      .px(5)
      .items_center()
      .justify_center()
      .flex_none()
      .rounded(3)
      .border_1()
      .border_color(t.border)
      .bg(t.background)
      .text_size(9)
      .font_medium()
      .text_color(t.dim)
      .cursor_pointer()
      .hover((s) => s.bg(t.hover).text_color(t.foreground))
      .tooltip("Model info · effort options, exact keys, limits and source freshness")
      .on_click((_e, cx) => {
        cx.stop_propagation?.();
        this.openModelInfo(account, model, { space, harness });
      })
      .child("Info");
  }

  renderModelsToggle(t, acc, { models, enabled }) {
    const open = this.expandedAccountModelsId === acc.id;
    return h_flex()
      .id(`settings-acc-models-${acc.id}`)
      .h(24).px(7).gap(3).items_center().flex_none().rounded(5).border_1()
      .border_color(open || enabled < models.length ? t.accent : t.border)
      .bg(open ? t.selected : t.background).text_size(10).text_color(t.foreground)
      .cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground))
      .tooltip(acc.share_models ? `Manage shared models for ${this.apiKeyProviderLabel(acc.provider) || acc.provider}` : `Manage available models for ${acc.label}`)
      .on_click((_e, cx) => {
        this.expandedAccountModelsId = open ? null : acc.id;
        this.settingsModelsFilter = "all";
        this.catalogPageIndex = 0;
        this.settingsModelSearch?.set_value("");
        if (!open && !models.length && !this.apiKeyBusy && this.canDiscoverAPIModels(acc.provider) &&
            !isWorkerKeyProvider(acc.provider) && !this.autoModelCatalogAttempts.has(acc.provider)) {
          this.autoModelCatalogAttempts.add(acc.provider);
          this.refreshAccountModels(cx, acc);
        }
        cx.notify();
      })
      .child(`${acc.share_models ? "Shared models" : "Models"}${models.length ? ` ${enabled}/${models.length}` : ""}`)
      .child(div().text_size(8.5).text_color(t.dim).child(open ? "▴" : "▾"));
  }

  renderGlobalModelEditor(t, acc, accModels, selection = modelSelection(acc, accModels)) {
    const { disabled: disSet, enabled: enabledModelCount } = selection;
    const providerLabel = this.apiKeyProviderLabel(acc.provider);
    const stFilterOpts = modelFilterOptions(acc, accModels);
    const stActiveFilter = stFilterOpts.some((o) => o.key === this.settingsModelsFilter)
      ? this.settingsModelsFilter
      : "all";
    const search = this.settingsModelSearch.value().trim().toLowerCase();
    const terms = search ? search.split(/\s+/) : [];
    const stVisibleModels = filterModelsByKey(acc, accModels, stActiveFilter)
      .filter((m) => {
        if (!terms.length) return true;
        const text = `${m._fid} ${m.name || ""}`.toLowerCase();
        return terms.every((term) => text.includes(term));
      });
    const page = this.catalogPage(stVisibleModels.length);
    return v_flex()
        .p(8)
        .gap(5)
        .rounded(5)
        .bg(t.background)
        .border_1()
        .border_color(t.border)
        .child(
          h_flex()
            .items_center()
            .justify_between()
            .gap(6)
            .child(
              div().min_w(0).flex_1()
                .text_size(10)
                .text_color(t.dim)
                .child(`${acc.share_models ? `Shared models · ${providerLabel || acc.provider}` : `Global models on ${acc.label}`} (${enabledModelCount}/${accModels.length} enabled · notes are private from JEV)`)
            )
            .child(
              h_flex()
                .gap(5)
                .flex_none()
                .when(this.canRefreshAccountModelCatalog(acc), (el) =>
                  el.child(this.renderAccountModelRefresh(t, `settings-mod-refresh-${acc.id}`, acc))
                )
                .when(accModels.length > 0, (el) => el
                .child(
                  h_flex()
                    .id(`settings-acc-mod-allon-${acc.id}`)
                    .h(20)
                    .px(6)
                    .items_center()
                    .rounded(4)
                    .border_1()
                    .border_color(t.border)
                    .bg(t.surface)
                    .text_size(9.5)
                    .text_color(t.muted)
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) => this.setAccountAllModelsGlobal(cx, acc, true, accModels.map((m) => m._fid)))
                    .tooltip("Enable every model in this catalog, including hidden search results")
                    .child("All on")
                )
                .child(
                  h_flex()
                    .id(`settings-acc-mod-alloff-${acc.id}`)
                    .h(20)
                    .px(6)
                    .items_center()
                    .rounded(4)
                    .border_1()
                    .border_color(t.border)
                    .bg(t.surface)
                    .text_size(9.5)
                    .text_color(t.muted)
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) =>
                      this.setAccountAllModelsGlobal(
                        cx,
                        acc,
                        false,
                        accModels.map((m) => m._fid)
                      )
                    )
                    .tooltip("Disable every model in this catalog, including hidden search results")
                    .child("All off")
                )
                )
            )
        )
        .when(accModels.length === 0, (el) =>
          el.child(div().text_size(10.5).text_color(t.dim).child(
            this.canDiscoverAPIModels(acc.provider) ? "No models loaded. Refresh the catalog or add a model ID."
              : this.isAPIKeyWorkerProvider(acc.provider) ? "No models loaded. Add a model ID." : "No models reported yet."
          ))
        )
        .when(this.isAPIKeyWorkerProvider(acc.provider), (el) => el.child(
          h_flex().w_full().gap(6).items_center()
            .child(Input.new(this.ensureAPIModelInput(acc.provider)).id(`settings-model-id-${acc.provider}`).flex_1().min_w(0).h(24).px(7)
              .rounded(4).border_1().border_color(t.input).bg(t.surface).text_size(10.5).disabled(this.apiKeyBusy))
            .child(h_flex().id(`settings-model-add-${acc.provider}`).h(24).px(7).items_center().rounded(4)
              .border_1().border_color(t.border).bg(t.surface).text_size(10).text_color(t.foreground)
              .when(this.apiKeyBusy, (button) => button.opacity(0.5))
              .when(!this.apiKeyBusy, (button) => button.cursor_pointer().hover((s) => s.bg(t.hover))
                .on_click((_e, cx) => this.addAPIKeyModel(cx, acc.provider)))
              .child("Add model ID"))
        ))
        .when(accModels.length > 0 || this.isAPIKeyWorkerProvider(acc.provider), (el) => el.child(
          h_flex().w_full().gap(6).items_center().flex_none()
            .child(Input.new(this.settingsModelSearch).id(`settings-model-search-${acc.id}`)
              .flex_1().min_w(0).h(24).px(7).rounded(4)
              .border_1().border_color(t.border).bg(t.surface).text_size(10.5))
            .when(Boolean(search), (row) => row
              .child(div().text_size(10).text_color(t.muted).child(`${stVisibleModels.length} of ${accModels.length}`))
              .child(h_flex().id(`settings-model-clear-${acc.id}`)
                .h(24).px(7).items_center().rounded(4).text_size(10).text_color(t.muted)
                .cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground))
                .on_click((_e, cx) => {
                  this.settingsModelSearch.set_value("");
                  this.catalogPageIndex = 0;
                  this.settingsModelSearch.focus();
                  cx.notify();
                })
                .child("Clear")))
        ))
        .when(Boolean(search) && !stVisibleModels.length, (el) =>
          el.child(div().text_size(10.5).text_color(t.muted).child("No matching models. Try another name, ID, or filter.")))
        .when(stFilterOpts.length > 0, (fEl) =>
          fEl.child(
            h_flex()
              .gap(4)
              .items_center()
              .flex_wrap()
              .children(
                stFilterOpts.map((opt) =>
                  h_flex()
                    .id(`settings-mod-filter-${acc.id}-${opt.key}`)
                    .h(20)
                    .px(6)
                    .items_center()
                    .rounded(4)
                    .border_1()
                    .border_color(stActiveFilter === opt.key ? t.accent : t.border)
                    .bg(stActiveFilter === opt.key ? t.selected : t.surface)
                    .text_size(9.5)
                    .text_color(stActiveFilter === opt.key ? t.foreground : t.muted)
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) => {
                      this.settingsModelsFilter = opt.key;
                      this.catalogPageIndex = 0;
                      cx.notify();
                    })
                    .child(opt.label)
                )
              )
          )
        )
        .when(page.last > 0, (el) => el.child(this.renderCatalogPager(t, `settings-mod-${acc.id}`, page)))
        .child(
          this.nestedScrollBox(
            this.catalogScrollId(`settings-acc-mod-scroll-${acc.id}`, page),
            220,
            v_flex()
              .w_full()
              .gap(3)
              .children(
                stVisibleModels.slice(page.start, page.end).map((m, index) => {
                    const mIdx = page.start + index;
                    const enabled = !isModelDisabledInSet(disSet, acc.harness, m, m._fid);
                    const lvls = Array.isArray(m.reasoning_levels) ? m.reasoning_levels : [];
                    const disLvls = getDisabledEffortsForModel(acc.disabled_efforts, acc.harness, m, m._fid);
                    const tierBadge = modelTierBadge(acc, m, providerLabel);
                    const globNote = lookupModelNote(this.defaults?.model_notes, acc.harness, m, m._fid);
                    const noteRowKey = `glob::${acc.id}::${m._fid}`;
                    const isEditingNote = this.editingModelNoteKey === noteRowKey;
                    const noteBtn = (id, label, primary, onClick) =>
                      h_flex()
                        .id(id)
                        .h(20)
                        .px(7)
                        .items_center()
                        .rounded(4)
                        .border_1()
                        .border_color(primary ? t.solid : t.border)
                        .bg(primary ? t.solid : t.background)
                        .text_size(9.5)
                        .text_color(primary ? t.solid_foreground : t.muted)
                        .cursor_pointer()
                        .hover((s) => (primary ? s.opacity(0.88) : s.bg(t.hover).text_color(t.foreground)))
                        .on_click(onClick)
                        .child(label);
                    return v_flex()
                      .id(`settings-acc-mod-${acc.id}-${m._fid}-${mIdx}`)
                      .px(6)
                      .py(4)
                      .gap(4)
                      .rounded(4)
                      .bg(t.surface)
                      .child(
                        h_flex()
                          .gap(6)
                          .items_center()
                          .child(
                            this.renderCheckbox(
                              t,
                              `settings-chk-mod-${acc.id}-${mIdx}`,
                              enabled,
                              m._fid,
                              enabled
                                ? "Enabled globally on this account"
                                : "Disabled globally on this account (will not be offered or launched)",
                              this.busy,
                              (_e, cx) => this.toggleAccountModelGlobal(cx, acc, m._fid, !enabled)
                            )
                          )
                          .child(div().flex_1())
                          .when(Boolean(tierBadge), (e3) => e3.child(renderTierBadgeEl(tierBadge)))
                          .child(this.renderModelInfoButton(t, `settings-mod-info-${acc.id}-${mIdx}`, acc, m))
                          .child(
                            h_flex()
                              .id(`settings-mod-note-btn-${acc.id}-${mIdx}`)
                              .h(18)
                              .px(5)
                              .items_center()
                              .rounded(3)
                              .border_1()
                              .border_color(isEditingNote || globNote ? t.accent : t.border)
                              .bg(isEditingNote ? t.selected : t.background)
                              .text_size(9)
                              .text_color(isEditingNote || globNote ? t.accent : t.dim)
                              .cursor_pointer()
                              .hover((s) => s.bg(t.hover).text_color(t.foreground))
                              .tooltip(
                                globNote
                                  ? `Personal note, private from JEV: ${globNote}`
                                  : "Add a personal note, private from JEV (not used for routing)"
                              )
                              .on_click((_e, cx) =>
                                isEditingNote
                                  ? this.cancelEditModelNote(cx)
                                  : this.startEditModelNote(cx, noteRowKey, acc.harness, m._fid, globNote)
                              )
                              .child(globNote ? "✎ Note" : "+ Note")
                          )
                      )
                      .when(Boolean(globNote) && !isEditingNote, (e3) =>
                        e3.child(
                          div()
                            .pl(24)
                            .truncate()
                            .text_size(9.5)
                            .text_color(t.muted)
                            .tooltip(globNote)
                            .child(`Note: ${globNote}`)
                        )
                      )
                      .when(isEditingNote, (e3) =>
                        e3.child(
                          v_flex()
                            .pl(24)
                            .pt(2)
                            .gap(4)
                            .child(
                              Input.new(this.modelNoteInput)
                                .w_full()
                                .h(24)
                                .px(7)
                                .rounded(4)
                                .border_1()
                                .border_color(this.modelNoteFocused ? t.accent : t.input)
                                .bg(t.background)
                                .text_color(t.foreground)
                                .text_size(10.5)
                            )
                            .child(
                              h_flex()
                                .gap(4)
                                .items_center()
                                .child(
                                  noteBtn(`glob-note-save-${acc.id}-${mIdx}`, "Save", true, (_e, cx) =>
                                    this.saveGlobalModelNote(cx, false)
                                  )
                                )
                                .when(Boolean(globNote), (e4) =>
                                  e4.child(
                                    noteBtn(`glob-note-clr-${acc.id}-${mIdx}`, "Clear", false, (_e, cx) =>
                                      this.saveGlobalModelNote(cx, true)
                                    )
                                  )
                                )
                                .child(
                                  noteBtn(`glob-note-cancel-${acc.id}-${mIdx}`, "Cancel", false, (_e, cx) =>
                                    this.cancelEditModelNote(cx)
                                  )
                                )
                            )
                        )
                      )
                      .when(lvls.length > 0 && enabled, (e3) =>
                        e3.child(
                          h_flex()
                            .pl(24)
                            .gap(5)
                            .items_center()
                            .child(div().text_size(9).text_color(t.dim).child("Effort:"))
                            .child(
                              this.renderEffortChips(
                                t,
                                `settings-eff-${acc.id}-${mIdx}`,
                                lvls,
                                disLvls,
                                null,
                                this.busy,
                                (cx, lv, nextOn) => this.toggleAccountEffortGlobal(cx, acc, m._fid, lv, nextOn)
                              )
                            )
                        )
                      );
                  }),
                ),
            this.modelsScrollHandle
          )
        );
  }

  renderPoolSetup(t) {
    return v_flex().size_full().p(18).gap(12).bg(t.popover).text_color(t.foreground)
      .track_focus(this.handle)
      .on_key_down((e, cx) => {
        if (e.key === "escape" && this.overlayId) {
          closeOverlay(this.overlayId);
          cx.stop_propagation();
        }
      })
      .child(div().text_size(15).font_semibold().child(`Herdr Pool · ${this.target.label}`))
      .child(div().text_size(13).child("Herdr Pool is not installed on this machine."))
      .child(div().text_size(12).text_color(t.muted)
        .child("Install it in a remote terminal. The installer adds any missing dependencies on Ubuntu or Debian. Accounts and keys are not copied."))
      .when(Boolean(this.poolInstallError), (el) =>
        el.child(div().text_size(12).text_color(t.blocked).child(this.poolInstallError)))
      .child(h_flex().gap(8).items_center()
        .child(h_flex().id("install-remote-pool").h(30).px(12).items_center().rounded(6).bg(t.solid)
          .text_color(t.solid_foreground).text_size(12)
          .when(!this.stagingPool, (el) => el.cursor_pointer().hover((s) => s.opacity(0.88))
            .on_click((_e, cx) => this.installRemotePool(cx)))
          .child(this.stagingPool ? "Uploading installer…" : "Install Herdr Pool")));
  }

  async readKeySettings(from, to, provider, pendingIDs = new Set(), accounts = [], registration = null, warnings = new Set()) {
    const [source, destination] = await Promise.all([from, to].map(m => m === to && registration
      ? { supports_pool_modes: registration.supports_pool_modes === true,
          pool_herdr_enabled: registration.supports_herdr_switches ? true : undefined }
      : m.pool(["api-keys", provider, "list"])));
    const rows = [];
    const group = "API key settings";
    const switches = typeof source.pool_herdr_enabled === "boolean" &&
      typeof destination.pool_herdr_enabled === "boolean";
    const pausePool = switches && !source.pool_herdr_enabled && destination.pool_herdr_enabled;
    if (switches && source.pool_herdr_enabled !== destination.pool_herdr_enabled) {
      rows.push({ group, label: `${provider} · Herdr for Pool`,
        detail: `${pausePool ? "On → Off" : "Off → On"} · Affects all Pool keys on the destination, including future keys.`,
        args: ["api-keys", provider, "pool-herdr", `--enabled=${source.pool_herdr_enabled}`],
        poolAccess: provider, pausePool, requires: registration ? provider : undefined });
    }
    if (typeof source.share_models === "boolean" && destination.share_models === !source.share_models) {
      rows.push({ group, label: `${provider} · Share model selection across keys`,
        detail: `${destination.share_models} → ${source.share_models} · Compare again for individual models`,
        args: ["api-keys", provider, "share-models", `--enabled=${source.share_models}`] });
    }
    for (const scope of ["keys", "override_keys"]) {
      const override = scope === "override_keys";
      for (const key of source[scope] || []) {
        const current = destination[scope]?.find(item => item.id === key.id);
        if (!/^[a-z0-9-]+$/.test(key.id)) continue;
        const supportsModes = !override && provider !== "typesafe" &&
          (provider === GOOGLE_STUDIO || source.supports_pool_modes === true || destination.supports_pool_modes === true);
        const sourceModeAware = provider === GOOGLE_STUDIO || source.supports_pool_modes === true;
        const mode = supportsModes
          ? sourceModeAware ? apiKeyPoolMode(key) : key.allow_herdr === true ? "pool" : "off"
          : null;
        const herdrEnabled = key.allow_herdr === true;
        const paused = mode && mode !== "off" && !herdrEnabled;
        const unsupported = (paused && !switches) || (mode === "separate" && !destination.supports_pool_modes);
        if (paused && !switches) {
          warnings.add(`Update Herdr Pool on the destination to sync paused ${provider} keys. Their Herdr settings were skipped.`);
          if (!current) continue;
        } else if (unsupported) {
          warnings.add(provider === GOOGLE_STUDIO
            ? "Update Herdr Pool on the destination to sync Separate Google keys."
            : `Update Herdr Pool on the destination to sync Separate ${provider} keys.`);
          if (!current) continue; // Never create a pooled slot in place of a separate key.
        }
        if (!current) {
          const account = accounts.find(a => a.provider === provider && a.id === key.id);
          const row = createAccountRow(account, provider, key, override, source.share_models, sourceModeAware, switches);
          if (registration) row.requires = provider;
          if (mode === "pool" && pausePool) row.requiresPoolPause = provider;
          rows.push(row);
          continue;
        }
        if (current.pending) pendingIDs.add(key.id);
        const title = `${provider} · ${override ? "override " : ""}${key.id}`;
        const labels = `${current.label} → ${key.label}`;
        const add = (setting, detail, ...flags) => {
          const row = { group, label: `${title} · ${setting}`, detail: `Labels ${labels} · ${detail}`,
            args: ["api-keys", provider, "set", key.id, ...flags, ...(override ? ["--override"] : [])] };
          rows.push(row);
          return row;
        };
        if (mode && supportsModes && !sourceModeAware && current.manual_only === true && key.allow_herdr === true) {
          warnings.add(`Source ${provider} keys cannot represent Separate mode; no change was applied.`);
        } else if (mode && !unsupported && mode !== apiKeyPoolMode(current)) {
          const change = `${apiKeyPoolMode(current)} → ${mode}${paused ? " (paused)" : ""}`;
          if (destination.supports_pool_modes) {
            // Move to Separate and set its access together, before a pending key can be filled.
            const flags = mode === "separate" && switches ? [`--separate-herdr=${herdrEnabled}`] : [];
            if (typeof destination.pool_herdr_enabled === "boolean") {
              flags.push(`--expect-pool-mode=${apiKeyPoolMode(current)}`);
            }
            const row = add("Herdr mode", change, `--pool-mode=${mode}`, ...flags);
            row.keyAccess = key.id;
            if (mode === "pool" && pausePool) row.requiresPoolPause = provider;
          } else if (current.pending) {
            warnings.add(provider === GOOGLE_STUDIO
              ? "Update Herdr Pool on the destination to change access on pending Google keys."
              : `Update Herdr Pool on the destination to change access on pending ${provider} keys.`);
          } else {
            rows.push({ group, label: `${title} · Herdr`, detail: `Labels ${labels} · ${change}`,
              args: ["set", key.id, `--allow-herdr=${mode === "pool"}`] });
          }
        } else if (mode === "separate" && switches && (current.allow_herdr === true) !== herdrEnabled) {
          add("Herdr for Separate", paused ? "On → Off" : "Off → On", `--separate-herdr=${herdrEnabled}`).keyAccess = key.id;
        }
        if (typeof key.enabled === "boolean" && current.enabled === !key.enabled) {
          add(provider === "typesafe" ? "JEV" : "Hindsight", `${current.enabled} → ${key.enabled}`, `--enabled=${key.enabled}`);
        }
        // The account planner handles display labels for shared worker keys.
        if ((override || provider === "typesafe") && key.label && key.label !== current.label) {
          add("Label", "Update display name", `--label=${key.label}`);
        }
        if (key.note && key.note !== current.note) add("Note", key.note, `--note=${key.note}`);
      }
    }
    return rows;
  }

  async readSyncPlan(from, to) {
    const [source, destination] = await Promise.all([from.pool(["status"]), to.pool(["status"])]);
    const missing = (source.accounts || []).filter(a => !(destination.accounts || []).some(b =>
      a.id === b.id && a.harness === b.harness && a.provider === b.provider && a.auth_provider === b.auth_provider));
    const rows = settingsSyncPlan(source, destination);
    let warning = "";
    let savedRoutes;
    try {
      const priorities = await Promise.all([from, to].map(machine => machine.pool(["router", "models"])));
      const row = prioritySyncRow(...priorities);
      savedRoutes = priorities[1].entries;
      if (row?.warning) warning = row.warning;
      if (row?.args) rows.push(row);
    } catch {
      warning = "Could not compare Hindsight model priorities.";
    }
    const pendingIDs = new Set();
    const providers = new Set(["openrouter", GOOGLE_STUDIO]);
    const absent = new Map();
    const [src, dst] = await Promise.all([from, to].map(m =>
      m.pool(["api-keys", "providers"]).catch(() => null)));
    for (const p of src?.providers || []) {
      if (!/^custom-[a-z0-9-]{1,24}-[a-f0-9]{8}$/.test(p.id)) continue;
      const match = dst?.providers?.find(d => d.id === p.id);
      if (match || !dst?.providers) continue;
      if (!/^https?:\/\/[^\s?#@]+$/.test(p.base_url) || dst.providers.some(d => d.base_url === p.base_url)) {
        warning += ` Check provider ${p.id} on the destination.`;
        continue;
      }
      const registration = {
        group: "API providers", label: `Register ${p.label}`, detail: p.base_url,
        args: ["api-keys", "add-provider", `--sync-id=${p.id}`, `--label=${p.label}`, `--base-url=${p.base_url}`],
        registers: p.id,
        supports_pool_modes: dst.supports_pool_modes === true,
        supports_herdr_switches: dst.supports_herdr_switches === true,
      };
      rows.push(registration);
      absent.set(p.id, registration);
      providers.add(p.id);
    }
    const keyWarnings = new Set();
    const supportsCommandCode = accountProviderOptions(destination.harnesses).some(p => p.id === "commandcode");
    for (const account of missing) {
      if (!account.provider && ["codex", "agy", "kimi", "opencode", "zcode"].includes(account.harness)) {
        if (account.auth_provider && (account.auth_provider !== "commandcode" || !supportsCommandCode)) {
          keyWarnings.add("Update Herdr Pool on the destination to sync additional OpenCode account providers.");
          continue;
        }
        if ((destination.accounts || []).some(a => a.id === account.id)) {
          keyWarnings.add(`Account ${account.id} has a different provider on the destination. Skipped this account.`);
          continue;
        }
        rows.push(createAccountRow(account));
      }
    }
    // Listing TypeSafe keys migrates legacy JEV storage. Never trigger that during comparison.
    if ([source, destination].some(s => s.defaults?.jev_config?.has_typesafe_key)) {
      warning += " Skipped legacy TypeSafe storage.";
    } else {
      providers.add("typesafe");
    }
    for (const account of source.accounts || []) {
      if (account.provider && account.provider !== "typesafe" && /^[a-z][a-z0-9-]{0,47}$/.test(account.provider)) providers.add(account.provider);
    }
    const keyRows = await Promise.all([...providers].map(provider =>
      this.readKeySettings(from, to, provider, pendingIDs, source.accounts, absent.get(provider), keyWarnings).catch(() => null)));
    if (keyRows.includes(null)) warning += " Some API key settings could not be compared.";
    for (const changes of keyRows) if (changes) rows.push(...changes);
    const existingCreateIDs = new Set(rows.filter(r => r.accountID).map(r => r.accountID));
    const [srcKeys, dstKeys] = await Promise.all([from, to].map(m =>
      m.pool(["sync-api-keys", "list"]).catch(() => null)));
    if (!srcKeys || !dstKeys) {
      warning += " Update Herdr Pool on both machines to sync API keys.";
    } else {
      rows.push(...apiKeySyncRows(srcKeys, dstKeys, {
        absentProviders: new Set(absent.keys()), existingCreateIDs, settings: rows, warnings: keyWarnings,
      }));
    }
    for (const message of keyWarnings) warning += " " + message;
    return { rows, savedRoutes, missingCount: missing.filter(a => !pendingIDs.has(a.id)).length,
      missing: missing.filter(a => !pendingIDs.has(a.id) && !rows.some(r => r.accountID === a.id)).map(a => a.id), warning };
  }

  runSettingsSync(cx, from, to, apply) {
    if (this.syncBusy || this.busy || this.apiKeyBusy || from.machine === to.machine) return;
    const chosen = apply ? this.syncPreview.rows.filter(row => row.checked) : [];
    if (apply && !chosen.length) return;
    // Apply a pause before creating or moving members. Only enable the pool
    // once the selected per-key restrictions are in place.
    const phase = row => {
      if (row.registers) return 0;
      if (row.poolAccess) return row.pausePool ? 1 : 6;
      if (row.accountID) return 2;
      if (row.keyAccess) return 3;
      return row.apiKeyTransfer ? 4 : 5;
    };
    const ordered = apply ? [...chosen].sort((a, b) => phase(a) - phase(b)) : [];
    this.syncFrom = from.machine;
    this.syncTo = to.machine;
    this.syncBusy = true;
    this.syncMessage = apply ? "Checking selections…" : "Comparing settings…";
    this.syncFailed = false;
    cx.notify();
    cx.spawn(async (cx) => {
      let completed = 0;
      const checkTarget = () => {
        if (selectedMachine(spaces()) !== this.target.machine) throw new Error("Active machine changed.");
      };
      try {
        checkTarget();
        const preview = await this.readSyncPlan(from, to);
        checkTarget();
        this.syncPreview = preview;
        if (!apply) {
          this.syncMessage = preview.rows.length ? "Select settings to copy." : "No transferable differences.";
          return;
        }
        if (ordered.some(row => !preview.rows.some(next =>
          next.label === row.label && next.detail === row.detail && next.requiresPoolPause === row.requiresPoolPause &&
          next.requiresKeyAccess === row.requiresKeyAccess &&
          JSON.stringify(next.args ?? null) === JSON.stringify(row.args ?? null) &&
          JSON.stringify(next.apiKeyTransfer ?? null) === JSON.stringify(row.apiKeyTransfer ?? null)))) {
          throw new Error("Settings changed. Review the new comparison.");
        }
        const dependency = syncDependencyError(ordered);
        if (dependency) throw new Error(dependency);
        for (const row of ordered) {
          checkTarget();
          this.syncMessage = `Applying ${completed + 1} of ${ordered.length} · ${row.label}`;
          cx.notify();
          if (row.apiKeyTransfer) {
            const result = await transferAPIKey(from.machine, to.machine, row.apiKeyTransfer, { exec });
            if (result?.id !== row.apiKeyTransfer.id || (result?.updated !== true && result?.already_set !== true)) {
              throw new Error("Destination did not confirm API key sync. Check the Pool version.");
            }
          } else {
            const result = await to.pool(row.args);
            if (row.accountID && (result?.created !== true || result.id !== row.accountID)) {
              throw new Error("Destination did not confirm account creation. Check the Pool version.");
            }
          }
          completed++;
        }
        let containerWarning = "";
        if (ordered.some(row => row.needsContainers)) {
          checkTarget();
          this.syncMessage = `Updating containers on ${to.label}…`;
          cx.notify();
          try {
            await to.pool(["reconcile"]);
          } catch {
            containerWarning = " Account settings saved. Check Repair containers in Accounts.";
          }
        }
        this.syncPreview = await this.readSyncPlan(from, to);
        const pending = ordered.filter(row => {
          if (row.expectedRoutes) return !routesSaved(row.expectedRoutes, this.syncPreview.savedRoutes);
          if (row.apiKeyTransfer) {
            return this.syncPreview.rows.some(next => next.apiKeyTransfer &&
              JSON.stringify(next.apiKeyTransfer) === JSON.stringify(row.apiKeyTransfer));
          }
          return this.syncPreview.rows.some(next => next.label === row.label && next.group === row.group) ||
            (row.accountID && this.syncPreview.missing.includes(row.accountID));
        });
        this.syncFailed = pending.length > 0 || !!containerWarning;
        this.syncMessage = `${to.label} · ${completed - pending.length} of ${ordered.length} changes verified.` +
          (pending.length ? ` Still different · ${pending.map(row => row.label).join(", ")}` : "") + containerWarning;
      } catch (error) {
        this.syncFailed = true;
        this.syncPreview = null;
        if (apply && selectedMachine(spaces()) === this.target.machine) {
          this.syncPreview = await this.readSyncPlan(from, to).catch(() => null);
        }
        this.syncMessage = (apply ? `${completed} of ${ordered.length} confirmed. ${ordered[completed]?.label || "Refresh"} · ` : "") +
          String(error?.message || error).slice(0, 240);
      } finally {
        this.syncBusy = false;
        if (apply && to === this.target) {
          this.reloadSettings(cx);
          this.refreshAPIKeyConfigs(cx);
          this.refreshJevStatus(cx);
          run("usage-bar.sync");
        }
        cx.notify();
      }
    });
  }

  renderSyncTab(t, button) {
    const names = [...new Set([null, ...machines().map(m => m.name), ...spaces().map(s => s.machine ?? null)])];
    const source = this.syncFrom === undefined ? this.target.machine : this.syncFrom;
    const destination = this.syncTo === undefined ? names.find(name => name !== source) : this.syncTo;
    const endpoint = name => name === this.target.machine ? this.target : poolMachine(name);
    const from = endpoint(source);
    const to = endpoint(destination);
    const locked = Boolean(this.syncBusy || this.busy || this.apiKeyBusy);
    const reset = cx => {
      this.syncPreview = null;
      this.syncMessage = "";
      cx.notify();
    };
    const plan = this.syncPreview;
    const selected = plan?.rows.filter(row => row.checked) || [];
    const count = selected.length;
    const toggleKeyRow = (row, nextChecked) => {
      row.checked = nextChecked;
      if (!row.requiresAccount || !plan) return;
      const createRow = plan.rows.find(r => r.accountID === row.requiresAccount);
      if (!createRow) return;
      if (nextChecked && !createRow.checked) {
        createRow.checked = true;
        createRow._autoForKey = true;
      } else if (!nextChecked && createRow._autoForKey) {
        createRow.checked = false;
        createRow._autoForKey = false;
      }
    };
    const list = v_flex().id("sync-list").w_full().flex_1().min_h(0).gap(4).overflow_y_scroll();
    if (plan?.missingCount) list.child(div().py(5).text_color(t.foreground)
      .child(`${to.label} · ${plan.missingCount} missing accounts. Select Create to copy their settings.`));
    const creates = plan?.rows.filter(row => row.accountID) || [];
    if (creates.length) {
      const all = creates.every(row => row.checked);
      list.child(this.renderCheckbox(t, "sync-create-all", all, `Create all missing accounts (${creates.length})`,
        "Copies settings only. Check any required provider registration separately.", locked, (_e, cx) => {
          for (const row of creates) {
            row.checked = !all;
            row._autoForKey = false;
          }
          cx.notify();
        }));
    }
    const apiKeys = plan?.rows.filter(row => row.apiKeyTransfer) || [];
    if (apiKeys.length) {
      const allKeys = apiKeys.every(row => row.checked);
      list.child(this.renderCheckbox(t, "sync-api-keys-all", allKeys, `Sync all API keys (${apiKeys.length}) · no OAuth`,
        "Copies missing or empty API keys only (providers, ZCode/OpenCode/Kimi API keys, JEV OpenCode key). OAuth files and existing destination keys are never copied or overwritten.",
        locked, (_e, cx) => {
          const next = !allKeys;
          for (const row of apiKeys) toggleKeyRow(row, next);
          cx.notify();
        }));
    }
    if (plan?.warning) list.child(div().py(6).text_color(t.muted).child(plan.warning));
    let group;
    for (const [i, row] of (plan?.rows || []).entries()) {
      if (group !== row.group) {
        group = row.group;
        list.child(div().py(4).font_semibold().child(group));
      }
      list.child(v_flex().flex_shrink_0().bg(t.surface).rounded(5).p(4)
        .child(this.renderCheckbox(t, `sync-item-${i}`, !!row.checked, row.label.length > 95 ? row.label.slice(0, 94) + "…" : row.label, row.label, locked,
          (_e, cx) => {
            if (row.apiKeyTransfer) {
              toggleKeyRow(row, !row.checked);
            } else {
              row.checked = !row.checked;
              if (row.accountID) row._autoForKey = false;
            }
            cx.notify();
          }))
        .child(div().px(6).text_size(10.5).text_color(t.dim).child(row.detail)));
    }
    if (plan?.missing.length) list.child(div().py(6).text_color(t.dim)
      .child(`Check provider configuration on ${to.label} · ${plan.missing.join(", ")}`));
    const picker = (id, label, selected) => h_flex().w_full().flex_wrap().gap(4).items_center()
      .child(div().w(42).text_color(t.dim).child(label))
      .children(names.map((name, i) => button(`sync-${id}-${i}`, name ?? "This computer",
        name === selected, locked, (_e, cx) => {
          if (selected === name) return;
          this.syncFrom = id === "from" ? name : source;
          this.syncTo = id === "to" ? name : destination;
          reset(cx);
        })));
    const panel = v_flex().w_full().flex_1().min_h(0).gap(8).text_size(11)
      .child("One-way copy · OAuth files stay local. Opt in below to copy missing API keys.")
      .child(picker("from", "From", source))
      .child(picker("to", "To", destination));
    if (names.length < 2) return panel.child("Connect another machine in Herdr to compare settings.");
    if (!names.includes(source) || !names.includes(destination) || source === destination) {
      return panel.child("Choose two different machines.");
    }
    const blockedReason = syncDependencyError(selected);
    return panel
      .child(h_flex().w_full().gap(6).items_center()
        .child(div().flex_1().min_w(0).font_semibold().child(`${from.label} → ${to.label}`))
        .child(button("sync-reverse", "Reverse", false, locked, (_e, cx) => {
          this.syncFrom = destination;
          this.syncTo = source;
          reset(cx);
        }))
        .child(button("sync-compare", "Compare", false, locked, (_e, cx) => this.runSettingsSync(cx, from, to, false)))
        .when(!!plan?.rows.length, el => el.child(button("sync-apply", `Apply settings (${count})`, true,
          locked || !count || !!blockedReason, (_e, cx) => this.runSettingsSync(cx, from, to, true)))))
      .child(div().text_color(this.syncFailed || blockedReason ? t.blocked : t.dim)
        .child(blockedReason || this.syncMessage || "Compare to preview changes."))
      .child(list);
  }

  loadGlobalRouterStrictStatus(cx) {
    const target = this.target;
    cx?.spawn?.(async (spawnedCx) => {
      try {
        const status = await target.pool(["global-router", "status"]);
        if (this.target !== target) return;
        const strict = status?.config?.strict_jev === true;
        if (this.globalRouterStrictJev !== strict) {
          this.globalRouterStrictJev = strict;
          spawnedCx?.notify?.();
          cx?.notify?.();
        }
      } catch (_error) {
        // Older Pool versions or a disabled router leave legacy controls visible.
        if (this.target === target && this.globalRouterStrictJev !== false) {
          this.globalRouterStrictJev = false;
          spawnedCx?.notify?.();
          cx?.notify?.();
        }
      }
    });
  }

  loadGlobalRouter(cx) {
    if (this.globalRouterPanel) {
      if (this.settingsTab === "router" && selectedMachine(spaces()) === this.target.machine) {
        return this.globalRouterPanel.refresh(cx);
      }
      return Promise.resolve(false);
    }
    if (!this.globalRouterPanelLoading) {
      this.globalRouterPanelError = "";
      this.globalRouterPanelLoading = import("./global-router-panel.js")
        .then(({ GlobalRouterPanel }) => {
          const panel = new GlobalRouterPanel(this.target, {
            allowChanges: () => !this.busy && this.settingsTab === "router" &&
              selectedMachine(spaces()) === this.target.machine,
          });
          this.globalRouterPanel = panel;
          return panel;
        })
        .catch((error) => {
          this.globalRouterPanelError = String(error?.message || error);
          this.globalRouterPanelLoading = null;
          return null;
        })
        .then((panel) => {
          if (panel && this.settingsTab === "router" &&
              selectedMachine(spaces()) === this.target.machine) {
            panel.refresh(cx);
          }
          cx?.notify?.();
          return panel;
        });
    }
    return this.globalRouterPanelLoading;
  }

  renderGlobalRouterTab(t) {
    if (this.globalRouterPanelError) {
      return v_flex().id("router-tab-error").w_full().flex_1().min_h(0).p(10)
        .child(div().text_size(11).text_color(t.blocked)
          .child(`Could not load Global Router settings · ${this.globalRouterPanelError}`));
    }
    if (!this.globalRouterPanel) {
      return v_flex().id("router-tab-loading").w_full().flex_1().min_h(0).p(10)
        .child(div().text_size(11).text_color(t.muted).child("Loading Global Router…"));
    }
    return div().id("router-tab-scroll").w_full().flex_1().min_h(0).overflow_y_scroll()
      .child(v_flex().w_full().pb(8).child(this.globalRouterPanel.render(t)));
  }

  loadStoragePanel(cx) {
    if (this.storagePanel) {
      if (this.settingsTab === "storage" && selectedMachine(spaces()) === this.target.machine) {
        return this.storagePanel.refresh(cx);
      }
      return Promise.resolve(false);
    }
    if (!this.storagePanelLoading) {
      this.storagePanelError = "";
      const runLoad = async (taskCx) => {
        try {
          const { StoragePanel } = await import("./storage-panel.js");
          const panel = new StoragePanel(this.target, {
            allowChanges: () => !this.busy && this.settingsTab === "storage" &&
              selectedMachine(spaces()) === this.target.machine,
          });
          this.storagePanel = panel;
          if (this.settingsTab === "storage" && selectedMachine(spaces()) === this.target.machine) {
            panel.refresh(taskCx);
          }
          taskCx?.notify?.();
          return panel;
        } catch (error) {
          this.storagePanelError = String(error?.message || error);
          this.storagePanelLoading = null;
          taskCx?.notify?.();
          return null;
        }
      };
      this.storagePanelLoading = cx && typeof cx.spawn === "function"
        ? cx.spawn(runLoad)
        : runLoad(cx);
    }
    return this.storagePanelLoading;
  }

  renderStorageTab(t) {
    if (this.storagePanelError) {
      return v_flex().id("storage-tab-error").w_full().flex_1().min_h(0).p(10)
        .child(div().text_size(11).text_color(t.blocked)
          .child(`Could not load Storage panel · ${this.storagePanelError}`));
    }
    if (!this.storagePanel) {
      return v_flex().id("storage-tab-loading").w_full().flex_1().min_h(0).p(10)
        .child(div().text_size(11).text_color(t.muted).child("Loading Storage…"));
    }
    return div().id("storage-tab-scroll").w_full().flex_1().min_h(0).overflow_y_scroll()
      .child(v_flex().w_full().pb(8).child(this.storagePanel.render(t)));
  }

  selectSettingsTab(tabKey, cx) {
    if (this.syncBusy) return;
    this.hsPanel.cancelDrag(cx);
    this.jevRouterPanel?.cancelDrag(cx);
    this.jevCardsPanel?.cancelDrag(cx);
    this.settingsTab = tabKey;
    this.addHarnessMenu = null;
    this.proxyPickerAccountId = null;
    this.profileAccPickerId = null;
    this.profileHostPickerId = null;
    this.profileAccSearch?.set_value("");
    this.profileHostSearch?.set_value("");
    this.profileProxyPickerId = null;
    this.apiKeyProxyPickerId = null;
    this.apiKeyAddMenus = Object.create(null);
    this.apiKeyConfirmDeleteId = null;
    this.editingAPIProviderId = null;
    this.confirmDeleteAPIProviderId = null;
    if (tabKey !== "sync" && tabKey !== "credentials") this.refreshAPIKeyConfigs(cx);
    if (tabKey === "accounts") this.loadGlobalRouterStrictStatus(cx);
    if (tabKey === "hindsight") this.refreshHindsightStatus(cx, true);
    if (tabKey === "jev" || tabKey === "credentials") this.refreshJevStatus(cx);
    if (tabKey === "jev") this.refreshJevPriority(cx, "router");
    if (tabKey === "credentials") {
      this.refreshJevPriority(cx, "cards");
      this.refreshJevAliases(cx, { force: true });
    }
    if (tabKey === "router") this.loadGlobalRouter(cx);
    if (tabKey === "storage") this.loadStoragePanel(cx);
    cx.notify();
  }

  renderSettingsDialog(cx) {
    const t = theme();
    if (this.poolMissing && this.target.machine && this.settingsTab !== "sync") return this.renderPoolSetup(t);
    const oauthAccounts = this.accounts.filter((account) => !this.isAPIKeyWorkerProvider(account.provider));
    const cCount = this.containers.length;
    const cBadge = `${cCount} container${cCount === 1 ? "" : "s"}`;

    const actionBtn = (id, label, primary, disabled, onClick) =>
      h_flex()
        .id(id)
        .h(28)
        .px(11)
        .items_center()
        .rounded(6)
        .border_1()
        .border_color(primary ? t.solid : t.input)
        .bg(primary ? t.solid : t.raised)
        .text_color(primary ? t.solid_foreground : t.foreground)
        .text_size(11.5)
        .font_medium()
        .when(disabled, (el) => el.opacity(0.5))
        .when(!disabled, (el) => el.cursor_pointer().hover((s) => s.opacity(0.88)).on_click(onClick))
        .child(label);

    const renderRow = (acc) => {
      const snap = this.snapshots[acc.id];
      const status = !acc.active ? "idle" : snap?.status || "loading";
      const verificationURL = acc.harness === "agy" && status === "error" &&
        typeof snap?.verification_url === "string" && /^https:\/\/accounts\.google\.com\//i.test(snap.verification_url)
        ? snap.verification_url : "";
      const limits = primaryLimits(snap);
      const isConfirming = this.confirmDeleteId === acc.id;

      let dotColor = t.dim;
      let statusText = "loading…";
      let errorDetail = "";
      if (status === "ok" && limits) {
        const p5 = limits.five_hour?.remaining_percent;
        const pw = limits.weekly?.remaining_percent;
        const pm = limits.monthly?.remaining_percent;
        dotColor = pctColor(Math.min(p5 ?? 100, pw ?? 100, pm ?? 100), t);
        const parts = [];
        if (snap?.email) parts.push(snap.email);
        if (p5 != null) parts.push(`${bucketShortLabel(limits.five_hour, "5h")} ${p5}%`);
        if (pw != null) parts.push(`${bucketShortLabel(limits.weekly, "W")} ${pw}%`);
        if (pm != null) parts.push(`${bucketShortLabel(limits.monthly, "M")} ${pm}%`);
        if (snap?.plan_type) parts.push(accountPlanLabel(snap));
        if (commandCodeBalance(snap)) parts.push(commandCodeBalance(snap));
        statusText = parts.join(" · ");
      } else if (status === "ok" && commandCodeBalance(snap)) {
        dotColor = t.done;
        statusText = [snap.email, accountPlanLabel(snap), commandCodeBalance(snap)].filter(Boolean).join(" · ");
      } else if (status === "unauthenticated") {
        dotColor = t.working;
        statusText = "not signed in";
      } else if (status === "idle") {
        dotColor = t.dim;
        statusText = "paused (no container)";
      } else if (status === "offline" || status === "error") {
        dotColor = PROXY_COLORS.red;
        errorDetail = snap?.error || status;
        statusText = snap?.email ? `${snap.email} · ${status}` : status;
      }

      const modelInfo = this.settingsAccountModels?.get(acc.id) ?? EMPTY_MODEL_SELECTION;
      const { models: accModels } = modelInfo;
      const isModelsOpen = this.expandedAccountModelsId === acc.id;

      const mainRow = h_flex()
        .gap(8)
        .items_center()
        .w_full()
        .child(div().size(7).rounded_full().bg(dotColor).flex_none())
        .child(
          v_flex()
            .flex_1()
            .min_w(0)
            .overflow_hidden()
            .gap(2)
            .child(
              h_flex()
                .gap(6)
                .items_center()
                .child(div().text_size(12.5).font_semibold().text_color(t.foreground).flex_none().child(acc.label))
                .child(
                  div()
                    .px(5)
                    .py(1)
                    .rounded(4)
                    .bg(t.background)
                    .border_1()
                    .border_color(t.border)
                    .text_size(9.5)
                    .text_color(t.dim)
                    .flex_none()
                    .child(harnessBadgeLabel(acc.auth_provider || acc.harness))
                )
                .when(Boolean(acc.container), (el) =>
                  el.child(
                    div()
                      .px(5)
                      .py(1)
                      .rounded(4)
                      .bg(t.background)
                      .text_size(9.5)
                      .text_color(t.dim)
                      .flex_none()
                      .child(acc.container)
                  )
                )
            )
            .child(
              div()
                .text_size(10.5)
                .text_color(errorDetail ? PROXY_COLORS.red : t.muted)
                .overflow_hidden()
                .child(statusText)
            )
        )
        .child(
          h_flex()
            .gap(4)
            .items_center()
            .flex_none()
            .child(this.renderAccountProxyPicker(t, acc))
                                .when(accModels.length > 0 || this.canRefreshAccountModelCatalog(acc), (el) => el.child(this.renderModelsToggle(t, acc, modelInfo)))
            .child(
              this.renderCheckbox(
                t,
                `chk-usage-${acc.id}`,
                Boolean(acc.show_usage),
                "Usage",
                "Show live limits in the footer bar",
                this.busy,
                (_e, cx) => this.toggleAccountFlag(cx, acc, "show_usage", !acc.show_usage)
              )
            )
            .child(
              this.renderCheckbox(
                t,
                `chk-herdr-${acc.id}`,
                Boolean(acc.allow_herdr),
                "Herdr",
                "Allow Herdr orchestrator to use this account",
                this.busy,
                (_e, cx) => this.toggleAccountFlag(cx, acc, "allow_herdr", !acc.allow_herdr)
              )
            )
            .when(typeof acc.allow_jev === "boolean", (el) =>
              el.child(
                this.renderCheckbox(
                  t,
                  `chk-jev-${acc.id}`,
                  Boolean(acc.allow_jev),
                  "JEV",
                  "Allow JEV Router and Model Info to use this OpenCode account",
                  this.busy,
                  (_e, cx) => this.toggleAccountFlag(cx, acc, "allow_jev", !acc.allow_jev)
                )
              )
            )
            .when(acc.active && status === "unauthenticated", (el) =>
              el
                .child(
                  h_flex()
                    .id(`settings-signin-${acc.id}`)
                    .h(24)
                    .px(8)
                    .items_center()
                    .flex_none()
                    .rounded(5)
                    .bg(t.solid)
                    .text_color(t.solid_foreground)
                    .text_size(11)
                    .font_medium()
                    .cursor_pointer()
                    .hover((s) => s.opacity(0.88))
                    .on_click(() => this.openAuthDialog(acc))
                    .child("Sign in")
                )
                .child(
                  h_flex()
                    .id(`settings-import-${acc.id}`)
                    .h(24)
                    .px(7)
                    .items_center()
                    .flex_none()
                    .rounded(5)
                    .border_1()
                    .border_color(t.border)
                    .bg(t.raised)
                    .text_color(t.muted)
                    .text_size(11)
                    .font_medium()
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .tooltip("Import prepared OAuth file or JSON into this account")
                    .on_click(() => this.openImportDialog({ targetAccount: acc }))
                    .child("File")
                )
            )
            .when(acc.active && status !== "unauthenticated", (el) =>
              el
                .child(
                  h_flex()
                    .id(`settings-reauth-${acc.id}`)
                    .h(24)
                    .px(7)
                    .items_center()
                    .flex_none()
                    .rounded(5)
                    .border_1()
                    .border_color(status === "error" || status === "offline" ? PROXY_COLORS.red : t.border)
                    .bg(status === "error" || status === "offline" ? t.selected : t.raised)
                    .text_color(status === "error" || status === "offline" ? t.foreground : t.muted)
                    .text_size(10.5)
                    .font_medium()
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .tooltip("Sign in again / update API key or OAuth token without deleting this account")
                    .on_click(() => this.openAuthDialog(acc))
                    .child("Re-auth")
                )
                .when(status === "error" || status === "offline", (e2) =>
                  e2.child(
                    h_flex()
                      .id(`settings-reimport-${acc.id}`)
                      .h(24)
                      .px(7)
                      .items_center()
                      .flex_none()
                      .rounded(5)
                      .border_1()
                      .border_color(t.border)
                      .bg(t.raised)
                      .text_color(t.muted)
                      .text_size(10.5)
                      .font_medium()
                      .cursor_pointer()
                      .hover((s) => s.bg(t.hover).text_color(t.foreground))
                      .tooltip("Import prepared OAuth file or JSON into this account")
                      .on_click(() => this.openImportDialog({ targetAccount: acc }))
                      .child("File")
                  )
                )
            )
            .child(
              h_flex()
                .id(`settings-del-${acc.id}`)
                .h(24)
                .px(8)
                .items_center()
                .flex_none()
                .rounded(5)
                .border_1()
                .border_color(isConfirming ? t.blocked : t.border)
                .bg(isConfirming ? t.blocked : t.raised)
                .text_color(isConfirming ? t.solid_foreground : t.dim)
                .text_size(11)
                .font_medium()
                .cursor_pointer()
                .hover((s) =>
                  isConfirming ? s.opacity(0.9) : s.border_color(t.blocked).text_color(t.blocked)
                )
                .tooltip(
                  isConfirming
                    ? "Click again to permanently delete account and its OAuth tokens"
                    : "Delete account and OAuth session"
                )
                .on_click((_e, cx) => this.deleteAccount(cx, acc))
                .child(isConfirming ? "Confirm?" : "×")
            )
        );

      return v_flex()
        .id(`settings-row-${acc.id}`)
        .px(10)
        .py(8)
        .gap(6)
        .rounded(7)
        .bg(t.surface)
        .border_1()
        .border_color(errorDetail ? PROXY_COLORS.red : t.border)
        .child(mainRow)
        .when(isModelsOpen, (el) => el.child(this.renderGlobalModelEditor(t, acc, accModels, modelInfo)))
        .when(Boolean(errorDetail), (el) =>
          el.child(
            h_flex()
              .gap(6)
              .items_start()
              .px(8)
              .py(5)
              .rounded(5)
              .bg(t.background)
              .border_1()
              .border_color(t.border)
              .child(
                div()
                  .id(`settings-err-text-${acc.id}`)
                  .flex_1()
                  .min_w(0)
                  .max_h(64)
                  .overflow_hidden()
                  .text_size(10.5)
                  .text_color(PROXY_COLORS.red)
                  .tooltip(errorDetail)
                  .child(errorDetail)
              )
              .when(Boolean(verificationURL), (row) =>
                row.child(
                  h_flex()
                    .id(`settings-err-verify-${acc.id}`)
                    .px(6)
                    .py(2)
                    .rounded(4)
                    .bg(t.raised)
                    .border_1()
                    .border_color(t.input)
                    .text_size(9.5)
                    .text_color(t.foreground)
                    .flex_none()
                    .cursor_pointer()
                    .hover((s) => s.bg(t.hover))
                    .tooltip("Open Antigravity account verification in your browser")
                    .on_click((_e, cx) => cx.spawn(async () => {
                      try {
                        const result = await exec("xdg-open", [verificationURL], { timeout: 10000 });
                        if (result.code === 0) return;
                      } catch (_e) {}
                      notify({ title: "Could not open the verification link", level: "info" });
                    }))
                    .child("Verify account")
                )
              )
              .child(
                h_flex()
                  .id(`settings-err-copy-${acc.id}`)
                  .px(6)
                  .py(2)
                  .rounded(4)
                  .bg(t.surface)
                  .border_1()
                  .border_color(t.border)
                  .text_size(9.5)
                  .text_color(this.copiedErrorId === acc.id ? PROXY_COLORS.green : t.muted)
                  .flex_none()
                  .cursor_pointer()
                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                  .tooltip("Copy full error text")
                  .on_click((_e, cx) => this.copyErrorText(cx, acc.id, errorDetail))
                  .child(this.copiedErrorId === acc.id ? "Copied" : "Copy")
              )
          )
        );
    };

    const tabBtn = (tabKey, title, count) => {
      const active = this.settingsTab === tabKey;
      return h_flex()
        .id(`settings-tab-${tabKey}`)
        .h(28)
        .px(8)
        .gap(6)
        .items_center()
        .rounded(6)
        .border_1()
        .border_color(active ? t.accent : t.border)
        .bg(active ? t.selected : t.surface)
        .text_size(11.5)
        .font_medium()
        .text_color(active ? t.foreground : t.muted)
        .cursor_pointer()
        .hover((s) => s.bg(active ? t.selected : t.hover).text_color(t.foreground))
        .on_click((_e, cx) => this.selectSettingsTab(tabKey, cx))
        .child(title)
        .when(count != null, (el) => el.child(
          div()
            .px(5)
            .py(1)
            .rounded(4)
            .bg(t.background)
            .text_size(9.5)
            .text_color(t.dim)
            .child(String(count))
        ));
    };

    const renderAccountsTab = () => v_flex()
      .w_full()
      .flex_1()
      .min_h(0)
      .min_w(0)
      .overflow_hidden()
      .gap(10)
      .child(
        h_flex()
          .w_full()
          .gap(6)
          .items_center()
          .flex_wrap()
          .child(this.renderAddHarnessMenu(t, "account", (cx, harness) => this.addAccount(cx, harness)))
          .child(
            actionBtn("import-oauth-btn", "↑ Import OAuth", false, this.busy, () =>
              this.openImportDialog({ harness: "agy" })
            )
          )
          .child(
            actionBtn("reconcile-containers-btn", "↻ Repair containers", false, this.busy, (_e, cx) =>
              this.reconcileContainers(cx)
            ).tooltip(
              "Check usage-streamer health and repair broken containers without signing accounts out"
            )
          )
          .when(this.globalRouterStrictJev === true, (el) => el.child(
            div()
              .id("global-router-managed-badge")
              .h(26)
              .px(8)
              .flex_none()
              .items_center()
              .justify_center()
              .rounded(5)
              .border_1()
              .border_color(t.accent)
              .bg(t.selected)
              .text_size(10)
              .font_medium()
              .text_color(t.accent)
              .tooltip("Global Router Strict JEV is active; routing is managed in the Router tab.")
              .child("Routing managed by Global Router")
          ))
          .child(div().flex_1())
          .when(this.busy, (el) =>
            el.child(div().text_size(11).text_color(t.accent).child(this.busyLabel || "Working…"))
          )
      )
      .child(
        div()
          .id("settings-accounts-list")
          .w_full()
          .flex_1()
          .min_h(0)
          .overflow_y_scroll()
          .child(
            v_flex()
              .w_full()
              .gap(6)
              .pb(4)
              .when(oauthAccounts.length === 0, (el) =>
                el.child(
                  v_flex()
                    .w_full()
                    .items_center()
                    .justify_center()
                    .gap(4)
                    .py(28)
                    .child(div().text_size(12.5).text_color(t.muted).child("No accounts added yet"))
                    .child(
                      div()
                        .text_size(11)
                        .text_color(t.dim)
                        .child("Click + Add AGY or + Add Codex above. Containers spawn automatically.")
                    )
                )
              )
              .when(oauthAccounts.length > 0, (el) => el.children(oauthAccounts.map(renderRow)))
              .child(this.renderSharedAPIKeys(t, actionBtn))
          )
      );

    const renderProxiesTab = () => v_flex()
      .flex_1()
      .min_h(0)
      .overflow_y_scroll()
      .child(this.renderProxyPoolsSection(t));

    return v_flex()
      .id("usage-settings-dialog")
      .track_focus(this.handle)
      .on_key_down((e, cx) => {
        if (e.key === "escape") {
          if (this.addHarnessMenu || this.proxyPickerAccountId || this.profileAccPickerId || this.profileHostPickerId || this.profileProxyPickerId || this.apiKeyProxyPickerId || Object.values(this.apiKeyAddMenus).some(Boolean)) {
            this.apiKeyAddMenus = Object.create(null);
            this.proxyPickerAccountId = null;
            this.profileAccPickerId = null;
            this.profileHostPickerId = null;
            this.profileAccSearch?.set_value("");
            this.profileHostSearch?.set_value("");
            this.profileProxyPickerId = null;
            this.addHarnessMenu = null;
            this.apiKeyProxyPickerId = null;
            cx.notify();
          } else if (this.settingsTab === "storage" && this.storagePanel?.confirmDays != null) {
            this.storagePanel.confirmDays = null;
            cx.notify();
          } else if (this.settingsTab === "router" && this.globalRouterPanel?.draft) {
            if (this.globalRouterPanel.draft.picker) {
              this.globalRouterPanel.draft.picker = "";
              cx.notify();
            } else if (!this.globalRouterPanel.busy) {
              this.globalRouterPanel.dismissEditor(cx);
            }
          } else if (this.editingAPIProviderId) {
            if (!this.apiKeyBusy) this.cancelEditAPIProvider(cx);
          } else if (this.editingProxyId) {
            this.cancelEditProxy(cx);
          } else if (this.editingQuotaProjectId) {
            if (!this.apiKeyBusy) {
              this.editingQuotaProjectId = null;
              cx.notify();
            }
          } else if (this.editingAPIKeyNote) {
            if (!this.apiKeyBusy) this.cancelAPIKeyNote(cx);
          } else if (this.addingProfileHarness) {
            this.addingProfileHarness = null;
            cx.notify();
          } else if (this.confirmDeleteId || this.confirmDeleteProfileId || this.apiKeyConfirmDeleteId || this.confirmDeleteAPIProviderId) {
            this.confirmDeleteId = null;
            this.confirmDeleteProfileId = null;
            this.apiKeyConfirmDeleteId = null;
            this.confirmDeleteAPIProviderId = null;
            this.copiedErrorId = null;
            cx.notify();
          } else if (this.overlayId) {
            closeOverlay(this.overlayId);
          }
          cx.stop_propagation();
        }
      })
      .size_full()
      .overflow_hidden()
      .p(16)
      .gap(10)
      .bg(t.popover)
      .text_color(t.foreground)
      .child(
        v_flex()
          .w_full()
          .gap(8)
          .child(
            h_flex()
              .w_full()
              .items_center()
              .justify_between()
              .child(
                h_flex()
                  .gap(8)
                  .items_center()
                  .child(div().text_size(14.5).font_semibold().child(`Herdr Pool · ${this.target.label}`))
                  .child(
                    div()
                      .px(6)
                      .py(1)
                      .rounded(4)
                      .bg(t.surface)
                      .border_1()
                      .border_color(t.border)
                      .text_size(10)
                      .text_color(t.dim)
                      .child(cBadge)
                  )
              )
              .child(div().text_size(11).text_color(t.dim).child("Esc"))
          )
          .child(
            h_flex()
              .w_full()
              .gap(6)
              .items_center()
              .flex_wrap()
              .child(tabBtn("accounts", "Accounts", oauthAccounts.length))
              .child(tabBtn("sync", "Sync", "⇄"))
              .child(tabBtn("proxies", "Proxy Pools", this.proxies.length))
              .child(tabBtn("profiles", "Profiles", this.profiles.length))
              .child(tabBtn("jev", "JEV Router", this.defaults?.jev_auto_select !== false ? "ON" : "OFF"))
              .child(tabBtn("router", "Router"))
              .child(tabBtn("credentials", "Model Info"))
              .child(tabBtn("hindsight", "Hindsight", this.hsHealthOk ? "ON" : "OFF"))
              .child(tabBtn("storage", "Storage"))
          )
      )
      .when(Boolean(this.settingsError), (el) =>
        el.child(
          div()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.blocked)
            .text_size(11)
            .text_color(t.blocked)
            .child(this.settingsError)
        )
      )
      .when(this.settingsTab === "sync", (el) => el.child(this.renderSyncTab(t, actionBtn)))
      .when(this.settingsTab === "accounts", (el) => el.child(renderAccountsTab()))
      .when(this.settingsTab === "proxies", (el) => el.child(renderProxiesTab()))
      .when(this.settingsTab === "profiles", (el) => el.child(this.renderProfilesTab(t, actionBtn)))
      .when(this.settingsTab === "jev", (el) => el.child(this.renderJevTab(t, actionBtn)))
      .when(this.settingsTab === "router", (el) => el.child(this.renderGlobalRouterTab(t)))
      .when(this.settingsTab === "credentials", (el) => el.child(
        this.jevCardsPanel.observeViewport(
          v_flex().id("credentials-tab-scroll").w_full().flex_1().min_h(0).overflow_y_scroll())
          .gap(8)
          .child(this.renderJevCardsPanel(t, actionBtn))
          .child(this.renderJevCardPrioritySection(t, actionBtn))
          .child(this.renderJevAliases(t, actionBtn))
      ))
      .when(this.settingsTab === "hindsight", (el) => el.child(this.renderHindsightTab(t, actionBtn)))
      .when(this.settingsTab === "storage", (el) => el.child(this.renderStorageTab(t)))
      .child(
        h_flex()
          .pt(8)
          .border_t(1)
          .border_color(t.border)
          .items_center()
          .justify_between()
          .child(
            div()
              .text_size(10.5)
              .text_color(t.dim)
              .child(
                this.settingsTab === "sync"
                  ? "Only checked changes are applied · Review prompts and notes before copying"
                  : this.settingsTab === "hindsight"
                  ? "Router (:8787) · Hindsight (:8888 MCP / :9999 UI)"
                  : this.settingsTab === "jev"
                  ? "Set account permissions in Accounts. Choose the routing policy for each Space in Space Policy."
                  : this.settingsTab === "router"
                  ? "Global Router models apply to new requests · Strict JEV ignores legacy checkboxes"
                  : this.settingsTab === "storage"
                  ? "Cleanup skips active sessions and never touches OAuth vaults or API keys"
                  : this.settingsTab === "credentials"
                  ? "Source keys and aliases stay on this machine and are excluded from Sync."
                  : this.settingsTab === "profiles"
                  ? "Profiles live in ~/.config/herdr-pool/harnesses/ · OAuth never leaks into profiles"
                  : this.settingsTab === "proxies"
                  ? "SOCKS5 proxies for accounts & split-routed sandboxes"
                  : "Max 1 account per harness per container · Delete wipes OAuth"
              )
          )
          .child(
            actionBtn("settings-done-btn", "Done", false, false, () => {
              if (this.overlayId) closeOverlay(this.overlayId);
            })
          )
      );
  }

  renderAuthDialog(cx) {
    const t = theme();
    const name = this.account?.label || this.account?.id || "Account";
    const harnessTag = harnessBadgeLabel(this.account?.auth_provider || this.account?.harness);
    const isCallback = this.inputKind === "callback_url";
    const isApiKey = this.inputKind === "api_key";
    const isDeviceCode = this.inputKind === "device_code";

    const btn = (btnId, label, primary, onClick) =>
      h_flex()
        .id(btnId)
        .h(30)
        .px(12)
        .items_center()
        .rounded(7)
        .border_1()
        .border_color(primary ? t.solid : t.input)
        .bg(primary ? t.solid : t.raised)
        .text_color(primary ? t.solid_foreground : t.foreground)
        .text_size(12)
        .font_medium()
        .cursor_pointer()
        .hover((s) => s.opacity(0.88))
        .on_click(onClick)
        .child(label);

    const promptText =
      this.authHint ||
      (isCallback
        ? "Browser opened. Sign in with ChatGPT. After it redirects to localhost (page won't load), copy the full URL from the address bar and paste it here:"
        : isApiKey
          ? "Paste your API key below to connect this account and poll live quotas:"
          : isDeviceCode
            ? "Browser opened. Approve sign-in in your browser, then click Complete sign-in below (or paste an API key instead):"
            : "Browser opened. Sign in with your Google account, copy the authorization code, and paste it here:");

    const submitLabel = isApiKey
      ? "Save API key"
      : isCallback || isDeviceCode
        ? "Complete sign-in"
        : "Confirm code";

    const submittingTitle = isApiKey
      ? "Verifying API key…"
      : isDeviceCode
        ? "Waiting for Kimi browser approval…"
        : isCallback
          ? "Completing Codex callback…"
          : "Verifying authorization code…";

    return v_flex()
      .id("usage-auth-dialog")
      .track_focus(this.handle)
      .on_key_down((e, cx) => {
        if (e.key === "escape") {
          this.cancelAuth();
          cx.stop_propagation();
        }
      })
      .size_full()
      .p(18)
      .gap(12)
      .bg(t.popover)
      .text_color(t.foreground)
      .child(
        h_flex()
          .items_center()
          .justify_between()
          .child(
            h_flex()
              .gap(8)
              .items_center()
              .child(div().text_size(14.5).font_semibold().child(`Sign in · ${name}`))
              .child(
                div()
                  .px(6)
                  .py(1)
                  .rounded(4)
                  .bg(t.surface)
                  .border_1()
                  .border_color(t.border)
                  .text_size(10)
                  .text_color(t.dim)
                  .child(harnessTag)
              )
          )
          .child(div().text_size(11).text_color(t.dim).child("Esc"))
      )
      .when(this.authPhase === "starting", (el) =>
        el.child(
          v_flex()
            .flex_1()
            .justify_center()
            .gap(6)
            .child(div().text_size(12.5).text_color(t.foreground).child("Starting OAuth sign-in…"))
            .child(
              div()
                .text_size(11.5)
                .text_color(t.dim)
                .child("Requesting login link from the container and opening your browser.")
            )
        )
      )
      .when(this.authPhase === "awaiting_input", (el) =>
        el.child(
          v_flex()
            .flex_1()
            .gap(10)
            .child(div().text_size(12).text_color(t.muted).child(promptText))
            .when(Boolean(this.userCode), (el) =>
              el.child(
                h_flex()
                  .px(10)
                  .py(6)
                  .rounded(6)
                  .bg(t.surface)
                  .border_1()
                  .border_color(t.accent)
                  .items_center()
                  .justify_between()
                  .child(div().text_size(11).text_color(t.muted).child("Browser verification code:"))
                  .child(div().text_size(14).font_semibold().text_color(t.foreground).child(this.userCode))
              )
            )
            .child(
              Input.new(this.input)
                .h(36)
                .px(10)
                .rounded(8)
                .border_1()
                .border_color(this.inputFocused ? t.accent : t.input)
                .bg(t.background)
                .text_size(12.5)
                .text_color(t.foreground)
            )
            .when(Boolean(this.authUrl), (el) =>
              el.child(
                h_flex()
                  .gap(8)
                  .items_center()
                  .child(
                    div()
                      .id("usage-auth-open-browser")
                      .px(8)
                      .py(3)
                      .rounded(5)
                      .bg(t.surface)
                      .border_1()
                      .border_color(t.border)
                      .text_size(11)
                      .text_color(t.muted)
                      .hover((s) => s.bg(t.hover).text_color(t.foreground))
                      .cursor_pointer()
                      .on_click(() => {
                        if (this.authUrl) exec("xdg-open", [this.authUrl]).catch(() => {});
                      })
                      .child(isApiKey ? "Open API keys page" : "Open link again")
                  )
                  .child(
                    div()
                      .id("usage-auth-copy-link")
                      .px(8)
                      .py(3)
                      .rounded(5)
                      .bg(t.surface)
                      .border_1()
                      .border_color(t.border)
                      .text_size(11)
                      .text_color(this.copied ? t.done : t.muted)
                      .hover((s) => s.bg(t.hover).text_color(t.foreground))
                      .cursor_pointer()
                      .on_click((_e, cx) => this.copyAuthUrl(cx))
                      .child(this.copied ? "Copied!" : "Copy link")
                  )
              )
            )
            .when(Boolean(this.authError), (errEl) =>
              errEl.child(div().text_size(11.5).text_color(t.blocked).child(this.authError))
            )
        )
      )
      .when(this.authPhase === "submitting", (el) =>
        el.child(
          v_flex()
            .flex_1()
            .justify_center()
            .gap(6)
            .child(
              div()
                .text_size(12.5)
                .text_color(t.foreground)
                .child(submittingTitle)
            )
            .child(
              div()
                .text_size(11.5)
                .text_color(t.dim)
                .child("Saving OAuth session into the account vault and fetching initial limits.")
            )
        )
      )
      .when(this.authPhase === "error", (el) =>
        el.child(
          v_flex()
            .flex_1()
            .justify_center()
            .gap(8)
            .child(div().text_size(12.5).font_medium().text_color(t.blocked).child("Sign-in error"))
            .child(div().text_size(11.5).text_color(t.muted).child(this.authError || "Unknown error"))
        )
      )
      .child(
        h_flex()
          .pt(8)
          .border_t(1)
          .border_color(t.border)
          .gap(8)
          .items_center()
          .justify_between()
          .child(
            btn("usage-auth-import-file", "Import OAuth file…", false, () => {
              const acc = this.account;
              this.cancelAuth();
              this.openImportDialog({ targetAccount: acc });
            })
          )
          .child(
            h_flex()
              .gap(8)
              .child(btn("usage-auth-cancel", "Cancel", false, () => this.cancelAuth()))
              .when(this.authPhase === "awaiting_input", (el) =>
                el.child(
                  btn(
                    "usage-auth-submit",
                    submitLabel,
                    true,
                    (_e, cx) => this.submitAuth(cx)
                  )
                )
              )
              .when(this.authPhase === "error", (el) =>
                el.child(btn("usage-auth-retry", "Try again", true, (_e, cx) => this.startAuth(cx)))
              )
          )
      );
  }

  renderImportDialog(cx) {
    const t = theme();
    const isTarget = Boolean(this.targetAccount);
    const title = isTarget
      ? `Import OAuth · ${this.targetAccount.label || this.targetAccount.id}`
      : "Import OAuth Account";
    const expectedHint =
      this.importHarness === "commandcode"
        ? 'Use your Command Code API key or a file containing {"apiKey":"…"}.'
        : this.importHarness === "codex"
        ? "Codex file: ~/.codex/auth.json (or raw tokens JSON with access_token / refresh_token)"
        : this.importHarness === "zcode"
          ? "ZCode (Z.AI GLM): ~/.zcode/cli/config.json, {\"api_key\":\"...\"}, or raw Z.AI API key"
          : this.importHarness === "opencode"
            ? "OpenCode: ~/.local/share/opencode/auth.json (Go / Zen / BYOK) or raw OpenCode API key"
            : this.importHarness === "kimi"
              ? "Kimi Code: ~/.kimi-code/credentials/kimi-code.json (OAuth tokens) or raw sk-kimi-... API key"
              : "AGY file: ~/.gemini/antigravity-cli/antigravity-oauth-token (or raw Google token JSON)";

    const tabBtn = (harnessId, label) => {
      const selected = this.importHarness === harnessId;
      return h_flex()
        .id(`import-harness-${harnessId}`)
        .h(28)
        .px(12)
        .items_center()
        .rounded(6)
        .border_1()
        .border_color(selected ? t.accent : t.border)
        .bg(selected ? t.selected : t.surface)
        .text_color(selected ? t.foreground : t.muted)
        .text_size(12)
        .font_medium()
        .cursor_pointer()
        .hover((s) => s.bg(selected ? t.selected : t.hover).text_color(t.foreground))
        .on_click((_e, cx) => {
          if (this.importBusy) return;
          if (this.importHarness !== harnessId) {
            this.keyInput.set_value("");
            this.jsonInput.set_value("");
            this.pathInput.set_value("");
          }
          this.importHarness = harnessId;
          this.importError = "";
          cx.notify();
        })
        .child(label);
    };

    const btn = (btnId, label, primary, disabled, onClick) =>
      h_flex()
        .id(btnId)
        .h(30)
        .px(12)
        .items_center()
        .rounded(7)
        .border_1()
        .border_color(primary ? t.solid : t.input)
        .bg(primary ? t.solid : t.raised)
        .text_color(primary ? t.solid_foreground : t.foreground)
        .text_size(12)
        .font_medium()
        .when(disabled, (el) => el.opacity(0.5))
        .when(!disabled, (el) => el.cursor_pointer().hover((s) => s.opacity(0.88)).on_click(onClick))
        .child(label);

    return v_flex()
      .id("usage-import-dialog")
      .track_focus(this.handle)
      .on_key_down((e, cx) => {
        if (e.key === "escape") {
          if (this.overlayId) closeOverlay(this.overlayId);
          cx.stop_propagation();
        }
      })
      .size_full()
      .p(16)
      .gap(11)
      .bg(t.popover)
      .text_color(t.foreground)
      .child(
        h_flex()
          .items_center()
          .justify_between()
          .child(
            h_flex()
              .gap(8)
              .items_center()
              .child(div().text_size(14.5).font_semibold().child(title))
              .when(isTarget, (el) =>
                el.child(
                  div()
                    .px(6)
                    .py(1)
                    .rounded(4)
                    .bg(t.surface)
                    .border_1()
                    .border_color(t.border)
                    .text_size(10)
                    .text_color(t.dim)
                    .child(harnessBadgeLabel(this.importHarness))
                )
              )
          )
          .child(div().text_size(11).text_color(t.dim).child("Esc"))
      )
      .when(!isTarget, (el) =>
        el.child(
          h_flex()
            .gap(6)
            .items_center()
            .flex_wrap()
            .child(div().text_size(11.5).text_color(t.muted).child("Provider"))
            .children(
              accountProviderOptions(this.harnesses).map((h) =>
                tabBtn(h.id, harnessDisplayName(h.id))
              )
            )
        )
      )
      .child(div().text_size(11).text_color(t.dim).child(expectedHint))
      .child(
        v_flex()
          .gap(6)
          .child(div().text_size(11.5).font_medium().text_color(t.muted).child("1. Load from prepared file"))
          .child(
            h_flex()
              .gap(8)
              .items_center()
              .child(
                btn("import-choose-file", "Choose file…", false, this.importBusy, (_e, cx) =>
                  this.chooseOAuthFile(cx)
                )
              )
              .child(
                Input.new(this.pathInput)
                  .flex_1()
                  .h(30)
                  .px(10)
                  .rounded(6)
                  .border_1()
                  .border_color(this.pathFocused ? t.accent : t.input)
                  .bg(t.background)
                  .text_size(12)
                  .text_color(t.foreground)
              )
          )
      )
      .child(
        v_flex()
          .flex_1()
          .gap(6)
          .child(
            h_flex()
              .items_center()
              .justify_between()
              .child(div().text_size(11.5).font_medium().text_color(t.muted).child(this.importHarness === "commandcode" ? "2. Or paste your Command Code API key" : "2. Or paste OAuth JSON content"))
              .child(
                div()
                  .id("import-paste-clipboard")
                  .px(8)
                  .py(2)
                  .rounded(5)
                  .bg(t.surface)
                  .border_1()
                  .border_color(t.border)
                  .text_size(10.5)
                  .text_color(t.muted)
                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                  .cursor_pointer()
                  .on_click((_e, cx) => this.pasteClipboardToImport(cx))
                  .child("Paste from clipboard")
              )
          )
          .child(
            (this.importHarness === "commandcode" ? Input.new(this.keyInput).h(36) : Textarea.new(this.jsonInput).flex_1())
              .p(8)
              .rounded(7)
              .border_1()
              .border_color(this.jsonFocused ? t.accent : t.input)
              .bg(t.background)
              .text_size(11.5)
              .text_color(t.foreground)
          )
      )
      .when(Boolean(this.importError), (el) =>
        el.child(
          div()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.blocked)
            .text_size(11)
            .text_color(t.blocked)
            .child(this.importError)
        )
      )
      .child(
        h_flex()
          .pt(8)
          .border_t(1)
          .border_color(t.border)
          .items_center()
          .justify_between()
          .child(
            div()
              .text_size(10.5)
              .text_color(t.dim)
              .child(this.importBusy ? "Importing & reconciling container…" : "Saved as 0600 inside isolated vault")
          )
          .child(
            h_flex()
              .gap(8)
              .child(
                btn("import-cancel-btn", "Cancel", false, this.importBusy, () => {
                  if (this.overlayId) closeOverlay(this.overlayId);
                })
              )
              .child(
                btn(
                  "import-submit-btn",
                  this.importBusy ? "Importing…" : "Import & Connect",
                  true,
                  this.importBusy,
                  (_e, cx) => this.submitImport(cx)
                )
              )
          )
      );
  }

  renderPopupBucket(t, label, bucket) {
    if (!bucket) return null;
    const pct = bucket.remaining_percent ?? Math.round(clamp01(bucket.remaining_fraction) * 100);
    const color = pctColor(pct, t);
    const reset = formatReset(bucket.reset_time);

    return v_flex()
      .gap(4)
      .child(
        h_flex()
          .items_center()
          .justify_between()
          .child(div().text_size(11.5).text_color(t.muted).child(label))
          .child(
            h_flex()
              .gap(8)
              .items_center()
              .when(Boolean(reset), (el) =>
                el.child(div().text_size(10.5).text_color(t.dim).child(`resets: ${reset}`))
              )
              .child(div().text_size(12).font_semibold().text_color(color).child(`${pct}%`))
          )
      )
      .child(miniBar(bucket.remaining_fraction, 346, 6, color, t.border));
  }

  renderPopupModelRow(t, m, idx, disabledSet) {
    const id = String(m?.id || "");
    const harness = String(this.account?.harness || this.snapshot?.harness || "");
    const fid = formatPoolModelId(harness, m);
    const decisionOnly = isDecisionModel(m);
    const enabled = !decisionOnly && !isModelDisabledInSet(disabledSet, harness, m, fid);
    const name = String(m?.name || id);
    const showId = Boolean(id) && id.toLowerCase() !== name.toLowerCase();
    const isFree = m?.is_free === true;
    const tierBadge = modelTierBadge({ harness, provider: this.account?.provider }, m);
    const costShort = !isFree ? formatModelCostShort(m) : "";
    const ctxShort = m?.context_window > 0 ? formatContextTokens(m.context_window) : "";
    const lvls = !decisionOnly && Array.isArray(m?.reasoning_levels) ? m.reasoning_levels : [];
    const disLvls = getDisabledEffortsForModel(this.account?.disabled_efforts, harness, m, fid);
    const copied = this.copiedModelId === id && Boolean(id);
    const tip = formatModelTooltip(m);

    return h_flex()
      .id(`popup-model-row-${idx}-${id}`)
      .w_full()
      .min_w(0)
      .px(8)
      .py(5)
      .gap(8)
      .items_center()
      .justify_between()
      .rounded(5)
      .bg(t.popover)
      .border_1()
      .border_color(copied ? t.accent : t.border)
      .when(!decisionOnly && !enabled, (el) => el.opacity(0.55))
      .hover((s) => s.bg(t.hover))
      .cursor_pointer()
      .tooltip(tip)
      .on_click((_e, cx) => this.copyModelId(cx, id))
      .when(!decisionOnly && Boolean(this.account?.id), (el) =>
        el.child(
          h_flex()
            .id(`popup-model-chk-${idx}-${id}`)
            .size(15)
            .flex_none()
            .items_center()
            .justify_center()
            .rounded(3)
            .border_1()
            .border_color(enabled ? t.accent : t.border)
            .bg(enabled ? t.accent : t.background)
            .text_size(10)
            .font_semibold()
            .text_color(t.solid_foreground)
            .cursor_pointer()
            .tooltip(enabled ? "Global: enabled on this account (click to disable)" : "Global: disabled on this account (click to enable)")
            .on_click((_e, cx) => {
              cx.stop_propagation();
              this.togglePopupModelGlobal(cx, fid, !enabled);
            })
            .child(enabled ? "✓" : "")
        )
      )
      .child(
        v_flex()
          .flex_1()
          .min_w(0)
          .gap(1)
          .child(
            div()
              .w_full()
              .truncate()
              .text_size(11)
              .font_medium()
              .text_color(copied ? t.accent : t.foreground)
              .child(copied ? `Copied: ${id}` : name)
          )
          .when(showId && !copied, (el) =>
            el.child(
              div()
                .w_full()
                .truncate()
                .text_size(9.5)
                .text_color(t.dim)
                .child(id)
            )
          )
          .when(lvls.length > 0 && !copied, (el) =>
            el.child(
              h_flex()
                .pt(2)
                .child(
                  this.renderEffortChips(
                    t,
                    `popup-eff-${idx}-${id}`,
                    lvls,
                    disLvls,
                    null,
                    this.popupBusy || !enabled,
                    (cx, lv, nextOn) => this.togglePopupEffortGlobal(cx, fid, lv, nextOn)
                  )
                )
            )
          )
      )
      .child(
        h_flex()
          .gap(4)
          .items_center()
          .flex_none()
          .when(decisionOnly, (el) =>
            el.child(
              div()
                .px(5)
                .py(1)
                .rounded(4)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .text_size(9)
                .text_color(t.accent)
                .child("ROUTER")
            )
          )
          .when(Boolean(tierBadge), (el) => el.child(renderTierBadgeEl(tierBadge)))
          .when(!isFree && Boolean(costShort), (el) =>
            el.child(
              div()
                .px(5)
                .py(1)
                .rounded(4)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .text_size(9.5)
                .text_color(t.muted)
                .child(costShort)
            )
          )
          .when(Boolean(m?.cost_note), (el) =>
            el.child(
              div()
                .px(4)
                .py(1)
                .rounded(4)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .text_size(9)
                .text_color(t.working)
                .child(m.cost_note)
            )
          )
          .when(Boolean(ctxShort), (el) =>
            el.child(
              div()
                .px(4)
                .py(1)
                .rounded(4)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .text_size(9)
                .text_color(t.dim)
                .child(ctxShort)
            )
          )
          .child(
            this.renderModelInfoButton(t, `popup-model-info-${idx}-${id}`, this.account, m, { harness })
          )
      );
  }

  renderPopupModels(t, snap) {
    const harness = String(this.account?.harness || snap?.harness || "");
    const source = { harness, provider: this.account?.provider };
    const allModels = catalogModelsForAccount(this.account, snap);
    const disabledSet = globalDisabledModelSet(this.account, allModels);
    const disabledCount = allModels.filter((m) => isModelDisabledInSet(disabledSet, harness, m, m._fid)).length;
    const filterOpts = modelFilterOptions(source, allModels);
    const filter = filterOpts.some((o) => o.key === this.popupModelsFilter) ? this.popupModelsFilter : "all";
    const visible = filterModelsByKey(source, allModels, filter);

    if (allModels.length === 0) {
      return v_flex()
        .flex_1()
        .min_h(0)
        .gap(6)
        .p(10)
        .rounded(6)
        .bg(t.surface)
        .border_1()
        .border_color(t.border)
        .child(
          div()
            .text_size(11.5)
            .font_medium()
            .text_color(snap?.models_error ? t.blocked : t.dim)
            .child(
              snap?.models_error
                ? "Could not load models"
                : this.refreshing
                  ? "Loading available models…"
                  : "No models reported yet"
            )
        )
        .when(Boolean(snap?.models_error), (el) =>
          el.child(div().text_size(10.5).text_color(t.muted).child(snap.models_error))
        )
        .when(canRefreshAccountModels(this.account), (el) =>
          el.child(h_flex().child(this.renderAccountModelRefresh(t, "popup-mod-refresh", this.account)))
        );
    }

    // Group models preserving their original order
    const grouped = [];
    const byGroup = new Map();
    for (const m of visible) {
      const g = String(m?.group || "").trim();
      if (!byGroup.has(g)) {
        const entry = { title: g, items: [] };
        byGroup.set(g, entry);
        grouped.push(entry);
      }
      byGroup.get(g).items.push(m);
    }
    const showGroupHeaders = grouped.length > 1 || (grouped.length === 1 && Boolean(grouped[0].title));
    const page = this.catalogPage(visible.length);
    let offset = 0;
    const pageGroups = grouped.flatMap((group, index) => {
      const start = offset;
      offset += group.items.length;
      if (start >= page.end || offset <= page.start) return [];
      return [{ ...group, index, visibleItems: group.items.slice(Math.max(0, page.start - start), page.end - start) }];
    });

    const filterPill = (id, label) => {
      const active = filter === id;
      return h_flex()
        .id(`popup-models-filter-${id}`)
        .h(22)
        .px(8)
        .items_center()
        .rounded(5)
        .border_1()
        .border_color(active ? t.accent : t.border)
        .bg(active ? t.selected : t.surface)
        .text_size(10)
        .font_medium()
        .text_color(active ? t.foreground : t.muted)
        .cursor_pointer()
        .hover((s) => s.bg(t.hover).text_color(t.foreground))
        .on_click((_e, cx) => {
          this.popupModelsFilter = id;
          this.catalogPageIndex = 0;
          cx.notify();
        })
        .child(label);
    };

    let rowIdx = page.start;
    return v_flex()
      .flex_1()
      .min_h(0)
      .gap(6)
      .when(filterOpts.length > 0 || disabledCount > 0 || canRefreshAccountModels(this.account), (el) =>
        el.child(
          h_flex()
            .gap(4)
            .items_center()
            .flex_wrap()
            .when(filterOpts.length > 0, (e2) =>
              e2.children(filterOpts.map((opt) => filterPill(opt.key, opt.label)))
            )
            .child(div().flex_1())
            .when(canRefreshAccountModels(this.account), (e2) =>
              e2.child(this.renderAccountModelRefresh(t, "popup-mod-refresh", this.account))
            )
            .when(disabledCount > 0, (e2) =>
              e2.child(
                h_flex()
                  .id("popup-models-enable-all")
                  .h(22)
                  .px(7)
                  .items_center()
                  .rounded(5)
                  .border_1()
                  .border_color(t.border)
                  .bg(t.surface)
                  .text_size(9.5)
                  .text_color(t.accent)
                  .cursor_pointer()
                  .hover((s) => s.bg(t.hover))
                  .on_click((_e, cx) => this.enableAllPopupModelsGlobal(cx))
                  .child(`Enable all (${disabledCount} off)`)
              )
            )
        )
      )
      .when(page.last > 0, (el) => el.child(this.renderCatalogPager(t, "popup-models", page)))
      .child(
        v_flex()
          .id(this.catalogScrollId("usage-popup-models-scroll", page))
          .flex_1()
          .min_h(0)
          .overflow_y_scroll()
          .gap(8)
          .children(
            pageGroups.map((grp) =>
              v_flex()
                .id(`popup-model-group-${grp.index}`)
                .gap(4)
                .p(8)
                .rounded(6)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .when(showGroupHeaders, (el) =>
                  el.child(
                    h_flex()
                      .items_center()
                      .justify_between()
                      .pb(2)
                      .child(div().text_size(10.5).font_semibold().text_color(t.foreground).child(grp.title || "Models"))
                      .child(div().text_size(9.5).text_color(t.dim).child(`${grp.items.length}`))
                  )
                )
                .children(grp.visibleItems.map((m) => this.renderPopupModelRow(t, m, rowIdx++, disabledSet)))
            )
          )
      );
  }

  renderPopup(cx) {
    const t = theme();
    const snap = this.snapshot ?? {};
    const status = snap.status || "loading";
    const name = this.account?.label || snap.account_name || "Account";
    const provider = snap.provider || this.account?.harness || "";
    const containerName = this.account?.container || "";

    const groups = extractSnapshotGroups(snap, this.account?.harness);
    const modelsCount = catalogModelsForAccount(this.account, snap).length;
    const activeTab = status === "ok" ? (this.popupTab || "limits") : "limits";

    const popupTabBtn = (id, label) => {
      const active = activeTab === id;
      return h_flex()
        .id(`usage-popup-tab-${id}`)
        .flex_1()
        .h(26)
        .px(8)
        .items_center()
        .justify_center()
        .rounded(5)
        .border_1()
        .border_color(active ? t.accent : t.border)
        .bg(active ? t.selected : t.surface)
        .text_size(11)
        .font_medium()
        .text_color(active ? t.foreground : t.muted)
        .cursor_pointer()
        .hover((s) => s.bg(t.hover).text_color(t.foreground))
        .on_click((_e, cx) => {
          this.popupTab = id;
          cx.notify();
        })
        .child(label);
    };

    return v_flex()
      .size_full()
      .bg(t.popover)
      .p(14)
      .gap(10)
      .text_color(t.foreground)
      .child(
        v_flex()
          .gap(3)
          .child(
            h_flex()
              .items_center()
              .justify_between()
              .child(
                h_flex()
                  .gap(6)
                  .items_center()
                  .child(div().text_size(13.5).font_semibold().child(name))
                  .child(
                    div()
                      .px(6)
                      .py(1)
                      .rounded(4)
                      .bg(t.surface)
                      .border_1()
                      .border_color(t.border)
                      .text_size(10)
                      .text_color(t.dim)
                      .child(provider)
                  )
                  .when(Boolean(snap.plan_type), (el) =>
                    el.child(
                      div()
                        .px(6)
                        .py(1)
                        .rounded(4)
                        .bg(t.surface)
                        .border_1()
                        .border_color(t.border)
                        .text_size(10)
                        .text_color(t.accent)
                        .child(accountPlanLabel(snap))
                    )
                  )
              )
              .child(
                div()
                  .id("usage-popup-close")
                  .px(6)
                  .py(2)
                  .rounded(4)
                  .text_size(12)
                  .text_color(t.dim)
                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                  .cursor_pointer()
                  .on_click(() => {
                    if (this.overlayId) closeOverlay(this.overlayId);
                  })
                  .child("×")
              )
          )
          .when(Boolean(snap.email), (el) =>
            el.child(div().text_size(11.5).text_color(t.muted).child(snap.email))
          )
      )
      .when(status === "ok", (el) =>
        el.child(
          h_flex()
            .w_full()
            .gap(6)
            .child(popupTabBtn("limits", "Limits"))
            .child(popupTabBtn("models", modelsCount > 0 ? `Models (${modelsCount})` : "Models"))
        )
      )
      .when(status === "ok" && activeTab === "limits" && Boolean(commandCodeBalance(snap)), (el) =>
        el.child(div().text_size(12).text_color(t.muted).child(commandCodeBalance(snap)))
      )
      .when(status === "ok" && activeTab === "limits" && groups.length > 0, (el) =>
        el.child(
          v_flex()
            .id("usage-popup-limits-scroll")
            .flex_1()
            .min_h(0)
            .overflow_y_scroll()
            .gap(10)
            .children(
              groups.map((grp) =>
                v_flex()
                  .gap(8)
                  .p(10)
                  .rounded(6)
                  .bg(t.surface)
                  .border_1()
                  .border_color(t.border)
                  .child(div().text_size(11).font_semibold().text_color(t.foreground).child(grp.title))
                  .children(
                    grp.buckets.map((bucket) =>
                      this.renderPopupBucket(t, bucketLongLabel(bucket, bucket.window || "Limit"), bucket)
                    )
                  )
              )
            )
        )
      )
      .when(status === "ok" && activeTab === "models", (el) =>
        el.child(this.renderPopupModels(t, snap))
      )
      .when(status === "unauthenticated", (el) =>
        el.child(
          v_flex()
            .gap(10)
            .p(12)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.border)
            .child(div().text_size(12).font_medium().text_color(t.working).child("Not signed in"))
            .child(
              div()
                .text_size(11)
                .text_color(t.muted)
                .child(this.account?.auth_provider === "commandcode"
                  ? "Sign in with your Command Code API key. It stays in this account’s vault."
                  : "Sign in through your browser; OAuth tokens persist in this account's vault.")
            )
            .child(
              h_flex()
                .id("usage-popup-signin")
                .h(30)
                .px(12)
                .items_center()
                .justify_center()
                .rounded(6)
                .bg(t.solid)
                .text_color(t.solid_foreground)
                .text_size(12)
                .font_medium()
                .cursor_pointer()
                .hover((s) => s.opacity(0.88))
                .on_click(() => {
                  const acc = this.account;
                  if (this.overlayId) closeOverlay(this.overlayId);
                  this.openAuthDialog(acc);
                })
                .child(this.account?.auth_provider === "commandcode" ? "Sign in with API key" : "Sign in in browser")
            )
        )
      )
      .when(status !== "ok" && status !== "unauthenticated", (el) =>
        el.child(
          v_flex()
            .gap(6)
            .p(10)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.border)
            .child(
              div()
                .text_size(12)
                .font_medium()
                .text_color(status === "loading" ? t.dim : t.blocked)
                .child(status === "loading" ? "Loading limits…" : `Status: ${status}`)
            )
            .when(Boolean(snap.error), (eEl) =>
              eEl.child(
                div()
                  .id("usage-popup-error-scroll")
                  .max_h(100)
                  .overflow_y_scroll()
                  .text_size(11)
                  .text_color(t.muted)
                  .child(snap.error)
              )
            )
        )
      )
      .when(status !== "ok" || (activeTab === "limits" && groups.length === 0), (el) => el.child(div().flex_1()))
      .child(
        (() => {
          const proxyMeta = this.account?.proxy_id
            ? ["Proxy", proxyCountryLabel(this.account.proxy_country),
                this.account.proxy_exit_ip || this.account.proxy_host || this.account.proxy_id,
                this.account.proxy_ping_ms ? `(${this.account.proxy_ping_ms} ms)` : ""].filter(Boolean).join(" ")
            : "";
          const footerMeta = [
            containerName,
            this.account?.allow_herdr ? "Herdr ON" : "Herdr OFF",
            snap.updated_at ? formatClock(snap.updated_at) : "",
          ]
            .filter(Boolean)
            .join(" · ");
          return v_flex()
            .w_full()
            .min_w(0)
            .flex_shrink_0()
            .gap(4)
            .pt(6)
            .border_t(1)
            .border_color(t.border)
            .when(Boolean(proxyMeta), (el) => el.child(
              div().w_full().text_size(10.5).text_color(t.foreground).child(proxyMeta)
            ))
            .child(
              h_flex()
                .w_full()
                .min_w(0)
                .gap(8)
                .items_center()
                .justify_between()
                .child(
                  div()
                    .flex_1()
                    .min_w(0)
                    .text_size(10.5)
                    .text_color(t.dim)
                    .tooltip(footerMeta)
                    .child(footerMeta)
                )
                .child(
                  h_flex()
                    .gap(6)
                    .items_center()
                    .flex_none()
                    .when(Boolean(this.account?.harness && this.account?.id), (el) =>
                      el.child(
                        h_flex()
                          .id("usage-popup-launch-orch")
                          .flex_none()
                          .px(8)
                          .py(3)
                          .rounded(5)
                          .bg(t.solid)
                          .text_size(11)
                          .font_medium()
                          .text_color(t.solid_foreground)
                          .hover((s) => s.opacity(0.88))
                          .cursor_pointer()
                          .tooltip(`Launch sandboxed ${harnessBadgeLabel(this.account?.harness)} Orchestrator using ${name} in active Space`)
                          .on_click(() => this.openOrchestratorInTab(this.account.harness, this.account.id, name))
                          .child("⚡ Orchestrator")
                      )
                    )
                    .when(Boolean(
                      this.account?.id &&
                      this.account?.harness === "zcode" &&
                      !this.account?.provider &&
                      !this.account?.auth_provider
                    ), (el) =>
                      el.child(
                        h_flex()
                          .id("usage-popup-launch-opencode-orch")
                          .flex_none()
                          .px(8)
                          .py(3)
                          .rounded(5)
                          .bg(t.surface)
                          .border_1()
                          .border_color(t.border)
                          .text_size(11)
                          .font_medium()
                          .text_color(t.foreground)
                          .hover((s) => s.bg(t.hover))
                          .cursor_pointer()
                          .tooltip(`Launch sandboxed OPENCODE Orchestrator using ${name} in active Space`)
                          .on_click(() => this.openOrchestratorInTab("opencode", this.account.id, name))
                          .child("⚡ OpenCode")
                      )
                    )
                    .child(
                      h_flex()
                        .id("usage-popup-refresh")
                        .flex_none()
                        .px(8)
                        .py(3)
                        .rounded(5)
                        .bg(t.surface)
                        .border_1()
                        .border_color(t.border)
                        .text_size(11)
                        .text_color(this.refreshing ? t.accent : t.foreground)
                        .hover((s) => s.bg(t.hover))
                        .cursor_pointer()
                        .on_click((_e, cx) => this.refreshPopup(cx, true))
                        .child(this.refreshing ? "Refreshing…" : "Refresh now")
                    )
                )
            );
        })()
      );
  }

  // One labelled value in a compact metric row. Values wrap instead of
  // clipping; "?" is dimmed but 0 is shown as a real value.
  renderModelInfoCell(t, id, label, value, hint = "") {
    const text = modelInfoOrUnknown(value);
    return v_flex()
      .id(id)
      .flex_1()
      .min_w(0)
      .gap(1)
      .when(Boolean(hint), (el) => el.tooltip(hint))
      .child(div().text_size(10).text_color(t.dim).child(label))
      .child(div().w_full().min_w(0).text_size(12).font_medium()
        .text_color(text === "?" ? t.dim : t.foreground).child(text));
  }

  renderModelInfoSection(t, id, title, extra = null) {
    return v_flex()
      .id(id)
      .flex_none()
      .w_full()
      .min_w(0)
      .gap(6)
      .px(10)
      .py(8)
      .rounded(6)
      .bg(t.surface)
      .border_1()
      .border_color(t.border)
      .child(
        h_flex().w_full().min_w(0).items_center().justify_between().gap(8)
          .child(div().flex_none().text_size(11).font_semibold().text_color(t.foreground).child(title))
          .when(Boolean(extra), (el) => el.child(extra))
      );
  }

  renderModelInfoChip(t, option, fixed) {
    const selected = this.miSelectedOption === option._id;
    const auto = option.effort === "";
    const isFixed = Boolean(fixed) && (auto || String(option.effort).trim().toLowerCase() === fixed);
    const label = isFixed ? `${fixed} · fixed` : modelInfoEffortLabel(option.effort);
    return h_flex()
      .id(`model-info-option-${option._id}`)
      .flex_none()
      .h(24)
      .px(10)
      .items_center()
      .rounded(12)
      .border_1()
      .border_color(selected ? t.accent : t.border)
      .bg(selected ? t.selected : t.background)
      .text_size(11.5)
      .when(selected, (el) => el.font_medium())
      .when(auto && !selected, (el) => el.italic())
      .text_color(selected ? t.accent : t.foreground)
      .cursor_pointer()
      .hover((s) => s.bg(t.hover))
      .tooltip(modelInfoEffortHint(option.effort, fixed))
      .on_click((_e, cx) => this.selectModelInfoOption(cx, option._id))
      .child(label);
  }

  renderModelInfoSourceLine(t, source) {
    const published = source.published ?? [];
    const hasReferenceMetrics = (item) => source.id === "aa" ? Boolean(item.aa5)
      : ["code", "agent", "reason", "follow"].some((key) => Boolean(item.base[key]));
    const visiblePublished = published.filter(hasReferenceMetrics);
    const showReferenceStatus = source.status === "missing" && visiblePublished.length > 0;
    const color = showReferenceStatus || source.status === "partial" || source.status === "stale" ? t.working
      : source.status === "full" ? t.done
        : source.status === "missing" ? t.blocked : t.dim;
    const checked = formatAgo(source.checked);
    const next = formatUntil(source.next_check);
    const facts = [
      checked ? `checked ${checked}` : "",
      next ? (next === "due" ? "next check due" : `next check in ${next}`) : "",
      source.alias ? `alias · ${source.alias}` : "",
      source.configured ? "" : "not configured · add key in Model Info",
    ].filter(Boolean).join(" · ");
    const reasons = {
      release_mismatch: "Catalog and benchmark dates differ",
      creator_mismatch: "Creator could not be matched",
      no_scores: "No source scores were reported for this match",
      no_matching_effort: "No source score was reported for the selected effort",
      not_listed: "This ID has no listed benchmark entry",
      no_release: "No release was reported for this match",
      no_effort: "No explicit effort on this route",
      no_reference: "No verified public reference is available",
      private_model: "No verified public match was found",
      rolling_id: "No confirmed current release for this rolling ID",
      conflicting_releases: "Multiple public releases match this name; JEV could not disambiguate them.",
      no_candidate: "No public model candidate was reported for this ID.",
      match_failed: "JEV could not verify the match. A retry is scheduled.",
      match_declined: "JEV could not confirm a public match for this ID.",
      unverified: "This match is unverified",
    };
    const selected = this.selectedModelInfoOption();
    const effortOrder = ["minimal", "low", "medium", "high", "xhigh", "max", "off"];
    const aaEfforts = new Set(source.id === "aa" ? source.available_efforts : []);
    if (source.id === "aa") {
      for (const option of this.miCard?.options ?? []) {
        const effort = String(option.effort || "").trim().toLowerCase();
        if (!option.manual.includes("aa5") && option.aa5 != null && Number.isFinite(Number(option.aa5)) && option.aa5 !== "" && effortOrder.includes(effort)) aaEfforts.add(effort);
      }
    }
    const selectedHasScore = selected && !selected.manual.includes("aa5") && selected.aa5 != null && selected.aa5 !== "" && Number.isFinite(Number(selected.aa5));
    const coveredEfforts = effortOrder.filter((effort) => aaEfforts.has(effort));
    const effortExplanation = coveredEfforts.length && !(source.id === "aa" && selectedHasScore)
      ? `${source.id === "aa" ? "AA scores" : "Scores"} available for ${coveredEfforts.join(", ")}${coveredEfforts.length === 1 ? " effort" : " efforts"}.` : "";
    const reasonExplanation = source.reason === "not_listed" && published?.length ? ""
      : source.reason === "no_matching_effort"
      ? source.id !== "aa" || selectedHasScore ? "" : effortExplanation || reasons[source.reason]
      : reasons[source.reason];
    const explanation = reasonExplanation || effortExplanation;
    const detail = [explanation, source.source_release ? `source release ${source.source_release}` : ""].filter(Boolean).join(" · ");
    const metricText = (score) => `${score.estimated ? "~" : ""}${score.value}${score.sensitive ? "*" : ""}`;
    const referenceLines = visiblePublished.map((item) => {
      const metrics = source.id === "aa"
        ? item.aa5 ? [`AA5 ${metricText(item.aa5)}`] : []
        : ["code", "agent", "reason", "follow"].filter((key) => item.base[key]).map((key) => `${key} ${metricText(item.base[key])}`);
      const effort = source.id === "aa" ? ` · ${item.effort ?? "effort unspecified"}` : "";
      return `${item.key} · ${item.release}${effort}${metrics.length ? ` · ${metrics.join(", ")}` : ""}`;
    });
    const datesDiffer = visiblePublished.some((item) => this.miCard?.release && item.release !== this.miCard.release);
    const dateLine = datesDiffer && source.reason !== "release_mismatch" ? "Catalog and benchmark dates differ" : "";
    const reference = referenceLines.length
      ? ["Reference only · excluded from JEV", dateLine, ...referenceLines].filter(Boolean).join("\n") : "";
    const provenance = [source.as_of, source.method, source.attribution].filter(Boolean).join("\n");
    return h_flex()
      .id(`model-info-source-${source.id}`)
      .when(Boolean(provenance), (el) => el.tooltip(provenance))
      .flex_none()
      .w_full()
      .min_w(0)
      .gap(6)
      .items_start()
      .text_size(11)
      .child(div().flex_none().w(124).text_color(t.foreground).child(jevCardSourceLabel(source.id)))
      .child(div().flex_none().w(52).text_color(color).child(source.configured ? showReferenceStatus ? "reference" : source.status || "?" : "off"))
      .child(
        v_flex().flex_1().min_w(0).text_color(t.dim)
          .child(div().w_full().min_w(0).child(facts || "—"))
          .when(Boolean(detail), (el) => el.child(div().w_full().min_w(0).child(detail)))
          .when(Boolean(reference), (el) => el.child(div().id(`model-info-published-${source.id}`).w_full().min_w(0).max_h(112).overflow_y_scroll().text_color(t.muted).child(reference)))
          .when(Boolean(source.error), (el) => el.child(
            div().w_full().min_w(0).text_color(t.blocked).child(source.error)))
      );
  }

  renderModelInfoDialog(cx) {
    const t = theme();
    const card = this.miCard;
    const close = () => {
      if (this.overlayId) closeOverlay(this.overlayId);
    };
    const action = (id, label, onClick, disabled = false) => h_flex()
      .id(id).flex_none().h(24).px(9).items_center().rounded(5).border_1()
      .border_color(t.input).bg(t.raised)
      .text_size(11).font_medium().text_color(t.foreground)
      .when(!disabled, (el) => el.cursor_pointer().hover((s) => s.opacity(0.88)).on_click(onClick))
      .when(disabled, (el) => el.opacity(0.45)).child(label);
    const notice = (id, title, titleColor, detail, retryId) =>
      v_flex().id(id).flex_none().w_full().min_w(0).gap(6).p(10).rounded(6).bg(t.surface)
        .border_1().border_color(t.border)
        .child(div().text_size(12).font_medium().text_color(titleColor).child(title))
        .child(div().w_full().min_w(0).text_size(11).text_color(t.muted).child(detail))
        .child(h_flex().gap(6).child(action(retryId, "Retry", (_e, cx) => this.loadModelInfo(cx))));

    const context = [
      this.target.label,
      this.miAccount?.label || this.miAccount?.id || "",
      this.miScope === "space"
        ? `Space ${this.miSpace?.folder || "?"}${this.miSpace?.id ? ` (${this.miSpace.id})` : ""}`
        : "Global",
    ].filter(Boolean).join(" · ");

    let status = null;
    if (card) {
      const live = card.enabled && card.available;
      const why = !card.enabled && !card.available ? "disabled and unavailable"
        : !card.available ? "unavailable" : "disabled";
      status = h_flex()
        .id(live ? "model-info-status" : "model-info-preview")
        .flex_none().h(20).px(7).items_center().rounded(10).border_1()
        .border_color(t.border).bg(live ? t.surface : t.selected)
        .text_size(10.5).font_medium().text_color(live ? t.done : t.working)
        .tooltip(live
          ? "Enabled and available on this account"
          : `Preview · ${why} on this account. This model is currently excluded from selection.`)
        .child(live ? "Enabled" : `Preview · ${why}`);
    }

    const displayModel = card?.provider_label && card.model.startsWith(`${card.provider}/`)
      ? card.provider_label + card.model.slice(card.provider.length) : card?.model;
    const facts = card ? [
      ["harness", card.harness || this.miHarness],
      ["provider", card.provider_label || card.provider],
      ["canonical", card.canonical],
      ["release", card.release],
      ["fixed effort", card.fixed_effort],
    ].filter(([, value]) => modelInfoHas(value)) : [];

    const body = [];
    const fillFields = card ? this.modelInfoFillFields() : [];
    if (this.miLoading && !card) {
      body.push(div().id("model-info-loading").flex_none().text_size(11.5).text_color(t.muted).child("Loading model info…"));
    }
    if (this.miError) {
      const unsupported = /unknown command|unsupported|not found|no such|invalid/i.test(this.miError);
      body.push(notice("model-info-error",
        unsupported ? "Model info is not available on this Pool version." : "Could not load model info.",
        unsupported ? t.working : t.blocked, this.miError, "model-info-retry"));
    }
    if (!this.miLoading && !this.miError && !card) {
      body.push(notice("model-info-empty", "No model card for this model yet.", t.muted,
        "The Pool may not know this model, or this version may not support model info.", "model-info-retry-empty"));
    }
    if (card) {
      if (fillFields.length && this.miFillOpen) {
        const hasMode = fillFields.some((item) => item.field === "aa5" || item.field === "fc2");
        const effortName = hasMode && (this.selectedModelInfoOption()?.effort || card.fixed_effort);
        const editor = this.renderModelInfoSection(t, "model-info-fill", `Fill missing${effortName ? ` · ${effortName}` : ""}`);
        editor.child(div().text_size(10).text_color(t.muted).child("Published values replace manual entries one field at a time. Missing data keeps your entries."));
        for (const item of fillFields) {
          const id = `model-info-fill-${item.field}`;
          const input = this.miFillInputs?.[item.field];
          const currentValue = Object.hasOwn(this.miFillDraft, item.field) ? this.miFillDraft[item.field] : item.current;
          const selectedFlag = String(currentValue ?? "");
          const row = h_flex().id(id).w_full().items_center().gap(6)
            .child(div().w(64).text_size(11).child(item.label));
          if (item.type === "number" && input) {
            row.child(Input.new(input).id(`${id}-input`).w(100).h(26).px(7).rounded(5)
              .border_1().border_color(t.input).bg(t.background).text_color(t.foreground).text_size(11));
          }
          if (item.type === "flag") {
            const flagButton = (value, label) => action(`${id}-${label.toLowerCase()}`, label,
              (_e, cx) => { this.setModelInfoFill(item.field, value); cx.notify(); }, this.miFillBusy)
              .when(selectedFlag === value, (el) => el.border_color(t.accent).text_color(t.accent));
            row.child(flagButton("1", "Yes")).child(flagButton("0", "No"));
          }
          const scope = item.field === "aa5" || item.field === "fc2" ? effortName : "All efforts";
          row.child(div().text_size(10).text_color(item.manual ? t.accent : t.dim)
            .child(item.manual ? `Manual · ${scope}` : scope));
          if (item.manual) row.child(action(`${id}-clear`, this.miFillDraft[item.field] === null ? "Reset pending" : "Clear",
            (_e, cx) => {
              input?.set_value("");
              this.setModelInfoFill(item.field, null);
              cx.notify();
            }, this.miFillBusy || this.miFillDraft[item.field] === null));
          editor.child(row);
        }
        const patch = this.modelInfoFillPatch(fillFields);
        const invalid = patch === null;
        const dirty = !invalid && Object.keys(patch).length > 0;
        editor.child(h_flex().gap(6)
          .child(action("model-info-fill-save", this.miFillBusy ? "Saving…" : "Save", (_e, cx) => this.saveModelInfoFill(cx), !dirty || invalid || this.miFillBusy))
          .child(action("model-info-fill-cancel", "Cancel", (_e, cx) => this.cancelModelInfoFill(cx), this.miFillBusy)));
        if (this.miFillError) editor.child(h_flex().gap(6).items_center()
          .child(div().flex_1().min_w(0).text_size(10.5).text_color(t.blocked).child(this.miFillError))
          .child(action("model-info-fill-reload", "Reload card", (_e, cx) => this.loadModelInfo(cx))));
        else if (invalid) editor.child(div().text_size(10).text_color(t.blocked).child("Enter a number from 0 to 100 for each edited score."));
        body.push(editor);
      }
      body.push(
        this.renderModelInfoSection(t, "model-info-scores", "Capabilities & base scores",
          !this.miFillOpen && fillFields.length
            ? action("model-info-fill-toggle", "Fill missing", (_e, cx) => this.openModelInfoFill(cx), this.miFillBusy)
            : null)
          .child(
            h_flex().w_full().min_w(0).gap(8).items_start()
              .child(this.renderModelInfoCell(t, "model-info-ref-tools", "Tools", modelInfoFlag(card.ref.tools)).when(card.manual.includes("tools"), (el) => el.tooltip("Manual value")))
              .child(this.renderModelInfoCell(t, "model-info-ref-json", "JSON", modelInfoFlag(card.ref.json)).when(card.manual.includes("json"), (el) => el.tooltip("Manual value")))
              .child(this.renderModelInfoCell(t, "model-info-base-code", "Code", card.base.code).when(card.manual.includes("code"), (el) => el.tooltip("Manual value")))
              .child(this.renderModelInfoCell(t, "model-info-base-agent", "Agent", card.base.agent).when(card.manual.includes("agent"), (el) => el.tooltip("Manual value")))
              .child(this.renderModelInfoCell(t, "model-info-base-reason", "Reason", card.base.reason).when(card.manual.includes("reason"), (el) => el.tooltip("Manual value")))
              .child(this.renderModelInfoCell(t, "model-info-base-follow", "Follow", card.base.follow).when(card.manual.includes("follow"), (el) => el.tooltip("Manual value")))
          )
          .child(div().text_size(10).text_color(t.dim).child("? unknown · ~ estimated · * configuration-sensitive"))
          .when(card.manual.some((field) => ["tools", "json", "code", "agent", "reason", "follow"].includes(field)), (el) => el.child(div().text_size(10).text_color(t.accent).child(`Manual: ${card.manual.filter((field) => ["tools", "json", "code", "agent", "reason", "follow"].includes(field)).join(", ")}`)))
      );

      const option = this.selectedModelInfoOption();
      const fixed = String(card.fixed_effort || "").trim().toLowerCase();
      const fragment = this.modelInfoFragment();
      const copy = h_flex().id("model-info-copy").flex_none().h(20).px(7).items_center().rounded(4).border_1()
        .border_color(this.miCopied ? t.accent : t.border)
        .bg(this.miCopied ? t.selected : t.background)
        .text_size(10.5).text_color(this.miCopied ? t.accent : fragment ? t.muted : t.dim)
        .when(Boolean(fragment), (el) => el.cursor_pointer()
          .hover((s) => s.bg(t.hover).text_color(t.foreground))
          .on_click((_e, cx) => this.copyModelInfoFragment(cx)))
        .child(this.miCopied ? "Copied" : "Copy JSON");
      const effort = this.renderModelInfoSection(t, "model-info-effort",
        card.options.length ? `Effort (${card.options.length})` : "Effort");
      if (card.options.length === 0) {
        effort.child(div().text_size(11).text_color(t.dim).child("No effort options reported."));
      } else {
        effort
          .child(h_flex().w_full().min_w(0).gap(6).flex_wrap()
            .children(card.options.map((item) => this.renderModelInfoChip(t, item, fixed))))
          .when(Boolean(option), (el) => el
            .child(div().id("model-info-effort-hint").text_size(10.5).text_color(t.muted)
              .child(modelInfoEffortHint(option.effort, fixed)))
            .child(
              h_flex().id("model-info-metrics").w_full().min_w(0).gap(8).items_start()
                .child(this.renderModelInfoCell(t, "model-info-tier", "Tier", option.tier))
                .when(modelInfoHas(option.ctx) || !modelInfoHas(option.in), (row) =>
                  row.child(this.renderModelInfoCell(t, "model-info-ctx", "Context", option.ctx, "Context window in tokens")))
                .when(modelInfoHas(option.in), (row) =>
                  row.child(this.renderModelInfoCell(t, "model-info-in", "Input", option.in, "Maximum input tokens")))
                .child(this.renderModelInfoCell(t, "model-info-out", "Output", option.out, "Maximum output tokens"))
                .child(this.renderModelInfoCell(t, "model-info-image", "Image", modelInfoFlag(option.image)))
                .child(this.renderModelInfoCell(t, "model-info-aa5", "AA5", option.aa5, "Artificial Analysis Intelligence Index v5 for this effort"))
                .child(this.renderModelInfoCell(t, "model-info-fc2", "FC2", option.fc2, "FrontierCode 2.0 in Codex for this effort (%)"))
            )
            .when(option.manual.length > 0, (el) => el.child(div().text_size(10).text_color(t.accent).child(`Manual for ${option.effort || "this effort"}: ${option.manual.join(", ")}`)))
            .child(
              v_flex().w_full().min_w(0).gap(4)
                .child(h_flex().w_full().items_center().justify_between().gap(8)
                  .child(div().text_size(10.5).text_color(t.dim).child("questions.model.criteria"))
                  .child(copy))
                .child(fragment
                  ? v_flex().id("model-info-json").w_full().min_w(0).px(8).py(6).gap(1).rounded(5)
                    .bg(t.background).border_1().border_color(t.border).font_family("monospace")
                    .children(fragment.split("\n").map((line) =>
                      div().w_full().min_w(0).text_size(11).text_color(t.foreground).child(line || " ")))
                  : div().text_size(11).text_color(t.dim).child("This option has no key."))
            ));
      }
      body.push(effort);

      body.push(
        this.renderModelInfoSection(t, "model-info-sources", "Sources")
          .when(card.sources.length === 0, (el) =>
            el.child(div().text_size(11).text_color(t.dim).child("No knowledge sources reported.")))
          .children(card.sources.map((source) => this.renderModelInfoSourceLine(t, source)))
      );
    }

    return v_flex()
      .id("usage-model-info-dialog")
      .track_focus(this.handle)
      .on_key_down((e, cx) => {
        if (e.key !== "escape") return;
        close();
        cx.stop_propagation?.();
      })
      .size_full()
      .px(14)
      .py(12)
      .gap(8)
      .bg(t.popover)
      .text_color(t.foreground)
      .child(
        v_flex().id("model-info-header").flex_none().w_full().min_w(0).gap(3)
          .child(
            h_flex().w_full().min_w(0).items_start().gap(8)
              .child(div().id("model-info-title").flex_1().min_w(0).text_size(14).font_semibold()
                .when(Boolean(this.miModelName) && this.miModelName !== this.miModel, (el) => el.tooltip(this.miModelName))
                .child(displayModel || this.miModel || this.miModelName || "No model selected"))
              .when(Boolean(status), (el) => el.child(status))
              .child(action("model-info-close", "Close", () => close()))
          )
          .child(div().id("model-info-context").w_full().min_w(0).text_size(11).text_color(t.muted).child(context))
          .when(facts.length > 0, (el) => el.child(
            h_flex().id("model-info-facts").w_full().min_w(0).flex_wrap().gap_x(12).gap_y(2).text_size(11)
              .children(facts.map(([label, value]) => h_flex().min_w(0).gap(4)
                .child(div().flex_none().text_color(t.dim).child(label))
                .child(div().min_w(0).text_color(t.muted).child(value))))
          ))
      )
      .child(
        v_flex()
          .id("model-info-scroll")
          .flex_1()
          .min_h(0)
          .w_full()
          .overflow_y_scroll()
          .gap(8)
          .children(body)
      );
  }

  renderLimitsDialog(cx) {
    const t = theme();

    const btn = (btnId, label, primary, disabled, onClick) =>
      h_flex()
        .id(btnId)
        .h(26)
        .px(10)
        .items_center()
        .rounded(6)
        .border_1()
        .border_color(primary ? t.solid : t.input)
        .bg(primary ? t.solid : t.raised)
        .text_color(primary ? t.solid_foreground : t.foreground)
        .text_size(11.5)
        .font_medium()
        .flex_none()
        .when(disabled, (el) => el.opacity(0.5))
        .when(!disabled, (el) => el.cursor_pointer().hover((s) => s.opacity(0.88)).on_click(onClick))
        .child(label);

    // Collect all known services and any extra harness IDs present in accounts, sorted alphabetically by display name
    const serviceMap = new Map();
    for (const h of accountProviderOptions(this.harnesses)) {
      serviceMap.set(h.id, { id: h.id, label: harnessDisplayName(h.id), badge: harnessBadgeLabel(h.id), accounts: [] });
    }
    for (const acc of this.accounts ?? []) {
      if (this.isAPIKeyWorkerProvider(acc.provider)) continue; // API keys are managed in Accounts, not usage streamers.
      const service = acc.auth_provider || acc.harness;
      if (!serviceMap.has(service)) {
        serviceMap.set(service, {
          id: service,
          label: harnessDisplayName(service),
          badge: harnessBadgeLabel(service),
          accounts: [],
        });
      }
      serviceMap.get(service).accounts.push(acc);
    }
    const services = Array.from(serviceMap.values()).sort((a, b) =>
      a.label.localeCompare(b.label, undefined, { sensitivity: "base" })
    );
    for (const svc of services) {
      svc.accounts.sort((a, b) =>
        String(a.label || a.id).localeCompare(String(b.label || b.id), undefined, {
          numeric: true,
          sensitivity: "base",
        })
      );
    }

    const latestUpdated = (this.accounts ?? [])
      .map((a) => this.snapshots[a.id]?.updated_at)
      .filter(Boolean)
      .sort()
      .pop();

    const renderAccountCard = (acc) => {
      const snap = this.snapshots[acc.id] ?? {
        account_id: acc.id,
        account_name: acc.label,
        harness: acc.harness,
        status: acc.active ? "loading" : "idle",
      };
      const status = snap.status || (acc.active ? "loading" : "idle");
      const limits = primaryLimits(snap);
      let dotColor = t.dim;
      if (status === "ok" && limits) {
        const p5 = limits.five_hour?.remaining_percent ?? 100;
        const pw = limits.weekly?.remaining_percent ?? 100;
        const pm = limits.monthly?.remaining_percent ?? 100;
        dotColor = pctColor(Math.min(p5, pw, pm), t);
      } else if (status === "ok") {
        dotColor = t.done;
      } else if (status === "unauthenticated") {
        dotColor = t.working;
      } else if (status === "error" || status === "offline") {
        dotColor = t.blocked;
      }

      const groups = status === "ok" ? extractSnapshotGroups(snap, acc.harness) : [];
      const accModels = catalogModelsForAccount(acc, snap);
      const disSet = globalDisabledModelSet(acc, accModels);
      const enabledModelCount = accModels.filter((m) => !isModelDisabledInSet(disSet, acc.harness, m, m._fid)).length;
      const isModelsOpen = this.limitsExpandedAccountModelsId === acc.id;

      return v_flex()
        .id(`limits-acc-${acc.id}`)
        .w_full()
        .p(10)
        .gap(8)
        .rounded(7)
        .bg(t.surface)
        .border_1()
        .border_color(t.border)
        .child(
          h_flex()
            .w_full()
            .items_center()
            .justify_between()
            .gap(8)
            .child(
              h_flex()
                .items_center()
                .gap(7)
                .min_w(0)
                .flex_wrap()
                .child(div().size(7).rounded_full().bg(dotColor).flex_none())
                .child(
                  div()
                    .text_size(12.5)
                    .font_semibold()
                    .text_color(t.foreground)
                    .child(acc.label || acc.id)
                )
                .when(Boolean(snap.plan_type), (el) =>
                  el.child(
                    div()
                      .px(6)
                      .py(1)
                      .rounded(4)
                      .bg(t.background)
                      .border_1()
                      .border_color(t.border)
                      .text_size(10)
                      .text_color(t.accent)
                      .child(accountPlanLabel(snap))
                  )
                )
                .when(Boolean(snap.email), (el) =>
                  el.child(div().text_size(11).text_color(t.muted).child(snap.email))
                )
            )
            .child(
              h_flex()
                .items_center()
                .gap(6)
                .flex_none()
                .when(Boolean(acc.proxy_id), (el) =>
                  el.child(
                    div()
                      .px(6)
                      .py(1)
                      .rounded(4)
                      .bg(t.background)
                      .border_1()
                      .border_color(t.border)
                      .text_size(10)
                      .text_color(t.muted)
                      .child(`Proxy: ${acc.proxy_label || acc.proxy_host || acc.proxy_id}`)
                  )
                )
                .when(accModels.length > 0 || this.canRefreshAccountModelCatalog(acc), (el) =>
                  el.child(
                    h_flex()
                      .id(`limits-acc-models-btn-${acc.id}`)
                      .h(22)
                      .px(7)
                      .gap(4)
                      .items_center()
                      .flex_none()
                      .rounded(5)
                      .border_1()
                      .border_color(isModelsOpen ? t.accent : t.border)
                      .bg(isModelsOpen ? t.selected : t.background)
                      .text_size(10)
                      .font_medium()
                      .text_color(isModelsOpen || enabledModelCount < accModels.length ? t.foreground : t.muted)
                      .cursor_pointer()
                      .hover((s) => s.bg(t.hover).text_color(t.foreground))
                      .tooltip("View and configure available models & reasoning efforts for this account")
                      .on_click((_e, cx) => {
                        this.limitsExpandedAccountModelsId = isModelsOpen ? null : acc.id;
                        this.limitsModelsFilter = "all";
                        this.catalogPageIndex = 0;
                        cx.notify();
                      })
                      .child(accModels.length ? `Models ${enabledModelCount}/${accModels.length}` : "Models")
                      .child(div().text_size(8.5).text_color(t.dim).child(isModelsOpen ? "▴" : "▾"))
                  )
                )
                .child(
                  div()
                    .px(6)
                    .py(1)
                    .rounded(4)
                    .bg(t.background)
                    .border_1()
                    .border_color(t.border)
                    .text_size(10)
                    .text_color(acc.show_usage ? t.done : t.dim)
                    .child(acc.show_usage ? "Bar ON" : "Bar OFF")
                )
                .child(
                  div()
                    .px(6)
                    .py(1)
                    .rounded(4)
                    .bg(t.background)
                    .border_1()
                    .border_color(t.border)
                    .text_size(10)
                    .text_color(acc.allow_herdr ? t.accent : t.dim)
                    .child(acc.allow_herdr ? "Herdr ON" : "Herdr OFF")
                )
                .when(status === "unauthenticated", (el) =>
                  el.child(
                    btn(`limits-signin-${acc.id}`, "Sign in", true, false, () => {
                      if (this.overlayId) closeOverlay(this.overlayId);
                      this.openAuthDialog(acc);
                    })
                  )
                )
            )
        )
        .when(status === "ok" && Boolean(commandCodeBalance(snap)), (el) =>
          el.child(div().text_size(11.5).text_color(t.muted).child(commandCodeBalance(snap)))
        )
        .when(status === "ok" && groups.length > 0, (el) =>
          el.child(
            v_flex()
              .w_full()
              .gap(8)
              .children(
                groups.map((grp) =>
                  v_flex()
                    .w_full()
                    .gap(5)
                    .p(8)
                    .rounded(6)
                    .bg(t.background)
                    .border_1()
                    .border_color(t.border)
                    .child(
                      div()
                        .text_size(10.5)
                        .font_semibold()
                        .text_color(t.muted)
                        .child(grp.title)
                    )
                    .children(
                      grp.buckets.map((bucket) => {
                        const pct = Math.round(bucket.remaining_percent ?? clamp01(bucket.remaining_fraction) * 100);
                        const color = pctColor(pct, t);
                        const reset = formatReset(bucket.reset_time);
                        const label = bucketLongLabel(bucket, bucket.window || "Limit");
                        const row = h_flex()
                          .w_full()
                          .items_center()
                          .justify_between()
                          .gap(12)
                          .child(
                            h_flex()
                              .items_center()
                              .gap(10)
                              .min_w(0)
                              .flex_1()
                              .child(
                                div()
                                  .w(136)
                                  .flex_none()
                                  .text_size(11)
                                  .text_color(t.foreground)
                                  .child(label)
                              )
                              .child(miniBar(bucket.remaining_fraction, 270, 5, color, t.border))
                          )
                          .child(
                            h_flex()
                              .items_center()
                              .gap(10)
                              .flex_none()
                              .when(Boolean(reset), (rEl) =>
                                rEl.child(div().text_size(10.5).text_color(t.dim).child(`resets: ${reset}`))
                              )
                              .child(
                                h_flex()
                                  .w(40)
                                  .justify_end()
                                  .text_size(11.5)
                                  .font_semibold()
                                  .text_color(color)
                                  .child(`${pct}%`)
                              )
                          );
                        if (bucket.description) {
                          return row.tooltip(bucket.description);
                        }
                        return row;
                      })
                    )
                )
              )
          )
        )
        .when(status === "unauthenticated", (el) =>
          el.child(div().text_size(11).text_color(t.working).child("Not signed in — click Sign in to connect this account."))
        )
        .when(status !== "ok" && status !== "unauthenticated", (el) =>
          el.child(
            div()
              .text_size(11)
              .text_color(status === "loading" || status === "idle" ? t.dim : t.blocked)
              .child(
                status === "loading"
                  ? "Loading limits…"
                  : status === "idle"
                    ? "Paused (both Bar and Herdr disabled)"
                    : `${status}: ${snap.error || "unavailable"}`
              )
          )
        )
        .when(isModelsOpen, (el) => {
          const providerLabel = this.apiKeyProviderLabel(acc.provider);
          const limitsFilterOpts = modelFilterOptions(acc, accModels);
          const activeFilter = limitsFilterOpts.some((o) => o.key === this.limitsModelsFilter)
            ? this.limitsModelsFilter
            : "all";
          const visibleModels = filterModelsByKey(acc, accModels, activeFilter);
          const page = this.catalogPage(visibleModels.length);
          return el.child(
            v_flex()
              .w_full()
              .p(8)
              .gap(6)
              .rounded(6)
              .bg(t.background)
              .border_1()
              .border_color(t.border)
              .child(
                h_flex()
                  .w_full()
                  .items_center()
                  .justify_between()
                  .gap(6)
                  .child(
                    h_flex()
                      .items_center()
                      .gap(6)
                      .child(
                        div()
                          .text_size(10.5)
                          .font_semibold()
                          .text_color(t.muted)
                          .child(`Models (${enabledModelCount}/${accModels.length} enabled)`)
                      )
                      .when(limitsFilterOpts.length > 0, (fEl) =>
                        fEl.child(
                          h_flex()
                            .gap(4)
                            .items_center()
                            .flex_wrap()
                            .children(
                              limitsFilterOpts.map((opt) =>
                                h_flex()
                                  .id(`limits-mod-filter-${acc.id}-${opt.key}`)
                                  .h(20)
                                  .px(6)
                                  .items_center()
                                  .rounded(4)
                                  .border_1()
                                  .border_color(activeFilter === opt.key ? t.accent : t.border)
                                  .bg(activeFilter === opt.key ? t.selected : t.surface)
                                  .text_size(9.5)
                                  .text_color(activeFilter === opt.key ? t.foreground : t.muted)
                                  .cursor_pointer()
                                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                                  .on_click((_e, cx) => {
                                    this.limitsModelsFilter = opt.key;
                                    this.catalogPageIndex = 0;
                                    cx.notify();
                                  })
                                  .child(opt.label)
                              )
                            )
                        )
                      )
                  )
                  .child(
                    h_flex()
                      .gap(5)
                      .items_center()
                      .flex_none()
                      .when(this.canRefreshAccountModelCatalog(acc), (e2) =>
                        e2.child(this.renderAccountModelRefresh(t, `limits-mod-refresh-${acc.id}`, acc))
                      )
                      .when(accModels.length > 0, (e2) => e2
                      .child(
                        h_flex()
                          .id(`limits-acc-mod-allon-${acc.id}`)
                          .h(20)
                          .px(6)
                          .items_center()
                          .rounded(4)
                          .border_1()
                          .border_color(t.border)
                          .bg(t.surface)
                          .text_size(9.5)
                          .text_color(t.muted)
                          .cursor_pointer()
                          .hover((s) => s.bg(t.hover).text_color(t.foreground))
                          .on_click((_e, cx) => this.setAccountAllModelsGlobal(cx, acc, true, []))
                          .child("All on")
                      )
                      .child(
                        h_flex()
                          .id(`limits-acc-mod-alloff-${acc.id}`)
                          .h(20)
                          .px(6)
                          .items_center()
                          .rounded(4)
                          .border_1()
                          .border_color(t.border)
                          .bg(t.surface)
                          .text_size(9.5)
                          .text_color(t.muted)
                          .cursor_pointer()
                          .hover((s) => s.bg(t.hover).text_color(t.foreground))
                          .on_click((_e, cx) =>
                            this.setAccountAllModelsGlobal(
                              cx,
                              acc,
                              false,
                              accModels.map((m) => m._fid)
                            )
                          )
                          .child("All off")
                      )
                      )
                  )
              )
              .when(accModels.length === 0, (e2) =>
                e2.child(div().text_size(10.5).text_color(t.dim).child("No models reported yet."))
              )
              .when(page.last > 0, (e2) => e2.child(this.renderCatalogPager(t, `limits-mod-${acc.id}`, page)))
              .child(
                this.nestedScrollBox(
                  this.catalogScrollId(`limits-acc-mod-scroll-${acc.id}`, page),
                  240,
                  v_flex()
                    .w_full()
                    .gap(3)
                    .children(
                      visibleModels.slice(page.start, page.end).map((m, index) => {
                        const mIdx = page.start + index;
                        const enabled = !isModelDisabledInSet(disSet, acc.harness, m, m._fid);
                        const lvls = Array.isArray(m.reasoning_levels) ? m.reasoning_levels : [];
                        const disLvls = getDisabledEffortsForModel(acc.disabled_efforts, acc.harness, m, m._fid);
                        const tierBadge = modelTierBadge(acc, m, providerLabel);
                        const id = m.id || m._fid;
                        const copied = this.copiedModelId === id;
                        const costShort = m.is_free !== true ? formatModelCostShort(m) : "";
                        const ctxShort =
                          m.context_window > 0
                            ? m.context_window >= 1000000
                              ? `${(m.context_window / 1000000).toFixed(m.context_window % 1000000 === 0 ? 0 : 1)}M`
                              : `${Math.round(m.context_window / 1000)}k`
                            : "";
                        return v_flex()
                          .id(`limits-acc-mod-${acc.id}-${mIdx}`)
                          .px(7)
                          .py(5)
                          .gap(4)
                          .rounded(5)
                          .bg(t.surface)
                          .border_1()
                          .border_color(copied ? t.accent : t.border)
                          .when(!enabled, (mEl) => mEl.opacity(0.6))
                          .child(
                            h_flex()
                              .gap(6)
                              .items_center()
                              .child(
                                this.renderCheckbox(
                                  t,
                                  `limits-chk-mod-${acc.id}-${mIdx}`,
                                  enabled,
                                  copied ? `Copied: ${id}` : m._fid,
                                  enabled
                                    ? "Enabled globally on this account"
                                    : "Disabled globally on this account",
                                  this.busy,
                                  (_e, cx) => this.toggleAccountModelGlobal(cx, acc, m._fid, !enabled)
                                )
                              )
                              .child(div().flex_1())
                              .when(Boolean(tierBadge), (e3) => e3.child(renderTierBadgeEl(tierBadge)))
                              .when(m.is_free !== true && Boolean(costShort), (e3) =>
                                e3.child(
                                  div()
                                    .px(4)
                                    .py(1)
                                    .rounded(3)
                                    .bg(t.background)
                                    .border_1()
                                    .border_color(t.border)
                                    .text_size(9)
                                    .text_color(t.muted)
                                    .child(costShort)
                                )
                              )
                              .when(Boolean(ctxShort), (e3) =>
                                e3.child(
                                  div()
                                    .px(4)
                                    .py(1)
                                    .rounded(3)
                                    .bg(t.background)
                                    .border_1()
                                    .border_color(t.border)
                                    .text_size(9)
                                    .text_color(t.dim)
                                    .child(ctxShort)
                                )
                              )
                              .child(
                                h_flex()
                                  .id(`limits-mod-copy-${acc.id}-${mIdx}`)
                                  .px(5)
                                  .py(1)
                                  .rounded(3)
                                  .bg(t.background)
                                  .border_1()
                                  .border_color(t.border)
                                  .text_size(9)
                                  .text_color(copied ? t.accent : t.dim)
                                  .cursor_pointer()
                                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                                  .tooltip(`Copy model ID: ${id}`)
                                  .on_click((_e, cx) => this.copyModelId(cx, id))
                                  .child(copied ? "Copied" : "Copy")
                              )
                              .child(this.renderModelInfoButton(t, `limits-mod-info-${acc.id}-${mIdx}`, acc, m))
                          )
                          .when(lvls.length > 0 && enabled, (e3) =>
                            e3.child(
                              h_flex()
                                .pl(24)
                                .gap(5)
                                .items_center()
                                .child(div().text_size(9).text_color(t.dim).child("Effort:"))
                                .child(
                                  this.renderEffortChips(
                                    t,
                                    `limits-eff-${acc.id}-${mIdx}`,
                                    lvls,
                                    disLvls,
                                    null,
                                    this.busy,
                                    (cx, lv, nextOn) => this.toggleAccountEffortGlobal(cx, acc, m._fid, lv, nextOn)
                                  )
                                )
                            )
                          );
                      })
                    ),
                  this.modelsScrollHandle
                )
              )
          );
        });
    };

    return v_flex()
      .id("usage-limits-dialog")
      .track_focus(this.handle)
      .on_key_down((e, cx) => {
        if (e.key === "escape") {
          if (this.overlayId) closeOverlay(this.overlayId);
          cx.stop_propagation();
        }
      })
      .size_full()
      .p(16)
      .gap(12)
      .bg(t.popover)
      .text_color(t.foreground)
      .child(
        h_flex()
          .items_center()
          .justify_between()
          .gap(8)
          .child(
            h_flex()
              .items_center()
              .gap(8)
              .child(div().text_size(15).font_semibold().child(`All Accounts & Limits · ${this.target.label}`))
              .child(
                div()
                  .px(7)
                  .py(1)
                  .rounded(4)
                  .bg(t.surface)
                  .border_1()
                  .border_color(t.border)
                  .text_size(10.5)
                  .text_color(t.dim)
                  .child(`${this.accounts.length} account${this.accounts.length === 1 ? "" : "s"} · ${services.length} services`)
              )
          )
          .child(
            h_flex()
              .items_center()
              .gap(8)
              .child(
                btn(
                  "limits-refresh-all",
                  this.limitsRefreshing ? "Refreshing…" : "↻ Refresh all",
                  false,
                  this.limitsRefreshing,
                  (_e, cx) => this.reloadLimits(cx, true)
                )
              )
              .child(
                btn("limits-open-settings", "⚙ Settings", false, false, () => {
                  if (this.overlayId) closeOverlay(this.overlayId);
                  this.openSettingsDialog("accounts");
                })
              )
              .child(div().text_size(11).text_color(t.dim).child("Esc"))
          )
      )
      .when(Boolean(this.limitsError), (el) =>
        el.child(
          div()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.blocked)
            .text_size(11)
            .text_color(t.blocked)
            .child(this.limitsError)
        )
      )
      .child(
        v_flex()
          .id("limits-services-scroll")
          .flex_1()
          .min_h(0)
          .gap(14)
          .overflow_y_scroll()
          .children(
            services.map((svc) =>
              v_flex()
                .id(`limits-svc-${svc.id}`)
                .w_full()
                .gap(6)
                .child(
                  h_flex()
                    .w_full()
                    .items_center()
                    .justify_between()
                    .pb(3)
                    .border_b(1)
                    .border_color(t.border)
                    .child(
                      h_flex()
                        .items_center()
                        .gap(7)
                        .child(
                          div()
                            .text_size(12)
                            .font_semibold()
                            .text_color(t.foreground)
                            .child(svc.label)
                        )
                        .child(
                          div()
                            .px(5)
                            .py(1)
                            .rounded(4)
                            .bg(t.surface)
                            .border_1()
                            .border_color(t.border)
                            .text_size(9.5)
                            .text_color(t.dim)
                            .child(String(svc.accounts.length))
                        )
                    )
                )
                .when(svc.accounts.length === 0, (el) =>
                  el.child(
                    div()
                      .px(10)
                      .py(7)
                      .rounded(6)
                      .bg(t.surface)
                      .border_1()
                      .border_color(t.border)
                      .text_size(11)
                      .text_color(t.dim)
                      .child("No accounts added yet")
                  )
                )
                .when(svc.accounts.length > 0, (el) =>
                  el.children(svc.accounts.map((acc) => renderAccountCard(acc)))
                )
            )
          )
      )
      .child(
        h_flex()
          .pt(8)
          .border_t(1)
          .border_color(t.border)
          .items_center()
          .justify_between()
          .child(
            div()
              .text_size(11)
              .text_color(t.dim)
              .child(
                latestUpdated
                  ? `Services sorted alphabetically · Last updated ${formatClock(latestUpdated)}`
                  : "Services sorted alphabetically"
              )
          )
          .child(
            btn("limits-done", "Done", false, false, () => {
              if (this.overlayId) closeOverlay(this.overlayId);
            })
          )
      );
  }

  renderOrchestratorLauncher(cx) {
    const t = theme();
    const historyContext = this.workerHistoryContext();
    this.syncWorkerHistoryContext(historyContext);
    const historyContextKey = this.workerHistoryContextKey;
    const historyListRequest = this.workerHistoryRequest;
    const folder = historyContext.folder;
    const orchs =
      Array.isArray(this.orchestrators) && this.orchestrators.length > 0
        ? this.orchestrators
        : (this.harnesses || DEFAULT_HARNESSES).map((h) => ({
            id: `orchestrator/${h.id}`,
            harness: h.id,
            name: "orchestrator",
            orchestrator: true,
            system: true,
            sandbox_proxy: "same_as_account",
          }));
    const hostProfiles = (Array.isArray(this.profiles) ? [...this.profiles] : [])
      .filter((pr) => pr?.id && pr?.harness)
      .sort((a, b) =>
        compareNatural(harnessBadgeLabel(a.harness) || a.harness || "", harnessBadgeLabel(b.harness) || b.harness || "") ||
        compareNatural(a.harness || "", b.harness || "") ||
        compareNatural(a.name || a.id || "", b.name || b.id || "") ||
        compareNatural(a.id || "", b.id || ""));

    const accountQuotaChip = (acc, targetHarness, opts = {}) => {
      const snap = this.snapshots?.[acc.id];
      const limits = snap ? primaryLimits(snap) : null;
      const status = snap?.status || "loading";
      const p5 = limits?.five_hour?.remaining_percent;
      const pw = limits?.weekly?.remaining_percent;
      const pm = limits?.monthly?.remaining_percent;
      const parts = [];
      if (p5 != null) parts.push(`${bucketShortLabel(limits.five_hour, "5h")} ${p5}%`);
      if (pw != null) parts.push(`${bucketShortLabel(limits.weekly, "W")} ${pw}%`);
      if (pm != null) parts.push(`${bucketShortLabel(limits.monthly, "M")} ${pm}%`);
      const minPct = [p5, pw, pm].filter((v) => v != null).reduce((a, b) => Math.min(a, b), 100);
      const dotColor =
        status === "ok"
          ? pctColor(minPct, t)
          : status === "unauthenticated"
            ? t.working
            : status === "loading"
              ? t.dim
              : t.blocked;
      const quotaText =
        status === "ok"
          ? parts.join(" · ") || commandCodeBalance(snap) || (acc.manual_only ? "" : isAPIKeyAccount(acc) ? "API key" : "ok")
          : status === "unauthenticated"
            ? "sign in"
            : status === "loading"
              ? "…"
              : status;

      return h_flex()
        .id(opts.id || `orch-launch-acc-${targetHarness}-${acc.id}`)
        .h(26)
        .px(8)
        .gap(5)
        .items_center()
        .flex_none()
        .rounded(5)
        .bg(t.background)
        .border_1()
        .border_color(t.border)
        .cursor_pointer()
        .hover((s) => s.border_color(t.accent).bg(t.hover))
        .tooltip(opts.tooltip || `Launch ${harnessBadgeLabel(targetHarness)} Orchestrator on ${acc.label}${snap?.email ? ` (${snap.email})` : ""}`)
        .on_click(opts.onClick || (() => this.openOrchestratorInTab(targetHarness, acc.id, acc.label)))
        .child(div().size(6).rounded_full().bg(dotColor).flex_none())
        .child(div().text_size(11).font_medium().text_color(t.foreground).child(acc.label))
        .when(acc.manual_only, (el) => el.child(div().text_size(10).text_color(t.accent).child("Separate")))
        .when(Boolean(quotaText), (el) => el.child(div().text_size(10).text_color(t.dim).child(quotaText)));
    };

    return v_flex()
      .id("orchestrator-launcher-dialog")
      .track_focus(this.handle)
      .on_key_down((e, cx) => {
        if (e.key === "escape" && this.overlayId) {
          closeOverlay(this.overlayId);
          cx.stop_propagation();
        }
      })
      .size_full()
      .overflow_hidden()
      .p(16)
      .gap(10)
      .bg(t.popover)
      .text_color(t.foreground)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .child(
            h_flex()
              .gap(8)
              .items_center()
              .child(div().id("worker-history-title").text_size(14.5).font_semibold()
                .child(this.workerHistoryOpen ? "Worker history" : "⚡ Launch Team Lead Orchestrator"))
              .when(!this.workerHistoryOpen, (el) => el.child(
                div()
                  .id("orch-launch-sandboxed")
                  .px(6)
                  .py(1)
                  .rounded(4)
                  .bg(t.selected)
                  .border_1()
                  .border_color(t.accent)
                  .text_size(9.5)
                  .font_semibold()
                  .text_color(t.accent)
                  .child("SANDBOXED")
              ))
          )
          .child(
            h_flex()
              .gap(6)
              .items_center()
              .child(
                h_flex()
                  .id("orch-launcher-config")
                  .h(24)
                  .px(8)
                  .items_center()
                  .rounded(5)
                  .bg(t.raised)
                  .border_1()
                  .border_color(t.border)
                  .text_size(11)
                  .text_color(t.muted)
                  .cursor_pointer()
                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                  .on_click(() => {
                    if (this.overlayId) closeOverlay(this.overlayId);
                    this.openSettingsDialog("profiles");
                  })
                  .child("⚙ Configure")
              )
              .child(div().text_size(11).text_color(t.dim).child("Esc"))
          )
      )
      .child(
        div()
          .id("worker-history-space-label")
          .text_size(11)
          .text_color(t.dim)
          .truncate()
          .tooltip(folder)
          .child(this.workerHistoryOpen
            ? `Space folder: ${folder}`
            : `Active Space: ${folder} · Isolated from host harnesses, full hc & herdr-pool access`)
      )
      .child(
        h_flex()
          .id("worker-history-toggle")
          .w_full()
          .h(30)
          .px(9)
          .items_center()
          .justify_between()
          .rounded(6)
          .bg(t.surface)
          .border_1()
          .border_color(t.border)
          .text_size(11)
          .text_color(t.foreground)
          .cursor_pointer()
          .hover((s) => s.border_color(t.accent).bg(t.hover))
          .on_click((_e, cx) => this.toggleWorkerHistory(cx, historyContextKey, historyListRequest))
          .child(this.workerHistoryOpen ? "← Back to launchers" : "▸ Worker history")
          .child(div().text_size(10).text_color(t.dim).child(this.workerHistoryOpen
            ? this.workerHistoryLoading ? "Loading…" : `${this.workerHistorySessions.length} of ${this.workerHistoryTotal}`
            : this.workerHistoryLoaded ? `${this.workerHistorySessions.length} of ${this.workerHistoryTotal}` : "Open to browse saved chats"))
      )
      .when(this.workerHistoryOpen, (el) => el.child(
        v_flex()
          .id("worker-history-panel")
          .w_full()
          .flex_1()
          .min_h(0)
          .gap(5)
          .overflow_y_scroll()
          .p(7)
          .rounded(6)
          .bg(t.background)
          .border_1()
          .border_color(t.border)
          .child(
            h_flex()
              .w_full()
              .items_center()
              .justify_between()
              .child(div().text_size(10).text_color(t.dim).child("Saved Pool worker chats"))
              .child(h_flex().gap(4).items_center()
                .child(Popover.new("worker-history-profile-menu")
                  .anchor("bottom_right")
                  .open(this.workerHistoryProfilePickerOpen)
                  .overlay_closable(true)
                  .on_open_change((open, cx) => {
                    if (!this.workerHistoryEventIsCurrent(historyContextKey, historyListRequest)) return;
                    this.workerHistoryProfilePickerOpen = open;
                    cx.notify();
                  })
                  .trigger(h_flex().id("worker-history-filter").h(22).px(7).max_w(260).items_center()
                    .rounded(4).bg(t.surface).border_1().border_color(t.border).text_size(10).text_color(t.muted)
                    .cursor_pointer().tooltip(this.workerHistoryProfile || "Filter history by full worker profile ID")
                    .child(this.workerHistoryProfile || "All profiles · Filter ▾"))
                  .content(this.workerHistoryProfilePickerOpen
                    ? div().on_scroll_wheel((_e, cx) => { cx?.stop_propagation?.(); })
                      .child(v_flex().w(235).max_h(220).overflow_y_scroll().p(5).gap(2).rounded(6).bg(t.popover)
                        .border_1().border_color(t.border).shadow_lg()
                        .children(["", ...(this.workerHistoryProfiles ?? [])].map((profile) => h_flex()
                          .id(`worker-history-profile-${profile || "all"}`).px(7).py(5).rounded(4).text_size(10)
                          .text_color(t.foreground).cursor_pointer().hover((s) => s.bg(t.hover))
                          .on_click((_e, cx) => this.selectWorkerHistoryProfile(cx, profile, historyContextKey, historyListRequest))
                          .child(profile || "All profiles"))))
                    : div()))
                .child(h_flex().id("worker-history-refresh").h(22).px(7).items_center().rounded(4)
                  .bg(t.raised).border_1().border_color(t.border).text_size(9.5).text_color(t.muted)
                  .when(!this.workerHistoryLoading, (el) => el.cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) => this.loadWorkerHistory(cx, false, historyContextKey, historyListRequest)))
                  .when(this.workerHistoryLoading, (el) => el.opacity(0.55).disabled(true))
                  .child(this.workerHistoryError ? "Retry" : "Refresh")))
          )
          .when(this.workerHistoryUnassignedTotal > 0 || this.workerHistoryUnassigned, (panel) => panel.child(
            v_flex().w_full().gap(4)
              .child(h_flex().id("worker-history-scope").gap(4).items_center()
                .children([
                  { id: "space", label: "This Space", unassigned: false },
                  { id: "unassigned", label: `Older runs (${this.workerHistoryUnassignedTotal})`, unassigned: true },
                ].map((scope) => h_flex().id(`worker-history-scope-${scope.id}`).h(22).px(7).items_center()
                  .rounded(4).bg(this.workerHistoryUnassigned === scope.unassigned ? t.selected : t.surface)
                  .border_1().border_color(this.workerHistoryUnassigned === scope.unassigned ? t.accent : t.border)
                  .text_size(9.5).text_color(this.workerHistoryUnassigned === scope.unassigned ? t.accent : t.muted)
                  .when(this.workerHistoryUnassigned !== scope.unassigned && !this.workerHistoryLoading,
                    (el) => el.cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground))
                      .on_click((_e, cx) => this.selectWorkerHistoryScope(cx, scope.unassigned, historyContextKey, historyListRequest)))
                  .when(this.workerHistoryUnassigned === scope.unassigned || this.workerHistoryLoading, (el) => el.opacity(0.85))
                  .child(scope.label))))
              .when(this.workerHistoryUnassigned, (content) => content.child(
                div().text_size(9.5).text_color(t.dim)
                  .child("Older runs share this folder. Resume links a chat to this Space.")))
          ))
          .when(Boolean(this.workerHistoryError), (panel) => panel.child(
            div().text_size(10.5).text_color(t.blocked).child(this.workerHistoryError)
          ))
          .when(this.workerHistoryLoading && this.workerHistorySessions.length === 0, (panel) => panel.child(
            div().py(9).text_size(10.5).text_color(t.dim).child("Loading worker history…")
          ))
          .when(!this.workerHistoryLoading && this.workerHistoryLoaded && this.workerHistorySessions.length === 0, (panel) => panel.child(
            v_flex().py(7).gap(2)
              .child(div().text_size(11).text_color(t.muted).child(this.workerHistoryProfile
                ? `No saved worker chats for ${this.workerHistoryProfile}`
                : "No saved worker chats in this Space yet"))
              .child(div().text_size(10).text_color(t.dim).child(this.workerHistoryProfile
                ? "Try another profile or choose All profiles."
                : "Completed Pool worker runs will appear here."))
          ))
          .children(this.workerHistorySessions.map((session) => {
            const detailsOpen = this.workerHistoryDetailsId === session.run_id;
            const details = this.workerHistoryDetails;
            const meta = [session.profile, session.model, session.effort, session.jev_selected ? "JEV" : "",
              formatWorkerHistoryDate(session.started_at), session.branch ? `⎇ ${session.branch}` : ""]
              .filter(Boolean).join(" · ");
            const status = workerHistoryStatus(session);
            return v_flex()
              .id(`worker-history-row-${session.run_id}`)
              .w_full()
              .gap(4)
              .px(7)
              .py(6)
              .rounded(5)
              .bg(t.surface)
              .border_1()
              .border_color(t.border)
              .child(
                h_flex()
                  .w_full()
                  .items_center()
                  .justify_between()
                  .gap(8)
                  .child(v_flex().min_w(0).flex_1().gap(2)
                    .child(div().text_size(11).font_medium().text_color(t.foreground).truncate()
                      .tooltip(session.title || session.run_id).child(session.title || "Untitled worker chat"))
                    .child(div().text_size(9.5).text_color(t.dim).truncate().tooltip(meta).child(meta || session.harness || "Pool worker")))
                  .child(h_flex().gap(5).items_center().flex_none()
                    .when(session.active, (actions) => actions.child(div().px(5).py(1).rounded(4)
                      .bg(t.selected).text_size(10).font_medium().text_color(t.accent).child("Active")))
                    .when(session.can_resume && !session.active, (actions) => actions.child(
                      h_flex().id(`worker-history-resume-${session.run_id}`).h(22).px(7).items_center()
                        .rounded(4).bg(t.solid).text_color(t.solid_foreground).text_size(9.5).font_medium()
                        .cursor_pointer().hover((s) => s.opacity(0.88))
                        .tooltip(session.worktree === "restorable" ? "Resume and restore this worktree" : "Resume this worker chat")
                        .on_click((_e, cx) => this.resumeWorkerHistorySession(session, historyContextKey, historyListRequest)).child("Resume")
                    ))
                    .child(h_flex().id(`worker-history-details-${session.run_id}`).h(22).px(7).items_center()
                      .rounded(4).bg(t.raised).border_1().border_color(t.border).text_color(t.muted).text_size(9.5)
                      .cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground))
                      .on_click((_e, cx) => this.toggleWorkerHistoryDetails(cx, session, historyContextKey, historyListRequest)).child(detailsOpen ? "Hide" : "Details")))
              )
              .when(Boolean(status), (row) => row.child(
                div().text_size(9.5).text_color(session.can_resume && !session.active ? t.dim : t.blocked)
                  .truncate().tooltip(status).child(status)))
              .when(detailsOpen, (row) => row.child(
                v_flex().gap(4).pt(3).border_t(1).border_color(t.border)
                  .when(this.workerHistoryDetailsLoading, (content) => content.child(
                    div().text_size(10).text_color(t.dim).child("Loading session details…")))
                  .when(Boolean(details?.error), (content) => content.child(
                    div().text_size(10).text_color(t.blocked).child(details.error)))
                  .when(Boolean(details?.task), (content) => content.child(
                    v_flex().gap(2).child(div().text_size(9).font_semibold().text_color(t.dim).child("Task"))
                      .child(div().text_size(10).text_color(t.muted).child(details.task))))
                  .when(Boolean(details?.summary), (content) => content.child(
                    v_flex().gap(2).child(div().text_size(9).font_semibold().text_color(t.dim).child("Summary"))
                      .child(div().text_size(10).text_color(t.muted).child(details.summary))))
                  .when(!this.workerHistoryDetailsLoading && details && !details.error && !details.task && !details.summary, (content) => content.child(
                    div().text_size(10).text_color(t.dim).child("No additional details were saved.")))
              ));
          }))
          .when(this.workerHistorySessions.length < this.workerHistoryTotal && !this.workerHistoryLoading, (panel) => panel.child(
            h_flex().id("worker-history-load-more").h(23).px(8).items_center().self_start()
              .rounded(4).bg(t.raised).border_1().border_color(t.border).text_size(10).text_color(t.muted)
              .cursor_pointer().hover((s) => s.bg(t.hover).text_color(t.foreground))
              .on_click((_e, cx) => this.loadWorkerHistory(cx, true, historyContextKey, historyListRequest)).child("Load more")
          ))
          .when(this.workerHistoryLoading && this.workerHistorySessions.length > 0, (panel) => panel.child(
            div().text_size(9.5).text_color(t.dim).child("Loading…")
          ))
      ))
      .when(Boolean(this.orchError) && !this.workerHistoryOpen, (el) =>
        el.child(
          div()
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.blocked)
            .text_size(11)
            .text_color(t.blocked)
            .child(this.orchError)
        )
      )
      .when(!this.workerHistoryOpen && Boolean(this.orchAccountSearch), (el) => {
        const orchQuery = (this.orchAccountSearch.value() || "").trim();
        return el.child(
          h_flex()
            .w_full()
            .gap(6)
            .items_center()
            .flex_none()
            .child(
              Input.new(this.orchAccountSearch)
                .id("orch-launcher-search")
                .flex_1()
                .min_w(0)
                .h(26)
                .px(8)
                .rounded(5)
                .border_1()
                .border_color(t.input)
                .bg(t.background)
                .text_color(t.foreground)
                .text_size(11)
            )
            .when(Boolean(orchQuery), (row) =>
              row.child(
                h_flex()
                  .id("orch-launcher-search-clear")
                  .h(26)
                  .px(8)
                  .items_center()
                  .rounded(5)
                  .bg(t.raised)
                  .border_1()
                  .border_color(t.border)
                  .text_size(10.5)
                  .text_color(t.muted)
                  .cursor_pointer()
                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                  .on_click((_e, cx) => {
                    this.orchAccountSearch.set_value("");
                    this.orchAccountSearch.focus?.();
                    cx.notify();
                  })
                  .child("Clear")
              )
            )
        );
      })
      .when(!this.workerHistoryOpen, (el) => {
        const orchQuery = (this.orchAccountSearch?.value() || "").trim().toLowerCase();
        const orchTerms = orchQuery ? orchQuery.split(/\s+/).filter(Boolean) : [];
        return el.child(
        v_flex()
          .id("orch-launcher-list")
          .flex_1()
          .min_h(0)
          .gap(8)
          .overflow_y_scroll()
          .children(
            orchs.map((orch) => {
              const matchingAccs = this.orchestratorAccounts(orch.harness);
              const filteredAccs = orchTerms.length > 0
                ? matchingAccs.filter((a) => accountMatchesSearch(a, orchTerms, this.snapshots?.[a.id]))
                : matchingAccs;
              const grModels = this.orchestratorGlobalRouterModels(orch.harness);
              const filteredGR = orchTerms.length > 0
                ? grModels.filter((m) => orchTerms.every((term) => `${m.name} ${m.id}`.toLowerCase().includes(term)))
                : grModels;
              const hasAccs = matchingAccs.length > 0;
              const canAuto = matchingAccs.some((a) => !a.manual_only);
              const proxyLabel = sandboxProxyLabel(orch.sandbox_proxy || "same_as_account", this.proxies);
              return v_flex()
                .id(`orch-card-${orch.harness}`)
                .w_full()
                .flex_shrink_0()
                .p(10)
                .gap(7)
                .rounded(7)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .child(
                  h_flex()
                    .w_full()
                    .items_center()
                    .justify_between()
                    .gap(8)
                    .child(
                      h_flex()
                        .gap(6)
                        .items_center()
                        .min_w(0)
                        .child(
                          div()
                            .text_size(12.5)
                            .font_semibold()
                            .text_color(t.foreground)
                            .child(`${harnessBadgeLabel(orch.harness)} Orchestrator`)
                        )
                        .child(
                          div()
                            .px(5)
                            .py(1)
                            .rounded(4)
                            .bg(t.background)
                            .border_1()
                            .border_color(t.border)
                            .text_size(9.5)
                            .text_color(t.dim)
                            .child(orchTerms.length > 0
                              ? `${filteredAccs.length}/${matchingAccs.length} accs`
                              : `${matchingAccs.length} ${matchingAccs.length === 1 ? "acc" : "accs"}`)
                        )
                        .child(
                          div()
                            .px(5)
                            .py(1)
                            .rounded(4)
                            .bg(t.background)
                            .border_1()
                            .border_color(t.border)
                            .text_size(9.5)
                            .text_color(t.dim)
                            .child(proxyLabel)
                        )
                    )
                    .child(
                      h_flex()
                        .gap(5)
                        .items_center()
                        .flex_none()
                        .child(
                          h_flex()
                            .id(`orch-launch-edit-${orch.harness}`)
                            .h(24)
                            .px(8)
                            .items_center()
                            .rounded(5)
                            .bg(t.raised)
                            .border_1()
                            .border_color(t.border)
                            .text_size(10.5)
                            .text_color(t.muted)
                            .cursor_pointer()
                            .hover((s) => s.bg(t.hover).text_color(t.foreground))
                            .on_click(() => {
                              if (this.overlayId) closeOverlay(this.overlayId);
                              this.openProfileEditDialog(orch, "general");
                            })
                            .child("Edit")
                        )
                        .child(
                          h_flex()
                            .id(`orch-launch-auto-${orch.harness}`)
                            .h(24)
                            .px(10)
                            .items_center()
                            .rounded(5)
                            .bg(canAuto ? t.solid : t.raised)
                            .text_color(canAuto ? t.solid_foreground : t.dim)
                            .text_size(11)
                            .font_medium()
                            .when(!canAuto, (el) => el.opacity(0.5))
                            .when(hasAccs && !canAuto, (el) => el.tooltip("Only Separate keys are enabled. Choose one below."))
                            .when(canAuto, (el) =>
                              el
                                .cursor_pointer()
                                .hover((s) => s.opacity(0.88))
                                .tooltip(`Launch ${harnessBadgeLabel(orch.harness)} Orchestrator on best available account (Auto)`)
                                .on_click(() => this.openOrchestratorInTab(orch.harness, "auto"))
                            )
                            .child("Launch Auto")
                        )
                    )
                )
                .when(filteredGR.length > 0, (el) =>
                  el.child(
                    v_flex()
                      .w_full()
                      .gap(4)
                      .child(div().text_size(9.5).font_semibold().text_color(t.accent).child("Global Router models"))
                      .child(
                        h_flex()
                          .w_full()
                          .gap(5)
                          .items_center()
                          .flex_wrap()
                          .children(filteredGR.map((gm) => {
                            const ready = gm.status?.ready !== false;
                            const routeInfo = gm.status?.healthy_routes != null && gm.status?.total_routes != null
                              ? `${gm.status.healthy_routes}/${gm.status.total_routes}`
                              : "";
                            return h_flex()
                              .id(`orch-launch-gr-${orch.harness}-${gm.id}`)
                              .h(26)
                              .px(8)
                              .gap(5)
                              .items_center()
                              .flex_none()
                              .rounded(5)
                              .bg(t.selected)
                              .border_1()
                              .border_color(t.accent)
                              .cursor_pointer()
                              .hover((s) => s.opacity(0.85))
                              .tooltip(`Launch ${harnessBadgeLabel(orch.harness)} Orchestrator on Global Router model ${gm.name} (${gm.launchModel})`)
                              .on_click(() => this.openOrchestratorInTab(orch.harness, "auto", gm.name, gm.launchModel))
                              .child(div().size(6).rounded_full().bg(ready ? t.done : t.working).flex_none())
                              .child(div().text_size(11).font_medium().text_color(t.foreground).child(gm.name))
                              .when(Boolean(routeInfo), (chip) => chip.child(div().text_size(9.5).text_color(t.dim).child(routeInfo)));
                          }))
                      )
                  )
                )
                .when(hasAccs && filteredAccs.length > 0, (el) =>
                  el.child(
                    h_flex()
                      .w_full()
                      .gap(5)
                      .items_center()
                      .flex_wrap()
                      .children(filteredAccs.map((acc) => accountQuotaChip(acc, orch.harness)))
                  )
                )
                .when(hasAccs && filteredAccs.length === 0, (el) =>
                  el.child(
                    div()
                      .text_size(10.5)
                      .text_color(t.dim)
                      .child("No matching accounts.")
                  )
                )
                .when(!hasAccs, (el) =>
                  el.child(
                    div()
                      .text_size(10.5)
                      .text_color(t.dim)
                      .child(orch.harness === "opencode" && this.accounts.some(isAPIKeyAccount)
                        ? "No OpenCode accounts available. Check the keys and models allowed in this Space."
                        : `No ${harnessBadgeLabel(orch.harness)} accounts added yet — add one in Settings → Accounts.`)
                  )
                );
            })
          )
          .when(hostProfiles.length > 0, (el) =>
            el.child(
              v_flex()
                .id("orch-launcher-profiles-section")
                .w_full()
                .flex_shrink_0()
                .gap(7)
                .pt(4)
                .border_t(1)
                .border_color(t.border)
                .child(
                  div()
                    .id("orch-launcher-profiles-title")
                    .text_size(11)
                    .font_semibold()
                    .text_color(t.accent)
                    .child("Agent Profiles (Host mode · own prompt, MCP & skills)")
                )
                .children(
                  hostProfiles.map((pr) => {
                    const matchingAccs = this.orchestratorAccounts(pr.harness);
                    const filteredAccs = orchTerms.length > 0
                      ? matchingAccs.filter((a) => accountMatchesSearch(a, orchTerms, this.snapshots?.[a.id]))
                      : matchingAccs;
                    const grModels = this.orchestratorGlobalRouterModels(pr.harness);
                    const filteredGR = orchTerms.length > 0
                      ? grModels.filter((m) => orchTerms.every((term) => `${m.name} ${m.id}`.toLowerCase().includes(term)))
                      : grModels;
                    const hasAccs = matchingAccs.length > 0;
                    const canAuto = matchingAccs.some((a) => !a.manual_only);
                    const proxyLabel = sandboxProxyLabel(pr.sandbox_proxy || "same_as_account", this.proxies);
                    return v_flex()
                      .id(`orch-card-prof-${pr.id}`)
                      .w_full()
                      .flex_shrink_0()
                      .p(10)
                      .gap(7)
                      .rounded(7)
                      .bg(t.surface)
                      .border_1()
                      .border_color(t.border)
                      .child(
                        h_flex()
                          .w_full()
                          .items_center()
                          .justify_between()
                          .gap(8)
                          .child(
                            h_flex()
                              .gap(6)
                              .items_center()
                              .min_w(0)
                              .child(
                                div()
                                  .text_size(12.5)
                                  .font_semibold()
                                  .text_color(t.foreground)
                                  .truncate()
                                  .child(`${harnessBadgeLabel(pr.harness)} · ${pr.name}`)
                              )
                              .child(
                                div()
                                  .px(5)
                                  .py(1)
                                  .rounded(4)
                                  .bg(t.background)
                                  .border_1()
                                  .border_color(t.border)
                                  .text_size(9.5)
                                  .text_color(t.dim)
                                  .flex_none()
                                  .child(orchTerms.length > 0
                                    ? `${filteredAccs.length}/${matchingAccs.length} accs`
                                    : `${matchingAccs.length} ${matchingAccs.length === 1 ? "acc" : "accs"}`)
                              )
                              .child(
                                div()
                                  .px(5)
                                  .py(1)
                                  .rounded(4)
                                  .bg(t.background)
                                  .border_1()
                                  .border_color(t.border)
                                  .text_size(9.5)
                                  .text_color(t.dim)
                                  .flex_none()
                                  .child(proxyLabel)
                              )
                          )
                          .child(
                            h_flex()
                              .gap(5)
                              .items_center()
                              .flex_none()
                              .child(
                                h_flex()
                                  .id(`orch-launch-prof-edit-${pr.id}`)
                                  .h(24)
                                  .px(8)
                                  .items_center()
                                  .rounded(5)
                                  .bg(t.raised)
                                  .border_1()
                                  .border_color(t.border)
                                  .text_size(10.5)
                                  .text_color(t.muted)
                                  .cursor_pointer()
                                  .hover((s) => s.bg(t.hover).text_color(t.foreground))
                                  .on_click(() => {
                                    if (this.overlayId) closeOverlay(this.overlayId);
                                    this.openProfileEditDialog(pr, "general");
                                  })
                                  .child("Edit")
                              )
                              .child(
                                h_flex()
                                  .id(`orch-launch-prof-auto-${pr.id}`)
                                  .h(24)
                                  .px(10)
                                  .items_center()
                                  .rounded(5)
                                  .bg(canAuto ? t.solid : t.raised)
                                  .text_color(canAuto ? t.solid_foreground : t.dim)
                                  .text_size(11)
                                  .font_medium()
                                  .when(!canAuto, (el) => el.opacity(0.5))
                                  .when(hasAccs && !canAuto, (el) => el.tooltip("Only Separate keys are enabled. Choose one below."))
                                  .when(canAuto, (el) =>
                                    el
                                      .cursor_pointer()
                                      .hover((s) => s.opacity(0.88))
                                      .tooltip(`Launch ${harnessBadgeLabel(pr.harness)} · ${pr.name} (Host) on best available account (Auto)`)
                                      .on_click(() => this.openProfileAsOrchestratorInTab(pr, "auto"))
                                  )
                                  .child("Launch Auto")
                              )
                          )
                      )
                      .when(filteredGR.length > 0, (el) =>
                        el.child(
                          v_flex()
                            .w_full()
                            .gap(4)
                            .child(div().text_size(9.5).font_semibold().text_color(t.accent).child("Global Router models"))
                            .child(
                              h_flex()
                                .w_full()
                                .gap(5)
                                .items_center()
                                .flex_wrap()
                                .children(filteredGR.map((gm) => {
                                  const ready = gm.status?.ready !== false;
                                  const routeInfo = gm.status?.healthy_routes != null && gm.status?.total_routes != null
                                    ? `${gm.status.healthy_routes}/${gm.status.total_routes}`
                                    : "";
                                  return h_flex()
                                    .id(`orch-launch-prof-gr-${pr.id}-${gm.id}`)
                                    .h(26)
                                    .px(8)
                                    .gap(5)
                                    .items_center()
                                    .flex_none()
                                    .rounded(5)
                                    .bg(t.selected)
                                    .border_1()
                                    .border_color(t.accent)
                                    .cursor_pointer()
                                    .hover((s) => s.opacity(0.85))
                                    .tooltip(`Launch ${harnessBadgeLabel(pr.harness)} · ${pr.name} (Host) on Global Router model ${gm.name} (${gm.launchModel})`)
                                    .on_click(() => this.openProfileAsOrchestratorInTab(pr, "auto", gm.name, gm.launchModel))
                                    .child(div().size(6).rounded_full().bg(ready ? t.done : t.working).flex_none())
                                    .child(div().text_size(11).font_medium().text_color(t.foreground).child(gm.name))
                                    .when(Boolean(routeInfo), (chip) => chip.child(div().text_size(9.5).text_color(t.dim).child(routeInfo)));
                                }))
                            )
                        )
                      )
                      .when(hasAccs && filteredAccs.length > 0, (el) =>
                        el.child(
                          h_flex()
                            .w_full()
                            .gap(5)
                            .items_center()
                            .flex_wrap()
                            .children(filteredAccs.map((acc) => {
                              const snap = this.snapshots?.[acc.id];
                              return accountQuotaChip(acc, pr.harness, {
                                id: `orch-launch-prof-acc-${pr.id}-${acc.id}`,
                                tooltip: `Launch ${harnessBadgeLabel(pr.harness)} · ${pr.name} (Host) on ${acc.label}${snap?.email ? ` (${snap.email})` : ""}`,
                                onClick: () => this.openProfileAsOrchestratorInTab(pr, acc.id, acc.label),
                              });
                            }))
                        )
                      )
                      .when(hasAccs && filteredAccs.length === 0, (el) =>
                        el.child(
                          div()
                            .text_size(10.5)
                            .text_color(t.dim)
                            .child("No matching accounts.")
                        )
                      )
                      .when(!hasAccs, (el) =>
                        el.child(
                          div()
                            .text_size(10.5)
                            .text_color(t.dim)
                            .child(pr.harness === "opencode" && this.accounts.some(isAPIKeyAccount)
                              ? "No OpenCode accounts available. Check the keys and models allowed in this Space."
                              : `No ${harnessBadgeLabel(pr.harness)} accounts added yet — add one in Settings → Accounts.`)
                        )
                      );
                  })
                )
            )
          )
      );
      })
      .child(
        h_flex()
          .pt(8)
          .border_t(1)
          .border_color(t.border)
          .items_center()
          .justify_between()
          .child(
            div()
              .text_size(10.5)
              .text_color(t.dim)
              .child(this.workerHistoryOpen
                ? "Resume opens the saved chat without sending a message."
                : "Click Launch Auto for best quota, or pick any account chip directly.")
          )
          .child(
            h_flex()
              .id("orch-launcher-done")
              .h(26)
              .px(12)
              .items_center()
              .rounded(6)
              .bg(t.raised)
              .border_1()
              .border_color(t.border)
              .text_size(11)
              .font_medium()
              .text_color(t.foreground)
              .cursor_pointer()
              .hover((s) => s.bg(t.hover))
              .on_click(() => {
                if (this.overlayId) closeOverlay(this.overlayId);
              })
              .child("Done")
          )
      );
  }

  render(cx) {
    if (this.view !== "space-policy" && this.view !== "model-info" &&
        this.target.machine !== selectedMachine(spaces())) {
      if (this.view === "orchestrator-launcher") this.syncWorkerHistoryContext();
      const t = theme();
      return div().size_full().p(8).text_size(11).text_color(t.dim)
        .child(this.view === "bar" ? "Loading Pool…" : "Machine changed. Reopen this Pool view.");
    }
    if (this.view === "auth") return this.renderAuthDialog(cx);
    if (this.view === "import") return this.renderImportDialog(cx);
    if (this.view === "profile-edit") return this.renderProfileEditDialog(cx);
    if (this.view === "space-policy") return this.renderSpacePolicyDialog(cx);
    if (this.view === "settings") return this.renderSettingsDialog(cx);
    if (this.view === "orchestrator-launcher") return this.renderOrchestratorLauncher(cx);
    if (this.view === "model-info") return this.renderModelInfoDialog(cx);
    if (this.view === "limits") return this.renderLimitsDialog(cx);
    if (this.view === "popup") return this.renderPopup(cx);
    return this.renderBar(cx);
  }
}
