---
name: herdr-pool-orchestrator
description: Orchestrate isolated sandboxed AI agents (AGY, Codex, ZCode/Z.AI GLM, OpenCode, Kimi Code) inside Herdr using hc (herdr-core) and herdr-pool. Activate whenever delegating tasks, auditing/reviewing in parallel, spawning background coding/review workers, running slow builds/tests via hc, selecting agent profiles or models, or handling quota failover/handoff in a Herdr Space or worktree.
---

# Herdr Pool Sandboxed Orchestration

This skill combines the essential operational rules of Herdr's official `hc --skill` (herdr-core) with our `herdr-pool` Bubblewrap (`bwrap`) sandbox policy layer.

- **Official manuals for advanced/edge cases**:
  - Run `hc --skill` when you need remote SSH/WSL machine commands (`hc machine ls`, `hc run/exec/file --on <machine>`), `hc put`, `hc keep`, or core/recovery internals.
  - Run `herdr-app --skill` ONLY when the user asks to change what is visible on screen (new spaces, tabs, splits, focus, layouts, or mods). Background workers stay hidden in `hc`.
- **Precedence**: wherever `hc --skill` shows bare CLIs (`claude`, `codex`, `pi`, etc.) or children calling `hc send $HC_TERMINAL_ID`, **the sandbox overrides below ALWAYS win**.

---

## Core Overrides Over Official `hc --skill`

1. **Never spawn bare worker CLIs.** Always launch Herdr workers via `~/.local/bin/herdr-pool run` (or synced `pool-*` `hc` templates) so every worker runs inside an isolated `bwrap` sandbox with Space policy enforcement, account quota selection, active leases, and per-profile/account proxy routing.
2. **Never instruct sandboxed workers to call `hc send $HC_TERMINAL_ID`.** Inside `bwrap`, `HC_SOCKET`, `HC_SESSION`, `~/.ssh`, other account vaults, and `herdr-pool` are intentionally hidden/stripped so workers cannot touch the host or spawn rogue sub-agents.
   - Instead, monitor workers from the orchestrator with `hc wait --children all` (or `--children any`) and collect output via `hc read --lines 100 <name>` or by asking the worker to write a report file inside its worktree and print a concise final summary.
3. **Never pass `--edit-profile` for autonomous workers.** That flag mounts profile configs read-write for interactive setup only. Pass `--autonomous` for background workers so they do not block on approval prompts inside `bwrap`.
4. **Prefer `herdr-pool` workers for Space-managed delegation.** When delegating coding, review, QA, RE, or cross-model tasks under Herdr, use `hc run --bg ... herdr-pool run` (respecting Space `allowed_profiles` and `allowed_accounts`). Built-in harness subagents remain available when appropriate (e.g., quick local read-only lookups), as long as Herdr worker delegation still follows this skill.

---

## 1. Discover Allowed Profiles, Accounts, Free Models & Quotas First

Before spawning any worker in a Space or git worktree, always inspect what the Space policy allows:

```sh
herdr-pool available --cwd /path/to/space-or-worktree
```

