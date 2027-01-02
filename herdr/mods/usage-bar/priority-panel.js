import { div } from "gpui-kit";
import { Button, Checkbox, Input, InputState, Popover, ScrollHandle, h_flex, v_flex } from "gpui-base";
import { firstRoute, insertionAt, matchingRuntimeRows, modelMatches, moveEntry, reasoningOptions } from "./model-priority.js";

const PAGE_SIZE = 8;
const ROW_HEIGHT = 42;
const effortLabel = (effort) => effort ? effort[0].toUpperCase() + effort.slice(1) : "Default";
const providerLabel = (p) => p.label || p.id;
const providerHint = (p) => p.available ? "" : "No available credentials";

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

function entryId(entries) {
  const prefix = `model-${Date.now().toString(36)}`;
  let id = prefix;
  for (let suffix = 2; entries.some((entry) => entry.id === id); suffix++) id = `${prefix}-${suffix}`;
  return id;
}

function statusLabel(status) {
  const version = status.revision == null ? "" : ` · v${status.revision}`;
  switch (status.kind) {
    case "active": return `Order active in router${version}`;
    case "saving": return "Saving model priority…";
    case "bypass": return status.revision == null ? "Hindsight bypasses the router" : `Router order saved${version} · Hindsight bypasses it`;
    case "offline": return `Order saved${version} · Router offline`;
    case "saved": return `Order saved${version} · Router reports v${status.runningRevision}`;
    case "unconfirmed": return `Order saved${version} · Activation unconfirmed`;
    case "error": return status.revision == null ? "Model priority unavailable" : `Order saved${version} · Router status error`;
    default: return "Loading model priority…";
  }
}

export class PriorityPanel {
  constructor(state, allowChanges, renderProviderBadge = () => null, {
    idPrefix = "hs",
    title = "Model priority",
    subtitle = "Tried from top to bottom",
    showEffort = true,
    allowManualModel = true,
    onRefreshCatalog = null,
    noCredentialsText = "No enabled model has available provider credentials. Manage keys in Accounts.",
    footerNote = "New requests · No restart",
    statusText = null,
    onBeforeSave = null,
    onSaved = null,
  } = {}) {
    this.state = state;
    this.allowChanges = allowChanges;
    this.renderProviderBadge = renderProviderBadge;
    this.idPrefix = idPrefix;
    this.title = title;
    this.subtitle = subtitle;
    this.showEffort = showEffort;
    this.allowManualModel = allowManualModel;
    this.onRefreshCatalog = onRefreshCatalog;
    this.noCredentialsText = noCredentialsText;
    this.footerNote = footerNote;
    this.statusText = statusText;
    this.onBeforeSave = onBeforeSave;
    this.onSaved = onSaved;
    this.draft = null;
    this.drag = null;
    this.viewport = null;
    this.picker = "";
    this.query = "";
    this.page = 0;
    this.providerScroll = ScrollHandle.new();
    this.addingModel = false;
    this.manualModelError = "";
    this.search = InputState.new({ placeholder: "Search by model name or ID" });
    this.search.on("change", (_e, cx) => {
      this.query = this.search.value();
      this.page = 0;
      cx.notify();
    });
    this.search.on("submit", (_e, cx) => {
      if (!this.editable || !this.draft || this.picker !== "model") return;
      const model = this.matchingModels()[this.page * PAGE_SIZE];
      if (model) this.selectModel(model.id, cx);
    });
    this.manualModelInput = InputState.new({ placeholder: "Raw model ID (e.g. vendor/model-name)" });
    this.manualModelInput.on("change", (_e, cx) => {
      if (!this.manualModelError) return;
      this.manualModelError = "";
      cx.notify();
    });
    this.manualModelInput.on("submit", (_e, cx) => {
      if (this.picker === "model") this.addManualModel(cx);
    });
  }

  get editable() { return !this.addingModel && this.state.canWrite && this.allowChanges(); }
  get providers() { return this.state.snapshot?.providers ?? []; }
  get entries() { return this.state.snapshot?.entries ?? []; }
  get draftProvider() { return this.providers.find((p) => p.id === this.draft?.provider); }

