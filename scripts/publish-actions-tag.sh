#!/bin/bash
# THE ACTIONS A JOB RUNS, UNDER A TAG OF THEIR OWN (#2458). GitHub's runner
# downloads the whole repository an action's ref names, which for a release is
# all of billet (31.6 MB on 2026-12-23), before a job's first step. This tags a
# commit holding the four actions a job uses, and nothing else, as
# actions/vX.Y.Z, and moves actions/v0 to it.
#
#   RELEASE_TAG      the published release, vX.Y.Z, present in this clone
#   ACTIONS_REMOTE   the remote to publish to; origin by default
#   GITHUB_REPOSITORY, GH_TOKEN   the repository whose tag rules are read
#   STABLE_RELEASE   the release the signed stable channel names now, or empty
#                    where that could not be read
#
# actions/vX.Y.Z NEVER MOVES. A run that finds it holding the same tree has
# nothing to do, and one that finds another tree fails. The commit is made of
# the release alone (its files, its date, billet's name), so a second run makes
# the same one.
#
# NOTHING IS PUBLISHED UNTIL THE REPOSITORY KEEPS THAT PROMISE TOO: an active
# rule on refs/tags/actions/v*.*.* that refuses a move and a delete. These tags
# have no GitHub release, so release immutability does not cover them.
#
# actions/vN FOLLOWS vN AND THE STABLE CHANNEL: it moves only while the remote's
# vN is this release and the channel names it too, so running an old release's
# job again never takes consumers back, nor to one withdrawn after vN reached it.
#
# THE SLASH IS FOR DEPENDABOT, which keeps a commit pinned as "# actions/v0.92.0"
# current and never one pinned as "# actions-v0.92.0" (its version parser takes a
# path before a version and nothing else; both run against billet's tags
# 2026-12-23).
#
# A failure here leaves the release as it was. Run it again.
set -euo pipefail

tag=${RELEASE_TAG:?RELEASE_TAG must name the release tag}
remote=${ACTIONS_REMOTE:-origin}
stable=${STABLE_RELEASE?STABLE_RELEASE must hold the release the stable channel names, or nothing}
repository=${GITHUB_REPOSITORY:?GITHUB_REPOSITORY must name the repository whose tag rules are read}
semver='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'

fail() {
	printf '::error::%s\n' "$1" >&2
	exit 1
}

[[ $tag =~ $semver ]] || fail "$tag is not a release version like v0.4.0"

release=$(git rev-parse -q --verify "refs/tags/$tag^{commit}") || fail "the release tag $tag is not in this clone"

exact="actions/$tag"
major=${tag%%.*}
moving="actions/$major"

# WHAT A JOB USES. converge-fleet is not here: it runs the collection from its
# own checkout, so its ref has to be the whole release.
paths=(
	LICENSE
	NOTICE
	actions/build-push-action
	actions/setup-docker-builder
	actions/stickydisk
	actions/stop-docker-builder
)

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for path in "${paths[@]}"; do
	git cat-file -e "$release:$path" || fail "$tag has no $path"
done

git ls-tree -r "$release" -- "${paths[@]}" >"$work/files"

# THE ACTIONS THAT CALL EACH OTHER NAME THIS TAG, or the inner ones would still
# fetch the whole release. Nothing else in any file changes.
from="billet-dev/billet/actions/([a-z-]+)@${tag//./\\.}\$"
pins=0
export GIT_INDEX_FILE="$work/index"
while IFS=$'\t' read -r entry path; do
	read -r mode kind blob <<<"$entry"
	[ "$kind" = blob ] || fail "$path is a $kind, not a file"

	if [ "${path##*/}" = action.yml ]; then
		git cat-file blob "$blob" >"$work/before"
		sed -E "s#$from#billet-dev/billet/actions/\\1@$exact#" "$work/before" >"$work/after"
		# grep's 1 is no line; anything past it is a file it could not read.
		found=$(grep -cE 'billet-dev/billet/actions/[^@[:space:]]+@' "$work/after") || [ $? -eq 1 ] || fail "could not read $path in $tag"
		pinned=$(grep -cE "billet-dev/billet/actions/[a-z-]+@${exact//./\\.}\$" "$work/after") || [ $? -eq 1 ] || fail "could not read $path in $tag"
		[ "$found" = "$pinned" ] || fail "$path in $tag calls a billet action at another ref than $tag"
		pins=$((pins + pinned))
		blob=$(git hash-object -w --no-filters "$work/after")
	fi

	git update-index --add --cacheinfo "$mode,$blob,$path"
