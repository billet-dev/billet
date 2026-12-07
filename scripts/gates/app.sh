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

# WHAT THE CHANGE HOLDS, kept before anything is written: the check holds the build to these
# files, never to git's index, which premerge.sh's own repository sets to the change's BASE (a
# regenerated schema.ts would differ from BASE however right it is, and a damaged one the build
# writes over would pass).
outputs=(app/dist app/src/api/schema.ts app/bundled.json)
if [ "$mode" = check ]; then
	mkdir -p "$maps/held/app/src/api"
	for out in "${outputs[@]}"; do
		if [ -e "$out" ]; then
			cp -pR "$out" "$maps/held/$out"
		fi
	done
fi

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

# EVERYTHING WRITTEN IS WHAT THE CHANGE HOLDS, byte for byte, nothing more and nothing less
# (diff -r says a file only one side has); and none of it is a file git ignores (a pattern ignored
# everywhere, *.lock or *.key, would leave it out of the commit and so out of the binary), which
# is the ignore rules' answer, not the index's.
# THE LISTING, NAMES ALONE (a bundle is one minified line of a megabyte), and the two small
# files' own lines.
differs=0
for out in "${outputs[@]}"; do
	if [ -e "$out" ] || [ -e "$maps/held/$out" ]; then
		if ! diff -rq "$maps/held/$out" "$out" >"$maps/diff" 2>&1; then
			differs=1
			sed -n '1,40p' "$maps/diff" >&2
			case "$out" in
			*.ts | *.json) diff "$maps/held/$out" "$out" 2>&1 | sed -n '1,60p' >&2 || true ;;
			esac
		fi
	fi
done
# THE REPOSITORY'S OWN RULES decide what a commit leaves out, never a person's core.excludesFile.
if ! ignored=$(git -c core.excludesFile=/dev/null status --porcelain --untracked-files=all --ignored=matching -- "${outputs[@]}"); then
	echo "app: git could not say which of what the build writes it ignores" >&2
	exit 1
fi
# AWK, NOT GREP: grep's status would say no line and an error alike.
ignored=$(printf '%s\n' "$ignored" | awk '/^!! /')
if [ "$differs" -ne 0 ] || [ -n "$ignored" ]; then
	echo "app: what the app's build writes differs from what the change holds, or is a file git ignores; run scripts/gates/app.sh write and commit it (under premerge.sh, is every file under app/dist committed, and nothing else rsync'd there?):" >&2
	[ -z "$ignored" ] || echo "$ignored" >&2
	# A CHECK CHANGES NOTHING IT HOLDS: the change's own outputs go back.
	for out in "${outputs[@]}"; do
		rm -rf -- "$out"
		if [ -e "$maps/held/$out" ]; then
			cp -pR "$maps/held/$out" "$out"
		fi
	done
	exit 1
fi
echo "app: the committed export, the API's types and the notices are what the build writes"
