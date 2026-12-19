#!/usr/bin/env bash
set -euo pipefail

# Remove only the legacy Pool browser binding installed by older versions.
file="${HERDR_APP_HOME:-$HOME/.config/herdr-app}/keys.json"
[[ -f $file ]] || exit 0
if ! command -v jq >/dev/null 2>&1; then
  # Older installers wrote both strings literally. A new desktop needs no migration.
  keys=$(<"$file")
  [[ $keys == *'"ctrl-."'* && $keys == *'"mod.open:pool-side"'* ]] || exit 0
  echo "Cannot check legacy browser binding: jq is required." >&2
  exit 1
fi
file=$(realpath -- "$file")

if ! jq -e '."layout:main-usage"["ctrl-."] == "mod.open:pool-side"' "$file" >/dev/null; then
  exit 0
fi

tmp=$(mktemp "$file.XXXXXXXX")
trap 'if [[ -f $tmp ]]; then rm -- "$tmp"; fi' EXIT
jq 'del(."layout:main-usage"["ctrl-."])
  | if .["layout:main-usage"] == {} then del(.["layout:main-usage"]) else . end' "$file" > "$tmp"
chmod --reference="$file" "$tmp"
mv -- "$tmp" "$file"
