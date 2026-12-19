#!/usr/bin/env bash
# Upload a source-only install bundle through the already connected Herdr Core.
set -euo pipefail

machine=${1:?Usage: stage-remote-pool.sh MACHINE}
repo_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
hc_bin="$HOME/.local/bin/hc"
if [[ ! -x "$hc_bin" ]]; then hc_bin=hc; fi

# Read tracked source from this checkout, including any local source changes.
# Do not archive .git, local profiles, vaults, compose .env, or other untracked files.
{
  git -C "$repo_dir" ls-files -z -- Containerfile go.mod go.sum shared cmd/herdr-pool cmd/opencode-router \
    internal/apipool internal/hindroute internal/geminiquota internal/modelcards \
    daemon harnesses-default-dots skills/herdr-pool-orchestrator/SKILL.md scripts/herdr-hindsight.sh \
    compose/hindsight/Containerfile.router compose/hindsight/podman-compose.yml compose/hindsight/.env.example
  printf '%s\0' scripts/install-pool-headless.sh scripts/install-orchestrator-skill.sh
} | tar -C "$repo_dir" --no-recursion --null -T - -czf - |
  "$hc_bin" exec --on "$machine" --stdin --timeout 120 -- bash -c '
    set -euo pipefail
    umask 077
    uploads="$HOME/.local/share/herdr-pool-install"
    mkdir -p -- "$uploads"
    dest=$(mktemp -d "$uploads/source.XXXXXXXX")
    trap '\''rm -rf -- "$dest"'\'' EXIT
    tar -xzf - -C "$dest" --no-same-owner
    test -f "$dest/scripts/install-pool-headless.sh"
    printf "%s\n" "$dest/scripts/install-pool-headless.sh"
    trap - EXIT
  '
