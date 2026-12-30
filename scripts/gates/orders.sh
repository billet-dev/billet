#!/usr/bin/env bash
# orders.sh: every order of what can happen to one job on a node (#2655), internal/node's
# TestEveryOrderOfOneJobsAnswers, without the race detector. Under -race the same test
# takes only some orders of each case, because the detector's memory grows with every one,
# so this is the one run that takes them all.
#
# IT PASSES ONLY WHERE THE TEST SAYS IT TOOK EVERY ORDER. `go test -run` exits 0 for a test
# that was renamed, skipped or not built, and the test itself holds the number it took to
# the number written beside it.
set -euo pipefail

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
. "$here/env.sh"

out=$(mktemp)
trap 'rm -f -- "$out"' EXIT

status=0
${nice_cmd[@]+"${nice_cmd[@]}"} go test -count=1 -v -timeout 15m \
	-run '^TestEveryOrderOfOneJobsAnswers$' ./internal/node >"$out" 2>&1 || status=$?
cat -- "$out"
if [ "$status" -ne 0 ]; then
	printf 'orders: the test of every order failed (go test exit %s)\n' "$status" >&2
	exit 1
fi
if ! grep -q '^--- PASS: TestEveryOrderOfOneJobsAnswers ' "$out" ||
	! grep -Eq ': every order was taken: [1-9][0-9]* orders of [1-9][0-9]* cases$' "$out"; then
	printf 'orders: go test passed, but nothing in it says that every order was taken\n' >&2
	exit 1
fi
