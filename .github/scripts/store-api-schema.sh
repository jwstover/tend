#!/usr/bin/env bash
# Stores the daemon API's schema, and a sample of the saved transcript format,
# for the version about to be released. Run in a checkout of the release PR's
# branch, so the tag holds its own.
#
# usage: store-api-schema.sh <ref to take openrpc.json and sample.jsonl from>
set -euo pipefail

version=$(jq -er '."."' .release-please-manifest.json)
file="internal/api/released/v$version.json"

mkdir -p "$(dirname "$file")"
git show "$1:internal/api/openrpc.json" >"$file"
git add "$file"
sample="internal/transcript/testdata/released/v$version.jsonl"
mkdir -p "$(dirname "$sample")"
git show "$1:internal/transcript/testdata/sample.jsonl" >"$sample"
git add "$sample"
if git diff --cached --quiet; then
	echo "$file and $sample are up to date"
	exit 0
fi
git -c user.name='github-actions[bot]' \
	-c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
	commit -m "chore: store the API schema and transcript sample for v$version"
git push
