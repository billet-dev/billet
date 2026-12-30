# What a node knows of one job

`TestEveryOrderOfOneJobsAnswers` reads the table below and refuses a move it does not allow, so a change to how a node holds a job changes both.

**Of any two answers, one rule says which counts.** "Not there" counts only if it was asked after the last sign that the machine is here or may be: shown by a list, found, started, taken over, said to run perhaps, or held by another process. A sign always counts, however late it comes. Where two questions overlap no order can be told between them, so the one that keeps the machine wins.

**A job's machine is known by its id** as soon as this process starts it, takes it over, finds it or is shown it in a list, and is asked about by that id from then on where its host can be asked so. A machine that has a job's name and another id is not that job, and one that another job held here is known by is never ended for it. A process that never saw the machine under billet's name knows no id: on Docker it finds the name on the container's label, which is no answer, never "not there"; on Tart it finds the lease in a file that billet keeps in the VM's directory, which goes with the VM under any name, and a VM renamed so may still run until it is stopped. One that a billet without that file made and somebody renamed since says no lease: while it is there and not stopped, the backend answers for no job whose own VM is not there, and never "not there".

Root on the host is trusted: one that changes billet's own files under a running machine can end a drain and free its room.

**A decision looks at the signs in the same step in which it acts.** One that looked a step before would act on a "not there" that a sign has overtaken since. Custody takes such an answer for true only inside `believe`, which looks and records it under the lock every sign takes, and a release for an absence needs the proof only `believe` gives. What leaves the process cannot be held under that lock: a report, a release, and what is cleaned up around a machine. Each looks right before it goes, a report at all of its absences together. One already sent is not taken back, and a sign that comes after it is recorded. What custody cleans up before its release is a failed launch's, whose machine is ended whenever it lands, or that of one already taken for ended for good.

**A job stops counting** only when its machine is over (its stop was confirmed, or its host said "not there" once that can be believed), when its lease is over and its host never showed the machine nor said that it may still run, when its lease is over and a list shows the machine, which a later sweep or the next process ends if its own list still shows it, when an operator forced the release of one in custody, or when another process replaced this node, which then holds what it still runs in custody.

**A drain ends** only when no job is Starting, Running, Held, Ending, Missing, May run or Unheld, and custody has settled every one that is Over. One exception: a Running job whose host listed its machine as ended twice, the second list asked for five minutes or more after the first was read, and every sweep's list since. Only a sweep's list counts here, not one read for a report.

Hosts only (Docker, Firecracker, Tart): in a cloud nothing is remembered of a job the list leaves out. Workspaces are left out, since no drain waits for one.

| State | What it means | Where it is kept |
|---|---|---|
| Starting | this process is launching it | `launching` |
| Running | this process launched it | `running` |
| Held | taken over with its job going on | `custody` |
| Ending | its stop was asked and not confirmed, or its launch failed and may have left a machine | `custody`, `discard` |
| Missing | charged here, and its host neither shows it nor says it is gone | a record, `recordMissing` |
| May run | its host says that a machine may still run, and cannot show it | a record, `recordMissing` for `provider.ErrMayRun` |
| Unheld | its host shows it and this process does not hold it: it came back, or another process of this node holds it | a record, `recordHere` |
| Gone | its host said "not there" in this round | a record, `recordGone` |
| Over | its machine is proved over for good; one still in custody holds a drain until its lease is released | `stopped` |
| None | nothing is known of where its machine is; what became of its launch may still be (`begun`) | nowhere |

A job in one of the first four may have a record beside it, while no list shows it. Its own state is the one named here.

## The moves

A cell names every state the event may move a job to. `=` is that it moves nowhere, which any event may also do where its answer comes too late to count. A sign never comes too late. "Not there" does when its question was asked before this round began or before the last sign, and when nobody who asked still waits for it. A job in custody is asked about outside any round, so there only a sign since makes it too late, and its five minutes then begin anew. An answer that comes after its question's own time was up is no answer, though a sign in it counts.

