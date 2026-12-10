# A node's storage load before and after its root pool

What a Firecracker node's storage carried before its jobs' root disks moved to a local pool ([#707](https://github.com/billet-dev/billet/issues/707), [ADR-033](../decisions/adr-033-root-disks-on-a-local-thin-pool.md)), so the move is judged against numbers ([#709](https://github.com/billet-dev/billet/issues/709)). Each reading is `scripts/rootpool-measure.sh`'s, read-only, run as root on the node: the host's page cache and its writeback thresholds, IO pressure, every mapped RBD device's bdi counters summed by kind, each NVMe drive's sectors written and its own wear by serial, the node's own launch timings, and Ceph's OSD latencies. A reading it could not make says so and is never a zero.

## 2026-12-06 01:28 UTC, before: the reference node (ubuntu-01)

**The host.** Kernel 7.0.0-38-generic, Firecracker v1.16.1, every job's root disk an RBD clone in the cache pool (`billet-cache`, one copy), two consumer NVMe drives as OSDs and two as the mirrored system drive (`md0`). The window for the launch timings is the 24 hours before.

**Who writes what.** Over the lives of the devices mapped at the reading, the 35 root clones' guests dirtied 135,744 MiB, of which 134,397 MiB was already written back to Ceph (99%), and the 65 cache volumes dirtied 1,156 MiB. On 2026-12-05 at 21:52 UTC the same reading found 49 root clones at 138,683 MiB dirtied and 136,199 MiB written, and 85 cache volumes at 2,519 MiB. A job's root disk is nearly all of what the node's guests write, and nearly all of it reaches the OSDs during the job, through the host's 30-second dirty expiry, whatever the thresholds.

**The host's page cache.** `vm.dirty_ratio` 20 and `vm.dirty_background_ratio` 10 (no byte limits), `dirty_expire_centisecs` 3000; 1.5 GiB dirty and 91 MiB under writeback at the reading. IO pressure `full` averaged 4.58% over the last minute.

**The drives**, by serial, with the sectors written since the host's boot 49 days before and each drive's own percentage of its rated endurance used:

| Drive | Role | Written since boot | Used |
|---|---|---|---|
| S7KGNU0X940607E | OSD | 363,521 GiB | 46% |
| S7KGNU0XB00762T | OSD | 419,679 GiB | 50% |
| S7KGNU0X934450T | `md0` member, to become the pool's drive | 12,233 GiB | 16% |
| S7KGNU0X934441H | `md0` member | 12,233 GiB | 15% |

**A launch's cost**, over 3,244 launches in the 24 hours, the node's own timing of each stage:

| Stage | p50 | p90 |
|---|---|---|
| clone | 1.367 s | 5.249 s |
| grow | 4.251 s | 14.584 s |
| boot | 0.198 s | 0.328 s |
| whole launch | 7.409 s | 23.324 s |

**What it does not establish.** Ceph's own OSD latencies: `ceph osd perf` is refused to the node's client (`client.billet` has no manager capability, as `ceph osd df` is refused too, measured 2026-12-05), so the record has none. Nothing here is a guest's own latency, which needs a reading inside a guest. The written totals are since boot, so they mix every load since; the per-device bdi counters are per mapping, so a device mapped and unmapped between two readings is in neither.

## 2026-12-08 08:07 UTC, after: the reference node (ubuntu-01)

**The host.** Kernel 7.0.0-44-generic, Firecracker v1.16.1, every job's root disk a thin volume on the pool on S7KGNU0X934450T since 2026-12-07 (one root left as an RBD clone at the reading); the window for the launch timings is the 24 hours before, 2,573 launches.

**Who writes what.** No root clone wrote to Ceph in the window; the 52 cache volumes dirtied 1,485 MiB, as before. The host held 2.0 GiB dirty and 32 KiB under writeback at the reading; IO pressure `full` averaged 2.54% over the last minute, against 9.94% at the same script's reading a day before the pool.

**The drives.** The OSDs' own SMART writes fell from tens of terabytes a day to between 0 and 0.2 TB in the 10.5 hours since the host's last boot (their since-boot counters disagree with SMART, so SMART is the one quoted). The pool's drive took the root disks' writes instead: SMART's Data Units Written went from 194.8 TB to 218 TB between 12-07 08:04 and 12-08 08:07, about 23 TB a day, and its percentage used from 16% to 17%, about 80 days to 100% at that rate.

**A launch's cost**, the node's own timing of each stage, against the same script's reading for the 24 hours before the pool:

| Stage | before p50 / p90 | after p50 / p90 |
|---|---|---|
| clone | 1.131 s / 4.730 s | 0.302 s / 1.190 s |
| grow | 3.538 s / 13.710 s | 0.565 s / 1.663 s |
| boot | 0.194 s / 0.312 s | 0.170 s / 0.194 s |
| whole launch | 6.072 s / 20.833 s | 1.361 s / 3.556 s |

## 2026-12-08: where the pool's drive's 23 TB a day come from

Read on ubuntu-01 between 08:09 and 08:25 UTC, read-only (another session held the host's lock for writes to `md0`, whose counters are its own and not the pool drive's), and measured on billet-testenv in a sandbox of loop devices removed after.

**The drive is the pool's alone**: its first partition the pool's metadata, its second the data. The pool's table is `thin-pool 259:6 259:7 128 32768 1 error_if_no_space` (64 KiB blocks, zeroing on), and every job's volume a thin volume over the generation's origin, an RBD device of 107.1 GiB; a 107.1 GiB root is never grown, a 160 GiB one is. Since the host's boot 10.5 hours before, the data device had written 11.4 TiB and discarded 5.35 TiB. Over 120 s, SMART's Data Units Written moved by 4.01 GB and the host wrote 4.01 GB to the drive: the drive's own counter shows no amplification of its own beyond what the host sends it.

**The pool writes twice what its guests write.** In three windows of 60 s, counting only the volumes present at both reads (in 512-byte sectors):

| Volumes wrote | Pool's data device wrote | Difference | Read from the origin |
|---|---|---|---|
| 6.62 M | 13.07 M | 6.45 M | 8.03 M |
| 62.58 M | 125.39 M | 62.81 M | 63.24 M |
| 18.20 M | 37.07 M | 18.88 M | 18.68 M |

The difference is the pool copying a block from the origin before a guest's first write to it lands. Every live volume's writes averaged exactly 8.0 sectors, 4 KiB, over its life and in every 10 s window, so no write covers a 64 KiB block; and each volume's written sectors equal its mapped ones (11.00 M written and 10.99 M mapped, for one), so a job writes about 5.4 GiB of fresh blocks to a 107 GiB root and rewrites almost nothing. The origin's ext4 has 853 of its 854 groups' inode tables zeroed, so no lazy initialisation writes them again in each job. Neither the drive nor the pool takes a Write Zeroes from this kernel (`write_zeroes_max_bytes` 0), so a block the pool zeroes costs a real write too.

**The guests' own writes.** Billet's per-job record of each guest's disk writes, summed by repository over the 24 hours to 08:12: about 33.8 TiB guest-written on the node, two thirds by one application's jobs (browser end-to-end tests, its tests and builds, 13 to 73 GiB a job) and a third by billet's own CI. More than reaches the drive, since a guest's writes include blocks it overwrites in its page cache and its cache volumes on Ceph.

**Why every write is 4 KiB**, measured on billet-testenv (kernel 7.0.0-1018-aws), 64 MiB per case into a fresh volume over an external origin:

| Writes | Size at the volume | Pool's writes / volume's |
|---|---|---|
| direct I/O, 4 KiB | 8.0 sectors | 2.00 |
| direct I/O, 64 or 128 KiB | 128 sectors | 1.00 |
| through the page cache, 4 KiB, 128 KiB or 1 MiB | 8.0 sectors | 2.00 |
| through the page cache, into a loop device with direct I/O over the volume | 127.9 sectors | 1.00 |

Firecracker opens a root without direct I/O, so its writes reach the volume as the host's writeback sends them, 4 KiB at a time, whatever size the guest asked; a Firecracker that let the guest ask for larger ones (`VIRTIO_BLK_F_SEG_MAX`, upstream firecracker#6441) would change nothing at the pool. The same 2.00 holds where the block is zeroed rather than copied: beyond the origin's end, a volume with no origin, and a snapshot of an origin held in the pool, its used blocks and its free ones alike. Only writes covering whole blocks reach 1.00.

**The fix measured**: a guest's writes replayed as Firecracker issues them, one 4 KiB write at a time through the page cache and then a flush, 256 MiB per case, straight to the volume and through a loop device with direct I/O over it (the host's CPU is the whole shared host's busy time, an upper bound):

| Pattern | Path | Size at the volume | Factor | Time | Host CPU | Peak dirty / writeback |
|---|---|---|---|---|---|---|
| sequential | volume | 8.0 sectors | 2.00 | 29.0 s | 63.4 s | 810 / 254 MiB |
| sequential | loop | 128.0 | 1.00 | 1.3 s | 11.4 s | 240 / 48 MiB |
| runs of 16 to 128 writes, one in five random | volume | 8.0 | 2.22 | 20.5 s | 51.9 s | 213 / 220 MiB |
| the same | loop | 102.8 | 1.42 | 1.8 s | 3.6 s | 219 / 24 MiB |
| random 4 KiB | volume | 8.0 | 5.22 | 28.0 s | 28.3 s | 208 / 224 MiB |
| random 4 KiB | loop | 10.3 | 5.22 | 20.1 s | 45.0 s | 225 / 1 MiB |

A job's volume writes what it maps, which is the sequential case; `node.firecracker.root_pool.direct_loops` hands each guest such a loop ([ADR-033](../decisions/adr-033-root-disks-on-a-local-thin-pool.md)'s amendment of 2026-12-08). What it does on the reference node, its factor, launch times, the host's memory and its CPU, was read in a canary on 2026-12-09, below. Two things to read apart in that canary: a root handed out as a loop is one the provider can tell its filesystem already fills (`ext4FillsDevice` asks only of a device directly under `/dev`), so such a launch skips a `resize2fs` the volume ran for nothing; and with loops each job's `io.stat` counts a root write at the loop, the volume, the pool and the drive until #1718's reader counts each stack once (measured on billet-testenv by #1718's own test, 2026-12-08).

## 2026-12-09: the reference node on `direct_loops`

Read on ubuntu-01 before and after `node.firecracker.root_pool.direct_loops: true` was converged there (billet v0.63.1; the node said its guest-disks rules are the ones it ships at 16:37:15 UTC), read-only, under the same load both times: a re-run of one application pull request's CI, with four job VMs or more. The node's udev check read 0 before and after, and with loops attached it judged each loop kept. Each window is 60 s; it counts only the volumes alive at both of its reads, in 512-byte sectors, from `/sys/class/block`; and peak Dirty and Writeback are `/proc/meminfo`'s, sampled every second (by a read-only script that diffs each live `billet-*` thin volume's `stat` and the pool data device's across the window, and counts the loops whose backing file is a `billet-*` volume; a stat it could not read is could-not-tell, never zero).

| | Volumes wrote | Pool's data device wrote | Factor | Sectors a write | Loops | Peak Dirty / Writeback | Host CPU busy |
|---|---|---|---|---|---|---|---|
| before, 16:03 | 5,105,688 | 10,294,040 | 2.02 | 8.0 | 0 | 2,018 / 494 MiB | 4.4% |
| before | 7,021,024 | 14,120,928 | 2.01 | 8.0 | 0 | 2,289 / 1,790 MiB | 3.7% |
| before | 5,457,192 | 10,877,096 | 1.99 | 8.0 | 0 | 1,324 / 304 MiB | 3.3% |
| after, 18:22 | 5,855,568 | 7,938,952 | 1.36 | 120.3 | 4 | 1,426 / 6.4 MiB | 2.8% |
| after | 2,807,408 | 2,934,512 | 1.05 | 121.1 | 4 | 623 / 5.2 MiB | 2.9% |
| after | 3,127,760 | 3,165,264 | 1.01 | 125.1 | 4 | 628 / 6.3 MiB | 2.7% |

**The pool writes what its guests write.** The factor fell from 2.0 to 1.0 once the windows held no newly launched VM's first writes, and each write to a volume grew from 4 KiB to about 60 KiB, the loop's queue merging the writeback's pages, as billet-testenv measured on 2026-12-08 above. The first after-window's 1.36 is read as VMs launched just before it provisioning their blocks, not measured apart. The drive's writes for the same work are about halved.

**Launches.** `scripts/rootpool-measure.sh -1h` (v0.63.0) the same afternoons:

| | Launches in the hour | Took p50 / p90 | Clone p50 / p90 | Grow p50 / p90 | Boot p50 / p90 | IO pressure full avg60 |
|---|---|---|---|---|---|---|
| before | 7 | 1.180 / 2.276 s | 0.257 / 1.185 s | 0.503 / 0.692 s | 0.156 / 0.178 s | 0.09 |
| after | 30 | 1.206 / 1.537 s | 0.256 / 0.479 s | 0.508 / 0.552 s | 0.167 / 0.183 s | 0.24 |

The medians are unchanged, the tails shorter. The `resize2fs` a loop's launch skips (the provider can tell its filesystem already fills it) does not show in the grow stage's timing, which stayed 0.5 s, and was not read apart; nor was a job's `io.stat`, which counts a root write at each layer of the stack until #1718's reader counts it once.

**The host's memory.** Peak Writeback fell from hundreds of MiB to about 6 MiB, since the loop's direct I/O leaves no page of a guest's write in the host's cache to write back. Peak Dirty stayed 0.6 to 1.4 GiB, so it is other writers' (the hosts' image stores, Ceph), not the guests'.

