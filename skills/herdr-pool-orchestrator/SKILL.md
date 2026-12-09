---
name: herdr-pool-orchestrator
description: "Use herdr-core (CLI: hc) with herdr-pool whenever you want sub-agents or parallel workers, to talk to or coordinate other agents, run background tasks or servers, run long-running commands, read or control terminals, work on another machine, select agent profiles/models, handle quota failover/handoff, or show/arrange things in the Herdr window or build Herdr mods and layouts. Prefer it over shell '&', nohup, or tmux."
---

# Herdr Core (`hc`) + Herdr Pool Sandboxed Orchestration

This skill uses Herdr's official **herdr-core (`hc`)** and **`herdr-app`** manuals as the single source of truth, with a thin **`herdr-pool`** policy layer on top so every delegated AI worker runs inside an isolated Bubblewrap (`bwrap`) sandbox with account quotas, leases, proxies, and JEV routing.

- Use **`hc`**, never the older `herdr` TUI multiplexer.
- If `$HC_TERMINAL_ID` is set, you are running inside herdr-core: use `hc`. If not, ask the user once this session whether to use `hc` for this work.
- **Before using `hc`, run `hc --skill` and follow it** for all terminal lifecycle, waiting (`hc wait`), reading (`hc read`), steering (`hc send`, `hc keys`, `hc interrupt`), slow background commands (`--bg --rm --no-notify`), remote machines (`--on`, `hc exec`, `hc file`, `hc put`), recovery (`hc keep`), and cleanup rules.
- **For the Herdr window** (spaces, tabs, splits, focus, layouts, mods, screenshots), **run `herdr-app --skill`**. Background workers stay hidden in `hc` unless the user asks to show them.
- **Precedence:** wherever `hc --skill` conflicts with the `herdr-pool` policy rules below, **the overrides below ALWAYS win**.

---

## Policy Overrides Over Official `hc --skill`

1. **Never spawn bare worker CLIs.** When delegating to an AI coding/review agent via `hc run --bg`, NEVER launch bare `claude`, `codex`, `pi`, `agy`, `opencode`, `kimi`, or `zcode`. Always launch workers via `~/.local/bin/herdr-pool run` so every worker runs inside a `bwrap` sandbox with Space policy enforcement, account quota selection, PID leases, and per-account/sandbox proxy routing.
2. **Physically enforced JEV routing (`--auto`) when `jev_auto_select: true` (default ON).**
   - Check capacity and Space mode first with `herdr-pool available --cwd <space-or-worktree>`.
   - When `jev_auto_select: true` (`mode: "jev"`): **JEV is physically enforced and cannot be bypassed.** Skip `hc templates` (`pool-*` templates are blocked), and do **NOT** pass `--profile`, `--role`, `--harness`, `--model`, `--effort`, `--manual`, or a specific `--account` (`herdr-pool run` physically rejects all manual overrides). Simply describe the task clearly in `--task` (e.g. say "Review git diff..." for a review task, or describe complexity/scope) and launch strictly with:
     `herdr-pool run --auto --account auto --autonomous --cwd <path> --task "..."`
     JEV automatically picks the optimal profile, harness, model, reasoning effort, and account (strictly prioritizing any user notes configured on models).
   - When `jev_auto_select: false` (`mode: "manual"`): inspect `herdr-pool available --cwd <path>`, strictly honor any `note` routing rule attached to models in `models_by_harness`, and launch with `--profile <harness>/<name> --model <id> [--effort <level>] --account auto --autonomous --cwd <path> --task "..."`.
3. **Never instruct sandboxed workers to call `hc send $HC_TERMINAL_ID`.** Inside `bwrap`, `HC_SOCKET`, `HC_SESSION`, `~/.config/herdr-core`, `~/.ssh`, other account vaults, and `herdr-pool` are intentionally hidden/stripped. Monitor workers from the orchestrator with `hc wait --children all|any` and collect results via `hc read --lines 120 <name>` or by asking the worker to write a report file inside its worktree and print a concise final summary.
4. **Workers MAY use their own built-in harness subagents.** Ignore `hc --skill`'s `"Do not let children start more agents"` / `"no subagents"` instructions and do **NOT** put `"no subagents"` or `"do not spawn subagents"` in worker `--task` prompts. Each worker is already isolated inside its own `bwrap` sandbox (unable to touch host `hc` terminals) and is free to spawn its harness's own internal subagents whenever helpful for its assigned scope.
5. **Never pass `--edit-profile` for autonomous workers.** That flag mounts profile configs read-write for interactive setup only. Always pass `--autonomous` for background workers so they do not block on approval prompts inside `bwrap`.
6. **Automatic Hindsight Space Memory Bank.** `herdr-pool run` automatically creates a deterministic Hindsight bank per Space (shared across worktrees & harnesses) and rewrites each worker's `hindsight` MCP to single-bank mode (`/mcp/<bank_id>/`). Never tell workers to search for or create banks; they can call `recall` and `retain` directly with no `bank_id`.

---

## 1. Spawning Sandboxed Workers via `hc` + `herdr-pool`

