#!/bin/sh
# apt-fetch.sh SLICE TOTAL ARG...: run `apt-get ARG...`, a fetch (an update, or an install
# --download-only), within TOTAL seconds, asking the next mirror of its list after each
# SLICE of them (#2475). For a container whose Ubuntu source apt-mirrors.sh wrote. An apt
# that ignores the limit's TERM is killed 10 s later, which TOTAL does not count.
#
# A MIRROR THAT CRAWLS HAS NOT FAILED, so apt never asks the next one of its list, and it has
# no setting that ends a slow transfer: on 2026-12-22 a rehearsal's download was still coming
# from azure.archive.ubuntu.com, the first of three, when its 600 s limit ended the run.
# Measured 2026-12-23 with apt 2.8.4, a first mirror serving packages at 200 kB/s stopped at
# 40 s and taken off the list: the same command then fetched from the second with no update
# between them, kept the 11 packages it had whole, and ended in 8 s. And one that crawled through an
# update, stopped at 120 s: the second served every index within 4 s, nothing partial left.
#
# A MIRROR STOPPED GOES BEHIND THE OTHERS, NEVER AWAY: the next may be the slower one, and
# what either sent whole is kept, so they take turns until TOTAL is spent. The order lasts,
# for the fetches after it too. The list is taken to be in its order of priority, as
# GitHub's and apt-mirrors.sh's are.
#
# ONLY A FETCH THE LIMIT ENDED IS ASKED AGAIN. One that ends by itself has already been
# through the list, so its status is this script's. The last turn has all that is left, so
# none is shorter than SLICE, and so has a source with one mirror or no list (arm64's).
#
# The variables are for its test: BILLET_APT_LIST (the mirrors) and BILLET_APT_GET (the
# command).
set -eu

list=${BILLET_APT_LIST:-/etc/apt/apt-mirrors.txt}
apt_get=${BILLET_APT_GET:-apt-get}

if [ $# -lt 3 ]; then
    echo "usage: apt-fetch.sh SLICE TOTAL ARG..." >&2
    exit 2
fi

slice=$1
left=$2
shift 2

for seconds in "${slice}" "${left}"; do
    case "${seconds}" in
        "" | 0* | *[!0-9]*)
            echo "apt-fetch: '${seconds}' is not a number of seconds" >&2
            exit 2
            ;;
    esac
done

while :; do
    mirrors=0
    if [ -f "${list}" ]; then
        mirrors=$(awk 'NF && $1 !~ /^#/ { n++ } END { print n + 0 }' "${list}")
    fi

    bound=${left}
    if [ "${mirrors}" -gt 1 ] && [ "${left}" -ge $((2 * slice)) ]; then
        bound=${slice}
    fi

    status=0
    timeout -v -k 10 "${bound}" "${apt_get}" "$@" || status=$?

    # 124 is the limit's TERM, 137 the KILL after it.
    case "${status}" in
        124 | 137) ;;
        *) exit "${status}" ;;
    esac

    left=$((left - bound))
    if [ "${left}" -le 0 ]; then
        exit "${status}"
    fi

    echo "apt-fetch: $(awk 'NF && $1 !~ /^#/ { print $1; exit }' "${list}") had not served it in ${bound} s; the next mirror" >&2
    turned=$(awk 'NF && $1 !~ /^#/ { sub(/[ \t]+priority:[0-9]+/, ""); line[++n] = $0 }
        END { for (i = 1; i <= n; i++) print line[i % n + 1] "\tpriority:" i }' "${list}")
    printf '%s\n' "${turned}" >"${list}"
done
