import { View, div, svg } from "gpui-kit";
import { h_flex, v_flex } from "gpui-base";
import { closeOverlay, exec, home, props, terminals, theme, window } from "herdr";

export const eligibleActivity = session => Boolean(session?.activity && typeof session.activity === "object");

export function activityArgs(session, after) {
  const activity = session.activity ?? session;
  const identity = {
    run_id: activity.run_id,
    started_at: activity.started_at,
    id: session.id,
    created_ms: session.created_ms,
  };
  if (Number.isFinite(after)) identity.after = after;
  return ["sessions", "--activity", JSON.stringify(identity)];
}

const palette = t => ({
  bg: t.background, fg: t.foreground, muted: t.muted ?? t.dim, dim: t.dim,
  border: t.border, hover: t.hover, selected: t.selected, accent: t.accent,
  good: t.done ?? t.working, bad: t.blocked, input: t.input,
});

export function countdown(ms) {
  const seconds = Math.max(0, Math.ceil(ms / 1000));
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes}m ${String(seconds % 60).padStart(2, "0")}s`;
  const hours = Math.floor(minutes / 60);
  return `${hours}h ${String(minutes % 60).padStart(2, "0")}m`;
}

function elapsed(ms) {
  if (ms < 1000) return `${Math.max(0, Math.round(ms))}ms`;
  const seconds = Math.floor(ms / 1000);
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes}m ${String(seconds % 60).padStart(2, "0")}s`;
  const hours = Math.floor(minutes / 60);
  return `${hours}h ${String(minutes % 60).padStart(2, "0")}m`;
}

function time(at) {
  if (!Number.isFinite(at)) return "—";
  const date = new Date(at);
  return [date.getHours(), date.getMinutes(), date.getSeconds()].map(value => String(value).padStart(2, "0")).join(":");
}

export function eventText(event) {
  const labels = {
    attempt: "Attempt", streaming: "Streaming", success: "Succeeded", error: "Failed",
    blocked: "Blocked", canceled: "Canceled",
  };
  const sequence = Number.isFinite(event.request) ? `Request ${event.request}` : "Request";
  const attempt = Number.isFinite(event.attempt) && event.attempt > 0
    ? event.attempt > 1 ? ` · Retry ${event.attempt - 1} (attempt ${event.attempt})` : ` · Attempt 1` : "";
  const status = Number.isFinite(event.status) ? ` · HTTP ${event.status}` : "";
  const duration = Number.isFinite(event.duration_ms)
    ? ` · ${event.duration_ms < 1000 ? `${Math.round(event.duration_ms)}ms` : event.duration_ms < 10_000 ? `${(event.duration_ms / 1000).toFixed(1)}s` : countdown(event.duration_ms)}` : "";
  const label = event.kind === "attempt" ? `Attempt ${event.attempt || 1}` : labels[event.kind] ?? "Activity";
  const retry = event.kind === "attempt" ? "" : attempt;
  return `${sequence} · ${label}${retry}${status}${duration}`;
}

