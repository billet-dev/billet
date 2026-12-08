#!/bin/bash
# Imports production's verified generation SRC@SRCGEN into the shared test Ceph cluster's
# TC_IMAGES pool as SRC@SRCGEN (#1701), its generation's image metadata copied, reading
# production and writing nothing there: its read at idle I/O priority. The first import is
# whole and sparse (rbd export | rbd import --sparse-size 4096); a later generation is the
# difference from the one the test image holds (rbd export-diff --from-snap | rbd
# import-diff), which needs that generation still in production. Only the newest generation is
# kept: an older snapshot is removed once the new one is in, unless something is cloned from
# it, which is said. Says what the OSD's file and its filesystem grew by.
set -euo pipefail
. "$(dirname "$0")/testceph-env.sh"

SRC=${1:?the verified production image}
SRCGEN=${2:?its verified generation}

# PRODUCTION, read only: its conf and pool, which a rehearsal names otherwise.
PROD_CONF=${TC_PROD_CONF:-/etc/ceph/ceph.conf}
PROD_POOL=${TC_PROD_POOL:-billet-images}
P="nice -n 19 ionice -c3 rbd -c $PROD_CONF ${TC_PROD_KEYRING:+--keyring $TC_PROD_KEYRING}"
T="rbd -c $TC_CONF --keyring $TC_ADMIN_KEYRING --id admin"
BLOCK=$TC_ROOT/lib/osd/ceph-0/block

allocated() { echo $(($(stat -L -c '%b' "$BLOCK") * $(stat -L -c '%B' "$BLOCK"))); }
# The cluster directory's own allocation, which other users of its filesystem do not move.
root_used() { du -s -B1 "$TC_ROOT" | cut -f1; }
fs_used() { df -B1 --output=used "$TC_ROOT" | tail -1 | tr -d ' '; }
# The OSD's own count of what it holds: the file's allocation lags it by what mkfs wrote first
# (about 420 MB of a fresh OSD's file, measured 2026-12-08), where the OSD places data first.
raw_used() { tc_ceph osd df -f json | python3 -c 'import json,sys; print(json.load(sys.stdin)["summary"]["total_kb_used"]*1024)'; }

$P info "$PROD_POOL/$SRC@$SRCGEN" >/dev/null
before_block=$(allocated)
before_raw=$(raw_used)
before_root=$(root_used)
before_fs=$(fs_used)
start=$SECONDS

if ! $T info "$TC_IMAGES/$SRC" >/dev/null 2>&1; then
	echo "== whole import of $PROD_POOL/$SRC@$SRCGEN $(date -u +%T)"
	$P export --no-progress "$PROD_POOL/$SRC@$SRCGEN" - |
		$T import --no-progress --sparse-size 4096 - "$TC_IMAGES/$SRC"
	$T snap create "$TC_IMAGES/$SRC@$SRCGEN"
else
	held=$($T snap ls --format json "$TC_IMAGES/$SRC" | python3 -c 'import json,sys; s=json.load(sys.stdin); print(s[-1]["name"] if s else "")')
	if [ "$held" = "$SRCGEN" ]; then
		echo "$TC_IMAGES/$SRC already holds $SRCGEN; nothing is imported"
	elif [ -n "$held" ] && $P info "$PROD_POOL/$SRC@$held" >/dev/null 2>&1; then
		echo "== import of what changed from $held to $SRCGEN $(date -u +%T)"
		$P export-diff --no-progress --from-snap "$held" "$PROD_POOL/$SRC@$SRCGEN" - |
			$T import-diff --no-progress - "$TC_IMAGES/$SRC"
	else
		echo "$TC_IMAGES/$SRC holds ${held:-no generation}, which production no longer has; remove it and import" \
			"$SRCGEN whole" >&2
		exit 1
	fi
fi

$T info "$TC_IMAGES/$SRC@$SRCGEN" >/dev/null

# THE GENERATION'S METADATA, every key production keeps for it.
$P image-meta list --format json "$PROD_POOL/$SRC" |
	python3 -c 'import json,sys; [print(k) for k in json.load(sys.stdin) if k.endswith("."+sys.argv[1])]' "$SRCGEN" |
	while read -r key; do
		$T image-meta set "$TC_IMAGES/$SRC" "$key" "$($P image-meta get "$PROD_POOL/$SRC" "$key")"
	done

# ONLY THE NEWEST GENERATION IS KEPT.
for snap in $($T snap ls --format json "$TC_IMAGES/$SRC" | python3 -c 'import json,sys; [print(s["name"]) for s in json.load(sys.stdin)]'); do
	[ "$snap" = "$SRCGEN" ] && continue
	if [ -n "$($T children "$TC_IMAGES/$SRC@$snap")" ]; then
		echo "$TC_IMAGES/$SRC@$snap has clones, so it is kept: $($T children "$TC_IMAGES/$SRC@$snap" | tr '\n' ' ')"
		continue
	fi
	$T snap rm "$TC_IMAGES/$SRC@$snap"
	$T image-meta list --format json "$TC_IMAGES/$SRC" |
		python3 -c 'import json,sys; [print(k) for k in json.load(sys.stdin) if k.endswith("."+sys.argv[1])]' "$snap" |
		while read -r key; do $T image-meta remove "$TC_IMAGES/$SRC" "$key"; done
	echo "removed the older $TC_IMAGES/$SRC@$snap and its metadata"
done

sync
after_block=$(allocated)
after_raw=$(raw_used)
after_root=$(root_used)
after_fs=$(fs_used)
echo "== imported $TC_IMAGES/$SRC@$SRCGEN in $((SECONDS - start)) s"
echo "provisioned: $($T info --format json "$TC_IMAGES/$SRC" | python3 -c 'import json,sys; print(json.load(sys.stdin)["size"])') bytes"
$T du "$TC_IMAGES/$SRC" || true
echo "the OSD holds $((after_raw - before_raw)) bytes more, by its own count ($before_raw to $after_raw)"
echo "the OSD's file grew by $((after_block - before_block)) bytes allocated ($before_block to $after_block)"
echo "the cluster's directory grew by $((after_root - before_root)) bytes allocated ($before_root to $after_root)"
echo "its filesystem's used grew by $((after_fs - before_fs)) bytes ($before_fs to $after_fs), whoever wrote them"
df -h "$TC_ROOT" | tail -1
