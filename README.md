# Herdr Usage Pool & Streamers

Dynamic, ultra-lightweight Podman account pool (`herdr-pool`) + multi-harness quota streamers (`AGY`, `Codex`, `ZCode / Z.AI GLM`, `OpenCode`, `Kimi Code`) + adaptive native Herdr App footer bar with built-in Settings and one-click OAuth / API-key sign-in.

## Architecture

- **`herdr-pool`** (`~/.local/bin/herdr-pool`, built from `cmd/herdr-pool/`):
  - Stores account registry in `~/.config/herdr-pool/accounts.json`.
  - Stores each account's OAuth credentials in its own isolated vault (`~/.local/share/herdr-pool/vaults/<account-id>/`, `0700`).
  - Dynamically spawns, updates, and removes hardened `usage-streamer-<N>` Podman containers (`--read-only`, `--cap-drop ALL`, `no-new-privileges`, `mem=512m`, `pids=128`, loopback-only `127.0.0.1:18701+`).
  - **Strict packing rule:** each container holds **at most 1 account per harness** (e.g. `1 AGY + 1 CODEX + 1 ZCODE + 1 OPENCODE + 1 KIMI`), so container count is `max(active accounts per harness)`. Empty containers are automatically removed.
  - Deleting an account stops/updates its container and permanently wipes its OAuth vault directory.
