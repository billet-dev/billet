#!/usr/bin/env bash
# Usage: scheduled-failure.sh, with REPOSITORY, WORKFLOW, CONCLUSION, RUN_ID, RUN_ATTEMPT,
# RUN_URL and HEAD_SHA in the environment. Needs gh with issues: write and actions: read.
#
# Keeps one open issue for a scheduled workflow that is failing: a run that did not succeed
# opens it, or comments on it when it is already open, and a run that succeeds closes it.
# Exit 0: the issue says what the run did. Anything else: GitHub could not be asked or
# told, and this run fails rather than opening a second issue.
set -euo pipefail

: "${REPOSITORY:?}" "${WORKFLOW:?}" "${CONCLUSION:?}" "${RUN_ID:?}" "${RUN_ATTEMPT:?}" "${RUN_URL:?}" "${HEAD_SHA:?}"

title="Scheduled: $WORKFLOW is failing"

# BILLET'S OWN ISSUES ALONE, by the account that opened them: anyone may open an issue
# with this title, and one of those is neither updated nor closed. The answer is taken
# whole before it is read, so a page GitHub did not give fails here.
open=$(gh api --paginate "repos/$REPOSITORY/issues?state=open&per_page=100")
issues=$(jq -rs --arg title "$title" '[add // [] | .[]
	| select(.pull_request == null and .title == $title and .user.login == "github-actions[bot]")
	| .number] | unique | .[]' <<<"$open")

case "$CONCLUSION" in
success)
	for number in $issues; do
		gh issue close "$number" --repo "$REPOSITORY" --comment "[This run]($RUN_URL) passed, at \`${HEAD_SHA:0:9}\`."
	done
	exit 0
	;;
skipped | neutral)
	echo "$WORKFLOW ended $CONCLUSION, which says nothing about it"
	exit 0
	;;
esac

# WHAT FAILED, for the reader. A failure that could not be read is still a failure to
# report, so this one question is allowed to go unanswered, and the issue says so.
if jobs=$(gh api --paginate "repos/$REPOSITORY/actions/runs/$RUN_ID/attempts/$RUN_ATTEMPT/jobs?per_page=100"); then
	failed=$(jq -rs '[.[].jobs[] | select(.conclusion != "success" and .conclusion != "skipped")
		| "- **\(.name)** (\(.conclusion // "not finished"))" + ([.steps[]? | select(.conclusion == "failure" or .conclusion == "cancelled") | .name]
			| if length > 0 then ": " + join("; ") else "" end)] | .[]' <<<"$jobs")
	[ -n "$failed" ] || failed="No job of it failed: the run ended before one could."
else
	failed="Its jobs could not be read."
fi

report="[This run]($RUN_URL) ended **$CONCLUSION**, at \`${HEAD_SHA:0:9}\`.

$failed"

if [ -z "$issues" ]; then
	gh issue create --repo "$REPOSITORY" --title "$title" --label bug --body "$report

A comment is added here each time it fails again, and the first run that passes closes this issue. A run started by hand does neither."
	exit 0
fi
# THE OLDEST STANDS where two were ever opened; a run that passes closes them all.
gh issue comment "$(head -n 1 <<<"$issues")" --repo "$REPOSITORY" --body "$report"
