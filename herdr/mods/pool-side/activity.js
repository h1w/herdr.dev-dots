import { div, svg } from "gpui-kit";
import { h_flex, v_flex } from "gpui-base";
import { closeOverlay, exec, home, terminals, theme, window } from "herdr";

export function readPoolSessions(machine, args, timeout) {
  if (!machine) return exec(`${home()}/.local/bin/herdr-pool`, args, { timeout });
  const command = 'if [ -x "$HOME/.local/bin/herdr-pool" ]; then exec "$HOME/.local/bin/herdr-pool" "$@"; fi; exec herdr-pool "$@"';
  return exec("sh", ["-c", command, "herdr-pool", ...args], { on: machine, timeout });
}

export function activityArgs(session, after) {
  const activity = session.activity ?? session;
  const identity = {
    run_id: activity.run_id,
    started_at: activity.started_at,
    id: session.id,
    created_ms: session.created_ms,
    client_status: true,
  };
  if (Number.isFinite(after)) identity.after = after;
  return ["sessions", "--activity", JSON.stringify(identity)];
}

const palette = t => ({
  bg: t.background, fg: t.foreground, muted: t.muted ?? t.dim, dim: t.dim,
  border: t.border, hover: t.hover, selected: t.selected, accent: t.accent,
  good: t.done ?? t.working, bad: t.blocked, warn: t.ansi3 ?? t.working ?? t.blocked,
});

const SLOW_WAIT_MS = 15_000;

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
  return countdown(Math.floor(ms / 1000) * 1000);
}

function time(at) {
  if (!Number.isFinite(at)) return "—";
  const date = new Date(at);
  return [date.getHours(), date.getMinutes(), date.getSeconds()].map(value => String(value).padStart(2, "0")).join(":");
}

// Show the first complete second after a fractional reset time.
function deadline(until) {
  return time(Math.ceil(until / 1000) * 1000);
}

function gatewayStatus(data, active, now) {
  const known = Number.isFinite(data.initial_timeout_ms) && data.initial_timeout_ms > 0;
  const perKey = known && data.attempt_timeout_ms > 0 && data.attempt_timeout_ms < data.initial_timeout_ms;
  const connect = data.connect_timeout_ms > 0 ? `Connect ≤ ${elapsed(data.connect_timeout_ms)}` : "";
  const attempt = perKey ? `${elapsed(data.attempt_timeout_ms)} per key` : "";
  const info = known
    ? [connect, attempt, `Initial timeout · ${elapsed(data.initial_timeout_ms)} total`].filter(Boolean).join(" · ")
    : "Older gateway · relaunch this worker for updated retries";
  const detail = perKey
    ? "The countdown is for the current key. Pool can retry an unanswered request on another eligible key within the total time. Streaming has no initial timeout."
    : known
    ? "The time to start a response includes connecting and switching keys. A stream can continue past this limit."
    : "This process does not report its timeouts. Resume the worker in a new process to apply the latest retry policy.";
  const retry = data.client_retry;
  if (Number.isSafeInteger(retry?.attempt) && retry.attempt > 0) {
    const when = retry.until_ms > now ? `retry in ${countdown(retry.until_ms - now)}` : "retry due";
    return {
      label: `OpenCode · attempt ${retry.attempt} · ${when}`,
      extra: known ? info : "Older gateway · relaunch worker",
      detail: `Retry shown by the OpenCode terminal. Pool retries are counted separately. ${detail}`,
      warn: true,
    };
  }
  const pending = active.filter(item => item.kind === "attempt" && Number.isFinite(item.deadline_ms));
  const remaining = pending.slice(0, 2).map(item =>
    `#${item.request} · ${item.deadline_ms > now ? countdown(item.deadline_ms - now) + " left" : "deadline reached"}`);
  if (pending.length > 2) remaining.push(`+${pending.length - 2}`);
  return { label: info, extra: remaining.join("   "), detail, warn: !known };
}

function shortReason(reason) {
  return (reason || "").replace(/^Google AI Studio (?:Free Tier )?/i, "")
    .replace(/^provider /i, "")
    .replace(/ \([45]\d\d\)$/, "")
    .replace(/^[a-z]/, c => c.toUpperCase());
}

// Keep account numbers visible in narrow columns. The row tooltip and the
// accounts list always retain the original label.
function shortAccount(label) {
  const compact = (label || "—").replace(/^Google AI Studio (\d+)$/i, "GAI $1").replace(/^OpenRouter (\d+)$/i, "OR $1");
  const chars = [...compact];
  return chars.length <= 26 ? compact : chars.slice(0, 18).join("") + "…" + chars.slice(-6).join("");
}

