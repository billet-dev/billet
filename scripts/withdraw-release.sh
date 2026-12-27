#!/bin/bash
#
# Withdraw a published release (#2611): point the signed `stable` channel back at an
# earlier one, so no deployment that reads it before starting the bad release starts it.
#
# IT MOVES TWO POINTERS: the channel, then the release GitHub shows as the latest, which
# install.sh takes when it cannot read the channel. No release's bytes, no tag and no
# `v0` is touched, and nothing that already runs the bad release changes: billet never
# goes to an older release by itself. The preview says what each deployment does.
#
# READ, THEN CONFIRM, as release-contents.sh does (#145). Without CONFIRM it writes
# nothing but the preview, whose last line is the confirmation. That names both
# releases, the channel's commit, and a digest of the reason and of every release this
# withdraws, so one given for anything else withdraws nothing.
#
# RUN AGAIN FOR THE SAME TWO RELEASES, it renews the statement: one lasts ten days, and
# only a release renews it otherwise. It records no withdrawal and names nothing new. It
# also finishes a withdrawal that stopped between the two pointers.
#
# IT RUNS FROM release.yml, ON MAIN, because every deployed billet accepts a channel
# statement signed as that workflow and no other. The signature is checked against
# that identity here, before anything is pushed.
#
# Inputs, from the environment:
#   BAD      the release to withdraw, which the channel names now, or named before this
#            same withdrawal, to renew it
#   GOOD     the earlier release to point the channel back at
#   REASON   why, one line; it becomes public
#   CONFIRM  empty to preview; the line the preview printed, to withdraw
#   BILLET_CHANNEL     optional: the channel, `stable` if unset
#   GITHUB_REPOSITORY, GITHUB_REF, GH_TOKEN
#   WITHDRAW           `yes` in release.yml's signing job alone
#   GITHUB_RUN_ID, GITHUB_RUN_ATTEMPT  the run whose approval the signing job reads
#   GITHUB_OUTPUT      optional: `confirmed=true|false` is written to it
set -euo pipefail

bad=${BAD:?BAD must name the release to withdraw}
good=${GOOD:?GOOD must name the release to go back to}
reason=${REASON-}
confirm=${CONFIRM-}
channel=${BILLET_CHANNEL:-stable}
repo=${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}
branch=release-channel
environment=release-withdrawal
here=$(cd "$(dirname "$0")" && pwd)

fail() {
	printf 'withdraw-release: %s\n' "$1" >&2
	exit 1
}

# NOT YET FOR BILLET'S OWN CHANNEL, the preview included, whoever starts it: what a
# withdrawal covers is not checked against everything the channel has named, so one release's
# could be read as a newer one's. BY THE REPOSITORY'S NAME, which GitHub sets, and never by a
# setting somebody could leave on.
[ "$(tr '[:upper:]' '[:lower:]' <<<"$repo")" != billet-dev/billet ] ||
	fail "withdrawing a release isn't available yet (#2611)"

# A dispatch from another branch would be signed under that branch, which every
# deployment refuses, and would run that branch's copy of these checks.
[ "${GITHUB_REF-}" = refs/heads/main ] || fail "run this from main, not '${GITHUB_REF-}'"

semver='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
[[ $bad =~ $semver ]] || fail "the release to withdraw is not a release tag like v0.5.0"
[[ $good =~ $semver ]] || fail "the release to go back to is not a release tag like v0.5.0"

# PLAIN WORDS ONLY: the reason goes into a Markdown report, a commit and a
# tab-separated record.
if ! [[ $reason =~ [^[:space:]] ]]; then
	fail "say why the release is withdrawn"
