# Herdr Pool — Sandbox Orchestration, Harness Profiles & Space Policies Specification

> **Status:** Approved Design / Ready for Implementation  
> **Scope:** Local Linux host (`bwrap` + `pasta` + `herdr-core` / `herdr-app` + existing Podman `usage-streamer` pool). Designed cleanly so remote-host sync can be layered on later without breaking schemas.  
> **Companion Document:** [ADDING_NEW_HARNESS.md](./ADDING_NEW_HARNESS.md) — complete guide & corner-case checklist for adding new harnesses and account types (e.g., OpenCode, GLM CLI, Claude Code).

---

## 1. Executive Summary & Architectural Role

`herdr-pool` evolves from a Podman-based quota streamer manager into the **orchestration middleware** sitting between **Herdr (`hc` / `herdr-app`)** and **AI coding harnesses (`agy`, `codex`, and future harnesses)**:

```text
┌─────────────────────────────────────────────────────────────────────────┐
│                        Herdr Desktop App (UI)                           │
│  • Footer bar (usage-bar): live quotas + 3-tab Settings modal           │
│    [ Accounts | Proxy Pools | Profiles ]                                │
│  • Sidebar (pool-side): ⚙ button per main Space (not worktrees)         │
│    -> Space Policy modal (allowed profiles/accounts, strategy, net/px)  │
└──────────────────────────────────┬──────────────────────────────────────┘
                                   │ CLI JSON calls
                                   ▼
┌─────────────────────────────────────────────────────────────────────────┐
│                     herdr-pool (~/.local/bin/herdr-pool)                │
│  1. Quota & OAuth Pool (existing hardened Podman usage-streamer-<N>)    │
│  2. Profiles Registry (~/.config/herdr-pool/harnesses/<h>/<profile>/)   │
│  3. Space Policies (per machine and Herdr Space ID)                     │
│  4. Account Selection Engine (Smallest/Largest + Active Leases)         │
│  5. Split-Proxy Router (pure Go HTTP CONNECT + SOCKS5h, ephemeral)      │
│  6. Sandbox Launcher (Bubblewrap `bwrap` + optional `pasta`)            │
│  7. Session Manager & Cross-Harness Handoff (`run`, `--resume`, `handoff`)
└──────────────────────────────────┬──────────────────────────────────────┘
                                   │ invoked via `hc run --bg ...`
                                   ▼
┌─────────────────────────────────────────────────────────────────────────┐
│              Isolated bwrap Sandboxes (1 per running agent)             │
│  • Host system & toolchains: read-only (--ro-bind)                      │
│  • Space dir + Herdr worktrees dir for this repo: read-write (--bind)   │
│  • Profile configs/skills/MCP: --ro-bind (or rw in --edit-profile)      │
│  • Single selected account OAuth copy (synced back on change/exit)      │
│  • Dedicated session state dir, --tmpfs /tmp, --unshare-pid             │
│  • NO access to real ~, ~/.ssh, other vaults, or Herdr sockets          │
└─────────────────────────────────────────────────────────────────────────┘
```

### Core Design Principles
1. **Podman stays strictly for `usage-streamer-<N>`** (account quota polling & browser OAuth). Agent execution uses **Bubblewrap (`bwrap`)** (~5 ms startup, zero container image rebuilds, instant read-only access to host tools).
2. **Account ↔ Profile Decoupling:** Any harness profile (skills, MCP servers, settings) can run with any authorized account of that harness (1 account across 5 profiles, or 5 different accounts across 5 profiles).
3. **Account Proxy Identity:** The proxy for harness API traffic is **always bound to the Account** (matching `usage-streamer` IP identity), never to the profile. Sandbox general internet traffic can optionally be split (`Same as account` / `Direct` / separate SOCKS5 proxy).
4. **Global Defaults + Per-Space Overrides:** Every orchestration knob (allowed profiles, allowed accounts, account selection strategy, network mode, sandbox proxy) has a global default and can be overridden per main Space. Nested worktrees inherit their parent Space's policy automatically.
5. **Zero External Go Dependencies:** Both `cmd/herdr-pool` and `daemon` remain pure Go stdlib modules.

---

## 2. Filesystem Layout & Persistence Schemas

### 2.1 Directories
```text
~/.config/herdr-pool/
├── accounts.json                     # Extended Pool Registry (accounts, proxies, global defaults, space policies)
├── .lock                             # flock mutex for registry & vault writes
└── harnesses/                        # Harness Profiles (user-editable, mounted into sandboxes)
    ├── agy/
    │   └── <profile-name>/
    │       ├── profile.json          # Metadata (description, enabled, extra_ro_paths, created_at)
    │       ├── config/               # Mounted to $HOME/.gemini/config (config.json, mcp_config.json, skills/)
    │       └── settings.json         # Mounted/copied to $HOME/.gemini/antigravity-cli/settings.json
    └── codex/
        └── <profile-name>/
            ├── profile.json          # Metadata
            ├── config.toml           # Mounted/copied to $HOME/.codex/config.toml
            ├── skills/               # Mounted to $HOME/.codex/skills
            └── AGENTS.md             # Optional, mounted to $HOME/.codex/AGENTS.md

~/.local/share/herdr-pool/
├── vaults/                           # Existing 0700 isolated OAuth vaults (NEVER mounted whole into sandboxes!)
│   ├── agy-1/.gemini/antigravity-cli/antigravity-oauth-token
│   └── codex-1/.codex/auth.json
├── leases/                           # Active account leases (locked for each run, auto-pruned)
│   └── <run-id>.json
├── .asset-index.json                 # Cache fingerprints and candidate store IDs
├── orchestrator-state/              # Persistent homes per Space and harness
│   └── <space-hash>/<harness>/
└── sessions/                         # Per-run isolated harness runtime state (SQLite, logs, brain, rollouts)
    └── <run-id>/
        ├── meta.json                 # run_id, harness, profile, account_id, space_key, cwd, task, started_at
        └── state/                    # Isolated writable state dir for this run only
```

### 2.2 Registry Schema (`~/.config/herdr-pool/accounts.json`)
Backward-compatible extension of the existing `Registry` struct in [cmd/herdr-pool/main.go](../cmd/herdr-pool/main.go):

