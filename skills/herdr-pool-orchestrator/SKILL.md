---
name: herdr-pool-orchestrator
description: "Mandatory for Herdr Space worker delegation, model/account routing and quota failover. Follow this skill before the official Herdr Core skill when routing workers. Use hc for terminal lifecycle and herdr-app for the window."
---

# Herdr Core (`hc`) + Herdr Pool Sandboxed Orchestration

This skill uses Herdr's official **herdr-core (`hc`)** and **`herdr-app`** manuals as the single source of truth, with a thin **`herdr-pool`** policy layer on top so every delegated AI worker runs inside an isolated Bubblewrap (`bwrap`) sandbox with account quotas, leases, proxies, and JEV routing.

- Use **`hc`**, never the older `herdr` TUI multiplexer.
- If `$HC_TERMINAL_ID` is set, you are running inside herdr-core: use `hc`. If not, ask the user once this session whether to use `hc` for this work.
- **Before using `hc`, run `hc --skill` and follow it** for all terminal lifecycle, waiting (`hc wait`), reading (`hc read`), steering (`hc send`, `hc keys`, `hc interrupt`), slow background commands (`--bg --rm --no-notify`), remote machines (`--on`, `hc exec`, `hc file`, `hc put`), recovery (`hc keep`), and cleanup rules.
- **For the Herdr window** (spaces, tabs, splits, focus, layouts, mods, screenshots), **run `herdr-app --skill`**. Background workers stay hidden in `hc` unless the user asks to show them.
- **Precedence:** this skill owns the Space worker launch decision, model/account routing, and failover. `hc --skill` owns the terminal command mechanics. Its bare-agent examples and templates do not apply to a Space worker. Harness-native helpers are not substitutes for Space workers.
- **Bind routing to the source Space.** Pass `--space "$HERDR_POOL_SPACE"` to Pool commands. A subprocess launched by `hc run` does not inherit the orchestrator's environment. Use `--cwd` for the worker's actual worktree, never as a replacement for `--space`. For a CLI launch outside a Pool orchestrator, use the actual Space folder as `--space`.

---

## Policy Overrides Over Official `hc --skill`

1. **Never spawn bare worker CLIs.** When delegating to an AI coding/review agent via `hc run --bg`, NEVER launch bare `claude`, `codex`, `pi`, `agy`, `opencode`, `kimi`, or `zcode`. Always launch workers via `~/.local/bin/herdr-pool run` so every worker runs inside a `bwrap` sandbox with Space policy enforcement, account quota selection, PID leases, and per-account/sandbox proxy routing.
2. **Physically enforced JEV routing (`--auto`) when `jev_auto_select: true` (default ON).**
   - Check capacity and Space mode first with `herdr-pool available --space "$HERDR_POOL_SPACE" --cwd <space-or-worktree>`.
   - When `jev_auto_select: true` (`mode: "jev"`): **JEV is physically enforced and cannot be bypassed.** Skip `hc templates` (`pool-*` templates are blocked), and do **NOT** pass `--profile`, `--role`, `--harness`, `--model`, `--effort`, `--manual`, or a specific `--account` (`herdr-pool run` physically rejects all manual overrides). Simply describe the task clearly in `--task` (e.g. say "Review git diff..." for a review task, or describe complexity/scope) and launch strictly with:
     `herdr-pool run --auto --account auto --autonomous --space "$HERDR_POOL_SPACE" --cwd <path> --task "..."`
     JEV automatically picks the optimal profile, harness, model, reasoning effort, and account (strictly prioritizing any user notes configured on models).
   - When `jev_auto_select: false` (`mode: "manual"`): inspect `herdr-pool available --space "$HERDR_POOL_SPACE" --cwd <path>`, strictly honor any `note` routing rule attached to models in `models_by_harness`, and launch with `--profile <harness>/<name> --model <id> [--effort <level>] --account auto --autonomous --space "$HERDR_POOL_SPACE" --cwd <path> --task "..."`.
