#!/usr/bin/env bash
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HERDR_HOME="${HERDR_APP_HOME:-$HOME/.config/herdr-app}"
BIN_DIR="${HOME}/.local/bin"

mkdir -p "$BIN_DIR" "$HERDR_HOME/mods" "$HERDR_HOME/layouts"

echo "Building herdr-pool -> $BIN_DIR/herdr-pool"
(cd "$REPO_DIR/cmd/herdr-pool" && go build -trimpath -ldflags="-s -w" -o "$BIN_DIR/herdr-pool" .)

if ! podman image exists localhost/usage-streamer:latest; then
  echo "Building localhost/usage-streamer:latest image..."
  podman build -t localhost/usage-streamer:latest "$REPO_DIR"
fi

ln -sfn "$REPO_DIR/herdr/mods/usage-bar" "$HERDR_HOME/mods/usage-bar"
ln -sfn "$REPO_DIR/herdr/mods/pool-side" "$HERDR_HOME/mods/pool-side"
ln -sfn "$REPO_DIR/herdr/layouts/main-usage.json" "$HERDR_HOME/layouts/main-usage.json"
chmod +x "$REPO_DIR/scripts/herdr-hindsight.sh"
ln -sfn "$REPO_DIR/scripts/herdr-hindsight.sh" "$BIN_DIR/herdr-hindsight"

SKILL_SRC_DIR="$REPO_DIR/skills/herdr-pool-orchestrator"
SKILL_DST="${HOME}/.config/herdr-pool/SKILL.md"
mkdir -p "$(dirname "$SKILL_DST")"
ln -sfn "$SKILL_SRC_DIR/SKILL.md" "$SKILL_DST"

# Symlink skill directory into auto-discovery folders for AGY, Codex, Agents, Claude, OpenCode, Kimi, ZCode
SKILL_TARGETS=(
  "${HOME}/.gemini/config/skills/herdr-pool-orchestrator"
  "${HOME}/.codex/skills/herdr-pool-orchestrator"
  "${HOME}/.agents/skills/herdr-pool-orchestrator"
  "${HOME}/.claude/skills/herdr-pool-orchestrator"
  "${HOME}/.config/opencode/skills/herdr-pool-orchestrator"
  "${HOME}/.kimi-code/skills/herdr-pool-orchestrator"
  "${HOME}/.zcode/skills/herdr-pool-orchestrator"
)
for target in "${SKILL_TARGETS[@]}"; do
  mkdir -p "$(dirname "$target")"
  ln -sfn "$SKILL_SRC_DIR" "$target"
done

# Refresh herdr-core templates for enabled profiles
"$BIN_DIR/herdr-pool" sync-templates >/dev/null 2>&1 || true

echo "Installed symlinks into $HERDR_HOME:"
echo "  mods/usage-bar -> $REPO_DIR/herdr/mods/usage-bar"
echo "  mods/pool-side -> $REPO_DIR/herdr/mods/pool-side"
echo "  layouts/main-usage.json -> $REPO_DIR/herdr/layouts/main-usage.json"
echo "  skill -> $SKILL_DST"
for target in "${SKILL_TARGETS[@]}"; do
  echo "  skill -> $target"
done

if command -v herdr-app >/dev/null 2>&1; then
  echo ""
  echo "Checking mods with herdr-app check..."
  herdr-app check "$HERDR_HOME/mods/usage-bar"
  herdr-app check "$HERDR_HOME/mods/pool-side"

  echo "Switching Herdr to layout 'main-usage'..."
  herdr-app do layout.switch '{"name":"main-usage"}' || true
fi
