import { div } from "gpui-kit";
import { Checkbox, h_flex, v_flex } from "gpui-base";

export function formatStorageBytes(raw) {
  const bytes = Number(raw);
  if (!Number.isFinite(bytes) || bytes <= 0) return "0 B";
  const KiB = 1024;
  const MiB = KiB * 1024;
  const GiB = MiB * 1024;
  if (bytes >= GiB) {
    const gb = bytes / GiB;
    return `${gb >= 10 ? gb.toFixed(1) : gb.toFixed(2)} GB`;
  }
  if (bytes >= MiB) {
    const mb = bytes / MiB;
    return `${mb >= 100 ? Math.round(mb) : mb.toFixed(1)} MB`;
  }
  if (bytes >= KiB) return `${Math.round(bytes / KiB)} KB`;
  return `${Math.round(bytes)} B`;
}

function formatShortDate(iso) {
  if (!iso || typeof iso !== "string") return "";
  const idx = iso.indexOf("T");
  return idx > 0 ? iso.slice(0, idx) : iso;
}

export class StoragePanel {
  constructor(target, { allowChanges = () => true } = {}) {
    this.target = target;
    this.allowChanges = allowChanges;
    this.summary = null;
    this.loading = false;
    this.cleaning = false;
    this.error = "";
    this.notice = "";
    this.includeWorkers = true;
    this.includeArtifacts = true;
    this.includePreviews = true;
    this.includeOrchestrators = false;
    this.includeProfileState = false;
    this.keepMeta = false;
    this.confirmDays = null;
    this._reqSeq = 0;
  }

  get busy() {
    return this.loading || this.cleaning;
  }

  get canEdit() {
    return Boolean(this.allowChanges());
  }

  _spawn(cx, work) {
    if (cx && typeof cx.spawn === "function") {
      return cx.spawn(async (spawnedCx) => work(spawnedCx ?? cx));
    }
    const fallback = cx ?? { notify() {} };
    return Promise.resolve().then(() => work(fallback));
  }

  refresh(cx) {
    const seq = ++this._reqSeq;
    this.loading = true;
    this.error = "";
    cx?.notify?.();
    return this._spawn(cx, async (taskCx) => {
      try {
        const res = await this.target.pool(["gc", "--summary"], { timeout: 60000 });
        if (seq !== this._reqSeq) return false;
        this.summary = res && typeof res === "object" ? res : null;
        this.loading = false;
        taskCx?.notify?.();
        return true;
      } catch (err) {
        if (seq !== this._reqSeq) return false;
        this.loading = false;
        this.error = String(err?.message || err || "Could not scan storage");
        taskCx?.notify?.();
        return false;
      }
    });
  }

  bucketReclaim(bucket) {
    if (!bucket || typeof bucket !== "object") {
      return { bytes: 0, workers: 0, artifacts: 0, orchSpaces: 0, profileState: 0, previews: 0 };
    }
    const workers = this.includeWorkers ? Number(bucket.worker_eligible || 0) : 0;
    const workerBytes = this.includeWorkers ? Number(bucket.worker_bytes || 0) : 0;
    const orchSpaces = this.includeOrchestrators ? Number(bucket.orch_spaces_eligible || 0) : 0;
    const orchBytes = this.includeOrchestrators ? Number(bucket.orch_spaces_bytes || 0) : 0;
    const artifacts = this.includeArtifacts ? Number(bucket.orch_artifacts_files || 0) : 0;
    const artifactBytes = this.includeArtifacts
      ? Number(this.includeOrchestrators ? (bucket.orch_artifacts_in_kept_spaces_bytes || 0) : (bucket.orch_artifacts_bytes || 0))
      : 0;
    const profileState = this.includeProfileState ? Number(bucket.profile_state_eligible || 0) : 0;
    const profileBytes = this.includeProfileState ? Number(bucket.profile_state_bytes || 0) : 0;
    const previews = this.includePreviews ? Number(bucket.preview_entries || 0) : 0;
    const previewBytes = this.includePreviews ? Number(bucket.preview_bytes || 0) : 0;
    return {
      bytes: workerBytes + orchBytes + artifactBytes + profileBytes + previewBytes,
      workers,
      artifacts,
      orchSpaces,
      profileState,
      previews,
    };
  }

  selectedBucket(days) {
    const list = Array.isArray(this.summary?.buckets) ? this.summary.buckets : [];
    return list.find((b) => Number(b?.days) === Number(days)) || null;
  }

