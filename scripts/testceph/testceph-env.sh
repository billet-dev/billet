# The shared test Ceph cluster's names (#1701), sourced by every testceph script: one
# long-lived single-node Ceph 20 cluster on the reference host that every real test writes to,
# never production's. Everything it holds is under TC_ROOT, its daemons are containers named
# TC_NAME-*, and its monitor binds TC_ADDR on a bridge of its own. A rehearsal names another
# TC_NAME, TC_ROOT and TC_BRIDGE, so nothing it does reaches this cluster.
# THE IMAGE BY ITS DIGEST, so a recreate cannot move to whatever a tag names by then: Ceph
# 20.2.3 (06c2f9c35b67055a8a6fb99d1be236b3c4832ace, tentacle), the image every daemon of the
# reference host's test cluster runs, and its production cephadm's (read 2026-12-12: `ceph
# versions`, and `docker image inspect`'s RepoDigests of the quay.io/ceph/ceph:v20 it ran).
TC_IMAGE=${TC_IMAGE:-quay.io/ceph/ceph@sha256:d195020de02512030118e772cef7859e92904e91eb4cb21acb503f8b94118137}
TC_NAME=${TC_NAME:-billet-testceph}
TC_ROOT=${TC_ROOT:-/var/tmp/$TC_NAME}
TC_BRIDGE=${TC_BRIDGE:-btestceph0}
TC_NET=${TC_NET:-10.253.40.0/24}
TC_ADDR=${TC_ADDR:-10.253.40.1}
TC_OSD_BYTES=${TC_OSD_BYTES:-429496729600}
TC_IMAGES=testimages
TC_CACHE=testcache
TC_FS=testhomes
TC_GROUP=testgrp
TC_HOMES_QUOTA=${TC_HOMES_QUOTA:-8589934592}
TC_CONF=$TC_ROOT/etc/ceph.conf
TC_ADMIN_KEYRING=$TC_ROOT/etc/ceph.client.admin.keyring

# The homes provisioning identity and its caps, exactly internal/store/ceph's ProvisioningCaps
# for TC_FS and TC_GROUP, and config.DefaultHomesUser's name for it.
TC_HOMES_USER=billet-homes-$TC_FS-$TC_GROUP
TC_ENTITY_PREFIX=billet-home-$TC_FS-$TC_GROUP-
TC_HOMES_MON="allow r, allow command \"auth get\" with entity prefix client.$TC_ENTITY_PREFIX"
TC_HOMES_MGR=""
for c in "fs subvolume create" "fs subvolume info" "fs subvolume authorize" "fs subvolume deauthorize" \
	"fs subvolume evict" "fs subvolume rm" "fs subvolumegroup getpath" "fs subvolume snapshot create" \
	"fs subvolume snapshot rm" "fs subvolume snapshot ls" "fs subvolume metadata set" "fs subvolume metadata get" \
	"fs subvolume authorized_list"; do
	g="allow command \"$c\" with vol_name=$TC_FS group_name=$TC_GROUP"
	[ "$c" = "fs subvolume authorize" ] && g="$g auth_id prefix $TC_ENTITY_PREFIX"
	TC_HOMES_MGR="${TC_HOMES_MGR:+$TC_HOMES_MGR, }$g"
done
for c in "fs subvolumegroup ls" "fs subvolume ls"; do
	TC_HOMES_MGR="$TC_HOMES_MGR, allow command \"$c\" with vol_name=$TC_FS"
done

# tc_run runs a Ceph tool from the image against the cluster's own files, which are also at
# their host paths inside, as the conf's [client] keyring names them; tc_ceph is the ceph CLI
# as client.admin.
tc_run() {
	docker run --rm --net=host -v "$TC_ROOT:$TC_ROOT" -v "$TC_ROOT/etc:/etc/ceph" -v "$TC_ROOT/lib:/var/lib/ceph" \
		-v "$TC_ROOT/run:/var/run/ceph" -v "$TC_ROOT/log:/var/log/ceph" --entrypoint "$1" "$TC_IMAGE" "${@:2}"
}
tc_ceph() { tc_run ceph "$@"; }
tc_daemon() {
	docker run -d --restart unless-stopped --name "$TC_NAME-$1" --net=host -v "$TC_ROOT:$TC_ROOT" -v "$TC_ROOT/etc:/etc/ceph" \
		-v "$TC_ROOT/lib:/var/lib/ceph" -v "$TC_ROOT/run:/var/run/ceph" -v "$TC_ROOT/log:/var/log/ceph" \
		--entrypoint "$2" "$TC_IMAGE" "${@:3}" >/dev/null
}

# tc_names refuses names that could reach anything but a test cluster's own: a TC_NAME other
# than billet-testceph[-word], a TC_ROOT other than /var/tmp/TC_NAME, a bridge not btestceph*.
tc_names() {
	[[ "$TC_NAME" =~ ^billet-testceph(-[a-z0-9]+)?$ ]] || { echo "TC_NAME=$TC_NAME is no test cluster's" >&2; return 1; }
	[ "$TC_ROOT" = "/var/tmp/$TC_NAME" ] || { echo "TC_ROOT=$TC_ROOT is not /var/tmp/$TC_NAME" >&2; return 1; }
	[[ "$TC_BRIDGE" =~ ^btestceph[a-z0-9]*$ ]] || { echo "TC_BRIDGE=$TC_BRIDGE is no test cluster's" >&2; return 1; }
}
tc_names || exit 1

# THE BRIDGE AT BOOT (#1922): a oneshot unit of the cluster's own makes its bridge and address
# before docker starts, so docker's restart policy brings the daemons back into a bridge they
# can bind. Without it they crash-looped after ubuntu-01's reboot of 2026-12-11 until the bridge
# was made by hand, and a client given the conf hung. The unit carries its own commands, from the
# names above, so nothing at boot reads a checkout that may be gone.
TC_UNIT=$TC_NAME-bridge.service
tc_unit() {
	cat <<UNIT
# Written by scripts/testceph/testceph-boot.sh for $TC_NAME (#1701, #1922).
[Unit]
Description=$TC_NAME's bridge $TC_BRIDGE, made before docker starts the test cluster's containers
Documentation=https://github.com/billet-dev/billet/tree/main/scripts/testceph
Before=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'ip link show $TC_BRIDGE >/dev/null 2>&1 || ip link add $TC_BRIDGE type bridge'
ExecStart=/bin/sh -c 'ip -4 addr show dev $TC_BRIDGE | grep -q "inet $TC_ADDR/" || ip addr add $TC_ADDR/${TC_NET#*/} dev $TC_BRIDGE'
ExecStart=/bin/sh -c 'ip link set $TC_BRIDGE up'

[Install]
WantedBy=multi-user.target docker.service
UNIT
}

# tc_bridge makes the cluster's bridge and address, once: after a reboot, before its
# daemons can bind.
tc_bridge() {
	ip link show "$TC_BRIDGE" >/dev/null 2>&1 || ip link add "$TC_BRIDGE" type bridge
	ip -4 addr show dev "$TC_BRIDGE" | grep -q "inet $TC_ADDR/" || ip addr add "$TC_ADDR/${TC_NET#*/}" dev "$TC_BRIDGE"
	ip link set "$TC_BRIDGE" up
}
