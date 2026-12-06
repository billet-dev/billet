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
#     lint, and everything else the check while working selects;
#   - lint.sh (golangci-lint over the module, for the host and each of darwin/arm64
#     and linux/amd64 it is not) and lint-custom.sh (billetlint -forksafe
#     -parallelshared -rawsql ./... for darwin/arm64 and linux/amd64, and the
#     analyzers' own tests);
#   - sqlc diff;
#   - the skills' tests, the reader map's tests and cmd/billet's CLI-reference
#     tests, by name, whatever changed;
#   - docs.sh when docs/ changed against BASE.
# golangci-lint and sqlc are held to their pins: either one at another version fails
# the run, and neither lint.sh nor sqlc diff is then asked for a verdict.
# CI runs more (the race suite, PostgreSQL, the rehearsals, terraform); this is the
# part of it a change most often breaks main on, run where it may run whole.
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
# IN A GATE SLOT, NEVER THE HEAVY LOCK: nothing here runs -race, a mutation, a benchmark
# or a measurement, which are what /srv/billet/heavy.lock is for, so the run takes one
# of the host's gate slots (/srv/billet/gate-slot.1 to .4, PREMERGE_SLOTS naming others,
# space-separated) and runs under nice -n 10. Without slots or flock (a developer's own
# machine), it takes the lock every repository's gate shares (scripts/with-check-lock.sh).
#
# Exit status: 0 when every step passed, 1 when one failed, 2 when nothing could be
# checked (no BASE, a .git this gate cannot use, a BASE it cannot fetch, a gate slot
# that could not be taken, every slot busy past PREMERGE_WAIT, a repository it did
# not make that is shallow, or too little room to build in; see ROOM TO BUILD IN).
set -uo pipefail

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
. "$here/env.sh"

# THIS CHECKOUT'S GIT AND NO OTHER: an inherited repository, index or work tree would
# point every git call below, and every test, somewhere else.
unset GIT_DIR GIT_INDEX_FILE GIT_WORK_TREE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY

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

# ROOM TO BUILD IN, read before anything builds. billet-testenv's disk filled (484 of
# 484 GB, 2026-12-06) once its shared Go build cache grew to 361 GB in under five days,
# faster than Go's own five-day trim, and every session's gate stalled on it. Under
# PREMERGE_TRIM_BELOW_GIB (60) free where the build cache is, the cache's entries unused
# for six hours go, at the lowest CPU and IO priority: Go refreshes an entry's mtime
# whenever it uses one more than an hour old, so a hot entry is never one. Under
# PREMERGE_REFUSE_BELOW_GIB (20) after that, nothing is checked (exit 2). Free space
# that cannot be read is could-not-tell, never room.
free_kib() {
	local out kib
	out=$(df -Pk -- "$1") || return 1
	kib=$(printf '%s\n' "$out" | awk 'NR == 2 { print $4 }') || return 1
	case "$kib" in '' | *[!0-9]*) return 1 ;; esac
	printf '%s\n' "$kib"
}
trim_below=${PREMERGE_TRIM_BELOW_GIB:-60}
refuse_below=${PREMERGE_REFUSE_BELOW_GIB:-20}
case "$trim_below$refuse_below" in '' | *[!0-9]*) cannot_tell "PREMERGE_TRIM_BELOW_GIB and PREMERGE_REFUSE_BELOW_GIB are whole GiB: $trim_below, $refuse_below" ;; esac
if ! go_cache=${GOCACHE:-$(go env GOCACHE)} || [ -z "$go_cache" ] || [ "$go_cache" = off ] ||
	! mkdir -p -- "$go_cache"; then
	cannot_tell "could not read where Go's build cache is (go env GOCACHE)"
fi
if ! free=$(free_kib "$go_cache"); then
	cannot_tell "could not read how much is free where Go's build cache is ($go_cache)"
fi
if [ "$free" -lt $((trim_below * 1048576)) ]; then
	say "$((free / 1048576)) GiB free where Go's build cache is ($go_cache), under $trim_below GiB: removing its entries unused for six hours"
	trimmer=(nice -n 19)
	command -v ionice >/dev/null 2>&1 && trimmer=(ionice -c 3 nice -n 19)
	# ONLY THE CACHE'S ENTRIES, <hash>-a and <hash>-d in its two-hex-digit directories:
	# never its README, its trim stamp or anything else that lives there.
	if ! removed=$("${trimmer[@]}" find "$go_cache" -mindepth 2 -maxdepth 2 -type f -path "$go_cache/[0-9a-f][0-9a-f]/*" \
		\( -name '*-a' -o -name '*-d' \) -mmin +360 -print -delete | wc -l); then
		say "the removal in $go_cache did not finish; what is free after it decides"
	fi
	if ! after=$(free_kib "$go_cache"); then
		cannot_tell "could not read how much is free where Go's build cache is ($go_cache), after removing its old entries"
	fi
	say "removed ${removed// /} entries unused for six hours, freeing $(((after - free) / 1048576)) GiB: $((after / 1048576)) GiB free"
	if [ "$after" -lt $((refuse_below * 1048576)) ]; then
		cannot_tell "only $((after / 1048576)) GiB is free where Go's build cache is ($go_cache), under $refuse_below GiB even after removing its old entries, so a build here could fill the disk"
	fi
fi

# A GOLANGCI-LINT CACHE OF THIS RUN'S OWN, empty, as CI's lint job runs with none: the
# host's shared one answered this gate's first run with findings in another session's
# checkout (/srv/billet/<other>/billet/internal/webauth, 2026-12-06), since its entries
# are keyed by content and carry the path they were made under. Every lint pass in the
# run, verify-changed.sh's included, uses it.
if ! lint_cache=$(mktemp -d "${TMPDIR:-/tmp}/premerge-golangci.XXXXXX"); then
	cannot_tell "could not make a golangci-lint cache for this run"
fi
trap 'rm -rf "$lint_cache"' EXIT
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
step "the changed packages" env VERIFY_BASE="$base" "$gates_root/scripts/verify-changed.sh"
if [ "$pinned" -eq 1 ]; then
	step lint "$here/lint.sh"
	step sqlc sqlc diff
fi
step lint-custom "$here/lint-custom.sh"
step "the skills and the reader map" ${nice_cmd[@]+"${nice_cmd[@]}"} go test -count=1 \
	-run '^(TestEverySkillSentenceIsKeptOrDroppedWithAReason|TestEverySkillFollowsTheRepositoryRules|TestTheSkillRulesRefuseWhatTheyDescribe|TestTheRepositorysReadersAreSelected|TestADirectoryReadCrossingANestedPackageIsARead|TestEveryDeclaredReaderExists)$' ./scripts
step "the CLI reference" ${nice_cmd[@]+"${nice_cmd[@]}"} go test -count=1 \
	-run '^(TestTheCLIReferenceMatchesTheCommands|TestEveryDocumentedCommandDispatchesToItsFlagSet)$' ./cmd/billet
if [ -n "$docs_diff$docs_new" ]; then
	step docs "$here/docs.sh"
else
	say "docs/ did not change against $base; the docs build is not run"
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
