#!/bin/sh
# apt-mirrors.sh ROOT RELEASE ARCH [LIST]: write ROOT's Ubuntu source so that apt asks
# ONE MIRROR FIRST AND THE NEXT ONLY WHEN IT FAILS (#2423). The guest image's build
# writes the image's with it, and the rehearsals their containers' (#2315).
#
# TWO URIS ON ONE LINE ARE TWO REPOSITORIES: every update fetches both mirrors' indexes
# and waits for the slower, and no timeout ends a mirror that crawls. On 2026-12-22 the
# kernel.org mirror served 15 to 115 kB/s and one job's install took 29 minutes. apt's
# mirror method takes a list in its order of priority instead. Measured that day with
# apt 2.8.4, an update and a download each: with the first mirror healthy the second
# was never asked; refused or answering 503, the second served within 2 s; black-holed,
# one address or three, after one timeout (17 s at 15 s, 33 s at 30 s). A first mirror
# that crawls is waited for: nothing of apt's ends a slow transfer (apt-fetch.sh does, for
# the rehearsals' and the lifecycle's containers).
#
# THE DELAY BEFORE A RETRY IS TURNED OFF, WITHOUT WHICH THE LIST CAN HANG: with apt's
# default (Acquire::Retries::Delay true), a first mirror that cannot be connected to
# left the update waiting with nothing in flight until it was killed, at one retry and
# at three. It is apt's setting for every source, not only these; measured beside the
# list, a third-party source ended the same either way (a dropped connection retried and
# fetched; a 503 on an index, or an address that refused, failed the update).
#
# THE LAYOUT IS GITHUB'S OWN, ubuntu.sources naming /etc/apt/apt-mirrors.txt
# (actions/runner-images' configure-apt-sources.sh, at the pinned commit), so what a
# workflow does to a hosted runner's sources does the same here; the mirrors are not
# GitHub's, whose first is Azure's. LIST, a file of the same format, is taken in place
# of the mirrors here: a runner's own, for a container beside it.
#
# arm64 HAS ONE SITE, the ports archive, which kernel.org does not carry (2026-11-04):
# it is named as it is, and apt keeps its delay.
set -eu

if [ $# -lt 3 ] || [ $# -gt 4 ]; then
    echo "usage: apt-mirrors.sh ROOT RELEASE ARCH [LIST]" >&2
    exit 2
fi

apt="${1%/}/etc/apt"
release=$2
arch=$3
list=${4:-}

case "${arch}" in
    amd64)
        uris=mirror+file:/etc/apt/apt-mirrors.txt

        if [ -n "${list}" ]; then
            cat "${list}" >"${apt}/apt-mirrors.txt"
        else
            printf '%s\tpriority:%s\n' \
                https://archive.ubuntu.com/ubuntu/ 1 \
                https://mirrors.edge.kernel.org/ubuntu/ 2 >"${apt}/apt-mirrors.txt"
        fi

        if ! [ -s "${apt}/apt-mirrors.txt" ]; then
            echo "apt-mirrors: ${list} names no mirror" >&2
            exit 1
        fi

        printf 'Acquire::Retries::Delay "false";\n' >"${apt}/apt.conf.d/90billet-mirrors"
        chmod 0644 "${apt}/apt-mirrors.txt" "${apt}/apt.conf.d/90billet-mirrors"
        ;;
    arm64) uris=https://ports.ubuntu.com/ubuntu-ports/ ;;
    *)
        echo "apt-mirrors: no Ubuntu source for architecture ${arch}" >&2
        exit 1
        ;;
esac

cat >"${apt}/sources.list.d/ubuntu.sources" <<SOURCES
Types: deb
URIs: ${uris}
Suites: ${release} ${release}-updates ${release}-security
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
SOURCES
chmod 0644 "${apt}/sources.list.d/ubuntu.sources"