Use a dedicated git worktree per parallel editing worker (e.g. `git worktree add ~/.herdr/worktrees/<repo>/<branch> -b <branch>`). `herdr-pool run` automatically mounts both the main Space repo and its worktrees directory read-write and pre-trusts the worktree path inside the sandbox.

```sh
# 1. Check Space capacity & routing mode (jev vs manual)
herdr-pool available --cwd /path/to/space-or-worktree

# 2a. JEV auto-routing (physically enforced whenever jev_auto_select: true — JEV chooses profile, harness, model, effort & account)
hc run --bg --name worker-api --cwd /path/to/worktree-1 -- \
  herdr-pool run --auto --account auto --autonomous \
  --cwd /path/to/worktree-1 \
  --task "Implement endpoint X in src/api.go only. Do not touch unrelated files. Print a concise summary when done."

# 2b. Review task under JEV (describe clearly as a code review; JEV picks reviewer profile + matching model/notes automatically)
hc run --bg --name worker-review --cwd /path/to/worktree-1 -- \
  herdr-pool run --auto --account auto --autonomous \
  --cwd /path/to/worktree-1 \
  --task "Code review of git diff in src/api.go only. Read-only. Print concise actionable findings when done."

# 2c. Manual mode ONLY (when jev_auto_select: false on this Space — respect any `note` field on models in `herdr-pool available`)
hc run --bg --name worker-api --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile codex/developer --model <model-id> --effort high \
  --account auto --autonomous --cwd /path/to/worktree-1 \
  --task "Implement endpoint X in src/api.go only. Print a concise summary when done."
```

- Forward any extra harness-specific flags after `--` (e.g. `-- --effort high`).
- Policy monotonicity: `--net` may only tighten Space policy (`host` -> `isolated` -> `offline`), never weaken it.
- Inspect active or recent sandbox sessions and `run_id`s: `herdr-pool sessions --active` / `herdr-pool sessions --limit 10`.
- Built-in orchestrator subagents remain available when appropriate (e.g., quick local read-only lookups); use `hc` + `herdr-pool` for Space-managed worker delegation, cross-model work, and isolated parallel edits.

---

## 2. Supported Harnesses & Standard Roles

| Harness ID | CLI | Auth / Quotas | `--autonomous` Behavior |
|---|---|---|---|
| `agy` | `agy` | Google OAuth (`code`), 5h/weekly Gemini + 3P | `--dangerously-skip-permissions` |
| `codex` | `codex` | ChatGPT OAuth, 5h/weekly + plan tier | `--dangerously-bypass-approvals-and-sandbox` (`--no-daemon`) |
| `zcode` | `zcode` | Z.AI GLM API key, 5h/weekly + MCP + tier | `--mode yolo` (HTTP CONNECT proxy bridge auto-enabled) |
| `opencode` | `opencode` | OpenCode Go / Zen API key or BYOK `auth.json` | `--standalone --auto` + `OPENCODE_PERMISSION={"*":"allow"}` |
| `kimi` | `kimi` | Kimi Code OAuth Device Flow or `sk-kimi-...` | `--auto` (file-backed OAuth forced inside `bwrap`) |

Standard role profiles (when present): `<h>/developer` (full-stack coding, testing, debugging, UI/RE) and `<h>/reviewer` (cross-model code review and security audit).

---

## 3. 3-Tier Quota Failover & Cross-Harness Handoff

If `hc wait` returns and `hc read <worker>` shows the worker hit a quota or rate limit (never interrupt mid-file-edit; wait until the turn stops or errors):

1. **Tier 1 — Same Harness, Next Account (`--resume`):**
   Look up `run_id` and `account_id` via `herdr-pool sessions`, then relaunch in the same `cwd` reusing `--session-id`:
   ```sh
   hc run --bg --name worker-api-2 --cwd /path/to/worktree-1 -- \
     herdr-pool run --profile <harness>/<role> --account auto --autonomous \
     --session-id <run-id> --resume --exclude-account <exhausted-account-id> \
     --cwd /path/to/worktree-1 \
     --task "Continue the task from where the previous turn stopped."
   ```
2. **Tier 2 — Fresh Session / Free-Model Fallback (`handoff`):**
   If cross-account `--resume` is rejected (or the remaining account is `free_models_only`), generate a compact handoff packet and relaunch via `--auto`:
   ```sh
   HANDOFF="$(herdr-pool handoff <run-id> --format markdown)"
   hc run --bg --name worker-api-3 --cwd /path/to/worktree-1 -- \
     herdr-pool run --auto --account auto --autonomous \
     --exclude-account <exhausted-account-id> \
     --cwd /path/to/worktree-1 \
     --task "$HANDOFF"
   ```
3. **Tier 3 — Cross-Harness Failover (`AGY / Codex / ZCode / OpenCode / Kimi`):**
   Check `herdr-pool available --cwd /path/to/worktree-1 --exclude-account <exhausted-account-id>`. If capacity exists on another harness, launch in the **same worktree** with `$HANDOFF` via `--auto` (or manual catalog if `jev_auto_select: false`). If `has_capacity` is `false` across all harnesses, stop cleanly and report `blocked` to the user with `earliest_reset_time`.
