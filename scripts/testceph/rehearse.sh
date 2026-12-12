#!/bin/bash
# Rehearses the testceph scripts on billet-testenv, never on the reference host: a cluster of
# their own under rehearsal names and a 20 GiB OSD, a stand-in "production" pool in it, a
# whole import of one generation, an import of the next one's difference that removes the
# first, a repeat that imports nothing, the sweep, and the teardown, whatever failed.
set -uo pipefail
D=$(cd "$(dirname "$0")" && pwd)
export TC_NAME=billet-testceph-rehearse TC_BRIDGE=btestcephr TC_NET=10.253.41.0/24 TC_ADDR=10.253.41.1
export TC_ROOT=/var/tmp/$TC_NAME
export TC_OSD_BYTES=$((20 << 30))
. "$D/testceph-env.sh"

# THE HOST HAS NO CEPH CLIENT: rbd and ceph run from the image, the cluster's files at the
# same paths inside.
B=$(mktemp -d)
for tool in rbd ceph; do
	printf '#!/bin/sh\nexec docker run --rm -i --net=host -v %s:%s --entrypoint %s %s "$@"\n' \
		"$TC_ROOT" "$TC_ROOT" "$tool" "$TC_IMAGE" >"$B/$tool"
	chmod +x "$B/$tool"
done
export PATH=$B:$PATH
# THE STAND-IN PRODUCTION is a pool of the rehearsal's own cluster, reached by a copy of its
# conf, since the import refuses a production conf that is the test cluster's.
export TC_PROD_CONF=$TC_ROOT/standin.conf TC_PROD_KEYRING=$TC_ADMIN_KEYRING TC_PROD_POOL=standin

trap 'rm -rf -- "$B"' EXIT

T="rbd -c $TC_CONF --keyring $TC_ADMIN_KEYRING --id admin"

echo "== up $(date -u +%T)"
# ITS OWN CLUSTER'S TEARDOWN once nothing of that name was there before, so whatever a failed
# bring-up made goes, and nothing it did not make.
if [ -e "$TC_ROOT" ] || docker ps -a --format '{{.Names}}' | grep "^$TC_NAME-" >/dev/null; then
	echo "something of $TC_NAME is already here; nothing is rehearsed"
	exit 1
fi
trap 'bash "$D/testceph-down.sh"; rm -rf -- "$B"' EXIT
bash "$D/testceph-up.sh" || exit 1

echo "== the bridge comes back at boot (#1922) $(date -u +%T)"
[ "$(systemctl is-enabled "$TC_UNIT")" = enabled ] || { echo "$TC_UNIT is not enabled"; exit 1; }
systemctl show "$TC_UNIT" -p Before -p WantedBy --value | tr ' ' '\n' | grep -x docker.service >/dev/null ||
	{ echo "$TC_UNIT is not ordered before and wanted by docker.service"; exit 1; }
# AS A REBOOT LEAVES IT: no bridge. The unit, started as boot starts it, makes it again.
ip link del "$TC_BRIDGE"
systemctl restart "$TC_UNIT" || { echo "$TC_UNIT did not run"; exit 1; }
ip -4 addr show dev "$TC_BRIDGE" | grep "inet $TC_ADDR/" >/dev/null || { echo "$TC_UNIT did not make $TC_BRIDGE with $TC_ADDR"; exit 1; }
ip link show "$TC_BRIDGE" | grep -w UP >/dev/null || { echo "$TC_BRIDGE is not up"; exit 1; }
tc_ceph -s >/dev/null || { echo "the cluster does not answer after the bridge was made again"; exit 1; }

echo "== the stand-in production generation g1 $(date -u +%T)"
cp "$TC_CONF" "$TC_PROD_CONF"
tc_ceph osd pool create standin 8 >/dev/null && tc_run rbd pool init standin
# RANDOM BYTES, which a sparse import cannot skip, so the growth measured is the data's.
dd if=/dev/urandom of="$TC_ROOT/src.img" bs=4M count=24 status=none && truncate -s 2G "$TC_ROOT/src.img"
$T import --no-progress "$TC_ROOT/src.img" standin/src && rm -f "$TC_ROOT/src.img"
$T snap create standin/src@g1
$T image-meta set standin/src billet.arch.g1 amd64
$T image-meta set standin/src billet.components.g1 '{"a": 1}' 
$T image-meta set standin/src billet.verified.g1 2026-12-08T00:00:00Z
$T image-meta set standin/src billet.arch.g0 stale

