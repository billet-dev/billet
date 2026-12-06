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

## After

To be taken by the reference deployment once the pool carries the node's jobs, with the same script and window.
