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
- The repository-id sweep records the run's pull requests (number, base repository id) in the same transaction as its proof, with the run's read (migration 150).
- A run read listing none has a read and no pull request. A run with no read was never read, which is never "none": a list absent, malformed or past 64 records nothing and proves the run's ids all the same.
- The comments App never reads a run: it would need `actions: read`.

**No comment names another repository's job.** A job is in a pull request's comment only where all three hold:
- its ids are proved for its run (`github_run_id > 0`, `repository_run_id = github_run_id`, both ids positive, the one spelling #1995's test holds every query to);
- its proved repository id is the pull request's base repository's;
- its run's record listed that pull request with that same base repository id.

A fork's pull request is listed by no run's record of its base repository (GitHub's word, to be measured), so it gets no comment.

**Everything by id.** Every request names the repository by its id (`/repositories/{id}/…`), read by it, so a rename never redirects a comment.

**Each write has a token of its own:** one repository, `pull_requests: write` alone. It is minted through the workspaces App's hardened minter and revoked once the write is answered.

**One comment per pull request, edited in place.** The ledger keeps its id and its body's digest.
- A comment recorded is edited.
- One gone, or never recorded (a crash between GitHub's answer and the ledger), is found again among the comments this App wrote that open with billet's marker before anything is created.
- Two such comments are could-not-tell, and nothing is written.
- A body GitHub refused is recorded by its digest and not sent again.

**What it says, and never says.** For each workflow's newest run attempt, it shows each job's name, tier, state, wait and run time (by the API's rules), and whether billet disrupted it. It adds a line of totals over the pull request's own jobs, and a link to each job's page on the edge when the edge is https.
- It never includes anything a job wrote, a host, or a figure over more than the pull request's jobs.
- Every name GitHub gave is inert text: each character outside a small safe set is a numeric reference, and each of `@ # : . /` is followed by a zero-width space, so no markup, mention, reference or link is made of it.
- The body is bounded under GitHub's size and the rest counted.

**When.** A controller-only loop, once a minute, looks at the pull requests with a job in the last three days, newest first, at most fifty a pass. It writes a comment only when its body changed. A pull request the App does not reach is left an hour, and one whose write failed five minutes.

## Consequences

- **Not measured yet**, so held to fakes until the owner's temporary grant of `pull_requests: write` on the test organisation's App lets them be measured:
  - that a `pull_requests: write` token may create, edit and list a pull request's issue comments, `performed_via_github_app` included;
  - that a run's record lists `pull_requests[].base.repo.id`;
  - that a fork's pull request is listed by no run's record of its base repository;
  - GitHub's limit on a comment's size;
  - whether the escaping holds in GitHub's renderer.
- **Two kinds of run are never commented on.** A run proved before migration 150 was never read for its pull requests, so a pull request open across the upgrade is commented on from its next push. A pull request opened after its run's proof is listed by that run's next read alone, which does not happen, so it is commented on from its next push too.
- **The key is file-only**, as a workspaces App's is: refused under `aws-ssm` and `token_broker`, not archived ([#991](https://github.com/billet-dev/billet/issues/991)).
- **A pull request whose jobs ran for two targets** is commented on by neither, since which App speaks for it must not depend on the order its jobs were read.
