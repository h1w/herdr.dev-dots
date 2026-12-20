#!/usr/bin/env bash
# Offline tests for the shared standalone orchestrator skill copy.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd -P)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export HOME="$tmp/home"
mkdir -p "$HOME"
unset HERDR_POOL_CONFIG_DIR HERDR_POOL_DATA_DIR HERDR_APP_HOME HERDR_INSTALL_BROWSER HERDR_INSTALL_APP_LINKS

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
assert_regular() { [[ -f $1 && ! -L $1 ]] || fail "expected regular file: $1"; }
assert_link() {
  [[ -L $1 ]] || fail "expected symlink: $1"
  [[ $(readlink -- "$1") == "$2" ]] || fail "$1 -> $(readlink -- "$1"), want $2"
}
assert_content() { [[ $(<"$1") == "$2" ]] || fail "$1 contains $(<"$1"), want $2"; }
assert_absent() { [[ ! -e $1 && ! -L $1 ]] || fail "expected absent: $1"; }

# Execute the published examples with a PATH containing only recorders.
# Check argument boundaries, Space identity and plain-text follow-ups.
(
  export HERDR_POOL_SPACE="$tmp/Space A" HERDR_POOL_SPACE_ID=demo HC_TERMINAL_ID=t7
  repo_root=$repo
  export repo="project name" branch=api-review base=example worker=check run_id=sample
  export worker_path="$HOME/.herdr/worktrees/$repo/$branch"
  export profile=codex/developer model=fixture
  export brief=$'Check "$(printf expanded)"\n$HOME *' follow_up='Read "file name"'
  mkdir "$tmp/stubs"
  cat >"$tmp/stubs/hc" <<'STUB'
#!/bin/bash
printf '%q ' "${HC_TERMINAL_ID-unset}" "${0##*/}" "$@"
printf '\n'
STUB
  chmod +x "$tmp/stubs/hc"
  ln -s hc "$tmp/stubs/herdr-pool"
  ln -s hc "$tmp/stubs/git"
  ln -s "$(command -v env)" "$tmp/stubs/env"
  awk '/^```bash$/ { code=1; next } /^```$/ { code=0 } code' \
    "$repo_root/skills/herdr-pool-orchestrator/SKILL.md" >"$tmp/examples.sh"
  PATH="$tmp/stubs" /bin/bash -eu "$tmp/examples.sh" >"$tmp/actual"
  launch=(t7 hc run --bg --no-notify --name "$worker" --cwd)
  scope=(--account auto --autonomous --space "$HERDR_POOL_SPACE" --space-id demo)
  task=(--cwd "$worker_path" --task "$brief")
  expected_args() { printf '%q ' "$@"; printf '\n'; }
  {
    expected_args t7 git worktree add -b "$branch" "$worker_path" "$base"
    expected_args t7 herdr-pool available --space "$HERDR_POOL_SPACE" --cwd "$worker_path"
    expected_args "${launch[@]}" "$worker_path" -- herdr-pool run --auto "${scope[@]}" "${task[@]}"
    expected_args "${launch[@]}" "$worker_path" -- herdr-pool run --profile "$profile" --model "$model" "${scope[@]}" "${task[@]}"
    expected_args unset hc send "$worker" "$follow_up"
    expected_args "${launch[@]}" "$HERDR_POOL_SPACE" -- herdr-pool run --resume --session-id "$run_id" "${scope[@]}" --no-prompt
    expected_args "${launch[@]}" "$HERDR_POOL_SPACE" -- herdr-pool run --auto --account auto --autonomous --handoff-from "$run_id" --space "$HERDR_POOL_SPACE" --space-id demo
  } >"$tmp/expected"
  diff -u "$tmp/expected" "$tmp/actual"
)

make_checkout() {
  mkdir -p "$1/scripts" "$1/skills/herdr-pool-orchestrator"
  cp "$repo/scripts/install-orchestrator-skill.sh" "$1/scripts/"
  printf '%s\n' "$2" >"$1/skills/herdr-pool-orchestrator/SKILL.md"
}