bash "$D/testceph-import.sh" src g1 || exit 1
$T image-meta list "$TC_IMAGES/src"
for kv in "billet.arch.g1=amd64" "billet.verified.g1=2026-12-08T00:00:00Z" 'billet.components.g1={"a": 1}'; do
	[ "$($T image-meta get "$TC_IMAGES/src" "${kv%%=*}")" = "${kv#*=}" ] || { echo "${kv%%=*} was not copied"; exit 1; }
done
if $T image-meta get "$TC_IMAGES/src" billet.arch.g0 >/dev/null 2>&1; then echo "g0's metadata was copied"; exit 1; fi

echo "== a client given only the conf reaches the cluster as its admin"
rbd -c "$TC_CONF" ls "$TC_IMAGES" | grep -x src >/dev/null || { echo "a client given only the conf did not reach it"; exit 1; }

echo "== the tests' identity reaches the test pools, and no other"
B_ID="--id billet --keyring $TC_ROOT/etc/ceph.client.billet.keyring"
rbd -c "$TC_CONF" $B_ID ls "$TC_IMAGES" | grep -x src >/dev/null || { echo "client.billet could not list the images"; exit 1; }
if rbd -c "$TC_CONF" $B_ID create --size 1M "cephfs.$TC_FS.data/not-billets" 2>/dev/null; then
	echo "client.billet wrote to a pool it has no caps on"; exit 1
fi

echo "== the next generation g2, by its difference $(date -u +%T)"
$T bench --io-type write --io-size 4M --io-total 32M --io-pattern rand standin/src >/dev/null
$T snap create standin/src@g2
$T image-meta set standin/src billet.arch.g2 amd64
bash "$D/testceph-import.sh" src g2 || exit 1
$T snap ls "$TC_IMAGES/src"
$T image-meta list "$TC_IMAGES/src"
meta=$($T image-meta list --format json "$TC_IMAGES/src") || { echo "the metadata could not be listed"; exit 1; }
if echo "$meta" | grep '\.g1"' >/dev/null; then echo "g1's metadata is left"; exit 1; fi

echo "== the same generation again"
bash "$D/testceph-import.sh" src g2 || exit 1

echo "== an unprotected snapshot clones, as clone v2 lets it"
$T clone "$TC_IMAGES/src@g2" "$TC_CACHE/clone-v2-check" || { echo "an unprotected snapshot did not clone"; exit 1; }
$T rm --no-progress "$TC_CACHE/clone-v2-check"

echo "== the two images hold the same bytes at g2"
a=$($T export --no-progress standin/src@g2 - | sha256sum) || { echo "export standin failed"; exit 1; }
b=$($T export --no-progress "$TC_IMAGES/src@g2" - | sha256sum) || { echo "export the test image failed"; exit 1; }
[ "$a" = "$b" ] && echo "same: $a" || { echo "DIFFER: $a vs $b"; exit 1; }

echo "== the sweep finds the image named src"
bash "$D/testceph-sweep.sh" src
[ $? = 1 ] || { echo "the sweep did not find the image named src"; exit 1; }
bash "$D/testceph-sweep.sh" nothing-of-ours || { echo "the sweep found something of nothing-of-ours"; exit 1; }

echo "== a second cluster's names never reach this one"
if TC_NAME=billet-testceph-other TC_ROOT=/var/tmp/billet-testceph-rehearse bash "$D/testceph-down.sh" 2>/dev/null; then
	echo "a TC_ROOT not TC_NAME's own was taken down"; exit 1
fi
if TC_BRIDGE=eth0 bash "$D/testceph-down.sh" 2>/dev/null; then echo "TC_BRIDGE=eth0 was taken down"; exit 1; fi
echo "== rehearsed $(date -u +%T)"
