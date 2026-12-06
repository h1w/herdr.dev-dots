import { View, div } from "gpui-kit";
import { h_flex, v_flex, InputState, Input } from "gpui-base";
import {
  checking,
  closeOverlay,
  exec,
  nextCommand,
  notify,
  openOverlay,
  props,
  run,
  theme,
  window,
} from "herdr";

const DEFAULT_STREAMERS = [
  { id: "usage-streamer-1", name: "AGY 1", url: "http://127.0.0.1:18701/usage" },
  { id: "usage-streamer-2", name: "AGY 2", url: "http://127.0.0.1:18702/usage" },
  { id: "usage-streamer-3", name: "AGY 3", url: "http://127.0.0.1:18703/usage" },
];

function streamerBaseUrl(streamer) {
  return String(streamer?.url ?? "").replace(/\/usage(\?.*)?$/, "");
}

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

function primaryLimits(snap) {
  const g = snap?.limits?.gemini;
  if (g && (g.five_hour || g.weekly)) return g;
  const tp = snap?.limits?.third_party;
  if (tp && (tp.five_hour || tp.weekly)) return tp;
  return null;
}

function miniBar(fraction, width, height, color, trackColor) {
  const fill = Math.round(width * clamp01(fraction));
  const bar = div().w(width).h(height).rounded(height / 2).bg(trackColor).flex_none();
  if (fill <= 0) return bar;
  return bar.child(div().w(fill).h(height).rounded(height / 2).bg(color));
}

async function fetchStreamer(streamer, forceRefresh) {
  const url = forceRefresh
    ? `${streamer.url}${streamer.url.includes("?") ? "&" : "?"}refresh=1`
    : streamer.url;
  try {
    const res = await fetch(url);
    if (!res.ok) {
      return {
        account_id: streamer.id,
        account_name: streamer.name,
        status: "error",
        error: `HTTP ${res.status}`,
      };
    }
    const data = await res.json();
    return {
      ...data,
      account_id: data.account_id || streamer.id,
      account_name: data.account_name || streamer.name,
    };
  } catch (_err) {
    return {
      account_id: streamer.id,
      account_name: streamer.name,
      status: "offline",
      error: "container unreachable",
    };
  }
}

