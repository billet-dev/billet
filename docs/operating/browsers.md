# Browser sessions

An application's browser session ([#1022](https://github.com/billet-dev/billet/issues/1022)) is a Chrome an application drives over CDP, for its end users, on this deployment's Firecracker nodes: a fork of a browser golden in a network namespace of its own, started from a fresh profile (or from one of the application's [browser contexts](applications.md#browser-contexts)), and destroyed after its run. This page is the operator's side: turning sessions on, the nodes that run them, their goldens, and what a session costs and how it ends. What an application does with its key (starting a session, driving it over CDP, handing an end user a live view) is in [Applications](applications.md#browser-sessions), and why it works as it does in [ADR-047](../reference/decisions/adr-047-browser-sessions.md).

## Turning sessions on

Sessions run where the control plane has `server.browsers` ([configuration](../reference/configuration.md)) and its edge serves applications' keys ([The edge](edge.md), [Applications](applications.md#turning-keys-on)). Absent `server.browsers`, no new session is accepted; a session an earlier configuration already placed is still started or released as it was asked, and settled. The block names:

- `golden_images`, the only images a browser golden may boot: an image carrying the browser engine and the licensed `google-chrome` component ([guest images](guest-images.md), [ADR-042](../reference/decisions/adr-042-browser-engine.md)), which the node that pulled it accepted (in its own `images.accept` or the control plane's) when it completed the image;
- `max_vcpu` and `max_memory`, which bound a golden's shape, and so every session restored from it;
- `sites`, the sites a session runs at, each one of the deployment's `sites:`, written once (absent, every site; a key written with no list, or an empty entry, is refused): a session is placed only on a node registered at one of them and its start delivered only to a process at one, and a browser golden is built only at one; a session not yet recorded running at a site the list no longer names is released (`site_not_offered`), ending on its VMM's proof where its node took its start, while one recorded running runs on until it is released. A node's site is its own configuration's word (`node.site`), which its control plane holds to a declared site and its store, so this keeps sessions off a node only as far as that node says where it is. A deployment that keeps its end users' sessions off a home node lists the sites its other nodes are at, and the home node names its own. When the list narrows, build the browser goldens again at a listed site and retire those kept only at a dropped one: no session is placed from those, and a context pinned to one starts none until it is retired;
- the timeouts, each at least `30s`: `idle_timeout` (`5m`) and `lifetime` (`1h`) when a request names neither, `max_idle_timeout` (`30m`) and `max_lifetime` (`24h`) as the most one may name, `interactive_idle_timeout` (`15m`, up to `max_interactive_idle_timeout`, `2h`) for a session its request marks `interactive`, and `start_timeout` (`3m`) for a start not proved by then.

A timeout only asks for the session's release: it ends when its VMM is proved gone, never on the clock.

### A deployment that runs browser sessions alone

A control plane that runs no GitHub Actions job says `server.jobs: false` and names no tier ([configuration](../reference/configuration.md)): it runs no scale-set listener and nothing of GitHub's, rather than refusing to run with nothing to listen for, but still reaps abandoned leases, keeps its retention, delivers owed alert notices and drives its rollouts, and `billet check` says `jobs     none`. Everything else of a control plane is as it is: its ledger, its edge and the applications' API, browser sessions and contexts, events and webhooks, and its nodes over the wire. It may keep its `github:` target, for applications owned by GitHub accounts its installation proves and an edge people sign in to ([#2198](https://github.com/billet-dev/billet/issues/2198)), or serve no GitHub at all ([ADR-065](../reference/decisions/adr-065-a-deployment-with-no-github.md)), below. A tier named beside `server.jobs: false` is refused, since a tier no listener runs would strand its scale set unseen.

```yaml
server:
  jobs: false
  browsers:
    golden_images: [ubuntu-2404-x64@verified]
```

**A deployment with no GitHub at all** ([ADR-065](../reference/decisions/adr-065-a-deployment-with-no-github.md), [#2199](https://github.com/billet-dev/billet/issues/2199)) names `server.jobs: false` and no `github:` section and no `targets:`. It trusts nothing of any other deployment: its operators are whoever runs its host, its applications' owners are names those operators give, and its edge signs nobody in.

```yaml
server:
  listen: 127.0.0.1:7717
  state_dir: /var/lib/billet/server
  max_vcpu: 64
  max_memory: 256GiB
  jobs: false
  browsers:
    golden_images: [ubuntu-2404-x64@verified]
  edge:
    listen: 0.0.0.0:8443
    allow_remote: true
    public_url: https://browsers.example.com
    tls: {cert_file: /etc/billet/edge.crt, key_file: /etc/billet/edge.key}
    applications: {}
```

Register an application with an owner you name, and make it a key: `billet applications create --name backend --operator-owner platform`, then `billet applications keys create backend --scopes browser:sessions,browser:live-view`. The edge serves the application routes, the live views and the anonymous viewer page; a person's sign-in answers that there is nothing to sign in with. `billet check` says the control plane serves no GitHub, `billet local up` starts it on its configuration's word (never under `BILLET_MAINTENANCE`), and `billet local backup` writes an archive that says it has no App key, which restores only beside a configuration with no GitHub either. The configuration refuses what is GitHub's: workspaces (a `server.workspaces` block holding its `network` alone is kept, for the sessions' egress rules), a token broker, pull-request comments, a model credential for agents, the SSH gateway, the edge's GitHub sign-in, its tokens and fleet view, any issuer, and previews or push on its edge. A scale set the ledger still records from when the deployment served GitHub is reported at every start: remove it with `billet teardown` from a configuration that serves its target.

## The nodes that run them

A session runs only on a Firecracker node at wire 90 or newer, the first that refuses it what a workspace is refused ([#1469](https://github.com/billet-dev/billet/issues/1469)), that said it runs them; a session an older node started runs on there until it is released, refused only what the host's rules around every workspace refuse. A node works that out when it starts and, while it says it runs none, again after each sweep, every five minutes; once it says it runs them it says so until it restarts. It checks again before each launch, and refuses one it cannot start. A host that ran sessions and says it runs none as it comes back, because its store does not answer yet for instance, is read as still starting for fifteen minutes from the first registration that says so, however often it restarts meanwhile: a session with a list of allowed hosts that only it could run is answered `503` with `Retry-After` for that long, and `501` after. A control plane that restarts in that time forgets it, and answers `501` until the host says it runs them. It runs them when all of these hold:

- `node.firecracker.workspace_network` is set, the range a session's veth takes its address from, as a workspace's does ([Workspaces](workspaces.md#firecracker));
- its egress host is ready, since a session's egress is a full workspace's ([Egress](egress.md));
- no route on the host conflicts with the range, and the host's rules around a session's namespace are in force;
- its provider has a root disk that restores goldens, and names the golden store it shares through.

Where `server.workspaces.network.egress.require_own_address` is set, a session, and a browser golden's build, is placed only on a node whose newest registration said it learned its own public address and refuses it, and its start is handed only to a process that said so ([#1511](https://github.com/billet-dev/billet/issues/1511), [Workspaces](workspaces.md)); a node that learns its address starts no session until it has learned one, and is placed none meanwhile, whether or not that is required. A start asked again of a node whose process has since said less is held and answered not attempted, and the session stays `starting` until its start's timeout releases it.

A session is placed only on such a node at a site `sites` names (when it names any), whose golden store is its golden's and whose fingerprint for the golden's image is the golden's exactly, and, until the golden is shared through its store, only on a node holding a copy of it.

A session's network is a namespace of its own, and its egress is a full workspace's ([#1469](https://github.com/billet-dev/billet/issues/1469), [Egress](egress.md)): every public destination, so it reaches whatever site its application sends it to, and refused, at every start and again at every sweep, what every workspace is refused. Its own chain refuses the IPv4 ranges no workspace opens a connection into (`10.0.0.0/8`, `100.64.0.0/10`, `169.254.0.0/16`, `172.16.0.0/12` and `192.168.0.0/16`), every network its host's interfaces and link routes are on (a LAN the host is on, even a public one), the node's own public addresses where `node.egress.own_address` learns them, IANA's special-purpose ranges, and `server.workspaces.network.egress.deny`; it resets each such connection at once and records it as the session's refusal, as it does DNS to any resolver but its own. A session held to a list of allowed hosts ([#1031](https://github.com/billet-dev/billet/issues/1031), [Applications](applications.md#allowed-hosts)) reaches less: its resolver answers only the list's exact names (and the names their answers pass through, whose addresses are theirs), its chain admits only the addresses they answered and only over TCP, so UDP to a listed host's address (QUIC, a STUN request) is refused and recorded too, and its Chrome is started under a managed policy blocking navigation to every URL but those hosts' and the engine's own loopback page, with QUIC off and WebRTC sending no UDP but through a proxy; such a session is placed only on a node at wire 95 or newer, and an older engine in its golden refuses its start, which fails the session rather than running it without its list, so a deployment rebuilds its browser goldens from a current guest image before it names lists. The two layers hold different things, measured on a real node on 2026-12-06 (`TestRealFirecrackerHoldsABrowserSessionToItsAllowedHosts`): Chrome's policy refused every navigation to an unlisted host, to a listed host's subdomain, through a listed host's redirect to an unlisted one and to a listed host by its address, each with its own `ERR_BLOCKED_BY_ADMINISTRATOR`, but a page's own `fetch` of an unlisted host went through it, so what keeps a page's requests to the list is the node's rules, which refused an unlisted name, an unlisted address and UDP to a listed host's address. Two names served from one address are one address to the node's rules, so the node also redirects a listed session's TCP to a gateway of its own ([#1641](https://github.com/billet-dev/billet/issues/1641)): a TLS connection is carried only when its server name is a listed host, and a plain request only when its Host is, each to where the gateway itself resolves that name over IPv4, never the address the session chose, and refusing, for each new connection or request, what the last write of the session's own rules refused (a closed session's gateway refuses all); a connection that names nothing the gateway can read (Encrypted Client Hello, another protocol, a plain WebSocket upgrade, a protocol whose server speaks first) is refused, as is mail's port 25. It judges a connection by its TLS server name, not by the bytes inside it, so a client that sends a listed name and asks for another host inside the encrypted stream (domain fronting) is held only by what the listed host's own server agrees to serve. Its refusals are logged by kind on the node and not counted in the session's own record of refusals, which counts what its rules refuse; and the operator's per-guest limits in the host role's forward chain (connections, bytes) do not see a listed session's TCP, which the node carries from its own address ([#2080](https://github.com/billet-dev/billet/issues/2080)). A workspace's list (which adds GitHub's runner endpoints) is never a session's, and a node refuses a command that names one. The host's forward chain around every workspace namespace (in `inet billet_workspace`) refuses the internal ranges and the host's networks again, so a session whose own chain were gone would still reach none of its host's neighbours, and it also drops a session's traffic to the workspace range and the guests' bridge networks, and holds what it may send the host itself to what a session needs; IPv6 never leaves the namespace. A node that cannot read its host's networks starts no session, and one whose session's rules are not proved in force at a sweep closes the session's network until they can be written again. A start asked again (its answer lost) that finds its fork running is answered by it only while the node serves the fork's rules exactly as the start names them, a full workspace's or its list of allowed hosts, refusing the deny list configured now; otherwise the fork, which no client was ever given, is ended and restored afresh, and should that restore fail, the session fails rather than waiting. What its resolver answered and what its chain refused are kept on its node, as a workspace's are, and reported nowhere else. The deny list is `server.workspaces.network.egress.deny`, the one every workspace is refused; a deployment that runs sessions and no workspace has no such list yet, and sessions there are refused the rest.

A session's egress address, where `server.browsers.egress_probe` is set, is measured as it starts ([#1565](https://github.com/billet-dev/billet/issues/1565), [ADR-062](../reference/decisions/adr-062-measured-session-egress.md)): after its namespace routes out through its host and before its list is attached or its guest exists, its node dials the edge's probe from inside the namespace, and the edge records the public address the connection came from as the session's. It is billet's measurement of that run, never a node's or a guest's word, and a session's own read shows it (`egress_address`). The probe takes at most three seconds; one that fails or is slow leaves the session's address unknown and holds its start no longer. Turn it on only where the edge terminates its own connections (its own `tls`, no issuer's `assertion`): an edge behind a proxy sees the proxy's address for every session. And only where the edge is reachable at a public address off the node's host and its networks, which a session is refused: a node never dials an edge it keeps sessions from, so a deployment whose control plane shares its node's host or LAN measures nothing. A node below wire 122 measures nothing, and its sessions' addresses are unknown. A session on a Lambda MicroVM is measured by its gateway, which every one of its connections leaves through: before the session's MicroVM runs, the gateway presents its probe from its own unit, through its own resolvers, at the edge its own file names (`edge_origin`), the one place it reaches that a session never may ([Browser gateway](../deploying/browser-gateway.md)); a gateway that names no edge, or is too old to present a probe, leaves the address unknown. The address measured is IPv4's: a gateway host that also holds a global IPv6 address reaches some sites from an address the probe does not measure (#2091).

A node runs sessions' starts beside its command loop, as many at once as it runs job launches (four on Firecracker, one everywhere else), and the control plane asks each starting session of its node on a worker of its own, so a burst of sessions on one node starts together rather than one after another ([#1132](https://github.com/billet-dev/billet/issues/1132)). A start holds its command through the restore, the uniqueness barrier and Chrome's own start, 6.6 s to 17 s on the reference node at a load of 26 to 41, most of it Chrome's first starts from a fresh golden; four started at once there in 7.8 s, 30 a minute against 8 one after another ([the browser sessions record](../reference/records/browser-sessions.md#what-a-node-can-start-in-a-minute), measured 2026-12-06). A start asked again of a session still starting waits behind the first, and every command the node runs in turn, a destroy or a save among them, and the node's own sweep, waits for the starts in flight, so none acts on a session halfway started.

A session's node need not be bare metal. A Firecracker node on an EC2 nested-virtualisation type runs sessions the same way ([A pool of rented hosts](bare-metal-pool.md#bare-metal-or-a-nested-virtualisation-type) says which types are probed). On a quiet `m8id.xlarge`, five sessions took 6.5 s to 12.0 s from the launch to a usable CDP endpoint, of it 3.3 s to 8.8 s the restore and 2.9 s to 5.3 s Chrome's start, and the browser golden built in 78 s; on a quiet `m8id.4xlarge`, 7.1 s to 7.4 s, and the golden in 22 s (2026-12-05, [the browser sessions record](../reference/records/browser-sessions.md)). On a quiet `m8id.metal-48xl` of the same CPU, 5.9 s to 6.9 s, its restore about a second quicker and Chrome's start no quicker. Such a host holds back what its own Ceph and node were measured to hold, so an `m8id.xlarge` or `m8i.xlarge` offers 3 vCPU and 10 GiB: one session of a 2 vCPU, 4 GiB golden, its vCPUs binding first. Choose a larger size for more at once.

## Browser goldens

A session is restored from a browser golden, built once from one of `golden_images` and captured at its hold, as a workspace's golden is ([Workspaces](workspaces.md#goldens)); it has no repository, and no workspace is restored from it. On Firecracker a browser golden is built with at least 1.5 GiB of memory: a guest from an image since #2156 runs each launch in a cgroup of its own, bounded by the guest's memory less 512 MiB for the rest of the guest and 256 MiB for the engine, and its engine refuses to serve where that leaves a launch less than 256 MiB. Each session's node logs whether its engine ends its launches by their cgroups or by its older sweep of the browser account.

```bash
billet workspaces goldens build --browser --image ubuntu-2404-x64@verified --vcpu 2 --memory 4GiB --by alice
billet workspaces goldens
billet workspaces goldens retire <golden>
```

A session that is not a context's is restored from the newest published browser golden it can be placed from (one just published may not yet be on a host that runs sessions, so an older one starts meanwhile), at that golden's shape. A session of a context runs on the golden its context is pinned to while that golden is published, and answers that golden's placement, even while a newer one has room; a pinned golden the configuration no longer offers starts none of its context's sessions until it is retired or offered again ([ADR-046](../reference/decisions/adr-046-browser-contexts.md)). Build a new golden when the image moves (a new Chrome, a new engine), and retire the old once nothing needs it: a golden is removed only once nothing restored from it is still charged.

## What a session costs, and how it ends

A session is charged to its node as a workspace compute of kind `browser_session`, at its golden's vCPUs and memory, from its placement until its VMM is proved gone, and to its application's quotas (`concurrent_sessions` and `sessions_per_minute`, [Applications](applications.md#quotas)) in the same transaction that records it. Every capacity sum, every drain and every compute barrier counts it, and a node never sweeps it or recovers it as an orphan.

It moves through `starting`, `running`, `releasing` and then `released`; one whose VMM is proved gone with no start ever recorded for it ends `failed`, whether its node proved it started nothing or its release was carried out before a start was proved; one whose start proof arrives while its release is under way records the start and ends `released`. It is asked to release:

- on its application's request;
- after its idle timeout, the time since its last activity (a CDP connection open or in use, or a live view open), or since its node came back, whichever is later ([While its node restarts](#while-its-node-restarts));
- at its lifetime;
- when its start is not proved within `start_timeout`;
- when its application is removed;
- when its site leaves `sites` before its start was recorded (`site_not_offered`);
- when the saved version its start is to restore went with its deleted context, or is kept in a store whose identity is not this control plane's (`context_unavailable`); a store this plane is no longer configured with at all is could-not-tell, and asked again.

Deleting a context ends what its saved versions can give: a session admitted to start from one is released when its start finds it gone (`context_deleted`). It releases nothing else: a session already running from the context runs on, and one admitted from a context with no saved version yet may still start, until something above asks for its release, so release them explicitly when you mean them to stop. A context whose persisting session is running cannot be deleted.

### While its node restarts

A running session's browser runs on while its node's process, or the control plane, restarts (a Firecracker host's own reboot ends it), but nobody can reach it: its connections and live views close, and can be opened again once the node is back. What its deadlines do meanwhile ([#2318](https://github.com/billet-dev/billet/issues/2318)):

- **Its idle timeout** never passes while the control plane holds its node out of contact, and starts again, whole, when the node registers: after its own restart, the control plane's, or a silence, or to say it can do more than before. A session nobody comes back to is asked to release one idle timeout after that, and a host that sleeps when idle may sleep once it has saved and stopped. A node that goes silent without saying it stops (its network lost) is held in contact until the control plane gives it up, after three to five minutes, and a session's idle timeout may still pass in that time.
- **Its lifetime** runs on. A session that reaches it while its node is away is asked to release then, and ends once its node is back to prove it.
- **A release's save** waits for its node, and has its whole `save_timeout` again when the node registers ([#2557](https://github.com/billet-dev/billet/issues/2557)), but no longer than an hour from when the release was asked (or `save_timeout`, where that is longer). Meanwhile the context is held, and another persisting start is refused `409 context_not_ready`, saying that it waits for a host. A save its node never came back for in that time, or whose browser ended meanwhile (its host rebooted, or its backend's own limit on a VM's life passed), is lost (`save_lost`), its application is told (`context.save_failed`), and its context keeps the version it had. A node that goes silent without saying it stops counts as there until the control plane gives it up, so a save may still run out of time in those minutes.

So an upgrade or a restart loses a save only if the node is not back in time to finish it within an hour of the release, or goes silent in the last minutes of the save's time. Before a reboot, which ends its browsers, end the persisting sessions whose sign-ins matter and wait until each reads `released` and its context's new version is ready. `billet drain --node NAME` stops new sessions being placed there meanwhile, but a drain asks no session to release: with `--wait` it waits for the host's jobs and for the saves of sessions whose release was already asked, each no longer than its save may take, names those that were not saved, then names the sessions still there and exits 3.

Its application is told each of these as an event, in the transaction that records it: its start, a release its idle timeout asked for, its end (`session.ended`, or `session.failed` for one that never ran), a save made ready or lost, and a live view opened ([Events and webhooks](applications.md#events-and-webhooks)).

A release asks its node to stop the VMM, and waits for the node's proof that it stopped; a node that does not answer gives none, and the session stays `releasing`, or `starting` with its `release_reason` already set when its start was handed to a node that has not answered since, charged either way until the proof. A session whose start was never handed to a node needs no proof. Apart from a release, a running session whose node answers twice, across a grace, that it has no such instance is settled as gone. A running session that persists to a context saves its profile first, while it is `releasing` (one that never started has nothing to save, and simply no longer persists): a save not done within `save_timeout`, counted again from its node's return if it went away, fails, and the session is released without it (`save_lost`), its context keeping the version it had. A revoked key ends the key's CDP connections and live views, never the session.

## Keeping contexts signed in

`server.browsers.contexts.keep_alive` lets applications keep their contexts signed in ([Keeping a context signed in](applications.md#keeping-a-context-signed-in), [ADR-054](../reference/decisions/adr-054-context-keep-alive.md)); absent, a keep-alive is refused. Each keep-alive's slot starts a whole session: placed, charged and counted against its application's quotas as any session is, on a node at wire 91 or newer (whose engine runs the probe), for up to its `lifetime` (10 minutes by default) but usually under a minute, released as soon as its probe answers. Its save, on a proved sign-in, writes a version to the context store like any persisting session's.

What it costs is bounded in three places:

- `min_every` (6 hours by default, at least an hour) is the most often an application may ask for any one context;
- `max_per_window` keep-alive sessions at most start within any `window` (60 an hour by default), across every application; a slot past the cap waits for room, and slots are spread across a window's jitter so contexts set together do not start together. Every keep-alive session reaches its site from its node's address until a run records its own (#1027), which is why the cap is the deployment's. On a deployment whose host stops when idle (`server.idle_stop.wake`), slots are not spread: each regular slot falls on a whole multiple of its interval, counted in UTC from 1970-01-01 (every 6 hours is 00:00, 06:00, 12:00 and 18:00), plus an offset under ten minutes that is its context's own, so one wake serves every context on that interval or on one that divides it. A first slot, or one after a retry, may so come much sooner than an interval, and never later. More contexts due than the host has room for run in turn, the most overdue first, and the host stays up until the last has run; one that has found no room for an hour is tried again after its back-off instead, an hour counted once from its first refusal, whatever restarts, or is set again with the same interval and probe, meanwhile. While `max_per_window` lets none start, the host may stop, and is woken for the slot that waits when the window has room, or sooner for another that comes due first;
- `probe_timeout` (60 seconds by default, at most 2 minutes) bounds each probe, and a session whose probe is not answered within twice that is released.

A keep-alive's session is the control plane's: it is listed with `keep_alive` and refused to CDP, a live view and an application's release. Its runs are kept 30 days, and `GET /api/v1/browser/contexts/<id>/keep-alive` says the newest. A keep-alive paused `not_offered` names a context pinned to a browser golden whose engine does not probe: retire that golden (`billet workspaces goldens retire`), and the context moves to the newest on its next persisting session.

## A sharp live view on a high-density screen

A live view is a picture of the session's window, at the identity's `scale`: at the default of 1, a 1280x800 window is a picture about 1280 pixels wide, which looks soft on a screen of two pixels a point. **For a session a person will watch, set `scale` to 1.5.** The picture is then 1920 pixels wide, which is the most billet sends on a side. An `identity` is given whole, never `scale` alone; this is the default one at 1.5:

```json
{
  "identity": {
    "locale": "en-US",
    "languages": ["en-US", "en"],
    "timezone": "UTC",
    "screen": {"width": 1920, "height": 1080},
    "window": {"width": 1280, "height": 800},
    "scale": 1.5,
    "device": "desktop",
    "mode": "headful",
    "rendering": "software"
  }
}
```

A session in no context takes it as it starts (`POST /api/v1/browser/sessions`). **A context takes it when it is created** (`POST /api/v1/browser/contexts`) and keeps it: its sessions are started without an `identity`, and a context made at 1 stays there.

Measured on 2026-12-23 with a 1280x800 window and 2 processors, which is what a Lambda MicroVM session can burst to ([#2454](https://github.com/billet-dev/billet/issues/2454), which has 4 processors too):

| `scale` | Picture | A picture of a still page | A key pressed to its picture, median | Pictures a second while the whole page moves |
|---|---|---|---|---|
| 1 | 1280x713 | 102 kB | 26 ms | 21.5 |
| 1.5 | 1920x1070 | 165 kB | 50 ms | 11.3 |
| 2 | 1920x1070 | 166 kB | 149 ms | 6.7 |

So 1.5 costs pictures: about half as many a second while the whole page moves, as in a fast scroll or a video, and about 25 ms more on a key. These times are the browser's alone, without the network. They were taken in a container: no real MicroVM was measured, whose processor falls to its baseline once its burst is spent.

- **More than 1.5 is worse at this window**: the picture is no larger, and the browser draws more to make it. For another window, keep the longer side of the page's own area, in CSS pixels, times the scale to about 1920.
- **Sites see it**, as `devicePixelRatio`.

## A phone's identity and frames of other sites, from Chrome 159 on

A session can be given a phone's identity: `"device": "compact"`, with a `viewport`, `touch_points` and a `scale`. From Chrome 159 on, at any `scale` but 1, a frame of another site inside the page gets the wrong size: 300 CSS pixels wide at scale 2.625, it is 114 wide to the page in it. That page is drawn small, and a tap lands beside what it was on. Some sign-in and payment forms are in such frames, and may not be usable there at all.

It is [a bug in Chrome](https://issuetracker.google.com/issues/590532657) ([#2757](https://github.com/billet-dev/billet/issues/2757)). Chrome 158 and older do not have it, 159 does (measured with 159.0.8154.112), Chromium's tracker reports it for 160 and 161 too, and no fix was released on 2026-12-29. A desktop's identity is not affected: tested at 1280x800 at scale 1 and 1.5, and at 500x960 at scale 2, by tap and by click in fields at the top and the bottom of such a frame.

**Which Chrome a golden has:** `billet workspaces goldens show <golden>` names it in its `passkeys:` line, once a session has started from the golden, and a running session says it in the API as `guest_report.chrome`. A golden keeps its Chrome. One built again from an image whose Chrome is newer brings that one in, so building a golden again can bring the bug to a deployment that had 158.

**Until Chrome is fixed, the scale is a choice between two harms:**

- **Keep the phone's real scale** unless your sites need a form in another site's frame. It is what a site expects of a phone.
- **Set `scale` to 1** if they do. Such frames are then right, and the live view's picture is the same size and as fast (measured 2026-12-29). But the page reads a `devicePixelRatio` of 1, which is very unusual for a phone, and a site that judges its visitors by such values may ask for more checks or refuse the sign-in.

A context keeps the identity it was created with, so changing the scale means a new context and signing in there again.

## Passkeys in a session

A session's browser refuses every passkey request, to sign in with one or to create one ([#2452](https://github.com/billet-dev/billet/issues/2452)). Chrome's own passkey dialog is not part of the page, so a live view cannot show it, and it takes the clicks and keys meant for the page. The site is told `NotAllowedError` at once, as when a person presses Cancel, and the person signs in another way it offers. No passkey is ever made: it would be lost with the browser. A site that offers only a passkey cannot be signed in to in a session.

A site reads the same passkey support from the browser as before. It could notice two things: the refusal comes in milliseconds, sooner than a person could press Cancel, and a passkey offered in a field's autofill (a conditional request) is refused where Chrome would leave it waiting.

The refusal is the engine's, in the billet a browser golden carries: after upgrading to a release with it, build the deployment's browser golden again.

A later Chrome could stop refusing, without an error. A Lambda MicroVM browser image is checked for that as it is built: its validation starts Chrome once and asks it to create a passkey and to sign in with one, and an image whose Chrome does not refuse both at once, or whose answer could not be read, fails its build. The golden already serving is left as it is. The failed golden says only that its image did not build, and points at [the likeliest causes and how to read the build's log](../deploying/aws-lambda-microvm.md#when-an-image-does-not-build).

A Firecracker node's golden is not checked at its build, which never starts Chrome, and a MicroVM image built before v0.90.0 was not either. So the first session started from any browser golden is asked, whichever node runs it, before anyone reaches it, and the answer is kept for the golden, since every session of a golden runs the same Chrome. The question adds a fraction of a second to that one start. A Chrome that seems not to refuse is asked twice, a few seconds apart, before that is believed. When the browser does not answer, that start waits up to about a minute more, or longer if the whole guest stops answering, so a deployment whose `server.browsers.start_timeout` is under two minutes could lose it. It is asked by a node at wire 143 or newer, and never of a session that records its hostnames. What the answer does:

| Answer | What happens |
|---|---|
| Refused | Nothing more. |
| Not refused | No new interactive session runs on the golden, since a dialog could take a person's clicks unseen. The session that found it is released as `passkeys_not_refused` if it is interactive. A start tries your other goldens, but a context's tries only the one it was saved on until that is retired. When every golden was refused for this, it is answered `409`, naming the newest and its Chrome; when some were refused for another reason, the answer gives those reasons, or says there is no room. A live view of a session started from it since is answered `409` too, marked interactive or not. A session already running when this was found is not ended, and may still be given and reopen live views. Keep-alives, other sessions nobody watches, and CDP go on. Build another golden from an image whose Chrome refuses, and retire this one ([what that does to saved sign-ins](#replacing-a-golden)). A host overloaded for the whole check could cause this answer wrongly: `billet workspaces goldens recheck-passkeys <golden>` forgets it, and the next session started from the golden on a host that can ask asks again; a session refused live views by the old answer stays refused them. |
| Its engine is too old to be asked (a golden built before v0.90.0) | Every session still runs, and a passkey dialog can still freeze a live view. Build the golden again from this release's image. |
| Could not tell | Every session still runs, and a start at least an hour later asks again (sessions with allowed hosts and those without are counted apart). A golden built by an older release cannot answer for a session with allowed hosts, so if this stays, build it again. |

`billet check` lists every published browser golden that is not proved to refuse, and `billet workspaces goldens show` says what is known of one.

### Replacing a golden

**Replacing a golden keeps saved sign-ins, if the new one's Chrome is the same build or newer.** Build and publish the new golden, see a session start from it, then retire the old one. A [context](applications.md#browser-contexts) saved on the old one keeps its profile: its next session, a keep-alive's included, starts from that profile on the newest golden, and its next save moves it there for good. Until the old one is retired, the context's sessions try that one alone. Three things to know:

- **Never replace it with an older Chrome** where sign-ins are to be kept. Chrome cannot open a profile a newer build wrote, and billet keeps no save made by an older one, so nothing those sessions do is saved until a golden with a Chrome at least as new is published.
- **Retired with no newer golden published**, the context's sessions are answered `503` and its keep-alives miss their slots. They try again ten minutes later, then less and less often, up to the keep-alive's own interval, so a sign-in could lapse even after one is published.
- **No event tells the application of the move.** The site sees a newer browser, so it could ask the person to sign in again; a keep-alive that finds so tells the application, as always (`context.needs_sign_in`).

## Dialogs and prompts in a session

Chrome draws some of what a page asks for in windows of its own. They are not in a live view's picture, and some of them take every click and key until they are answered ([#2452](https://github.com/billet-dev/billet/issues/2452)). What happens to each:

| What the page does | What a person sees, and what the site is told |
|---|---|
| `alert`, `confirm`, `prompt`, or asking before it is left | The live view shows the dialog, and the person holding input answers it. Other viewers see it and that it waits for an answer. The site is told what the person chose. |
| A passkey, to sign in or to create | Refused at once ([above](#passkeys-in-a-session)). |
| `print()` | Nothing opens, and the page goes on. An application can still save a page as a PDF over CDP. |
| Sharing the screen | Refused at once, as when a person presses Cancel. |
| Location, notifications, clipboard, fonts, MIDI, Bluetooth, choosing a file | Chrome's own prompt opens where nobody can see it, and the site waits for an answer. The page still takes clicks and keys. |
| HTTP sign-in (the browser's own user name and password window), for a page or a frame | The live view asks for the user name and password, and the person holding input signs in or cancels ([below](#http-sign-in)). |
| A link that opens another app (mail, phone, Zoom, Teams, Slack and other common ones) | No app opens, as there is none in a session, and the page goes on. |
| Signing in with an account of another site, through the browser's own account window (FedCM), as some "Sign in with …" buttons do | The live view lists the accounts, and the person holding input chooses one or cancels ([below](#choosing-an-account)). |
| Paying with an app Chrome would install when asked, as Google Pay's button can | No window opens. The site is told at once that the payment method is not supported, and many sites then open a page of their own to pay on. One that offers no other way to pay cannot be paid on in a session, and no setting changes that. |
| HTTP sign-in for a script's request (`fetch`) or an image, a link to an app billet does not know | **Not handled yet.** Chrome's window takes the page's clicks and keys and the live view does not show it. A second after a click that never reached the page, the live view says so. |

A dialog nobody answers stays open, as it would on a person's own screen, until someone joins with input or the application answers it over CDP with `Page.handleJavaScriptDialog`. Many CDP libraries dismiss dialogs on their own while they are connected to the page; the live view then takes the dialog away too.

Have one or the other answer, not both: if an application's client answers a dialog at the same moment as the person, the person's answer can reach the next dialog the page opens.

### Typing a password in the live view

What a person types or pastes into a password field is written there in one step. If some of it could not be written, the live view says so and takes no more typing until the person clicks, taps or presses Tab. The field may then hold part of the password, or hold it twice, so they should clear it before typing again.

- **If a page moves on by itself while you are still in a password field, what you type next is not sent**, and the live view says so. Click or tap where you want to type, or press Tab. After you press Enter, or click elsewhere yourself, you can type on as usual. If the page takes long to answer, typing stops until it does. If the page then asks for a code, wait until you see the field. A field that sends itself off once it is full, such as a code shown as dots, may need one click on the next page before you type.
- **It needs a golden built with this billet.** It is done in the browser's own guest, so build the golden again to get it.
- **The page hears of it by its `input` event**, and not by `beforeinput` or `textInput`. That is so for password fields alone.

### HTTP sign-in

Some sites ask for a user name and a password over HTTP itself, and Chrome opens a window of its own for it.

- **A page's own sign-in** never holds up a navigation. The site's 401 page loads at once, and the live view asks for the user name and password over it. Signing in loads the page again with them. Cancelling leaves the 401 page. Someone who joins later is still asked, until the page moves on.
- **A frame's sign-in** keeps that frame waiting until it is answered, as it does in Chrome.
- **An application can answer instead**, over CDP with `Fetch.enable` and `handleAuthRequests` on the page: Chrome then asks the application and not the person. Allow a second after attaching to a page before navigating it to such a site. In that second the person may be asked instead. If the page is loading as you attach, allow two seconds after it has loaded; a sign-in in a frame that a person is already being asked for has to be answered first.
- **A sign-in can be stopped before its password is given.** billet checks that the view still has access just before each password goes to the site. If its access has ended, or billet cannot check in time, the site is not given the password, and the sign-in is asked again of whoever holds the input. The page may still load again, without the password. It needs a golden built with this billet.

The live view names the site that asks, says when the connection to it is not private, and says when the last answer was refused. What is typed goes to that site alone. billet neither stores nor logs it, but Chrome remembers it until the browser closes, as it always does.

Three cases still open Chrome's hidden window: a script's request or an image that needs a sign-in; a new page an application opens straight on such an address with `Target.createTarget` (open it on `about:blank`, then navigate); and a frame that already shows another site and is then sent to such an address.

A site can see that its page was asked for once more than usual: Chrome alone asks, is refused, and asks again signed in, and here there is one more refused request before that.

### Choosing an account

A site can ask the browser for an account the person already has at another site, such as Google. Chrome shows the accounts in a window of its own, and the live view shows them instead: each account's name and address, and what a new one shares with the site.

- **Some sites ask as soon as they load.** In Chrome that is a small bubble at the edge of the page. In the live view it covers the page until the person chooses or cancels, and cancelling keeps that site from asking again on its own for a while, as closing the bubble does. A button still asks.
- **Only accounts the session is signed in to are there.** With none, a button opens the provider's own sign-in page, which the live view shows like any other page. A site that asked on its own may be left waiting, and its page works on.
- **An application can choose instead**, over CDP with `FedCm.enable` and `FedCm.selectAccount`. Chrome tells both, and the first answer counts.
- **Everyone watching sees the names and addresses**, as they would on the person's own screen. billet neither stores nor logs them.

At most 12 accounts are listed, and one whose address is too long to show whole is left out.

A site is given the same answer as when a person chooses, or closes, in Chrome's own window. It can tell that Chrome installs no payment app when a payment asks for one: Chrome elsewhere says that Google Pay can be used, and here it says that it cannot.

A prompt whose suggested answer is longer than 2 KiB is shown empty, and an answer is at most 2,048 characters. Otherwise a site cannot tell that a dialog was answered through a live view. It can tell that printing and sharing the screen are off, by how soon each returns.

A session's browser golden carries the engine, so one built before this change has to be built again. A context stays on the golden it was saved on for as long as that one is published, so its sessions change only once the old golden is retired (`billet workspaces goldens retire <golden>`).

## Where a session's start spends its time

Each start that finishes writes one line to its node's log, `a browser session's start`, with everything needed to compare one start with another (`journalctl -u billet-node | grep "a browser session's start"`). It decides nothing, and a session never fails for it. A start that fails writes none.

- **`session`, `golden` and `total_ms`** name the start and its whole time on the node. `resumed` is true where an earlier attempt's guest was already running, so its launch is not a whole one's. The steps below cover almost all of `total_ms`, not every millisecond of it.
- **`image_last_started`** is how long before this start the node was last asked to start another session from the same image, whether or not that one succeeded: a duration, `none`, or `unknown`. `none` means none after `image_starts_kept_since`, when the node began keeping them, so an image built after that time and answered `none` is at its first start on this node. The node keeps them in `browser-image-starts.json` under `node.state_dir`, across its restarts and its host's. A start it could not write there (a full disk) begins the record again just after that start, unless the node itself is restarted before it can write once more: then that start is forgotten, and its log's warning, `could not keep when a browser image last started`, is what is left of it. Another node's starts and the image's own build are not counted.
- **`host_up`** is how long the node's host has been up. Where it is shorter than `image_last_started`, this is the image's first start since the host booted.
- **`node.*`** are the node's own steps: the context's profile read and verified (`profile_ms`), its checks (`ready_ms`), the launch of the guest (`launch_ms`), the wait for its engine to listen (`listening_ms`), the engine's start (`engine_ms`), and the passkey check, asked once a golden (`passkeys_ms`). On `lambda-microvm` the launch is split too: the egress probe, the proof of the connector, the run's request, the wait for the MicroVM to run, its bridge, its grant and its registration at the gateway; a start asked again may show an earlier run asked again (`launch_replay_ms`) or cleaned up (`launch_settle_ms`).
- **`guest.*`** are the engine's: its checks (`admit`), the profile (`prepare`), the virtual display (`display`), Chrome to its first answer (`answer`), its DevTools port (`port`), and the page its identity is verified on (`page`). Each has its time (`ms`), the page faults that waited for a disk (`major_faults`) and what was read from disk (`read_kib`) in the whole guest meanwhile. They are the guest's word. A counter the guest could not read is `unknown`, and so is `guest` itself where the engine did not answer. `guest=engine_too_old` is a golden built before its billet could say; build another to have them.

A slow step that read a lot was loading its files; a slow one that read little was not. Memory a restored snapshot loads underneath the guest is in neither count, since the guest's kernel does not see it, so a slow step that read little was either computing or waiting for that memory, and this line cannot tell which.

## When a session does not start

- **`503` at its start:** read its message first. One that says the session could not be read or recorded just now is the ledger's, and leaves the outcome unknown: list the application's sessions before asking again, or a second may be started and charged. One with `Retry-After` recorded nothing: the host that runs sessions is starting or away, the deployment is admitting nothing for now (it is being drained, or stopped or started again; `billet status` says so, and a drain an operator took lasts until `billet resume`), or nothing has room, and asking again after that many seconds is right. One that says nothing can take it now is placement: check that a node at a site `sites` names (when it names any), and that said it refuses its own public address (when `require_own_address` is set; `billet status` names each node's answer), runs Firecracker at wire 90 or newer and says it runs sessions (each item under [The nodes that run them](#the-nodes-that-run-them)), that a browser golden is published, and that a node has room for its shape.
- **`failed` soon after `starting`:** read the session's `release_reason` first (`explicit`, `absolute_timeout`, `application_removed`, `failed_start` for a start not proved within `start_timeout`, `operator`, `context_deleted`, `context_unavailable`, `site_not_offered`, `keep_alive`, a keep-alive's session whose probe answered or could not, or `egress_mismatch` and `egress_unmeasured`, a strict context's session refused at its start for its address, [strict contexts](applications.md#strict-contexts), or `passkeys_not_refused`, an interactive session whose golden's Chrome does not refuse passkeys, [above](#passkeys-in-a-session); `idle_timeout` is only a running session's, which ends `released`): a session released before its start was proved ends `failed` too, whether or not a node was ever asked. One with no release reason ended when its compute did with no start recorded: the ledger's record of its compute says how (the node's proof that the start started nothing, `the node proved nothing started: …` and what it answered; its node answering twice that it had no such instance, before the start was recorded; or an operator's `force-gone` on a decommissioned host). When the guest's engine answers that it is too old, that it has no Chrome, or another answer it can never change, the node destroys the fork and then answers that nothing started once it finds the fork gone (a destroy that fails leaves the outcome open, and the compute charged): most often the golden's image does not carry a Chrome that runs, because the node that completed the image did not accept `google-chrome` then. An engine that never listens (an image that predates the engine, or a guest whose engine never started) is asked again until a timeout releases the session: `start_timeout` (`failed_start`), or a lifetime that ran out before it (`absolute_timeout`); when both have passed by the controller's next look, `failed_start` is the one recorded.
- **`releasing` that does not end:** the node has not proved the VMM gone, or a persisting session is still saving. The session stays charged until the proof, as a workspace would. For a host that is gone for good, decommission it, and then record that its compute is gone with `billet workspaces force-gone <compute> --by NAME` ([CLI](../reference/cli.md)): the decommission alone does not settle it.
