#!/usr/bin/env bash
# Install ansible.posix at the collection's pin, from Galaxy or, when Galaxy does
# not serve it, from its own repository at the commit that release was tagged on.
#
# TWO SOURCES because galaxy.ansible.com is a third party every host-lifecycle gate
# needs before it runs anything: on 2026-12-26 it answered 503 for hours and took
# every group out, main's included. The commit and never the tag, since a tag can be
# moved; ansible-posix-commit names the version it is of beside it, and
# actions/convergefleet_test.go refuses one that is not the pin's.
set -euo pipefail

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
tests=$here/../ansible_collections/billet_dev/billet/tests
repository=https://github.com/ansible-collections/ansible.posix.git
collections=$HOME/.ansible/collections

version=$(tr -d '[:space:]' <"$tests/ansible-posix-version")
pinned=$(cat "$tests/ansible-posix-commit")
read -r of commit <<<"$pinned"

if [ -z "$version" ] || [ "$of" != "$version" ] || ! [[ $commit =~ ^[0-9a-f]{40}$ ]]; then
	echo "ansible-posix-commit names '$of $commit', which is no commit of the pinned ansible.posix '$version'" >&2
	exit 1
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# --no-cache because the version is pinned exactly and the runner is fresh, so the
# galaxy response cache answers nothing this install needs and can only fail it: a
# partial entry ("Missing expected 'results' in ansible-galaxy cache") took out
# host-lifecycle (guard) before it ran a single gate, and galaxy's own diagnostic
# names this flag as the way out.
from_galaxy() {
	timeout -k 10 60 ansible-galaxy collection install --no-cache --force \
		-p "$collections" "ansible.posix:$version"
}

# BUILT AND INSTALLED OFFLINE, so nothing of this route asks Galaxy. git proves the
# commit it fetched by its own hash.
from_repository() {
	rm -rf "$work/source" "$work/built" &&
		git init -q "$work/source" &&
		timeout -k 10 120 git -C "$work/source" fetch -q --depth 1 "$repository" "$commit" &&
		git -C "$work/source" checkout -q --detach "$commit" &&
		timeout -k 10 120 ansible-galaxy collection build --output-path "$work/built" "$work/source" &&
		timeout -k 10 120 ansible-galaxy collection install --offline --no-deps --force \
			-p "$collections" "$work/built/ansible-posix-$version.tar.gz"
}

# attempt TIMES ROUTE: bounded, with a pause that grows between two attempts.
attempt() {
	local n
	for ((n = 1; n <= $1; n++)); do
		"$2" && return 0
		[ "$n" -eq "$1" ] || sleep $((n * 10))
	done

	return 1
}

# FEW ATTEMPTS AT GALAXY, since there is another route and every group pays for them.
if attempt 2 from_galaxy; then
	route=Galaxy
elif attempt 3 from_repository; then
	route="$repository at $commit"
	echo "::warning::Galaxy did not serve ansible.posix $version; it was installed from its repository"
else
	echo "neither Galaxy nor $repository served ansible.posix $version" >&2
	exit 1
fi

# WHAT IS INSTALLED, not what was asked for, whichever route it came by.
installed=$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["collection_info"]["version"])' \
	"$collections/ansible_collections/ansible/posix/MANIFEST.json")
if [ "$installed" != "$version" ]; then
	echo "ansible.posix $installed was installed from $route, and the pin is $version" >&2
	exit 1
fi

echo "ansible.posix $installed was installed from $route"
