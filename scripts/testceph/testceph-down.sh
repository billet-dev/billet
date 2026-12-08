#!/bin/bash
# Removes the shared test Ceph cluster (#1701) by exact name: its containers, its files under
# TC_ROOT and its bridge. Whatever is already gone is passed over. Never run while a test
# uses it.
set -uo pipefail
. "$(dirname "$0")/testceph-env.sh"

for c in billet-testceph-mds billet-testceph-osd billet-testceph-mgr billet-testceph-mon; do
	docker rm -f "$c" >/dev/null 2>&1 || true
done
case "$TC_ROOT" in
/var/tmp/billet-testceph*) rm -rf "$TC_ROOT" ;;
*) echo "TC_ROOT=$TC_ROOT is not the cluster's own directory; it is left" >&2 ;;
esac
ip link del "$TC_BRIDGE" 2>/dev/null || true
echo "billet-testceph down"
