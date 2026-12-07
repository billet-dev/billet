# A node's root pool

A Firecracker node can keep its jobs' root disks on a dm-thin pool on a drive of its own, instead of an RBD clone per job in the site's Ceph cache pool ([ADR-033](../reference/decisions/adr-033-root-disks-on-a-local-thin-pool.md)). A job's root disk is nearly all of what it writes and none of it is kept, so on a busy node this takes most of the writes off the OSDs: on the reference node, about 15 TB a day.

## Choosing the drive

The drive is a consumable: it takes every job's writes, and it is replaced when it wears out.

- **A whole drive, given to the pool alone.** Never the drives the host boots from, whose mirror would wear out with the operating system on it, and never an OSD. The node proves at every start, and `billet check` proves on demand, that the pool's devices are one drive holding nothing else.
- **Consumer TLC NVMe is enough**, bought for its endurance per dollar (its TBW rating), not its speed. At 15 TB a day, a 4 TB drive rated for about 2,400 TBW lasts about five months. Avoid QLC drives. Two drives striped together cost the same per TBW, cannot be proved a drive of their own, and lose every guest if either fails.
- **Check for a free slot first**: an on-board M.2 slot, or a PCIe adapter.

## Making the pool

`billet node thin-pool init --disk PATH --erase NAME` takes a whole, blank drive (it refuses one holding any filesystem, RAID, LVM or BlueStore signature), erases it and makes the pool on it, writing the partition labels `billet-thin-metadata` and `billet-thin-data` ([the CLI reference](../reference/cli.md)). Then name the partitions in `node.firecracker.root_pool`:

```yaml
node:
  firecracker:
    root_pool:
      metadata: /dev/disk/by-partlabel/billet-thin-metadata
      data: /dev/disk/by-partlabel/billet-thin-data
      fill_limit_percent: 85
```

