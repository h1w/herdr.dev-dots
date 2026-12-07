---
name: herdr-pool-orchestrator
description: Orchestrate isolated sandboxed AI agents (AGY, Codex, ZCode/Z.AI GLM, OpenCode, Kimi Code) inside Herdr using hc (herdr-core) and herdr-pool. Activate whenever delegating tasks, spawning background coding/review workers, using hc run/templates, selecting agent profiles or models, or handling quota failover/handoff in a Herdr Space or worktree.
---

# Herdr Pool Sandboxed Orchestration

This skill extends the official `hc --skill` (herdr-core) and `herdr-app --skill` manuals for our `herdr-pool` Bubblewrap (`bwrap`) sandbox infrastructure.
- For general terminal lifecycle (`hc ls`, `hc get`, `hc wait`, `hc read`, `hc send`, `hc interrupt`, `hc kill`, `hc rm`) read `hc --skill` when needed.
- For window/layout/space control read `herdr-app --skill` when needed.
- **Whenever delegating work to AI agents**, follow the rules below instead of spawning bare `agy`, `codex`, `zcode`, `opencode`, `kimi`, or `claude`.

## Core Overrides Over Official `hc --skill`

1. **Never spawn bare worker CLIs.** Always launch workers via `~/.local/bin/herdr-pool run` (or synced `pool-*` `hc` templates) so every worker runs inside an isolated `bwrap` sandbox with Space policy enforcement, account quota selection, active leases, and per-profile/account proxy routing.
2. **Never instruct sandboxed workers to call `hc send $HC_TERMINAL_ID`.** Inside `bwrap`, `HC_SOCKET`, `HC_SESSION`, `~/.ssh`, other account vaults, and `herdr-pool` are intentionally hidden/stripped so workers cannot touch the host or spawn rogue sub-agents.
   - Instead, monitor workers from the orchestrator with `hc wait --children all` (or `--children any`) and read results with `hc read --lines 100 <name>`, or ask the worker to write detailed output to a file inside its worktree and print a short final summary.
3. **Never pass `--edit-profile` for autonomous workers.** That flag mounts profile configs read-write and is strictly for interactive operator setup. Pass `--autonomous` for autonomous background workers so they run without blocking on tool-approval prompts inside `bwrap`.

---

## 1. Discover Allowed Profiles, Models & Quotas First

Before spawning any worker in a Space or git worktree, always inspect what the Space policy allows:

```sh
herdr-pool available --cwd /path/to/space-or-worktree
```

Key fields in the JSON output:
- `policy`: resolved `account_strategy` (`smallest_first` or `largest_first`), `network_mode` (`host`, `isolated`, `offline`), `effective_profile_proxies`, `allowed_profiles`, `allowed_accounts`.
- `allowed_profiles`: profiles permitted in this Space. Each entry includes:
  - `id` (e.g. `agy/task-agent`, `codex/reviewer`, `zcode/glm`, `opencode/dev`, `kimi/coder`)
  - `harness` (`agy`, `codex`, `zcode`, `opencode`, `kimi`)
  - `system_prompt` — the profile's system prompt (automatically injected inside the harness on launch; also use it to match the right profile to the subtask)
  - `default_model` & `reasoning_effort` — the model configured inside the profile (if set)
- `accounts_by_harness`: eligible accounts already ranked in exact selection order (preferring free accounts with `active_leases: 0` and live quota from Podman `usage-streamer` containers).
- `earliest_reset_time`: earliest quota reset timestamp if a harness is exhausted.
- `workspace`: canonical `space_key`, `main_repo`, and `worktrees_dir` (`~/.herdr/worktrees/<repo>`).

You can also check `hc templates` to see synced `pool-<harness>-<profile>` templates.

### Standard Role-Based Profile Matrix (when present)
- `<h>/architect`: Architecture, ADR/contracts, worktree decomposition (read-focused, no code edits).
- `<h>/systems-dev`: Rust, Go, C++ backend, CLI, TUI, and desktop implementation.
- `<h>/frontend-dev`: ReactJS, TypeScript, CSS, web UI, and Herdr mods (with Playwright live verification).
- `<h>/qa-tester`: Unit/integration/race/sanitizer/PTY/E2E testing and bug reproduction.
- `<h>/reviewer`: Cross-model code review (e.g. `codex/reviewer` reviewing `agy` work, or vice versa).
- `<h>/re-cpp`: Large C++ reverse engineering with REA MCP (disabled globally by default; enable per Space via `pool-side` ⚙).

To inspect a profile's installed MCP servers and skills:
```sh
herdr-pool profile inspect <harness/name>
```

---

## 2. Supported Harnesses & Models

| Harness ID | CLI | Auth / Quotas | Default Model Source | `--autonomous` Flag / Env |
|---|---|---|---|---|
| `agy` | `agy` | Google OAuth (`code`), 5h/weekly Gemini + 3P | `settings.json` (`model`) | `--dangerously-skip-permissions` |
| `codex` | `codex` | ChatGPT OAuth (`callback_url`), 5h/weekly + plan tier | `config.toml` (`model`) | `--dangerously-bypass-approvals-and-sandbox` (`--no-daemon`) |
| `zcode` | `zcode` | Z.AI GLM Coding Plan API key (`api_key`), 5h/weekly + MCP + `lite`/`pro`/`max` tier | `provider_config.json` / `config.json` (`model.main`) | `--mode yolo` (HTTP CONNECT proxy bridge auto-enabled; default on) |
| `opencode` | `opencode` | OpenCode Go / Zen API key or BYOK `auth.json` (`api_key`), 5h/weekly/monthly (Go) or BYOK | `opencode.json` (`model`) | `OPENCODE_PERMISSION={"*":"allow"}` |
| `kimi` | `kimi` | Kimi Code OAuth Device Flow (`device_code`) or `sk-kimi-...`, 5h/weekly + membership tier | `config.toml` (`default_model`) | `--auto` (file-backed OAuth forced inside `bwrap`) |

