#!/bin/bash
# Starts the shared test Ceph cluster (#1701) again after a reboot: its bridge and address,
# which do not outlive one, then its containers, which restart unless stopped but cannot bind
# before the bridge is back. Waits for the monitor and every OSD up.
set -euo pipefail
. "$(dirname "$0")/testceph-env.sh"

[ -f "$TC_CONF" ] || { echo "no cluster at $TC_ROOT; testceph-up.sh makes one" >&2; exit 1; }
tc_bridge
for c in billet-testceph-mon billet-testceph-mgr billet-testceph-osd billet-testceph-mds; do
	docker start "$c" >/dev/null
done
for _ in $(seq 120); do
	tc_ceph osd stat 2>/dev/null | grep -q '1 up' && break
	sleep 1
done
tc_ceph -s
