# A node host restored after losing its system drive

Measured for [#1574](https://github.com/billet-dev/billet/issues/1574) on 2026-12-06: a Firecracker node host that bootstraps its own Ceph was backed up with `billet node backup`, its system drive was destroyed, and a freshly installed host was restored with `billet node restore` and converged with the host role. The procedure it led to is [Losing a node's system drive](../../operating/losing-a-node-system-drive.md); the design is [ADR-058](../decisions/adr-058-node-host-archive.md).

## The throwaway host

| | |
|---|---|
| Host | EC2 `m8id.xlarge` (4 vCPU, 16 GiB, nested virtualisation), us-west-2, in the development account, tagged `billet-session=ei2e9-b0` and terminated the same day |
| Operating system | Ubuntu 26.04.1 LTS, as the reference node runs; ceph-common and cephadm 20.2.0-0ubuntu2.1 from the archive |
| Ceph | one monitor, two managers, two OSDs on two EBS volumes (each grown from 40 to 100 GiB once the guest image, 80 GiB, filled them), bootstrapped by the host role and upgraded to 20.2.3 (`ceph orch upgrade`, then `ceph orch daemon redeploy` for the OSDs, which cephadm would not stop with pools kept as one copy); the pools kept one copy |
| billet | node only, on this branch's build; its control plane on billet-testenv, reached through an SSH reverse tunnel on loopback, with the testbed GitHub App |
| Archive store | a private, versioned bucket of its own; the credential the instance role, whose policy allowed `s3:PutObject` and `s3:GetObject` on `billet-backups/*/hosts/ei2e9-b0-node/*` and `s3:ListBucket` for that prefix, and nothing else |

"The system drive dies" was the instance's termination, which destroys its root volume. The OSD volumes were detached by it and attached to a new instance from the same Ubuntu image, launched at the same private address, so the hostname (`ip-172-31-40-77`) and the monitor's address were the old ones.

## The backup

Through the packaged `billet-node-backup.service`, as the timer starts it, on the healthy host:

| | |
|---|---|
| Whole run | 3.88 s, uploads included |
| Monitor stopped | 611 ms (300 ms in the first run), then back in quorum |
| Archive | 16 MB in 7 groups and 8 objects: the monitor's store 826 KB compressed, the cephadm daemons' directories 2.06 MB (cephadm's own copy among them), the units, `/etc/ceph`, `/etc/billet`, the node's state and the guest kernel (13.3 MB compressed) |

On the reference node (read-only, 2026-12-06 04:16 UTC) the monitor's store is 87 MB and the kernels 225 MB, so its archive is a few hundred MB. Its first backup is below, under the reference node.

After the backup, the cluster was changed the way a day of work changes it: a snapshot of an image the backup held, a new image and a snapshot of it, a new auth key, and ten flag changes, which took the osdmap from epoch 355 to 367.

## The restore

| Step | Time |
|---|---|
| The instance's termination begun, to its replacement running | 54 s (EC2; a bare-metal reinstall takes what the operating system's installer takes) |
| Its SSH answering | 1 s |
| `billet node restore --from-backup latest` (fetching the archive, verifying it, 143 files installed, 2 already there) | 1.73 s |
| The converge, which installed billet's prerequisites, Docker and cephadm, caught the monitor's store up from the OSDs, started the cluster, waited for its quorum, and started and registered the node | 4 min 21 s |
| Every OSD up and every placement group active+clean | already, when the converge ended |
| `billet check` on the node | passed |

So the node was back and registered about six and a half minutes after its drive "died" (09:46:55 to its `billet check` passing just after 09:53 UTC), of which the restore and the converge were 4 min 23 s.

## What came back

- The data the backup preceded: the probe image's and its snapshot's SHA-256 matched (`56bdfc77…`), and the clone kept its parent.
- What was made after the backup, since it lives in the OSDs: the snapshot taken afterwards, the new image and its snapshot.
- The pools' snapshot sequence: `billet-cache`'s `snap_seq` was 6 at the backup and 8 after the changes, and 8 after the restore, so the next snapshot took id 9 and reused none. This is the catch-up's doing: a monitor running on the archive's maps alone would hand out ids the OSDs already hold.
- The node's identity: it registered under its own name and deployment.

What did not: the auth key made after the backup (`client.ei2e9-after2`), since keys live in the monitor's store alone. billet's own key (`client.billet`) is made when the cluster is, so it is always in the archive.

## What the run found missing, and what was built from it

- **The packages start the cluster before its daemons can run.** Installing the Ceph packages during the converge started `ceph.target`, and every restored daemon's unit failed, since Docker was not installed yet; `ceph-<fsid>.target` still read `active`. The role's restored-start step therefore asks systemd about the daemons, never the target: when the cluster's monitor unit is not active, it resets and starts every daemon unit that is not.
- **A restored monitor store is older than its OSDs.** Started on the archive's store, the monitor had osdmap epoch 317 and the OSDs 327; the OSDs logged `checking mon for new map` every 30 seconds and a placement group stayed peering. With every daemon stopped, Ceph's own `ceph-objectstore-tool --data-path … --op update-mon-db --mon-store-path …`, run from each OSD into the restored store, added the 10 newer maps in 7.7 s, and the monitor was in quorum 1 s after its start with every placement group active+clean. `billet node restore` now leaves a marker, `/var/lib/ceph/.billet-mon-restored-<fsid>`, and the converge catches the store up from each OSD before the monitor's first start, then removes it.
- **The kernels were on the lost drive.** The node's `billet check` refused its kernel, and fetching it again meant fetching the whole guest image (14 GiB, about twenty minutes there). The archive now carries the kernel directory.
- **A converge would have made a new cluster.** On the reinstalled host, before the restore, the role's bootstrap guard (#1596) refused: it named both surviving OSD volumes and the cluster's fsid.
- A failed binary upgrade's rollback on a node-only host fails its own validation and leaves no `/usr/bin/billet` (#1621), met while getting the throwaway host healthy again between runs.

## Rebuilding the store from the OSDs instead

Ceph's "Recovery using OSDs" was tried on the same host as the comparison: the store set aside, a new one gathered from both OSDs (`update-mon-db`, in under a minute) and rebuilt with `ceph-monstore-tool … rebuild` and a keyring assembled from the monitor's, the admin's and each manager's key files. The monitor aborted at its start (`malformed secret: Malformed input`) on the hand-assembled keyring, and the attempt was not pursued: the store was put back. It is the path for a host with no archive, and it loses every key but those in the keyring and every setting of the cluster's and cephadm's, which the archive keeps.

## The reviewed build

After the review's changes (the store copied only under RocksDB's own lock, `/etc/billet` taken by an allowlist), the same host's backup at 11:14 UTC: 3.24 s with the upload, the monitor stopped 401 ms, `/etc/billet` giving `billet.yaml`, `network/` and `network.nft` and nothing else. RocksDB's lock is visible across cephadm's container: with the monitor running, a POSIX lock on its `store.db/LOCK` taken from the host was refused with `EAGAIN` (11:10 UTC), so a monitor still holding its store refuses the copy rather than tearing it.

