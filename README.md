# Herdr Usage Pool & Streamers

Dynamic, ultra-lightweight Podman account pool (`herdr-pool`) + multi-harness quota streamers (`AGY` + `Codex`) + adaptive native Herdr App footer bar with built-in Settings and one-click browser OAuth.

## Architecture

- **`herdr-pool`** (`~/.local/bin/herdr-pool`, built from `cmd/herdr-pool/`):
  - Stores account registry in `~/.config/herdr-pool/accounts.json`.
  - Stores each account's OAuth credentials in its own isolated vault (`~/.local/share/herdr-pool/vaults/<account-id>/`, `0700`).
  - Dynamically spawns, updates, and removes hardened `usage-streamer-<N>` Podman containers (`--read-only`, `--cap-drop ALL`, `no-new-privileges`, `mem=512m`, `pids=128`, loopback-only `127.0.0.1:18701+`).
  - **Strict packing rule:** each container holds **at most 1 account per harness** (e.g. `1 AGY + 1 CODEX`), so container count is `max(active accounts per harness)`. Empty containers are automatically removed.
  - Deleting an account stops/updates its container and permanently wipes its OAuth vault directory.
- **`usage-streamer-daemon`** (`daemon/` inside `localhost/usage-streamer:latest`):
  - Polls `agy usage --json` (Antigravity) and ChatGPT `wham/usage` directly (OpenAI Codex, 60s default with `Retry-After` backoff and automatic `codex` token refresh on expiry/401).
  - Exposes `/usage`, `/health`, `/auth/start`, `/auth/submit`, `/auth/cancel` per account slot.
  - Supports browser OAuth from Herdr:
    - **AGY:** opens Google OAuth URL → paste authorization code.
    - **Codex:** opens ChatGPT OAuth URL → paste `http://localhost:1455/auth/callback?...` redirect URL.
- **Herdr Mod & Layout** (`herdr/mods/usage-bar/`, `herdr/layouts/main-usage.json`):
  - Leftmost `⚙` Settings button opens account & proxy management:
    - **Proxy Pools (SOCKS5)** at the top: add/remove SOCKS5 proxies, auto-check exit IP + ping with 4-color health indicator (gray = checking/unchecked, green = fast `≤600ms`, yellow = slow `>600ms`, red = failed).
    - **Accounts**: `+ Add AGY`, `+ Add Codex`, `↑ Import OAuth`, per-account **Proxy picker popover**, `Usage` & `Herdr` checkboxes, inline `Sign in`, and 2-click `Delete`.
  - Adaptive footer pills ordered `AGY 1, AGY 2, ..., CODEX 1, CODEX 2, ...` showing live 5h & weekly limits.

## Quick Setup

```bash
./scripts/install-herdr.sh
```

Or rebuild the container image manually:

```bash
podman build -t localhost/usage-streamer:latest .
herdr-pool reconcile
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

## Auto-start after host reboot

Herdr automatically runs `herdr-pool reconcile` on startup. To also auto-start containers before opening Herdr:

```bash
systemctl --user enable --now podman-restart.service
```
