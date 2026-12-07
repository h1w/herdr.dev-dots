---
name: herdr-pool-orchestrator
description: Orchestrate isolated sandboxed AI agents (AGY, Codex, and future harnesses) in Herdr using herdr-pool profiles, Space policies, quota-aware account selection, and 3-tier failover/handoff.
---

# Herdr Pool Sandboxed Orchestration

Use `hc` (`herdr-core`) for terminal lifecycle (`hc run --bg`, `hc wait`, `hc read`, `hc send`, `hc ls`, `hc kill`), and **always** launch worker agents through `~/.local/bin/herdr-pool run` instead of invoking bare `agy` or `codex`.

`herdr-pool run` wraps every worker in an isolated Bubblewrap (`bwrap`) sandbox with:
- Read-only host tools & toolchains; hidden real `$HOME`, `~/.ssh`, other vaults, and Herdr sockets
- Read-write access to the Space repository and its Herdr worktrees directory (`~/.herdr/worktrees/<repo>`)
- Profile-specific skills, MCP servers, and settings mounted read-only from `~/.config/herdr-pool/harnesses/<harness>/<profile>`
- Automatic account selection respecting Space policy, live quotas (`smallest_first` or `largest_first`), active leases, and per-account SOCKS5 / split-proxy routing

---

## 1. Inspect Allowed Profiles & Quotas First

Before spawning any worker in a Space or worktree, query what the Space policy allows:

```sh
herdr-pool available --cwd /path/to/space-or-worktree
```

Read the JSON response:
- `policy`: resolved `account_strategy`, `network_mode`, `sandbox_proxy`, `allowed_profiles`, `allowed_accounts`
- `allowed_profiles`: list of profiles permitted for this Space (use each profile's `description` to match the right profile to the task)
- `accounts_by_harness`: eligible accounts already ranked in exact selection order (preferring free accounts with `active_leases: 0`)
- `earliest_reset_time`: earliest reset timestamp if accounts are exhausted

---

## 2. Spawn Isolated Sandboxed Workers via `hc`

Always use `hc run --bg` with a unique `--name` and exact `--cwd` (e.g., a git worktree), wrapping `herdr-pool run`:

```sh
hc run --bg --name worker-api --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile agy/backend --account auto --cwd /path/to/worktree-1 \
  --task "Implement endpoint X in src/api.go only. Do not touch unrelated files."

hc run --bg --name worker-review --cwd /path/to/worktree-2 -- \
  herdr-pool run --profile codex/reviewer --account auto --cwd /path/to/worktree-2 \
  --task "Review changes in worktree-2 and report bugs."
```

Notes:
- Workers inside `bwrap` do **not** have access to Herdr sockets (`HC_SOCKET` is stripped), so they cannot spawn rogue subagents or call `hc send`. Monitor them from the orchestrator using `hc wait --children all` (or `hc wait --children any`) and `hc read --lines 100 <name>`.
- Never pass `--edit-profile` for autonomous workers (that mode is strictly for interactive operator setup).
- `--net` can only tighten Space network policy (`host` -> `isolated` -> `offline`), never weaken it.
- To see active sessions and their `run_id`s: `herdr-pool sessions --active`.

---

## 3. 3-Tier Quota Failover & Cross-Harness Handoff

If `hc wait` returns and `hc read <worker>` shows the worker stopped due to quota/rate-limit exhaustion (never interrupt mid-file-edit; wait until the turn stops or errors):

### Tier 1 — Same Harness, Next Account (`--resume`)
Find the worker's `run_id` and old `account_id` via `herdr-pool sessions`, then relaunch in the same `cwd` reusing `--session-id` with `--resume --exclude-account`:

```sh
hc run --bg --name worker-api-2 --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile agy/backend --account auto \
  --session-id <run-id> --resume --exclude-account <exhausted-account-id> \
  --cwd /path/to/worktree-1 \
  --task "Continue the task from where the previous turn stopped."
```

### Tier 2 — Same Harness, Next Account (`handoff`)
If the provider rejects cross-account `--resume` (server-side session ID mismatch), generate a compact handoff packet and start a fresh session on the next account:

```sh
HANDOFF="$(herdr-pool handoff <run-id> --format markdown)"
hc run --bg --name worker-api-3 --cwd /path/to/worktree-1 -- \
  herdr-pool run --profile agy/backend --account auto \
  --exclude-account <exhausted-account-id> \
  --cwd /path/to/worktree-1 \
  --task "$HANDOFF"
```

### Tier 3 — Cross-Harness Failover (`AGY <-> Codex` + `handoff`)
If `herdr-pool available --cwd /path/to/worktree-1` shows **0 eligible accounts** left for the original harness:
1. Check `allowed_profiles` and `accounts_by_harness` for another harness allowed by this Space policy with available quota.
2. If one exists, generate `HANDOFF="$(herdr-pool handoff <run-id> --format markdown)"` and launch an allowed profile of that alternate harness in the **same worktree** with `--task "$HANDOFF"`.
3. If **no** allowed accounts remain across any allowed harness in this Space, stop cleanly and report `blocked` to the operator along with `earliest_reset_time` from `herdr-pool available`.