## The reference node

ubuntu-01's first backup, 2026-12-06 16:30 UTC, in a slot agreed for it and under the host's lock: the reviewed build placed beside production's (never replacing `/usr/bin/billet`), `billet node backup --no-upload` into a scratch directory, the host's units, `ceph -s`, the files of `/etc/billet`, `/etc/ceph` and the node's state, and the node's errors read before and after.

| | |
|---|---|
| Whole run | 19.4 s (most of it compressing the kernels) |
| Monitor stopped | 8.43 s: the monitor took 8.27 s to shut down after its SIGTERM (16:30:31.911 to 16:30:40.183, after three weeks of uptime); the copy under RocksDB's lock and the start took 13 ms, and it led its quorum 0.45 s later |
| Archive | 68 MB: the monitor's store 4.6 MB compressed, the cephadm daemons' directories 1.0 MB, the kernels 65 MB, `/etc/billet` 20 entries (`billet.yaml` and ten dated copies, `network/`, `network.nft`, `tls/`), the node's state 44 entries |
| Left out | `/etc/billet/pr120-firecracker.yaml` (not on the allowlist), the node's caches, their mount points and the step logs |
| Before against after | identical: every unit's state, `ceph -s` (HEALTH_WARN before and after, 65 placement groups active+clean), every file listed and the node's error count |

The archive was removed afterwards, with the binary beside production's. The monitor's stop on this host is its own shutdown, not the copy, so its daily outage is what a monitor's restart costs there.