// Timeline events are newest first. Keep the latest state of each attempt,
// including in-flight requests, and preserve local refusals as their own rows.
function recentAttempts(events) {
  const seen = new Set();
  return events.filter(event => {
    if (event.kind === "blocked" || !event.attempt) return true;
    const key = `${event.request}/${event.attempt}`;
    if (seen.has(key)) return false;
    seen.add(key);
    return true;
  });
}

function isLocalDeadline(event) {
  return event.source === "deadline" || event.reason === "Initial response deadline reached";
}

function eventStatus(event) {
  if (isLocalDeadline(event)) return "Time limit";
  if (!Number.isFinite(event.status)) return "";
  const source = event.kind === "blocked" ? "Reason" : event.source === "network" ? "Network"
    : event.source === "stream" ? "Stream" : "HTTP";
  return `${source} ${event.status}`;
}

export function eventText(event) {
  const labels = {
    attempt: "Attempt", streaming: "Streaming", success: "Succeeded", error: "Failed",
    blocked: "Blocked", canceled: "Canceled",
  };
  const sequence = Number.isFinite(event.request) ? `Request ${event.request}` : "Request";
  const attempt = Number.isFinite(event.attempt) && event.attempt > 0
    ? event.attempt > 1 ? ` · Retry ${event.attempt - 1} (attempt ${event.attempt})` : ` · Attempt 1` : "";
  const status = eventStatus(event);
  const duration = Number.isFinite(event.duration_ms)
    ? ` · ${event.duration_ms < 1000 ? `${Math.round(event.duration_ms)}ms` : event.duration_ms < 10_000 ? `${(event.duration_ms / 1000).toFixed(1)}s` : countdown(event.duration_ms)}` : "";
  const label = event.kind === "attempt" ? `Attempt ${event.attempt || 1}` : labels[event.kind] ?? "Activity";
  const retry = event.kind === "attempt" ? "" : attempt;
  return `${sequence} · ${label}${retry}${status ? " · " + status : ""}${duration}`;
}

