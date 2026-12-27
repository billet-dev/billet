#!/bin/bash
# Removes the shared test Ceph cluster (#1701) by exact name: its containers, its files under
# TC_ROOT and its bridge, names testceph-env.sh holds to a test cluster's. Refuses while the
# kernel maps any image of its cluster (each mapping's cluster_fsid in sysfs, read with no
# daemon of it running, production's own mappings told apart by theirs), and when it cannot
# tell; leaves its files while a container of it is still there or docker cannot say.
# Whatever is already gone is passed over. Never run while a test uses it.
set -uo pipefail
. "$(dirname "$0")/testceph-env.sh"

if [ -f "$TC_CONF" ]; then
	fsid=$(sed -n 's/^[[:space:]]*fsid[[:space:]]*=[[:space:]]*//p' "$TC_CONF" | head -1)
	[ -n "$fsid" ] || { echo "$TC_CONF names no fsid, so its mappings cannot be told; nothing is removed" >&2; exit 1; }
	for dev in /sys/bus/rbd/devices/*; do
		[ -e "$dev" ] || continue
		if ! theirs=$(cat "$dev/cluster_fsid"); then
			echo "could not read $dev's cluster; nothing is removed" >&2
			exit 1
		fi
		if [ "$theirs" = "$fsid" ]; then
			echo "rbd$(basename "$dev") maps $(cat "$dev/pool")/$(cat "$dev/name") of $TC_NAME; unmap it first, nothing is removed" >&2
			exit 1
		fi
	done
fi

for c in "$TC_NAME-mds" "$TC_NAME-osd" "$TC_NAME-mgr" "$TC_NAME-mon"; do
	docker rm -f -v "$c" >/dev/null 2>&1
	if ! names=$(docker ps -a --format '{{.Names}}'); then
		echo "docker could not list its containers; $TC_ROOT is left" >&2
		exit 1
	fi
	if echo "$names" | grep -x "$c" >/dev/null; then
		echo "$c is still there; $TC_ROOT is left" >&2
		exit 1
	fi
done
rm -rf -- "$TC_ROOT"
bash "$(dirname "$0")/testceph-boot.sh" remove
ip link del "$TC_BRIDGE" 2>/dev/null || true
echo "$TC_NAME down"
