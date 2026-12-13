// The machine switcher follows the active Space. Null always means this computer.
export function selectedMachine(spaces) {
  return spaces.find((space) => space.active)?.machine ?? null;
}

export function machineStorageKey(key, machine) {
  return `${key}:${JSON.stringify(machine ?? null)}`;
}

export async function stageRemotePool(machine, { exec, appHome }) {
  if (!machine) throw new Error("Choose a remote machine first.");
  // The desktop installer links the mod to its repo checkout. Send only the
  // source allowlist from that checkout over the existing Core connection.
  const res = await exec("bash", [
    "-c",
    'mod=$(realpath -- "$1/mods/usage-bar") && exec bash "$mod/../../../scripts/stage-remote-pool.sh" "$2"',
    "stage-remote-pool", appHome(), machine,
  ], { timeout: 135000 });
  if (res.code !== 0) throw new Error((res.stderr || res.stdout || "Could not upload Pool source.").trim());
  const path = res.stdout.trim();
  if (!/^\/[^\r\n]*\/herdr-pool-install\/source\.[a-zA-Z0-9]+\/scripts\/install-pool-headless\.sh$/.test(path)) {
    throw new Error("Could not locate the staged installer on the remote machine.");
  }
  return path;
}

// The installer uses ~/.local/bin, which is not necessarily on a headless
// machine's PATH. Resolve HOME in the target shell, never on this computer.
const NOT_INSTALLED = "HERDR_POOL_PROGRAM_NOT_INSTALLED";
const RUN_INSTALLED = 'if [ -x "$HOME/.local/bin/$0" ]; then exec "$HOME/.local/bin/$0" "$@"; fi; ' +
  'if command -v "$0" >/dev/null 2>&1; then exec "$0" "$@"; fi; ' +
  `printf '%s\\n' '${NOT_INSTALLED}' >&2; exit 127`;

export function createPoolMachine(machine, { exec, fetch, home }) {
  const on = machine ?? null;
  const label = on ?? "This computer";
  const execute = (command, args, options) => on
    ? exec(command, args, { ...options, on })
    : exec(command, args, options);
  const programArgs = (name, args) => on
    ? ["sh", "-c", RUN_INSTALLED, name, ...args]
    : [`${home()}/.local/bin/${name}`, ...args];
  const program = (name, args, options) => {
    const [command, ...argv] = programArgs(name, args);
    return execute(command, argv, options);
  };

  return {
    machine: on,
    label,
    exec: execute,
    program,
    programArgs,
    async pool(args) {
      try {
        const res = await program("herdr-pool", args, { timeout: 60000 });
        if (res.code !== 0) {
          if (on && res.code === 127 && res.stderr?.trim() === NOT_INSTALLED) {
            const error = new Error(`Herdr Pool is not installed on ${label}.`);
            error.poolMissing = true;
            throw error;
          }
          throw new Error((res.stderr || res.stdout || `herdr-pool exited ${res.code}`).trim());
        }
        return JSON.parse((res.stdout || "").trim() || "{}");
      } catch (err) {
        if (!on || err?.poolMissing) throw err;
        throw new Error(`${label}: ${err?.message || err}`);
      }
    },
    async request(url, options = {}) {
      if (!on) return fetch(url, options);
      // Pool status publishes server-side loopback URLs. Never fetch them from
      // the desktop and never proxy arbitrary hosts or credential bodies.
      if (!/^http:\/\/127\.0\.0\.1:[0-9]{1,5}\//.test(url) || options.body != null) {
        throw new Error("Expected a loopback Pool request without a body.");
      }
      const res = await execute("curl", [
        "-q", "--noproxy", "*", "--silent", "--show-error", "--max-time", "10",
        "--request", options.method ?? "GET", "--write-out", "\n%{http_code}", "--url", url,
      ], { timeout: 15000 });
      if (res.code !== 0) throw new Error((res.stderr || `curl exited ${res.code}`).trim());
      const split = res.stdout.lastIndexOf("\n");
      const statusText = res.stdout.slice(split + 1).trim();
      if (split < 0 || !/^\d{3}$/.test(statusText)) throw new Error("Missing HTTP status.");
      const status = Number(statusText);
      return {
        status,
        ok: status >= 200 && status < 300,
        async json() { return JSON.parse(res.stdout.slice(0, split)); },
      };
    },
  };
}

