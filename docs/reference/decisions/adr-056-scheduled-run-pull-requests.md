# ADR-056: billet publishes a finished scheduled run's branch, and its agent never handles a credential

Accepted, 2026-12-05. Issue #1321, building on [ADR-052](adr-052-scheduled-workspaces.md) (a scheduled run starts its owner's coding agent on a prompt, and the guest's word ends only its own run) and #1001 (a workspace's repository token reaches its guest's receiver and git's credential helper, never its agent).

## Context

A scheduled run is meant to end in a pull request its owner reviews, with nobody attached while it works. Three runs on a real Firecracker host on 2026-12-05 never got there. Each agent finished on its own Stop hook, and none could open a pull request on its own: Claude Code's `auto` mode rightly denies an agent acting on a credential it was not given for that purpose, and a scheduled run's agent has no business pushing to a remote or calling GitHub's API with the workspace's repository token anyway. The token is the workspace's: it reaches one guest's receiver and git's credential helper, for that one repository, and the agent that can read files in the checkout can be told anything by what it reads.

What a run's end decides from is mixed, as ADR-052 says. Which branch the checkout is on, and which commit it points at, is only the guest's word. Whether GitHub holds that branch, at which commit, and whether a pull request is open for it, is GitHub's word, read through the workspaces App by the repository's id. Whether its owner may still write is GitHub's word too, by their ids.

## Decision

### billet publishes, and only for a finished run

When a run's agent records it finished (ADR-052), billet publishes its branch before the run ends: the agent never pushes and never opens anything. A run that timed out, failed or was ended by its owner is never published: what it left is recorded as GitHub says, as before, and its owner decides. The run's workspace keeps running until the publish is decided, since the push reads its checkout.

### What is pushed, and where