A node's start activates the pool and never makes one. Only a job's own root disk is made on the pool: a golden build, a restore from a golden, a workspace and its views, a browser session and a completion root keep their disks in Ceph, which alone can capture, publish or keep them, so a pool node serves everything a Ceph node does ([ADR-033](../reference/decisions/adr-033-root-disks-on-a-local-thin-pool.md)'s amendment of 2026-12-05).

## Rolling it out with the host role

The host role gives a node its pool when the inventory names the drive, and never otherwise:

1. **Free the drive and name it by its persistent identity.** A drive taken out of an array or a Ceph OSD keeps its signatures, and billet refuses it until they are gone: for an `md` member, `mdadm --zero-superblock` on it (and on each of its partitions that was a member), then `wipefs --all` on each partition and on the drive. Then set `billet_root_pool_drive: /dev/disk/by-id/nvme-<model>_<serial>` (`ls -l /dev/disk/by-id/` lists them). The role refuses a kernel name such as `/dev/nvme1n1`, which can name another drive after a reboot, and init erases whatever the name resolves to.
2. **Name the pool in `billet_config`** as above, with the two partition labels. The role refuses a drive whose configuration does not name them, and never adds the key itself, so its rendering of the node's file and a retirement's agree.
3. **Converge.** Before the role writes anything, the node's configuration among it, it asks the installed billet `billet node thin-pool inspect --disk <drive> --json`. A drive that is already the pool is left alone; anything but `blank` or `pool`, a drive billet could not read among it, refuses the converge, which leaves the installed configuration as it was and erases nothing. A `blank` drive is given to the pool (`thin-pool init --erase <the kernel name billet answered>`, which proves the drive blank again) after the configuration is written and before the node is restarted on it. A drive whose partitions carry the pool's labels is never blank, so a pool that is not active is never made again over its volumes. The installed billet must already have `thin-pool inspect`: on a host whose billet is older, converge once to upgrade it, then name the drive. The configuration change drains and restarts the node as any change it reads does (`billet node config-change`).
4. **Check** on the node: `billet check` says the pool is active over its devices, its fill, the fallback record, the root disks by store, and the drive marked as the pool's.

## Rolling it back

Remove `node.firecracker.root_pool` from `billet_config`, and `billet_root_pool_drive` from the inventory, only once the node holds nothing on the pool:

1. Drain the node (`billet drain --wait`), and wait until `billet check` on it reports no root disk recorded on the pool, discarded or not; the purge removes the discarded ones while the node still runs with its pool.
2. Converge. Before it writes anything, the role asks the installed billet `billet node thin-pool recorded --state-dir <node.state_dir>` wherever the node has a pool registry, and refuses a configuration naming no pool while the registry records any volume or origin, or while billet cannot say: nothing but the pool's purge removes a recorded volume, nothing but its reclaim releases an origin (a clone in Ceph), and a node started without its pool does neither. It is a reading at the converge, so drain first; and the node itself refuses to start on a configuration naming no pool while its registry records any root disk or origin, or cannot be read (#1573), so a job launched on the pool between the reading and the node's stop leaves the node stopped, saying so, rather than running without the pool. Name the pool again and the node starts, purges and reclaims them, while its drive works.
3. The drive keeps the pool. To give the drive to anything else, wipe it (`wipefs --all`) once the node no longer names it.

## Measuring what it changed

`scripts/rootpool-measure.sh [SINCE]`, run as root on the node, prints a read-only snapshot of its storage load: the page cache and its writeback thresholds, IO pressure, what the root clones and the cache volumes have written through their RBD devices, each NVMe drive's writes and wear by serial, and the node's own launch timings over the window (`SINCE`, journalctl's `--since`, an hour by default). Take one before the pool carries the node's jobs and one after, with the same window; [the record](../reference/records/root-pool-load.md) holds the reference node's.

## Reading its wear

A pool drive wears out on a schedule you can plan: at the reference node's 15 TB a day, a consumer drive goes from 15% to 100% of its rated endurance in ten to fifteen weeks. Watch its percentage used, and plan its replacement, with a higher-endurance drive in a free M.2 slot where there is one, well before it reaches 100%.

The host role installs smartmontools and leaves smartd off. The role's hourly health alert reads every NVMe drive on the host, whether or not Ceph answers, and mails once for each drive past `billet_ceph_wear_alert_percent` (80 by default) or reporting a critical warning. The node reports the same drives as `billet_node_drive_wear_ratio{drive}`, `billet_node_drive_written_bytes{drive}` and `billet_node_drive_critical_warning{drive}` ([metrics](metrics.md)). `billet check` prints one line per drive, marks the pool's own, and fails when the pool's drive is failing.

## When the pool cannot take a launch

A launch is made as an RBD clone in the cache pool instead, as on a node without a pool, whenever the pool cannot take it:

- the pool's data or metadata is past `fill_limit_percent`;
- the pool is out of space, read-only, asking for a check, or failed;
- the pool's fill cannot be read;
- the root disk is larger than the pool's free data;
- the pool could not be proved and activated at the node's start (the node tries both again at the first sweep at least five minutes after its last try, so within about ten minutes, and never makes a pool).

The node keeps its capacity, and that job's writes go to the OSDs. Before each such clone the node writes the cluster and pool it is made in into the launch's jail, so its teardown discards it there, and a node configured since with another cluster keeps the jail for a person rather than discard anything elsewhere. Each launch made there is counted in `<node.state_dir>/root-pool-fallback.json` once its clone is made, and a launch the node cannot count fails; the next launch on the pool clears the count. `billet check` warns on the record, and the node's metrics report it as `billet_node_root_disk_fallbacks{reason}` and `billet_node_root_disk_fallback_since_seconds`. Any other failure on the pool still fails the launch.

Guests already running on a pool that ran out of space or failed have lost writes. They are stopped and their jobs recorded as disrupted, as ADR-033 describes.

A pool that runs out of space and gets room back between two of the node's readings is caught too (#1493): every switch of the pool's mode raises a device-mapper event and a line in the kernel's log naming the pool's device, so whenever the node reads the pool (every five seconds, and before each launch and each free) it compares the pool's event count with the count it last judged, kept in `<node.state_dir>/thin-pool-events.json`, and reads the kernel's log for what the new events were. A switch to any mode but write marks every guest on the pool, as a full pool does, even though the pool reads write mode by then. The low-water event marks nothing. A launch that finds an episode is made in the store, as on a full pool, so a volume it made already and marked with the rest is never handed a guest. Events the kernel's log no longer accounts for (its records were overwritten before they were read) mark nothing either, since a node that cannot tell stops nothing; it says so in its log, `billet check` warns with how many times and when, and the metrics report it as `billet_node_root_pool_unaccounted_events`. A kernel log that cannot be read at all is could-not-tell for the whole reading: launches go to the store and the purge frees nothing until it can be read, and the events are judged then. A guest is stopped only once its root disk is found still marked after the node has listed its guests, so a job launched again under the same name, in the store or as a new volume, is never stopped for a full pool it was not on.

A record of the pool's events that cannot be read (`billet check` says so) holds every launch in the store and every free until it is fixed: move `<node.state_dir>/thin-pool-events.json` aside, with the node running or not. Its next reading starts a new record and judges nothing before it, so look at `billet_node_root_pool_state` and the node's log for an episode in between first.

A discarded root disk is removed by the root disk's own purge, which the discard wakes, off the node's command path, and again by the purge after each sweep; the pool's volumes go before the store's trash, which deletes an image at a time. The purge discards the volume's blocks first, so the drive is told which blocks are free; a thin volume's delete does not tell it. It discards 4 GiB at a time, each only while nothing holds the volume open (waiting up to two seconds for udev's probe of the device to end) through a descriptor it opens and requires to be the device of that name, by number, and leaves the volumes' lock free between two chunks, so a launch waits for one chunk at most: up to about two seconds and the discard itself (179 ms for 4 GiB on the reference drive). Like the store's purge, it yields to the jobs on its host: while the host's IO pressure (`/proc/pressure/io`, `full avg10`) is past 10%, a chunk waits fifteen seconds at a time, at most two minutes, and a whole pass waits at most ten, then trims anyway. Right before each chunk, each removal and a launch's removal of its own earlier record, it reads the pool, and marks the guests on it first if the pool is out of space or failed, since a pool that gets blocks back goes back to writing and would no longer say so. Each of those readings judges the pool's events since the last too (above), so an episode is marked before the room it gave back is freed further. `billet check` says how many discarded volumes are waiting for the purge, which happens while the node runs without its pool.

Remove `node.firecracker.root_pool` from a node only once it is drained and `billet check` reports no root disks recorded on the pool at all: nothing else removes them, and each keeps its origin, and the generation it was cloned from, in the store. A volume discarded across a reboot has no device for the purge to trim, so its blocks go back to the pool without the drive being told. `billet check` warns while any wait on a pool the node no longer configures. A node rolled back to a release from before 2026-12-04's root pool fallback treats those volumes as in use and leaves them until it is rolled forward. A node started on a configuration naming no pool, whatever its provider, refuses to start while its registry records any root disk or origin, or cannot be read (#1573); `billet node thin-pool recorded --state-dir <node.state_dir>` counts both. Name the pool again so its purge and reclaim remove them. On a drive that has failed they stay until the drive is replaced and made a pool again (Replacing the drive, below), or until the pool is abandoned ([Abandoning a pool whose drive is gone](#abandoning-a-pool-whose-drive-is-gone), below).

## Replacing the drive

A worn drive that still works holds the root disks of the jobs running on it, and a falling-back launch moves only new jobs. Replace it as you would any change that stops a node's jobs:

1. Drain with `billet drain --wait` on the control plane (a drain is deployment-wide; `billet resume` reopens it). It returns once the hosts it expects hold no compute. A host it reports excluded without proof, such as one forcibly decommissioned, is not covered, and may still run a guest whose root disk is on the pool or, after a fallback, in Ceph: do not stop it until no Firecracker VMM runs on it: in a root shell on the host, `pgrep -af '[f]irecracker.* --id billet-'` prints nothing and exits 1. It matches a VMM's whole command line, its executable (every one the jailer runs is named for Firecracker, and its name may hold a space) followed by its `--id`, which billet names `billet-<lease>`, so neither the command that runs it nor a process that merely names Firecracker, such as the node's own `--config`, matches; a process's own name is cut to 15 bytes (`firecracker-v1.`), so a match on that alone can miss one. Measured on 2026-12-04: it listed exactly the reference host's running VMMs, at two readings (13, then 6), and exited 1 on a host with none. Then run `billet check` on the node: it must say every root disk recorded on the pool is discarded (`N root disk(s) recorded on the pool, N of them discarded`). A root disk recorded and not discarded is a guest's disk still in use; do not go on. A node stopped with `node.stop: handoff` leaves its guests running, so stopping its service alone is no proof.
2. Stop the node and the host, replace the drive, and boot. The old pool's device-mapper devices are gone after the reboot; without one, remove them (`dmsetup remove`) before the next step, since a start finds a pool of its name still loaded and proves it again rather than the new one.
3. Run `billet node thin-pool init` on the new drive. It writes the same partition labels, so the configuration does not change.
4. Start the node and resume it. It proves and activates the new pool.

A drive that has already died has taken its guests' disks with it. Where the node read the pool failed or out of space, or had marked its guests before, they are stopped and their jobs recorded as disrupted; where it could not read the pool at all and had marked nothing, it says it cannot tell, and their outcome is unknown until a person looks. New launches go to Ceph. A node that was started without its pool asks for it again at the first sweep at least five minutes after its last try, so it takes the new drive within about ten minutes of `thin-pool init`; a node whose pool failed after it started keeps the failed pool until it is restarted.

A node whose system drive dies while its pool's drive survives is restored from its own backup ([Losing a node's system drive](losing-a-node-system-drive.md)): every guest on the pool died with the host, the restore puts the pool's registry beside the node's state rather than back in it, and the pool's drive is wiped and made a pool again.

Volumes the registry recorded on the old pool are removed from the new one as done, since the registry never reuses a thin id. A replacement drive must be blank, and `thin-pool init` refuses one that is not; never move a drive with a pool on it from another node, whose thin ids this node's registry did not give.

## Abandoning a pool whose drive is gone

A node whose drive has died and will not get a replacement cannot drop `root_pool` as [rolling it back](#rolling-it-back) does: its registry still records the root disks that were on the drive and the origins (clones in Ceph) they read, only the pool's purge and reclaim remove them, and a degraded node runs neither without the pool. `billet node thin-pool abandon` ends the pool instead (#1579):

1. Drain with `billet drain --wait` and stop the node (`systemctl stop billet-node`). Keep `node.firecracker.root_pool` naming the pool: the abandon proves its devices gone. If the inventory names `billet_root_pool_drive`, take that variable out (it names the dead drive, and the role refuses a drive it cannot inspect) and leave `root_pool` in `billet_config` until the abandon has run. If device-mapper still has the pool loaded (`dmsetup table billet-roots` answers), remove the root disks on it first (each a device named `billet-<lease>`, which `dmsetup ls` lists), then the pool (`dmsetup remove billet-roots`). A dead drive the kernel still lists, such as a failed controller's namespace, must be detached first (`echo 1 > /sys/block/<drive>/device/delete`): while any partition carries the pool's labels the abandon refuses. Every root disk the registry records must be discarded first: a host that rebooted ended its VMMs and kept their jails, so if the abandon says root disks are not discarded, start the node with `root_pool` still named, let it tear its jails down until `billet check` says every root disk on the pool is discarded, then drain, stop it and abandon again.
2. Run `sudo billet node thin-pool abandon --config /etc/billet/billet.yaml` on the node. It takes the node's state directory, which a running node holds, and refuses unless the node's own ending record proves it stopped and drained. It refuses while any root disk the registry records is not discarded, and proves the drive gone: no partition the kernel lists carries the pool's labels, neither configured device resolves to a device whose number the kernel lists, and device-mapper holds no pool of its name. It releases every origin the registry records and every one under the node's prefix it does not, each answered by Ceph, and only then forgets the root disks' records, the origins' and the record of launches made in Ceph. It prints each origin it released. Anything it cannot tell stops it with nothing forgotten; run it again once that is fixed, and it releases what is left and finishes.
3. Take `node.firecracker.root_pool` out of `billet_config` and converge, then start the node and `billet resume`. `billet node thin-pool recorded --state-dir <node.state_dir>` now reports nothing, so neither the role nor the node refuses a configuration naming no pool.

A node that still sees its drive is refused: replace the drive, or roll the pool back, instead. A drive that comes back after its pool was abandoned is wiped (`wipefs --all`) before it is named again: its thin devices are ones the registry no longer records.
