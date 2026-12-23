#!/usr/bin/env bash
# verify-changed.sh: check what this checkout changed, and nothing else.
#
# scripts/gates/verify.sh runs it, under the machine-wide lock. It is the local
# check while working; CI runs the full gate (scripts/gates/check.sh's steps, the
# race suite, the linux lint pass, billet's own
# analyzers, the cross builds, PostgreSQL, the docs and terraform jobs) on every
# push. A full gate on a shared Mac is what starved one into a kernel panic on
# 2026-10-15, so this checks the changed packages and leaves the tree to CI.
#
# WHAT CHANGED is everything between the merge base with the base ref
# (VERIFY_BASE, default origin/main) and the working tree: commits on this
# branch, staged and unstaged edits, and untracked files git does not ignore. A
# merge base that cannot be found is could-not-tell, never "nothing changed":
# the script says so and exits 2.
#
# WHAT IT RUNS, for the module each changed package belongs to:
#   - gofmt -s -l on every changed .go file;
#   - go build ./... once any package of the module changed;
#   - go mod tidy -diff when go.mod or go.sum changed;
#   - go vet and go test on the changed packages: a package is the directory of
#     a changed .go file, or the nearest directory above a changed non-Go file
#     that holds Go files (an embedded asset, a script a test executes), with
#     any testdata component cut off first, because the go tool ignores
#     testdata. .claude/ and .github/ are read by the tests in
#     scripts/, so they select it; a directory's CLAUDE.md or AGENTS.md selects
#     nothing. A changed file that is not Go also selects every package that
#     embeds it, its tests' embeds included, and each package that imports one
#     of those and builds on this host, read from `go list -test` for this host,
#     darwin/arm64, linux/amd64 and linux/arm64 (#1161: internal/provider/ec2
#     reads build-guest-image.sh through package scripts, which embeds it), and
#     only for a file some directory at or above it in its module holds Go
#     beside, since an embed names nothing above its package; a
#     deleted file, every package whose embed pattern matches it or a
#     directory above it, and could-not-tell where a pattern escapes inside a
#     class, which this does not translate. Past
#     VERIFY_MAX_IMPORTERS (10, a number or the run fails) importers of one embedder, they are CI's, as are
#     an importer's importers: internal/state, which embeds the migrations, has
#     26, and an embedded unit file reaches 52 of the module's 160 packages
#     transitively (measured 2026-12-02). And it selects what
#     scripts/verify-readers.tsv says reads it by a path, which the go tool
#     cannot see, and for a file that is gone, what the merge base's declaration
#     says reads it; a session's instructions are never such a read, and a
#     checkout without the file is a failure. A listing that fails or names a
#     package error is could-not-tell. go test runs without -race, with the
#     ordinary test cache, at -p 2 and GOMAXPROCS=4: -race made internal/alloc
#     21 times slower (23 s against 491 s, measured 2026-10-15). Where
#     VERIFY_HEAVY_LOCK names a lock, as premerge.sh does on billet-testenv, the
#     changed packages scripts/verify-heavy.tsv lists as timing-sensitive are
#     tested after everything else, in a go test of their own under flock -o on
#     that lock, waited for at most VERIFY_HEAVY_WAIT seconds (1800); a wait past
#     it tests none of them and fails, never passes, and a list that cannot be read
#     fails too;
#   - where VERIFY_RACE is 1, as premerge.sh sets it, those of the root module's tested
#     packages whose own non-test Go changed, tested again with -race and CGO_ENABLED=1,
#     which the race detector needs, at CI's -timeout 35m, last of all and under
#     VERIFY_HEAVY_LOCK where it names one (#2068), a package scripts/race-shards.tsv
#     lists as CI's two shards of it, each with that timeout and the lock to itself,
#     since it does not fit one (#2493);
#   - the tree's indexes, scripts' tests that read the whole tree, by name and
#     uncached, when any Go file changed or any path is gone;
#   - cmd/billet's two CLI-reference tests, by name, when a Go file that is not a
#     test changed under internal/ops/ or internal/cli/, where a command's flags
#     are defined, and cmd/billet is not tested whole (#1479);
#   - the tree's inventories, by name and uncached, when any Go file changed or any
#     path is gone: each test outside scripts/ that holds what it finds across
#     the whole tree, run in its own package whether or not it is tested whole,
#     about 46 s on the development Mac with a warm build cache (#2355);
#   - golangci-lint on the changed packages of the root module, for this
#     platform, with --allow-serial-runners because its lock is machine-wide and
#     a second run without it fails rather than waits. Packages, never files: a
#     single file is type-checked without the rest of its package (22 bogus
#     `undefined` errors on one file, measured 2026-10-15);
#   - go vet and golangci-lint on the same packages for each of darwin/arm64 and
#     linux/amd64 that is not this run's platform, one pass after the other, so a
#     Mac lints a _linux.go file as CI's lint job does (#1456). Each platform's
#     pass, this run's included, takes the packages with files for it (go list):
#     one with none is named and checked where it builds;
#   - billetlint's forksafe on the same packages, for darwin/arm64 and
#     linux/amd64 as lint-custom.sh does, built from this checkout's tools/lint
#     through Go's build cache: every session admin-merges, and a bare executable
#     write in a test is a flake nothing else here would name.
# A change to what the app is built from (app/, internal/api/openapi.json,
# .github/tool-versions.env or scripts/gates/app.sh) runs scripts/gates/app.sh check
# when the Node on PATH is the pinned one (NODE_VERSION) on Linux (the app is never
# built on the development Mac), and otherwise says it was NOT checked, or fails where VERIFY_REQUIRE_APP is set, as premerge.sh sets it after it
# installs that Node: an API change whose app types were not written again reached main
# twice through checks that ran no app gate (#1624, #1649).
# A changed docs/ file runs scripts/gates/docs.sh when sphinx-build is on PATH (15 s and
# 150 MB, measured 2026-10-15) and otherwise says CI's docs job runs it. A
# changed .tf file runs `terraform fmt -check` on it when terraform is on PATH
# and names the terraform gates CI runs.
#
# --select-for PATH... checks nothing: it prints, for the paths given (relative
# to the checkout's root) rather than for what changed, one line for each
# package a path selects and the rule that selected it, `verify: select:` for
# one this check would test and `verify: ci:` for one it leaves to CI, and exits
# 0, or 2 when the selection could not be read. scripts/verify_readers_test.go
# asks it.
#
# Exit status: 0 when every check that ran passed, 1 when one failed, 2 when the
# change could not be read. A required tool that is missing is a failure. Every
# step runs even after an earlier one failed, so one run reports everything.

set -uo pipefail

# ONE CHECKOUT AND ONE MODULE GRAPH for what is selected and what is checked: a
# CDPATH could take a bare cd into another checkout, and a go.work above this one
# could resolve the module differently from CI.
unset CDPATH
export GOWORK=off

say() {
	printf 'verify: %s\n' "$*"
}

cannot_tell() {
	printf 'verify: could not tell what changed: %s\n' "$*" >&2
	exit 2
}

select_only=0
select_paths=()
if [ "${1-}" = --select-for ]; then
	shift
	if [ "$#" -eq 0 ]; then
		cannot_tell "--select-for names no path"
	fi
	select_only=1
	for path in "$@"; do
		normal=$path
		while case "$normal" in ./*) true ;; *) false ;; esac do
			normal=${normal#./}
		done
		case "$normal" in
		"" | . | .. | /* | ../* | */.. | */../* | */. | */./* | *//* | */)
			cannot_tell "--select-for takes paths inside the checkout, relative to its root and without . or .. components: $path"
			;;
		esac
		select_paths+=("$normal")
	done
elif [ "$#" -gt 0 ]; then
	cannot_tell "unknown arguments: $* (the one option is --select-for PATH...)"
fi

# WHERE THIS SCRIPT IS, read before it enters the checkout: race-shards.sh is beside it.
if ! script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P); then
	cannot_tell "could not resolve this script's own directory"
fi
if ! root=$(git rev-parse --show-toplevel 2>/dev/null); then
	cannot_tell "this is not a git checkout"
fi
if ! cd "$root"; then
	cannot_tell "could not enter $root"
fi

base_ref=${VERIFY_BASE:-origin/main}
base=
if [ "$select_only" -eq 0 ] && ! base=$(git merge-base "$base_ref" HEAD 2>/dev/null); then
	cannot_tell "no merge base between $base_ref and HEAD; run \`git fetch origin main\`, or name the base in VERIFY_BASE"
fi