export function activityStatus(state, active, events, accounts, now, pause, networkError = null) {
  if (networkError) return { compact: "Reconnecting", detail: networkError, tone: "bad" };
  if ((state === "live" || state === "legacy") && pause && pause.until_ms > now) {
    const compact = pause.status === 429
      ? `Shared rate limit · 429 · ${countdown(pause.until_ms - now)}`
      : `Model paused · ${pause.status || "provider"} · all accounts · ${countdown(pause.until_ms - now)}`;
    return { compact, detail: compact, tone: "bad" };
  }
  if (state !== "live") {
    const compact = state === "legacy" ? "Legacy · current Space observations"
      : state === "ended" ? "Run ended" : state === "unavailable" ? "Activity unavailable" : "Connecting…";
    const detail = state === "legacy"
      ? "Legacy visibility: current Space observations for this model; original grant, active key and history are unknown."
      : compact;
    return { compact, detail, tone: "muted" };
  }
  if (active.some(item => item.kind === "blocked")) {
    const blocked = active.find(item => item.kind === "blocked");
    return { compact: "Blocked", detail: blocked.reason || "Request blocked", tone: "bad" };
  }
  const streaming = active.filter(item => item.kind === "streaming");
  if (streaming.length) {
    const names = [...new Set(streaming.map(item => accounts.get(item.account)?.label ?? item.account).filter(Boolean))];
    const compact = `Streaming${names.length ? ` · ${names.join(", ")}` : ""}`;
    return { compact, detail: compact, tone: "good" };
  }
  if (active.length) {
    const names = [...new Set(active.map(item => accounts.get(item.account)?.label ?? item.account).filter(Boolean))];
    const compact = `In progress${names.length ? ` · ${names.join(", ")}` : ""}`;
    return { compact, detail: compact, tone: "good" };
  }
  const latest = [...events].reverse().find(item => ["error", "blocked", "success", "canceled"].includes(item.kind));
  if (!latest) return { compact: "Idle", detail: "Idle", tone: "muted" };
  const account = accounts.get(latest.account);
  const label = account?.label ?? latest.account;
  if (latest.kind === "blocked") return { compact: "Blocked", detail: latest.reason || "Request blocked", tone: "bad" };
  if (latest.kind === "error") {
    const cooling = account && Number.isFinite(account.until_ms) && account.until_ms > now
      ? ` · ${label} cooling down ${countdown(account.until_ms - now)}` : "";
    const reason = latest.reason || (latest.status ? `HTTP ${latest.status}` : "Upstream error");
    const compact = `Failed · HTTP ${latest.status || "error"}${label ? ` · ${label}` : ""}${cooling ? ` · ${countdown(account.until_ms - now)}` : ""}`;
    return { compact, detail: `${reason}${cooling}`, tone: "bad" };
  }
  const compact = latest.kind === "success" ? `Idle · last success${label ? ` · ${label}` : ""}` : "Idle · canceled";
  const detail = latest.kind === "success" ? `Last request succeeded${label ? ` on ${label}` : ""}` : "Last request canceled";
  return { compact, detail, tone: "muted" };
}

function accountState(account, state, now) {
  if (state === "legacy") {
    return Number.isFinite(account.until_ms)
      ? `Shared cooldown · ${countdown(account.until_ms - now)}`
      : `Shared status · ${account.reason || "observed by current policy"}`;
  }
  if (!Number.isFinite(account.until_ms)) {
    return account.reason ? `Unavailable · ${account.reason}` : "Ready";
  }
  if (account.until_ms > now) {
    const kind = /\b429\b/.test(account.reason ?? "") ? "429 quota" : /\b503\b/.test(account.reason ?? "") ? "503 cooldown" : "Cooling down";
    return `${kind} · ${countdown(account.until_ms - now)}`;
  }
  return "Eligible";
}

function accountRow(t, account, state, now, activeEvents = []) {
  const remaining = Number.isFinite(account.until_ms) && account.until_ms > now;
  const unknown = state !== "legacy" && !Number.isFinite(account.until_ms);
  const usage = account.usage;
  const usageText = usage && Number.isFinite(usage.rpd)
    ? `${usage.rpd}${Number.isFinite(usage.rpd_limit) ? `/${usage.rpd_limit}` : ""} today` : null;
  const tight = Number.isFinite(usage?.rpd_limit) && usage.rpd_limit > 0 && usage.rpd / usage.rpd_limit >= 0.8;
  const activeCount = activeEvents.length;
  const activeKind = activeEvents.some(event => event.kind === "streaming") ? "Streaming" : "Pending";
  const activeStarted = activeEvents.reduce((at, event) => Number.isFinite(event.at_ms) ? Math.min(at, event.at_ms) : at, Infinity);
  const activeLabel = activeCount
    ? `Active · ${activeKind}${activeCount > 1 ? ` ×${activeCount}` : ""} · ${elapsed(Number.isFinite(activeStarted) ? Math.max(0, now - activeStarted) : 0)}` : null;
  const statusLabel = activeLabel
    ? `${activeLabel}${remaining ? ` · ${accountState(account, state, now)}` : ""}`
    : accountState(account, state, now);
  return h_flex().h(31).px(9).gap(8).flex_none().items_center().rounded(6)
    .when(activeCount > 0, el => el.bg(t.selected).border_l(2).border_color(t.accent))
    .hover(s => s.bg(t.hover))
    .child(div().size(6).rounded_full().flex_none()
      .bg(unknown ? t.dim : remaining ? t.bad : state === "legacy" ? t.accent : t.good))
    .child(div().flex_1().min_w(0).truncate().text_size(12).text_color(t.fg).child(account.label || account.id))
    .when(Boolean(usageText), el => el.child(div().flex_none().text_size(10).text_color(tight ? t.bad : t.dim)
      .tooltip("Locally observed Google project usage; this is not the provider's exact remaining quota.").child(usageText)))
      .child(div().flex_none().text_size(11).text_color(activeLabel ? t.accent : unknown ? t.muted : remaining ? t.bad : t.muted)
      .tooltip(account.reason || "Account readiness and cooldown")
      .child(statusLabel));
}

