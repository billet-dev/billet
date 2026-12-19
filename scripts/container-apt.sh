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
# mirror alone only when the archive's update or install fails or lands no index: the
# outage the second source exists for (2026-09-11) is still survived, and the mirror is
# never in the path while the archive answers.
#
# TWO PASSES OVER THE TWO SOURCES, each update and each install bounded at 150 s, about
# three times the mirror's ordinary time: a crawl is one connection's, and the next
# attempt minutes later was measured whole. Four attempts end within 1200 s, inside the
# wait test-unit-sandboxes.sh gives the bootstrap. Each attempt says when it began and
# which source it asked, and apt prints its own Get and Err lines, each naming its host,
# so a failure names the source and the call. arm64's ports archive has no second
# mirror and is asked on every attempt.
#
# The variables are for its test: BILLET_APT_SOURCES (the deb822 file), BILLET_APT_LISTS
# (apt's lists directory), BILLET_APT_ORIGINAL (where the image's own sources are
# kept), BILLET_APT_CA (the host's CA bundle, named to apt only where it exists),
# BILLET_APT_GET and BILLET_APT_TIMEOUT (the commands, absolute in a test so nothing
# falls through to the real ones), and BILLET_APT_BOUND (seconds an update, or an
# install, may take).
set -eu

sources=${BILLET_APT_SOURCES:-/etc/apt/sources.list.d/ubuntu.sources}
lists=${BILLET_APT_LISTS:-/var/lib/apt/lists}
original=${BILLET_APT_ORIGINAL:-/etc/apt/billet-image-ubuntu.sources}
ca=${BILLET_APT_CA:-/usr/local/share/billet-host-ca.crt}
apt_get=${BILLET_APT_GET:-apt-get}
timeout_cmd=${BILLET_APT_TIMEOUT:-timeout}
bound=${BILLET_APT_BOUND:-150}

if [ "${1:-}" != install ] || [ $# -lt 2 ]; then
    echo "usage: container-apt.sh install PACKAGE..." >&2
    exit 2
fi
shift

# THE IMAGE'S OWN SOURCES, kept once outside sources.list.d (apt reads every file
# there), so each attempt rewrites them from what the image shipped, never from the
# attempt before.
if [ ! -f "${original}" ]; then
    cp "${sources}" "${original}"
fi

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
        archive)
            archive=https://archive.ubuntu.com/ubuntu/
            security=https://security.ubuntu.com/ubuntu/
            ;;
        kernel.org)
            archive=https://mirrors.edge.kernel.org/ubuntu/
            security=https://mirrors.edge.kernel.org/ubuntu/
            ;;
    esac

    ports=https://ports.ubuntu.com/ubuntu-ports/
    sed -e "s,^URIs: http://archive[.]ubuntu[.]com/ubuntu/\$,URIs: ${archive}," \
        -e "s,^URIs: http://security[.]ubuntu[.]com/ubuntu/\$,URIs: ${security}," \
        -e "s,^URIs: http://ports[.]ubuntu[.]com/ubuntu-ports/\$,URIs: ${ports}," \
        "${original}" >"${sources}"
}

for mirror in archive kernel.org archive kernel.org; do
    use "${mirror}"

    # NO INDEX FROM AN EARLIER ATTEMPT counts for this one: apt reports an index it
    # could not fetch only as a warning, exit 0, so an index landing is what says it
    # updated.
    find "${lists}" -maxdepth 1 -type f ! -name lock -exec rm -f {} +

    echo "container-apt: $(date -u +%H:%M:%S) updating from ${mirror}"

    if apt update && ls "${lists}"/*InRelease >/dev/null 2>&1; then
        echo "container-apt: $(date -u +%H:%M:%S) installing $* from ${mirror}"

        if apt install -y "$@"; then
            echo "container-apt: $(date -u +%H:%M:%S) installed from ${mirror}"
            exit 0
        fi
    fi

    echo "container-apt: $(date -u +%H:%M:%S) ${mirror} did not serve the install" >&2
done

echo "container-apt: no source served the install" >&2
exit 1