# Fresh install, idempotent refresh in place, and updates visible through
# several profile links.
checkout=$tmp/checkout
make_checkout "$checkout" 'version one'
helper=$checkout/scripts/install-orchestrator-skill.sh
config=$HOME/.config/herdr-pool
"$helper"
[[ -d $config/orchestrator-skill && ! -L $config/orchestrator-skill ]] || fail 'canonical skill is not a real directory'
assert_regular "$config/orchestrator-skill/SKILL.md"
assert_content "$config/orchestrator-skill/SKILL.md" 'version one'
assert_link "$config/SKILL.md" 'orchestrator-skill/SKILL.md'
[[ -f $config/orchestrator-skill/.herdr-pool-managed ]] || fail 'missing managed marker'
dir_inode=$(stat -c %i "$config/orchestrator-skill")
md_inode=$(stat -c %i "$config/orchestrator-skill/SKILL.md")
"$helper"
[[ $(stat -c %i "$config/orchestrator-skill") == "$dir_inode" ]] || fail 'canonical directory was replaced'
[[ $(stat -c %i "$config/orchestrator-skill/SKILL.md") == "$md_inode" ]] || fail 'unchanged skill was rewritten'
printf 'local override\n' >"$config/orchestrator-skill/local-notes.md"
for profile in codex opencode; do
  mkdir -p "$config/orchestrators/$profile/skills"
  ln -s "$config/orchestrator-skill" "$config/orchestrators/$profile/skills/herdr-pool-orchestrator"
done
printf '%s\n' 'version two' >"$checkout/skills/herdr-pool-orchestrator/SKILL.md"
"$helper"
[[ $(stat -c %i "$config/orchestrator-skill") == "$dir_inode" ]] || fail 'refresh replaced the canonical directory'
[[ $(stat -c %i "$config/orchestrator-skill/SKILL.md") != "$md_inode" ]] || fail 'refresh did not replace SKILL.md'
for profile in codex opencode; do
  assert_content "$config/orchestrators/$profile/skills/herdr-pool-orchestrator/SKILL.md" 'version two'
done
assert_content "$config/SKILL.md" 'version two'
assert_content "$config/orchestrator-skill/local-notes.md" 'local override'
# An absolute link to the same file is normalized back to the relative form.
ln -sfn "$config/orchestrator-skill/SKILL.md" "$config/SKILL.md"
"$helper"
assert_link "$config/SKILL.md" 'orchestrator-skill/SKILL.md'

# Parallel helpers serialize on the config directory for fresh and legacy runs.
run_parallel() {
  local i
  pids=()
  for ((i = 0; i < 10; i++)); do
    "$helper" >"$tmp/parallel-$i.log" 2>&1 &
    pids+=("$!")
  done
  for ((i = 0; i < 10; i++)); do
    if ! wait "${pids[i]}"; then
      cat "$tmp/parallel-$i.log" >&2 || true
      fail 'parallel helper failed'
    fi
  done
}
config=$tmp/parallel-config
export HERDR_POOL_CONFIG_DIR=$config
run_parallel
[[ -d $config/orchestrator-skill && ! -L $config/orchestrator-skill ]] || fail 'parallel install did not create a real directory'
assert_content "$config/orchestrator-skill/SKILL.md" 'version two'
assert_link "$config/SKILL.md" 'orchestrator-skill/SKILL.md'
rm -rf -- "$config"
mkdir -p "$config"
ln -s "$checkout/skills/herdr-pool-orchestrator" "$config/orchestrator-skill"
ln -s "$checkout/skills/herdr-pool-orchestrator/SKILL.md" "$config/SKILL.md"
run_parallel
[[ -d $config/orchestrator-skill && ! -L $config/orchestrator-skill ]] || fail 'parallel legacy migration did not finish'
assert_content "$config/orchestrator-skill/SKILL.md" 'version two'
assert_link "$config/SKILL.md" 'orchestrator-skill/SKILL.md'

