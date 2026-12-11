# The edge: sign-in, the API and MCP

The edge is the control plane's listener for browsers and programs: people sign in on it, and the app and programs read the HTTP API through it ([ADR-035](../reference/decisions/adr-035-control-plane-api.md), [ADR-036](../reference/decisions/adr-036-sign-in.md)). It is off unless `server.edge` names it, it is served by the controller only, and it serves nothing else of billet's.

## What it serves

Every route the edge serves on the control plane's own host is in a table below: this one, and the authorisation server's under [Tokens for programs, and MCP](#tokens-for-programs-and-mcp); a test holds the two to the routes the edge mounts and the API's document. A workspace's preview host serves its guest and the preview's own few paths ([A workspace's previews](#a-workspaces-previews)). A route under `/api/v1/` that needs a credential answers a request without one with 401, or with the API's refusal (400, 403 or 503) and its JSON error, never a redirect; any other path the edge does not serve answers 404.

| Route | Who | What |
|---|---|---|
| `GET /`, `GET /account`, `GET /workspaces`, `GET /workspaces/new`, `GET /workspaces/<id>`, `GET /schedules`, `GET /schedules/new`, `GET /schedules/<id>`, `GET /jobs`, `GET /jobs/stats`, `GET /jobs/<lease>`, `GET /energy`, `GET /alerts`, `GET /logs`, `GET /fleet` | a browser | the app ([The app](app.md)): signed in, a browser's navigation to any of its paths is given the app's page, under the app's own content security policy; signed out, it is sent to the one way this edge signs people in, or shown a page offering each where there are several (a page saying there is none, 404, where none is configured), each bringing it back to the path it asked for. A session that cannot be read, or that a new sign-in would not mend, is said on a page, never redirected, and two session cookies are said too, the cookies kept. A request that is no browser's navigation and holds no session is answered as the API answers it, with its refusal's JSON; a request with a bearer token, or a signed-in one that is no navigation, is answered 400 pointing at `GET /api/v1/session`. Only the paths the app's router names are its own; any other stays 404 |
| `GET /_expo/<path>`, `GET /assets/<path>` | a signed-in browser | the app's files, its bundles and its images, byte for byte as its committed export holds them; signed out, the API's 401, and a path naming no file is 404, never the page |
| `GET /auth/github/start`, `GET /auth/github/callback` | anyone | sign in with the deployment's sign-in GitHub App; a sign-in with no `return` comes back to `/` |
| `GET /auth/oidc/<name>/start`, `GET /auth/oidc/<name>/callback` | anyone | sign in through a configured OpenID Connect issuer that has a client; for an issuer with an `assertion`, `start` signs the person in at once from the token the proxy in front of the edge put on the request, and there is no callback |
| `GET /auth/link/github`, `POST /auth/link/github` | a browser an issuer with `link_github` signed in | the page, and its form, that link the person's GitHub account through the sign-in App; the post needs the public origin in `Origin` and the page's form token or the session's CSRF token in `X-Billet-CSRF`, and comes back through `/auth/github/callback` |
| `POST /auth/link/github/remove` | the same | remove the person's link, which ends every session of theirs; the same `Origin` and token, and `account`, the GitHub id the caller saw linked: a link that has changed since is answered 409 and kept |
| `POST /auth/sign-out` | a signed-in browser | end its session; needs the public origin in `Origin`, and the session's CSRF token, in `X-Billet-CSRF` (answered 204) or in the form the app posts for its sign-out (answered with a page saying the browser signed out, or that the page is out of date) |
| `GET /healthz` | anyone | `ok` while this process serves the edge |
| `GET /api/v1/openapi.json` | anyone | the API's OpenAPI document, the one the repository commits |
| `GET /api/v1/session` | a person's session or bearer token; an application's key is refused | who the request is for and which repositories they see, and whether they see the deployment's fleet (`fleet`) |
| `GET /api/v1/jobs` | a person's session or an issuer's bearer token; a token billet minted and an application's key are refused | the jobs they may see, newest assignment first, each with its state (`waiting`, `running`, `finished`, or `ended`: its lease ended with no result from GitHub recorded yet) and how long it waited and ran, null where the ledger has not recorded both ends or they are out of order, narrowed by `repository`, `workflow`, `tier`, `since` and `until`, a page of `limit` (at most 200) at a time, continued by `cursor` |
| `GET /api/v1/jobs/stats` | the same | how long the jobs they may see that started in the last `window` (`24h`, `7d` by default, or `30d`) waited and ran, at p50, p90 and p99 each with the job that holds it, tier by tier with the vCPU-hours charged and the CPU used over the CPU charged, each with how many jobs it is over (null, never zero, where none was recorded or measured), and the ten workflows whose runs took longest at p90, narrowed by `repository` and `tier`; each tier's waits and runs counted by `histogram_edges_ms` (from 5 seconds to an hour, open at both ends). With `compare=before`, `before` is the same span just before over the same jobs, with its own ends and a `state`: `compared` with its tiers, or `partial`, `unrecorded` (the ledger records no job from before it began), `unreadable` or `not_in_time` (waited for five seconds; the read goes on for the next request) with none; the state is the deployment's, as `partial` is, and says nothing of any one repository. One read of a window, and of the window before it, serves every caller for a minute, each answered only the jobs they may see; a person asks at most 30 times a minute (429 past it) |
| `GET /api/v1/jobs/trends` | the same | how the jobs they may see that started in the last `window` (`24h` in hours, `7d` by default in six-hour stretches, or `30d` in days) went over it, stretch by stretch: how many, by GitHub's result (succeeded, failed, cancelled, anything else or none yet), and their wait and run at p50 and p90 (null, never zero, where no job of the stretch recorded one), with the whole window's beside them, narrowed by `repository` and `tier`. Counted from the statistics' own read of the window, so the two say the same of it and a window is read once for both; a person asks at most 30 times a minute (429 past it), apart from the statistics' 30 |
| `GET /api/v1/jobs/energy` | the same | the energy of the jobs they may see that started in the last `window` (as the trends bucket it), narrowed by `repository` and `tier`: the whole window's, stretch by stretch, and by tier, by the fifteen workflows whose largest source measured the most, by repository and by host (a node by its name, a bought shape no node is recorded for by its type). EACH SOURCE IS KEPT APART, never summed: the CPU's RAPL counter (its jobs' share, and the host's idle draw it split off), RAPL unsplit, a meter at the wall, macOS's estimate for the VM's process, and for a bought shape no host measured an estimate by Cloud Carbon Footprint's model, said as `estimate`; each with its jobs, its active and idle microjoules and one job's at p50 and p90. A job with none of these is counted `unmeasured`, never as energy none. Counted from the statistics' own read of the window; a person asks at most 30 times a minute for the trends and the energy together (429 past it) |
| `GET /api/v1/jobs/counts` | the same | how many of the jobs they may see were assigned in the last `window` (`24h`, `7d` by default, or `30d`), by the state the list says each is in and GitHub's result, narrowed by `repository` and `tier` (never by workflow, whose ref carries its branch), over the window's newest 200,000 jobs and one more; a window that held more than 200,000 says `partial` (the deployment's, every repository's together), each count then at most the true one. One read of a window serves every caller for a minute, each answered only the jobs they may see; a person asks at most 30 times a minute (429 past it), apart from the statistics' 30 |
| `GET /api/v1/jobs/<lease>/usage` | the same | what one job's host measured it use over its run, sample by sample, as its usage report carried it: CPU, memory, disk read and written, network received and sent, every column cumulative but memory (a level at each sample), thinned to at most 720 points with every total kept, each point naming why the host did not see the interval ending at it, and the groups the host did not measure (zero for that reason, never measured as zero). While a job runs, the series is what the node running it has measured so far, read from it at each request (`live` true; the job's final series comes with its usage report, at its end). A job with no series says why: a running job's node too old to be asked (below wire 116), unreachable, or measuring nothing of it yet; no report yet; a report without one; or one deleted past `server.job_detail_retention`. Answered only to who may see the job, as its record is; a person reads at most 60 a minute (429 past it) |
| `GET /api/v1/jobs/<lease>/logs`, `GET /api/v1/jobs/<lease>/logs/lines` | the same, where a tier keeps its jobs' logs (`tiers[].logs.keep`; elsewhere 501) | one job's log ([ADR-031](../reference/decisions/adr-031-job-logs.md)): its steps and the ranges of each step's lines from this control plane's index (saying when it misses the job's first lines or lines between two it holds, since its days are removed past their age and size; lines after the last it holds are not told apart from lines not shipped yet), and the lines from `first` to `last` (at most 2,048) read from the node that ran it, labelled as what the job wrote. Answered only to who may see the job, as its record is; a node that is not connected is 503, and one that no longer keeps the job's log says so (`held` false). A person reads at most 120 times a minute and holds at most two of the eight reads that ask nodes at once and two of the four that read the index (429 past them); a read that waited five seconds for a place is 503 |
| `GET /api/v1/logs/search` | the same, where a tier keeps its jobs' logs (elsewhere 501) | the lines of the logs of the jobs they may see that started in the last `window` (`24h` by default, or `7d`) holding the terms of `q` (whitespace separates terms, double quotes make a phrase, a leading minus excludes, each at least three characters), narrowed by `repository` and `level` (`error`, `warning`, `other`), newest first, at most `limit` (50 by default, 100 at most), each with its job, step and line and its text read from the node that ran it, or why not (`node_away`, `not_held`, `unreadable`, `not_in_time`). The jobs are those of the statistics' shared read of the window that they may see, and the index matches those jobs' rows and no other job's, so no line, count or bound on matches of a job they may not see reaches the answer ([ADR-031](../reference/decisions/adr-031-job-logs.md)). `matches` counts the lines that matched, `at_least` once it reaches 10,000; `partial` says it may have missed lines: the window held more of the deployment's jobs than one read takes (the deployment's, as for the statistics), it matched a million of their rows, ran out of its 12 seconds, or the index holds no day as early as the window's start. A person searches at most ten times a minute (429 past it) and one search at a time; at most two run at once, each holding its place until its lines' text is read within eight seconds in all and three for one job. A query the index cannot search is 400 with why, before it counts; an index that is not there, or a read that failed, 503 |
| `GET /api/v1/jobs/<lease>/terminal` | a person's browser session, by a GitHub account or one their issuer's subject linked; any token, an application's key and an issuer's bearer token are refused; where a tier sets `debug.ssh` (elsewhere 501) | whether they may open a terminal in the job's VM now, and the path of the WebSocket it is opened on ([A terminal in a job's VM](#a-terminal-in-a-jobs-vm)); refused in billet's own words: 404 a job they may not see, 501 a tier that offers none, 409 a VM that is not running, 403 anyone but the person who triggered the run attempt with write access now, 503 could not tell; 30 a minute |
| `GET /api/v1/jobs/<lease>/attach` | the same | a terminal in the running job's VM, a WebSocket ([A terminal in a job's VM](#a-terminal-in-a-jobs-vm)) |
| `GET /api/v1/alerts` | the same, where `server.alerts` names rules (elsewhere 501) | the deployment's alert rules, read-only: every rule by its name, what it fires on, how many in a row and its cooldown, and whether an operator muted it; its match only where every repository it could name is one they may see (any pattern under an owner they see whole, or the one repository they see that it names exactly), null otherwise; and the newest notices about jobs they may see, each once whatever the destinations it was owed to, pending, sent or not sent, the newest 100 of them, read from the newest notice on, each admitted by its job's repository, so nothing of another repository's bounds theirs; a notice whose job's failed VM its tier holds (`debug.hold_on_failure`) on a tier that opens a terminal in a browser (`debug.ssh`) says until when (`held_until`), read from the ledger's holds still holding of leases it still holds, as `billet status` lists them, and whether this person may open its terminal is the terminal's own to say. Nothing of a destination, its address or why a notice failed is shown. A person reads at most 60 times a minute |
| `GET /api/v1/fleet` | a person's session whose GitHub id `server.edge.fleet.viewers` names: a GitHub sign-in's, or an issuer's linked to that GitHub account; anyone else, an issuer's bearer token (which carries no GitHub id), a token billet minted and an application's key are refused (403), as everyone is where the block is absent | the deployment's fleet (#519): every host it still expects to answer, offline ones included and decommissioned ones not, each `serving`, `draining` (cordoned) or `offline`, with what it contributes and what the ledger charges it now (its jobs' leases and its workspace computes, counted apart, read in one statement), never a reading of its load; the deployment's ceiling; and each tier's queue as its listener last published it (how many wait for room and since when, whether a host is what they wait for, the allocator's last refusal), a queue that was never published or could not be read said so, never as nothing waiting. `GET /api/v1/session`'s `fleet` is false for a token billet minted, as the route refuses it. Read-only; a viewer reads it at most 30 times a minute (429 past it) |
| `GET /api/v1/jobs/<lease>` | the same | one job's record, as `billet jobs show --json` prints it, without what a repository reader is not shown |
| `GET /api/v1/workspaces`, `POST /api/v1/workspaces`, `GET /api/v1/workspaces/<id>`, `DELETE /api/v1/workspaces/<id>` | a GitHub person's session, or a token approved for the API | the person's own workspaces, listed, created, read and removed ([Your own workspaces](workspaces.md#your-own-workspaces-billet-ws)) |
| `POST /api/v1/workspaces/<id>/fork`, `POST /api/v1/workspaces/<id>/suspend`, `POST /api/v1/workspaces/<id>/resume`, `POST /api/v1/workspaces/<id>/recover`, `POST /api/v1/workspaces/<id>/agent/start`, `POST /api/v1/workspaces/<id>/agent/task`, `POST /api/v1/workspaces/<id>/tasks/<task>/confirm`, `POST /api/v1/workspaces/<id>/tasks/<task>/discard` | the same | fork, suspend or resume one, recover one that needs recovery onto its old checkout, start its coding agent again, give it a task, or confirm or discard the task an MCP client asked for it, its owner's alone |
| `PUT /api/v1/workspaces/<id>/shares`, `DELETE /api/v1/workspaces/<id>/shares` | the workspace's owner | share it with a person as a viewer or a collaborator, or stop sharing it ([Sharing a workspace](workspaces.md#sharing-a-workspace)) |
| `GET /api/v1/workspaces/<id>/attach` | the owner, or a collaborator a share names, where the edge serves terminals | a terminal in the running workspace, a WebSocket ([A terminal in a workspace](#a-terminal-in-a-workspace)) |
| `GET /api/v1/schedules`, `POST /api/v1/schedules`, `GET /api/v1/schedules/<id>`, `PATCH /api/v1/schedules/<id>`, `DELETE /api/v1/schedules/<id>` | a GitHub person's session, or a token approved for the API | the person's own scheduled workspaces ([Scheduled runs](workspaces.md#scheduled-runs)) |
| `POST /api/v1/schedules/<id>/run`, `GET /api/v1/schedules/<id>/runs`, `GET /api/v1/schedules/<id>/runs/<run>` | the same | run one now, and read its runs |
| `POST /api/v1/golden-requests`, `GET /api/v1/golden-requests`, `GET /api/v1/golden-requests/<id>`, `DELETE /api/v1/golden-requests/<id>` | the same | ask for the first golden of a repository the person may write, and read or withdraw their own requests ([Workspaces](workspaces.md), #1588) |
| `GET /api/v1/secrets`, `POST /api/v1/secrets`, `GET /api/v1/secrets/<id>`, `DELETE /api/v1/secrets/<id>`, `PUT /api/v1/secrets/<id>/value`, `PUT /api/v1/secrets/<id>/repositories` | a session signed in with GitHub; a token billet minted, and an issuer's session, are refused | workspace secrets ([ADR-043](../reference/decisions/adr-043-workspace-secrets.md)): the person's own, reaching repositories GitHub says they may write to, and a repository's, which only someone GitHub says is its admin declares, reads, sets or removes; a listing names declarations and their states for one `repository`, and no answer carries a value. A repository the person's grant does not see answers as none; one person makes at most 60 of these requests a minute, and they at most 200 reads of GitHub an hour, everyone's together 500 an hour of billet's counting. An owner's secret's reach is changed by `keep`, the ids it reaches already, and `add`, names to prove. A value's body is read up to about 1.4 MiB, every other route's up to 64 KiB |
| `GET /api/v1/application`, `PUT /api/v1/application/embed-origins` | an application's key, the latter carrying `browser:embed` | the application as it stands, and the origins its live view may be framed by ([Applications](applications.md#embedding-the-live-view)) |
| `GET /api/v1/events` | an application's key carrying `events:read` | its events, as a stream it reads from a place ([Events and webhooks](applications.md#events-and-webhooks)) |
| `GET /api/v1/audit` | an application's key carrying `audit:read` | what its keys, sessions, contexts and live views did ([Audit](applications.md#audit)) |
| `POST /api/v1/browser/sessions`, `GET /api/v1/browser/sessions`, `GET /api/v1/browser/sessions/<id>`, `POST /api/v1/browser/sessions/<id>/release` | an application's key carrying `browser:sessions`, with `server.browsers` | its browser sessions, started, listed, read and released ([Browser sessions](applications.md#browser-sessions)) |
| `GET /api/v1/browser/sessions/<id>/cdp` | an application's key carrying `browser:sessions`, with `server.browsers` | the session's browser over CDP, a WebSocket ([Driving a session over CDP](applications.md#driving-a-session-over-cdp)) |
| `POST /api/v1/browser/sessions/<id>/live-view`, `DELETE /api/v1/browser/live-views/<id>` | an application's key carrying `browser:live-view` | mint a token for one session's live view, or revoke one ([A session's live view](applications.md#a-sessions-live-view)) |
| `GET /api/v1/browser/sessions/<id>/view` | the live view's token alone, in its subprotocols, with `server.browsers` | the live view, a WebSocket |
| `GET /browser/sessions/<id>/live`, `GET /browser/live-view/<file>` | anyone | the live view's page and its own scripts, framed only by the application's embed origins ([Embedding the live view](applications.md#embedding-the-live-view)) |
| `POST /api/v1/browser/contexts`, `GET /api/v1/browser/contexts`, `GET /api/v1/browser/contexts/<id>`, `DELETE /api/v1/browser/contexts/<id>` | an application's key carrying `browser:contexts`, with `server.browsers` | its browser contexts, made, found by name, read and deleted ([Browser contexts](applications.md#browser-contexts)) |
| `PUT /api/v1/browser/contexts/<id>/keep-alive`, `GET /api/v1/browser/contexts/<id>/keep-alive`, `DELETE /api/v1/browser/contexts/<id>/keep-alive` | the same | keep a context signed in, read how, or stop; answered 501 where keep-alives are not configured ([Keeping a context signed in](applications.md#keeping-a-context-signed-in)) |
| `GET /previews/authorize`, `GET /previews/oauth/callback` | a signed-in browser, with `previews` | a workspace's preview handed off to the browser that asked, and an application's sign-in brokered back to its preview ([A workspace's previews](#a-workspaces-previews), [An application's sign-in in a workspace](#an-applications-sign-in-in-a-workspace)) |

With `server.edge.tokens`, the edge also serves its authorisation server and MCP ([Tokens for programs, and MCP](#tokens-for-programs-and-mcp)). With `server.edge.applications`, it takes an application's key (`Authorization: Bearer bak_…`) on the API, at `GET /api/v1/application`, at `GET /api/v1/events` (its events, [Applications](applications.md#events-and-webhooks)) and, with `server.browsers` too, at the browser session routes and a session's CDP WebSocket, and a session's live view takes the token its application minted, alone; a person's routes refuse such a key ([Applications](applications.md#browser-sessions)).

A person sees the jobs of the repositories the deployment serves that they may see: through the sign-in App, the repositories GitHub lists for them; through an issuer, the issuer's grant. Everything else, a job whose repository was never recorded included, is answered as if it did not exist. A request GitHub, an issuer or the ledger could not answer is refused with 503, never answered with less.

## Setting it up

1. **Create the sign-in GitHub App** on the organisation (or, for a repository target, the account) the deployment serves, under Settings, Developer settings, GitHub Apps: the callback URL `https://<your edge>/auth/github/callback`, "Expire user authorization tokens" left on, the webhook turned off, and under Repository permissions **Metadata: Read-only** and nothing else. Choose Metadata yourself: an App with no permission at all installs with no repositories, and nobody can sign in through it. Install it on all repositories (for a repository target, on that one repository). GitHub says a private key must be generated first; it need not be, and a sign-in App never needs one. Generate a client secret under the App's Credentials, where it is shown once. It is a separate App from the runner App on purpose: it never touches a runner, and the runner App never gains a person. Leave it private ("Only on this account") when everyone who signs in is a member of the one organisation it serves: GitHub hides a private App from everyone else, with a 404 at its authorize page. Make it public ("Any account") when the deployment serves more than one owner, since a private App cannot be installed on another account, or when outside collaborators sign in; anyone can then authorise it, which gives them nothing, because billet refuses a person who sees no served repository ([the sign-in record](../reference/records/sign-in.md)).
2. **Put the client secret in a file only the service account can read** (`install -m 0600 -o billet /dev/stdin /etc/billet/signin-client-secret`), or in an environment variable of the service's.
3. **Give the edge a certificate** if it will listen off this host, or bind it to loopback behind a proxy that terminates TLS. The service runs with no capabilities, so use a port above 1023.
4. **Add the block** to `billet.yaml` and restart the control plane:

```yaml
server:
  edge:
    listen: 0.0.0.0:8443
    allow_remote: true
    public_url: https://billet.example.com:8443
    tls: {cert_file: /etc/billet/edge.crt, key_file: /etc/billet/edge.key}
    github:
      client_id: Iv23liExample
      client_secret_file: /etc/billet/signin-client-secret
```

`public_url` is what a browser shows in its address bar, scheme, host and port, and nothing else; billet pins the sign-in redirect, its cookies and every `Origin` check to it. An edge that cannot be served, its address in use or its certificate or secret unreadable, is logged at Error and leaves the control plane scheduling; `journalctl -u billet-server` says why.

## Behind a proxy

Bind the edge to `127.0.0.1:8443` with no `tls`, terminate TLS in the proxy, and set `public_url` to the proxy's origin. The proxy must pass the `Origin`, `Cookie`, `Authorization` and `X-Billet-CSRF` headers through unchanged, and must not cache anything (every answer says `Cache-Control: no-store`).

## Trusting your own identity provider

An issuer under `server.edge.oidc` signs its subjects in, and programs present its tokens as `Authorization: Bearer`. Its subjects see its `grant`, which names organisations the deployment serves whole and repositories it serves, and can be limited to subjects carrying a claim:

```yaml
    oidc:
      - name: corp
        issuer: https://idp.example.com
        audience: billet
        client_id: billet-web
        client_secret_env: BILLET_OIDC_SECRET
        required_claim: {name: groups, value: ci-readers}
        grant: {owners: [acme]}
```

A bearer token must be signed by the issuer (RS256, ES256 or EdDSA), name `audience` in `aud`, and be unexpired; an ID token from a browser sign-in names `client_id` instead. Leave `client_id` out for an issuer that only vouches for programs.

## Behind Cloudflare Access

An identity-aware proxy in front of the edge signs people in itself and puts a token it signed on every request it lets through. Cloudflare Access is one, and was measured ([the sign-in record](../reference/records/sign-in.md)): its team domain is an OpenID Connect issuer, so it is configured as one, with an `assertion` naming where Access puts its token:

```yaml
    oidc:
      - name: access
        issuer: https://<team>.cloudflareaccess.com
        audience: <the application's AUD tag>
        assertion: {header: Cf-Access-Jwt-Assertion}
        link_github: true
        grant: {owners: [acme]}
```

`issuer` is the team domain exactly, with no trailing slash, and `audience` is the Access application's Application Audience (AUD) tag, under its settings. Access also hands the browser the same token as its `CF_Authorization` cookie; an issuer whose people do not link GitHub may name it as `cookie`, read only when the header is absent, while one with `link_github` reads the header alone, which only Access sets (a cookie can be planted by a sibling host, and would sign the browser's person in as the planter, whose GitHub link they then made). A person reaching the edge through Access signs in at `/auth/oidc/access/start` (add `?return=/somewhere` to come back to a page), with no further prompt: billet verifies the token Access sent against the team's keys, for that audience, and starts an ordinary session. Every later request of that session must come through Access with a token for the same person; one that does not is refused, so a session cookie carried to the edge's own address, past Access, does nothing. A session ends no later than the Access session its token came from. Signing out works with or without the token, unless the token names somebody else, and a session whose issuer no longer names an `assertion` asks its person to sign in again rather than going on without the proxy. Access's token is a browser's, never a bearer token: present it as `Authorization: Bearer` and it is refused. Programs use an issuer of their own, configured without an `assertion`.

What ends a person's access: revoking their Access session (or the application's tokens) sends their next request back to Access's sign-in, and `billet sessions revoke` ends their billet sessions. Changing the application's policy alone does not: Access judges the policy at sign-in, and an open Access session goes on until it expires (measured 2026-12-01). To remove somebody at once, revoke them in Access and here.

Keep the edge reachable only through Access (a Cloudflare Tunnel to a loopback `listen`, for instance), and with `public_url` the Access application's hostname. For an issuer with `link_github`, use a hostname no host you do not trust can set cookies for (a domain of its own, or a parent domain whose every host is yours): billet reads only Access's header there, but how Access itself treats a `CF_Authorization` cookie another host planted on the parent domain was not measured. To stop an issuer reading the proxy's token, change its `audience` along with removing its `assertion`: with the AUD tag left as the audience, the Access token every browser of that application holds would then pass as a program's bearer token. One person may hold 32 sessions signed in through the proxy at once and make 120 in an hour; past either, a sign-in is answered `429 too_many_sessions`. A browser already signed in as the same person is sent on without a new session. A service token's requests carry a token with no subject, which signs nobody in; programs use bearer tokens, and `billet ws` (#517) carries Access's credential beside billet's own.

## Linking a GitHub account

A person an issuer signed in is known by the issuer's subject, while workspaces decide by a GitHub identity proved able to write the repository. With `link_github` on their issuer, and `server.edge.github` configured, the person opens `/auth/link/github` while signed in, confirms, and is sent to GitHub to prove an account through the sign-in App; when GitHub names them and they see at least one served repository, the link is written and their session counts as that GitHub person from then on, as does every later sign-in of theirs. What they see of jobs stays their issuer's `grant`. The sign-in App's one callback serves both GitHub sign-in and linking, so nothing more is registered with GitHub, and a private sign-in App works as long as the person's GitHub account can see it (see the visibility advice above).

```console
$ billet sessions links
$ billet sessions unlink --subject <sub> --issuer https://<team>.cloudflareaccess.com
```

One GitHub account is linked to one identity at an issuer: a second identity claiming it is refused. Linking another account replaces the link and signs out the person's other sessions; re-proving the same account (under a new GitHub login, say) leaves their sessions standing and renames the account on each, so to end them as well, revoke them with `billet sessions revoke`. Unlinking, by the person or by `billet sessions unlink`, removes the link and ends every session of theirs. A link holds no GitHub credential, so a linked person cannot approve a token for a program, which still needs a GitHub sign-in.

## A workspace's previews

The edge serves each preview port of each running workspace at an origin of its own, `https://p<port>-<workspace id>.<domain>`, on the same listener ([ADR-040](../reference/decisions/adr-040-relay-channel-and-preview-edge.md)). The bytes reach the workspace through the relay channel its node dialled, so no node opens a port for them. A preview is its owner's alone. Only a port the workspace's network lists, and `server.workspaces.network.preview_ports` still allows, is reachable.

1. **Choose a domain that serves nothing but previews**, on a registrable domain of its own: `previews-acme.net`, not `previews.acme.com` beside `billet.acme.com`. The edge refuses a domain that is the public origin's host, around it, inside it, or shares its registrable domain, because a preview runs a workspace's code, and that code must reach no cookie of the control plane's.
2. **Point a wildcard DNS record** (`*.previews-acme.net`) at the edge.
3. **Get a wildcard certificate** for `*.<domain>`, and give its key the same mode as the edge's (`0600`, owned by the service account).
4. **Add the domain to the Public Suffix List** (publicsuffix.org). Off the list, a browser treats every preview under the domain as one site, so one workspace's code can set a cookie the next workspace's preview receives. `billet check` says whether the list this billet carries has the domain.
5. **Add the block** and restart the control plane:

```yaml
server:
  edge:
    # ... as above
    previews:
      domain: previews-acme.net
      tls: {cert_file: /etc/billet/previews.crt, key_file: /etc/billet/previews.key}
```

Behind a proxy that terminates TLS for the edge, leave `previews.tls` out and route `*.<domain>` to the same edge port; the proxy must pass `Host` through unchanged. On a loopback `http` edge for a browser on the same machine, use a domain under `localhost` (`previews.localhost`), which browsers resolve to this machine.

**How a person reaches a preview.**
- They find its URL in the workspace's answer from the API (`previews`, each port and its URL, as `GET /api/v1/workspaces/<id>` and the list name them), which names exactly the ports the edge serves: those the workspace's network lists that `server.workspaces.network.preview_ports` still allows. A URL is where the preview would be, not a promise it answers: a workspace that is not running serves none, and its application must be listening.
- They open its URL. The edge sends the browser to the control plane's origin, which checks the signed-in person against the workspace. The browser then comes back with a one-time code, which only that browser can redeem, and is given a cookie for that preview alone. A link holding a code works for nobody else.
- The preview's session is bound to the person's control-plane session. Signing out, a revocation, a grant that no longer sees the workspace's repository, or the session's expiry ends it. The workspace being suspended, moved or destroyed ends every stream the preview has open; a preview session still authorised binds again when the workspace runs again.
- What reaches the application is the person's request without billet's credentials: its cookies, a billet token or an application's key in any field or cookie, a token of a trusted issuer for the edge's own audience in `Authorization` or a field named like it, and the headers and cookies a front end puts its assertion in (Cloudflare Access's, and any configured issuer's). The application's own cookies and `Authorization` pass through, its own token from the same identity provider included, since it names the application's audience and not the edge's; so do requests from its other preview ports. A request from any other origin (another workspace's preview, another site) is refused, and a preview cannot register a service worker.
- An application whose sign-in the edge brokers for a preview is handed at its callback only the code flow's answer: `code`, `state`, `error`, `error_description`, `error_uri` and `iss`. Anything else a provider adds to its redirect is dropped, and an answer that repeats one of those is refused; OpenID Connect's `session_state` included, so an application that monitors its provider's session through it does not get it behind a preview. The redirect carries an empty fragment, so nothing in the provider's fragment reaches the page either.
- Every answer is sent `Cache-Control: private, no-store`, and a development server's CDN cache headers (`CDN-Cache-Control`, `Surrogate-Control`, `X-Accel-Expires` and the like) are dropped. Turn proxy caching off for the preview domain in any proxy in front of the edge.

**The preview contract** ([ADR-045](../reference/decisions/adr-045-preview-contract.md)). What the edge strips is defence in depth: it cannot recognise a credential a third party forwards in a field or an encoding of its own, nor tell a cookie another service set on a parent domain from the application's. A guest is kept from the edge's credentials by three things the deployment keeps, which `billet check` states for a deployment serving previews:

1. **No identity front end covers the preview domain.** Cloudflare Access, an identity-aware proxy, oauth2-proxy or mod_auth_openidc in front of the control plane's host is fine; in front of `*.<domain>` it adds the person's credential to every request a guest is sent. Route the preview domain to the edge around it (a separate Access application that bypasses, a separate tunnel hostname, or a load balancer rule).
2. **No other service sets a cookie on the preview domain or a domain above it.** A domain kept for previews alone, as step 1 above asks, keeps this.
3. **No application in a workspace is given the edge's audience.** An application signing its people in at the same identity provider uses a client of its own, so its tokens name its own audience and never `server.edge.oidc[].audience`.

A request to a preview that carries what a front end adds (Cloudflare Access's fields or cookies, a configured issuer's assertion, or a trusted issuer's token for the edge's audience in an authorization field) is still served, with those taken out, and is counted on `billet_edge_preview_stripped_total{reason}` (see [Metrics](metrics.md)). The edge logs a warning once per preview binding naming the fields, never what they held, and `billet check` warns while the count is not zero, by reason. A count almost always means a front end covers the preview domain, so fix the routing; it can also be a client that sent such a field itself. The counter counts since the control plane started, so after fixing the routing, watch that it stops growing rather than for zero.

## A terminal in a workspace

`billet ws attach <workspace>` opens a shell in one of the person's own running workspaces, as the runner account that owns its checkout and starting there, through the edge and the node's relay channel ([ADR-040](../reference/decisions/adr-040-relay-channel-and-preview-edge.md)): no node opens a port for it. It is `GET /api/v1/workspaces/{id}/attach`, a WebSocket speaking `billet.attach.v1`, and needs nothing configured beyond the edge, `server.edge.tokens` for the command line's sign-in, and a workspaces App the owner can be proved through.

- **Only the owner**, by GitHub's id, and only while GitHub still lets them write to the repository and their sign-in stands: that is asked when the terminal opens and again at every `authorization_recheck`. A terminal is write access to the checkout. A recheck GitHub does not answer in 30 seconds ends the terminal, and the next attach asks again.
- **What ends it**, and the code the command line is told: the shell's exit (1000); the control plane stopping (1001); sign-out, a revocation, a token's expiry or GitHub refusing the owner (4401, after which the command refreshes its token once and attaches again); the workspace suspended, moved or stopped (4409, after which it reads the workspace again and attaches only if it runs); the relay to the guest ending, as a snapshot's restore ends it (4502, joined again after a backoff).
- **A guest from before this release** serves no workspace terminal, and attach answers that it is not offered.
- A person holds at most 8 terminals at once, and the control plane 128.
- **A command line's terminal lasts at most its access token's hour**: the token's expiry ends it (and the shell in it), and `billet ws attach` refreshes and attaches again with a new shell in the same checkout. A terminal opened from a signed-in session lasts as long as the session.

## A terminal in a job's VM

The person who triggered a job's run can open a shell in its VM from the app's job page, on a tier that sets `debug.ssh`, as they can over the SSH gateway ([ADR-038](../reference/decisions/adr-038-ssh-attach.md)) with no key and no client of their own. The page asks `GET /api/v1/jobs/{lease}/terminal` first, since a browser cannot read why a WebSocket's upgrade was refused, and then opens `GET /api/v1/jobs/{lease}/attach`, a WebSocket speaking `billet.attach.v1`, through the node's relay channel as a workspace's terminal is.

- **Only the person GitHub records as triggering the run attempt the job ran in**, by GitHub's numeric id, from a browser signed in to billet, with write access to the repository now, on a run that is not a fork's: the SSH gateway's own decision, read from the ledger and GitHub's record of the attempt, with the permission read last. It is asked when the terminal opens and again at every `authorization_recheck`, and at least every five minutes, as the gateway's terminals are.
- **What ends it**: the shell's exit (1000), the control plane stopping (1001), sign-out, GitHub's no, or a recheck that could not tell within 30 seconds (4401), the job's VM no longer running (4409, "the job's VM is no longer running"), the relay lost (4502).
- **The same book as every terminal in a job's VM**: the edge refuses a terminal in a VM that already holds four of any kind, the SSH gateway bounds its own at four, and a hold on a failed job's VM ends early only once a shell exited and the last terminal of every kind has closed. Each terminal's opening is logged with the lease, node, tier, GitHub login and id and the request's source, and its end with its duration and whether its shell exited.
- Whatever passes through the terminal is the guest's, as it is for an operator; the page shows it and copies none of it into anything else.

## An application's sign-in in a workspace

An application in a workspace often signs its person in with an OAuth provider (GitHub, Google, an identity provider of its own), and a provider redirects only to URLs registered with it in advance. A preview's origin is its workspace's alone, so no one URL could be registered for every workspace. The edge brokers the flow through one callback instead ([ADR-040](../reference/decisions/adr-040-relay-channel-and-preview-edge.md)).

- **Register once** with the provider, for every workspace: `<public_url>/previews/oauth/callback`.
- **Start the flow from the preview**, rather than sending the browser to the provider directly: `/__billet/oauth/start?to=<the provider's authorisation URL>&callback=<a path on the preview>`. The authorisation URL names the broker's callback as its `redirect_uri`. The edge swaps the application's `state` for a ticket bound to the person's session, the workspace and the compute it runs on. The provider's answer comes back to the application's callback path with the application's own `state`.
- **Only the person who started it, in ten minutes, while the workspace runs where it did.** A ticket is used once. A sign-in started in one browser and finished in another, or across a suspend or a move, is refused, and the application starts it again.
- The provider must answer in a redirect's query: a `response_mode` of `form_post` or `fragment` is refused, because a form posted from another site carries no session cookie.
- The control plane's own sign-in is never a provider here, and its own authorisation server sends no code to the control plane's origin or to a preview.

**An application's own URLs.** A workspace's guest is told each preview port's URL. The guest agent writes them at every start to `/run/billet/previews.json` and `/run/billet/previews.env`, as `BILLET_PREVIEW_URL_<port>=https://p<port>-<workspace id>.<previews domain>`, so an application can name its own origin for CORS or its redirects. A guest image from before this release, or a node below it, is told none.

## Sessions and revoking them

A session lasts at most `session_lifetime` (12 hours by default). What a GitHub person may see is read again from GitHub every `authorization_recheck` (5 minutes): a repository they lose is gone from the first request after the next recheck, so within that interval, and a person who sees nothing served, or whose GitHub token is revoked, is signed out. The control plane keeps only hashes of what a browser holds, and the person's GitHub token only in memory, so after a restart or a failover a GitHub person signs in again; GitHub approves an App the person already authorised without asking, and asks again only if they revoked it ([the sign-in record](../reference/records/sign-in.md)).

```console
$ billet sessions list
$ billet sessions revoke 3f2a91c0
$ billet sessions revoke --subject octocat --issuer github
$ billet sessions revoke --all
```

A revoked session is refused on its next request, wherever it was revoked. The requests it had open on the controller end within about two seconds, when the edge's watch reads the revocation; one stamped by a clock further behind, or committed late, is found when the edge next checks every session it holds against those still standing: a check that begins 30 seconds after the last one finished, reads a long list over several looks, and after a read that failed begins again from the start 30 seconds later, so while one page of that list keeps failing, the sessions after it are not checked and are still refused on their next request.

## Tokens for programs, and MCP

`server.edge.tokens` turns on the edge's own authorisation server, so a person signed in with GitHub can approve a program to act on their own workspaces: `billet ws` on their terminal, or an MCP client such as an agent's tools or a hosted assistant's connector ([ADR-041](../reference/decisions/adr-041-workspaces-for-their-owners.md)). It needs `github`, because a token acts for a person by GitHub's id for them.

```yaml
    tokens:
      refresh_lifetime: 720h
```

| Route | Who | What |
|---|---|---|
| `GET /.well-known/oauth-authorization-server` | anyone | the authorisation server's metadata |
| `GET /.well-known/oauth-protected-resource/mcp`, `GET /.well-known/oauth-protected-resource/api/v1` | anyone | what each resource takes, where a client is sent by a 401's `WWW-Authenticate` |
| `POST /oauth/register` | anyone | a public client registers itself; nothing is written |
| `GET /oauth/authorize`, `POST /oauth/authorize` | a signed-in GitHub person's browser | the consent page: who is asking, where the approval goes, approve or deny |
| `POST /oauth/token`, `POST /oauth/revoke` | a client | exchange an approval, refresh, or end a token |
| `POST /oauth/device_authorization`, `GET /oauth/device`, `POST /oauth/device` | `billet ws login --device`, then the person's browser | a code the person enters and confirms |
| `POST /mcp` | a token approved for MCP | the MCP tools: list, inspect, create, fork, suspend, resume and remove the person's own workspaces |

A token is 256 random bits, kept in the ledger only as its hash. An access token lives an hour and is refreshed by the client; its approval lasts `refresh_lifetime`, after which the person approves the client again. A token works only for the resource it was approved for (`/mcp` or `/api/v1`) and never reads jobs. A refresh token used twice ends its approval. A token is refused on its next request once it is revoked, and what it had open ends within seconds:

```console
$ billet sessions list                                  # sessions, then the clients people approved
$ billet sessions revoke 7c1e09ab                       # one token, by its id
$ billet sessions revoke --subject octocat --issuer github   # every GitHub session and token of a person
```

That reaches what a person signed in to through GitHub. An identity an issuer signed in that linked the same GitHub account is another subject: find it in `billet sessions links` and remove it with `billet sessions unlink --subject <sub> --issuer <issuer>`, which ends its sessions too, to end every way the person counts as that account.

GitHub ending a person's session (their GitHub token refused, or no served repository left) ends their tokens too, and an approval of theirs still waiting to be exchanged; so does revoking the session that gave an approval, once the watch has seen it. A grant refreshed 20,000 times ends, and its client asks its person to approve it again. Behind a proxy on the same host, every device sign-in comes from the proxy's address, so the eight a single address may hold at once are the whole deployment's, and the confirmation page names the proxy's address. Signing a browser out does not: it ends that browser's session alone.

### Adding the endpoint to an MCP client

Give the client the address `https://<your edge>/mcp`. A client that supports MCP's authorisation (a hosted assistant's custom connector, an agent's MCP configuration) finds the authorisation server from the first 401, registers itself, and sends you to the consent page, where you sign in with GitHub if you have not and approve it. The page names the client as it named itself, which anybody can claim, and the origin the approval is sent to, which is what to check.

A client that registers itself is shown on the consent page by the name it gave and the origin its approval goes to; a redirect to an IPv6 literal is refused (use `127.0.0.1` for loopback). A request with anything wrong is refused on a page, never sent back to the client, so the edge is no open redirector.

A hosted assistant connects from its own cloud, so it must reach these routes: `/mcp`, `/.well-known/oauth-protected-resource/mcp`, `/.well-known/oauth-authorization-server`, `/oauth/register`, `/oauth/token` and `/oauth/revoke`. `/oauth/authorize` and sign-in are reached by your own browser. An edge kept private (below) exposes exactly those six routes through its proxy, or admits the assistant's published address ranges for them.

### Behind Cloudflare Access

Access stops every request before billet sees it. A browser passes it with its own sign-in. `billet ws` passes it with `--access cloudflared` (the token your own `cloudflared access login <edge>` keeps) or `--access service-token` (a service token's id and secret, the secret from `BILLET_ACCESS_CLIENT_SECRET` or a file only you may read), beside billet's own token, never instead of it. A hosted assistant cannot carry an Access credential, so bypass Access for the six routes above, or keep `/mcp` and them out from behind it. Signing in to billet itself through Access is [#969](https://github.com/billet-dev/billet/issues/969)'s.

## Keeping it private

Leave `allow_remote` off and reach the edge over your own network: a VPN, or an SSH tunnel to the loopback address (`ssh -L 8443:127.0.0.1:8443 controller`) with `public_url: https://localhost:8443` and a certificate for `localhost`, or `http://localhost:8443` with no TLS for a browser on the same machine.
