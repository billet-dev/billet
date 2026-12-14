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

## A comments App's token writes, edits and finds billet's comment (2026-12-14)

The test organization's App (`billet-testbed-ci`) was given `pull_requests: write` by its owner for the measurement, and it was removed after. `TestLivePullRequestComments` (`internal/integration`) ran on billet-testenv through billet's own `github.CommentsApp` session, on pull request #12:

- **A token for one repository with exactly `{"pull_requests":"write"}`** was minted, and GitHub's answer stated that grant (with `metadata: read`, which GitHub adds).
- **Create:** `POST /repositories/1477659253/issues/12/comments` answered 201, its answer naming `performed_via_github_app.id` 5407108, the App's.
- **Edit:** `PATCH /repositories/1477659253/issues/comments/{id}` answered 200 naming the same comment.
- **List:** `GET /repositories/1477659253/issues/12/comments` listed it with the App's id, and billet found it by that id and its marker. With two of billet's comments on the pull request, billet's `Find` answered could-not-tell, as it must.

## GitHub's limit on a comment's size (2026-12-14)

Bodies of 65,536, 65,537, 131,072 and 262,144 ASCII characters were accepted. One of 262,145 was refused:

```json
{"message":"Validation Failed","errors":[{"resource":"IssueComment","code":"unprocessable","field":"data",
 "message":"Body is too long (maximum is 65536 characters)"}],"status":"422"}
```

So the message's stated maximum is not where ASCII bodies were refused. The refusal names the field `data`, not `body`, which billet had assumed. billet reads a body refusal by this shape (`refusesBody`: resource `IssueComment` with a message beginning "Body is too long", or a field `body`), confirmed live: the 262,145-character body was read as a refusal of the body. billet's own bound on a body, 60,000 bytes, is under both figures.

## A name in a code span renders as text (2026-12-14)

A comment whose workflow and job names were `@octocat please look`, `fixes #1`, a 40-digit SHA, `https://example.com/x`, `TICKET-123` and `a | b`, each a code span, was read back as `body_html`: every one rendered as plain `<code class="notranslate">`, with no `<a>`, mention, issue or commit reference, and the escaped pipe stayed inside its cell.

## Not measured

- That a fork's pull request is listed by no run of its base repository. It needs a fork from a second account, which billet's testing does not make; billet comments on no pull request a run does not list, so an unlisted fork's pull request gets no comment.
