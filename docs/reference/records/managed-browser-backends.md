# Managed browser backends

What three ways of running an application's browser session without a KVM host of the operator's own did, measured for #1031 on 2026-12-05 in us-west-2: AWS Lambda MicroVMs, ECS on Fargate, and billet's own Firecracker on a nested-virtualisation EC2 host (#1030, cited rather than measured again). The decision it supports is [ADR-055](../decisions/adr-055-managed-browser-backend.md).

## How it was measured

In the development account, every resource named `woei282-*` and tagged `billet-session=woei282`, each recorded as it was made and deleted the same day (the log is at the end).

- **The session.** One container image for both managed services, built on billet's shared Linux test host: Ubuntu 24.04, Google Chrome 158.0.8127.107 (Google's stable package, the build #1030 measured), Xvfb, the `billet-browser` account, and a probe that serves billet's own browser engine (`guestbrowser.NewEngine` and `ServeOn`, as `TestRealLiveViewOnAPhone` does) on loopback behind a WebSocket bridge, one engine port to a connection. The probe writes the fork's proofs as a hold and `billet guest browser harden` leave them. Nothing of it is committed; it is the measurement's harness.
- **The node.** A `t4g.small` in the account's default VPC, standing where a node would, with no credential but its instance role's. For each session it called the backend's API through billet's own signer, reached the engine through the backend's own path (a MicroVM's HTTPS endpoint with a token it minted; a Fargate task's private address), started Chrome learning the guest's fields (`guestbrowser.StartLearning`), connected CDP through the engine's proxy, loaded `https://example.com/`, and asked for the session's end, timing each step from the API call.
- **The gateway.** The same instance ran a throwaway CONNECT proxy admitting `example.com`, `checkip.amazonaws.com` and `google.com` by exact name, resolving names itself and refusing every address that is not public, with an Elastic IP: the egress a lock-down needs.

## What each backend did

| | Lambda MicroVMs | ECS on Fargate | Firecracker on nested EC2 (#1030) |
|---|---|---|---|
| Chrome's sandbox, with no `--no-sandbox` | **runs**: `chrome://sandbox` through billet's engine said *Namespace*, PID and network namespaces, Seccomp-BPF, "adequately sandboxed", with the default capabilities and with `ALL` | **does not run**: both layer-1 paths fail (*Failed to move to new namespace … Operation not permitted*); Chrome runs only with `--no-sandbox` | runs, as on metal |
| Launch to a usable CDP endpoint, p50 / p95 | 4.65 s / 4.85 s (2 GB, n=30) | never: Chrome cannot start; the task alone reached RUNNING at 33.3 s / 41.5 s (n=10) | 7.06 to 7.43 s (n=5, m8id.4xlarge) |
| Proof the compute is gone | TERMINATED 1.21 s after the call (p50, n=30) | STOPPED 26.7 s after the call (p50, n=10) | the VMM's cgroup, as on metal |
| Cost of a session-hour | from $0.074 (1 GB) | $0.099 (2 vCPU, 4 GB) | the host's, shared |
| Cost of an idle hour | none; a suspended spare pays storage | a running task's | the whole host's |

## Lambda MicroVMs

### A session's start

Each size is the image's baseline; a MicroVM may burst to four times it, and the guest sees the burst: a 2 GB baseline's guest has 4 CPUs and 8 GB, and Chrome reports those as `hardwareConcurrency` and `deviceMemory`.

| Baseline | Sessions | RUNNING | Engine reachable | Chrome started | CDP usable, p50 / p95 | Page loaded, p50 / p95 | Identity learned |
|---|---|---|---|---|---|---|---|
| 0.5 GB, 0.25 vCPU, default capabilities | 10 | 1.38 s | 1.45 s | 5.16 s | 5.21 s / 5.43 s | 5.47 s / 5.72 s | 1 CPU, 2 GB |
| 1 GB, 0.5 vCPU | 30 | 1.42 s | 1.52 s | 4.72 s | 4.77 s / 5.33 s | 4.96 s / 5.57 s | 2 CPUs, 4 GB |
| 2 GB, 1 vCPU | 30 | 1.42 s | 1.51 s | 4.58 s | 4.65 s / 4.85 s | 4.81 s / 5.05 s | 4 CPUs, 8 GB |
| 4 GB, 2 vCPU | 10 | 1.46 s | 1.53 s | 4.61 s | 4.66 s / 8.45 s | 4.81 s / 8.67 s | 8 CPUs, 16 GB |
| 2 GB, default capabilities | 5 | 1.38 s | 1.45 s | 4.65 s | 4.70 s / 11.90 s | 4.86 s / 12.21 s | 4 CPUs, 8 GB |
| 2 GB, a suspended spare resumed | 10 | 0.49 s | 0.57 s | 2.94 s | 2.96 s / 3.30 s | 3.09 s / 3.41 s | 4 CPUs, 8 GB |
| 2 GB, five started at once | 5 | 1.42 s | 1.49 s | 4.65 s | 4.68 s / 4.89 s | 4.79 s / 4.99 s | 4 CPUs, 8 GB |

Every figure runs from the node's `RunMicrovm` call, which answered in 0.13 s (p50), or, for a spare, from its `ResumeMicrovm` call (0.04 s). The 1, 2 and 4 GB images were built with `ALL`; the 0.5 GB one and the row that says so with the default capabilities. Each p95 above 6 s is one sample, the first session of its image after the image was built (13.3 s, 13.4 s and 10.8 s). The identity was the same in every session of an image: the fonts' digest, the renderer (`ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero) (0x0000C0DE)), SwiftShader driver)`) and the burst's CPUs and memory, across both CPU generations an image is built for (an image's build makes one snapshot for Ice Lake and one for Sapphire Rapids, and a session lands on either).

