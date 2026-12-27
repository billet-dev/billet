# Managed browser backends

What three ways of running an application's browser session without a KVM host of the operator's own did, measured for #1031 on 2026-12-05 in us-west-2: AWS Lambda MicroVMs, ECS on Fargate, and billet's own Firecracker on a nested-virtualisation EC2 host (#1030, cited rather than measured again). The decision it supports is [ADR-057](../decisions/adr-057-managed-browser-backend.md). Where a fact is AWS's documentation rather than something measured, it says so.

## How it was measured

In the development account, every resource named `woei282-*` and tagged `billet-session=woei282`, each recorded as it was made and deleted within the run, by 00:25 UTC on 2026-12-06 (the log is at the end).

- **The session.** One container image for both managed services, built on billet's shared Linux test host: Ubuntu 24.04, Google Chrome 158.0.8127.107 (Google's stable package for amd64, the build #1030 measured), Xvfb, the `billet-browser` account, and a probe that serves billet's own browser engine (`guestbrowser.NewEngine` and `ServeOn`, as `TestRealLiveViewOnAPhone` does) on loopback behind a WebSocket bridge, one engine port to a connection. Nothing of it is committed; it is the measurement's harness, and it is not ADR-057's design: in a MicroVM the engine was already listening when its image was captured, and the probe wrote the fork's proofs (the marker and Chrome's hardened path) in the `/run` hook without proving the reseed first, as only a disposable measurement may; in a Fargate task it wrote them at its start.
- **The node.** A `t4g.small` in the account's default VPC, standing where a node would, with no credential but its instance role's. For each session it called the backend's API through billet's own signer, reached the engine through the backend's own path (a MicroVM's HTTPS endpoint with a token it minted; a Fargate task's private address), started Chrome learning the guest's fields (`guestbrowser.StartLearning`), connected CDP through the engine's proxy, loaded `https://example.com/`, and asked for the session's end, timing each step from the API call.
- **The gateway.** The same instance ran a throwaway CONNECT proxy admitting `example.com`, `checkip.amazonaws.com` and `google.com` by exact name, resolving names itself and refusing every address that is not public, with an Elastic IP: the egress a lock-down needs.

## What each backend did

| | Lambda MicroVMs | ECS on Fargate | Firecracker on nested EC2 (#1030) |
|---|---|---|---|
| Chrome's sandbox, with no `--no-sandbox` | **runs**: `chrome://sandbox` through billet's engine said *Namespace*, PID and network namespaces, Seccomp-BPF, "adequately sandboxed", with the default capabilities and with `ALL` | **does not run**: both layer-1 paths fail (*Failed to move to new namespace … Operation not permitted*); Chrome runs only with `--no-sandbox` | runs, as on metal |
| Launch to a usable CDP endpoint, p50 / p95 | 4.65 s / 4.85 s (2 GB, n=30; the engine already running in the snapshot, no proof of a fork waited for) | never: Chrome cannot start; the task alone reached RUNNING at 33.3 s / 41.5 s (n=10) | 7.06 to 7.43 s (n=5, m8id.4xlarge; the restore, the barrier's proof and Chrome's start included) |
| Proof the compute is gone | TERMINATED 1.21 s after the call (p50, n=30) | STOPPED 26.7 s after the call (p50, n=10) | the VMM's cgroup, as on metal |
| Cost of a session-hour | from $0.037 at the 0.5 GB baseline, use above the baseline billed as used | $0.099 (2 vCPU, 4 GB) | the host's, shared |
| Cost of an idle hour | none; a suspended spare pays storage | a running task's | the whole host's |

## Lambda MicroVMs

### A session's start

Each size is the image's baseline; a MicroVM may burst to four times it (AWS's documentation), and the guest sees the burst (measured): a 2 GB baseline's guest has 4 CPUs and 8 GB, and Chrome reports those as `hardwareConcurrency` and `deviceMemory`.

| Baseline | Sessions | RUNNING | Engine reachable | Chrome started | CDP usable, p50 / p95 | Page loaded, p50 / p95 | Identity learned |
|---|---|---|---|---|---|---|---|
| 0.5 GB, 0.25 vCPU, default capabilities | 10 | 1.38 s | 1.45 s | 5.16 s | 5.21 s / 5.43 s | 5.47 s / 5.72 s | 1 CPU, 2 GB |
| 1 GB, 0.5 vCPU | 30 | 1.42 s | 1.52 s | 4.72 s | 4.77 s / 5.33 s | 4.96 s / 5.57 s | 2 CPUs, 4 GB |
| 2 GB, 1 vCPU | 30 | 1.42 s | 1.51 s | 4.58 s | 4.65 s / 4.85 s | 4.81 s / 5.05 s | 4 CPUs, 8 GB |
| 4 GB, 2 vCPU | 10 | 1.46 s | 1.53 s | 4.61 s | 4.66 s / 8.45 s | 4.81 s / 8.67 s | 8 CPUs, 16 GB |
| 2 GB, default capabilities | 5 | 1.38 s | 1.45 s | 4.65 s | 4.70 s / 11.90 s | 4.86 s / 12.21 s | 4 CPUs, 8 GB |
| 2 GB, a suspended spare resumed | 10 | 0.49 s | 0.57 s | 2.94 s | 2.96 s / 3.30 s | 3.09 s / 3.41 s | 4 CPUs, 8 GB |
| 2 GB, five started at once | 5 | 1.42 s | 1.49 s | 4.65 s | 4.68 s / 4.89 s | 4.79 s / 4.99 s | 4 CPUs, 8 GB |

Every figure runs from the node's `RunMicrovm` call, which answered in 0.13 s (p50), or, for a spare, from its `ResumeMicrovm` call (0.04 s). The 1, 2 and 4 GB images were built with `ALL`; the 0.5 GB image (named `woei282-all-05g` before its build left `ALL` out) and the row that says so were built with the default capabilities. Three images' first session after their build was slower than the rest, which makes the p95 above 6 s: CDP at 13.39 s (2 GB, default capabilities), 13.51 s (1 GB, its p95 unaffected) and 10.88 s (4 GB); the first sessions of the 2 GB `ALL` image's version 4.0 and of the 0.5 GB one, also each the first after its build, were not (4.58 s, and 5.47 s, the 0.5 GB image's slowest). The identity was the same in every session of an image: the fonts' digest, the renderer (`ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero) (0x0000C0DE)), SwiftShader driver)`) and the burst's CPUs and memory. The one image version whose snapshots were listed had one for Ice Lake and one for Sapphire Rapids; which a session landed on was not recorded.

**Chrome's first start in a restored MicroVM took about 30 s until the image prefetched it.** A MicroVM resumes from its image's snapshot, and the pages Chrome touches are fetched as they are first used: with an image whose build only waited for the engine to listen, billet's engine gave up waiting for the browser's first answer after its 30 s bound in the sessions whose start was kept. In one MicroVM, four launches of Chrome by hand took 30,954 ms, then 426 ms with the same profile, 285 ms with a fresh one on a tmpfs and 385 ms with a fresh one on the root disk: the cost was the first use, not the profile's writes (a synchronous 4 KiB write to the root disk took 3.2 ms). An image's `/validate` hook runs, as AWS documents it, after the build completes, on a new MicroVM started from the image just built, and Lambda prefetches what it touches for every later run (the same page also says the build's hooks run before the snapshot is taken); with the hook starting the engine's browser once and stopping it, the start fell to the figures above. The first session after an image had not run for more than an hour was slow again: 11.55 s to CDP, and the next session 5.77 s.

**Without `ALL`, Chrome's sandbox runs.** The default capabilities ran the sandbox as `ALL` did; whether they let the guest read the kernel's records, one candidate for ADR-057's proof of a fork, was not measured. With `ALL` the guest has every capability and no seccomp filter; Chrome's setuid helper, forced by `--disable-namespace-sandbox` in Chrome run by hand, still failed there (*setuid sandbox: failed to move to new namespaces*), and the user-namespace path is what runs.

### A heavy retail page at each size

The smallest size that does an application's work, not only a live view: each session loaded a retailer's home page through Lambda's own egress, timed from `Page.navigate` to its load event, and the guest's memory was read afterwards.

| Baseline | `www.amazon.com` | `www.target.com` | `MemAvailable` after Target's page, of `MemTotal` |
|---|---|---|---|
| 0.5 GB (bursts to 1 vCPU, 2 GB) | 2.78, 2.87, 3.64 s | 14.00, 15.39, 17.81 s | 1.10 of 1.94 GiB |
| 1 GB (to 2 vCPU, 4 GB) | 1.69, 2.79, 4.04 s | 8.28, 8.40, 9.57 s | 2.84 of 3.91 GiB |
| 2 GB (to 4 vCPU, 8 GB) | 2.23, 2.37 s | 6.98, 9.08 s | 6.68 of 7.84 GiB |

Memory was never short; the heavy page is bound by the CPU a size bursts to. At 0.5 GB the page that runs the most script took 1.83 times as long as at 1 GB (by the medians), and 1 GB was within a second or two of 2 GB: 1 GB is the smallest size that loads it usably.

### What a session can reach, and where its identity comes from

- **No AWS credentials.** With no execution role, there is no task-credentials endpoint (169.254.170.2: no route), and the metadata service at 169.254.169.254 is the VMM's own (it asks for an `X-metadata-token`, as Firecracker's MMDS does), holding `placement/` and `tags/` and no credentials.
- **The snapshot's identity.** Every MicroVM read (five) had the same `boot_id`, and one machine id per image version. The kernel has a VMGenID device and logged `random: crng reseeded due to virtual machine fork` twice in each of the four whose log was read (at 11.85 to 11.86 s and 34.37 to 34.58 s of its uptime), and 32 bytes of `getrandom` read in the `/run` hook differed in each. The identifiers userspace keeps are the snapshot's, and a session must make its own before anything uses them. A line's presence proves nothing by itself, since a session's MicroVM inherits the lines before its capture.
- **Its network without a VPC connector.** In the two MicroVMs read with Lambda's managed `INTERNET_EGRESS` connector, outbound TCP reached the internet from an address that changed per MicroVM; UDP to 1.1.1.1:443 and DNS to 8.8.8.8 got no answer; names resolved through a resolver of Lambda's (169.254.53.53 is the address the MicroVM without DNS failed to reach; that it is this one is inferred). An address that is the deployment's own needs a VPC egress connector.

