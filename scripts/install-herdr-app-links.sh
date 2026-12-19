#!/usr/bin/env bash
# Build the Ctrl+Shift+click and updater patches together. During an update only
# touch the verified download. Herdr owns the final directory swap and relaunch.
set -euo pipefail
umask 077

readonly original=267c117ba8c5feebcf02b420d15bc3a56ead88d8c8e97a73a613208690e8cc92
readonly pinned_revision=4e6c8b3b3a146925aeae9069d4c06d328c2c44a1
readonly share="$HOME/.local/share"
readonly root="$share/herdr-pool-browser/desktop"
readonly legacy_original="$root/original-0.1.21"
readonly helper=install-herdr-app-links.sh
readonly patches=(herdr-app-ctrl-shift.patch herdr-app-update-links.patch)
source_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)

fail() { printf 'Herdr App links: %s\n' "$*" >&2; exit 1; }
digest() { sha256sum < "$1" | cut -d ' ' -f1; }
valid_version() { [[ $1 =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; }
regular() { [[ -f $1 && ! -L $1 ]]; }

# A checkout can move or disappear between updates. Publish complete, immutable
# inputs as one symlink swap. Repair even a helper-only edit without rebuilding.
snapshot_is_current() {
  local link file
  [[ -L $root/updates ]] || return 1
  link=$(readlink "$root/updates") || return 1
  [[ $link =~ ^\.updates/[a-zA-Z0-9_-]+$ && -d $root/$link && ! -L $root/$link ]] || return 1
  for file in "$helper" "${patches[@]}"; do
    regular "$root/$link/$file" && cmp -s "$inputs/$file" "$root/$link/$file" || return 1
  done
  [[ -x $root/$link/$helper ]]
}

publish_snapshot() {
  local name=${work##*.}
  mkdir -p "$root/.updates"
  mv -T "$inputs" "$root/.updates/$name"
  ln -s ".updates/$name" "$work/current"
  mv -Tf "$work/current" "$root/updates"
}

build_release() {
  local tag="v$version" repo="$work/checkout" head commit patch log hint binary
  log=$(mktemp "$root/build.XXXXXXXX.log")
  hint="See ${log##*/}"
  export GIT_TERMINAL_PROMPT=0 PATH="$HOME/.cargo/bin:$PATH"
  if regular "$root/toolchain/env.sh"; then
    # shellcheck source=/dev/null
    source "$root/toolchain/env.sh"
  fi
  # The unattended build always starts in a fresh, private target directory.
  if [[ $mode == stage ]]; then unset CARGO_TARGET_DIR; fi
  CARGO_TARGET_DIR=$(realpath -m "${CARGO_TARGET_DIR:-$work/target}")
  export CARGO_TARGET_DIR HERDR_APP_RELEASE=1 CARGO_TERM_COLOR=never
  git clone --quiet --depth 1 --branch "$tag" https://github.com/herdrdev/herdr-app.git "$repo" >"$log" 2>&1 ||
    fail "Could not fetch Herdr $tag. $hint"
  head=$(git -C "$repo" rev-parse HEAD 2>>"$log")
  commit=$(git -C "$repo" rev-parse --verify "refs/tags/$tag^{commit}" 2>>"$log") ||
    fail "Missing release tag $tag. $hint"
  [[ $head == "$commit" && ( $version != 0.1.21 || $head == "$pinned_revision" ) ]] ||
    fail "Unexpected revision for $tag. $hint"
  for patch in "${patches[@]}"; do
    if ! git -C "$repo" apply --check "$inputs/$patch" >>"$log" 2>&1 ||
       ! git -C "$repo" apply "$inputs/$patch" >>"$log" 2>&1; then
      fail "Shortcut patch incompatible with Herdr $version. $hint"
    fi
  done
  git -C "$repo" submodule update --init --depth 1 >>"$log" 2>&1 ||
    fail "Could not fetch dependencies for $tag. $hint"
  (cd "$repo" && cargo build --release --locked) >>"$log" 2>&1 ||
    fail "Build failed for Herdr $version. $hint"
  (cd "$repo" && cargo test --release --locked --bin herdr-app -- \
    terminal::tests::external_web_ update::tests::stages_need_a_receipt_and_a_matching_executable \
    --test-threads=1) >>"$log" 2>&1 || fail "Shortcut or update tests failed. $hint"
  # Cargo exits successfully even when a test filter no longer matches.
  local test_name
  for test_name in terminal::tests::external_web_modifiers_require_linux_ctrl_shift_without_alt_or_platform \
                   terminal::tests::external_web_filter_accepts_only_http_urls_case_insensitively \
                   update::tests::stages_need_a_receipt_and_a_matching_executable; do
    grep -Fxq "test $test_name ... ok" "$log" || fail "Expected shortcut or update test missing. $hint"
  done
  binary="$CARGO_TARGET_DIR/release/herdr-app"
  install -m 755 "$binary" "$work/new"
  [[ $("$work/new" --version 2>>"$log") == "herdr-app $version" ]] ||
    fail "Unexpected build version for $tag. $hint"
}

case "$#:${1:-}" in
  0:) mode=install ;;
  1:--restore) mode=restore ;;
  3:--stage) mode=stage ;;
  *) fail "usage: $0 [--restore]" ;;
