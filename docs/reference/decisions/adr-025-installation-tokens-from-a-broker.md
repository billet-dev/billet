# ADR-025: Installation tokens from a broker

**Status:** Accepted (2026-11-03). Amended 2026-12-17: a target's second Apps (#2149).

## Context

Every control plane held its targets' GitHub App private keys and minted installation tokens with them. That is right for one deployment. An operator running many deployments under one App would have to put the same key on every control plane, and a compromise of any one of them could then mint tokens for every installation of that App: every other deployment's organizations and repositories.

## Decision

**A control plane's tokens come from a `github.TokenSource`, and there are two.** The App key is today's behaviour and stays the default. A broker, reached over mutual TLS, holds the key instead, and a deployment configured for one (`server.token_broker`) holds none: a target may not name a key beside it, `billet github-app create` and `store-key` refuse it, and a backup carries none (archive schema 5, whose manifest says so, so a truncated archive never reads as a deliberate one).

**The broker is `billet broker serve`, in the public binary, with a file of its own.** The process holding the keys holds nothing else, and a billet.yaml names no key of its. It has one route, and no route could hand out a key.

**A caller is who its key says, and nothing it writes.** The listener requires a client certificate and verifies no chain: each deployment registers the fingerprint of a key its host made with `billet broker client-key`, the way enrollment compares two fingerprints, and the handshake proves the caller holds it. A dedicated key rather than the node-wire CA, for two reasons. The CA signs every node, so a compromised node could have authenticated as its deployment, and telling the two apart would have rested on a name in a certificate. And a broker pinning a CA has to follow that CA's rotations. A key per host also needs no store: an active-passive pair registers two, and a restored host makes and registers its own.

**The broker mints only what a deployment's registration names**, scoped to what that deployment needs: exactly billet's permissions for the target, and for a repository target that repository alone. It refuses anything else in the same words whether it is another deployment's or no one's, so an answer says nothing about who else it serves, and it never asks GitHub for a caller it refused. An installation registered as a whole organization may belong to one deployment only, because its token reaches every repository the installation does; two deployments may share an installation by repository.

**The broker proves an installation before minting**, hourly, and an overdue proof GitHub could not answer within 10 s keeps the last one and is asked for again five minutes later, so a stall never keeps a held token from its caller: a registry names ids an operator typed, and a wrong one would mint another owner's token for this caller. It uses `github.VerifyAppAt`, the check `billet check` runs on a key it holds.

**Could-not-tell is not no.** A broker that cannot answer, or GitHub not answering the broker, is `github.ErrTokenUnavailable`, which `github.Undecided` reads as could-not-tell. Only GitHub's own word says the App is not installed. A held token rides out silence until its last usable minute; a definite refusal is reported at once.

**The scale-set client takes a fixed token, and an installation token lasts an hour.** The vendored client either signs its own JWTs with a key it holds or carries one static token for life, and its transport must stay an `*http.Transport` (actions/scaleset v0.4.0, `common_client.go`), so nothing can be wrapped around it. Its one reader of that token is the registration-token request in its hourly refresh. So a client on a source is built with a placeholder, and retryablehttp's `RequestLogHook`, called with the request before every attempt, replaces it with what the source holds at that moment. A poll carries the Actions service's own token and never asks, so a broker outage costs a deployment nothing until a refresh is due. A hook cannot return an error, and a request sent with no credential comes back as a 401 that reads as a verdict about the App, so a source that cannot answer stops the request with a scheme the transport refuses, which retryablehttp does not retry, and the client names why.

## Amendment: a target's second Apps (2026-12-17, #2149)

A deployment on a broker held no runner App key, and refused a target's workspaces App and comments App (#512, #1321, ADR-061), whose keys it would have had to hold: so it could run no workspace and comment on no pull request. The broker now mints for those two Apps too. billet-manager approved the decisions on the reference deployment's owner's behalf before any code.

**The broker mints; the proofs stay the control plane's.** The control plane proves an owner may write by GitHub's ids, exactly as with a key, through a read token the broker mints. A proof made by the broker would add nothing against a compromised control plane, which chooses whom to prove, and would put every create's and every renewal's GitHub reads behind the broker. The broker's rule is unchanged: it mints only what a registration names.

**A registration says which App it is.** A broker installation entry names `kind`: `runner` (absent, so every registration written before this reads as it did), `workspaces` or `comments`. A second App's entry names its App, its installation and its target as a runner's does. Where the target is an organisation it also names `repositories`, the owner/name of each repository its tokens may reach, and is refused without them: an installation selecting a whole organisation must not mean every repository of it by default. Where the target is a repository it is that repository alone, and names no list.

**A request names a purpose, never permissions.** `POST /v1/repository-token` names the App, the installation, the target, a `purpose` and one `repository_id`. A purpose is a closed set the broker maps to billet's own permissions, so a caller can never ask for any other grant:

