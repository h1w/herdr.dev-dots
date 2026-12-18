#!/usr/bin/env bash
# Server-side install. No Desktop app, account import or config sync.
set -euo pipefail

repo_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
bin_dir="$HOME/.local/bin"
config_dir="${HERDR_POOL_CONFIG_DIR:-$HOME/.config/herdr-pool}"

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

mkdir -p -- "$bin_dir" "$config_dir"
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

skill_dir="$repo_dir/skills/herdr-pool-orchestrator"
link_bundled_skill() {
  local source=$1 destination=$2 old_target
  if [[ -L "$destination" ]]; then
    old_target=$(readlink -- "$destination")
    # Replace links made by earlier remote bundles. Preserve custom links
    # and local checkouts installed outside the staging directory.
    case "$old_target" in
      "$HOME"/.local/share/herdr-pool-install/source.*/skills/herdr-pool-orchestrator|\
      "$HOME"/.local/share/herdr-pool-install/source.*/skills/herdr-pool-orchestrator/SKILL.md) ;;
      *) return 0 ;;
    esac
  elif [[ -e "$destination" ]]; then
    return 0
  fi
  ln -sfn -- "$source" "$destination"
}
link_bundled_skill "$skill_dir/SKILL.md" "$config_dir/SKILL.md"
link_bundled_skill "$skill_dir" "$config_dir/orchestrator-skill"
if [[ ! -e "$bin_dir/herdr-hindsight" && ! -L "$bin_dir/herdr-hindsight" ]]; then
  chmod +x "$repo_dir/scripts/herdr-hindsight.sh"
  ln -s "$repo_dir/scripts/herdr-hindsight.sh" "$bin_dir/herdr-hindsight"
fi
"$build_dir/herdr-pool" orchestrator list >/dev/null
"$build_dir/herdr-pool" status >/dev/null
mv -f -- "$build_dir/herdr-pool" "$bin_dir/herdr-pool"
"$bin_dir/herdr-pool" sync-templates >/dev/null
echo "Herdr Pool is installed on $(hostname). No accounts were copied."
