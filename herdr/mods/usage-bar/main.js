import { View, div } from "gpui-kit";
import { h_flex, v_flex, InputState, Input, TextareaState, Textarea, Popover } from "gpui-base";
import {
  checking,
  closeOverlay,
  exec,
  home,
  nextCommand,
  notify,
  openOverlay,
  pickFiles,
  props,
  run,
  settings,
  theme,
  window,
  writeTextFile,
} from "herdr";

function poolBin() {
  return `${home()}/.local/bin/herdr-pool`;
}

async function runPool(args) {
  const res = await exec(poolBin(), args, { timeout: 60000 });
  if (res.code !== 0) {
    throw new Error((res.stderr || res.stdout || `herdr-pool exited ${res.code}`).trim());
  }
  const raw = (res.stdout || "").trim();
  if (!raw) return {};
  return JSON.parse(raw);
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
  const p = snap?.limits?.primary;
  if (p && (p.five_hour || p.weekly)) return p;
  const g = snap?.limits?.gemini;
  if (g && (g.five_hour || g.weekly)) return g;
  const c = snap?.limits?.codex;
  if (c && (c.five_hour || c.weekly)) return c;
  const tp = snap?.limits?.third_party;
  if (tp && (tp.five_hour || tp.weekly)) return tp;
  return null;
}

function bucketShortLabel(bucket, fallback = "") {
  const w = String(bucket?.window || "").trim().toLowerCase();
  if (!w) return fallback;
  if (w === "weekly" || w === "7d" || w === "1w") return "W";
  return w;
}