Key fields in the JSON output:
- `policy`: resolved `account_strategy` (`smallest_first` or `largest_first`), `network_mode` (`host`, `isolated`, `offline`), `keep_free_model_accounts` (`true`/`false`), `effective_profile_proxies`, `allowed_profiles`, `allowed_accounts`.
- `allowed_profiles`: profiles permitted in this Space (`id`, `harness`, `system_prompt`, `default_model`, `reasoning_effort`).
- `models_by_harness`: **live usable models right now per harness** (`paid` and `free` lists, already filtered by Space policy and live quota pools — including AGY's separate Gemini vs 3P Claude pools and OpenCode Zen Free vs Go). Always pick exact model IDs from here instead of guessing!
- `accounts_by_harness`: eligible accounts ranked in exact selection order, each with `available_models`, `free_models`, and `free_models_only`:
  - Paid accounts with remaining quota always rank ahead of `free_models_only` accounts, preferring `active_leases: 0`.
  - **`free_models_only: true` + `free_models: [...]`**: when `policy.keep_free_model_accounts` is `true` and an account's paid quota is exhausted (e.g. `opencode-1` with `monthly_pct: 0`), `herdr-pool` **keeps** the account eligible if it still exposes free models (e.g. `opencode/big-pickle`, `opencode/deepseek-v4.1-flash-free`).
  - When `herdr-pool run` selects a `free_models_only` account and you omit `--model`, it automatically picks a free model; you can also explicitly pick any ID from `free_models` via `--model <id>`.
- Optional cross-harness dry-run filter:
  ```sh
  herdr-pool available --cwd /path/to/space --role systems-dev --model claude-opus-5-5-high
  herdr-pool pick --cwd /path/to/space --role reviewer --model gpt-6.2-sol
  ```
- `exhausted_by_harness`: accounts excluded due to low quota (with `reset_time`) or offline status.
- `earliest_reset_time`: earliest quota reset timestamp across exhausted buckets.
- `workspace`: canonical `space_key`, `main_repo`, and `worktrees_dir` (`~/.herdr/worktrees/<repo>`).

You can also check `hc templates` to see synced `pool-<harness>-<profile>` templates.

### Standard Role-Based Profile Matrix (when present)
- `<h>/architect`: Architecture, ADR/contracts, worktree decomposition (read-focused, no code edits).
- `<h>/systems-dev`: Rust, Go, C++ backend, CLI, TUI, and desktop implementation.
- `<h>/frontend-dev`: ReactJS, TypeScript, CSS, web UI, and Herdr mods (with Playwright live verification).
- `<h>/qa-tester`: Unit/integration/race/sanitizer/PTY/E2E testing and bug reproduction.
- `<h>/reviewer`: Cross-model code review (e.g. `codex/reviewer` reviewing `agy` work, or vice versa).
- `<h>/re-cpp`: Large C++ reverse engineering with REA MCP (enable per Space via `pool-side` ⚙ when needed).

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
| `zcode` | `zcode` | Z.AI GLM Coding Plan API key (`api_key`), 5h/weekly + MCP + `lite`/`pro`/`max` tier | `provider_config.json` / `config.json` (`model.main`) | `--mode yolo` (HTTP CONNECT proxy bridge auto-enabled) |
| `opencode` | `opencode` | OpenCode Go / Zen API key or BYOK `auth.json`, 5h/weekly/monthly (Go) + Zen Free models | `opencode.json` (`model`) | `--standalone --auto` + `OPENCODE_PERMISSION={"*":"allow"}` |
| `kimi` | `kimi` | Kimi Code OAuth Device Flow (`device_code`) or `sk-kimi-...`, 5h/weekly + membership tier | `config.toml` (`default_model`) | `--auto` (file-backed OAuth forced inside `bwrap`) |

- By default, `herdr-pool run` uses the profile's configured `default_model` (or auto-selects a free model if the chosen account is `free_models_only`).
- **Model-driven cross-harness routing (`--role` + `--model`) — recommended**: pass `--role <name>` and `--model <id>` (from `models_by_harness` in `herdr-pool available`) and let `herdr-pool` automatically choose the best allowed harness + account according to Space quota strategy (including AGY's separate Gemini vs 3P Claude quota pools and free-model fallback):
  ```sh
  herdr-pool run --role systems-dev --model gpt-6.2-sol --account auto --autonomous --cwd /path --task "..."
  herdr-pool run --role reviewer --model claude-opus-5-5-high --account auto --autonomous --cwd /path --task "..."
  herdr-pool run --role systems-dev --model glm-5.4 --account auto --autonomous --cwd /path --task "..."
  herdr-pool run --role systems-dev --model opencode/big-pickle --account auto --autonomous --cwd /path --task "..."
  ```
- Or pin an explicit profile with `--profile <harness>/<name>` and optional `--model <model-id>`:
  ```sh
  herdr-pool run --profile agy/systems-dev --account auto --autonomous --model gemini-4-neon-high ...
  herdr-pool run --profile codex/reviewer --account auto --autonomous --model gpt-6.2-sol ...
  herdr-pool run --profile zcode/systems-dev --account auto --autonomous --model glm-5.4 ...
  herdr-pool run --profile opencode/systems-dev --account auto --autonomous --model opencode/big-pickle ...
  ```
- Any extra harness-specific flags (e.g. `--effort high`) can be forwarded after `--`.

---

## 3. Spawn & Orchestrate Sandboxed Workers via `hc`

Use a dedicated git worktree per parallel editing worker (under `workspace.worktrees_dir`, e.g. `git worktree add ~/.herdr/worktrees/<repo>/<branch> -b <branch>`). `herdr-pool run` automatically mounts both the main Space repo and its worktrees directory read-write and pre-trusts the worktree path inside the sandbox.

### Launch Rules (from `hc --skill` + `herdr-pool`)
- Always pass `--bg`, an explicit `--name`, and a clear, bounded scope in `--task` (including "Do not spawn subagents").
- Keep agents interactive (never one-shot print modes) so they remain watchable and steerable with `hc send`.
- Put the first task directly in the launch command (`--task "..."` or template argument) so it is not dropped during startup.
- For template launches, inspect `first_message.sent` (`hc get <name>`): if `false`, run `hc read <name>` first (e.g. a trust dialog may need `hc keys <name> down enter`), never blindly resend.

### Option A — Model-routed or explicit `herdr-pool run` (recommended for `--role`/`--model`, `--net`, `--exclude-account`, `--resume`)
```sh
# Route automatically to whichever allowed harness/account has the requested model & best quota:
hc run --bg --name worker-api --cwd /path/to/worktree-1 -- \
  herdr-pool run --role systems-dev --model gpt-6.2-sol --account auto --autonomous \
  --cwd /path/to/worktree-1 \
  --task "Implement endpoint X in src/api.go only. Do not touch unrelated files or spawn subagents. Print a concise summary when done."

# Or pin a specific harness profile:
hc run --bg --name worker-review --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile opencode/reviewer --account auto --autonomous \
  --cwd /path/to/worktree-1 \
  --task "Review git diff in src/api.go only. Read-only. Print concise findings when done."
```

### Option B — Synced `hc` template (`pool-<harness>-<profile>`)
```sh
hc run --bg --name worker-api --cwd /path/to/worktree-1 \
  pool-opencode-systems-dev "Implement endpoint X in src/api.go only. Do not spawn subagents. Print a concise summary when done."
```

### Waiting, Reading, Steering & Slow Commands (`hc --skill` Essentials)
- **Never `sleep` or poll.** Use `hc wait`:
  ```sh
  hc wait --children all             # wait until all spawned workers stop working or exit
  hc wait --children any             # wait for the next worker to finish, block, or error
  hc wait worker-api                 # wait for one specific terminal
  hc wait web --output "listening"   # wait until output printed AFTER wait starts matches
  ```
- **One `hc wait` per tool call** — no shell loops, no `seq`, no grepping its output to wait again inside the same command.
  - `reason: timeout` (180s default) is a normal check-in, NOT a failure: end the tool call and start a new `hc wait`.
  - `reason: message` means end the tool call to receive the incoming `<hc from="...">` message.
- **Inspect status & output**:
  ```sh
  hc ls                              # all live terminals (includes user's other terminals!)
  hc get worker-api                  # OSC 7501 status: idle | working | done | blocked | error
  hc read --lines 120 worker-api     # screen + scrollback (--lines 0 for visible screen only)
  hc send --wait worker-api "Fix the failing test in src/api_test.go"
  hc interrupt worker-api            # stop current turn without killing the process
  ```
  - Do not guess status from screen text; trust `hc get`.
  - `blocked` means a person is needed (permission/question): `hc read <name>` and ask the user; **never** use `hc send --force` to bypass permissions.
  - While status is `working`/`blocked`/`error`, `hc read` returns only the visible screen without scrolling.
- **Slow commands (builds, test suites, CI) — don't block yourself**:
  Run long commands in `hc` instead of your blocking shell tool so you stay reachable while workers run:
  ```sh
  hc run --bg --rm --no-notify --name build --cwd /path/to/repo -- cmake --build --preset default
  hc wait build
  ```
- **Cleanup & safety**:
  - Kill and remove ONLY terminals YOU started once verified: `hc kill worker-api && hc rm worker-api`.
  - Child terminals automatically end when you exit unless started with `--outlive-parent`.
  - Never run `hc server stop` or `hc server restart` unless the user explicitly asks.
- **Inspect sandbox sessions & `run_id`s**:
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
  herdr-pool run --profile agy/systems-dev --account auto --autonomous \
  --session-id <run-id> --resume --exclude-account <exhausted-account-id> \
  --cwd /path/to/worktree-1 \
  --task "Continue the task from where the previous turn stopped."
```

### Tier 2 — Same Harness, Next Account or Free-Model Fallback (`handoff`)
If the provider rejects cross-account `--resume` (or if the remaining account is `free_models_only` and needs a free `--model`), generate a compact handoff packet and start a fresh session:

```sh
HANDOFF="$(herdr-pool handoff <run-id> --format markdown)"
hc run --bg --name worker-api-3 --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile opencode/systems-dev --account auto --autonomous \
  --exclude-account <exhausted-account-id> \
  --cwd /path/to/worktree-1 \
  --task "$HANDOFF"
```

### Tier 3 — Cross-Harness Failover (`AGY / Codex / ZCode / OpenCode / Kimi` + `handoff`)
If `herdr-pool available --cwd /path/to/worktree-1` shows **0 eligible accounts** left for the original harness:
1. Check `allowed_profiles` and `accounts_by_harness` for another harness allowed by this Space policy with remaining quota (or eligible `free_models_only` accounts).
2. Generate `HANDOFF="$(herdr-pool handoff <run-id> --format markdown)"` and launch an allowed profile of that alternate harness in the **same worktree** with `--autonomous --task "$HANDOFF"`.
3. If **no** allowed accounts remain across any allowed harness in this Space, stop cleanly and report `blocked` to the user along with `earliest_reset_time` from `herdr-pool available`.