```json
{
  "version": 2,
  "image": "localhost/usage-streamer:latest",
  "base_port": 18701,
  "poll_interval": "10s",
  "agy_bin": "/home/user/.local/bin/agy",
  "codex_bin": "/usr/sbin/codex",
  "defaults": {
    "account_strategy": "smallest_first",
    "network_mode": "host",
    "sandbox_proxy": "same_as_account",
    "min_quota_pct": 2,
    "extra_ro_paths": []
  },
  "proxies": [ /* existing ProxyEntry[] */ ],
  "accounts": [ /* existing Account[] — NO manual tier field for AGY */ ],
  "spaces": {
    "/home/user/dev/h1w/herdr.dev-dots": {
      "label": "herdr.dev-dots",
      "account_strategy": "inherit",
      "network_mode": "inherit",
      "sandbox_proxy": "inherit",
      "use_default_profiles": true,
      "allowed_profiles": [],
      "use_default_accounts": true,
      "allowed_accounts": [],
      "extra_ro_paths": []
    }
  }
}
```

#### Field Values & Semantics
- `defaults.account_strategy`: `"smallest_first"` (default) | `"largest_first"`
- `defaults.network_mode`: `"host"` (default) | `"isolated"` | `"offline"`
- `defaults.sandbox_proxy`: `"same_as_account"` (default) | `"direct"` | `"<proxy-id>"`
- `defaults.min_quota_pct`: integer `0..100` (default `2`; accounts with `5h <= min_quota_pct` OR `weekly <= min_quota_pct` are considered exhausted)
- `spaces["id:<Herdr Space ID>"]` holds one policy per machine and Space.
  - `folder` is an optional absolute launch directory. A save validates the directory. A fresh orchestrator rechecks it and uses it for both Space and working directory. Running harnesses retain the active path. Clearing the folder leaves the policy intact. Resetting policy leaves the saved folder intact.
  - A CLI call without an explicit or inherited ID uses `spaces[canonicalPath]`. An ID never inherits another ID's rules or a path policy. `--adopt-folder-policy` copies an exact path policy into an ID with no existing policy overrides. It leaves the original rule available to path-based CLI callers.
  - `account_strategy`: `"inherit"` | `"smallest_first"` | `"largest_first"`
  - `network_mode`: `"inherit"` | `"host"` | `"isolated"` | `"offline"`
  - `sandbox_proxy`: `"inherit"` | `"same_as_account"` | `"direct"` | `"<proxy-id>"`
  - `use_default_profiles`: `true` -> inherits all profiles with `profile.json.enabled == true`. If `false` -> strictly restricted to `allowed_profiles` (array of `"<harness>/<name>"`).
  - `use_default_accounts`: `true` -> inherits all accounts with `allow_herdr == true`. If `false` -> strictly restricted to `allowed_accounts` (array of `"<account-id>"`).

### 2.3 Profile Metadata Schema (`~/.config/herdr-pool/harnesses/<harness>/<name>/profile.json`)
```json
{
  "harness": "agy",
  "name": "backend",
  "description": "Go/Rust backend development with SQL & API MCP servers",
  "enabled": true,
  "extra_ro_paths": [],
  "created_at": "2026-12-07T14:00:00Z"
}
```
- Profile ID format: `"<harness>/<name>"` (e.g., `"agy/default"`, `"agy/backend"`, `"codex/reviewer"`).
- Name validation regex: `^[a-z0-9][a-z0-9_-]{0,31}$`.
- When creating a new profile, scaffold its skeleton files automatically:
  - `agy`: `profile.json`, `config/config.json` (`{}`), `config/mcp_config.json` (`{"mcpServers":{}}`), `config/skills/`, `settings.json` (`{}`).
  - `codex`: `profile.json`, `config.toml` (empty/minimal), `skills/`.

---

## 3. Account Selection, Quota Sorting & Active Leases

### 3.1 Quota Data Source
Live limits are fetched directly from the existing `usage-streamer-<N>` containers (`http://127.0.0.1:<port>/usage`) — no duplicate polling logic.

### 3.2 Subscription Tier Rules (IMPORTANT!)
- **AGY (`agy`):** **NO subscription tier factor and NO manual tier selector in UI.** `agy usage --json` only returns remaining percentages (`5h`, `weekly`). AGY accounts are ranked purely by live remaining limits + active leases.
- **Codex (`codex`):** Uses `plan_type` returned automatically by `usage-streamer` (`wham/usage`). Built-in tier rank map (case-insensitive, unknown defaults to `25`):
  - `free`: `10`
  - `go`: `20`
  - `plus`: `30`
  - `edu`: `40`
  - `team`: `50`
  - `pro`: `60`
  - `enterprise`: `70`

### 3.3 Filtering Eligibility
An account is eligible for selection under a given `(spacePolicy, harness, excludeIDs)` iff:
1. `account.Harness == harness`
2. Account is allowed by resolved Space Policy (`use_default_accounts ? account.AllowHerdr : contains(allowed_accounts, account.ID)`)
3. Account is not in `excludeIDs`
4. Live snapshot from `usage-streamer` has `status == "ok"` and `limits.primary != nil`
5. Neither present bucket is exhausted: `five_hour.remaining_percent > min_quota_pct` AND `weekly.remaining_percent > min_quota_pct` (if a bucket is absent, treat as `100`).

### 3.4 Active account leases
Each agent launch publishes a file under `~/.local/share/herdr-pool/leases/<run-id>.json`.
```json
{
  "run_id": "run-20261207-143012-a1b2",
  "pid": 48291,
  "lease_lock": true,
  "account_id": "agy-1",
  "harness": "agy",
  "profile": "agy/backend",
  "space_key": "/home/user/dev/h1w/herdr.dev-dots",
  "started_at": "2026-12-07T14:30:12Z"
}
```
- The launcher holds an exclusive `flock` on the lease from publication until exit. A reader opens the file separately to check the lock. This works even when an orchestrator's private PID namespace hides the launcher's host PID.
- Normal exit removes the lease. A crash releases the lock, so the next reader can prune the file even if another process has reused the PID.
- Older records lack `lease_lock`. Host commands still check their PIDs. Sandboxed orchestrators leave these records intact.
- `activeLeases(account_id)` = count of live lease files referencing `account_id`.

### 3.5 Sorting Algorithm (`smallest_first` vs `largest_first`)
Define for each candidate account:
- `minPct = min(fivePct, weekPct)`
- `leases = activeLeases(account.ID)`
- `tier = tierRank(account.Harness, snap.PlanType)` (always `0` for `agy`)

**Mode 1: `smallest_first` («Начинать с меньших лимитов»)**
Sort candidates ascending by:
1. `leases == 0` preferred over `leases > 0` (then lower `leases` count) — prevents 3 simultaneous spawns from colliding on one account and causing OAuth refresh races.
2. `tier` ascending (for `codex`: `free` -> `plus` -> `team` -> `pro`; for `agy`: always equal `0`).
3. `minPct` ascending (burn smaller remaining balances first, e.g., 22% before 95%).
4. `fivePct` ascending, then `weekPct` ascending.
5. `account.Number` ascending (deterministic tie-break).