- **`usage-streamer-daemon`** (`daemon/` inside `localhost/usage-streamer:latest`):
  - Polls `agy usage --json` (Antigravity), ChatGPT `wham/usage` (Codex), Z.AI `/api/monitor/usage/quota/limit` (ZCode / GLM Coding Plan), OpenCode `/zen/go/v1/usage` (OpenCode Go + Zen/BYOK fallback), and Kimi Code `/coding/v1/usages` (Moonshot AI with auto OAuth refresh).
  - Exposes `/usage`, `/health`, `/auth/start`, `/auth/submit`, `/auth/cancel` per account slot.
  - Supports interactive sign-in from Herdr:
    - **AGY:** opens Google OAuth URL → paste authorization code.
    - **Codex:** opens ChatGPT OAuth URL → paste `http://localhost:1455/auth/callback?...` redirect URL.
    - **ZCode (Z.AI GLM):** use a Personal Coding Plan API key or BigModel CN JSON.
    - **OpenCode:** paste OpenCode Go / Zen API key (or import multi-provider BYOK `auth.json`).
    - **[Command Code](#command-code)** uses its own Provider API key and runs through OpenCode.
    - **Kimi Code:** OAuth 2.0 Device Flow (opens browser verification link with user code → click Complete sign-in, or paste `sk-kimi-...` API key).
- **Herdr Mods & Layout** (`herdr/mods/usage-bar/`, `herdr/mods/pool-side/`, `herdr/layouts/main-usage.json`):
  - The leftmost `⚙` Settings button opens the **Herdr Pool dialog** with `Accounts`, `Sync`, `Proxy Pools`, `Profiles`, `JEV Router`, `Model Info` and `Hindsight` tabs.
    - **Accounts** supports adding AGY, Codex, ZCode, OpenCode, Command Code and Kimi accounts. Each row has a proxy picker, **Usage** and **Herdr** checkboxes, **Models**, sign-in and deletion controls.
    - **API Keys**, below the OAuth list in **Accounts**, manages OpenRouter, Google AI Studio, TypeSafe, and custom OpenAI-compatible providers. Each key can be enabled or disabled and assigned a proxy.
    - **Model Info** shows automatic model matches, configures the matching JEV priority and manages the optional BenchLM and Artificial Analysis keys. Models.dev needs no key.
    - **Proxy Pools (SOCKS5)**: add/remove SOCKS5 proxies, auto-check exit IP + ping with 4-color health indicator (gray = checking/unchecked, green = fast `≤600ms`, yellow = slow `>600ms`, red = failed).
    - **Profiles**: manage harness profiles in `~/.config/herdr-pool/harnesses/<harness>/<name>/`, global orchestration defaults (`Smallest first` / `Largest first`, `Host` / `Isolated (pasta)` / `Offline`, `Sandbox internet proxy`), `Open in tab` (`--edit-profile` interactive sandbox), `Folder`, `Delete`, and `Sync hc templates`.
    - **⇄ Sync** beside the footer gear opens the **Sync** tab next to **Accounts**. It copies settings once between two connected Pool installations. Choose **From** and **To**, check the arrow (use **Reverse** to swap machines), then click **Compare**. Tick individual differences and click **Apply settings**. The comparison starts with everything unchecked. Each change runs separately. If a command fails, earlier changes can remain in place. Compare again before retrying.
      - Choose **Create** for each missing account or **Create all missing accounts**. Select **Register** separately for any missing custom provider after reviewing its endpoint. The destination keeps the original IDs, labels, switches, models and reasoning settings. OAuth files always stay local.
      - Optionally tick **Sync all API keys · no OAuth** or individual **Copy API key** rows to fill missing or empty keys. This covers OpenRouter, Google AI Studio, TypeSafe, custom OpenAI-compatible providers, API keys for ZCode, OpenCode, Command Code and Kimi accounts, and the JEV direct OpenCode key. Secrets pass from source export to destination import over `stdin`. Existing destination keys and OAuth files stay untouched.
      - Review global routing and sandbox defaults, individual models and efforts, model notes, profile prompts and account settings. The Hindsight checkbox replaces the priority list when compatible. If catalogs differ, review the skipped models and reasoning defaults. In that case the destination keeps its other routes after the compatible entries. Check the text of prompts and notes for sensitive content before copying.
      - Accounts match by provider, harness and ID. Verify both labels because IDs are local to each machine. Use **Accounts** on the destination to sign in OAuth accounts or manage local overrides. Sync leaves OAuth files, proxy definitions, host paths, MCP servers, skills, Space overrides and Hindsight banks on their original machines.
  - **Per-Space Policy** (`⚙` beside a Space in the sidebar) controls the [launch folder](#space-folders-and-policies), accounts, models, reasoning levels, profiles, and sandbox settings. A Space can [restrict API key modes](#api-keys-in-one-space) within global permissions. Orchestrator launches carry the Space folder separately from the worker worktree.
  - Adaptive footer pills ordered `AGY 1, AGY 2, ..., CODEX 1, CODEX 2, ...` showing live 5h & weekly limits.
- **Sandboxed Orchestration (`bwrap` + Split-Proxy + Handoff)**:
  - Launches isolated per-agent Bubblewrap (`bwrap`) sandboxes with read-only host tools, auto-mounted Space + Herdr worktrees (`~/.herdr/worktrees/<repo>`), copy-in/sync-back OAuth (no `EBUSY`), file locks to track active accounts across PID namespaces, and a pure-Go HTTP CONNECT + SOCKS5h split-proxy router.
  - **A proxy setting does not hide the host's public IP from every program.** In both Host and Isolated, software can open direct connections. For clients that use Pool's proxy, the target domain selects the route. A child calling a listed provider domain also uses the account route. See [network modes and the local routing test](docs/SANDBOX_ORCHESTRATION_SPEC.md#5-networking--built-in-split-proxy-router).
  - In a local Pool terminal using the `main-usage` layout, **Ctrl+click the filename** in a link like `sandbox:/mnt/data/report/catalog.json`. Herdr opens a read-only preview in the default desktop app via `xdg-open`. Use **Save As** to keep an editable copy. The terminal detects the path after `sandbox:`. Encode spaces as `%20` and use a fresh folder for each set of files.
  - Pool mounts a private `/mnt/data` when a session starts. Orchestrator files follow the Space and harness under `~/.local/share/herdr-pool/orchestrator-state/<space-hash>/<harness>/artifacts/`. Worker files stay under `sessions/<run-id>/artifacts/`. A worker link needs its file copied into the orchestrator's own folder before being shared from that chat. Previews in `$XDG_CACHE_HOME/herdr-pool/previews` (normally `~/.cache/herdr-pool/previews`) can be cleared. Only regular, single-link files are previewed. Existing workspace and configured mounts take precedence over the private folder.
  - `Host` network mode passes through `/dev/net/tun` when the host device exists. `Isolated (pasta)` and `Offline` do not. This preserves existing device permissions and does not grant `CAP_NET_ADMIN`. Restart the sandbox to pick up the mount.
  - Each cohesive subtask gets a worker chat that stays open through acceptance. The orchestrator uses the same chat to steer the plan, narrow work around a partial blocker, and request tests or fixes. A completed turn is not a completed subtask. Independent work, including independent review, gets a separate Pool worker.
  - With several workers running, the orchestrator uses `hc wait --children any` and reads every newly ready result before waiting again. If two workers finish while a third is busy, the orchestrator can review both results, request fixes or handle blockers immediately. Only steps that need the third result have to wait.
  - To keep worker chats free of Core tags, launch with `hc run --bg --no-notify`, supply the first prompt via Pool's `--task`, and send follow-ups with `env -u HC_TERMINAL_ID hc send <worker> "<text>"`. Omit the terminal ID only for that send. Collect status and output with `hc wait` and `hc read`. To apply plain delivery and suppress automatic parent notes for all terminals on a machine, set `notes = false` at the top level of `~/.config/herdr-core/config.toml`.
  - At acceptance, the orchestrator preserves the worker's changes, artifacts, and review findings at the agreed destination. After the worker exits, the orchestrator removes its dedicated worktree with `git worktree remove` when it is clean and no longer needed. The branch and any worktree still needed for review or continuation are kept.
  - After a worker hits quota, the orchestrator can reuse its native session with `run --resume --session-id <run-id> --exclude-account <old-account>`. If native resume is unavailable, `run --auto --handoff-from <run-id>` gives an eligible replacement the original task, readable saved transcript excerpts, and current Git status in the same worktree. No commit is required. Install `sqlite3` if you want OpenCode SQLite transcript recovery on a manual install.
  - All Pool workers, including manual launches, pass an explicit model checked against their account and Space policy. AGY checks the native account catalog and stages a matching default. OpenCode verifies the model and effort against its native catalog and binds them to the session before sending the task. ZCode validates the chosen Coding Plan model and reasoning level and stages the allowed models in its native provider configuration.
  - For hardware-accelerated GUI or compute, enable GPU access for new orchestrators and workers with `herdr-pool space set /path/to/space --space-id="$HERDR_POOL_SPACE_ID" --gpu-access=true`, or set the local pool default with `herdr-pool config set --gpu-access=true`. An explicit Space `false` overrides the pool default. Reopen existing harnesses to pick up the mounts. On hybrid machines, Vulkan can discover NVIDIA alongside the integrated GPU on the first query. Pool leaves the choice of GPU to the application.
  - Built-in orchestrators keep native session history for AGY, Codex, ZCode, OpenCode, and Kimi under `~/.local/share/herdr-pool/orchestrator-state/`. Reopen the same harness in the same Herdr Space and use its native session picker or resume command. Each Space ID gets separate history, even if two Spaces use the same folder. Histories are not interchangeable between harnesses, and worker state stays per-run.
  - Workers keep their files in `~/.local/share/herdr-pool/sessions/<run-id>/state/`. On filesystems that support Linux extent sharing, Pool automatically deduplicates identical Codex plugin files, selected AGY assets, and versioned ZCode plugin, tool and skill files after the harness exits. Each run keeps independent files. Each harness can still download its own versions. Shared skills and local MCP servers are mounted read-only during normal runs.
  - Run `herdr-pool dedupe-cache` to preview matches in existing idle stores. Add `--apply` to share matching blocks and rebuild the index. The reported byte counts include previously shared blocks. Use filesystem free space to estimate savings, since ordinary `du` can count a shared block many times. See [cache scope and limits](docs/SANDBOX_ORCHESTRATION_SPEC.md#cache-storage).
  - Open **⚡ → Worker history** in the current Space to filter by profile, read a saved task and transcript excerpts, or **Resume** a stopped worker without sending a prompt. Each run keeps its own writable history so parallel workers can use the same profile. Pool checks the original account, model and current policy before reopening. ZCode and OpenCode need a verified native session ID. If the session or account cannot be verified, use handoff. Choose **Older runs** for workers saved in this folder without a Space ID. Reopening one links it to this Space.
  - From a Pool orchestrator, use `herdr-pool history` to list workers and `herdr-pool history --session-id <run-id>` to inspect one. For older runs without an ID, add `--unassigned` to either history command. Outside the sandbox, pass `--space <folder> --space-id <id>`. Reopen with `herdr-pool run --resume --session-id <run-id> --no-prompt` and the same Space flags. To send a follow-up immediately, replace `--no-prompt` with `--task "..."`.
  - The same Space and harness also restore the model and reasoning preference saved by the native picker. The preferences follow the Space when an orchestrator changes accounts. ZCode restores a saved preference only when the current account and Space allow it. Profile settings and credentials are loaded afresh, and worker launches do not inherit an orchestrator's preferences.
  - The profile's `system_prompt` is loaded at launch. System orchestrators get the mandatory Pool worker-routing and worktree lifecycle instructions before the editable profile prompt. Developer and reviewer profiles include role-specific handoff instructions, including with a custom prompt. [Resumed Codex chats can retain earlier instructions.](#updating-the-orchestrator-skill)
  - From the CLI, `herdr-pool run --orchestrator <harness> --space-id <id> --resume` uses that Space's history. Without `--space-id`, CLI launches use the resolved Space path instead. Only one orchestrator of a given harness can use a Space's store at a time, so concurrent launches cannot overwrite each other's staged account credentials.
  - All system orchestrators on a machine share [one installed copy of the skill](#updating-the-orchestrator-skill) across Spaces and harnesses.
  - Built-in orchestrators reuse host Git credential-store/cache settings, the SSH agent, and GitHub CLI auth. Run `gh auth login` on the host for GitHub HTTPS or load your key into the host SSH agent for SSH. Worker sandboxes do not inherit this access.
  - Architecture & extensibility docs: [docs/SANDBOX_ORCHESTRATION_SPEC.md](docs/SANDBOX_ORCHESTRATION_SPEC.md) and [docs/ADDING_NEW_HARNESS.md](docs/ADDING_NEW_HARNESS.md).

### Questions in interactive terminals

When an orchestrator needs input, Herdr uses its usual **Needs you**
indicator, notifications and sound settings. In Codex, press **Shift+←**
to open a queued question. An optional question can stay open while the
agent continues working. Opening the form or moving between options
keeps the same alert active.

For a worker, Pool sends a short notice to its running parent orchestrator
in the same Space. This also works with `hc run --no-notify`. The notice
contains the terminal ID and handling instructions. The orchestrator
reads the live dialog, chooses an authorized answer and verifies that work
resumed. This includes setup choices such as OpenCode Web Search and
additional confirmation screens in Kimi and ZCode. A decision outside
the task's authorization still goes to the user.

Pool uses the native status reports from all five harnesses. For panels
that can appear while a turn is still running, it also recognizes specific
controls on the current Core screen. Reopen existing terminals to load
the new Pool process and orchestrator instructions.

Run `python3 tests/codex-questions-native.e2e.py` on Linux with Go, Node,
bubblewrap, Core, Codex and Python's `zstandard` installed. It starts a
disposable Core session with a local Responses API and checks the queued
question, the single parent notice, the submitted answer and recovery.

## Quick Setup

```bash
./scripts/install-herdr.sh
```

After editing the linked mods, run `./scripts/install-herdr.sh --reload-mods`
to check the mods and notify the running window. This leaves your layout,
running terminals and installed Pool binary in place.

Or rebuild the container image manually:

```bash
podman build -t localhost/usage-streamer:latest .
herdr-pool reconcile
```

### Updating the orchestrator skill

The [orchestrator guide](docs/ORCHESTRATOR_GUIDE.md) explains how the launch
instructions, saved profile and skill work together. Relaunch the orchestrator
after updating the Pool binary to pick up a new system prompt. Pool recognizes
unchanged older defaults when reading a profile. It leaves edited prompts in
place and does not rewrite profile files to migrate the text.

**If a resumed Codex chat still uses an old browser rule**, check when you
launched the orchestrator. Once it is running the updated Pool version, use
`/new` in the same terminal for a fresh chat. The previous chat stays in
history. To continue that chat, try `/compact` and repeat the request after
the summary finishes. Summarization can omit details. See the
[tested Codex behavior](docs/ORCHESTRATOR_GUIDE.md#resuming-a-codex-chat).

After editing [SKILL.md](skills/herdr-pool-orchestrator/SKILL.md), run
`./scripts/install-orchestrator-skill.sh` from the checkout on the host.
This updates all built-in orchestrator profiles in one step without rebuilding
Pool. Both the desktop and headless installers run this step automatically.

The shared file lives at `~/.config/herdr-pool/orchestrator-skill/SKILL.md`
or under `HERDR_POOL_CONFIG_DIR` if set. Pool mounts the installed directory
read-only, so the checkout can move or go offline. Running orchestrators see
the update the next time they read the file. Reopen the harness if it cached
the instructions. Reopen sandboxes created before the migration once to drop
the old checkout mount.

The installer preserves custom entries. For a custom skill, use a real
`orchestrator-skill` directory containing a regular `SKILL.md` file. Pool
will skip a symlink at either of these paths.

### Browser beside the orchestrator

On Linux x86-64 the installer builds the separate [herdr-web-browser v1.10.1](https://github.com/MattJColes/herdr-web-browser/releases/tag/v1.10.1) with Git and Cargo and downloads Chrome for Testing once. The private build in `~/.local/share/herdr-pool-browser` includes [Pool's toolbar and session changes](scripts/herdr-web-browser.patch). It leaves global agent hooks and personal Chrome logins alone. Set `HERDR_INSTALL_BROWSER=0` to skip this step. Run `./scripts/install-browser.sh` on the desktop to install or repair the plugin, or add `--update-chrome` to refresh Chrome.

Click the globe in **Agents** for a live local orchestrator, Ctrl+click a web link in its terminal, or ask it to open a page. The pane opens on the right. Other terminals and remote links keep their normal handlers.

- Click a tab title, scroll over the tab strip or use **Ctrl+P** / **Ctrl+N** for the previous / next tab. Use **+** or **Ctrl+T** to add one. Close a tab with **×**, a middle click or **Ctrl+W**. Closing the last tab leaves a blank page.
- Click the address or press **Ctrl+L** to select it. Drag to select part of it, double-click a segment, or use **Shift** with the arrow keys. **Ctrl+A**, **Ctrl+C**, **Ctrl+X** and **Ctrl+V** select all, copy, cut and paste. **Ctrl+W** deletes a word while editing a nonempty address. **Enter** navigates and **Esc** cancels the edit.
- The **bookmark** button or **Ctrl+D** saves or removes the current page. Open a new tab to see this Space's bookmarks. Click a saved page or use the arrow keys and **Enter** to open it. Click **×** beside a bookmark to remove it.
- The other buttons open a separate window, take a screenshot and choose a page size.

The orchestrator uses the same active tab you see. Its next `snapshot` shows which tab you selected, the other tab titles and the active page's controls. A switch by the orchestrator updates the pane too. Refresh the snapshot after switching before using control IDs.

You can sign in yourself or have the orchestrator use credentials and MFA codes authorized for that site. For test accounts, pipe each value directly from its source to `herdr-pool browser type <id> --stdin`. The command reads the exact UTF-8 bytes including any trailing newline. Add `--submit` to press Enter. Snapshots omit values of password fields and fields marked with `autocomplete="one-time-code"`. A site can still display values elsewhere, including in screenshots.

Use **Ctrl+Shift+left click** on a terminal HTTP(S) link to open it directly in your **default browser**. **Ctrl+left click** opens the Pool pane for a local orchestrator, adding a new tab if the pane is already open. Shift alone keeps its selection behavior.

The extra gesture needs the [terminal patch](scripts/herdr-app-ctrl-shift.patch) because upstream Herdr App v0.1.21 reserves Shift before dispatching links to mods. To enable it on the standalone Linux x86-64 release v0.1.21 or upgrade an earlier Pool build, run `./scripts/install-herdr-app-links.sh` and reopen Herdr once. You can also opt in with `HERDR_INSTALL_APP_LINKS=1 ./scripts/install-herdr.sh`. Keep Git, Cargo, Zig 0.16.0, Clang, libclang, pkg-config and development libraries for XCB, xkbcommon, xkbcommon-x11, Wayland, Vulkan, fontconfig and FreeType available for future builds.

The [updater patch](scripts/herdr-app-update-links.patch) keeps the gesture through automatic downloads and manual updates from **Settings → Updates**. Herdr verifies the official archive first. It then builds the matching [stable release tag](https://github.com/herdrdev/herdr-app/tags) with both patches and tests the shortcut before offering a restart. This takes several minutes and needs network access and a few GiB of temporary disk space. The helper and patches live in `~/.local/share/herdr-pool-browser/desktop/updates` so updates work without this checkout.

If a build or check fails, the current version stays installed. Check **Settings → Updates** for the error and `~/.local/share/herdr-pool-browser/desktop/build.*.log` for build details. A release that changes the affected code may need revised patches. Rerun the installer after updating the patches. To restore the original build of the installed version, run `~/.local/share/herdr-pool-browser/desktop/updates/install-herdr-app-links.sh --restore` and reopen Herdr. Replacing the desktop app with a separate installer bypasses this update path.

With the pane focused, press **Ctrl+K** and click an element to insert its details into the chat draft. The **camera** or **Ctrl+X** outside the address field copies a PNG to the desktop clipboard and attaches it via the owning terminal's Ctrl+V. This replaces the clipboard contents. It requires `wl-clipboard` on Wayland or `xclip` on X11. Both actions leave the draft editable in Codex, Antigravity, ZCode and OpenCode. Press **Enter** in the chat to submit. **Ctrl+Q** closes the pane.

```sh
herdr-pool browser status
herdr-pool browser open 'https://example.org/'
herdr-pool browser open 'https://example.org/docs' --new-tab
herdr-pool browser tabs
herdr-pool browser tab 1
herdr-pool browser snapshot
herdr-pool browser close-tab 2
herdr-pool browser screenshot
herdr-pool browser help
```

Each Space ID has its own persistent Chrome profile under `~/.local/state/herdr-pool-browser`, even when multiple Spaces use the same folder. Each orchestrator has its own set of tabs and shares that Space's site data. Closing the separate Chrome window returns the last web page to the embedded pane. Chrome may reload it, so save unsent edits before switching modes. Closing the pane or ending its owning run releases all its tabs. Chrome restores session cookies on restart. Sites can still expire a login or require you to sign in again.

On GNOME, Pool checks the login keyring with `gdbus` before starting Chrome. The installer remembers GNOME for the first launch after an upgrade in case Core starts before it receives the desktop settings. Each Space then remembers its keyring choice. The pane retries while the keyring is unavailable so Chrome can use the same cookie encryption key after a restart. If the waiting message persists, check that `gdbus` is installed and unlock the login keyring in your desktop session.

On Linux the pane runs desktop Chrome on a virtual display with the same profile as the separate window. Chrome can use WebGL on systems with a working Vulkan driver. Some sites may still require a human check or a separate window. After a plugin upgrade, save your work and close all browser panes and the Chrome window in that Space before opening the pane again.

After installation, run `python3 tests/browser-window.e2e.py` to check tab switching, test sign-in, and recovery with one and two panes. Run `python3 tests/browser-cold-start.e2e.py` to check persistent and session cookies across a clean shutdown, SIGTERM and an unavailable keyring. Both tests use a local page and temporary Chrome profiles. For the window test add `--window` on a desktop to test switching both ways, `--require-webgl` to require WebGL 2, or `--no-vulkan` to simulate missing drivers. Use `--widgets` for an online check with the official [Turnstile](https://developers.cloudflare.com/turnstile/troubleshooting/testing/) and [reCAPTCHA](https://developers.google.com/recaptcha/docs/faq) test keys.

The local desktop controls Chrome through a private Unix socket and debugging pipe. Pool checks the live run, terminal and Space on every request. Workers have no access to this integration. Project-specific web testing tools continue to work independently.

Starter profiles are defined in [`harnesses-default-dots/`](harnesses-default-dots/).
Edit the files there and rebuild `herdr-pool` to change the defaults. The binary
embeds the files, so it does not need the checkout at runtime. Profile
initialization copies only missing files and leaves existing settings intact.

The AGY, Codex, OpenCode, and ZCode defaults come from the local `developer`
profiles. Kimi uses its starter config. New profiles have no MCP servers
configured.

### Space folders and policies

By default, **Space folder** follows the current directory of the first
terminal in that Space. After a `cd` there, the next policy dialog and
orchestrator launch use the new path. Switching tabs leaves the Space
folder alone. If no terminal reports a directory, Pool falls back to the
folder Herdr recorded when creating the Space.

The launcher passes the Space folder as `--space`. The focused pane can
supply a different working directory (`--cwd`), such as a Git worktree.
For Git projects, Pool mounts the main repository and its worktrees.
Outside Git, Pool can mount both directories read-write when they differ.

Open **⚙ → Space folder → Edit** beside the Space name. Enter an absolute
directory on the selected machine, or use **Browse** for local folders.
Choose **Save** and reopen the orchestrating harness. Its next launch uses
the saved directory as both `--space` and `--cwd`. Existing terminals keep
their working directories. Workers keep their assigned worktrees.
**Use automatic folder** clears the saved path and follows the first
terminal again. Hover over the button to see the destination.
**Reset to defaults** clears policy overrides and leaves the folder alone.

Each machine stores settings under the Herdr Space ID. Spaces with the same
directory have separate policies and histories. Moving a Space keeps its
account list, enabled profiles, model rules and history. Recreating it as
a new ID creates a separate Space. A Space with a custom account or profile
list can include a native ZCode account or profile that is disabled globally.
API key pool modes still enforce their global limits.

An open orchestrator reads the current Space settings when it checks
capacity and launches a worker. You can change allowed accounts, providers
and profiles without restarting it. Existing workers keep their launch
profile, provider and model. A running OpenCode pool checks eligible keys
for that provider and model before each request or retry. Removing a key
lets its current request finish. A gateway that loses its saved account
settings refuses new attempts until it can read the settings again.

On upgrade, **Adopt folder rules** copies the rules matching the Space's
automatic folder into its ID, provided the Space has no policy overrides.
This is a one-time copy. Other Spaces using that folder keep their own settings.
To do this from the CLI, supply the existing policy path and the target ID.

```bash
herdr-pool space set /projects/example --space-id="$HERDR_POOL_SPACE_ID" --adopt-folder-policy
herdr-pool space set /projects/example --space-id="$HERDR_POOL_SPACE_ID" --folder="/projects/new folder"
herdr-pool space get /projects/example --space-id="$HERDR_POOL_SPACE_ID"
```

Outside a Pool orchestrator, replace `$HERDR_POOL_SPACE_ID` with the actual
Herdr ID. CLI calls without an explicit or inherited ID continue to use
folder policies. For a remote Space, update Pool on that machine before
editing ID-based settings.

### ZCode CLI

Use the [official ZCode CLI](https://github.com/zai-org/ZCode/blob/main/apps/zcode-cli/docs/usage/01-quickstart.md)
and put its executable on the host's PATH. Pool supports the standalone
Linux executable built from the [upstream sources](https://github.com/zai-org/ZCode).
The desktop app and terminal have different entry points.

For a personal Z.AI subscription, create the key under **Personal Coding
Plan** on the [API Keys page](https://z.ai/manage-apikey/apikey-list).
A key from the Standard tab may return a quota snapshot and still fail
inference with error `1113`. Verify the key type and plan status before
retrying. Use **Accounts → ZCODE → Re-auth** to update the existing account.

With ZCode CLI 0.18.4, the Z.AI and BigModel Coding Plan templates offer
`GLM-5.3-Flash`, `GLM-5.3` and `GLM-5.4`, each with `low`, `high` and `max`.
The account API may list additional models. JEV uses only the native choices
permitted by the account and Space. With only Flash enabled, a stale default
of GLM-5.4 cannot select that model. A saved session tied to a disabled
model may require a new conversation or a handoff.

ZCode workers in Core use the official interactive terminal UI. Pool waits
for the model and MCP tools to load before submitting the task. You can
watch tools run and send follow-up messages in the same chat. Worker
history shows the model, reasoning level and JEV selection. **Resume**
restores the original conversation and its transcript on the same account.
Pool checks the saved provider, model and reasoning level before reopening
the terminal. This uses `/usr/bin/python3` with the standard SQLite module.
Use handoff if the selection has changed, verification is unavailable or
you want to change accounts.

The TUI counts every connected MCP server, including ZCode's bundled
plugins. For example, on Linux with CLI 0.18.4 we saw five profile
servers plus six local stdio servers for documents, PDFs, presentations,
spreadsheets, sites and Node REPL. Only the five profile servers came from
the Pool profile. The total depends on the CLI version and enabled plugins.

To test a Pool build with the installed CLI, run
`python3 tests/zcode-native.e2e.py /path/to/herdr-pool`. It uses a temporary
home and a local provider fixture. No account login is needed.

### Herdr Machines

The bottom-left machine picker scopes the Spaces and Agents lists as well as
the usage bar and Pool dialogs. **This computer** shows local data. A remote
machine shows its own Spaces, agents, accounts, limits, models, and profiles.
An unreachable machine does not fall back to local data.

On a connected x86_64 Linux machine without Pool, open **⚙ Pool → Install Herdr
Pool**. The mod uploads Pool source from the desktop checkout through Herdr
Core and opens an installer terminal on the selected machine. The installer
can add missing dependencies with apt on Debian and Ubuntu. Nothing is
synchronized. Set up harnesses and credentials separately on each machine.

### OpenCode workers

Pool checks the selected model and reasoning variant inside the worker sandbox
before sending the task. This check uses `/usr/bin/python3` (standard library
only) and a private, short-lived OpenCode server on loopback. The usual
catalog deadline is five seconds. An unavailable model or unsupported
variant stops the launch. A handoff creates a new session with the saved
task and transcript. Only native resume reuses the previous OpenCode
session ID.

OpenCode can publish a partial catalog while a custom OpenAI-compatible
provider loads. Starting the TUI too early can leave the task in the editor.
For interactive workers with a custom provider and an initial task, Pool
allows up to 12 seconds for each catalog check, first during preflight and
again on the private server that will handle the session. As soon as that
server lists the selected model and variant, Pool connects the TUI with
`--server` and passes the task once via `--prompt`. If the model never
appears, the launch fails without submitting the task. The server closes
when the TUI exits.

### Command Code

1. In **Accounts → + Add account → Command Code**, sign in with a
   [Command Code API key](https://commandcode.ai/settings/keys). Use a plan
   or credit balance with [Provider API access](https://commandcode.ai/docs/provider).
   Pool uses your installed OpenCode CLI. The `cmd` CLI and `cmd login` are optional.
2. Open **Models**. Type part of a name or ID into **Find a model…** to
   search across pages. This search is available on all account catalogs.
   The **Free** filter combines with search. **All on** and **All off**
   apply to the entire catalog, including rows hidden by filters.
3. Enable the models and reasoning levels you want. New accounts start
   with no enabled models. Each model gets its own supported levels.
   Keep the full ID, including any vendor namespace and capitalization.
4. Enable **Herdr** for Spaces using the default account list, or include
   the account explicitly in a Space's account list. Use an OpenCode
   profile for that Space.

Pool checks subscriptions, credits and usage windows through the account's
proxy. It refreshes the model catalog separately. The API key stays in the
account vault. OpenCode connects through a per-session local gateway that
checks the account, model and reasoning level on each request.

Run `python3 tests/commandcode-native.e2e.py` on Linux with Go, bubblewrap
and OpenCode installed to test model selection, streaming and interactive
resume against local fixtures. This test needs no account or API credits.

### Google AI Studio

Add a Gemini API key in **Accounts → API Keys → Google AI Studio**. Model
discovery uses the selected key and proxy. Use **Refresh models** to update
the cached chat catalog after changing keys or proxies.

- **OpenCode** uses the native Google provider. Select a Herdr mode, enable
  the desired models under **Models**, and make sure your Space allows
  the key. Model IDs have the form `google/<model>`.
- **Hindsight** uses Google's OpenAI-compatible chat endpoint. Leave
  **Hindsight** checked for at least one key, then add a Google AI Studio
  model under **Hindsight → Model priority**. This does not change embedding
  routing or the existing model order.

Choose [Pool, Separate or Off](#herdr-key-modes) for each key. For headless
setup use `herdr-pool api-keys google-ai-studio add --stdin` and
`herdr-pool api-keys google-ai-studio models`.

#### Request routing and quotas

Google applies [Gemini API limits](https://ai.google.dev/gemini-api/docs/rate-limits)
per Google Cloud project. Pool assumes each key belongs to a separate project.
If two keys belong to the same project, give both the same **Project** alias in
Accounts before use. For example, `herdr-pool api-keys google-ai-studio set gai-1 --quota-project=research`
assigns a local alias. An empty value clears it. Use only projects authorized
for this workload and respect the [Google APIs terms](https://developers.google.com/terms).

With automatic account selection, Pool rotates requests across eligible projects
for the selected model. A local gateway keeps the actual keys outside the
OpenCode sandbox and uses each key's configured proxy. The Space, model,
effort and explicit launch exclusions stay fixed. Added or revoked Pool keys
take effect on the next attempt. Explicit account selection pins one key.
Hindsight keeps its own key permissions and model priority. Antigravity OAuth
accounts do not participate.

A 429 before generation moves the request to another eligible project.
A project alias prevents repeating a quota failure with another key on the
same project. A project-wide quota affects all models on that project. JEV
skips blocked accounts and drops a model when no eligible key can serve it.

A 503 from an OpenCode request pauses that key for the current model.
The next eligible key can share its proxy. Pool also honors existing shared
outage windows, including ones reported by the Hindsight router. A key
subject to multiple limits must wait until the last of those limits clears.
Pool stops trying more keys after three availability failures (503, 504
or a full response timeout) across at least two independent projects.
If the request fails before output with such failures on two or more
projects, JEV skips that model for new workers for five minutes.
Existing sessions and manual selection keep their usual key limits. A
successful auxiliary request, such as a chat title, cannot cancel the pause.
The quotas command reports active routing pauses in `jev_paused_until`.
See [Automatic retries](#automatic-retries) for timeouts and terminal errors.

- Run `herdr-pool api-keys google-ai-studio quotas` for JSON reports. The
  optional `--import-sessions` flag imports still-active Google 429 errors from
  the last 26 hours of pre-gateway OpenCode sessions. It uses local session
  metadata and structured provider errors and makes no Google requests.
- `observed_limits` comes from provider responses. `local_usage` counts local
  attempts and reported input tokens per minute and per day (RPM, TPM, RPD,
  TPD). A row without a model contains the project total. External clients
  and other machines can consume quota independently. Check
  [AI Studio](https://aistudio.google.com/rate-limit) for current project limits.
- Pool honors provider retry hints. Daily limits default to midnight Pacific
  time and unspecified throttling to one minute. Positive observed limits
  inform future reservations for seven days. The Accounts view shows active
  limits and reset times. The on-disk state in
  `~/.local/share/herdr-pool/quotas/` contains local identifiers, counters
  and quota metadata only. Running OpenCode sessions pick up the gateway
  on their next Pool launch.

### Custom OpenAI-compatible providers

In **Settings → Accounts → API Keys**, choose **Add provider** and enter its
name and the OpenAI API base URL (for example `https://api.example.com/v1`).
Use the base URL without `/chat/completions` and use HTTPS for remote
endpoints to encrypt the key in transit. The new card starts without keys.
Add keys, notes, and proxies on the card.

Use **Refresh models** on the provider card or under **Models** on a key to
load the provider's `/models` catalog with the key's assigned proxy. If the
provider has no catalog or omits a model, enter its exact ID under **Models**,
for example `vendor/model:tag`. For an OpenCode worker, enable the model and
**Herdr** on the key, then allow the key under the Space policy. **Hindsight**
is independent.
Enable it on at least one key and add the model to **Hindsight → Model
priority** to use it for memory. You can also enter a model ID directly in
the Hindsight model picker.

For headless setup, use the provider ID returned by the first command to add
a key and model. Key creation reads from standard input.

```bash
herdr-pool api-keys add-provider --label='Example API' --base-url='https://api.example.com/v1'
herdr-pool api-keys <provider-id> add --stdin
herdr-pool api-keys <provider-id> models
herdr-pool api-keys <provider-id> add-model --id='vendor/model:tag'
```

## CLI Commands (`herdr-pool`)

```bash
herdr-pool status
herdr-pool add agy
herdr-pool add codex
herdr-pool set agy-1 --show-usage=true --allow-herdr=true --proxy=proxy-1
herdr-pool proxy add socks5://user:pass@1.2.3.4:1080
herdr-pool proxy check --all
herdr-pool proxy remove proxy-1
herdr-pool remove codex-1
herdr-pool reconcile
herdr-pool pick agy      # returns highest-quota allow_herdr account + vault_path
herdr-pool pick codex
```

**Settings → Accounts → Repair containers** checks each usage-streamer's HTTP
health endpoint. Podman may report a container as running even when that
endpoint is unreachable. Repair restarts or recreates the failed streamer
using the same account vaults, so accounts sharing it recover together
without signing in again. A provider sign-in error does not trigger a restart.
To repair just one container, use `herdr-pool reconcile --container usage-streamer-2`.

### Account models

Use **Settings → Accounts → Models** to enable models for an account. New
accounts and new provider models default to off. **Enable all** applies only
to the models currently listed. A Space can further restrict those models,
but cannot enable a model that is off globally.

Use **Refresh models** in an account's model list, Space policy, or Limits
view to fetch the latest catalog from the provider. Refreshing does not
change model selections, effort settings, or notes. In a JEV priority list, **Refresh**
updates the catalog of decision models for connected providers.

On upgrade from the old denylist format, enable the models you want to keep
using. The old format did not record explicit opt-ins. For scripts, use
`herdr-pool set <account-id> --enable-model=<id>` or replace the list with
`--enabled-models=<id,...>`. An empty `--enabled-models=` disables all models.

### JEV model priority

In **Settings → Accounts**, enable **JEV** for the native OpenCode accounts
and TypeSafe keys you want to use. The setting is independent of Herdr and
Hindsight. Both JEV lists use these credentials. A configured TypeSafe key
override or direct OpenCode key replaces the respective shared credentials.
An environment-only TypeSafe setup works until you configure shared keys.

| Settings tab | Decision | Initial model |
|---|---|---|
| JEV Router | Choose an agent profile, model and effort for a task | Existing JEV provider and model |
| Model Info | Match an unresolved model to public catalog data during refresh | OpenCode Zen `jev-1.13-free` |

Use **+ Add model** to pick a provider, model and position. Drag the grip
to change priority, toggle a row to skip it, or use **Edit** to replace or
remove it. Each list saves immediately. The first enabled row with usable
credentials runs first. On failure Pool tries other eligible credentials for
that row and then the remaining enabled rows in order. A successful answer,
including an explicit no-match decision, ends the search. Adding a paid
model allows requests to it when its turn arrives, including background
matching for Model Info. Clearing a list disables that decision. To select
agents manually, turn off automatic JEV routing in the Space policy.

The two lists are local to the machine. They are stored separately in
`~/.config/herdr-pool/jev-router-priority.json` and `jev-cards-priority.json`.
The legacy provider and model flags apply only before saving the router list.
An edit must supply the current revision and the full ordered array of
`{id, provider, model, enabled}` rows. The commands below read the lists,
refresh the decision catalog and test each connection. Tests send an
example request to the configured providers.

```bash
herdr-pool jev priority --scope=router
herdr-pool jev priority --scope=cards --refresh
herdr-pool jev test
herdr-pool jev test --cards
```

### JEV routing prompts

Open **Settings → JEV Router → Routing prompts**, edit either field and
select **Save prompts**. The profile field guides the choice of profile and
harness. The model field guides the choice of model and reasoning effort.
Clearing a field restores its built-in instructions. Both fields start empty.

Pool sends each prompt only with its corresponding System One question,
including during shortlisting and fallback. The instructions are preferences.
Account, model and effort restrictions still come from Pool. There is no
extra decision call. Model Info matching and worker prompts are unaffected.

With a model prompt, Pool labels each known free effort in the question
and in **Model Info**. `highest=1` marks the highest effort available for
that model on its harness, and `highest=0` marks a lower effort. Pool leaves
unranked levels, unknown pricing and default-only options unmarked. The
router still sees and can choose every enabled option.

The built-in instructions ask JEV to check the required provider, input,
output and capabilities first. Once the task fits, extra context has no
weight. JEV compares coding scores for implementation, coding and reasoning
for review, agentic scores for tool use and instruction following for
strict output requirements. A manual score counts when the corresponding
published field is missing. Compare a metric across candidates at the
applicable effort. Adding unrelated scores would obscure these differences.

For skills measured in both tiers, Pool supplies the best paid and free
scores side by side, skipping routes with low reserves. Repeated efforts
give a model no extra weight. A difference of up to three points counts
as a near tie. The comparison flags a higher score with unknown pricing
separately. JEV still checks each candidate against the actual task.

JEV prefers a paid model when the relevant skills are comparable. A
clearly stronger free model can win, as can a suitable free model if
requested or if every suitable paid option is unavailable or low on quota.
Pool marks an effort `reserve=low` only when **every** eligible account
for it has less than 10% remaining in an applicable quota window. Unknown
balances and credit-only routes do not establish a low reserve. Only the
flag is sent to JEV. The configured minimum quota still excludes exhausted
accounts before routing.

The model prompt can refine the task criteria and preferred effort for
free models. For example, the following prompt
keeps the effort choice separate from the model comparison.

```text
Check hard requirements first. A screenshot requires image input. Use context size only to decide whether the actual input fits. Never reward a larger window for unused capacity.
Next check quota. When all suitable paid routes have reserve=low or none are available, use a fitting free model. When the task asks for free, choose the strongest suitable free model.
With normal quota, make the strongest suitable paid model your default. Use task scores to compare skill. Give the best free model the job if it wins clearly on the relevant skills. A 1-3 point lead is a near tie, so favor paid.
For code work, compare the code score of EVERY eligible model including models with no @effort. A score marked ~ still counts. Use manual scores too. Where quality data is missing, use the closest release of the same model only as a rough guide, then your own knowledge. Keep actual limits and settings.
Apply this last rule only within the chosen free model. Always choose its highest available reasoning effort on this harness even for trivial tasks. If no effort is listed, use the default. If ranked, select highest=1. Never select highest=0. Never switch to a weaker model to get an effort label.
```

To set just the free effort preference from a shell, run

```bash
herdr-pool config set --jev-model-prompt="For free models, choose the highest listed effort."
```

### JEV model cards

Open **Accounts → Models → Info** or **Space policy → Models → Info**.
Choose an effort to inspect its local limits, reference capabilities, scores,
source freshness and the JSON entry used by JEV. Selecting a chip only changes
the preview. Unavailable or disabled accounts show a preview when possible.
**Note** stays in settings and in the manual catalog. JEV never sees it.

Pool checks the Space policy, profiles, enabled accounts, models, efforts and
current quotas first. JEV selects a compatible profile and a
`harness::model@effort` option in one decision. Above System One's
[255 options per question](https://api.typesafe.ai/openapi.json), JEV first
shortlists candidates within each harness. With one possible pair the choice
is local. Pool then selects and verifies the account. A missing effort
suffix keeps the harness default. An explicit `@off` disables reasoning.

The four groups in a model criterion have distinct sources.

| Group | Meaning |
|---|---|
| `pool` | Access tier, context or input limit, maximum output, image input. These come from eligible Pool accounts for this effort. Conflicting limits become unknown. |
| `ref` | Provider or first-party tool and structured output declarations from [Models.dev](https://github.com/anomalyco/models.dev#api). These are reference capabilities, with no guarantee about the endpoint. |
| `base` | [BenchLM](https://benchlm.ai/data/access) coding, agentic, reasoning and instruction-following scores for the verified model release. `~` marks weaker evidence and `*` marks sensitivity to settings. |
| `mode` | [Artificial Analysis](https://artificialanalysis.ai/data-api/docs/reference) Intelligence Index v5 for a matching effort. `fc2` is FrontierCode 2.0 for the selected Codex effort. The configured free feeds do not confirm this binding. |

`?` means unknown. A score of zero stays zero. Scores are never summed or
copied across reasoning levels. A provider alias with no confirmed model
identity keeps its local limits and can still be selected.

**Sources** also shows related measurements under **Reference only**.
Each has the source ID, publication's release date and any reported
effort. Values for a different date, an unselected effort or an
unspecified configuration stay out of JEV and leave manual fields alone.
For example, a generic `Reasoning` score cannot establish a `high` score.

To fill gaps, open **Accounts → Models → Info → Fill missing**. The editor
shows unknown fields and your existing manual entries for this model.
Published scores, including estimates, zeroes and negative capability
flags, are read-only. You can enter **Tools** and **JSON** as yes or no
and scores from 0 to 100. Base scores apply to all efforts on the same
machine, harness and full provider model ID. **AA5** requires a selected
or verified fixed effort. **FC2** also requires Codex. A manual value does
not change the launch configuration, access, limits or model identity.

Use **Save** to apply edits or **Clear** and **Save** to remove a manual
value. JEV sees the number and a `manual(...)` marker identifying the
unverified fields. Personal model notes stay private. Refresh continues
to check gaps in the automatic data. Each matching source value permanently
replaces its manual fallback. A failed check or an empty result preserves
other entries. A verified change of release retires the old entries.

Open **⚙ → Model Info** on the computer running Pool. Use **Get key ↗** to
open [BenchLM Data](https://data.benchlm.ai/account) or
[Artificial Analysis](https://artificialanalysis.ai/api-key-management-redirect).
Paste the key and click **Save** or press Enter. **Key saved** confirms local
storage. To change it, paste a new key and click **Replace**. Both sources
are optional. Models.dev is built in.

**JEV Router → Model Knowledge Sources** shows coverage and refresh status.
**Manage keys** opens the same **Model Info** tab.
Only enable a source if your usage terms permit sharing its scores with
the selected JEV backend. Source keys stay in the local machine's
`~/.config/herdr-pool/model-card-keys/` directory, separate from account sync.
**Clear** removes that key and its cached ratings.

Open **Model Info → Automatic model matches** to see verified aliases.
**JEV** shows alternate IDs approved by the Model Info priority list.
**Unmatched** shows unresolved entries. **All** includes direct matches.
The status of each source indicates whether it supplied the reference or
scores. A confirmed match may still have missing scores.

Exact IDs are looked up directly. For different names, Pool gathers public
candidates for enabled models and asks JEV to choose one or abstain. JEV
sees only public model identifiers and dates. Private endpoints, account
names, notes and tasks stay local to the matcher. There are no manual
model mappings. The updater ignores any legacy override file and drops
scores that depended on an unconfirmed override.

* For Models.dev, missing public references are checked against the public
  OpenRouter, OpenCode Go and Zen catalogs. When the provider labels a
  versioned family as current, Pool checks the maker's catalog as well.
  Duplicate public IDs for the same release yield one choice. Retired IDs
  are excluded from alias discovery. If only marketplace dates differ,
  the provider catalogs must agree on an exact versioned ID and a unique
  matching maker record must predate or match both listings. JEV still
  confirms that record. Ambiguous releases stay unresolved.
* For an enabled OpenRouter `~maker/family-latest` route, the updater
  checks the public [provider catalog](https://openrouter.ai/api/v1/models)
  hourly. An explicit `alias_target.slug` must point to a unique version
  in the same family and tier in that response. For a `:free` route,
  Pool requires the corresponding free model. JEV confirms the exact
  Models.dev reference. A changed or expired redirect loses its scores
  until verified. A rolling ID with no verified release stays read-only.
  Selection never contacts the provider for this check.
* For BenchLM, Pool tries the direct feed first. It can search the
  [model catalog](https://data.benchlm.ai/openapi.json) for up to eight
  missing public IDs per refresh. Alternate keys need evidence from the
  published model name or release reference. Pool checks the chosen key
  against the score feed before using its scores.
* For Artificial Analysis, Pool searches the pages it already downloaded.
  A score must match the verified creator, release and requested effort.
  An unnamed provider default does not establish a reasoning level. Pool
  keeps cache entries separate when the same model ID has different release
  dates, even if a single source request covers both.

Pool tries the configured backends in order when a request fails. An
explicit no-match ends that decision. A failed JEV request is retried
after an hour. A match affects only the reference card. The launch model,
account settings, access tier and local limits stay the same.

When a provider removes a selected model from its catalog, the route
leaves the active list and JEV choices on catalog refresh. The saved
selection can apply again if the provider restores the same ID. A paid
variant with a different ID stays unselected.

For the official Sandbase API, catalog refresh can also look up the
selected IDs in the provider's [model details](https://www.sandbase.ai/docs/for-agents/models).
If the detail omits the context window, Pool checks the [public model list](https://api.sandbase.ai/api/models?type=llm)
once per refresh and requires the same model name and ID. Pool also uses
the provider's output limit, image support and prices. A free listing can
still require account credit. A listing's creation date cannot identify
the release behind an undated alias. Select a dated ID to pin the version.

The shared snapshot lives at `~/.local/share/herdr-pool/model-cards/cards.json`.
Pool tracks models enabled by global JEV defaults or any JEV Space,
including models in a temporary cooldown. Each Space keeps its own launch
permissions. Settings changes trigger background maintenance. The
local usage bar also checks for due work at startup and every 15 minutes.
Fresh and missing entries are checked after seven days, partial entries
after three. Transient errors keep the last successful data for up to 14 days.
The updater respects rate limits and reserves 20% for new entries and manual
refreshes. Models.dev uses provider shards and AA uses a paginated catalog.
Pool only stores the matching rows. Neither viewing a card nor launching a
worker contacts any of the three sources.

```bash
herdr-pool jev cards status
herdr-pool jev cards aliases
herdr-pool jev cards show --harness codex --model gpt-6-luna --account codex-1
herdr-pool jev cards show --harness codex --model gpt-6-luna --space "$PWD" --space-id "$HERDR_POOL_SPACE_ID"
herdr-pool jev cards refresh --due
herdr-pool jev cards refresh --background
herdr-pool jev cards set-key benchlm --stdin < /path/to/private-key
herdr-pool jev cards set-key aa --file /path/to/other-private-key
herdr-pool jev cards clear-key aa
```

## Auto-start after host reboot

Herdr automatically runs `herdr-pool reconcile` on startup. To also auto-start containers before opening Herdr:

```bash
systemctl --user enable --now podman-restart.service
```

## Shared API Keys

**Accounts → API Keys** holds built-in and custom provider keys. Each provider
starts collapsed here and in **Space Policy → Allowed Accounts**. Click its
name or arrow to show or hide its keys. You can open several providers at
once. Saving a setting keeps the groups open until you close the dialog.
**Herdr for Pool** stays accessible on the header when the pool has members.

Existing OpenRouter keys stay in the shared list. The legacy JEV TypeSafe settings key
is moved into that list for TypeSafe when it is first opened or edited. Key
files (`openrouter.json` and `typesafe.json` under `~/.config/herdr-pool/`) are
written with mode `0600`. The app and status commands show only masked keys.
Click a masked key in Accounts or an override list to copy the full key.
Use **+ Note** beside an API key to record its
owner, email, phone number, or other context. These notes are visible in
Accounts only and do not influence routing.

OpenRouter, Google AI Studio, and custom OpenAI-compatible providers share
one OpenCode model list across their keys by default. Change **Share model selection
across keys** on the provider card to edit keys individually. Under **Space
Policy → Allowed Accounts**, choose **Inherit**, **Shared**, or **Per key**
for each provider's model selection. Changing modes preserves the
lists and overrides from the other mode. Key permissions, proxy settings,
and Hindsight model priority are independent of this setting.

### Herdr key modes

Each Google AI Studio, OpenRouter and custom OpenAI-compatible provider card
has its own pool. **+ Add to Pool** and Enter add a key to that pool. The
arrow beside the button lets you choose **Separate** or **Off** first.
Existing keys keep their permissions. Use the counts above the list to
filter keys by mode. A key in cooldown still counts toward its chosen mode.

Use **Herdr for Pool** to pause or resume the whole pool at once. The
checkbox covers filtered and pending members. New or returning Pool keys
follow its current state. An empty pool remembers its setting. Each
**Separate** key has its own **Herdr** checkbox. **Off** hides the checkbox.

| Mode | Herdr access | Automatic launches and retries | Explicit selection |
|---|---|---|---|
| Pool | Shared checkbox on | Eligible | Allowed |
| Separate | Personal checkbox on | Excluded | Allowed |
| Pool or Separate | Its checkbox off | Excluded | Unavailable |
| Off | Disabled | Excluded | Unavailable |

A key remembers its last Separate setting through Pool and Off. On its
first move from a paused pool to Separate the checkbox starts unchecked.
Other new Separate keys start enabled. Pausing a key preserves membership,
models, proxy, notes, Space restrictions and Hindsight access. It takes
effect before the next request or retry. A response in progress can finish.

Choose **Separate** to reserve a key for yourself. In **Launch Team Lead
Orchestrator → OpenCode**, select its account instead of **Launch Auto**.
An explicit launch pins one key, even if it belongs to Pool. JEV never
includes Separate keys when calculating available models or retry times.
A Space that requires JEV still requires automatic selection for its workers.
Enable the desired models under **Models**. Space permissions, model choices,
reasoning effort and cooldowns apply to every launch.

In **Agents**, `developer (gai-pool) · google/gemini-3.6-flash` means the
gateway can choose an eligible Google AI Studio key for each request. The
model stays fixed for that session. OpenRouter uses `or-pool`, and custom
providers show their name followed by `pool`. Explicit launches show the selected
account. In `herdr-pool sessions`, `account_id` identifies the account
chosen at launch, which can differ from the key serving a given request.

**Hindsight** starts enabled and has its own checkbox. Clear it to reserve a
key exclusively for Herdr. The Herdr switch leaves the Hindsight setting
and observed cooldowns intact. TypeSafe is a JEV credential only.
Service-only overrides have no Herdr mode.

Use `--pool-mode=pool|separate|off` with `api-keys <provider> add`,
`set`, or `add-provider --stdin`. Filling a pending key keeps its settings.
Use `--expect-pool-mode` with a mode change to reject stale edits.

```bash
herdr-pool api-keys google-ai-studio pool-herdr --enabled=false
herdr-pool api-keys openrouter set or-2 --pool-mode=separate --separate-herdr=false
herdr-pool api-keys openrouter set or-2 --separate-herdr=true
```

**Sync** lists the pool switch separately. Select it explicitly when
copying a pause. A paused key can only fill a slot with Herdr access
disabled. Older destinations skip transfers that cannot preserve a pause.

### Automatic retries

The OpenCode gateway keeps the provider and model fixed for the launch.
Before output starts, a connection failure, empty response, timeout or HTTP
401, 402, 403, 408, 429 or 5xx can move the same request to the next eligible
key. A standalone numeric error in the first SSE event can also trigger a
switch, even if the HTTP status was 200. The gateway inspects up to 64 KiB
of the initial stream and skips keepalive comments within that prefix.
It preserves ambiguous events and never replays output sent to OpenCode.

Each key gets at most one attempt per request. The gateway rechecks access,
the Space policy and the configured proxy before each attempt. It switches
without sleeping or waiting for a cooldown to expire. Keys can share a
proxy. Only a known shared limit, such as a configured Google project
quota or an exhausted OpenRouter free tier, can exclude multiple keys.

Connection setup, including proxy negotiation and TLS, has a **15 second**
limit and counts toward the initial response deadline. Google AI Studio
gets up to **120 seconds per key** and **240 seconds per request** across
all attempts. A pinned key gets one 120 second attempt. Fast failures can
rotate sooner. Google quota details on a 429 have up to 500 ms within this
window. Other providers share **60 seconds** across all attempts. A stream
can continue beyond the deadline once its first event arrives. Canceling
stops the request. The provider may still charge for earlier work.

**Initial response deadline reached** stops the turn even if untried keys
remain. Google reports the number of attempts and the last HTTP failure
when available. A silent key that had at least 90% of its window gets a short
cooldown. A fallback that only had a fraction of the window remains
eligible. Canceling a request leaves key health unchanged.

On Linux with OpenCode, Go and Bubblewrap, run
`python3 tests/google-deadline-native.e2e.py` to test a 65 second first
response, a retry after a silent key, the total time limit and a handoff
after repeated 503s. The test uses local fixtures for Google and JEV and
takes a little over seven minutes. Use `--scenario slow`, `--scenario failover`,
`--scenario budget` or `--scenario outage` to run a single case.

When every eligible key is unavailable, the gateway returns **Pool exhausted**
with the earliest known reset time. An explicit selection returns
**Account unavailable** and never tries another key. Both stop the current
turn with a local HTTP 400 and `X-Should-Retry: false`. The chat stays open.
Pool activity retains the actual upstream codes. To pick up gateway changes,
relaunch or resume the affected OpenCode worker. The parent orchestrator
can stay open.

### Live API pool activity

In **Agents**, right-click a running OpenCode agent or nested helper using
an API-key gateway, or click **Pool** on its row. **Pool activity** shows the
model, accounts serving requests right now, and the most recent 96 events
for this launch. When idle, the last account used is shown separately.
An explicit handoff to a different model also shows the previous model.
The account list refreshes on activity and about every three seconds while
idle. An older gateway can only rotate among the keys it started with.
If the monitor reports that limitation, resume or relaunch that worker once
to pick up new keys.

**Attempts** groups each attempt into one row and shows the previous key
on a retry. **All events** shows each transition, newest first. Hover over
a row for the full account name and details.

- **OpenCode requests** counts calls received from the client. A retry in
  the OpenCode terminal creates a new request number. **Attempts** counts
  upstream calls and **Pool retries** counts additional attempts under the
  same request number. Three requests with one attempt each therefore
  show zero Pool retries.
- **Blocked** counts requests refused locally before any upstream attempt.
  **Errors** counts failed attempts, including timeouts and failures
  followed by a successful retry. The timeline distinguishes provider HTTP
  codes, network failures, in-stream errors and the local response deadline.
- **Slow** highlights a wait of 15 seconds or longer. The gateway reports
  the remaining time before output starts. An eligible idle key has no
  observed cooldown. Its next request may still fail.
- After a failure, an open monitor can also show the retry notice currently
  visible in the busy OpenCode terminal. The local CLI checks the terminal
  identity and reads the current screen only. It returns just the attempt
  number and optional countdown. Missing or ambiguous notices are omitted.
  Older gateways that do not report deadlines have a relaunch hint.
- A shared pause and a JEV routing pause have separate countdowns. Google usage is observed locally
  per project, so keys on the same project can show the same counts.
- Gateway events arrive as they happen. Shared cooldowns refresh about
  every three seconds. The monitor sends no provider requests and stores
  no prompts, response text or API keys in the event history.

Launches started before this feature have no event history. For recognized
pools the window shows shared observations under the current Space policy.
The next launch gets full monitoring.

### API keys in one Space

Open **⚙** beside the Space name and scroll to **Allowed Accounts**.
Clear **Herdr for Pool** to pause that provider's pool in this Space.
Expand Google AI Studio, OpenRouter or a custom provider to change key
modes. Each **Separate** key has its own **Herdr** checkbox for manual
launches. **Off** keys have none. The **All / Pool / Separate / Off**
counts keep paused and cooling keys in their configured groups.

These settings follow the [Space ID](#space-folders-and-policies), even
when two Spaces use the same folder. Launch menus, JEV and the OpenCode
gateway check the Space's permissions. Other Spaces, global Accounts and
Hindsight are unchanged. You can edit Space settings during a global
pause. The key stays unavailable until global Accounts permits access,
and any local pause still applies then.

Spaces inherit the global mode by default. A global **Separate** key can
only be **Separate** or **Off** in a Space. A global **Off** key stays off.
A paused key stays unavailable and keeps its place in a custom Space list.
Use **Inherit** on a key to remove its local mode restriction. This keeps
the account list, checkbox preferences and model choices. As in global
Accounts, a first move directly from a paused pool to **Separate** starts
unchecked. Returning to **Separate** restores the last personal choice.

Checking **Use global account list** includes new keys automatically and
sets aside the custom list's provider Pool pauses. The provider checkboxes
then follow Global Accounts. You can still add a Space pause while using
the global list. Returning to the custom list restores the saved pauses
and keeps any new ones. Per-key restrictions apply in both modes.
In a custom list, click **Listed**
or **Excluded** to change membership. Choosing **Pool** or **Separate** also
includes the key in that list. **Off** and **Inherit** leave membership intact.

For example, adding a third key in global Accounts can leave two accounts
in **Pool activity** if this Space lists only the first two. The provider
header and the monitor show how many Pool keys the custom list excludes.
Expand the provider in the Space settings and choose **Pool** on the third
key to include it. Other Spaces keep their own lists.

```bash
# Reserve this key for manual launches in the example Space.
herdr-pool space set /projects/example --space-id="$HERDR_POOL_SPACE_ID" --api-key-mode=gai-1=separate

# Pause the rest of the Google pool in just this Space.
herdr-pool space set /projects/example --space-id="$HERDR_POOL_SPACE_ID" --api-pool-herdr=google-ai-studio=false

# Pause manual access to the Separate key as well.
herdr-pool space set /projects/example --space-id="$HERDR_POOL_SPACE_ID" --api-separate-herdr=gai-1=false

# Clear both access preferences, then remove the key's local mode restriction.
herdr-pool space set /projects/example --space-id="$HERDR_POOL_SPACE_ID" --api-pool-herdr=google-ai-studio=inherit --api-separate-herdr=gai-1=inherit
herdr-pool space set /projects/example --space-id="$HERDR_POOL_SPACE_ID" --api-key-mode=gai-1=inherit
```

Both access flags accept `true`, `false` and `inherit`. The mode flag also
accepts `pool` and `off`. In `space get`, `configured_api_key_modes` shows
membership and `effective_api_key_modes` applies all access switches.
Older Pool CLIs retain their existing controls until updated.

### OpenRouter and custom API routing

The local gateway gives OpenCode a temporary token and keeps provider keys
outside the sandbox. During automatic launches it distributes requests
over eligible keys for the same provider and model, using each key's proxy.
[Automatic retries](#automatic-retries) move to another eligible account
after a key-specific failure. Revoking access applies to the next attempt.

[OpenRouter limits](https://openrouter.ai/docs/api/reference/limits) can
apply globally. A free-tier 429 with exhausted rate-limit headers pauses
all OpenRouter `:free` models and `openrouter/free` together. For
[OpenAI-style headers](https://developers.openai.com/api/docs/guides/rate-limits),
Pool reads the retry time and exhausted request or token windows. Without a
usable reset hint the default is 60 seconds for 429, five minutes for
401/402/403 and 30 seconds for other temporary key failures.
The displayed time is a local retry estimate. External usage can affect it.
Pool and Hindsight share cooldowns for shared keys on this machine.
Run `herdr-hindsight rebuild` once after upgrading the sidecar.

JEV uses enabled TypeSafe keys and can try the same JEV model with another key.
Hindsight rotates enabled OpenRouter keys and tries another key for the same
model before trying a lower-ranked model. Each service can use its own override
set instead. An enabled override never borrows the shared keys for that provider,
even when the override is empty or all its keys are disabled. Turning it off
restores the shared set without deleting the overrides.

From the CLI, use `herdr-pool api-keys <openrouter|typesafe> list`. To add a key,
pipe it into `herdr-pool api-keys <provider> add --stdin` (add `--override` for
a service-only key). Run `herdr-pool api-keys <provider> override --enabled=false`
to switch back to the shared keys.

## Hindsight Persistent Memory + `opencode-router` (`podman-compose`)

To enable persistent cross-session memory, add `http://127.0.0.1:8888/mcp/` as an MCP server in the desired profile ([compose/hindsight/podman-compose.yml](compose/hindsight/podman-compose.yml)). The built-in Go sidecar ([cmd/opencode-router/](cmd/opencode-router/)) routes Hindsight chat requests through an ordered list of models. It tries enabled models from top to bottom, using eligible keys and their assigned proxies, and falls back on rate limits, upstream failures, and timeouts.

Built-in AGY, Codex, ZCode, OpenCode, and Kimi orchestrator profiles already
include this Hindsight MCP. Pool finds the project from the launch directory
(`--cwd`), using the focused pane in the active tab when available. Space
policy and native chat history keep their existing keys.

For disposable test launches set `HERDR_POOL_DISABLE_HINDSIGHT=1`.
Pool also recognizes its own `herdr-pool/.verify-cache.*` and
`herdr-pool/.zcode-qa.*` scratch directories. These launches omit the
Hindsight MCP server, bank marker and automatic provisioning. A profile
whose Hindsight server is explicitly disabled also skips provisioning.
Project names such as `space` and `work` are unaffected. Explicit
`hindsight bank`, `ensure` and `bind` commands remain available.

### Keeping project memory across moves

The first launch with Hindsight saves a permanent bank ID with a random
suffix in a local file. Only the ID travels with the project. Memories stay
on the Hindsight server.

| Project | Bank file | What shares the bank |
|---|---|---|
| Git | `herdr-hindsight-bank` in [Git's common directory](https://git-scm.com/docs/git-worktree#_details), usually `.git/herdr-hindsight-bank` | All subdirectories, branches and linked worktrees |
| Outside Git | `.herdr-hindsight-bank` in the launch directory | Launches in that directory |

Moving or renaming the whole project keeps the bank. If you move a main
checkout with linked worktrees, run `git worktree repair` in its new location.
A fresh clone or a different project at the old path gets a fresh ID. A full
filesystem copy **including the bank file** shares memory with the original.
For an independent copy, omit that file when copying.

Run `herdr-pool hindsight bank --cwd /path/to/project` to initialize or read
the local ID and see `project_dir`, `bank_file`, `bank_id` and the MCP URL.
This command works offline. `herdr-pool hindsight ensure` also checks the
server and creates the bank if missing. A damaged or unreadable ID file
stops the launch so you can restore it. Pool scopes the staged MCP URL on
each launch and leaves the shared profile unchanged. Relaunch running agents
to load a changed binding. Worker resume and handoff use the original
working directory. If Pool can verify the repository and a retained local
branch, it can recreate a removed Herdr worktree at the saved path. For
older runs, the project bank must match and the branch must have the same
name as the worktree path relative to the repository's worktree directory.
Pool leaves occupied paths untouched. Only committed changes survive removal.

**Reconnecting an existing project bank.** Before first use in a fresh
clone, or when upgrading from a directory-based ID, verify the project bank
ID in the Hindsight UI or the original checkout. Save it locally with
`herdr-pool hindsight bind --cwd /path/to/project --bank-id <project-bank-id>`.
This command accepts project IDs with a 24-character hex suffix. It works
offline, leaves server data untouched and refuses to replace a different
binding. Pool never picks an old bank from a reused path. Legacy Space banks
with 8-character suffixes can contain records from several projects. Review
those records before copying any of them to a project bank.

### Running the memory service

The memory container uses a 2 GiB shared-memory limit for PostgreSQL index
builds. Earlier versions of the startup script may also have pinned the router
container ID in `hindsight-memory`. If a bank fails with `could not resize shared memory segment`
or a router rebuild reports that dependency, back up the existing volume and
recreate only the memory service once during a quiet period. This briefly
interrupts MCP and keeps the existing named volume. The router stays up.

```bash
podman-compose -f compose/hindsight/podman-compose.yml up -d --no-deps --no-build --force-recreate hindsight
```

Then run `herdr-hindsight rebuild` to apply the updated router. Keep
`--no-deps` on direct Compose launches so future router updates can keep
the memory service running.

For routine stack management, use `herdr-hindsight`.

```bash
herdr-hindsight start     # builds opencode-router if needed + starts podman-compose stack
herdr-hindsight status
herdr-hindsight rebuild   # update the router image and recreate its sidecar
herdr-hindsight stop
# or directly:
podman-compose -f compose/hindsight/podman-compose.yml up -d --no-deps
```

- Configure the loopback MCP endpoint `http://127.0.0.1:8888/mcp/` under **Herdr Pool → Profiles → Edit → MCP Servers**. Pool supplies the project bank ID at launch.
- **Hindsight Web UI:** `http://127.0.0.1:9999`
- **Router live status & UI tab:** `http://127.0.0.1:8787/status` and **Herdr Pool → Hindsight** tab
- **Model priority:** use **Herdr Pool → Hindsight → Add model** to select a provider, model, and supported reasoning level. Drag rows to reorder them or disable them without deleting them. Completed edits take effect on the next routed request without a restart. Requests already in flight keep their original order, including for fallbacks.
- **Data volume:** named Podman volume `hindsight-data` mounted at `/home/hindsight/.pg0` (rootless UID-1000 safe).

On upgrade, rebuild the router image once with `herdr-hindsight rebuild`. The
tab starts with the existing models, in their current order, including rows
disabled by the former provider switches. The first edit saves the full ordered
list in `~/.config/herdr-pool/hindsight-model-priority.json`. Legacy
`chat_models` and `OPENCODE_ROUTER_MODELS` are consulted only until that first
edit. The ordered chat list does not change embedding routes or a Hindsight
instance configured in `.env` to bypass the sidecar.

`herdr-pool router models` shows the current entries, revision, and provider
catalogs without exposing credentials. To replace the list from a script, use
`herdr-pool router set-models --revision=N --entries-json='<array>'`, where
`N` is the revision you read. A concurrent edit invalidates the old revision.
An empty array is an explicit empty list, not a reset to defaults.

To use **Command Code**, open **Hindsight → Model priority → Add model**,
open the **Provider** dropdown and choose **Command Code**. Search by model
name or ID, then choose a supported reasoning level and position. The
router uses the key and proxy from **Accounts → Command Code**. Keep usage
monitoring enabled to load the plan's Chat Completions catalog. Hindsight
has its own priority list, independent of the worker model and effort
selections. Only enabled priority entries route requests to Command Code.
For scripted edits, use `"provider":"commandcode"` and the exact model ID,
such as `"model":"reflection/beam-contributor:free"`, without a provider prefix.

OpenCode Go and Zen use their OpenCode account credentials.
OpenRouter and additional API-key providers use their Accounts key stores.
The settings flow stores custom provider metadata and catalog in
`~/.config/herdr-pool/hindsight-api-providers.json` and stores keys
separately in `<provider-id>.json`. Existing hand-written manifests still
work. For example:

```json
{
  "providers": [{
    "id": "example-api",
    "label": "Example API",
    "base_url": "https://api.example.com/v1",
    "reasoning_format": "openai",
    "models": [{
      "id": "example-model",
      "name": "Example Model",
      "reasoning_levels": ["low", "medium", "high"]
    }]
  }]
}
```

Set `reasoning_format` to `openai` for `reasoning_effort`, `openrouter` for
`reasoning.effort`, or omit it if the provider does not accept a reasoning
setting. TypeSafe remains a JEV-only provider.
