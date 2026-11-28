#!/usr/bin/env bash
# Inputs are successful, complete GitHub API responses and the manifest version.
set -euo pipefail
version=${1:?version}; releases=${2:?releases JSON}; refs=${3:?refs JSON}
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
jq -e 'type == "array" and all(.[]; has("draft") and has("tag_name"))' "$releases" >/dev/null
jq -e 'type == "array"' "$refs" >/dev/null
tag="v$version"
if jq -e --arg tag "$tag" '[.[] | select(.ref == ("refs/tags/"+$tag))] | length == 1' "$refs" >/dev/null &&
   jq -e --arg tag "$tag" '[.[] | select(.tag_name == $tag and .draft == false)] | length == 1' "$releases" >/dev/null; then
  echo false # allow next release PR
elif jq -e --arg tag "$tag" '[.[] | select(.draft == true and (.tag_name == $tag or .name == $tag))] | length > 0' "$releases" >/dev/null; then
  echo true
elif jq -e 'length == 0' "$releases" >/dev/null && jq -e 'length == 0' "$refs" >/dev/null; then
  echo false # genuine first-release bootstrap
else
  echo true
fi
