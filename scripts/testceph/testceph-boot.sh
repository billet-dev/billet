#!/bin/bash
# Installs, enables and starts the unit that makes the shared test Ceph cluster's bridge at boot
# (#1922), or with `remove`, disables and removes it. testceph-up.sh installs it with a new
# cluster and testceph-down.sh removes it; run it once by hand for a cluster made before it.
# Rewrites the unit only when its text changed, and starting it is a no-op while the bridge is up.
set -euo pipefail
. "$(dirname "$0")/testceph-env.sh"

unit=/etc/systemd/system/$TC_UNIT

case "${1:-install}" in
install)
	tmp=$(mktemp "$unit.XXXXXX")
	trap 'rm -f -- "$tmp"' EXIT
	tc_unit >"$tmp"
	chmod 0644 "$tmp"
	if cmp -s "$tmp" "$unit"; then
		rm -f -- "$tmp"
	else
		mv -f -- "$tmp" "$unit"
		systemctl daemon-reload
	fi
	systemctl enable --now "$TC_UNIT" >/dev/null 2>&1 || { echo "$TC_UNIT did not enable and start" >&2; exit 1; }
	echo "$TC_UNIT: $(systemctl is-enabled "$TC_UNIT"), $(systemctl is-active "$TC_UNIT")"
	;;
remove)
	if [ -e "$unit" ]; then
		systemctl disable --now "$TC_UNIT" >/dev/null 2>&1 || true
		rm -f -- "$unit"
		systemctl daemon-reload
	fi
	echo "$TC_UNIT removed"
	;;
*)
	echo "usage: $0 [install|remove]" >&2
	exit 2
	;;
esac