export function activityStatus(state, active, events, accounts, now, pause, networkError = null) {
  if (networkError) return { compact: "Reconnecting", detail: networkError, tone: "bad" };
  if ((state === "live" || state === "legacy") && !active.length && pause && pause.until_ms > now) {
    const remaining = `${countdown(pause.until_ms - now)} · until ${deadline(pause.until_ms)}`;
    const compact = pause.status === 429
      ? `Shared rate limit · 429 · ${remaining}`
      : `Model paused · ${pause.status || "provider"} · all accounts · ${remaining}`;
    return { compact, detail: compact, tone: "bad" };
  }
  if (state !== "live") {
    const compact = state === "legacy" ? "Legacy · current Space observations"
      : state === "ended" ? "Run ended" : state === "unavailable" ? "Activity unavailable" : "Connecting…";
    const detail = state === "legacy"
      ? "Current pool for this model under the Space policy. The agent predates live tracking."
      : compact;
    return { compact, detail, tone: "muted" };
  }
  if (active.some(item => item.kind === "blocked")) {
    const blocked = active.find(item => item.kind === "blocked");
    return { compact: "Blocked", detail: blocked.reason || "Request blocked", tone: "bad" };
  }
  const streaming = active.filter(item => item.kind === "streaming");
  if (active.length) {
    const pending = active.filter(item => item.kind !== "streaming");
    const retrying = new Set(pending.filter(item => item.attempt > 1).map(item => item.request));
    let unrecoveredFailure = null;
    let recovered = false;
    for (let index = events.length - 1; index >= 0; index--) {
      const event = events[index];
      if (event.kind === "success" || event.kind === "canceled") recovered = true;
      if (event.kind !== "error") continue;
      // Another OpenCode call (for example a title request) can finish
      // while the request being retried is still waiting on its next key.
      if (retrying.has(event.request)) { unrecoveredFailure = event; break; }
      if (!recovered && !unrecoveredFailure) unrecoveredFailure = event;
    }
    const failure = unrecoveredFailure && [
      Number.isFinite(unrecoveredFailure.request) && `#${unrecoveredFailure.request}`,
      eventStatus(unrecoveredFailure),
      (accounts.get(unrecoveredFailure.account)?.label ?? unrecoveredFailure.account) &&
        shortAccount(accounts.get(unrecoveredFailure.account)?.label ?? unrecoveredFailure.account),
    ].filter(Boolean).join(" ");
    const pendingRows = pending.map(item => {
      const request = Number.isFinite(item.request) ? `#${item.request}` : "request";
      const retry = Number.isFinite(item.attempt) && item.attempt > 1 ? `Pool retry ${item.attempt - 1} · ${request}` : request;
      const duration = Number.isFinite(item.at_ms) ? elapsed(Math.max(0, now - item.at_ms)) : "elapsed unknown";
      const slow = Number.isFinite(item.at_ms) && now - item.at_ms >= SLOW_WAIT_MS;
      return `${slow ? "Slow · " : ""}${retry} waiting ${duration}`;
    });
    const streamingRows = streaming.map(item => {
      const request = Number.isFinite(item.request) ? ` #${item.request}` : "";
      const label = pending.length ? "" : accounts.get(item.account)?.label ?? item.account;
      return `Streaming${request}${label ? ` · ${label}` : ""}`;
    });
    const rows = [...pendingRows, ...streamingRows];
    if (pending.length && unrecoveredFailure) rows.push(failure);
    const compact = rows.join(" · ");
    const onlyStreaming = streaming.length === active.length;
    const slow = pending.some(item => Number.isFinite(item.at_ms) && now - item.at_ms >= SLOW_WAIT_MS);
    return { compact, detail: compact, tone: slow ? "warn" : onlyStreaming ? "good" : "muted" };
  }
  const latest = [...events].reverse().find(item => ["error", "blocked", "success", "canceled"].includes(item.kind));
  if (!accounts.size && (!latest || latest.kind === "success" || latest.kind === "canceled")) {
    return { compact: "No eligible keys", detail: "No keys are currently eligible for this Pool route.", tone: "bad" };
  }
  // Another worker or the final successful request can use the last slot.
  // The account snapshot is fresher than the previous request's outcome.
  const rows = [...accounts.values()];
  const exhausted = rows.length > 0 && rows.every(row => row.until_ms > now ||
    (!Number.isFinite(row.until_ms) && row.reason));
  const earliest = exhausted ? Math.min(...rows.map(row => row.until_ms > now ? row.until_ms : Infinity)) : Infinity;
  if (exhausted && (!latest || latest.kind === "success" || latest.kind === "canceled")) {
    const compact = Number.isFinite(earliest) ? `No keys ready · until ${deadline(earliest)}` : "No eligible keys";
    return { compact, detail: compact, tone: "bad" };
  }
  if (!latest) return { compact: "Idle", detail: "Idle", tone: "muted" };
  const account = accounts.get(latest.account);
  const label = account?.label ?? latest.account;
  if (isLocalDeadline(latest)) {
    return { compact: `#${latest.request} stopped · response time limit reached`,
      detail: latest.reason || "The gateway stopped waiting for a response. Other keys may still be available.", tone: "bad" };
  }
  if (latest.kind === "blocked") {
    const title = exhausted ? "No keys ready" : latest.attempt ? "Last request stopped" : "Last request blocked";
    const until = Number.isFinite(earliest) ? earliest : latest.until_ms;
    const wait = until > now ? `until ${deadline(until)}` : "";
    const compact = [title, wait, latest.status, shortReason(latest.reason)].filter(Boolean).join(" · ");
    return { compact, detail: compact, tone: "bad" };
  }
  if (latest.kind === "error") {
    const cooling = account && Number.isFinite(account.until_ms) && account.until_ms > now
      ? ` · ${label} cooling down ${countdown(account.until_ms - now)}` : "";
    const reason = latest.reason || (latest.status ? `HTTP ${latest.status}` : "Upstream error");
    const failure = latest.status >= 400 ? eventStatus(latest) : shortReason(reason);
    const compact = `Failed · ${failure}${label ? ` · ${label}` : ""}${cooling ? ` · ${countdown(account.until_ms - now)} · until ${deadline(account.until_ms)}` : ""}`;
    return { compact, detail: `${reason}${cooling}`, tone: "bad" };
  }
  const compact = latest.kind === "success" ? `Idle · last success${label ? ` · ${label}` : ""}` : "Idle · canceled";
  const detail = latest.kind === "success" ? `Last request succeeded${label ? ` on ${label}` : ""}` : "Last request canceled";
  return { compact, detail, tone: latest.kind === "success" ? "good" : "muted" };
}

function accountState(account, now) {
  if (Number.isFinite(account.until_ms) && account.until_ms > now) {
    const reason = account.reason || "";
    const quota = reason.match(/\b(RPD|RPM|TPD|TPM)\b/);
    const code = reason.match(/\b(4\d\d|5\d\d)\b/);
    const kind = quota ? `${quota[1]} limit` : code ? (code[1] === "429" ? "429 quota" : `${code[1]} cooldown`)
      : /rate limit/i.test(reason) ? "Rate limit" : "Cooling down";
    return `${kind} · ${countdown(account.until_ms - now)}`;
  }
  if (!Number.isFinite(account.until_ms) && account.reason) return account.reason;
  return "No observed cooldown";
}

