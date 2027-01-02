#!/usr/bin/env bash
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HERDR_HOME="${HERDR_APP_HOME:-$HOME/.config/herdr-app}"
BIN_DIR="${HOME}/.local/bin"

check_and_reload_mods() {
  local mod
  local mods=(usage-bar pool-side)
  if [[ -d "$HERDR_HOME/mods/pool-browser" ]]; then mods+=(pool-browser); fi
  for mod in "${mods[@]}"; do
    herdr-app check "$HERDR_HOME/mods/$mod"
  done
  # A save in the checkout may be outside the window's watched directory.
  # Notify the running window at the installed paths, leaving targets intact.
  for mod in "${mods[@]}"; do
    if [[ -L "$HERDR_HOME/mods/$mod" ]]; then
      touch -h -- "$HERDR_HOME/mods/$mod"
    fi
  done
}

if [[ ${1:-} == --reload-mods ]]; then
  check_and_reload_mods
  exit 0
fi

if [[ ${HERDR_INSTALL_BROWSER:-1} != 0 ]]; then
  "$REPO_DIR/scripts/install-browser.sh"
  "$REPO_DIR/scripts/remove-browser-key.sh"
  if [[ ${HERDR_INSTALL_APP_LINKS:-0} == 1 ]]; then
    "$REPO_DIR/scripts/install-herdr-app-links.sh"
  fi
fi

mkdir -p "$BIN_DIR" "$HERDR_HOME/mods" "$HERDR_HOME/layouts"

echo "Building herdr-pool -> $BIN_DIR/herdr-pool"
build_dir="$(mktemp -d "$BIN_DIR/.pool-build.XXXXXXXX")"
trap 'rm -rf -- "$build_dir"' EXIT
(cd "$REPO_DIR/cmd/herdr-pool" && go build -trimpath -ldflags="-s -w" -o "$build_dir/herdr-pool" .)
mv -f -- "$build_dir/herdr-pool" "$BIN_DIR/herdr-pool"

# Older images would interpret a Command Code slot as OpenCode Go/Zen.
if [[ $(podman image inspect --format '{{ index .Labels "dev.herdr.usage-streamer.auth-providers" }}' localhost/usage-streamer:latest 2>/dev/null) != 1 ]]; then
  echo "Building localhost/usage-streamer:latest image..."
  podman build -t localhost/usage-streamer:latest "$REPO_DIR"
fi

ln -sfn "$REPO_DIR/herdr/mods/usage-bar" "$HERDR_HOME/mods/usage-bar"
ln -sfn "$REPO_DIR/herdr/mods/pool-side" "$HERDR_HOME/mods/pool-side"
ln -sfn "$REPO_DIR/herdr/mods/pool-browser" "$HERDR_HOME/mods/pool-browser"
ln -sfn "$REPO_DIR/herdr/layouts/main-usage.json" "$HERDR_HOME/layouts/main-usage.json"
chmod +x "$REPO_DIR/scripts/herdr-hindsight.sh"
ln -sfn "$REPO_DIR/scripts/herdr-hindsight.sh" "$BIN_DIR/herdr-hindsight"

"$REPO_DIR/scripts/install-orchestrator-skill.sh"

# Keep host harnesses clean: remove any legacy herdr-pool-orchestrator symlinks from host skill folders.
# The skill is installed exclusively inside isolated system orchestrator sandboxes (~/.config/herdr-pool/orchestrators/).
LEGACY_HOST_SKILL_TARGETS=(
  "${HOME}/.gemini/config/skills/herdr-pool-orchestrator"
  "${HOME}/.codex/skills/herdr-pool-orchestrator"
  "${HOME}/.agents/skills/herdr-pool-orchestrator"
  "${HOME}/.claude/skills/herdr-pool-orchestrator"
  "${HOME}/.config/opencode/skills/herdr-pool-orchestrator"
  "${HOME}/.kimi-code/skills/herdr-pool-orchestrator"
  "${HOME}/.zcode/skills/herdr-pool-orchestrator"
)
for target in "${LEGACY_HOST_SKILL_TARGETS[@]}"; do
  if [ -L "$target" ]; then
    rm -f "$target"
  fi
done

# Ensure built-in system orchestrator profiles exist and have the skill linked, and refresh worker hc templates
"$BIN_DIR/herdr-pool" orchestrator list >/dev/null 2>&1 || true
"$BIN_DIR/herdr-pool" sync-templates >/dev/null 2>&1 || true

echo "Installed symlinks into $HERDR_HOME:"
echo "  mods/usage-bar -> $REPO_DIR/herdr/mods/usage-bar"
echo "  mods/pool-side -> $REPO_DIR/herdr/mods/pool-side"
echo "  mods/pool-browser -> $REPO_DIR/herdr/mods/pool-browser"
echo "  layouts/main-usage.json -> $REPO_DIR/herdr/layouts/main-usage.json"

if command -v herdr-app >/dev/null 2>&1; then
  echo ""
  echo "Checking mods with herdr-app check..."
  check_and_reload_mods

  echo "Switching Herdr to layout 'main-usage'..."
  herdr-app do layout.switch '{"name":"main-usage"}' || true
fi
