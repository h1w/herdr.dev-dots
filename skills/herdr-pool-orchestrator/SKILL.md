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

## 1. Select Profile & Model (JEV Smart Router vs Manual Sanitized Catalog)

Before spawning any worker in a Space or git worktree, ask `herdr-pool` to select or inspect what is allowed in this Space:

```sh
herdr-pool select --cwd /path/to/space-or-worktree --task "Concise description of the task to delegate"
```

- **When `jev_auto_select` is enabled for this Space (default ON)**:
  - `herdr-pool select` queries **TypeSafe JEV** strictly using the task description and the Space's sanitized catalog (`models_by_harness` + `profiles_by_harness` only — zero configs, zero credentials/proxies).
  - It returns `{ "mode": "jev", "profile": "<harness>/<name>", "harness": "<h>", "model": "<model-id>", "free": true|false, "effort": "<level>", ... }` (`effort` is included when the model supports selectable reasoning effort levels).
  - Pass the selected `--profile`, `--model`, and optional `--effort` directly to `herdr-pool run`, **or** use one-step `herdr-pool run --auto --autonomous --cwd /path/to/worktree --task "..."` (which runs JEV selection automatically before launching).
- **When `jev_auto_select` is disabled for this Space (`mode: "manual"`)** (or when inspecting directly via `herdr-pool available --cwd /path/to/space-or-worktree`):
  - `herdr-pool available` returns **only** the strictly sanitized catalog for harnesses that currently have both allowed profiles and usable (enabled + quota-healthy or free) accounts:
    - `jev_auto_select`: whether JEV auto-routing is enabled in this Space (`true`/`false`).
    - `models_by_harness`: `{ "<harness>": [ { "id": "<model-id>", "free": true|false, "reasoning_levels": ["low", "medium", "high", ...] }, ... ] }` — exact usable model IDs, whether each model is paid or free, and optional supported reasoning effort levels (AGY encodes reasoning effort directly in the model ID; Codex and OpenCode expose `reasoning_levels` when supported).
    - `profiles_by_harness`: `{ "<harness>": [ { "id": "<harness>/<name>", "name": "...", "system_prompt": "...", "skills": [...], "mcp_servers": [...] }, ... ] }` — each harness's allowed profiles with their system prompt, installed skill names, and MCP server names (no raw configs, no paths, no proxies/credentials).
    - `earliest_reset_time`: only present when 0 harnesses have available models/accounts, so you can report `blocked` cleanly.
  - Pick an exact `profile` (`<harness>/<name>`), `model` (`<id>`), and optional `--effort <level>` (from that model's `reasoning_levels`, if present) from the **same** harness in `profiles_by_harness` / `models_by_harness`.

You can also check `hc templates` to see synced `pool-<harness>-<profile>` templates.

### Standard Role-Based Profile Matrix (when present)
- `<h>/architect`: Architecture, ADR/contracts, worktree decomposition (read-focused, no code edits).
- `<h>/systems-dev`: Rust, Go, C++ backend, CLI, TUI, and desktop implementation.
- `<h>/frontend-dev`: ReactJS, TypeScript, CSS, web UI, and Herdr mods (with Playwright live verification).
- `<h>/qa-tester`: Unit/integration/race/sanitizer/PTY/E2E testing and bug reproduction.
- `<h>/reviewer`: Cross-model code review (e.g. `codex/reviewer` reviewing `agy` work, or vice versa).
- `<h>/re-cpp`: Large C++ reverse engineering with REA MCP (enable per Space via `pool-side` ⚙ when needed).

---

## 2. Supported Harnesses & Models

| Harness ID | CLI | Auth / Quotas | Default Model Source | `--autonomous` Flag / Env |
|---|---|---|---|---|
| `agy` | `agy` | Google OAuth (`code`), 5h/weekly Gemini + 3P | `settings.json` (`model`) | `--dangerously-skip-permissions` |
| `codex` | `codex` | ChatGPT OAuth (`callback_url`), 5h/weekly + plan tier | `config.toml` (`model`) | `--dangerously-bypass-approvals-and-sandbox` (`--no-daemon`) |
| `zcode` | `zcode` | Z.AI GLM Coding Plan API key (`api_key`), 5h/weekly + MCP + `lite`/`pro`/`max` tier | `provider_config.json` / `config.json` (`model.main`) | `--mode yolo` (HTTP CONNECT proxy bridge auto-enabled) |
| `opencode` | `opencode` | OpenCode Go / Zen API key or BYOK `auth.json`, 5h/weekly/monthly (Go) + Zen Free models | `opencode.json` (`model`) | `--standalone --auto` + `OPENCODE_PERMISSION={"*":"allow"}` |
| `kimi` | `kimi` | Kimi Code OAuth Device Flow (`device_code`) or `sk-kimi-...`, 5h/weekly + membership tier | `config.toml` (`default_model`) | `--auto` (file-backed OAuth forced inside `bwrap`) |

- **JEV one-step auto-selection (`--auto`) — recommended when `jev_auto_select: true`**:
  ```sh
  herdr-pool run --auto --account auto --autonomous --cwd /path --task "..."
  ```
- **Model-driven cross-harness routing (`--role` + `--model`)** or **explicit `--profile` + `--model` + optional `--effort`** (from `herdr-pool select` or `herdr-pool available`):
  ```sh
  herdr-pool run --profile agy/systems-dev --model gemini-4-neon-high --account auto --autonomous --cwd /path --task "..."
  herdr-pool run --profile codex/reviewer --model gpt-6.2-sol --effort high --account auto --autonomous --cwd /path --task "..."
  herdr-pool run --profile zcode/systems-dev --model glm-5.4 --account auto --autonomous --cwd /path --task "..."
  herdr-pool run --profile opencode/systems-dev --model opencode/deepseek-v4.1-flash-free --effort high --account auto --autonomous --cwd /path --task "..."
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

### Option A — JEV auto-selected or explicit `herdr-pool run` (recommended)
```sh
# One-step JEV auto-routing (when jev_auto_select is enabled for this Space):
hc run --bg --name worker-api --cwd /path/to/worktree-1 -- \
  herdr-pool run --auto --account auto --autonomous \
  --cwd /path/to/worktree-1 \
  --task "Implement endpoint X in src/api.go only. Do not touch unrelated files or spawn subagents. Print a concise summary when done."

# Or explicit profile + model (from `herdr-pool select` or manual `herdr-pool available`):
hc run --bg --name worker-review --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile codex/reviewer --model gpt-6.2-sol --account auto --autonomous \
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
If `herdr-pool available --cwd /path/to/worktree-1 --exclude-account <exhausted-account-id>` shows no remaining models for the original harness:
1. Generate `HANDOFF="$(herdr-pool handoff <run-id> --format markdown)"`.
2. Re-run `herdr-pool select --cwd /path/to/worktree-1 --exclude-account <exhausted-account-id> --task "$HANDOFF"` (or inspect `models_by_harness` & `profiles_by_harness` if `mode == "manual"`) and launch the chosen alternate harness profile + model in the **same worktree** with `--autonomous --exclude-account <exhausted-account-id> --task "$HANDOFF"`.
3. If `models_by_harness` is empty across all harnesses, stop cleanly and report `blocked` to the user along with `earliest_reset_time`.
