# Starting a runner from a snapshot, through the barrier

This record measures how much sooner a GitHub Actions job starts, and how much less host memory its guest holds, when billet restores the runner's microVM from a golden rather than booting it cold. Two things are new since [Starting a runner from a snapshot](snapshot-start.md) (2026-11-14):
- **The barrier.** Every restore now passes through the uniqueness barrier ([#938](https://github.com/billet-dev/billet/issues/938), [ADR-017](../decisions/adr-017-workspaces.md)) before it is released, which the earlier record predates.
- **Real work.** The jobs include ones that build and ones that run the image's toolchains, not only one that sleeps.

It was measured on 2026-12-11, from 20:21 to 21:00 UTC, on the reference deployment's Firecracker node (`ubuntu-01`: EPYC 7763, 128 hardware threads, 499 GiB, Firecracker v1.16.1, guest kernel 6.1.155). It ran in a sandbox of its own (`internal/realsandbox`) beside the node's production guests, against the shared test cluster (`billet-testceph`), with `TestRealSnapshotStartExperiment` (`internal/provider/firecracker`) built from main at bca53b6ac, the merge of #1892. It is [#939](https://github.com/billet-dev/billet/issues/939)'s measurement.

## What this measures, and what it does not

This measures the restore-plus-barrier mechanism through billet's own Firecracker provider, against a cold boot of the same golden generation. It does **not** measure the scheduling path #1892 shipped:
- **The plane is not in it:** the control plane naming a runner golden in a launch, and the ledger reads behind that choice.
- **The network is not a fork's own:** here each fork runs on the sandbox's bridge, as the earlier record's did, not in a network namespace of its own behind its forwarders.
- **The ask is the provider's:** "billet's ask" is the provider's `Launch` or `Restore` being called, with the job's just-in-time registration minted beforehand. What the scheduler and the node do before that call is outside it, and so is the resolution of an alias image (`@verified`) that a production fork now pays: the image here is pinned.

## How it was measured

**The golden.** As in the earlier record, one guest was booted from the image generation (`ubuntu-2404-x64@g20261206032237`) to its hold and captured there. Its command is the experiment's waiter, which asks the metadata service for a registration that is not its placeholder. The guest's hold answered no barrier revision, an image from before revisions were reported, and its barrier ran as every fork's does.

**The trials.** Trials alternated a cold `Launch` and a `Restore` of that capture, one at a time, cold first, in pairs. Both arms of a pair ran the same kind of job, and the kinds cycled pair by pair, so time and load fell on both arms alike:
- **sleep:** `billet-testbed/jobs`' `queue` workflow, which sleeps 30 seconds;
- **build:** its `build` workflow, which checks the repository out, clones fzf v0.56.3, then builds and vets it with the image's Go;
- **toolset:** its `hosted-toolset` workflow, which runs most of the image's preinstalled toolchains, `actions/setup-node` and a checkout.

Each trial's job was queued on a label only it asked for. Its just-in-time runner was minted for that label by the organization's owner just before the trial took it.

**Measured at:**
- the provider's `Launch` or `Restore` being called (the ask), and when it answered;
- the host receiving the waiter's `registered`;
- the VMM's `smaps_rollup` while the runner was held there;
- the largest PSS sampled until the runner finished;
- GitHub's `started_at` for the job, joined by the runner's name, at one-second resolution.

A restore's answer includes the barrier: the fork is resumed under its own metadata, proved unique by its guest, and only then released.

**Two runs.**
- **2 vCPU and 4 GiB:** 30 trials, 15 of each arm, 5 pairs of each kind.
- **4 vCPU and 8 GiB:** 24 trials, 12 of each arm, 4 pairs of each kind.

Each run captured its own golden.

**Conditions.**
- **Load.** The node ran its production guests throughout. Its one-minute load average was 6 to 58, and is recorded on every trial.
- **Snapshot age.** Forks were restored 46 s to 17 minutes after their capture.
- **Teardown.** After each run the sandbox's namespace, chroot and tables were gone, and a read of the node's production state before and after diffed unchanged. The test pool kept only its `golden-share-lock` object, which earlier runs also left.

## Results

**2 vCPU, 4 GiB** (median, min to max; 15 trials each):

| Measure | Cold boot | Restore, barrier included |
|---|---|---|
| `Launch` / `Restore` answered | 372 ms (342 to 532) | 3,962 ms (3,232 to 4,887) |
| Registration, after the call answered | 4,802 ms (4,606 to 6,184) | 1,249 ms (1,190 to 1,623) |
| Waiter had the runner's registration, after billet was asked | 5,197 ms (5,000 to 6,538) | 5,219 ms (4,458 to 6,510) |
| GitHub started the job, after billet was asked | 8.7 s (8.2 to 10.4) | 8.8 s (7.9 to 10.6) |
| VMM's PSS while the runner was held at its registration | 652 MiB (647 to 655) | 466 MiB (463 to 473) |
| of which private dirty | 652 MiB | 233 MiB (231 to 235) |
| of which file-backed | 3 MiB | 235 MiB (235 to 241) |
| Largest PSS to the runner's end: sleep jobs | 797 MiB (794 to 799) | 648 MiB (646 to 657) |
| Largest PSS to the runner's end: build jobs | 1,309 MiB (1,301 to 1,310) | 1,182 MiB (1,154 to 1,186) |
| Largest PSS to the runner's end: toolset jobs | 1,494 MiB (1,480 to 1,500) | 1,360 MiB (1,348 to 1,370) |
| Jobs GitHub reported as succeeded | 15 of 15 | 15 of 15 |

By kind, the medians to registration were:
- **sleep:** 5,512 ms cold and 5,219 ms restored;
- **build:** 5,141 ms cold and 4,973 ms restored;
- **toolset:** 5,197 ms cold and 5,269 ms restored.

GitHub's start was within half a second of the other arm for every kind.

**The goldens.** The 2 vCPU golden booted to its hold in 9.2 s and was captured in 14.7 s, writing a 4 GiB memory file. The 4 vCPU golden took 9.3 s and 27.4 s, writing an 8 GiB file.

**4 vCPU, 8 GiB** (median, min to max; 12 trials each):

| Measure | Cold boot | Restore, barrier included |
|---|---|---|
| `Launch` / `Restore` answered | 389 ms (341 to 454) | 4,406 ms (3,768 to 5,097) |
| Registration, after the call answered | 4,815 ms (4,297 to 6,167) | 1,719 ms (1,355 to 2,068) |
| Waiter had the runner's registration, after billet was asked | 5,219 ms (4,640 to 6,582) | 6,077 ms (5,368 to 6,947) |
| GitHub started the job, after billet was asked | 8.9 s (8.0 to 10.2), 11 jobs | 9.6 s (8.7 to 10.8) |
| VMM's PSS while the runner was held at its registration | 737 MiB (734 to 755) | 490 MiB (489 to 510) |
| of which private dirty | 737 MiB | 247 MiB (246 to 251) |
| of which file-backed | 3 MiB | 245 MiB (245 to 262) |
| Largest PSS to the runner's end: sleep jobs | 883 MiB (881 to 889) | 671 MiB (668 to 672) |
| Largest PSS to the runner's end: build jobs | 1,369 MiB (1,362 to 1,379) | 1,166 MiB (1,164 to 1,193) |
| Largest PSS to the runner's end: toolset jobs | 1,565 MiB (1,562 to 1,568), 3 jobs | 1,376 MiB (1,371 to 1,378) |
| Jobs GitHub reported as succeeded | 11 of 12 | 12 of 12 |

By kind, the medians to registration were:
- **sleep:** 5,019 ms cold and 5,792 ms restored;
- **build:** 5,185 ms cold and 5,683 ms restored;
- **toolset:** 5,293 ms cold and 6,582 ms restored.

One cold trial's job never ran. Its runner registered and, holding no job, ended without error, and its job stayed queued until it was cancelled after the run. That trial is counted in every measure but GitHub's start and its job's peak memory.

## What it means

- **The barrier spends what restoring saved in time.**
  - **2 vCPU:** a restore's own answer now takes a median 3.96 s, against 0.50 s on 2026-11-14 before the barrier, and its guest a further 1.25 s to its registration, against 0.22 s. That brings a fork to its registration as late as a cold boot: 5.2 s either way at the median, and GitHub starting the job at 8.8 s against 8.7 s.
  - **4 vCPU:** the restore's answer is 4.41 s and the guest's further time 1.72 s, so a fork reaches its registration 0.86 s *later* than a cold boot (6.08 s against 5.22 s), and GitHub starts its job 0.7 s later (9.6 s against 8.9 s). A cold boot's time barely moves with the shape; a restore's grows with it, as a larger guest's memory and vCPUs are loaded and its barrier runs.
  - **Where the time goes:** it is not separated within the barrier here. The [workspace snapshots record](workspace-snapshots.md) measured the barrier alone at 2 to 3 s.
- **The restored guest still holds less host memory.**
  - At its registration a fork's VMM held 466 MiB against 652 MiB cold at 2 vCPU (29% less), and 490 MiB against 737 MiB at 4 vCPU (34% less). Only about half of it was private dirty (233 and 247 MiB); the rest was file-backed (235 and 245 MiB), presumably the snapshot's memory file, which a fork shares with every other fork of its golden on the host.
  - These forks ran one at a time, so each was charged all of its file-backed pages. Concurrent forks of one golden would share them, which this does not measure.
  - The saving narrows as a job touches more of its memory, without closing. At the largest sample it was:
    - **2 vCPU:** 149 MiB for a sleep, 127 MiB for a build and 134 MiB for the toolset;
    - **4 vCPU:** 212, 203 and 189 MiB.
- **Jobs that build run from a fork as they do cold.** Every build and toolset job a fork ran succeeded, 27 of 27 restored jobs in all. The fork's memory grew by the job's own work, as a cold guest's did.
- **So the case for `start: snapshot` today is host memory, not time.** A fork starts its job no sooner than a cold boot, and at 4 vCPU somewhat later, while it holds a third less memory at its start and keeps a lead through its job. Making restore win on time again means taking time out of the barrier, which this record gives the measure to judge.

## In production: the reference deployment's first tier

**The setup.** The shipped path (#1892) ran on the reference deployment from 2026-12-12 at about 00:08 UTC, on release v0.69.0. It covers the control plane naming a runner golden in a launch, and the node restoring it in a network namespace of its own behind its forwarders. One 2 vCPU, 8 GiB tier was set to `start: snapshot`, and its jobs are the deployment's own pull requests' CI. These figures are read from the deployment's ledger (`billet jobs show --json`), its control plane's and node's logs, and its jobs on GitHub, all read-only.

**The first golden was stranded.**
- **What happened:** it was captured at 23:20 UTC on 2026-12-11. At 23:54 the host rebooted into a newer kernel, installed two days before and booted only then. A host's fingerprint for a golden includes its running kernel, so the host's no longer matched: its ledger row read `same = 0` under its current registration. No launch was named the golden, correctly, and the tier's first 8 launches booted cold.
- **The bug:** the control plane kept that golden as the tier's current one and would never have built another. That is fixed in #1929, which builds a runner golden again once no host holding its copy can restore it.
- **The workaround:** the operator retired the golden at 01:19:50, and a new one was published by 01:22.

**After that, every launch of the tier was restored:** 13 of 13, from 01:22 to 04:30 UTC. No launch of the tier booted cold after 01:22. The control plane logged each one restored from its tier's golden. The jobs were 5 Benchmark runs, 5 lint jobs and 3 of the deployment's Android uploads, from pull requests and from its main branch alike. Every finished job succeeded; the last upload was still running when read. The Benchmark runners' root filesystem was 105 GiB with 45 GiB free, as a cold runner's was.

| Median, min to max | Cold boot, 8 launches | Restore, 13 launches |
|---|---|---|
| The node's launch call (`started a runner ... took`), the first 4 restores | 2.6 s (1.5 to 4.0) | 6.1 s (5.6 to 6.5) |
| GitHub assigned the runner, after billet's launch began | 16.9 s (14.6 to 18.4) | 12.8 s (12.0 to 16.3) |
| The job started, after billet's launch began, the first 4 restores | 50.1 s (46.1 to 51.3) | 49.7 s (46.5 to 50.5) |
| Jobs that succeeded | 8 of 8 | 12 of 12 finished, 1 still running |

**What the production numbers show:**
- **The launch call is longer.** A restore's launch call takes 2 to 4 s longer than a cold one's, the barrier measured above.
- **But the runner is assigned sooner.** GitHub assigned a restored runner about 4 s sooner at the median, two of the 13 falling within the cold range, measured from the lease's `launching`, which is stamped before the node's call, so the whole restore is inside it.
  - **A likely reason, not measured:** a cold guest on this tier still boots its kernel and sets up its caches after the node's call returns. A fork's caches are attached before its release, and its image's files are in the memory its golden captured. The experiment above ends at the waiter's registration, before the runner starts, and its cold arm attached no caches, so it could not see this.
- **The job's start says nothing of the runner:** it was the same in both arms. In every launch the tier's two jobs from one push started at the same moment to the millisecond, whatever their runners did, so that measure belongs to the workflow, not to how its runner started.

**The caveats:**
- **The samples are small and not interleaved.** The cold launches ran from 00:11 to 01:11 and the restores from 01:22 to 04:30, and the first cold pair was the first work after the host's reboot.
- **No PSS was read in production.** The ledger's memory measure is the VM cgroup's `memory.peak`, which includes page cache, among it the golden's snapshot file a restore reads. It is not comparable to the PSS above, and it does not confirm or refute the memory saving.

## What it does not establish

- **The shipped scheduling path** is not in the experiment's numbers: the plane's choice of golden, a fork's own network namespace and forwarders, and an alias image's resolution. Its first production jobs, above, are that measure, on a small sample.
- **Concurrency.** Forks ran one at a time; how concurrent forks share the golden's file-backed pages, and what that saves on a busy host, is unmeasured here.
- **The barrier's parts.** The restore's answer is measured whole; the share of the barrier, the clock exchange and the release within it is not separated.
- **One host and two shapes,** beside a production load (one-minute load average 6 to 58), with goldens at most 17 minutes old. The runs' raw lines, logs and production reads were kept off the repository, with the session that ran them.

## The barrier's steps, as the guest timed them (#1910)

On 2026-12-12, on the reference host, six restores of a runner fork from a golden built from v0.71.0's guest image (`guest-20261212-141527`, barrier revision 14, 2 vCPU and 1 GiB), three runs of `TestRealFirecrackerForksRunnersIntoNamespacesOfTheirOwn` in the realsandbox against the shared test cluster, each said its barrier's steps on its node's `restored a fork` line (`guest_steps`). In milliseconds, as medians with their range:

| Step | Median | Range |
|---|---|---|
| reseed | 1 | 1–4 |
| judge | 3 | 2–4 |
| identity | 568 | 312–1606 |
| restart | 2008 | 1946–7258 |
| sweep | 78 | 73–112 |
| reprove | 109 | 107–120 |
| finish | 39 | 26–40 |
| the host's barrier | 2913 | 2707–8847 |

Restart is the barrier: about 2 s of 2.9 s in five restores of six, and 7.3 s in one. Identity is second, and its spread is an RSA host key's: on billet-testenv (OpenSSH 9.6p1, one CPU, twenty runs each) `ssh-keygen` takes 255–1357 ms (median 481) for RSA against 4 ms for ECDSA and Ed25519. The guest did not time restart per unit, so barrier revision 15 times restart per unit and identity per part (`guest_parts`, #1986).

