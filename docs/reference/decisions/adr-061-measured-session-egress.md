# ADR-061: A browser session's egress address is measured by the edge, from the session's own namespace, as it starts

Accepted, 2026-12-14. Issue [#1565](https://github.com/billet-dev/billet/issues/1565), the first of its parts; the design is on the issue, approved by billet-manager on the reference deployment's owner's behalf.

## Context

#1565 asks that a browser context return to the address its last run left from, that a context be able to refuse any other address, and that each run's address be recorded beside whether its site kept it signed in. All of that rests on knowing where a session's traffic left from. A session on a Firecracker node leaves from its node's host, masqueraded by its namespace and then by the host, by whatever routes and translation the host's network applies; a session on a Lambda MicroVM leaves through its node's gateway ([ADR-057](adr-057-managed-browser-backend.md)). Neither address is something billet holds: an operator could declare one, and a node could say one, but a declaration is wrong as soon as a host's address, its route or its NAT changes, and nothing a guest says is believed.

## Decision

**A session's address is billet's measurement of that run.** As a session's network is made, after its namespace routes out through the host and before its egress list is attached or its guest exists, its node dials the edge's probe (`POST /browser/egress-probe`) from inside the namespace and presents the session's probe, 32 random bytes the controller made for the session and sent on its start (wire 122). The edge records the source address of that connection against the session, once, only a public address (by `workspacenet.IsPublic`, the rule a session's own egress is held to), and only within an hour of the probe's making. The dial is the node's, from the session's own network: its source is the namespace's own address, translated by the host's rules and routes as the guest's traffic will be once the namespace's own rules put it on that address too; nothing of the guest's exists yet, so nothing it says enters the measurement. The trust rests on the node, as everywhere else in billet: it holds the probe, and could present it from anywhere.

**The operator turns it on, and their word is that the edge sees its peers.** `server.browsers.egress_probe` is off by default. An edge behind a proxy (an identity-aware proxy among them) sees the proxy's address for every probe, which would be recorded as every session's; the setting is the operator's statement that the edge terminates its own connections. It needs `server.edge.applications` and an https public URL, which a node verifies by the system's roots.

**Bounded, and never holding a start.** A probe is bounded to three seconds (`provider.EgressProbeWithin`), and one that fails, is slow, is refused or answered anything but 204 is logged, leaving that session's address unknown. An edge address the host keeps every session from (one that is not public, the node's own, or on a network the host is on) is never dialled, since the host's rules would drop it and the probe would only wait out its bound: the edge must be reachable at a public address off the node's host and its networks. A session whose node is older than wire 122, or runs no Firecracker session, is unknown too. Only a strict context, a later part of #1565, refuses a run on an unknown or different address.

**The probe is a credential with one power.** It records one session's address once. It is kept in the ledger as it is sent, so a start asked again sends the same one, and every rendering of it on the node is redacted.

## Rejected

- **A node's declared address** (`node.egress.address`): a claim, wrong after a host's address or NAT changes, and the one thing a strict context's refusal must not rest on.
- **A probe at a node's registration**: a Firecracker node has no session namespace then, and making one would run a session's whole network setup with no session; a registration's measurement also goes stale while the node runs.
- **A dial from the host's own namespace**: a session's traffic is the namespace's, masqueraded twice and routed by its source, which a host dial need not share.
- **A probe after the session's egress list is attached**: a listed session's rules would refuse the edge, which its list does not name.

## Consequences

Each session's read shows its measured address (`egress_address`, `egress_measured_at`). The rest of #1565 builds on it: a context's runs with their addresses and outcomes, placement that prefers a context's last address, strict contexts, and the re-login report. A session on a Lambda MicroVM is measured by its gateway, which every one of its connections leaves through ([ADR-057](adr-057-managed-browser-backend.md)): before the session's MicroVM runs, its node asks the gateway on its control channel to present the probe, which the gateway does from its own unit, through its own resolvers and its rule of what a session reaches, so the edge records the address the gateway leaves from (#1565's second part). The request itself is `internal/egressprobe`'s, shared by both, so there is one way a probe is presented.