# ONE PRIVATE DIRECTORY for the run's files, so no name in it is one another
# process could claim first. ABSOLUTE, because billetlint is built from inside
# tools/lint: a relative TMPDIR would put the binary in the checkout, where the
# trap below never looks.
if ! work=$(mktemp -d "${TMPDIR:-/tmp}/verify-changed.XXXXXX"); then
	cannot_tell "could not make a temporary directory"
fi
trap 'rm -rf "$work"' EXIT
if ! work=$(CDPATH='' cd -- "$work" && pwd -P); then
	cannot_tell "could not resolve the temporary directory"
fi
list=$work/changed
sorted=$work/changed.sorted

if [ "$select_only" -eq 1 ]; then
	if ! : >"$list"; then
		cannot_tell "could not record the paths asked about"
	fi
	for path in "${select_paths[@]}"; do
		if ! printf '%s\0' "$path" >>"$list"; then
			cannot_tell "could not record the path $path"
		fi
	done
# --no-renames lists both sides of a rename, so a file moved out of a package
# still selects the package it left.
elif ! git diff --name-only -z --no-renames "$base" -- >"$list"; then
	cannot_tell "git diff against $base failed"
elif ! git ls-files --others --exclude-standard -z >>"$list"; then
	cannot_tell "git ls-files could not list the untracked files"
fi
# Sorted into a file of its own, with its status read, rather than through a
# process substitution whose failure would read as an empty change.
if ! LC_ALL=C sort -zu "$list" >"$sorted"; then
	cannot_tell "could not sort the changed paths"
fi

: "${GOMAXPROCS:=4}"
export GOMAXPROCS

failed=()
fail() {
	failed+=("$1")
}

# HOW MANY IMPORTERS OF ONE EMBEDDER ARE TESTED HERE, past which they are CI's: a
# number, or the run fails and the default bounds it, since awk would compare
# anything else as a string (#1294).
max_importers=${VERIFY_MAX_IMPORTERS:-10}
case "$max_importers" in
'' | *[!0-9]* | ??????????*)
	say "VERIFY_MAX_IMPORTERS is a number of importers, at most nine digits: $max_importers; 10 bounds this run"
	fail "VERIFY_MAX_IMPORTERS (not a number)"
	max_importers=10
	;;
esac

# THE TIMING-SENSITIVE PACKAGES, read only where a lock is named for them: each line
# of scripts/verify-heavy.tsv is a package's directory, a tab and why it is there. A
# list that cannot be read leaves them tested with the rest and fails the run, since
# what was tested outside the lock is not what was asked.
# READ ONCE, AND NO TEST INHERITS THEM: scripts' own tests run this script again, in
# fixtures with no list of their own.
heavy_lock=${VERIFY_HEAVY_LOCK-}
heavy_wait=${VERIFY_HEAVY_WAIT:-1800}
unset VERIFY_HEAVY_LOCK VERIFY_HEAVY_WAIT
# WHETHER THE CHANGED PACKAGES ARE ALSO TESTED UNDER THE RACE DETECTOR (#2068), read once
# and handed to no test: empty for no, 1 for yes, anything else a failure and no race.
race=${VERIFY_RACE-}
unset VERIFY_RACE
race_pkgs=()
# THE DIRECTORIES WHOSE OWN NON-TEST GO CHANGED, the only ones raced (#2068): a test, a
# fixture, a migration or a query alone changes no code the race detector watches, and
# internal/state under -race costs 18 minutes (1092 s, measured 2026-12-13).
race_dirs=()
# THE PACKAGES RACED AS TWO SHARDS, as CI races them (#2493), read only where any is raced.
# The reader is this script's own neighbour, and the list the checkout's.
shard_list=scripts/race-shards.tsv
shard_dirs=()
heavy_list=scripts/verify-heavy.tsv
heavy_dirs=()
heavy_pkgs=()
read_heavy_list() {
	local text line
	case "$heavy_wait" in
	'' | *[!0-9]* | ??????????*)
		say "VERIFY_HEAVY_WAIT is a number of seconds, at most nine digits: $heavy_wait"
		heavy_lock=
		fail "the timing-sensitive packages' lock (VERIFY_HEAVY_WAIT)"
		return 0
		;;
	esac
	if ! command -v flock >/dev/null 2>&1; then
		say "VERIFY_HEAVY_LOCK names $heavy_lock, and flock is not here to take it"
		heavy_lock=
		fail "the timing-sensitive packages' lock (no flock)"
		return 0
	fi
	if ! text=$(awk -F '\t' '
		/^[ \t]*(#|$)/ { next }
		NF != 2 || $1 == "" || $2 ~ /^ *$/ || $1 ~ /^(\.|\/)|\/$| |\/\/|\/\.\.?(\/|$)/ { print "line " FNR " is not a package directory, a tab and a reason" > "/dev/stderr"; bad = 1; next }
		{ print $1 }
		END { exit bad }' "$heavy_list"); then
		say "$heavy_list could not be read, so which changed packages are timing-sensitive is not known"
		heavy_lock=
		fail "$heavy_list (unreadable)"
		return 0
	fi
	while [ -n "$text" ]; do
		line=${text%%$'\n'*}
		case "$text" in
		*$'\n'*) text=${text#*$'\n'} ;;
		*) text= ;;
		esac
		heavy_dirs+=("$line")
	done
}
if [ "$select_only" -eq 1 ]; then
	heavy_lock=
	race=
elif [ -n "$heavy_lock" ]; then
	read_heavy_list
fi
case "$race" in
'' | 1) ;;
*)
	say "VERIFY_RACE is 1 or empty: $race; nothing is tested under the race detector"
	fail "VERIFY_RACE (neither 1 nor empty)"
	race=
	;;
esac

# run DESCRIPTION COMMAND [ARG...] prints the command, runs it and records a
# failure under DESCRIPTION.
run() {
	local what=$1
	shift
	printf 'verify: $ %s\n' "$*"
	if ! "$@"; then
		fail "$what"
	fi
}

# Sets, as newline-free arrays: membership is a linear scan, because a Mac's
# bash 3.2 has no associative arrays.
contains() {
	local needle=$1 item
	shift
	for item in "$@"; do
		[ "$item" = "$needle" ] && return 0
	done
	return 1
}

