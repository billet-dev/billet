#!/bin/sh
# container-apt.sh install PACKAGE...: install PACKAGE... in a package-test container
# (ubuntu:24.04) from ONE Ubuntu source at a time (#2335), mounted read-only into the
# container by the scripts that start one.
#
# ONE SOURCE AT A TIME, NEVER TWO. The containers used to name two URIs for each source,
# archive.ubuntu.com and the kernel.org mirror, so every update fetched both mirrors'
# indexes and waited for the slower. Acquire::http::Timeout ends a fetch that goes
# silent, never one that crawls, and the kernel.org mirror crawls: measured from the
# shared test host on 2026-12-19, three of its nine updates failed or crawled (one
# fetched its 1.8 MB main index at 17 kB/s and was still fetching the 19.3 MB universe
# index, under 131 kB/s and never silent for 30 s, at a 300 s bound), the rest took 24
# to 44 s at about 1 MB/s, while every archive.ubuntu.com update took 4 s at 8 MB/s.
# package-lifecycle's sandboxes container was killed at its 600 s apt bound three times
# that day with systemd never started (#2335). So the archive is asked alone, and the
# mirror alone only when the archive's update or download fails or lands no index, so
# the mirror is never in the path while the archive answers. It is an uneven fallback
# for the outage it exists for (2026-09-11): with the archive black-holed the same day,
# one of three bootstraps reached systemd in one run of three and all three in the next
# (110 to 382 s), its updates crawling in four of the first six attempts; a better
# second source is #2315's. arm64 has only the ports archive, with no second
# mirror, and asks it on both passes.
#
# APT READS NOTHING BUT THE SOURCE THIS SCRIPT WROTE. Each attempt writes one deb822
# file naming that attempt's source for this release and architecture, and every call
# names it as apt's only source list with no source parts (/dev/null, which apt reads
# as none; "-" would be a directory relative to /etc/apt), so nothing the image ships
# in sources.list or sources.list.d (in whatever spelling or state) is ever asked; the
# image's own files are left as they are.
#
# ONLY THE FETCH IS RETRIED. Each attempt updates and downloads what the install needs
# (--download-only, which runs no maintainer script); the install itself runs once, and
# its failure is the script's, never another attempt's: a package whose postinst fails
# once and passes when run again is a broken package, and a retried install would call
# it installed. Nothing between the download and the install runs an update or dpkg,
# after either of which the image's docker-clean empties /var/cache/apt/archives, so
# the install should find everything downloaded and fetch nothing. It is not
# --no-download, which cannot install a local .deb after a download: "Internal Error,
# Pathname to install is not absolute", measured on ubuntu:24.04 on 2026-12-19.
#
# TWO PASSES OVER THE SOURCES, each update, download and install bounded at 120 s (130 s
# with the kill's grace), about two and a half times the mirror's ordinary time: a crawl
# is one connection's, and the next attempt minutes later was measured whole. Four
# attempts and the install end within 1170 s, inside the 1260 s test-unit-sandboxes.sh
# gives the bootstrap. Each step says when it began and which source it asked, and apt
# prints its own Get and Err lines, each naming its host, so a failure names the source
# and the call.
#
# The variables are for its test: BILLET_APT_SOURCES (the file this script writes),
# BILLET_APT_LISTS (apt's lists directory), BILLET_APT_OS_RELEASE (the os-release file
# the release is read from), BILLET_APT_ARCH (the architecture, else dpkg's),
# BILLET_APT_CA (the host's CA bundle, named to apt only where it exists),
# BILLET_APT_GET and BILLET_APT_TIMEOUT (the commands, absolute in a test so nothing
# falls through to the real ones), and BILLET_APT_BOUND (seconds a step may take).
set -eu

sources=${BILLET_APT_SOURCES:-/etc/apt/billet-container-apt.sources}
lists=${BILLET_APT_LISTS:-/var/lib/apt/lists}
os_release=${BILLET_APT_OS_RELEASE:-/etc/os-release}
ca=${BILLET_APT_CA:-/usr/local/share/billet-host-ca.crt}
apt_get=${BILLET_APT_GET:-apt-get}
timeout_cmd=${BILLET_APT_TIMEOUT:-timeout}
bound=${BILLET_APT_BOUND:-120}