**Chrome's first start in a restored MicroVM took 25 to 31 s until the image prefetched it.** A MicroVM resumes from its image's snapshot, and the pages Chrome touches are fetched as they are first used: with an image whose build only waited for the engine to listen, billet's engine gave up waiting for the browser's first answer after its 30 s bound in every session but one, which took 25.7 s. In one MicroVM, four launches of Chrome by hand took 30,954 ms, then 426 ms with the same profile, 285 ms with a fresh one on a tmpfs and 385 ms with a fresh one on the root disk: the cost was the first use, not the profile's writes (a synchronous 4 KiB write to the root disk took 3.2 ms; reads ran at 1.8 GB/s). An image's `/validate` hook runs on a MicroVM made from the snapshot just built, which is then discarded, and Lambda prefetches what it touches for every later run; with the hook starting the engine's browser once and stopping it, the start fell to the figures above. The first session of each image after its build was still slower (10.8 to 13.4 s), and so was the first after an image had not run for more than an hour: 11.55 s to CDP, and the next session 5.77 s.

**Without `ALL`, nothing is missing.** The default capabilities ran the sandbox as `ALL` did; `ALL` is not needed for a session. With `ALL` the guest has every capability and no seccomp filter; Chrome's setuid helper still fails there, and its user-namespace path is what runs.

### A heavy retail page at each size

The smallest size that does an application's work, not only a live view: each session loaded a retailer's home page through Lambda's own egress, timed from `Page.navigate` to its load event, and the guest's memory was read afterwards.

| Baseline | `www.amazon.com` | `www.target.com` | Memory still available after Target's page |
|---|---|---|---|
| 0.5 GB (bursts to 1 vCPU, 2 GB) | 2.78, 2.87, 3.64 s | 14.00, 15.39, 17.81 s | 1.15 GB of 2 GB |
| 1 GB (to 2 vCPU, 4 GB) | 1.69, 2.79, 4.04 s | 8.28, 8.40, 9.57 s | 3.0 GB of 4 GB |
| 2 GB (to 4 vCPU, 8 GB) | 2.23, 2.37 s | 6.98, 9.08 s | 7.0 GB of 8 GB |

Memory was never short; the heavy page is bound by the CPU a size bursts to. At 0.5 GB the page that runs the most script took twice as long as at 1 GB, and 1 GB was within a second or two of 2 GB: 1 GB is the smallest size that loads it usably.

### What a session can reach, and where its identity comes from

