# ADR-058: A node host's archive: the monitor's store from a stopped monitor, its identity live, what it held beside it

Accepted, 2026-12-06. Issue #1574, for [#707](https://github.com/billet-dev/billet/issues/707)'s stage 3, which leaves the reference node on one system drive.

## Context

#707 takes one member of the reference node's mirrored system drives for its root pool ([ADR-033](adr-033-root-disks-on-a-local-thin-pool.md)). The node then runs on one system drive holding the operating system, `/etc/billet`, the node's state directory, `/etc/ceph` and the store of the cluster's only Ceph monitor. Losing that drive loses the monitor's store, the map of every OSD and pool, while the OSD drives survive. `billet local backup` cannot cover it: it is a control plane's (ledger, identity, authority and App key), it refuses a config with no server, and its unit runs as the service account.

## Decision

**A node host has an archive of its own, `billet node backup`, restored by `billet node restore` on the reinstalled host before its converge.** `internal/hostarchive` writes a manifest (kind `billet-node-host`) and one gzip'd tar stream a group, cut into parts no larger than an archive store reads back: the monitor's store, the cephadm daemons' directories (`/var/lib/ceph/<fsid>` but the store) and their units, `/etc/ceph`, `/etc/billet` and the node state directory but its caches. It travels through `internal/archivestore`'s hop unchanged (no delete, no-clobber puts, the manifest last), under `<prefix>/<deployment>/hosts/<node>/`, which the deployment archives' listing never reads. It is encrypted at rest as the deployment archive is, SSE-KMS under `backup.s3.kms_key_id` or SSE-S3, in transit by TLS, and on the host in a 0700 directory of 0600 files. There is no client-side encryption: a key kept on the host the archive protects is lost with it, and a key kept anywhere else is a second custody to get right; the archive's protection is the bucket's encryption and an IAM principal that can put, get and list only its own node's archives and delete nothing, so a node never reads a control plane's archive and its App key.

**The monitor's store is copied from a stopped monitor.** Ceph's documentation has a monitor back itself up (`mon_backup_path`, `ceph-mon --restore-backup`) only in its `latest` pages; the reference node's daemons, 20.2.3 (tentacle), answer `ceph config help mon_backup_path` with ENOENT (measured 2026-12-06). A copy of a running RocksDB store is not consistent. So the backup proves the monitor in quorum, stops its unit, hard-links every SST (RocksDB writes one once and only ever unlinks it), copies the rest, and starts the unit again whatever the copy did, then waits for quorum. MEASURED-OUTAGE. A cluster with more than one monitor is not archived this way: a monitor is replaced from the others.

**A restore overwrites nothing, and a node's identity comes back live while what it held does not.** Every member is installed where nothing is, kept where it already is, and one target holding anything else refuses the whole restore before anything is written. The node's deployment, its jailer records, the components its control plane accepts, its interception authority and its own addresses come back live, so the node rejoins under its own name and certificate with no enrolment. Its custody, its root pool's registry, its endings and its jobs' usage are a record of a host whose guests all died with it: restored live, a node would discard or adopt what is no longer there, and a day-old pool registry over a pool drive that survived could hand out a thin id the drive still holds. They go beside the state, for a person, and an entry the list does not name goes there too.

**The converge starts a restored cluster, and never bootstraps over one.** The host role bootstraps a cluster wherever `/etc/ceph/ceph.conf` is absent, which is also what a reinstalled host looks like before its restore, and a bootstrap there makes a new cluster beside the old OSDs; it is refused on a host whose drives carry a BlueStore label or ceph-volume's tags (#1596). After a restore, `ceph.conf` is there, Docker and cephadm are installed by the converge, and the role enables and starts the cluster's target and waits for the monitor's quorum before anything asks the cluster. MEASURED-ROLE.

MEASURED-STALE

## Consequences

- The reference node's operator page is [Losing a node's system drive](../../operating/losing-a-node-system-drive.md), with the order of restore, converge, the cluster's health, the images and `billet check`, and the measured time of each.
- The backup stops the cluster's only monitor for MEASURED-OUTAGE-SHORT once a day, between 02:00 and 05:00 UTC; new RBD maps and clones wait for it, and I/O already in flight does not.
- The units are packaged and not enabled, and the host role enables the timer only under `billet_node_backup_timer`.
- A root pool's drive that survives a system drive is wiped and made a pool again; the origins its archived registry names are released by a person until #1579 gives that a command.
