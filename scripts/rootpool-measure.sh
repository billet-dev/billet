#!/bin/bash
# rootpool-measure.sh: a read-only snapshot of a Firecracker node's storage load (#709, #707),
# taken before and after its root disks move to a local pool, so each is judged against the
# other. It changes nothing on the host: it reads /proc, /sys, debugfs, the node's journal,
# smartctl's health log and Ceph's read-only status, each bounded and run under nice, and
# prints one line per reading in "key value" form. A reading it could not make prints
# "key could-not-tell (why)" and never a zero.
#
# Usage, as root on the node: scripts/rootpool-measure.sh [JOURNAL_SINCE]
#   JOURNAL_SINCE is journalctl's --since for the launch timings (default "-1h").
# Environment: BILLET_MEASURE_CEPH_ID (default billet) and BILLET_MEASURE_KEYRING (default
# /etc/ceph/ceph.client.<id>.keyring) name the Ceph user `ceph osd perf` is asked as.
set -u -o pipefail

since=${1:--1h}
ceph_id=${BILLET_MEASURE_CEPH_ID:-billet}
keyring=${BILLET_MEASURE_KEYRING:-/etc/ceph/ceph.client.$ceph_id.keyring}

say() { printf '%s %s\n' "$1" "$2"; }
unread() { printf '%s could-not-tell (%s)\n' "$1" "$2"; }
bounded() { nice -n 19 timeout 30 "$@"; }

say measured_at "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
say host "$(hostname)"
say kernel "$(uname -r)"

# MEMORY: what the host's page cache holds for its devices, and the thresholds that decide
# when it is written back.
for field in Dirty Writeback; do
	value=$(awk -v f="$field:" '$1 == f {print $2}' /proc/meminfo)
	if [ -n "$value" ]; then say "meminfo_${field,,}_kib" "$value"; else unread "meminfo_${field,,}_kib" "no field"; fi
done
for key in dirty_bytes dirty_background_bytes dirty_ratio dirty_background_ratio dirty_expire_centisecs; do
	if value=$(cat "/proc/sys/vm/$key" 2>/dev/null); then say "vm_$key" "$value"; else unread "vm_$key" "unreadable"; fi
done

# IO PRESSURE: the host's share of time some, and all, tasks waited on IO.
if line=$(grep '^full' /proc/pressure/io 2>/dev/null); then
	say io_pressure_full_avg60 "$(printf '%s\n' "$line" | sed -n 's/.*avg60=\([0-9.]*\).*/\1/p')"
else
	unread io_pressure_full_avg60 "no /proc/pressure/io"
fi

# WHO WRITES WHAT: every mapped RBD device's bdi counters, summed by kind (a root clone,
# billet-<lease>; a cache volume, cache-v-*; anything else), over each device's life. A
# device whose counters cannot be read is counted apart, never as zero.
if [ -d /sys/bus/rbd/devices ]; then
	declare -A dirtied written count
	unreadable=0
	for dev in /sys/bus/rbd/devices/*; do
		[ -e "$dev/name" ] || continue
		name=$(cat "$dev/name" 2>/dev/null) || { unreadable=$((unreadable + 1)); continue; }
		id=${dev##*/}
		majmin=$(cat "/sys/block/rbd$id/dev" 2>/dev/null) || { unreadable=$((unreadable + 1)); continue; }
		stats=$(cat "/sys/kernel/debug/bdi/$majmin/stats" 2>/dev/null) || { unreadable=$((unreadable + 1)); continue; }
		case "$name" in billet-*) kind=root ;; cache-v-*) kind=cache ;; *) kind=other ;; esac
		d=$(printf '%s\n' "$stats" | awk '$1 == "BdiDirtied:" {print $2}')
		w=$(printf '%s\n' "$stats" | awk '$1 == "BdiWritten:" {print $2}')
		if [ -z "$d" ] || [ -z "$w" ]; then unreadable=$((unreadable + 1)); continue; fi
		dirtied[$kind]=$((${dirtied[$kind]:-0} + d))
		written[$kind]=$((${written[$kind]:-0} + w))
		count[$kind]=$((${count[$kind]:-0} + 1))
	done
	for kind in root cache other; do
		say "rbd_${kind}_devices" "${count[$kind]:-0}"
		say "rbd_${kind}_dirtied_mib" "$((${dirtied[$kind]:-0} / 1024))"
		say "rbd_${kind}_written_mib" "$((${written[$kind]:-0} / 1024))"
	done
	say rbd_devices_unreadable "$unreadable"
