#!/usr/bin/env bash
# premerge.sh BASE: the one gate a session runs before it merges, on billet-testenv,
# so every session runs the same checks rather than a list of its own (#1559 left
# billetlint out of its list, #1545 the skills' tests; each broke main). BASE is the
# commit the change is measured against, the full 40 hex digits of
# `git merge-base origin/main HEAD` where the change was made.
#
#   rsync -a --delete --exclude=.git --exclude=/bin --exclude=docs/_venv ./ \
#       billet-testenv:/srv/billet/<session>/billet/
#   ssh billet-testenv '. /etc/profile.d/billet-testenv.sh &&
#       cd /srv/billet/<session>/billet && scripts/gates/premerge.sh <BASE>'
#
# WHAT IT RUNS, every step even after one failed, then what failed:
#   - no-mutants, fmt-check.sh, build.sh and cross.sh (every platform a node runs on);
#   - go vet ./... for darwin/arm64 and linux/amd64, and go mod tidy -diff;
#   - scripts/verify-changed.sh against BASE: the changed packages' tests, vet and
#     lint, and everything else the check while working selects, its
#     timing-sensitive packages last and under the heavy lock (below), and the root
#     module's changed packages again under the race detector, after them and under the
#     same lock (VERIFY_RACE, #2068);
#   - the ledger's tests against a throwaway PostgreSQL when internal/state (its
#     migrations and queries), internal/alloc or internal/server changed against BASE (THE LEDGER ON
#     POSTGRESQL);
#   - lint.sh (golangci-lint over the module, for the host and each of darwin/arm64
#     and linux/amd64 it is not) and lint-custom.sh (billetlint
#     -defaulthttp -forksafe -parallelshared -rawsql ./... for darwin/arm64 and
#     linux/amd64, and the analyzers' own tests);
#   - sqlc diff;
#   - orders.sh, every order of what can happen to one job on a node, which the race run
#     takes only some of;
#   - the skills' tests, the reader map's tests and cmd/billet's CLI-reference
#     tests, by name, whatever changed;
#   - docs.sh when docs/ changed against BASE;
#   - the app's gate (app.sh check) when what it builds from changed against BASE (app/,
#     internal/api/openapi.json, .github/tool-versions.env or app.sh itself), run by
#     verify-changed.sh with the app's pinned Node, which this gate installs (THE APP'S NODE);
#   - the Ansible collection's checks that converge nothing (the retirement shards,
#     retirement-node-shape, unit-parity, fetch-retry-check, ledger-mount-render,
#     postgres-profile) when the collection, deploy/, ci.yml, internal/ops/host or the
#     scripts that run them changed against BASE; and when its host role or its tests
#     did, host-upgrade-order, saying that CI's host-lifecycle retirement shards are the
#     pull request's own CI's to run green before it merges (THE HOST ROLE).
# golangci-lint and sqlc are held to their pins: either one at another version fails
# the run, and neither lint.sh nor sqlc diff is then asked for a verdict.
# CI runs more (the whole race suite, the command and retirement suites on PostgreSQL,
# the rehearsals, terraform); this is the part of it a change most often breaks main on,
# run where it may run whole.
#
# A CHECKOUT GIT CAN READ, which verify-changed.sh and the reader map's tests ask.
# A tree rsync'd without .git gets one here, made for this gate and marked as its
# own (.git/billet-premerge): the base commit fetched with its whole history and the
# release tags (scripts/release-ref.sh refuses a shallow clone) from PREMERGE_REMOTE
# (billet's repository by default), HEAD and the index set to it,
# the working tree untouched, so what the tree holds beyond the base is the change.
# A .git this gate made is moved to each run's BASE; any other repository is used
# as it is and never moved, and must already hold BASE. A .git that is not a
# repository (a worktree's .git file, whose directory did not travel) is refused.
# GIT_DIR is never exported: the tests run in an ordinary checkout.
#
# IN A GATE SLOT, NEVER UNDER THE HEAVY LOCK: nothing here runs a mutation, a benchmark
# or a measurement, and its -race only under the lock below, which are what
# /srv/billet/heavy.lock is for, so the run takes one of the host's gate slots (/srv/billet/gate-slot.1 to .4, PREMERGE_SLOTS
# naming others, space-separated) and runs under nice -n 10. Without slots or flock (a
# developer's own machine), it takes the lock every repository's gate shares
# (scripts/with-check-lock.sh).
#
# BUT ITS TIMING-SENSITIVE PACKAGES AND ITS RACE UNDER IT: a changed package
# scripts/verify-heavy.tsv lists (one that starts real containers, or whose wall-clock
# bounds missed under load) is tested last, by verify-changed.sh, and then the changed
# packages under -race, each under PREMERGE_HEAVY_LOCK
# (/srv/billet/heavy.lock where /srv/billet is; set it empty for none), waited for at
# most PREMERGE_HEAVY_WAIT seconds (1800) while the run keeps its slot; past that they
# are not tested, and the run fails. A run started under the heavy lock would wait on
# itself for the whole bound, so never start one there.
#
# Exit status: 0 when every step passed, 1 when one failed, 2 when nothing could be
# checked (no BASE, a .git this gate cannot use, a BASE it cannot fetch, a gate slot
# that could not be taken, every slot busy past PREMERGE_WAIT, a PREMERGE_HEAVY_WAIT
# that is not a number of seconds, a repository it did
# not make that is shallow, or too little room to build in; see ROOM TO BUILD IN).
set -uo pipefail

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
. "$here/env.sh"

