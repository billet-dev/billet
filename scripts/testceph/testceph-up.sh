#!/bin/bash
# Brings up the shared test Ceph cluster (#1701), as root, once: a monitor, a manager, one
# BlueStore OSD on a sparse file of TC_OSD_BYTES and an MDS, each a container billet-testceph-*
# on host networking bound to TC_ADDR on its own bridge, every file under TC_ROOT (after
# o1-56's and o4-9f's recipes). Then the RBD pools TC_IMAGES and TC_CACHE; the homes volume
# TC_FS with its pools marked billet_homes for TC_GROUP, the group, and the provisioning
# identity with exactly billet's ProvisioningCaps; and a settle wait: whole create, authorize,
# deauthorize and remove rounds on a throwaway subvolume until one takes under 5 s, since a
# young cluster's first subvolume work outlasted a test's revoke bound (#1663, o4-9f's Run 4).
# testceph-down.sh removes it by name.
set -euo pipefail
. "$(dirname "$0")/testceph-env.sh"

[ -e "$TC_ROOT" ] && { echo "$TC_ROOT is already there; nothing is made" >&2; exit 1; }

# ROOM FOR THE OSD'S FILE AND A MARGIN on the filesystem it shares with the host: its full
# ratios are the file's, never the host's.
avail=$(df -B1 --output=avail "$(dirname "$TC_ROOT")" | tail -1 | tr -d ' ')
[[ "$avail" =~ ^[0-9]+$ ]] || { echo "the free space of $(dirname "$TC_ROOT") could not be read" >&2; exit 1; }
if [ "$avail" -lt $((TC_OSD_BYTES + (50 << 30))) ]; then
	echo "$(dirname "$TC_ROOT") has $avail bytes free; the OSD's file needs $TC_OSD_BYTES and 50 GiB more" >&2
	exit 1
fi
if ! addrs=$(ip -4 -br addr); then echo "the host's addresses could not be read" >&2; exit 1; fi
if echo "$addrs" | grep -v "^$TC_BRIDGE " | grep -F "${TC_NET%.*/*}." >/dev/null; then
	echo "$TC_NET is used by another interface here; nothing is made" >&2
	exit 1
fi
if docker ps -a --format '{{.Names}}' | grep "^$TC_NAME-" >/dev/null; then
	echo "a $TC_NAME container is already there; nothing is made" >&2
	exit 1
fi

tc_bridge
bash "$(dirname "$0")/testceph-boot.sh" install

install -d -m 0755 "$TC_ROOT"/etc "$TC_ROOT"/lib "$TC_ROOT"/run "$TC_ROOT"/log
FSID=$(cat /proc/sys/kernel/random/uuid)

cat >"$TC_CONF" <<CONF
[global]
fsid = $FSID
mon_host = [v2:$TC_ADDR:3300,v1:$TC_ADDR:6789]
public_network = $TC_NET
cluster_network = $TC_NET
public_addr = $TC_ADDR
cluster_addr = $TC_ADDR
ms_bind_ipv4 = true
ms_bind_ipv6 = false
osd_pool_default_size = 1
osd_pool_default_min_size = 1
mon_allow_pool_size_one = true
mon_allow_pool_delete = true
mon_warn_on_pool_no_redundancy = false
osd_objectstore = bluestore
bluestore_block_create = true
bluestore_block_size = $TC_OSD_BYTES
osd_memory_target = 2147483648

# A CLIENT GIVEN ONLY THIS CONF finds this cluster's keyrings, never the host's /etc/ceph.
[client]
keyring = $TC_ROOT/etc/ceph.\$name.keyring
CONF

tc_run ceph-authtool --create-keyring /etc/ceph/mon.keyring --gen-key -n mon. --cap mon 'allow *' >/dev/null
tc_run ceph-authtool --create-keyring /etc/ceph/ceph.client.admin.keyring --gen-key -n client.admin \
	--cap mon 'allow *' --cap osd 'allow *' --cap mds 'allow *' --cap mgr 'allow *' >/dev/null
tc_run ceph-authtool /etc/ceph/mon.keyring --import-keyring /etc/ceph/ceph.client.admin.keyring >/dev/null
tc_run monmaptool --create --addv a "[v2:$TC_ADDR:3300,v1:$TC_ADDR:6789]" --fsid "$FSID" /etc/ceph/monmap >/dev/null
install -d -m 0755 "$TC_ROOT/lib/mon/ceph-a" "$TC_ROOT/lib/mgr/ceph-x" "$TC_ROOT/lib/osd/ceph-0" "$TC_ROOT/lib/mds/ceph-a"
tc_run ceph-mon --mkfs -i a --monmap /etc/ceph/monmap --keyring /etc/ceph/mon.keyring
tc_daemon mon ceph-mon -f -i a --public-addr "$TC_ADDR"

mon=0
for _ in $(seq 60); do
	if tc_ceph -s >/dev/null 2>&1; then mon=1; break; fi
	sleep 1
done
[ "$mon" = 1 ] || { echo "the monitor does not answer within a minute" >&2; exit 1; }
tc_ceph mon enable-msgr2 >/dev/null 2>&1 || true

# CLONE V2, as production's floor gives it: billet clones unprotected snapshots and an
# origin reads a reaped one through the trash, which clone v1 refuses ("parent snapshot
# must be protected", measured on this cluster's first bring-up, 2026-12-08).
tc_ceph osd set-require-min-compat-client mimic >/dev/null
[ "$(tc_ceph osd get-require-min-compat-client)" = mimic ] ||
	{ echo "the cluster's client floor is not mimic, so its clones would be v1" >&2; exit 1; }