esac
[[ $(uname -sm) == 'Linux x86_64' ]] || fail 'Linux x86-64 only'
bundle="$share/herdr-app"
if [[ $mode == stage ]]; then
  version=$2
  pristine=$3
  valid_version "$version" && [[ $pristine =~ ^[0-9a-f]{64}$ ]] || fail 'Invalid release version or checksum'
  bundle="$share/herdr-app.download/herdr-app"
fi
app="$bundle/herdr-app"
pool="$bundle/.pool-links"
check_paths() {
  local dir
  for dir in "$HOME/.local" "$share" "$share/herdr-pool-browser" "$root" "$root/.updates" \
             "${bundle%/*}" "$bundle" "$pool" "$pool/original"; do
    [[ ! -L $dir ]] || fail 'Unexpected symlink in Herdr installation'
  done
  regular "$app" && [[ -x $app ]] || fail 'Missing or unsafe Herdr executable'
  if [[ $mode != stage ]]; then
    [[ $(readlink -f "$HOME/.local/bin/herdr-app") == "$(readlink -f "$app")" ]] ||
      fail 'Expected standalone Linux installation'
  fi
}
check_unchanged() {
  check_paths
  [[ $(stat -c '%d:%i' "$app") == "$inode" && $(digest "$app") == "$current" ]] ||
    fail 'Herdr App changed during build'
}

check_paths
mkdir -p "$root"
[[ ! -L $root/lock ]] || fail 'Unexpected lock path'
exec 9>>"$root/lock"
flock 9
check_paths
inode=$(stat -c '%d:%i' "$app")
current=$(digest "$app")
# Key the record by executable digest. An interrupted install can leave an
# unused record, but cannot replace the rollback details for the running build.
record="$pool/build-$current"
stored_patches=''
original_file="$app"
if [[ $mode == stage ]]; then
  [[ ! -e $pool && $current == "$pristine" ]] || fail 'Unexpected download contents or checksum'
  [[ $("$app" --version 2>/dev/null) == "herdr-app $version" ]] || fail 'Downloaded version mismatch'
elif [[ $current == "$original" ]]; then
  if [[ $mode == restore ]]; then echo 'Original Herdr App already installed.'; exit 0; fi
  version=0.1.21
  pristine=$original
elif regular "$record"; then
  read -r stored_patches pristine version < "$record" || fail 'Incomplete Herdr build record'
  valid_version "$version" && [[ $pristine =~ ^[0-9a-f]{64}$ ]] || fail 'Invalid Herdr build record'
  original_file="$pool/original/$version"
elif regular "$root/build" && read -r legacy_installed _ < "$root/build" && [[ $current == "$legacy_installed" ]]; then
  # Migration from the original single-patch v0.1.21 installer.
  version=0.1.21
  pristine=$original
  original_file=$legacy_original
else
  fail 'Unrecognized Herdr App. Leaving it untouched'
fi
regular "$original_file" && [[ $(digest "$original_file") == "$pristine" ]] ||
  fail 'Original executable missing or damaged'

work=$(mktemp -d "$root/.build.XXXXXXXX")
trap 'rm -r -- "$work" </dev/null' EXIT
if [[ $mode == restore ]]; then
  install -m 755 "$original_file" "$work/new"
  [[ $(digest "$work/new") == "$pristine" ]] || fail 'Restore copy verification failed'
  check_unchanged
  mv -T "$work/new" "$app"
  rm -f -- "$record" "$root/build"
  echo 'Original Herdr App restored. Reopen the desktop window to use it.'
  exit 0
fi

inputs="$work/inputs"
mkdir "$inputs"
for file in "$helper" "${patches[@]}"; do
  regular "$source_dir/$file" || fail "Missing $file"
  cp "$source_dir/$file" "$inputs/"
done
chmod 700 "$inputs/$helper"
patch_set=$(for file in "${patches[@]}"; do digest "$inputs/$file"; done | sha256sum | cut -d ' ' -f1)
if [[ $mode == stage ]]; then
  snapshot_is_current || fail 'Shortcut installer snapshot missing or outdated'
elif [[ $stored_patches == "$patch_set" ]]; then
  snapshot_is_current || publish_snapshot
  echo 'Herdr App links already installed.'
  exit 0
fi

build_release
check_unchanged
if [[ $mode == stage && -e $pool ]]; then fail 'Download changed during build'; fi
rollback="$pool/original/$version"
mkdir -p "$pool/original"
if [[ ! -e $rollback && ! -L $rollback ]]; then
  cp -p "$original_file" "$work/original"
  [[ $(digest "$work/original") == "$pristine" ]] || fail 'Original copy verification failed'
  mv -T "$work/original" "$rollback"
fi
regular "$rollback" && [[ $(digest "$rollback") == "$pristine" ]] || fail 'Damaged rollback copy'
patched=$(digest "$work/new")
[[ $patched != "$pristine" ]] || fail 'Build did not change the original executable'
printf '%s %s %s\n' "$patch_set" "$pristine" "$version" > "$work/build"
mv -T "$work/build" "$pool/build-$patched"
if [[ $mode == install ]]; then
  if [[ $current == "$original" && ! -e $legacy_original && ! -L $legacy_original ]]; then
    cp -p "$rollback" "$legacy_original"
  fi
  snapshot_is_current || publish_snapshot
fi
check_unchanged
mv -T "$work/new" "$app"
if [[ $mode == stage ]]; then
  echo "Staged Herdr App $version"
else
  rm -f -- "$root/build"
  echo 'Herdr App installed. Reopen the desktop window to use the new build.'
fi