### Locking a session's egress down

With a VPC egress connector whose security group may reach only the gateway's port, two MicroVMs at once, each asked by the probe's own HTTP client:

| What | Answer |
|---|---|
| TCP to 1.1.1.1:443, UDP to 1.1.1.1:443, DNS to 8.8.8.8 | no answer, each |
| `checkip.amazonaws.com` through the gateway | the gateway's Elastic IP, from both |
| `example.com` through the gateway | loaded |
| `www.wikipedia.org` through the gateway | refused by the gateway (unlisted) |
| The VPC's resolver (172.31.0.2: a UDP query answered, a TCP connect accepted), 169.254.169.253, and Lambda's own resolver | **answered**: a security group does not govern the VPC's resolver, so DNS stays a channel out |
| The address the two reached the gateway from | the same, 172.31.39.153; later sessions on the same connector came from 172.31.24.125 as well. A connector's interfaces are shared, so the gateway cannot tell one session from another by its source |

The DNS channel closes when the connector is in a VPC whose DNS support is off: there, with the same rules, no resolver answered (169.254.169.253 and Lambda's resolver, which forwards to the VPC's; the probe also asked 172.31.0.2, the default VPC's resolver, which is not routed there, and did not ask that VPC's own base address plus two, 10.231.0.2), direct egress still got nothing, and `checkip` through that VPC's gateway (a `t4g.nano` resolving through public DNS of its own) showed its address. `example.com` through it answered 403: the gateway's own lookup of the name timed out at 5 s (its log: `resolve=lookup example.com: i/o timeout`), and it refused rather than guess.

**Chrome's own policies, behind the gateway** (in the default VPC, DNS on). A session given Chrome's managed policies through its run (a proxy of the gateway's address, `URLBlocklist` of everything with `URLAllowlist` of the three listed hosts and the engine's loopback page, `QuicAllowed` false, `WebRtcIPHandling` `disable_non_proxied_udp`, `EncryptedClientHelloEnabled` false, downloads and extensions refused) started its browser, answered CDP at 5.00 s and loaded `example.com` in Chrome through the gateway at 5.19 s. With `DeveloperToolsAvailability` set to 2 as well, the engine's start failed in both runs that had it: it could not read the identity from its own verification page, which it reads over the browser's DevTools pipe; one of the two had no URL lists, so it is that policy, not the lists. Meanwhile the gateway refused what Chrome asks of Google on its own (`accounts.google.com`, `clients2.google.com`, `optimizationguide-pa.googleapis.com`), none of it listed.

A run's request must also be allowed `lambda:PassNetworkConnector` on the connectors it names: without it `RunMicrovm` was refused 403, the refusal naming the managed `INTERNET_EGRESS` connector; the run had named it, beside `HTTP_INGRESS`, as the driver named it in every run without a VPC connector. AWS's own least-privilege example omits the permission.

### Reaching the engine through the endpoint

- **Every request carries a port-scoped token** minted by `lambda:CreateMicrovmAuthToken`, which AWS documents Lambda as removing before it forwards. A WebSocket through the endpoint was carried as WebSockets are.
- **An idle connection is closed at 60 s.** A WebSocket that carried nothing ended at exactly one minute (EOF, no close frame); one carrying a message every ten seconds was still open when the test let it go, 52 minutes later. A CDP connection whose client sent nothing during a minute-long live view was closed under it, while the view's own connection, carrying frames, was not.
- **Connections are counted.** The account's service quotas list 8 concurrent connections to a 1-vCPU MicroVM and 16 to a 2-vCPU one; none was read for a smaller one, and the limit was not reached.
- **Bandwidth.** Through one endpoint, from the node, a 16 MiB body went up in 0.80 s, a 256 MiB one in 29.6 s (9.1 MB/s), and 64 MiB came down at 8.0 MB/s, on a 2 GB baseline: faster than the 2 MB/s a vCPU AWS documents, with its burst allowance of 10 MB a vCPU, would allow; why was not found. No smaller size was measured.
- **The live view.** A page animating at 30 frames a second streamed 31 frames a second, about 260 KB/s, for a minute, at every size from 1 GB up, and 28.5 to 28.9 at 0.5 GB (236 to 239 KB/s). Text typed through the view's input port was in the page's field, read back over CDP, at a p50 of 3.9 to 16.5 ms and a p95 of 16 to 24 ms in each of nine sessions, twenty characters each: three at 0.5 GB, three at 1 GB, one at 2 GB and two at 4 GB. So the smallest baseline Lambda offers runs a live view.

### Warm spares, concurrency, and the session's end

- **A suspended spare**, run, suspended once its engine listened, and resumed at the claim, ran its first session's browser 1.7 s sooner than a cold one (CDP at 2.96 s p50, n=10, in the table above).
- **Five sessions started at once** took as long as one (4.68 s p50).
- **The end.** `TerminateMicrovm` answered in 0.08 s, the MicroVM was TERMINATED 1.21 s after it was asked (p50, n=30), and its record was still returned, TERMINATED with its `terminatedAt` and `stateReason` `Success.`, more than two and a half hours later. `/dev/shm` in the container was 64 MiB in the one MicroVM it was read in.
- **What is logged.** CloudTrail's event history held `GetMicrovm` and `GetNetworkConnector` calls, and none of `RunMicrovm`, `CreateMicrovmAuthToken`, `SuspendMicrovm` or `TerminateMicrovm` from the same hours (read in the session; the listing was not kept).
- **Image builds.** Builds were not timed. The first four images were created at 19:58 UTC and every one was CREATED when next polled, at about 20:11; the large image's 8 GB version was created at 23:10:56 and SUCCESSFUL when next polled, at about 23:47.

## ECS on Fargate

A task at 2 vCPU and 4 GB, and at 0.5 vCPU and 1 GB, Linux on x86, platform 1.4, in the default VPC with a public address so it could pull its image:

| | |
|---|---|
| The task's kernel | 6.1.190, 2 vCPUs, Docker's default capabilities (`CapEff 00000000a80425fb`), seccomp in filter mode |
| Chrome's sandbox | refused: *Failed to move to new namespace: PID namespaces supported, Network namespace supported, but failed: errno = Operation not permitted*, through the user-namespace path and through the setuid helper alike; `--no-sandbox` runs, which billet never does |
| RunTask to RUNNING, p50 / p95 | 33.3 s / 41.5 s at 2 vCPU (n=10, 26.9 to 43.0 s); 30.2 s / 33.1 s at 0.5 vCPU (n=5) |
| StopTask to STOPPED, p50 | 26.7 s (n=10) |
| What the task reaches | everything: 1.1.1.1:443, UDP, the VPC's resolver, and the task-credentials endpoint at 169.254.170.2 (asked without a credential's id, it answered `NoIdInRequest`; the task had no task role) |