function bucketLongLabel(bucket, fallback = "") {
  const w = String(bucket?.window || "").trim().toLowerCase();
  if (w === "5h") return "5-hour window";
  if (w === "weekly" || w === "7d" || w === "1w") return "Weekly window";
  const name = String(bucket?.name || "").trim();
  if (name) return name;
  return w || fallback;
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

function harnessBadgeLabel(harness) {
  if (harness === "agy") return "AGY";
  if (harness === "codex") return "CODEX";
  return String(harness || "").toUpperCase();
}

async function fetchAccountSnapshot(account, forceRefresh) {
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
    const res = await fetch(url);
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

async function fetchAllSnapshots(containers, accounts, forceRefresh) {
  const out = {};
  const byContainer = new Map();
  for (const c of containers ?? []) {
    byContainer.set(c.name, c);
  }

  // Fetch 1 HTTP request per active container to get all its slots at once.
  const containerPromises = (containers ?? []).map(async (c) => {
    const url = forceRefresh ? `${c.base_url}/usage?refresh=1` : `${c.base_url}/usage`;
    try {
      const res = await fetch(url);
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
  init(_props, cx) {
    const p = props() ?? {};
    this.view = p.view ?? "bar";
    this.overlayId = p.overlay ?? null;

    if (this.view === "auth") {
      this.account = p.account ?? null;
      this.authPhase = "starting"; // "starting" | "awaiting_input" | "submitting" | "done" | "error"
      this.inputKind = this.account?.harness === "codex" ? "callback_url" : "code";
      this.authUrl = "";
      this.authHint = "";
      this.authError = "";
      this.copied = false;
      this.inputValue = "";
      this.inputFocused = false;
      this.handle = cx.focus_handle();
      const placeholder =
        this.inputKind === "callback_url"
          ? "Paste http://localhost:1455/auth/callback?code=..."
          : "Paste authorization code...";
      this.input = InputState.new({ placeholder });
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
      this.importHarness = this.targetAccount?.harness || p.harness || "agy";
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

    if (this.view === "settings") {
      this.handle = cx.focus_handle();
      this.accounts = Array.isArray(p.accounts) ? p.accounts : [];
      this.containers = Array.isArray(p.containers) ? p.containers : [];
      this.proxies = Array.isArray(p.proxies) ? p.proxies : [];
      this.snapshots = p.snapshots ?? {};
      this.busy = false;
      this.busyLabel = "";
      this.settingsError = "";
      this.confirmDeleteId = null;
      this.copiedErrorId = null;

      this.checkingProxyIds = new Set();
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

      if (!checking()) {
        this.reloadSettings(cx, false);
        cx.timer.every(5000, (cx) => {
          if (window()?.visible === false || this.busy || this.proxyPickerAccountId) return;
          this.reloadSettings(cx, false);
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
    this.accounts = [];
    this.containers = [];
    this.proxies = [];
    this.snapshots = {};
    this.poolError = "";
    this.loadedPool = false;
    this.refreshing = false;
    this.refreshStartedAt = 0;

    if (checking()) return;

    // On startup: reconcile containers so previously added accounts auto-start after reboot
    this.bootAndRefresh(cx);

    cx.timer.every(this.pollMs, (cx) => {
      if (window()?.visible === false) return;
      this.refreshAll(cx, false, false);
    });

    cx.spawn(async (cx) => {
      for (;;) {
        const cmd = await nextCommand();
        if (cmd === "sync") {
          await this.doRefreshAll(cx, false, true);
        } else if (cmd === "refresh") {
          await this.doRefreshAll(cx, true, true, true);
        } else if (cmd === "settings") {
          this.openSettingsDialog();
        } else if (cmd === "import") {
          this.openImportDialog({ harness: "agy" });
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
    if (this.pathInput) {
      try {
        this.pathInput.release();
      } catch (_e) {}
    }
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
    if (
      this.view === "auth" &&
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

  openSettingsDialog() {
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      modal: true,
      width: 720,
      height: 600,
      props: {
        view: "settings",
        accounts: this.accounts,
        containers: this.containers,
        proxies: this.proxies,
        snapshots: this.snapshots,
      },
    });
  }

  openAuthDialog(account) {
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      modal: true,
      width: 500,
      height: 335,
      props: {
        view: "auth",
        account,
      },
    });
  }

  openImportDialog(opts = {}) {
    openOverlay({
      mod: "usage-bar",
      kind: "dialog",
      modal: true,
      width: 560,
      height: 470,
      props: {
        view: "import",
        harness: opts.harness || opts.targetAccount?.harness || "agy",
        targetAccount: opts.targetAccount || null,
      },
    });
  }

  bootAndRefresh(cx) {
    cx.spawn((cx) => this.doRefreshAll(cx, false, true, true));
  }

  async doRefreshAll(cx, forceRefresh, reloadTopology, doReconcile = false) {
    const now = Date.now();
    if (this.refreshing && now - this.refreshStartedAt < 30000) return;
    this.refreshing = true;
    this.refreshStartedAt = now;
    cx.notify();
    try {
      if (reloadTopology || !this.loadedPool) {
        try {
          const st = await runPool([doReconcile ? "reconcile" : "status"]);
          this.accounts = Array.isArray(st.accounts) ? st.accounts : [];
          this.containers = Array.isArray(st.containers) ? st.containers : [];
          this.proxies = Array.isArray(st.proxies) ? st.proxies : [];
          this.poolError = "";
          this.loadedPool = true;
        } catch (err) {
          this.poolError = String(err?.message || err);
        }
      }
      if (this.accounts.length > 0) {
        this.snapshots = await fetchAllSnapshots(this.containers, this.accounts, forceRefresh);
      } else {
        this.snapshots = {};
      }
    } finally {
      this.refreshing = false;
      cx.notify();
    }
  }

  refreshAll(cx, forceRefresh, reloadTopology = false, doReconcile = false) {
    cx.spawn((cx) => this.doRefreshAll(cx, forceRefresh, reloadTopology, doReconcile));
  }

  // --- Settings actions ---

  reloadSettings(cx, doReconcile = false) {
    cx.spawn(async (cx) => {
      try {
        const st = await runPool([doReconcile ? "reconcile" : "status"]);
        this.accounts = Array.isArray(st.accounts) ? st.accounts : [];
        this.containers = Array.isArray(st.containers) ? st.containers : [];
        if (Array.isArray(st.proxies)) {
          this.proxies = st.proxies;
        }
        this.settingsError = "";
        this.snapshots = await fetchAllSnapshots(this.containers, this.accounts, false);
        cx.notify();
      } catch (err) {
        this.settingsError = String(err?.message || err);
        cx.notify();
      }
    });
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
        const res = await runPool(["proxy", "add", raw, "--no-check"]);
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
        const res = await runPool(["proxy", "check", proxyId]);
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
        const res = await runPool(["proxy", "check", "--all"]);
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

  removeProxy(cx, proxy) {
    if (this.busy || !proxy) return;
    this.busy = true;
    this.busyLabel = `Removing ${proxy.host}:${proxy.port}…`;
    this.proxyError = "";
    this.proxyPickerAccountId = null;
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        const st = await runPool(["proxy", "remove", proxy.id]);
        this.proxies = Array.isArray(st.proxies) ? st.proxies : [];
        this.accounts = Array.isArray(st.accounts) ? st.accounts : [];
        this.containers = Array.isArray(st.containers) ? st.containers : [];
        this.checkingProxyIds.delete(proxy.id);
        this.snapshots = await fetchAllSnapshots(this.containers, this.accounts, false);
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
          await exec("wl-copy", [text]);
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
        const st = await runPool(["set", account.id, `--proxy=${nextId || "none"}`]);
        this.accounts = Array.isArray(st.accounts) ? st.accounts : [];
        this.containers = Array.isArray(st.containers) ? st.containers : [];
        if (Array.isArray(st.proxies)) this.proxies = st.proxies;
        this.snapshots = await fetchAllSnapshots(this.containers, this.accounts, false);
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
        const res = await runPool(["add", harness]);
        this.accounts = Array.isArray(res.accounts) ? res.accounts : [];
        this.containers = Array.isArray(res.containers) ? res.containers : [];
        if (Array.isArray(res.proxies)) this.proxies = res.proxies;
        this.snapshots = await fetchAllSnapshots(this.containers, this.accounts, false);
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
    this.busy = true;
    this.busyLabel = `Updating ${account.label}…`;
    this.settingsError = "";
    this.confirmDeleteId = null;
    cx.notify();

    const flagArg = flagName === "show_usage"
      ? `--show-usage=${nextValue ? "true" : "false"}`
      : `--allow-herdr=${nextValue ? "true" : "false"}`;

    cx.spawn(async (cx) => {
      try {
        const st = await runPool(["set", account.id, flagArg]);
        this.accounts = Array.isArray(st.accounts) ? st.accounts : [];
        this.containers = Array.isArray(st.containers) ? st.containers : [];
        if (Array.isArray(st.proxies)) this.proxies = st.proxies;
        this.snapshots = await fetchAllSnapshots(this.containers, this.accounts, false);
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
        const st = await runPool(["remove", account.id]);
        this.accounts = Array.isArray(st.accounts) ? st.accounts : [];
        this.containers = Array.isArray(st.containers) ? st.containers : [];
        if (Array.isArray(st.proxies)) this.proxies = st.proxies;
        this.snapshots = await fetchAllSnapshots(this.containers, this.accounts, false);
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
        if (!res.ok || !data?.url) {
          this.authPhase = "error";
          this.authError = data?.error || `HTTP ${res.status}`;
          cx.notify();
          return;
        }
        this.authUrl = data.url;
        this.inputKind = data.input_kind || (this.account.harness === "codex" ? "callback_url" : "code");
        this.authHint = data.hint || "";
        this.authPhase = "awaiting_input";
        cx.notify();

        exec("xdg-open", [data.url]).catch(() => {});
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
    if (this.authPhase !== "awaiting_input") return;
    const value = (this.input?.value() ?? this.inputValue ?? "").trim();
    if (!value) {
      this.authError =
        this.inputKind === "callback_url"
          ? "Paste the localhost callback URL from your browser address bar first."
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
          body: "OAuth session saved in account vault. Usage limits updated.",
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
    if (base) {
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
        this.importJson = text;
        this.jsonInput?.set_value(text);
        cx.notify();
      } catch (err) {
        this.importError = String(err?.message || err);
        cx.notify();
      }
    });
  }

  submitImport(cx) {
    if (this.importBusy) return;
    const rawJson = (this.jsonInput?.value() ?? this.importJson ?? "").trim();
    const filePath = (this.pathInput?.value() ?? this.importFilePath ?? "").trim();
    if (!rawJson && !filePath) {
      this.importError = "Select an OAuth file or paste its JSON content first.";
      cx.notify();
      return;
    }

    this.importBusy = true;
    this.importError = "";
    cx.notify();

    cx.spawn(async (cx) => {
      try {
        let sourcePath = filePath;
        let deleteSource = false;
        if (rawJson) {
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
          sourcePath = `${home()}/.config/herdr-pool/.import-${Date.now()}-${Math.floor(Math.random() * 1e6)}.json`;
          await writeTextFile(sourcePath, rawJson, null);
          deleteSource = true;
        }

        const args = this.targetAccount
          ? ["set-auth", this.targetAccount.id, "--file", sourcePath]
          : ["import", this.importHarness, "--file", sourcePath];
        if (deleteSource) {
          args.push("--delete-source");
        }

        const res = await runPool(args);
        run("usage-bar.sync");

        const acc = this.targetAccount ? res.account || this.targetAccount : res.added;
        const label = acc?.label || acc?.id || harnessBadgeLabel(this.importHarness);
        const emailSuffix = res.email ? ` (${res.email})` : "";
        notify({
          title: `${label} ready`,
          body: `OAuth credentials imported${emailSuffix}. Limits will update automatically.`,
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
    if (this.refreshing || !this.account) return;
    this.refreshing = true;
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        this.snapshot = await fetchAccountSnapshot(this.account, forceRefresh);
        if (forceRefresh) {
          run("usage-bar.sync");
        }
      } finally {
        this.refreshing = false;
        cx.notify();
      }
    });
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
      dotColor = pctColor(Math.min(p5, pw), t);
      const grpLabel =
        account.harness === "codex"
          ? snap.plan_type
            ? `Codex (${snap.plan_type})`
            : "Codex"
          : snap?.limits?.gemini
            ? "Gemini"
            : "3P";
      const r5 = limits.five_hour
        ? `${bucketShortLabel(limits.five_hour, "5h")} ${p5}% (${formatReset(limits.five_hour.reset_time)})`
        : "";
      const rw = limits.weekly
        ? `${bucketShortLabel(limits.weekly, "W")} ${pw}% (${formatReset(limits.weekly.reset_time)})`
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
      tooltipText = `${name}${emailTag} · ${grpLabel}: ${[r5, rw].filter(Boolean).join(" · ")}${tpStr} [${account.container}${proxyTag}${herdrTag}]`;
    } else if (status === "unauthenticated") {
      dotColor = t.working;
      tooltipText = `${name}: click to sign in via browser (${account.container || ""})`;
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
        const codexExtraGroups =
          account.harness === "codex" &&
          Array.isArray(snap?.groups) &&
          snap.groups.filter((g) => Array.isArray(g?.buckets) && g.buckets.length > 0).length > 1;
        const singleBucketOnly =
          !isAgyMulti &&
          !codexExtraGroups &&
          Boolean(limits?.five_hour) !== Boolean(limits?.weekly);
        const zoom = Number(settings()?.zoom) || 1;
        const popupWidth = 376;
        let popupHeight = 210;
        if (status === "ok") {
          if (isAgyMulti || codexExtraGroups) {
            popupHeight = 364;
          } else if (singleBucketOnly) {
            popupHeight = 216;
          } else {
            popupHeight = 254;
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
            account,
            snapshot: snap,
            pollMs: this.pollMs,
          },
        });
      })
      .child(div().size(6).rounded_full().bg(dotColor).flex_none())
      .child(div().text_color(t.foreground).font_medium().text_size(11).flex_none().child(name));

    if (status === "ok" && limits) {
      const five = this.renderBucketMetric(t, bucketShortLabel(limits.five_hour, "5h"), limits.five_hour);
      const week = this.renderBucketMetric(t, bucketShortLabel(limits.weekly, "W"), limits.weekly);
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
    const visibleAccounts = this.accounts.filter((a) => a.show_usage);
    const latestUpdated = visibleAccounts
      .map((a) => this.snapshots[a.id]?.updated_at)
      .filter(Boolean)
      .sort()
      .pop();

    const containerSummary = this.containers
      .map((c) => `${c.name}: ${(c.slots || []).join(", ")}`)
      .join(" | ");

    return h_flex()
      .size_full()
      .px(8)
      .gap(8)
      .items_center()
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
          .tooltip("Manage accounts (AGY, Codex) & containers")
          .on_click(() => this.openSettingsDialog())
          .child("⚙")
      )
      .child(
        div()
          .text_size(10)
          .font_semibold()
          .text_color(t.dim)
          .flex_none()
          .child("LIMITS")
      )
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
            .text_size(10.5)
            .text_color(t.blocked)
            .tooltip(this.poolError)
            .child("pool error (click ⚙)")
        )
      )
      .child(div().flex_1())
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
          .rounded(5)
          .text_size(11)
          .text_color(this.refreshing ? t.accent : t.dim)
          .hover((s) => s.bg(t.hover).text_color(t.foreground))
          .cursor_pointer()
          .tooltip("Reconcile & refresh all usage streamers now")
          .on_click((_e, cx) => this.refreshAll(cx, true, true, true))
          .child(this.refreshing ? "…" : "↻")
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

    const renderProxyRow = (pr) => {
      const isChecking = this.checkingProxyIds.has(pr.id);
      const ind = proxyIndicator(pr, isChecking);
      const usedBy = usageByProxy.get(pr.id) || [];
      const hostPort = `${pr.host}:${pr.port}`;

      return h_flex()
        .id(`proxy-pool-row-${pr.id}`)
        .px(8)
        .py(5)
        .gap(8)
        .items_center()
        .rounded(6)
        .bg(t.background)
        .border_1()
        .border_color(t.border)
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
                      .child(pr.country)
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
        .when(usedBy.length > 0, (el) =>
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
              .tooltip(`Assigned to: ${usedBy.join(", ")}`)
              .child(`${usedBy.length} acc`)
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
              v_flex()
                .id("settings-proxy-list")
                .gap(4)
                .max_h(146)
                .overflow_y_scroll()
                .children(proxies.map(renderProxyRow))
            )
          )
      );
  }

  renderAccountProxyPicker(t, acc) {
    const proxies = Array.isArray(this.proxies) ? this.proxies : [];
    const assigned = acc.proxy_id ? proxies.find((p) => p.id === acc.proxy_id) : null;
    const isOpen = this.proxyPickerAccountId === acc.id;
    const assignedChecking = assigned ? this.checkingProxyIds.has(assigned.id) : false;
    const assignedInd = assigned ? proxyIndicator(assigned, assignedChecking) : null;

    let triggerLabel = "Direct";
    let triggerTooltip = "Direct connection (click to select a SOCKS5 proxy)";
    if (assigned) {
      if (assigned.exit_ip) {
        triggerLabel = assigned.country ? `${assigned.country} ${assigned.exit_ip}` : assigned.exit_ip;
      } else {
        triggerLabel = `${assigned.host}:${assigned.port}`;
      }
      triggerTooltip = `Proxy: ${assigned.host}:${assigned.port} · ${assignedInd.tooltip}`;
    }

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
          .max_w(122)
          .overflow_hidden()
          .child(triggerLabel)
      )
      .child(div().text_size(9.5).text_color(t.dim).child("▾"));

    const anyChecking = this.checkingProxyIds.size > 0;
    const isDirectSelected = !acc.proxy_id;

    const directOption = h_flex()
      .id(`proxy-opt-${acc.id}-direct`)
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
      .on_click((_e, cx) => this.assignAccountProxy(cx, acc, ""))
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
          .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child("Direct (no proxy)"))
          .child(div().text_size(10).text_color(t.dim).child("Use host network directly"))
      )
      .when(isDirectSelected, (el) =>
        el.child(div().text_size(12).font_semibold().text_color(t.accent).child("✓"))
      );

    const renderProxyOption = (pr) => {
      const isSelected = acc.proxy_id === pr.id;
      const isChecking = this.checkingProxyIds.has(pr.id);
      const ind = proxyIndicator(pr, isChecking);
      const hostPort = `${pr.host}:${pr.port}`;
      const others = this.accounts
        .filter((a) => a.proxy_id === pr.id && a.id !== acc.id)
        .map((a) => a.label);
      const primaryTitle = pr.exit_ip || hostPort;
      const subParts = [];
      if (pr.exit_ip) subParts.push(hostPort);
      if (pr.label) subParts.push(pr.label);
      if (!isChecking && pr.status === "error" && pr.last_error) subParts.push(pr.last_error);
      if (others.length > 0) subParts.push(`used by ${others.join(", ")}`);
      const subtitle = subParts.join(" · ") || "SOCKS5 proxy";

      return h_flex()
        .id(`proxy-opt-${acc.id}-${pr.id}`)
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
        .on_click((_e, cx) => this.assignAccountProxy(cx, acc, pr.id))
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
                      .child(pr.country)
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

    const popoverContent = v_flex()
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
              .child(`Proxy · ${acc.label}`)
          )
          .when(proxies.length > 0, (el) =>
            el.child(
              h_flex()
                .id(`proxy-picker-recheck-${acc.id}`)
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
      .child(directOption)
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
          v_flex()
            .id(`proxy-picker-list-${acc.id}`)
            .gap(4)
            .max_h(240)
            .overflow_y_scroll()
            .children(proxies.map(renderProxyOption))
        )
      );

    return Popover.new(`proxy-popover-${acc.id}`)
      .anchor("top_right")
      .open(isOpen)
      .overlay_closable(true)
      .on_open_change((open, cx) => {
        if (this.busy && open) return;
        this.proxyPickerAccountId = open ? acc.id : null;
        cx.notify();
      })
      .trigger(triggerBtn)
      .content(popoverContent);
  }

  renderSettingsDialog(cx) {
    const t = theme();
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
      const limits = primaryLimits(snap);
      const isConfirming = this.confirmDeleteId === acc.id;

      let dotColor = t.dim;
      let statusText = "loading…";
      let errorDetail = "";
      if (status === "ok" && limits) {
        const p5 = limits.five_hour?.remaining_percent;
        const pw = limits.weekly?.remaining_percent;
        dotColor = pctColor(Math.min(p5 ?? 100, pw ?? 100), t);
        const parts = [];
        if (snap?.email) parts.push(snap.email);
        if (p5 != null) parts.push(`${bucketShortLabel(limits.five_hour, "5h")} ${p5}%`);
        if (pw != null) parts.push(`${bucketShortLabel(limits.weekly, "W")} ${pw}%`);
        if (snap?.plan_type) parts.push(snap.plan_type);
        statusText = parts.join(" · ");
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
                    .child(harnessBadgeLabel(acc.harness))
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
                  .id(`settings-err-scroll-${acc.id}`)
                  .flex_1()
                  .min_w(0)
                  .max_h(64)
                  .overflow_y_scroll()
                  .text_size(10.5)
                  .text_color(PROXY_COLORS.red)
                  .tooltip(errorDetail)
                  .child(errorDetail)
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

    return v_flex()
      .id("usage-settings-dialog")
      .track_focus(this.handle)
      .on_key_down((e, cx) => {
        if (e.key === "escape") {
          if (this.proxyPickerAccountId) {
            this.proxyPickerAccountId = null;
            cx.notify();
          } else if (this.confirmDeleteId) {
            this.confirmDeleteId = null;
      this.copiedErrorId = null;
            cx.notify();
          } else if (this.overlayId) {
            closeOverlay(this.overlayId);
          }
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
          .child(
            h_flex()
              .gap(8)
              .items_center()
              .child(div().text_size(14.5).font_semibold().child("Usage & Accounts"))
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
      .child(this.renderProxyPoolsSection(t))
      .child(
        h_flex()
          .gap(8)
          .items_center()
          .child(actionBtn("add-agy-btn", "+ Add AGY", true, this.busy, (_e, cx) => this.addAccount(cx, "agy")))
          .child(actionBtn("add-codex-btn", "+ Add Codex", true, this.busy, (_e, cx) => this.addAccount(cx, "codex")))
          .child(
            actionBtn("import-oauth-btn", "↑ Import OAuth", false, this.busy, () =>
              this.openImportDialog({ harness: "agy" })
            )
          )
          .child(div().flex_1())
          .when(this.busy, (el) =>
            el.child(div().text_size(11).text_color(t.accent).child(this.busyLabel || "Working…"))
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
      .child(
        v_flex()
          .id("settings-accounts-list")
          .flex_1()
          .gap(6)
          .overflow_y_scroll()
          .when(this.accounts.length === 0, (el) =>
            el.child(
              v_flex()
                .flex_1()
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
          .when(this.accounts.length > 0, (el) => el.children(this.accounts.map(renderRow)))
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
              .child("Max 1 account per harness per container · Delete wipes OAuth")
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
    const harnessTag = harnessBadgeLabel(this.account?.harness);
    const isCallback = this.inputKind === "callback_url";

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

    const promptText = isCallback
      ? "Browser opened. Sign in with ChatGPT. After it redirects to localhost (page won't load), copy the full URL from the address bar and paste it here:"
      : "Browser opened. Sign in with your Google account, copy the authorization code, and paste it here:";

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
            .child(
              div()
                .text_size(12.5)
                .text_color(t.foreground)
                .child(isCallback ? "Completing Codex callback…" : "Verifying authorization code…")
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
                    isCallback ? "Complete sign-in" : "Confirm code",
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
      this.importHarness === "codex"
        ? "Codex file: ~/.codex/auth.json (or raw tokens JSON with access_token / refresh_token)"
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
            .gap(8)
            .items_center()
            .child(div().text_size(11.5).text_color(t.muted).child("Harness:"))
            .child(tabBtn("agy", "AGY (Antigravity)"))
            .child(tabBtn("codex", "Codex (ChatGPT)"))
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
              .child(div().text_size(11.5).font_medium().text_color(t.muted).child("2. Or paste OAuth JSON content"))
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
            Textarea.new(this.jsonInput)
              .flex_1()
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
      .child(miniBar(bucket.remaining_fraction, 326, 6, color, t.border));
  }

  renderPopup(cx) {
    const t = theme();
    const snap = this.snapshot ?? {};
    const status = snap.status || "loading";
    const name = this.account?.label || snap.account_name || "Account";
    const provider = snap.provider || this.account?.harness || "";
    const containerName = this.account?.container || "";

    const groups = [];
    if (this.account?.harness === "agy") {
      if (snap.limits?.gemini) {
        const b = [snap.limits.gemini.five_hour, snap.limits.gemini.weekly].filter(Boolean);
        if (b.length > 0) groups.push({ title: "Gemini Models", buckets: b });
      }
      if (snap.limits?.third_party) {
        const b = [snap.limits.third_party.five_hour, snap.limits.third_party.weekly].filter(Boolean);
        if (b.length > 0) groups.push({ title: "Claude & GPT Models", buckets: b });
      }
    } else if (Array.isArray(snap.groups) && snap.groups.some((g) => Array.isArray(g?.buckets) && g.buckets.length > 0)) {
      for (const g of snap.groups) {
        if (!Array.isArray(g?.buckets) || g.buckets.length === 0) continue;
        const baseTitle = g.name || "Codex";
        const title =
          baseTitle === "Codex" && snap.plan_type ? `Codex (${snap.plan_type})` : baseTitle;
        groups.push({ title, buckets: g.buckets });
      }
    } else if (snap.limits?.codex || snap.limits?.primary) {
      const d = snap.limits.codex || snap.limits.primary;
      const b = [d.five_hour, d.weekly].filter(Boolean);
      if (b.length > 0) {
        groups.push({
          title: snap.plan_type ? `Codex (${snap.plan_type})` : "Codex",
          buckets: b,
        });
      }
    }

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
                        .child(snap.plan_type)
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
      .when(status === "ok" && groups.length > 0, (el) =>
        el.children(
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
                .child("Sign in through your browser; OAuth tokens persist in this account's vault.")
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
                .child("Sign in in browser")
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
      .child(div().flex_1())
      .child(
        h_flex()
          .items_center()
          .justify_between()
          .pt(6)
          .border_t(1)
          .border_color(t.border)
          .child(
            div()
              .text_size(10.5)
              .text_color(t.dim)
              .child(
                [
                  containerName,
                  this.account?.proxy_id
                    ? `Proxy ${this.account.proxy_exit_ip || this.account.proxy_host || this.account.proxy_id}${this.account.proxy_ping_ms ? ` (${this.account.proxy_ping_ms}ms)` : ""}`
                    : "",
                  this.account?.allow_herdr ? "Herdr ON" : "Herdr OFF",
                  snap.updated_at ? formatClock(snap.updated_at) : "",
                ]
                  .filter(Boolean)
                  .join(" · ")
              )
          )
          .child(
            h_flex()
              .id("usage-popup-refresh")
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
      );
  }

  render(cx) {
    if (this.view === "auth") return this.renderAuthDialog(cx);
    if (this.view === "import") return this.renderImportDialog(cx);
    if (this.view === "settings") return this.renderSettingsDialog(cx);
    if (this.view === "popup") return this.renderPopup(cx);
    return this.renderBar(cx);
  }
}