## 2026-12-08: what the host's udev made of what guests wrote

Measured on billet-testenv (systemd 255, lvm2 2.03.16, mdadm 4.3) with device-mapper devices named as billet names root volumes, each holding what a guest would write, and read only on the reference node. Without `59-billet-guest-disks.rules` ([#1719](https://github.com/billet-dev/billet/issues/1719)):

| What the guest wrote | What the host made of it |
|---|---|
| an ext4 with a UUID and label of its choosing | `/dev/disk/by-uuid/<its uuid>` and `/dev/disk/by-label/<its label>` links to its volume, and to a loop over it |
| an md superblock | an md array assembled on the host from the bare volume |
| an LVM volume group | seen by `pvs`; activated through a loop over the volume |
| an md superblock at the start of the pool's data partition (a GPT partition labelled `billet-thin-data`) | an md array assembled on the add event a boot's coldplug sends |

On the reference node at 11:05 UTC every mapped RBD device carried blkid's filesystem UUID and a `by-uuid` link, and `/etc/fstab` mounts `/boot/efi` by `/dev/disk/by-uuid/82C2-E35C`: a guest that wrote a FAT filesystem of that volume ID would hold a link of that name, which a remount, a `mount -a` or a package script's unmount and mount of `/boot/efi` would resolve. `/` is named by md's own array UUID, the kernel's `root=` is resolved in the initramfs before billet runs, and swap is a file. At 11:17 UTC the node held no md array but its own `md0`.

With the rule installed, none of them was made, and the data partition kept its `by-partlabel` link, on a change event, an add event (the boot's coldplug), a loop's attach, add and change, or a fresh guest write; `pvs` still read the volume group, which #1719's LVM filter closes.
