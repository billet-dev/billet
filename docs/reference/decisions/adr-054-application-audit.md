# ADR-054: An application's audit

Status: accepted (#1029)

An operator running browser sessions for an application's end users must be able to show who did what with whose state: which key started which session, which session read or wrote which context, who was handed a live view of it and from where. ADR-044 already records what is done to an application (registered, its quotas, its keys made and revoked); this records what is done with what billet runs for it, keeps it for a time the deployment chooses, and answers it by a range of time.

## Decision

### One record, the one the application's events already keep

**The audit is `application_events`, extended** (migration 122), not a table beside it: one export reads one table in one order, and what was done to an application and with its sessions are read together. A record gains what it was done to (`subject`: a session, a context, a live view's token or a key by its id, or for a key's use the API's route by its pattern), where the request came from (`source`), the listed prefix of the key that asked (`key_prefix`, kept so a record outlives its key's own retention), and how many actions it stands for (`uses`). Each column is defaulted, so every row written before reads as it did. `billet applications show` lists what was done to the application, as before, and never the audit's own kinds, which the export reads.

**Each action is recorded in the transaction of the action** (`alloc.auditTx`): a session's start where it is recorded, its end with its compute's proof, a context's creation, the read of its saved version a session starts from, its write where a version is made ready and its deletion where it is recorded, and a live view's token where it is minted, opened and revoked. A record exists if and only if its action committed, and an action repeated that records nothing (a revocation of a token already revoked) records nothing here. The controller's own actions (a session's end, a context's save) name the controller as acting and carry no source.

**Two kinds are counted rather than written once an action.** A key's use of the API is one record a minute for each route, method, status and source; a live view's opens are one record a minute for each token and source. A busy key would otherwise be a ledger write a request, and anyone holding a token may reconnect in a loop. A token's opens are counted in the transaction that records the open (`auditUseTx`), on an id its token, source and minute name, so the first open of a minute always makes its record and every later one adds to its count. A key's uses are counted by the edge, off the request's path, and written every ten seconds, each to the record its tuple and minute name (`RecordApplicationKeyUses`, packed as fixed-width records 256 a statement, a transaction each, never holding the writer for a whole write).

**A key's use is written at most once.** A write that fails is reported dropped (`billet_edge_audit_uses_dropped_total`, and the log), never written again: an upsert adds, so a write whose commit went unanswered and was then sent again would count twice. Such a write is both counted dropped and possibly kept; the audit may count fewer uses than were made, never more. The edge holds at most 10,000 tuples between writes, and a new tuple past that is dropped and counted.

**The route is its pattern, never its path.** The edge reads the pattern the API's router matched, which names the route and none of what the caller wrote in it; a request that matched no route is `unmatched`.

### Where it came from

**The source is the address the edge's peer was**, parsed as an IP address and carried on the request's context to the ledger's writer (`application.WithSource`), or nothing where the peer is no IP address. No forwarded header is trusted: behind a proxy it is the proxy's address, which the operating guide says. An operator's and the controller's actions carry none.

### What a record never holds

A page's content, an input, a value, a key or a token: a record holds ids, closed words, billet's own words (`detail`, which the API never answers) and an address. A context's external id, the application's own name for its user, is never recorded. An operator is named by their account on the control plane's host, which the operator's export shows and the API answers only as `operator`.

### Kept for a time the deployment chooses

**`server.edge.applications.audit_retention`**, a Go duration from 24 hours to ten years, 90 days when absent, read whether or not an edge is configured: the retention is the controller's, as #1122's is. The controller's hourly retention forgets the records past it in batches of 1,000 a transaction, but never the record a standing application's registration, a standing key's making or a standing application's latest quotas: what the application and its keys are stands on them, however old. The ledger's writer refuses a cutoff younger than 24 hours, so no configuration and no fault reads as "forget everything".

### Read by a range of time

**`GET /api/v1/audit?since=&until=&cursor=&limit=`**, for a key carrying `audit:read` (a scope added to ADR-044's closed set), of its own application alone, in the order of `(at, id)`, a page of at most 500 and a cursor sealed under the process's key and bound to its range. Each record names who acted as a class (application, live view, operator, controller) and never an operator's account or a record's detail.

**A range must be whole.** A key's uses are stamped at their minute's start and written up to ten seconds and a write's budget later, so a range ending within the last two minutes (`application.AuditSettle`) could be answered short and then grow: the API refuses an `until` later than that, and takes it as its default. A test holds the edge's write within it.

**`billet applications audit [<application>] --since --until`** is the operator's export, of one application or every one, one JSON object a line, with whom each record names as acting and its detail.

## Rejected

**A table of its own.** Two tables of what was done to an application, read by one export, would need two cursors and one order across them.

**A record for each use of a key, or each open of a view.** A ledger write a request, and an unbounded one for a token anyone holding it can replay.

**Counting a key's uses exactly, through retries.** An upsert that adds cannot tell a write it already made from one it did not; marking each write would need a second table read in every write. The audit says it may count fewer, never more, and counts what it dropped.

**Trusting a forwarded header for the source.** Any client can write one; the address the edge saw is the one it can vouch for.

**Streaming to a SIEM.** The enterprise build's (ee/), on this record.

## Follow-ups

- Stealth (#1033) records its being turned on and used through the same writer.
- Streaming the audit to a SIEM, in ee/.