function timelineRow(t, event, accounts, index) {
  const failed = event.kind === "error" || event.kind === "blocked";
  const account = accounts.get(event.account)?.label ?? event.account;
  const reason = event.reason && !/^attempt\s*\d+$/i.test(event.reason.trim()) ? event.reason : null;
  const request = Number.isFinite(event.request) ? `#${event.request}` : "—";
  const attempt = event.attempt > 1 ? `retry ${event.attempt - 1}` : event.attempt > 0 ? `attempt ${event.attempt}` : "—";
  const kind = { attempt: "Attempt", streaming: "Streaming", success: "Succeeded", error: "Failed", blocked: "Blocked", canceled: "Canceled" }[event.kind] ?? "Event";
  const status = Number.isFinite(event.status) ? `${kind} · HTTP ${event.status}` : kind;
  const duration = Number.isFinite(event.duration_ms) ? elapsed(event.duration_ms) : "";
  const rawReason = reason || (event.status === 429 ? "Rate limited" : event.status === 503 ? "Temporarily unavailable" : "");
  const shortReason = /temporarily unavailable|\b503\b/i.test(rawReason) ? "Temporarily unavailable"
    : /rpd|daily.*limit|daily quota/i.test(rawReason) ? rawReason
      : rawReason;
  const details = [eventText(event), reason].filter(Boolean).join(" · ");
  return h_flex().id(`pool-activity-event-${event.request ?? "x"}-${event.kind}-${event.attempt ?? 0}-${event.at_ms ?? "x"}-${index}`).h(27).px(8).gap(8).flex_none().items_center().rounded(5)
    .hover(s => s.bg(t.hover))
    .tooltip(details)
    .child(div().w(60).flex_none().text_size(11).text_color(t.dim).child(time(event.at_ms)))
    .child(div().w(82).flex_none().truncate().text_size(11).text_color(t.dim).child(`${request} · ${attempt}`))
    .child(div().w(104).flex_none().truncate().text_size(11.5).font_medium().text_color(failed ? t.bad : event.kind === "success" ? t.good : t.fg).child(status))
    .child(div().w(90).flex_none().truncate().text_size(11).text_color(t.fg).child(account || "—"))
    .child(div().w(50).flex_none().text_size(11).text_color(t.dim).child(duration))
    .child(div().flex_1().min_w(70).truncate().text_size(11).text_color(failed ? t.bad : t.muted).tooltip(rawReason).child(shortReason));
}

export default class PoolActivity extends View {
  init(options, cx) {
    const p = options ?? props();
    this.overlay = p.overlay;
    this.session = p.session;
    this.agentName = p.agentName || this.session?.id || "Agent";
    this.model = p.model || "Model unavailable";
    this.closed = false;
    this.state = null;
    this.snapshot = null;
    this.error = null;
    this.revision = undefined;
    this.retryRequested = false;
    this.receivedAt = Date.now();
    this.start(cx);
    cx.timer.every(1000, cx => {
      if (this.closed || !window()?.visible) return;
      if (!this.validIdentity()) {
        this.state = "ended";
        this.snapshot = this.snapshot ? { ...this.snapshot, active: [] } : null;
      }
      cx.notify();
    });
  }