- By default, `herdr-pool run` uses whatever model is configured inside the profile (`default_model` in `herdr-pool available`).
- To override the model for a specific worker without editing the profile, pass `--model <model-id>`:
  ```sh
  herdr-pool run --profile agy/task-agent --account auto --autonomous --model gemini-4-neon-high ...
  herdr-pool run --profile codex/reviewer --account auto --autonomous --model gpt-5.3-codex ...
  herdr-pool run --profile zcode/glm --account auto --autonomous --model zai/GLM-5.3 ...
  herdr-pool run --profile opencode/dev --account auto --autonomous --model opencode-go/claude-sonnet-4-5 ...
  herdr-pool run --profile kimi/coder --account auto --autonomous --model kimi-k2.5 ...
  ```
- To list available models inside a sandboxed account (if you need an exact ID):
  ```sh
  herdr-pool run --profile agy/<profile> --cwd /path/to/space -- models
  herdr-pool run --profile opencode/<profile> --cwd /path/to/space -- models
  ```
- Any extra harness-specific flags (e.g. `--effort high`) can be forwarded after `--`.

---

## 3. Spawn Isolated Sandboxed Workers via `hc`

Use a dedicated git worktree per parallel editing worker (under `workspace.worktrees_dir`, e.g. `git worktree add ~/.herdr/worktrees/<repo>/<branch> -b <branch>`). `herdr-pool run` automatically mounts both the main Space repo and the repo's worktrees directory read-write and pre-trusts the worktree path inside the ephemeral sandbox config.

### Option A — Explicit `herdr-pool run` (recommended when passing `--model`, `--net`, `--exclude-account`, or `--resume`)

```sh
hc run --bg --name worker-api --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile agy/task-agent --account auto --autonomous \
  --cwd /path/to/worktree-1 \
  --task "Implement endpoint X in src/api.go only. Do not touch unrelated files. Print a concise summary when done."
```

### Option B — Synced `hc` template (`pool-<harness>-<profile>`)

```sh
hc run --bg --name worker-api --cwd /path/to/worktree-1 \
  pool-agy-task-agent "Implement endpoint X in src/api.go only. Print a concise summary when done."
```

(Check `first_message.sent` on template launches per `hc --skill`; if startup was slow, inspect `hc read <name>` before deciding whether to resend.)

### Monitoring, Reading & Cleanup

- Wait for workers without polling or `sleep` (one `hc wait` per tool call):
  ```sh
  hc wait --children all    # wait until all spawned workers stop working or exit
  hc wait --children any    # wait for the next worker to finish or block
  ```
- Inspect output when a worker finishes, blocks, or errors:
  ```sh
  hc get worker-api
  hc read --lines 120 worker-api
  ```
- Send follow-up turns interactively while the worker terminal is alive:
  ```sh
  hc send --wait worker-api "Fix the failing test in src/api_test.go"
  ```
- Clean up finished workers once you have verified their changes:
  ```sh
  hc kill worker-api && hc rm worker-api
  ```
- Inspect active/recent sandbox sessions and their `run_id`s:
  ```sh
  herdr-pool sessions --active
  herdr-pool sessions --limit 10
  ```
- Policy monotonicity: `--net` may only tighten Space policy (`host` -> `isolated` -> `offline`), never weaken it.

---

## 4. 3-Tier Quota Failover & Cross-Harness Handoff

If `hc wait` returns and `hc read <worker>` shows the worker hit a quota or rate limit (never interrupt mid-file-edit; wait until the turn stops or errors):

### Tier 1 — Same Harness, Next Account (`--resume`)
Look up the worker's `run_id` and `account_id` via `herdr-pool sessions`, then relaunch in the same `cwd` reusing `--session-id` with `--resume --exclude-account`:

```sh
hc run --bg --name worker-api-2 --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile agy/task-agent --account auto --autonomous \
  --session-id <run-id> --resume --exclude-account <exhausted-account-id> \
  --cwd /path/to/worktree-1 \
  --task "Continue the task from where the previous turn stopped."
```

### Tier 2 — Same Harness, Next Account (`handoff`)
If the provider rejects cross-account `--resume` (server-side session ID mismatch), generate a compact handoff packet (task + recent transcript/artifacts + `git status` + `git diff --stat`) and start a fresh session on the next account:

```sh
HANDOFF="$(herdr-pool handoff <run-id> --format markdown)"
hc run --bg --name worker-api-3 --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile agy/task-agent --account auto --autonomous \
  --exclude-account <exhausted-account-id> \
  --cwd /path/to/worktree-1 \
  --task "$HANDOFF"
```

### Tier 3 — Cross-Harness Failover (`AGY / Codex / ZCode / OpenCode / Kimi` + `handoff`)
If `herdr-pool available --cwd /path/to/worktree-1` shows **0 eligible accounts** left for the original harness:
1. Check `allowed_profiles` and `accounts_by_harness` for another harness allowed by this Space policy with remaining quota.
2. Generate `HANDOFF="$(herdr-pool handoff <run-id> --format markdown)"` and launch an allowed profile of that alternate harness in the **same worktree** with `--autonomous --task "$HANDOFF"`.
3. If **no** allowed accounts remain across any allowed harness in this Space, stop cleanly and report `blocked` to the user along with `earliest_reset_time` from `herdr-pool available`.