else
	unread rbd_devices "no /sys/bus/rbd/devices"
fi

# THE DRIVES: each NVMe drive's sectors written since boot and its own wear, by its model and
# serial, never by a kernel name that moves.
for ctrl in /sys/class/nvme/nvme*; do
	[ -e "$ctrl/serial" ] || continue
	serial=$(tr -d ' ' < "$ctrl/serial")
	for ns in "$ctrl"/nvme*n*; do
		[ -e "$ns/stat" ] || continue
		if gib=$(awk '{printf "%d", $7 * 512 / 1073741824}' "$ns/stat" 2>/dev/null) && [ -n "$gib" ]; then
			say "drive_${serial}_written_gib_since_boot" "$gib"
		else
			unread "drive_${serial}_written_gib_since_boot" "unreadable stat"
		fi
		break
	done
	if report=$(bounded smartctl --json=c -a "/dev/${ctrl##*/}" 2>/dev/null) || [ -n "${report:-}" ]; then
		used=$(printf '%s' "$report" | python3 -c 'import json,sys
try:
    print(json.load(sys.stdin)["nvme_smart_health_information_log"]["percentage_used"])
except Exception:
    pass' 2>/dev/null)
		if [ -n "$used" ]; then say "drive_${serial}_percentage_used" "$used"; else unread "drive_${serial}_percentage_used" "no health log in smartctl's answer"; fi
	else
		unread "drive_${serial}_percentage_used" "smartctl did not answer"
	fi
done

# A LAUNCH'S COST: the node's own timings of each stage, as percentiles over the window.
if launches=$(bounded journalctl -u billet-node --since "$since" --no-pager -o cat 2>/dev/null | grep 'launched a microVM'); then
	say launches "$(printf '%s\n' "$launches" | grep -c .)"
	for stage in clone grow boot took; do
		printf '%s\n' "$launches" | grep -o " $stage=[0-9hmµnus.]*" | sed "s/ $stage=//" | python3 -c '
import re, sys
units = {"h": 3600, "m": 60, "s": 1, "ms": 1e-3, "us": 1e-6, "µs": 1e-6, "ns": 1e-9}
values, unparsed = [], 0
for line in sys.stdin:
    parts = re.findall(r"([0-9.]+)(h|ms|us|µs|ns|m|s)", line.strip())
    if parts and "".join(n + u for n, u in parts) == line.strip():
        values.append(sum(float(n) * units[u] for n, u in parts))
    elif line.strip():
        unparsed += 1
values.sort()
stage = sys.argv[1]
print(f"launch_{stage}_unparsed {unparsed}")
if not values:
    print(f"launch_{stage} could-not-tell (no timing)")
else:
    pick = lambda q: values[min(len(values) - 1, int(q * len(values)))]
    print(f"launch_{stage}_p50_s {pick(0.5):.3f}")
    print(f"launch_{stage}_p90_s {pick(0.9):.3f}")
' "$stage"
	done
else
	unread launches "the node's journal could not be read, or holds no launch since $since"
fi

# CEPH: each OSD's commit and apply latency, as Ceph reports it.
if perf=$(bounded ceph --id "$ceph_id" --keyring "$keyring" osd perf --format json 2>/dev/null); then
	printf '%s' "$perf" | python3 -c 'import json,sys
try:
    d = json.load(sys.stdin)
    infos = d.get("osdstats", d).get("osd_perf_infos", [])
except Exception:
    infos = None
if not infos:
    print("osd_perf could-not-tell (no OSD in the answer)")
else:
    for o in infos:
        print("osd_%s_commit_latency_ms %s" % (o["id"], o["perf_stats"]["commit_latency_ms"]))
        print("osd_%s_apply_latency_ms %s" % (o["id"], o["perf_stats"]["apply_latency_ms"]))'
else
	unread osd_perf "ceph osd perf did not answer as client.$ceph_id"
fi