**Mode 2: `largest_first` («Начинать с больших лимитов»)**
Sort candidates by:
1. `leases == 0` preferred over `leases > 0` (then lower `leases` count).
2. `tier` descending (for `codex`: `enterprise` -> `pro` -> `team` -> `plus` -> `free`; for `agy`: always equal `0`).
3. `minPct` descending (highest headroom first).
4. `fivePct` descending, then `weekPct` descending.
5. `account.Number` ascending (deterministic tie-break).

*(Note: Lease acquisition + account pick happens inside `p.withLock(...)` so two concurrent `herdr-pool run` invocations cannot pick the same free account simultaneously.)*

---

## 4. Bubblewrap (`bwrap`) Sandbox Architecture

### 4.1 Workspace & Herdr Worktree Auto-Discovery
Herdr creates worktrees **outside** the main repo folder by default (`~/.herdr/worktrees/<repo-name>/<branch>`, configured via `~/.config/herdr-app/settings.json` -> `worktrees.directory`). Inside a worktree, `.git` is a file pointing to `<main-repo>/.git/worktrees/<branch>`.

Therefore, `herdr-pool run` MUST automatically resolve workspace mounts from `--cwd` (default: current directory) and optional `--space <path>`:
1. Run `git -C <cwd> rev-parse --path-format=absolute --git-common-dir` (if git repo):
   - Compute `mainRepo` (strip trailing `/.git`, or parent if `.bare`).
   - Compute `repoName` (basename of `mainRepo`).
   - Read `~/.config/herdr-app/settings.json` -> `worktrees.directory` (default `~/.herdr/worktrees`, expand `~`).
   - Compute `repoWorktreesDir = filepath.Join(worktreesRoot, repoName)`.
2. Mounts (`rw`):
   - `--bind <mainRepo> <mainRepo>` (entire Space directory)
   - If `repoWorktreesDir` exists (or if `<cwd>` is inside it, ensure parent dir exists): `--bind <repoWorktreesDir> <repoWorktreesDir>`
   - If `--cwd` is somehow outside both (e.g., manual `git worktree add /tmp/custom-wt`): `--bind <cwd> <cwd>` as well.
   - If not a git repo: `--bind <spaceDir> <spaceDir>` (and `<cwd>` if different).
3. Use the supplied or inherited `--space-id` for policy. A worker launched through Core carries the active `--space` folder and its own `--cwd` even when a new folder has been saved for the next orchestrator. Resolve Git mounts using `--cwd`. Space overrides win over machine defaults. Direct CLI invocations without an explicit Space still infer the main repository from a linked worktree.

### 4.2 Filesystem Isolation Map inside `bwrap`
Every `bwrap` invocation uses:
- `--die-with-parent` (guarantees no zombie agents, MCP servers, or dev servers survive `hc kill` or tab close)
- `--unshare-pid` (agents cannot inspect or signal host processes or each other)
- `--unshare-uts` (optional clean isolation)
- `--dev /dev` and `--proc /proc` (required for PTY / interactive bash inside `agy` and `codex`)
- `--tmpfs /tmp` (dedicated per-sandbox `/tmp`)
- `--tmpfs <realHome>` (completely hides real host `$HOME`, `~/.ssh`, `~/.config/herdr-pool`, `~/.local/share/herdr-pool/vaults`, Herdr sockets)

With GPU access enabled, new worker and orchestrator sandboxes mount
DRM `renderD*` devices, available AMD KFD and standard NVIDIA GPU nodes with
`--dev-bind-try`, plus scoped read-only DRM device metadata and system
driver configuration. Card/KMS devices and unrelated device nodes stay hidden.
With NVIDIA devices present, Pool also exposes the regular files
`/sys/module/nvidia/initstate` and `/sys/module/nvidia_uvm/initstate`
read-only when available. They let the driver initialize NVML, CUDA and
NVIDIA Vulkan in the sandbox. Pool leaves device ordering and ICD selection
to the host driver stack. Restart the harness to change its mounts.
The host must already grant the user access to the relevant devices.
GPU access is off by default and can be set for a Space or the local pool.
Wayland/X11 display sockets are forwarded separately.

**Read-only host system & toolchain mounts (`--ro-bind` / `--ro-bind-try`):**
- System roots: `/usr`, `/bin`, `/sbin`, `/lib`, `/lib64`, `/opt`
- Essential `/etc` entries: `/etc/ssl`, `/etc/ca-certificates`, `/etc/resolv.conf`, `/etc/hosts`, `/etc/nsswitch.conf`, `/etc/passwd`, `/etc/group`, `/etc/localtime`, `/etc/alternatives`, `/etc/ld.so.cache`, `/etc/ld.so.conf`, `/etc/ld.so.conf.d`, `/etc/profile`, `/etc/bash.bashrc`, `/etc/gitconfig` (using `--ro-bind-try` where distro-specific)
- Harness binaries:
  - `agy` binary (from `reg.AgyBin`, e.g., `~/.local/bin/agy`) -> mounted at the exact same host path AND/OR `/usr/local/bin/agy`
  - `codex` binary (from `reg.CodexBin`, e.g., `/usr/sbin/codex`)
- Host user toolchains (read-only, `--ro-bind-try`, only if present on host):
  - `~/.local/bin` **EXCEPT** do NOT expose `~/.local/bin/herdr-pool` inside worker sandboxes? Wait: better to mount individual safe bins OR mount `~/.local/bin` read-only and mask sensitive tools if needed — note that even if `herdr-pool` binary is visible, `~/.config/herdr-pool`, `~/.local/share/herdr-pool`, and Podman socket are NOT mounted, so workers cannot manipulate the pool! Even cleaner: mount `~/.cargo/bin`, `~/go/bin`, `~/.nvm`, `~/.local/share/mise`, `~/.local/share/uv`, `~/.pyenv`, `~/.bun`, `~/.pnpm-store`, and `~/.local/bin` `--ro-bind-try` (masking `herdr-pool` with `/dev/null` or leaving inaccessible without config).
- Git identity (read-only, no SSH keys):
  - `~/.gitconfig` (`--ro-bind-try`), `~/.config/git` (`--ro-bind-try`)
- Extra read-only paths:
  - Union of `defaults.extra_ro_paths`, `spacePolicy.extra_ro_paths`, `profile.extra_ro_paths` (for custom MCP servers/scripts living under `~`!).
