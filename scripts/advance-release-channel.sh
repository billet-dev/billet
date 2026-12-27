#!/bin/bash
#
# Point the signed `stable` channel at a release this run has already proved
# immutable.
#
# THE CHANNEL IS THE ONLY THING IN THE RELEASE CONTRACT THAT MOVES. Everything
# else — a tag, its assets, the manifest inside it — is frozen by GitHub release
# immutability. So this file is where "which release is current" lives, and it is
# signed, expiring and self-describing precisely because it is the mutable half:
# an unsigned edit to the branch, or an old signed statement replayed onto it, is
# refused by the reader rather than by the branch's protection.
#
# IT RUNS AFTER THE IMMUTABILITY GATE, and the statement asserts that fact. The
# assertion has to be a finding rather than a claim, because GitHub's immutability
# applies only to releases created after it was enabled — "the repository is
# protected now" says nothing about a given release.
set -euo pipefail

tag=${RELEASE_TAG:?RELEASE_TAG must name the release}
channel=${BILLET_CHANNEL:-stable}
branch=release-channel
here=$(cd "$(dirname "$0")" && pwd)
bot='41898282+github-actions[bot]@users.noreply.github.com'

semver='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
if ! [[ $tag =~ $semver ]]; then
	printf 'release tag is not semantic versioning: %s\n' "$tag" >&2
	exit 1
fi

# A HOTFIX ON AN OLDER MINOR MUST NOT MOVE THE CHANNEL BACKWARDS.
#
# `stable` names the newest release, and cutting v0.3.27 after v0.4.0 exists is an
# ordinary thing to do — the fix belongs to the v0.3 series and its consumers pin
# that series by exact version. Pointing the channel at it would roll every
# deployment following stable back a minor version, silently, as a side effect of
# a patch release.
#
# COMPARED WITH sort -V AGAINST EVERY EXISTING TAG rather than against the current
# channel statement: the statement can be missing (the first time this runs) or
# stale, and neither is a reason to publish a regression.
#
# RELEASES ALONE: a prerelease tag is one this never publishes, so it holds nothing back.
#
# ORIGIN'S TAGS AS WELL AS THIS CHECKOUT'S, and asked again before each push: a newer release
# can be cut while this one builds, and naming this one after it would read as that
# release's withdrawal in every deployment that began it, whatever the channel says now.
leave_to_newer() {
	local listed newest
	listed=$(git ls-remote --tags --refs origin 'v*')
	newest=$({ git tag --list 'v*' && sed 's#.*refs/tags/##' <<<"$listed"; } |
		{ grep -E "$semver" || true; } | sort -V | tail -n 1)
	[[ $newest != "$tag" ]] || return 0

	printf 'not advancing the %s channel: %s is newer than %s, so this release is a hotfix on an older series\n' \
		"$channel" "$newest" "$tag"
	# A MAINTAINED BRANCH'S OLDER .goreleaser.yaml marked this one as the latest, which the
	# channel's is.
	"$here/mark-latest-release.sh" >/dev/null
	exit 0
}
leave_to_newer

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# THE MANIFEST IS FETCHED BACK FROM THE PUBLISHED RELEASE rather than read out of
# dist/. The digest this statement carries has to name the bytes a deployment will
# actually download; hashing a local copy would vouch for a file nobody else can
# see, and any difference between the two is exactly the thing worth catching.
gh release download "$tag" --pattern release-manifest.json --dir "$work"
digest=$(sha256sum "$work/release-manifest.json" | cut -d' ' -f1)