has_go() {
	local f
	for f in "$1"/*.go; do
		[ -e "$f" ] && return 0
	done
	return 1
}

# outside_testdata DIR prints DIR with everything from its first testdata
# component cut off.
outside_testdata() {
	local d=$1
	case "$d" in
	testdata | testdata/*)
		printf '.'
		return
		;;
	esac
	d="$d/"
	d=${d%%/testdata/*}
	printf '%s' "${d%/}"
}

# match_readers DECLARATION PATHS prints, for each line of PATHS a line of the
# declaration names (the path itself, or a directory ending in / above it), the path,
# a tab and the reader; and for a declaration line that is not two fields, BAD, a tab
# and its number. The declaration is told from the paths by its name, never by
# NR == FNR, which an empty declaration would read the paths as (#1294).
match_readers() {
	awk -F '\t' -v declaration="$1" '
		FILENAME == declaration {
			if ($0 ~ /^[ \t]*(#|$)/) next
			if (NF != 2 || $1 == "" || $2 == "") { print "BAD\t" FNR; next }
			n++; key[n] = $1; reader[n] = $2
			next
		}
		{
			for (i = 1; i <= n; i++) {
				k = key[i]
				if ($0 == k || (substr(k, length(k)) == "/" && index($0, k) == 1)) print $0 "\t" reader[i]
			}
		}' "$1" "$2"
}

# embeddable PATH MODULE says whether a package of MODULE could embed PATH: an embed
# names files at or below its package's directory, so only a directory from PATH's
# own up to the module's holding Go can (#1294: a docs or skill edit listed every
# platform's packages for nothing).
embeddable() {
	local d
	d=$(dirname "$1")
	while :; do
		has_go "$d" && return 0
		if [ "$d" = "$2" ] || [ "$d" = . ]; then
			return 1
		fi
		d=$(dirname "$d")
	done
}

# module_of DIR prints the nearest directory at or above DIR holding a go.mod.
module_of() {
	local d=$1
	while :; do
		if [ -f "$d/go.mod" ]; then
			printf '%s' "$d"
			return 0
		fi
		[ "$d" = . ] && return 1
		d=$(dirname "$d")
	done
}

# billetlint_binary builds billetlint from this checkout's tools/lint into the
# run's own directory and prints its path, and only its path: everything it says
# goes to stderr.
#
# EVERY RUN, THROUGH GO'S BUILD CACHE. That cache keys a build by every input it
# reads (sources, the toolchain, GOFLAGS), so an unchanged analyzer is a link of
# about two seconds (measured 2026-12-01) and an edited one, committed or not, is
# never answered with a stale binary. A cache of our own keyed by a hash of the
# file list missed inputs four ways in review. Built for this host, whatever
# GOOS the caller exported, and from tools/lint by its absolute path, never
# through CDPATH.
billetlint_binary() {
	if [ ! -f "$root/tools/lint/go.mod" ]; then
		say "tools/lint/go.mod is missing, so billetlint cannot be built" >&2
		return 1
	fi

	# FOR THIS HOST BY NAME: unsetting GOOS would still leave one `go env -w`
	# saved. TMPDIR is the run's own, absolute, since a relative one breaks once
	# the build is inside tools/lint.
	local host
	if ! host=$(go env GOHOSTOS GOHOSTARCH) || [ -z "$host" ]; then
		say "could not read this host's GOOS and GOARCH from go env" >&2
		return 1
	fi

	say "building billetlint from tools/lint" >&2
	if ! (CDPATH='' cd -- "$root/tools/lint" &&
		GOOS=${host%%$'\n'*} GOARCH=${host#*$'\n'} TMPDIR=$work \
			go build -o "$work/billetlint" ./cmd/billetlint) >&2; then
		return 1
	fi

	printf '%s' "$work/billetlint"
}

# buildable OS ARCH PKG... prints, one a line and in the order given, each PKG (./dir,
# run from its module's directory) but those `go list` positively says have no Go file
# for OS/ARCH, and says on stderr which those are. A listing that fails, or that names
# no record for a PKG, keeps every one it cannot speak for and returns 1, so what could
# not be told is checked, and failed, rather than passed over.
buildable() {
	local goos=$1 goarch=$2 modpath listed line ip err rel pkg excluded=() named=() status=0
	shift 2
	[ "$#" -gt 0 ] || return 0
	if ! modpath=$(go list -m -f '{{.Path}}') || [ -z "$modpath" ] ||
		case "$modpath" in *$'\n'*) true ;; *) false ;; esac ||
		! listed=$(GOOS=$goos GOARCH=$goarch go list -e \
			-f '{{.ImportPath}}{{"\t"}}{{with .Error}}{{printf "%q" .Err}}{{end}}' "$@"); then
		say "could not list $* for $goos/$goarch, so every one is checked for it" >&2
		printf '%s\n' "$@"
		return 1
	fi
	# SPLIT IN THE SHELL, never read from a here-document, whose temporary file can
	# fail to be written and leave the loop silently empty. Each error is quoted, so a
	# record is one line.
	while [ -n "$listed" ]; do
		line=${listed%%$'\n'*}
		case "$listed" in
		*$'\n'*) listed=${listed#*$'\n'} ;;
		*) listed= ;;
		esac
		case "$line" in
		*$'\t'*) ;;
		*) continue ;;
		esac
		ip=${line%%$'\t'*}
		err=${line#*$'\t'}
		if [ "$ip" = "$modpath" ]; then
			rel=.
		elif case "$ip" in "$modpath"/*) true ;; *) false ;; esac then
			rel=./${ip#"$modpath"/}
		else
			continue
		fi
		named+=("$rel")
		case "$err" in
		'"build constraints exclude all Go files in '*)
			say "$rel has no Go file for $goos/$goarch, so it is not checked for it here" >&2
			excluded+=("$rel")
			;;
		esac
	done
	for pkg in "$@"; do
		if ! contains "$pkg" ${named[@]+"${named[@]}"}; then
			say "go list named no package $pkg for $goos/$goarch, so it is checked for it and the check fails" >&2
			status=1
		fi
		contains "$pkg" ${excluded[@]+"${excluded[@]}"} || printf '%s\n' "$pkg"
	done
	return "$status"
}

# pkgs_for TEXT sets got to TEXT's lines, buildable's answer.
got=()
pkgs_for() {
	local text=$1 line
	got=()
	while [ -n "$text" ]; do
		line=${text%%$'\n'*}
		case "$text" in
		*$'\n'*) text=${text#*$'\n'} ;;
		*) text= ;;
		esac
		[ -n "$line" ] && got+=("$line")
	done
}

go_files=()
pkg_dirs=()
pkg_why=()
mod_changed=()
build_only=()
docs_files=()
tf_files=()
app_files=()
notes=()
cli_paths=()

# add_pkg DIR WHY PATH selects the package in DIR for the changed PATH, and under
# --select-for keeps the pair, which is reported once the selection is final.
sel_path=()
sel_dir=()
sel_why=()
sel_ci=()
add_pkg() {
	local dir=$1 why=$2 path=$3
	if [ "$select_only" -eq 1 ]; then
		sel_path+=("$path")
		sel_dir+=("$dir")
		sel_why+=("$why")
		sel_ci+=(0)
	fi
	if contains "$dir" ${pkg_dirs[@]+"${pkg_dirs[@]}"}; then
		return
	fi
	pkg_dirs+=("$dir")
	pkg_why+=("$why")
}

# The changed files that are not Go, which a package may embed or read by a path.
# Go source another package's test reads is tested in its own package, and by CI.
embed_paths=()

count=0
indexes_due=0
while IFS= read -r -d '' path; do
	count=$((count + 1))
	dir=$(outside_testdata "$(dirname "$path")")

	# ONE PATH A LINE, A TAB BETWEEN FIELDS, below: a path that holds either cannot
	# be carried, and is could-not-tell rather than a path nothing reads.
	case "$path" in
	*$'\t'* | *$'\n'*)
		cannot_tell "a changed path holds a tab or a newline, which the selection cannot carry: $(printf '%q' "$path")"
		;;
	esac

	# An instruction file is embedded or read like any other; only the nearest
	# package's selection, below, passes it by.
	case "$path" in
	*.go) ;;
	*) embed_paths+=("$path") ;;
	esac

	# A COMMAND'S FLAGS ARE DEFINED HERE, and held to docs/reference/cli.md by
	# cmd/billet's tests, which no selection below reaches (#1479).
	case "$path" in
	*_test.go | */testdata/*) ;;
	internal/ops/*.go | internal/cli/*.go) cli_paths+=("$path") ;;
	esac

	# THE TREE'S INDEXES ARE DUE for any Go file, a removed one included, and for any
	# path that is gone: a removal is what leaves a line of the reader map naming a
	# path that is gone, or a reader holding no Go file.
	case "$path" in
	*.go) indexes_due=1 ;;
	*) [ -e "$path" ] || [ -L "$path" ] || indexes_due=1 ;;
	esac

	case "$path" in
	go.mod | go.sum | */go.mod | */go.sum)
		mdir=$(dirname "$path")
		if ! contains "$mdir" ${mod_changed[@]+"${mod_changed[@]}"}; then
			mod_changed+=("$mdir")
		fi
		continue
		;;
	*.go)
		if [ -f "$path" ]; then
			go_files+=("$path")
		fi
		case "$path" in
		*_test.go | testdata/* | */testdata/*) ;;
		*) contains "$dir" ${race_dirs[@]+"${race_dirs[@]}"} || race_dirs+=("$dir") ;;
		esac
		if has_go "$dir"; then
			add_pkg "$dir" "$path changed" "$path"
		else
			# A package that is gone still has importers to build.
			notes+=("$dir holds no Go file any more; go build ./... covers what imported it")
			if m=$(module_of "$dir"); then
				contains "$m" ${mod_changed[@]+"${mod_changed[@]}"} ||
					contains "$m" ${build_only[@]+"${build_only[@]}"} || build_only+=("$m")
			fi
		fi
		continue
		;;
	esac

	case "$path" in
	docs/*) docs_files+=("$path") ;;
	esac
	# WHAT THE APP IS BUILT FROM, as premerge.sh's app_inputs names it; Go under app/ (the package
	# that embeds the export) went to its own case above, as premerge.sh's excludes it.
	case "$path" in
	app/* | internal/api/openapi.json | .github/tool-versions.env | scripts/gates/app.sh) app_files+=("$path") ;;
	esac
	case "$path" in
	*.tf | *.tfvars | *.tftest.hcl) tf_files+=("$path") ;;
	esac
	case "$path" in
	CLAUDE.md | */CLAUDE.md | AGENTS.md | */AGENTS.md)
		# Instructions for a session, which no package reads.
		continue
		;;
	.claude/* | .github/*)
		if has_go scripts; then
			add_pkg scripts "$path changed, and scripts/ tests what it says" "$path"
		fi
		continue
		;;
	esac

	# The nearest directory holding Go files reads this file, if any does.
	d=$dir
	while [ "$d" != . ]; do
		if has_go "$d"; then
			add_pkg "$d" "$path changed beside it" "$path"
			break
		fi
		d=$(dirname "$d")
	done
done <"$sorted"

if [ "$count" -eq 0 ]; then
	say "nothing changed against $base_ref ($base); nothing to verify"
	exit 0
fi
if [ "$select_only" -eq 0 ]; then
	say "changed paths: $count, against $base_ref ($base); Go runs with GOMAXPROCS=$GOMAXPROCS"
fi

# WHAT READS A CHANGED FILE BY A PATH, as scripts/verify-readers.tsv declares it:
# a test that reads ../../scripts/build-guest-image.sh is invisible to the go tool.
# Each line is a path, or a directory ending in /, a tab, and the directory of the
# package that reads it. scripts/verify_readers_test.go holds the file to every
# literal path a Go file in the module reads outside its own package. A checkout
# without the file cannot say what reads its files, which is could-not-tell.
readers_map=scripts/verify-readers.tsv
if [ "${#embed_paths[@]}" -gt 0 ]; then
	if [ ! -f "$readers_map" ]; then
		say "$readers_map is missing, so what reads a changed file by a path is not known"
		fail "$readers_map (missing)"
	elif ! for path in "${embed_paths[@]}"; do
		# A SESSION'S INSTRUCTIONS ARE NO PACKAGE'S READ: a directory a structural
		# test walks for its Go source holds them, and is read for nothing else.
		case "$path" in
		CLAUDE.md | */CLAUDE.md | AGENTS.md | */AGENTS.md) ;;
		*) printf '%s\n' "$path" || cannot_tell "could not write the changed paths for $readers_map" ;;
		esac
	done >"$work/read-paths"; then
		cannot_tell "could not write the changed paths for $readers_map"
	elif ! match_readers "$readers_map" "$work/read-paths" >"$work/readers"; then
		cannot_tell "could not read $readers_map"
	else
		while IFS=$'\t' read -r path reader; do
			# ONE SPELLING OF A READER, the directory as the go tool names it back:
			# never a leading ./ or a trailing /.
			while case "$reader" in ./?*) true ;; *) false ;; esac do
				reader=${reader#./}
			done
			while case "$reader" in ?*/) true ;; *) false ;; esac do
				reader=${reader%/}
			done
			if [ "$path" = BAD ]; then
				say "$readers_map line $reader is not a path, a tab and a package directory"
				fail "$readers_map (line $reader)"
			elif has_go "$reader"; then
				add_pkg "$reader" "$path is read by a path ($readers_map)" "$path"
			else
				say "$readers_map names $reader as reading $path, and $reader holds no Go file"
				fail "$readers_map (names $reader)"
			fi
		done <"$work/readers"
	fi

	# A PATH THAT IS GONE IS ALSO READ BY WHAT THE MERGE BASE DECLARED (#1294): a
	# fixture deleted together with its line here leaves a reader that still opens
	# it, which the declaration as it stands no longer names. A reader that is gone
	# too reads nothing; a base declaration that cannot be read is could-not-tell.
	gone=()
	for path in "${embed_paths[@]}"; do
		[ -e "$path" ] || [ -L "$path" ] || gone+=("$path")
	done
	if [ -n "$base" ] && [ "${#gone[@]}" -gt 0 ]; then
		if ! declared=$(git ls-tree --name-only "$base" -- "$readers_map"); then
			cannot_tell "could not ask whether $base declares what reads a path ($readers_map)"
		elif [ -n "$declared" ]; then
			if ! git show "$base:$readers_map" >"$work/base-readers"; then
				cannot_tell "could not read $readers_map as $base has it"
			elif ! printf '%s\n' "${gone[@]}" >"$work/gone-paths"; then
				cannot_tell "could not write the paths that are gone"
			elif ! match_readers "$work/base-readers" "$work/gone-paths" >"$work/base-read"; then
				cannot_tell "could not read $readers_map as $base has it"
			fi
			while IFS=$'\t' read -r path reader; do
				[ "$path" = BAD ] && continue
				while case "$reader" in ./?*) true ;; *) false ;; esac do
					reader=${reader#./}
				done
				while case "$reader" in ?*/) true ;; *) false ;; esac do
					reader=${reader%/}
				done
				if has_go "$reader"; then
					add_pkg "$reader" "$path is gone, and $readers_map at the merge base says it reads it" "$path"
				fi
			done <"$work/base-read"
		fi
	fi
