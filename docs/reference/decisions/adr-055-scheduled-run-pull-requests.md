# ADR-055: billet publishes a finished scheduled run's branch, and its agent never handles a credential

Accepted, 2026-12-05. Issue #1321, building on [ADR-052](adr-052-scheduled-workspaces.md) (a scheduled run starts its owner's coding agent on a prompt, and the guest's word ends only its own run) and #1001 (a workspace's repository token reaches its guest's receiver and git's credential helper, never its agent).

## Context

A scheduled run is meant to end in a pull request its owner reviews, with nobody attached while it works. Three runs on a real Firecracker host on 2026-12-05 never got there. Each agent finished on its own Stop hook, and none could open a pull request on its own: Claude Code's `auto` mode rightly denies an agent acting on a credential it was not given for that purpose, and a scheduled run's agent has no business pushing to a remote or calling GitHub's API with the workspace's repository token anyway. The token is the workspace's: it reaches one guest's receiver and git's credential helper, for that one repository, and the agent that can read files in the checkout can be told anything by what it reads.

What a run's end decides from is mixed, as ADR-052 says. Which branch the checkout is on, and which commit it points at, is only the guest's word. Whether GitHub holds that branch, at which commit, and whether a pull request is open for it, is GitHub's word, read through the workspaces App by the repository's id. Whether its owner may still write is GitHub's word too, by their ids.

## Decision

### billet publishes, and only for a finished run

When a run's agent records it finished (ADR-052), billet publishes its branch before the run ends: the agent never pushes and never opens anything. A run that timed out, failed or was ended by its owner is never published: what it left is recorded as GitHub says, as before, and its owner decides. The run's workspace keeps running until the publish is decided, since the push reads its checkout.

### What is pushed, and where

The branch is the one the checkout is on, the guest's claim. billet refuses a checkout on no branch, and a branch that is the schedule's ref or the repository's default branch, before anything is asked of the guest. The push is asked of the guest's checkout service (`push <branch> <owner/name>` on vsock 1009), which the node writes with the repository it recorded for the workspace, never one the plane or the guest names, and the guest refuses any branch but the one its checkout is on. git runs as the checkout's owner, never root, in an environment built from nothing, with:
- the system's and the global configuration unread, and no hook, fsmonitor, signing, submodule recursion or protocol but https;
- the credential helper list emptied and billet's helper alone named, for the remote's host and path;
- the refspec `refs/heads/<branch>:refs/heads/<branch>`, to `https://github.com/<owner/name>.git` by URL, never a remote's name, never forced and never with `+`.

A repository whose own configuration names any `url.*`, `credential.*`, `http.*`, `include` or `includeIf` key, which could send the push elsewhere, carry it through a proxy or with TLS unverified, or hand its credential to another helper, is refused, as is one that shares another's objects or holds submodules. A remote branch the push would overwrite is never overwritten: GitHub's rejection is recorded.

### When billet pushes, and when it opens

Each step is decided from GitHub's word, read again rather than assumed:
- GitHub holds the branch with an open pull request: that pull request is recorded, `found`, and nothing is pushed or opened. A merged or closed one never stops billet from opening another.
- GitHub holds the branch with none open: billet reads the commit the checkout's branch points at, and opens a pull request only when it is the very commit GitHub holds. One at another commit is a stale branch of the same name: it is never published over, and the run says to rename the schedule's branch or delete the stale one.
- GitHub does not hold the branch: billet pushes it, and opens only once GitHub says it holds the commit pushed.

The pull request is opened from the branch into the schedule's ref where GitHub says it is a branch, else into the default branch, titled `<schedule>: <branch>`, its body saying billet opened it for its owner's schedule and run, never the prompt. Its owner is proved again by GitHub's ids before the open, and the open is made with a token minted for that one repository that may only write pull requests, revoked whatever GitHub answers. Neither the agent nor the guest ever holds it.

### Who opened it is GitHub's answer to billet

A run records `pr_by=billet` only from GitHub's own 201 to billet's open. A pull request the agent opened through the workspace's token is authored by the same App, so nothing else can tell the two apart. GitHub's 422 for a pull request already open for the branch, which a failover between billet's open and its record leaves, is read again and recorded `found`.

### Could-not-tell holds the run, within a bound

Anything GitHub or the guest cannot answer is undecided: a branch its guest could not name, GitHub not answering, a push its network failed, a branch GitHub does not yet show at the commit pushed. The run is held in `ending`, its workspace running, and asked again each pass, until ten minutes past the publish's start, when it is recorded `unread` and the run ends by its policy. A refusal for a closed reason is recorded at once: the branch is no branch or the base; a stale branch; nothing to merge; GitHub's rejection of the push; a repository laid out to redirect it; GitHub refusing the credential; a golden or a node too old to publish; or an owner GitHub no longer lets write.

### What it is carried by

A new relay stream, `StreamWorkspacePublish` (wire 92), opened by the plane only on a node at it, on which the node writes the one request to the guest's checkout service and the stream carries the guest's one answer, which the node never reads. The answer is a publish answer of its own, never the checkout's report, so no reader of a report meets it. A guest whose golden predates the publish (barrier revision 11) is refused it by the node, and the run says to build the golden again.

## Consequences

- A scheduled run that finishes ends in a pull request billet opened, without the agent ever holding a credential, or in a recorded reason why not.
- The workspace of a finished run stays up for at most ten minutes longer while GitHub or the guest cannot answer.
- Every golden built before barrier revision 11 is refused a publish, so a scheduled run on it ends `golden_too_old`: build it again.
- `pr_by`, `publish`, `publish_detail` and `publish_since` are recorded on each run (migration 125), and `billet ws schedule show` says who opened a run's pull request, or why billet did not.

## Alternatives considered

- **The agent pushes and opens.** It holds no credential for it, and should not: its permission mode denies it, and the token is the workspace's, which the agent's inputs could misuse.
- **Push with `--force-with-lease`, or update an existing pull request.** billet never overwrites a branch or a pull request it did not make: a stale branch is its owner's to rename or delete.
- **Open from the plane without pushing through the guest.** The commits are only in the checkout; the guest's helper is the one place the repository token is used to reach GitHub.
