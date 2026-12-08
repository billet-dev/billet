#!/bin/bash
# Removes the shared test Ceph cluster (#1701) by exact name: its containers, its files under
# TC_ROOT and its bridge, names testceph-env.sh holds to a test cluster's. Refuses while the
# host maps any of its images, and leaves its files while a container of it is still there.
# Whatever is already gone is passed over. Never run while a test uses it.
set -uo pipefail
. "$(dirname "$0")/testceph-env.sh"

if [ -f "$TC_CONF" ] && docker ps --format '{{.Names}}' | grep -qx "$TC_NAME-mon"; then
	if ! mapped=$(rbd -c "$TC_CONF" --keyring "$TC_ADMIN_KEYRING" --id admin device list 2>/dev/null); then
		echo "could not tell whether the host maps any of $TC_NAME's images; nothing is removed" >&2
		exit 1
	fi
	if [ -n "$mapped" ]; then
		echo "the host maps $TC_NAME's images; unmap them first, nothing is removed:" >&2
		echo "$mapped" >&2
		exit 1
	fi
fi

for c in "$TC_NAME-mds" "$TC_NAME-osd" "$TC_NAME-mgr" "$TC_NAME-mon"; do
	docker rm -f "$c" >/dev/null 2>&1
	if docker ps -a --format '{{.Names}}' | grep -qx "$c"; then
		echo "$c is still there; $TC_ROOT is left" >&2
		exit 1
	fi
done
rm -rf -- "$TC_ROOT"
ip link del "$TC_BRIDGE" 2>/dev/null || true
echo "$TC_NAME down"