# Legacy checkout links migrate. The helper lives outside this repository, so
# this also proves the update does not depend on the real repo or its tooling.
config=$tmp/legacy-config
export HERDR_POOL_CONFIG_DIR=$config
mkdir -p "$config"
ln -s "$checkout/skills/herdr-pool-orchestrator" "$config/orchestrator-skill"
ln -s "$checkout/skills/herdr-pool-orchestrator/SKILL.md" "$config/SKILL.md"
# Invalid source is rejected before either legacy link is touched.
cp "$checkout/skills/herdr-pool-orchestrator/SKILL.md" "$tmp/saved-skill"
: >"$checkout/skills/herdr-pool-orchestrator/SKILL.md"
if "$helper"; then fail 'expected empty source rejection'; fi
assert_link "$config/orchestrator-skill" "$checkout/skills/herdr-pool-orchestrator"
assert_link "$config/SKILL.md" "$checkout/skills/herdr-pool-orchestrator/SKILL.md"
cp "$tmp/saved-skill" "$checkout/skills/herdr-pool-orchestrator/SKILL.md"
"$helper"
[[ -d $config/orchestrator-skill && ! -L $config/orchestrator-skill ]] || fail 'legacy skill directory was not migrated'
assert_content "$config/orchestrator-skill/SKILL.md" 'version two'
assert_link "$config/SKILL.md" 'orchestrator-skill/SKILL.md'
[[ -f $config/orchestrator-skill/.herdr-pool-managed ]] || fail 'migration did not mark the directory'

# A different checkout can publish the upgrade even if the old one moved.
# Pool trims whitespace around the config path, preserving spaces within it.
other=$tmp/other
make_checkout "$other" 'old checkout'
touch "$other/scripts/install-herdr.sh"
for state in present moved; do
  config="$tmp/$state config"
  mkdir -p "$config"
  ln -s "$other/skills/herdr-pool-orchestrator" "$config/orchestrator-skill"
  ln -s "$other/skills/herdr-pool-orchestrator/SKILL.md" "$config/SKILL.md"
  if [[ $state == moved ]]; then mv "$other" "$other-moved"; fi
  HERDR_POOL_CONFIG_DIR="  $config  " "$helper"
  [[ ! -L $config/orchestrator-skill ]] || fail "legacy link into $state checkout was not migrated"
  assert_content "$config/orchestrator-skill/SKILL.md" 'version two'
  assert_link "$config/SKILL.md" 'orchestrator-skill/SKILL.md'
done
assert_content "$other-moved/skills/herdr-pool-orchestrator/SKILL.md" 'old checkout'

# On older systems a failed rename must put back the original link.
config=$tmp/rollback
mkdir -p "$config" "$tmp/fail-rename"
ln -s "$checkout/skills/herdr-pool-orchestrator" "$config/orchestrator-skill"
ln -s "$checkout/skills/herdr-pool-orchestrator/SKILL.md" "$config/SKILL.md"
printf '#!/bin/sh\nexit 1\n' >"$tmp/fail-rename/mv"
chmod +x "$tmp/fail-rename/mv"
if HERDR_POOL_CONFIG_DIR=$config PATH="$tmp/fail-rename:$PATH" "$helper"; then
  fail 'failed rename was ignored'
fi
assert_link "$config/orchestrator-skill" "$checkout/skills/herdr-pool-orchestrator"
assert_link "$config/SKILL.md" "$checkout/skills/herdr-pool-orchestrator/SKILL.md"
if compgen -G "$config/.orchestrator-skill.*" >/dev/null; then fail 'left a staging directory'; fi

