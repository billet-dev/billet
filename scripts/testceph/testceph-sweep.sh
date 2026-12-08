#!/bin/bash
# Says what of one run is left in the shared test Ceph cluster (#1701): every image in its
# pools and their trash, every homes key and subvolume, whose name holds one of the run's
# prefixes (the ids its log names, or a run's own prefix). Removes nothing: a test removes its
# own leftovers, and this only reports what it did not. "clean" only when nothing is found.
# Usage: testceph-sweep.sh PREFIX...
set -uo pipefail
. "$(dirname "$0")/testceph-env.sh"

[ "$#" -gt 0 ] || { echo "name at least one prefix" >&2; exit 2; }
pat=$(printf '%s|' "$@")
pat=${pat%|}
T="rbd -c $TC_CONF --keyring $TC_ADMIN_KEYRING --id admin"
left=0

# found records a find without lowering a could-not-tell already recorded.
found() { [ "$left" = 2 ] || left=1; }

for pool in "$TC_IMAGES" "$TC_CACHE"; do
	if ! images=$($T ls "$pool"); then
		echo "could not list $pool" >&2
		left=2
		continue
	fi
	for img in $(echo "$images" | grep -E "$pat"); do echo "image $pool/$img"; found; done
	if ! trashed=$($T trash ls --all "$pool"); then
		echo "could not list $pool's trash" >&2
		left=2
		continue
	fi
	if echo "$trashed" | grep -E "$pat" | sed "s|^|trash $pool: |" | grep .; then found; fi
done

for listing in "device list" "auth ls" "subvolumes"; do
	case $listing in
	"device list") out=$($T device list) ;;
	"auth ls") out=$(tc_ceph auth ls) ;;
	subvolumes) out=$(tc_ceph fs subvolume ls "$TC_FS" --group_name "$TC_GROUP") ;;
	esac || { echo "could not list $listing" >&2; left=2; continue; }
	if echo "$out" | grep -E "$pat"; then found; fi
done

[ "$left" = 0 ] && echo "clean: nothing named for $* is left in $TC_NAME"
exit "$left"
