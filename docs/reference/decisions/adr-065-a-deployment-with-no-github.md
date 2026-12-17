# ADR-065: A deployment with no GitHub, its owners and its sign-in its own

Accepted, 2026-12-16. Issue [#2199](https://github.com/billet-dev/billet/issues/2199). It builds on a control plane that runs no jobs (`server.jobs: false`, [#2198](https://github.com/billet-dev/billet/issues/2198)). The decisions were approved by billet-manager, on the reference deployment's owner's behalf, before any code, with the open question answered: keys alone now, an operator's read-only view its own issue, and administration through the edge refused.

## Context

A deployment may run nothing but applications' browser sessions (#1022, ADR-044). Its applications call the API with keys of their own; the people who watch a session do so through an anonymous viewer page whose one credential is a live-view token an application minted (ADR-050). Nothing in that path asks GitHub anything: sessions, contexts, live views, audit and webhooks are keyed on the application, and the browser and application migrations carry no GitHub column.

Every step before it still assumes GitHub. A server's configuration is refused with neither `github:` nor `targets:` (`config.errNoTarget`), and so is every command that loads it. An application's owner must be a GitHub account the deployment serves, proved through a target's installation (ADR-044, `alloc.CreateApplication`). The edge serves only with GitHub sign-in or an OIDC issuer, and an issuer's grant is GitHub owners and repositories within the served scope (ADR-035, ADR-036), which is empty with no target. An edge of application keys alone exists only for `billet dev browsers` (`edge.Options.ApplicationsOnly`), whose `Local` owner every other plane refuses to open a ledger holding. `billet local up` starts a server only once its App is verified, and `billet local backup` refuses to run without an App key to capture.

## Decision

**1. A deployment with no GitHub is a configuration of its own, and only a jobs-less one.**

- `github:` and `targets:` may both be absent only where `server.jobs` is false. A deployment with no GitHub runs no jobs, no workspaces and no goldens built from a repository: each of those is GitHub's by its nature, and the config refuses the blocks that ask for them (`server.workspaces`, a repository golden's rebuild, `server.edge.github`, `server.edge.tokens`, `server.edge.fleet`, an issuer's `link_github`, and `server.token_broker`, which holds App keys there are none of) where no GitHub is configured.
- A jobs-less deployment may still configure GitHub, for its own reasons; `server.jobs: false` says nothing about GitHub (agreed with #2198).
- Nothing absent is inferred from anything broken: the plane takes the absence from its configuration alone. It never decides that GitHub is unconfigured because GitHub did not answer.

**2. An application's owner may be one its operator names.**

- A third owner type, `Operator`, beside a GitHub account (`User`, `Organization`) and `billet dev browsers`' `Local`. An operator owner is a name the operator gives it, in the grammar of a GitHub login (lower-case letters, digits and single hyphens, at most 39), so that every reader that prints an owner prints one. The ledger numbers it in a space of its own, as it does `Local`, so a reader checks an owner's type before its id. `owner_type` has no CHECK in the schema, so no migration is needed. An operator owner is made by a path of its own (`CreateOperatorApplication`); the set of GitHub's types `CreateApplication` takes does not gain the word.
- An operator owner is proved by the operator's own word: the operator command that creates it (`billet applications create --operator-owner <name>`) runs where the ledger is, and that is already the whole of an operator's authority. Nothing is asked of GitHub.
- It is allowed in a deployment that also serves GitHub; there, the GitHub people the edge signs in see none of its applications, which an operator administers alone.
- `Local` stays `billet dev browsers`' alone, and the guard that refuses a ledger holding one stays as it is. `Operator` is never `Local` and never stands in for it.

**3. Who administers such an application: the deployment's operators, from the deployment's host.**

- An operator owner's applications, keys, quotas, embed origins and allowed hosts are administered through `billet applications`, as every application's are today. No route of the API administers an application, for any owner; this decision adds none.

**4. Sign-in: application keys alone by default, and people only through an issuer that grants in the deployment's own terms.**

- **Keys alone.** `server.edge` with `applications` and no sign-in becomes a configuration production takes, where no GitHub is configured. It serves the application routes, the live views and the anonymous viewer page. Nobody signs in: the edge's root and its sign-in routes answer that there is nothing to sign in with, and the API answers a person's request as unauthenticated. This amends ADR-044's "an edge for applications alone is not a configuration billet takes".
- **An issuer without GitHub.** An OIDC issuer's grant's word for a subject who is one of this deployment's operators, `grant: {operator: true}`, is reserved, and refused by the configuration until what it signs a person in to is built: a read-only view of the deployment's applications, sessions and audit, its own issue ([#2203](https://github.com/billet-dev/billet/issues/2203)). So a deployment with no GitHub signs no person in, for now. Administration through the edge is refused for good: an operator's authority stays on the deployment's host (decision 3).
- **The people who watch a session** sign in nowhere. Their credential is the live-view token, as ADR-050 decided, and this decision changes nothing of it.

**5. A deployment trusts nothing of any other deployment.** Each deployment's operators, owners and issuers are its own:

- no GitHub App, sealing key, KMS key or identity provider is assumed shared;
- an operator owner's name means something only in the ledger that holds it, and the same name in two deployments names two unrelated owners;
- an application key is a hash in one ledger and opens nothing in another;
- an issuer trusted by one deployment's configuration is trusted by no other's.

**6. Every path that assumed a target is given an answer, never a skip:**

- `cmd/billet`'s server role builds no scale-set clients;
- `billet local up` takes "no GitHub configured" as a verdict of its own, distinct from an App it could not verify;
- `billet check` reports the deployment as applications-only;
- `billet applications show` names an owner by its type ("operator owner", not "GitHub");
- `billet status` shows browser sessions where it showed tiers.

**7. A backup of a deployment with no GitHub holds no App key, and says so.**

- The archive's manifest records that the deployment held none, so restore can tell an archive with no App from an archive that lost one.
- A restore of one into a configuration naming an App is refused, and so is the reverse. The other pieces (the ledger, the identity and the node-wire authority) are all or none, as before.

## Considered and refused

- **Administering an application through the edge**, for an operator signed in through an issuer. It would move an operator's authority off the deployment's host to whatever an issuer's subject is, so a compromised issuer would administer every application. The host is the narrower proof.
- **A single `server.mode`** naming a browsers-only deployment. GitHub's absence and jobs' absence are separate facts, and a jobs-less deployment may keep GitHub for its own reasons, so two settings say it, one of them by absence.
- **Inferring an owner's GitHub id for an operator owner** so every reader stays GitHub-shaped. An id that names no GitHub account would be read as one by anything that checks the id before the type.

## Consequences

- A browsers-only deployment is configured, started, checked, backed up and restored with no GitHub App and no GitHub account.
- An operator owner is administered only from the deployment's host. That is narrower than a GitHub owner, whose org admins GitHub names, and it is meant to be.
- A deployment that later serves GitHub keeps its operator owners' applications, and its GitHub people see none of them.
- A deployment's operators are whoever has its host; no issuer, App or key from elsewhere can make someone one.
