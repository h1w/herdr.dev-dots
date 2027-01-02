#!/usr/bin/env bash
# Server-side install. No Desktop app, account import or config sync.
set -euo pipefail

repo_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
bin_dir="$HOME/.local/bin"

if [[ $(uname -s) != Linux || $(uname -m) != x86_64 ]]; then
  echo "This Pool installer needs x86_64 Linux (the usage-streamer image ships amd64 binaries)." >&2
  exit 1
fi

export PATH="$bin_dir:$PATH"
packages=()
for pair in git:git curl:curl go:golang-go podman:podman bwrap:bubblewrap pasta:passt flock:util-linux sqlite3:sqlite3; do
  command -v "${pair%:*}" >/dev/null 2>&1 || packages+=("${pair#*:}")
done
[[ -x /usr/bin/python3 ]] || packages+=(python3)
if ((EUID == 0)) && ! command -v nft >/dev/null 2>&1; then
  # Rootful Podman uses the nft CLI for Netavark bridge networks on Ubuntu.
  # Pull in the utility omitted by apt's --no-install-recommends.
  packages+=(nftables)
elif ((EUID != 0)) && ! command -v newuidmap >/dev/null 2>&1; then
  packages+=(uidmap)
fi
if (("${#packages[@]}")); then
  if ! command -v apt-get >/dev/null 2>&1; then
    echo "Install the missing dependencies with your package manager, then retry: ${packages[*]}" >&2
    exit 1
  fi
  privilege=()
  if ((EUID != 0)); then
    if ! command -v sudo >/dev/null 2>&1; then
      echo "Install the missing dependencies as an administrator, then retry: ${packages[*]}" >&2
      exit 1
    fi
    privilege=(sudo)
  fi
  "${privilege[@]}" apt-get update
  "${privilege[@]}" apt-get install -y --no-install-recommends "${packages[@]}"
fi

mkdir -p -- "$bin_dir"
exec 9>"$bin_dir/.herdr-pool-install.lock"
if ! flock -n 9; then echo "Another Pool install is already running." >&2; exit 1; fi
build_dir=$(mktemp -d "$bin_dir/.pool-build.XXXXXXXX")
trap 'rm -rf -- "$build_dir"' EXIT

echo "Building herdr-pool..."
(cd "$repo_dir" && go build -trimpath -ldflags="-s -w" -o "$build_dir/herdr-pool" ./cmd/herdr-pool)
# Older images would interpret a Command Code slot as OpenCode Go/Zen.
if [[ $(podman image inspect --format '{{ index .Labels "dev.herdr.usage-streamer.auth-providers" }}' localhost/usage-streamer:latest 2>/dev/null) != 1 ]]; then
  echo "Building the usage-streamer image..."
  podman build -t localhost/usage-streamer:latest "$repo_dir"
fi

"$repo_dir/scripts/install-orchestrator-skill.sh"
if [[ ! -e "$bin_dir/herdr-hindsight" ]]; then
  hindsight_root="$HOME/.local/share/herdr-pool/hindsight"
  mkdir -p -m 700 -- "$hindsight_root/scripts" "$hindsight_root/compose/hindsight"
  cp -f -- "$repo_dir/scripts/herdr-hindsight.sh" "$hindsight_root/scripts/herdr-hindsight.sh"
  chmod +x -- "$hindsight_root/scripts/herdr-hindsight.sh"
  if [[ -d "$repo_dir/compose/hindsight" ]]; then
    for f in "$repo_dir/compose/hindsight/"*; do
      [[ -e "$f" ]] || continue
      base=$(basename -- "$f")
      if [[ "$base" == ".env" && -f "$hindsight_root/compose/hindsight/.env" ]]; then
        continue
      fi
      cp -Rf -- "$f" "$hindsight_root/compose/hindsight/$base"
    done
  fi
  # Copy the router build context so herdr-hindsight up/rebuild work even after
  # ephemeral staged upload directories are cleaned up.
  for rel in go.mod go.sum cmd/opencode-router internal/hindroute internal/apipool internal/geminiquota shared/commandcode shared/zcodecatalog; do
    if [[ -e "$repo_dir/$rel" ]]; then
      mkdir -p -- "$hindsight_root/$(dirname "$rel")"
      rm -rf -- "$hindsight_root/$rel"
      cp -Rf -- "$repo_dir/$rel" "$hindsight_root/$rel"
    fi
  done
  ln -sfn -- "$hindsight_root/scripts/herdr-hindsight.sh" "$bin_dir/herdr-hindsight"
fi
"$build_dir/herdr-pool" orchestrator list >/dev/null
"$build_dir/herdr-pool" status >/dev/null
mv -f -- "$build_dir/herdr-pool" "$bin_dir/herdr-pool"
"$bin_dir/herdr-pool" sync-templates >/dev/null
echo "Herdr Pool is installed on $(hostname). No accounts were copied."