  hasAnyScope() {
    return this.includeWorkers || this.includeArtifacts || this.includePreviews ||
      this.includeOrchestrators || this.includeProfileState;
  }

  runCleanup(days, cx) {
    if (!this.canEdit || this.busy || !this.hasAnyScope()) return Promise.resolve(false);
    const args = [
      "gc",
      `--max-age=${days}d`,
      `--include-workers=${this.includeWorkers ? "true" : "false"}`,
      `--include-artifacts=${this.includeArtifacts ? "true" : "false"}`,
      `--include-orchestrators=${this.includeOrchestrators ? "true" : "false"}`,
      `--include-profile-state=${this.includeProfileState ? "true" : "false"}`,
      `--include-previews=${this.includePreviews ? "true" : "false"}`,
      `--keep-meta=${this.keepMeta ? "true" : "false"}`,
      "--apply",
      "--json",
    ];
    this.cleaning = true;
    this.error = "";
    this.notice = "";
    this.confirmDays = null;
    cx?.notify?.();
    return this._spawn(cx, async (taskCx) => {
      try {
        const report = await this.target.pool(args, { timeout: 120000 });
        this.cleaning = false;
        const freed = formatStorageBytes(report?.reclaimed_bytes || 0);
        const parts = [];
        if (report?.removed > 0) parts.push(`${report.removed} worker session${report.removed === 1 ? "" : "s"}`);
        if (report?.orch_artifacts_removed > 0) parts.push(`${report.orch_artifacts_removed} artifact file${report.orch_artifacts_removed === 1 ? "" : "s"}`);
        if (report?.orch_spaces_removed > 0) parts.push(`${report.orch_spaces_removed} orchestrator chat${report.orch_spaces_removed === 1 ? "" : "s"}`);
        if (report?.profile_state_removed > 0) parts.push(`${report.profile_state_removed} profile state dir${report.profile_state_removed === 1 ? "" : "s"}`);
        if (report?.previews_removed > 0) parts.push(`${report.previews_removed} preview${report.previews_removed === 1 ? "" : "s"}`);
        const detail = parts.length ? ` (${parts.join(", ")})` : "";
        this.notice = `Freed ${freed}${detail}. Kept last ${days} day${days === 1 ? "" : "s"}.`;
        if (Array.isArray(report?.errors) && report.errors.length > 0) {
          this.error = `Completed with ${report.errors.length} error(s): ${report.errors[0]}`;
        }
        taskCx?.notify?.();
        return await this.refresh(taskCx);
      } catch (err) {
        this.cleaning = false;
        this.error = String(err?.message || err || "Cleanup failed");
        taskCx?.notify?.();
        return false;
      }
    });
  }

  renderCheckbox(t, id, checked, label, tooltip, onToggle) {
    const disabled = this.busy || !this.canEdit;
    return h_flex()
      .id(id)
      .gap(6)
      .items_center()
      .flex_none()
      .tooltip(tooltip)
      .when(disabled, (el) => el.opacity(0.5))
      .child(
        Checkbox.new(`${id}-chk`)
          .tab_index(0)
          .checked(Boolean(checked))
          .disabled(disabled)
          .accessibility_label(label)
          .on_change((next, cx) => {
            if (Boolean(next) === Boolean(checked)) return;
            onToggle(Boolean(next), cx);
          })
          .child(
            div()
              .size(14)
              .flex()
              .items_center()
              .justify_center()
              .rounded(3)
              .border_1()
              .border_color(checked ? t.accent : t.input)
              .bg(checked ? t.accent : t.surface)
              .text_color(t.solid_foreground)
              .text_size(10)
              .child(checked ? "✓" : "")
          )
      )
      .child(
        div()
          .text_size(11)
          .text_color(t.foreground)
          .when(!disabled, (el) => el.cursor_pointer().on_click((_e, cx) => onToggle(!checked, cx)))
          .child(label)
      );
  }

  renderStatCard(t, id, title, sizeBytes, subtitle) {
    return v_flex()
      .id(id)
      .flex_1()
      .min_w(130)
      .p(9)
      .gap(3)
      .rounded(6)
      .bg(t.background)
      .border_1()
      .border_color(t.border)
      .child(div().text_size(10.5).text_color(t.muted).child(title))
      .child(div().text_size(15).font_semibold().text_color(t.foreground).child(formatStorageBytes(sizeBytes)))
      .child(div().text_size(10).text_color(t.dim).truncate().tooltip(subtitle).child(subtitle));
  }