- **No AWS credentials.** With no execution role, the environment names none, there is no task-credentials endpoint (169.254.170.2: no route), and the metadata service at 169.254.169.254 is the VMM's own (it asks for an `X-metadata-token`, as Firecracker's MMDS does), holding `placement/` and `tags/` and no credentials.
- **The snapshot's identity.** Every MicroVM of an image had the same `boot_id`, and the machine id is the container image's own. The kernel has a VMGenID device and logged `random: crng reseeded due to virtual machine fork` at each run, and 32 bytes of `getrandom` read in the `/run` hook differed in every MicroVM. So the kernel's random state is the fork's own; the identifiers userspace keeps are not, and a session must make its own before anything uses them.
- **Its network by default.** Outbound TCP reaches the internet from an address that changes per MicroVM; UDP to 1.1.1.1:443 and DNS to 8.8.8.8 got no answer; names resolve through a resolver Lambda runs at 169.254.53.53. An address that is the deployment's own needs a VPC egress connector.

### Locking a session's egress down

With a VPC egress connector whose security group may reach only the gateway's port, two MicroVMs at once:

| What | Answer |
|---|---|
| TCP to 1.1.1.1:443, UDP to 1.1.1.1:443, DNS to 8.8.8.8 | no answer, each |
| `checkip.amazonaws.com` through the gateway | the gateway's Elastic IP, from both |
| `example.com` through the gateway | loaded |
| `www.wikipedia.org` through the gateway | refused by the gateway (unlisted) |
| The VPC's resolver (172.31.0.2, UDP and TCP), 169.254.169.253, and Lambda's own resolver | **answered**: a security group does not govern the VPC's resolver, so DNS stays a channel out |
| The address both MicroVMs reached the gateway from | the same, 172.31.39.153: a connector's interface is shared, so the gateway cannot tell one session from another by its source |

