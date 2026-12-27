#!/usr/bin/env bash
# Usage: scheduled-failure.sh, with REPOSITORY, WORKFLOW, WORKFLOW_ID, CONCLUSION, RUN_ID,
# RUN_ATTEMPT, RUN_URL and HEAD_SHA in the environment. Needs gh with issues: write and
# actions: read.
#
# Keeps one open issue for a scheduled workflow that is failing: a run that did not succeed
# opens it, or comments on it when it is already open, and a run that succeeds closes it.
# Exit 0: the issue says what the run did, or the run says nothing, and the log why.
# Anything else: GitHub could not be asked or told, and this run fails rather than opening
# a second issue or closing one it should not. That failure is itself on a page nobody
# opens, so GitHub is asked and told three times; and a schedule that never fires has no
# run to report.
set -euo pipefail

: "${REPOSITORY:?}" "${WORKFLOW:?}" "${WORKFLOW_ID:?}" "${CONCLUSION:?}" "${RUN_ID:?}" "${RUN_ATTEMPT:?}" "${RUN_URL:?}" "${HEAD_SHA:?}"

title="Scheduled: $WORKFLOW is failing"

# WHOLE OR NOTHING: an answer is printed only once gh says it had all of it, so a page
# GitHub did not give is a failure and never a shorter answer. A write whose answer was
# lost may be made twice, which costs a second comment or issue and loses nothing.
thrice() {
	local answer pause
	for pause in "${RETRY_SECONDS:-10}" "${RETRY_SECONDS:-10}" ""; do
		if answer=$("$@"); then
			printf '%s\n' "$answer"
			return 0
		fi
		[ -z "$pause" ] || sleep "$pause"
	done
	return 1
}

ask() { thrice gh api --paginate "repos/$REPOSITORY/$1"; }

# A RUN GITHUB CANCELLED WHILE IT WAITED ITS TURN, for a newer one, has no jobs at all
# (measured 2026-12-24), and nothing failed in it. Prints how many jobs a run had.
job_count() {
	local jobs
	jobs=$(ask "actions/runs/$1/jobs?per_page=100") && jq -rs '[.[].jobs[]] | length' <<<"$jobs"
}

case "$CONCLUSION" in
skipped | neutral)
	echo "$WORKFLOW ended $CONCLUSION, which says nothing about it"
	exit 0
	;;
esac

if [ "$CONCLUSION" = cancelled ] && [ "$(job_count "$RUN_ID")" = 0 ]; then
	echo "$WORKFLOW was cancelled before it had a job, as a run a newer one replaced is"
	exit 0
fi

# THE NEWEST RUN DECIDES. A person may run last week's again once this week's has failed,
# and its passing would close this week's issue. Prints the run or the attempt that came
# after this one and has an answer of its own, or nothing.
newer_answer() {
	local runs newer id conclusion count
	runs=$(ask "actions/workflows/$WORKFLOW_ID/runs?branch=main&status=completed&per_page=100") || return
	newer=$(jq -rs --argjson id "$RUN_ID" --argjson attempt "$RUN_ATTEMPT" '.[].workflow_runs[]
		| select((.id > $id or (.id == $id and .run_attempt > $attempt)) and (.event == "schedule" or .event == "push")
			and (.conclusion | IN("skipped", "neutral") | not))
		| "\(.id) \(.conclusion)"' <<<"$runs") || return
	while read -r id conclusion; do
		[ -n "$id" ] || continue
		if [ "$conclusion" = cancelled ]; then
			count=$(job_count "$id") || return
			[ "$count" != 0 ] || continue
		fi
		echo "$id"
		return 0
	done <<<"$newer"
}

# A PASS CLOSES ONLY ON PROOF that nothing newer failed. A failure that cannot be told from
# an old one is reported.
if newer=$(newer_answer); then
	if [ -n "$newer" ]; then
		echo "run $newer ended after this one, so this one says nothing about $WORKFLOW now"
		exit 0
	fi
elif [ "$CONCLUSION" = success ]; then
	echo "could not tell whether a newer run of $WORKFLOW failed, so nothing is closed" >&2
	exit 1
fi

# WHAT FAILED, for the reader. A failure that could not be read is still one to report.
if jobs=$(ask "actions/runs/$RUN_ID/attempts/$RUN_ATTEMPT/jobs?per_page=100") &&
	failed=$(jq -rs '[.[].jobs[] | select(.conclusion != "success" and .conclusion != "skipped")
		| "- **\(.name)** (\(.conclusion // "not finished"))" + ([.steps[]? | select(.conclusion == "failure" or .conclusion == "cancelled") | .name]
			| if length > 0 then ": " + join("; ") else "" end)] | .[]' <<<"$jobs"); then
	[ -n "$failed" ] || failed="No job of it failed: the run ended before one could."
else
	failed="Its jobs could not be read."
fi

# BILLET'S OWN ISSUES ALONE, by the account that opened them: anyone may open an issue
# with this title, and one of those is neither updated nor closed.
open=$(ask "issues?state=open&per_page=100")
issues=$(jq -rs --arg title "$title" '[add // [] | .[]
	| select(.pull_request == null and .title == $title and .user.login == "github-actions[bot]")
	| .number] | unique | .[]' <<<"$open")

if [ "$CONCLUSION" = success ]; then
	for number in $issues; do
		thrice gh issue close "$number" --repo "$REPOSITORY" --comment "[This run]($RUN_URL) passed, at \`${HEAD_SHA:0:9}\`."
	done
	exit 0
fi

report="[This run]($RUN_URL) ended **$CONCLUSION**, at \`${HEAD_SHA:0:9}\`.

$failed"

if [ -z "$issues" ]; then
	thrice gh issue create --repo "$REPOSITORY" --title "$title" --label bug --body "$report

A comment is added here each time it fails again, and the first run that passes closes this issue. A run dispatched by hand does neither."
	exit 0
fi
# THE OLDEST STANDS where two were ever opened; a run that passes closes them all.
thrice gh issue comment "$(head -n 1 <<<"$issues")" --repo "$REPOSITORY" --body "$report"