  close() {
    this.draft = null;
    try { this.search?.release?.(); } catch (_e) {}
    try { this.manualModelInput?.release?.(); } catch (_e) {}
  }

  beginEditor(entry, cx) {
    if (!this.editable) return;
    this.state.saveError = "";
    this.drag = null;
    const provider = this.providers.find((p) => p.available && p.models.length) ??
      this.providers.find((p) => p.models.length) ?? this.providers[0];
    this.draft = {
      revision: this.state.snapshot.revision,
      original: entry,
      provider: entry?.provider ?? provider?.id ?? "",
      model: entry?.model ?? "",
      effort: entry?.effort ?? "",
      position: "bottom",
    };
    this.picker = "";
    this.resetSearch();
    this.resetManualModel();
    cx.notify();
  }

  dismissEditor(cx) {
    this.draft = null;
    this.picker = "";
    cx.notify();
  }

  resetSearch() {
    this.query = "";
    this.page = 0;
    this.search.set_value("");
  }

  resetManualModel() {
    this.manualModelError = "";
    this.manualModelInput.set_value("");
  }

  matchingModels() {
    return modelMatches(this.draftProvider?.models ?? [], this.query);
  }

  selectModel(id, cx) {
    if (this.draft.model !== id) this.draft.effort = "";
    this.draft.model = id;
    this.picker = "";
    cx.notify();
  }

