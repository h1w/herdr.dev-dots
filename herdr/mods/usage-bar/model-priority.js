// The CLI owns the list and the provider catalog. Never derive either from the
// router's runtime stats, which can lag behind a persisted revision.
function requireSnapshot(data) {
  const validId = (id) => typeof id === "string" && id.length > 0;
  const validEntry = (entry) => validId(entry?.id) && validId(entry.provider) && validId(entry.model) &&
    typeof entry.enabled === "boolean" && (entry.effort == null || typeof entry.effort === "string");
  const validModel = (model) => validId(model?.id) && (model.name == null || typeof model.name === "string") &&
    (model.reasoning_levels == null || Array.isArray(model.reasoning_levels) && model.reasoning_levels.every(validId));
  const validProvider = (p) => validId(p?.id) && typeof p.available === "boolean" &&
    Array.isArray(p.models) && p.models.every(validModel);
  if (!Number.isSafeInteger(data?.revision) || data.revision < 0 ||
      !Array.isArray(data.entries) || !data.entries.every(validEntry) ||
      !Array.isArray(data.providers) || !data.providers.every(validProvider)) {
    throw new Error("Invalid model priority response from Herdr Pool.");
  }
  return data;
}

export function modelMatches(models, query) {
  const tokens = query.toLowerCase().trim().split(/\s+/).filter(Boolean);
  return models.filter((model) => {
    const haystack = `${model.name || ""} ${model.id}`.toLowerCase();
    return tokens.every((token) => haystack.includes(token));
  });
}

export function reasoningOptions(model) {
  return ["", ...new Set((model?.reasoning_levels ?? []).filter(Boolean))];
}

// Insertion indices address the gaps in the original order, including both ends.
export function moveEntry(entries, id, insertion) {
  const from = entries.findIndex((entry) => entry.id === id);
  if (from < 0 || !Number.isInteger(insertion) || insertion < 0 || insertion > entries.length) return entries;
  const to = insertion - (from < insertion ? 1 : 0);
  if (from === to) return entries;
  const next = entries.slice();
  next.splice(to, 0, ...next.splice(from, 1));
  return next;
}

export function insertionAt(point, list, viewport, rowHeight, count) {
  const inside = (bounds) => bounds && point.x >= bounds.x && point.x < bounds.x + bounds.width &&
    point.y >= bounds.y && point.y < bounds.y + bounds.height;
  if (!point || !inside(list) || !inside(viewport)) return null;
  return Math.min(count, Math.round((point.y - list.y) / rowHeight));
}

export function matchingRuntimeRows(snapshot, runtime) {
  return snapshot && runtime?.model_priority_revision === snapshot.revision &&
    !runtime.model_priority_error && Array.isArray(runtime.chat_pool) ? runtime.chat_pool : [];
}

export function firstRoute(snapshot, runtime, routingUnconfirmed = false) {
  if (!snapshot) return null;
  const rows = new Map(matchingRuntimeRows(snapshot, runtime).map((row) => [row.id, row]));
  if (!routingUnconfirmed && rows.size) {
    const attempt = snapshot.entries.find((entry) => {
      const status = rows.get(entry.id)?.status;
      return entry.enabled && (status === "ready" || status === "degraded");
    });
    if (attempt) return { id: attempt.id, label: "First attempt" };
    if (snapshot.entries.every((entry) => !entry.enabled || rows.has(entry.id))) return null;
  }
  const available = new Set(snapshot.providers.filter((p) => p.available).map((p) => p.id));
  const configured = snapshot.entries.find((entry) => entry.enabled && available.has(entry.provider));
  return configured ? { id: configured.id, label: "First priority" } : null;
}

export class ModelPriority {
  constructor(target, routerURL) {
    this.target = target;
    this.routerURL = routerURL;
    this.snapshot = null;
    this.readiness = null;
    this.readinessError = "";
    this.runtime = { kind: "unknown", data: null, error: "" };
    this.catalogError = "";
    this.saveError = "";
    this.saving = false;
    this.generation = 0;
  }