# THIS CHECKOUT'S GIT AND NO OTHER: an inherited repository, index or work tree would
# point every git call below, and every test, somewhere else.
unset GIT_DIR GIT_INDEX_FILE GIT_WORK_TREE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY
# AND THE HEAVY LOCK ONLY AS THIS RUN NAMES IT: a VERIFY_HEAVY_LOCK of the caller's would
# otherwise reach verify past an empty PREMERGE_HEAVY_LOCK.
unset VERIFY_HEAVY_LOCK VERIFY_HEAVY_WAIT

say() {
	printf 'premerge: %s\n' "$*"
}

cannot_tell() {
	printf 'premerge: could not tell what to check: %s\n' "$*" >&2
	exit 2
}

if [ "$#" -ne 1 ]; then
	cannot_tell "usage: scripts/gates/premerge.sh BASE, the 40-hex commit the change is measured against (git merge-base origin/main HEAD)"
fi

base=$1
case "$base" in
*[!0-9a-f]*) cannot_tell "BASE must be a full commit id, 40 lowercase hex digits: $base" ;;
esac
if [ "${#base}" -ne 40 ]; then
	cannot_tell "BASE must be a full commit id, 40 lowercase hex digits: $base"
fi

# THE HEAVY LOCK verify-changed.sh tests the timing-sensitive packages under, read
# before anything else so a bound that is no number is refused before a slot is taken.
if [ -z "${PREMERGE_HEAVY_LOCK+set}" ] && [ -d /srv/billet ]; then
	PREMERGE_HEAVY_LOCK=/srv/billet/heavy.lock
fi
heavy_wait=${PREMERGE_HEAVY_WAIT:-1800}
case "$heavy_wait" in *[!0-9]* | ??????????*) cannot_tell "PREMERGE_HEAVY_WAIT is a number of seconds, at most nine digits: $heavy_wait" ;; esac
heavy_env=()
[ -z "${PREMERGE_HEAVY_LOCK-}" ] || heavy_env=(VERIFY_HEAVY_LOCK="$PREMERGE_HEAVY_LOCK" VERIFY_HEAVY_WAIT="$heavy_wait")