# Earlier remote bundle links migrate even after the bundle is gone.
config=$tmp/remote-config
export HERDR_POOL_CONFIG_DIR=$config
bundle=$HOME/.local/share/herdr-pool-install/source.OLD
mkdir -p "$bundle/skills/herdr-pool-orchestrator" "$config"
printf 'remote old\n' >"$bundle/skills/herdr-pool-orchestrator/SKILL.md"
ln -s "$bundle/skills/herdr-pool-orchestrator" "$config/orchestrator-skill"
ln -s "$bundle/skills/herdr-pool-orchestrator/SKILL.md" "$config/SKILL.md"
"$helper"
assert_content "$config/orchestrator-skill/SKILL.md" 'version two'
assert_link "$config/SKILL.md" 'orchestrator-skill/SKILL.md'
rm -rf -- "$bundle"
rm -rf -- "$config/orchestrator-skill"
rm -f -- "$config/SKILL.md"
ln -s "$bundle/skills/herdr-pool-orchestrator" "$config/orchestrator-skill"
ln -s "$bundle/skills/herdr-pool-orchestrator/SKILL.md" "$config/SKILL.md"
"$helper"
[[ -d $config/orchestrator-skill && ! -L $config/orchestrator-skill ]] || fail 'stale bundle link was not migrated'
assert_content "$config/orchestrator-skill/SKILL.md" 'version two'
assert_link "$config/SKILL.md" 'orchestrator-skill/SKILL.md'

# Custom canonical links, files and unmarked directories stop the update
# without creating a compatibility alias.
config=$tmp/custom-config
export HERDR_POOL_CONFIG_DIR=$config
custom=$tmp/custom/skills/herdr-pool-orchestrator
mkdir -p "$custom" "$config"
printf 'custom skill\n' >"$custom/SKILL.md"
ln -s "$custom" "$config/orchestrator-skill"
"$helper" 2>"$tmp/custom-warning"
grep -q 'Pool needs a regular' "$tmp/custom-warning" || fail 'missing warning about unusable custom link'
assert_link "$config/orchestrator-skill" "$custom"
assert_absent "$config/SKILL.md"
assert_content "$custom/SKILL.md" 'custom skill'
rm -- "$config/orchestrator-skill"
printf 'custom file\n' >"$config/orchestrator-skill"
"$helper"
[[ -f $config/orchestrator-skill && ! -L $config/orchestrator-skill ]] || fail 'custom canonical file changed'
assert_content "$config/orchestrator-skill" 'custom file'
assert_absent "$config/SKILL.md"
rm -- "$config/orchestrator-skill"
mkdir -p "$config/orchestrator-skill"
printf 'user skill\n' >"$config/orchestrator-skill/SKILL.md"
printf 'notes\n' >"$config/orchestrator-skill/notes.md"
"$helper"
assert_content "$config/orchestrator-skill/SKILL.md" 'user skill'
assert_content "$config/orchestrator-skill/notes.md" 'notes'
[[ ! -e $config/orchestrator-skill/.herdr-pool-managed ]] || fail 'marked a custom directory'
assert_absent "$config/SKILL.md"
# A managed directory keeps custom compatibility links and files.
rm -rf -- "$config/orchestrator-skill"
"$helper"
custom_compat=$tmp/custom-compat.md
printf 'compat custom\n' >"$custom_compat"
ln -sfn "$custom_compat" "$config/SKILL.md"
"$helper"
assert_link "$config/SKILL.md" "$custom_compat"
rm -- "$config/SKILL.md"
printf 'compat file\n' >"$config/SKILL.md"
"$helper"
assert_content "$config/SKILL.md" 'compat file'