| Kind | Purpose | Permissions |
|---|---|---|
| workspaces | `workspace` | `contents: write`, `pull_requests: write` |
| workspaces | `golden-build` | `contents: read` |
| workspaces | `branch-read` | `contents: read`, `pull_requests: read` |
| workspaces | `pull-request` | `pull_requests: write`, `contents: read` |
| comments | `comment` | `pull_requests: write` |

`POST /v1/installation-token` answers a second App's entry with its read token, `metadata: read`, which every proof reads through, and names the registration's `kind`, which `billet check` holds the config's App to: the route is asked by ids alone, so without it a workspaces App registered as a comments App would pass the check and fail every repository token. A broker from before the field says none, which the check reports as could-not-tell, and a client from before it ignores it. Revoking a token needs only the token, never a key, so the control plane revokes what it holds as it does now.

**What the broker checks before it mints a repository's token:**

- the client key's deployment;
- the registration, by its deployment, App, installation, target and kind;
- that the purpose is the kind's;
- that the repository is the target's: a repository target's own repository, or one an organisation's list names. Read by its id through the broker's own read token, its name compared without case, and a renamed repository refused until its registration says the new name.

It then holds GitHub's answer to exactly that repository and exactly those permissions, revoking and refusing a token that is anything else, as the control plane does with a key. Could-not-tell is 503, never a token.

**On the control plane**, a target's workspaces App and comments App take a minter behind one interface, the key's or the broker's, and nothing above them changes. Under `server.token_broker`, `workspaces_app` and `comments_app` name their `app_id` and `installation_id` and no key; the configuration no longer refuses them there. A backup carries no key for them, as for a runner App on a broker, and `billet check` asks the broker for each second App's read token.

**`billet github-app create --workspaces` and `--comments` stay refused under a broker.** A key never travels between hosts: the operator creates the App where the broker's keys live and registers it there.

## Measured

Against real GitHub on 2026-11-04, with a test organization's App, and a deployment holding no App key anywhere under its directories:

- `billet check` reported the App verified through the broker, and could-not-tell (`UNVERIFIED`) with the broker stopped.
- Six scale sets were provisioned and six message sessions opened and long-polled. `billet teardown` deleted all six.
- Real jobs ran to `success` on a trusted Docker tier, through a JIT registration minted with a token from the broker, and `billet usage export` read them back.
- With the broker stopped for 90 s, the running control plane logged nothing and its polls went on.
- The token expired at 11:31:42 with nothing noticing, because nothing needed one. At 11:34:50, when the vendored client's hourly refresh fell due, it asked through the hook for a new one, the broker minted it, and a job then ran on it.

**A token registered without `actions_read` is refused GitHub's job records.** A key's token carries all the App holds and a broker's only what its stanza grants, which is why `billet broker client-key` prints the permission set.

**Measured since (2026-11-30, through a deployment's own key, ADR-011's amendment):** a token minted with `repositories: [name]` reads that repository and answers 404 for another repository the same installation selects, and a mint naming a repository outside the installation answers 422. **Not measured here:** a repository target's token on real GitHub through the broker. The test App holds an organization's permissions, so the broker correctly refused to mint for a repository registration (`installation-mismatch`), and the test organization has one repository, so nothing could show what such a token fails to reach. That its scope request names the repository alone is held by `TestABrokerScopesATokenToWhatTheDeploymentNeeds` against a fake.

## What it does not do

- It does not rotate an App's key, or manage its keys at all: an operator installs them, under the rules a key file always had.
- It does not hear that GitHub refused a read token it handed out. The broker caches each read token until ten minutes before it expires, and the broker wire carries no word that GitHub refused one, so a control plane whose read token GitHub refuses reads every proof as could-not-tell until the broker mints the next, at most about fifty minutes; the runner App's read path behaves the same way. A word on the wire that drops a refused token is a versioned change to the broker protocol, since an older broker refuses a field it does not know ([#2230](https://github.com/billet-dev/billet/issues/2230)).
- It does not authenticate a deployment beyond the registered key. The registry is the trust decision, and the broker's operator makes it.
- A deployment's own App key path stays what it was for an organization target, including the vendored client signing its own JWTs on it. Since 2026-11-30 a repository target's tokens are billet's own on the key, narrowed to its repository and passed through this decision's placeholder hook ([ADR-011](adr-011-targets-and-repository-scope.md)'s amendment, #978).

## Alternatives considered

- **Client certificates from each deployment's node-wire CA.** Above.
- **A Go package and no command.** A self-hoster with several deployments wants this too, and a package with no process to run is a design rather than a feature.
- **Rebuilding the vendored client on each new token.** A message session holds its client, so old sessions would keep a client whose token had expired.
- **Fetching a token before every vendored call.** A poll would then fail while a broker was down, though it needs nothing from one.