fi

# WHAT EMBEDS A CHANGED FILE, AND WHAT IMPORTS THAT, read from the go tool with
# its tests (-test: a test's embeds are listed only then) for this host and every
# platform billet builds, since a file behind a build tag embeds and imports too.
# A deleted file is embedded by every package whose embed patterns match it or a
# directory above it, as `//go:embed assets` did. A listing that fails, or names
# an error on any record (a test variant's included) other than a platform's or a
# test-only directory's having no files, is could-not-tell, never "nothing embeds
# it"; and the importers' own importers are CI's. A package that does not build
# on this host, however it was selected, is named for CI rather than checked.
embed_modules=()
not_here=()
for path in ${embed_paths[@]+"${embed_paths[@]}"}; do
	if m=$(module_of "$(dirname "$path")") && embeddable "$path" "$m"; then
		contains "$m" ${embed_modules[@]+"${embed_modules[@]}"} || embed_modules+=("$m")
	fi
done
if [ "${#embed_modules[@]}" -gt 0 ]; then
	if ! host_platform=$(GOWORK=off go env GOHOSTOS GOHOSTARCH) || [ -z "$host_platform" ]; then
		cannot_tell "go env could not name this host's platform"
	fi
	host_platform=${host_platform%%$'\n'*}/${host_platform#*$'\n'}
	platforms=("$host_platform")
	for platform in darwin/arm64 linux/amd64 linux/arm64; do
		contains "$platform" "${platforms[@]}" || platforms+=("$platform")
	done
	: >"$work/embed-paths"
	for path in "${embed_paths[@]}"; do
		exists=0
		[ -e "$path" ] || [ -L "$path" ] && exists=1
		if ! printf '%s\t%s\n' "$path" "$exists" >>"$work/embed-paths"; then
			cannot_tell "could not write the changed paths for the go tool's listing"
		fi
	done
fi
# Each package once a platform: its import path, every import its tests included,
# its embeds and its tests', its embed patterns and its tests', each separated by
# US (\037, which no path billet keeps holds), and its error, quoted so it stays
# on its line; a dependency's error is marked so, since no exemption below is one.
listing='{{.ImportPath}}{{"\t"}}{{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}{{"\t"}}{{range .EmbedFiles}}{{.}}{{"\037"}}{{end}}{{range .TestEmbedFiles}}{{.}}{{"\037"}}{{end}}{{range .XTestEmbedFiles}}{{.}}{{"\037"}}{{end}}{{"\t"}}{{range .EmbedPatterns}}{{.}}{{"\037"}}{{end}}{{range .TestEmbedPatterns}}{{.}}{{"\037"}}{{end}}{{range .XTestEmbedPatterns}}{{.}}{{"\037"}}{{end}}{{"\t"}}{{with .Error}}{{printf "%q" .Err}}{{else}}{{range .DepsErrors}}dependency {{printf "%q" .Err}}{{end}}{{end}}'
for m in ${embed_modules[@]+"${embed_modules[@]}"}; do
	label=$m
	[ "$m" = . ] && label="the root module"
	if ! modpath=$(CDPATH='' cd -- "$m" && GOWORK=off go list -m -f '{{.Path}}') || [ -z "$modpath" ] ||
		case "$modpath" in *$'\n'*) true ;; *) false ;; esac then
		say "$label: go list -m could not name the module, so what embeds its changed files is not known"
		fail "$label: what embeds the changed files"
		continue
	fi
	: >"$work/listing"
	listed=1
	for platform in "${platforms[@]}"; do
		where=other
		[ "$platform" = "$host_platform" ] && where=host
		if ! (CDPATH='' cd -- "$m" && GOWORK=off GOOS=${platform%/*} GOARCH=${platform#*/} \
			go list -e -test -f "$where"$'\t'"$listing" ./... >>"$work/listing"); then
			listed=0
		fi
	done
	if [ "$listed" -eq 0 ]; then
		say "$label: go list could not list the packages, so what embeds its changed files is not known"
		fail "$label: what embeds the changed files"
		continue
	fi
	if ! awk -F '\t' -v mod="$modpath" -v mdir="$m" -v max="$max_importers" '
		function dirof(ip, rest) {
			if (ip == mod) return mdir
			rest = substr(ip, length(mod) + 2)
			return mdir == "." ? rest : mdir "/" rest
		}
		function parent(path, i) {
			for (i = length(path); i > 0; i--) if (substr(path, i, 1) == "/") return substr(path, 1, i - 1)
			return "."
		}
		# globre is an embed pattern (path.Match) as an anchored regular expression. An
		# escape inside a class sets unread rather than being translated: path.Match
		# takes [\-a] as - or a, and POSIX ERE takes a backslash in a bracket as itself,
		# where awks differ (#1294). A ] first in a class needs nothing, since
		# path.Match refuses [], so go list names that pattern an error.
		function globre(p, i, c, out, inclass) {
			out = "^"
			for (i = 1; i <= length(p); i++) {
				c = substr(p, i, 1)
				if (c == "\\" && i < length(p)) {
					if (inclass) unread = 1
					i++
					c = substr(p, i, 1)
					out = out (index("\\.+()|{}^$*?[]", c) > 0 ? "\\" c : c)
				} else if (inclass) {
					out = out c
					if (c == "]") inclass = 0
				} else if (c == "*") {
					out = out "[^/]*"
				} else if (c == "?") {
					out = out "[^/]"
				} else if (c == "[") {
					# A CLASS NEVER MATCHES A SEPARATOR in path.Match.
					inclass = 1
					if (substr(p, i + 1, 1) == "^") { out = out "[^/"; i++ } else out = out "["
				} else if (index("\\.+()|{}^$", c) > 0) {
					out = out "\\" c
				} else {
					out = out c
				}
			}
			return out "$"
		}
		function embedded(full, ip) {
			if ((full, ip) in embeds) return
			embeds[full, ip] = 1
			list[full] = list[full] " " ip
		}
		NR == FNR { want[$1] = 1; exists[$1] = $2; next }
		# THE ERROR OF EVERY RECORD FIRST, a test variant included: an unmatched test
		# embed is reported on "p [p.test]", a broken test on "p.test". A platform
		# with no files for a package, or a directory of tests alone, is no error.
		$6 != "" && $6 !~ /^"build constraints exclude all Go files in / && $6 !~ /^"no non-test Go files in / {
			print "ERR\t" $2 "\t" $6
			next
		}
		# A test variant (p [p.test]) and a test main (p.test) are the go tool'"'"'s,
		# and their package is listed whole as itself.
		$2 ~ /[ \[]/ || $2 ~ /\.test$/ { next }
		index($2, mod) != 1 || (length($2) > length(mod) && substr($2, length(mod) + 1, 1) != "/") { next }
		{
			ip = $2
			dir[ip] = dirof(ip)
			if ($1 == "host") {
				onhost[ip] = 1
				if ($6 == "") here[ip] = 1
			}
			imports[ip] = imports[ip] " " $3 " "
			ne = split($4, e, "\037")
			for (i = 1; i <= ne; i++) {
				if (e[i] == "") continue
				full = dir[ip] == "." ? e[i] : dir[ip] "/" e[i]
				if (full in want) embedded(full, ip)
			}
			np = split($5, pats, "\037")
			for (i = 1; i <= np; i++) {
				pat = pats[i]
				sub(/^all:/, "", pat)
				if (pat == "") continue
				unread = 0
				re = globre(pat)
				# ONCE A PACKAGE, though each platform lists it.
				if (unread && index(unreadpats[ip] " ", " " pat " ") == 0) unreadpats[ip] = unreadpats[ip] " " pat
				else patterns[ip] = patterns[ip] "\037" re
			}
		}
		END {
			# A PACKAGE ANOTHER PLATFORM LISTS AND THIS HOST DOES NOT does not build
			# here: ./... leaves out a package whose every file a build tag excludes.
			for (ip in dir) if (!(ip in onhost)) print "NOTHERE\t" dir[ip]
			# A DELETED FILE IS EMBEDDED BY THE PACKAGE WHOSE PATTERN MATCHES IT, or a
			# directory above it that the pattern embedded whole.
			for (full in want) {
				if (exists[full] == 1) continue
				# A PATTERN THIS CANNOT MATCH, of a package above the path, leaves
				# whether it embedded the path unknown.
				for (ip in unreadpats) {
					prefix = dir[ip] == "." ? "" : dir[ip] "/"
					if (prefix == "" || index(full, prefix) == 1) print "UNREAD\t" full "\t" dir[ip] "\t" substr(unreadpats[ip], 2)
				}
				for (ip in patterns) {
					prefix = dir[ip] == "." ? "" : dir[ip] "/"
					if (prefix != "" && index(full, prefix) != 1) continue
					rel = substr(full, length(prefix) + 1)
					np = split(patterns[ip], res, "\037")
					matched = 0
					for (q = rel; q != "." && q != "" && !matched; q = parent(q)) {
						for (i = 1; i <= np; i++) if (res[i] != "" && q ~ res[i]) { matched = 1; break }
					}
					if (matched) embedded(full, ip)
				}
			}
			# PAST max IMPORTERS, THE IMPORTERS ARE LEFT TO CI: a migration is embedded by
			# internal/state, which 26 packages import (the e2e suite and the
			# composition root among them), and testing them all would make the
			# narrow check a full one. scripts, which #1161 is about, has one,
			# internal/provider/ec2.
			for (full in list) {
				ne = split(list[full], by, " ")
				for (i = 1; i <= ne; i++) {
					rule = exists[full] == 1 ? "embeds it" : "embedded it"
					print (by[i] in here ? "SEL" : "CI") "\t" full "\t" dir[by[i]] "\t" rule
					n = 0
					for (p in dir) if (p != by[i] && index(imports[p], " " by[i] " ") > 0) n++
					over = n > max ? ", one of " n " past the " max " tested here" : ""
					for (p in dir) {
						if (p != by[i] && index(imports[p], " " by[i] " ") > 0) {
							print (p in here && over == "" ? "SEL" : "CI") "\t" full "\t" dir[p] "\timports " dir[by[i]] ", which " rule over
						}
					}
				}
			}
		}' "$work/embed-paths" "$work/listing" >"$work/embedders.raw"; then
		cannot_tell "could not read what go list said embeds the changed files"
	fi
	if ! LC_ALL=C sort -u "$work/embedders.raw" >"$work/embedders"; then
		cannot_tell "could not sort what embeds the changed files"
	fi
	while IFS=$'\t' read -r verdict path pkg rule; do
		case "$verdict" in
		ERR)
			say "$label: go list names an error in $path, so what embeds its changed files is not known: $pkg"
			fail "$label: what embeds the changed files"
			;;
		NOTHERE) not_here+=("$path") ;;
		UNREAD)
			say "$label: $pkg embeds by a pattern this check cannot match ($rule), so whether it embedded $path is not known"
			fail "$label: what embeds the changed files"
			;;
		SEL) add_pkg "$pkg" "$path changed, and $pkg $rule" "$path" ;;
		*)
			say "$path changed, and $pkg $rule; CI tests it, not this check"
			if [ "$select_only" -eq 1 ]; then
				sel_path+=("$path")
				sel_dir+=("$pkg")
				sel_why+=("$path changed, and $pkg $rule")
				sel_ci+=(1)
			fi
			;;
		esac
	done <"$work/embedders"