# ROOM TO BUILD IN, read before the gate writes anything, slot and marks included, so a
# disk too full for them is still made room on. billet-testenv's disk filled (484 of
# 484 GB, 2026-12-06) once its shared Go build cache grew to 361 GB in under five days,
# faster than Go's own five-day trim, and every session's gate stalled on it. Under
# PREMERGE_TRIM_BELOW_GIB (60) free where the build cache is, the cache's entries go,
# oldest first, a day unused, then twelve hours, then six, stopping once there is room
# again, at the lowest CPU and IO priority. Go refreshes an entry's mtime (an action's
# -a and an output's -d alike) when it uses one an hour old or more, so seven hours by
# mtime is six unused; it rebuilds an entry gone before it looks; and a Put of an output
# it already holds keeps the old one's mtime (copyFile, Go 1.26), which costs the next
# build that output, never its result. What is left is the moment between a removal's
# read of an entry's age and its unlink, which Go's own trim has too. That holds for a
# cache one account writes, as the host's is. Only a directory that holds Go's README
# is trimmed, and only its entries: a 64-hex name ending -a or -d, a file, in a
# two-hex-digit directory; a cached executable (a -d directory) is left. One run
# removes at a time, under a lock beside the cache, and none again within the hour, so
# four runs never walk it together, or every run once all of it is hot. Under
# PREMERGE_REFUSE_BELOW_GIB (20) free, after a removal or without one, nothing is
# checked (exit 2). Free space that cannot be read is could-not-tell, never room.
free_kib() {
	local out kib
	out=$(df -Pk -- "$1") || return 1
	# AVAILABLE IS THE FIELD BEFORE THE CAPACITY, read from the end of the one line, since
	# a device's name may hold spaces; a full ext4 says it negative to root.
	kib=$(printf '%s\n' "$out" | awk 'NR == 2 { for (i = NF; i > 1; i--) if ($i ~ /^[0-9]+%$/) { print $(i - 1); found = 1; break } }
		END { if (NR != 2 || !found) exit 1 }') || return 1
	case "$kib" in -[0-9]*) kib=0 ;; esac
	case "$kib" in '' | *[!0-9]*) return 1 ;; esac
	printf '%s\n' "$kib"
}
gib() {
	printf '%s' $(($1 / 1048576))
}
make_room() {
	local trim_below=${PREMERGE_TRIM_BELOW_GIB:-60} refuse_below=${PREMERGE_REFUSE_BELOW_GIB:-20} limit go_cache free
	for limit in "$trim_below" "$refuse_below"; do
		case "$limit" in '' | *[!0-9]* | ??????*) cannot_tell "PREMERGE_TRIM_BELOW_GIB and PREMERGE_REFUSE_BELOW_GIB are whole GiB, at most five digits: $trim_below, $refuse_below" ;; esac
	done
	trim_below=$((10#$trim_below))
	refuse_below=$((10#$refuse_below))
	# OUTSIDE THE MODULE, with the toolchain at hand: a go.mod asking a newer one would
	# have it downloaded first, onto the disk this is making room on.
	if ! go_cache=${GOCACHE:-$(cd / && GOTOOLCHAIN=local go env GOCACHE)}; then
		cannot_tell "could not read where Go's build cache is (go env GOCACHE)"
	fi
	case "$go_cache" in
	/*) ;;
	off) cannot_tell "GOCACHE is off, and Go builds nothing without its cache" ;;
	*) cannot_tell "Go's build cache is not an absolute path: $go_cache" ;;
	esac
	if ! mkdir -p -- "$go_cache"; then
		cannot_tell "could not make Go's build cache at $go_cache"
	fi
	if ! free=$(free_kib "$go_cache"); then
		cannot_tell "could not read how much is free where Go's build cache is ($go_cache)"
	fi
	if [ "$free" -lt $((trim_below * 1048576)) ]; then
		say "$(gib "$free") GiB free where Go's build cache is ($go_cache), under $trim_below GiB"
		if [ ! -f "$go_cache/README" ]; then
			say "$go_cache holds no README of Go's, so nothing in it is taken for the build cache's and removed"
		elif command -v flock >/dev/null 2>&1; then
			# ONE REMOVAL AT A TIME, waited for at most half an hour: a run that waited reads
			# the stamp the other left, and one that waited longer goes on to what is free.
			# Only the lock's own file failing to open fails the group.
			{
				if flock -n 8 || { say "waiting, at most 30 minutes, for another run's removal from $go_cache" &&
					flock -w 1800 8; }; then
					remove_old_entries "$go_cache" "$trim_below"
				else
					say "another run's removal from $go_cache held its lock (premerge-trim.lock) past 30 minutes, so this run removes nothing"
				fi
				:
			} 8>>"$go_cache/premerge-trim.lock" ||
				cannot_tell "could not open the lock on removals from Go's build cache ($go_cache/premerge-trim.lock)"
		else
			remove_old_entries "$go_cache" "$trim_below"
		fi
		local before=$free
		if ! free=$(free_kib "$go_cache"); then
			cannot_tell "could not read how much is free where Go's build cache is ($go_cache), after removing its old entries"
		fi
		say "$(gib "$free") GiB free where Go's build cache is, $(gib "$before") GiB before"
	fi
	if [ "$free" -lt $((refuse_below * 1048576)) ]; then
		cannot_tell "only $(gib "$free") GiB is free where Go's build cache is ($go_cache), under $refuse_below GiB, after removing what of it may go, so a build here could fill the disk"
	fi
}
remove_old_entries() {
	local cache=$1 goal=$(($2 * 1048576)) stamp=$1/premerge-trim.stamp recent removed free minutes
	local trimmer=(nice -n 19) h='[0-9a-f]' h64
	if recent=$(find "$stamp" -maxdepth 0 -mmin -60 2>/dev/null) && [ -n "$recent" ]; then
		say "its old entries were removed within the hour, so they are not looked for again"
		return 0
	fi
	command -v ionice >/dev/null 2>&1 && ionice -c 3 true >/dev/null 2>&1 && trimmer=(ionice -c 3 nice -n 19)
	h64=$h$h$h$h$h$h$h$h
	h64=$h64$h64$h64$h64$h64$h64$h64$h64
	local walked=0
	for minutes in 1500 780 420; do
		# FROM INSIDE THE CACHE, so its own path is no pattern; an entry is counted once
		# it is gone.
		if removed=$(cd -- "$cache" && LC_ALL=C "${trimmer[@]}" find . -mindepth 2 -maxdepth 2 -type f \
			-path './[0-9a-f][0-9a-f]/*' \( -name "$h64-a" -o -name "$h64-d" \) -mmin "+$minutes" \
			-delete -print 2>/dev/null | wc -l); then
			removed=${removed//[[:space:]]/}
			walked=1
			say "removed ${removed:-0} of its entries unused for $(((minutes - 60) / 60)) hours"
		else
			say "the removal of its entries unused for $(((minutes - 60) / 60)) hours did not finish"
		fi
		# FREE SPACE IT CANNOT READ ends the removal: the read after it decides.
		if ! free=$(free_kib "$cache") || [ "$free" -ge "$goal" ]; then
			break
		fi
	done
	# STAMPED ONLY AFTER A WALK THAT FINISHED, so one that could not is tried again.
	if [ "$walked" -eq 1 ] && ! : >"$stamp"; then
		say "could not stamp $stamp, so the next run removes again"
	fi
}
# ONCE, BEFORE THE SLOT: the run in it is this script again, marked as in it.
[ -n "${PREMERGE_LOCKED-}" ] || make_room

# ONE GATE SLOT FOR THE WHOLE RUN, under nice: the first of PREMERGE_SLOTS that is free,
# each asked without waiting, all asked again every 30 s while every one is busy. The
# slot is held by flock -o, which keeps its descriptor from the run (#1129). The run
# marks a file of the slot loop's own the moment it starts, so a run's own exit status
# of 75 is never read as a busy slot, and a run is never started twice.
if [ -z "${PREMERGE_LOCKED-}" ]; then
	if [ -z "${PREMERGE_SLOTS+set}" ] && [ -d /srv/billet ]; then
		PREMERGE_SLOTS="/srv/billet/gate-slot.1 /srv/billet/gate-slot.2 /srv/billet/gate-slot.3 /srv/billet/gate-slot.4"
	fi
	read -r -a slots <<<"${PREMERGE_SLOTS-}"
	if [ "${#slots[@]}" -eq 0 ] || ! command -v flock >/dev/null 2>&1; then
		say "no gate slots here (PREMERGE_SLOTS, and flock), so this run takes the machine's shared gate lock"
		PREMERGE_LOCKED=1 NICE= exec "$gates_root/scripts/with-check-lock.sh" "" \
			${nice_cmd[@]+"${nice_cmd[@]}"} "$here/premerge.sh" "$@"
	fi
	if ! marks=$(mktemp -d "${TMPDIR:-/tmp}/premerge.XXXXXX"); then
		cannot_tell "could not make a directory for the slot's mark"
	fi
	trap 'rm -rf "$marks"' EXIT
	# A BOUNDED WAIT: a slot held by something hung never holds a session's ssh forever.
	wait_for=${PREMERGE_WAIT:-3600}
	case "$wait_for" in *[!0-9]* | ??????????*) cannot_tell "PREMERGE_WAIT is a number of seconds, at most nine digits: $wait_for" ;; esac
	waited=0
	said=0
	while :; do
		for slot in "${slots[@]}"; do
			flock -o -n -E 75 "$slot" env PREMERGE_LOCKED=1 PREMERGE_MARK="$marks/started" NICE= \
				${nice_cmd[@]+"${nice_cmd[@]}"} "$here/premerge.sh" "$@"
			status=$?
			if [ -e "$marks/started" ]; then
				exit "$status"
			fi
			if [ "$status" -ne 75 ]; then
				printf 'premerge: the run in gate slot %s ended (%s) before it began; nothing was checked\n' "$slot" "$status" >&2
				exit 2
			fi
		done
		if [ "$waited" -ge "$wait_for" ]; then
			printf 'premerge: every gate slot (%s) was busy for %s s (PREMERGE_WAIT); nothing was checked\n' "${slots[*]}" "$waited" >&2
			exit 2
		fi
		if [ "$said" -eq 0 ]; then
			say "every gate slot (${slots[*]}) is busy; asking again every 30 s, for at most ${wait_for} s"
			said=1
		fi
		pause=$((wait_for - waited))
		[ "$pause" -le 30 ] || pause=30
		sleep "$pause"
		waited=$((waited + pause))
	done
fi
if [ -n "${PREMERGE_MARK-}" ] && ! : >"$PREMERGE_MARK"; then
	cannot_tell "could not mark this run started"
fi
# READ ONCE, AND NO STEP INHERITS THEM: a step that runs this gate's own tests would
# otherwise find itself already in a slot, and take none.
unset PREMERGE_LOCKED PREMERGE_MARK

# A GOLANGCI-LINT CACHE OF THIS RUN'S OWN, empty, as CI's lint job runs with none: the
# host's shared one answered this gate's first run with findings in another session's
# checkout (/srv/billet/<other>/billet/internal/webauth, 2026-12-06), since its entries
# are keyed by content and carry the path they were made under. Every lint pass in the
# run, verify-changed.sh's included, uses it.
if ! lint_cache=$(mktemp -d "${TMPDIR:-/tmp}/premerge-golangci.XXXXXX"); then
	cannot_tell "could not make a golangci-lint cache for this run"
fi
# AND THE LEDGER'S POSTGRESQL, once one was asked for (THE LEDGER ON POSTGRESQL), on any
# exit, WITH ITS DATABASE: `docker rm -f` keeps the volume the image declares, one started
# with --rm included (Docker 29.9.2, 2026-12-24), and gates had left billet-testenv 282.
#
# ONE WHOSE START WAS INTERRUPTED IS LOOKED FOR, for ten seconds: Docker goes on making a
# container whose client has gone, and in 6 of 16 starts interrupted that day it was made
# after a removal that had answered 0 for finding none.
pg_container=
pg_starting=0
remove_pg() {
	local n=0
	if [ "$pg_starting" -eq 0 ]; then
		docker rm -f -v "$pg_container" >/dev/null 2>&1
		return
	fi
	while [ "$n" -lt 20 ]; do
		if docker inspect "$pg_container" >/dev/null 2>&1 && docker rm -f -v "$pg_container" >/dev/null 2>&1; then
			return
		fi
		sleep 0.5
		n=$((n + 1))
	done
}
cleanup() {
	rm -rf "$lint_cache"
	[ -z "$pg_container" ] || remove_pg
}
trap cleanup EXIT
export GOLANGCI_LINT_CACHE=$lint_cache

# THE CHECKOUT, read before anything runs.
marker=.git/billet-premerge
owned=0
if [ -L .git ] || { [ -e .git ] && [ ! -d .git ]; }; then
	cannot_tell "$gates_root/.git is not a repository's directory (a worktree's .git file does not travel); rsync with --exclude=.git"
elif [ -d .git ]; then
	# THIS GATE'S OWN, LEFT HALF MADE by a run that ended between its mark and its
	# repository: finished here, never refused for ever after.
	if [ -f "$marker" ] && [ ! -e .git/HEAD ] && ! git init -q; then
		cannot_tell "could not finish this gate's repository in $gates_root"
	fi
	if ! top=$(git rev-parse --show-toplevel 2>/dev/null) || [ "$(CDPATH='' cd -- "$top" && pwd -P)" != "$gates_root" ]; then
		cannot_tell "$gates_root/.git is not a repository git can read here; remove it, and this gate makes its own"
	fi
	[ -f "$marker" ] && owned=1
else
	# THE MARK FIRST, then the repository: a run ended between the two leaves a .git
	# the next run still knows as its own.
	if ! mkdir .git || ! : >"$marker" || ! git init -q; then
		cannot_tell "could not make a repository in $gates_root"
	fi
	owned=1
fi

if [ "$owned" -eq 1 ]; then
	remote=${PREMERGE_REMOTE:-https://github.com/billet-dev/billet.git}
	# THE BASE'S WHOLE HISTORY AND THE RELEASE TAGS, as CI's checkout has them
	# (fetch-depth: 0): scripts/release-ref.sh reads the first-parent chain back to the
	# release a tree belongs to, and refuses a shallow clone, so a test that asks it
	# (actions' sibling refs) failed every run that selected it on a --depth=1 base. The
	# first fetch into a tree takes the whole history once; a later one, what is new.
	# A repository a shallow fetch left is made whole.
	if ! shallow=$(git rev-parse --is-shallow-repository); then
		cannot_tell "git could not say whether this gate's repository is shallow"
	fi
	if [ "$shallow" != false ] || ! git cat-file -e "$base^{commit}" 2>/dev/null; then
		unshallow=()
		[ "$shallow" = false ] || unshallow=(--unshallow)
		say "fetching $base, its history and the release tags from $remote"
		# THE RELEASE TAGS ALONE, FORCED AND PRUNED, as a fresh checkout has them: v0 is
		# moved by every release (cut-release.yml), and a fetch that may not move a tag
		# it holds fails every run after one. Within a bound, as ls-remote's below.
		if ! GIT_HTTP_LOW_SPEED_LIMIT=1000 GIT_HTTP_LOW_SPEED_TIME=60 git fetch -q --prune --no-tags \
			${unshallow[@]+"${unshallow[@]}"} "$remote" "$base" '+refs/tags/v*:refs/tags/v*'; then
			cannot_tell "could not fetch $base, its history and the release tags from $remote"
		fi
		if ! shallow=$(git rev-parse --is-shallow-repository) || [ "$shallow" != false ]; then
			cannot_tell "this gate's repository is still shallow after its fetch from $remote, so what CI's whole history answers cannot be told"
		fi
	fi
	# HEAD AND THE INDEX TO BASE, the working tree as it is: what it holds beyond
	# BASE is then exactly what git diff and the untracked list say.
	if ! git cat-file -e "$base^{commit}" 2>/dev/null ||
		! git symbolic-ref HEAD refs/heads/premerge ||
		! git update-ref refs/heads/premerge "$base" ||
		! git read-tree "$base"; then
		cannot_tell "could not set this gate's repository to $base"
	fi
elif ! git cat-file -e "$base^{commit}" 2>/dev/null; then
	cannot_tell "$base is not in this checkout's repository, which this gate does not change; fetch it"
elif ! shallow=$(git rev-parse --is-shallow-repository) || [ "$shallow" != false ]; then
	# A SHALLOW REPOSITORY OF SOMEONE ELSE'S cannot answer what CI's whole history does
	# (scripts/release-ref.sh refuses one), and is not this gate's to deepen.
	cannot_tell "this checkout's repository is shallow, or that could not be read, and this gate does not change it; fetch its whole history with tags (git fetch --unshallow --tags), or rsync the tree without .git"
fi

# THE MERGE, NOT THE BRANCH, is what main will hold: a base behind main's tip checks a
# branch that may not survive the merge (two changes each under a limit, over it
# together, as #1563's was). Said at the start and again at the end, never refused, and
# read within a bound: a stalled remote never holds the slot.
tip_note=
if tip=$(GIT_HTTP_LOW_SPEED_LIMIT=1000 GIT_HTTP_LOW_SPEED_TIME=20 \
	git ls-remote "${PREMERGE_REMOTE:-https://github.com/billet-dev/billet.git}" refs/heads/main 2>/dev/null) &&
	tip=${tip%%[[:space:]]*} && [ -n "$tip" ]; then
	if [ "$tip" != "$base" ]; then
		tip_note="$base is not main's tip ($tip); merge origin/main into the branch and run this against the new base, so it checks what the merge will hold"
	fi
else
	tip_note="could not read main's tip, so whether $base is behind it is not known"
fi
[ -z "$tip_note" ] || say "$tip_note"

# WHETHER docs/ CHANGED, read with its status: a listing that fails is
# could-not-tell, never "nothing changed".
if ! docs_diff=$(git diff --name-only --no-renames "$base" -- docs) ||
	! docs_new=$(git ls-files --others --exclude-standard -- docs); then
	cannot_tell "could not read what changed under docs/ against $base"
fi

# WHETHER WHAT THE COLLECTION'S STATIC CHECKS READ CHANGED: the collection, the units
# unit-parity compares its templates with, the workflow and scripts that place and run
# its retirement shards, and the Go tests those shards partition
# (check-retirement-shards.py reads internal/ops/host's TestRetirement* names). Read
# with its status, as docs/ is.
collection_inputs=(ansible_collections deploy .github/workflows/ci.yml scripts/check-retirement-shards.py
	scripts/gates/scenario.sh internal/ops/host)
if ! collection_diff=$(git diff --name-only --no-renames "$base" -- "${collection_inputs[@]}") ||
	! collection_new=$(git ls-files --others --exclude-standard -- "${collection_inputs[@]}"); then
	cannot_tell "could not read what changed of the Ansible collection's checks' inputs against $base"
fi

# WHETHER THE HOST ROLE OR THE COLLECTION'S TESTS CHANGED, which the host-lifecycle
# shards converge and host-upgrade-order reads (THE HOST ROLE). Read with its status, as docs/ is.
hostrole_inputs=(ansible_collections/billet_dev/billet/roles/host ansible_collections/billet_dev/billet/tests)
if ! hostrole_diff=$(git diff --name-only --no-renames "$base" -- "${hostrole_inputs[@]}") ||
	! hostrole_new=$(git ls-files --others --exclude-standard -- "${hostrole_inputs[@]}"); then
	cannot_tell "could not read what changed of the host role and the collection's tests against $base"
fi

# WHETHER WHAT THE APP IS BUILT FROM CHANGED: the app but for its Go (the package that
# embeds the export, a Go package's to check), the API's document its types are written
# from, the pin of the Node it is built with, and its gate. verify-changed.sh's app case
# names the same paths, and decides; scripts/premerge_app_test.go holds the two to each
# input. An API change whose app/src/api/schema.ts was not
# written again went to main through this gate, which ran no app check (#1649, and #1624
# before it), and CI's app job failed there. Read with its status, as docs/ is.
app_inputs=(app ':(exclude,glob)app/**/*.go' internal/api/openapi.json .github/tool-versions.env scripts/gates/app.sh)
if ! app_diff=$(git diff --name-only --no-renames "$base" -- "${app_inputs[@]}") ||
	! app_new=$(git ls-files --others --exclude-standard -- "${app_inputs[@]}"); then
	cannot_tell "could not read what changed of what the app is built from against $base"
fi

# WHETHER THE LEDGER CHANGED: internal/state, its migrations and queries among it, and
# internal/alloc and internal/server, which write it. Read with its status, as docs/ is.
ledger_inputs=(internal/state internal/alloc internal/server)
if ! ledger_diff=$(git diff --name-only --no-renames "$base" -- "${ledger_inputs[@]}") ||
	! ledger_new=$(git ls-files --others --exclude-standard -- "${ledger_inputs[@]}"); then
	cannot_tell "could not read what changed of the ledger against $base"
fi

say "checking $gates_root against $base"

failed=()
step() {
	local name=$1
	shift
	printf '\npremerge: == %s\n' "$name"
	if ! "$@"; then
		failed+=("$name")
	fi
}

# THE PINNED TOOLS, or a verdict that is some other version's.
pinned=1
if ! version=$(golangci-lint version 2>&1) ||
	case "$version" in *"version ${GOLANGCI_VERSION#v} "* | *"version $GOLANGCI_VERSION "*) false ;; *) true ;; esac then
	say "golangci-lint is not the pinned $GOLANGCI_VERSION ($version); scripts/gates/tools.sh installs it"
	failed+=("golangci-lint at its pin")
	pinned=0
fi
if ! version=$(sqlc version 2>&1) || [ "$version" != "$SQLC_VERSION" ]; then
	say "sqlc is not the pinned $SQLC_VERSION ($version); scripts/gates/tools.sh installs it"
	failed+=("sqlc at its pin")
	pinned=0
fi

step no-mutants python3 scripts/check-no-mutants.py
step fmt-check "$here/fmt-check.sh"
step build "$here/build.sh"
step cross "$here/cross.sh"
for target in darwin/arm64 linux/amd64; do
	step "vet $target" env GOOS="${target%/*}" GOARCH="${target#*/}" ${nice_cmd[@]+"${nice_cmd[@]}"} go vet ./...
done
step tidy go mod tidy -diff
# THE APP'S NODE, the one CI's app job builds with (NODE_VERSION), installed once into a
# directory of the gates' own and never system-wide: the official tarball, its SHA-256 held to
# the release's SHASUMS256.txt, unpacked beside its final place and moved there whole, under a
# lock beside it, so two runs never install it together and a run that died leaves nothing
# taken for it. The sum is the release's own, fetched over TLS from the same origin: it proves
# the tarball arrived whole, and nodejs.org's certificate is what proves whose it is. PREMERGE_TOOLS names the directory (/srv/billet/premerge-tools on a host with
# gate slots, the user's cache otherwise) and PREMERGE_NODE_DIST the releases' base URL.
# Installed only when what the app is built from changed; verify-changed.sh runs the app's
# gate with it, and with VERIFY_REQUIRE_APP set, a Node that could not be installed fails
# that check rather than leaving it unchecked.
node_bin=
install_node() {
	local tools=${PREMERGE_TOOLS-} dist=${PREMERGE_NODE_DIST:-https://nodejs.org/dist} os arch name tmp want got
	if [ -z "$tools" ]; then
		if [ -d /srv/billet ]; then
			tools=/srv/billet/premerge-tools
		else
			tools=${XDG_CACHE_HOME:-$HOME/.cache}/billet-premerge
		fi
	fi
	case "$(uname -s)" in Linux) os=linux ;; Darwin) os=darwin ;; *) say "no Node is published for $(uname -s)"; return 1 ;; esac
	case "$(uname -m)" in x86_64 | amd64) arch=x64 ;; aarch64 | arm64) arch=arm64 ;; *) say "no Node is published for $(uname -m)"; return 1 ;; esac
	name=node-$NODE_VERSION-$os-$arch
	if [ -x "$tools/$name/bin/node" ] && [ "$("$tools/$name/bin/node" --version 2>/dev/null)" = "$NODE_VERSION" ]; then
		node_bin=$tools/$name/bin
		return 0
	fi
	if ! mkdir -p -- "$tools"; then
		say "could not make $tools for the app's Node"
		return 1
	fi
	(
		# LONGER THAN AN INSTALL CAN TAKE (its downloads' bounds, 660 s, and the unpacking), so a
		# slow install another run holds is waited for, never taken for a hung one.
		if command -v flock >/dev/null 2>&1 && ! flock -w 1200 8; then
			say "another run's install of the app's Node held its lock past twenty minutes"
			exit 1
		fi
		# WHAT A RUN KILLED MID-INSTALL LEFT, a day old, goes.
		find "$tools" -mindepth 1 -maxdepth 1 -name '.install.*' -mmin +1440 -exec rm -rf {} + 2>/dev/null
		# ANOTHER RUN MAY HAVE INSTALLED IT WHILE THIS ONE WAITED.
		if [ -x "$tools/$name/bin/node" ] && [ "$("$tools/$name/bin/node" --version 2>/dev/null)" = "$NODE_VERSION" ]; then
			exit 0
		fi
		tmp=$(mktemp -d "$tools/.install.XXXXXX") || exit 1
		trap 'rm -rf "$tmp"' EXIT
		say "installing the app's Node $NODE_VERSION ($name) into $tools from $dist"
		if ! curl -fsSL --proto-redir =https --max-time 600 -o "$tmp/$name.tar.xz" "$dist/$NODE_VERSION/$name.tar.xz" ||
			! curl -fsSL --proto-redir =https --max-time 60 -o "$tmp/SHASUMS256.txt" "$dist/$NODE_VERSION/SHASUMS256.txt"; then
			say "could not download $name.tar.xz and its SHASUMS256.txt from $dist"
			exit 1
		fi
		want=$(awk -v f="$name.tar.xz" '$2 == f { print $1 }' "$tmp/SHASUMS256.txt")
		if command -v sha256sum >/dev/null 2>&1; then
			got=$(sha256sum "$tmp/$name.tar.xz") || exit 1
		else
			got=$(shasum -a 256 "$tmp/$name.tar.xz") || exit 1
		fi
		got=${got%% *}
		if [ "${#want}" -ne 64 ] || [ "$got" != "$want" ]; then
			say "$name.tar.xz's SHA-256 is $got, and SHASUMS256.txt names ${want:-none}; it is not installed"
			exit 1
		fi
		if ! tar -xJf "$tmp/$name.tar.xz" -C "$tmp" ||
			[ "$("$tmp/$name/bin/node" --version 2>/dev/null)" != "$NODE_VERSION" ]; then
			say "$name.tar.xz did not unpack to a Node that says $NODE_VERSION; it is not installed"
			exit 1
		fi
		# ONE THAT DID NOT GO would take the new Node inside it: refused.
		if ! rm -rf -- "${tools:?}/$name" || [ -e "$tools/$name" ]; then
			say "could not remove the Node at $tools/$name that is not $NODE_VERSION"
			exit 1
		fi
		mv "$tmp/$name" "$tools/$name" || exit 1
	) 8>>"$tools/install.lock" || return 1
	node_bin=$tools/$name/bin
}
if [ -n "$app_diff$app_new" ]; then
	if install_node; then
		say "the app's gate runs in the changed packages' step, with Node $NODE_VERSION from $node_bin"
	else
		failed+=("the app's pinned Node")
	fi
