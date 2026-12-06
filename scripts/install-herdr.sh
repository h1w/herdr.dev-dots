#!/usr/bin/env bash
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HERDR_HOME="${HERDR_APP_HOME:-$HOME/.config/herdr-app}"

mkdir -p "$HERDR_HOME/mods" "$HERDR_HOME/layouts"

ln -sfn "$REPO_DIR/herdr/mods/usage-bar" "$HERDR_HOME/mods/usage-bar"
ln -sfn "$REPO_DIR/herdr/layouts/main-usage.json" "$HERDR_HOME/layouts/main-usage.json"

echo "Installed symlinks into $HERDR_HOME:"
echo "  mods/usage-bar -> $REPO_DIR/herdr/mods/usage-bar"
echo "  layouts/main-usage.json -> $REPO_DIR/herdr/layouts/main-usage.json"

if command -v herdr-app >/dev/null 2>&1; then
  echo ""
  echo "Checking mod with herdr-app check..."
  herdr-app check "$HERDR_HOME/mods/usage-bar"

  echo "Switching Herdr to layout 'main-usage'..."
  herdr-app do layout.switch '{"name":"main-usage"}' || true
fi