function accountRow(t, account, now, activeEvents = []) {
  const remaining = Number.isFinite(account.until_ms) && account.until_ms > now;
  const unavailable = !Number.isFinite(account.until_ms) && Boolean(account.reason);
  const usage = account.usage;
  const usageText = usage && Number.isFinite(usage.rpd)
    ? `${usage.rpd}${Number.isFinite(usage.rpd_limit) ? `/${usage.rpd_limit}` : ""} today` : null;
  const tight = Number.isFinite(usage?.rpd_limit) && usage.rpd_limit > 0 && usage.rpd / usage.rpd_limit >= 0.8;
  const activeCount = activeEvents.length;
  const streams = activeEvents.filter(event => event.kind === "streaming").length;
  const activeKind = streams > 0 && streams < activeCount
    ? `${streams} streaming · ${activeCount - streams} pending`
    : (streams ? "Streaming" : "Pending") + (activeCount > 1 ? ` ×${activeCount}` : "");
  const activeStarted = activeEvents.reduce((at, event) => Number.isFinite(event.at_ms) ? Math.min(at, event.at_ms) : at, Infinity);
  const slowPending = activeEvents.filter(event => event.kind !== "streaming" && Number.isFinite(event.at_ms) && now - event.at_ms >= SLOW_WAIT_MS);
  const slowPendingStarted = slowPending.reduce((at, event) => Math.min(at, event.at_ms), Infinity);
  const activeLabel = activeCount
    ? slowPending.length
      ? `Active · Slow pending ${elapsed(Math.max(0, now - slowPendingStarted))}${activeCount > 1 ? ` · ${activeKind}` : ""}`
      : `Active · ${activeKind} · ${elapsed(Number.isFinite(activeStarted) ? Math.max(0, now - activeStarted) : 0)}`
    : null;
  const statusLabel = activeLabel
    ? `${activeLabel}${remaining || unavailable ? ` · ${accountState(account, now)}` : ""}`
    : accountState(account, now);
  return h_flex().h(31).px(9).gap(8).flex_none().items_center().rounded(6)
    .when(activeCount > 0, el => el.bg(t.selected).border_l(2).border_color(t.accent))
    .hover(s => s.bg(t.hover))
    .child(div().size(6).rounded_full().flex_none()
      .bg(remaining || unavailable ? t.bad : slowPending.length ? t.warn : activeCount ? t.accent : t.dim))
    .child(div().flex_1().min_w(0).truncate().text_size(12).text_color(t.fg)
      .tooltip(account.label && account.label !== account.id ? `${account.label} · ${account.id}` : account.id)
      .child(account.label || account.id))
    .when(Boolean(usageText), el => el.child(div().flex_none().text_size(11).text_color(tight ? remaining ? t.bad : t.warn : t.muted)
      .tooltip(`Local requests for this Google project · ${usage.rpm ?? "—"} in the last minute · ${usageText}`).child(usageText)))
    .child(div().flex_none().max_w(334).truncate().text_size(11.5).text_color(remaining || unavailable ? t.bad : slowPending.length ? t.warn : activeLabel ? t.accent : t.muted)
      .tooltip(remaining ? `${account.reason || "Cooling down"} · until ${deadline(account.until_ms)}`
        : unavailable ? `${account.reason} · unavailable` : "No cooldown is currently observed. This does not verify that the key is healthy.")
      .child(statusLabel));
}

