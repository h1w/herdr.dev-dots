import { div } from "gpui-kit";
import { Button, Checkbox, Input, InputState, h_flex, v_flex } from "gpui-base";
import { exec, writeTextFile } from "herdr";

const isObject = (value) => value != null && typeof value === "object" && !Array.isArray(value);
const text = (value, fallback = "") => typeof value === "string" ? value : fallback;

function button(t, id, label, onClick, { primary = false, disabled = false, description = label } = {}) {
  return Button.new(id).tab_index(0).disabled(disabled).accessibility_label(description).tooltip(description)
    .h(26).px(7).flex_none().items_center().justify_center().rounded(5).border_1()
    .border_color(primary ? t.solid : t.input).bg(primary ? t.solid : t.raised)
    .text_color(primary ? t.solid_foreground : t.foreground).text_size(11)
    .when(disabled, (el) => el.opacity(0.5))
    .when(!disabled, (el) => el.cursor_pointer().hover((s) => s.opacity(0.82)))
    .on_click(onClick).child(label);
}

const fieldLabel = (t, label) => div().text_size(10).text_color(t.muted).child(label);

function normalizeRoute(route) {
  const provider = typeof route?.provider === "string" && route.provider ? route.provider :
    typeof route?.harness === "string" && route.harness ? route.harness : "";
  if (!isObject(route) || !provider || typeof route.model !== "string" || !route.model) {
    throw new Error("Invalid Global Router route from Herdr Pool.");
  }
  const effort = typeof route.effort === "string" ? route.effort.trim().toLowerCase() : "";
  return {
    provider,
    model: route.model,
    ...(effort ? { effort } : {}),
    enabled: route.enabled !== false,
  };
}

function normalizeModel(model, index) {
  if (!isObject(model) || typeof model.id !== "string" || !model.id || !Array.isArray(model.routes)) {
    throw new Error(`Invalid Global Router model at position ${index + 1}.`);
  }
  const levels = Array.isArray(model.reasoning_levels)
    ? model.reasoning_levels.filter((level) => typeof level === "string" && level.trim()).map((level) => level.trim())
    : [];
  return {
    id: model.id,
    name: text(model.name) || model.id,
    kind: model.kind === "native" ? "native" : "api_pool",
    enabled: model.enabled !== false,
    strategy: ["", "smallest_first", "largest_first"].includes(model.strategy) ? model.strategy : "",
    tier: ["auto", "paid", "free"].includes(model.tier) ? model.tier : "auto",
    note: text(model.note),
    card_model: text(model.card_model),
    ...(levels.length ? { reasoning_levels: levels } : {}),
    routes: model.routes.map(normalizeRoute),
  };
}

function normalizeModels(models) {
  if (!Array.isArray(models)) throw new Error("Invalid Global Router models from Herdr Pool.");
  const seen = new Set();
  return models.map((model, index) => {
    const normalized = normalizeModel(model, index);
    if (seen.has(normalized.id)) throw new Error("Duplicate Global Router model ID from Herdr Pool.");
    seen.add(normalized.id);
    return normalized;
  });
}

function normalizeSources(raw) {
  const normalizeModels = (models) => Array.isArray(models)
    ? models.filter((model) => isObject(model) && typeof model.id === "string" && model.id)
      .map((model) => ({
        id: model.id,
        name: text(model.name) || model.id,
        reasoning_levels: Array.isArray(model.reasoning_levels)
          ? model.reasoning_levels.filter((level) => typeof level === "string" && level.trim()).map((level) => level.trim().toLowerCase())
          : [],
      }))
    : [];
  const apiProviders = Array.isArray(raw?.api_providers) ? raw.api_providers : [];
  const nativeHarnesses = Array.isArray(raw?.native_harnesses) ? raw.native_harnesses : [];
  return {
    api_providers: apiProviders.filter(isObject).map((provider) => {
      const id = text(provider.id);
      return { id, label: text(provider.label) || id, models: normalizeModels(provider.models) };
    }).filter((provider) => provider.id),
    native_harnesses: nativeHarnesses.filter(isObject).map((harness) => {
      const id = text(harness.harness) || text(harness.id);
      return { harness: id, label: text(harness.label) || id, models: normalizeModels(harness.models) };
    }).filter((harness) => harness.harness),
  };
}

function normalizeModelStatus(raw) {
  const result = {};
  if (!isObject(raw)) return result;
  for (const [id, value] of Object.entries(raw)) {
    if (!isObject(value)) continue;
    const count = (number) => typeof number === "number" && Number.isFinite(number) ? number : null;
    const routeStatus = Array.isArray(value.route_status)
      ? value.route_status.map((item) => isObject(item)
        ? { ready: item.ready === true, missing: item.missing === true, reason: text(item.reason) }
        : { ready: false, missing: false, reason: "" })
      : [];
    result[id] = {
      ready: value.ready === true,
      healthy_routes: count(value.healthy_routes),
      total_routes: count(value.total_routes),
      missing_routes: count(value.missing_routes) ?? 0,
      reason: text(value.reason),
      route_status: routeStatus,
    };
  }
  return result;
}

function normalizeStatus(data) {
  if (!isObject(data) || !isObject(data.config)) {
    throw new Error("Invalid Global Router response from Herdr Pool.");
  }
  const config = data.config;
  if (!Number.isSafeInteger(config.revision) || config.revision < 0) {
    throw new Error("Invalid Global Router revision from Herdr Pool.");
  }
  return {
    config: {
      version: Number.isSafeInteger(config.version) ? config.version : 1,
      revision: config.revision,
      strict_jev: config.strict_jev === true,
      models: normalizeModels(config.models),
    },
    model_status: normalizeModelStatus(data.model_status),
    sources: normalizeSources(data.sources),
  };
}

async function defaultWithPrivateTempFile(filename, content, errMsg, fn) {
  const temp = await exec("mktemp", ["-d"], { timeout: 5000 });
  const dir = (temp.stdout || "").trim();
  if (temp.code !== 0 || !dir.startsWith("/")) {
    throw new Error(errMsg);
  }
  const path = `${dir}/${filename}`;
  try {
    await writeTextFile(path, content, null);
    return await fn(path);
  } finally {
    await exec("rm", ["-f", "--", path], { timeout: 5000 }).catch(() => {});
    await exec("rmdir", ["--", dir], { timeout: 5000 }).catch(() => {});
  }
}

function strategyLabel(strategy) {
  return strategy === "largest_first" ? "largest_first" :
    strategy === "smallest_first" ? "smallest_first" : "smallest_first";
}

function slugifyModelName(name) {
  const cleaned = String(name || "").toLowerCase().trim()
    .replace(/[^a-z0-9._-]+/g, "-")
    .replace(/^[._-]+/, "")
    .replace(/-+/g, "-");
  return cleaned.slice(0, 64);
}

