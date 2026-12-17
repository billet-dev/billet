# The comments App

billet can write one comment on a pull request saying how that pull request's own jobs ran on billet ([#519](https://github.com/billet-dev/billet/issues/519)). Writing a comment needs `pull_requests: write`, which neither the runner App nor the workspaces App holds for this, and each of them is refused if it holds anything it was not created for. So comments use a third App of their own, one per target, created by the same manifest flow and verified the same way.

**What GitHub's grant reads.** `pull_requests: write` is wider than a comment: it also reads every pull request on the repositories the App is installed on, each changed file's patch included (measured on [#1733](https://github.com/billet-dev/billet/issues/1733)). billet reads none of it. The command says so before the browser opens.

**The installation is the opt-in.** billet comments only on the repositories the App is installed on, which the organisation's owner chooses on GitHub's installation page. Choosing "All repositories" opts in every repository, including ones created later. Nothing is written until the deployment turns comments on with `server.pull_request_comments.enabled: true`, which config refuses while no target names a comments App.

## Creating it

The target must already be in the config, with its runner App:

```bash
billet github-app create --comments --config /etc/billet/billet.yaml            # the github block's target
billet github-app create --comments --config /etc/billet/billet.yaml --target beta
```

It discloses the two permissions (`metadata: read`, `pull_requests: write`) and what the second reads, opens GitHub's form for the target's owner, and saves the private key the moment GitHub issues it. The key goes beside the config as `comments-app-private-key.pem`, or `comments-app-private-key-<target>.pem` for another target, at mode 0600, recorded by its absolute path. The command then waits for the installation and records the App under the target as `comments_app`. As with `--workspaces`, it writes only into the file as it read it before the browser opened, and refuses before GitHub is asked anything whatever it can refuse:
- a target the config does not declare, or one that already has a comments App;
- a scope, actions or pull-request-read flag beside `--comments`, and `--workspaces` beside it;
- a key path another App already uses;
- a config the block cannot be written into and loaded back from.

Config refuses a comments App that is any target's runner App or workspaces App.

```yaml
github:
  org: acme
  app_id: 12345
  installation_id: 67890
  private_key_path: /etc/billet/app-private-key.pem
  comments_app:
    app_id: 999
    client_id: Iv23liExample
    installation_id: 1000
    private_key_path: /etc/billet/comments-app-private-key.pem
```

## What a comment says

One comment a pull request, edited in place as its jobs progress, at most once a minute ([ADR-061](../reference/decisions/adr-061-pull-request-comments.md)). For each workflow's newest run attempt it shows:
- each job's name, its tier and its state;
- how long it waited and ran, by the rules the API counts by;
- whether billet disrupted it, and whether it is a later attempt;
- a link to the job's page in the app, where the edge is served over https.

A line of totals counts the pull request's own jobs and nothing else.

It never shows anything a job wrote, a host, or a figure over more than the pull request's own jobs. Every name GitHub gave (a workflow's, a job's) is shown as code, so a name cannot mention anyone, reference an issue or a commit, or make a link.

**Whose jobs.** A job is shown only where all three hold:
- its repository is proved by GitHub's ids from the record of the run it started in;
- those ids are the pull request's repository's;
- that run's record lists the pull request.

The repository-id sweep reads that record already, through the runner App, and records the run's pull requests with its proof; the comments App never reads a run. A run proved before this was installed was never read for its pull requests, so a pull request is commented on from its next push. A fork's pull request is listed by no run of its base repository, so it gets no comment.

**Never twice.** Every write first looks among the pull request's comments for the one the comments App wrote that opens with billet's marker, and edits that one; a comment is created only where there is none, and only once the create is recorded, so a controller that hands over mid-write leaves one comment, not two.

**When nothing is written.**
- A body that has not changed is not sent, and a comment is written at most once a minute. Pull requests are looked at in turn, up to a hundred a minute, so on a busy deployment a comment may follow its jobs by a few minutes.
- A pull request the App's installation does not reach, or whose conversation is locked, is left for an hour.
- A body GitHub refused is not sent again.
- A pull request whose jobs ran for two targets, or whose job's lease recorded another target than its tier maps to now, is commented on by neither.
- A pull request holding two comments that look like billet's is left alone.

## What `billet check` says

`billet check` proves each target's comments App the way it proves a workspaces App:
- the key signs a JWT GitHub accepts;
- the App is installed on the target's owner and not suspended;
- the installation is the configured one;
- its permissions are exactly the two, in both directions.

A mismatch fails the check. GitHub not answering is reported as UNVERIFIED and decides nothing. A missing key file is reported, and does not fail the check, since nothing but a comment reads it.

## What is not here yet

- **Where the key lives:** under the file identity backend, a file that `billet local backup` carries and `billet local restore` puts back, as a workspaces App's key ([#991](https://github.com/billet-dev/billet/issues/991)). The host role installs it from `billet_comments_app_key_srcs` at `/etc/billet/comments-app-private-key[-<name>].pem`, never replacing an installed key; a key it installs restarts the control plane, which reads a comments App's key when it starts. Under `server.identity.backend: aws-ssm`, a SecureString at `github-comments-app-key` (`-<target>` for a further target) under the deployment's prefix, published by `billet github-app create --comments` or `store-key --comments` and read once when the control plane starts. Under `server.token_broker` the broker holds the key and mints a comment's token, and the block names the App's `app_id` and `installation_id` alone ([ADR-025](../reference/decisions/adr-025-installation-tokens-from-a-broker.md)'s amendment, [#2149](https://github.com/billet-dev/billet/issues/2149)). The App is created where the broker's keys live and registered there with `kind: comments`.
- What a comment rests on was measured against GitHub on 2026-12-13 and 2026-12-14 ([Pull request comments](../reference/records/pull-request-comments.md)). Not measured: that a fork's pull request is listed by no run of its base repository, which needs a second account; a pull request no run lists gets no comment.