A new round and a confirmed stop always move it. The other cells have these conditions:
- **not there**, Running: Over, since this process started its one machine and asked for that very one: by its id on Docker, whose containers anybody can rename, by its name on Firecracker, where that name is the directory of billet's own files, and by its name and its lease's file on Tart, where a VM under another name counts as "not there" only once it is stopped. Its entry stays, for the completion that may still come.
- **not there**, Ending: Over where custody itself, its start or the cleanup of its failed launch ever found its machine here. Where it was not, None, or what its record says, and that only once a question asked five minutes or more after the first "not there" is answered so again, since the create may still land.
- **no answer**, Unheld: May run, since its host showed the machine, or Missing where another process holds it.
- **found by name**, None: only in the answer to a question asked while the job was still known of here, which came after that was over.
- **taken up**: Ending where its lease was already in teardown, has failed, or its runner was retired.
- **stop not confirmed**, Running: Ending once the ledger has the teardown, and Running until then. Held: Held where the node ends a machine it took over that was no longer at work, and nobody asked for its stop.
- **its provider says it will reclaim it**: only where the notice names this very machine, and the failure is on the ledger.
- **its release is forced**: None, or what its record says where it has one.
- **its lease is over**, Unheld: None where the list shows it and the charges, read after that list, no longer name it, and else it stays. Missing that its host once said may run is May run.
- **another process holds it**: from None, only for a stopped machine that a recovery's list shows.

| Event | Starting | Running | Held | Ending | Missing | May run | Unheld | Gone | Over | None |
|---|---|---|---|---|---|---|---|---|---|---|
| a launch begins | = | = | = | = | = | = | = | = | = | Starting |
| a launch returns | Running, Ending, Over, None | = | = | = | = | = | = | = | = | = |
| charged here and not listed | = | = | = | = | = | = | = | = | = | Missing |
| shown by a list | = | = | = | = | Unheld | Unheld | = | Unheld | = | = |
| found by name | = | = | = | = | Unheld | Unheld | = | Unheld | = | Unheld |
| may run | = | = | = | = | May run | = | May run | May run | = | May run |
| not there | = | Over | Over | Over, None, Gone, Missing | Gone | Gone | Gone | = | = | = |
| no answer | = | = | = | = | = | = | Missing, May run | Missing | = | = |
| not there, too late | = | = | Over | Over, None, Gone | = | = | = | = | = | = |
| a new round | = | = | = | = | = | = | = | Missing | = | = |
| taken up | = | Held, Ending | Ending | = | Held, Ending | Held, Ending | Held, Ending | Held, Ending | = | Held, Ending |
| held past its limit, or its runner is over | = | = | Ending | = | = | = | = | = | = | = |
| its provider says it will reclaim it | = | Ending | Ending | = | = | = | = | = | = | = |
| a destroy is asked | = | = | Ending | = | = | = | = | = | = | = |
| stop confirmed | = | Over | Over | Over | Over | Over | Over | Over | = | Over |
| stop not confirmed | = | Ending | Held, Ending | = | = | = | = | = | = | = |
| its lease is over | = | = | Ending | = | None | = | None | None | None | = |
| another process holds it | = | = | Unheld | Unheld | Unheld | Unheld | = | Unheld | = | Unheld |
| its release is forced | = | = | None, Missing, May run | None, Missing, May run | = | = | = | = | = | = |
| another process replaces this node | = | Held, Ending | = | = | None | None | None | None | = | = |

What a new process of this node starts with is None, and its first list and the ledger's charges give it the rest. A machine that may run after its lease is over is named to it by the backend's own list: Firecracker's reads the record of each launch it keeps under the chroot base. Where that record is gone too, as with the whole base unmounted, a restart forgets the machine, and `billet check` still names its cgroup.

The test takes no order in which a stop is not confirmed, a release is forced, another process replaces the node, or a launch is under way. Nor can its judge see which of the operations waits for an answer: it takes "not there" as heard while any operation is under way, so it would not notice a node that acted on an answer nobody waited for as long as another operation ran beside it.

A recovery, which every registration begins, is a new round, then its list, then a taking up. A tend and a destroy of a job nobody here holds ask the host, and move it as the answer does, but a tend asks nothing about one that is Gone, and a destroy nothing where the lease it reads first is over: it may be answered done while that machine is known to be here, which frees nothing, for the lease holds no room any more, and the sweep ends the machine once the control plane accepted a report that names it.