function timelineRow(t, event, accounts, index, events, allEvents, active, now) {
  const failed = event.kind === "error" || event.kind === "blocked";
  const account = accounts.get(event.account)?.label ?? event.account;
  const reason = event.reason || "";
  const request = Number.isFinite(event.request) ? `#${event.request}` : "—";
  const attempt = event.attempt > 1 ? ` · retry ${event.attempt - 1}` : "";
  const activeEvent = active.get(`${event.request ?? "x"}/${event.attempt ?? 0}`);
  const activeKindMatches = activeEvent?.kind === event.kind;
  const kind = event.kind === "attempt" && activeKindMatches ? "Waiting"
    : { attempt: "Started", streaming: "Streaming", success: "Succeeded", error: "Failed", blocked: "Blocked", canceled: "Canceled" }[event.kind] ?? "Event";
  const source = eventStatus(event);
  const status = event.kind === "blocked" ? event.attempt ? "Pool stopped" : "Blocked locally"
    : event.status >= 400 ? source.startsWith("HTTP") ? `${kind} · ${source}` : source : kind;
  const duration = activeKindMatches && Number.isFinite(activeEvent.at_ms)
    ? elapsed(Math.max(0, now - activeEvent.at_ms))
    : Number.isFinite(event.duration_ms) ? elapsed(event.duration_ms) : "";
  const rawReason = reason || (event.status === 429 ? "Rate limited" : event.status === 503 ? "Temporarily unavailable" : "");
  const previous = (event.kind === "attempt" || !allEvents && event.account) && event.attempt > 1
    ? events.find(e => e.request === event.request && e.kind === "error" && e.attempt === event.attempt - 1) : null;
  const previousLabel = previous && (accounts.get(previous.account)?.label || previous.account);
  const note = event.kind === "blocked"
    ? [event.status, event.until_ms ? `until ${deadline(event.until_ms)}` : shortReason(rawReason)].filter(Boolean).join(" · ")
    : [previousLabel && `From ${shortAccount(previousLabel)}`, shortReason(rawReason)].filter(Boolean).join(" · ");
  const routeTag = [event.provider, event.model].filter(Boolean).join(" · ");
  const details = [eventText(event), routeTag, account, previousLabel && `From ${previousLabel}`, reason, event.until_ms && `until ${deadline(event.until_ms)}`].filter(Boolean).join(" · ");
  return h_flex().id(`pool-activity-event-${event.request ?? "x"}-${event.kind}-${event.attempt ?? 0}-${event.at_ms ?? "x"}-${index}`).h(27).px(8).gap(8).flex_none().items_center().rounded(5)
    .hover(s => s.bg(t.hover))
    .tooltip(details)
    .child(div().w(60).flex_none().text_size(11).text_color(t.muted).child(time(event.at_ms)))
    .child(div().w(96).flex_none().truncate().text_size(11.5).text_color(attempt ? t.accent : t.muted).child(request + attempt))
    .child(div().w(130).flex_none().truncate().text_size(11.5).font_medium().text_color(failed ? t.bad : event.kind === "success" ? t.good : t.fg).child(status))
    .child(div().w(190).flex_none().truncate().text_size(11.5).text_color(t.fg).child(shortAccount(account)))
    .child(div().w(58).flex_none().truncate().text_size(11).text_color(t.muted).child(duration))
    .child(div().flex_1().min_w(0).truncate().text_size(11.5).text_color(previousLabel ? t.accent : t.muted).child(note));
}

export default class PoolActivity {
  init(p, cx) {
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
    this.allEvents = false;
    this.receivedAt = Date.now();
    this.start(cx);
    this.clock = cx.timer.every(1000, cx => {
      if (this.closed || this.state === "ended" || !window()?.visible) return;
      if (!this.validIdentity()) return this.end(cx);
      if (this.snapshot?.active?.length || this.snapshot?.client_retry || this.snapshot?.accounts?.some(a => a.until_ms)) cx.notify();
    });
  }

  validIdentity() {
    const { machine, id } = this.session;
    const address = machine ? `${machine}/${id}` : id;
    const current = terminals().find(item => item.address === address);
    return current?.state === "live" && current.created_ms === this.session.created_ms;
  }

  end(cx) {
    this.state = "ended";
    this.error = null;
    this.snapshot = this.snapshot ? { ...this.snapshot, active: [] } : null;
    this.clock?.cancel?.();
    cx.notify();
  }