else
	say "nothing the app is built from changed against $base; its gate is not run"
fi
app_path=()
[ -z "$node_bin" ] || app_path=(PATH="$node_bin:$PATH")
step "the changed packages" env VERIFY_BASE="$base" VERIFY_REQUIRE_APP=1 VERIFY_RACE=1 ${app_path[@]+"${app_path[@]}"} \
	${heavy_env[@]+"${heavy_env[@]}"} "$gates_root/scripts/verify-changed.sh"

# THE LEDGER ON POSTGRESQL, when it changed: #2062's SQL that only PostgreSQL refuses
# reached main through this gate, which ran none (#2068). internal/state's tests with
# BILLET_TEST_POSTGRES_DSN and internal/alloc's and internal/server's with
# BILLET_TEST_LEDGER=postgres, as CI's test-postgres job runs them, against a container of CI's own image (pg_image, which
# scripts/premerge_test.go holds to that job's service) with CI's max_locks_per_transaction
# and vacuum_truncate (#853: autovacuum truncating a catalog held a writer past its
# lock_timeout), with room for 300 connections, since internal/alloc and internal/server run
# beside each other here and need most of the image's 100 (#2800), on a loopback port Docker picks,
# named for this run and removed after it, on any end but a SIGKILL. In the gate slot: these are plain tests, without -race (verify-changed.sh's race
# already took internal/state and internal/alloc where they changed). A Docker that cannot
# start it, or a server not ready within a minute, fails the step rather than skipping it.
pg_image=postgres:18-alpine
ledger_on_postgres() {
	local name ready=0 i hostport dsn ok=0
	if ! command -v docker >/dev/null 2>&1; then
		say "docker is not here, so the ledger was NOT tested against PostgreSQL"
		return 1
	fi
	name=premerge-pg-$$-$RANDOM
	say "starting $name from $pg_image"
	# NAMED BEFORE IT IS STARTED, so a run that ends meanwhile removes it too.
	pg_container=$name
	pg_starting=1
	if ! docker run -d --rm --name "$name" --label billet-premerge=ledger \
		-e POSTGRES_USER=billet -e POSTGRES_PASSWORD=billet -e POSTGRES_DB=billet \
		-p 127.0.0.1::5432 "$pg_image" -c max_locks_per_transaction=1024 -c vacuum_truncate=off -c max_connections=300 >/dev/null; then
		pg_starting=0
		say "docker could not start $pg_image"
		return 1
	fi
	pg_starting=0
	for i in $(seq 60); do
		if docker exec "$name" pg_isready -q -h 127.0.0.1 -U billet -d billet >/dev/null 2>&1; then
			ready=1
			break
		fi
		sleep 1
	done
	if [ "$ready" -ne 1 ] || ! hostport=$(docker port "$name" 5432/tcp) || [ -z "$hostport" ]; then
		say "$name was not ready, or named no port, within a minute"
		return 1
	fi
	hostport=${hostport%%$'\n'*}
	dsn="postgres://billet:billet@127.0.0.1:${hostport##*:}/billet?sslmode=disable"
	say "internal/state, internal/alloc and internal/server against $name (127.0.0.1:${hostport##*:})"
	env BILLET_TEST_POSTGRES_DSN="$dsn" ${nice_cmd[@]+"${nice_cmd[@]}"} go test -count=1 -timeout 35m ./internal/state/ || ok=1
	# ABOVE WHAT A BUSY HOST MAKES OF IT: internal/alloc takes 14 to 17 minutes here, and was cut off
	# at 20 with nothing hung, at a load of 23 to 26 on 16 cores (2026-12-28).
	env BILLET_TEST_POSTGRES_DSN="$dsn" BILLET_TEST_LEDGER=postgres ${nice_cmd[@]+"${nice_cmd[@]}"} \
		go test -count=1 -timeout 35m ./internal/alloc/ ./internal/server/ || ok=1
	docker rm -f -v "$name" >/dev/null 2>&1 && pg_container=
	return "$ok"
}
if [ -n "$ledger_diff$ledger_new" ]; then
	step "the ledger on PostgreSQL" ledger_on_postgres