Since Chrome cannot start with its sandbox, the warm-task and SOCI variants were not measured: no start time changes that.

## Cost

us-west-2 on-demand prices from AWS's price list, read 2026-12-05:

| | Price |
|---|---|
| Lambda MicroVM, x86 | $0.0000326557 a vCPU-second and $0.0000043235 a GB-second: $0.0372 an hour at 0.5 GB, $0.0743 at 1 GB, $0.1487 at 2 GB, $0.2974 at 4 GB, at baseline; use above the baseline billed while used, which was not measured |
| Lambda MicroVM, arm64 | $0.0000276944 a vCPU-second and $0.0000036667 a GB-second (not measured) |
| Lambda MicroVM snapshots | $0.0001111111 a GB-hour stored ($0.08 a GB-month), $0.0037977138 a GB written at a suspend, $0.0015467699 a GB read at a resume |
| Fargate, x86 | $0.04048 a vCPU-hour and $0.004445 a GB-hour: $0.0987 an hour at 2 vCPU and 4 GB |
| EC2 | t4g.nano $0.0042, t4g.small $0.0168, m8i.large $0.10584, m8id.xlarge $0.26104, m8id.4xlarge $1.04416 an hour |
| A public IPv4 address | $0.005 an hour |
| A NAT gateway | $0.045 an hour and $0.045 a GB (not used) |
| Network Firewall | $0.395 an endpoint-hour and $0.065 a GB (not used) |

## The MicroVM hooks, measured for #1583

Measured on 2026-12-07 and 2026-12-08 in the same account and region, for what ADR-057 left owed before the build chooses how a session's hooks prove a fork. The probe was a static binary of its own on Amazon Linux 2023 (`FROM public.ecr.aws/amazonlinux/amazonlinux:2023`, base image `al2023-1` 4.2) with every hook enabled (`/ready`, `/validate`, `/run`, `/suspend`, `/resume`, `/terminate`), which wrote a journal at each hook (the clock, the uptime, the boot id, 16 bytes of `getrandom`, the kernel's log since its last look, the capabilities, and what a process of uid 65534 could open) to a file read back through the endpoint and to its standard output, which Lambda sends to the image's log group. Two images at a 2 GB baseline, x86_64: one with the default capabilities (five versions), one with `ALL` (three). 22 MicroVMs ran, each for a few minutes. The guest's kernel was `6.1.189-236.400.amzn2023.x86_64.microvm`, its command line carrying `modules_disabled=1`.

- **A fork signal without privilege: `/dev/sysgenid`.** The container holds Amazon's system generation ID device, mode `cr--r--r--` (the ACPI table also lists `VMGENCTR`). A read without blocking answers nothing (EAGAIN); its page, mapped read-only, holds a 32-bit counter, which root and uid 65534 alike read under the default capabilities. It read 1 at the capture (`/ready`) and 2 at `/run` in every restore, on both CPU generations' snapshots (n=4): a restore adds exactly one, and it has by the time Lambda calls `/run`.
- **The kernel's log under the default capabilities: not reachable.** The container has no `/dev/kmsg` and no `/dev/vmclock0`, though the kernel has both (VMClock as misc device 10:124, ACPI `AMZNC10C`, its page's magic `VCLK`); `mknod` of either succeeds (`CAP_MKNOD` is in the default set) and its open is refused (`operation not permitted`, the device cgroup).
- **The kernel's log under `ALL`: one reseed a restore.** `/dev/kmsg` is readable, by uid 65534 too (`dmesg_restrict` is 0). Every MicroVM's log holds the lineage's reseed at 11.856680 s of uptime, inherited, the same in each; and each restore adds exactly one record newer than `/ready`'s look, `random: crng reseeded due to virtual machine fork`, before `/run` (at 23.82 to 24.24 s of uptime, a different time in each of four MicroVMs of one snapshot), beside a `drop_caches` that Lambda's own process writes. `/dev/vmclock0` is refused to uid 65534 (`permission denied`).
- **Every restore draws differently.** Six restores of one snapshot each read 16 different bytes from `getrandom` at `/run`, which a restore without a reseed would have repeated.
- **A resume is not a fork.** Resumed after a suspend, a MicroVM's `/dev/sysgenid` still read 2 (n=4), and its log added no reseed, only Lambda's `drop_caches` (n=4, `ALL`). Nothing a guest can read tells a resume from no resume.
- **Lambda waits for `/suspend` before its capture.** A `/suspend` that answered after 20 s took the MicroVM to SUSPENDED in 20.6 s, and what it wrote at its end was there after the resume; an ordinary one took 0.50 to 0.53 s, and a resume 0.50 to 0.71 s to RUNNING. A `/suspend` answering 500 terminated the MicroVM (`Suspend lifecycle hook returned HTTP status 500`), and its resume was refused.
- **`/validate` is a restore of the sessions' capture, and leaves nothing in it.** Its MicroVMs carried the same boot ids as the sessions' snapshots, ran after `/ready` (at 33 s of uptime against 23 s), and were never called `/run` (their log shows no `/run`); a file and a process `/validate` left were in no session (n=10).
- **Two CPU generations, two captures.** A version's MicroVMs landed on two snapshots (`Intel(R) Xeon(R) Processor` and `… @ 2.90GHz`), each with a boot id of its own; the boot ids were the same across this image's versions and the base image's lineage, so a boot id names a capture of the base, never a session.
- **The endpoint reaches the guest's loopback.** A token minted for a port reached a listener bound to `127.0.0.1` on that port, as well as one bound to every address; a token for one port asking another was refused, 403 `Access to port denied`.
- **An unprivileged user namespace makes a network namespace**, under the default capabilities.
- **The capabilities.** Default: `CapEff` `00000000a80425fb`, `NoNewPrivs` 1, `Seccomp` 0 (no filter). `ALL`: `000001ffffffffff`, `NoNewPrivs` 1, `Seccomp` 0. Loading a module answered `function not implemented` under both: this kernel loads none.
- **The clock.** At `/run`, and after a resume, the guest's wall clock was within 91 to 105 ms of the node's, read through the endpoint, so the network's delay included; its uptime did not count the time since the capture, nor the time suspended.
- **An idle policy longer than the run.** A run naming `maxIdleDurationSeconds` 28,800 with `maximumDurationInSeconds` 900 was accepted and ran.

**What this decides, and what it leaves.** The proof of a fork under the default capabilities is `/dev/sysgenid`'s count, read before the session is released; under `ALL`, the kernel's reseed record corroborates it. Whether the counter changes before or after the generator's reseed cannot be seen from inside a guest under the default capabilities; under `ALL` the reseed is logged before `/run`. Since a resume adds nothing a guest can read, a resumed spare cannot prove a fork of its own, and ADR-057's warm spares are off (its amendment of 2026-12-08). The engine's start inside `/run`, the build's.

## billet's own image, measured before its provider (#1031's build)

Measured on 2026-12-12 in the development AWS account, us-west-2, before the provider was built, for what the image's design (ADR-057, amended 2026-12-12) left to a real MicroVM. The image was billet's own build context (`internal/microvmimage`, the code artifact `microvmimage.Context` writes), Amazon Linux 2023 with Google's current stable Chrome (159.0.8154.58), built with `ALL` at a 1 GB minimum, its billet the merged agent and validation plus one probe-only log line of the session's limits, never committed. Its hooks gave `/validate` 600 s and `/run` 60 s.

