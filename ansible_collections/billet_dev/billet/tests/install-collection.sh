#!/usr/bin/env bash
# install-collection.sh NAME DIR [ANSIBLE_GALAXY]: the collection NAME into DIR, built
# from the commit collections.pins names beside its release.
#
# NEVER FROM GALAXY. It is a third party that answered 503 for hours on 2026-12-26 and
# again on 2026-12-29 (#2646), and everything that runs this has reached GitHub already:
# the action and the pool host's prelude to fetch this very file, CI to check it out.
# One route, so the one an outage needs is the one every run proves.
#
# BY THE WHOLE COMMIT, never a tag, which can be moved: git holds what it fetched to that
# hash. The archive's name carries the version the commit's own galaxy.yml states, so a
# commit of another release than the pin's leaves no file of the name installed here. The
# install is offline and not told to skip dependencies, so a collection that comes to
# need another one is refused rather than installed without it.
set -euo pipefail

name=${1:?the collection to install} into=${2:?the directory to install it into}
galaxy=${3:-ansible-galaxy}
pins=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)/collections.pins

if ! pin=$(awk -v name="$name" '$1 == name { print $2, $3, NF; n++ } END { exit n != 1 }' "$pins") ||
	! [[ $pin =~ ^([0-9]+\.[0-9]+\.[0-9]+)\ ([0-9a-f]{40})\ 3$ ]]; then
	echo "$pins does not name one release and its whole commit for $name" >&2
	exit 1
fi
version=${BASH_REMATCH[1]} commit=${BASH_REMATCH[2]}
repository=https://github.com/ansible-collections/$name.git

command -v git >/dev/null || {
	echo "git is not installed, and $name is fetched with it" >&2
	exit 1
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# A FETCH THAT STALLS ENDS: under 1 KB/s for a minute. git's own bound, since a Mac that
# converges from a laptop has no timeout(1). It asks no one for a password.
fetch() {
	rm -rf "$work/source" &&
		git init -q "$work/source" &&
		GIT_TERMINAL_PROMPT=0 git -C "$work/source" -c http.lowSpeedLimit=1024 -c http.lowSpeedTime=60 \
			fetch -q --depth 1 "$repository" "$commit" &&
		git -C "$work/source" checkout -q --detach "$commit"
}

# Five attempts, fifteen seconds apart: a server's bad minute must not fail a converge.
attempt=1
until fetch; do
	if [ "$attempt" -ge 5 ]; then
		echo "$repository did not serve $commit ($name $version) in $attempt attempts" >&2
		exit 1
	fi
	attempt=$((attempt + 1))
	echo "fetching $name $version failed; retrying ($attempt/5) in 15s" >&2
	sleep 15
done

"$galaxy" collection build --output-path "$work/built" "$work/source"
archive=$work/built/${name/./-}-$version.tar.gz
if [ ! -f "$archive" ]; then
	echo "$commit is not $name $version: it built $(ls "$work/built")" >&2
	exit 1
fi
"$galaxy" collection install --offline --force --collections-path "$into" "$archive"
echo "$name $version was installed from $repository at $commit"
