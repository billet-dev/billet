# ADR-055: A managed backend for browser sessions: one Lambda MicroVM a session, reached through its endpoint, leaving only through billet's gateway

Accepted, 2026-12-05. Issue #1031, building on [ADR-042](adr-042-browser-engine.md) (the engine in the guest), [ADR-047](adr-047-browser-sessions.md) (sessions), [ADR-046](adr-046-browser-contexts.md) (contexts), [ADR-050](adr-050-embeddable-live-view.md) (the live view) and [ADR-054](adr-054-context-keep-alive.md) (keep-alive). The measurements are in [the managed browser backends record](../records/managed-browser-backends.md). Building it is #1031's follow-up; this record decides what is built.

## Context

An application's browser session runs today only on a deployment's Firecracker node, which needs a KVM host the operator keeps running: bare metal, or a nested-virtualisation EC2 type (#1030). A deployment with no such host, or one that must cost nearly nothing while nobody uses it, needs sessions on compute it does not keep, and an application's code must not change with the backend that runs them. billet's threat model treats a container as no boundary, so the backend must give each session a VM of its own, and Chrome must run there with its sandbox on (ADR-042: never `--no-sandbox`). Three backends were measured on 2026-12-05: AWS Lambda MicroVMs, ECS on Fargate, and billet's own Firecracker on nested EC2.

## Decision

### Lambda MicroVMs, one session a MicroVM

**A managed session is one Lambda MicroVM, never shared, never reused.** Each MicroVM is a Firecracker VM of its own, which AWS documents as its isolation, and in it Chrome ran with its full sandbox through billet's engine: `chrome://sandbox` said *Namespace*, PID and network namespaces, Seccomp-BPF, "adequately sandboxed", with the default capabilities. From the node's call to a usable CDP endpoint took 4.65 s at p50 and 4.85 s at p95 on a 2 GB baseline (n=30), 2.96 s / 3.30 s from a suspended spare (n=10), against 7.06 to 7.43 s for nested Firecracker (#1030). Two sessions never share a MicroVM, a task or a host process, and a MicroVM a session ran in is terminated, never handed to another.

- **The image asks for no capabilities and no role.** `additionalOsCapabilities` is left out (the default capabilities ran the sandbox, so `ALL` is never asked for), and a MicroVM is run with no execution role: nothing in a session has an AWS credential, and its metadata service holds only placement and tags (measured).
- **The image's `/validate` hook starts the engine's browser once.** A MicroVM resumes from its image's snapshot and fetches pages as they are first touched, so Chrome's first start took 25 to 31 s without it; the validation MicroVM is discarded, never captured, so no browser runs in what every session starts from (ADR-042's rule), and Lambda prefetches what it touched. The `/ready` hook waits only for the engine to listen.
- **The guest is the image billet builds**, the engine and the `billet-browser` account in it, with `google-chrome` installed by the deployment's own image build when it accepts it (#584), x86_64 (Google ships no Linux arm64 Chrome).
- **A MicroVM's identity is made at its `/run` hook, before its engine starts a browser.** The kernel reseeds its random state from the VMGenID notification on each run (measured), but the boot id is the snapshot's and the machine id the image's; `/run` makes a machine id, a hostname and the engine's state of the fork's own, then writes the marker ADR-042's engine requires, so the engine's rule holds unchanged: no Chrome starts until the fork says it is unique.
- **What a session learns is its burst.** A MicroVM's guest sees four times its baseline (a 2 GB baseline's guest has 4 CPUs and 8 GB), and a session learns those, the same in every MicroVM of an image across the two CPU generations it is built for; a context pins them as it pins any golden's (ADR-046).

### Reached through the MicroVM's endpoint, as a node reaches a guest

**The node reaches a session's engine through the MicroVM's HTTPS endpoint, never the session it.** The provider is a node's backend like any other (`provider.BrowserHost`), so the plane, the edge, the API, contexts, keep-alive, events and the live view are unchanged and an application's code is the same on every backend. Its dial mints a token scoped to one port and an hour (`lambda:CreateMicrovmAuthToken`) and opens a WebSocket to the guest's bridge, which carries the engine's four ports. Two measured limits decide its shape:

- **One connection a session, multiplexed, with a heartbeat.** The endpoint closed a WebSocket that carried nothing for 60 s, a CDP client's among them, and counts connections (8 to a 1-vCPU MicroVM, 16 to a 2-vCPU one). So every stream to a session (control, CDP, the views, a profile's push and pull) rides one connection under billet's relay multiplexer (ADR-040), which sends a heartbeat well inside the minute.
- **The bridge admits only its node.** The endpoint's token is checked by Lambda, which strips it; the bridge also requires a secret of the session's own, made by the node and handed to the guest at its first authenticated call, never in `runHookPayload`, a parameter of the run's API call (CloudTrail's event history recorded none of the run calls on 2026-12-05, but a parameter is not where a secret belongs).

### Egress: only through billet's gateway, from a VPC with no DNS

