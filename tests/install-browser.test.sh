#!/usr/bin/env bash
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export HOME="$tmp/home"
mkdir -p "$HOME/.cargo/bin" "$tmp/bin" "$tmp/work"
cat >"$tmp/bin/git" <<'MOCK'
#!/usr/bin/env bash
set -e
case ${1:-} in
  clone) target=${@: -1}; mkdir -p "$target"; printf '[package]\nname="mock"\n' >"$target/Cargo.toml" ;;
  -C) case ${3:-} in
    checkout) [[ ${BAD_REV:-} != 1 ]] || exit 4 ;;
    rev-parse) [[ ${BAD_REV:-} != 1 ]] && echo f3ebb87975cd1df49bd6ae7a54cf15573f59bb80 || echo invalid-revision ;;
    apply)
      [[ ${FAIL_PATCH:-} != 1 ]] || exit 5
      grep -q -- '--restore-last-session' "$4"
      grep -q 'POOL_BROWSER_OWNER' "$4"
      touch "$2/.patched" ;;
    *) exit 6 ;;
  esac ;;
  *) exec /usr/bin/git "$@" ;;
esac
MOCK
cat >"$HOME/.cargo/bin/cargo" <<'MOCK'
#!/usr/bin/env bash
set -e
[[ ${FAIL_BUILD:-} != 1 ]] || exit 9
[[ $PWD == "$HOME/.local/share/herdr-pool-browser/.stage."* ]] || exit 10
[[ -n ${CARGO_TARGET_DIR:-} && $CARGO_TARGET_DIR == "$HOME/.local/share/herdr-pool-browser/.stage."*/target ]] || exit 11
manifest=; while (($#)); do [[ $1 != --manifest-path ]] || { shift; manifest=$1; }; shift; done
test -f "$(dirname "$manifest")/.patched"
mkdir -p "$CARGO_TARGET_DIR/release"
cat >"$CARGO_TARGET_DIR/release/herdr-web-browser" <<'BIN'
#!/usr/bin/env bash
set -e
[[ ${FAIL_CHROME:-} != 1 ]] || exit 8
mkdir -p "$HERDR_PLUGIN_STATE_DIR/chrome-for-testing/chrome-linux64/locales" "$HERDR_PLUGIN_STATE_DIR/chrome-for-testing/lib"
printf '#!/bin/sh\nexit 0\n' >"$HERDR_PLUGIN_STATE_DIR/chrome-for-testing/chrome-linux64/chrome"
printf locale >"$HERDR_PLUGIN_STATE_DIR/chrome-for-testing/chrome-linux64/locales/en-US.pak"
printf icu >"$HERDR_PLUGIN_STATE_DIR/chrome-for-testing/icudtl.dat"
chmod +x "$HERDR_PLUGIN_STATE_DIR/chrome-for-testing/chrome-linux64/chrome"
BIN
chmod +x "$CARGO_TARGET_DIR/release/herdr-web-browser"
MOCK
chmod +x "$tmp/bin/git" "$HOME/.cargo/bin/cargo"
export PATH="$tmp/bin:$PATH"
cd "$tmp/work"
XDG_CURRENT_DESKTOP=KDE bash "$repo/scripts/install-browser.sh"
root="$HOME/.local/share/herdr-pool-browser"; plugin="$root/plugin"; runtime="$root/runtime"
test ! -e "$root/gnome-session"
XDG_CURRENT_DESKTOP=ubuntu:GNOME bash "$repo/scripts/install-browser.sh"
test -d "$root/gnome-session"
env -u XDG_CURRENT_DESKTOP -u XDG_SESSION_DESKTOP -u DESKTOP_SESSION bash "$repo/scripts/install-browser.sh"
test -d "$root/gnome-session"
test -x "$plugin/target/release/herdr-web-browser"
test -f "$runtime/chrome-for-testing/icudtl.dat"
test -f "$runtime/chrome-for-testing/chrome-linux64/locales/en-US.pak"
patch_id=$(sha256sum "$repo/scripts/herdr-web-browser.patch" | cut -d' ' -f1)
[[ $(<"$plugin/target/pool-patch") == "$patch_id" ]]
initial=$(readlink "$plugin")
initial_runtime=$(readlink "$runtime")
printf '%s\n' outdated >"$plugin/target/pool-patch"
if FAIL_PATCH=1 bash "$repo/scripts/install-browser.sh"; then echo 'expected patch failure' >&2; exit 1; fi
[[ $(readlink "$plugin") == "$initial" && $(readlink "$runtime") == "$initial_runtime" ]]
bash "$repo/scripts/install-browser.sh"
[[ $(readlink "$plugin") != "$initial" && $(readlink "$runtime") == "$initial_runtime" ]]
[[ $(<"$plugin/target/pool-patch") == "$patch_id" ]]
old_plugin=$(readlink "$plugin"); old_runtime=$(readlink "$runtime"); old_chrome=$(sha256sum "$runtime/chrome-for-testing/icudtl.dat")
mv "$HOME/.cargo/bin/cargo" "$HOME/.cargo/bin/cargo.disabled"
bash "$repo/scripts/install-browser.sh"
mv "$HOME/.cargo/bin/cargo.disabled" "$HOME/.cargo/bin/cargo"
[[ $(readlink "$plugin") == "$old_plugin" && $(readlink "$runtime") == "$old_runtime" ]]
# A correct plugin must be able to repair a missing runtime without Cargo.
unlink "$runtime"
mv "$HOME/.cargo/bin/cargo" "$HOME/.cargo/bin/cargo.disabled"
bash "$repo/scripts/install-browser.sh"
mv "$HOME/.cargo/bin/cargo.disabled" "$HOME/.cargo/bin/cargo"
test -f "$runtime/chrome-for-testing/icudtl.dat"
[[ $(readlink "$plugin") == "$old_plugin" ]]
old_runtime=$(readlink "$runtime")
# Update must use installed plugin and must never invoke cargo.
mv "$HOME/.cargo/bin/cargo" "$HOME/.cargo/bin/cargo.disabled"
if FAIL_BUILD=1 FAIL_CHROME=1 bash "$repo/scripts/install-browser.sh" --update-chrome; then echo 'expected Chrome update failure' >&2; exit 1; fi
mv "$HOME/.cargo/bin/cargo.disabled" "$HOME/.cargo/bin/cargo"
[[ $(readlink "$plugin") == "$old_plugin" && $(readlink "$runtime") == "$old_runtime" ]]
[[ $(sha256sum "$runtime/chrome-for-testing/icudtl.dat") == "$old_chrome" ]]
export HOME="$tmp/invalid-home"
mkdir -p "$HOME/.cargo/bin"
cp "$tmp/home/.cargo/bin/cargo" "$HOME/.cargo/bin/cargo"
if BAD_REV=1 bash "$repo/scripts/install-browser.sh"; then echo 'expected invalid revision' >&2; exit 1; fi
[[ ! -e "$HOME/.local/share/herdr-pool-browser/plugin" && ! -e "$HOME/.local/share/herdr-pool-browser/runtime" ]]
export HOME="$tmp/nonlink-home"
mkdir -p "$HOME/.local/share/herdr-pool-browser/plugin"
if bash "$repo/scripts/install-browser.sh"; then echo 'expected non-symlink destination rejection' >&2; exit 1; fi
[[ -d "$HOME/.local/share/herdr-pool-browser/plugin" ]]
[[ $(readlink "$plugin") == "$old_plugin" && $(readlink "$runtime") == "$old_runtime" ]]
export HERDR_APP_HOME="$tmp/test app"
mkdir -p "$HERDR_APP_HOME"
keys="$HERDR_APP_HOME/keys.json"
bash "$repo/scripts/remove-browser-key.sh"
[[ ! -e $keys ]]

printf '%s\n' '{"terminal":{"ctrl-.":"terminal.custom","ctrl-v":"terminal.paste_image"},"layout:main-usage":{"ctrl-.":"mod.open:pool-side","ctrl-m":"keep"},"global":{"ctrl-.":"global.custom"}}' >"$keys"
chmod 640 "$keys"
bash "$repo/scripts/remove-browser-key.sh"
jq -e '."layout:main-usage"["ctrl-."] == null and ."layout:main-usage"."ctrl-m" == "keep" and .terminal["ctrl-."] == "terminal.custom" and .terminal."ctrl-v" == "terminal.paste_image" and .global["ctrl-."] == "global.custom"' "$keys" >/dev/null
[[ $(stat -c %a "$keys") == 640 ]]
inode=$(stat -c %i "$keys")
bash "$repo/scripts/remove-browser-key.sh"
[[ $(stat -c %i "$keys") == "$inode" ]]

printf '%s\n' '{"layout:main-usage":{"ctrl-.":"mod.open:pool-side"}}' >"$keys"
bash "$repo/scripts/remove-browser-key.sh"
jq -e 'has("layout:main-usage") | not' "$keys" >/dev/null
inode=$(stat -c %i "$keys")
bash "$repo/scripts/remove-browser-key.sh"
[[ $(stat -c %i "$keys") == "$inode" ]]

for layout_binding in custom.action null; do
  printf '{"layout:main-usage":{"ctrl-.":%s,"ctrl-m":"keep"}}\n' "$([[ $layout_binding == null ]] && echo null || printf '"%s"' "$layout_binding")" >"$keys"
  cp "$keys" "$tmp/custom"
  bash "$repo/scripts/remove-browser-key.sh"
  cmp "$keys" "$tmp/custom"
done

mkdir -p "$tmp/no-jq"
bash_bin=$(command -v bash)
PATH="$tmp/no-jq" "$bash_bin" "$repo/scripts/remove-browser-key.sh"
printf '%s\n' '{"layout:main-usage":{"ctrl-.":"mod.open:pool-side"}}' >"$keys"
cp "$keys" "$tmp/without-jq"
if PATH="$tmp/no-jq" "$bash_bin" "$repo/scripts/remove-browser-key.sh"; then
  echo 'expected missing jq to fail' >&2
  exit 1
fi
cmp "$keys" "$tmp/without-jq"
echo 'browser installer and key migration offline tests passed'