fi
if ((${#reason} > 300)) || LC_ALL=C grep -q '[^ -~]' <<<"$reason" ||
	[[ $reason == *$'\n'* || $reason == *[\`\<\>\[\]\\]* ]]; then
	fail 'the reason must be one line of at most 300 plain ASCII characters, without ` < > [ ] or \'
fi

older=$(printf '%s\n%s\n' "$bad" "$good" | sort -V | head -n 1)
if [ "$bad" = "$good" ] || [ "$older" != "$good" ]; then
	fail "$good is not older than $bad; a newer release moves the channel by being cut"
fi

for tag in "$bad" "$good"; do
	git rev-parse -q --verify "refs/tags/$tag^{commit}" >/dev/null ||
		fail "$tag is not a tag in this repository"
done

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

git fetch --quiet --no-tags origin "+refs/heads/$branch:refs/billet/$branch" ||
	fail "could not read the $branch branch"
tip=$(git rev-parse --verify "refs/billet/$branch^{commit}")

git show "$tip:$channel.json" >"$work/current.json" ||
	fail "the $branch branch has no $channel channel"
named=$(jq -er '.tag | strings' "$work/current.json") ||
	fail "the $channel channel's statement could not be read"
# WHAT EARLIER WITHDRAWALS RECORDED, on the same branch. A listing that could not be
# read is not an empty record.
listing=$(git ls-tree --name-only "$tip") || fail "could not list the $branch branch"
: >"$work/withdrawn"
if [[ $'\n'$listing$'\n' == *$'\n'withdrawn.tsv$'\n'* ]]; then
	git show "$tip:withdrawn.tsv" >"$work/withdrawn"
fi
gone=$(awk -F '\t' -v c="$channel" -v t="$good" \
	'$1 == c && $2 == t { found = 1 } END { print found + 0 }' "$work/withdrawn") ||
	fail "could not read what was withdrawn before"
[ "$gone" = 0 ] || fail "$good was itself withdrawn from the $channel channel"

# A RENEWAL IS PROVED BY BOTH: the channel names the good release already, and the
# record says it went there from this bad one: the newest it names, since every release
# between the two is recorded with it.
renewing=''
if [ "$named" = "$good" ]; then
	from=$(awk -F '\t' -v c="$channel" -v g="$good" '$1 == c && $3 == g { print $2 }' "$work/withdrawn") ||
		fail "could not read what was withdrawn before"
	[ "$(sort -V <<<"$from" | tail -n 1)" != "$bad" ] || renewing=yes
fi
[ -n "$renewing" ] || [ "$named" = "$bad" ] ||
	fail "the $channel channel names $named, not $bad, so there is nothing to withdraw"

# EVERY RELEASE AFTER THE GOOD ONE, UP TO THE BAD ONE, is withdrawn with it: the
# channel must never be put on any of them again.
git tag --list 'v*' | { grep -E "$semver" || true; } | sort -V |
	awk -v good="$good" -v bad="$bad" '$0 == good { on = 1; next } on { print } $0 == bad { on = 0 }' \
		>"$work/passed"
grep -qxF "$bad" "$work/passed" || fail "could not work out what is between $good and $bad"

# THE GOOD RELEASE WAS PUBLISHED, and its bytes are the ones it was published with:
# the statement below asserts that it is immutable, so it is proved again now.
state=$(gh release view "$good" --repo "$repo" --json isImmutable,isPrerelease,isDraft) ||
	fail "could not read the release $good"
[ "$(jq -r '.isImmutable == true and .isPrerelease == false and .isDraft == false' <<<"$state")" = true ] ||
	fail "$good is not a published, immutable release"
RELEASE_TAG=$good "$here/verify-release-attestation.sh" >&2

# AND A DEPLOYMENT WOULD TAKE IT: its manifest is signed as a release's is, and names it.
# The statement below names these bytes by their digest.
gh release download "$good" --repo "$repo" --pattern release-manifest.json \
	--pattern release-manifest.sigstore.json --dir "$work" >&2 ||
	fail "could not read the manifest of $good"
cosign verify-blob --new-bundle-format --bundle "$work/release-manifest.sigstore.json" \
	--certificate-identity-regexp "^https://github\\.com/${repo//./\\.}/\\.github/workflows/release\\.yml@refs/(heads/main|tags/v[0-9]+\\.[0-9]+\\.[0-9]+)\$" \
	--certificate-oidc-issuer https://token.actions.githubusercontent.com \
	--certificate-github-workflow-repository "$repo" \
	"$work/release-manifest.json" >&2 ||
	fail "the manifest of $good is not signed as this repository signs a release's now"
# READ BY THE CODE A DEPLOYMENT READS IT WITH: one whose signature holds can still be a
# manifest no deployment takes, or another release's.
statement() {
	(cd "$here/.." && go run ./scripts/mkchannelstatement --channel "$channel" --tag "$good" \
		--manifest "$work/release-manifest.json" --after "$work/current.json" --out "$work/$channel.json") >&2
}
statement || fail "no deployment would take the manifest of $good"

# A PERSON APPROVES IT, in the environment release.yml's job names. GitHub makes an
# environment that does not exist when a job names it, with nobody to ask, so one
# without a reviewer is refused before that job starts, and again in it: the settings can
# change between the two, and a rerun of the signing job alone reuses the first answer.
unprotected=''
if settings=$(gh api "repos/$repo/environments/$environment" 2>"$work/error"); then
	reviewers=$(jq -r '[.protection_rules[]? | select(.type == "required_reviewers") | .reviewers[]?] | length' \
		<<<"$settings") || reviewers=unread
	case $reviewers in
		0) unprotected="the $environment environment has no required reviewer" ;;
		*[!0-9]* | '') unprotected="the $environment environment's reviewers could not be read" ;;
	esac
elif grep -q 'HTTP 404' "$work/error"; then
	unprotected="there is no $environment environment"
else
	unprotected="the $environment environment could not be read: $(tail -n 1 "$work/error")"
fi

# WHAT THE PREVIEW SAID IS WHAT IS CONFIRMED: a tag cut between the two releases since
# would be withdrawn as well, with the channel's commit unmoved.
said=$({ printf '%s\n' "$reason" && cat "$work/passed"; } | sha256sum | cut -c1-12)
token="$bad->$good@$tip+$said"

if [ -n "$renewing" ]; then
	{
		printf '## Renew the withdrawal of %s: `%s` goes on naming %s\n\n' "$bad" "$channel" "$good"
		printf 'Reason: `%s`\n\n' "$reason"
		printf '%s is withdrawn already. This signs the same statement again for ten days from now and names nothing new, and GitHub shows %s as the latest release if it does not yet. A deployment that could not read the channel, because the statement had run out, follows it again. ' "$bad" "$good"
		printf 'The channel said it until %s.\n\n' \
			"$(jq -r '.expires_at | strings' "$work/current.json" | tr -cd '0-9TZ:.-')"
	} >"$work/report"
else
	{
		printf '## Withdraw %s: point `%s` back at %s\n\n' "$bad" "$channel" "$good"
		printf 'Reason: `%s`\n\n' "$reason"
		if [ "$(wc -l <"$work/passed")" -gt 1 ]; then
			printf '> [!WARNING]\n> This also withdraws every release between them: %s\n\n' \
				"$(grep -vxF "$bad" "$work/passed" | paste -sd ' ' -)"
		fi
		printf 'What each deployment that follows `%s` does, once it reads the channel, which it does hourly inside its maintenance window:\n\n' "$channel"
		printf '| The deployment | What happens |\n| --- | --- |\n'
		printf '| Runs %s or older, and has not begun %s | Does not start %s. One older than %s updates to %s |\n' \
			"$good" "$bad" "$bad" "$good" "$good"
		printf '| Is partway through a rollout to %s | **It goes on, and until it ends no other release starts**. Somebody there has to run `billet rollout abort --reason withdrawn`. What has moved stays on %s |\n' "$bad" "$bad"
		printf '| Runs %s | Stays on it, and says so in its log. Only a newer release moves it, so the fix has to be newer than %s |\n\n' "$bad" "$bad"
		printf 'This cannot be undone: the channel never names %s again. After a mistake, publish the same code under a new version. ' "$bad"
		printf '**The channel says this for ten days, as long as any statement lasts.** The fix replaces it; until there is one, run this again with the same two releases to renew it, or no deployment gets updates. '
		printf 'New installs, and guest images built from now on, use %s, and GitHub shows it as the latest release. ' "$good"
		printf 'Not moved: the release and its tag, and the `v0` and `actions/v0` tags.\n\n'
	} >"$work/report"
fi

if [ -z "$confirm" ]; then
	cat "$work/report"
	[ -z "$unprotected" ] ||
		printf '> [!CAUTION]\n> **This cannot be confirmed yet: %s.** It needs one with a required reviewer, in the repository settings.\n\n' "$unprotected"
	printf 'Once it is confirmed, no release can be cut until somebody approves it or cancels its run, and a cut already waiting in line is cancelled: start that one again afterwards.\n\n'
	printf 'Nothing has been changed. To go on, run this again with the same releases and reason, and `confirm` set to:\n\n```\n%s\n```\n' "$token"
	[ -z "${GITHUB_OUTPUT-}" ] || printf 'confirmed=false\n' >>"$GITHUB_OUTPUT"
	exit 0
fi

[ "$confirm" = "$token" ] ||
	fail "the confirmation is not the one for this withdrawal; preview it again"

[ -z "$unprotected" ] ||
	fail "$unprotected, so nobody would be asked to approve this; add a required reviewer to it in the repository settings"

# THE PREVIEW'S JOB STOPS HERE with its answer; only release.yml's signs and pushes.
if [ "${WITHDRAW-}" != yes ]; then
	cat "$work/report"
	printf 'Confirmed.\n'
	[ -z "${GITHUB_OUTPUT-}" ] || printf 'confirmed=true\n' >>"$GITHUB_OUTPUT"
	exit 0
fi

# SOMEBODY DID APPROVE THIS RUN, by GitHub's own record of it: settings that ask for a
# reviewer now do not say that one was asked when this job was let through. The record is
# the run's, not an attempt's, so a run started again could rest on the approval of an
# earlier attempt: only the first is taken, and a new run is asked for its own.
[ "${GITHUB_RUN_ATTEMPT:?GITHUB_RUN_ATTEMPT is required to read who approved this}" = 1 ] ||
	fail "this run was started again, and GitHub does not say which attempt was approved; start the workflow again instead"
run=${GITHUB_RUN_ID:?GITHUB_RUN_ID is required to read who approved this}
approvals=$(gh api "repos/$repo/actions/runs/$run/approvals") ||
	fail "could not read who approved this run, so nothing was withdrawn"
approved=$(jq -r --arg e "$environment" \
	'[.[] | select(any(.environments[]?; .name == $e))]
		| length > 0 and all(.[]; .state == "approved" and .user.type == "User")' \
	<<<"$approvals") || fail "could not read who approved this run, so nothing was withdrawn"
[ "$approved" = true ] ||
	fail "GitHub records no person approving this run in the $environment environment, or records something else as well, so nothing was withdrawn"

# MADE AGAIN, since it is dated when it is made and lasts ten days from then.
statement || fail "could not make the $channel channel's statement"

cosign sign-blob --yes --new-bundle-format \
	--bundle "$work/$channel.sigstore.json" "$work/$channel.json" >&2
cosign verify-blob --new-bundle-format --bundle "$work/$channel.sigstore.json" \
	--certificate-identity "https://github.com/$repo/.github/workflows/release.yml@refs/heads/main" \
	--certificate-oidc-issuer https://token.actions.githubusercontent.com \
	"$work/$channel.json" >&2

files=("$channel.json" "$channel.sigstore.json")
subject="$channel -> $good, renewing the withdrawal of $bad"
if [ -z "$renewing" ]; then
	files+=(withdrawn.tsv)
	subject="$channel -> $good, withdrawing $bad"
	today=$(date -u +%Y-%m-%d)
	while IFS= read -r tag; do
		printf '%s\t%s\t%s\t%s\t%s\n' "$channel" "$tag" "$good" "$today" "$reason"
	done <"$work/passed" >>"$work/withdrawn"
fi

# ONE COMMIT ON THE CHANNEL'S OWN HISTORY, made without a checkout. The push names the
# commit it follows, so a channel that moved since the confirmation refuses it, and so
# does one that was deleted, which a plain push would make again.
export GIT_INDEX_FILE="$work/index"
git read-tree "$tip"
for file in "${files[@]}"; do
	from="$work/$file"
	[ "$file" != withdrawn.tsv ] || from="$work/withdrawn"
	blob=$(git hash-object -w --no-filters "$from")
	git update-index --add --cacheinfo "100644,$blob,$file"
done
tree=$(git write-tree)
export GIT_AUTHOR_NAME='github-actions[bot]' GIT_COMMITTER_NAME='github-actions[bot]'
export GIT_AUTHOR_EMAIL='41898282+github-actions[bot]@users.noreply.github.com'
export GIT_COMMITTER_EMAIL=$GIT_AUTHOR_EMAIL
commit=$(printf '%s\n\n%s\n' "$subject" "$reason" |
	git commit-tree "$tree" -p "$tip")
git push --quiet --force-with-lease="refs/heads/$branch:$tip" origin "$commit:refs/heads/$branch"

# AFTER THE CHANNEL, which is what deployments follow. A run that stops here has already
# withdrawn the release, and says so rather than reading as one that did nothing. A RELEASE
# A PUSHED TAG STARTED DOES NOT WAIT FOR THIS RUN, so the channel may name another by now.
now=$("$here/mark-latest-release.sh") ||
	fail "$channel named $good, but GitHub may still show another release as the latest; run this again with the same two releases to finish, or if $channel names a newer release by then, run that release's own \"latest\" job again"
[ "$now" = "$good" ] ||
	printf '> [!NOTE]\n> `%s` has moved on to %s since, so GitHub shows that as the latest release.\n\n' "$channel" "$now"

cat "$work/report"
printf '**Done.** Commit `%s` points `%s` at %s. GitHub may serve the old file for a few minutes.\n' \
	"$commit" "$channel" "$good"