  get canWrite() {
    return Boolean(this.snapshot && !this.saving);
  }

  async readReadiness(envFile) {
    const args = ["router", "status"];
    if (envFile) args.push(`--env-file=${envFile}`);
    const status = await this.target.pool(args);
    if (typeof status?.env_configured !== "boolean") {
      throw new Error("Could not verify Hindsight's direct LLM configuration.");
    }
    return status;
  }

  async readModels() {
    return requireSnapshot(await this.target.pool(["router", "models"]));
  }

  acceptSnapshot(next) {
    if (!this.snapshot || next.revision >= this.snapshot.revision) {
      this.snapshot = next;
      this.catalogError = "";
    }
  }

  async readRuntime(path = "/status", options) {
    let response;
    try {
      response = await this.target.request(this.routerURL + path, options);
    } catch (error) {
      return { kind: "offline", data: null, error: String(error.message || error) };
    }
    try {
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      const data = await response.json();
      if (!data || typeof data !== "object" || Array.isArray(data)) throw new Error("Invalid router response");
      if (data.status && data.status !== "ok") throw new Error(data.error || `Router reports ${data.status}`);
      return { kind: "online", data, error: "" };
    } catch (error) {
      return { kind: "error", data: null, error: String(error.message || error) };
    }
  }

  async refresh({ envFile = "", includeModels = true } = {}) {
    if (this.saving) return;
    const generation = ++this.generation;
    await Promise.all([
      this.readReadiness(envFile).then((status) => {
        if (generation !== this.generation) return;
        this.readiness = status;
        this.readinessError = "";
      }, (error) => {
        if (generation !== this.generation) return;
        // A previously known bypass stays visible if status temporarily fails.
        if (!this.readiness?.env_configured) this.readiness = null;
        this.readinessError = String(error.message || error);
      }),
      this.readRuntime().then((runtime) => {
        if (generation === this.generation) this.runtime = runtime;
      }),
      ...(includeModels ? [this.readModels().then((models) => {
        if (generation === this.generation) this.acceptSnapshot(models);
      }, (error) => {
        if (generation === this.generation) this.catalogError = String(error.message || error);
      })] : []),
    ]);
  }

  async save(entries, { revision = this.snapshot?.revision } = {}) {
    if (!this.canWrite) return false;
    if (revision !== this.snapshot.revision) {
      this.saveError = "Model priority changed. Cancel and reopen the editor to use the latest order.";
      return false;
    }

    ++this.generation; // Invalidate any status or catalog read started before this edit.
    this.saving = true;
    this.saveError = "";
    try {
      const saved = requireSnapshot(await this.target.pool([
        "router", "set-models", `--revision=${revision}`, `--entries-json=${JSON.stringify(entries)}`,
      ]));
      if (saved.revision < revision) throw new Error("Herdr Pool returned an older model priority revision.");
      this.acceptSnapshot(saved);

      this.runtime = await this.readRuntime();
      return true;
    } catch (error) {
      this.saveError = String(error.message || error);
      try {
        this.acceptSnapshot(await this.readModels());
      } catch (_error) {
        // A rejected write or a failing read must not erase the last known list.
      }
      return false;
    } finally {
      this.saving = false;
    }
  }

  activation() {
    const revision = this.snapshot?.revision;
    const runningRevision = this.runtime.data?.model_priority_revision;
    if (this.saving) return { kind: "saving", revision };
    if (this.readiness?.env_configured) return { kind: "bypass", revision };
    if (revision == null) return { kind: this.catalogError ? "error" : "loading" };
    if (this.runtime.kind === "offline") return { kind: "offline", revision };
    if (this.runtime.kind === "error" || this.runtime.data?.model_priority_error) return { kind: "error", revision };
    if (!this.readiness || !Number.isSafeInteger(runningRevision)) return { kind: "unconfirmed", revision };
    if (runningRevision === revision) return { kind: "active", revision };
    return { kind: "saved", revision, runningRevision };
  }
}
