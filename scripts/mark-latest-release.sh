#!/bin/bash
#
# Make the release GitHub shows as the latest the one the signed channel names, and print
# it. install.sh takes GitHub's when it cannot read the channel.
#
# READ AGAIN AFTER EACH MARK, until the two agree. A release and a withdrawal can run side
# by side, since a pushed tag waits for nothing: whichever marks last reads the channel
# after it, so a job that was slow to mark its own release does not leave a withdrawn one
# as the latest (#2611).
#
# RUN AFTER EVERY RELEASE, one that left the channel alone included: a maintained branch's
# older .goreleaser.yaml marks its own.
#
# ONLY FROM A STATEMENT OF THIS CHANNEL WHOSE SIGNATURE HOLDS, run out or not: a branch somebody put back by hand can hold
# one that is not the bundle's, or names a release its own record says was withdrawn.
#
# BILLET_CHANNEL (`stable` if unset), GITHUB_REPOSITORY and GH_TOKEN come from the
# environment. It runs in a clone whose origin has the channel's branch, with cosign.
set -euo pipefail

channel=${BILLET_CHANNEL:-stable}
repo=${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}
branch=release-channel

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# read_named prints the release the channel names, from one commit of its branch.
read_named() {
	local tip listing gone named
	git fetch --quiet --no-tags origin "+refs/heads/$branch:refs/billet/latest" || return 1
	tip=$(git rev-parse --verify 'refs/billet/latest^{commit}') || return 1
	git show "$tip:$channel.json" >"$work/latest.json" || return 1
	git show "$tip:$channel.sigstore.json" >"$work/latest.sigstore.json" || return 1
	cosign verify-blob --new-bundle-format --bundle "$work/latest.sigstore.json" \
		--certificate-identity-regexp "^https://github\\.com/${repo//./\\.}/\\.github/workflows/release\\.yml@refs/(heads/main|tags/v[0-9]+\\.[0-9]+\\.[0-9]+)\$" \
		--certificate-oidc-issuer https://token.actions.githubusercontent.com \
		--certificate-github-workflow-repository "$repo" \
		"$work/latest.json" >&2 || return 1
	named=$(jq -er --arg c "$channel" 'select(.channel == $c) | .tag | strings' "$work/latest.json") || return 1

	listing=$(git ls-tree --name-only "$tip") || return 1
	if [[ $'\n'$listing$'\n' == *$'\n'withdrawn.tsv$'\n'* ]]; then
		git show "$tip:withdrawn.tsv" >"$work/withdrawn" || return 1
		gone=$(awk -F '\t' -v c="$channel" -v t="$named" \
			'$1 == c && $2 == t { found = 1 } END { print found + 0 }' "$work/withdrawn") || return 1
		if [[ $gone != 0 ]]; then
			printf 'the %s channel names %s, which its own record says was withdrawn\n' "$channel" "$named" >&2
			return 1
		fi
	fi

	printf '%s\n' "$named"
}

marked=''
for _ in 1 2 3 4 5; do
	if ! named=$(read_named); then
		printf 'the %s channel could not be read and proved; check that GitHub shows the release it names as the latest\n' \
			"$channel" >&2
		exit 1
	fi

	if [[ $named == "$marked" ]]; then
		printf '%s\n' "$named"
		exit 0
	fi

	if ! gh release edit "$named" --repo "$repo" --latest >&2; then
		printf 'the %s channel names %s, but GitHub may show another release as the latest; mark %s as the latest\n' \
			"$channel" "$named" "$named" >&2
		exit 1
	fi
	marked=$named
done

printf 'the %s channel kept moving; mark the release it names as the latest\n' "$channel" >&2
exit 1
