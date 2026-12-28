# Action versioning

For the actions a job uses, write one of these:

```yaml
- uses: billet-dev/billet/actions/stickydisk@actions/v0          # follows billet's releases
- uses: billet-dev/billet/actions/stickydisk@actions/v0.92.0     # one release
- uses: billet-dev/billet/actions/stickydisk@<commit> # actions/v0.92.0
```

For the last one, `git ls-remote https://github.com/billet-dev/billet refs/tags/actions/v0.92.0` prints the commit.

**If GitHub cannot find `actions/v0`, no release has published it yet:** write `@v0`, which works the same and downloads all of billet.

## Two sets of tags

GitHub's runner downloads everything a reference names before the job's first step. Billet's releases are named by two sets of tags, which hold different things:

| Tags | What they hold | Use them for |
|---|---|---|
| `actions/v0`, `actions/v0.92.0` | `stickydisk`, `setup-docker-builder`, `stop-docker-builder` and `build-push-action`, with the license | every job that uses one of those four |
| `v0`, `v0.92.0` | all of billet | `converge-fleet`, which runs the Ansible collection from the same checkout |

The four actions still work at `@v0`, `@v0.92.0` or a release's commit, but each job then downloads all of billet. On GitHub's own runners, v0.90.0 was 170 MB in over 60,000 files and took 40 seconds; the same actions under a tag of their own were 48 KB in 17 files and took less than one (one job each, 2026-12-23). `git ls-remote https://github.com/billet-dev/billet 'refs/tags/actions/*'` lists the `actions/` tags published so far.

Each `actions/` tag is made from its release once that release is accepted. Every file is the release's own, byte for byte, except that the actions name each other by the same small tag. The commit's message names the release and the commit it came from.

## The three kinds of reference

They are not ranked, because the thing that makes one better is exactly what makes it worse.

**`@actions/v0` and `@v0` move.** Each is force-pushed to every accepted release that the stable channel names, so a workflow written once keeps getting fixes without anybody editing it. This is what it means for an ordinary compatible release not to require edits to workflow files. They are the only Billet references that ever change under you.

**An exact tag never moves.** GitHub release immutability is enabled on this repository, so a published `v0.92.0` and its assets are frozen and carry GitHub's own release attestation. `actions/v0.92.0` has no GitHub release of its own; a rule on the repository refuses to move or delete it, and the release workflow publishes none until it has read that rule.

**A commit SHA never moves either**, and is the only form that does not depend on the tag itself being trustworthy. A tag is a pointer; a SHA is the content.

## What keeps a pin current

A checker of your own has to accept a `/` in the version comment after a commit.

Dependabot and Renovate, run against Billet's own tags on 2026-12-23:

| You write | Dependabot | Renovate, with no rule of your own |
|---|---|---|
| `@actions/v0.92.0` | opens a pull request for each release | does nothing |
| `@<commit> # actions/v0.92.0` | opens a pull request for each release, updating the commit and the comment | does nothing |
| `@<commit> # actions/v0` | not tried | opens a pull request when `actions/v0` moves |
| `@actions/v0` | nothing to do | nothing to do |

## What you are actually trading

The honest version is short. A moving major means Billet can fix a bug in an action you are running without asking you, and it means Billet can break your build without asking you, and those are the same sentence. A commit SHA means neither happens.

There is no configuration that gets both. What narrows the gap is that a moving tag only ever advances to a release that has already been proved: the `advance-major` job in `cut-release.yml` runs after `release.yml`, which proves the release immutable and verifies GitHub's attestation for the tag before it finishes. A tag whose build failed is never pointed at. `actions/v0` moves after `v0`, to the same release. That bounds *which* releases the major can reach; it does not make a release you have not read into one you have.

If your threat model includes this repository being compromised, use a SHA. If it includes you forgetting to update a pin for two years, use `@actions/v0`. Most people running self-hosted CI have the second problem.

On `converge-fleet` the reference carries more: the action runs the Ansible collection from the same checkout, so its ref pins the roles a converge runs as well as the action. With an exact tag, Dependabot's `github-actions` ecosystem opens a pull request for each release, and that pull request's `check` job is where you read what the new roles would change before anything runs. With `@v0` there is no pull request: the tag moves when a release is accepted and the next converge, whenever a change to the fleet triggers one, runs the new roles, so the moving reference is a choice to take the roles unread. The release workflow rewrites the documented reference to the tag being cut, and `scripts/check-module-sources.sh` holds it at the tree's own ref (`main` on `main`, the tag on a release branch), the same rule the Terraform module sources follow.

## Nested actions resolve to one release

`build-push-action` composes `setup-docker-builder`, which composes `stickydisk` and `stop-docker-builder`. A composite action's `uses:` is static YAML — GitHub gives it no way to compute a reference at runtime — so each of those is a literal, and a literal is exactly the kind of thing that goes stale without anybody noticing.

It did. Between v0.3.26 and this change, `build-push-action` on `main` composed `setup-docker-builder@v0.3.26`, so anybody following `@main` ran the outer action from `main` and the inner ones from a release several versions behind. Nobody had done anything wrong and nothing said so.

The rule now is that a bundled action resolves to the same Billet as the action that called it, and it is enforced in two places because the tree has two lives:

- **In the repository**, siblings are `@main`, so `main` composes `main`, and on a release branch they name the tag the branch was last cut at. `TestBundledActionsComposeTheReleaseTheTreeIs` runs in `scripts/gates/check.sh` and asks `scripts/release-ref.sh` which of the two the tree is: the nearest release tag on its first-parent history, or `main` when there is none. It used to expect `main` everywhere, so CI on a release branch failed because the branch was right, and a real regression there could not be told from that failure.
- **In a release**, `cut-release.yml` rewrites every internal reference to the tag being cut, before it creates that tag, and `check-release-metadata.sh` refuses to tag if any of them did not land.
- **Under an `actions/` tag**, `scripts/publish-actions-tag.sh` rewrites the same references to that tag, so the inner actions come from the same small download, and refuses to publish if one names anything else.

`TestEveryFileWithASiblingRefIsRewrittenAtReleaseTime` covers the gap between the two: a new composite action that composes a sibling and is not listed in the rewrite step would ship inside an immutable tag still pointing at `main`, which quietly removes the property the pin was chosen for.

## What does not follow a channel

Billet's binary follows a signed release channel and can update itself. The actions cannot: a `uses:` reference is resolved by GitHub before any Billet code runs, so the only mechanism available is which ref you wrote. `@actions/v0` is that mechanism, and `@v0` for `converge-fleet`.
