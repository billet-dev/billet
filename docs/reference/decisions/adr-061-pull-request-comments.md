# ADR-061: A pull request's comment of its own jobs is written by an App of its own, from runs the runner App already read

Accepted, 2026-12-13. For [#519](https://github.com/billet-dev/billet/issues/519).

## Context

People asked to see, on a pull request, how its jobs ran on billet: which tier each ran on, how long it waited and ran, and whether billet disrupted it. GitHub shows a job's own result already; it does not show billet's side.

Writing a comment needs `pull_requests: write`. billet holds two Apps per target, each refused anything it was not created for: the runner App (registering runners, and optionally `pull_requests: read` and `actions`), and the workspaces App (`contents: write`, `pull_requests: write`). Widening either would give every deployment a write grant it never uses and end the two-way check that catches an App pointed at the wrong job.

A comment must also be about the right jobs. A job's repository was recorded by name, and a name can be given to another repository once its holder is renamed or deleted. Since #1980 every job's repository is proved by GitHub's ids, read from the record of the run it started in, by the runner App. That same record lists the pull requests the run belongs to, each with its number and its base repository's id.

## Decision

**A third App, the comments App, holds `metadata: read` and `pull_requests: write` and nothing else.**
- It is verified exactly, in both directions, by onboarding and by `billet check`. `members: read` is refused of it, unlike the workspaces App.
- `billet github-app create --comments` creates it through the same engine as `--workspaces`.
- Before the browser opens, the command says that GitHub's grant also reads every pull request's patches, which billet never does (measured on #1733).

**The installation is the opt-in.** It comments only on the repositories it is installed on, which their organisation's owner chooses on GitHub; "All repositories" opts in every one. The deployment turns comments on over all of them with `server.pull_request_comments.enabled`, refused while no target names a comments App.

**Which pull request a run belongs to is read once, by the runner App, from the read it already makes.**
- The repository-id sweep records the run's pull requests (number, base repository id) in the same transaction as its proof, with the run's read (migration 156).
- A run read listing none has a read and no pull request. A run with no read was never read, which is never "none": a list absent, malformed, naming a field twice or past 64 records nothing and proves the run's ids all the same.
- A run read whole again replaces what it listed, so a pull request it no longer lists is no longer its. Each listing is keyed by its number and its base repository's id, since a number is its own repository's.
- The comments App never reads a run: it would need `actions: read`.

**No comment names another repository's job.** A job is in a pull request's comment only where all three hold:
- its ids are proved for its run (`github_run_id > 0`, `repository_run_id = github_run_id`, both ids positive, the one spelling #1995's test holds every query to);
- its proved repository id is the pull request's base repository's;
- its run's record listed that pull request with that same base repository id.

A fork's pull request is listed by no run's record of its base repository (GitHub's word, to be measured), so it gets no comment.

**Everything by id.** Every request names the repository by its id (`/repositories/{id}/…`), read by it, so a rename never redirects a comment.

**Each pull request's write has a session of its own:** one token for its one repository, `pull_requests: write` alone, minted through the workspaces App's hardened minter and revoked when the session closes. A revocation GitHub does not confirm, and every token a refused mint carried, is asked again on every pass until the token expires.

**One comment per pull request, edited in place, found by GitHub's word every time.** The ledger keeps its id and its body's digest, and a body unchanged sends nothing. Every write first lists the pull request's comments for the one this App wrote that opens with billet's marker, so a recorded id never points an edit at a comment that is not billet's:
- one found that already says the body is adopted as it stands (a create answered and never recorded);
- one found otherwise is edited, and GitHub's answer must name that same comment;
- none found is created, but only after the create is recorded in the ledger under the controller's fence: a controller that lost its claim sends nothing, and a successor that finds a create asked in the last five minutes and no comment waits, so two controllers never each create one;
- two found, a list that is not one, or an entry of this App's that cannot be read, is could-not-tell, and nothing is written.

Only a 422 naming the body is a refusal of it: that body is recorded by its digest, every refused one kept, and none is sent again. A throttle, at any status, backs off; a 403 or a 404 is a pull request the App does not reach now.

**What it says, and never says.** For each workflow's newest run attempt, it shows each job's name, tier, state, wait and run time (by the API's rules), and whether billet disrupted it. It adds a line of totals over the pull request's own jobs, and a link to each job's page on the edge when the edge is https.
- It never includes anything a job wrote, a host, or a figure over more than the pull request's jobs.
- Every name GitHub gave is a code span, inside which GitHub reads no markup, link, mention, issue reference, commit SHA or repository autolink. Characters escaped one by one were not enough: a reference is resolved before mentions are found, and a SHA or a configured autolink such as `TICKET-123` needs no punctuation.
- A workflow is told apart by its whole path, so two repositories' `ci.yml` are two workflows; only its file is shown.
- The body is bounded under GitHub's size and the rest counted.

**When.** A controller-only loop, once a minute, looks at up to a hundred pull requests in the order of their next time in the ledger, one never looked at first: those with a job in the last three days, and those whose comment a run's later read made stale. Each is rendered from its jobs and written only where its body's digest changed, so any change the comment shows (an attempt, a disruption, a queue time recorded late) is found, without a rule for which times mean a change. Every look sets the next time a minute on, counted from the look and not the pass, so a comment is written at most once a minute, a restart included, and every pull request is reached in turn. A pull request the App does not reach is left an hour, and one whose write failed five minutes. A create is sent within two minutes of its record or not at all, well inside the five a successor waits.

**A pull request a run no longer lists.** A run of the pull request's own repository read whole again raises the stale revision of the comments of the pull requests it listed before it replaces the list, so a pull request left with no job is still looked at, and its comment is written again with no job through the App that wrote it. A look settles a comment only up to the revision it read before it read the jobs, so a run's read racing the look keeps the comment stale. A create asked and never answered is looked at by itself too: a comment GitHub made is found and fixed, and one never made is retired once its wait is out.

**Which App.** The target each job's tier maps to, which must be the target its lease recorded (on the live lease, before its runner registered, or on its history once it closed) and the same for every job. A job whose lease recorded no target is could-not-tell. A comment records the App that wrote it, or was asked to, by its target's GitHub path and the App's id, never the target's name, which can be renamed while its App stays, or keep its name while its App is replaced: only that App writes it again, since another would find none of its own and create a second.

## Consequences

- **Measured 2026-12-13 and 2026-12-14** ([Pull request comments](../records/pull-request-comments.md)):
  - a run's record lists each pull request by `number` and `base.repo.id`, the id of the run's own repository for its own pull requests;
  - a token holding only `pull_requests: write` creates, edits and lists a pull request's comments, each naming the App;
  - GitHub accepted bodies up to 262,144 characters and refused 262,145 with a 422 of field `data` and message "Body is too long", which billet reads as a refusal of the body;
  - names in code spans rendered as plain code, with no link, mention or reference.
- **Not measured:** that a fork's pull request is listed by no run of its base repository, which needs a second account; a pull request no run lists gets no comment.
- **Two kinds of run are never commented on.** A run proved before migration 156 was never read for its pull requests, so a pull request open across the upgrade is commented on from its next push. A pull request opened after its run's proof is listed by that run's next read alone, which does not happen, so it is commented on from its next push too.
- **The key is file-only**, as a workspaces App's is: refused under `aws-ssm` and `token_broker`, not archived ([#991](https://github.com/billet-dev/billet/issues/991)). Amended 2026-12-15 (#991): under `aws-ssm` the key is the identity store's parameter `github-comments-app-key[-<target>]`, as a workspaces App's is; a broker refuses it until [#2149](https://github.com/billet-dev/billet/issues/2149). Amended 2026-12-16 (#991): under the file backend `billet local backup` carries it in a schema 6 archive and a restore puts it back.
- **A pull request whose jobs ran for two targets**, or one whose job's lease recorded another target than its tier maps to now, is commented on by neither, since which App speaks for it must not depend on the order its jobs were read or on how a tier is mapped today.
