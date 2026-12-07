# Adding a New Harness & Account Type to Herdr Pool

> **Purpose:** Step-by-step developer playbook & corner-case checklist for integrating any new AI coding harness and/or account provider (e.g., **OpenCode**, **GLM CLI**, **Claude Code**, **Gemini CLI**, etc.) into `herdr.dev-dots` so that quota streaming, browser/JSON OAuth, `bwrap` sandboxing, profiles, Space policies, split-proxy routing, and cross-harness handoff all work out of the box.
> **Main Architecture Spec:** [SANDBOX_ORCHESTRATION_SPEC.md](./SANDBOX_ORCHESTRATION_SPEC.md)

---

## 1. Architecture Touchpoints Overview

Adding a new harness (call its ID `<id>`, e.g., `opencode`, `glm`, `claude`) touches **4 layers**. Because the architecture is table-driven, each layer has a well-defined interface:

| Layer | Location | Responsibility |
|---|---|---|
| **1. Quota & OAuth Daemon** | `daemon/<id>.go`, `daemon/main.go`, `Containerfile` | Polling limits, normalizing buckets (`5h`/`weekly`/custom), browser OAuth (`StartAuth`/`SubmitAuth`/`CancelAuth`), token refresh. |
| **2. Pool, Profiles & Sandbox** | `cmd/herdr-pool/harnesses.go` (+ `main.go`) | Harness metadata, OAuth import/validation, vault file path, profile skeleton, `bwrap` mount layout, CLI launch/resume args, split-proxy API domains, transcript extractor for `handoff`, tier-ranking rule. |
| **3. Herdr App UI** | `herdr/mods/usage-bar/main.js` | Mostly dynamic from `poolStatus.harnesses`! Only check badge label, OAuth input hint, and any harness-specific formatting. |
| **4. Orchestrator Skill** | `skills/herdr-pool-orchestrator/SKILL.md` | Document any harness-specific flags or caveats (like Codex's `--no-daemon`). |

---

## 2. Pre-Integration Research Checklist (Do This BEFORE Coding!)

Before writing code for a new harness `<id>`, answer these 9 questions by inspecting the actual CLI binary and its config directory on a test account:

1. **Binary location & runtime dependencies:**
   - Where is the binary installed? System path (`/usr/bin/...`) or user home (`~/.local/bin/...`, `~/.bun/bin/...`, Node/Python script)?
   - Is it a static binary, glibc ELF, Node.js, or Python? (Matters for `Containerfile` if running inside `usage-streamer`, and for `bwrap` read-only mounts.)
2. **Exact OAuth / credential file path(s) & format:**
   - Where are credentials stored? (e.g., `~/.config/opencode/auth.json`, `~/.glm/credentials.json`, `~/.claude/.credentials.json`).
   - Does it support file-based storage (NOT OS keyring/libsecret)? Look for a CLI flag/env/config like Codex's `cli_auth_credentials_store="file"`.
   - Does it use **OAuth refresh tokens** (rotating or non-rotating) or static **API keys**?
   - Does refreshing rewrite the file via atomic `write + rename()`? *(Assume YES — always copy-in + sync-back in `bwrap`, never single-file `--bind`!)*
3. **Config, Skills & MCP layout vs Runtime State layout:**
   - Which files/dirs are **static profile configuration** (settings, MCP config, skills, system instructions)?
   - Which files/dirs are **mutable per-run state** (SQLite DBs, logs, history, lockfiles, background daemon sockets, caches)?
   - **Rule:** Static profile configs and mutable state MUST be separated in `bwrap` so two concurrent agents on the same profile never corrupt SQLite or lock each other out!
4. **How are usage limits fetched?**
   - Direct HTTP API (preferred — fast, lightweight, clean `Retry-After` & `429` handling, like `daemon/codex.go`), OR
   - Subprocess CLI command (like `agy usage --json` in `daemon/agy.go`)?
   - Does the response include a **subscription tier / plan type** (`plan_type`), or only remaining percentages/credits?
   - What time windows exist? (`5h`, `weekly`, `24h`, monthly credits, token balance, etc.)
5. **Interactive OAuth flow (for `usage-streamer`):**
   - Does it support OAuth code paste (`input_kind: "code"`), localhost callback URL paste (`input_kind: "callback_url"`), device-code flow, or API-key paste (`input_kind: "api_key"`)?
   - Can it run headless inside a Podman container (via PTY or JSON-RPC or direct OAuth PKCE)?
6. **Proxy behavior:**
   - Does the harness honor `ALL_PROXY`, `HTTPS_PROXY`, `HTTP_PROXY` (and lowercase variants)?
   - Does it support `socks5://` / `socks5h://`, or **only** HTTP `CONNECT` (`http://...`)? *(Important! Some Node/Python libraries don't support `socks5://` natively in `HTTPS_PROXY`, which is why our pure-Go split-proxy router exposes HTTP `CONNECT` as well!)*
   - What exact API domains does it contact for auth & inference? (Needed for split-proxy routing.)
7. **Interactive launch, initial task & daemon flags:**
   - How do you launch it interactively with an initial prompt while staying watchable/steerable in `hc`? (Never use print/one-shot mode like `-p` for interactive workers!)
   - Does it spawn a background daemon that escapes `hc`? (Like Codex requiring `--no-daemon`.)
8. **Session resume capability (for Tier 1 failover):**
   - What CLI flag resumes the most recent session in the current state dir? (e.g., `codex resume --last`, `agy --continue`, `claude --continue`).
   - Does resuming after swapping credentials work, or does it error out on server-side session IDs? (If unsupported/flaky, set `SupportsCrossAccountResume: false` so failover goes straight to Tier 2 `handoff`.)
9. **Transcript / artifact storage (for Tier 2/3 `handoff`):**
   - Where inside the session state dir does the harness save conversation logs/rollouts/plans so `herdr-pool handoff` can extract recent steps?

---

## 3. Step-by-Step Implementation Guide

### Step 1: Implement the Quota & Auth Driver in `daemon/`

1. Create `daemon/<id>.go` implementing the `HarnessDriver` interface from [daemon/types.go](../daemon/types.go):
   ```go
   type HarnessDriver interface {
       ProviderName() string
       FetchUsage(ctx context.Context) UsageSnapshot
       StartAuth(ctx context.Context) (AuthStartResult, error)
       SubmitAuth(ctx context.Context, value string) (UsageSnapshot, error)
       CancelAuth()
   }
   ```
2. **Quota normalization rules:**
   - Populate `UsageSnapshot.Limits.Primary` (`FiveHour` and/or `Weekly`) so the footer bar pills and `herdr-pool` picker work automatically without UI changes.
   - Populate `UsageSnapshot.Groups` with full bucket breakdown for the popup.
   - Populate `UsageSnapshot.PlanType` ONLY if the provider reliably returns a subscription tier (leave empty if not, like `agy`).
   - Populate `UsageSnapshot.RetryAfter` on HTTP `429` so `SlotMonitor` backs off cleanly without burning rate limits.
   - On missing/expired credentials return `Status: "unauthenticated"`, NOT `"error"`.
   - Use `slotEnv(d.slot.Home, d.slot.ProxyURL, ...)` for any subprocesses and configure `http.Transport.Proxy` from `d.slot.ProxyURL` for direct HTTP calls (preferring IPv4 `tcp4` inside rootless Podman, as in `daemon/codex.go`).
3. Register the driver in `daemon/main.go` -> `NewSlotMonitor()`:
   - Add a `case "<id>":` with appropriate default poll interval and backoff timings (don't poll rate-limited web APIs faster than 60s!).
4. Update `Containerfile` (if the daemon needs a CLI binary inside the `usage-streamer` image):
   - **Option A (preferred for direct HTTP drivers):** No binary needed in `Containerfile` at all!
   - **Option B (static binary):** Download/copy in builder stage like `codex`.
   - **Option C (host bind-mount):** Mount read-only from host in `cmd/herdr-pool/main.go` like `agy` (`-v <hostBin>:/usr/local/bin/<id>:ro`).
   - Rebuild image: `podman build -t localhost/usage-streamer:latest .`

### Step 2: Register the Harness Spec in `cmd/herdr-pool/harnesses.go`

Add one declarative `HarnessSpec` entry (so `herdr-pool` needs zero scattered `switch` statements):

```go
type HarnessSpec struct {
    ID                         string   // e.g. "opencode", "glm"
    Label                      string   // UI badge, e.g. "OPENCODE", "GLM"
    Prefix                     string   // Default account label prefix, e.g. "GLM"
    InputKind                  string   // "code" | "callback_url" | "api_key"
    DefaultBin                 string   // Binary name to locate via LookPath / ~/.local/bin
    APIDomains                 []string // Domain suffixes routed via Account Proxy in split-proxy mode
    UsePlanTierForSorting      bool     // true if API returns reliable plan_type (Codex); false for pure-quota (AGY)
    PlanTierRanks              map[string]int
    SupportsCrossAccountResume bool

    // Vault & OAuth handling
    VaultAuthRelPath           string // Relative path inside vault dir
    NormalizeOAuth             func(raw []byte) (normalized []byte, email string, err error)

    // Profile scaffolding & bwrap mount wiring
    InitProfileDir             func(profileDir string) error
    BuildSandboxLayout         func(ctx SandboxBuildCtx) (*SandboxLayout, error)
    BuildLaunchArgs            func(opts LaunchOpts) (argv []string)
    ExtractHandoffSummary      func(sessionStateDir string, maxChars int) (string, error)
}
```

Checklist for each method in `HarnessSpec`:
- **`NormalizeOAuth`:** Accept both full native credential file AND minimal raw token/API-key JSON (wrapping it into the format the harness expects). Extract email from JSON or JWT payload if available. Validate non-empty secrets.
- **`InitProfileDir`:** Create empty valid config files + `skills/` folder so a brand-new profile launches cleanly on the first `--edit-profile` click.
- **`BuildSandboxLayout`:**
  - Separate **profile config dirs** (`ro` in agent mode, `rw` in `--edit-profile`) from **mutable session state** (`rw` inside `sessions/<run-id>/state/`).
  - Copy single config files that tools rewrite atomically (and register them for sync-back in `--edit-profile`).
  - Copy the single account's OAuth file into the writable state dir and register it for `flock`-guarded sync-back to `vaults/<acc-id>/...`.
  - Bind the harness binary (and its interpreter/runtime if under `~`, e.g., Node/Bun/Python) `--ro-bind`.
  - Set required harness env vars (e.g., `CODEX_HOME`, `OPENCODE_CONFIG_DIR`, etc.) and **strip** any conflicting host env vars (e.g., `ANTHROPIC_API_KEY`, `ZHIPU_API_KEY`, `OPENAI_API_KEY`).
- **`BuildLaunchArgs`:**
  - Include flags that keep the CLI interactive, file-backed for auth, and inside the terminal (`--no-daemon`, etc.).
  - Map `--task` to the harness's interactive initial-prompt flag.
  - Map `--resume` to the harness's continue/resume flag.
- **`ExtractHandoffSummary`:**
  - Parse the harness's local transcript/log format inside `sessions/<run-id>/state/` and return the last N assistant/tool turns + any plan/artifact markdown files.
  - Always fail gracefully (return empty string, never crash `handoff`, since `git status` + `git diff` + `hc read` still provide context).

### Step 3: Check Container Packing & Pool Status (`cmd/herdr-pool/main.go`)

- Remember the **strict packing rule**: each `usage-streamer-<N>` container holds **at most 1 account per harness**.
  - Because `computePlans()` iterates dynamically over `supportedHarnesses`, adding a 3rd harness automatically packs `1 AGY + 1 CODEX + 1 <NEW>` per container with zero extra container overhead unless the new harness has more accounts than the existing max!
- Verify `containerHome := "/vaults/" + acc.Harness` in `computePlans()` matches the vault mount expected by `daemon/<id>.go`.
- If the new harness needs a host binary bind-mounted into `usage-streamer` (like `agy`), include its path in `Registry` and in `ContainerPlan.SpecHash` so containers reconcile automatically if the path changes.

### Step 4: Verify Herdr UI (`herdr/mods/usage-bar/main.js`)

Because `usage-bar` consumes `poolStatus.harnesses` dynamically:
- Verify the `+ Add <HARNESS>` buttons (Accounts tab) and `+ Add <HARNESS> profile` buttons (Profiles tab) iterate over `this.harnesses` rather than hardcoding only `["agy", "codex"]`.
- Check `inputKind` handling in the Auth dialog (`"code"`, `"callback_url"`, and if needed `"api_key"` — for API-key-only harnesses like some GLM setups, `StartAuth` can immediately return a prompt with `input_kind: "api_key"` and no browser URL!).
- Check `harnessBadgeLabel()` and pill ordering (`harnesses` array order defines footer pill order).

### Step 5: Update Orchestrator Skill (`skills/herdr-pool-orchestrator/SKILL.md`)

Document any harness-specific operational notes (e.g., whether it supports `--resume`, special model selection flags, or API-key vs subscription behavior).

---

## 4. Subtle Corner Cases When Adding New Harnesses

1. **Keyring / Secret Service failures inside `bwrap` and Podman:**
   - Many modern CLIs try to store tokens in GNOME Keyring / KWallet via D-Bus. Inside Podman and `bwrap`, D-Bus is absent, causing silent auth failures or hangs.
   - **Fix:** Always force file-based credential storage via CLI flag or config, or verify the harness falls back cleanly to a file under `$HOME` / `$XDG_CONFIG_HOME`.
2. **SOCKS5 incompatibility in Node.js / Python / Go HTTP clients:**
   - Some harnesses (especially Node.js / undici / Bun CLIs) ignore `ALL_PROXY=socks5://...` and ONLY read `HTTPS_PROXY=http://...`!
   - **Fix:** If a new harness cannot speak SOCKS5 directly, route it through our in-process **HTTP CONNECT proxy bridge** (from the split-proxy router) even in `same_as_account` mode! That transparently converts `HTTPS_PROXY=http://127.0.0.1:<port>` into the account's upstream `socks5://` proxy.
3. **API-Key / Credit-Balance Providers (e.g., GLM, OpenRouter, pay-as-you-go):**
   - Unlike subscription windows (`5h`/`weekly`), pay-as-you-go providers may return a remaining **balance** (e.g., `$12.40` or `450k tokens`) without a `reset_time`.
   - **Fix:** Map remaining percentage relative to a cap/budget into `Limits.Primary.FiveHour` or `Weekly` (with `Window: "credits"` / `"monthly"` and empty `ResetTime`), or expose remaining credits in `Description` so the footer pill renders cleanly (`usage-bar` already supports arbitrary `bucket.window` labels via `bucketShortLabel()`!).
4. **Auto-updaters trying to overwrite read-only binaries:**
   - Some CLIs attempt self-updates on startup and fail loudly when their binary is mounted `--ro-bind`.
   - **Fix:** Disable auto-updates in the harness env/config inside `BuildSandboxLayout` (e.g., `DISABLE_AUTOUPDATER=1` or equivalent).
5. **Relative / Hardcoded `$HOME` paths inside MCP configs:**
   - Remind users (and handle in `extra_ro_paths`) that any custom MCP server binary/script referenced inside a profile's MCP config must live either in `/usr`/`/opt`, inside the profile folder itself, or be listed in `extra_ro_paths`.
6. **OAuth Refresh Token Rotation Races:**
   - If the provider uses single-use rotating refresh tokens, never let both `usage-streamer` and a sandboxed agent refresh the same expired token at the exact same second.
   - **Fix:** Prefer accounts with healthy tokens, keep lease tracking active so parallel agents spread across accounts, and always check `mtime` before syncing OAuth files back to the vault.
7. **Binary runs via interpreter/wrapper (Node/Bun/Python):**
   - If `<id>` is `#!/usr/bin/env node` or a Bun/Python shim installed inside `~/.nvm` or `~/.bun`, mounting *only* the shim without its runtime directory fails with `ENOENT`.
   - **Fix:** Resolve symlinks (`filepath.EvalSymlinks`) on the harness binary and mount its runtime root `--ro-bind` in `BuildSandboxLayout`.

---

## 5. Verification Checklist for a Newly Added Harness

Run these checks before considering a new harness production-ready:

- [ ] `go test ./...` passes in both `daemon/` and `cmd/herdr-pool/`.
- [ ] `herdr-pool add <id>` packs cleanly into existing `usage-streamer-<N>` without breaking `agy`/`codex` slots.
- [ ] Browser/key OAuth via Settings (`Sign in`) AND `herdr-pool import <id>` both produce a valid vault file (`0600`) and live quota in the footer pill.
- [ ] Assigning a SOCKS5 proxy to `<id>-1` routes `usage-streamer` polling through that proxy (verified via container logs / proxy logs).
- [ ] `herdr-pool profile add <id> test` scaffolds clean config; clicking `Open in tab` (`--edit-profile`) lets you add a skill/MCP and persists it to `~/.config/herdr-pool/harnesses/<id>/test/` **without** copying any OAuth secret into the profile folder.
- [ ] Launching 2 concurrent `herdr-pool run --profile <id>/test --account auto` sandboxes:
  - selects 2 distinct accounts (via leases),
  - has zero SQLite/lock conflicts,
  - cannot read host `~`, `~/.ssh`, or other vaults,
  - can run `git status` & edit files inside both main Space and Herdr worktrees.
- [ ] Split-proxy test (`sandbox_proxy = direct` with an account SOCKS5 proxy): harness API calls exit via account proxy while `curl https://ifconfig.me` inside the sandbox exits directly.
- [ ] `herdr-pool handoff <run-id>` extracts a readable summary + `git diff --stat`.
- [ ] `herdr-app check ~/.config/herdr-app/mods/usage-bar` and `pool-side` pass with zero errors.