- **`/run`'s timeout is at most 60 s.** `CreateMicrovmImage` refused `runTimeoutInSeconds` 120: *must have value less than or equal to 60*. The agent's `/run` (its proof and its session's start) is held within it.
- **The image's own check passed in Lambda's builder.** `billet guest microvm check`, the build's last step (Chrome's path taken, Chrome, Xvfb and the fonts proved root's alone), took 0.1 s there.
- **A validation's MicroVM is a fork of the capture.** Both validation MicroVMs Lambda ran proved their fork from `/ready`'s look (the counter one past it, the kernel's reseed since) and started and stopped the image's Chrome through the engine, at 03:20:37 and 03:20:41 UTC, under a second each from start to stop; ADR-057's first branch, Chrome started once at `/validate`, stands.
- **A 1 GB baseline's guest reads four times it.** `/proc/meminfo` said `MemTotal: 4100448 kB` (MemAvailable 3,777,084 kB at the agent's start), and the session's limits came to 3,594,878,976 bytes for the launches beside the engine's 256 MiB.
- **`/run` proved its fork and started its session in seconds.** Four MicroVMs of the image ran with a run payload made by hand; each was RUNNING within about 5 s of its run's call, and through the endpoint its bridge answered `/billet/bridge` with its own refusal of a request that is not a WebSocket upgrade (400), and `/` with 404, which Lambda sends a guest only once `/run` has answered 200.
- **A run's own output reached no log.** With `--logging` naming the image's log group and an execution role that may write to it, nothing a run wrote reached CloudWatch; the image's build and its validation's did, once its build role could write them.
- **An image's last version is deleted with the image.** `DeleteMicrovmImageVersion` refused it: *This is the last version. Please delete the entire image*.

## Client tokens, listing and the end of a run, measured before its provider (#1031's build)

Measured 2026-12-12 between 06:45 and 06:46 UTC in `us-west-2`, with the aws CLI from the development Mac, against one image of Amazon Linux 2023 that ran `sleep infinity` with no hooks, at a 1 GB minimum; ten MicroVMs, each with a 600 s maximum and an idle policy that never suspends, and none of them with a connector. n=1 for each answer unless said.

| Asked | Answered |
|---|---|
| A run's client token asked again after its answer | the same MicroVM, answered with the first answer's state (`PENDING`) |
| The same token asked twice at once | one answer of the MicroVM, and `ConflictException`: "MicroVM creation in progress for this clientToken" |
| The same token with another maximum (900 s for 600 s) | `ValidationException`: "The provided clientToken was used with different request parameters" |
| The same token asked about 30 s after its MicroVM was `TERMINATED` | the old MicroVM's id with the cached `PENDING`, and no new MicroVM (Get: `TERMINATED`) |
| `ListMicrovms` by image and version, and Get, right after a run's answer | listed about 0.6 s after the answer, and read about 0.9 s after (6 of 6) |
| Get after `TerminateMicrovm` | `TERMINATING` at 0.89 to 0.96 s and `TERMINATED` at 1.61 to 1.77 s (n=8); the listing then said `TERMINATED` |
| A run naming no connector | accepted, and ran |

So a lost answer is asked again with the same token, a run's state is read only with Get and never from a run's answer, and a run that ended is followed by one of a new token. Not measured: how long a token is remembered past about 30 s, and whether the same token with another payload alone is refused.

## Images, measured before their reclaim (#1031's build)

Measured 2026-12-12 between 13:52 and 14:46 UTC in `us-west-2`, with the aws CLI and billet's own client from the development Mac. Four images were used, each Amazon Linux 2023 running `sleep infinity`, or one whose Dockerfile fails, at a 1 GB minimum, plus one MicroVM. The CLI's answers, the account and tags replaced, are in `internal/awsmicrovm/testdata/images/`.

| Asked | Answered |
|---|---|
| An image's create asked again under its token, the same request, while its version builds | `ConflictException`: "The request conflicts with the current state of the resource" |
| The same, with other tags | `ConflictException` |
| The same, after its version built | `ConflictException`, never the first answer |
| A create of a name already held, under a new token | `ConflictException` |
| `GetMicrovmImage` naming an image by its name | `ValidationException`: "Invalid ARN format"; by its ARN, the image |
| A create naming a build role that does not exist | accepted (`CREATING`); its version `FAILED`, the image `CREATE_FAILED` |
| A build whose Dockerfile fails | the version `FAILED`, the image `CREATE_FAILED`, `latestFailedImageVersion` 1.0 |
| An image's every first version (four images) | 1.0 |
| A building image's version 1.0, read by its ARN | `IN_PROGRESS` while the image read `CREATING` |
| A version's read | its `codeArtifact`'s URI, base image, build role and description beside its state; the URI as it was sent, for a key of one segment (`ok.zip`; billet's keys have three, not measured) |
| An image deleted | `DELETING` within a second, then `ResourceNotFoundException` by 61 s, image and version alike; never `DELETED` |
| An image deleted while its version builds | `ValidationException`: "Cannot delete MicroVM image in its current state"; the build went on, built about 160 s later |
| An image deleted while a MicroVM of it runs | `ValidationException`: "Cannot delete microvm image with running microvms"; the MicroVM, the image and the version unchanged |
| `ListMicrovms` by image and version, right after a run's answer | the new MicroVM, listed at once (`PENDING`) |
| `ListMicrovmImages`' name filter | a substring, case-sensitive (`i-a` matched `woei282-i-a`; `WOEI282-I` matched nothing) |
| `GetMicrovmImage`'s version fields and tags | strings, and the image's own tags as a map, no `aws:` tag among them |
| An image created naming no egress connector | its version names AWS's `INTERNET_EGRESS` connector |

So an image's name is its identity: a create's lost answer is recovered from the image its name holds, read by its ARN, never from its token. billet's client names an image by its ARN, every colon escaped, and its signer encodes such a path once more for every service but S3, as botocore does. Lambda itself refuses to delete an image while it builds or while a MicroVM runs from it. billet's own client, built with those changes, listed and read the probe's images and their versions. The probe's own first run waited past its builds, its waits matching no state; it was stopped and resumed from the images it had made, and nothing more was made.

## The egress connector's proof, measured before it was built (#1031's build)

Measured 2026-12-12 between 16:42 and 16:48 UTC in `us-west-2`, with the aws CLI (its `--debug` log keeping each answer as sent) from the development Mac, in a VPC made for it with DNS support off, two subnets, a session group whose one egress rule was TCP 3128 to a /32, a group left at its default egress with a rule naming the first group, and one VPC egress connector in both subnets with the first group. The answers are kept, with the account and every resource id replaced, under `internal/awsmicrovm/testdata/connectors` and `internal/provider/ec2/testdata/network`.

| Asked | Answered |
|---|---|
| A connector's create, until it settled | `PENDING` for about four minutes, then `ACTIVE` |
| `GetNetworkConnector` (lambda-core) | at `https://lambda.<region>.amazonaws.com/2026-04-04/network-connectors/<the ARN, one escaped segment>`, signed for `lambda`, as a MicroVM's call is |
| The same, unqualified | `Arn`, `LatestVersion` and `LatestVersionArn` (the ARN and `:1`), `State`, and `Configuration` holding `VpcEgressConfiguration` alone, with its `SubnetIds`, `SecurityGroupIds` and `NetworkProtocol` `IPv4`; no `Version`, though the API reference documents one |
| The same, by a version's qualified ARN | `Version` and `VersionArn`, no `LatestVersion` |
| A connector that does not exist | 404, the type `ResourceNotFoundException` in the `x-amzn-ErrorType` header, as a MicroVM's refusal |
| `DescribeVpcAttribute` `enableDnsSupport` | `false` for the connector's VPC, `true` for the account's default VPC |
| `DescribeSecurityGroups`, the session group | one egress rule: `tcp` 3128 to 3128, one `cidrIp` the /32, no group or prefix list |
| The same, the group left at its default | its default (`-1`, no ports, `0.0.0.0/0`) beside a `tcp` 3128 rule naming the other group, by group id with the account |
| The connector deleted | `ResourceNotFoundException` at once, its interfaces gone from the VPC by the next look; the tagging API listed it for between one and twenty minutes more |

So the provider proves the connector before each session's run is recorded (`proveConnector`): it learns the latest version from the unqualified read, then reads that version by its qualified ARN and proves its own configuration, `ACTIVE`, its subnets in one VPC, that VPC's DNS support off, and its groups' egress, taken together, TCP to the gateway's own /32 (or /128) and port and nothing else, never a group or a prefix list; the run names that version's qualified ARN, and a run recorded but not yet sent proves it again before it is. A read that fails refuses the run as could-not-tell, never as a proof. The proof is each run's at its start; a group changed while a session runs is not seen until the next run. Whether a run takes a version's qualified ARN, and whether a grant on the unqualified ARN passes it, was not asked; the backend's real test asks both, and the node's grant passes the versions too.

## billet's own stack against Lambda, measured with its real test (#1031's build)

Measured 2026-12-12 between 18:17 and 19:07 UTC in `us-west-2`: `TestRealLambdaMicroVMRunsASessionHeldToItsHosts` (`internal/e2e`, the real plane, wire and node, the lambda-microvm provider built by `app.NewProvider`) on a t4g.small in a VPC made for it with DNS support off, beside `billet gateway serve` running as an account of its own, the node's instance role holding exactly the grant `awspolicy` generates (in its account-wide mode, since the test mints its deployment's identity as it starts), the build role exactly `--build-role`'s, one VPC egress connector whose group let out TCP to the host's /32 and port alone. Where a run of it needed what billet does not yet do, the deviation was the test's alone, never committed, and is said below. Refusals were read from CloudTrail, since billet's client quotes none of AWS's text.

| Asked | Answered |
|---|---|
| A golden image's create under the generated grant, its tagging granted on `billet-*` images | 403: CloudTrail named `lambda:TagResource` on resource `*`, a create's dependent tagging asked on no image's ARN; granted on `*` under the same conditions, it was taken |
| The same create, naming no egress connector | 403: CloudTrail named `lambda:PassNetworkConnector` on Lambda's `INTERNET_EGRESS` connector, refused by the grant's explicit deny |
| The same create, naming the deployment's egress connector | taken; its version `FAILED`, "An unknown error occurred.", and no build log written, the build role allowed to write one |
| The same code artifact and hooks, its image naming no connector, under the operator's own session | `SUCCESSFUL`, its Dockerfile run whole and its log written. Inferred, not measured: a build's network is its image's egress connector's, and through the gateway's connector it has none; the two builds also differed in their principal (the node's role, the operator's session) and in DNS (the connector's VPC has none) |
| `GetMicrovm` of a session's MicroVM | its endpoint a label of 28 lower-case letters and digits under `lambda-microvm.us-west-2.on.aws` (a UUID on 2026-12-05), which billet's client then refused as an answer not Lambda's |
| A session from a golden built with Lambda's egress (both deviations: the test's binary naming no connector on its image, and its node role without the deny), its run naming the connector | the MicroVM ran, proved its fork, joined its bridge, was registered at the gateway and answered CDP from Chrome; a listed host answered `net::ERR_CONNECTION_RESET`, and an unlisted one was not reached, which says nothing of the list where nothing was reached |
| The gateway's port, captured on its host through those runs, the run naming the connector's version or the connector itself | no packet: the session's connections never reached the gateway, though both groups admitted them |
| A session's MicroVM's own output | none in CloudWatch; an image's build and its `/validate` hook write a log group of the image's name, a run nothing |
| The connector's network interfaces | two, type `lambda`, made by its operator role at the connector's create, in the session subnets with the session group, shown by their ids and not by a listing filtered by the VPC or the subnets |
| The connector deleted | its interfaces gone 39 s later, then the group, subnets and VPC deletable |

