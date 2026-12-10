# ADR-060: An untrusted tier's runner may start from a golden, because its fork's vsock reaches nothing on the host

Accepted, 2026-12-10. Issue #1752, for [#939](https://github.com/billet-dev/billet/issues/939).

## Context

[#939](https://github.com/billet-dev/billet/issues/939) starts a tier's CI runners from a golden rather than a cold boot, each fork in a network namespace of its own (#1788). Its first version forked only trusted tiers, for the reason `Restore`'s guard gave since #508: a fork shares its golden's identity until it is proved unique, and it carries the vsock device its golden's hold was asked over. #938 made a fork prove itself unique before its release. The vsock device is the reason left, and every tier of the reference deployment is untrusted, so #939 pays off on the reference fleet only if an untrusted tier's runner may fork.

A cold untrusted guest has no vsock device: a cold launch configures one only where its tier may be attached to (`debug.attach`), which config refuses on an untrusted tier (#28). A golden build has one, since its capture asks its hold over it, and every fork restores with it. Firecracker cannot remove a device from a running VM.

## Decision

**An untrusted tier's runner may be restored from a golden, as a trusted tier's is, on the conditions below.** The vsock device a fork carries reaches nothing on the host from the guest, and the node reaches it only for the fork's release.

**What a job can do with the device is what a root process can, and it reaches nothing.** A job is root in its guest: the runner image gives its account passwordless sudo, which billet's guest relies on. So nothing inside the guest is a defense: a driver unbound before the release, or a port closed, a root job can load or open again. Measured on ubuntu-01 on 2026-12-10 (Firecracker v1.16.2, `TestRealFirecrackerARunnersForkReachesNoHostOverVsock`, a released runner's fork running as uid 0):
- it bound and listened on vsock ports of its own choosing and on ports billet's guest services use;
- every connection it opened to the host's CID was reset: ports 52, 1008 to 1011, 1024, 5152, 7718, 9999 and 65535;
- a connection to its local CID (1) timed out, and one to its own guest CID (3) failed with ENODEV. Every VMM's guest has CID 3, private to that VMM, so no other guest can be addressed by a CID at all;
- the only vsock socket in its jail, once released, throughout the probe and after it, was its own `run/vsock.sock`.

Firecracker connects a guest's connection to the host only to a process listening on the jail's `vsock.sock_<port>`, and nothing of billet's makes one.

The fork measured was a trusted tier's: a fork's vsock device, its jail and the node's dials of it do not depend on its tier's trust, and the admission of an untrusted tier's fork is tested without a host.

**The conditions, each held by code:**

- **No host listener, ever.** No process of billet's listens on a fork's `vsock.sock_<port>`, and a fork whose jail holds one is never released.
- **The node dials a runner's fork only at its hold.** It dials before the release, and for the release's own confirmation; it never dials any other port, before or after (`reachable` refuses them for a runner's record). A fork's services are a workspace's (#1788's `workspacesOwn`), and a terminal is a trusted tier's (`debug.attach`).
- **A golden carries no secret.** Its memory is every fork's, so a golden build is refused a registration, a command, a cache endpoint and its token, and anything else every fork would hold (`checkGoldenBuild`). A fork is given its own after its proof, in its own metadata.
- **A runner's fork comes only from a runner's golden.** A runner's fork restores only a golden whose scope begins `runner:` (`provider.RunnerScopePrefix`), a build of its image alone, and a capture refuses to publish an application's build under such a scope: an application's build (#518) ran a repository's code and held its token, which its memory may still carry. That refusal is the guard, never the scope's spelling: a plain capture of a build whose jail records an application is refused already, so only an image's own build is ever published as a runner's golden.
- **It is kept as a cold guest of its trust is.** Its resolver asks its own trust's bridge's dnsmasq, never the trusted one's, and the host role's abuse limits (the SMTP drop and the connection, packet and byte rates) hold the namespaced guests' `bw-*` veths under the same caps as the bridges' guests: each cap is one named budget both draw on, so the guests together are held to it (measured on nftables 1.0.9, kernel 7.0, 2026-12-10: the two drawing on one budget passed 462 packets in 8.26 s at a cap of 50/s with a burst of 50, against 395 each from two limits of their own). A tier with a hold on failure or the SSH gateway is not forked either. A tier that may be attached to is not forked, since its terminal is dialled on a port a runner's fork never is.
- **A fork is proved unique before its release** (#938), and starts cold only on proof it was never released and is gone (#1788).
- **Only on a Firecracker this was measured on.** The grounds are a measurement of one release's vsock model (v1.16.2), so an untrusted tier's runner is forked only where the VMM answers exactly a release listed in `untrustedForkMeasured`; a later release, a prerelease, or an answer that cannot be read is refused before anything is claimed, and its job starts cold. A release is added there only once `TestRealFirecrackerARunnersForkReachesNoHostOverVsock` has passed on it, its measurement added to this record, and a test holds the host role's pinned Firecracker to the list, so a bump's pull request fails until the measurement is made.

**What is accepted.** A fork's VMM emulates one more virtio device than a cold untrusted guest's, inside the same jail, cgroup and seccomp filter. The device is Firecracker's own and supported in its production; billet adds nothing that reads from it. That surface is accepted, as every other device a guest drives is.

## Consequences

- `Restore` admits an untrusted runner's fork; it still refuses every other untrusted restore (a workspace's is trusted by its own rule).
- #939's runners still fork only where the tier's egress is a list (#1751) and the node runs no registry mirrors, until those land; every reference tier is untrusted and open, so #1751 is on the reference fleet's path too.
- A change that adds a host listener on a guest's vsock, or a dial of a runner's fork past its release, changes this record.
- The measurement is in [#1752](https://github.com/billet-dev/billet/issues/1752).
