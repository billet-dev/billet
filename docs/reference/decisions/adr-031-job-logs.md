# ADR-031: A job's log is kept on its node and indexed on the control plane

Accepted, 2026-11-04. Issue #534.

## Context

A job's log lives at GitHub, one job at a time, for as long as the run is retained. Finding when an error first appeared, or which jobs hit one failure this week, means opening runs one by one. billet already has a guest agent reporting to the node, and a ledger that knows every job's repository, workflow, branch, tier and node.

Three things bound the design. The ledger's single writer slot must stay free for scheduling, and the control plane reads the whole ledger at every start, so logs cannot live there. A log is what the job wrote: untrusted, as sensitive as its workflow makes it, and never a billet decision. And the runner's own files, measured on a real job ([the record](../records/job-logs.md)), are deleted as soon as they are uploaded, so they must be opened as they appear.

## Decision

**The text stays on the node that ran the job.** The agent in the job's VM reads the runner's step logs, each chunk of a step's lines is sent over the guest-facing service the agent already reports through, and the node stores it compressed under `<node.state_dir>/joblogs/<lease>/`. A job's log is bounded per job and per node, and evicted a whole job at a time, oldest first, past `node.logs`, as soon as a new chunk needs the room rather than at the next pass. An evicted job takes no more of its log for the rest of its life, across a restart too: its line numbers are in the index, so numbering it afresh would make a search read back a different line than it matched. Nothing is kept unless a tier sets `tiers[].logs.keep`, which only a Linux Firecracker tier can, because that is the guest that runs the agent.

**The control plane holds an index, not the text.** A node ships each kept chunk over the node wire, and the control plane tokenises its lines into a contentless FTS5 table using the trigram tokenizer, which stores what matches and not what was said. A search finds line numbers in the index and reads their text back from the node, through the node wire. The cost is that a line whose node is gone cannot be shown, and the search says so on that line, since a line it cannot read is never a line that does not exist.

**One SQLite file a day, in a directory of its own, on every deployment.** A retention and a size bound then remove whole files, which costs no delete, no tombstones and no vacuum, and a search opens only the days in its window. It is not the ledger and shares nothing with it, and losing all of it loses no decision: it is a cache of what the nodes hold.

**An index has an identity, and a node re-ships to one it has not reached.** Each registration's answer names the index. A promoted controller, a restored one or a deleted directory has a new one, and every node then ships all it still holds. Until they have, a search on that controller finds fewer lines than the fleet holds, and its record says when the index began.

**Reading is the operator's.** `billet logs search` runs on the control plane's host. The index is read from its files. Text comes through the operator socket, a Unix socket under the identity directory that serves root and the control plane's own user, by what the kernel says of the peer, which adds no listener that #28's rule would have to answer for. Who may read whose logs per target is not decided here: nobody but an operator can read any, and a per-target reader model waits for the first listener that would need it.

**What the agent reads has been through GitHub's secret masking.** The runner masks a line before it logs it, so the files the agent reads hold `***` where GitHub's own log does. Nothing else a job writes to disk has been through it, which is why these files are read and nothing else of a job's. The source says so, and a live job on runner 2.337.0 showed it on 2026-11-04: a repository secret and a value masked with `::add-mask::` were both `***` in what the node kept, and neither value was anywhere in it ([the record](../records/job-logs.md)). A runner of a new major version is measured again before this is relied on for it.

## Rejected

- **In the ledger:** indexing a busy job would take the single writer slot from scheduling, and the startup integrity scan reads every byte of it.
- **Everything on the controller:** simpler to read and survives a node's loss, but the controller's disk and the node wire then carry every byte for as long as it is kept, on a host that is otherwise small by design (ADR-001).
- **An external store:** a dependency a self-hosted deployment does not otherwise need, for a feature most would then not turn on.
- **`pg_trgm` on a PostgreSQL deployment:** it needs an extension privilege and stores the text, which is what keeping the text on the nodes avoids, and it would be a second implementation to keep right.
- **GitHub's REST log after the job:** needs no code in the guest and covers EC2 and CodeBuild, but costs the shared installation budget a job at a time, gets nothing while a job runs, and gets nothing once GitHub's retention ends.