  validIdentity() {
    const machine = this.session?.machine ?? null;
    const current = terminals().find(item => {
      const bare = item.address?.slice(item.address.indexOf("/") + 1);
      const owner = item.address?.includes("/") ? item.address.slice(0, item.address.indexOf("/")) : null;
      return bare === this.session.id && owner === machine;
    });
    return current?.state === "live" && current.created_ms === this.session.created_ms;
  }

  start(cx) {
    if (this.polling || this.closed) return;
    this.polling = true;
    cx.spawn(async cx => {
      let delay = 0;
      try {
        while (!this.closed) {
          if (!window()?.visible) { await cx.sleep(1000); continue; }
          if (!this.validIdentity()) {
            this.state = "ended";
            this.error = null;
            this.snapshot = this.snapshot ? { ...this.snapshot, active: [] } : null;
            cx.notify();
            return;
          }
          while (delay > 0 && !this.closed && !this.retryRequested) {
            const step = Math.min(delay, 250);
            await cx.sleep(step);
            delay -= step;
          }
          if (this.closed) return;
          if (this.retryRequested) { this.retryRequested = false; delay = 0; this.error = null; }
          if (!window()?.visible) continue;
          let reply;
          try {
            const args = activityArgs(this.session, this.revision);
            const machine = this.session.machine;
            reply = machine
              ? await exec("sh", ["-c", 'if [ -x "$HOME/.local/bin/herdr-pool" ]; then exec "$HOME/.local/bin/herdr-pool" "$@"; fi; exec herdr-pool "$@"', "herdr-pool", ...args], { on: machine, timeout: 8000 })
              : await exec(`${home()}/.local/bin/herdr-pool`, args, { timeout: 8000 });
            if (this.closed) return;
            if (!window()?.visible) {
              this.snapshot = this.snapshot ? { ...this.snapshot, active: [] } : null;
              continue;
            }
            if (!this.validIdentity()) {
              this.state = "ended";
              this.snapshot = this.snapshot ? { ...this.snapshot, active: [] } : null;
              cx.notify();
              return;
            }
            if (reply.code !== 0) throw new Error("Pool activity is temporarily unavailable");
            const result = JSON.parse(reply.stdout);
            if (!["live", "ended", "legacy", "unavailable"].includes(result.state)) throw new Error("Unexpected activity response");
            this.snapshot = result;
            this.state = result.state;
            this.revision = Number.isFinite(result.revision) ? result.revision : this.revision;
            this.receivedAt = Date.now();
            this.error = null;
            cx.notify();
            if (result.state === "ended" || result.state === "unavailable") return;
            delay = 0;
          } catch {
            this.snapshot = this.snapshot ? { ...this.snapshot, active: [], accounts: [] } : null;
            this.error = "Could not refresh activity. Retrying shortly.";
            cx.notify();
            delay = Math.min(delay ? delay * 2 : 1200, 12000);
          }
        }
      } finally {
        this.polling = false;
      }
    });
  }

  retry(cx) {
    this.retryRequested = true;
    if (!this.polling) {
      this.state = null;
      this.error = null;
      this.start(cx);
    }
    cx.notify();
  }

  close() {
    this.closed = true;
    this.snapshot = this.snapshot ? { ...this.snapshot, active: [] } : null;
    closeOverlay(this.overlay);
  }

