#!/usr/bin/env bash
# app.sh: the app's gate (#519), as CI's app job runs it and as a person runs it on a host
# with the pinned Node. It installs the app's locked dependencies with no package's install
# script run, type-checks, runs the app's tests, writes again everything the repository
# commits from the app (the API's types from internal/api/openapi.json, the web export
# app/dist that the binary embeds, and app/bundled.json, the licenses of what the export
# carries), and then fails if any of that differs from what is committed.
#
#   scripts/gates/app.sh          check: write it all again and fail on any difference
#   scripts/gates/app.sh write    write it all again and stop, for a person to commit
#
# The export is reproducible byte for byte from the lockfile and the pinned Node (measured
# 2026-12-06 on billet-testenv: two clones at different paths, and two runs in one, wrote
# identical files), which is what lets the binary embed a committed export: a release
# builds what the tag says (.goreleaser.yaml) and never runs npm.
set -euo pipefail

mode=${1:-check}
case "$mode" in
check | write) ;;
*)
	echo "usage: scripts/gates/app.sh [check|write]" >&2
	exit 2
	;;
esac

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

# shellcheck source=../../.github/tool-versions.env
. .github/tool-versions.env

have=$(node --version)
if [ "$have" != "$NODE_VERSION" ]; then
	echo "app: node is $have; the app is built with $NODE_VERSION (.github/tool-versions.env)" >&2
	exit 1
fi

export EXPO_NO_TELEMETRY=1 CI=1

maps=$(mktemp -d)
trap 'rm -rf "$maps"' EXIT

cd app
npm ci --ignore-scripts --no-audit --no-fund
npm run --silent api
npm run --silent typecheck
npm test
rm -rf dist
npx expo export --platform web --output-dir dist --clear
# THE LICENSES ARE READ FROM AN EXPORT WITH ITS SOURCE MAPS, written elsewhere: a map's
# comment would change the committed bundle's bytes.
npx expo export --platform web --output-dir "$maps/export" --clear --source-maps
node scripts/bundled.mjs "$maps/export" bundled.json
cd "$root"

if [ "$mode" = write ]; then
	exit 0
fi

# EVERYTHING WRITTEN IS COMMITTED AS IT WAS WRITTEN: a changed file, a file written that the
# repository does not hold, and one git ignores (a pattern ignored everywhere, *.lock or *.key,
# would leave it out of the commit and so out of the binary), each fail the gate.
changed=$(git status --porcelain --untracked-files=all --ignored=matching -- app/dist app/src/api/schema.ts app/bundled.json)
if [ -n "$changed" ]; then
	echo "app: what the app's build writes differs from what is committed; run scripts/gates/app.sh write and commit it:" >&2
	echo "$changed" >&2
	git diff --stat -- app/dist app/src/api/schema.ts app/bundled.json >&2
	exit 1
fi
echo "app: the committed export, the API's types and the notices are what the build writes"
