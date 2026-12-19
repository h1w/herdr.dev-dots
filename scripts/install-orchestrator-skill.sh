#!/usr/bin/env bash
# Publish one copy for every system orchestrator, including running sandboxes.
set -euo pipefail

repo_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
source_dir=$repo_dir/skills/herdr-pool-orchestrator
source_md=$source_dir/SKILL.md
# Match resolvePaths in herdr-pool, including a blank environment override.
config_dir=${HERDR_POOL_CONFIG_DIR:-}
config_dir=${config_dir#"${config_dir%%[![:space:]]*}"}
config_dir=${config_dir%"${config_dir##*[![:space:]]}"}
config_dir=${config_dir:-$HOME/.config/herdr-pool}
skill_dir=$config_dir/orchestrator-skill
skill_md=$skill_dir/SKILL.md
compat_md=$config_dir/SKILL.md
compat_target=orchestrator-skill/SKILL.md
marker=.herdr-pool-managed

if [[ ! -f $source_md || -L $source_md || ! -s $source_md ]]; then
  echo "Missing or invalid orchestrator skill at $source_md" >&2
  exit 1
fi

# Recognize the current checkout, earlier bundles and moved checkouts.
legacy_link() {
  local target
  target=$(readlink -m -- "$1")
  target=${target%/SKILL.md}
  case $target in
    "$source_dir"|"$(readlink -m -- "$HOME")"/.local/share/herdr-pool-install/source.*/skills/herdr-pool-orchestrator) return 0 ;;
    */skills/herdr-pool-orchestrator) [[ ! -e $1 || -f ${target%/skills/herdr-pool-orchestrator}/scripts/install-herdr.sh ]] ;;
    *) return 1 ;;
  esac
}

keep_custom() {
  echo "Keeping custom orchestrator skill at $1" >&2
  if [[ $1 == "$skill_dir" && ( -L $skill_dir || ! -d $skill_dir || -L $skill_md || ! -f $skill_md ) ]]; then
    echo "Pool needs a regular $skill_md inside a real directory. Move the custom entry aside and rerun to install the bundled skill." >&2
  fi
  exit 0
}

mkdir -p -m 0700 -- "$config_dir"
# Serialize the first install and the one-time directory symlink migration.
exec 8<"$config_dir"
flock 8

if [[ -L $skill_dir ]] || [[ ! -e $skill_dir ]]; then
  old_target=
  if [[ -L $skill_dir ]]; then
    legacy_link "$skill_dir" || keep_custom "$skill_dir"
    old_target=$(readlink -- "$skill_dir")
  fi

  # Older versions of mv lack --exchange. Restore the link if interrupted
  # between unlink and rename on those systems.
  cleanup_stage() {
    if [[ -n $old_target && ! -e $skill_dir && ! -L $skill_dir ]]; then
      ln -sT -- "$old_target" "$skill_dir"
    fi
    rm -rf -- "$stage"
  }
  stage=$(mktemp -d -- "$config_dir/.orchestrator-skill.XXXXXXXX")
  trap cleanup_stage EXIT
  install -m 0644 -- "$source_md" "$stage/SKILL.md"
  printf '%s\n' herdr-pool-orchestrator >"$stage/$marker"
  if [[ -n $old_target ]] && mv -T --exchange -- "$stage" "$skill_dir" 2>/dev/null; then
    unlink -- "$stage"
  else
    if [[ -n $old_target ]]; then unlink -- "$skill_dir"; fi
    mv -T -- "$stage" "$skill_dir"
  fi
  trap - EXIT
else
  [[ -d $skill_dir && -f $skill_dir/$marker && ! -L $skill_dir/$marker ]] || keep_custom "$skill_dir"
  [[ ! -d $skill_md || -L $skill_md ]] || keep_custom "$skill_md"

  # Preserve the mounted directory inode. Readers see a complete old or new file.
  if [[ -L $skill_md || ! -f $skill_md ]] || ! cmp -s -- "$source_md" "$skill_md"; then
    staged=$(mktemp -- "$skill_dir/.SKILL.md.XXXXXXXX")
    trap 'unlink -- "$staged"' EXIT
    cp -- "$source_md" "$staged"
    chmod 0644 "$staged"
    mv -fT -- "$staged" "$skill_md"
    trap - EXIT
  fi
fi

# Preserve the old entry point without linking outside the configuration.
if [[ -L $compat_md ]]; then
  if [[ $(readlink -- "$compat_md") != "$compat_target" ]]; then
    legacy_link "$compat_md" || [[ $compat_md -ef $skill_md ]] || keep_custom "$compat_md"
    ln -sfT -- "$compat_target" "$compat_md"
  fi
elif [[ ! -e $compat_md ]]; then
  ln -sT -- "$compat_target" "$compat_md"
fi
printf 'Shared orchestrator skill installed at %s\n' "$skill_md"
