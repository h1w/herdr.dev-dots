#!/usr/bin/env bash
# Offline installer and staged updater integration tests.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -r -- "$tmp" </dev/null' EXIT
export HOME="$tmp/test home" PATH="$tmp/bin:$PATH"
unset CARGO_TARGET_DIR ZIG REPLACE_LIVE REPLACE_CANDIDATE MOCK_TEST_RESULT FAIL_PATCH WRONG_TAG WRONG_VERSION
app="$HOME/.local/share/herdr-app/herdr-app"
state="$HOME/.local/share/herdr-pool-browser/desktop"
bundle="$HOME/.local/share/herdr-app.download/herdr-app"
mkdir -p "$tmp/bin" "$HOME/.local/bin" "$(dirname "$app")" "$bundle"
printf 'original desktop\n' > "$app"; chmod 755 "$app"; ln -s "$app" "$HOME/.local/bin/herdr-app"
cp "$app" "$tmp/original"
sha=$(sha256sum < "$app" | cut -d ' ' -f1)
script_dir="$tmp/installer"; mkdir "$script_dir"
script="$script_dir/install-herdr-app-links.sh"
sed "s/^readonly original=.*/readonly original=$sha/" "$repo/scripts/install-herdr-app-links.sh" > "$script"
cp "$repo/scripts/herdr-app-ctrl-shift.patch" "$script_dir/herdr-app-ctrl-shift.patch"
cp "$repo/scripts/herdr-app-update-links.patch" "$script_dir/herdr-app-update-links.patch"
digest() { sha256sum < "$1" | cut -d ' ' -f1; }
record_for() { printf '%s/.pool-links/build-%s\n' "$(dirname "$1")" "$(digest "$1")"; }

