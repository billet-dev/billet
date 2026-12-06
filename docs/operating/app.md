# The app

Every control plane whose edge is on serves billet's app at its origin: a person signs in and does from a browser what `billet ws` and the MCP endpoint do ([#519](https://github.com/billet-dev/billet/issues/519)). It needs nothing configured beyond [the edge](edge.md) itself. It is one Expo codebase in the repository's `app/`, its web build first; iOS and Android builds come later from the same code.

## What it is, and what it is not

The app is a client of the control plane's own API and nothing else. Every screen calls the routes the [API's document](edge.md#what-it-serves) names, through a client generated from that document, so everything the app shows or does is decided by the API, with its authorisation, its refusals and its rules ([ADR-035](../reference/decisions/adr-035-control-plane-api.md), [ADR-036](../reference/decisions/adr-036-sign-in.md), [ADR-041](../reference/decisions/adr-041-workspaces-for-their-owners.md)): the app adds no route that decides anything. A refusal is shown in the control plane's own words, and an answer the control plane could not give (503, or a control plane the browser could not reach) is shown as could-not-tell, with a way to ask again, never as an empty list.

## What it does

- **Your workspaces** (`/workspaces`, the app's home): yours, or those shared with you, each with its state, followed while it moves. Create one from a repository, a name and the ref its checkout is cloned at (`/workspaces/new`).
- **One workspace** (`/workspaces/<id>`): its state, branch, checkout and golden, its coding agent as its guest reports it, what the API recorded went wrong, its previews' links while it runs, and a search of GitHub for its branch's pull requests (billet records no pull request of a workspace's, so this is a search, not a record). Its owner suspends, resumes, forks and removes it, and its owner or a collaborator starts its agent again, or restarts it, which the screen follows until its guest says what became of it. A removal refused because its checkout holds work that is nowhere else, or because what it holds could not be read, says so in the API's words, and only then offers to discard that work and remove it.
- **Your account** (`/account`): who you are signed in as, what you see, when your session ends, and signing out.

- **Your schedules** (`/schedules`): each with the rule it runs on in the editor's words and its next run. Create one (`/schedules/new`) from a repository, a ref, a prompt, a permission mode, a time limit, what becomes of its workspace after a run, and its rule (every 1 to 12 days, weeks or months, on the days or the day of the month you choose, at a half hour in the deployment's timezone; never cron, which the API does not take). One schedule (`/schedules/<id>`) is edited (only what changed is sent), paused and resumed, run now, and deleted (after a second press; its runs' history is kept), and lists its runs, newest first, each with how it ended, its workspace, its branch as its guest said and the pull request GitHub says has it as its head, saying whether billet opened it.

## Where it is served

The app answers only the paths its router names, which the edge reads from the app's own files when it starts: `/`, `/workspaces`, `/workspaces/new`, `/workspaces/<id>`, `/schedules`, `/schedules/new`, `/schedules/<id>` and `/account`. Every other path is the edge's and stays as it is (`/api/`, `/auth/`, `/oauth/`, `/mcp`, `/.well-known/`, `/previews/`, `/browser/`, `/healthz`), and a path neither names is 404, never the app. The app's files are under two prefixes of Expo's own, `/_expo/` (its bundles) and `/assets/` (its images); an app whose router named a path under any of the edge's would not be served at all, which a test holds.

- **Signed out**, a browser opening any of the app's paths is sent to sign in, to the one way this edge signs people in or a page offering each, and brought back to the path it opened.
- **Signed in**, every one of the app's paths is the app's page. Its files are served only to a signed-in browser; a request for one without a session is answered 401, as the API answers.
- **A program** is never redirected: a request to one of the app's paths that is no browser's navigation is answered as the API answers it.
- **Signing out** ends the browser's session and shows the edge's page saying so, rather than signing the browser straight back in.

The app's page and files are kept by no cache (`Cache-Control: no-store`, as every answer of the edge's), framed by nobody, and served under a policy of their own: the app's own scripts, stylesheets, images and fonts, the API on this origin, forms posted only here, and no inline script or `eval`. The one inline allowance is the hash of an empty style element, which the app's rendering library inserts and then fills through the stylesheet API, measured in Chromium.

## How it is built and checked

The app's web build is committed (`app/dist`) and embedded in the binary, so a release builds what its tag says and never runs a package manager. `scripts/gates/app.sh` installs the app's locked dependencies with no package's install script run, type-checks it, runs its tests, and writes again the API's types (from `internal/api/openapi.json`), the web build, and `app/notices.json`, the licenses of every package the build carries, which the release's third-party notices include; CI's app job runs it on every change to the app or the API's document and fails if anything it writes differs from what is committed. The build is reproducible byte for byte from the lockfile and the pinned Node (`.github/tool-versions.env`), measured from two checkouts at different paths. To change the app, change `app/`, run `scripts/gates/app.sh write` on a host with that Node, and commit what it writes.
