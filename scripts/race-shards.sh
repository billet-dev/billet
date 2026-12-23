#!/usr/bin/env bash
# The one reader of scripts/race-shards.tsv, the packages raced as two shards, for CI's
# test-replay job and scripts/verify-changed.sh alike, so the two never split a package
# differently (#2493). Run from the repository's root:
#
#   race-shards.sh dirs                      each listed package's directory
#   race-shards.sh pattern DIR               the pattern of DIR's listed tests
#   race-shards.sh run run|skip DIR CMD...   CMD, a go test command, on that shard of DIR
#
# A list it cannot read, or that does not name DIR, is a failure and prints no pattern:
# an empty one would run every test in one shard and none in the other.
set -euo pipefail

list=scripts/race-shards.tsv

die() {
	printf 'race-shards: %s\n' "$*" >&2
	exit 1
}

# entries prints the list's lines, each checked, and fails where one is not a
# directory, a tab and a test's name, where one is named twice, or where there is none.
entries() {
	awk -F '\t' '
		/^[ \t]*(#|$)/ { next }
		NF != 2 || $1 !~ /^[A-Za-z0-9_-]+(\/[A-Za-z0-9_-]+)*$/ || $2 !~ /^Test[A-Za-z0-9_]+$/ {
			print "race-shards: line " FNR " is not a package directory, a tab and a test" > "/dev/stderr"; bad = 1; next }
		seen[$0]++ { print "race-shards: line " FNR " is named twice" > "/dev/stderr"; bad = 1; next }
		{ print; n++ }
		END { if (!bad && !n) { print "race-shards: the list names no test" > "/dev/stderr"; bad = 1 } exit bad }' "$list"
}

# names DIR prints DIR's listed tests, one a line.
names() {
	local all found
	all=$(entries) || die "$list could not be read"
	found=$(awk -F '\t' -v dir="$1" '$1 == dir { print $2 }' <<<"$all") || die "$list could not be read"
	[ -n "$found" ] || die "$list names no test of $1"
	printf '%s\n' "$found"
}

# pattern_of NAMES prints the pattern that matches those tests and no other.
pattern_of() {
	printf '^(%s)$\n' "${1//$'\n'/|}"
}

case "${1-}" in
dirs)
	[ $# -eq 1 ] || die "dirs takes no argument"
	all=$(entries) || die "$list could not be read"
	awk -F '\t' '!seen[$1]++ { print $1 }' <<<"$all"
	;;
pattern)
	[ $# -eq 2 ] || die "pattern takes a package's directory"
	expected=$(names "$2") || exit 1
	pattern_of "$expected"
	;;
run)
	[ $# -ge 4 ] || die "run takes run or skip, a package's directory and a go test command"
	shard=$2 dir=$3
	shift 3
	expected=$(names "$dir") || exit 1
	selection=$(pattern_of "$expected")
	case "$shard" in
	skip) exec "$@" -skip "$selection" "./$dir" ;;
	run) ;;
	*) die "a shard is run or skip: $shard" ;;
	esac
	log=$(mktemp "${TMPDIR:-/tmp}/race-shards.XXXXXX")
	trap 'rm -f "$log"' EXIT
	# pipefail makes go test's failure this pipeline's, and set -e this script's.
	"$@" -v -run "$selection" "./$dir" | tee "$log"
	# A NAME THAT MATCHES NOTHING IS NOT A FAILURE TO go test, and a skipped test proves
	# nothing, so each is held to have passed.
	missing=
	while IFS= read -r name; do
		grep -q "^--- PASS: $name (" "$log" || missing="$missing $name"
	done <<<"$expected"
	[ -z "$missing" ] || die "did not pass in $dir's run shard (renamed, gone or skipped):$missing"
	;;
*)
	die "usage: race-shards.sh dirs | pattern DIR | run run|skip DIR CMD..."
	;;
esac
