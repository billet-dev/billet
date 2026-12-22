#!/usr/bin/env bash
# ledger-postgres-tests.sh [go test flag...]: internal/state's tests that need a PostgreSQL server, and no other,
# against the one BILLET_TEST_POSTGRES_DSN names. CI's test-postgres job runs it.
#
# ONLY THOSE (#2414). The package's other tests open SQLite and run in the test job's state shard. Run again here,
# they left this suite close to its 35-minute bound: under -race on 4 CPUs the whole package took 1,569 s
# against a server, and the tests that need one take 127 s (2026-12-21).
#
# BY NAME, from internal/state/testdata/postgres-tests.txt, and each one required to have PASSED: a test renamed,
# removed or skipped fails the run, and the log names what ran. A test missing from the list fails wherever it runs,
# since the helper that hands it a server refuses it.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
cd "$here/.."

list=internal/state/testdata/postgres-tests.txt

if [ -z "${BILLET_TEST_POSTGRES_DSN:-}" ]; then
	echo "ledger-postgres-tests: BILLET_TEST_POSTGRES_DSN names no server" >&2
	exit 1
fi

tests=()
# THE LAST LINE COUNTS WITHOUT ITS NEWLINE, as the package's own reader of the list counts it.
while IFS= read -r line || [ -n "$line" ]; do
	case "$line" in
	'' | '#'*) ;;
	*) tests+=("$line") ;;
	esac
done <"$list"

if [ "${#tests[@]}" -eq 0 ]; then
	echo "ledger-postgres-tests: $list names no test" >&2
	exit 1
fi

joined=$(IFS='|' && printf '%s' "${tests[*]}")
log=$(mktemp)
trap 'rm -f "$log"' EXIT

go test -v -count=1 -run "^($joined)\$" "$@" ./internal/state/ | tee "$log"

missing=0
for t in "${tests[@]}"; do
	if ! grep -E -- "^--- PASS: $t \\([0-9.]+s\\)\$" "$log" >/dev/null; then
		echo "ledger-postgres-tests: $t did not pass: renamed, gone or skipped" >&2
		missing=1
	# AND WAS HANDED A SERVER, as the helper logs it: a test with a SQLite case too passes without its PostgreSQL one.
	elif ! grep -E -- "^ +.*_test\.go:[0-9]+: $t has a PostgreSQL ledger\$" "$log" >/dev/null; then
		echo "ledger-postgres-tests: $t passed without a PostgreSQL ledger" >&2
		missing=1
	fi
done
# NOTHING HERE MAY SKIP, a subtest included, whose parent passes all the same.
skipped=0
grep -E -- '^ *--- SKIP: ' "$log" >&2 || skipped=$?
case "$skipped" in
1) ;;
0)
	echo "ledger-postgres-tests: the tests above skipped" >&2
	missing=1
	;;
*)
	echo "ledger-postgres-tests: could not tell whether a test skipped" >&2
	missing=1
	;;
esac
[ "$missing" -eq 0 ] || exit 1

echo "ledger-postgres-tests: all ${#tests[@]} passed"
