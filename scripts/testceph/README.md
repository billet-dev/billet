# The shared test Ceph cluster

Every real test on the reference host writes its images, caches and homes to one long-lived single-node Ceph 20 cluster of its own, never to production's (#1701). `internal/realsandbox.Ceph` refuses a test production's pool names, its ceph.conf by any path, and a cluster whose fsid a production ceph.conf names, so a test that is not pointed here fails before it makes anything. The cluster reads production once a generation, to import the verified image, and writes nothing there. It serves every session that runs a real test there, one after another and for as long as it stands, so nothing but each test's own cleanup keeps it clean: a test removes what it made by its exact name, and `testceph-sweep.sh` reports what one left, never removing it.

## What it is

Everything is under `/var/tmp/billet-testceph`: its ceph.conf (`etc/ceph.conf`, naming its fsid in `[global]`), its keyrings, and one BlueStore OSD on a sparse file of 400 GiB (`lib/osd/ceph-0/block`; 150 GiB until 2026-12-12, below). Its monitor, manager, OSD and MDS are containers named `billet-testceph-mon`, `-mgr`, `-osd` and `-mds`, from Ceph 20.2.3's image pinned by its digest (`quay.io/ceph/ceph@sha256:d195020d…`, `TC_IMAGE` in `testceph-env.sh`, the one production's cephadm runs on the reference host), on host networking bound to `10.253.40.1` on the bridge `btestceph0` (`10.253.40.0/24`), each restarted unless stopped. Its client floor is mimic, as production's is, so its clones are clone v2: billet clones unprotected snapshots, which clone v1 refuses (`billet-storage-and-cache`'s stores reference). It holds:

| What | Name | For |
|---|---|---|
| Image pool | `testimages` | the verified generation, imported; a test's own goldens |
| Cache pool | `testcache` | every job's and workspace's clones and volumes |
| Homes volume and group | `testhomes`, `testgrp` | workspace owners' homes |
| Tests' identity | `client.billet` | production's node's caps on the test pools (`profile rbd`): billet refuses to authenticate as an administrator |
| Homes identity | `client.billet-homes-testhomes-testgrp` | exactly billet's `ProvisioningCaps`, which `scripts/testceph_test.go` holds the scripts to |

A real test is pointed here by `BILLET_TEST_CEPH_CONF=/var/tmp/billet-testceph/etc/ceph.conf`, `BILLET_TEST_IMAGE_POOL=testimages`, `BILLET_TEST_CACHE_POOL=testcache`, `BILLET_TEST_CEPH_USER=billet` and `BILLET_TEST_CEPH_KEYRING=/var/tmp/billet-testceph/etc/ceph.client.billet.keyring`, never admin, and its homes by `BILLET_TEST_CEPHFS_CONF`, `_FS=testhomes` and `_GROUP=testgrp`. The Ceph store's and the root pool's own real tests take the same cluster through `BILLET_CEPH_CONF` and its siblings.

## The scripts

All run as root on the reference host, under its lock, by hand; `rehearse.sh` runs them on any other host with Docker, a cluster of its own under rehearsal names, and is how a change to them is tried first.

- `testceph-up.sh` makes the cluster once: its bridge, daemons, pools, homes volume, group and identity, then a settle wait. A young cluster's first subvolume work outlasted a test's revoke bound (#1663, and #1321's Run 4), so it repeats whole create, authorize, deauthorize and remove rounds on a throwaway subvolume, printing each round's milliseconds, until one takes under 5 s, and fails if none does within ten minutes. It refuses where anything of the cluster's is already there.
- `testceph-boot.sh` installs, enables and starts `billet-testceph-bridge.service`, a oneshot that makes the bridge and its address before `docker.service`, so docker's restart policy brings the containers back after a reboot into a bridge they can bind (#1922). It carries its own `ip` commands, from the names, so nothing at boot reads a checkout. `testceph-up.sh` installs it and `testceph-down.sh` removes it (`testceph-boot.sh remove`); run it once by hand for a cluster made before it. Before it, ubuntu-01's reboot of 2026-12-11 left the containers crash-looping and a client hanging until the bridge was made by hand.
- `testceph-start.sh` starts it again by hand: the bridge, then its containers, a container someone stopped included.
- `testceph-import.sh IMAGE GENERATION` imports production's verified generation as `testimages/IMAGE@GENERATION`, with every image-metadata key production keeps for that generation, reading production at idle I/O priority (`nice -n 19 ionice -c3`). The first import is whole and sparse (`rbd export | rbd import --sparse-size 4096`); a later one is the difference from the generation the test image holds (`rbd export-diff --from-snap | rbd import-diff`), which needs that generation still in production. Only the newest generation is kept: an older snapshot and its metadata are removed once the new one is in, unless a clone of it is left, which it names. It says what the OSD holds more by its own count, what its file and the cluster's directory grew by on the disk, and what the filesystem's used grew by, which other writers move too.
- **Room for a whole root before any pull or import.** A guest image's root is about 66 GiB allocated in Ceph, and a pull (`billet images pull` with a config naming `testimages`) or a first import writes all of it into the image's head before it is a generation, beside every generation the pool keeps: read `ceph df` through this cluster's conf first and start only with that much free and a margin, since a full OSD refuses every test's writes until it is freed.
- `testceph-sweep.sh PREFIX...` says what of a run is left: images in both pools and their trash, mappings, homes keys and subvolumes whose names hold a prefix. It removes nothing; a test removes its own leftovers, and this reports what it did not.
- `testceph-fsid-probe.sh` measures what production's monitors answer a client whose ceph.conf names their fsid, another, or none, by a read alone.
- `testceph-down.sh` removes the cluster by exact name. Never while a test uses it.

## Measured

A ceph.conf's fsid decides nothing about which cluster a client reaches: on the reference host on 2026-12-08 (Ceph 20.2.3 client), a conf naming production's monitors with another fsid, or none, reached production, `ceph fsid` answering production's fsid and `rbd ls` and `rados lspools` its images and pools, each exit 0 in about 330 ms (`testceph-fsid-probe.sh`). So `realsandbox.Ceph` asks the cluster itself its fsid and refuses one that does not answer the fsid its conf names, which it holds apart from production's.

Brought up on the reference host on 2026-12-08 (Ceph 20.2.3, `quay.io/ceph/ceph:v20`), it settled in one round of 3028 ms. Its first import, of `ubuntu-2404-x64@g20261206032237` (107 GiB provisioned, all of it allocated in production), took 231 s whole and sparse with production read at idle I/O priority, and landed 66 GiB: the OSD held 69.5 GB more by its own count and its file on md0 grew 68.8 GB, while production's image listing read the same before and after.

A second root did not fit the first 150 GiB OSD (2026-12-12, #1910): a sandbox pull of `guest-20261212-141527` into `testimages` filled the OSD at 143 of 150 GiB, every pool full, and its import failed on an I/O error. Rolling the image's head back to `g20261206032237` (`rbd snap rollback`, 12 s, under a full ratio raised to 0.97 for its length) gave back the space, 66 GiB used again, and the OSD was then grown to 400 GiB: its container stopped under `noout`, its file truncated to the new size, `ceph-bluestore-tool bluefs-bdev-expand` run in the cluster's image, and the container started, 336 GiB free after.

A fresh OSD's file has about 420 MB allocated by its mkfs, and the OSD places its first data there, so a small import grows the OSD's count but not its file (2026-12-08, `rehearse.sh` on billet-testenv: 257 MiB of random bytes, the file's allocation unchanged). The import says both.