else
	say "none of internal/state, internal/alloc and internal/server changed against $base; the ledger is not tested against PostgreSQL"
fi
if [ "$pinned" -eq 1 ]; then
	step lint "$here/lint.sh"
	step sqlc sqlc diff
fi
step lint-custom "$here/lint-custom.sh"
# IN THE GATE SLOT, not under the heavy lock: it is a plain test, without -race.
step "every order of a job" "$here/orders.sh"
step "the skills and the reader map" ${nice_cmd[@]+"${nice_cmd[@]}"} go test -count=1 \
	-run '^(TestEverySkillSentenceIsKeptOrDroppedWithAReason|TestEverySkillFollowsTheRepositoryRules|TestTheSkillRulesRefuseWhatTheyDescribe|TestTheRepositorysReadersAreSelected|TestADirectoryReadCrossingANestedPackageIsARead|TestEveryDeclaredReaderExists|TestEveryInventoryOfTheTreeIsRunForAnyGoChange)$' ./scripts
step "the CLI reference" ${nice_cmd[@]+"${nice_cmd[@]}"} go test -count=1 \
	-run '^(TestTheCLIReferenceMatchesTheCommands|TestEveryDocumentedCommandDispatchesToItsFlagSet)$' ./cmd/billet
if [ -n "$docs_diff$docs_new" ]; then
	step docs "$here/docs.sh"