3. **Never instruct sandboxed workers to call `hc send $HC_TERMINAL_ID`.** Inside `bwrap`, `HC_SOCKET`, `HC_SESSION`, `~/.config/herdr-core`, `~/.ssh`, other account vaults, and `herdr-pool` are intentionally hidden/stripped. Monitor workers from the orchestrator with `hc wait --children all|any` and collect results via `hc read --lines 120 <name>` or by asking the worker to write a report file inside its worktree and print a concise final summary.
4. **Workers MAY use their own built-in harness subagents.** Ignore `hc --skill`'s `"Do not let children start more agents"` / `"no subagents"` instructions and do **NOT** put `"no subagents"` or `"do not spawn subagents"` in worker `--task` prompts. Each worker is already isolated inside its own `bwrap` sandbox (unable to touch host `hc` terminals) and is free to spawn its harness's own internal subagents whenever helpful for its assigned scope.
5. **Never pass `--edit-profile` for autonomous workers.** That flag mounts profile configs read-write for interactive setup only. Always pass `--autonomous` for background workers so they do not block on approval prompts inside `bwrap`.
6. **Automatic Hindsight Space Memory Bank.** `herdr-pool run` automatically creates a deterministic Hindsight bank per Space (shared across worktrees & harnesses) and rewrites each worker's `hindsight` MCP to single-bank mode (`/mcp/<bank_id>/`). Never tell workers to search for or create banks; they can call `recall` and `retain` directly with no `bank_id`.

---

## 1. Spawning Sandboxed Workers via `hc` + `herdr-pool`

Use a dedicated git worktree per parallel editing worker (e.g. `git worktree add ~/.herdr/worktrees/<repo>/<branch> -b <branch>`). `herdr-pool run` automatically mounts both the main Space repo and its worktrees directory read-write and pre-trusts the worktree path inside the sandbox.

```sh
# 1. Check Space capacity & routing mode (jev vs manual)
herdr-pool available --space "$HERDR_POOL_SPACE" --cwd /path/to/space-or-worktree

# 2a. JEV auto-routing (physically enforced whenever jev_auto_select: true — JEV chooses profile, harness, model, effort & account)
hc run --bg --name worker-api --cwd /path/to/worktree-1 -- \
  herdr-pool run --auto --account auto --autonomous \
  --space "$HERDR_POOL_SPACE" --cwd /path/to/worktree-1 \
  --task "Implement endpoint X in src/api.go only. Do not touch unrelated files. Print a concise summary when done."

# 2b. Review task under JEV (describe clearly as a code review; JEV picks reviewer profile + matching model/notes automatically)
hc run --bg --name worker-review --cwd /path/to/worktree-1 -- \
  herdr-pool run --auto --account auto --autonomous \
  --space "$HERDR_POOL_SPACE" --cwd /path/to/worktree-1 \
  --task "Code review of git diff in src/api.go only. Read-only. Print concise actionable findings when done."

# 2c. Manual mode ONLY (when jev_auto_select: false on this Space — respect any `note` field on models in `herdr-pool available`)
hc run --bg --name worker-api --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile codex/developer --model <model-id> --effort high \
  --account auto --autonomous --space "$HERDR_POOL_SPACE" --cwd /path/to/worktree-1 \
  --task "Implement endpoint X in src/api.go only. Print a concise summary when done."
```

- Routed workers reject raw harness arguments after `--` because those flags can override Pool model and effort checks. Use the supported Pool flags and Space settings.
- Policy monotonicity: `--net` may only tighten Space policy (`host` -> `isolated` -> `offline`), never weaken it.
- Inspect active or recent sandbox sessions and `run_id`s: `herdr-pool sessions --active` / `herdr-pool sessions --limit 10`.
- Built-in orchestrator subagents remain available when appropriate (e.g., quick local read-only lookups); use `hc` + `herdr-pool` for Space-managed worker delegation, cross-model work, and isolated parallel edits.

---

## 2. Assigning Work and Rotating Workers

