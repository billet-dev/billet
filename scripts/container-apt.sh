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
# the mirror is never in the path while the archive answers. It is a weak fallback for
# the outage it exists for (2026-09-11): with the archive black-holed it crawled in four
# of six attempts the same day, and two of three bootstraps never reached systemd; a
# better second source is #2315's. arm64's image names only the ports archive, which
# has no second mirror, and asks it on both passes.
#
# ONLY THE FETCH IS RETRIED. Each attempt updates and downloads what the install needs
# (--download-only, which runs no maintainer script); the install itself runs once, and
# its failure is the script's, never another attempt's: a package whose postinst fails
# once and passes when run again is a broken package, and a retried install would call
# it installed. Nothing between the download and the install runs an update or dpkg,
# after either of which the image's docker-clean empties /var/cache/apt/archives, so
# the install fetches nothing. It is not --no-download, which cannot install a local
# .deb after a download: "Internal Error, Pathname to install is not absolute",
# measured on ubuntu:24.04 on 2026-12-19.
#
# TWO PASSES OVER THE SOURCES, each update, download and install bounded at 120 s (130 s
# with the kill's grace), about two and a half times the mirror's ordinary time: a crawl
# is one connection's, and the next attempt minutes later was measured whole. Four
# attempts and the install end within 1170 s, inside the 1260 s test-unit-sandboxes.sh
# gives the bootstrap. Each step says when it began and which source it asked, and apt
# prints its own Get and Err lines, each naming its host, so a failure names the source
# and the call.
#
# The variables are for its test: BILLET_APT_SOURCES (the deb822 file), BILLET_APT_LISTS
# (apt's lists directory), BILLET_APT_ORIGINAL (where the image's own sources are
# kept), BILLET_APT_CA (the host's CA bundle, named to apt only where it exists),
# BILLET_APT_GET and BILLET_APT_TIMEOUT (the commands, absolute in a test so nothing
# falls through to the real ones), and BILLET_APT_BOUND (seconds a step may take).
set -eu

sources=${BILLET_APT_SOURCES:-/etc/apt/sources.list.d/ubuntu.sources}
lists=${BILLET_APT_LISTS:-/var/lib/apt/lists}
original=${BILLET_APT_ORIGINAL:-/etc/apt/billet-image-ubuntu.sources}
ca=${BILLET_APT_CA:-/usr/local/share/billet-host-ca.crt}
apt_get=${BILLET_APT_GET:-apt-get}
timeout_cmd=${BILLET_APT_TIMEOUT:-timeout}
bound=${BILLET_APT_BOUND:-120}

if [ "${1:-}" != install ] || [ $# -lt 2 ]; then
    echo "usage: container-apt.sh install PACKAGE..." >&2
    exit 2
fi
shift

# A PACKAGE IS A NAME OR A FILE, never an option, which could change what the install
# does (--simulate installs nothing and exits 0).
for package in "$@"; do
    case "${package}" in
        -* | "")
            echo "container-apt: ${package} is not a package" >&2
            exit 2
            ;;
    esac
done

# THE IMAGE'S OWN SOURCES, kept once outside sources.list.d (apt reads every file
# there), so each attempt rewrites them from what the image shipped, never from the
# attempt before.
if [ ! -f "${original}" ]; then
    cp "${sources}" "${original}"
fi

# THE SOURCES ARE EXACTLY ONES THIS SCRIPT KNOWS, or nothing is asked: every URIs field
# is read, and the image's are amd64's archive and security pockets or arm64's ports
# archive (in two stanzas, measured on ubuntu:24.04 on 2026-12-19) and nothing else. A
# rewrite that matched nothing would ask the image's own sources and say it had asked
# kernel.org, and a URI beside them would be asked beside the one source chosen. A
# field continued on a following line is not one this script rewrites. An unreadable
# file fails the assignment, never reads as a layout.
archive_line='^URIs: http://archive[.]ubuntu[.]com/ubuntu/$'
security_line='^URIs: http://security[.]ubuntu[.]com/ubuntu/$'
ports_line='^URIs: http://ports[.]ubuntu[.]com/ubuntu-ports/$'
layout=$(awk '
    /^URIs:/ { if (!($0 in seen)) { seen[$0] = 1; distinct++ }; field = 1; next }
    /^[ \t]/ { if (field) continued = 1; next }
    { field = 0 }
    END {
        a = "URIs: http://archive.ubuntu.com/ubuntu/"
        s = "URIs: http://security.ubuntu.com/ubuntu/"
        p = "URIs: http://ports.ubuntu.com/ubuntu-ports/"
        if (continued) print "unknown"
        else if (distinct == 2 && (a in seen) && (s in seen)) print "amd64"
        else if (distinct == 1 && (p in seen)) print "ports"
        else print "unknown"
    }' "${original}")

case "${layout}" in
    amd64) passes="archive kernel.org archive kernel.org" ;;
    ports) passes="ports ports" ;;
    *)
        echo "container-apt: ${original} names no Ubuntu sources this script knows" >&2
        exit 1
        ;;
esac

# apt runs one apt-get call under its bound, with the host's CA where the container was
# given it; -v names the command a bound killed, -k kills a dpkg that shrugs off TERM.
apt() {
    if [ -f "${ca}" ]; then
        set -- -o "Acquire::https::CAInfo=${ca}" "$@"
    fi

    "${timeout_cmd}" -v -k 10 "${bound}" "${apt_get}" -q -o Acquire::Retries=3 \
        -o Acquire::http::Timeout=30 "$@"
}

# use points every Ubuntu source at one place, over HTTPS.
use() {
    case "$1" in
        archive | ports)
            archive=https://archive.ubuntu.com/ubuntu/
            security=https://security.ubuntu.com/ubuntu/
            ;;
        kernel.org)
            archive=https://mirrors.edge.kernel.org/ubuntu/
            security=https://mirrors.edge.kernel.org/ubuntu/
            ;;
        *)
            echo "container-apt: no source named $1" >&2
            exit 1
            ;;
    esac

    ports=https://ports.ubuntu.com/ubuntu-ports/
    sed -e "s,${archive_line},URIs: ${archive}," \
        -e "s,${security_line},URIs: ${security}," \
        -e "s,${ports_line},URIs: ${ports}," \
        "${original}" >"${sources}"
}

for source in ${passes}; do
    use "${source}"

    # NO INDEX FROM AN EARLIER ATTEMPT counts for this one: apt reports an index it
    # could not fetch only as a warning, exit 0, so an index landing is what says it
    # updated.
    find "${lists}" -maxdepth 1 -type f ! -name lock -exec rm -f {} +

    echo "container-apt: $(date -u +%H:%M:%S) updating from ${source}"

    if apt update && ls "${lists}"/*InRelease >/dev/null 2>&1; then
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