if [ "${1:-}" != install ] || [ $# -lt 2 ]; then
    echo "usage: container-apt.sh install PACKAGE..." >&2
    exit 2
fi
shift

# A PACKAGE IS A NAME OR A FILE: an absolute path to a .deb, or a name apt can read only
# as itself (two or more of a-z, 0-9 and -, beginning and ending with a letter or
# digit), never an option, a removal, a pattern, a regular expression or a postfix
# modifier, any of which could change what the install does or install another
# package and succeed (--simulate installs nothing and exits 0, dbus- removes, ?false
# matches nothing, systemd.sysv matches systemd-sysv, dbus+ installs dbus). A name with
# a dot or a plus sign, such as g++, is outside what this helper installs.
for package in "$@"; do
    case "${package}" in
        /*.deb) ;;
        "" | ? | [!a-z0-9]* | *[!a-z0-9-]* | *-)
            echo "container-apt: ${package} is not a package" >&2
            exit 2
            ;;
    esac
done

# THE RELEASE AND THE ARCHITECTURE decide the sources; anything else is refused before
# anything is asked. An unreadable file fails the assignment, never reads as a release.
release=$(sed -n 's/^VERSION_CODENAME=\([a-z][a-z]*\)$/\1/p' "${os_release}")
arch=${BILLET_APT_ARCH:-$(dpkg --print-architecture)}

case "${arch}" in
    amd64) passes="archive kernel.org archive kernel.org" ;;
    arm64) passes="ports ports" ;;
    *)
        echo "container-apt: no Ubuntu sources for architecture ${arch}" >&2
        exit 1
        ;;
esac

if [ -z "${release}" ]; then
    echo "container-apt: ${os_release} names no release" >&2
    exit 1
fi

# apt runs one apt-get call under its bound, against this script's sources alone, with
# the host's CA where the container was given it; -v names the command a bound killed,
# -k kills a dpkg that shrugs off TERM.
apt() {
    if [ -f "${ca}" ]; then
        set -- -o "Acquire::https::CAInfo=${ca}" "$@"
    fi

    "${timeout_cmd}" -v -k 10 "${bound}" "${apt_get}" -q -o Acquire::Retries=3 \
        -o Acquire::http::Timeout=30 -o "Dir::Etc::sourcelist=${sources}" \
        -o Dir::Etc::sourceparts=/dev/null "$@"
}

# use writes the sources for one place, over HTTPS: the release's pockets in the main
# archive's stanza and its security pocket in the second, as the image's own are.
use() {
    case "$1" in
        archive)
            main=https://archive.ubuntu.com/ubuntu/
            security=https://security.ubuntu.com/ubuntu/
            ;;
        kernel.org)
            main=https://mirrors.edge.kernel.org/ubuntu/
            security=https://mirrors.edge.kernel.org/ubuntu/
            ;;
        ports)
            main=https://ports.ubuntu.com/ubuntu-ports/
            security=https://ports.ubuntu.com/ubuntu-ports/
            ;;
        *)
            echo "container-apt: no source named $1" >&2
            exit 1
            ;;
    esac

    cat >"${sources}" <<EOF
Types: deb
URIs: ${main}
Suites: ${release} ${release}-updates ${release}-backports
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: ${security}
Suites: ${release}-security
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
EOF
}

for source in ${passes}; do
    use "${source}"

    # NO INDEX FROM AN EARLIER ATTEMPT counts for this one: apt reports an index it
    # could not fetch only as a warning, exit 0, so an index landing is what says it
    # updated; what is cleared is every entry but apt's lock, and what counts is a
    # regular file.
    find "${lists}" -mindepth 1 -maxdepth 1 ! -name lock ! -name partial \
        -exec rm -rf {} +

    echo "container-apt: $(date -u +%H:%M:%S) updating from ${source}"

    # A FAILED READ OF THE LISTS IS THE SCRIPT'S FAILURE, never a missing index: the
    # find is an assignment of its own, where set -e applies.
    landed=
    if apt update; then
        landed=$(find "${lists}" -maxdepth 1 -type f -name '*InRelease')
    fi

    if [ -n "${landed}" ]; then
        echo "container-apt: $(date -u +%H:%M:%S) downloading $* from ${source}"

        if apt install --download-only -y "$@"; then
            echo "container-apt: $(date -u +%H:%M:%S) installing $* from ${source}"

            if apt install -y "$@"; then
                echo "container-apt: $(date -u +%H:%M:%S) installed from ${source}"
                exit 0
            fi

            echo "container-apt: the install of $* failed" >&2
            exit 1
        fi
    fi

    echo "container-apt: $(date -u +%H:%M:%S) ${source} did not serve the download" >&2
done

echo "container-apt: no source served the download" >&2
exit 1