- **Explicitly NEVER mounted into worker sandboxes:**
  - `~/.ssh`, `~/.gnupg`, `~/.aws`, `~/.kube`
  - `~/.local/share/herdr-pool/vaults/`
  - `~/.config/herdr-app/herdr-app.sock` and `herdr-core` socket (`$HC_SOCKET` / `$XDG_RUNTIME_DIR/herdr-core*`) -> **workers physically cannot spawn rogue subagents or control Herdr UI**, while the orchestrator on the host retains full control via `hc send`, `hc read`, `hc wait`, `hc kill`.

### 4.3 Harness Profile + State + OAuth Mounting (Preventing `EBUSY` & SQLite Locks!)

> **CRITICAL LINUX CORNER CASE (`EBUSY`):**  
> Never use a single-file `--bind` for files that tools update via atomic `write(.tmp)` + `rename()` (like `auth.json`, `antigravity-oauth-token`, `settings.json`, `config.toml`). On Linux, `rename()` over a file bind-mount fails with `EBUSY`.

Built-in orchestrators reuse one writable runtime home per Herdr Space ID and harness in `orchestrator-state/<space-hash>/<harness>/` under the pool data directory. Direct CLI launches without a Space ID use the resolved Space path. Launch metadata still lives in `sessions/<run-id>/`. The pool locks the shared runtime home until the process exits and vault sync finishes, and restages account and profile files on each launch.

On reopening an orchestrator, the pool restores AGY's model label (which includes the reasoning variant), Codex's model and effort, ZCode's default provider/model selection and its reasoning option, OpenCode's TUI model history and variants, or Kimi's model and thinking defaults. Only the relevant fields carry forward when a profile config is restaged. Native choices explicitly made for one session only stay with that session.

The profile prompt uses the harness's global instruction channel: AGY loads `~/.gemini/GEMINI.md`, Codex gets `developer_instructions`, ZCode and OpenCode load their global `AGENTS.md`, and Kimi Code loads `$KIMI_CODE_HOME/SYSTEM.md`. A generated Kimi template includes the built-in prompt so workspace instructions and skills still work.

Each worker run gets an isolated writable session state dir (`~/.local/share/herdr-pool/sessions/<run-id>/state/`), and files are layered as follows:

#### For `agy` (`$HOME` = real home path inside `--tmpfs <realHome>`)
| Path inside Sandbox | Normal Agent Mode | `--edit-profile` Mode |
|---|---|---|
| `$HOME/.gemini/antigravity-cli/` | `--bind <session>/state/agy-cli` (`rw`) | `--bind <session>/state/agy-cli` (`rw`) |
| `$HOME/.gemini/antigravity-cli/antigravity-oauth-token` | **Copied** from vault into `<session>/state/agy-cli/` before start; synced back to vault on change/exit under `flock` | Same (never written to profile dir!) |
| `$HOME/.gemini/antigravity-cli/settings.json` | **Copied** from `<profile>/settings.json` into `<session>/state/agy-cli/` before start (changes discarded after run) | Copied from `<profile>/settings.json` before start; **synced back** to `<profile>/settings.json` on change/exit |
| `$HOME/.gemini/config/` | `--ro-bind <profile>/config` (`ro`) | `--bind <profile>/config` (`rw` — edits to `mcp_config.json`, `config.json`, `skills/` persist directly!) |

#### For `codex` (`CODEX_HOME=$HOME/.codex`)
| Path inside Sandbox | Normal Agent Mode | `--edit-profile` Mode |
|---|---|---|
| `$HOME/.codex/` | `--bind <session>/state/codex` (`rw`) — isolates `state_5.sqlite`, `logs_2.sqlite`, `queue_1.sqlite`, `sessions/`, `app-server-daemon/` | `--bind <session>/state/codex` (`rw`) |
| `$HOME/.codex/auth.json` | **Copied** from vault before start; synced back to vault on change/exit under `flock` | Same (never written to profile dir!) |
| `$HOME/.codex/config.toml` | **Copied** from `<profile>/config.toml` before start (changes discarded) | Copied before start; **synced back** to `<profile>/config.toml` on change/exit |
| `$HOME/.codex/AGENTS.md` | **Copied** from `<profile>/AGENTS.md` if exists | Copied before start; synced back if modified |
| `$HOME/.codex/skills/` | `--ro-bind <profile>/skills` (`ro`) | `--bind <profile>/skills` (`rw`) |

- **Codex launch flags enforced by `herdr-pool run`:** always inject `--no-daemon` and `-c cli_auth_credentials_store="file"` (per `hc --skill` requirement so commands stay inside the managed terminal and credentials stay in file store).
- **OAuth Sync-Back Guard:** Before copying an updated OAuth file back into the vault, acquire `p.withLock(...)`, verify the new file is valid JSON (`normalizeAndValidateOAuth`) and has a newer `mtime` / different content than the pre-launch hash, then atomically write via `.tmp` + `rename` (`0600`). Do NOT overwrite if the vault was independently refreshed with an even newer `mtime` unless the sandbox file is strictly newer.

#### Cache storage

Pool mounts shared skills and local MCP server installations read-only for normal
runs. Each harness receives its own configuration and writable runtime directory.
Native plugin installation, update checks and downloads remain under the control
of the harness. A running session can therefore use extra space until it exits.

After Codex or AGY exits and final sync finishes, Pool checks a bounded set of
files in that session while its lock is still held. It hashes up to 128 MiB at
exit. To scan existing worker and orchestrator stores, run `herdr-pool dedupe-cache`.
The default is a read-only preview. With `--apply`, Pool also asks the filesystem
to share matching blocks and rebuilds the index. Both modes skip busy stores.

| Harness | Eligible paths relative to the runtime root |
|---|---|
| Codex | `codex/plugins/cache/openai-curated-remote/` |
| AGY | `agy-cli/builtin/`, `agy-cli/cache/marketplaces/`, `agy-cli/mcp/<server>/<tool>.json` |
| ZCode | Official versioned plugins under `zcode/cli/plugins/cache/zcode-plugins-official/`, hashed bundled skills and versioned Linux x64 searches (`rg`, `ugrep`, `bfs`) under `zcode/cache/runtime_tools/`. Sessions, provider state and credentials stay private to each store. |
| OpenCode, Kimi | None. OpenCode data includes databases and snapshots. Both Kimi home paths use one directory. |

Pool considers single-link regular files from 4 KiB through 16 MiB. It skips
symlinks and sensitive filenames. It limits each walk to 16,384 entries and
32 levels. Conversation stores, profile settings, OAuth files, vaults and
session databases remain outside the selected paths.