# Replacing SKILL.md never follows a symlink or reads a special file.
config=$tmp/safe-config
export HERDR_POOL_CONFIG_DIR=$config
"$helper"
victim=$tmp/victim
mkdir -p "$victim"
printf 'victim directory file\n' >"$victim/SKILL.md"
unlink -- "$config/orchestrator-skill/SKILL.md"
ln -s "$victim" "$config/orchestrator-skill/SKILL.md"
"$helper"
assert_regular "$config/orchestrator-skill/SKILL.md"
assert_content "$config/orchestrator-skill/SKILL.md" 'version two'
assert_content "$victim/SKILL.md" 'victim directory file'
printf 'victim regular file\n' >"$tmp/victim-file"
unlink -- "$config/orchestrator-skill/SKILL.md"
ln -s "$tmp/victim-file" "$config/orchestrator-skill/SKILL.md"
"$helper"
assert_regular "$config/orchestrator-skill/SKILL.md"
assert_content "$tmp/victim-file" 'victim regular file'
unlink -- "$config/orchestrator-skill/SKILL.md"
mkfifo "$config/orchestrator-skill/SKILL.md"
timeout 5 "$helper" || fail 'helper hung or failed replacing a FIFO'
assert_regular "$config/orchestrator-skill/SKILL.md"
assert_content "$config/orchestrator-skill/SKILL.md" 'version two'
# A non-regular source is rejected instead of blocking on it.
mv "$checkout/skills/herdr-pool-orchestrator/SKILL.md" "$tmp/checkout-skill"
mkfifo "$checkout/skills/herdr-pool-orchestrator/SKILL.md"
set +e
timeout 5 "$helper"
status=$?
set -e
[[ $status -ne 124 ]] || fail 'helper hung on special source'
[[ $status -ne 0 ]] || fail 'expected special source rejection'
rm -- "$checkout/skills/herdr-pool-orchestrator/SKILL.md"
mv "$tmp/checkout-skill" "$checkout/skills/herdr-pool-orchestrator/SKILL.md"

