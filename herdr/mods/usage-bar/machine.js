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