# JUDGED AGAIN FROM THE START WHEN THE CHANNEL MOVED meanwhile, never pushed over it. A
# withdrawal, or its renewal, can move it while this signs, and running the job again would
# not help: its build stops at the assets this release already has, and the fix would stay
# off the channel.
tip=''
for attempt in 1 2 3 4 5; do
	leave_to_newer

	# A WITHDRAWN RELEASE NEVER COMES BACK (#2611). withdraw-release.sh records each one
	# on the channel's branch; running its release job again would otherwise point every
	# deployment at it. An origin that cannot be asked is not one with no record.
	heads=$(git ls-remote --heads origin "refs/heads/$branch")

	# A CHANNEL THAT IS GONE IS FOR A PERSON: with it went the record of what was withdrawn, so
	# one is made only where somebody says there never was one.
	if [[ -z $heads && ( -n $tip || ${BILLET_CHANNEL_CREATE:-} != yes ) ]]; then
		printf 'there is no %s branch, and with it went the record of what was withdrawn; restore it%s, or set BILLET_CHANNEL_CREATE=yes where there never was one\n' \
			"$branch" "${tip:+ at $tip}" >&2
		exit 1
	fi

	after=()
	if [[ -n $heads ]]; then
		git fetch --quiet --no-tags origin "+refs/heads/$branch:refs/billet/$branch"
		tip=$(git rev-parse --verify "refs/billet/$branch^{commit}")
		listing=$(git ls-tree --name-only "$tip")
		if grep -qx withdrawn.tsv <<<"$listing"; then
			git show "$tip:withdrawn.tsv" >"$work/withdrawn"
			gone=$(awk -F '\t' -v c="$channel" -v t="$tag" \
				'$1 == c && $2 == t { found = 1 } END { print found + 0 }' "$work/withdrawn")
			if [[ $gone != 0 ]]; then
				printf '%s was withdrawn from the %s channel, which never names it again\n' \
					"$tag" "$channel" >&2
				exit 1
			fi
		fi

		# A BRANCH WITH NO STATEMENT IS HALF OF ONE somebody put back, and what it lost with it
		# is not known, so it is for a person too.
		if ! grep -qx "$channel.json" <<<"$listing" && [[ ${BILLET_CHANNEL_CREATE:-} != yes ]]; then
			printf 'the %s branch has no %s.json; restore the branch, or set BILLET_CHANNEL_CREATE=yes where there never was one\n' \
				"$branch" "$channel" >&2
			exit 1
		fi

		# NOR DOES IT GO BACK BY ACCIDENT, where the newer release's tag is not on origin.
		if grep -qx "$channel.json" <<<"$listing"; then
			git show "$tip:$channel.json" >"$work/current.json"
			after=(--after "$work/current.json")
			named=$(jq -er '.tag | strings' "$work/current.json")
			if [[ $named != "$tag" && $(printf '%s\n%s\n' "$named" "$tag" | sort -V | tail -n 1) == "$named" ]]; then
				printf 'not advancing the %s channel: it already names %s, which is newer than %s\n' \
					"$channel" "$named" "$tag"
				"$here/mark-latest-release.sh" >/dev/null
				exit 0
			fi
		fi
	fi

	# BUILT AND VALIDATED BY THE SAME PACKAGE THAT READS IT, so a publisher cannot
	# emit a statement its own fleet would refuse — which is otherwise discovered when
	# every deployment stops resolving the channel. SIGNED AGAIN EACH TIME, dated
	# after whatever it follows.
	(cd "$here/.." && go run ./scripts/mkchannelstatement \
		--channel "$channel" \
		--tag "$tag" \
		--manifest "$work/release-manifest.json" \
		${after[@]+"${after[@]}"} \
		--out "$work/$channel.json")

	cosign sign-blob --yes --new-bundle-format \
		--bundle "$work/$channel.sigstore.json" \
		"$work/$channel.json"

	# THE BRANCH IS ORPHANED AND FAST-FORWARDED. It carries no source, only pointers, and
	# the two files always move together, because a reader that fetched a new statement
	# and an old signature would refuse an authentic channel. Made without a checkout.
	export GIT_INDEX_FILE="$work/index"
	if [[ -n $tip ]]; then git read-tree "$tip"; else git read-tree --empty; fi
	for file in "$channel.json" "$channel.sigstore.json"; do
		blob=$(git hash-object -w --no-filters "$work/$file")
		git update-index --add --cacheinfo "100644,$blob,$file"
	done
	tree=$(git write-tree)
	commit=$(printf '%s -> %s\n' "$channel" "$tag" |
		git -c user.name='github-actions[bot]' -c user.email="$bot" commit-tree "$tree" ${tip:+-p "$tip"})
	unset GIT_INDEX_FILE

	# ONLY ONTO WHAT WAS JUDGED. No commit named means the branch must not exist, so one
	# that was deleted is not made again without its record of withdrawals.
	if git push --quiet --force-with-lease="refs/heads/$branch:$tip" origin "$commit:refs/heads/$branch"; then
		"$here/mark-latest-release.sh" >/dev/null
		printf 'the %s channel now names %s (manifest %s)\n' "$channel" "$tag" "$digest"
		exit 0
	fi

	printf 'the %s channel could not be moved (attempt %d of 5)\n' "$channel" "$attempt" >&2
done

printf '%s is published, but the %s channel does not name it. Running this job again cannot finish that, because its build stops at the assets the release already has: cut the next release\n' \
	"$tag" "$channel" >&2
exit 1
