# Applications

An application is a program that calls the control plane's API with a key of its own: an operator's own backend, which starts browser sessions for its end users (#1022), keeps their signed-in browser state (#1023) and hands an end user a live view (#1026). It is never a person, and nothing a person may do (read jobs, act on a workspace) is open to it. [ADR-044](../reference/decisions/adr-044-applications.md) records why it works as it does.

This page covers registering one, making and revoking its keys, setting its quotas, and the browser sessions its keys start. A key reaches `GET /api/v1/application`, which says what the application and the key may do, and, where the control plane runs browser sessions, the routes below.

## Turning keys on

The edge takes an application's key only when `server.edge.applications` is set:

```yaml
server:
  edge:
    # ... listen, public_url, github or oidc, as for any edge
    applications:
      defaults: {contexts: 1000, concurrent_sessions: 5, sessions_per_minute: 30}
      ceilings: {contexts: 100000, concurrent_sessions: 1000, sessions_per_minute: 600}
```

Both maps may be left out, and each value in them: what is not written takes the built-in value shown. Without the block a key is refused as a bearer token nobody vouches for, and nothing else changes. The edge serves people only with a sign-in configured ([The edge](edge.md)). Once a deployment that runs no jobs may serve no GitHub ([#2199](https://github.com/billet-dev/billet/issues/2199)), one that names `applications` and neither GitHub sign-in nor an issuer serves application keys alone: the API's application routes, the live views and the anonymous viewer page, with nobody signing in ([ADR-065](../reference/decisions/adr-065-a-deployment-with-no-github.md)).

## Registering an application

On the controller's host:

```console
$ billet applications create --name backend --owner acme
Registered application 7c1f…, "backend", owned by GitHub Organization "acme" (4242). Make it a key with `billet applications keys create 7c1f… --scopes ...`.
```

The owner is one of the accounts the deployment serves: an organisation target's organisation, or a repository target's owner. billet reads its GitHub id through the installation that serves it and records the application by that id, so a renamed account stays the owner. A name is unique among the applications that stand, and the commands take an application by its id or its name.

An owner may instead be a name the deployment's operator gives it, which asks GitHub nothing ([ADR-065](../reference/decisions/adr-065-a-deployment-with-no-github.md)):

```console
$ billet applications create --name backend --operator-owner platform
Registered application 7c1f…, "backend", owned by operator owner "platform". Make it a key with `billet applications keys create 7c1f… --scopes ...`.
```

An operator owner's name is lower-case letters and digits in words joined by single hyphens, at most 39. It is proved by nothing but the operator's word on the controller's host, and it means something only in this deployment's ledger: the same name in another deployment is another owner. The ledger gives a name an id the first time it owns an application and keeps it, in a space of its own, never compared with a GitHub id. A GitHub person the edge signs in sees none of an operator owner's applications, which the operator alone administers.

Registration is the operator's alone for now: an organisation's admin cannot register one through the API, because nothing billet holds can prove who an organisation's admins are (the [workspace secrets record](../reference/records/workspace-secrets.md) has the measurement).

## Keys

```console
$ (umask 077; set -o noclobber; billet applications keys create backend --scopes browser:sessions,browser:live-view --label production > backend-2026-12.key)
Made key 0e9a… (bak_Xq3v9LmP) of application "backend", carrying browser:live-view, browser:sessions.
WARNING: this key is shown once and never again; billet keeps only its hash. Store it now where the application reads it.
```

A key that also reaches sessions of [browser contexts](#browser-contexts) (starts one from a context, releases one that persists, drives one over CDP or mints its live view) carries `browser:contexts` too. The key is printed once, alone on stdout, so it can go straight to where the application reads it (the `umask` makes the file the shell creates for it readable by you alone, and `noclobber` refuses to write over a file already there, so an earlier key is never lost and a file someone else could read is never reused); billet keeps only its SHA-256 and cannot show it again. If stdout cannot be written, the command fails and names the key it made, for you to revoke. `--expires-in`, when given, is a positive duration; leave it out for a key that lasts until revoked. A key carries one or more of these scopes, fixed when it is made:

| Scope | Lets the application |
|---|---|
| `browser:contexts` | create, read and delete its saved browser state, and, beside each scope a session's route needs, reach a session of a context: start one from a context, release one that persists, drive one over CDP, or mint its live view (#1023) |
| `browser:embed` | set the sites that may frame its sessions' live view, its [embed origins](#embedding-the-live-view) (#1026) |
| `browser:sessions` | start, read and release its browser sessions (#1022) |
| `browser:live-view` | mint the short-lived live view a session's end user is shown (#1026) |
| `audit:read` | read its audit, `GET /api/v1/audit` ([Audit](#audit), #1029) |
| `events:read` | read its events from the stream, `GET /api/v1/events` ([Events and webhooks](#events-and-webhooks), #1028) |

The application presents it as `Authorization: Bearer bak_…` on `/api/v1` and nowhere else; never in a URL, and never to MCP, which refuses it. A key may expire (`--expires-in 2160h`) and by default does not. An application holds at most twenty standing keys, so rotating a key means making the new one, moving the application to it, and revoking the old one.

`billet applications keys list backend` shows each key by its id and its listed prefix (`bak_` and its first eight characters), its scopes, when it was made and expires, and when it was last used, so a key nobody uses any more can be told from one in use before it is revoked. When a key was last used is written at most once a minute.

## Revoking a key

```console
$ billet applications keys revoke bak_Xq3v9LmP
Revoked key 0e9a…. It is refused on its next request, and the edge ends what it was running.
```

A key is named by its id, by eight or more of its id's first digits, or by its listed prefix. A key that leaked is revoked by itself without knowing its id: pipe it in, `billet applications keys revoke --stdin < leaked.key`. A whole key is never given as an argument, where every process on the host could read it, and the command refuses one.

A revoked key is refused on its next request. What it is running (a browser session's CDP connection, a live view) is ended by the edge within about two seconds, and otherwise within about thirty seconds, while the ledger answers (one that does not answer holds every check back): the thirty-second check reads the keys in use 256 to a read, so it holds however many keys hold streams until thousands do (a ledger that cannot answer 256 at once is read a key at a time, as it always was, and the bound then grows with the keys held); on a slow ledger the watch's other checks can delay it by up to twenty seconds more (#1204). A new request on the key is refused at once either way, since each request reads its key from the ledger; the browser session itself is not released, and ends by its own release or timeout.

## Quotas

Each application has three quotas: the browser contexts it may keep, the browser sessions it may hold at once (each counted until its compute is proved gone) and the sessions it may start in a minute. A new application takes `server.edge.applications.defaults`, and an operator changes one up to the ceilings. A quota the change does not name is left as it is, even above a ceiling lowered since, and the command says so; name it to lower it:

```console
$ billet applications quota backend --concurrent-sessions 50 --sessions-per-minute 120
```

A request past a quota is refused with `429 Too Many Requests`, the code `quota_exceeded` and a `quota` member naming which quota refused it (`contexts`, `concurrent_sessions` or `sessions_per_minute`); the per-minute quota also sends `Retry-After`, in seconds.

## Browser sessions

Where `server.browsers` is set ([configuration](../reference/configuration.md)) and nodes run browser sessions, a key carrying `browser:sessions` starts, reads and releases its application's sessions. A session is a fork of a browser golden in a network namespace of its own, starting from a fresh profile or from one of its application's contexts, and destroyed after its run; it is charged to its application's quotas until its compute is proved gone. [Browser sessions](browsers.md) is the operator's side, and [ADR-047](../reference/decisions/adr-047-browser-sessions.md) why sessions work as they do.

| Route | What |
|---|---|
| `POST /api/v1/browser/sessions` | start one: a JSON object, every member optional. `interactive` marks one a person will watch; `idle_timeout_s` and `lifetime_s` ask for its release after that many seconds unused and at all (zero or absent is the configuration's default, more than its maximum is refused 400); `identity` gives the browser's chosen fields (`locale`, `languages`, `timezone`, `screen`, `window`, `scale`, `device`, `viewport`, `touch_points`, `mode`, `rendering`). `context_id` starts it from one of the application's [browser contexts](#browser-contexts), and `persist` saves its profile to that context at its release; a session of a context runs with the context's identity, so `identity` beside it is refused. `allowed_hosts` names the only hosts it may reach, within its application's and its context's lists ([allowed hosts](#allowed-hosts)). Answers `201` with the session `starting`. A persisting start of a context another persisting session holds answers `409 context_locked`, and one whose save is in flight `409 context_not_ready` with `Retry-After`; an `interactive` start answers `409 conflict` when the deployment's browser does not refuse passkeys ([passkeys](browsers.md#passkeys-in-a-session)), which only its operator can mend; a context that does not exist answers `404`, a quota `429`, no browser golden it could start from `503`, and no room, or a host that is still starting, `503` with `Retry-After` (5 seconds) |
| `GET /api/v1/browser/sessions` | the application's open sessions, or with `all=true` its ended ones too, newest first |
| `GET /api/v1/browser/sessions/<id>` | one session: its state (`starting`, `running`, `releasing`, `released`, `failed`), when it was made, started, ends at the latest and ended, why it was released, the browser it runs (`product`), the identity it was given and, under `guest_report`, what the guest reported of its own fields (`chrome`, `user_agent`, `cpus`, `device_memory`, `webgl_renderer`, `fonts`): the guest's word, never billet's. While it runs, `cdp_url` is where its CDP is reached. A session of a context names it (`context_id`), whether it saves to it (`persist`), and the version it starts from (`from_version`, chosen when it was recorded, absent for a fresh profile); `save_lost` says it was released without its save, which also ends its `persist`; a persisting session that never started ends its `persist` too, with no save to lose. `allowed_hosts` is the one list of hosts it may reach, decided when it was made, absent for none. Where the deployment measures it, `egress_address` is the public address its traffic leaves from as billet measured it when it started, and `egress_measured_at` when, both absent while unknown ([#1565](https://github.com/billet-dev/billet/issues/1565)) |
| `POST /api/v1/browser/sessions/<id>/release` | ask for its release, answered `202`; the session is `releasing` until its compute is proved gone, then `released`. A running session that persists saves into its context when released, so a key without `browser:contexts` is answered `403` |

Another application's session is answered as one that does not exist. A session is released on its application's request, after its idle timeout or lifetime, when its start is not proved within the configured bound, and when its application is removed; a timeout only asks for the release, and the session ends on its compute's proof.

### Allowed hosts

An application's operator may name the only hosts its sessions reach ([#1031](https://github.com/billet-dev/billet/issues/1031), [ADR-057](../reference/decisions/adr-057-managed-browser-backend.md)): `billet applications allowed-hosts <application> --host www.example.com --host static.example.com`, the whole list each time, or `--none` for no list. Each host is an exact DNS name, lower-cased as it is kept: no scheme, port, path or wildcard, never an IP address or a single label, never a name a browser or a local network answers itself (`localhost`, `.local`, `.internal`, `.localdomain`, `home.arpa`), an internationalised name as the canonical punycode of lower-case letters, digits and marks, and at most 64 of them. A context may name its own list when it is created (`allowed_hosts`), and a session when it is started, each within the lists above it and never wider: a list naming a host its application's or its context's list does not is refused `400`. A session that names none is held to the hosts its application's and its context's lists both name (two lists naming none in common refuse it `409 allowed_hosts_conflict`, which only a change to the application's list or another context mends), and with neither it reaches every public destination, as every session did before lists existed, unless `server.browsers.require_allowed_hosts` is set, which refuses it. The list a session runs under is decided when it is made and shown on it (`allowed_hosts`); a list narrowed later holds every session made after it. Each change is one of the application's events.

**A list is enforced twice, by the node and by the browser.** A session with a list is placed only on a node at wire 95 or newer, and its start goes to no older process ([Browser sessions](browsers.md#the-nodes-that-run-them)). The node's rules let it reach only the addresses its own resolver answered for exactly those names, over TCP alone, after refusing everything a workspace is refused; Chrome's managed policy blocks navigating to any URL but those hosts', each exactly (`www.example.com` never admits `api.www.example.com`), and with them every redirect to another host, with QUIC off, WebRTC sending no UDP, and Encrypted Client Hello off, so each connection's server name is in the clear for the gateway, a Firecracker node's own as well as the managed backend's, to hold to the list (#1641). The engine that holds Chrome to a list is the billet inside the browser golden's guest image: a golden built from an image older than this release refuses a listed start, and the session fails rather than run without its list, so rebuild the browser goldens (`billet workspaces goldens build --browser`, then retire the old ones) from a current guest image before naming lists. A keep-alive whose probe's host its session's list does not name skips each slot `not_run`, since its page would be blocked. Where no node that could run the session's browser golden (its store, its fingerprint, a copy of it) is at that wire, for any golden it could start from, a session with a list is refused `501 not_offered`, never started reaching every public destination, and its keep-alive's slots are skipped `not_run`; a node that is but has no room answers `503` as for any session. A lambda-microvm node (or `billet dev browsers`' own), which runs nothing but browser sessions, says it runs them only once its gateway and its backend answer, at a registration soon after it starts; while such a node is live and has not yet said so, a session with a list is answered `503 unavailable` with `Retry-After`, a wait, never the `501` a retry would not change (#2279). So is one whose node said it runs them and takes none now: not in contact, as every node is until it registers with a control plane that has just started, or drained or cordoned. With `require_allowed_hosts` set, a session whose application, context and request name no list between them is refused `400`, which naming one in the request mends. A list the ledger holds that billet did not write admits nothing: a session it would hold is refused `503 allowed_hosts_unreadable` until it is mended (an application's list by its operator setting it again, a context's only by deleting the context), and a session or context showing it carries `allowed_hosts_unreadable`.

**A worked example.** The reference deployment's case is a person's Amazon order history. Loading Amazon's sign-in and order-history pages up to the sign-in form (measured 2026-12-06 from Chrome's own network log, with no account) named six Amazon hosts, each an exact name and none rotating: `www.amazon.com`, `fls-na.amazon.com`, `unagi.amazon.com`, `unagi-na.amazon.com`, `m.media-amazon.com` and `images-na.ssl-images-amazon.com`. Amazon's home page adds `s.amazon-adsystem.com`, `www.imdb.com` and some forty advertising and cookie-matching hosts, none needed for the page to work, which a list leaves out. What a signed-in visit adds (the password step, a second factor, the order-history page and its images) was not measured, since it needs a real account; [#1587](https://github.com/billet-dev/billet/issues/1587) is the operator's way to record it from a session. The only rotating names seen (`rr2---sn-nx5e6nl7.gvt1.com` and the like) were Chrome's own component updater, which billet's engine turns off.

### Recording the hosts a session loads

A list of allowed hosts names every host a flow loads, which an operator has to know before listing it ([#1587](https://github.com/billet-dev/billet/issues/1587)). To learn them, turn recording on for an application for a while, run the flow once in one of its sessions, and read what it loaded:

```bash
billet applications record-hosts <application> --for 2h      # sessions started within the next two hours record
billet applications hosts <application>                       # each recorded session's hosts, newest first
billet applications record-hosts <application> --off
```

Only an operator turns it on, for at most 24 hours at a time; no key can. Whether a session records is decided once, when it is made: one made while the window is open records, says so through the API (`records_hosts: true`) and to the person watching it: the edge's first frame to every viewer, which no guest can send, says whether the session records, the viewer shows "This session records the sites it loads", and the SDK tells its page (`session`, `recordsHosts`), and goes on recording until it ends, even after `--off` or the window's end, which hold only sessions made after them. Its browser's engine keeps the host each request of its pages and workers named, and nothing else of it: no path, query, port, fragment, header, cookie or body, and nothing a page wrote. A request naming an address, a single label or anything else the [allowed hosts](#allowed-hosts) grammar does not take is counted (`N requests named no hostname`), never kept; at most 256 hosts are kept, and any past them are counted. A host is said answered when any request to it had an HTTP response, an error status among them (a site's 403 or 500 is an answer), so one no request to which reached a server that answered (a name that did not resolve, a connection refused or reset, a request the session's own allowed hosts or the gateway refused before a server could answer it) shows as never answered, and is left out of the suggested list. A plain `http://` request the gateway refuses is answered by the gateway's own 403, and so shows as answered, where an `https://` one it refuses does not; and a response a service worker or the cache serves is an answer too, though nothing reached the host. Read "answered" as what the browser saw, and check a host before you list it. Its pages' cross-site frames, their workers and the page's dedicated, shared and service workers are recorded as its pages are, a WebSocket by its host, and a popup a page opens is a page of its own. Chrome's own background traffic belongs to no page and is never recorded. A page a CDP client creates directly at an address (`Target.createTarget` with its `url`) records its own host but not what its first load fetched, since Chrome does not hold that load for the record (measured 2026-12-13); open it blank and then navigate it, as Playwright and Puppeteer do, and everything it loads is recorded.

The record is read from the session's browser once, before its release stops it, within ten seconds; a read that fails never holds the release, and the record says it could not be read. A session released while its node is away (restarting, or stopped for an upgrade) waits for it, since its stop needs the node too, and is read once the node is back: for at most ten minutes from the release, or, for a session saving a context, the first half of `save_timeout`, so its save keeps the rest; past that the record says it could not be read ([#2316](https://github.com/billet-dev/billet/issues/2316)). A session recording nothing says why: its node is older than recording (node wire 121), its browser golden's engine is (rebuild the golden), or its browser never started. A recording session is never held off a host for any of these. What is recorded is the guest's word and decides nothing: `hosts` prints each session's hosts with a ready `billet applications allowed-hosts` line of every answered host, which you edit and run yourself (with more than the 64 a list holds, it says so instead). A record is kept 7 days after its session ends, then removed with its hosts, since it records what a person browsed; removing the application closes its window, and its records follow the same week. Each window opened, moved or closed is one of the application's events.

### A deployment that stops when idle

A development deployment may stop its own host when nothing uses it (`scale_to_zero` in the [`browser-deployment` module](https://github.com/billet-dev/billet/tree/main/terraform/modules/browser-deployment), [#2256](https://github.com/billet-dev/billet/issues/2256)). Its edge then answers nothing at all until something starts the host. What starts it for a client is the waker, a small function beside the deployment, called with a token of its own (`billet init waker-token`), never with an application's key. Production keeps its host up and needs none of this.

A client asks the waker for as long as the edge does not answer, asks again for a session only where billet says to, and waits until the session runs:

```js
const key = { Authorization: `Bearer ${BILLET_KEY}`, "Content-Type": "application/json" };
const delay = (answer) => Number(answer?.headers.get("Retry-After"));

export async function startSession(body, seconds = 180) {
  const deadline = Date.now() + seconds * 1000;
  const left = () => Math.max(1, deadline - Date.now());
  const ask = (url, options, most) =>
    fetch(url, { ...options, signal: AbortSignal.timeout(Math.min(most, left())) }).catch(() => null);
  const pause = (wait) => new Promise((done) => setTimeout(done, Math.min(wait * 1000, left())));
  let session;

  while (Date.now() < deadline) {
    // The edge first, and the waker for as long as the edge does not answer.
    if (!(await ask(`${EDGE}/healthz`, {}, 3000))?.ok) {
      const woken = await ask(WAKER, { method: "POST", headers: { Authorization: `Bearer ${WAKER_TOKEN}` } }, 35000);
      if ([401, 403, 410].includes(woken?.status)) throw new Error(`the waker answered ${woken.status}`);
      await pause(delay(woken) || 2);
      continue;
    }

    if (!session) {
      const made = await ask(`${EDGE}/api/v1/browser/sessions`, { method: "POST", headers: key, body: JSON.stringify(body) }, 30000);
      const said = await made?.json().catch(() => null);
      if (made?.status === 201 && said?.id) session = said;
      else if (said?.error?.code && delay(made)) await pause(delay(made));
      else if (said?.error?.code) throw new Error(`refused ${made.status} ${said.error.code}: ${said.error.message}`);
      else throw new Error("no answer of billet's: list the application's sessions before asking again");
      continue;
    }

    const read = await ask(`${EDGE}/api/v1/browser/sessions/${session.id}`, { headers: key }, 10000);
    if (read?.ok) session = (await read.json().catch(() => null)) ?? session;
    if (session.state === "running") return session;
    if (session.state !== "starting") throw new Error(`session ${session.id} is ${session.state}`);
    await pause(1);
  }

  throw new Error(session ? `session ${session.id} did not start in time` : "the browser deployment did not answer in time");
}
```

`EDGE` is the edge's origin and `WAKER` the module's `waker_url`. This client uses a waker token, so the token's hash has to be in the module's `waker_token_sha256s` first; without one, the waker takes AWS callers alone. The token and the key come from the application's secret store, and this runs on the application's server: neither may reach a web page or a phone.

- **How long it takes.** A stopped host had a running session 37 and 38 seconds after the first call when it was measured on 2026-12-24 ([the record](../reference/records/managed-browser-backends.md)). While the host is up the waker is not called, and what is left is the session's own start: about 10 seconds where another session had started a few minutes before (2026-12-17), and 17 to 22 seconds where none had for a quarter of an hour or more (2026-12-23 and 24), so plan for the longer. Tell a person waiting that the browser is starting, and give it the client's three minutes before you call it failed.
- **The waker's `200` is EC2's word that the host is running**, not that the edge answers yet, so the client goes by the edge alone. Asking the waker more than once starts nothing twice.
- **A refusal of billet's with `Retry-After`** made no session, so wait that long and ask again: the host is starting or away, the deployment is admitting nothing for now, nothing has room, a context's save is in flight, or this minute's quota is used. One without it is not mended by asking again.
- **An answer to the `POST` that is not billet's, or none**, may have made a session: list the application's sessions before asking again.
- **What keeps the host up** is work: an open session, a request to the edge (`/healthz` is not counted), a keep-alive about to run. A context's saved profile outlives a stop, though a site may end its sign-in meanwhile. The host is woken for a webhook's retry that falls due.
- **A CDP connection that breaks** may be the session, the host or only the network. Read the session by its id; if the edge does not answer, start again from the waker.

### Driving a session over CDP

`cdp_url` is `wss://<edge>/api/v1/browser/sessions/<id>/cdp`. Connect to it as a WebSocket over HTTP/1.1, with the key as `Authorization: Bearer bak_…`, and speak the Chrome DevTools Protocol to the browser:

```js
const browser = await chromium.connectOverCDP(session.cdp_url, {
  headers: { Authorization: `Bearer ${process.env.BILLET_KEY}` },
});
```

The edge refuses a request carrying an `Origin`, so no web page's script reaches a browser, even one the edge served; a program's client sends none. It sends the browser a handshake of its own, made of the client's `Sec-WebSocket-Key` alone, so neither the key nor any other header reaches the guest, and answers the client with its own `101` once the browser has accepted, never with what the guest wrote. Nothing may follow the handshake on the connection before that answer. After it the edge carries the WebSocket's bytes both ways and reads none of them.

**A key pressed as soon as a page has loaded can be lost** on a busy host: Chrome answers `Input.dispatchKeyEvent` without an error and the page never sees the key (measured 2026-12-28 with Chrome 159: 14 of 250 lost under load, none of 100 once two animation frames had passed). Bring the page to the front (`Page.bringToFront`) and wait for two `requestAnimationFrame` calls before pressing a key, with a time limit, since a page that is not in front may never answer them. Where the key matters, check that it had its effect.

An open connection is the session's activity: its idle timeout does not run while one is open. It ends when the session stops running, when its key is revoked or its application removed (and what the client had sent but the browser had not yet read is dropped, never delivered), and when the edge stops. An application holds at most 64 open at once, and the edge 512.

### A session's live view

An application hands its end user one session's live view with a short-lived token, minted by a key carrying `browser:live-view`, and shows it in the viewer page the edge serves ([Embedding the live view](#embedding-the-live-view)); a program of its own may also open the view's WebSocket and speak its frames itself.

| Route | What |
|---|---|
| `POST /api/v1/browser/sessions/<id>/live-view` | mint a token: `mode` is `view` (the session's frames alone) or `input` (its frames, and the pointer, keys and text of the viewer holding input), and `ttl_s` how long it may open views for, 30 to 3600 seconds (absent, ten minutes). Answers `201` with `token`, shown once (billet keeps only its hash), `url`, the view's WebSocket, `viewer_url`, the page an end user is shown it in, and `subprotocol`. A session whose release was asked, or that ended, answers `409`, so does one that began running once its browser was found not to refuse passkeys, and so does one holding 16 tokens that may still open a view (a token of a key since revoked does not count), or 256 tokens in all; a session of a context answers `403` to a key without `browser:contexts` |
| `DELETE /api/v1/browser/live-views/<id>` | revoke a token; the views it opened end |
| `GET /api/v1/browser/sessions/<id>/view` | the view itself, a WebSocket the end user's viewer opens with the token: no key, and a request carrying an `Authorization` is refused. A view past its application's 64 opens nothing, so it takes input from no viewer already holding it |

The token never goes in the URL, where a log could keep it: the viewer offers two WebSocket subprotocols, `billet.live-view.v1` and `billet.token.` followed by the token, as a browser's `new WebSocket(url, ["billet.live-view.v1", "billet.token." + token])` does. A token opens views until it expires, and may be minted while its session is still `starting`: a view opened then is accepted and waits, its viewer saying the browser is starting, and shows the browser once it runs. While it waits it ends as an open view does, and also at the token's own expiry, so give a token minted early a `ttl_s` longer than a start may take (`server.browsers.start_timeout`, three minutes unless set). A view already open ends when the token is revoked, when the key that minted it no longer stands (revoked, expired, or its application removed), or when the session ends, never at the expiry alone, since a person signing in takes minutes. A token that only expired stays revocable until its session ends, for a view it may have opened; a revoked one is forgotten an hour after its revocation, and every one of a session's when it ends.

The view's messages are the engine's live-view frames, one a message ([ADR-042](../reference/decisions/adr-042-browser-engine.md) defines them): a kind byte, a four-byte big-endian length, and the payload. The viewer is sent the session's screencast, its focused field, its pages, the dialog its page has open and whether it holds input; a token of `input` also carries what the viewer sends (choosing the page, the pointer, touch, keys, text, the answer to a dialog and how many pictures it has), each message exactly one frame of at most 64 KiB, and a token of `view` carries nothing the viewer sends but how many pictures it has. A viewer is a browser on the application's own site, so the edge accepts any `Origin`: the token, sent explicitly, is what authorises it. Every refusal of the token itself (never minted, another session's, expired, revoked, or minted by a key that no longer stands) answers `404`, alike. A view ends with close code `4401` when its token is revoked or the key that minted it no longer stands, `4409` when the session stops running, `4502` when the browser's engine does not finish a frame within ten seconds of its first byte, and `1001` when the control plane stops. A viewer that confirms no picture for two minutes while a new one waits for it, as a phone whose browser froze the page, is ended with `1000`, and the application mounts it again with a token that may still open views. An application holds at most 64 open at once, and the edge 512.

An interactive session (`interactive` at its start) idles for `server.browsers.interactive_idle_timeout` rather than `idle_timeout`, and an open view, as an open CDP connection, is its activity: its idle timeout runs only once the viewer leaves.

Each view's screencast is held to `server.browsers.view_bandwidth` a second (default 4 MiB, from 256 KiB to 64 MiB): the edge waits between frames for each frame's share of it, a second's burst allowed and no single wait longer than a second, and the browser's engine drops the frames that wait holds back, keeping only the newest. Every view's screencast frames, focus and page lists, the three the engine keeps only the newest of, together wait for `server.browsers.edge_view_bandwidth` a second too (default 256 MiB, about two gigabits, from 4 MiB to 16 GiB, never less than `view_bandwidth`), the longer of the two waits, still at most a second, so a busy edge shows every view fewer frames rather than saturating its link and nothing the engine keeps is lost. Once every view is down to a message a second the budget gives way rather than holding one longer, so size the edge's link for the larger of `edge_view_bandwidth` and a message a second of every view it serves (at most 512; a frame is a JPEG of the page, and a page list at most 2 MiB). While several applications' views are sending, each application's views together wait for an equal share of that budget as well, so one application's busy views cannot spend what the others' need; an application whose views sent no screencast frame, focus or page list in the last second takes no share, so one sending alone has the whole budget ([#2082](https://github.com/billet-dev/billet/issues/2082)). Like the budget together, the share is charged after each frame is carried and gives way past a message a second for each of the application's views, so an application with many views of large frames can still pass it; it is a ceiling on what one application's views keep sending, never a hard partition. An application's share outlives its last view until it has refilled, so closing and reopening a view gains no fresh burst. What the engine sends that no viewer reads is not carried, and a message past what a viewer reads of it ends the view. A viewer's input to its engine is held to 1 MiB a second, each frame charged at least 512 bytes, far past what a person types or moves, so one viewer cannot flood its engine's input port ([#1346](https://github.com/billet-dev/billet/issues/1346)). A frame larger than a second of the budget is carried at one a second.

### Embedding the live view

The live view is shown to an end user in a page billet's edge serves, `viewer_url` (`https://<edge>/browser/sessions/<id>/live`). It draws the session's screen, and for a token of `input` sends the person's pointer, touch, keys and text back; it says when the view ends and why. The page carries no credential: the token is handed to it after it loads, never in its URL, where a log or a browser's history would keep it. [ADR-050](../reference/decisions/adr-050-embeddable-live-view.md) records why it works this way.

**Embed origins.** A browser frames the page only for the sites its application names, each an https origin written exactly (`https://`, a host and an optional port other than 443, nothing after it), at most sixteen; with none, it is framed nowhere, and it still opens in a mobile app's WebView. Minting a view's token reads its session's origins for the page, so a page loaded within thirty seconds of the mint's read is framed even under a flood of requests for other sessions' pages, when the mint could read them within two seconds and found one of its sixteen places for such reads free ([#1345](https://github.com/billet-dev/billet/issues/1345)). The operator sets them, replacing the whole list each time:

```console
$ billet applications embed backend --origin https://app.example.com --origin https://staging.example.com:8443
Application "backend"'s sessions' live view may now be framed by: https://app.example.com https://staging.example.com:8443.
$ billet applications embed backend --none
```

and so may the application, with a key carrying `browser:embed`: `PUT /api/v1/application/embed-origins` with `{"origins": [...]}`, answered `200` with the list as kept (lower-cased and sorted), `400` naming an origin it refuses, and `429` (quota `embed_origin_changes`, with `Retry-After`) past six changes a minute, since each change is an application event the ledger keeps; a list equal to the one kept is answered without a change and counts nothing. `GET /api/v1/application` shows them as `embed_origins`, and `billet applications show` with each change. Whenever the edge cannot tell which origins a session's application names (the session does not exist, its application was removed, the ledger did not answer within two seconds, or holds a list billet did not write, which `GET /api/v1/application` then says with `embed_origins_unreadable` and `billet applications show` as unreadable), the page is framed nowhere. The edge keeps a session's origins thirty seconds once read, so a change of them reaches an open page's next load within that. A refusal names an origin by its place in the list and never repeats it, since a mistyped one may be a URL carrying a credential. The page may also be framed by a page that isolates itself (`Cross-Origin-Embedder-Policy: require-corp`).

**On a web page**, the application's backend mints a token and gives its page `viewer_url` and the token; the page loads billet's SDK from the edge and mounts the view:

```html
<script src="https://billet.example.com/browser/live-view/sdk.js"></script>
<div id="live" style="width: 100%; height: 640px"></div>
<script>
  const view = BilletLiveView.mount(document.getElementById("live"), {
    viewerUrl: session.viewer_url,
    token: session.token,
    onEvent: (e) => {
      // e.type is "connected", "session" (e.recordsHosts: the session records the
      // hostnames it loads, as billet's edge said), "input" (e.held: this viewer holds
      // input) or "ended" (e.why: revoked, session-ended, engine-lost, restarting, closed,
      // ended, lost, unavailable, refused or no-picture; e.code: the WebSocket's close
      // code, or 0).
    },
  });
  // view.destroy() removes the frame, and gives no ending: the page asked for it.
</script>
```

The SDK makes an iframe of the viewer, waits for it to say it is ready, posts it the token addressed to the viewer's origin alone, and drops it. The page that mounts it must be one of the embed origins. The edge writes its own origin into the SDK it serves, so the SDK hands a token only to that edge's viewer, whatever `viewerUrl` it is given and however the page loads it (a script element, a module, a bundle of what the edge served): a page that builds `viewerUrl` from anything else cannot be steered into handing its token to another site, and a copy of the repository's file loaded later never replaces it. A copy taken from the repository rather than the edge names no edge, and holds `viewerUrl` only to a viewer page's shape, so pass it `viewer_url` exactly as billet answered it. A page holds one edge's SDK: the last one loaded is `BilletLiveView`, and it mounts only that edge's views. After the hand-off the view has its ready deadline again to connect, and ends as `unavailable` if it does not; a viewer whose document goes (a reload, a navigation) reports `lost` before it goes, and a frame that says it is ready again after the hand-off ends as `lost`. An ending the SDK gives itself (`unavailable`, `lost`) removes the frame before `onEvent` hears it, so a view the page was told had ended never connects afterwards; an ending the viewer reports (a revocation, the session's end) keeps the frame showing why. Either way the SDK lets go of its listener.

**In a React Native app**, copy `sdk/live-view/react-native/` (`BilletLiveView.js` and `protocol.js`) into the app; its peer dependencies are `react` and `react-native-webview`:

```js
import BilletLiveView from "./billet/BilletLiveView";

<BilletLiveView key={view.id} viewerUrl={view.viewer_url} token={view.token} onEvent={(e) => {}} style={{ flex: 1 }} />;
```

`view` is what minting the live view answered. Its `id` as the `key` makes React mount another component for another view: a mounted one goes on showing the view it was mounted with.

The WebView shows the viewer page and nothing else, opens no link in another app, keeps no cache or storage, and hands the page its token by calling the page's own function with injected script once the page has loaded. Once the person may type into the page the component gives the WebView the focus (`requestFocus`), without which iOS raises no keyboard for the first tap; an application with a WebView of its own does the same. It ends as the SDK does: after the hand-off the page has its ready deadline again to connect, or the view ends `unavailable`; after the hand-off, a page that loads again, says it is ready again, goes, or is lost to its WebView (a load error or a dead renderer) ends it `lost`, and before it, a WebView that cannot load the page ends it `unavailable`; an ending the component gives itself (`unavailable`, `lost`) removes the WebView as it tells `onEvent`, and an ending the viewer reports (a revocation, the session's end) keeps it showing why. On Android every WebView of an app shares one set of cookies, and `react-native-webview`'s `incognito` clears them all each time the view is mounted, so an application that keeps a sign-in in another WebView loses it. An application that copied the component before v0.92 copies both files again: with react-native-webview 14.0.1 the earlier one does not connect on a current Android ([#2614](https://github.com/billet-dev/billet/issues/2614)).

**The view's size.** Give the view the shape of the session's `viewport` and reserve nothing for the viewer's own bar: a view `w` wide is `w × viewport.height / viewport.width` tall, plus the bottom safe-area inset where it reaches the bottom of a phone's screen, which the viewer leaves free. A message, the **Keyboard** button and the box a person types into lie over the foot of the picture and take no height from it, and the picture slides so that what was tapped is above them. Two things do take a strip about 44 points high from the picture while they are there, because the part of the page under them could not otherwise be reached: the choice of page, while the session has more than one page open and the person holds input, and the line saying that the session records the sites it loads. The picture is then drawn smaller, whole. It neither resizes nor slides while a finger or a mouse button is down on it. A tap that begins just after it changed goes to what it then shows there, not to what the person saw a moment before.

**The keyboard** is the viewer's to handle. It reads what the keyboard covers from the page's own `visualViewport`, so nothing passes it in. **In a WebView on iOS**, or a page of its own, leave the view's size and position alone while the keyboard is up, neither sliding it nor shrinking it: a view the application moves as well is moved twice. This is measured in a React Native WebView whose bottom is the screen's bottom, with `scrollEnabled={false}` and `hideKeyboardAccessoryView`. **In a WebView on Android** make the view shorter while the keyboard is up, to end where the keyboard begins, and change nothing else: a React Native application drawn edge to edge is not resized for the keyboard, and its WebView's page is not told of it, so a field low on the page would stay behind it. Around the view, React Native's `<KeyboardAvoidingView behavior="padding" style={{ flex: 1 }}>` does it, enabled on Android alone (measured with Expo 58 on Android 16). **In a frame of a web page** (the JavaScript SDK) the browser tells the viewer nothing of the keyboard's height: the page's field is typed into in place there too, but the viewer cannot slide it clear of the keyboard, and it offers the **Keyboard** button about a second after a tap on a field. The page that holds the frame is told, so it makes the frame shorter while the keyboard is up, to end where its own `visualViewport` does; the viewer keeps the picture's size in the shorter frame and slides it (measured in Chrome on Android). A page that is itself in a frame is not told either.

**Upgrading from a viewer that showed its field in a box under the picture** ([#2599](https://github.com/billet-dev/billet/issues/2599)). The edge serves the viewer, so it changes when the control plane is upgraded; the application then removes any height it reserved for the bar, and, but for making it shorter on Android or in a web page's frame, anything that moves or resizes the view for the keyboard. Remove them only once the control plane runs the new viewer, since the old one still needs them. A React Native application copies `BilletLiveView.js` and `protocol.js` again: the new component works with the old viewer too, so it may go first, and once the new viewer is served it gives the WebView the focus for the first tap. It does so when the viewer is given input, so a text field of the application's own that was being typed into then loses its keyboard. With the old component and the new viewer, a first tap on iOS may bring up no keyboard, and the **Keyboard** button does.

**What the person does.** With a mouse, the screen is clicked, scrolled and typed into directly, and a paste types what was pasted. On a phone, one finger taps and scrolls the remote page; two fingers zoom and pan the picture without touching the page. When the remote page focuses a field, the viewer lays a real field of the same kind (a password field for a password, an email keyboard for an email, the page's own `autocomplete`) unseen over the page's own, and a tap brings up the phone's keyboard: the person sees the page's field, its caret and what they typed there, a moment after each key, and the picture slides so that field stays above the keyboard at the size it had. A password field, or one the phone would offer to fill, is shown only when the tap lands on it or its label, and a tap that focuses nothing puts the keyboard away again. What is typed or pasted goes to the remote field and this field empties again, so nothing typed stays on the phone. A finger rested on the field opens the phone's own menu, with Paste. Text composed before it is sent (Japanese, for one) is shown over the page's field until it is. A **Keyboard** button appears where a tap brought no keyboard or the person put it away, and the field shows as a box over the foot of the picture, above the keyboard, where it cannot be laid over the page's: while the picture is zoomed, or where the page's field is out of sight or too small to press. A phone's password AutoFill offers the credentials saved for billet's domain, not the remote site's, so a saved password is picked from the password manager by hand or pasted. The view keeps and logs nothing it shows or is typed into it, and there is no recording. No site can use or make a passkey in a session: one that asks is refused at once, as if the person had pressed Cancel, and the person signs in another way the site offers, such as a password. A site that offers only a passkey cannot be signed in to here.

**When it ends.** The page says why, and the SDK's `ended` event carries it: the token revoked or its key ended (`revoked`, 4401), the session stopped (`session-ended`, 4409), the browser's engine lost, or a view that waited for a browser found not to refuse passkeys (`engine-lost`, 4502; a new token is then refused with the reason), the control plane restarting (`restarting`, 1001), too many viewers (`refused`), a view that never opened, such as a token already expired (`unavailable`), or one that connected and showed no picture of a page the browser had within ninety seconds while the view was showing, its frames not decoding or none sent (`no-picture`, [#1332](https://github.com/billet-dev/billet/issues/1332); the session may be well, and a new token may show it). A view does not reconnect: the application mints a new token and mounts it again.

## Browser contexts

Where `server.browsers.contexts` names a store ([configuration](../reference/configuration.md)), an application keeps its end users' browser state, a sign-in for instance, in contexts: each keyed by an external id the application chooses, saved by a persisting session and restored by the next session that names it ([ADR-046](../reference/decisions/adr-046-browser-contexts.md)). A key carrying `browser:contexts` creates, reads and deletes them; a session that starts from one, or saves to one, restores and writes its saved state, so its start needs both `browser:sessions` and `browser:contexts`, and a key with only the first is refused `403`. The same holds once it runs: CDP to a session of a context, a live view of one, and the release of one that saves (which writes the context) need `browser:contexts` beside their own scope, since the browser holds the context's sign-in.

| Route | What |
|---|---|
| `POST /api/v1/browser/contexts` | create one: `external_id` (required, 1 to 256 bytes of printable UTF-8, no leading or trailing space, and no U+FFFD, which a JSON decoder writes for each byte that is not UTF-8), `identity` (the browser's chosen fields, given whole, as a session's start takes them; absent, the control plane's default), `egress_pool` (recorded, not yet acted on, [#1027](https://github.com/billet-dev/billet/issues/1027)), `allowed_hosts` (the context's own list of the only hosts its sessions may reach, within its application's, written once; [allowed hosts](#allowed-hosts)), `strict_egress` (its sessions leave only from its pinned address, [strict contexts](#strict-contexts); refused `501` where the control plane measures no session's egress). `stealth` is refused `400`: it is not offered ([#1033](https://github.com/billet-dev/billet/issues/1033)). Answers `201` with the context `empty`. An external id one of the application's contexts already has answers `409 context_exists` with that context's id in `context_id`, and the `contexts` quota `429` |
| `GET /api/v1/browser/contexts?external_id=<id>` | the application's context of that external id, as a list of none or one |
| `GET /api/v1/browser/contexts/<id>` | one context: its `status` (`empty`, `ready`, `saving`, `failed`, `locked`), its `identity` and, once a version is ready, the guest's own fields its saving session reported under `guest_report`, the Chrome build the browser that saved it reported (`chrome`, the guest's word, which the pin holds to), and under `ready` the version's id, when it was saved and its profile's size; and under `last_egress` its last address ([#1565](https://github.com/billet-dev/billet/issues/1565)): the address billet measured the session that wrote its READY version leave from, whose profile was saved from there (`session_id`, `state` `measured` with `address` and `measured_at`, or `unmeasured`, `not_probed` or `unreadable` when that session's address is unknown, never read from another run). Never its contents |
| `GET /api/v1/browser/contexts/<id>/runs` | the sessions started from it, newest first, `limit` at a time (1 to 200, default 50) and `next_cursor` for the next page, a cursor good for this context's runs alone. Each run names its `session_id`, its `state`, whether its `keep_alive` started it, its `release_reason`, when it was created and ended, the address it left from (`egress`: `measured` with `egress_address` and `egress_measured_at`; `unmeasured`, a probe made that recorded nothing; `not_probed`, none made, or none yet; `not_kept`, past the 30 days an address is kept after its session ends, when it may have been measured and nothing of it is kept; or `unreadable`, an address the ledger holds that billet did not write) and its sign-in (`sign_in`: what its keep-alive's probe found, `signed_in`, `signed_out` or `unknown` with `sign_in_reason`; `pending` while it has not answered; `not_probed` for a run no keep-alive started; `not_kept`, past the 30 days a keep-alive's answer is kept; or `unreadable`, an answer the ledger holds that billet did not write), and what became of its context's last address where it was placed (`egress_preference`: `at_last_address`, on a host last measured at it, which the run's own `egress` may contradict; `last_address_unavailable`, standing hosts were last measured at it and none could take the session; `no_host_at_last_address`, none was; `not_recorded`, placed before billet recorded one; `unreadable`, a word the ledger holds that billet did not write; absent when there was none to prefer). A context's sessions prefer a host at its last address and are placed as any other where none is free: never refused or held for it. A context's last address is kept as long as its version is the context's. The same is `billet applications contexts runs` for an operator |
| `GET /api/v1/browser/contexts/relogins` | the [re-login report](#the-re-login-report) over the `days` before now (1 to 30, default 7) |
| `PATCH /api/v1/browser/contexts/<id>` | `{"strict_egress": true}` makes it strict, pinned to its last address when that was measured, else to its next measured session's; `false` makes it loose, its pin cleared ([strict contexts](#strict-contexts)). Answers `200` with the context; `strict_egress` is required, and `true` is refused `501` where the control plane measures no session's egress |
| `DELETE /api/v1/browser/contexts/<id>/egress` | clear a strict context's pin, answered `200` with the context: its next measured session pins it anew. The one way a strict context moves to another address |
| `DELETE /api/v1/browser/contexts/<id>` | delete one, answered `200` with the context as it stood and `deleted_at`. While a persisting session holds it the answer is `409 context_locked`: release that session first, and ask again once it reads `released`, which waits for its save, and for its host where that is away |

Another application's context is answered as one that does not exist, and a lookup of its external id as an empty list.

A context's versions are kept in the store as ciphertext, and a deleted context's or a superseded version's object is deleted from it. A bucket that is versioned keeps each deleted object as a noncurrent version unless a lifecycle rule over the store's prefix, or the deployment's own part of it, expires them, and one now suspended keeps those written while it was enabled; `billet check` reads the bucket's versioning and lifecycle and warns of one that keeps them ([#1185](https://github.com/billet-dev/billet/issues/1185)). What it keeps cannot be opened once its context's data key is shredded, but it is stored and listed until it expires.

### The re-login report

How often a site signed the application's contexts out, against whether each context's address had changed ([#1565](https://github.com/billet-dev/billet/issues/1565), [ADR-062](../reference/decisions/adr-062-measured-session-egress.md)). It correlates an address's change with a sign-out and does not prove one caused the other: a site signs a context out for its own reasons too (an expired session, a password change, a new device), and a context whose address changed often may differ in other ways too.

- **What is counted.** Only a keep-alive's run says whether a site kept a context signed in, so the report counts keep-alive runs answered in its window, and nothing else; a re-login is one answered `signed_out`.
- **Against what.** Each answered run is compared with its context's previous answered run (signed in, signed out or unknown), which may lie before the window, within the 30 days before now that an address and an answer are kept: `same_address`, `changed_address`, or `not_comparable`, where either run's address was not measured, or there was no answered run before it. A run whose previous answer's address is unknown is never compared with an older one, and the report sees only keep-alive runs: a person's own session between two of them is not seen.
- **The answer.** For each class: `answered` (signed in or out), `signed_out`, `rate` (their ratio, absent where nothing was answered) and `unknown` (answered unknown, counted apart, never as signed in or out). Then the changed-address sign-outs, newest first and at most 50 (`more` saying older ones were left out), each with the context, the session, when, and the address before and after.
- **Its window** is the `days` before now, 1 to 30, the time an address and an answer are kept; 7 when none is asked. An application whose keep-alives ran more often in the last 30 days than one report reads (200 000 runs) is answered `503`: could-not-tell.

An operator reads the same with `billet applications contexts relogins`.

### Strict contexts

A site that saw a context sign in from one address may ask it to sign in again from another. A context its application makes strict ([#1565](https://github.com/billet-dev/billet/issues/1565), [ADR-062](../reference/decisions/adr-062-measured-session-egress.md)) never runs from another: its sessions leave only from its **pin**, the address billet measured its first session leave from, and one seen elsewhere, or not measured at all, is refused before its browser reaches anything. It needs `server.browsers.egress_probe`, since a pin is a measurement, and a node at wire 124 or newer, which refuses a start on its probe.

- **Its pin.** Made strict at its creation, or by `PATCH` with `strict_egress`, a context is pinned to its last address when that was measured, and otherwise to the address its next measured session is seen from: the first recorded pins it, so two first sessions seen from two addresses pin one and the other is refused. A context's `strict_egress`, `egress_pin` and `egress_pinned_at` are on its read.
- **Placement.** A strict context's session is placed only on a host last measured at its pin. With no such host known, its creation is refused `409 egress_unavailable`, naming the pin: a host retired, or an address changed, leaves the context there until its application clears the pin with `DELETE /api/v1/browser/contexts/<id>/egress`, after which its next measured session pins it anew. billet never moves a pin.
- **Its start.** As its network is made, before its guest's egress opens, its node presents its probe; anything but the edge's answer that it recorded the address and it matches the pin (a mismatch, a probe that failed or was slow, an edge that could not be reached) refuses the start, and the session ends `failed` with `release_reason` `egress_mismatch` or `egress_unmeasured`. Its address is recorded either way, on its context's runs. A deployment that measures nothing releases a strict context's session `egress_unmeasured` before asking any node.
- **As it was placed.** A session is held to its context's strictness as it stood when the session was created: making a context strict holds every session created after it, and one created before runs as it was placed; making it loose, or clearing its pin, holds none of its sessions to the old pin, and a start asked again of a strict session whose pin was cleared pins it anew from that session's address.
- **Audited.** Making a context strict or loose, clearing its pin, and its first pin (billet's own, the controller's) are each one `context_egress_changed` record naming the pin before and after. An operator lists an application's strict contexts by their pin with `billet applications contexts strict`, the first thing to read before retiring a host or an address its strict contexts are pinned to.

A context has one writer at a time: its open persisting session. While that session runs, a second persisting start is refused `409 context_locked`, and a start that does not persist runs from the context's ready version beside it. Once the writer's release is asked its profile is saved, within `save_timeout`, before its VMM stops; meanwhile a persisting start is refused `409 context_not_ready` with a `Retry-After` of the save's remaining time, from 1 to 30 seconds. If the session's host is away meanwhile (an upgrade, a restart), the save waits for it, up to an hour from the release, and the refusal's message says the context's last session is waiting for its host. Once the save is kept, the context stays held until the session's VMM is proved stopped, which waits for the host however long it is away. A version is `ready` only once its sealed object was written to the store, read back and verified; a save that fails or runs out of time leaves the context's ready version as it was, and the session says `save_lost`.

A context is pinned to the identity its first ready version was saved with: every later session runs with it, on the golden it was saved on while that golden is published. Once it is not, the next persisting session runs on the newest browser golden, and its save moves the pin forward, never to an older Chrome. While the pinned golden is published but `server.browsers` no longer offers it (its image dropped from `golden_images`, or its shape past `max_vcpu` or `max_memory`), no session of the context starts, answered `503`: retire that golden, or offer it again, and its sessions start.

Each version is sealed on the control plane under its context's own data key before it is kept, so the store holds ciphertext alone and a node holds no key. A deletion destroys that key in the transaction that deletes the context, so a copy of its objects taken before cannot be opened afterwards; the objects themselves are removed from the store later, by the controller.

### Keeping a context signed in

A site's sign-in ends unless it is used. Where `server.browsers.contexts.keep_alive` is configured ([configuration](../reference/configuration.md)), an application may ask the control plane to use a context on a schedule (#1032, [ADR-054](../reference/decisions/adr-054-context-keep-alive.md)): at each slot it starts a short persisting session of the context, opens a page of the site the application names, and reads whether the page shows the profile signed in or signed out. A proved sign-in is saved as the context's new ready version, refreshing it; anything else saves nothing, so the version the end user signed in to is kept.

| Route | What |
|---|---|
| `PUT /api/v1/browser/contexts/<id>/keep-alive` | set it, or replace it: `every_s`, the interval, within the deployment's `min_every` and `max_every`; and `probe`, with `url` (an https page of the site, at most 2048 bytes, with no user information), `signed_in` and `signed_out` (CSS selectors of 1 to 1024 printable characters, different from each other, each of which only one of the two states shows). Its first slot is one interval away, spread across the deployment's window; on a deployment whose host stops when idle, slots fall at fixed times instead, so the first may come sooner. Setting it again clears a pause; the same interval and probe set again keep their next slot, and a changed page or selector forgets what the old probe found |
| `GET /api/v1/browser/contexts/<id>/keep-alive` | read it: its `next_run_at`, why it is `paused`, what its newest definite probe found (`sign_in`, `probed_at`), whether a sign-out is still unanswered (`needs_sign_in`) and its `last_run`: the slot, its session, its `answer` and `reason`, or why the slot was skipped |
| `DELETE /api/v1/browser/contexts/<id>/keep-alive` | stop it, answered with it as it stood; a session already started finishes |

The routes need a key carrying `browser:contexts`; another application's context is one that does not exist, and a deployment that configures no keep-alive answers `501`.

A probe answers one of three things, each only on positive evidence:

- **`signed_in`**: the page showed the `signed_in` selector and not the `signed_out` one, reading after reading for two seconds. The session is saved and released.
- **`signed_out`**: only the `signed_out` selector matched, reading after reading for two seconds, so a page that shows a sign-in link for a moment before it finds the account is not read signed out. One that has only that link for longer is, and so is one that redirects later than that; a busy host makes both more likely. A hidden element matches too. Choose a `signed_out` selector the site adds only once it has decided the account is signed out. The session is released without a save, and `context.needs_sign_in` is told once, through [the events](#events-and-webhooks), with the context's id, its `external_id` and `probed_at`: once for each version found signed out. Ask the end user to sign in again through a persisting session's [live view](#a-sessions-live-view); until that session saves a newer version, the keep-alive's slots are skipped (`awaiting_sign_in`) rather than finding the same again.
- **`unknown`**, with a reason: `neither` or `both` selectors showed within the probe's bound, the page was `not_loaded` or its `navigation_failed`. Nothing is saved, nothing is told, and the next slot comes sooner, ten minutes after the first unknown and doubling to the interval. Two reasons pause the keep-alive until it is set again, since asking again changes neither: `invalid_selector` (the browser refused a selector; correct it) and `not_offered` (the browser golden the context is pinned to runs an engine older than the probe; its operator retires that golden with `billet workspaces goldens retire`, and the context moves to the newest on its next persisting session).

A slot is also skipped, and says why in `last_run.reason`, when the context has no ready version yet (`empty`), when a persisting session holds it (`locked`), when the application's quota refused the session (`quota`), or when no host had room (`no_capacity`); a slot skipped for a quota or for room is tried again after the same back-off as an unknown, and the others at the next interval. A keep-alive's session counts against the application's session quotas like any other.

A keep-alive's session is the control plane's: it is listed with `keep_alive: true` and no `cdp_url`, and CDP, a live view and a release of it are refused `409 keep_alive_session`. It is released when its probe answers, and at its own lifetime whatever happened. The deployment starts no more than `max_per_window` keep-alive sessions within any `window`, across every application. Its session is told to the application as any of its sessions is (`session.started`, `session.ended`, `session.failed`), each naming its `session_id`, which `GET /api/v1/browser/sessions/<id>` says is a keep-alive's.

## Events and webhooks

An application learns what happened to its sessions and contexts from its events (#1028), without polling each session: pushed to a webhook its operator sets, or read in order from a stream. [ADR-053](../reference/decisions/adr-053-application-events.md) records why they work as they do.

| Event | Told when |
|---|---|
| `session.started` | a session's start is proved: with `state` `running` it runs and its CDP endpoint may be reached; with `state` `releasing` its release was asked while it started, and it never runs for its application |
| `session.ended` | a session that ran ends, on its compute's proof; `release_reason` says why its release was asked |
| `session.failed` | a session that never ran ends: its start was not proved, or nothing started |
| `session.idle_timeout` | a session's release is asked because its idle timeout passed |
| `context.saved` | a persisting session's save is made `ready`: its context restores it from now on |
| `context.save_failed` | a persisting session that ran is released without its save; its context keeps the version it had |
| `context.deleted` | a context is deleted |
| `live_view.opened` | a live view's token opens its first view of its session; a viewer reopening with the same token tells nothing more |
| `context.needs_sign_in` | a context's keep-alive found it signed out ([Keeping a context signed in](#keeping-a-context-signed-in)); told once a sign-out, with `external_id` and `probed_at` |
| `webhook.test` | an operator tests the webhook; nothing happened |

Each event is told once, in the transaction that records what it tells, so it is told exactly when that committed. Its body is JSON, the same in a webhook's request and the stream:

```json
{"id":"5d0c…","type":"session.ended","timestamp":"2026-12-04T09:00:00Z","application_id":"7c1f…","seq":42,
 "data":{"session_id":"e077…","state":"released","release_reason":"idle_timeout"}}
```

`data` holds ids (`session_id`, `context_id`, `version_id`, `view_id`), closed words (`state`, `release_reason`, `mode`), a context's own `external_id` and billet's times, each absent where the event has none; never anything a browser's page or its guest wrote, so a session's failure says it failed and the session's record, read through the API, says why. `seq` is the event's place in the application's stream, counted from 1 in the order they were recorded. Events are kept a week.

### Reading the stream

A key carrying `events:read` reads the application's events after a place, in order:

```console
$ curl -s -H "Authorization: Bearer $BILLET_KEY" "https://billet.example.com/api/v1/events?after=41&limit=100"
{"events":[{"id":"5d0c…","type":"session.ended","seq":42,…}],"next":"42"}
```

`after` is the last page's `next` (absent, the start of what is kept), and `limit` 1 to 200 (absent, 100). `next` is the last event's place, or `after` again when nothing new came, so asking again with it misses nothing. An event billet cannot read back as it wrote it ends the page before it, and a page that would begin with it is answered 503: the stream is held at that event, never answered past it. A type a newer billet added is answered as it reads, and a field it added is left out.

### Setting a webhook

The operator sets where an application's events are pushed: an application never sets its own, since the control plane would then send requests wherever a key named, its own network included. The address is a credential, as an alert destination's is, so it is read from a file only you can read, or from standard input, and never given as an argument:

```console
$ (umask 077; printf '%s' 'https://events.example.com/billet/hooks' > hook.url)
$ (umask 077; set -o noclobber; billet applications webhook set backend --url-file "$PWD/hook.url" > backend-webhook.secret)
Set application "backend"'s webhook. Its receivers verify each delivery's webhook-signature with this secret (the Standard Webhooks scheme).
WARNING: this secret is shown once and never again. Store it now where the receiver reads it; ...
```

The address must be https, or plain http to a literal loopback address. Both it and the signing secret are sealed in the ledger under the application's own data key, and nothing billet prints shows either: `billet applications webhook show backend` says whether one is set, by whom, and how its deliveries stand. `set` again replaces the address and makes a new secret; `rotate-secret` makes a new secret and keeps the old one signing beside it for 24 hours, so the receiver can move to it without missing a delivery; `remove` destroys both, gives up on what was still owed, and keeps the events for the stream. Removing the application removes its webhook too. A webhook needs a sealing key (`billet sealing key init`, [Sealing](sealing.md)).

`billet applications webhook test backend` tells the webhook a `webhook.test` event and waits up to 30 seconds (`--wait`) for its delivery's outcome; a test is due at once and asked alone, so testing a receiver that still fails spends none of what its webhook is owed, and any delivered answer wakes everything that waited out an earlier failure, its tries as they are, so a receiver fixed meanwhile is delivered at the next look; the controller sends it, so a control plane must be running.

### Verifying a delivery

Each delivery is a POST of the event's body, signed as the [Standard Webhooks](https://www.standardwebhooks.com) specification describes, so its libraries verify it as written:

- `webhook-id`: the event's id, the same on every try of it; deduplicate by it, since a delivery may arrive twice.
- `webhook-timestamp`: when this try was sent, in seconds since the epoch; refuse one far from now.
- `webhook-signature`: `v1,` and the base64 of an HMAC-SHA256 of `<webhook-id>.<webhook-timestamp>.<body>` under the secret's bytes (the base64 after `whsec_`), one space-separated entry for each secret that signs; any one matching is enough.

```python
import base64, hashlib, hmac

def verified(secret, headers, body):
    key = base64.b64decode(secret.removeprefix("whsec_"))
    signed = f"{headers['webhook-id']}.{headers['webhook-timestamp']}.".encode() + body
    want = base64.b64encode(hmac.new(key, signed, hashlib.sha256).digest()).decode()
    return any(hmac.compare_digest(part.removeprefix("v1,"), want) for part in headers["webhook-signature"].split())
```

### When a delivery fails

A 2xx is delivered. A 4xx other than 429, or a redirect, which is never followed, is given up on at once. Anything else (a 429, a 5xx, a timeout, a connection refused) is tried again after 30 seconds, then a minute, doubling up to an hour, ten tries in all, about three hours, and then given up on. Each try is bounded at ten seconds and sent one at a time to an application's webhook. The control plane looks for what is owed every five seconds, the application owed longest first, and starts a turn for each that has none under way, at most sixteen at once and each at most thirty seconds long, without waiting for any: a webhook that is slow or hangs holds its own turn, never another application's events, and no session or context waits on it. A failed try counts against everything the webhook is owed then, and moves all of it to the same wait: a webhook that does not answer is asked once a try, never once for each event, and what it is owed is given up on together after its tries. Before each send the control plane checks that the delivery is still owed to the webhook it opened, so a webhook removed or replaced in the middle of a turn is sent nothing more; the one send already under way may still reach it, and its answer counts for nothing the webhook that stands is owed. An event told while its webhook waits out a failed try waits with it. Setting a webhook over another sends what the other was owed to the new address, signed with the new secret, afresh: due at once, with tries of its own. Removing it gives up on what it was owed. A webhook whose sealed address or secret does not open counts a failed try; one whose host's keys are not there (a key file missing on a controller restored or promoted before its keys arrived, a key-management key disabled) counts none and waits a minute at a time for them, and anything still owed when its event's week is up is given up on, so nothing is kept for ever. A ledger restored from an archive numbers the events it tells from where the archive left off: a reader of the stream asking after a later place reads nothing new until the numbers pass it, so after a restore read from `after=0` and skip the event ids already seen. Events are delivered in the order they were recorded, but a retry can land after a later event: order them by `seq`.

What was given up on is reported: `billet applications webhook show backend` lists the recent ones with billet's own words for why (never anything the destination answered), `GET /api/v1/application` carries it under `webhook` for a key carrying `events:read`, the control plane logs it, and `billet_application_webhook_deliveries{state}` counts it ([Metrics](metrics.md)). Anything missed can be read again from the stream while it is kept.

## Audit

Billet keeps an audit of what was done with what it runs for an application ([ADR-055](../reference/decisions/adr-055-application-audit.md)), recorded in the transaction of each action:

| Kind | Recorded |
|---|---|
| `key_used` | a key's use of the API, one record a minute for each route, method, status and source, its `uses` counting them |
| `session_started`, `session_release_asked`, `session_ended` | a session a key started, recorded where it is asked whether or not it then runs; its release asked by a key or an operator; and its end on its compute's proof, with the reason it was released |
| `context_created`, `context_read`, `context_written`, `context_deleted` | a context made, read by a session that starts from its saved version, written when a session's save is made its current version, and deleted |
| `live_view_minted`, `live_view_opened`, `live_view_revoked` | a live view's token minted, its views opened (one record a minute for each source, `uses` counting the opens, so per-open detail is aggregated by the minute and the first open of a minute always recorded), and revoked |

Beside them it keeps what was done to the application itself: its registration, its quotas, its keys made and revoked, its embed origins and its webhook. Each record names what it was done to (a session, a context, a token or a key by its id, or for a key's use the route by its pattern, never the path asked: a path the API has no route for is recorded as `/`), who acted (a key of the application, a token's holder, an operator, or the controller), the network address the request came from as the edge saw it, and the key the record is of by its id and listed prefix (the key that asked, or for `key_created` and `key_revoked` the key an operator made or revoked). Never a key, a token, a page's content, an input, or a context's external id. Behind a proxy the address is the proxy's: billet trusts no forwarded header.

A key's uses are counted by the edge and written every ten seconds, and once more after the edge stops serving, at most once: what a write did not record is dropped and counted on `billet_edge_audit_uses_dropped_total` ([Metrics](metrics.md)), so the audit may count fewer uses than were made, never more. A key makes a bounded number of records a minute however its uses are spread. A minute's first 32 addresses keep theirs, by route for the key's first 32 records and then by address and status alone (route `overflow`, method `OTHER`), and an address with no record yet always gets one, so a new address using a key is recorded with it however busy the key's own client is; past them, uses are counted without their address (`source` absent), by route and then by status alone. It keeps its count, and a key asking from many addresses fills no disk. An attempt by a revoked or expired key is refused before it is a use, and is not in the audit.

The audit is kept for `server.edge.applications.audit_retention` (90 days when the applications block writes none, from `24h` to `87600h`), and the controller forgets older records every hour, but never the record a standing application's registration, a standing key's making, a standing application's latest quotas or its latest [allowed hosts](#allowed-hosts) stands on. With no applications block nothing of it is forgotten, so removing the block never shortens what it kept. What was done to an application was kept for ever before this; on the upgrade, records older than the retention are forgotten within the hour, but for those.

The operator exports it by a range of time, one JSON object a line:

```console
$ billet applications audit backend --since 7d
{"id":"9c1e…","at":"2026-12-05T10:02:00Z","kind":"key_used","application_id":"5d0c…","subject":"route:POST /api/v1/browser/sessions","key_id":"a3f2…","key_prefix":"bak_k9Xq2mPa","actor":"application 5d0c… key a3f2…","source":"203.0.113.7","detail":"POST 201","uses":14}
```

Without an application it exports every application's. An application reads its own with a key carrying `audit:read`:

```console
$ curl -s -H "Authorization: Bearer $BILLET_KEY" "https://billet.example.com/api/v1/audit?since=2026-12-04T00:00:00Z"
{"records":[{"id":"9c1e…","at":"2026-12-05T10:02:00Z","kind":"key_used","subject":"route:POST /api/v1/browser/sessions","key_id":"a3f2…","key_prefix":"bak_k9Xq2mPa","method":"POST","status":201,"actor":"application","source":"203.0.113.7","uses":14}],"since":"2026-12-04T00:00:00Z","until":"2026-12-05T10:58:12.418Z","next":"…"}
```

The API answers who acted as a class (`application`, `live_view`, `operator`, `controller`, `other`), never an operator's account on the host or a record's detail, and a key's use's method and status. Either reads up to two minutes ago and no later, the default end of a range: the last minutes' counts are still being written, and a range that ends earlier is whole. A page holds 100 records, or `limit` up to 500, and says the range it read; `next` is the cursor of the next page of the same range, asked with the same `since` (it carries the end), and is refused after the control plane restarts, when the range is begun again. The CLI prints every record of the range; with `--limit` it prints at most that many and fails if the range holds more.

## Developing offline

`billet dev browsers` runs an application's browser sessions on your own machine, behind the same API a deployment serves, so an application's code is written and tested against billet without a deployment, a GitHub App or anything else to set up (#1031). It needs Docker, and it installs Google's Chrome into its browser image, so it asks you to accept Chrome's license by naming it:

```console
$ billet dev browsers --accept google-chrome
billet dev browsers serves the API at http://127.0.0.1:8411/api/v1/ for application 9c1e... (dev).
Its key, shown once: bak_...
Building browser golden 3f2a... on the local Docker daemon; a first build takes a few minutes.
Its browser golden 3f2a... is published: sessions can start.
```

The key is shown once, when the application is first made, or when it holds none that stands; `--new-key` makes another and revokes the rest. A browser image is rebuilt whenever the billet it carries changes, and the old one is retired once the new one is published. Everything it keeps (its ledger, its identity, its contexts) is in one directory, `billet-dev` under `$XDG_STATE_HOME` (else `~/.local/state`), or the one `--dir` names, which must be empty the first time and is held by one process at a time. The application is named `dev` and owned by your local name rather than a GitHub account; no other control plane opens a ledger holding one. Sessions, contexts, the live view and events behave as in a deployment, with three differences:

- Each session runs in a container started fresh from an image built on your Docker daemon, with Chrome's sandbox on under Docker's default seccomp profile and the one rule Chrome's namespaces need, rather than in a microVM.
- A session's container is on a Docker network of the command's own that reaches nothing outside it (`--internal`) and carries nothing between its containers, without a raw socket, and its Chrome reaches out only through a gateway the command serves on the host's address on that network, at port 8412. The gateway holds every session to its list of allowed hosts, and a session with none to public addresses, as a deployment's gateway does: it resolves names through public resolvers (1.1.1.1 and 8.8.8.8, never your own, a VPN's or `/etc/hosts`), and refuses any address on your machine's own networks when it is asked: your machine's, and any inside the prefix of an address one of its interfaces holds, which is how your LAN's other machines are refused (a network that gives your machine a /128 alone names no LAN to refuse). A public address your network routes beyond those (an intranet numbered from public space, reached through a router) is still a destination, as it is from any machine on it. Where your network refuses those resolvers, a session reaches no name.
- The gateway knows a session by its container's address on that network, not by a credential: that is for this command alone, and it trusts every container on the network to be its own, so attach nothing else to it. Your application's own CDP can still ask Chrome for a context with a proxy of its choosing, or none, which reaches only your machine's listeners on the dev network's address, since that network reaches nothing else. An address is one session's at a time, refused to another while it is held, and forgotten before its container leaves the network, or once its container is gone some other way.
- Where the gateway cannot be served (Docker Desktop on a Mac, whose networks are inside its own VM, is not yet measured), the command says so as it starts, its sessions run on Docker's own bridge, reaching what your machine reaches, and a session naming a list is refused as one no host enforces.
- The containers run a Linux billet. On Linux it is the one you ran; on a Mac, name a static Linux build for your daemon's machine with `--billet`.

Its node reaches its control plane over loopback without certificates, as any single-machine deployment's does: on a machine others log in to, anyone who can reach its loopback port could act as its node, so run it where only you do.

## Removing an application

```console
$ billet applications remove backend
Removed application "backend" and revoked its 2 keys not yet revoked. Each is refused on its next request, and the edge ends what it was running.
```

A removal is for good, and it deletes the application's contexts and destroys their data keys in the same transaction. The application's record stays, with when and by whom, and its name may be used again. `billet applications show <id>` (by its id: a removed application's name no longer names it, and may name a new one) lists its keys and what was done to it (registered, its quotas changed, keys made and revoked, removed), never a key and never what a key was used for.