The private index holds up to 8,192 SHA-256 fingerprints of relative paths and
file contents paired with run IDs or Space hashes. Pool reopens each candidate
in an idle store and asks Linux to compare both files with `FIDEDUPERANGE`.
Only identical ranges can share physical blocks. The files retain separate inodes,
permissions and contents on subsequent writes. There is no shared writable
plugin directory. A missing donor, stale index or unsupported filesystem cannot
change the native exit status.

The JSON report counts matching files and logical bytes. `kernel_matched_bytes`
includes any blocks that were already shared. Compare free space before and after
the first pass to estimate the physical savings. On Btrfs, `btrfs filesystem du -s`
also shows how much space remains exclusive to the selected files.

### 4.4 Environment Variables Preserved
Inside `bwrap`, sanitize host env (`--clearenv`) and explicitly pass:
- `HOME=<realHome>`, `USER`, `LOGNAME`, `SHELL=/bin/bash`
- `PATH` (filtered/clean host PATH containing `/usr/local/bin:/usr/bin:/bin` + mounted toolchain bins)
- `TERM`, `COLORTERM`, `LANG`, `LC_ALL` (for interactive TUI & UTF-8)
- `XDG_CONFIG_HOME=<realHome>/.config`, `XDG_DATA_HOME=<realHome>/.local/share`, `XDG_CACHE_HOME=<realHome>/.cache`
- For `codex`: `CODEX_HOME=<realHome>/.codex`
- Proxy env vars (see Section 5)
- `HERDR_SANDBOX=1`, `HERDR_POOL_RUN_ID=<run-id>`, `HERDR_POOL_PROFILE=<profile>`, `HERDR_POOL_ACCOUNT=<account-id>`
- **Strip:** `HC_SOCKET`, `HC_SESSION`, `SSH_AUTH_SOCK`, `HERDR_APP_HOME`, and any host API keys (`OPENAI_API_KEY`, `GEMINI_API_KEY`, etc.) unless explicitly configured in the profile!

---

## 5. Networking & Built-in Split-Proxy Router

### 5.1 Three Network Modes
| Mode | Implementation | Behavior |
|---|---|---|
| `host` *(default)* | `bwrap --share-net` | Dev-server ports immediately accessible on host `localhost`. Local DBs & local SOCKS5 proxies work directly. Fastest. |
| `isolated` | `/usr/sbin/pasta --config-net --map-host-loopback 169.254.1.2 -- bwrap --unshare-net ...` | Own `127.0.0.1` (no port collisions, host `127.0.0.1:18701+` unreachable). Outbound internet works via `pasta`; host loopback proxies & split-proxy router reachable via `169.254.1.2:<port>`. |
| `offline` | `bwrap --unshare-net` (no `pasta`) | Zero network access. *(Note: AI harnesses require API connectivity, so `offline` is primarily for strictly local commands/tests or future local-LLM harnesses; `herdr-pool run` warns if used with cloud harnesses unless routed via unix-socket proxy.)* |

**Policy Non-Weakening Rule:** CLI `--net` can only **tighten** (`host` -> `isolated` -> `offline`), never weaken a stricter resolved Space policy.

### 5.2 Sandbox Proxy Modes & In-Process Split-Proxy Router
Every account has its own optional `proxy_url` (from `Accounts`). Every Space (or global default) has `sandbox_proxy`:
- **`same_as_account` *(default)*:**
  - If account has `proxy_url`, set `ALL_PROXY`, `all_proxy`, `HTTPS_PROXY`, `https_proxy`, `HTTP_PROXY`, `http_proxy` to that SOCKS5 URL (rewriting `127.0.0.1`/`localhost` -> `169.254.1.2` in `isolated` mode), plus `NO_PROXY=127.0.0.1,localhost,169.254.1.2`.
  - If account is `direct`, no proxy env vars are set.