  render(t) {
    const s = this.summary;
    const busy = this.busy;
    const canEdit = this.canEdit;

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
            .hover((st) => (primary ? st.opacity(0.88) : st.bg(t.hover)))
            .on_click(onClick)
        )
        .child(label);

    const header = h_flex()
      .id("storage-header")
      .w_full()
      .items_center()
      .justify_between()
      .gap(8)
      .child(
        h_flex()
          .gap(8)
          .items_center()
          .child(div().text_size(13).font_semibold().text_color(t.foreground).child("Saved Sessions & Storage"))
          .when(Boolean(s), (el) =>
            el.child(
              div()
                .id("storage-total-badge")
                .px(7)
                .py(2)
                .rounded(5)
                .bg(t.selected)
                .border_1()
                .border_color(t.accent)
                .text_size(11)
                .font_semibold()
                .text_color(t.accent)
                .child(formatStorageBytes(s.total_bytes))
            )
          )
      )
      .child(btn("storage-refresh", this.loading ? "Scanning…" : "Refresh", false, busy, (_e, cx) => this.refresh(cx)));

    if (!s && this.loading) {
      return v_flex()
        .id("storage-panel")
        .w_full()
        .gap(10)
        .child(header)
        .child(div().p(12).rounded(7).bg(t.surface).border_1().border_color(t.border)
          .text_size(11.5).text_color(t.muted).child("Scanning saved sessions, orchestrator state, and preview cache…"));
    }

    const workers = s?.worker_sessions ?? {};
    const orch = s?.orchestrator_state ?? {};
    const prof = s?.profile_state ?? {};
    const prev = s?.preview_cache ?? {};

    const presetDays = [14, 7, 3, 1];
    const confirmBucket = this.confirmDays != null ? this.selectedBucket(this.confirmDays) : null;
    const confirmInfo = confirmBucket ? this.bucketReclaim(confirmBucket) : null;

    const spacesList = Array.isArray(s?.spaces) ? s.spaces : [];

