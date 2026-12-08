#!/usr/bin/env bash
# run-shards.sh DIR SCENARIO SHARD...: run CI's host-lifecycle retirement shards side by
# side, as CI's groups run them, each through SCENARIO converge-guard-check with the
# environment CI gives it, into DIR/SHARD.log, and its status into DIR/SHARD.status
# once it has ended. premerge.sh runs it under the heavy lock and says each shard after.
set -uo pipefail

dir=$1
scenario=$2
shift 2

for shard in "$@"; do
	(
		env -u RUNNER_NAME BILLET_GATE_REQUIRE_ROOT=1 BILLET_GATE_ONLY=retirement BILLET_GATE_SKIP=retirement-request \
			BILLET_RETIREMENT_SHARD="$shard" BILLET_RETIREMENT_REPORT="$dir/$shard.json" \
			"$scenario" converge-guard-check >"$dir/$shard.log" 2>&1
		echo "$?" >"$dir/$shard.status"
	) &
done

wait