## Consequences

- Search reaches back as far as the nodes kept the text and the index kept the day, whichever is shorter.
- A node's disk carries the logs of what it ran; `billet check` does not yet report how full that is.
- Only an image whose agent is new enough sends logs. An older image's job has none, and its report is unaffected.
- The trigram index is about three times the text it covers, and it cannot find a term of fewer than three characters, which the query parser refuses rather than answering nothing.

## Amendment, 2026-12-07: a repository reader reads a job's log

The control plane's API (#534, ADR-035) is the first listener that needed a per-target reader model, and it is the one a job's record already has: a person who may see a job, by the repositories GitHub says they may see or their issuer's grant, may read that job's step logs, which GitHub shows the same reader for the same run. One job at a time, never a search across jobs, which stays the operator's on the control plane's host. `GET /api/v1/jobs/{lease}/logs` answers the job's steps and the range of each step's lines from this control plane's index, and `GET /api/v1/jobs/{lease}/logs/lines` the lines of a range, at most 2,048, from the node that ran the job over the node wire, as a search reads them. Each reads the job's own row and admits it on its repository before anything of its log is read, so another repository's job answers as one that does not exist. A node that is not connected, or cannot answer, is could-not-tell (503), never lines that do not exist, and a node that no longer holds the job's log says so. A person reads at most 120 times a minute, and at most eight reads ask nodes at once and four read the index, two of each one person's, each admitted before it waits for a place and waiting at most five seconds for one. A node answers these reads from the same few log-read places its operator's searches take, and a place that is busy is answered at once. The index holds a job's chunks only as long as its days are kept, so a log missing its first lines or lines between two it holds says so; lines after the last it holds are not told apart from lines not shipped yet, and every day from the job's assignment on is read, since a node ships again to a new index on whatever day that is. A control plane where no tier keeps logs answers that it keeps none. Every line is labelled as what the job wrote, sent as JSON text, and shown by the app as text, never markup. The masking this rests on is measured above; a test case's message, which is past the masking, stays withheld from readers (ADR-035).

## Amendment, 2026-12-08: a reader searches the logs of the jobs they may see

The owner decided that a person may search across the jobs they may see, with every hit admitted by their scope first (#519, phase 6). `GET /api/v1/logs/search` does it, and the amendment above's "never a search across jobs" holds now only for jobs a person may not see.

**The caller's jobs first, and only theirs read.** A search is of the jobs the caller may see that started in its window (a day or a week): their leases are those of the statistics' shared read of that window that the grant sees, by the one filter the statistics count by, so a search reads the ledger no more than the statistics do. The index then reads those jobs' rows and no other job's: a row's id holds its job, so each day's search is held to the row ranges of the caller's jobs (`LogSearch.Leases`). Nothing of a job the caller may not see reaches a line, the count, the bound that makes a search partial, or how long it takes, which a search over every job admitted after its bound would leak for any term a caller chose.

**Bounded on its own.** A search reads at most a million of its jobs' rows within 15 seconds, counts at most 10,000 matches, and answers at most 100 lines; a person searches ten times a minute and one at a time, and two searches run at once, in places apart from a job's own reads, so searches never take the places the Log tab waits on. A line is counted once however many days hold it. The text of the lines answered is read through a job's own lines read, one job at a time under one of the places that ask nodes, within ten seconds in all and three for one job, and a line not read says why from a closed set (its node away, not keeping the log, unreadable, not in time, or the places busy), never no such line.

**The query is the caller's.** It is parsed by the one parser `billet logs search` uses, refused with why where the index cannot search it (a term under three characters, only exclusions, an unclosed quote), and kept out of every log, metric and record billet writes.

