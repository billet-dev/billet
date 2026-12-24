#!/usr/bin/env bash
# Usage: scheduled-failure.sh, with REPOSITORY, WORKFLOW, WORKFLOW_ID, CONCLUSION, RUN_ID,
# RUN_ATTEMPT, RUN_URL and HEAD_SHA in the environment. Needs gh with issues: write and
# actions: read.
#
# Keeps one open issue for a scheduled workflow that is failing: a run that did not succeed
# opens it, or comments on it when it is already open, and a run that succeeds closes it.
# Exit 0: the issue says what the run did. Anything else: GitHub could not be asked or
# told, and this run fails rather than opening a second issue. That failure is itself on a
# page nobody opens, so what GitHub must answer is asked three times; and a schedule that
# never fires has no run to report.
set -euo pipefail

: "${REPOSITORY:?}" "${WORKFLOW:?}" "${WORKFLOW_ID:?}" "${CONCLUSION:?}" "${RUN_ID:?}" "${RUN_ATTEMPT:?}" "${RUN_URL:?}" "${HEAD_SHA:?}"

title="Scheduled: $WORKFLOW is failing"

# WHOLE OR NOTHING: an answer is printed only once gh says it had all of it, so a page
# GitHub did not give is a failure and never a shorter answer.
ask() {
	local answer pause
	for pause in "${RETRY_SECONDS:-10}" "${RETRY_SECONDS:-10}" ""; do
		if answer=$(gh api --paginate "$1"); then
			printf '%s\n' "$answer"
			return 0
		fi
		[ -z "$pause" ] || sleep "$pause"
	done
	return 1
}

case "$CONCLUSION" in
skipped | neutral)
	echo "$WORKFLOW ended $CONCLUSION, which says nothing about it"
	exit 0
	;;
esac

# THE NEWEST RUN DECIDES. A person may run last week's again once this week's has failed,
# and its passing would close this week's issue. One GitHub cancelled is no answer, so it
# does not stand in front of an older one.
runs=$(ask "repos/$REPOSITORY/actions/workflows/$WORKFLOW_ID/runs?branch=main&status=completed&per_page=100")
newer=$(jq -rs --argjson id "$RUN_ID" '[.[].workflow_runs[]
	| select(.id > $id and (.event == "schedule" or .event == "push") and (.conclusion | IN("cancelled", "skipped", "neutral") | not))
	| .id] | max // empty' <<<"$runs")
if [ -n "$newer" ]; then
	echo "run $newer is newer and has ended, so this one says nothing about $WORKFLOW now"
	exit 0
fi

# WHAT RAN, read before the issues, because a run GitHub cancelled for a newer one while it
# waited its turn has no jobs at all (measured 2026-12-24), and nothing failed in it.
if jobs=$(ask "repos/$REPOSITORY/actions/runs/$RUN_ID/attempts/$RUN_ATTEMPT/jobs?per_page=100"); then
	if [ "$CONCLUSION" = cancelled ] && [ "$(jq -rs '[.[].jobs[]] | length' <<<"$jobs")" = 0 ]; then
		echo "$WORKFLOW was cancelled before it had a job, as a run a newer one replaced is"
		exit 0
	fi
	failed=$(jq -rs '[.[].jobs[] | select(.conclusion != "success" and .conclusion != "skipped")
		| "- **\(.name)** (\(.conclusion // "not finished"))" + ([.steps[]? | select(.conclusion == "failure" or .conclusion == "cancelled") | .name]
			| if length > 0 then ": " + join("; ") else "" end)] | .[]' <<<"$jobs")
	[ -n "$failed" ] || failed="No job of it failed: the run ended before one could."
else
	# A failure that could not be read is still a failure to report.
	failed="Its jobs could not be read."
fi

# BILLET'S OWN ISSUES ALONE, by the account that opened them: anyone may open an issue
# with this title, and one of those is neither updated nor closed.
open=$(ask "repos/$REPOSITORY/issues?state=open&per_page=100")
issues=$(jq -rs --arg title "$title" '[add // [] | .[]
	| select(.pull_request == null and .title == $title and .user.login == "github-actions[bot]")
	| .number] | unique | .[]' <<<"$open")

if [ "$CONCLUSION" = success ]; then
	for number in $issues; do
		gh issue close "$number" --repo "$REPOSITORY" --comment "[This run]($RUN_URL) passed, at \`${HEAD_SHA:0:9}\`."
	done
	exit 0
fi

report="[This run]($RUN_URL) ended **$CONCLUSION**, at \`${HEAD_SHA:0:9}\`.

$failed"

if [ -z "$issues" ]; then
	gh issue create --repo "$REPOSITORY" --title "$title" --label bug --body "$report

A comment is added here each time it fails again, and the first run that passes closes this issue. A run dispatched by hand does neither."
	exit 0
fi
# THE OLDEST STANDS where two were ever opened; a run that passes closes them all.
gh issue comment "$(head -n 1 <<<"$issues")" --repo "$REPOSITORY" --body "$report"