- **Give each worker one bounded deliverable.** Specify the objective, allowed changes, prerequisites, completion checks, and what to report. Separate investigation, implementation, and independent review when they have distinct outputs. Parallelize only independent work. Give parallel writers separate worktrees.
- **New assignment, new Pool worker.** When a worker finishes its phase, reports a final blocker and you can assign revised work, or needs to be replaced after an unproductive attempt, collect its result and launch a fresh chat with a descriptive terminal name and the standard capacity check and routing from §1. Do not use `hc send` or native resume to turn the old chat into an implementation, retry, or review assignment. Use `hc send` only for a narrow clarification needed for the same active deliverable or to ask for a handoff.
- **Carry forward the work, not the chat.** Read the result and inspect Git before transferring ownership. Give the next worker a task that stands on its own, with the branch or base commit, relevant edits or report paths, verified findings, unresolved prerequisites, and the next acceptance checks. Use the same worktree for sequential continuation only after the previous writer has stopped. A reviewer can inspect a stable commit read-only.
- **Split on the blocker.** If testing or landing is gated but a candidate can be prepared independently, assign candidate preparation to a fresh worker and keep the gate explicit. Never claim gated checks ran. If the prerequisite blocks all remaining work, wait for it when appropriate or report it. Do not rerun an unchanged blocked assignment or bypass Pool when fresh capacity is unavailable.
- **Keep quota recovery separate.** For ordinary rotation, use a normal new `herdr-pool run ... --task` launch with the revised scope so JEV routes the actual next assignment. Use the native resume or `--handoff-from` flow in §4 for a confirmed quota failure. The quota handoff excludes the prior account and routes on the original task.

---

## 3. Supported Harnesses & Standard Roles

| Harness ID | CLI | Auth / Quotas | `--autonomous` Behavior |
|---|---|---|---|
| `agy` | `agy` | Google OAuth (`code`), 5h/weekly Gemini + 3P | `--dangerously-skip-permissions` |
| `codex` | `codex` | ChatGPT OAuth, 5h/weekly + plan tier | `--dangerously-bypass-approvals-and-sandbox` (`--no-daemon`) |
| `zcode` | `zcode` | Z.AI GLM API key, 5h/weekly + MCP + tier | `--mode yolo` (HTTP CONNECT proxy bridge auto-enabled) |
| `opencode` | `opencode` | OpenCode Go / Zen API key or BYOK `auth.json` | `--standalone --auto` + `OPENCODE_PERMISSION={"*":"allow"}` |
| `kimi` | `kimi` | Kimi Code OAuth Device Flow or `sk-kimi-...` | `--auto` (file-backed OAuth forced inside `bwrap`) |

Standard role profiles (when present): `<h>/developer` (full-stack coding, testing, debugging, UI/RE) and `<h>/reviewer` (cross-model code review and security audit).

---

## 4. Quota Failover and Handoff

When `hc wait` returns with an error or blocked worker, confirm the provider quota error with `hc read`. If the worker process is still open, stop it after its turn has stopped and wait for it to exit before relaunching. Do not remove the worktree.

1. Find the worker's `run_id`, `cwd`, and `account_id` with `herdr-pool sessions`. Try native resume with a different eligible account first where supported. For ZCode workers, go directly to handoff because ZCode native resume restores its previous model. Pool reads the original Space, worktree, profile, and model from the run ID and checks the current policy:
   ```sh
   hc run --bg --name worker-resume --cwd "$worker_path" -- \
     herdr-pool run --resume --session-id "$run_id" --account auto --autonomous \
     --exclude-account "$account_id"
   ```
2. If native resume is unavailable, errors, or the original model cannot be used, launch a fresh worker in the same worktree. Pool excludes the failed account and supplies the original task, readable saved transcript excerpts, and current Git status without requiring a commit. In JEV mode:
   ```sh
   hc run --bg --name worker-handoff --cwd "$worker_path" -- \
     herdr-pool run --auto --account auto --autonomous --handoff-from "$run_id"
   ```
   In manual mode use the Space catalog and replace `--auto` with the selected `--profile`, `--model`, and optional `--effort`. Use `--task` to append useful observations from the failed worker if its harness did not persist them. Only the original task is sent to JEV for routing. The chosen worker receives the handoff.
3. If no eligible account remains, keep the worktree and session. Report the capacity blocker and any `earliest_reset_time`. Never rerun the original prompt alone when saved context is available.