The branch is the one the checkout is on, the guest's claim. billet refuses a branch that is the schedule's ref (by its short name) or the repository's default branch before anything is asked of the guest; a checkout its guest names as on no branch is could-not-tell, since a detached checkout and a branch read that failed say the same. The push is asked of the guest's checkout service (`push <branch> <owner/name>` on vsock 1009), which the node writes with the repository it recorded for the workspace, never one the plane or the guest names, and the guest refuses any branch but the one its checkout is on. git runs as the checkout's owner, never root, in an environment built from nothing, with:
- the system's and the global configuration unread, and no hook, fsmonitor, signing, submodule recursion or protocol but https;
- the credential helper list emptied and billet's helper alone named, for the remote's host and path;
- the refspec `<commit>:refs/heads/<branch>`, the commit the branch was read at, so what is answered pushed is exactly what was, to `https://github.com/<owner/name>.git` by URL, never a remote's name, never forced and never with `+`;
- no tag beside it (`--no-follow-tags`, whatever the repository's `push.followTags` says), and no program of the repository's asked for a password (`core.askPass` emptied).

A repository whose configuration, read as the push reads it (its own file and its worktree's, never the system's or the owner's), names any `url.*`, `credential.*`, `http.*`, `include.*` or `includeIf.*` key, or a remote named by a URL (which git applies to a push by that URL, its `pushurl` and `proxy` among it), is refused: each could send the push elsewhere, carry it through a proxy or with TLS unverified, hand its credential to another helper, or read configuration from a file that could change after the check. So is one whose `.git` is not a directory of its own (a file, or one naming a common directory), whose configuration is not a regular file, or that holds submodules. A repository that borrows objects through alternates is pushed: git only reads them. This guards against a repository's configuration, not the workspace's account, which could change the configuration between the check and the push but can already read the token its helper hands git ([ADR-043](adr-043-workspace-secrets.md)). A remote branch the push would overwrite is never overwritten: GitHub's rejection is recorded, apart from GitHub's refusal by a rule of its own (a ruleset, push protection, or a token that may not change the repository's workflows).

A push by URL moves no remote-tracking ref, so the guest points `refs/remotes/<name>/<branch>` at the commit pushed for every remote whose URL is the one pushed to, as a push by that remote's name would. Without it the removal guard (#1039) would count the pushed commits as on no remote, and keep every published run's workspace whatever its policy.

### When billet pushes, and when it opens

Each step is decided from GitHub's word, read again rather than assumed:
- GitHub holds the branch: billet reads the commit the checkout's branch points at. Only where it is the very commit GitHub holds is the branch the run's: then an open pull request for it is recorded, `found`, and nothing is opened; with none open (a merged or closed one never stops billet), billet opens one. One at another commit is a stale branch of the same name, a pull request open for it or not: it is never published over nor recorded as the run's, and the run says to have its runs use another branch, or delete the stale one.
- GitHub does not hold the branch: billet pushes it, and opens only once GitHub says it holds the commit pushed.

The pull request is opened from the branch into the schedule's ref where GitHub says it is a branch, else into the default branch, titled `<schedule>: <branch>`, its body saying billet opened it for its owner's schedule and run, never the prompt. Its owner is proved again by GitHub's ids before the open, and the open is made with a token minted for that one repository that may only write pull requests and read its contents, revoked whatever GitHub answers. Neither the agent nor the guest ever holds it, and one GitHub does not confirm revoked is held by nothing but the call that minted it, and expires within its hour.

### Who opened it is GitHub's answer to billet

A run records `pr_by=billet` only from GitHub's own 201 to billet's open. A pull request the agent opened through the workspace's token is authored by the same App, so nothing else can tell the two apart. GitHub's 422 for a pull request already open for the branch, which a failover between billet's open and its record leaves, is read again and recorded `found`.

### Could-not-tell holds the run, within a bound

Anything GitHub or the guest cannot answer is undecided: a branch its guest could not name, GitHub not answering, a push its network failed, that did not end within its bound, or that failed in words billet does not know (each may have landed), a configuration or a commit its git could not read, a branch GitHub does not yet show at the commit pushed. A publish runs apart from the controller's passes, so a push that takes minutes delays no other run's step and no schedule's firing, and a held run's publish is begun at most every 30 seconds. Each attempt is bounded at four minutes, whatever its parts do with their own bounds. The run is held in `ending`, its workspace running, until ten minutes past the publish's first start (and the attempt under way then, at most four minutes more), when it is recorded `unread` and the run ends by its policy. An answer already in is recorded, its workspace stopped since or not; a publish still under way when its workspace stopped or went is ended, and the run recorded `unread`, since a push may have landed. A refusal for a closed reason is recorded at once: the branch is the base; a stale branch; nothing to merge; GitHub's rejection of the push, or its refusal by a rule of its own; a repository laid out to redirect it; GitHub refusing the credential, which the plane renews while the workspace runs; a golden or a node too old to publish; or an owner GitHub no longer lets write.

**What GitHub answers, measured on 2026-12-06** (`TestLiveScheduledRunPullRequest`, `internal/integration`, against the test organisation's workspaces App on a private repository, through the production path): an open with a token that may only write pull requests is refused with a 422, so the open's token also reads the repository's contents (which the open reads its head and base through); the installation's own token, which holds metadata alone, is refused a branch's read with a 403, so a branch, its pull requests and the open's base are each read with a token minted for that one repository and revoked after (`contents` and `pull_requests` read for the branch, the open's own for the base); and GitHub's 422s for a pull request already open for the head and for a head with nothing its base lacks begin with the words billet reads them by. An open into a base other than the default branch, and the branch read back as the controller reads it, were measured with them.

### What it is carried by

A new relay stream, `StreamWorkspacePublish` (wire 92), opened by the plane only on a node at it, on which the node writes the one request to the guest's checkout service and the stream carries the guest's one answer, which the node never reads. The answer is a publish answer of its own, never the checkout's report, so no reader of a report meets it. A guest whose golden predates the publish (barrier revision 12) is refused it by the node, and the run says to build the golden again.

### Consent: an unattended mode runs only on its owner's own word

Publishing makes a scheduled run act in its owner's name with nobody watching, so the mode it runs in is its owner's choice and never billet's, and never an agent's that reached MCP (#1321's PR 3, decided 2026-12-06):
- A schedule is saved in `auto` (the default), `acceptEdits` or `bypassPermissions`, never `default` again. One saved in `default` before is kept as it is, and its runs are refused (`mode_unsaved`) until its owner saves it in another mode: never started in `auto` in their stead.
- Every run's mode is named on its agent's command line. `bypassPermissions` is set and fired only by its owner's own hand (below; ADR-052).
- **A schedule in `auto` that MCP makes, or moves to `auto`, is saved paused**, awaiting its owner's confirmation, in the transaction that records it, and MCP's answer says how to give it. Only its owner's own hand confirms it: a browser session (billet's app) or a token minted to billet's own command line (`billet ws schedule resume`), which `webauth.Grant.OwnHand` decides from the token's client, never its audience. Any other client, even one holding a token for the API beside its MCP one (amended 2026-12-07, #1623), is held to the same rules as MCP, in the act's own transaction (`api.ConsentGuard`, `api.PausedIfAuto`). Through MCP a resume of one in `auto` is refused, a firing of one paused is refused, and a change to what one not paused runs (its prompt, mode, ref or golden) pauses it again. A tool call may be an agent's own, reading what someone else wrote: such an agent can make a schedule, never start one that runs commands with nobody asked. A schedule in `acceptEdits` is made, changed and fired through MCP as asked, its runs published like any other: its agent asks before every command, so with nobody there it edits files and stops at the first command, which is accepted. On a confirmed schedule in `auto`, MCP may change what decides when and how long it runs (its rule, time limit and end policy) without pausing it, since those change no command its agent may run.

## Consequences

- A scheduled run that finishes ends in a pull request billet opened, without the agent ever holding a credential, or in a recorded reason why not.
- The workspace of a finished run stays up for at most fourteen minutes longer while GitHub or the guest cannot answer: ten, and the attempt under way then.
- A push that landed but whose answer the guest could not give (its git killed at its bound after GitHub took it) is opened on the next attempt from GitHub's word, but moves no remote-tracking ref in the checkout, so the removal guard counts its commits as on no remote and keeps the workspace, refusing its removal: safe, and the owner's to remove.
- Every golden built before barrier revision 12 is refused a publish, so a scheduled run on it ends `golden_too_old`: build it again.
- `pr_by`, `publish`, `publish_detail` and `publish_since` are recorded on each run (migration 126), and `billet ws schedule show` says who opened a run's pull request, or why billet did not.

## Alternatives considered

- **The agent pushes and opens.** It holds no credential for it, and should not: its permission mode denies it, and the token is the workspace's, which the agent's inputs could misuse.
- **Push with `--force-with-lease`, or update an existing pull request.** billet never overwrites a branch or a pull request it did not make: a stale branch is its owner's to rename or delete.
- **Open from the plane without pushing through the guest.** The commits are only in the checkout; the guest's helper is the one place the repository token is used to reach GitHub.