// Build selectable, destination-side Pool CLI invocations from public status
// snapshots. This deliberately handles only settings represented by explicit,
// allowlisted CLI flags; runtime state and secret-bearing fields are ignored.
export function settingsSyncPlan(source, destination) {
  const plan = [];
  const add = (group, label, detail, args) => {
    plan.push({ group, label, detail, args });
  };
  const safeText = (value) => typeof value === "string" &&
    !/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/.test(value) &&
    !/\b[a-z][a-z0-9+.-]*:\/\/|\b(?:api[_ -]?key|password)\s*[:=]|\bbearer\s+[a-z0-9._~+\/-]{8,}|\b(?:sk|ghp|github_pat|xox[baprs])-[a-z0-9_-]{12,}/i.test(value) &&
    !/(?:^|[\s"'`])\/(?:[^\s,]+)/.test(value) && !/[a-z]:\\[^\s]+/i.test(value);
  const display = (value) => String(value);
  const diff = (left, right) => JSON.stringify(left ?? null) !== JSON.stringify(right ?? null);
  const boolean = (value) => typeof value === "boolean" ? String(value) : null;

  const sourceDefaults = source?.defaults ?? {};
  const destinationDefaults = destination?.defaults ?? {};
  const defaults = [
    ["gpu_access", "GPU access", "gpu-access", (v) => boolean(v)],
    ["account_strategy", "Account strategy", "account-strategy", (v) => ["smallest_first", "largest_first"].includes(v) ? v : null],
    ["network_mode", "Network mode", "network-mode", (v) => ["host", "isolated", "offline"].includes(v) ? v : null],
    ["sandbox_proxy", "Sandbox proxy", "sandbox-proxy", (v) =>
      v === "same_as_account" || v === "direct" ||
      (safeText(v) && (destination?.proxies ?? []).some((proxy) => proxy?.id === v)) ? v : null],
    ["min_quota_pct", "Minimum quota", "min-quota-pct", (v) => Number.isInteger(v) && v >= 0 && v <= 100 ? String(v) : null],
    ["keep_free_model_accounts", "Keep accounts with free models", "keep-free-model-accounts", (v) => boolean(v)],
  ];
  for (const [key, label, flag, encode] of defaults) {
    const from = encode(sourceDefaults[key]);
    const to = encode(destinationDefaults[key]);
    if (from != null && to != null && from !== to) {
      add("Global defaults", label, `${display(destinationDefaults[key])} → ${display(sourceDefaults[key])}`,
        ["config", "set", `--${flag}=${from}`]);
    }
  }

  const sourceJev = sourceDefaults.jev_config ?? {};
  const destinationJev = destinationDefaults.jev_config ?? {};
  const jevFields = [
    ["provider", "JEV provider", "jev-provider", (v) => ["auto", "typesafe", "opencode_zen", "opencode_go"].includes(v) ? v : null],
    ["model", "JEV model", "jev-model", (v) => v == null || v === "" || v === "auto" || safeText(v) ? (v || "auto") : null],
  ];
  for (const [key, label, flag, encode] of jevFields) {
    const from = encode(sourceJev[key]);
    const to = encode(destinationJev[key]);
    if (from != null && to != null && from !== to) {
      add("Global defaults", label, `${to} → ${from}`, ["config", "set", `--${flag}=${from}`]);
    }
  }
  const sourceJevAuto = boolean(sourceDefaults.jev_auto_select);
  const destinationJevAuto = boolean(destinationDefaults.jev_auto_select);
  if (sourceJevAuto != null && destinationJevAuto != null && sourceJevAuto !== destinationJevAuto) {
    add("Global defaults", "JEV automatic selection", `${destinationJevAuto} → ${sourceJevAuto}`,
      ["config", "set", `--jev-auto-select=${sourceJevAuto}`]);
  }

  const sourceNotes = sourceDefaults.model_notes ?? {};
  const destinationNotes = destinationDefaults.model_notes ?? {};
  for (const key of Object.keys(sourceNotes).sort()) {
    const note = sourceNotes[key];
    if (!diff(note, destinationNotes[key]) || typeof note !== "string" || !note.trim() || !safeText(note)) continue;
    const split = key.indexOf(":");
    if (split < 1) continue;
    const harness = key.slice(0, split);
    const model = key.slice(split + 1);
    if (!/^[a-z][a-z0-9_-]*$/i.test(harness) || !safeText(model) || model.includes(",") || model.startsWith("/")) continue;
    add("Model notes", `${harness}: ${model}`, `Global model note: ${note}`,
      ["config", "model-note", harness, model, `--note=${note}`]);
  }

  const profiles = Array.isArray(source?.profiles) ? source.profiles : [];
  const destinationProfiles = Array.isArray(destination?.profiles) ? destination.profiles : [];
  const profilesByID = new Map(destinationProfiles.filter((p) => p?.id).map((p) => [p.id, p]));
  for (const profile of profiles) {
    if (!profile || profile.orchestrator || profile.system || !safeText(profile.id) ||
        !/^[a-z][a-z0-9_-]*\/[a-z0-9][a-z0-9_-]*$/i.test(profile.id)) continue;
    const current = profilesByID.get(profile.id);
    const [harness, name] = profile.id.split("/");
    if (!current) {
      const prompt = typeof profile.system_prompt === "string" ? profile.system_prompt : "";
      if (!safeText(name) || !safeText(prompt) || boolean(profile.enabled) == null) continue;
      add("Worker profiles", `Create ${profile.id}`, `System prompt: ${prompt}\nEnabled: ${profile.enabled}`,
        ["profile", "add", harness, name, `--system-prompt=${prompt}`, `--enabled=${profile.enabled}`]);
      continue;
    }
    if (typeof profile.system_prompt === "string" && safeText(profile.system_prompt) &&
        profile.system_prompt !== (current.system_prompt ?? "")) {
      add("Worker profiles", `${profile.id} prompt`, `System prompt: ${profile.system_prompt}`,
        ["profile", "set", profile.id, `--system-prompt=${profile.system_prompt}`]);
    }
    const enabled = boolean(profile.enabled);
    if (enabled != null && enabled !== boolean(current.enabled)) {
      add("Worker profiles", `${profile.id} enabled`, `${current.enabled} → ${profile.enabled}`,
        ["profile", "set", profile.id, `--enabled=${enabled}`]);
    }
  }

  const sourceOrchestrators = Array.isArray(source?.orchestrators) ? source.orchestrators : [];
  const destinationOrchestrators = new Map((Array.isArray(destination?.orchestrators) ? destination.orchestrators : [])
    .filter((p) => p?.harness).map((p) => [p.harness, p]));
  for (const profile of sourceOrchestrators) {
    const current = destinationOrchestrators.get(profile?.harness);
    if (!current || typeof profile.system_prompt !== "string" || !safeText(profile.system_prompt) ||
        profile.system_prompt === (current.system_prompt ?? "") || !/^[a-z][a-z0-9_-]*$/i.test(profile.harness ?? "")) continue;
    add("Orchestrator prompts", profile.harness, `System prompt: ${profile.system_prompt}`,
      ["orchestrator", "set", profile.harness, `--system-prompt=${profile.system_prompt}`]);
  }

  const accountKey = (account) => [account?.id, account?.harness, account?.provider ?? ""].join("\u0000");
  const destinationAccounts = new Map((Array.isArray(destination?.accounts) ? destination.accounts : [])
    .filter((account) => safeText(account?.id) && safeText(account?.harness))
    .map((account) => [accountKey(account), account]));
  const handledSharedProviders = new Set();
  for (const account of Array.isArray(source?.accounts) ? source.accounts : []) {
    if (!safeText(account?.id) || !safeText(account?.harness)) continue;
    const current = destinationAccounts.get(accountKey(account));
    if (!current) continue;
    const oldLabel = current.label || "(none)";
    const newLabel = account.label || "(none)";
    if (!safeText(oldLabel) || !safeText(newLabel)) continue;
    const title = `${account.id} · labels ${oldLabel} → ${newLabel}`;
    if (account.label && safeText(account.label) && account.label !== current.label) {
      add("Accounts", `${title} label`, `${oldLabel} → ${newLabel}`,
        ["set", account.id, `--label=${account.label}`]);
    }
    if (boolean(account.allow_herdr) != null && boolean(account.allow_herdr) !== boolean(current.allow_herdr)) {
      add("Accounts", `${title} worker access`, `${current.allow_herdr} → ${account.allow_herdr}`,
        ["set", account.id, `--allow-herdr=${account.allow_herdr}`]);
    }
    if (account.provider == null && boolean(account.show_usage) != null &&
        boolean(account.show_usage) !== boolean(current.show_usage)) {
      add("Accounts", `${title} usage display`, `${current.show_usage} → ${account.show_usage}`,
        ["set", account.id, `--show-usage=${account.show_usage}`]);
    }

    const shared = account.provider && account.share_models === true && current.share_models === true;
    const sharingModeChanged = account.provider && (account.share_models === true) !== (current.share_models === true);
    if (!sharingModeChanged && Array.isArray(account.enabled_models) && Array.isArray(current.enabled_models)) {
      const sourceModels = [...new Set(account.enabled_models)].sort();
      const destinationModels = [...new Set(current.enabled_models)].sort();
      const models = new Set([...sourceModels, ...destinationModels]);
      for (const model of models) {
        const sharedKey = `${account.provider}:${model}`;
        if (sourceModels.includes(model) === destinationModels.includes(model) ||
            !safeText(model) || model.includes(",") || model.startsWith("/") || (shared && handledSharedProviders.has(sharedKey))) continue;
        const enable = sourceModels.includes(model);
        const effect = shared ? `Provider-wide shared models for ${account.provider}. ` : "";
        add("Accounts", `${title} model ${model}`, `${effect}${model} · ${enable ? "off → on" : "on → off"}`,
          ["set", account.id, `--${enable ? "enable-model" : "disable-model"}=${model}`]);
        if (shared) handledSharedProviders.add(sharedKey);
      }
    }
    const sourceEfforts = account.disabled_efforts ?? {};
    const destinationEfforts = current.disabled_efforts ?? {};
    for (const model of new Set([...Object.keys(sourceEfforts), ...Object.keys(destinationEfforts)])) {
      if (!safeText(model) || model.includes(",") || model.startsWith("/")) continue;
      const from = new Set(Array.isArray(sourceEfforts[model]) ? sourceEfforts[model] : []);
      const to = new Set(Array.isArray(destinationEfforts[model]) ? destinationEfforts[model] : []);
      for (const effort of new Set([...from, ...to])) {
        if (!/^[a-z][a-z0-9_-]*$/i.test(effort)) continue;
        if (from.has(effort) === to.has(effort)) continue;
        const flag = from.has(effort) ? "disable-effort" : "enable-effort";
        add("Accounts", `${title} ${model} ${effort}`, `Disabled efforts: ${to.has(effort) ? model + ":" + effort : "(none)"} → ${from.has(effort) ? model + ":" + effort : "(none)"}`,
          ["set", account.id, `--${flag}=${model}:${effort}`]);
      }
    }
  }
  return plan;
}

// Keep the account payload explicit. Status contains local paths and runtime
// details, and the provider list may include a masked key.
export function createAccountRow(account, provider, key, override, sharing) {
  const id = key?.id ?? account.id;
  const payload = {
    id, harness: provider ? "opencode" : account.harness,
    number: account?.number ?? Number(id.split("-").pop()),
    label: key?.label || account?.label || id,
    show_usage: !provider && !!account?.show_usage,
    allow_herdr: !!(account?.allow_herdr ?? key?.allow_herdr),
    enabled_models: account?.enabled_models || [],
    disabled_efforts: account?.disabled_efforts || {},
  };
  if (provider) Object.assign(payload, {
    provider, enabled: !!key.enabled, note: key.note || "", override, share_models: sharing,
  });
  const blocked = Object.entries(payload.disabled_efforts).map(([m, levels]) => m + " · " + levels.join(", "));
  return {
    group: "Create missing accounts",
    label: `Create ${id} · ${payload.label}`,
    detail: [provider || payload.harness, "Local sign-in required",
      `Herdr ${payload.allow_herdr ? "on" : "off"}`,
      provider ? `Service ${payload.enabled ? "on" : "off"}` : `Usage ${payload.show_usage ? "on" : "off"}`,
      "Models · " + (payload.enabled_models.join(", ") || "none"),
      blocked.length ? "Disabled reasoning · " + blocked.join(", ") : "", payload.note,
    ].filter(Boolean).join("  |  "),
    args: ["sync-account", "--json=" + JSON.stringify(payload)],
    accountID: id, needsContainers: !provider && (payload.show_usage || payload.allow_herdr),
  };
}
