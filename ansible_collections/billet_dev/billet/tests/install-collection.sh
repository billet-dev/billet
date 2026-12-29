#!/usr/bin/env bash
# install-collection.sh NAME DIR [ANSIBLE_GALAXY]: the collection NAME into DIR, built
# from the commit collections.pins names beside its release.
#
# NEVER FROM GALAXY (#2646). It serves whatever it holds under a release's name, which
# nothing here could check, and in December 2026 a security incident took it offline.
# Everything that runs this has reached GitHub already: the action and the pool host's
# prelude to fetch this very file, CI to check it out. One route, so every run proves it.
#
# BY THE WHOLE COMMIT, never a tag, which can be moved: git holds what it fetched to that
# hash. The archive's name carries the version the commit's own galaxy.yml states, so a
# commit of another release than the pin's leaves no file of the name installed here. The
# install is offline and not told to skip dependencies, so on a clean machine a
# collection that comes to need another one is refused rather than installed without it.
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

# THE FILES ARE THE COMMIT'S, whatever the caller's git does to a checkout: line endings,
# attributes, hooks and a template are the caller's to set, and would be packed into the
# collection. A repository named in the environment, as inside a git hook, is not this one.
# shellcheck disable=SC2046 # one name a line, and none holds a space
unset $(git rev-parse --local-env-vars)
plain() {
	GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_ATTR_NOSYSTEM=1 \
		git -c core.attributesFile=/dev/null -c core.hooksPath=/dev/null "$@"
}

# THE FETCH KEEPS THE CALLER'S CONFIGURATION, its proxy and authorities, since git holds
# what arrives to the commit's hash wherever it came from.
#
# A FETCH THAT STALLS ENDS: under 1 KB/s for a minute. git's own bound, since a Mac that
# converges from a laptop has no timeout(1). It asks no one for a password.
fetch() {
	rm -rf "$work/source" &&
		plain init -q --template= "$work/source" &&
		GIT_TERMINAL_PROMPT=0 git -C "$work/source" -c http.lowSpeedLimit=1024 -c http.lowSpeedTime=60 \
			fetch -q --depth 1 "$repository" "$commit" &&
		plain -C "$work/source" checkout -q --detach "$commit"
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

# An annotated tag has a hash of its own, which a fetch and a checkout take for its commit.
if [ "$(git -C "$work/source" rev-parse HEAD)" != "$commit" ]; then
	echo "$commit is not a commit of $repository; a tag's own hash is not its commit's" >&2
	exit 1
fi

"$galaxy" collection build --output-path "$work/built" "$work/source"
archive=$work/built/${name/./-}-$version.tar.gz
if [ ! -f "$archive" ]; then
	echo "$commit is not $name $version: it built $(ls "$work/built")" >&2
	exit 1
fi
"$galaxy" collection install --offline --force --collections-path "$into" "$archive"
echo "$name $version was installed from $repository at $commit"
