#!/usr/bin/env bash
# Stores the daemon API's schema for the version about to be released. Run in
# a checkout of the release PR's branch, so the tag holds its own schema.
#
# usage: store-api-schema.sh <ref to take openrpc.json from>
set -euo pipefail

version=$(jq -er '."."' .release-please-manifest.json)
file="internal/api/released/v$version.json"

mkdir -p "$(dirname "$file")"
git show "$1:internal/api/openrpc.json" >"$file"
git add "$file"
if git diff --cached --quiet; then
	echo "$file is up to date"
	exit 0
fi
git -c user.name='github-actions[bot]' \
	-c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
	commit -m "chore: store the API schema for v$version"
git push
