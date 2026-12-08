#!/bin/bash
# Measures what a Ceph client does when its ceph.conf names an fsid other than the cluster's
# its mon_host reaches (#1701), against this host's production monitors, by a read alone
# (`ceph fsid`): a conf naming production's fsid (the control), one naming another, and one
# naming none. Writes nothing to production; its confs live in a directory of its own, removed
# after.
set -uo pipefail

PROD=/etc/ceph/ceph.conf
KEY=/etc/ceph/ceph.client.admin.keyring
dir=$(mktemp -d /var/tmp/billet-testceph-probe.XXXXXX) || exit 1
[ -d "$dir" ] || exit 1
trap 'rm -rf -- "$dir"' EXIT

mon=$(grep -E '^[[:space:]]*mon_host[[:space:]]*=' "$PROD" | head -1)
fsid=$(grep -E '^[[:space:]]*fsid[[:space:]]*=' "$PROD" | head -1 | sed 's/.*=[[:space:]]*//')
[ -n "$mon" ] && [ -n "$fsid" ] || { echo "$PROD names no mon_host or no fsid" >&2; exit 1; }
echo "production's conf names fsid $fsid"

probe() {
	local name=$1 line=$2
	printf '[global]\n%s\n%s\n' "$line" "$mon" >"$dir/$name.conf"
	local start out status
	start=$(date +%s%N)
	out=$(timeout -k 5 45 ceph -c "$dir/$name.conf" --keyring "$KEY" --id admin --connect-timeout 30 fsid 2>&1)
	status=$?
	echo "== $name ($line): ceph fsid exit $status after $((($(date +%s%N) - start) / 1000000)) ms: $(echo "$out" | tail -3 | tr '\n' ' ')"
	# THE DATA PATH TOO, librbd's and librados', which may check an fsid otherwise.
	out=$(timeout -k 5 45 rbd -c "$dir/$name.conf" --keyring "$KEY" --id admin ls billet-images 2>&1)
	status=$?
	echo "   rbd ls exit $status: $(echo "$out" | tail -2 | tr '\n' ' ' | cut -c1-200)"
	out=$(timeout -k 5 45 rados -c "$dir/$name.conf" --keyring "$KEY" --id admin lspools 2>&1)
	status=$?
	echo "   rados lspools exit $status: $(echo "$out" | tail -2 | tr '\n' ' ' | cut -c1-200)"
}

probe control "fsid = $fsid"
probe other "fsid = $(cat /proc/sys/kernel/random/uuid)"
probe none "# no fsid"