done

# WHAT DOES NOT BUILD ON THIS HOST IS CI'S, however it was selected: a vet or a
# test of a package whose every file is for another platform fails here for
# nothing. Known only where a listing ran. The other platform's pass below reads the
# selection, and why each was selected, from before this filter.
selected_dirs=(${pkg_dirs[@]+"${pkg_dirs[@]}"})
selected_why=(${pkg_why[@]+"${pkg_why[@]}"})
if [ "${#not_here[@]}" -gt 0 ] && [ "${#pkg_dirs[@]}" -gt 0 ]; then
	kept_dirs=()
	kept_why=()
	for i in "${!pkg_dirs[@]}"; do
		if contains "${pkg_dirs[$i]}" "${not_here[@]}"; then
			say "${pkg_dirs[$i]} does not build on this host ($host_platform); CI tests it, and it is vetted and linted here for the platforms it builds on"
		else
			kept_dirs+=("${pkg_dirs[$i]}")
			kept_why+=("${pkg_why[$i]}")
		fi
	done
	pkg_dirs=(${kept_dirs[@]+"${kept_dirs[@]}"})
	pkg_why=(${kept_why[@]+"${kept_why[@]}"})
fi

# IN THE REPORT, WHAT BUILDS ON THIS HOST IS ASKED OF THE GO TOOL whatever else
# changed: the listing above runs only for a path a package could embed, so a
# Linux-only package changed by a Go edit alone was reported selected on a Mac and
# the same package beside a changed asset was not (#1294). A check takes this from
# its own listing per platform, below.
if [ "$select_only" -eq 1 ] && [ "${#pkg_dirs[@]}" -gt 0 ]; then
	if ! host_env=$(go env GOHOSTOS GOHOSTARCH) || [ -z "$host_env" ]; then
		cannot_tell "go env could not name this host's platform"
	fi
	host_os=${host_env%%$'\n'*}
	host_arch=${host_env#*$'\n'}
	report_modules=()
	for d in "${pkg_dirs[@]}"; do
		if m=$(module_of "$d"); then
			contains "$m" ${report_modules[@]+"${report_modules[@]}"} || report_modules+=("$m")
		fi
	done
	kept_dirs=()
	kept_why=()
	for m in ${report_modules[@]+"${report_modules[@]}"}; do
		rels=()
		for d in "${pkg_dirs[@]}"; do
			[ "$(module_of "$d")" = "$m" ] || continue
			if [ "$d" = "$m" ]; then
				rels+=(.)
			elif [ "$m" = . ]; then
				rels+=("./$d")
			else
				rels+=("./${d#"$m"/}")
			fi
		done
		if ! built=$(cd "$m" && buildable "$host_os" "$host_arch" "${rels[@]}"); then
			fail "which packages build on this host ($host_os/$host_arch)"
		fi
		pkgs_for "$built"
		for i in "${!pkg_dirs[@]}"; do
			d=${pkg_dirs[$i]}
			[ "$(module_of "$d")" = "$m" ] || continue
			if [ "$d" = "$m" ]; then
				rel=.
			elif [ "$m" = . ]; then
				rel=./$d
			else
				rel=./${d#"$m"/}
			fi
			if contains "$rel" ${got[@]+"${got[@]}"}; then
				kept_dirs+=("$d")
				kept_why+=("${pkg_why[$i]}")
			fi
		done
	done
	pkg_dirs=(${kept_dirs[@]+"${kept_dirs[@]}"})
	pkg_why=(${kept_why[@]+"${kept_why[@]}"})
fi

if [ "$select_only" -eq 1 ]; then
	# WHAT IS CHECKED, AND WHAT IS LEFT TO CI, after the host's filter: a package
	# the filter dropped is never reported as selected.
	for i in ${sel_dir[@]+"${!sel_dir[@]}"}; do
		if [ "${sel_ci[$i]}" -eq 0 ] && contains "${sel_dir[$i]}" ${pkg_dirs[@]+"${pkg_dirs[@]}"}; then
			printf 'verify: select: %s -> %s (%s)\n' "${sel_path[$i]}" "${sel_dir[$i]}" "${sel_why[$i]}"
		else
			printf 'verify: ci: %s -> %s (%s)\n' "${sel_path[$i]}" "${sel_dir[$i]}" "${sel_why[$i]}"
		fi
	done
	if [ "${#failed[@]}" -gt 0 ]; then
		printf 'verify: could not tell what the paths select: %s\n' "${failed[*]}" >&2
		exit 2
	fi
	exit 0
fi

for note in ${notes[@]+"${notes[@]}"}; do
	say "$note"
done

if [ "${#go_files[@]}" -gt 0 ]; then
	say "gofmt: ${#go_files[@]} changed Go files"
	printf 'verify: $ gofmt -s -l <%d files>\n' "${#go_files[@]}"
	if ! unformatted=$(gofmt -s -l "${go_files[@]}"); then
		fail "gofmt could not read every changed file"
	fi
	if [ -n "$unformatted" ]; then
		printf 'verify: these files need gofmt -s:\n%s\n' "$unformatted"
		fail "gofmt"
	fi
fi

# THE TREE'S OWN INDEXES, which a change to any package can make wrong without
# touching scripts/: a package the replay harness now builds belongs in ci-scope.sh's
# replay rule, a new fuzz target belongs in the nightly matrix, and a path a test now
# reads outside its package belongs in scripts/verify-readers.tsv. The tests read the
# whole tree in about nine seconds (measured on billet-testenv, 2026-12-06); #1034,
# #1087 and #1567 each broke main on one of them because only the changed package's
# tests ran here. UNCACHED, even when scripts is tested below: they find the tree
# through git and go list, whose reads the test cache never sees, so a new file
# would be answered from a result cached before it.
if [ "$indexes_due" -eq 1 ]; then
	run "the tree's indexes" go test -count=1 \
		-run '^(TestCIScopeReplayRuleCoversTheReplayClosure|TestEveryFuzzTargetIsSearchedNightly|TestTheRepositorysReadersAreSelected|TestEveryDeclaredReaderExists|TestEveryTestAGateRunsByNameIsDeclared|TestEveryTimingSensitivePackageExists|TestEveryRaceShardNamesATestOfItsPackage|TestEveryInventoryOfTheTreeIsRunForAnyGoChange)$' ./scripts
fi

# THE CLI REFERENCE, BY NAME, when a command family or the command line changed and
# cmd/billet is not already tested whole: #1320 added two flags in internal/ops and
# main failed cmd/billet's two tests that hold docs/reference/cli.md to the
# commands (#1478, #1479). By name, because cmd/billet's whole suite is the
# heaviest package billet has.
if [ "${#cli_paths[@]}" -gt 0 ] && ! contains cmd/billet ${pkg_dirs[@]+"${pkg_dirs[@]}"}; then
	say "the CLI reference: ${cli_paths[0]} changed, and cmd/billet's tests hold every command's flags to docs/reference/cli.md"
	if has_go cmd/billet; then
		run "the CLI reference" go test -count=1 \
			-run '^(TestTheCLIReferenceMatchesTheCommands|TestEveryDocumentedCommandDispatchesToItsFlagSet)$' ./cmd/billet
	else
		say "cmd/billet holds no Go file, so the CLI reference could not be checked"
		fail "the CLI reference (no cmd/billet)"
	fi
fi

# THE TREE'S INVENTORIES, BY NAME, for any Go file: a test in a package of its own that
# walks every package's source, or lists every package, and holds what it finds (every
# reader of the backup block, every raw SQL statement, every device map, every importer
# of a test-side package) fails on a change to some other package, which the selection
# above never tests it for. #2352 added a reader of the backup block in internal/app and
# broke main on internal/ops/host's inventory of them (#2355). EVERY TIME, its package
# tested whole or not, and UNCACHED, like the indexes: a whole suite may answer from the
# test cache, and a walk of the tree is a read the cache does not record whole.
# scripts/verify_inventories_test.go finds every test that walks the tree from above its
# package, or the whole module, and fails on one this does not run or exempt.
inventory() {
	# A PACKAGE THAT IS GONE IS SAID, not failed: the list is held to the tree by
	# TestEveryInventoryOfTheTreeIsRunForAnyGoChange, among the indexes above, which
	# fails on an inventory naming a test no package declares.
	if ! has_go "$1"; then
		say "$1 holds no Go file here, so its inventory is not run; the tree's indexes hold the list to the tree"
		return 0
	fi
	shift
	run "the tree's inventories" go test -count=1 "$@"
}

if [ "$indexes_due" -eq 1 ]; then
	inventory internal/app -run '^(TestNoPostgresOpenOutsideTheAssemblyEscapesTheBudget|TestOnlyTheEvictionPassSweepsTheKernelMappings|TestATargetsCredentialIsChosenInOnePlace)$' ./internal/app
	inventory internal/fakeactions -run '^(TestNothingOutsideATestImportsThisPackage)$' ./internal/fakeactions
	inventory internal/hostauthority -run '^(TestOnlyTheListedCommandsCrossAFence)$' ./internal/hostauthority
	inventory internal/integration -run '^(TestAnApplicationOwnersIDIsReadWithItsType)$' ./internal/integration
	inventory internal/ops/host -run '^(TestNoRunningNodeReadsTheBackupBlock)$' ./internal/ops/host
	inventory internal/provider/simulated -run '^(TestNothingOutsideATestImportsThisPackage)$' ./internal/provider/simulated
	inventory internal/pwshtest -run '^(TestNothingOutsideATestImportsThisPackage)$' ./internal/pwshtest
	inventory internal/realsandbox -run '^(TestNothingOutsideATestImportsThisPackage|TestEveryRealTestReachesCephThroughTheGuard)$' ./internal/realsandbox
	inventory internal/replay -run '^(TestNothingOutsideATestImportsThisPackage)$' ./internal/replay
	inventory internal/state -run '^(TestTheAllowlistTableNamesEveryRawStatement|TestOnlyTheTestLedgerMigratesShortOfTheSchema|TestOnlyTheTestLedgerStretchesTheStartupBudget|TestEveryControlPlaneIdentityReadHonoursTheConfiguredOne)$' ./internal/state
	inventory internal/state/ledgertest -run '^(TestNothingOutsideATestImportsThisPackage)$' ./internal/state/ledgertest
	inventory internal/store/ceph -run '^(TestOnlyRbdMapBuildsADeviceMap)$' ./internal/store/ceph
fi

# The modules to check: every one a changed package or a changed go.mod is in.
modules=()
for d in ${selected_dirs[@]+"${selected_dirs[@]}"}; do
	if ! m=$(module_of "$d"); then
		say "$d is in no Go module; not checked"
		continue
	fi
	contains "$m" ${modules[@]+"${modules[@]}"} || modules+=("$m")
done

for m in ${mod_changed[@]+"${mod_changed[@]}"} ${build_only[@]+"${build_only[@]}"}; do
	contains "$m" ${modules[@]+"${modules[@]}"} || modules+=("$m")
done

# THIS RUN'S OWN PLATFORM, and the others billet runs on and CI's lint and billetlint
# check, darwin/arm64 and linux/amd64: a linter and vet see only the files they would
# compile, so a change checked for one platform alone passes a _linux_test.go file
# unread (#1452 merged one with 11 findings, #1456). Read only when there is Go to
# check.
run_platform=
other_platforms=()
if [ "${#modules[@]}" -gt 0 ]; then
	if ! run_env=$(go env GOOS GOARCH); then
		cannot_tell "go env could not name this run's platform"
	fi
	run_os=${run_env%%$'\n'*}
	run_arch=${run_env#*$'\n'}
	case "$run_os/$run_arch" in
	*$'\n'* | /* | */ | */*/* | *[[:space:]]* | "$run_env/$run_env")
		cannot_tell "go env named no platform this can read: $(printf '%q' "$run_env")"
		;;
	esac
	run_platform=$run_os/$run_arch
	for platform in darwin/arm64 linux/amd64; do
		[ "$platform" = "$run_platform" ] || other_platforms+=("$platform")
	done
fi

# list_for PLATFORM sets got to the packages of this module with files for PLATFORM,
# as the module's one listing for it said. A platform with no listing is a failure,
# never a pass with nothing to check.
list_for() {
	local i
	got=()
	[ "${#all_pkgs[@]}" -gt 0 ] || return 0
	for i in ${plat_names[@]+"${!plat_names[@]}"}; do
		if [ "${plat_names[$i]}" = "$1" ]; then
			pkgs_for "${plat_texts[$i]}"
			return 0
		fi
	done
	fail "$label: no listing for $1"
}

for m in ${modules[@]+"${modules[@]}"}; do
	label=$m
	[ "$m" = . ] && label="the root module"

	all_pkgs=()
	for i in ${selected_dirs[@]+"${!selected_dirs[@]}"}; do
		d=${selected_dirs[$i]}
		[ "$(module_of "$d")" = "$m" ] || continue
		if [ "$d" = "$m" ]; then
			rel=.
		elif [ "$m" = . ]; then
			rel=./$d
		else
			rel=./${d#"$m"/}
		fi
		all_pkgs+=("$rel")
		say "$label: $rel (${selected_why[$i]})"
	done

	# ONE LISTING A PLATFORM, this run's and each other's: the packages with files for it.
	plat_names=()
	plat_texts=()
	if [ "${#all_pkgs[@]}" -gt 0 ]; then
		for platform in "$run_platform" darwin/arm64 linux/amd64; do
			contains "$platform" ${plat_names[@]+"${plat_names[@]}"} && continue
			if ! listed=$(cd "$m" && buildable "${platform%/*}" "${platform#*/}" "${all_pkgs[@]}"); then
				fail "$label: which packages build for $platform"
			fi
			plat_names+=("$platform")
			plat_texts+=("$listed")
		done

		# A PACKAGE WITH FILES FOR NONE OF THEM is checked nowhere here, which is a
		# failure: a typo in a build constraint once failed the host's vet, and must
		# still fail something.
		for pkg in "${all_pkgs[@]}"; do
			anywhere=0
			for i in "${!plat_texts[@]}"; do
				pkgs_for "${plat_texts[$i]}"
				contains "$pkg" ${got[@]+"${got[@]}"} && anywhere=1
			done
			if [ "$anywhere" -eq 0 ]; then
				say "$label: $pkg has no Go file for any of ${plat_names[*]}, so nothing here checks it"
				fail "$label: $pkg builds for none of ${plat_names[*]}"
			fi
		done
	fi
	list_for "$run_platform"
	pkgs=(${got[@]+"${got[@]}"})

	if ! (
		cd "$m" || exit 1
		ok=0
		say "$label: go build ./..."
		go build ./... || ok=1
		if contains "$m" ${mod_changed[@]+"${mod_changed[@]}"}; then
			say "$label: go.mod or go.sum changed, so go mod tidy -diff"
			go mod tidy -diff || ok=1
		fi
		exit "$ok"
	); then
		fail "$label: build or tidy"
	fi

	[ "${#all_pkgs[@]}" -gt 0 ] || continue

	if [ "${#pkgs[@]}" -gt 0 ]; then
		if ! (cd "$m" && printf 'verify: $ go vet %s\n' "${pkgs[*]}" && go vet "${pkgs[@]}"); then
			fail "$label: go vet"
		fi
		# THE TIMING-SENSITIVE ONES ARE SET ASIDE for the lock, the root module's alone.
		tested=()
		for pkg in "${pkgs[@]}"; do
			if [ -n "$heavy_lock" ] && [ "$m" = . ] && contains "${pkg#./}" ${heavy_dirs[@]+"${heavy_dirs[@]}"}; then
				heavy_pkgs+=("$pkg")
			else
				tested+=("$pkg")
			fi
		done
		if [ "${#tested[@]}" -gt 0 ] &&
			! (cd "$m" && printf 'verify: $ go test -p 2 %s\n' "${tested[*]}" && go test -p 2 "${tested[@]}"); then
			fail "$label: go test"
		fi
		# THE SAME PACKAGES UNDER THE RACE DETECTOR, the root module's alone, last (below).
		if [ "$race" = 1 ] && [ "$m" = . ]; then
			for pkg in "${pkgs[@]}"; do
				! contains "${pkg#./}" ${race_dirs[@]+"${race_dirs[@]}"} || race_pkgs+=("$pkg")
			done
		fi
	fi

	# AND go vet FOR EACH OTHER PLATFORM, on the same changed packages that have files
	# for it, one after the other.
	for platform in ${other_platforms[@]+"${other_platforms[@]}"}; do
		list_for "$platform"
		[ "${#got[@]}" -gt 0 ] || continue
		if ! (cd "$m" && printf 'verify: $ env GOOS=%s GOARCH=%s go vet %s\n' "${platform%/*}" "${platform#*/}" "${got[*]}" &&
			GOOS=${platform%/*} GOARCH=${platform#*/} go vet "${got[@]}"); then
			fail "$label: go vet $platform"
		fi
	done

	# golangci-lint runs for the root module, as scripts/gates/lint.sh does; tools/lint is
	# checked by its own tests and by billetlint in CI.
	[ "$m" = . ] || continue

	# As lint.sh does: from the physical path, and never from a path holding glob
	# syntax, which depguard reads as a pattern so a rule could check no file.
	lint_from=
	if ! here=$(pwd -P); then
		fail "golangci-lint (could not read this directory)"
	elif case "$here" in *[][*?{}]*) true ;; *) false ;; esac then
		say "$here contains glob syntax ([ ] * ? { }), which depguard would read as a pattern; lint from a checkout whose path has none"
		fail "golangci-lint (checkout path)"
	elif command -v golangci-lint >/dev/null 2>&1; then
		lint_from=$here
	else
		say "golangci-lint is not installed; scripts/gates/tools.sh installs the pinned version"
		fail "golangci-lint (not installed)"
	fi

	if [ -n "$lint_from" ] && [ "${#pkgs[@]}" -gt 0 ]; then
		run "golangci-lint" env PWD="$lint_from" golangci-lint run --allow-serial-runners --concurrency=4 "${pkgs[@]}"
	fi

	# AND golangci-lint FOR EACH OTHER PLATFORM, on the same changed packages, one pass
	# after the other: the second costs what the first does, and is never the whole
	# module, which is CI's (linux/amd64 alone).
	for platform in ${other_platforms[@]+"${other_platforms[@]}"}; do
		list_for "$platform"
		if [ "${#got[@]}" -gt 0 ] && [ -n "$lint_from" ]; then
			run "golangci-lint $platform" env PWD="$lint_from" GOOS="${platform%/*}" GOARCH="${platform#*/}" \
				golangci-lint run --allow-serial-runners --concurrency=4 "${got[@]}"
		fi
	done

	# billetlint's forksafe, for both platforms CI's lint-custom checks, each on the
	# packages with files for it, because a test that writes an executable bare is a
	# flake on a later push and nothing here would say so; the whole tree is
	# lint-custom's, in CI.
	if billetlint=$(billetlint_binary); then
		for target in darwin/arm64 linux/amd64; do
			list_for "$target"
			[ "${#got[@]}" -gt 0 ] || continue
			run "billetlint forksafe $target" env GOOS="${target%/*}" GOARCH="${target#*/}" \
				"$billetlint" -forksafe "${got[@]}"
		done
	else
		fail "billetlint (could not build tools/lint)"
	fi