tc_ceph auth get-or-create mgr.x mon 'allow profile mgr' osd 'allow *' mds 'allow *' -o /var/lib/ceph/mgr/ceph-x/keyring
tc_daemon mgr ceph-mgr -f -i x

OSD_UUID=$(cat /proc/sys/kernel/random/uuid)
OSD_ID=$(tc_ceph osd new "$OSD_UUID")
[ "$OSD_ID" = 0 ] || { echo "the OSD is $OSD_ID, not 0" >&2; exit 1; }
tc_run ceph-osd -i 0 --mkfs --mkkey --osd-uuid "$OSD_UUID" --no-mon-config >/dev/null 2>&1
tc_ceph auth add osd.0 osd 'allow *' mon 'allow profile osd' mgr 'allow profile osd' -i /var/lib/ceph/osd/ceph-0/keyring
tc_daemon osd ceph-osd -f -i 0

tc_ceph auth get-or-create mds.a mon 'allow profile mds' mgr 'allow profile mds' mds 'allow *' osd 'allow *' \
	-o /var/lib/ceph/mds/ceph-a/keyring
tc_daemon mds ceph-mds -f -i a

up=0
for _ in $(seq 120); do
	if tc_ceph osd stat 2>/dev/null | grep '1 up' >/dev/null; then up=1; break; fi
	sleep 1
done
[ "$up" = 1 ] || { echo "the OSD is not up within two minutes" >&2; exit 1; }

# THE RBD POOLS the real tests' images and caches live in.
for pool in "$TC_IMAGES" "$TC_CACHE"; do
	tc_ceph osd pool create "$pool" 32 >/dev/null
	tc_run rbd pool init "$pool"
done

# THE TESTS' OWN IDENTITY, as production's node has one: billet refuses to authenticate as
# an administrator, so a real test reaches the pools as client.billet, with production's
# caps on the test pools.
tc_ceph auth get-or-create client.billet mon "profile rbd" \
	osd "profile rbd pool=$TC_IMAGES, profile rbd pool=$TC_CACHE" >/dev/null
tc_ceph auth get client.billet -o /etc/ceph/ceph.client.billet.keyring >/dev/null
chmod 0600 "$TC_ROOT/etc/ceph.client.billet.keyring"

# THE HOMES VOLUME, as the host role makes it.
tc_ceph fs volume create "$TC_FS" >/dev/null
active=0
for _ in $(seq 120); do
	if tc_ceph fs status "$TC_FS" 2>/dev/null | grep active >/dev/null; then active=1; break; fi
	sleep 1
done
[ "$active" = 1 ] || { echo "the volume $TC_FS has no active MDS within two minutes" >&2; exit 1; }
for pool in "cephfs.$TC_FS.data" "cephfs.$TC_FS.meta"; do
	tc_ceph osd pool application set "$pool" cephfs billet_homes "$TC_GROUP" >/dev/null
done
tc_ceph osd pool set-quota "cephfs.$TC_FS.data" max_bytes "$TC_HOMES_QUOTA" >/dev/null
tc_ceph fs subvolumegroup create "$TC_FS" "$TC_GROUP"
tc_ceph auth get-or-create "client.$TC_HOMES_USER" mon "$TC_HOMES_MON" mgr "$TC_HOMES_MGR" >/dev/null
tc_ceph auth get "client.$TC_HOMES_USER" -o "/etc/ceph/ceph.client.$TC_HOMES_USER.keyring" >/dev/null
chmod 0600 "$TC_ROOT/etc/ceph.client.$TC_HOMES_USER.keyring" "$TC_ADMIN_KEYRING"

# THE SETTLE WAIT: until one whole round takes under 5 s, within ten minutes.
settled=0
deadline=$((SECONDS + 600))
for round in $(seq 60); do
	[ "$SECONDS" -lt "$deadline" ] || break
	start=$(date +%s%N)
	if tc_ceph fs subvolume create "$TC_FS" warmup --group_name "$TC_GROUP" >/dev/null 2>&1 &&
		tc_ceph fs subvolume authorize "$TC_FS" warmup "${TC_ENTITY_PREFIX}warmup" --group_name "$TC_GROUP" \
			--access_level rw >/dev/null 2>&1 &&
		tc_ceph fs subvolume deauthorize "$TC_FS" warmup "${TC_ENTITY_PREFIX}warmup" --group_name "$TC_GROUP" \
			>/dev/null 2>&1 &&
		tc_ceph fs subvolume rm "$TC_FS" warmup --group_name "$TC_GROUP" >/dev/null 2>&1; then
		ms=$((($(date +%s%N) - start) / 1000000))
		echo "settle round $round: ${ms} ms"
		if [ "$ms" -lt 5000 ]; then
			settled=1
			break
		fi
	else
		echo "settle round $round: failed after $((($(date +%s%N) - start) / 1000000)) ms"
		tc_ceph fs subvolume rm "$TC_FS" warmup --group_name "$TC_GROUP" --force >/dev/null 2>&1 || true
		sleep 2
	fi
done
[ "$settled" = 1 ] || { echo "the cluster did not settle within ten minutes" >&2; exit 1; }

tc_ceph --version
tc_ceph -s
tc_ceph osd pool ls detail
echo "fsid $FSID"
echo "conf $TC_CONF; admin keyring $TC_ADMIN_KEYRING; pools $TC_IMAGES $TC_CACHE; homes $TC_FS/$TC_GROUP as client.$TC_HOMES_USER"
