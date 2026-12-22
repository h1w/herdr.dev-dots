#!/usr/bin/env bash
set -euo pipefail
umask 077

readonly REPO=https://github.com/MattJColes/herdr-web-browser.git
readonly REV=f3ebb87975cd1df49bd6ae7a54cf15573f59bb80
readonly PATCH="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/herdr-web-browser.patch"
readonly ROOT="$HOME/.local/share/herdr-pool-browser"
readonly PLUGIN_VERSIONS="$ROOT/plugins"
readonly RUNTIME_VERSIONS="$ROOT/runtimes"
readonly PLUGIN="$ROOT/plugin"
readonly RUNTIME="$ROOT/runtime"

update_chrome=0
case ${1:-} in "") ;; --update-chrome) update_chrome=1 ;; *) echo "usage: $0 [--update-chrome]" >&2; exit 2 ;; esac
[[ $(uname -s) == Linux && $(uname -m) == x86_64 ]] || { echo "browser installer supports Linux x86_64 only" >&2; exit 1; }
command -v git >/dev/null || { echo "git is required" >&2; exit 1; }
command -v flock >/dev/null || { echo "flock is required" >&2; exit 1; }
patch_id=$(sha256sum "$PATCH" | cut -d' ' -f1)
mkdir -p "$ROOT" "$PLUGIN_VERSIONS" "$RUNTIME_VERSIONS"
chmod 700 "$ROOT" "$PLUGIN_VERSIONS" "$RUNTIME_VERSIONS"
exec 9>"$ROOT/install.lock"
flock 9

# Remember a known GNOME desktop for the first launch after upgrading an
# existing Space. Core may start before it inherits the session environment.
desktop=${XDG_CURRENT_DESKTOP:-${XDG_SESSION_DESKTOP:-${DESKTOP_SESSION:-}}}
case ":${desktop,,}:" in
  *:gnome:*|*:gnome-*:*|*:gnome_*:*) mkdir -m 700 -p "$ROOT/gnome-session" ;;
esac

for path in "$PLUGIN" "$RUNTIME"; do
  if [[ -e $path && ! -L $path ]]; then echo "refusing to update non-symlink destination: $path" >&2; exit 1; fi
done

current=$(readlink -f "$PLUGIN" 2>/dev/null || true)
installed_rev=$(git -C "$current" rev-parse HEAD 2>/dev/null || true)
plugin_ready=0
if [[ $installed_rev == "$REV" && -x "$PLUGIN/target/release/herdr-web-browser" &&
      -f "$PLUGIN/target/pool-patch" && $(<"$PLUGIN/target/pool-patch") == "$patch_id" ]]; then plugin_ready=1; fi
chrome_ready=0
if [[ -x "$RUNTIME/chrome-for-testing/chrome-linux64/chrome" ]]; then chrome_ready=1; fi
need_plugin=0; [[ $plugin_ready == 1 ]] || need_plugin=1
need_chrome=0; [[ $chrome_ready == 1 && $update_chrome == 0 ]] || need_chrome=1
if [[ $need_plugin == 0 && $need_chrome == 0 ]]; then echo "Browser plugin and Chrome are already installed."; exit 0; fi

stage=$(mktemp -d "$ROOT/.stage.XXXXXX")
chmod 700 "$stage"
cleanup() { rm -rf -- "$stage"; }
trap cleanup EXIT
selected_binary="$PLUGIN/target/release/herdr-web-browser"

if [[ $need_plugin == 1 ]]; then
  if [[ -x "$HOME/.cargo/bin/cargo" ]]; then CARGO="$HOME/.cargo/bin/cargo"; else CARGO=$(command -v cargo || true); fi
  [[ -n $CARGO ]] || { echo "cargo is required (install rustup or cargo)" >&2; exit 1; }
  git clone --quiet "$REPO" "$stage/source"
  git -C "$stage/source" checkout --quiet --detach "$REV"
  [[ $(git -C "$stage/source" rev-parse HEAD) == "$REV" ]] || { echo "upstream revision verification failed" >&2; exit 1; }
  # Apply Pool's toolbar and session behavior to this private build only.
  git -C "$stage/source" apply "$PATCH"
  mkdir -m 700 "$stage/config" "$stage/state"
  export HERDR_PLUGIN_CONFIG_DIR="$stage/config" HERDR_PLUGIN_STATE_DIR="$stage/state" CARGO_TARGET_DIR="$stage/target"
  (cd "$stage" && "$CARGO" build --locked --release --manifest-path "$stage/source/Cargo.toml")
  [[ -x "$stage/target/release/herdr-web-browser" ]] || { echo "build did not produce browser executable" >&2; exit 1; }
  mkdir -p "$stage/source/target/release"
  printf '%s\n' "$patch_id" > "$stage/source/target/pool-patch"
  selected_binary="$stage/source/target/release/herdr-web-browser"
  mv -- "$stage/target/release/herdr-web-browser" "$selected_binary"
fi

if [[ $need_chrome == 1 ]]; then
  mkdir -m 700 -p "$stage/config" "$stage/state"
  export HERDR_PLUGIN_CONFIG_DIR="$stage/config" HERDR_PLUGIN_STATE_DIR="$stage/state"
  "$selected_binary" install-browser
  found=$(find "$stage/state" -type d -name chrome-for-testing -print -quit)
  [[ -n $found && -x "$found/chrome-linux64/chrome" ]] || { echo "upstream install did not produce Chrome for Testing" >&2; exit 1; }
  runtime_version=$(mktemp -d "$RUNTIME_VERSIONS/chrome.XXXXXX")
  chmod 700 "$runtime_version"
  mv -- "$found" "$runtime_version/chrome-for-testing"
fi

if [[ $need_plugin == 1 ]]; then
  plugin_version=$(mktemp -d "$PLUGIN_VERSIONS/rev-$REV.XXXXXX")
  chmod 700 "$plugin_version"
  mv -- "$stage/source" "$plugin_version/plugin"
  ln -s "$plugin_version/plugin" "$stage/plugin-link"
  mv -Tf "$stage/plugin-link" "$PLUGIN"
fi

if [[ $need_chrome == 1 ]]; then
  ln -s "$runtime_version" "$stage/runtime-link"
  mv -Tf "$stage/runtime-link" "$RUNTIME"
fi
echo "Installed $PLUGIN/target/release/herdr-web-browser"
