#!/bin/sh
# Runs the PostgreSQL restore rehearsal against the real Debian package, in a
# container that has never seen billet.
#
# THE DATABASE IS INSTALLED INSIDE THE SAME CONTAINER rather than run beside it,
# which is a deliberate trade. A second container would be closer to a real
# deployment's topology and would cost this gate a network, a health wait and a
# cleanup path that has to run even when the rehearsal fails — and none of that
# is what the rehearsal is about. What it is about is the archive, the refusals
# and the ownership of what a root-run restore publishes; the database only has
# to be a real PostgreSQL, and the distribution's own package is one.
#
# Same shape as scripts/test-restore-rehearsal.sh, which is where the
# platform/arch selection comes from.
set -eu

case "$(uname -m)" in
    x86_64) package_arch=amd64 ;;
    aarch64 | arm64) package_arch=arm64 ;;
    *)
        echo "unsupported rehearsal architecture: $(uname -m)" >&2
        exit 1
        ;;
esac

deb_count=0
deb_path=
for candidate in "$(pwd)"/dist/billet_*_linux_${package_arch}.deb; do
    if [ -f "${candidate}" ]; then
        deb_count=$((deb_count + 1))
        deb_path=${candidate}
    fi
done

if [ "${deb_count}" -ne 1 ]; then
    echo "expected exactly one linux/${package_arch} Debian package in dist, found ${deb_count}" >&2
    exit 1
fi

# THE HOST'S OWN APT MIRRORS, WHERE IT HAS A LIST OF THEM, so the rehearsal fetches as
# fast as the host does. A GitHub-hosted runner lists its Azure mirror first, then the
# archive (actions/runner-images' configure-apt-sources.sh); fetched from the archive
# instead, the postgres set came at 341 to 354 kB/s on those runners (2026-12-09).
# A host with no list keeps the rehearsal's own sources, and so does one whose first
# mirror does not answer in ten seconds: a list whose first mirror was dead ran past the
# update's five minutes on testenv (2026-12-09). apt-mirrors.sh has since turned off the
# delay that hung it, and a dead first mirror would still cost a timeout.
apt_mirrors=${BILLET_REHEARSAL_APT_MIRRORS:-/etc/apt/apt-mirrors.txt}
mirrors_volume=
if [ -r "${apt_mirrors}" ]; then
    first_mirror=$(cut -f1 "${apt_mirrors}" | head -n 1)
    if command -v curl >/dev/null 2>&1 &&
        curl -fsS --max-time 10 -o /dev/null "${first_mirror%/}/dists/noble/InRelease"; then
        mirrors_volume="--volume ${apt_mirrors}:/usr/local/share/billet-host-apt-mirrors.txt:ro"
    else
        echo "apt: the host's first mirror, ${first_mirror}, did not answer; the rehearsal's own sources instead"
    fi
fi

# shellcheck disable=SC2086 # mirrors_volume is two words or none, and holds no space of its own
docker run --rm --platform "linux/${package_arch}" \
    --volume "${deb_path}:/tmp/billet.deb:ro" \
    --volume /etc/ssl/certs/ca-certificates.crt:/usr/local/share/billet-host-ca.crt:ro \
    ${mirrors_volume} \
    --volume "$(pwd)/scripts/apt-mirrors.sh:/usr/local/lib/billet-apt-mirrors.sh:ro" \
    --volume "$(pwd)/scripts/apt-fetch.sh:/usr/local/lib/billet-apt-fetch.sh:ro" \
    --volume "$(pwd)/scripts/postgres-restore-rehearsal.sh:/tmp/postgres-restore-rehearsal.sh:ro" \
    ubuntu:24.04 sh /tmp/postgres-restore-rehearsal.sh