cat > "$tmp/bin/git" <<'MOCK'
#!/usr/bin/env bash
set -eu
if [[ $1 == clone ]]; then
  dest=${@: -1}; mkdir -p "$dest"
  while (($#)); do if [[ $1 == --branch ]]; then echo "${2#v}" > "$dest/.mock-version"; break; fi; shift; done
  exit 0
fi
if [[ $1 == -C ]]; then
  case $3 in
    rev-parse)
      if [[ $4 == --verify && $5 == refs/tags/* && ${WRONG_TAG:-} == 1 ]]; then
        echo 'wrong-tag'
      else
        echo 4e6c8b3b3a146925aeae9069d4c06d328c2c44a1
      fi ;;
    submodule) : ;;
    apply) [[ ${FAIL_PATCH:-} != 1 && -s ${@: -1} ]] ;;
    *) exit 2 ;;
  esac
  exit
fi
exit 2
MOCK
cat > "$tmp/bin/cargo" <<'MOCK'
#!/usr/bin/env bash
set -eu
case "$*" in
  'build --release --locked') [[ $HERDR_APP_RELEASE == 1 ]] ;;
  'test --release --locked --bin herdr-app -- terminal::tests::external_web_ update::tests::stages_need_a_receipt_and_a_matching_executable --test-threads=1')
    case ${MOCK_TEST_RESULT:-pass} in
      pass|partial)
        echo 'test terminal::tests::external_web_modifiers_require_linux_ctrl_shift_without_alt_or_platform ... ok'
        if [[ ${MOCK_TEST_RESULT:-} != partial ]]; then
          echo 'test terminal::tests::external_web_filter_accepts_only_http_urls_case_insensitively ... ok'
        fi
        echo 'test update::tests::stages_need_a_receipt_and_a_matching_executable ... ok' ;;
      zero) echo 'test result: ok. 0 passed; 0 failed';;
      fail) echo 'test result: FAILED. 1 failed'; exit 1;;
    esac ;;
  *) exit 2 ;;
esac
if [[ -n ${REPLACE_LIVE:-} ]]; then printf 'replacement during build\n' > "$REPLACE_LIVE"; fi
if [[ -n ${REPLACE_CANDIDATE:-} ]]; then printf 'candidate replacement during build\n' > "$REPLACE_CANDIDATE"; fi
version=$(<"$PWD/.mock-version")
if [[ ${WRONG_VERSION:-} == 1 ]]; then version=0.1.30; fi
mkdir -p "$CARGO_TARGET_DIR/release"
printf '#!/bin/sh\necho "herdr-app %s"\n' "$version" > "$CARGO_TARGET_DIR/release/herdr-app"
chmod +x "$CARGO_TARGET_DIR/release/herdr-app"
MOCK
chmod +x "$tmp/bin/"*

# Preserve the original gates, idempotency, symlink-parent behavior, patch-change rebuild, and restore.
if FAIL_PATCH=1 bash "$script"; then exit 1; fi
if WRONG_TAG=1 bash "$script"; then exit 1; fi
if WRONG_VERSION=1 bash "$script"; then exit 1; fi
cmp "$app" "$tmp/original"
bash "$script"
cmp "$state/original-0.1.21" "$tmp/original"
[[ $("$app" --version) == 'herdr-app 0.1.21' ]]
inode=$(stat -c %i "$app")
ln -s "$HOME" "$tmp/home-link"
HOME="$tmp/home-link" FAIL_PATCH=1 bash "$script"
FAIL_PATCH=1 bash "$script"
[[ $(stat -c %i "$app") == "$inode" ]]
# A helper-only edit or lost executable bit is repaired by the no-op path.
helper="$state/updates/install-herdr-app-links.sh"
chmod 600 "$helper"
bash "$script"
[[ -x $helper ]]
printf '\n# helper edit\n' >> "$helper"
bash "$script"
cmp "$helper" "$script"
rm "$state/updates/herdr-app-ctrl-shift.patch"
FAIL_PATCH=1 bash "$script"
cmp "$script_dir/herdr-app-ctrl-shift.patch" "$state/updates/herdr-app-ctrl-shift.patch"
[[ $(stat -c %i "$app") == "$inode" ]]
cp "$(record_for "$app")" "$tmp/build-before"
printf '\n' >> "$script_dir/herdr-app-update-links.patch"
if FAIL_PATCH=1 bash "$script"; then exit 1; fi
[[ $(stat -c %i "$app") == "$inode" ]]
cmp "$(record_for "$app")" "$tmp/build-before"
bash "$script" --restore
cmp "$app" "$tmp/original"
bash "$script" --restore
printf 'newer app\n' > "$app"
if bash "$script" || bash "$script" --restore; then exit 1; fi
[[ $(<"$app") == 'newer app' ]]
# Replacing the live executable during a build is detected before commit.
cp "$tmp/original" "$app"
if REPLACE_LIVE="$app" bash "$script"; then exit 1; fi
[[ $(<"$app") == 'replacement during build' ]]
cp "$tmp/original" "$app"

# Legacy one-patch marker upgrades from its recognized installed hash.
printf 'legacy patched app\n' > "$app"
legacy_hash=$(sha256sum < "$app" | cut -d ' ' -f1)
printf '%s old-patch-digest\n' "$legacy_hash" > "$state/build"
cp "$tmp/original" "$state/original-0.1.21"
bash "$script"
[[ $("$app" --version) == 'herdr-app 0.1.21' && -f "$(record_for "$app")" ]]
# A corrupted version-specific rollback is rejected without touching the installed binary.
rollback="$(dirname "$app")/.pool-links/original/0.1.21"
printf 'damaged rollback\n' > "$rollback"
installed_hash=$(digest "$app")
if bash "$script" --restore || bash "$script"; then exit 1; fi
[[ $(digest "$app") == "$installed_hash" ]]
cp "$tmp/original" "$rollback"
bash "$script" --restore
cmp "$app" "$tmp/original"

# Stage update, verify failure cases preserve incoming bytes, then simulate updater rename/swap.
cat > "$bundle/herdr-app" <<'APP'
#!/bin/sh
echo 'herdr-app 0.1.22'
APP
chmod +x "$bundle/herdr-app"
stage_hash=$(digest "$bundle/herdr-app")
cp -p "$bundle/herdr-app" "$tmp/download"
stage_script="$state/updates/install-herdr-app-links.sh"
stage() { "$stage_script" --stage 0.1.22 "$stage_hash"; }
if "$stage_script" --stage 0.1.22 deadbeef; then exit 1; fi
if "$stage_script" --stage 0.1.22 "$sha"; then exit 1; fi
if "$stage_script" --stage 0.1.23 "$stage_hash"; then exit 1; fi
if "$stage_script" --stage "../0.1.22" "$stage_hash"; then exit 1; fi
for result in zero partial fail; do
  if MOCK_TEST_RESULT=$result stage; then exit 1; fi
done
if WRONG_TAG=1 stage || WRONG_VERSION=1 stage || FAIL_PATCH=1 stage; then exit 1; fi
cmp "$bundle/herdr-app" "$tmp/download"
[[ ! -e $bundle/.pool-links ]]
if REPLACE_CANDIDATE="$bundle/herdr-app" stage; then exit 1; fi
[[ $(<"$bundle/herdr-app") == 'candidate replacement during build' && ! -e $bundle/.pool-links ]]
cp -p "$tmp/download" "$bundle/herdr-app"
# Reject symlinked executable, parents and any preexisting metadata.
mv "$bundle/herdr-app" "$bundle/real-exe"
ln -s "$bundle/real-exe" "$bundle/herdr-app"
if stage; then exit 1; fi
rm "$bundle/herdr-app"
mv "$bundle/real-exe" "$bundle/herdr-app"
mv "$bundle" "$tmp/incoming"
ln -s "$tmp/incoming" "$bundle"
if stage; then exit 1; fi
rm "$bundle"
mv "$tmp/incoming" "$bundle"
ln -s "$tmp/old-rollback" "$bundle/.pool-links"
if stage; then exit 1; fi
rm "$bundle/.pool-links"
# Neither a checkout nor a network build is needed for the mocked stage.
mv "$script_dir" "$tmp/offline"
stage
mv "$tmp/offline" "$script_dir"
[[ $("$bundle/herdr-app" --version) == 'herdr-app 0.1.22' ]]
staged_record=$(record_for "$bundle/herdr-app")
[[ $(awk '{print $3}' "$staged_record") == 0.1.22 ]]
cmp "$bundle/.pool-links/original/0.1.22" "$tmp/download"
cmp "$app" "$tmp/original"
# Simulate the updater swapping the candidate bundle into the installed directory.
installed_dir="$HOME/.local/share/herdr-app"
mv "$installed_dir" "$tmp/old-installed-dir"
mv "$bundle" "$installed_dir"
FAIL_PATCH=1 bash "$script"
[[ $("$app" --version) == 'herdr-app 0.1.22' ]]
# Rebuilding the same version with new patch inputs must keep its pristine backup.
printf '\n' >> "$script_dir/herdr-app-ctrl-shift.patch"
bash "$script"
cmp "$installed_dir/.pool-links/original/0.1.22" "$tmp/download"
record=$(record_for "$app")
bash "$script" --restore
cmp "$app" "$tmp/download"
[[ ! -e "$record" ]]

echo 'Standalone Herdr App installer and staged update tests passed'