else
	say "docs/ did not change against $base; the docs build is not run"
fi
# THE HOST ROLE, when it or the collection's tests changed: host-upgrade-order, which
# reads the role's task files and converges nothing, here; and the rule for the rest.
# Two changes to the role broke CI's host-lifecycle retirement shards and
# host-upgrade-order on main on 2026-12-08 (#1736, #1742), with this gate green, and
# held a release. The shards are not run here: one after another they take about 74
# minutes on billet-testenv, each under its heavy lock, which a mutation run held for
# hours that day while six more waited. CI runs them, on GitHub's hosted runners, side
# by side and at no cost, so such a change lets its pull request's own CI run finish
# green before it merges, rather than cancelling it, and this run says so.
# host-upgrade-order needs ansible.posix at the collection's pin where the scenarios
# look for it (PREMERGE_ANSIBLE_COLLECTIONS, by default the user's and the system's:
# billet-testenv keeps one under /usr/share/ansible/collections for every account), or
# the run fails, naming it.
host_role_checks() {
	if [ -z "$hostrole_diff$hostrole_new" ]; then
		say "neither the host role nor the collection's tests changed against $base; host-upgrade-order is not run"
		return 0
	fi

	say "the host role or the collection's tests changed: CI's host-lifecycle retirement shards are not run here; let this pull request's own CI run finish green before it merges, rather than cancelling it"

	local posix_pin posix_found="" dir manifest
	posix_pin=$(awk '$1 == "ansible.posix" { print $2 }' ansible_collections/billet_dev/billet/tests/collections.pins 2>/dev/null)
	local IFS=:
	for dir in ${PREMERGE_ANSIBLE_COLLECTIONS:-$HOME/.ansible/collections:/usr/share/ansible/collections}; do
		manifest=$dir/ansible_collections/ansible/posix/MANIFEST.json
		[ -f "$manifest" ] || continue
		posix_found=$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["collection_info"]["version"])' \
			"$manifest" 2>/dev/null) || posix_found="(unread at $dir)"
		break
	done
	unset IFS

	if [ -z "$posix_pin" ] || [ "$posix_found" != "$posix_pin" ]; then
		say "ansible.posix is not the collection's pinned ${posix_pin:-(unread)} (${posix_found:-none found}); host-upgrade-order is not run"
		failed+=("ansible.posix at its pin")
		return 0
	fi

	step "the collection's host-upgrade-order" "$here/scenario.sh" host-upgrade-order
}