    return v_flex()
      .id("storage-panel")
      .w_full()
      .gap(10)
      .child(header)
      .when(Boolean(this.error), (el) =>
        el.child(
          div()
            .id("storage-error")
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.blocked)
            .text_size(11)
            .text_color(t.blocked)
            .child(this.error)
        )
      )
      .when(Boolean(this.notice), (el) =>
        el.child(
          div()
            .id("storage-notice")
            .px(10)
            .py(6)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(t.done ?? t.accent)
            .text_size(11)
            .text_color(t.done ?? t.accent)
            .child(this.notice)
        )
      )
      .when(Boolean(s), (el) =>
        el
          .child(
            h_flex()
              .id("storage-breakdown")
              .w_full()
              .gap(8)
              .flex_wrap()
              .child(
                this.renderStatCard(
                  t,
                  "storage-card-workers",
                  "Worker sessions",
                  workers.bytes || 0,
                  `${workers.count || 0} saved${workers.active_count ? ` · ${workers.active_count} active` : ""}`
                )
              )
              .child(
                this.renderStatCard(
                  t,
                  "storage-card-orchestrators",
                  "Orchestrators & artifacts",
                  orch.bytes || 0,
                  `${formatStorageBytes(orch.artifacts_bytes || 0)} artifacts · ${formatStorageBytes(orch.state_bytes || 0)} chats`
                )
              )
              .child(
                this.renderStatCard(
                  t,
                  "storage-card-profiles",
                  "Profile state",
                  prof.bytes || 0,
                  `${prof.count || 0} saved profile state dir${prof.count === 1 ? "" : "s"}`
                )
              )
              .child(
                this.renderStatCard(
                  t,
                  "storage-card-previews",
                  "Preview cache",
                  prev.bytes || 0,
                  `${prev.count || 0} cached desktop preview${prev.count === 1 ? "" : "s"}`
                )
              )
          )
          .child(
            v_flex()
              .id("storage-cleanup-card")
              .w_full()
              .p(10)
              .gap(9)
              .rounded(7)
              .bg(t.surface)
              .border_1()
              .border_color(t.border)
              .child(
                v_flex()
                  .gap(2)
                  .child(div().text_size(12).font_semibold().text_color(t.foreground).child("Quick cleanup by retention period"))
                  .child(
                    div()
                      .text_size(10.5)
                      .text_color(t.muted)
                      .child("Delete older saved data while keeping recent days. Active/running sessions and account credentials (vaults) are never deleted.")
                  )
              )
              .child(
                h_flex()
                  .id("storage-scopes")
                  .w_full()
                  .gap(12)
                  .flex_wrap()
                  .items_center()
                  .child(
                    this.renderCheckbox(
                      t,
                      "storage-scope-workers",
                      this.includeWorkers,
                      "Worker sessions",
                      "Delete stopped worker session directories older than the selected retention period",
                      (v, cx) => {
                        this.includeWorkers = v;
                        this.confirmDays = null;
                        cx.notify();
                      }
                    )
                  )
                  .child(
                    this.renderCheckbox(
                      t,
                      "storage-scope-artifacts",
                      this.includeArtifacts,
                      "Old orchestrator artifacts",
                      "Delete old videos/files inside orchestrator /mnt/data older than the cutoff (keeps orchestrator chat history)",
                      (v, cx) => {
                        this.includeArtifacts = v;
                        this.confirmDays = null;
                        cx.notify();
                      }
                    )
                  )
                  .child(
                    this.renderCheckbox(
                      t,
                      "storage-scope-previews",
                      this.includePreviews,
                      "Preview cache",
                      "Delete cached read-only artifact preview copies older than the cutoff",
                      (v, cx) => {
                        this.includePreviews = v;
                        this.confirmDays = null;
                        cx.notify();
                      }
                    )
                  )
                  .child(
                    this.renderCheckbox(
                      t,
                      "storage-scope-orchestrators",
                      this.includeOrchestrators,
                      "Inactive orchestrator chats",
                      "Delete entire inactive orchestrator state directories with no activity within the retention window",
                      (v, cx) => {
                        this.includeOrchestrators = v;
                        this.confirmDays = null;
                        cx.notify();
                      }
                    )
                  )
                  .child(
                    this.renderCheckbox(
                      t,
                      "storage-scope-profiles",
                      this.includeProfileState,
                      "Old profile state",
                      "Delete profile-edit runtime state directories with no activity within the retention window",
                      (v, cx) => {
                        this.includeProfileState = v;
                        this.confirmDays = null;
                        cx.notify();
                      }
                    )
                  )
                  .child(
                    this.renderCheckbox(
                      t,
                      "storage-scope-keep-meta",
                      this.keepMeta,
                      "Keep meta.json",
                      "Keep tiny worker meta.json history records while removing bulky state/ and artifacts/",
                      (v, cx) => {
                        this.keepMeta = v;
                        this.confirmDays = null;
                        cx.notify();
                      }
                    )
                  )
              )
              .child(
                h_flex()
                  .id("storage-presets")
                  .w_full()
                  .gap(8)
                  .flex_wrap()
                  .children(
                    presetDays.map((days) => {
                      const bucket = this.selectedBucket(days);
                      const info = this.bucketReclaim(bucket);
                      const selected = this.confirmDays === days;
                      const nothingToFree = info.bytes <= 0 && info.workers === 0 && info.artifacts === 0 &&
                        info.orchSpaces === 0 && info.profileState === 0 && info.previews === 0;
                      const disabled = busy || !canEdit || !this.hasAnyScope() || nothingToFree;
                      const dayLabel = days === 1 ? "Keep last 1 day" : `Keep last ${days} days`;
                      return v_flex()
                        .id(`storage-preset-${days}d`)
                        .flex_1()
                        .min_w(135)
                        .p(8)
                        .gap(3)
                        .rounded(6)
                        .bg(selected ? t.selected : t.background)
                        .border_1()
                        .border_color(selected ? t.accent : t.border)
                        .when(disabled, (d) => d.opacity(0.45))
                        .when(!disabled, (d) =>
                          d
                            .cursor_pointer()
                            .hover((st) => st.border_color(t.accent).bg(t.hover))
                            .on_click((_e, cx) => {
                              this.confirmDays = selected ? null : days;
                              this.error = "";
                              cx.notify();
                            })
                        )
                        .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child(dayLabel))
                        .child(
                          div()
                            .text_size(11)
                            .font_medium()
                            .text_color(nothingToFree ? t.dim : t.accent)
                            .child(nothingToFree ? "Nothing older" : `Free ~${formatStorageBytes(info.bytes)}`)
                        )
                        .child(
                          div()
                            .text_size(9.5)
                            .text_color(t.muted)
                            .truncate()
                            .child(
                              [
                                info.workers > 0 && `${info.workers} workers`,
                                info.artifacts > 0 && `${info.artifacts} artifacts`,
                                info.orchSpaces > 0 && `${info.orchSpaces} orch`,
                                info.previews > 0 && `${info.previews} previews`,
                              ]
                                .filter(Boolean)
                                .join(" · ") || "Up to date"
                            )
                        );
                    })
                  )
              )
              .when(this.confirmDays != null && confirmInfo != null, (card) =>
                card.child(
                  h_flex()
                    .id("storage-confirm-bar")
                    .w_full()
                    .p(9)
                    .gap(8)
                    .items_center()
                    .justify_between()
                    .rounded(6)
                    .bg(t.background)
                    .border_1()
                    .border_color(t.blocked)
                    .child(
                      v_flex()
                        .flex_1()
                        .min_w(0)
                        .gap(2)
                        .child(
                          div()
                            .text_size(11.5)
                            .font_semibold()
                            .text_color(t.blocked)
                            .child(
                              `Delete data older than ${this.confirmDays} day${this.confirmDays === 1 ? "" : "s"} (~${formatStorageBytes(confirmInfo.bytes)})?`
                            )
                        )
                        .child(
                          div()
                            .text_size(10)
                            .text_color(t.muted)
                            .child("This removes old files permanently. Running/active sessions and account vaults remain untouched.")
                        )
                    )
                    .child(
                      h_flex()
                        .gap(6)
                        .flex_none()
                        .child(
                          btn("storage-confirm-cancel", "Cancel", false, busy, (_e, cx) => {
                            this.confirmDays = null;
                            cx.notify();
                          })
                        )
                        .child(
                          h_flex()
                            .id("storage-confirm-apply")
                            .h(26)
                            .px(11)
                            .items_center()
                            .justify_center()
                            .rounded(6)
                            .bg(t.blocked)
                            .text_color(t.solid_foreground)
                            .text_size(11)
                            .font_semibold()
                            .when(busy, (b) => b.opacity(0.5))
                            .when(!busy, (b) =>
                              b
                                .cursor_pointer()
                                .hover((st) => st.opacity(0.9))
                                .on_click((_e, cx) => this.runCleanup(this.confirmDays, cx))
                            )
                            .child(this.cleaning ? "Cleaning…" : "Confirm delete")
                        )
                    )
                )
              )
          )
          .child(
            v_flex()
              .id("storage-spaces-card")
              .w_full()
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
                  .child(div().text_size(12).font_semibold().text_color(t.foreground).child(`Spaces by disk usage (${spacesList.length})`))
                  .child(div().text_size(10).text_color(t.dim).child("Workers + orchestrator chats & artifacts"))
              )
              .children(
                spacesList.length === 0
                  ? [div().py(6).text_size(11).text_color(t.dim).child("No saved sessions found.")]
                  : spacesList.map((sp, idx) =>
                      h_flex()
                        .id(`storage-space-${idx}`)
                        .w_full()
                        .px(8)
                        .py(6)
                        .gap(8)
                        .items_center()
                        .rounded(5)
                        .bg(t.background)
                        .child(
                          v_flex()
                            .flex_1()
                            .min_w(0)
                            .gap(1)
                            .child(
                              h_flex()
                                .gap(6)
                                .items_center()
                                .child(
                                  div()
                                    .min_w(0)
                                    .truncate()
                                    .text_size(11.5)
                                    .font_medium()
                                    .text_color(t.foreground)
                                    .tooltip(sp.key || sp.label)
                                    .child(sp.label || sp.key)
                                )
                                .when(Boolean(sp.active), (row) =>
                                  row.child(
                                    div()
                                      .px(5)
                                      .py(1)
                                      .rounded(4)
                                      .bg(t.selected)
                                      .text_size(9.5)
                                      .text_color(t.accent)
                                      .child("active")
                                  )
                                )
                            )
                            .child(
                              div()
                                .text_size(10)
                                .text_color(t.muted)
                                .truncate()
                                .child(
                                  [
                                    sp.worker_count > 0 && `${sp.worker_count} workers (${formatStorageBytes(sp.worker_bytes)})`,
                                    sp.orchestrator_bytes > 0 &&
                                      `orch ${formatStorageBytes(sp.orchestrator_bytes)}${sp.artifacts_bytes > 0 ? ` · ${formatStorageBytes(sp.artifacts_bytes)} artifacts` : ""}`,
                                    sp.last_activity && `last ${formatShortDate(sp.last_activity)}`,
                                  ]
                                    .filter(Boolean)
                                    .join(" · ")
                                )
                            )
                        )
                        .child(
                          div()
                            .flex_none()
                            .text_size(12)
                            .font_semibold()
                            .text_color(t.foreground)
                            .child(formatStorageBytes(sp.total_bytes))
                        )
                    )
              )
          )
      );
  }
}
