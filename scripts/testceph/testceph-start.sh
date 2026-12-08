#!/bin/bash
# Starts the shared test Ceph cluster (#1701) again after a reboot: its bridge and address,
# which do not outlive one, then its containers, which restart unless stopped but cannot bind
# before the bridge is back. Waits for the monitor and every OSD up.
set -euo pipefail
. "$(dirname "$0")/testceph-env.sh"

[ -f "$TC_CONF" ] || { echo "no cluster at $TC_ROOT; testceph-up.sh makes one" >&2; exit 1; }
tc_bridge
for c in "$TC_NAME-mon" "$TC_NAME-mgr" "$TC_NAME-osd" "$TC_NAME-mds"; do
	docker start "$c" >/dev/null
done
up=0
for _ in $(seq 120); do
	if tc_ceph osd stat 2>/dev/null | grep '1 up' >/dev/null; then up=1; break; fi
	sleep 1
done
[ "$up" = 1 ] || { echo "the OSD is not up within two minutes" >&2; exit 1; }
tc_ceph -s