# THE COLLECTION'S CHECKS THAT CONVERGE NOTHING, as CI's host-lifecycle groups run them
# (#1607's role template went in without its retained-drift row, and main's
# retained_drift.py failed): the retirement shards' coverage, which needs no Ansible;
# retirement-node-shape, which binds every retained operation and template to
# retained-drift.json and runs the role's refusals, validations and operand producers
# on localhost, writing only into temporary directories of its own and refusing a
# witness that would reach beyond one; unit-parity; fetch-retry-check; and the two
# scenarios that only render (ledger-mount-render, postgres-profile, postgres-binary-change-check). The scenarios
# left to CI converge the role, a binary or a service, which this host must not have
# done to it. ansible-core is held to the collection's pin, which a PR that moves the
# pin meets only once billet-testenv's ansible-core is moved to it (its README's owner
# installs it as CI does, by pip at the pin).
if [ -n "$collection_diff$collection_new" ]; then
	step "the retirement shards" python3 scripts/check-retirement-shards.py
	ansible_pin=$(cat ansible_collections/billet_dev/billet/tests/ansible-core-version 2>/dev/null)
	ansible_version=
	if [ -z "$ansible_pin" ] || ! ansible_version=$(ansible-playbook --version 2>&1) ||
		case "$ansible_version" in *"[core $ansible_pin]"*) false ;; *) true ;; esac then
		say "ansible-core is not the collection's pinned ${ansible_pin:-(unread)} (${ansible_version%%$'\n'*}); its scenarios are not run"
		failed+=("ansible-core at its pin")
	else
		for scenario in retirement-node-shape unit-parity fetch-retry-check ledger-mount-render postgres-profile postgres-binary-change-check; do
			step "the collection's $scenario" "$here/scenario.sh" "$scenario"
		done
		host_role_checks
	fi
else
	say "nothing the Ansible collection's checks read changed against $base; they are not run"
fi

printf '\n'
[ -z "$tip_note" ] || say "$tip_note"
if [ "${#failed[@]}" -gt 0 ]; then
	say "FAILED against $base:"
	for f in "${failed[@]}"; do
		printf 'premerge:   %s\n' "$f"
	done
	exit 1
fi
say "every step passed against $base"