- **`direct` OR `<sandbox-proxy-id>` (different from account's proxy):**
  - `herdr-pool run` starts a lightweight **in-process pure-Go Split-Proxy Router** bound to `127.0.0.1:0` (ephemeral port, shut down automatically when `bwrap` exits):
    - Supports **both** HTTP `CONNECT` / HTTP proxy (`HTTPS_PROXY=http://<router>`, `HTTP_PROXY=http://<router>`) **and** SOCKS5h (`ALL_PROXY=socks5h://<router>`) on separate ephemeral ports (or protocol-sniffing on one port: first byte `0x05` -> SOCKS5, ASCII letter -> HTTP).
    - **Domain-based routing table:**
      - If target hostname matches the active harness's API domain suffixes -> dial via **Account's SOCKS5 proxy** (or direct if account has no proxy):
        - `agy`: `googleapis.com`, `google.com`, `gstatic.com`, `googleusercontent.com`, `gvt1.com`, `gvt2.com`
        - `codex`: `openai.com`, `chatgpt.com`, `oaistatic.com`, `oaiusercontent.com`, `auth0.com`
      - Otherwise -> dial via **Sandbox Proxy** (`direct` or the chosen `<sandbox-proxy-id>` SOCKS5).
    - In `isolated` mode (`pasta --map-host-loopback 169.254.1.2`), sandbox env points to `169.254.1.2:<ephemeral-port>`.

---

## 6. Worker history, failover and cross-harness handoff

### Reopening a saved worker

The launcher's **Worker history** queries `herdr-pool history --space <folder>
--space-id <id>` on the selected machine. It reads existing session metadata,
filters by Space and optionally harness or full profile ID, then inspects only
the requested page. `--session-id <run-id>` reads task and transcript
excerpts on demand. A worker lock identifies a live session even across PID
namespaces. A history query never creates a checkout or takes a worker lease.

The orchestrator passes its Space ID through `hc run` explicitly. Identified
Spaces list only exact matches. The separate **Older runs** view uses
`--unassigned` for both listing and details. It shows workers from this folder
saved without an ID. A resumed worker acquires the selected ID. CLI history
without an ID defaults to unassigned runs in the selected folder. Each worker keeps an independent native store.
The picker uses `run --resume --session-id <run-id> --account auto --no-prompt`
with both Space flags to open the existing store on the original eligible
account. An active session, missing state, an unavailable account or a
disallowed model prevents reopening. OpenCode also needs its verified native
session ID.

An autonomous ZCode worker runs the native interactive UI in a transparent
PTY. Pool waits for bracketed paste, the selected model and MCP startup.
An optional MCP server can delay the task for up to 20 seconds. The initial
paste and Enter are separate so OpenTUI can clear the draft between turns.
If the CLI never starts a turn within 30 seconds after Enter, Pool reports
`blocked` and keeps the terminal open for inspection. It never resends a
task automatically. Follow-ups use the same running CLI. Non-interactive launches retain
ZCode's one-shot `--prompt` mode.

Pool translates new turn events from the worker's private `zcode/cli/log`
into Core status updates. Before marking a session resumable, it verifies
the latest main turn in `zcode/cli/rollout/model-io-<session-id>.jsonl`
against the session ID, turn ID, provider, model and effort. Reopen checks
the original account and reads the session's persisted model selection in
the sandbox with `/usr/bin/python3` and SQLite in read-only mode. A mismatch
stops the launch before any input. The native `/resume <id>` command loads
the saved transcript. Pool waits for confirmation of the exact ID before
sending any follow-up. A history launch with `--no-prompt` waits for input
without sending a model request. A missing verification marker,
unavailable model or different account requires handoff. Only conversation
text is included in history and handoff excerpts.

The Coding Plan templates in ZCode CLI 0.18.4 accept GLM-5.3-Flash, GLM-5.3
and GLM-5.4. Pool canonicalizes case, restricts the native provider's enabled
models and sets `defaultModelSelection.options.reasoningLevel`. Omitting
the level can invalidate the selected model and cause a native fallback.
The streamer and Pool share the capability mapping in `shared/zcodecatalog`.

After routing and policy checks, resume and handoff can recreate a missing
linked worktree from a retained local branch under the configured Herdr
worktree directory. New runs record the main checkout and branch. Pool checks
the saved Git directory identity and any recorded project bank marker.
For older runs Pool requires a matching bank marker, known main checkout and
an exact branch name derived from the relative worktree path. Recovery skips
occupied paths and branches in use. Start the terminal in a surviving folder
so Pool can reopen the original working directory.

### Quota recovery

When a running agent hits a quota/rate limit mid-task, **never kill mid-file-write** — trigger failover only when the agent stops on a quota error / idle turn or exits with limit error.

### Tier 1 — Same Harness, Next Account + `--resume`
1. Reuse the same `--session-id <run-id>` and pass `--resume --exclude-account <exhausted-id>`.
2. `herdr-pool run` picks the next eligible account according to the Space's strategy (`smallest_first` / `largest_first`), swaps in its OAuth token + proxy (keeping the existing `<session>/state/` intact!), and launches:
   - `codex`: `codex --no-daemon -c cli_auth_credentials_store="file" resume --last "<prompt>"`
   - `agy`: `agy --continue -i "<prompt>"` (or `--resume <id>`)

### Tier 2 — Same Harness, Next Account + `handoff`
If the provider rejects cross-account resume (e.g., server-side conversation ID or encrypted reasoning token tied to old account):
1. Orchestrator runs `herdr-pool handoff <run-id> [--json]`.
2. `herdr-pool handoff` inspects `<session>/meta.json`, the harness transcript/artifacts in `<session>/state/`, and `git status` / `git diff --stat` in `cwd`, returning a compact Markdown/JSON handoff packet:
   - Original task prompt
   - Summary of recent steps & artifact files created
   - Modified/untracked files & `git diff --stat`
   - Stop reason & exhausted account ID
3. Orchestrator launches a fresh `herdr-pool run --exclude-account <exhausted-id>` in the same worktree with the handoff packet as its initial task.

### Tier 3 — Cross-Harness (`AGY <-> Codex`) + `handoff`
If `herdr-pool available --cwd <path>` shows **0 eligible accounts** left for the original harness:
1. Check if another harness (with at least one allowed profile AND one eligible account) is permitted by this Space's policy.
2. If YES: run `herdr-pool handoff <run-id>` and spawn the alternate harness profile in the same worktree with the handoff packet.
3. If NO (all allowed accounts across all allowed harnesses are exhausted): orchestrator marks the task `blocked` and reports the earliest `reset_time` (from `herdr-pool available`) to the user without violating Space policy.

---

## 7. CLI Contract (`herdr-pool`)

All management commands output deterministic JSON to `stdout` (errors to `stderr`, non-zero exit), matching existing `herdr-pool` conventions.

### 7.1 Profile Management
```sh
herdr-pool profile list
herdr-pool profile add <agy|codex> <name> [--description "..."] [--enabled=true]
herdr-pool profile set <harness/name> [--description "..."] [--enabled=true|false] [--extra-ro=/a,/b]
herdr-pool profile remove <harness/name>
herdr-pool profile path <harness/name>
```

### 7.2 Global Defaults & Space Policies
```sh
herdr-pool config get
herdr-pool config set [--account-strategy=smallest_first|largest_first] \
                      [--network-mode=host|isolated|offline] \
                      [--sandbox-proxy=same_as_account|direct|<proxy-id>] \
                      [--min-quota-pct=2] \
                      [--extra-ro=/a,/b]

herdr-pool space list
herdr-pool space get <folder> [--space-id=<id>]
herdr-pool space set <folder> [--space-id=<id>] [--folder=/new/path|--folder=] [--adopt-folder-policy] \
                     [--label "..."] \
                     [--account-strategy=inherit|smallest_first|largest_first] \
                     [--network-mode=inherit|host|isolated|offline] \
                     [--sandbox-proxy=inherit|same_as_account|direct|<proxy-id>] \
                     [--use-default-profiles=true|false] \
                     [--allowed-profiles=agy/backend,codex/reviewer] \
                     [--use-default-accounts=true|false] \
                     [--allowed-accounts=agy-1,codex-1]
herdr-pool space reset <folder> [--space-id=<id>]
```

### 7.3 Orchestrator Discovery, Execution & Handoff
```sh
# Returns resolved Space policy, allowed profiles (with descriptions),
# eligible accounts ranked in selection order, active leases, and earliest reset_time.
herdr-pool available [--cwd <path>] [--space <path>] [--space-id <id>] [--harness <agy|codex>]

# Picks best account respecting Space policy, strategy, leases, and exclusions.
herdr-pool pick <agy|codex> [--cwd <path>] [--space <path>] [--space-id <id>] [--exclude-account id1,id2]

# Launches sandboxed harness interactively inside bwrap (designed to be wrapped by `hc run --bg`).
herdr-pool run --profile <harness/name> \
               [--account auto|<account-id>] \
               [--exclude-account id1,id2] \
               [--cwd <path>] \
               [--space <path>] [--space-id <id>] \
               [--session-id <run-id>] \
               [--resume] \
               [--edit-profile] \
               [--net host|isolated|offline] \
               [--sandbox-proxy same_as_account|direct|<proxy-id>] \
               [--task "..."] \
               [-- <extra-harness-args...>]

# Lists active/recent sandbox sessions & leases.
herdr-pool sessions [--active]

# Preview duplicate assets in idle stores. Pass --apply for copy-on-write sharing.
herdr-pool dedupe-cache [--apply]

# Browse or inspect saved workers in one Space.
herdr-pool history --space <folder> [--space-id <id>] [--unassigned] [--profile <harness/name>] \
  [--harness <name>] [--limit N] [--offset N] [--session-id <run-id>]

# Builds structured handoff context (original task, recent transcript/artifacts, git status/diff).
herdr-pool handoff <run-id> [--format markdown|json] [--max-chars 8000]
```

---

## 8. Herdr Desktop App UI Specification

### 8.1 Footer Settings Modal (`herdr/mods/usage-bar/main.js`)
Upgrade `renderSettingsDialog()` to a **3-tab modal** with a segmented tab switcher in the header:

1. **Tab 1: `Accounts`**
   - Keeps existing functionality: `+ Add AGY`, `+ Add Codex`, `↑ Import OAuth`, per-account Proxy picker, `Usage` & `Herdr` checkboxes, inline `Sign in`, 2-click `Delete`, live quota/error badges.
   - Displays automatic `plan_type` badge for Codex accounts when known.
   - **No manual tier selector for AGY.**
2. **Tab 2: `Proxy Pools`**
   - Moves existing `renderProxyPoolsSection()` into its own clean tab (add SOCKS5, 4-color health indicator, `Check all` / per-proxy check, remove).
3. **Tab 3: `Profiles`**
   - **Top card — Global Orchestration Defaults:**
     - `Account strategy:` `[ Smallest first | Largest first ]`
     - `Default network:` `[ Host | Isolated (pasta) | Offline ]`
     - `Default sandbox proxy:` dropdown/picker `[ Same as account | Direct | <proxies...> ]`
   - **Header actions:** `+ Add AGY profile`, `+ Add Codex profile` (inline form or mini-modal: `name` + `description`).
   - **Profile rows** (grouped `AGY`, then `CODEX`):
     - `Enabled` checkbox (global availability for Spaces using defaults)
     - Profile name, harness badge, editable description
     - **Account picker** (dropdown of authorized accounts of that harness, defaulting to first available) + **`Open in tab`** button:
       - Executes `run("tab.new", { name: "<HARNESS> · <profile>", folder: activeSpaceFolder || home(), argv: [poolBin(), "run", "--edit-profile", "--profile", "<h>/<name>", "--account", "<selected-acc>"], focus: true })`
       - Closes or keeps Settings dialog cleanly so user immediately lands in the live interactive sandbox tab.
     - **`Folder`** button: opens `~/.config/herdr-pool/harnesses/<h>/<name>` (`xdg-open`, or shift-click / secondary action to open terminal tab).
     - **`Delete`** button (2-click confirmation).

### 8.2 Per-Space Policy Button (`herdr/mods/pool-side/`)
- Create a dedicated mod `herdr/mods/pool-side/` inside this repository (adapted from Herdr's shipped `sheet-side`, symlinked by `scripts/install-herdr.sh` into `~/.config/herdr-app/mods/pool-side` and referenced in `herdr/layouts/main-usage.json` in place of `sheet-side`) so **Herdr app updates never overwrite our changes**.
- In `spaces.js` -> `row({ w, i, g, tree }, ...)`:
  - Render a subtle `⚙` icon button on the right side of the row **ONLY when `!tree`** (main Spaces only, NEVER nested worktrees).
  - Show a tiny accent dot on the `⚙` icon when the Space has custom overrides (different from global defaults).
  - Clicking `⚙` calls `cx.stop_propagation()` and opens an overlay dialog (`mod: "usage-bar", props: { view: "space-policy", space: { id: w.id, name: w.name, folder: resolvedFolder } }`).
  - Resolve the automatic folder from the first terminal reporting a working directory in the selected Space's own tabs. This matches the sidebar's project location. Use the creation folder only if there is no live directory. Opening the dialog takes a snapshot of that path for the edit.
  - Use the same automatic folder for launch and worker history. A saved per-ID folder takes precedence. Selecting another tab can change the launch `--cwd` while the first terminal continues to determine `--space`. Never save a detected path as an override.
- **Space Policy Dialog (`view: "space-policy"` in `usage-bar`):**
  - Reads the active machine’s `herdr-pool space get <folder> --space-id=<id>` and confirms the returned ID before allowing edits.
  - Shows the effective folder, accepts absolute paths on the selected machine and provides a native local folder picker. Saving applies the new folder on the next launch of the orchestrating harness.
  - Controls:
    1. `Account strategy`: `Default (<global>)` | `Smallest first` | `Largest first`
    2. `Sandbox network`: `Default (<global>)` | `Host` | `Isolated (pasta)` | `Offline`
    3. `Sandbox proxy`: `Default (<global>)` | `Same as account` | `Direct` | `<Proxy from pool>`
    4. `Allowed Profiles`: checkbox `Use global defaults` (when unchecked -> checkboxes for every profile with description)
    5. `Allowed Accounts`: checkbox `Use global defaults` (when unchecked -> checkboxes for every account with harness badge & live quota preview)

---

## 9. Orchestrator Skill & `hc` Integration

The desktop and headless installers use `scripts/install-orchestrator-skill.sh`
to publish `skills/herdr-pool-orchestrator/SKILL.md` to
`$HERDR_POOL_CONFIG_DIR/orchestrator-skill/SKILL.md` (by default
`~/.config/herdr-pool/orchestrator-skill/SKILL.md`). Each system profile
links to that same directory. The compatibility link at the configuration
root stays inside Pool. Worker profiles do not receive the built-in skill.

Pool mounts the installed directory read-only in each orchestrator. Publishing
a version atomically replaces the file inside that directory, so running
sandboxes see the new version on their next read. The source checkout needs
no extra mount in other Spaces.

The [orchestrator skill](../skills/herdr-pool-orchestrator/SKILL.md) contains
the current Space routing, `hc` worker lifecycle and quota failover procedures.
See [Updating the orchestrator skill](../README.md#updating-the-orchestrator-skill)
to publish a change across profiles.

---

## 10. Consolidated Corner-Case Matrix

| # | Corner Case | Root Cause | Mandated Solution |
|---|---|---|---|
| 1 | **Herdr worktrees invisible or broken git inside `bwrap`** | Herdr puts worktrees in `~/.herdr/worktrees/<repo>/<branch>` (hidden by `--tmpfs $HOME`), and `.git` inside a worktree points back to `<main-repo>/.git`. | `herdr-pool run` resolves `git --git-common-dir` + reads `worktrees.directory` from `~/.config/herdr-app/settings.json` and auto-binds both `<main-repo>` and `<worktrees-dir>/<repo-name>` `rw`. |
| 2 | **`EBUSY` on OAuth refresh or `--edit-profile` config save** | `rename(tmp, target)` over a single-file Linux bind-mount returns `EBUSY`. | Never single-file bind writable files (`auth.json`, `antigravity-oauth-token`, `settings.json`, `config.toml`). Copy into writable `<session>/state/` and sync back under `flock` on change/exit. Mount directories (`config/`, `skills/`) directly `rw` in `--edit-profile` and `ro` in agent mode. |
| 3 | **Concurrent `--account auto` launches** | Several workers can see identical quota snapshots. | Pool serializes account selection and publishes a locked lease for each launch. Free accounts have priority. |
| 4 | **SQLite locks & daemon collisions between parallel agents** | `agy` (`conversation_summaries.db`, `daemon/`) and `codex` (`state_5.sqlite`, `logs_2.sqlite`, `app-server-daemon/`) lock files in their config dirs. | Every launch gets a unique `<session>/state/` directory mounted as its writable CLI state dir; `codex` always runs with `--no-daemon`. |
| 5 | **Host binaries & MCP servers living under `$HOME`** | `agy` lives at `~/.local/bin/agy`; dev tools (`go`, `cargo`, `nvm`, `uv`, `mise`) and custom MCP servers often live in `~`. | Explicitly `--ro-bind-try` `agy` binary + standard user toolchain dirs + configurable `extra_ro_paths` (global, space, and profile levels). |
| 6 | **Two Spaces share a directory** | Their account rules and history can differ. | Use the Herdr Space ID on each machine. Only adopt the legacy folder policy on explicit request. |
| 7 | **Herdr updates overwrite customized sidebar** | Herdr overwrites `~/.config/herdr-app/mods/sheet-side` on app update. | Ship custom `herdr/mods/pool-side/` in this repo and point `main-usage.json` to `pool-side`. |
| 8 | **Worker spawns rogue subagents or messes with Herdr UI** | Inheriting `HC_SOCKET` / `herdr-app.sock` allows workers to call `hc` / `herdr-app`. | Never mount Herdr sockets into `bwrap` and strip `HC_SOCKET`/`HC_SESSION`/`HERDR_APP_HOME` from sandbox env. |
| 9 | **Zombie MCP servers / dev servers after `hc kill`** | Detached child processes survive parent shell exit. | `bwrap --unshare-pid --die-with-parent` kills the entire PID namespace immediately on exit. |
| 10 | **Split-proxy inside `isolated` network mode** | Isolated netns cannot reach host `127.0.0.1`. | Launch via `/usr/sbin/pasta --config-net --map-host-loopback 169.254.1.2` and point sandbox proxy env to `169.254.1.2:<ephemeral-port>`. |
| 11 | **Cross-account `resume` rejected by provider** | Server-side conversation IDs or encrypted reasoning bound to old account. | 3-tier failover: try `--resume` first, fall back to `herdr-pool handoff` (transcript + `git diff`) on same harness, then cross-harness (`AGY <-> Codex`). |
| 12 | **Policy weakening via CLI flags** | An orchestrator could pass `--net host` on an `isolated` Space. | `herdr-pool run` enforces monotonicity: CLI flags can only restrict, never loosen resolved Space policy. |

---

## 11. Phased Implementation Plan

Execute in order; each phase should leave the repo compiling and passing unit tests before moving to the next:

### Phase 1 — Core Registry, Profiles, Space Policies & Selection Engine (`cmd/herdr-pool/`)
- [ ] Split `cmd/herdr-pool/` cleanly into focused files:
  - `harnesses.go` (harness spec registry interface — see [ADDING_NEW_HARNESS.md](./ADDING_NEW_HARNESS.md))
  - `profiles.go` (`profile list/add/set/remove/path`, directory scaffolding)
  - `spaces.go` (`space list/get/set/reset`, canonical git-repo resolution, `config get/set`)
  - `leases.go` (account lease publication, pruning and counting)
  - `picker.go` (`available`, updated `pick` with `smallest_first` / `largest_first`, Codex `plan_type`, AGY pure-quota, leases, exclusions)
- [ ] Unit tests for sorting strategies (`smallest_first` vs `largest_first` for both AGY and Codex), lease tie-breaking, Space inheritance & canonical repo key resolution.

### Phase 2 — Split-Proxy Router, `bwrap` Sandbox & Session/Handoff (`cmd/herdr-pool/`)
- [ ] `splitproxy.go`: pure-Go HTTP CONNECT + SOCKS5h router with domain-suffix routing & upstream SOCKS5 dialer + unit tests.
- [ ] `sandbox.go`: `bwrap` argument builder, auto-discovery of Herdr `worktrees.directory` + git common dir, `pasta` wrapper for `isolated` mode, `offline` mode, OAuth copy-in & `flock` sync-back, `--edit-profile` sync-back, signal forwarding & lease cleanup.
- [ ] `handoff.go`: `sessions` listing and `handoff <run-id>` generator (reads `meta.json`, harness transcript/artifacts, `git status`, `git diff --stat`).
- [ ] Manual smoke tests on host: launch `agy` and `codex` in `bwrap` (`host` & `isolated`), verify `git worktree` works, verify `~` & other vaults are invisible, verify `--edit-profile` saves skills/MCP without leaking OAuth, verify split-proxy routes harness vs general traffic correctly.

### Phase 3 — Herdr App UI (`herdr/mods/usage-bar/`, `herdr/mods/pool-side/`, `herdr/layouts/main-usage.json`)
- [ ] Refactor `usage-bar/main.js` Settings modal into 3 header tabs: **Accounts | Proxy Pools | Profiles**, adding global defaults + profile CRUD + `Open in tab` + `Folder`.
- [ ] Add `view: "space-policy"` dialog in `usage-bar/main.js`.
- [ ] Create `herdr/mods/pool-side/` (adapted from `sheet-side`) adding the `⚙` policy button on main Spaces (`!tree`) only.
- [ ] Update `herdr/layouts/main-usage.json` and `scripts/install-herdr.sh` (including `herdr-app check` validation for both mods).

### Phase 4 — Orchestrator Skill & End-to-End Verification
- [ ] Write `skills/herdr-pool-orchestrator/SKILL.md` and wire installation / optional `herdr-pool sync-templates`.
- [ ] End-to-end test: orchestrator spawns 2 parallel workers in 2 worktrees of the same Space with different profiles & accounts, verify isolation, verify Space policy enforcement, and test live `--resume` + `handoff` failover (same-harness & `AGY <-> Codex`).