The DNS channel closes when the connector is in a VPC whose DNS support is off: there, with the same rules, no resolver answered (169.254.169.253, the VPC's base address plus two, and Lambda's resolver, which forwards to the VPC's), direct egress still got nothing, and `checkip` through that VPC's gateway (a `t4g.nano` resolving through public DNS of its own) showed its address. The gateway's own resolver is then the deployment's to run well: one lookup of `example.com` from it timed out once at 5 s.

**Chrome's own policies, behind the gateway.** A session given Chrome's managed policies through its run (a proxy of the gateway's address, `URLBlocklist` of everything with `URLAllowlist` of the three listed hosts and the engine's loopback page, `QuicAllowed` false, `WebRtcIPHandling` `disable_non_proxied_udp`, `EncryptedClientHelloEnabled` false, downloads and extensions refused) started its browser, answered CDP at 5.00 s and loaded `example.com` through the gateway at 5.19 s. With `DeveloperToolsAvailability` set to 2 as well, the engine's start failed every time: it could not read the identity from its own verification page, which it reads over the browser's DevTools pipe; without the URL lists and with that policy it failed the same way, so it is that policy, not the lists. Meanwhile the gateway refused what Chrome asks of Google on its own (`accounts.google.com`, `clients2.google.com`, `optimizationguide-pa.googleapis.com`), none of it listed.

A run's request must also be allowed `lambda:PassNetworkConnector` on every connector it names, the managed ingress and egress connectors included; AWS's own least-privilege example omits it, and without it `RunMicrovm` is refused 403.

### Reaching the engine through the endpoint

- **Every request carries a port-scoped token** minted by `lambda:CreateMicrovmAuthToken`; Lambda strips its headers before forwarding. A WebSocket through the endpoint is carried as WebSockets are.
- **An idle connection is closed at 60 s.** A WebSocket that carried nothing ended at exactly one minute (EOF, no close frame); one carrying a message every ten seconds was still open when the test let it go, 52 minutes later. A CDP connection whose client sent nothing during a minute-long live view was closed under it, while the view's own connection, carrying frames, was not.
- **Connections are counted.** The account's quotas allow 8 concurrent connections to a 1-vCPU MicroVM, 16 to a 2-vCPU one.
- **Bandwidth.** Through one endpoint, from the node, a 16 MiB body went up in 0.80 s, a 256 MiB one in 29.6 s (9.1 MB/s), and 64 MiB came down at 8.0 MB/s, on a 2 GB baseline: faster than the documented 2 MB/s per baseline vCPU, as two per burst vCPU would be.
- **The live view.** A page animating at 30 frames a second streamed 31 frames a second, about 260 KB/s, for a minute, at every size from 1 GB up, and 28.5 to 28.9 at 0.5 GB (236 to 239 KB/s); text typed through the view's input port was in the page's field, read back over CDP, at a p50 of 3.9 to 16.2 ms and a p95 of 16 to 24 ms in every session, twenty characters each (three sessions at 0.5 GB, three at 1 GB, two at 4 GB, one at 2 GB). So the smallest baseline Lambda offers runs a live view.

### Warm spares, concurrency, and the session's end

- **A suspended spare**, run, suspended once its engine listened, and resumed at the claim, ran its first session's browser 1.7 s sooner than a cold one (CDP at 2.96 s p50, n=10, in the table above).
- **Five sessions started at once** took as long as one (4.68 s p50).
- **The end.** `TerminateMicrovm` answered in 0.08 s, the MicroVM was TERMINATED 1.21 s after it was asked (p50, n=30), and its record was still returned, TERMINATED with its `terminatedAt` and `stateReason` `Success.`, more than two and a half hours later. `/dev/shm` in the container is 64 MiB.
- **What is logged.** CloudTrail's event history held `GetMicrovm` and `GetNetworkConnector` calls, and none of `RunMicrovm`, `CreateMicrovmAuthToken`, `SuspendMicrovm` or `TerminateMicrovm` from the same hours.
- **Image builds.** An image built in about six minutes; a new version of one (`update-microvm-image`) the same.

## ECS on Fargate

A task at 2 vCPU and 4 GB, and at 0.5 vCPU and 1 GB, Linux on x86, platform 1.4, in the default VPC with a public address so it could pull its image:

| | |
|---|---|
| The task's kernel | 6.1.190, 2 vCPUs, Docker's default capabilities (`CapEff 00000000a80425fb`), seccomp in filter mode |
| Chrome's sandbox | refused: *Failed to move to new namespace: PID namespaces supported, Network namespace supported, but failed: errno = Operation not permitted*, through the user-namespace path and through the setuid helper alike; `--no-sandbox` runs, which billet never does |
| RunTask to RUNNING, p50 / p95 | 33.3 s / 41.5 s at 2 vCPU (n=10, 26.9 to 43.0 s); 30.2 s / 33.1 s at 0.5 vCPU (n=5) |
| StopTask to STOPPED, p50 | 26.7 s (n=10) |
| What the task reaches | everything: 1.1.1.1:443, UDP, the VPC's resolver, and the task-credentials endpoint at 169.254.170.2 (which holds none without a task role) |

Since Chrome cannot start with its sandbox, the warm-task and SOCI variants were not measured: no start time changes that.

## Cost

us-west-2 on-demand prices from AWS's price list, read 2026-12-05:

| | Price |
|---|---|
| Lambda MicroVM, x86 | $0.0000326557 a vCPU-second and $0.0000043235 a GB-second: $0.0744 an hour at 1 GB, $0.1487 at 2 GB, $0.2974 at 4 GB, at baseline; use above the baseline billed while used |
| Lambda MicroVM snapshots | $0.0001111111 a GB-hour stored ($0.08 a GB-month), $0.0037977138 a GB written at a suspend, $0.0015467699 a GB read at a resume |
| Fargate, x86 | $0.04048 a vCPU-hour and $0.004445 a GB-hour: $0.0987 an hour at 2 vCPU and 4 GB |
| EC2 | t4g.nano $0.0042, t4g.small $0.0168, m8i.large $0.10584, m8id.xlarge $0.26104, m8id.4xlarge $1.04416 an hour |
| A public IPv4 address | $0.005 an hour |
| A NAT gateway | $0.045 an hour and $0.045 a GB (not used) |
| Network Firewall | $0.395 an endpoint-hour and $0.065 a GB (not used) |

## Lambda MicroVMs for billet's builds (#1031's question 9)

- **Docker runs in one**, with `additionalOsCapabilities: ALL`: dockerd started once `iptables` was there, `hello-world` ran in 1.7 s with its pull, and a `--privileged` container had every capability. dockerd could not enable the cgroup controllers for its containers (`cgroup.subtree_control` is absent), so a job's containers would have no CPU or memory limits of their own.
- **An image the size of billet's guest image builds only on an 8 GB baseline.** A build writing 56.6 GB of random data (the guest image is about 54 GB) on a 4 GB baseline (64 GB of disk) wrote it in 139 s and failed exporting it: *no space left on device*. On an 8 GB baseline (128 GB of disk) it built in about 33 minutes, 18 of them exporting the layer, and a MicroVM of it was RUNNING 2.25 and 2.36 s after the call, its first page faults still to come; an 8 GB baseline is $0.59 an hour.
- A MicroVM lives at most eight hours, suspended time included, and attaches no block device, so billet's Ceph caches do not reach it.

## Not measured

- **Nested EC2**, measured for #1030 and cited from [the browser sessions record](browser-sessions.md); its cost and idle rows above are derived from its prices, not measured here.
- **Fargate's warm task and SOCI**, since a backend whose Chrome cannot start with its sandbox is out whatever its start time.
- **A redirect, QUIC and WebRTC driven through Chrome behind the gateway.** The network refused UDP and every destination but the gateway, and the gateway refused unlisted names; a page that redirects to an unlisted host, a QUIC-capable site and a WebRTC page were not loaded through Chrome. #1031's lock-down measures them.
- **A suspended spare after a long idle gap**, and a suspended spare's snapshot size as AWS bills it.
- **The eight hours counting suspended time**, which is AWS's documentation.
- **One connection a session, multiplexed**: the measurement opened a WebSocket a port; the relay multiplexer over the endpoint is the backend's to build and measure.
- **The gateway's TLS SNI check**: the measurement's gateway checked the CONNECT host alone.

## The resources, and their deletion

Every resource was named `woei282-*` and tagged `billet-session=woei282`, recorded as it was made, and deleted the same day; afterwards no MicroVM, image, connector, instance, volume, address, security group, VPC, role, bucket, repository, cluster, log group or key pair of the run remained (each service's own listing, 2026-12-06 00:25 UTC). The development Mac rebooted at 20:17 UTC and took the first driver's key with it: that instance was terminated unreached at 20:36 and replaced.

| Made (UTC, 2026-12-05) | What | Deleted (UTC) |
|---|---|---|
| 19:47 | ECR repository `woei282-probe` (probe images v1 to v5) | 00:24 |
| 19:48 | S3 bucket `woei282-mvm-701111310312` (the images' code artifacts) | 00:24 |
| 19:49 | IAM roles `woei282-mvm-build`, `woei282-connector-op`, `woei282-ecs-exec`, `woei282-driver` and its instance profile | 23:33 (`ecs-exec`), 00:24 |
| 19:58 to 23:31 | MicroVM images `woei282-def-2g`, `-all-05g`, `-all-1g`, `-all-2g`, `-all-4g` (versions 1.0 to 4.0) and `woei282-big-4g`, and their log groups | 23:49 (`big-4g`), 00:23 |
| 20:03 | Security groups `woei282-gateway`, `woei282-session`, `woei282-open` | 23:33 (`open`), 00:24 |
| 20:03 | Key pair `woei282-key`, instance `i-078643232683eeb98` (`t4g.small`) and its volume | 20:36 |
| 20:05 | Elastic IP `eipalloc-0c9475fab82f25d17` (35.161.33.188) | 00:24 |
| 20:06 | ECS cluster `woei282`, six task definitions, 18 tasks (each stopped by the run) | 23:33 |
| 20:37 | Key pair `woei282-key2`, instance `i-07058fb5b3aab7b74` (`t4g.small`) | 00:24 |
| 20:48 | Network connector `nc-0145a34e…` (`woei282-lockdown`) | 00:23 |
| 22:37 | VPC `vpc-02dc896538e1e0512` (`woei282-nodns`), its internet gateway, three subnets, a route table, two security groups, instance `i-0467386737a65ae4b` (`t4g.nano`), connector `nc-ea109d61…` | 00:23 to 00:24 |
| 20:59 to 00:21 | 176 MicroVMs (AWS's own listing: 91 of `all-2g`, 42 of `all-1g`, 19 of `all-05g`, 15 of `all-4g`, 7 of `def-2g`, 2 of `big-4g`), each terminated by the run that made it, four by hand | each within its run |

The images were built and the probe compiled on billet's shared Linux test host, under its own directory, removed at 00:25 with its images.