  render() {
    const t = palette(theme());
    const data = this.snapshot ?? {};
    const now = (data.now_ms ?? Date.now()) + (Date.now() - (this.receivedAt ?? Date.now()));
    const accounts = Array.isArray(data.accounts) ? data.accounts : [];
    const accountMap = new Map(accounts.map(account => [account.id, account]));
    const events = Array.isArray(data.events) ? [...data.events].reverse() : [];
    const active = this.state === "legacy" ? [] : Array.isArray(data.active) ? data.active : [];
    const activeByAccount = new Map();
    for (const item of active) if (item.account) {
      const current = activeByAccount.get(item.account) ?? [];
      current.push(item);
      activeByAccount.set(item.account, current);
    }
    const activeAccounts = [...activeByAccount].map(([id, activeEvents]) => ({ id, activeEvents, account: accountMap.get(id) }));
    const last = this.state === "legacy" ? null : [...(Array.isArray(data.events) ? data.events : [])].reverse().find(item => item.account && ["attempt", "streaming", "success", "error"].includes(item.kind));
    const lastLabel = this.state === "legacy" ? "Unknown" : last ? accountMap.get(last.account)?.label ?? last.account : "None yet";
    const pause = data.shared_pause;
    const signal = activityStatus(this.state, active, Array.isArray(data.events) ? data.events : [], accountMap, now, pause, this.error);
    const statusColor = signal.tone === "bad" ? t.bad : signal.tone === "good" ? t.good : t.muted;
    const readyCount = accounts.filter(account => account.until_ms <= now || (!Number.isFinite(account.until_ms) && !account.reason)).length;
    const coolingCount = accounts.filter(account => Number.isFinite(account.until_ms) && account.until_ms > now).length;
    const unavailableCount = accounts.length - readyCount - coolingCount;
    const orderedAccounts = [...accounts].sort((a, b) => (activeByAccount.get(b.id)?.length ?? 0) - (activeByAccount.get(a.id)?.length ?? 0));
    const close = h_flex().id("pool-activity-close").size(28).flex_none().items_center().justify_center().rounded(6)
      .text_color(t.muted).hover(s => s.bg(t.hover).text_color(t.fg)).cursor_pointer().tooltip("Close monitor")
      .on_mouse_down("left", (_e, cx) => cx.stop_propagation()).on_click(() => this.close())
      .child(svg("mods/workspace-chrome/x.svg").size(13));
    const retry = this.error || this.state === "unavailable" || this.state === "ended";
    return v_flex().id("pool-activity-window").w(620).h(570).min_w(480).min_h(420).overflow_hidden()
      .bg(t.bg).text_color(t.fg).border(1).border_color(t.border).rounded(9)
      .child(h_flex().h(48).px(16).gap(12).flex_none().items_center().border_b(1).border_color(t.border)
        .child(v_flex().flex_1().min_w(0).gap(2)
          .child(div().text_size(13).font_semibold().truncate().child(`Pool activity · ${this.agentName}`))
          .child(div().min_w(0).truncate().text_size(10.5).text_color(statusColor).tooltip(signal.detail).child(signal.compact)))
        .child(div().text_size(11).text_color(t.muted).truncate().max_w(160).child(this.session.provider || "API pool"))
        .when(this.session.jev || this.session.pinned, el => el.child(h_flex().gap(4).items_center()
          .when(Boolean(this.session.jev), row => row.child(div().px(5).py(2).rounded(4).bg(t.hover).text_size(9).text_color(t.muted).child("JEV")))
          .when(Boolean(this.session.pinned), row => row.child(div().px(5).py(2).rounded(4).bg(t.hover).text_size(9).text_color(t.muted).child("Pinned key")))))
        .child(close))
      .child(h_flex().h(56).px(16).gap(18).flex_none().items_center().border_b(1).border_color(t.border)
      .child(v_flex().flex_1().min_w(0).gap(2).child(div().text_size(10).text_color(t.dim).child("FIXED MODEL"))
          .child(div().truncate().text_size(12).tooltip(this.model).child(this.model))
          .when(Boolean(this.session.previous_model), el => el.child(div().min_w(0).truncate().text_size(10.5).text_color(t.dim)
            .tooltip(`Handed off from ${this.session.previous_model}`).child(`Handed off from ${this.session.previous_model}`))))
        .child(v_flex().flex_none().max_w(180).gap(3).child(div().text_size(10).text_color(t.dim)
          .child(this.state === "legacy" ? "LEGACY STATUS" : active.length ? "ACTIVE NOW" : "LAST USED"))
          .child(div().min_w(0).truncate().text_size(12)
            .tooltip(this.state === "legacy" ? "The original grant and active key cannot be identified for a legacy run." : active.length ? activeAccounts.map(({ account, id }) => account?.label || id).join(", ") : lastLabel)
            .child(this.state === "legacy" ? "Unknown" : active.length ? activeAccounts.map(({ account, id }) => account?.label || id).join(", ") : lastLabel))))
      .child(h_flex().h(54).px(16).gap(0).flex_none().items_center().border_b(1).border_color(t.border)
        .children([["Requests", data.requests], ["Attempts", data.attempts], ["Retries", data.retries], ["Errors", data.errors]].map(([label, count]) =>
          v_flex().flex_1().gap(3).child(div().text_size(10).text_color(t.dim)
            .when(label === "Retries", el => el.tooltip("Counts in-gateway retries of one request. A fresh OpenCode retry starts a new request number."))
            .child(label))
            .child(div().text_size(15).font_semibold().child(this.state === "legacy" ? "—" : Number.isFinite(count) ? String(count) : "—")))))
      .child(v_flex().flex_1().min_h(0).overflow_y_scrollbar().mode("hover").px(12).py(10).gap(10)
        .child(v_flex().id("pool-activity-accounts").h(180).max_h(180).overflow_y_scrollbar().mode("hover").flex_none().gap(3)
          .child(h_flex().h(24).px(8).items_center().justify_between()
            .child(div().text_size(11).font_medium().text_color(t.muted)
              .tooltip("Current Space-wide key status for this model; exact legacy grant and history are unavailable.")
              .child(this.state === "legacy" ? `Space observations · this model (${accounts.length})` : `Accounts · ${accounts.length}`))
            .child(div().text_size(10).text_color(t.dim).child(this.state === "legacy" ? "Shared status · key identity and history unknown" : `Ready ${readyCount} · Cooling ${coolingCount} · Unavailable ${unavailableCount}`)))
          .children(orderedAccounts.length ? orderedAccounts.map(account => accountRow(t, account, this.state, now, activeByAccount.get(account.id) ?? []))
            : [div().px(9).py(8).text_size(11).text_color(t.dim).child(this.state === "legacy" ? "No current Space observations." : "Waiting for account status…")]))
        .child(v_flex().flex_1().min_h(120).gap(3)
          .child(h_flex().h(26).px(8).flex_none().items_center().justify_between()
            .child(div().text_size(11).font_medium().text_color(t.muted).child("Recent activity"))
            .child(div().text_size(10).text_color(t.dim).child("Newest first")))
          .child(v_flex().id("pool-activity-events").flex_1().min_h(0).overflow_y_scrollbar().mode("hover").children(events.length
            ? events.map((event, index) => timelineRow(t, event, accountMap, index))
            : [div().px(9).py(8).text_size(11).text_color(t.dim).child(this.state === "legacy" ? "Legacy sessions have no live event history." : "No requests recorded for this run.")]))))
      .when(Boolean(this.error), el => el.child(div().flex_none().px(18).py(5).text_size(11).text_color(t.bad).child(this.error)))
      .when(retry, el => el.child(h_flex().h(42).flex_none().px(16).items_center().justify_between().border_t(1).border_color(t.border)
        .child(div().text_size(11).text_color(t.dim).child(this.state === "ended" ? "This run is no longer active." : "Activity could not be loaded."))
        .child(div().id("pool-activity-retry").px(10).py(5).rounded(6).text_size(11).text_color(t.accent)
          .hover(s => s.bg(t.hover)).cursor_pointer().on_mouse_down("left", (_e, cx) => cx.stop_propagation())
          .on_click((_e, cx) => this.retry(cx)).child("Retry"))));
  }
}