  start(cx) {
    if (this.polling || this.closed) return;
    this.polling = true;
    this.reader = cx.spawn(async cx => {
      let delay = 0;
      try {
        while (!this.closed && this.state !== "ended") {
          if (!window()?.visible) {
            this.revision = undefined;
            await cx.sleep(1000);
            continue;
          }
          for (let wait = delay; wait > 0 && !this.closed && !this.retryRequested; wait -= 250) {
            await cx.sleep(Math.min(wait, 250));
          }
          if (this.closed || this.state === "ended") return;
          if (this.retryRequested) { this.retryRequested = false; delay = 0; this.error = null; }
          if (!window()?.visible) continue;
          if (!this.validIdentity()) return this.end(cx);
          try {
            const args = activityArgs(this.session, this.revision);
            const reply = await readPoolSessions(this.session.machine, args, 8000);
            if (this.closed || this.state === "ended") return;
            if (!window()?.visible) {
              this.snapshot = this.snapshot ? { ...this.snapshot, active: [] } : null;
              continue;
            }
            if (!this.validIdentity()) return this.end(cx);
            if (reply.code !== 0) throw new Error("Pool activity is temporarily unavailable");
            const result = JSON.parse(reply.stdout);
            if (result.state === "ended") return this.end(cx);
            // Metadata can appear before the launch finishes its model check.
            if (result.state === "unavailable") {
              this.state = "unavailable";
              throw new Error("Gateway not ready");
            }
            if (!["live", "legacy"].includes(result.state) || !Number.isSafeInteger(result.revision)) throw new Error("Unexpected activity response");
            this.snapshot = result;
            this.state = result.state;
            this.revision = result.revision;
            this.receivedAt = Date.now();
            this.error = null;
            cx.notify();
            delay = 0;
          } catch {
            if (this.closed || this.state === "ended") return;
            this.revision = undefined;
            this.snapshot = this.snapshot ? { ...this.snapshot, active: [], accounts: [], shared_pause: null, client_retry: null } : null;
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

  dispose() {
    if (this.closed) return;
    this.closed = true;
    this.clock?.cancel?.();
    this.reader?.cancel?.();
    this.snapshot = null;
  }

  close() {
    this.dispose();
    closeOverlay(this.overlay);
  }

  render() {
    const t = palette(theme());
    const data = this.snapshot ?? {};
    const now = (data.now_ms ?? Date.now()) + (Date.now() - (this.receivedAt ?? Date.now()));
    const observed = Array.isArray(data.accounts) ? data.accounts : [];
    const accounts = this.state === "ended" ? [] : observed;
    const accountMap = new Map(observed.map(account => [account.id, account]));
    const events = Array.isArray(data.events) ? [...data.events].reverse() : [];
    const timeline = this.allEvents ? events : recentAttempts(events);
    const active = this.state === "legacy" ? [] : Array.isArray(data.active) ? data.active : [];
    const activeByAccount = new Map();
    const activeByAttempt = new Map();
    for (const item of active) if (item.account) {
      const current = activeByAccount.get(item.account) ?? [];
      current.push(item);
      activeByAccount.set(item.account, current);
    }
    for (const item of active) activeByAttempt.set(`${item.request ?? "x"}/${item.attempt ?? 0}`, item);
    const legacy = this.state === "legacy" || this.session.legacy;
    const showGatewayInfo = this.state === "live" && !this.error && !legacy;
    const jevPaused = showGatewayInfo && data.jev_paused_until_ms > now;
    const gateway = gatewayStatus(data, active, now);
    const membershipWarning = showGatewayInfo && !this.session?.pinned && data.live_membership !== true;
    const last = events.find(item => item.account);
    const activeLabels = [...activeByAccount.keys()].map(id => accountMap.get(id)?.label || id);
    const lastLabel = last ? accountMap.get(last.account)?.label || last.account : "None yet";
    const route = data.current_route;
    const routeText = route ? [route.provider, route.model].filter(Boolean).join(" · ") : "";
    const routeFull = route ? [route.provider, route.model, route.account && route.account !== route.provider ? `(${route.account})` : ""].filter(Boolean).join(" · ") : "";
    const accountLabel = routeText || (activeLabels.length > 1 ? activeLabels.map(shortAccount).join(", ") : activeLabels[0] || lastLabel);
    const signal = activityStatus(this.state, active, data.events || [], accountMap, now, data.shared_pause, this.error);
    const statusColor = t[signal.tone] ?? t.muted;
    const activeKeys = activeByAccount.size;
    const activeEligibleKeys = [...activeByAccount.keys()].filter(id => accountMap.has(id)).length;
    const activePoolKeys = this.session?.pinned ? activeKeys : activeEligibleKeys;
    const activeOutsidePoolKeys = this.session?.pinned ? 0 : activeKeys - activeEligibleKeys;
    const cooling = accounts.filter(account => !activeByAccount.has(account.id) && Number.isFinite(account.until_ms) && account.until_ms > now).length;
    const unavailable = accounts.filter(account => !activeByAccount.has(account.id) && !Number.isFinite(account.until_ms) && account.reason).length;
    const idleEligible = Math.max(0, accounts.length - activeEligibleKeys - cooling - unavailable);
    const counts = [activePoolKeys > 0 && `${activePoolKeys} active`, accounts.length && `${idleEligible} eligible`, cooling && `${cooling} cooling`, unavailable && `${unavailable} unavailable`]
      .filter(Boolean).join(" · ");
    const excluded = showGatewayInfo && !this.session?.pinned && Number.isSafeInteger(data.space_excluded) && data.space_excluded > 0
      ? `${data.space_excluded} Pool key${data.space_excluded === 1 ? "" : "s"} excluded by Space` : "";
    const priority = account => activeByAccount.has(account.id) ? 0
      : Number.isFinite(account.until_ms) && account.until_ms > now ? account.until_ms
      : !Number.isFinite(account.until_ms) && account.reason ? Number.MAX_SAFE_INTEGER : 1;
    const orderedAccounts = [...accounts].sort((a, b) => priority(a) - priority(b));
    const metrics = [
      ["OpenCode requests", data.requests, "Requests received from OpenCode, including its own retries"],
      ["Attempts", data.attempts, "All attempts sent to the provider, including retries"],
      ["Pool retries", data.retries, "Extra attempts within one request. An OpenCode retry starts a new request."],
      ["Errors", data.errors, "Failed attempts, including network errors, timeouts and failures followed by a successful retry"],
      ["Blocked", data.blocked, "Requests stopped locally before contacting the provider"],
    ];
    const close = h_flex().id("pool-activity-close").size(28).flex_none().items_center().justify_center().rounded(6)
      .text_color(t.muted).hover(s => s.bg(t.hover).text_color(t.fg)).cursor_pointer().tooltip("Close monitor")
      .on_mouse_down("left", (_e, cx) => cx.stop_propagation()).on_click(() => this.close())
      .child(svg("mods/workspace-chrome/x.svg").size(13));
    const retry = this.error || this.state === "unavailable";
    return v_flex().id("pool-activity-window").size_full().min_w(480).min_h(420).overflow_hidden()
      .on_mouse_down_out((_e, cx) => { this.close(); cx?.stop_propagation?.(); })
      .bg(t.bg).text_color(t.fg).border(1).border_color(t.border).rounded(9)
      .child(h_flex().h(48).px(16).gap(12).flex_none().items_center().border_b(1).border_color(t.border)
        .child(v_flex().flex_1().min_w(0).gap(2)
          .child(div().text_size(13).font_semibold().truncate().child(`Pool activity · ${this.agentName}`))
          .child(div().min_w(0).truncate().text_size(11.5).text_color(statusColor).tooltip(signal.detail).child(signal.compact)))
        .child(div().text_size(11).text_color(t.muted).truncate().max_w(160).child(this.session.provider || "API pool"))
        .when(this.session.jev || this.session.pinned, el => el.child(h_flex().gap(4).items_center()
          .when(Boolean(this.session.jev), row => row.child(div().px(5).py(2).rounded(4).bg(t.hover).text_size(9).text_color(t.muted).child("JEV")))
          .when(Boolean(this.session.pinned), row => row.child(div().px(5).py(2).rounded(4).bg(t.hover).text_size(9).text_color(t.muted).child("Pinned key")))))
        .child(close))
      .child(h_flex().h(56).px(16).gap(18).flex_none().items_center().border_b(1).border_color(t.border)
        .child(v_flex().flex_1().min_w(0).gap(2).child(div().text_size(10).text_color(t.muted).child("FIXED MODEL"))
          .child(div().truncate().text_size(12).tooltip(this.model).child(this.model))
          .when(Boolean(this.session.previous_model), el => el.child(div().min_w(0).truncate().text_size(10.5).text_color(t.muted)
            .tooltip(`Handed off from ${this.session.previous_model}`).child(`Handed off from ${this.session.previous_model}`))))
        .child(v_flex().flex_none().max_w(420).gap(3)
          .child(div().text_size(10).text_color(t.muted).child(legacy ? "ACTIVE ACCOUNT"
            : active.length && !this.session?.pinned && activeEligibleKeys === 0 ? "ACTIVE · OUTSIDE POOL"
              : active.length ? "ACTIVE NOW" : "LAST USED"))
          .child(div().min_w(0).truncate().text_size(12).text_color(active.length ? t.accent : t.fg)
            .tooltip(legacy ? "Earlier launches do not report the active account." : routeFull || activeLabels.join(", ") || lastLabel)
            .child(legacy ? "Unknown" : accountLabel))))
      .child(legacy
        ? v_flex().h(54).px(16).justify_center().gap(2).flex_none().border_b(1).border_color(t.border)
          .child(div().text_size(12).child("This agent started before live tracking was available."))
          .child(div().text_size(11.5).text_color(t.muted).child("Shared usage and limits can include other agents. The next launch will show individual requests."))
        : h_flex().h(54).px(16).flex_none().items_center().border_b(1).border_color(t.border)
          .children(metrics.map(([label, count, help]) =>
            v_flex().flex_1().gap(3).tooltip(help)
              .child(div().text_size(11).text_color(t.muted).child(label))
              .child(div().text_size(15).font_semibold().child(Number.isFinite(count) ? String(count) : "—")))))
      .when(membershipWarning, el => el.child(h_flex().id("pool-activity-membership-warning").h(25).px(16).gap(8).flex_none().items_center().border_b(1).border_color(t.border)
        .text_size(11).text_color(t.warn)
        .tooltip("This running gateway has a fixed Pool key list. Resume or relaunch this worker to include newly eligible Pool keys.")
        .child("Fixed key list · relaunch worker to add keys")))
      .when(jevPaused, el => el.child(h_flex().id("pool-activity-jev-pause").h(25).px(16).flex_none().items_center().border_b(1).border_color(t.border)
        .text_size(11).text_color(t.warn)
        .tooltip("Responses failed across multiple Google projects. Only new automatic selections skip this model. Existing sessions can still retry.")
        .child(`JEV skips this model for new workers · ${countdown(data.jev_paused_until_ms - now)} · until ${deadline(data.jev_paused_until_ms)}`)))
      .when(!legacy && showGatewayInfo, el => el.child(h_flex().id("pool-activity-gateway-info").h(27).px(16).gap(8).flex_none().items_center().border_b(1).border_color(t.border)
        .tooltip(gateway.detail)
        .child(div().flex_1().min_w(0).truncate().text_size(11).text_color(gateway.warn ? t.bad : t.muted).child(gateway.label))
        .when(Boolean(gateway.extra), row => row.child(div().max_w(300).truncate().text_size(11).text_color(t.muted).child(gateway.extra)))))
      .child(v_flex().flex_1().min_h(0).overflow_hidden().px(12).py(10).gap(6)
        .child(h_flex().h(22).px(8).flex_none().items_center().justify_between()
          .child(div().text_size(12).font_medium().child(`${legacy ? "Current pool for this Space" : "Accounts"} · ${accounts.length}`))
          .child(div().min_w(0).truncate().text_size(11).text_color(t.muted)
            .tooltip(excluded ? "Space → Allowed Accounts · choose Pool to include a key." : "Active keys are serving requests. Idle eligible means no observed cooldown. Key health is unverified.")
            .child([counts, activeOutsidePoolKeys > 0 && `${activeOutsidePoolKeys} active outside pool`, excluded].filter(Boolean).join(" · "))))
        .child(v_flex().id("pool-activity-accounts").min_h(0).gap(2)
          .when(legacy, el => el.flex_1())
          .when(!legacy, el => el.flex_none().h(Math.min(8, Math.max(accounts.length, 1)) * 33))
          .overflow_y_scrollbar().mode("hover")
          .children(orderedAccounts.length ? orderedAccounts.map(account => accountRow(t, account, now, activeByAccount.get(account.id)))
            : [div().px(9).py(6).text_size(11.5).text_color(t.muted).child(
              this.state === "ended" ? "This run has ended." : legacy ? "No current Space observations."
                : retry ? "Account status unavailable." : this.state === "live" ? "No eligible accounts." : "Waiting for account status…")]))
        .when(!legacy, el => el.child(h_flex().h(27).px(8).flex_none().items_center().justify_between()
          .border_t(1).border_color(t.border)
          .child(div().text_size(12).font_medium().child("Recent activity"))
          .child(h_flex().gap(4).items_center().children(["Attempts", "All events"].map((label, index) => {
            const selected = Boolean(index) === Boolean(this.allEvents);
            return div().id(`pool-activity-mode-${index}`).px(7).py(2).rounded(4).text_size(10.5)
              .bg(selected ? t.selected : t.bg).text_color(selected ? t.fg : t.muted)
              .tooltip(index ? "Show all recorded events, newest first" : "One row per attempt, newest first")
              .when(!selected, el => el.cursor_pointer().hover(s => s.bg(t.hover))
                .on_click((_e, cx) => { this.allEvents = Boolean(index); cx.notify(); })).child(label);
          }))))
          .child(v_flex().id(this.allEvents ? "pool-activity-events" : "pool-activity-attempts").flex_1().min_h(0).overflow_y_scrollbar().mode("hover").children(timeline.length
            ? timeline.map((event, index) => timelineRow(t, event, accountMap, index, events, this.allEvents, activeByAttempt, now))
            : [div().px(9).py(6).text_size(11.5).text_color(t.muted).child("No requests recorded for this run.")]))))
      .when(retry, el => el.child(h_flex().h(42).flex_none().px(16).items_center().justify_between().border_t(1).border_color(t.border)
        .child(div().text_size(11.5).text_color(t.muted).child(this.error || "Activity could not be loaded."))
        .child(div().id("pool-activity-retry").px(10).py(5).rounded(6).text_size(11).text_color(t.accent)
          .hover(s => s.bg(t.hover)).cursor_pointer().on_mouse_down("left", (_e, cx) => cx.stop_propagation())
          .on_click((_e, cx) => this.retry(cx)).child("Retry"))));
  }
}