done

if [ "${#docs_files[@]}" -gt 0 ]; then
	say "docs/ changed (${#docs_files[@]} files); CI's docs job builds them with scripts/gates/docs.sh (Sphinx, warnings as errors)"
	if command -v sphinx-build >/dev/null 2>&1; then
		run "docs" scripts/gates/docs.sh
	else
		say "sphinx-build is not on PATH, so the docs build was NOT checked here (pip install -r docs/requirements.txt)"
	fi
fi

if [ "${#app_files[@]}" -gt 0 ]; then
	say "what the app is built from changed (${#app_files[@]} files); CI's app job holds what it writes to what is committed with scripts/gates/app.sh"
	if ! node_pin=$(. ./.github/tool-versions.env && printf '%s' "${NODE_VERSION-}") || [ -z "$node_pin" ]; then
		fail "app (NODE_VERSION could not be read from .github/tool-versions.env)"
	elif [ "$(node --version 2>/dev/null)" = "$node_pin" ] && [ "$(uname -s)" = Linux ]; then
		# ON LINUX ALONE: the app is built on billet-testenv, never on the development Mac
		# (CLAUDE.md), whatever Node it has.
		run "app" scripts/gates/app.sh check
	elif [ -n "${VERIFY_REQUIRE_APP-}" ]; then
		fail "app (Node $node_pin is not on PATH, or this is not Linux, so the app's gate could not run)"
	else
		say "Node $node_pin is not on PATH, or this is not Linux, so the app's gate was NOT checked here; premerge.sh runs it with that Node on billet-testenv, and CI's app job"
	fi