function isCommandCodeAnthropicOnly(modelId) {
  const raw = String(modelId || "").trim().toLowerCase().replace(/^commandcode\//, "");
  return raw.startsWith("claude-") || raw.startsWith("anthropic/claude");
}

function routeProtocol(provider, modelId) {
  const p = String(provider || "").trim();
  if (p === "google-ai-studio") return "gemini";
  if (p === "commandcode" && isCommandCodeAnthropicOnly(modelId)) return "anthropic";
  return "openai";
}

const MODEL_LIST_PAGE_SIZE = 50;

const ROUTE_EFFORT_OPTIONS = [
  { value: "", label: "Auto" },
  { value: "off", label: "Off" },
  { value: "low", label: "Low" },
  { value: "medium", label: "Medium" },
  { value: "high", label: "High" },
  { value: "xhigh", label: "XHigh" },
  { value: "max", label: "Max" },
];

function effortPillLabel(effort) {
  const clean = String(effort || "").trim().toLowerCase();
  if (!clean) return "Auto";
  const found = ROUTE_EFFORT_OPTIONS.find((item) => item.value === clean);
  return found ? found.label : clean;
}

const EFFORT_RANK = { off: 0, none: 0, disabled: 0, minimal: 1, low: 2, medium: 3, high: 4, xhigh: 5, max: 6 };

function detectNativeRouteEffort(route) {
  if (typeof route?.effort === "string" && route.effort.trim()) return route.effort.trim().toLowerCase();
  const model = String(route?.model || "").trim();
  const dash = model.lastIndexOf("-");
  if (dash <= 0 || dash === model.length - 1) return "";
  const suffix = model.slice(dash + 1).toLowerCase();
  return ["off", "minimal", "low", "medium", "high", "xhigh", "max"].includes(suffix) ? suffix : "";
}

function nativeEffortSummary(model) {
  if (model?.kind !== "native" || !Array.isArray(model.routes) || model.routes.length < 2) return null;
  const harnesses = new Set(model.routes.map((r) => String(r.provider || r.harness || "").toLowerCase()));
  if (harnesses.size !== 1) return null;
  const seen = new Set();
  const levels = [];
  let defaultIndex = -1;
  for (let i = 0; i < model.routes.length; i++) {
    const route = model.routes[i];
    const eff = detectNativeRouteEffort(route);
    if (!eff) return null;
    if (route.enabled === false) continue;
    if (seen.has(eff)) return null;
    seen.add(eff);
    levels.push(eff);
    if (defaultIndex < 0) defaultIndex = i;
  }
  levels.sort((a, b) => (EFFORT_RANK[a] ?? 99) - (EFFORT_RANK[b] ?? 99));
  return { levels, defaultIndex };
}

function matchesSearchQuery(haystack, query) {
  const tokens = String(query || "").trim().toLowerCase().split(/\s+/).filter(Boolean);
  if (!tokens.length) return true;
  const target = String(haystack || "").toLowerCase();
  return tokens.every((token) => target.includes(token));
}

export class GlobalRouterPanel {
  constructor(target, {
    allowChanges = () => true,
    withPrivateTempFile = defaultWithPrivateTempFile,
    idPrefix = "gr",
  } = {}) {
    this.target = target;
    this.allowChanges = allowChanges;
    this.withPrivateTempFile = withPrivateTempFile;
    this.idPrefix = idPrefix;
    this.status = null;
    this.loading = false;
    this.loaded = false;
    this.busy = false;
    this.error = "";
    this.notice = "";
    this.formError = "";
    this.draft = null;
    this.expandedId = null;
    this.listQuery = "";
    this.listPage = 0;
    this.generation = 0;

    this.idInput = InputState.new({ placeholder: "Model ID (slug, e.g. deepseek-v4.1-flash-1214)" });
    this.nameInput = InputState.new({ placeholder: "Display name (e.g. DeepSeek V4.1 Flash 1214)" });
    this.noteInput = InputState.new({ placeholder: "Optional JEV note" });
    this.cardModelInput = InputState.new({ placeholder: "Optional model-card alias" });
    this.customModelInput = InputState.new({ placeholder: "Custom model ID (optional, if not in list)" });
    this.modelSearchInput = InputState.new({ placeholder: "Search models (e.g. deepseek)…" });
    this.quickSearchInput = InputState.new({ placeholder: "Quick add: search across ALL providers (e.g. deepseek 1214)…" });
    this.listSearchInput = InputState.new({ placeholder: "Filter configured models…" });
    this.inputs = [
      this.idInput, this.nameInput, this.noteInput, this.cardModelInput,
      this.customModelInput, this.modelSearchInput, this.quickSearchInput, this.listSearchInput,
    ];
    this.idInput.on("change", (_event, cx) => {
      if (this.draft) {
        this.draft.id = this.idInput.value();
        this.draft.idTouched = true;
      }
      cx?.notify?.();
    });
    this.nameInput.on("change", (_event, cx) => {
      if (this.draft) {
        const nextName = this.nameInput.value();
        this.draft.name = nextName;
        if (!this.draft.originalId && !this.draft.idTouched) {
          const slug = slugifyModelName(nextName);
          this.draft.id = slug;
          this.idInput.set_value(slug);
        }
      }
      cx?.notify?.();
    });
    this.noteInput.on("change", (_event, cx) => {
      if (this.draft) this.draft.note = this.noteInput.value();
      cx?.notify?.();
    });
    this.cardModelInput.on("change", (_event, cx) => {
      if (this.draft) this.draft.card_model = this.cardModelInput.value();
      cx?.notify?.();
    });
    this.customModelInput.on("change", (_event, cx) => {
      if (this.formError) this.formError = "";
      cx?.notify?.();
    });
    this.customModelInput.on("submit", (_event, cx) => this.addRoute(cx));
    this.modelSearchInput.on("change", (_event, cx) => {
      if (this.draft) this.draft.modelQuery = this.modelSearchInput.value();
      cx?.notify?.();
    });
    this.quickSearchInput.on("change", (_event, cx) => {
      if (this.draft) this.draft.quickQuery = this.quickSearchInput.value();
      cx?.notify?.();
    });
    this.listSearchInput.on("change", (_event, cx) => {
      this.listQuery = this.listSearchInput.value();
      this.listPage = 0;
      cx?.notify?.();
    });
  }

  get remote() {
    return Boolean(this.target?.machine);
  }

  get canEdit() {
    return !this.remote && !this.busy && Boolean(this.status) && this.allowChanges();
  }

  get config() {
    return this.status?.config ?? null;
  }

  _spawn(cx, work) {
    if (cx && typeof cx.spawn === "function") {
      return cx.spawn(async (spawnedCx) => work(spawnedCx ?? cx));
    }
    const fallback = cx ?? { notify() {} };
    return Promise.resolve().then(() => work(fallback));
  }

  setTarget(target) {
    if (this.target === target) return;
    this.target = target;
    this.generation++;
    this.status = null;
    this.loading = false;
    this.loaded = false;
    this.busy = false;
    this.error = "";
    this.notice = "";
    this.formError = "";
    this.draft = null;
    this.expandedId = null;
    this.listQuery = "";
    this.listPage = 0;
    this.listSearchInput.set_value("");
  }

  close() {
    this.generation++;
    this.draft = null;
    this.busy = false;
    for (const input of this.inputs) {
      try { input?.release?.(); } catch (_error) {}
    }
  }

  acceptStatus(data) {
    const next = normalizeStatus(data);
    this.status = next;
    this.loaded = true;
    return next;
  }

  refresh(cx) {
    if (this.busy) return Promise.resolve(false);
    const generation = ++this.generation;
    const target = this.target;
    this.loading = true;
    this.error = "";
    cx?.notify?.();
    return this._spawn(cx, async (spawnedCx) => {
      try {
        const data = await target.pool(["global-router", "status"]);
        if (generation !== this.generation || target !== this.target) return false;
        this.acceptStatus(data);
        return true;
      } catch (error) {
        if (generation !== this.generation || target !== this.target) return false;
        this.error = `Could not load Global Router · ${String(error?.message || error)}`;
        this.loaded = true;
        return false;
      } finally {
        if (generation === this.generation && target === this.target) {
          this.loading = false;
          spawnedCx?.notify?.();
        }
      }
    });
  }

  _write(cx, { prefix, run, onSuccess = null, reloadOnError = true }) {
    if (this.busy) return Promise.resolve(false);
    const target = this.target;
    const generation = this.generation;
    this.busy = true;
    this.error = "";
    this.notice = "";
    cx?.notify?.();
    return this._spawn(cx, async (spawnedCx) => {
      try {
        const data = await run(target);
        if (generation !== this.generation || target !== this.target) return false;
        this.acceptStatus(data);
        onSuccess?.(spawnedCx);
        return true;
      } catch (error) {
        if (generation !== this.generation || target !== this.target) return false;
        const message = String(error?.message || error);
        const conflict = /revision conflict|expected \d+, current \d+|stale revision|revision mismatch/i.test(message);
        this.error = prefix ? `${prefix} · ${message}` : message;
        let latest = null;
        if (reloadOnError) {
          try {
            const data = await target.pool(["global-router", "status"]);
            if (generation === this.generation && target === this.target) {
              latest = this.acceptStatus(data);
            }
          } catch (_error) {
            // Keep the write error visible even if the recovery read also fails.
          }
        }
        if (latest && this.draft && latest.config.revision !== this.draft.revision) {
          this.draft.revision = latest.config.revision;
        }
        if (conflict && latest) {
          this.notice = "Reloaded the latest Global Router settings after a revision conflict.";
        }
        return false;
      } finally {
        if (generation === this.generation && target === this.target) {
          this.busy = false;
          spawnedCx?.notify?.();
        }
      }
    });
  }

  seedFromProviders(cx) {
    if (!this.canEdit) return Promise.resolve(false);
    return this._write(cx, {
      prefix: "Could not import Global Router models",
      run: (target) => target.pool(["global-router", "seed", "--apply"]),
      onSuccess: () => {
        this.draft = null;
        this.formError = "";
        this.notice = "Imported Global Router models from providers.";
      },
    });
  }

  protocolHint(sourceId) {
    switch (sourceId) {
      case "google-ai-studio":
        return "All enabled Google AI Studio keys auto-rotate with quota_project (cannot be mixed with other providers)";
      case "zcode":
        return "All enabled ZCode accounts auto-rotate (can be combined with OpenAI-compatible providers)";
      case "commandcode":
        return "All enabled Command Code accounts auto-rotate (chat models like DeepSeek/GLM/Qwen combine with OpenAI-compatible providers; Claude uses Anthropic Messages)";
      default:
        return "";
    }
  }

  toggleStrict(enabled, cx) {
    const config = this.config;
    if (!this.canEdit || !config || (config.strict_jev === true) === enabled) return Promise.resolve(false);
    const revision = config.revision;
    return this._write(cx, {
      prefix: "Could not update Strict Global Router mode",
      run: (target) => target.pool([
        "global-router", "set-strict", `--enabled=${enabled ? "true" : "false"}`, `--revision=${revision}`,
      ]),
      onSuccess: () => {
        this.notice = enabled ? "Strict Global Router enabled." : "Strict Global Router disabled.";
      },
    });
  }

  toggleModel(model, enabled, cx) {
    const config = this.config;
    if (!this.canEdit || !config || (model.enabled !== false) === enabled) return Promise.resolve(false);
    const revision = config.revision;
    const label = model.name || model.id;
    return this._write(cx, {
      prefix: `Could not update ${label}`,
      run: (target) => target.pool([
        "global-router", "toggle", `--id=${model.id}`, `--enabled=${enabled ? "true" : "false"}`, `--revision=${revision}`,
      ]),
      onSuccess: () => {
        this.notice = `${label} ${enabled ? "enabled" : "disabled"}.`;
      },
    });
  }

  deleteModel(model, cx) {
    const config = this.config;
    if (!this.canEdit || !config) return Promise.resolve(false);
    const revision = config.revision;
    const label = model.name || model.id;
    return this._write(cx, {
      prefix: `Could not delete ${label}`,
      run: (target) => target.pool([
        "global-router", "remove", `--id=${model.id}`, `--revision=${revision}`,
      ]),
      onSuccess: () => {
        if (this.expandedId === model.id) this.expandedId = null;
        if (this.draft?.originalId === model.id) {
          this.draft = null;
          this.formError = "";
        }
        this.notice = `Deleted Global Router model ${label}.`;
      },
    });
  }

  beginEdit(model, cx) {
    const config = this.config;
    if (!this.canEdit || !config) return;
    this.error = "";
    this.notice = "";
    this.formError = "";
    this.draft = {
      originalId: model?.id ?? null,
      revision: config.revision,
      id: model?.id ?? "",
      idTouched: Boolean(model?.id),
      name: model?.name ?? "",
      kind: model?.kind === "native" ? "native" : "api_pool",
      enabled: model?.enabled !== false,
      strategy: ["", "smallest_first", "largest_first"].includes(model?.strategy) ? model.strategy : "",
      tier: ["auto", "paid", "free"].includes(model?.tier) ? model.tier : "auto",
      note: model?.note ?? "",
      card_model: model?.card_model ?? "",
      reasoning_levels: Array.isArray(model?.reasoning_levels) ? [...model.reasoning_levels] : [],
      routes: (model?.routes ?? []).map((route) => ({
        provider: route.provider,
        model: route.model,
        ...(typeof route.effort === "string" && route.effort.trim() ? { effort: route.effort.trim().toLowerCase() } : {}),
        enabled: route.enabled !== false,
      })),
      source: "",
      model: "",
      modelQuery: "",
      quickQuery: "",
      picker: "",
      showAdvanced: Boolean(model?.note || model?.card_model),
    };
    this.idInput.set_value(this.draft.id);
    this.nameInput.set_value(this.draft.name);
    this.noteInput.set_value(this.draft.note);
    this.cardModelInput.set_value(this.draft.card_model);
    this.customModelInput.set_value("");
    this.modelSearchInput.set_value("");
    this.quickSearchInput.set_value("");
    cx?.notify?.();
  }

  dismissEditor(cx) {
    this.draft = null;
    this.formError = "";
    cx?.notify?.();
  }

  syncDraftFromInputs() {
    if (!this.draft) return;
    this.draft.id = this.idInput.value();
    this.draft.name = this.nameInput.value();
    this.draft.note = this.noteInput.value();
    this.draft.card_model = this.cardModelInput.value();
  }

  sourceOptions() {
    const sources = this.status?.sources;
    if (this.draft?.kind === "native") {
      return (sources?.native_harnesses ?? []).map((harness) => ({
        id: harness.harness,
        label: harness.label || harness.harness,
        models: harness.models,
      }));
    }
    return (sources?.api_providers ?? []).map((provider) => ({
      id: provider.id,
      label: provider.label || provider.id,
      models: provider.models,
    }));
  }

  sourceLabel(id) {
    const api = this.status?.sources?.api_providers?.find((provider) => provider.id === id);
    if (api) return api.label || api.id;
    const native = this.status?.sources?.native_harnesses?.find((harness) => harness.harness === id);
    if (native) return native.label || native.harness;
    return id;
  }

  sourceModelMeta(sourceId, modelId) {
    const source = this.sourceOptions().find((item) => item.id === sourceId);
    if (!source) return null;
    return (source.models ?? []).find((item) => item.id === modelId) ?? null;
  }

  compatibilityError(sourceId, modelId) {
    const draft = this.draft;
    if (!draft || draft.kind !== "api_pool" || !draft.routes.length) return "";
    const nextProto = routeProtocol(sourceId, modelId);
    const existingProto = routeProtocol(draft.routes[0].provider, draft.routes[0].model);
    if (nextProto === existingProto) return "";
    return nextProto === "gemini" || existingProto === "gemini"
      ? "Google AI Studio keys already auto-rotate together and cannot be mixed with other providers."
      : "Anthropic-only Command Code Claude models cannot be mixed with OpenAI-compatible providers.";
  }

  addRouteEntry(sourceId, modelId, displayName, cx) {
    const draft = this.draft;
    if (!draft || !this.canEdit) return false;
    this.formError = "";
    if (!sourceId || !modelId) return false;
    if (draft.routes.some((route) => route.provider === sourceId && route.model === modelId)) {
      this.formError = "That route is already in the list.";
      cx?.notify?.();
      return false;
    }
    const compatErr = this.compatibilityError(sourceId, modelId);
    if (compatErr) {
      this.formError = compatErr;
      cx?.notify?.();
      return false;
    }
    draft.routes.push({ provider: sourceId, model: modelId, enabled: true });
    if (!draft.originalId && !String(draft.name || "").trim() && !String(draft.id || "").trim()) {
      const suggestedName = String(displayName || modelId).trim();
      const baseSlug = slugifyModelName(modelId.includes("/") ? modelId.split("/").at(-1) : modelId);
      draft.name = suggestedName;
      draft.id = baseSlug;
      this.nameInput.set_value(suggestedName);
      this.idInput.set_value(baseSlug);
    }
    cx?.notify?.();
    return true;
  }

  quickSearchMatches() {
    const draft = this.draft;
    const query = String(draft?.quickQuery || "").trim();
    if (!draft || !query) return [];
    const results = [];
    for (const source of this.sourceOptions()) {
      for (const model of source.models ?? []) {
        const hay = `${source.label} ${source.id} ${model.name} ${model.id}`;
        if (!matchesSearchQuery(hay, query)) continue;
        results.push({
          sourceId: source.id,
          sourceLabel: source.label,
          modelId: model.id,
          modelName: model.name,
          reasoningLevels: model.reasoning_levels ?? [],
        });
      }
    }
    return results;
  }

  addRoute(cx) {
    const draft = this.draft;
    if (!draft || !this.canEdit) return;
    this.formError = "";
    const sourceId = draft.source;
    const sources = this.sourceOptions();
    const source = sources.find((item) => item.id === sourceId);
    if (!source) {
      this.formError = draft.kind === "native"
        ? "Choose a harness before adding a route."
        : "Choose a provider before adding a route.";
      cx?.notify?.();
      return;
    }
    const custom = String(this.customModelInput.value() || "").trim();
    const modelId = custom || String(draft.model || "").trim();
    if (!modelId) {
      this.formError = "Choose a model or enter a custom model ID.";
      cx?.notify?.();
      return;
    }
    const meta = (source.models ?? []).find((item) => item.id === modelId);
    if (!this.addRouteEntry(sourceId, modelId, meta?.name || modelId, cx)) return;
    draft.model = "";
    draft.modelQuery = "";
    this.customModelInput.set_value("");
    this.modelSearchInput.set_value("");
    draft.picker = "";
    cx?.notify?.();
  }

  moveRoute(index, offset, cx) {
    const draft = this.draft;
    if (!draft || !this.canEdit) return;
    const target = index + offset;
    if (index < 0 || index >= draft.routes.length || target < 0 || target >= draft.routes.length) return;
    const [route] = draft.routes.splice(index, 1);
    draft.routes.splice(target, 0, route);
    cx?.notify?.();
  }

  removeRoute(index, cx) {
    const draft = this.draft;
    if (!draft || !this.canEdit || index < 0 || index >= draft.routes.length) return;
    draft.routes.splice(index, 1);
    cx?.notify?.();
  }

  saveDraft(cx) {
    const draft = this.draft;
    const config = this.config;
    if (!draft || !config || !this.canEdit) return Promise.resolve(false);
    this.syncDraftFromInputs();
    this.formError = "";
    const id = String(draft.id || "").trim();
    const name = String(draft.name || "").trim() || id;
    if (!id) this.formError = "Model ID is required.";
    else if (!/^[a-z0-9][a-z0-9._-]{0,63}$/.test(id)) {
      this.formError = "Model ID must be a lowercase slug up to 64 chars (a-z, 0-9, '.', '_' or '-').";
    }
    if (!this.formError && config.models.some((model) => model.id === id && model.id !== draft.originalId)) {
      this.formError = `A model with ID ${id} already exists.`;
    }
    if (!this.formError && !draft.routes.length) this.formError = "Add at least one route.";
    if (!this.formError) {
      const seen = new Set();
      for (const route of draft.routes) {
        const provider = String(route.provider || "").trim();
        const model = String(route.model || "").trim();
        if (!provider || !model) {
          this.formError = "Every route needs a provider or harness and a model.";
          break;
        }
        const key = `${provider}\u0000${model}`;
        if (seen.has(key)) {
          this.formError = `Duplicate route ${provider} · ${model}.`;
          break;
        }
        seen.add(key);
      }
    }
    if (this.formError) {
      cx?.notify?.();
      return Promise.resolve(false);
    }
    const kind = draft.kind === "native" ? "native" : "api_pool";
    const serializeRoute = (route, modelKind) => {
      const targetId = String(route.provider || "");
      const modelId = String(route.model || "");
      const effort = String(route.effort || "").trim().toLowerCase();
      const enabled = route.enabled !== false;
      const base = modelKind === "native"
        ? { harness: targetId, model: modelId, enabled }
        : { provider: targetId, model: modelId, enabled };
      return effort ? { ...base, effort } : base;
    };
    const serializeModel = (entry) => {
      const entryKind = entry.kind === "native" ? "native" : "api_pool";
      const levels = Array.isArray(entry.reasoning_levels)
        ? entry.reasoning_levels.filter((level) => typeof level === "string" && level.trim()).map((level) => level.trim())
        : [];
      return {
        id: entry.id,
        name: entry.name,
        kind: entryKind,
        enabled: entry.enabled !== false,
        strategy: ["", "smallest_first", "largest_first"].includes(entry.strategy) ? entry.strategy : "",
        tier: ["auto", "paid", "free"].includes(entry.tier) ? entry.tier : "auto",
        note: String(entry.note || ""),
        card_model: String(entry.card_model || ""),
        ...(levels.length ? { reasoning_levels: levels } : {}),
        routes: (entry.routes ?? []).map((route) => serializeRoute(route, entryKind)),
      };
    };
    const model = serializeModel({
      id,
      name,
      kind,
      enabled: draft.enabled !== false,
      strategy: draft.strategy,
      tier: draft.tier,
      note: draft.note,
      card_model: draft.card_model,
      reasoning_levels: draft.reasoning_levels,
      routes: draft.routes,
    });
    const hasOriginal = Boolean(draft.originalId && config.models.some((row) => row.id === draft.originalId));
    const models = hasOriginal
      ? config.models.map((row) => row.id === draft.originalId ? model : serializeModel(row))
      : [...config.models.map(serializeModel), model];
    const revision = draft.revision ?? config.revision;
    const payload = {
      version: config.version,
      revision,
      strict_jev: config.strict_jev,
      models,
    };
    return this._write(cx, {
      prefix: "Could not save Global Router model",
      run: (target) => this.withPrivateTempFile(
        "global-router.json",
        JSON.stringify(payload, null, 2),
        "Could not create a private Global Router config file.",
        (path) => target.pool(["global-router", "save", `--revision=${revision}`, `--file=${path}`]),
      ),
      onSuccess: () => {
        this.draft = null;
        this.formError = "";
        this.notice = `Saved Global Router model ${name}.`;
      },
    });
  }

  renderStrictBanner(t) {
    const p = this.idPrefix;
    const strict = this.config?.strict_jev === true;
    const disabled = !this.canEdit;
    return h_flex().id(`${p}-strict-banner`).w_full().flex_shrink_0().gap(8).items_center().p(9)
      .border_t(1).border_color(t.border).bg(strict ? t.selected : t.background)
      .child(Checkbox.new(`${p}-strict-toggle`).tab_index(0).checked(strict).disabled(disabled)
        .accessibility_label("Strict Global Router (JEV & orchestrators · ignore legacy per-account checkboxes)")
        .on_change((enabled, cx) => {
          if (enabled === strict) return;
          this.toggleStrict(enabled, cx);
        })
        .child(div().size(15).flex().items_center().justify_center().rounded(3).border_1()
          .border_color(strict ? t.accent : t.input).bg(strict ? t.accent : t.surface)
          .text_color(t.solid_foreground).text_size(11).child(strict ? "✓" : "")))
      .child(v_flex().flex_1().min_w(0).gap(1)
        .child(div().text_size(11.5).font_medium().text_color(t.foreground)
          .child("Strict Global Router (JEV & orchestrators · ignore legacy per-account checkboxes)"))
        .child(div().text_size(10).text_color(t.muted)
          .child(strict
            ? "Enabled · JEV and orchestrators use only Global Router models (overrideable per Space)"
            : "Disabled · legacy per-account checkboxes still apply (overrideable per Space)")));
  }

  renderInput(t, input, id, disabled) {
    return Input.new(input).id(id).w_full().h(28).px(7).rounded(5).border_1()
      .border_color(t.input).bg(t.background).text_color(t.foreground).text_size(11)
      .disabled(disabled);
  }

  renderSelector(t, label, key, value, options, onPick, disabled, {
    placeholder = "Select…",
    searchable = false,
    searchInput = null,
    searchQuery = "",
    maxVisible = 60,
  } = {}) {
    const p = this.idPrefix;
    const draft = this.draft;
    const open = draft.picker === key;
    const current = options.find((option) => option.value === value);
    const displayLabel = current ? current.label : (value || placeholder);
    const isPlaceholder = !current && !value;
    const filtered = searchable && searchQuery
      ? options.filter((option) => matchesSearchQuery(`${option.label} ${option.value}`, searchQuery))
      : options;
    const visible = filtered.slice(0, maxVisible);
    const trigger = Button.new(`${p}-${key}`).tab_index(0).disabled(disabled)
      .accessibility_label(`${label}: ${displayLabel}`).tooltip(displayLabel)
      .w_full().h(28).px(7).gap(4).items_center().rounded(5).border_1()
      .border_color(open ? t.accent : t.input).bg(t.background)
      .text_size(11).text_color(isPlaceholder ? t.dim : t.foreground)
      .when(!disabled, (el) => el.cursor_pointer().hover((s) => s.bg(t.hover)))
      .on_click((_event, cx) => {
        if (disabled) return;
        draft.picker = open ? "" : key;
        if (searchable && draft.picker === key) {
          draft.modelQuery = "";
          searchInput?.set_value?.("");
          cx?.timer?.after?.(30, () => {
            if (this.draft?.picker === key) searchInput?.focus?.();
          });
        }
        cx.notify();
      })
      .child(div().flex_1().min_w(0).truncate().child(displayLabel))
      .child(div().flex_none().text_color(t.muted).child(open ? "⌃" : "⌄"));
    return v_flex().flex_1().min_w(120).gap(3)
      .child(fieldLabel(t, label))
      .child(trigger)
      .when(open, (el) => el.child(v_flex().id(`${p}-${key}-options`).w_full().flex_shrink_0().gap(3).p(5)
        .rounded(5).bg(t.popover ?? t.surface).border_1().border_color(t.border)
        .on_scroll_wheel((_event, cx) => { cx?.stop_propagation?.(); })
        .when(searchable && Boolean(searchInput), (box) => box
          .child(Input.new(searchInput).id(`${p}-${key}-search`).w_full().h(26).px(7).rounded(4).border_1()
            .border_color(t.input).bg(t.background).text_color(t.foreground).text_size(11)
            .disabled(disabled))
          .child(div().text_size(9.5).text_color(t.muted).child(
            filtered.length === 0
              ? "No matching models · enter a custom ID below"
              : filtered.length > maxVisible
                ? `Showing ${visible.length} of ${filtered.length} models · type to filter`
                : `${filtered.length} model${filtered.length === 1 ? "" : "s"}`)))
        .child(div().id(`${p}-${key}-scroll`).w_full().max_h(220).overflow_y_scroll()
          .child(v_flex().w_full().gap(2)
            .children(visible.map((option) => Button.new(`${p}-${key}-${option.key}`).tab_index(0)
              .disabled(disabled).selected(option.value === value)
              .accessibility_label(option.label).tooltip(option.tooltip ?? option.label)
              .h(24).w_full().flex_none().px(7).gap(6).items_center().rounded(4)
              .bg(option.value === value ? t.selected : t.background)
              .text_size(11).text_color(t.foreground)
              .when(!disabled, (child) => child.cursor_pointer().hover((s) => s.bg(t.hover)))
              .on_click((_event, cx) => {
                if (disabled) return;
                onPick(option.value);
                draft.picker = "";
                cx.notify();
              })
              .child(div().flex_1().min_w(0).truncate().child(option.label))
              .when(Boolean(option.badge), (child) => child.child(
                div().flex_none().text_size(9.5).text_color(t.dim).child(option.badge)))))))));
  }

  renderEditor(t) {
    const p = this.idPrefix;
    const draft = this.draft;
    const disabled = !this.canEdit;
    const sources = this.sourceOptions();
    const source = sources.find((item) => item.id === draft.source);
    const sourceKind = draft.kind === "native" ? "Harness" : "Provider";
    const protocolHint = this.protocolHint(draft.source);
    const strategyOptions = [
      { key: "inherit", value: "", label: "Inherit (smallest_first)" },
      { key: "smallest_first", value: "smallest_first", label: "smallest_first" },
      { key: "largest_first", value: "largest_first", label: "largest_first" },
    ];
    const kindOptions = [
      { key: "api_pool", value: "api_pool", label: "api_pool" },
      { key: "native", value: "native", label: "native" },
    ];
    const tierOptions = [
      { key: "auto", value: "auto", label: "auto" },
      { key: "paid", value: "paid", label: "paid" },
      { key: "free", value: "free", label: "free" },
    ];
    const sourceOptions = sources.map((item) => ({
      key: item.id,
      value: item.id,
      label: item.label,
      badge: item.models?.length ? String(item.models.length) : "",
    }));
    const modelOptions = (source?.models ?? []).map((model) => ({
      key: model.id,
      value: model.id,
      label: model.name && model.name !== model.id ? `${model.name} · ${model.id}` : model.id,
      tooltip: model.id,
    }));
    const field = (label, child) => v_flex().flex_1().min_w(120).gap(3)
      .child(fieldLabel(t, label)).child(child);

    const quickMatches = this.quickSearchMatches();
    const quickVisible = quickMatches.slice(0, 40);
    const hasQuickQuery = Boolean(String(draft.quickQuery || "").trim());

    return v_flex().id(`${p}-editor`).w_full().flex_shrink_0().gap(7).p(9)
      .border_t(1).border_color(t.border).bg(t.selected)
      .child(h_flex().w_full().flex_shrink_0().items_center().justify_between().gap(8)
        .child(div().text_size(12).font_semibold().text_color(t.foreground)
          .child(draft.originalId ? "Edit Global Router model" : "Add Global Router model"))
        .child(button(t, `${p}-advanced-toggle`, draft.showAdvanced ? "▾ Optional fields" : "▸ Optional fields",
          (_event, cx) => {
            draft.showAdvanced = !draft.showAdvanced;
            cx?.notify?.();
          }, { description: "Toggle optional JEV note and model-card alias fields" })))
      .child(h_flex().w_full().flex_shrink_0().gap(7).flex_wrap()
        .child(field("Display Name", this.renderInput(t, this.nameInput, `${p}-name`, disabled)))
        .child(field("ID (slug)", this.renderInput(t, this.idInput, `${p}-id`, disabled))))
      .child(h_flex().w_full().flex_shrink_0().gap(7).flex_wrap()
        .child(this.renderSelector(t, "Kind", "kind", draft.kind,
          kindOptions.map((option) => ({ ...option, key: `${option.key}` })), (value) => {
            if (draft.kind === value) return;
            draft.kind = value;
            draft.source = "";
            draft.model = "";
            draft.modelQuery = "";
            draft.quickQuery = "";
            this.modelSearchInput.set_value("");
            this.quickSearchInput.set_value("");
            draft.picker = "";
          }, disabled))
        .child(this.renderSelector(t, "Strategy", "strategy", draft.strategy, strategyOptions, (value) => {
          draft.strategy = value;
        }, disabled))
        .child(this.renderSelector(t, "Tier", "tier", draft.tier, tierOptions, (value) => {
          draft.tier = value;
        }, disabled)))
      .when(Boolean(draft.showAdvanced), (el) => el.child(h_flex().w_full().flex_shrink_0().gap(7).flex_wrap()
        .child(field("JEV Note (optional)", this.renderInput(t, this.noteInput, `${p}-note`, disabled)))
        .child(field("Card Model alias (optional)", this.renderInput(t, this.cardModelInput, `${p}-card-model`, disabled)))))
      .child(v_flex().w_full().flex_shrink_0().gap(6).p(8).rounded(6).bg(t.background).border_1().border_color(t.border)
        .child(h_flex().w_full().flex_shrink_0().items_center().justify_between().gap(6)
          .child(div().text_size(11).font_medium().text_color(t.foreground)
            .child(`Routes (${draft.routes.length})`))
          .child(div().text_size(9.5).text_color(t.muted)
            .child("Top to bottom · sticky per session · auto-adapts reasoning")))
        .child(h_flex().w_full().flex_shrink_0().gap(6).items_center()
          .child(this.renderInput(t, this.quickSearchInput, `${p}-quick-search`, disabled).flex_1().min_w(0))
          .when(hasQuickQuery, (el) => el.child(button(t, `${p}-quick-clear`, "Clear", (_event, cx) => {
            draft.quickQuery = "";
            this.quickSearchInput.set_value("");
            cx?.notify?.();
          }, { description: "Clear quick search" }))))
        .when(hasQuickQuery, (el) => el.child(v_flex().id(`${p}-quick-results`).w_full().flex_shrink_0()
          .gap(3).p(5).rounded(5).bg(t.surface).border_1().border_color(t.border)
          .on_scroll_wheel((_event, cx) => { cx?.stop_propagation?.(); })
          .child(div().text_size(9.5).text_color(t.muted).child(
            quickMatches.length === 0
              ? "No catalog matches across providers · pick a provider or enter a custom model ID below"
              : quickMatches.length > quickVisible.length
                ? `Showing ${quickVisible.length} of ${quickMatches.length} matches across all providers · type more to narrow`
                : `${quickMatches.length} match${quickMatches.length === 1 ? "" : "es"} across providers · click + Add`))
          .when(quickVisible.length > 0, (box) => box.child(
            div().id(`${p}-quick-scroll`).w_full().max_h(210).overflow_y_scroll()
              .child(v_flex().w_full().gap(2)
                .children(quickVisible.map((item) => {
                  const alreadyAdded = draft.routes.some((r) => r.provider === item.sourceId && r.model === item.modelId);
                  const incompat = !alreadyAdded ? this.compatibilityError(item.sourceId, item.modelId) : "";
                  const reasoningBadge = item.reasoningLevels.length ? item.reasoningLevels.join("·") : "";
                  return h_flex().id(`${p}-quick-item-${item.sourceId}-${item.modelId}`)
                    .w_full().flex_none().gap(6).items_center().px(5).py(3).rounded(4).bg(t.background)
                    .child(div().flex_none().px(5).py(1).rounded(4).bg(t.surface).border_1().border_color(t.border)
                      .text_size(9.5).font_medium().text_color(t.foreground).child(item.sourceLabel))
                    .child(div().flex_1().min_w(0).text_size(10.5).text_color(t.foreground).truncate()
                      .tooltip(`${item.modelName} (${item.modelId})`).child(item.modelId))
                    .when(Boolean(reasoningBadge), (row) => row.child(
                      div().flex_none().text_size(9).text_color(t.dim).tooltip(`Reasoning: ${reasoningBadge}`)
                        .child(reasoningBadge)))
                    .child(button(t, `${p}-quick-add-${item.sourceId}-${item.modelId}`,
                      alreadyAdded ? "✓ Added" : incompat ? "Separate" : "+ Add",
                      (_event, cx) => this.addRouteEntry(item.sourceId, item.modelId, item.modelName, cx),
                      {
                        primary: !alreadyAdded && !incompat,
                        disabled: disabled || alreadyAdded || Boolean(incompat),
                        description: incompat || (alreadyAdded ? "Already added" : `Add ${item.sourceLabel} · ${item.modelId}`),
                      }));
                })))))))
        .child(h_flex().w_full().flex_shrink_0().gap(7).flex_wrap()
          .child(this.renderSelector(t, sourceKind, "route-source", draft.source, sourceOptions, (value) => {
            draft.source = value;
            draft.model = "";
            draft.modelQuery = "";
            this.modelSearchInput.set_value("");
          }, disabled || !sourceOptions.length, {
            placeholder: draft.kind === "native" ? "Choose harness…" : "Choose provider…",
          }))
          .child(this.renderSelector(t, "Model", "route-model", draft.model, modelOptions, (value) => {
            draft.model = value;
          }, disabled || !source, {
            placeholder: !source
              ? `Choose ${sourceKind.toLowerCase()} first…`
              : modelOptions.length ? "Search or select model…" : "Enter custom ID below…",
            searchable: true,
            searchInput: this.modelSearchInput,
            searchQuery: draft.modelQuery,
          })))
        .when(Boolean(protocolHint), (el) => el.child(div().id(`${p}-protocol-hint`)
          .w_full().flex_shrink_0().px(7).py(4).rounded(5).bg(t.surface).border_1().border_color(t.border)
          .text_size(10).text_color(t.muted).child(protocolHint)))
        .child(h_flex().w_full().flex_shrink_0().gap(6).items_center()
          .child(this.renderInput(t, this.customModelInput, `${p}-route-custom`, disabled).flex_1().min_w(0))
          .child(button(t, `${p}-route-add`, "Add route", (_event, cx) => this.addRoute(cx), {
            primary: true, disabled, description: "Add route",
          })))
        .when(!draft.routes.length, (el) => el.child(div().text_size(10.5).text_color(t.muted)
          .child("No routes yet. Search across all providers above, or pick a provider & model.")))
        .children(draft.routes.map((route, index) => {
          const effortPickerKey = `route-effort-${index}`;
          const effortOpen = draft.picker === effortPickerKey;
          const meta = this.sourceModelMeta(route.provider, route.model);
          const supportedLevels = meta?.reasoning_levels ?? [];
          return v_flex().id(`${p}-route-row-${index}`).w_full().flex_shrink_0().gap(4).py(2)
            .child(h_flex().w_full().flex_shrink_0().gap(6).items_center()
              .child(div().w(14).flex_none().text_size(10).text_color(t.muted).child(String(index + 1)))
              .child(div().flex_none().px(5).py(1).rounded(4).bg(t.surface).border_1().border_color(t.border)
                .text_size(10).font_medium().text_color(t.foreground).tooltip(route.provider)
                .child(this.sourceLabel(route.provider)))
              .child(div().flex_1().min_w(0).text_size(10.5).text_color(t.muted).truncate()
                .tooltip(route.model).child(route.model))
              .when(draft.kind === "api_pool", (row) => row.child(button(
                t, `${p}-route-effort-${index}`, `Reasoning: ${effortPillLabel(route.effort)} ⌄`,
                (_event, cx) => {
                  draft.picker = effortOpen ? "" : effortPickerKey;
                  cx?.notify?.();
                },
                {
                  disabled,
                  description: supportedLevels.length
                    ? `Reasoning override for this route (Auto adapts to: ${supportedLevels.join(", ")})`
                    : "Reasoning override for this route (Auto adapts or strips if unsupported)",
                },
              )))
              .child(Checkbox.new(`${p}-route-enable-${index}`).tab_index(0)
                .checked(route.enabled !== false).disabled(disabled)
                .accessibility_label(`Enable route ${route.provider} ${route.model}`)
                .on_change((enabled, cx) => {
                  route.enabled = enabled;
                  cx?.notify?.();
                })
                .child(div().size(15).flex().items_center().justify_center().rounded(3).border_1()
                  .border_color(route.enabled !== false ? t.accent : t.input)
                  .bg(route.enabled !== false ? t.accent : t.surface)
                  .text_color(t.solid_foreground).text_size(11).child(route.enabled !== false ? "✓" : "")))
              .child(button(t, `${p}-route-up-${index}`, "↑", (_event, cx) => this.moveRoute(index, -1, cx), {
                disabled: disabled || index === 0, description: `Move route ${route.model} up`,
              }))
              .child(button(t, `${p}-route-down-${index}`, "↓", (_event, cx) => this.moveRoute(index, 1, cx), {
                disabled: disabled || index === draft.routes.length - 1, description: `Move route ${route.model} down`,
              }))
              .child(button(t, `${p}-route-remove-${index}`, "Remove", (_event, cx) => this.removeRoute(index, cx), {
                disabled, description: `Remove route ${route.model}`,
              })))
            .when(effortOpen, (row) => row.child(v_flex().id(`${p}-route-effort-options-${index}`)
              .w_full().flex_shrink_0().gap(4).pl(20).p(6).rounded(5).bg(t.surface).border_1().border_color(t.border)
              .child(div().text_size(9.5).text_color(t.muted).child(
                supportedLevels.length
                  ? `Provider catalog supports: ${supportedLevels.join(", ")} · Auto maps requested reasoning to closest level`
                  : "Auto sends requested reasoning and retries cleanly without it if the provider rejects it"))
              .child(h_flex().w_full().gap(4).flex_wrap()
                .children(ROUTE_EFFORT_OPTIONS.map((opt) => button(
                  t, `${p}-route-effort-${index}-${opt.value || "auto"}`, opt.label,
                  (_event, cx) => {
                    if (opt.value) route.effort = opt.value;
                    else delete route.effort;
                    draft.picker = "";
                    cx?.notify?.();
                  },
                  { primary: (route.effort || "") === opt.value, disabled, description: `Set reasoning to ${opt.label}` },
                ))))));
        })))
      .when(Boolean(this.formError), (el) => el.child(div().id(`${p}-form-error`)
        .flex_shrink_0().text_size(10.5).text_color(t.blocked).child(this.formError)))
      .child(h_flex().w_full().flex_shrink_0().gap(6).items_center()
        .child(div().flex_1())
        .child(button(t, `${p}-cancel`, "Cancel", (_event, cx) => this.dismissEditor(cx), {
          disabled: this.busy, description: "Cancel model edit",
        }))
        .child(button(t, `${p}-save`, "Save", (_event, cx) => this.saveDraft(cx), {
          primary: true, disabled, description: "Save Global Router model",
        })));
  }

  renderModelRow(t, model) {
    const p = this.idPrefix;
    const enabled = model.enabled !== false;
    const disabled = !this.canEdit;
    const health = this.status?.model_status?.[model.id];
    let readinessText = "";
    if (health && health.healthy_routes != null && health.total_routes != null) {
      readinessText = `${health.healthy_routes}/${health.total_routes} routes ready`;
    } else if (health) {
      readinessText = health.ready ? "Ready" : "Not ready";
    }
    const readyColor = health?.ready ? t.done : t.working;
    const strategy = strategyLabel(model.strategy);
    const expanded = this.expandedId === model.id;
    const effortInfo = nativeEffortSummary(model);
    return v_flex().id(`${p}-model-${model.id}`).w_full().flex_shrink_0()
      .border_t(1).border_color(t.border).bg(enabled ? t.background : t.surface)
      .when(!enabled, (el) => el.opacity(0.72))
      .child(h_flex().w_full().gap(8).items_center().px(9).py(7)
        .child(Checkbox.new(`${p}-toggle-${model.id}`).tab_index(0).checked(enabled).disabled(disabled)
          .accessibility_label(`Enable Global Router model ${model.name || model.id}`)
          .on_change((next, cx) => {
            if (next === enabled) return;
            this.toggleModel(model, next, cx);
          })
          .child(div().size(15).flex().items_center().justify_center().rounded(3).border_1()
            .border_color(enabled ? t.accent : t.input).bg(enabled ? t.accent : t.surface)
            .text_color(t.solid_foreground).text_size(11).child(enabled ? "✓" : "")))
        .child(v_flex().flex_1().min_w(0).gap(2)
          .child(h_flex().gap(6).items_center().flex_wrap()
            .child(div().text_size(12).font_medium().text_color(t.foreground).truncate()
              .tooltip(model.id).child(model.name || model.id))
            .when(Boolean(model.name && model.name !== model.id), (el) => el.child(
              div().text_size(10).text_color(t.dim).truncate().tooltip(model.id).child(model.id)))
            .child(div().id(`${p}-kind-${model.id}`).px(5).py(1).rounded(4)
              .bg(t.surface).border_1().border_color(t.border).text_size(9).font_semibold()
              .text_color(model.kind === "native" ? t.accent : t.muted)
              .child(model.kind === "native" ? "NATIVE" : "API POOL"))
            .when(!enabled, (el) => el.child(div().id(`${p}-disabled-${model.id}`).px(5).py(1)
              .rounded(4).bg(t.background).border_1().border_color(t.border).text_size(9)
              .text_color(t.dim).opacity(0.75).child("Disabled")))
            .child(h_flex().id(`${p}-readiness-${model.id}`).gap(4).px(5).py(1).rounded(4)
              .bg(t.surface).border_1().border_color(t.border)
              .when(Boolean(readinessText), (el) => el.child(div().text_size(9.5).text_color(readyColor)
                .child(readinessText)))
              .when(Boolean(health?.reason), (el) => el.child(div().text_size(9.5).text_color(readyColor)
                .child(health.reason))))
            .when(Boolean(health?.missing_routes > 0), (el) => el.child(
              div().id(`${p}-missing-${model.id}`).px(5).py(1).rounded(4)
                .bg(t.surface).border_1().border_color(t.working).text_size(9.5).text_color(t.working)
                .tooltip("One or more routes were not found in the provider's current catalog — may have been removed or renamed")
                .child(`${health.missing_routes} missing`)))
            .child(h_flex().id(`${p}-strategy-${model.id}`).gap(4).items_center()
              .child(div().text_size(9.5).text_color(t.muted).child(strategy))
              .when(model.strategy === "", (el) => el.child(div().text_size(9).text_color(t.dim)
                .child("default"))))
            .when(Boolean(effortInfo && effortInfo.levels.length), (el) => el.child(
              div().id(`${p}-efforts-${model.id}`).px(5).py(1).rounded(4)
                .bg(t.surface).border_1().border_color(t.border).text_size(9.5).text_color(t.accent)
                .tooltip("Unified model with effort selection; #1 enabled route is used when no effort is passed")
                .child(`efforts: ${effortInfo.levels.join(" · ")}`)))
            .when(Boolean(model.note), (el) => el.child(div().text_size(9.5).text_color(t.muted)
              .truncate().tooltip(model.note).child(model.note)))))
        .child(h_flex().gap(4).items_center().flex_none()
          .child(button(t, `${p}-expand-${model.id}`, expanded ? "Collapse" : "Expand",
            (_event, cx) => {
              this.expandedId = expanded ? null : model.id;
              cx?.notify?.();
            }, { description: `Expand routes for ${model.name || model.id}` }))
          .child(button(t, `${p}-edit-${model.id}`, "Edit",
            (_event, cx) => this.beginEdit(model, cx),
            { disabled: disabled || Boolean(this.draft), description: `Edit ${model.name || model.id}` }))
          .child(button(t, `${p}-delete-${model.id}`, "Delete",
            (_event, cx) => this.deleteModel(model, cx),
            { disabled, description: `Delete ${model.name || model.id}` }))))
      .when(expanded, (el) => el.child(v_flex().id(`${p}-routes-${model.id}`).w_full().gap(3)
        .pl(32).pr(9).pb(8)
        .when(!model.routes.length, (routes) => routes.child(div().text_size(10.5).text_color(t.muted)
          .child("No routes configured.")))
        .children(model.routes.map((route, index) => {
          const detectedEffort = effortInfo ? detectNativeRouteEffort(route) : "";
          const isDefaultVariant = Boolean(effortInfo && effortInfo.defaultIndex === index);
          const rs = health?.route_status?.[index];
          let routeBadge = route.enabled !== false ? "enabled" : "disabled";
          let routeBadgeColor = route.enabled !== false ? t.done : t.dim;
          if (route.enabled !== false && rs) {
            if (rs.missing) {
              routeBadge = "missing from catalog";
              routeBadgeColor = t.working;
            } else if (rs.ready) {
              routeBadge = "ready";
              routeBadgeColor = t.done;
            } else if (rs.reason) {
              routeBadge = rs.reason;
              routeBadgeColor = t.working;
            } else {
              routeBadge = "unavailable";
              routeBadgeColor = t.working;
            }
          }
          return h_flex().gap(6).items_center()
            .child(div().w(14).text_size(10).text_color(t.muted).child(String(index + 1)))
            .child(div().text_size(10.5).text_color(t.foreground).tooltip(route.provider)
              .child(this.sourceLabel(route.provider)))
            .child(div().text_size(10.5).text_color(t.muted).truncate().tooltip(route.model).child(route.model))
            .when(Boolean(detectedEffort), (row) => row.child(div().px(4).py(1).rounded(4).bg(t.surface)
              .border_1().border_color(t.border).text_size(9).text_color(t.accent)
              .child(isDefaultVariant ? `${detectedEffort} · default` : detectedEffort)))
            .when(!detectedEffort && Boolean(route.effort), (row) => row.child(div().px(4).py(1).rounded(4).bg(t.surface)
              .border_1().border_color(t.border).text_size(9).text_color(t.muted)
              .child(`reasoning: ${route.effort}`)))
            .child(div().text_size(9.5).text_color(routeBadgeColor).child(routeBadge));
        }))));
  }

  filteredModels() {
    const models = [...(this.config?.models ?? [])];
    models.sort((a, b) => {
      const nameA = String(a.name || a.id || "");
      const nameB = String(b.name || b.id || "");
      const cmp = nameA.localeCompare(nameB, undefined, { sensitivity: "base", numeric: true });
      if (cmp !== 0) return cmp;
      return String(a.id || "").localeCompare(String(b.id || ""), undefined, { sensitivity: "base", numeric: true });
    });
    const query = String(this.listQuery || "").trim();
    if (!query) return models;
    return models.filter((model) => {
      const routeText = (model.routes ?? [])
        .map((r) => `${r.provider} ${this.sourceLabel(r.provider)} ${r.model}`)
        .join(" ");
      return matchesSearchQuery(`${model.id} ${model.name} ${model.kind} ${model.note} ${routeText}`, query);
    });
  }

  render(t) {
    const p = this.idPrefix;
    const config = this.config;
    const models = config?.models ?? [];
    const enabledCount = models.filter((model) => model.enabled !== false).length;
    const filtered = this.filteredModels();
    const totalPages = Math.max(1, Math.ceil(filtered.length / MODEL_LIST_PAGE_SIZE));
    const page = Math.min(Math.max(0, this.listPage), totalPages - 1);
    const pageStart = page * MODEL_LIST_PAGE_SIZE;
    const visibleModels = filtered.slice(pageStart, pageStart + MODEL_LIST_PAGE_SIZE);
    const showListTools = models.length > 8 || Boolean(String(this.listQuery || "").trim());
    return v_flex().id(`${p}-panel`).w_full().flex_shrink_0()
      .rounded(7).bg(t.surface).border_1().border_color(t.border).overflow_hidden()
      .child(h_flex().w_full().flex_shrink_0().gap(8).items_center().justify_between().p(9)
        .child(v_flex().flex_1().min_w(0).gap(2)
          .child(h_flex().gap(6).items_center().flex_wrap()
            .child(div().text_size(13).font_semibold().text_color(t.foreground).child("Global Router"))
            .when(Boolean(config), (el) => el.child(fieldLabel(t, `v${config.revision}`)))
            .when(Boolean(config), (el) => el.child(fieldLabel(t, `${enabledCount}/${models.length} enabled`))))
          .child(fieldLabel(t, "Model routing for JEV and agent spawning")))
        .child(h_flex().gap(6).items_center()
          .child(button(t, `${p}-seed`, "Import / Seed from providers", (_event, cx) => this.seedFromProviders(cx),
            { disabled: !this.canEdit, description: "Import currently enabled models from your accounts & API keys" }))
          .child(button(t, `${p}-refresh`, this.loading ? "Loading…" : "Refresh", (_event, cx) => this.refresh(cx),
            { disabled: this.loading || this.busy, description: "Refresh Global Router status" }))
          .child(button(t, `${p}-add-model`, "+ Add model", (_event, cx) => this.beginEdit(null, cx),
            { primary: true, disabled: !this.canEdit || Boolean(this.draft), description: "Add Global Router model" }))))
      .when(this.remote, (el) => el.child(div().id(`${p}-remote-note`).flex_shrink_0().border_t(1).border_color(t.border)
        .px(9).py(6).text_size(10.5).text_color(t.muted)
        .child("Global Router settings can only be edited on this computer. Open Router on the local machine to make changes.")))
      .child(this.renderStrictBanner(t))
      .when(Boolean(this.error), (el) => el.child(div().id(`${p}-error`).flex_shrink_0().border_t(1).border_color(t.border)
        .px(9).py(6).text_size(10.5).text_color(t.blocked).child(this.error)))
      .when(Boolean(this.notice), (el) => el.child(div().id(`${p}-notice`).flex_shrink_0().border_t(1).border_color(t.border)
        .px(9).py(6).text_size(10.5).text_color(t.done).child(this.notice)))
      .when(!this.status && !this.error, (el) => el.child(div().id(`${p}-loading`).flex_shrink_0().border_t(1)
        .border_color(t.border).px(9).py(12).text_size(11).text_color(t.muted)
        .child(this.loading ? "Loading Global Router…" : "Global Router status not loaded.")))
      .when(Boolean(this.draft), (el) => el.child(this.renderEditor(t)))
      .when(Boolean(this.status), (el) => el
        .when(showListTools, (sec) => sec.child(h_flex().id(`${p}-list-tools`).w_full().flex_shrink_0()
          .gap(6).items_center().px(9).py(6).border_t(1).border_color(t.border)
          .child(this.renderInput(t, this.listSearchInput, `${p}-list-search`, false).flex_1().min_w(0))
          .when(filtered.length > MODEL_LIST_PAGE_SIZE, (bar) => bar.child(h_flex().gap(4).items_center().flex_none()
            .child(fieldLabel(t, `${pageStart + 1}–${pageStart + visibleModels.length} of ${filtered.length}`))
            .child(button(t, `${p}-page-prev`, "‹", (_event, cx) => {
              this.listPage = Math.max(0, page - 1);
              cx?.notify?.();
            }, { disabled: page === 0, description: "Previous page" }))
            .child(button(t, `${p}-page-next`, "›", (_event, cx) => {
              this.listPage = Math.min(totalPages - 1, page + 1);
              cx?.notify?.();
            }, { disabled: page >= totalPages - 1, description: "Next page" }))))))
        .child(h_flex().flex_shrink_0().gap(7).px(9).h(24).items_center().border_t(1).border_color(t.border)
          .child(div().w(23).flex_none())
          .child(div().flex_1().min_w(0).child(fieldLabel(t, "Model")))
          .child(div().flex_none().child(fieldLabel(t, "Status & routing"))))
        .child(v_flex().id(`${p}-model-list`).w_full().flex_shrink_0()
          .when(!models.length, (list) => list.child(div().id(`${p}-empty`).px(9).py(12)
            .text_size(10.5).text_color(t.muted).child("No Global Router models configured. Add a model to route requests.")))
          .when(models.length > 0 && !visibleModels.length, (list) => list.child(div().id(`${p}-no-match`).px(9).py(12)
            .text_size(10.5).text_color(t.muted).child("No models match your filter.")))
          .children(visibleModels.map((model) => this.renderModelRow(t, model)))))
      .child(h_flex().w_full().flex_shrink_0().gap(6).justify_between().items_center().flex_wrap()
        .border_t(1).border_color(t.border).px(9).py(6)
        .child(div().text_size(10.5).text_color(t.muted)
          .child(this.remote ? "Read only · Remote machine" : "Changes apply to new requests"))
        .child(fieldLabel(t, "Global Router")));
  }
}

export default GlobalRouterPanel;