export default class UsageBar extends View {
  init(_props, cx) {
    const p = props() ?? {};
    this.view = p.view ?? "bar";
    this.overlayId = p.overlay ?? null;

    if (this.view === "auth") {
      this.account = p.account ?? DEFAULT_STREAMERS[0];
      this.authPhase = "starting"; // "starting" | "awaiting_code" | "submitting" | "done" | "error"
      this.authUrl = "";
      this.authError = "";
      this.copied = false;
      this.code = "";
      this.inputFocused = false;
      this.handle = cx.focus_handle();
      this.input = InputState.new({ placeholder: "Paste authorization code..." });
      this.input.on("change", (_e, cx) => {
        this.code = this.input.value();
        cx.notify();
      });
      this.input.on("submit", (_e, cx) => this.submitAuthCode(cx));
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

    if (this.view === "popup") {
      this.account = p.account ?? DEFAULT_STREAMERS[0];
      this.snapshot = p.snapshot ?? {
        account_id: this.account.id,
        account_name: this.account.name,
        status: "loading",
      };
      this.pollMs = Number(p.pollMs) >= 3000 ? Number(p.pollMs) : 10000;
      this.refreshing = false;
      if (!checking()) {
        if (!p.snapshot) this.refreshPopup(cx, false);
        cx.timer.every(this.pollMs, (cx) => {
          if (window()?.visible === false) return;
          this.refreshPopup(cx, false);
        });
      }
      return;
    }

    this.streamers = Array.isArray(p.streamers) && p.streamers.length > 0
      ? p.streamers
      : DEFAULT_STREAMERS;
    this.pollMs = Number(p.pollMs) >= 3000 ? Number(p.pollMs) : 10000;
    this.snapshots = {};
    this.refreshing = false;
    this.refreshStartedAt = 0;

    for (const s of this.streamers) {
      this.snapshots[s.id] = {
        account_id: s.id,
        account_name: s.name,
        status: "loading",
      };
    }

    if (checking()) return;

    this.refreshAll(cx, false);
    cx.timer.every(this.pollMs, (cx) => {
      if (window()?.visible === false) return;
      this.refreshAll(cx, false);
    });

    cx.spawn(async (cx) => {
      for (;;) {
        const cmd = await nextCommand();
        if (cmd === "sync") {
          await this.doRefreshAll(cx, false);
        } else if (cmd === "refresh") {
          await this.doRefreshAll(cx, true);
        }
      }
    });
  }

  async close() {
    if (this.input) {
      try {
        this.input.release();
      } catch (_e) {}
    }
    if (
      this.view === "auth" &&
      (this.authPhase === "starting" || this.authPhase === "awaiting_code")
    ) {
      const base = streamerBaseUrl(this.account);
      if (base) {
        try {
          await fetch(`${base}/auth/cancel`, { method: "POST" });
        } catch (_e) {}
      }
    }
  }

  openAuthDialog(streamer) {
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      modal: true,
      width: 450,
      height: 300,
      props: {
        view: "auth",
        account: streamer,
      },
    });
  }

  startAuth(cx) {
    const base = streamerBaseUrl(this.account);
    this.authPhase = "starting";
    this.authError = "";
    this.authUrl = "";
    this.copied = false;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await fetch(`${base}/auth/start`, { method: "POST" });
        const data = await res.json();
        if (!res.ok || !data?.url) {
          this.authPhase = "error";
          this.authError = data?.error || `HTTP ${res.status}`;
          cx.notify();
          return;
        }
        this.authUrl = data.url;
        this.authPhase = "awaiting_code";
        cx.notify();

        // Automatically open the OAuth URL in the user's default browser
        exec("xdg-open", [data.url]).catch(() => {});

        // Focus code input so user only needs to Ctrl+V + Enter
        this.input?.focus();
        cx.timer.after(400, () => this.input?.focus());
      } catch (_err) {
        this.authPhase = "error";
        this.authError = "Could not reach container. Is podman-compose running?";
        cx.notify();
      }
    });
  }

  submitAuthCode(cx) {
    if (this.authPhase !== "awaiting_code") return;
    const code = (this.input?.value() ?? this.code ?? "").trim();
    if (!code) {
      this.authError = "Paste the authorization code from the browser first.";
      this.input?.focus();
      cx.notify();
      return;
    }

    const base = streamerBaseUrl(this.account);
    this.authPhase = "submitting";
    this.authError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const res = await fetch(`${base}/auth/code`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ code }),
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
          title: `${this.account?.name || this.account?.id} signed in`,
          body: "Session saved in micro-volume. Usage limits updated.",
          level: "success",
        });
        if (this.overlayId) closeOverlay(this.overlayId);
      } catch (_err) {
        this.authPhase = "error";
        this.authError = "Failed to send code to container.";
        cx.notify();
      }
    });
  }

  cancelAuth() {
    const base = streamerBaseUrl(this.account);
    if (base) {
      fetch(`${base}/auth/cancel`, { method: "POST" }).catch(() => {});
    }
    this.authPhase = "done";
    if (this.overlayId) closeOverlay(this.overlayId);
  }

  copyAuthUrl(cx) {
    if (!this.authUrl) return;
    cx.spawn(async (cx) => {
      try {
        await exec("wl-copy", [this.authUrl]);
        this.copied = true;
        cx.notify();
        cx.timer.after(2000, (cx) => {
          this.copied = false;
          cx.notify();
        });
      } catch (_e) {}
    });
  }

  async doRefreshAll(cx, forceRefresh) {
    const now = Date.now();
    if (this.refreshing && now - this.refreshStartedAt < 30000) return;
    this.refreshing = true;
    this.refreshStartedAt = now;
    cx.notify();
    try {
      const results = await Promise.all(
        this.streamers.map((s) => fetchStreamer(s, forceRefresh))
      );
      for (let i = 0; i < this.streamers.length; i++) {
        this.snapshots[this.streamers[i].id] = results[i];
      }
    } finally {
      this.refreshing = false;
      cx.notify();
    }
  }

  refreshAll(cx, forceRefresh) {
    cx.spawn((cx) => this.doRefreshAll(cx, forceRefresh));
  }

  refreshPopup(cx, forceRefresh) {
    if (this.refreshing) return;
    this.refreshing = true;
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        this.snapshot = await fetchStreamer(this.account, forceRefresh);
        if (forceRefresh) {
          run("usage-bar.sync");
        }
      } finally {
        this.refreshing = false;
        cx.notify();
      }
    });
  }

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

  renderPill(t, streamer) {
    const snap = this.snapshots[streamer.id] ?? {
      account_id: streamer.id,
      account_name: streamer.name,
      status: "loading",
    };
    const name = snap.account_name || streamer.name;
    const limits = primaryLimits(snap);
    const status = snap.status || "loading";

    let dotColor = t.dim;
    let tooltipText = `${name} (${streamer.id})`;

    if (status === "ok" && limits) {
      const p5 = limits.five_hour?.remaining_percent ?? 100;
      const pw = limits.weekly?.remaining_percent ?? 100;
      dotColor = pctColor(Math.min(p5, pw), t);
      const isGemini = Boolean(snap?.limits?.gemini);
      const grpLabel = isGemini ? "Gemini" : "3P";
      const r5 = limits.five_hour ? `5h ${p5}% (${formatReset(limits.five_hour.reset_time)})` : "";
      const rw = limits.weekly ? `W ${pw}% (${formatReset(limits.weekly.reset_time)})` : "";
      const tp = isGemini ? snap?.limits?.third_party : null;
      const tpStr = tp
        ? ` | Claude/GPT: 5h ${tp.five_hour?.remaining_percent ?? "-"}% · W ${tp.weekly?.remaining_percent ?? "-"}%`
        : "";
      tooltipText = `${name} · ${grpLabel}: ${[r5, rw].filter(Boolean).join(" · ")}${tpStr}`;
    } else if (status === "unauthenticated") {
      dotColor = t.working;
      tooltipText = `${name}: click to sign in via browser`;
    } else if (status === "offline" || status === "error") {
      dotColor = t.blocked;
      tooltipText = `${name}: ${snap.error || status}`;
    }

    const pill = h_flex()
      .id(`usage-pill-${streamer.id}`)
      .h(20)
      .px(8)
      .gap(6)
      .items_center()
      .rounded(5)
      .bg(t.surface)
      .border_1()
      .border_color(t.border)
      .hover((s) => s.bg(t.hover))
      .cursor_pointer()
      .tooltip(tooltipText)
      .on_click(() => {
        if (status === "unauthenticated") {
          this.openAuthDialog(streamer);
          return;
        }
        openOverlay({
          mod: "usage-bar",
          kind: "popup",
          width: 360,
          height: 310,
          props: {
            view: "popup",
            account: streamer,
            snapshot: snap,
          },
        });
      })
      .child(div().size(6).rounded_full().bg(dotColor).flex_none())
      .child(div().text_color(t.foreground).font_medium().text_size(11).flex_none().child(name));

    if (status === "ok" && limits) {
      const five = this.renderBucketMetric(t, "5h", limits.five_hour);
      const week = this.renderBucketMetric(t, "W", limits.weekly);
      return pill
        .when(Boolean(five), (el) => el.child(five))
        .when(Boolean(five) && Boolean(week), (el) =>
          el.child(div().text_color(t.dim).text_size(10).child("·"))
        )
        .when(Boolean(week), (el) => el.child(week));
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

  renderBar(_cx) {
    const t = theme();
    const latestUpdated = this.streamers
      .map((s) => this.snapshots[s.id]?.updated_at)
      .filter(Boolean)
      .sort()
      .pop();

    return h_flex()
      .size_full()
      .px(12)
      .gap(8)
      .items_center()
      .bg(t.chrome)
      .border_t(1)
      .border_color(t.border)
      .text_size(11.5)
      .text_color(t.muted)
      .child(
        div()
          .text_size(10)
          .font_semibold()
          .text_color(t.dim)
          .flex_none()
          .child("LIMITS")
      )
      .children(this.streamers.map((s) => this.renderPill(t, s)))
      .child(div().flex_1())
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
          .rounded(5)
          .text_size(11)
          .text_color(this.refreshing ? t.accent : t.dim)
          .hover((s) => s.bg(t.hover).text_color(t.foreground))
          .cursor_pointer()
          .tooltip("Refresh all usage streamers now")
          .on_click((_e, cx) => this.refreshAll(cx, true))
          .child(this.refreshing ? "…" : "↻")
      );
  }

  renderAuthDialog(cx) {
    const t = theme();
    const name = this.account?.name || this.account?.id || "Account";
    const id = this.account?.id || "";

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
                  .child(id)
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
      .when(this.authPhase === "awaiting_code", (el) =>
        el.child(
          v_flex()
            .flex_1()
            .gap(10)
            .child(
              div()
                .text_size(12)
                .text_color(t.muted)
                .child("Browser opened. Sign in with your Google account, copy the code, and paste it here:")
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
            .child(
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
                    .child("Open link again")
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
            .child(div().text_size(12.5).text_color(t.foreground).child("Verifying authorization code…"))
            .child(
              div()
                .text_size(11.5)
                .text_color(t.dim)
                .child("Saving session into the container's micro-volume and fetching initial limits.")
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
          .justify_end()
          .child(btn("usage-auth-cancel", "Cancel", false, () => this.cancelAuth()))
          .when(this.authPhase === "awaiting_code", (el) =>
            el.child(btn("usage-auth-submit", "Confirm code", true, (_e, cx) => this.submitAuthCode(cx)))
          )
          .when(this.authPhase === "error", (el) =>
            el.child(btn("usage-auth-retry", "Try again", true, (_e, cx) => this.startAuth(cx)))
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
      .child(miniBar(bucket.remaining_fraction, 316, 6, color, t.border));
  }

  renderPopup(cx) {
    const t = theme();
    const snap = this.snapshot ?? {};
    const status = snap.status || "loading";
    const name = snap.account_name || this.account?.name || "Streamer";
    const id = snap.account_id || this.account?.id || "";
    const provider = snap.provider || "antigravity";

    const groups = [];
    if (snap.limits?.gemini) {
      groups.push({ title: "Gemini Models", data: snap.limits.gemini });
    }
    if (snap.limits?.third_party) {
      groups.push({ title: "Claude & GPT Models", data: snap.limits.third_party });
    }

    return v_flex()
      .size_full()
      .bg(t.popover)
      .p(14)
      .gap(10)
      .text_color(t.foreground)
      .child(
        h_flex()
          .items_center()
          .justify_between()
          .child(
            h_flex()
              .gap(8)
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
      .when(status === "ok" && groups.length > 0, (el) =>
        el.child(
          v_flex()
            .flex_1()
            .gap(12)
            .children(
              groups.map((g) =>
                v_flex()
                  .gap(6)
                  .child(
                    div()
                      .text_size(11)
                      .font_semibold()
                      .text_color(t.dim)
                      .child(g.title)
                  )
                  .when(Boolean(g.data.five_hour), (b) =>
                    b.child(this.renderPopupBucket(t, "5-hour window", g.data.five_hour))
                  )
                  .when(Boolean(g.data.weekly), (b) =>
                    b.child(this.renderPopupBucket(t, "Weekly limit", g.data.weekly))
                  )
              )
            )
        )
      )
      .when(status === "unauthenticated", (el) =>
        el.child(
          v_flex()
            .flex_1()
            .justify_center()
            .gap(10)
            .child(
              div()
                .text_size(12)
                .text_color(t.working)
                .child("Account is not signed in yet.")
            )
            .child(
              h_flex()
                .id("usage-popup-signin")
                .h(32)
                .px(14)
                .items_center()
                .justify_center()
                .rounded(7)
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
                .child("Sign in via browser")
            )
        )
      )
      .when(status === "offline" || status === "error", (el) =>
        el.child(
          v_flex()
            .flex_1()
            .gap(8)
            .child(
              div()
                .text_size(12)
                .text_color(t.blocked)
                .child(status === "offline" ? "Container is unreachable." : `Error: ${snap.error || "unknown"}`)
            )
            .child(
              div()
                .p(8)
                .rounded(6)
                .bg(t.surface)
                .border_1()
                .border_color(t.border)
                .text_size(11)
                .text_color(t.muted)
                .child(`Endpoint: ${this.account?.url ?? ""}`)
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
              .text_size(10.5)
              .text_color(t.dim)
              .child(
                snap.updated_at
                  ? `${id} · updated ${formatClock(snap.updated_at)}`
                  : id
              )
          )
          .child(
            div()
              .id("usage-popup-refresh")
              .px(8)
              .py(3)
              .rounded(5)
              .bg(t.surface)
              .border_1()
              .border_color(t.border)
              .text_size(11)
              .text_color(t.foreground)
              .hover((s) => s.bg(t.hover))
              .cursor_pointer()
              .on_click((_e, cx) => this.refreshPopup(cx, true))
              .child(this.refreshing ? "Refreshing…" : "Refresh now")
          )
      );
  }

  render(cx) {
    if (this.view === "auth") return this.renderAuthDialog(cx);
    if (this.view === "popup") return this.renderPopup(cx);
    return this.renderBar(cx);
  }
}