So a golden's image cannot be built by the node: through the deployment's connector its build reaches nothing, and the node's grant refuses Lambda's own egress, which the build needs; images are to be created by a principal of their own that may pass `INTERNET_EGRESS` and runs nothing, the node keeping its deny. billet's client now holds a MicroVM's endpoint to one DNS label under `lambda-microvm` in its region, and the grant tags on `*`. Why a session's connections never reached the gateway was not known then ([the next run's](#billets-own-stack-against-lambda-its-session-reaching-the-gateway-1031s-build) own log said: the engine's account could not search `/run/billet`): the image's `/validate` log shows the engine's relay closing a connection for want of its forwarder (`why=absent`), which a session's would answer as a reset, and a session's MicroVM shows nothing of its own.

## billet's own stack against Lambda, its session reaching the gateway (#1031's build)

Measured 2026-12-13 between 06:43 and 08:52 UTC in `us-west-2`, as the stage before it was: `TestRealLambdaMicroVMRunsASessionHeldToItsHosts` on a t4g.small in a VPC made for it with DNS support off, beside `billet gateway serve` running as an account of its own. The node's instance role held exactly the grant `awspolicy` generates, the image builder exactly `--image-builder-role`'s (trusting the node's role by its ARN alone), and the build role exactly `--build-role`'s. One VPC egress connector's group let out TCP to the host's /32 and port alone. The binaries were main's with #1984 and #2021 merged, the last run's with #2035's change too; no deviation was the test's. Packets at the gateway's port were counted by an iptables rule on its host.

| Asked | Answered |
|---|---|
| A golden image's create, as the image builder under its grant | taken: CloudTrail named the caller `assumed-role/<builder>/billet-image-builder`, with no error; the image built and the test went on |
| A session's run from that image, which was built on Lambda's own egress, the run naming the deployment's connector | run, the node's grant still denying `INTERNET_EGRESS`: a run is not asked to pass its image's build's egress |
| A node registered 2 minutes after the connector's create | `PENDING`, not `ACTIVE`: the node ran no browser session, and the session's start was refused for want of a host enforcing its list (the run's setup, not billet's, waited too little) |
| The session, its golden built again, the connector `ACTIVE` | it ran and answered CDP; its listed host answered `net::ERR_CONNECTION_RESET`, and nothing reached the gateway's port |
| The session's own log, read from its bridge (#2021) | `the relay could not reach the forwarder, so a connection was closed why=denied` |
| Why the engine's account was denied its forwarder's socket | the agent's `/run` made its state with `MkdirAll("/run/billet/agent", 0o700)`, which made `/run/billet` 0700 before the session laid out `/run/billet/egress`; reproduced offline once the root test's stand-in made its state the agent's way |
| The same, with the agent's state made under parents of 0755 and the session's way to its forwarder proved (#2035) | passed in 227 s: the listed host loaded through the gateway, an unlisted one refused there (`a name the session's rule does not admit`), the session released on AWS's `TERMINATED`; 194 packets (49,536 bytes) reached the gateway's port, and the session's log held only `a browser started` |

So a golden's image is created by a principal of its own, a session's run names the deployment's connector without passing its image's build's egress, and its forwarder reaches the gateway. That such a session reaches nothing but through the connector was measured by the probe below.

## A session's direct egress, probed (#1031's build)

Measured 2026-12-13 between 09:40 and 09:53 UTC in `us-west-2`, in a deployment made as the run above was (DNS support off, the sessions' group letting out TCP to the gateway's /32 and port alone, the connector `ACTIVE` before anything ran on it), to settle what that run inferred: whether a session whose image was built on Lambda's own egress, its run naming the deployment's connector, reaches anything but through it. The node, the gateway and the test were main's at c5103882e, unmodified; the golden's own billet alone carried a probe, never committed, that once the session's forwarder served dialled every target below at once from the MicroVM's own network namespace (the one its connector serves; the session's address there was 169.254.0.2) and wrote each answer to the session's log, which the test read from its bridge.

| Asked, directly from the session's MicroVM | Answered |
|---|---|
| TCP to `1.1.1.1:443` and `8.8.8.8:443` | no answer: each dial timed out at 5 s |
| A DNS query over UDP to `8.8.8.8`, `1.1.1.1`, `169.254.169.253` and the VPC's base address plus two (`10.235.0.2`) | no answer from any, each read timing out at 4 s |
| TCP to the gateway host's port 22, which the sessions' group does not let out | no answer: timed out at 5 s |
| TCP to the gateway's port 3128, the control | connected |

The test itself passed as the run above did (226.98 s: its listed host loaded through the gateway, an unlisted one refused there, the session released on AWS's `TERMINATED`). So a session reaches nothing but the gateway, its image built on Lambda's egress or not: the last condition the kind's refusal in a configuration waited on.



## Lambda MicroVMs for billet's builds (#1031's question 9, now #1564)

- **Docker runs in one**, with `additionalOsCapabilities: ALL`: dockerd started once `iptables` was there, `hello-world` ran in 1.7 s with its pull, and a `--privileged` container had every capability. dockerd could not enable the cgroup controllers for its containers (`cgroup.subtree_control` is absent), so a job's containers would have no CPU or memory limits of their own.
- **An image the size of billet's guest image builds at an 8 GB baseline or more.** A build writing 56.6 GB of random data, chosen as about the size of billet's guest image, on a 4 GB baseline (64 GB of disk, as AWS documents the size) wrote it in 139 s and failed exporting it: *no space left on device*. A second version of the same image, at an 8 GB baseline (128 GB of disk, documented), built within 36 minutes (created at 23:10:56 UTC, SUCCESSFUL when polled at about 23:47), 18 of them exporting the layer. Two MicroVMs of it were RUNNING 2.25 and 2.36 s after the call and their engines reachable 0.07 s later; both then failed Chrome's start at the engine's 30 s bound, since that image had no prefetching `/validate` hook. An 8 GB baseline is $0.59 an hour.
- A MicroVM lives at most eight hours, suspended time included, (AWS's documentation); a block device it could attach, which billet's Ceph caches would need, was not found in AWS's documentation.

## A deployment's cold start, measured for #2256

What a browser deployment that stops its host when idle would make its first session wait. Measured on 2026-12-17 and 2026-12-18 in the development AWS account, us-west-2, on v0.81.0: one t4g.small host (Ubuntu 24.04 arm64) from `terraform/modules/browser-deployment`, with the beta shape on it (control plane, lambda-microvm node and gateway), and one golden.

**How it was timed.**
- t0 (the start or run asked) and t1 (EC2 says running) are taken on the operator's machine.
- Everything else is taken on the host by a probe unit started at each boot. It records the edge's first `/healthz` 200, polled every 250 ms; then one session to CDP (`Browser.getVersion` answered); then its release.
- The node's first registration and the server's first line are read from the host's journal.
- Both clocks' NTP offsets were read each cycle and applied; the correction was under 4 ms.

**Stop and start, ten times.** The first session's CDP answered a median of 28.98 s after the start was asked (worst 38.09 s, best 26.79 s):

| Step | Median | Worst | Best |
|---|---|---|---|
| start → instance running | 6.12 s | 7.30 s | 5.06 s |
| running → the kernel's first journal record | 2.55 s | 3.02 s | 1.86 s |
| first record → billet-server's first line | 3.91 s | 4.66 s | 3.21 s |
| server's first line → the edge's `/healthz` 200 | 1.78 s | 2.06 s | 1.50 s |
| `/healthz` → the session accepted, answered 501 until then ([#2279](https://github.com/billet-dev/billet/issues/2279)) | 5.00 s | 9.95 s | 4.87 s |
| accepted → running | 9.55 s | 17.96 s | 8.34 s |
| of which the restore | 2.35 s | 2.87 s | 2.16 s |
| of which Chrome's start | 5.53 s | 14.26 s | 4.86 s |
| running → CDP answered | 0.09 s | 0.17 s | 0.06 s |

The node registered at the same moment as `/healthz` in nine cycles of ten, and 5 s after it in one. [#2280](https://github.com/billet-dev/billet/issues/2280) is the 8.3 s from running to `/healthz`.

**A fresh instance from an image of the converged host, five times.** Each cycle stopped and terminated the host, which freed its fixed address, 10.42.0.10. Then it launched from the image at that address, attaching the state volume and associating the Elastic IP while the instance was pending. The first session's CDP answered a median of 60.65 s after the run was asked (worst 93.94 s, best 53.04 s):

| Step | Median | Worst | Best |
|---|---|---|---|
| run → running | 8.96 s | 9.48 s | 8.10 s |
| running → `/healthz` | 27.49 s | 61.08 s | 19.63 s |
| accepted → running | 18.99 s | 19.72 s | 16.69 s |

A root volume restored from a snapshot reads its blocks lazily on first boot, which is most of the difference.

**Hibernation, not usable as it stands.**
- **Supported on this host.** t4g.small supports it, the root is encrypted (30 GiB against 2 GiB of RAM), and `ec2-hibinit-agent` made its swap file and its resume offset on the first boot of an instance launched with hibernation configured.
- **Refused at first.** EC2 refused a hibernating stop as "not ready to hibernate yet" for the first minutes after the launch.
- **Resumed without a network.** The kernel restored its 207 MB image in 2.65 s. Then the ENA network device failed to restore ("the ena device sent a completion but the driver didn't receive a MSI-X interrupt", "Failed to create IO CQ. error: -62", "Reset attempt failed. Can not reset the device"), so the host had no network after its resume.
- **The next hibernation never completed.** EC2 stopped the instance 20 minutes after it was asked.

No timed cycle completed.

## A host that stops itself and is woken, measured for #2256

One throwaway deployment from `terraform/modules/browser-deployment` with `scale_to_zero` on, on 2026-12-23 and 2026-12-24 in the development AWS account, us-west-2: one t4g.small host, converged over SSM, one golden, the waker with two tokens. Each row is one wake, not a median. Times inside the host are a probe unit's, which creates one session at each boot; the client's are the operator's machine's.

| Woken by | Commit | Wake asked → session accepted | → session running |
|---|---|---|---|
| the waker | f165f744b | 199.0 s | 219.0 s |
| the waker | 969ccccac | 17.8 s | 36.8 s |
| the waker | 969ccccac | 21.3 s | 37.9 s |

**A session's own start, accepted to running, in the same deployment.** The five the probe timed at a boot, each with how long before it the last one had been accepted:

| Accepted (UTC) | Since the one before | Accepted → running |
|---|---|---|
| 23:02:33 | minutes, not kept | 9.6 s |
| 23:21:31 | 19 min | 20.0 s |
| 00:09:18 | 48 min | 19.0 s |
| 00:26:59 | 18 min | 21.6 s |
| 00:44:33 | 18 min | 16.6 s |

That run did not keep how each split between the restore and Chrome. An image left unused for a while would explain them, its snapshot's pages being fetched again as Chrome touches them, but the five fresh instances above took as long minutes apart, so it is not shown to be the cause.

**What the first row found.** f165f744b is the change before its fix, and 969ccccac after it. A host that boots with a stop recorded held its own cordon for the three minutes a stop may take to land, so it refused every session while it was plainly up. billet now records when EC2 last started the host as a stop begins, and settles that stop at once where EC2 names a later start.

**EC2's own start time tells a stop from a reboot.** The instance identity document's `pendingTime` was 21:47:40 at the launch and 22:53:11 after a stop and a start, and still 22:53:11 after a reboot at 23:01:46 (a new boot id). `LaunchTime` read the same.

**The waker.** No token or an unknown one was answered `401`, a `GET` `405`, and both tokens `200` with the host running. Two callers at once were both answered `202` `starting`, and one call while the host was stopping `202` `stopping`. EC2 had stopped the host about 20 seconds after it began to.

**billet's own schedule.** With only its time brought forward, the schedule billet wrote as it stopped started the host with nobody calling: the edge answered 6 seconds after EC2 said the host was running, and a session was running 22 seconds after that.

**A wake that fails.** The schedule's role was denied `ec2:StartInstances`, and the next stop's schedule brought forward with no retries. Its letter was in the dead-letter queue within the minute, naming `SCHEDULE_ARN`, `SCHEDULED_TIME`, `ERROR_CODE` (`UnauthorizedOperation`), `ERROR_MESSAGE`, `RETRY_ATTEMPTS` and `EXHAUSTED_RETRY_CONDITION` as message attributes. The host stayed stopped until the waker started it. 35 seconds after EC2 said it was running, billet had logged the failed wake as an error, and `billet status` showed it with its due time and `UnauthorizedOperation`.

## Not measured

- **Nested EC2**, measured for #1030 and cited from [the browser sessions record](browser-sessions.md); its cost and idle rows above are derived from its prices, not measured here.
- **Fargate's warm task and SOCI**, since a backend whose Chrome cannot start with its sandbox is out whatever its start time.
- **A redirect, QUIC and WebRTC driven through Chrome behind the gateway**: Chrome behind it, in a VPC with DNS off, loaded its listed host and was refused an unlisted one on 2026-12-13 ([above](#billets-own-stack-against-lambda-its-session-reaching-the-gateway-1031s-build)); the network refused UDP and every destination but the gateway in Phase A, but those pages were not loaded through Chrome.
- **A session's proxy credential at the gateway under load**: Chrome's policies cannot carry one, so ADR-057's forwarder in the guest names the session by it, which carried a session's pages on 2026-12-13; how many connections it carries at once was not measured.
- **What the hooks' measurement left** ([above](#the-microvm-hooks-measured-for-1583)): whether `/dev/sysgenid`'s count changes before or after the generator's reseed; the engine's start in `/run`; that the run's idle policy keeps Lambda from suspending a session; and the processes a MicroVM's guest runs at its capture beyond the probe's own (`/ready` saw only the probe, pid 1), the table `/ready` is to judge against once the engine's image runs there.
- **arm64**: Google's apt repository listed `google-chrome-stable` 158.0.8127.107 for arm64 and amd64 on 2026-12-05; every MicroVM here was x86_64.
- **At the default size**: a profile's transfer, the connection quota, and the burst a session is billed for, below a 2 GB baseline.
- **A suspended spare after a long idle gap**, and a suspended spare's snapshot size as AWS bills it.
- **A record's retention**, in `GetMicrovm` or `ListMicrovms`, past two and a half hours, and whether the endpoint and the gateway see nothing from a MicroVM once it is TERMINATED.
- **The eight hours counting suspended time**, which is AWS's documentation.
- **Two connections a session, multiplexed, held for an hour**: the backend's two bridge connections carried a session's CDP and its log on 2026-12-13, for minutes; an hour's hold was measured on 2026-12-05 for one WebSocket a port.
- **The gateway's TLS SNI check**: the measurement's gateway checked the CONNECT host alone.
- **A plain HTTP request carried by the gateway**: its log shows Chrome's plain requests to unlisted hosts refused, and none to a listed one carried.

## The resources, and their deletion

Every resource was named `woei282-*` and tagged `billet-session=woei282`, recorded as it was made, and deleted within the run; afterwards no MicroVM, image, connector, instance, volume, address, security group, VPC, role, bucket, repository, cluster, log group or key pair of the run remained (each service's own listing, 2026-12-06 00:25 UTC). The development Mac rebooted at 20:17 UTC and took the first driver's key with it: that instance was terminated unreached at 20:36 and replaced.

| Made (UTC, 2026-12-05) | What | Deleted (UTC) |
|---|---|---|
| 19:47 | ECR repository `woei282-probe` (probe images v1 to v5) | 00:24 |
| 19:48 | S3 bucket `woei282-mvm-<account>` (the images' code artifacts) | 00:24 |
| 19:49 | IAM roles `woei282-mvm-build`, `woei282-connector-op`, `woei282-ecs-exec`, `woei282-driver` and its instance profile | 23:33 (`ecs-exec`), 00:24 |
| 19:58 to 23:31 | MicroVM images `woei282-def-2g`, `-all-05g`, `-all-1g`, `-all-2g`, `-all-4g` (versions 1.0 to 4.0) and `woei282-big-4g` (versions at 4 and 8 GB), and their log groups | 23:49 (`big-4g`), 00:23 |
| 20:03 | Security groups `woei282-gateway`, `woei282-session`, `woei282-open` | 23:33 (`open`), 00:24 |
| 20:03 | Key pair `woei282-key`, instance `i-078643232683eeb98` (`t4g.small`) and its volume | 20:36 |
| 20:05 | Elastic IP `eipalloc-0c9475fab82f25d17` (35.161.33.188) | 00:24 |
| 20:06 | ECS cluster `woei282`, six task definitions, 18 tasks (each stopped by the run) | 23:33 |
| 20:37 | Key pair `woei282-key2`, instance `i-07058fb5b3aab7b74` (`t4g.small`) | 00:24 |
| 20:48 | Network connector `nc-0145a34e…` (`woei282-lockdown`) | 00:23 |
| 22:37 | VPC `vpc-02dc896538e1e0512` (`woei282-nodns`), its internet gateway, three subnets, a route table, two security groups, instance `i-0467386737a65ae4b` (`t4g.nano`), connector `nc-ea109d61…` | 00:23 to 00:24 |
| 20:59 to 00:21 | 176 MicroVMs (AWS's own listing: 91 of `all-2g`, 42 of `all-1g`, 19 of `all-05g`, 15 of `all-4g`, 7 of `def-2g`, 2 of `big-4g`), each terminated by the run that made it, four by hand | each within its run |

The images were built and the probe compiled on billet's shared Linux test host, under its own directory, removed at 00:25 with its images.

The hooks' measurement (2026-12-07 and 2026-12-08) made its own, each named `woei282-c-*`, tagged the same, recorded as made and deleted by exact name; afterwards no MicroVM, image, log group, bucket or role of it remained (each service's own listing and the tag search, 2026-12-08 08:36 UTC). Its images stood overnight, idle: the session that made them was lost across the day, which the same-day rule forbids, and a teardown wake-up and a ready script are now set before anything is left standing.

| Made (UTC) | What | Deleted (UTC, 2026-12-08) |
|---|---|---|
| 12-07 08:07 | S3 bucket `woei282-c-mvm-<account>` (the code artifact) | 08:34 |
| 12-07 08:07 | IAM role `woei282-c-mvm-build` (inline policies: the artifact's read, and from 12-08 08:11 its images' log groups) | 08:34 |
| 12-07 08:07 to 12-08 08:31 | MicroVM images `woei282-c-def` (versions 1.0 to 5.0; 3.0 failed) and `woei282-c-all` (1.0 to 3.0; 1.0 and 2.0 failed, the probe's own blocking read of `/dev/kmsg`), and their log groups | 08:34 to 08:36 |
| 12-08 08:08 to 08:33 | 22 MicroVMs, each terminated by the run that made it | each within its run |

The measurement of billet's own image (2026-12-12) made its own, each named `woei282-e-*`, tagged the same, recorded as made and deleted by exact name; afterwards no MicroVM, image, log group, bucket or role of it remained, by tag and by each service's own listing.

| Made (UTC, 2026-12-12) | What | Deleted (UTC) |
|---|---|---|
| 03:11 | S3 bucket `woei282-e-mvm-<account>` (the code artifact) | 03:33 |
| 03:11 | IAM role `woei282-e-mvm-build` (inline policies: the artifact's read, and from 03:17 the image's log groups) | 03:34 |
| 03:11 to 03:17 | MicroVM image `woei282-e` (versions 1.0 and 2.0) and its log group | 03:33 to 03:44 |
| 03:27 | IAM role `woei282-e-mvm-exec` (its runs' logs alone) | 03:34 |
| 03:25 to 03:33 | Four MicroVMs, each terminated by the run that made it | each within its run |

The client-token measurement (2026-12-12) made its own, each named `woei282-t-*`, tagged the same, recorded as made and deleted by exact name; afterwards no MicroVM, image, log group, bucket or role of it remained (each service's own listing, 06:47 UTC; the tag search then listed only Phase A's ECS cluster `woei282`, which ECS keeps visible as `INACTIVE` after its deletion on 2026-12-05, with no instance and no task).

| Made (UTC, 2026-12-12) | What | Deleted (UTC) |
|---|---|---|
| 06:42 | S3 bucket `woei282-t-mvm-<account>` (the code artifact) | 06:46 |
| 06:42 | IAM role `woei282-t-mvm-build` (inline policy: the artifact's read) | 06:46 |
| 06:42 | MicroVM image `woei282-t` (version 1.0, built in under three minutes) | 06:46, gone from the listing at 06:47 |
| 06:45 | Ten MicroVMs, each terminated by the probe within a minute | 06:45 to 06:46 |

The image measurement (2026-12-12) made its own, each named `woei282-i-*`, tagged the same, recorded as made and deleted by exact name. Afterwards no MicroVM, image, log group, bucket or role of it remained, by tag (only the INACTIVE ECS cluster `woei282` of 12-07, already recorded) and by each service's own listing, at 14:46 UTC.

| Made (UTC, 2026-12-12) | What | Deleted (UTC) |
|---|---|---|
| 13:51 | S3 bucket `woei282-i-mvm-<account>` (two code artifacts) | 14:45 |
| 13:51 | IAM role `woei282-i-mvm-build` (inline policy: the artifacts' read) | 14:45 |
| 13:52 | MicroVM image `woei282-i-f` (its build failed) | asked 14:06, gone by 14:08 |
| 13:52 | MicroVM image `woei282-i-a` | 14:45, gone by 14:46 |
| 14:05 | MicroVM image `woei282-i-r` (a role that does not exist; its build failed) | 14:45, gone by 14:46 |
| 14:21 | MicroVM image `woei282-i-d` (its delete refused while it built) | 14:45, gone by 14:46 |
| 14:36 | One MicroVM of `woei282-i-a`, terminated by the probe | 14:37 |

The connector measurement (2026-12-12) made its own, each named `woei282-g-*`, tagged the same, recorded as made and deleted by exact id. Afterwards Lambda listed no connector, and nothing of it remained by tag (only the INACTIVE ECS cluster `woei282` of 12-07, already recorded) at 17:07 UTC.

| Made (UTC, 2026-12-12) | What | Deleted (UTC) |
|---|---|---|
| 16:42 | VPC `woei282-g` (DNS support off), its two subnets | 16:47 |
| 16:42 | Security groups `woei282-g-sess` and `woei282-g-bad` | 16:47 |
| 16:42 | IAM role `woei282-g-connector-op` (inline policy: the connector's interfaces) | 16:47 |
| 16:42 | Network connector `woei282-g` (`ACTIVE` at 16:46) | 16:47, its interfaces gone by 16:47 |

The real test's measurement (2026-12-12) made its own, each named `woei282-g2-*` (or, made by the test, `billet-<builder>`), tagged `billet-session=woei282` where AWS takes a tag, recorded as made and deleted by exact id; the host's SSH was admitted from the operator's address alone. Afterwards Lambda listed no image or connector, EC2 no instance, volume or VPC of it, S3 no bucket, IAM no role, and CloudWatch no log group of it, at 19:07 UTC; the tagging API listed the terminated instance, its volume and the connector a while longer.

| Made (UTC, 2026-12-12) | What | Deleted (UTC) |
|---|---|---|
| 18:17 | VPC `woei282-g2` (DNS support off), its internet gateway, route table and three subnets | 19:05 to 19:06, the session subnets once the connector's interfaces were gone |
| 18:17 | Security groups `woei282-g2-host` and `woei282-g2-sess` | 19:05 and 19:06 |
| 18:17 | S3 bucket `woei282-g2-art-<account>` (the golden's code artifacts) | 19:05 |
| 18:17 | IAM roles `woei282-g2-connector-op`, `woei282-g2-build` and `woei282-g2-node` (with its instance profile) | 19:05 |
| 18:17 | Network connector `woei282-g2` | 19:05, its interfaces gone by 19:06 |
| 18:18 | Key pair, Elastic IP, and the t4g.small `woei282-g2-host` | 19:05 |
| 18:26 to 19:00 | Six images `billet-<builder>` made by the test, and one MicroVM of each of four, each terminated by the test's cleanup | each by the test's cleanup, the last by 19:05 |
| 18:36 | MicroVM image `woei282-g2-v-net` (the network's measurement) | 19:05 |
| 18:56 to 19:00 | Five CloudWatch log groups the images' builds made | 19:06 |

The run that reached the gateway (2026-12-13) made its own, each named `woei282-g3-*` (or, made by the test, `billet-<builder>`), tagged `billet-session=woei282` where AWS takes a tag, recorded as made and deleted by exact id; the host's SSH was admitted from the operator's address alone. Afterwards Lambda listed no image or connector, EC2 no instance, volume, VPC, group, address or key of it, S3 no bucket, IAM no role or instance profile, and CloudWatch no log group of it, at 08:52 UTC; the tagging API listed the terminated instance, its volume and the connector a while longer.

| Made (UTC, 2026-12-13) | What | Deleted (UTC) |
|---|---|---|
| 06:43 | VPC `woei282-g3` (DNS support off), its internet gateway, route table and three subnets | 08:51 |
| 06:43 | Security groups `woei282-g3-host` and `woei282-g3-sess` | 08:51 |
| 06:43 | S3 bucket `woei282-g3-art-<account>` (the golden's code artifacts) | 08:51 |
| 06:43 to 06:44 | IAM roles `woei282-g3-connector-op`, `woei282-g3-build`, `woei282-g3-node` (with its instance profile) and `woei282-g3-builder` | 08:51 |
| 06:43 | Network connector `woei282-g3` (`ACTIVE` after the first run had registered) | 08:51 |
| 06:44 | Key pair, Elastic IP, and the t4g.small `woei282-g3-host` | 08:51 |
| 06:46 to 08:48 | Three images `billet-<builder>` made by the test, one a run, and one MicroVM of each of the last two, each terminated by the test's cleanup | each by the test's cleanup, none left at 08:52 |

The probe (2026-12-13) made its own, each named `woei282-g4-*` (or, made by the test, `billet-<builder>`), tagged `billet-session=woei282` where AWS takes a tag, recorded as made and deleted by exact id; the host's SSH was admitted from the operator's address alone. Afterwards Lambda listed no image or connector, EC2 no instance, volume, VPC, group, address or key of it, S3 no bucket, IAM no role or instance profile, and CloudWatch no log group of it, at 09:53 UTC; the tagging API listed the terminated instance, its volume and the connector a while longer.

| Made (UTC, 2026-12-13) | What | Deleted (UTC) |
|---|---|---|
| 09:40 | VPC `woei282-g4` (DNS support off), its internet gateway, route table and three subnets | 09:52 |
| 09:40 | Security groups `woei282-g4-host` and `woei282-g4-sess` | 09:52 |
| 09:40 | S3 bucket `woei282-g4-art-<account>` (the golden's code artifacts) | 09:52 |
| 09:40 to 09:45 | IAM roles `woei282-g4-connector-op`, `woei282-g4-build`, `woei282-g4-node` (with its instance profile) and `woei282-g4-builder` | 09:52 |
| 09:40 | Network connector `woei282-g4` (`ACTIVE` by 09:44) | 09:52 |
| 09:45 | Key pair, Elastic IP, and the t4g.small `woei282-g4-host` | 09:52 |
| 09:47 to 09:50 | One image `billet-<builder>` made by the test, and one MicroVM of it, terminated by the test's cleanup | by the test's cleanup, none left at 09:53 |

The cold-start run for #2256 slipped a day: the session that drove it was cut off during its hibernation cycles on 2026-12-17, so its deployment ran overnight against the same-day rule, and was torn down on 2026-12-18. Afterwards each service's own list showed nothing of it: instances not terminated, volumes, addresses, images, snapshots and VPCs tagged `billet-session=woei282`; its buckets and roles; network connectors; MicroVM images; and MicroVMs not terminated. The module's KMS key was left pending its deletion.

The run replaced its host as it went on 2026-12-17, each instance terminated as the next was launched. Its final teardown ran between 08:03 and 08:15 UTC on 2026-12-18 in four steps, whose exact times were not recorded: the image and its snapshot, the last host, `terraform destroy`, and the golden's MicroVM image.

| Made (UTC, 2026-12-17) | What | Deleted |
|---|---|---|
| 14:11 to 14:15 | The module `woei282-cs` at v0.81.0 (47 resources: VPC, subnets, groups, the connector, two buckets, roles, one KMS key, the host, its state volume and Elastic IP) | Its host at 15:03 on 2026-12-17, replaced by the first instance from the image; the rest by `terraform destroy`, the teardown's third step (44 left to it; the KMS key pending deletion) |
| 14:17 | MicroVM image `billet-<builder>` (the golden, made by billet, not by Terraform) | The teardown's fourth step, by hand |
| 14:53 | Image `woei282-cs-runb-*` and its snapshot | The teardown's first step |
| 15:03 to 15:13 | Six instances launched from that image (five for the run, one with hibernation configured) | Five as the next replaced each, 15:06 to 15:13 on 2026-12-17; the last in the teardown's second step |

## What a failed image build logs, and who may read it

Measured 2026-12-24 between 03:10 and 03:18 UTC in the development AWS account, us-west-2, for [#2459](https://github.com/billet-dev/billet/issues/2459): five images that each failed on purpose, their log groups, two roles and one bucket, all named and tagged for the run. No host, VPC, connector or MicroVM. Four failed in a Dockerfile step (55 to 57 s after their create) and one was refused by its own `/validate` hook (103 s).

| Question | What happened |
|---|---|
| Does Lambda write a build's log to a group made beforehand, by a build role that may make none? | Yes. The failing step's output and the refused hook's last line both arrived, in one stream for the first and three for the second |
| With no group, does Lambda make one? | No, not under that role: none existed after the build |
| How soon is the reason readable? | The failing step's lines were there at the first read after the failure; the refused hook's last three arrived within 2.6 s of the version reading failed |
| What may hostile output hold? | Everything it printed, as printed: escape sequences, NUL, bell, backspaces, bidirectional overrides, a line of 40,026 characters, and strings shaped like credentials. Bytes that were not UTF-8 arrived replaced |

The tag conditions were measured by real calls with each role, on a group with this run's `sh.billet.owner` tag, one with another's and one with none:

| Call | Own tag | Another's | None |
|---|---|---|---|
| Build role: `CreateLogStream`, `PutLogEvents` | allowed | denied | denied |
| Build role: `CreateLogGroup`, `GetLogEvents` | denied | denied | denied |
| Node: `DescribeLogStreams`, `GetLogEvents`, `PutRetentionPolicy` | allowed | denied | denied |
| Node: `CreateLogGroup` asking for the tag | allowed | denied | denied |
| Node: `DeleteLogGroup` | allowed | denied | denied |

Two facts shape the grant. `logs:TagResource` held only to the tag it asks for (`aws:RequestTag`) let the node retag another deployment's group as its own, and then delete it, so the grant also requires the group to carry the tag already (`aws:ResourceTag`); a group being made with the tag satisfies that. And `DeleteLogGroup` on a group that is not there answered `AccessDenied`, not `ResourceNotFoundException`, since a missing group carries no tag, so a refusal never says whether a group exists.

The images whose groups carried another's tag or none have no log to show, which agrees with the roles' calls; Lambda's own refused writes were not seen in CloudTrail when it was read minutes later. Everything was deleted by 03:18 UTC and read back as gone. The cost was estimated at under $1 and not read from a bill.
