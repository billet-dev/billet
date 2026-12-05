# ADR-054: An application's audit

Status: accepted (#1029)

An operator running browser sessions for an application's end users must be able to show who did what with whose state: which key started which session, which session read or wrote which context, who was handed a live view of it and from where. ADR-044 already records what is done to an application (registered, its quotas, its keys made and revoked); this records what is done with what billet runs for it, keeps it for a time the deployment chooses, and answers it by a range of time.

## Decision

### One record, the one the application's events already keep

**The audit is `application_events`, extended** (migration 124), not a table beside it: one export reads one table in one order, and what was done to an application and with its sessions are read together. A record gains what it was done to (`subject`: a session, a context, a live view's token or a key by its id, or for a key's use the API's route by its pattern), where the request came from (`source`), the listed prefix of the key the record is of (`key_prefix`, kept so a record outlives its key's own retention: the key that asked, or for `key_created` and `key_revoked` the key an operator made or revoked), and how many actions it stands for (`uses`). Each column is defaulted, so every row written before reads as it did. `billet applications show` lists what was done to the application, as before, and never the audit's own kinds (`application.AuditEvents`), which the export reads. The migration's indexes serve each read that would otherwise walk an application's whole audit, which a busy key's minutes make the bulk of the table: `(at, id)` for the export across every application and the retention, `(application_id, at, id)` (in place of migration 98's `(application_id, at)`) for one application's export, `(application_id, kind, at, id)` for the retention's question of whether a quotas' record is its application's latest, asked inside the writer's transaction, and a partial index leaving the audit's own kinds out, in the very words `show`'s read uses, for `show`. A test holds both lists of kinds to the Go set, and another that SQLite's plan searches each index.

**Each action is recorded in the transaction of the action** (`alloc.auditTx`): a session's start where a key asks it and it is recorded, whether or not it then runs (the webhook's `session.started` is told when it runs), its release where a key or an operator asks it (`session_release_asked`; the controller's own asks, a timeout or a context's deletion, are the reason its end records), its end with its compute's proof, a context's creation, the read of its saved version a session starts from, its write where a version is made ready and its deletion where it is recorded, and a live view's token where it is minted, opened and revoked. A record names the key that asked, given or read from its actor's words (`application.ActorKey`, the one spelling of an application's key as an actor, which `KeyOfActor` reads back). A record exists if and only if its action committed, and an action repeated that records nothing (a revocation of a token already revoked) records nothing here. The controller's own actions (a session's end, a context's save) name the controller as acting and carry no source. A session's end is recorded on its compute's proof, which is the controller's word whoever asked for it, an operator's forced end included; who asked is the release's own record, `session_release_asked`.

**Two kinds are counted rather than written once an action.** A key's use of the API is one record a minute for each route, method, status and source; a live view's opens are one record a minute for each token and source. A busy key would otherwise be a ledger write a request, and anyone holding a token may reconnect in a loop. A token's holder opening from many addresses makes a record for each, which costs no more than the admission each open already writes in the same transaction. A token's opens are counted in the transaction that records the open (`auditUseTx`), on an id its token, source and minute name, so the first open of a minute always makes its record and every later one adds to its count. A key's uses are counted by the edge, off the request's path, and written every ten seconds, each to the record its tuple and minute name (`RecordApplicationKeyUses`, packed as fixed-width records 256 a statement, a transaction each, never holding the writer for a whole write).

**A key's use is written at most once.** A write that fails is reported dropped (`billet_edge_audit_uses_dropped_total`, and one log line a write), never written again: an upsert adds, so a write whose commit went unanswered and was then sent again would count twice. Such a write is both counted dropped and possibly kept; the audit may count fewer uses than were made, never more. A write answers how many uses it recorded, so a write that failed part way counts dropped only what it did not record, and a use the record cannot keep is left out alone, never keeping the rest of its write from theirs.

**A key's minute makes at most a bounded number of records, however often its uses are written.** A bound on the tuples held between two writes would not do: each write of a minute's new sources is new records, so a key asking from an IPv6 prefix's rotating addresses would make thousands of rows a minute for as long as the audit is kept. The edge keeps what each key's minute has made a record of until a minute has passed it. Distinct addresses, not tuples, decide what keeps an address: the minute's first 32 addresses keep theirs, recorded by route for the key's first 32 records with one and then by address and status alone (route `overflow`, method `OTHER`) for 32 more, so a thief's new address using a key is recorded with it however busy the key's own client has been. Past those addresses, or those records, a use is counted without its address, by route for 32 records and then by status alone. A key keeps its count, and makes at most some hundred and thirty records a minute. Keys are an operator's to make, so the records an application makes are bounded by the keys its operator gave it. The edge holds at most 10,000 tuples between writes, across every key; past them a new tuple is dropped and counted, which takes many applications' keys asking at once.

**The last write is made once the edge serves nothing more.** Its stop drains its requests (closing, past its bound, what it still serves) and closes its streams; the last write then waits, within five seconds, for every request still being authenticated or answered to be counted (a stream ends inside its handler, before it is counted), the moment the last of them is, and writes within five seconds of its own. A use is counted however its handler ends, a panic as a 500, and a stream with the status the edge wrote on its connection: its 101, or the 502 of one its browser would not take. A use counted after the last write is reported dropped at once, since no write follows, and the first of them said in the log. A periodic write begun before the stop is not cancelled by it: its uses were taken to be written.

**The route is its pattern, never its path.** The edge reads the pattern the API's router matched, which names the route and none of what the caller wrote in it: a path the API has no route for is its catch-all's, `/`, and a CONNECT, whose redirect by the router names the path asked as its pattern, is `unmatched`, as is a request no router matched. A key's CDP stream is one use of its route, counted when the stream ends, with the upgrade's status, 101.

### Where it came from

**The source is the address the edge's peer was**, parsed as an IP address and carried on the request's context to the ledger's writer (`application.WithSource`), or nothing where the peer is no IP address. No forwarded header is trusted: behind a proxy it is the proxy's address, which the operating guide says. An operator's and the controller's actions carry none.

### What a record never holds

A page's content, an input, a value, a key or a token: a record holds ids, closed words, billet's own words (`detail`, which the API never answers) and an address. A context's external id, the application's own name for its user, is never recorded. An operator is named by their account on the control plane's host, which the operator's export shows and the API answers only as `operator`.

### Kept for a time the deployment chooses

**`server.edge.applications.audit_retention`**, a Go duration from 24 hours to ten years, 90 days when the applications block writes none, and read whether or not an edge is served: the retention is the controller's, as #1122's is. With no applications block, nothing of the audit is forgotten, so taking the block away never shortens what its `audit_retention` kept; an operator who wants it forgotten writes the block back with the retention they want. The controller's hourly retention forgets the records past it in batches of 1,000 a transaction, but never the record a standing application's registration, a standing key's making or a standing application's latest quotas: what the application and its keys are stands on them, however old. The ledger's writer refuses a cutoff younger than 24 hours, so no configuration and no fault reads as "forget everything". Before this, nothing of `application_events` was forgotten: a deployment upgrading with an applications block forgets what was done to its applications longer ago than its retention, but for the records above, within the hour.

### Read by a range of time

**`GET /api/v1/audit?since=&until=&cursor=&limit=`**, for a key carrying `audit:read` (a scope added to ADR-044's closed set), of its own application alone, in the order of `(at, id)`, a page of at most 500 and a cursor sealed under the process's key, bound to its range, to its application and to being an audit cursor (the AEAD's associated data), so no other list's cursor and no other application's opens as one: it carries the range's end, so a later page asked with the same `since` and no `until` reads the range the first did, and each page answers the range it read. Each record names who acted as a class (`application.ActorClass`: application, live view, operator, controller, or other) and never an operator's account or a record's detail; a key's use also answers its method and status, read from billet's own words for it. A page is read from its place, `(at, id) > (place)`, the one lower bound its query has (a range's first page is placed at its start, before every id there), so every page seeks to where it starts and none walks from the range's start.

**A range must be whole.** A key's uses are stamped at their minute's start and written up to ten seconds and a write's budget later, so a range ending within the last two minutes (`application.AuditSettle`) could be answered short and then grow: the API refuses an `until` later than that, and takes it as its default. A test holds the edge's write within it.

**`billet applications audit [<application>] --since --until [--limit]`** is the operator's export, of one application or every one, one JSON object a line, with whom each record names as acting and its detail: every record of the range, or with `--limit` at most that many, failing where the range holds more, so an export cut short never reads as whole. It judges the settled past by its own host's clock, the control plane's where an operator runs it.

## Rejected

**A table of its own.** Two tables of what was done to an application, read by one export, would need two cursors and one order across them.

**A record for each use of a key, or each open of a view.** A ledger write a request, and an unbounded one for a token anyone holding it can replay.

**Counting a key's uses exactly, through retries.** An upsert that adds cannot tell a write it already made from one it did not; marking each write would need a second table read in every write. The audit says it may count fewer, never more, and counts what it dropped.

**Trusting a forwarded header for the source.** Any client can write one; the address the edge saw is the one it can vouch for.

**Streaming to a SIEM.** The enterprise build's (ee/), on this record.

**Recording a refused key's attempts.** A key revoked or expired is refused by the edge before it is any application's use; its attempts are the edge's log's, not its application's audit.

**A record for each context a removal deletes.** An application's removal records `application_removed`, which stands for its contexts' deletion with it.

## Follow-ups

- Stealth (#1033) records its being turned on and used through the same writer.
- Streaming the audit to a SIEM, in ee/.
- An attempt by a key the edge refused, if an operator needs one on the application's record.