**A session's packets reach only the deployment's gateway, and the gateway alone decides where they go.** A MicroVM runs with a VPC egress connector whose security group admits the gateway's port and nothing else; direct TCP, UDP and DNS to the internet got no answer through it. The gateway is a process on the node's host: it admits a connection only to a host the session's list names exactly (an HTTP CONNECT, and the TLS SNI checked against it), resolves names itself, refuses any address that is not public, and leaves from the node's Elastic IP, which is the deployment's fixed egress address (#1027's first part). Each redirect is a new connection, checked again. UDP never leaves, so QUIC falls back to TCP and WebRTC has no path but the proxy, which Chrome's managed policy also sets, with the list as `URLAllowlist` beside the engine's own loopback page; it never sets `DeveloperToolsAvailability`, under which the engine could not read its own verification page and no session started (measured). The lock-down itself is #1031's second part.

- **The connector's VPC has DNS support turned off.** A security group does not govern the VPC's resolver: in a VPC with DNS on, a session behind a gateway-only group still had its names answered (a channel out); in one with DNS off, no resolver answered. The gateway resolves through resolvers of its own.
- **The gateway knows a session by its credential, not its address.** Every MicroVM on a connector reaches the gateway from the connector's one interface (measured: two at once, one address), so each session presents a proxy credential of its own, which the node makes and the gateway checks, and the session's list is found by it.

### Warm spares, scaling to zero, and the end

**A warm spare is a MicroVM run and suspended, claimed once.** Resumed at a claim, a spare's session had CDP in 2.96 s at p50. A suspended spare pays only its snapshot's storage ($0.08 a GB-month), a write at its suspend and a read at its resume, so a beta deployment keeps none or one and pays nothing for sessions while none runs; a production one keeps one or two, replaced as each is claimed. A spare is recorded on the node before it is run and removed after its terminate is proved, so neither the node's sweep nor its recovery destroys or leaks one, and since a MicroVM's eight hours count its suspended time (AWS's documentation of `maximumDurationInSeconds`, read 2026-12-05; not measured), a spare is recycled before its age would cut a session short.

**A session ends on AWS's TERMINATED.** `GetMicrovm` answered TERMINATED 1.21 s after the call at p50 and still answered it, with its `terminatedAt`, hours later; that answer is the proof its compute is released on, as a Firecracker VMM's cgroup is. Not found, a throttle or an error is could-not-tell, never gone. A session's lifetime is held under the eight hours less its start and save bounds.

### The deployment shapes

- **Production**: the control plane where it runs today; a node on a small EC2 instance in the session VPC's gateway subnet, running this backend, the gateway and its Elastic IP; one or two warm spares.
- **Beta, the smallest**: the control plane and the node on one `t4g.small` (about $16 a month with its address), no spare or one suspended, sessions at a 1 GB baseline while one runs ($0.074 an hour): the smallest that loaded a script-heavy retail page in under ten seconds, where 0.5 GB took 14 to 18 s (measured); 0.5 GB stays an operator's choice for light pages at $0.037. Production's default is the same 1 GB. With no spare, the first session after an hour of nothing took 11.55 s to CDP, the next 5.77 s; an interactive sign-in is why a spare is kept.
- **Local development**: `billet dev browsers`, with no AWS: the real control plane, edge and API on the developer's machine, each session in a local container (#1031's fourth part).

## Rejected

- **ECS on Fargate.** Chrome's sandbox cannot start in a task: both of its layer-1 paths failed with *Operation not permitted* under Docker's default capabilities, which are all a task may have beside `SYS_PTRACE`. A backend where only `--no-sandbox` runs is refused whatever it costs (ADR-042), and its tasks also took 33 s to run and 27 s to stop.
- **Several sessions, or several customers', in one MicroVM or task.** The saving is a fraction of a cent a session, and a renderer bug would reach every session beside it.
- **A NAT gateway or AWS Network Firewall for egress.** A NAT gateway gives a fixed address but enforces no list; Network Firewall filters by domain at $0.395 an endpoint-hour and $0.065 a GB, which a beta deployment cannot carry, and cannot tell one session's list from another's on a shared interface. The gateway on the node does both for nothing more than its host.
- **`runHookPayload` for the session's secrets.** It is a parameter of the run's API call, which an account's audit may record.
- **Nested-virtualisation EC2 as the managed backend.** It needs a host kept running, whose idle hour is the whole host's, and started slower; it stays billet's own backend for deployments that keep KVM hosts (#1030).

## Consequences

- A MicroVM image is built per golden, in AWS, in about six minutes; a session of a context runs on the image version its context was pinned on while that version is published, as a golden is.
- A profile crosses the endpoint at about 9 MB/s: a typical sign-in's pack in well under a second, the 256 MiB bound in about 30 s, within a save's bound.
- The node needs `lambda:RunMicrovm`, `GetMicrovm`, `ListMicrovms`, `SuspendMicrovm`, `ResumeMicrovm`, `TerminateMicrovm`, `CreateMicrovmAuthToken` and `PassNetworkConnector` (the last on every connector it names, AWS's own managed ones included; without it a run is refused).
- A MicroVM's `/dev/shm` is 64 MiB.
- The gateway's own resolver is now in a session's path: one lookup timed out once in the measurement, and it is retried, never answered with a guess.
- **Lambda MicroVMs for billet's builds** (#1031's question 9): Docker runs in one with `ALL` capabilities, without cgroup controllers for its containers; an image the size of billet's guest image does not build on a 4 GB baseline; a MicroVM lives eight hours and attaches no block device. Whether it is a build backend is an issue of its own.