fi

if [ "${#tf_files[@]}" -gt 0 ]; then
	say "terraform changed (${#tf_files[@]} files); CI runs scripts/gates/terraform.sh fmt, validate, test and classify, lambda-test.sh and hybrid-root-check.sh (terraform), terraform.sh lint and scan (terraform-lint), and the 1.9 consumer floor"
	existing=()
	for f in "${tf_files[@]}"; do
		case "$f" in
		*.tf | *.tfvars) [ -f "$f" ] && existing+=("$f") ;;
		esac
	done
	if [ "${#existing[@]}" -eq 0 ]; then
		:
	elif command -v terraform >/dev/null 2>&1; then
		run "terraform fmt" terraform fmt -check "${existing[@]}"
	else
		say "terraform is not on PATH, so terraform fmt was NOT checked here"
	fi
fi

# THE TIMING-SENSITIVE PACKAGES, LAST AND UNDER THEIR LOCK: a real Docker run or a
# wall-clock bound that held alone missed under another session's load
# (TestAGeneratedDockerConfigLaunchesAnAllowedJob twice, at a load of about 8, then
# passed under the heavy lock, 2026-12-07). Every other check here has its verdict
# before the wait begins. flock -o keeps the lock's descriptor from the tests (#1129).
# The tests mark a file of this run's own the moment they hold the lock, so only a run
# that began is read as theirs: 75 without the mark is the lock held past the wait,
# which tests none of them and fails, and any other status without it is flock's own.
# locked_attempt MARK OPTION... -- COMMAND... runs COMMAND under the heavy lock, taken with
# flock's OPTIONs, once it has marked MARK.
locked_attempt() {
	local mark=$1 opts=()
	shift
	while [ "$1" != -- ]; do
		opts+=("$1")
		shift
	done
	shift
	printf 'verify: $ flock -o %s -E 75 %s %s\n' "${opts[*]}" "$heavy_lock" "$*"
	flock -o "${opts[@]}" -E 75 "$heavy_lock" sh -c ': >"$1" && shift && exec "$@"' sh "$mark" "$@"
}
# under_lock WHAT WHICH MARK COMMAND... runs COMMAND under the heavy lock, waiting at most
# VERIFY_HEAVY_WAIT, and fails WHAT where it failed or never began.
under_lock() {
	local what=$1 which=$2 mark=$work/$3 status
	shift 3
	locked_attempt "$mark" -n -- "$@"
	status=$?
	if [ "$status" -eq 75 ] && [ ! -e "$mark" ]; then
		say "$heavy_lock is held; waiting for it, at most $heavy_wait s"
		locked_attempt "$mark" -w "$heavy_wait" -- "$@"
		status=$?
	fi
	if [ -e "$mark" ]; then
		[ "$status" -eq 0 ] || fail "$what, under $heavy_lock"
	elif [ "$status" -eq 75 ]; then
		say "$heavy_lock was held past $heavy_wait s (VERIFY_HEAVY_WAIT), so $which were NOT tested"
		fail "$what (not tested: $heavy_lock held past $heavy_wait s)"
	else
		say "flock could not take $heavy_lock ($status), so $which were NOT tested"
		fail "$what (not tested: $heavy_lock could not be taken)"
	fi
}
if [ "${#heavy_pkgs[@]}" -gt 0 ]; then
	say "timing-sensitive ($heavy_list), so tested under $heavy_lock: ${heavy_pkgs[*]}"
	under_lock "go test of the timing-sensitive packages" "${heavy_pkgs[*]}" heavy-began \
		go test -p 2 "${heavy_pkgs[@]}"
