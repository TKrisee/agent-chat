#!/usr/bin/env bash
set -euo pipefail
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
check() {
  local expected=$1 releases=$2 refs=$3
  printf '%s' "$releases" > "$dir/releases.json"
  printf '%s' "$refs" > "$dir/refs.json"
  [[ "$(bash .github/scripts/release-pr-boundary.sh 0.24.0 "$dir/releases.json" "$dir/refs.json")" == "$expected" ]]
}
check true '[{"draft":true,"tag_name":"untagged-abc","name":"v0.24.0"}]' '[]'
check false '[{"draft":false,"tag_name":"v0.24.0"}]' '[{"ref":"refs/tags/v0.24.0"}]'
check true '[{"draft":false,"tag_name":"v0.23.0"}]' '[]'
check false '[]' '[]'
check true '[{"draft":true,"tag_name":"v0.24.0"}]' '[{"ref":"refs/tags/v0.24.0"}]'
printf 'invalid' > "$dir/releases.json"
if bash .github/scripts/release-pr-boundary.sh 0.24.0 "$dir/releases.json" "$dir/refs.json" >/dev/null 2>&1; then exit 1; fi
