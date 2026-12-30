# Troubleshooting

The failure mode of this system is a job that queues rather than an error. Start with `billet check` and `billet status`, both of which work against a live deployment.

## A job sits in the queue

| Symptom | Cause | Fix |
|---|---|---|
| `billet check` says `units    FAIL /etc/systemd/system/billet-node.service is -rw-rw-rw-, writable by every account` ([#2023](https://github.com/billet-dev/billet/issues/2023)) | a host-upgrade rollback by a billet from before [#2011](https://github.com/billet-dev/billet/issues/2011) turned a masked unit (a link to `/dev/null`) into an empty root-owned file at 0666, which any local account can write and systemd loads at the next daemon-reload. Anything world-writable in `/etc/systemd/system` fails the check, whoever owns it and wherever a link there leads, the directory itself and a drop-in directory included; one in another unit directory is a `WARN`; an upgrade's probe and a rollback's validation (`BILLET_MAINTENANCE=1`) report it without failing | if it was a mask (an empty file), remove it and run `systemctl mask` for the unit again; otherwise read it for anything you did not write, then `chmod o-w` it |
| `billet status` shows the tier at `0 available` | billet advertises nothing for it; another tier's reservation holds the capacity, or no live node can serve it | reduce a tier, raise the ceiling, or check the node is registered and live |
| the label matches nothing | `runs-on` must equal a tier's scale-set name exactly: its `runs_on`, or its label when it has none (`billet check` lists both) | fix the label or the tier |
| the runner group grants no repository | a group with selected visibility and an empty repository list routes nothing and reports nothing; `billet check` refuses it, and a REST `PATCH` that sets visibility without re-sending repository ids clears the list | grant the repository in the group |
| the workflow is not on the group's allowlist | the allowlist includes the ref, so `…/ci.yml@refs/heads/main` does not match a run on another branch | add the exact workflow identity |
| `billet server` refuses to start: `a scale set billet created and no tier declares would take jobs a declared tier answers to` | billet created a scale set under that name earlier, in another runner group of the same target, on a repository of an organization target, or on the organization of a repository target, and no tier declares it any more; GitHub can give the tier's jobs to it, and nothing polls it, so they would wait there | run the `billet teardown` the message names, then start again |
| jobs stay queued while their tier has room and nothing is logged for it | read the tier's last `telling GitHub how many jobs this tier can run` line, which the server logs at its first poll and whenever the number or its `reason=` changes. A reason that begins `its ceiling` means billet is asking for work; if `billet_listener_poll_seconds_count` also goes on rising for the tier, GitHub is answering and has assigned nothing. That was seen for 13 minutes after a restart on 2026-12-25, with GitHub's status page showing no incident ([#2629](https://github.com/billet-dev/billet/issues/2629)). Any other reason says why billet asks for nothing new, whatever the number: a seal, a drain, an admission state it could not read, or `billet server --dry-run`. The line's `github_last_said_` counts are from GitHub's last message, which can be old | where billet is asking, wait; that time GitHub assigned them as a push queued more jobs on the tier. Otherwise end what the reason names |
| old queued runs pile up | a backlog of runs that were never assignable keeps new dispatches queued | cancel them and dispatch fresh |
| the tier lists codebuild and names a `site` | a sited tier is confined to hosts at that site and a CodeBuild node declares none, so the tier advertises 0 with everything healthy | config load now refuses this; remove the `site` |
| a job aimed at a stopped host waits minutes | a node that died is forgotten only by silence, about four and a half minutes; a node that stopped cleanly withdraws at once | wait, or stop nodes cleanly |
| jobs on several tiers wait with room free, and the plane logs `assigned a request with no escrow to back it; keeping it for its tier's turn` | the line's `reason=` says which refused it. With `held_by=`, under `fair` that tier, which competes with them (a shared host, the deployment ceiling it is waiting for, or one target's share), has waited longer and holds the line until its shape fits (which it begins to do after 90 seconds, or at once where the two are of weighted targets, its own launches are what it waits for, or a read failed); `billet status` prints `behind <tier>` beneath their waiting line. If it also prints NO ADMISSION PROGRESS PUBLISHED beneath that tier, its listener has published no progress for over three minutes: either a single launch has outlasted that, or it has stalled (on 2026-09-23 a dead connection to GitHub, 18 minutes), and other tiers buy past it until it progresses. Without `held_by=`, the allocator had no room, and the reason names the limit | wait for the longest waiter's shape to fit, or raise the limit the reason names; if the waiter's listener is stalled, look for `request failed` and `connection timed out` in the server log for its target |
| one job stays queued for good while its tier advertises capacity and waits for nothing, and the server log says `GitHub has stopped offering a job` | billet's launch for it started nothing, GitHub cancelled the unrun assignment twice, and it has not offered the job again (measured 2026-11-20). The control plane asks GitHub about every launch that started nothing 15 minutes after it, through the App's `actions: read`, and logs this line, with the run's URL, only when GitHub still has the job queued with no runner, the tier was unsealed, advertising and waiting for nothing, and the tier has been assigned nothing for the run since that is, or may yet turn out to be, a job of that name; each launch is decided once, and one nobody could ask about within a day is dropped | cancel the run and re-run its failed jobs; a re-run of the queued job alone is refused while the run is in progress. A tier with `retry.stranded: true` has billet do this itself, once per run and only while nothing of the run is running; a recovery it could not finish after cancelling is logged as an ERROR, `billet cancelled a run to recover a job GitHub stopped offering, and could not re-run it`. To be told rather than read the log, an alert rule with `on.stranded` sends a notice when billet decides it ([Alerts](alerts.md)) |
| GitHub cancels and requeues every five minutes on CodeBuild | the fleet is `ACTIVE` with no Mac behind it (`INSUFFICIENT_CAPACITY`), or a build is queued behind the fleet's capacity | `billet check --provider codebuild`; warm a new fleet with one build; keep `macos_vm_limit` at the fleet's capacity |

## The control plane will not start, or restarts forever

| Symptom | Cause | Fix |
|---|---|---|
| a bare `404 Not Found` on `/access_tokens`, restarting on failure | the App is uninstalled from the organization or repository, or `installation_id` is left over from a reinstall; every token billet mints is scoped to an installation | `billet check` says so, per target when there are several; reinstall the App and correct that target's `installation_id` |
| `tiers[N].target is required` at load | the config declares several targets and a tier names none | set `target` on every tier; with one target it defaults |
| `trust: trusted` (or `runner_group`, `workflows`, `intercept`) refused under a repository target | a repository has no runner groups, so no trusted pool can exist there | make the tier untrusted on a backend that admits it, or serve an organization target instead |
| a node's trusted-runner-group check is refused naming wire version 21 | the node predates version 21 and the plane serves several targets, so an untargeted request cannot say which owner's group it means | upgrade the node; a one-target plane answers an older node as before |
| on a deployment with several targets, a runner of a tier the config no longer declares cannot be removed or recovered (`names GitHub target ""`) | the runner was minted by a billet older than the one that records each runner's owner, so the plane resolves its credential through the tier catalogue, and a removed tier names no target. A runner minted since is removed and recovered on the owner it was registered on, whatever the catalogue says | declare the tier again, on the organization or repository that minted the runner, until its runners are gone, or, once the organization or repository it was registered on no longer lists the runner and its container or VM has ended, release the quarantined lease with `billet leases release --force` ([Before you force a release](#before-you-force-a-release)) |
| a runner cannot be removed or recovered because it `was registered on GitHub target "…", which this control plane has no credential for` | the target the runner was minted on was removed from the config, so its App's credential is gone, and billet never removes a runner through another owner's App | declare the target again (its App and key) until its runners are gone, or, once the organization or repository it was registered on no longer lists the runner and its container or VM has ended, release the quarantined lease with `billet leases release --force` ([Before you force a release](#before-you-force-a-release)) |
| a runner cannot be removed or recovered because its owner is one that `2 of this control plane's targets serve` | two targets name the same GitHub owner and the runner's tier is gone, so nothing says whose credential removes it | declare the tier again on the target that minted it, or give the owner one target |
| `another billet process is this deployment's controller` | a second control plane on the same deployment; on PostgreSQL, another host holds the claim | stop one, or set `server.controllers: active-passive` on both if a standby was intended |
| `this process is no longer this deployment's controller` | the controller's database session ended and a successor claimed; the old one refuses its next write and exits without destroying anything | expected under a partition or failover; the successor re-adopts the jobs |
| `migrations are append-only and must never be edited` | a migration's statement bytes differ from what this deployment recorded; a checkout with `core.autocrlf` rewriting line endings, or an edited migration | never edit a migration; restore the file byte-for-byte |
| the schema is newer than this binary | an operator command from a newer billet migrated a stopped ledger | upgrade the server binary too |
| the state directory is on NFS or EFS | SQLite's write-ahead log is unsafe there; billet reads the setting back and refuses | put `server.state_dir` on local storage |
| the identity directory disagrees with the ledger | the ledger records which deployment it belongs to | use the matching `identity_dir`, or restore the whole unit |
| the control plane waits for its own message session after a crash | GitHub will not hand a session to a successor; it expires the abandoned one | nothing; queued jobs are not lost while it waits |
| `GitHub opened a message session for this tier that cannot be polled` | GitHub's broker answered the open with a session that has no message queue URL or no token for it; measured within the 03:00 UTC hour on five days of November 2026 | nothing: billet closes it and opens another after 10 s, doubling to at most a minute, so the tier is back within a minute of GitHub's own recovery; queued jobs are not lost while it waits |

## A node will not register

| Symptom | Cause | Fix |
|---|---|---|
| `json: unknown field "min_version"` | the node is newer than the control plane; the wire's strict decoder rejects it before any version check | upgrade the server first |
| the node's protocol range does not overlap the plane's | one side is too old | upgrade the older side; `billet status` shows each host's version |
| a TLS failure that names no cause | `server.node_tls_hosts` does not name the address the node dials, including the one it dials the bootstrap port by | list every name and address in `node_tls_hosts` |
| the node claims a site the plane never declared | a typo would otherwise become a place of its own with an always-empty cache | declare the site or fix the name |
| an enrollment sits pending forever | nobody ran `billet nodes approve`, or the fingerprint did not match | compare the fingerprint the node printed with `billet nodes pending` |
| enrollment fails against a plane with no `bootstrap_listen` | its absence is a refusal | set `server.bootstrap_listen`, or issue a certificate with `billet ca issue` |
| a node that shares a name with another | two hosts under one name are one host to the plane | give each host its own name |
| `node.tls` against a loopback server | a loopback wire has no certificates | remove `node.tls` |

## Launches fail

| Symptom | Cause | Fix |
|---|---|---|
| `exec: "tart": executable file not found in $PATH` on a Mac | a launch agent does not inherit your shell's `PATH` | `billet local up` writes the agents with the right `PATH`; do not install them by hand |
| `SecKeyCreateRandomKey_ios failed` or `Interaction is not allowed with the Security Server` | Virtualization.framework needs an unlocked login keychain and a headless session leaves it locked | automatic login, and one first login through Screen Sharing |
| `billet check` fails on `untrusted_isolation` | softnet carries no setuid-root grant, or the grant was reset by `brew upgrade` | run the exact `chown` and `chmod` `billet check` prints, in that order |
| jobs on an untrusted tart tier cannot clone | softnet blocks the guest's DHCP resolver; billet configures a public resolver and proves resolution, and this is the symptom when that mechanism is stopped | check `node.tart.untrusted_dns`; the launch should have refused rather than started |
| a launch fails with `the isolated guest reported no address of its own` | macOS gave the guest no address. Its DHCP keeps leases in `/var/db/dhcpd_leases` and has about 253 addresses in its one /24, so a Mac that starts many guests within one lease time can run out | count the leases there; a shorter lease time frees them sooner |
| a launch fails with `the isolated guest could not resolve github.com` | the guest had an address, and none of `node.tart.untrusted_dns` answered it within 30 seconds. The same line says its default route, the resolvers it asked, and whether it reached port 53 over TCP | where TCP was reached, something drops UDP port 53; where nothing was, the guest has no way out |
| a launch is refused because the image is not present | a Mac never pulls inside a launch | `billet images pull` first |
| a firecracker guest is missing from the inventory after a Firecracker upgrade | the jailer names its chroot after the resolved binary; billet enumerates every directory a jailer built in, so this should not happen, and if it does it frees capacity for a running guest | do not retarget the symlink under a running node without a drain |
| `@verified` refuses to boot | nothing has passed verification, or the verified generation's snapshot is gone | `billet images verify`, then `billet images list` |
| `Must not run interactively with sudo` reported as a successful CodeBuild build | the runner refuses to run as root and exits zero | billet's buildspec sets `RUNNER_ALLOW_RUNASROOT=1`; a custom buildspec must too |
| `ValidationException` from Parameter Store at staging | a standard parameter caps at 4096 characters and a JIT config exceeds it | billet asks for Intelligent-Tiering; a policy that forbids it breaks every launch |
| `command-missing` in the node log | the tier's `command` does not exist in the guest | fix the tier's command; billet does not retry it, because a retry burns the node's slot for ten minutes |

## A job stalls

| Symptom | Cause | Fix |
|---|---|---|
| a step is slow where it was fast, and nothing in its log or in `unanswered` names a cause | the guest's connections were answered, but late: a resolver slow to answer, or an uplink shaped until the guest's SYN went again | `billet jobs show <lease>`: its `slow` line names every destination whose first reply came after more than 1 s, the slowest first, and the table's `slowest reply` column says how late; the node's resolver is `172.31.1.1` (port 53) on the reference layout, and a remote address is the uplink or the far end. `not timed` is a node or control plane older than the times, or a gap in the node's reading of the tracker |
| `npm`, `pnpm` or `pnpm/setup` times out reaching `registry.npmjs.org` on some jobs and not their siblings | each job fetches the registry itself, so a stall on the site's way out fails every job that meets it; `billet check` says `NO NPM CACHE` after the tiers | the npm cache is on for every firecracker Linux tier unless it writes `cache.npm.enabled: false` ([ADR-020](../reference/decisions/adr-020-npm-registry-interception.md)); remove that line, or run the tier on firecracker: on a node with `node.cache`, a package one job fetched is then served from the node, and the node retries once a fetch that gets no answer |
| a step waits minutes where it took seconds, or until its timeout, and its log names nothing it was waiting for | the guest sent on connections nothing answered: a SYN with no reply, or a datagram, a DNS query among them, that drew none | on a firecracker node with `node.monitoring.flows`, `billet jobs show <lease>`: its `unanswered` line names every destination with a connection that got nothing back, the most first, even one too small for the table; a resolver at the node's address is the job's DNS, and an address outside the site is the job's own traffic. `not counted` is a node, or a control plane, older than the count, or a connection tracker that kept no packet counts, and says nothing either way |

### A job's machine is paused

billet never pauses a job. If somebody paused its machine through its backend, the node keeps the machine and its capacity, across a restart too, and a drain of the host waits for it, unless `node.max_custody` is set: a machine the node took up after a restart is ended once that time has passed, paused or not. Once a node holds a paused Firecracker machine after a restart its log says `a job's machine is paused, and billet did not pause it`, with the lease and the machine's name. One of these ends it:

- **Resume it**, and the job goes on if GitHub still counts its runner as connected. On Firecracker, on its host as root, with the name from the log and your `node.firecracker.chroot_base`: `curl --unix-socket /srv/jailer/firecracker/<name>/root/run/firecracker.socket -X PATCH http://localhost/vm -H 'Content-Type: application/json' -d '{"state":"Resumed"}'`. In Docker: `docker unpause <name>`.
- **Give it up**: cancel the workflow run on GitHub. Once GitHub says the job is over, billet ends the machine and gives its capacity back.

A machine that is paused because its node stopped in the middle of starting it never ran the job, and the node removes it by itself.

## Capacity that does not come back

| Symptom | Cause | Fix |
|---|---|---|
| `billet leases held` shows a lease in `quarantine` | its holder stopped heartbeating while something was running behind it; the capacity stays charged until the host reports | it resolves once the host's node is back and reports, or its job ends there. For a host that is never coming back, `billet leases release --force`, only once the machine that ran the job has ended ([Before you force a release](#before-you-force-a-release)) |
| during or shortly after an upgrade, a second restart or a lost connection of a host's node, `billet leases held` shows a running job's lease in `quarantine` | the node was away for longer than a lease lives, 90 seconds, and nobody else renews the lease of a job it had taken over; the job runs on and its capacity stays charged. Stopping `billet server` no longer waits for such a job; `billet drain` still does | nothing while the host is connected: its node takes the job over again and renews the lease. If the lease is still in `quarantine` after the job has ended, look at the host |
| after an upgrade, `billet leases held` shows a finished job's lease in `quarantine` | the version before recorded the job's completion without its lease, so the new control plane has no lease to end for it | nothing: the capacity comes back by itself once the lease's host reports that its machine is gone |
| a lease in `teardown` for minutes on EC2 | `TerminateInstances` returns when the request is accepted, not when the machine stops | wait. For one that stays, look in AWS: once its instance shows as terminated, `billet leases release --force` gives the capacity back without stopping the node |
| a lease in `custody` with a live holder | compute billet adopted after a restart, or an ambiguous launch | its job may still be running: let it finish. Once its container or VM has ended and the lease is still held, `billet leases release --force`, which goes through the holder and ends no machine ([Before you force a release](#before-you-force-a-release)) |
| `billet drain --wait` never proves clear | a host is off, decommissioned by force, or on a protocol too old to be asked | `billet nodes decommission`, or `--without-compute-proof`, which prints a different conclusion |
| a CodeBuild registration path shows as unswept | a node registered before wire version 18, or changed its path | upgrade the node; remove the old path's parameters by hand |

### Before you force a release

**First check that the machine that ran the job has ended.** `billet leases release <lease> --force` gives the job's capacity back on your word alone and ends no machine. If the job is still running, a second job can be started in the same room, and the node ends the first one when it next finds it without a lease, in the middle of its work. If that node never returns, a cloud machine simply runs on.

**If the host is up or coming back, do not force.** Start its node and let it settle the lease: it knows what still runs there. Leave the lease held through a repair, an upgrade or a reboot.

Force only when you can say one of these:

- **Docker, Firecracker or Tart: the host is gone for good.** It was scrapped or reinstalled, or its own instance is terminated. A host that only stopped answering is not gone.
- **EC2: the job's instance shows as terminated.** The job runs beside the host and can outlive it, so losing the host proves nothing. The instance's `Name` tag is `billet-<lease>`.
- **CodeBuild: the job's build has ended.** It can outlive the host too. Its environment has `BILLET_INSTANCE_NAME` set to `billet-<lease>`; if several builds have that, every one of them has ended.
- **The host is up, but its node cannot settle the lease**, as when nobody can remove the runner from GitHub any more: you found that very container or VM, `billet-<lease>`, and removed it yourself. An EC2 instance that is only stopped can start again: terminate it.

**An empty list proves nothing**, nor does an error or a command that does not answer: the machine may still be starting, or you may be looking in the wrong place. `billet leases` names the node, and `billet jobs show <lease>` the backend, if it was recorded. If you cannot tell, leave the lease held. Held capacity comes back later; a job that was ended does not.

What the command does depends on the lease's state in `billet leases`:

- **`quarantine`:** the capacity is given back at once, even if the host is up.
- **`custody` or `teardown`:** the command only asks the node process that holds the lease. That process takes the runner off GitHub and gives the capacity back, without ending the machine. If it is gone, the lease becomes `quarantine` within a few minutes: check again that the machine has ended, then run the command again.

### A host that stopped answering

A host can stop answering and still look alive: its Docker hangs, say, while its node process goes on renewing leases, so the control plane never drops it. A tier waiting for that host launches nothing until it answers.

- **Signs:** jobs queue for one tier while others run, `billet status` shows that tier's advertisement as minutes old, and the control plane logs `could not retire an idle pool member; its capacity stays held` again and again, with an `error` that says a command to the host timed out. The same line with an error from GitHub is not this.
- **Not always a fault:** a healthy host busy ending many jobs at once can also be slow to answer. Look at its node's log first; if it is still finishing work, leave it.

**If the host is stuck, stop its node.** The jobs it runs go on. Not while an upgrade, a converge or an uninstall of that host is running, or while `/run/billet-node-drain` exists: those stop the node themselves, and may need its jobs to end first. What to run depends on `node.stop` in the host's `billet.yaml`, so read it first. These are for Linux, as root on that host.

**With `drain`, the default, and always so for Docker:**

```bash
systemctl stop --no-block billet-node
sleep 60
systemctl kill -s TERM --kill-whom=main billet-node
sleep 10
systemctl is-active billet-node
```

The first signal alone waits for every running job, and the node counts as present all that time. The second ends the wait, and the node logs `They are LEFT RUNNING`. It also cancels a launch still under way, which the minute between them lets finish. The last command should say `inactive`; if it says `deactivating`, wait and ask again.

**With `handoff`, for Firecracker, EC2 and CodeBuild:**

```bash
systemctl stop --no-block billet-node
sleep 60
systemctl is-active billet-node
```

One signal is normally enough: the node leaves its jobs running, logs `handing over to the next node process`, and exits once any launch it had begun is finished. If it still says `deactivating`, read the node's log: it may be finishing a launch, or waiting for its jobs because it could not tell the control plane it was leaving. `systemctl kill -s TERM --kill-whom=main billet-node` ends either wait. It cancels such a launch and leaves the running jobs running. Wait for `inactive` before you go on.

**Then repair what was stuck** and run `systemctl start billet-node`. The node adopts the jobs still running and clears up after any that finished while it was away. Do not force its leases meanwhile, whatever their state: its jobs are still running.

Both blocks were run as printed on 2026-12-27, each on a Docker host with a frozen Docker and a job running on GitHub: the node was `inactive` at the end of the block, the job went on, and it ended green after the repair. Docker takes only `drain`, so the `handoff` run used a test build that allows it there. Neither was tried on a stuck Firecracker host, and no steps have been tried for a Mac, whose node is a launch agent.

## Something looks wrong in the cache

| Symptom | Cause | Fix |
|---|---|---|
| every job runs cold at a site | the store's publication failed; on AWS the first real publication was refused by AWS for parameters a fake accepted | `billet check`; the node log names the store error |
| `billet check` refuses the Ceph cluster | it would clone the old way (`require-min-compat-client` below mimic, or `rbd_default_clone_format` set to 1 on either pool) | `ceph osd set-require-min-compat-client mimic`; remove the pool-level override `billet check` names |
| BuildKit `type=gha` fails with `x509: certificate signed by unknown authority` | a `docker-container` builder carries its own trust store the interception CA cannot reach | opt in with `url_v2=${{ env.BILLET_ACTIONS_CACHE_URL }}` and `network=host` |
| the Ceph cache pool fills with `cache-v-*` images, or the node warns `ceph: remove cache volume … context deadline exceeded` | a node before this release deleted each discarded cache volume with `rbd rm` under a 15-second bound, which a large volume outlasted, leaving it half-removed (listed by `rbd ls`, `rbd info` answers `(2) No such file or directory`) | upgrade the node: discards now go to the pool's trash, and the node's sweep deletes them and finishes every half-removed `cache-v-*` or `cache-g-*` image named more than an hour ago and seen that way on sweeps at least fifteen minutes apart, one at a time under a 30-minute bound; by hand, `rbd rm --id billet <pool>/<name>` finishes one |
| the node's sweep says ``the trash entry … is "<deployment>"'s discard, not this deployment's, so it is left to that deployment's purge``, or that nothing is purged this pass because the discard registry could not be read | since #1518 each discard records its deployment, by the image's id, on the cache pool's `.discards` image before the move to the trash, and a node's purge deletes only its own deployment's discards and those recorded by nobody; another deployment shares the pool (a real test on a shared host, or a deployment restored beside its old one), or the registry could not be read, or went missing after this node recorded in it, and a pass then deletes nothing rather than take another's | nothing, for another deployment's entry: its own nodes purge it; for the registry, check the pool and `rbd image-meta list --id billet <pool>/.discards`. **Recorded by nobody keeps today's behaviour until every node runs this release:** a discard from before it, or by a node of an older billet, carries no record, and any deployment's purge deletes it, as every purge did before; a record goes once its image is proved gone from the pool and the trash |
| after that upgrade the cache pool still lists many old `cache-v-*` images, and `rbd info` opens them | the same interrupted `rbd rm` was killed before it reached the image's header, so the image is intact and the half-removed finisher leaves it | on a Ceph node, `billet cache orphans` lists every intact writable volume nothing needs and the reason each other image is kept; `billet cache orphans --reclaim` moves them to the trash for the node's purge, at most `--limit` (200) per run, oldest first. Only a volume named at least `--older-than` ago (six days by default, never under 24 hours), named by no cache session on that node and no cache index record, with no snapshot, no mapping on that host, no watcher and no recent publication qualifies; a generation is never touched, and an image rbd could not answer for is kept and the command exits 1. The node's own eviction moves such volumes on the same proof every six hours, at most 1,000 a pass, so the command clears a backlog sooner and says why a volume is kept; a volume eviction could not judge is named in its `could not evict expired cache generations` warning |
| `rbd device list` on a node shows `cache-v-*` mappings no running job uses, or `billet check` names cache volumes held by no job | a mapping outlived the session that made it; on the reference node eight such mappings dated from the 2026-10-03 incident in which its kernel client was blocklisted (how each was left is not established) and survived ten days of restarts. A mapped volume is also never evicted | nothing: the node's eviction pass (at start and every six hours) unmaps, without force, every mapping of a writable cache volume named more than six hours ago that no cache session on that node names, once two of its passes an hour or more apart have found it so (so within about twelve hours of a start) and only when the volume records that node as the one that mapped it (a volume from a release before this one records none, and another node identity's on the same host records its own) or is already in the pool's trash, and logs `unmapped cache volumes the kernel still mapped`. One the kernel holds open is kept and named in the `kept kernel mappings` warning; find what holds it before unmapping it by hand. `billet_node_rbd_mappings{state="unaccounted"}` counts them |
| cache steps fall back to GitHub | the kill switch blocks the scope, the node listener is down, or the request shape is one billet does not serve | `billet cache enable`; a fallback never fails the job |

**Jobs run cold on one host, and `billet status` says its breaker is open.** Its site's store stopped answering, so its jobs stopped asking ([When a store stops answering](build-caches.md#when-a-store-stops-answering)). `journalctl -u billet-node | grep "site's store"` says when and what it was last asked. It comes back by itself once the store answers a probe, so what to look at is the store: `ceph -s`, and the cache pool's PGs. `billet jobs show` records such a job's caches as `bypassed`.

## A retirement or retained-node converge refuses

The refusal names the boundary it could not prove and the input or operation to fix. Follow that diagnosis before retrying the [retirement procedure](upgrades.md#when-a-controller-retires); removing the journal, closure status or guard marker discards recovery evidence and does not authorize ordinary work.

| Symptom | Cause | Fix |
|---|---|---|
| the node endpoint names the retiring controller | retirement cannot preserve a node that still dials the controller being removed | converge the endpoint move to the survivor first with retirement disabled, then establish matching receipt, registration and installed configuration; the failover assertion covers a DNS name, a shared address and an address held by neither controller, and records only that you assert it survives this controller's removal |
| survivor outside this play, no longer active, or missing a settled guard | earlier-play facts, a failed/unreachable host or an unsettled preparation cannot authorize the request | include both controllers in the same play and host limit, resolve the survivor's failure, and prepare both under the same holder with settled pointer-free guards |
| `billet_config still contains server on a retired host` | removing the flag beside frozen controller inventory could request recommissioning | keep `billet_server_retire: true` while that inventory contains `server`, or supply explicitly serverless configuration before removing the flag |
| `planned path traverses protected resource` or `recursive operation contains a protected resource` | a proposed path crosses controller state, archive, retirement/upgrade metadata or controller unit sources, or a recursive operation includes them | move the node destination outside the named protected path or narrow the operation; a symlink or a later `..` does not erase traversal, even through missing parents |
| an effect or unit-replacement refusal names a relationship, property or source | a node operation could affect protected controller resources, or the proposed node unit changes execution semantics the current manager graph cannot prove | remove the named unsupported relationship or redirection, or restore the supported installed definition; a stopped unit or familiar target name alone grants no permission |
| `EnvironmentFile observation or validation refused` | the installed node environment is unreadable, changed, or outside the supported path/content grammar | check the [retained environment grammar](upgrades.md#retained-node-environment-files), file readability and optionality; the role preserves the installed operand and does not repair its contents |
| `settled-entry-node-*` | activity is transitional, a process or job remains, observations are unknown, or loaded and installed unit definitions disagree | resolve the named process, job or unit condition and retry; quiet inactive/failed entry is allowed only with its complete proof and is not a drain certificate |
| settled closing refuses after node work | the current active-node, registration, path or controller-inertness proof failed | fix the reported condition and converge again; historical done/settled records and an earlier receipt do not certify this pass succeeded |
| `A retained-node host cannot run this role's binary transaction` | the converge selected a binary change on a retained host | use the [supported retained-host upgrade paths](upgrades.md#upgrading-a-retained-node), then converge with an unchanged binary |

The operation walker judges every path component, including symlink targets and hypothetical missing parents, before dependent mutation. An unreadable component, changed observation or exhausted symlink bound is could-not-tell, never an absent resource. Retained work cannot recreate the original controller identity, rewrite its units or timers, repair its metadata or recursively change their ancestors. A refusal preserves that boundary and names what the next converge needs corrected.

## Where to look

- `billet check --config <path>`: every precondition billet can test, including the GitHub credential.
- `billet status`: admission, controller, capacity, tiers, nodes, protocol versions, cost peak, unproven hosts.
- `billet leases held|quarantined|failures`: what is holding capacity and why.
- `billet local status`: what the service manager actually has loaded on this host.
- `billet host-upgrade --status` and `/var/lib/billet/upgrades/`: what an upgrade transaction is holding.
- `sudo billet rollout status`, on the control plane's host: where each host has got to, what it proved, and what holds the control plane's own upgrade back.