done <"$work/files"

# build-push-action calls one and setup-docker-builder two.
[ "$pins" -eq 3 ] || fail "the actions of $tag call each other $pins times, not the 3 this script knows"

tree=$(git write-tree)
unset GIT_INDEX_FILE

when=$(git show -s --format=%ct "$release")
commit=$(
	export GIT_AUTHOR_NAME='github-actions[bot]' GIT_COMMITTER_NAME='github-actions[bot]'
	export GIT_AUTHOR_EMAIL='41898282+github-actions[bot]@users.noreply.github.com'
	export GIT_COMMITTER_EMAIL=$GIT_AUTHOR_EMAIL
	export GIT_AUTHOR_DATE="$when +0000" GIT_COMMITTER_DATE="$when +0000"
	printf 'Actions of billet %s\n\nThe actions a job uses, from commit %s of billet-dev/billet.\n' "$tag" "$release" |
		git -c commit.gpgSign=false commit-tree "$tree"
)

# THE RULE, READ FROM GITHUB. A listing names each rule set and not what it holds,
# so each active one on tags is read whole. One this job's token may bypass does
# not hold; whom else a rule lets past, GitHub does not show every reader.
gh api --paginate "repos/$repository/rulesets" --jq '.[] | select(.target == "tag" and .enforcement == "active") | .id' >"$work/rules" ||
	fail "could not read the tag rules of $repository"
kept=no
while read -r id; do
	held=$(gh api "repos/$repository/rulesets/$id" --jq '
		(.conditions.ref_name.include | index("refs/tags/actions/v*.*.*") != null)
		and (.conditions.ref_name.exclude == [])
		and ((.current_user_can_bypass // "never") == "never")
		and ([.rules[].type] | (index("update") != null) and (index("deletion") != null))' </dev/null) ||
		fail "could not read tag rule $id of $repository"
	[ "$held" = true ] && kept=yes
done <"$work/rules"
[ "$kept" = yes ] || fail "$repository has no active rule that stops refs/tags/actions/v*.*.* being moved or deleted; add it, then run this job again ($tag itself is published)"

# remote_ref prints the commit a tag of the remote's names, peeled, or nothing
# where it has none. A remote that did not answer is a failure, never "none".
git ls-remote "$remote" >"$work/refs" || fail "could not read the tags of $remote"
remote_ref() {
	awk -v ref="refs/tags/$1" '$2 == ref { at = $1 } $2 == ref "^{}" { peeled = $1 } END { print peeled ? peeled : at }' "$work/refs"
}

published=$(remote_ref "$exact")
if [ -z "$published" ]; then
	# NEVER FORCED, so a tag made since the listing refuses this one.
	git push "$remote" "$commit:refs/tags/$exact" || fail "could not publish $exact"
	echo "Published $exact at $commit"
else
	git fetch --quiet --no-tags "$remote" "refs/tags/$exact" || fail "could not read $exact from $remote"
	held=$(git rev-parse -q --verify "$published^{tree}") || fail "could not read the tree of $exact"
	[ "$held" = "$tree" ] || fail "$exact already names other content ($published); it never moves"
	commit=$published
	echo "$exact is already published at $commit"
fi

[ -n "$stable" ] || fail "the release the stable channel names could not be read, so $moving stays where it is; $exact is published"

if [ "$(remote_ref "$major")" != "$release" ]; then
	echo "$major is not $tag, so $moving stays where it is"
	exit 0
fi

if [ "$stable" != "$tag" ]; then
	echo "The stable channel names $stable, not $tag, so $moving stays where it is"
	exit 0
fi

if [ "$(remote_ref "$moving")" != "$commit" ]; then
	git push --force "$remote" "$commit:refs/tags/$moving" || fail "could not move $moving"
fi
echo "$moving names $exact"