fi

# THE RACE DETECTOR ON THE CHANGED PACKAGES, where VERIFY_RACE asks, as premerge.sh does
# (#2068: #2059's data race reached main through a premerge that ran none): the root
# module's packages tested above, timing-sensitive ones included, built with cgo, which
# the race detector needs and env.sh otherwise turns off (#2025), at CI's -timeout. Under
# the heavy lock where one is named, which billet-testenv keeps -race to, last of all.
# race_step WHAT WHICH MARK COMMAND... is one such go test.
race_step() {
	local what=$1 which=$2 mark=$3
	shift 3
	if [ -n "$heavy_lock" ]; then
		under_lock "$what" "$which" "$mark" "$@"
	else
		run "$what" "$@"
	fi
}
if [ "${#race_pkgs[@]}" -gt 0 ]; then
	say "the race detector, on the root module's packages whose own non-test Go changed: ${race_pkgs[*]}"
	race_cmd=(env CGO_ENABLED=1 go test -race -timeout 35m -p 2)
	if shard_text=$("$script_dir/race-shards.sh" dirs); then
		while IFS= read -r line; do
			shard_dirs+=("$line")
		done <<<"$shard_text"
	else
		say "$shard_list could not be read, so every package is raced whole"
		fail "$shard_list (unreadable)"
	fi
	whole=()
	sharded=()
	for pkg in "${race_pkgs[@]}"; do
		if contains "${pkg#./}" ${shard_dirs[@]+"${shard_dirs[@]}"}; then
			sharded+=("$pkg")
		else
			whole+=("$pkg")
		fi
	done
	if [ "${#whole[@]}" -gt 0 ]; then
		race_step "go test -race of the changed packages" "${whole[*]}" race-began "${race_cmd[@]}" "${whole[@]}"
	fi
	n=0
	for pkg in ${sharded[@]+"${sharded[@]}"}; do
		say "$pkg does not fit one race run ($shard_list), so it is raced as two shards"
		for shard in run skip; do
			n=$((n + 1))
			race_step "go test -race of $pkg's $shard shard" "$pkg's $shard shard" "race-began-$n" \
				"$script_dir/race-shards.sh" run "$shard" "${pkg#./}" "${race_cmd[@]}"
		done
	done
fi

say "not run here, run by CI on every push: the race suite with coverage, golangci-lint and billetlint over the whole tree, the cross builds, PostgreSQL and the rehearsals"

if [ "${#failed[@]}" -gt 0 ]; then
	say "FAILED: ${failed[*]}"
	exit 1
fi
say "every check that ran passed"