  addManualModel(cx) {
    if (!this.allowManualModel) return;
    const draft = this.draft;
    const provider = draft?.provider;
    const id = this.manualModelInput.value().trim();
    if (!this.editable || !draft || !provider || !id || this.addingModel) return;
    this.manualModelError = "";
    this.addingModel = true;
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        await this.state.target.pool(["api-keys", provider, "add-model", `--id=${id}`]);
        const catalog = await this.state.readModels();
        if (draft !== this.draft) return;
        // A catalog-only read leaves the running router and readiness alone.
        // Otherwise a background readiness poll can supersede this model read.
        this.state.acceptSnapshot(catalog);
        const refreshedProvider = this.providers.find((item) => item.id === provider);
        if (!refreshedProvider?.models.some((model) => model.id === id)) {
          throw new Error(this.state.catalogError || "Provider catalog did not include the added model.");
        }
        this.resetManualModel();
        this.selectModel(id, cx);
      } catch (error) {
        if (draft === this.draft) this.manualModelError = String(error?.message || error);
      } finally {
        this.addingModel = false;
        cx.notify();
      }
    });
  }

  save(next, cx, { revision = this.state.snapshot?.revision, closeEditor = false } = {}) {
    if (!this.editable || next === this.entries) return;
    this.drag = null;
    this.onBeforeSave?.();
    // save() sets its in-flight guard synchronously, before the next GPUI event.
    const save = this.state.save(next, { revision });
    cx.notify();
    cx.spawn(async (cx) => {
      if (await save) {
        if (closeEditor) this.dismissEditor(cx);
        this.onSaved?.(cx);
      }
      cx.notify();
    });
  }

  submitEditor(cx) {
    const draft = this.draft;
    if (!draft || !this.editable) return;
    const original = draft.original;
    const entry = {
      id: original?.id ?? entryId(this.entries),
      provider: draft.provider,
      model: draft.model,
      ...(this.showEffort && draft.effort ? { effort: draft.effort } : {}),
      enabled: original?.enabled ?? true,
    };
    if (original && original.provider === entry.provider && original.model === entry.model &&
        (!this.showEffort || (original.effort ?? "") === draft.effort)) {
      this.dismissEditor(cx);
      return;
    }
    const next = original ? this.entries.map((row) => row.id === original.id ? entry : row)
      : draft.position === "first" ? [entry, ...this.entries] : [...this.entries, entry];
    this.save(next, cx, { revision: draft.revision, closeEditor: true });
  }

  removeEntry(cx) {
    const draft = this.draft;
    if (!draft?.original) return;
    this.save(this.entries.filter((row) => row.id !== draft.original.id), cx,
      { revision: draft.revision, closeEditor: true });
  }

  observeViewport(scroll) {
    return scroll.on_window_mouse_move((e) => { this.viewport = e.bounds; });
  }

  startDrag(entry, e) {
    if (!this.editable || this.draft) return;
    this.drag = { id: entry.id, start: e.position, revision: this.state.snapshot.revision, moved: false, slot: null };
  }

  dragSlot(e) {
    if (!e.bounds || !this.entries.length) return null;
    const slot = insertionAt(e.position, e.bounds, this.viewport, e.bounds.height / this.entries.length, this.entries.length);
    return moveEntry(this.entries, this.drag.id, slot) === this.entries ? null : slot;
  }

  moveDrag(e, cx) {
    const drag = this.drag;
    if (!drag) return;
    if (e.pressed_button !== "left" || !this.editable || this.state.snapshot.revision !== drag.revision) {
      this.cancelDrag(cx);
      return;
    }
    drag.moved ||= Math.hypot(e.position.x - drag.start.x, e.position.y - drag.start.y) >= 4;
    if (!drag.moved) return;
    const slot = this.dragSlot(e);
    if (slot !== drag.slot) {
      drag.slot = slot;
      cx.notify();
    }
  }

  drop(e, cx) {
    const drag = this.drag;
    if (!drag) return;
    const slot = this.editable && drag.moved && this.state.snapshot.revision === drag.revision ? this.dragSlot(e) : null;
    this.cancelDrag(cx);
    this.save(moveEntry(this.entries, drag.id, slot), cx, { revision: drag.revision });
  }

  cancelDrag(cx) {
    if (!this.drag) return;
    const showIndicator = this.drag.slot != null;
    this.drag = null;
    if (showIndicator) cx.notify();
  }

  renderChoices(t, levels) {
    const draft = this.draft;
    const p = this.idPrefix;
    const pick = (kind, id, label, selected, handler) =>
      button(t, `${p}-choice-${kind}-${id}`, label, (_e, cx) => {
        handler(cx);
        this.picker = "";
        cx.notify();
      }, { primary: selected, disabled: !this.editable });
    const choices = v_flex().w_full().gap(5).p(7).rounded(5).bg(t.background).border_1().border_color(t.input)
      .on_scroll_wheel((_e, cx) => { cx?.stop_propagation?.(); });
    const optionRow = () => h_flex().w_full().gap(5).flex_wrap();
    if (this.showEffort && this.picker === "reasoning") {
      return choices.child(optionRow().children(levels.map((level) =>
        pick("reasoning", level || "default", effortLabel(level), draft.effort === level, () => { draft.effort = level; }))));
    }
    if (this.picker === "position") {
      return choices.child(optionRow().children([["bottom", "Bottom"], ["first", "First priority"]].map(([id, label]) =>
        pick("position", id, label, draft.position === id, () => { draft.position = id; }))));
    }

    const models = this.matchingModels();
    const pageStart = this.page * PAGE_SIZE;
    const results = models.slice(pageStart, pageStart + PAGE_SIZE);
    return choices
      .child(Input.new(this.search).w_full().h(28).px(7).rounded(5).border_1().border_color(t.input).bg(t.surface)
        .disabled(!this.editable).text_size(11.5).text_color(t.foreground))
      .child(h_flex().gap(7).items_center().justify_between()
        .child(fieldLabel(t, models.length ? `${pageStart + 1}–${pageStart + results.length} of ${models.length} models` : "No matching models"))
        .when(models.length > PAGE_SIZE, (el) => el.child(h_flex().gap(4)
          .child(button(t, `${p}-model-prev`, "‹", (_e, cx) => { this.page--; cx.notify(); },
            { description: "Previous models", disabled: !this.editable || this.page === 0 }))
          .child(button(t, `${p}-model-next`, "›", (_e, cx) => { this.page++; cx.notify(); },
            { description: "More models", disabled: !this.editable || pageStart + PAGE_SIZE >= models.length })))))
      .children(results.map((m) =>
        Button.new(`${p}-model-${m.id}`).tab_index(0).disabled(!this.editable).selected(draft.model === m.id)
          .accessibility_label(m.name && m.name !== m.id ? `${m.name}, ${m.id}` : m.id)
          .h(22).w_full().px(7).gap(8).items_center().rounded(4)
          .bg(draft.model === m.id ? t.selected : t.surface).text_size(11).text_color(t.foreground)
          .cursor_pointer().hover((s) => s.bg(t.hover)).tooltip(m.id)
          .on_click((_e, cx) => this.selectModel(m.id, cx))
          .child(div().min_w(0).truncate().child(m.name || m.id))
          .when(Boolean(m.name && m.name !== m.id), (el) =>
            el.child(div().flex_1().min_w(0).truncate().text_color(t.dim).child(m.id)))))
      .when(this.allowManualModel && this.draftProvider?.id !== "commandcode" && this.draftProvider?.id !== "zcode", (el) => el
        .child(fieldLabel(t, `Add a model ID to ${providerLabel(this.draftProvider)}'s catalog`))
        .child(h_flex().w_full().gap(5).items_center()
          .child(Input.new(this.manualModelInput).id(`${p}-model-manual-id`).flex_1().min_w(0).h(26).px(7)
            .rounded(5).border_1().border_color(t.input).bg(t.surface).text_size(11)
            .disabled(!this.editable || this.addingModel))
          .child(button(t, `${p}-model-add-manual`, this.addingModel ? "Adding…" : "Add model ID",
            (_e, cx) => this.addManualModel(cx), {
              primary: true,
              disabled: !this.editable || this.addingModel || !this.draftProvider,
              description: `Add model ID to ${providerLabel(this.draftProvider)}`,
            })))
        .when(Boolean(this.manualModelError), (el) => el.child(
          div().text_size(10.5).text_color(t.blocked).child(this.manualModelError))));
  }

  renderEditor(t) {
    const draft = this.draft;
    const p = this.idPrefix;
    const original = draft.original;
    const provider = this.draftProvider;
    const model = provider?.models.find((m) => m.id === draft.model);
    const levels = this.showEffort ? reasoningOptions(model) : [""];
    const isCurrent = draft.revision === this.state.snapshot?.revision;
    const canSubmit = this.editable && isCurrent && Boolean(model ||
      (this.allowManualModel && original && original.model === draft.model && original.provider === draft.provider));
    const fieldFrame = (label, trigger) => v_flex().flex_1().min_w(105).gap(3)
      .child(fieldLabel(t, label)).child(trigger);
    const fieldTrigger = (kind, label, value, disabled = false, onClick) =>
      Button.new(`${p}-field-${kind}`).tab_index(0).disabled(disabled || !this.editable)
        .accessibility_label(`${label}: ${value}`).tooltip(value)
        .w_full().h(28).px(7).gap(4).items_center().rounded(5).border_1()
        .border_color(this.picker === kind ? t.accent : t.input).bg(t.surface)
        .text_size(11).text_color(t.foreground).cursor_pointer().hover((s) => s.bg(t.hover))
        .when(Boolean(onClick), (el) => el.on_click(onClick))
        .child(div().flex_1().min_w(0).truncate().child(value))
        .child(div().flex_none().text_color(t.muted).child("⌄"));
    const field = (kind, label, value, disabled = false) => fieldFrame(label,
      fieldTrigger(kind, label, value, disabled, (_e, cx) => {
        this.picker = this.picker === kind ? "" : kind;
        if (this.picker === "model") {
          this.resetSearch();
          cx.timer.after(30, () => {
            if (this.picker === "model") this.search.focus();
          });
        }
        cx.notify();
      }));

    const providerField = fieldFrame("Provider", Popover.new(`${p}-provider-menu`).anchor("top_left")
      .open(this.picker === "provider").overlay_closable(true)
      .on_open_change((open, cx) => {
        if (open) {
          if (!this.editable || this.addingModel) return;
          this.picker = "provider";
        } else if (this.picker === "provider") {
          this.picker = "";
        }
        cx.notify();
      })
      .trigger(fieldTrigger("provider", "Provider", provider ? providerLabel(provider) : draft.provider || "Choose provider", this.addingModel))
      .content(this.picker === "provider" ? div().on_scroll_wheel((_e, cx) => { cx?.stop_propagation?.(); })
        .child(v_flex().id(`${p}-provider-options`).w(220).max_h(280).overflow_y_scroll().track_scroll(this.providerScroll)
          .p(6).gap(3).rounded(6).bg(t.popover).border_1().border_color(t.border).shadow_lg()
          .children(this.providers.map((prov) => Button.new(`${p}-provider-${prov.id}`).tab_index(0)
            .accessibility_label(`${providerLabel(prov)}${prov.available ? "" : ", unavailable"}`).h(30).w_full().px(8).gap(6)
            .items_center().flex_none().rounded(4).text_size(11).text_color(t.foreground)
            .bg(draft.provider === prov.id ? t.selected : t.popover).hover((s) => s.bg(t.hover))
            .tooltip(providerLabel(prov))
            .on_click((_e, cx) => {
              if (draft.provider !== prov.id) {
                draft.provider = prov.id;
                draft.model = "";
                draft.effort = "";
                this.resetSearch();
                this.resetManualModel();
              }
              this.picker = "";
              cx.notify();
            })
            .child(div().flex_1().min_w(0).truncate().child(providerLabel(prov)))
            .child(div().text_size(10).text_color(prov.available ? t.accent : t.working)
              .when(!prov.available, (el) => el.child("Unavailable"))
              .when(prov.available && draft.provider === prov.id, (el) => el.child("Selected"))))))
        : div()));

    return v_flex().gap(7).p(9).bg(t.selected).border_t(1).border_color(t.border)
      .child(div().text_size(12).font_semibold().text_color(t.foreground).child(original ? "Edit model" : "Add model"))
      .child(h_flex().gap(7).flex_wrap()
        .child(providerField)
        .child(field("model", "Model", model?.name || draft.model || "Search models…", !provider || this.addingModel))
        .when(this.showEffort, (el) => el.child(
          field("reasoning", "Reasoning", effortLabel(draft.effort), !draft.model || (levels.length === 1 && !draft.effort))))
        .when(!original, (el) => el.child(field("position", "Position", draft.position === "first" ? "First priority" : "Bottom"))))
      .when(Boolean(this.picker && this.picker !== "provider"), (el) => el.child(this.renderChoices(t, levels)))
      .when(Boolean(provider && !provider.available), (el) =>
        el.child(div().text_size(10.5).text_color(t.working).child(`${providerHint(provider)} for ${providerLabel(provider)}.`)))
      .when(!isCurrent, (el) => el.child(div().text_size(10.5).text_color(t.blocked)
        .child("Model priority changed. Cancel and reopen the editor to use the latest order.")))
      .child(h_flex().gap(6).items_center()
        .when(Boolean(original), (el) => el.child(button(t, `${p}-editor-remove`, "Remove", (_e, cx) => this.removeEntry(cx),
          { disabled: !this.editable || !isCurrent, description: `Remove ${model?.name || draft.model}` })))
        .child(div().flex_1())
        .child(button(t, `${p}-editor-cancel`, "Cancel", (_e, cx) => this.dismissEditor(cx), { disabled: this.state.saving || this.addingModel }))
        .child(button(t, `${p}-editor-save`, original ? "Save model" : "Add model", (_e, cx) => this.submitEditor(cx),
          { primary: true, disabled: !canSubmit })));
  }

  renderRow(t, entry, index, first, stats) {
    const p = this.providers.find((item) => item.id === entry.provider);
    const idPrefix = this.idPrefix;
    const name = p?.models.find((m) => m.id === entry.model)?.name || entry.model;
    const providerBadge = this.renderProviderBadge(entry, p, t);
    const subtitle = [
      p ? providerHint(p) : "Provider not in catalog",
      first || "",
      stats?.status === "cooldown" ? `Cooldown ${stats.cooldown_sec ?? 0}s` : "",
      stats?.requests ? `${stats.successes ?? 0}/${stats.requests} OK${stats.avg_latency_ms ? ` · ${stats.avg_latency_ms}ms` : ""}` : "",
    ].filter(Boolean).join(" · ");
    const rowError = stats?.last_error || stats?.cooldown_reason || "";
    const disabled = !this.editable || Boolean(this.draft);
    const insertAbove = this.drag?.slot === index;
    const insertBelow = index === this.entries.length - 1 && this.drag?.slot === this.entries.length;
    return h_flex().id(`${idPrefix}-priority-row-${entry.id}`).relative().w_full().h(ROW_HEIGHT).flex_none().px(8).gap(7).items_center()
      .when(!subtitle && Boolean(rowError), (el) => el.tooltip(rowError))
      .border_t(1).border_color(t.border).bg(first || this.drag?.id === entry.id && this.drag.moved ? t.selected : t.background)
      .child(h_flex().w(33).gap(4).flex_none().items_center()
        .child(div().id(`${idPrefix}-grip-${entry.id}`).w(15).h(26).text_size(14).text_color(t.muted)
          .flex().items_center().justify_center().child("⠿")
          .when(!disabled, (el) => el.cursor_grab().tooltip("Drag to change priority")
            .on_mouse_down("left", (e) => this.startDrag(entry, e))))
        .child(fieldLabel(t, String(index + 1))))
      .child(v_flex().flex_1().min_w(0).gap(1)
        .child(div().text_size(12).font_medium().text_color(t.foreground).truncate().tooltip(entry.model).child(name))
        .when(Boolean(subtitle), (el) => el.child(div().text_size(10).text_color(first ? t.accent : t.muted).truncate()
          .tooltip([subtitle, rowError].filter(Boolean).join(" · ")).child(subtitle))))
      .child(div().flex_none().items_center().child(providerBadge))
      .when(this.showEffort, (el) => el.child(
        div().w(65).flex_none().text_size(10.5).text_color(t.muted).truncate().child(effortLabel(entry.effort))))
      .child(h_flex().w(45).flex_none().justify_center()
        .child(Checkbox.new(`${idPrefix}-enable-${entry.id}`).tab_index(0).checked(entry.enabled).disabled(disabled)
          .accessibility_label(`Enable ${name}`)
          .on_change((enabled, cx) => {
            if (enabled === entry.enabled) return;
            this.save(this.entries.map((row) => row.id === entry.id ? { ...row, enabled } : row), cx);
          })
          .child(div().size(15).flex().items_center().justify_center().rounded(3).border_1()
            .border_color(entry.enabled ? t.accent : t.input).bg(entry.enabled ? t.accent : t.surface)
            .text_color(t.solid_foreground).text_size(11).child(entry.enabled ? "✓" : ""))))
      .child(h_flex().w(97).flex_none().gap(3).justify_end()
        .child(button(t, `${idPrefix}-up-${entry.id}`, "↑", (_e, cx) => this.save(moveEntry(this.entries, entry.id, index - 1), cx),
          { disabled: disabled || index === 0, description: `Move ${name} up` }))
        .child(button(t, `${idPrefix}-down-${entry.id}`, "↓", (_e, cx) => this.save(moveEntry(this.entries, entry.id, index + 2), cx),
          { disabled: disabled || index === this.entries.length - 1, description: `Move ${name} down` }))
        .child(button(t, `${idPrefix}-edit-${entry.id}`, "Edit", (_e, cx) => this.beginEditor(entry, cx),
          { disabled, description: `Edit ${name}` })))
      .when(insertAbove || insertBelow, (el) => el.child(div().absolute().left(0).right(0).h(2).bg(t.accent)
        .when(insertAbove, (line) => line.top(0)).when(insertBelow, (line) => line.bottom(0))));
  }

  render(t) {
    const entries = this.entries;
    const p = this.idPrefix;
    const enabled = entries.filter((entry) => entry.enabled);
    const status = this.state.activation();
    const readiness = this.state.readiness;
    const runtime = this.state.runtime.data;
    const runtimeRows = new Map(matchingRuntimeRows(this.state.snapshot, runtime).map((row) => [row.id, row]));
    const first = firstRoute(this.state.snapshot, runtime, status.kind !== "active");
    const firstEntry = first ? entries.find((entry) => entry.id === first.id) : null;
    const available = new Set(this.providers.filter((prov) => prov.available).map((prov) => prov.id));
    const hasCredentials = enabled.some((entry) => available.has(entry.provider));
    const runtimeError = this.state.runtime.error || runtime?.model_priority_error;
    const bottomStatus = this.statusText ? this.statusText(status, firstEntry, this.providers) : statusLabel(status);
    const alert = (text, color) => div().border_t(1).border_color(t.border).px(9).py(5).text_size(10.5)
      .text_color(color).child(text);

    // In gpui-shell 0.7.1, the native window pointer observers keep firing off
    // the grip, even if a terminal handles the release. on_drop is for files.
    // https://github.com/herdrdev/herdr-app/blob/master/defaults/AGENTS.md
    return v_flex().w_full().flex_shrink_0().rounded(7).bg(t.background).border_1().border_color(t.border).overflow_hidden()
      .child(h_flex().w_full().gap(8).items_center().justify_between().p(9)
        .child(v_flex().flex_1().min_w(0).gap(2)
          .child(h_flex().gap(6).items_center()
            .child(div().text_size(13).font_semibold().text_color(t.foreground).child(this.title))
            .child(fieldLabel(t, `${enabled.length} enabled`)))
          .child(fieldLabel(t, this.subtitle)))
        .child(h_flex().gap(6).items_center()
          .when(Boolean(this.onRefreshCatalog), (el) => el.child(
            button(t, `${p}-refresh-catalog`, "Refresh", (_e, cx) => this.onRefreshCatalog(cx),
              { disabled: !this.editable || Boolean(this.draft), description: "Refresh available models from providers" })))
          .child(button(t, `${p}-add-model`, "+ Add model", (_e, cx) => this.beginEditor(null, cx),
            { primary: true, disabled: !this.editable || Boolean(this.draft) || !this.providers.length }))))
      .when(Boolean(this.draft), (el) => el.child(this.renderEditor(t)))
      .when(Boolean(this.state.snapshot), (el) => el
        .child(h_flex().gap(7).px(8).h(24).items_center().border_t(1).border_color(t.border)
          .child(div().w(33).flex_none().child(fieldLabel(t, "   #")))
          .child(h_flex().flex_1().min_w(0).justify_between()
            .child(fieldLabel(t, "Model"))
            .child(div().flex_none().text_right().child(fieldLabel(t, "Provider"))))
          .when(this.showEffort, (el) => el.child(div().w(65).flex_none().child(fieldLabel(t, "Reasoning"))))
          .child(h_flex().w(45).flex_none().justify_center().child(fieldLabel(t, "Enabled")))
          .child(div().w(97).flex_none()))
        .child(v_flex().id(`${p}-priority-list`).w_full().flex_shrink_0()
          .on_window_mouse_move((e, cx) => this.moveDrag(e, cx))
          .on_window_mouse_up("left", (e, cx) => this.drop(e, cx))
          .children(entries.map((entry, index) => {
            return this.renderRow(t, entry, index, entry.id === first?.id ? first.label : "", runtimeRows.get(entry.id));
          }))))
      .when(Boolean(this.state.snapshot) && !entries.length, (el) => el.child(alert("No models in the order. Add a model to route requests.", t.muted)))
      .when(entries.length > 0 && !enabled.length, (el) => el.child(alert("All models are disabled. The router has no enabled models for new requests.", t.working)))
      .when(enabled.length > 0 && !first, (el) => el.child(alert(hasCredentials
        ? "No enabled model is currently ready in the router."
        : this.noCredentialsText, t.working)))
      .when(Boolean(readiness?.env_configured), (el) => el.child(alert(
        `${this.state.readinessError ? "Last checked: direct" : "Direct"} .env LLM${readiness.env_detail ? ` · ${readiness.env_detail}` : ""}. Edits are saved for the router only.`, t.working)))
      .when(Boolean(this.state.readinessError), (el) => el.child(alert(`Hindsight readiness unknown · ${this.state.readinessError}`, t.working)))
      .when(Boolean(this.state.catalogError), (el) => el.child(alert(`Could not refresh model priority · ${this.state.catalogError}`, t.blocked)))
      .when(Boolean(this.state.saveError), (el) => el.child(alert(`Could not save model priority · ${this.state.saveError}`, t.blocked)))
      .when(Boolean(runtimeError) && status.kind === "error", (el) => el.child(alert(`Router status · ${runtimeError}`, t.blocked)))
      .child(h_flex().w_full().gap(6).justify_between().items_center().flex_wrap().border_t(1).border_color(t.border).px(9).py(6)
        .child(div().text_size(10.5).text_color(status.kind === "active" ? t.done : status.kind === "error" ? t.blocked : t.muted)
          .child(bottomStatus))
        .child(fieldLabel(t, this.footerNote)));
  }
}
