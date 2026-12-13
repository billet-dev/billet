# Pull request comments

What billet's comment on a pull request rests on ([#519](https://github.com/billet-dev/billet/issues/519), [ADR-061](../decisions/adr-061-pull-request-comments.md)), measured against api.github.com on the test organization `billet-testbed`, repository `billet-testbed/ws-proof-a` (id 1477659253, private), with a pull request opened for the measurement and a workflow on its branch that runs on `pull_request`.

## A run's record lists its pull requests by their base repository's id (2026-12-13)

Pull request #12 (`m2-25-pr-comments` into `main`) started run 49082210889 (`event: pull_request`). `GET /repos/billet-testbed/ws-proof-a/actions/runs/49082210889`, read with the organization owner's credential, answered:

```json
{
  "id": 49082210889,
  "event": "pull_request",
  "repository": {"id": 1477659253, "owner": {"id": 345660645}},
  "pull_requests": [
    {"number": 12,
     "base": {"ref": "main", "repo": {"id": 1477659253, "name": "ws-proof-a", "url": "…"}},
     "head": {"ref": "m2-25-pr-comments", "repo": {"id": 1477659253}},
     "id": "…", "url": "…"}
  ]
}
```

So the record the repository-id sweep already reads to prove a run's ids names each pull request by `number` and `base.repo.id`, and for a pull request of the run's own repository that id is the run's repository id: the comparison billet makes before a job is a pull request's. An entry carries `base`, `head`, `id`, `number` and `url`, and its `base.repo` carries `id`, `name` and `url` alone.

## Not measured yet

- That a token holding only `pull_requests: write` may create, edit and list a pull request's issue comments, `performed_via_github_app` included.
- GitHub's limit on a comment's size, and the 422 it answers a body past it with.
- That a name in a code span is no mention, link or reference in GitHub's rendering.
- That a fork's pull request is listed by no run of its base repository. It needs a fork from a second account, which billet's testing does not make; billet comments on no pull request a run does not list, so an unlisted fork's pull request gets no comment.