# Headless staged install uses the bundled helper, migrates stale bundle links,
# and still installs the rest of the server payload.
export HOME="$tmp/headless-home"
unset HERDR_POOL_CONFIG_DIR
mkdir -p "$HOME" "$tmp/bin"
stage=$tmp/stage
mkdir -p "$stage/scripts" "$stage/skills/herdr-pool-orchestrator"
cp "$repo/scripts/install-pool-headless.sh" "$repo/scripts/install-orchestrator-skill.sh" "$repo/scripts/herdr-hindsight.sh" "$stage/scripts/"
printf 'staged skill\n' >"$stage/skills/herdr-pool-orchestrator/SKILL.md"
config=$HOME/.config/herdr-pool
bundle=$HOME/.local/share/herdr-pool-install/source.STALE
mkdir -p "$bundle/skills/herdr-pool-orchestrator" "$config"
printf 'stale skill\n' >"$bundle/skills/herdr-pool-orchestrator/SKILL.md"
ln -s "$bundle/skills/herdr-pool-orchestrator" "$config/orchestrator-skill"
ln -s "$bundle/skills/herdr-pool-orchestrator/SKILL.md" "$config/SKILL.md"
rm -rf -- "$bundle"
cat >"$tmp/bin/go" <<'MOCK'
#!/usr/bin/env bash
set -e
out=
while (($#)); do
  case $1 in -o) shift; out=$1 ;; esac
  shift
done
[[ -n $out ]] || exit 2
mkdir -p "$(dirname "$out")"
cat >"$out" <<'BIN'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${MOCK_HERDR_POOL_LOG:?}"
BIN
chmod +x "$out"
MOCK
cat >"$tmp/bin/podman" <<'MOCK'
#!/usr/bin/env bash
[[ ${1:-} == image && ${2:-} == inspect ]] && echo 1
exit 0
MOCK
cat >"$tmp/bin/sqlite3" <<'MOCK'
#!/usr/bin/env bash
exit 0
MOCK
for dep in git curl bwrap pasta newuidmap nft; do
  printf '#!/usr/bin/env bash\nexit 0\n' >"$tmp/bin/$dep"
done
cat >"$tmp/bin/apt-get" <<'MOCK'
#!/usr/bin/env bash
echo "unexpected apt-get $*" >&2
exit 99
MOCK
cat >"$tmp/bin/sudo" <<'MOCK'
#!/usr/bin/env bash
echo "unexpected sudo $*" >&2
exit 99
MOCK
chmod +x "$tmp/bin/"*
export PATH="$tmp/bin:$PATH" MOCK_HERDR_POOL_LOG="$tmp/herdr-pool.log"
bash "$stage/scripts/install-pool-headless.sh"
assert_regular "$config/orchestrator-skill/SKILL.md"
assert_content "$config/orchestrator-skill/SKILL.md" 'staged skill'
assert_link "$config/SKILL.md" 'orchestrator-skill/SKILL.md'
[[ -x $HOME/.local/bin/herdr-pool ]] || fail 'headless install did not install herdr-pool'
[[ -L $HOME/.local/bin/herdr-hindsight ]] || fail 'headless install did not link herdr-hindsight'
grep -qx 'orchestrator list' "$tmp/herdr-pool.log" || fail 'headless install did not refresh orchestrators'
grep -qx 'status' "$tmp/herdr-pool.log" || fail 'headless install did not check status'
grep -qx 'sync-templates' "$tmp/herdr-pool.log" || fail 'headless install did not sync templates'
# An unmarked custom directory is protected in the headless install as well.
export HOME="$tmp/headless-custom-home"
unset HERDR_POOL_CONFIG_DIR
mkdir -p "$HOME/.config/herdr-pool/orchestrator-skill"
printf 'headless custom\n' >"$HOME/.config/herdr-pool/orchestrator-skill/SKILL.md"
export MOCK_HERDR_POOL_LOG="$tmp/herdr-pool-custom.log"
bash "$stage/scripts/install-pool-headless.sh"
assert_content "$HOME/.config/herdr-pool/orchestrator-skill/SKILL.md" 'headless custom'
assert_absent "$HOME/.config/herdr-pool/SKILL.md"

# The desktop installer invokes the same helper automatically. Run it from the
# staged checkout so the test never touches this real checkout.
export HOME="$tmp/desktop-home"
unset HERDR_POOL_CONFIG_DIR HERDR_APP_HOME
cp "$repo/scripts/install-herdr.sh" "$stage/scripts/"
mkdir -p "$stage/cmd/herdr-pool" "$stage/herdr/mods/usage-bar" "$stage/herdr/mods/pool-side" "$stage/herdr/mods/pool-browser" "$stage/herdr/layouts"
printf '{}\n' >"$stage/herdr/layouts/main-usage.json"
config=$HOME/.config/herdr-pool
mkdir -p "$config"
ln -s "$stage/skills/herdr-pool-orchestrator" "$config/orchestrator-skill"
ln -s "$stage/skills/herdr-pool-orchestrator/SKILL.md" "$config/SKILL.md"
cat >"$tmp/bin/herdr-app" <<'MOCK'
#!/usr/bin/env bash
exit 0
MOCK
chmod +x "$tmp/bin/herdr-app"
export PATH="$tmp/bin:$PATH" MOCK_HERDR_POOL_LOG="$tmp/herdr-pool-desktop.log"
HERDR_INSTALL_BROWSER=0 bash "$stage/scripts/install-herdr.sh"
[[ -d $config/orchestrator-skill && ! -L $config/orchestrator-skill ]] || fail 'desktop installer did not migrate the skill'
assert_content "$config/orchestrator-skill/SKILL.md" 'staged skill'
assert_link "$config/SKILL.md" 'orchestrator-skill/SKILL.md'
grep -qx 'orchestrator list' "$tmp/herdr-pool-desktop.log" || fail 'desktop installer did not refresh orchestrators'
grep -qx 'sync-templates' "$tmp/herdr-pool-desktop.log" || fail 'desktop installer did not sync templates'

echo 'orchestrator skill install and update tests passed'
