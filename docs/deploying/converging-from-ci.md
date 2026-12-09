# Converging from CI

A billet fleet is machines you converge with the collection billet ships: the control plane, the Linux compute hosts and the Macs. This page is how a repository that owns a fleet keeps that converge running from GitHub Actions, and from an operator's machine when it has to, while holding configuration only. The implementation (reaching the hosts, the playbook, the roles, the idempotence proof, the guard that stops a converge and a rollout touching one host at once) lives in billet and is pinned by one ref.

## What your repository holds

| File | What it is |
|---|---|
| `fleet/inventory.yml` | The hosts and their groups (`control_plane`, `linux`, `macos`, empty ones as `hosts: {}`), how to reach each (`ansible_host`, `ansible_user`), and each host's `billet_config`: the tiers, targets and node block `billet init` generates. `billet init hybrid` writes a first one. |
| `fleet/known_hosts` | One pinned host key per host. The converge never runs `ssh-keyscan`. |
| `.github/workflows/fleet.yml` | Two jobs that call `billet-dev/billet/actions/converge-fleet`: a dry run on pull requests and the converge on the default branch. Below. |
| Repository secrets | The converge's SSH key, the reach credentials for your route, and any connector tokens. |

Nothing else: no playbook, no roles, no `requirements.yml`, no `ansible.cfg`, no wrapper script. The collection's own playbook, `junioryono.billet.fleet`, converges the control plane first, then the Linux nodes, then the Macs, which is the order a release must reach them in. A play of your own that CI must never run (a developer tool on a workstation, say) belongs in a separate file you run by hand, not in the fleet.

## The workflow

```yaml
name: Fleet
on:
  pull_request:
    paths: [fleet/**, .github/workflows/fleet.yml]
  push:
    branches: [main]
    paths: [fleet/**, .github/workflows/fleet.yml]
  workflow_dispatch:

permissions:
  contents: read

jobs:
  check:
    if: github.event_name == 'pull_request'
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@v6
        with:
          fetch-depth: 0   # the history a host's recorded inventory is judged against
      - uses: billet-dev/billet/actions/converge-fleet@v0.65.0
        with:
          mode: check
          inventory: fleet/inventory.yml
          known-hosts: fleet/known_hosts
          reach: cloudflare-warp
          ssh-private-key: ${{ secrets.BILLET_FLEET_SSH_KEY }}
          cloudflare-team-name: ${{ vars.CLOUDFLARE_TEAM_NAME }}
          cloudflare-service-token-id: ${{ secrets.CF_CONVERGE_SERVICE_TOKEN_ID }}
          cloudflare-service-token-secret: ${{ secrets.CF_CONVERGE_SERVICE_TOKEN_SECRET }}

  converge:
    if: github.event_name != 'pull_request'
    runs-on: ubuntu-24.04
    environment: fleet          # a required reviewer approves each converge
    concurrency:
      group: fleet
      cancel-in-progress: false # never cancel a converge halfway
    timeout-minutes: 90
    steps:
      - uses: actions/checkout@v6
        with:
          fetch-depth: 0   # the history a host's recorded inventory is judged against
      - uses: billet-dev/billet/actions/converge-fleet@v0.65.0
        with:
          mode: converge
          inventory: fleet/inventory.yml
          known-hosts: fleet/known_hosts
          reach: cloudflare-warp
          ssh-private-key: ${{ secrets.BILLET_FLEET_SSH_KEY }}
          cloudflare-team-name: ${{ vars.CLOUDFLARE_TEAM_NAME }}
          cloudflare-service-token-id: ${{ secrets.CF_CONVERGE_SERVICE_TOKEN_ID }}
          cloudflare-service-token-secret: ${{ secrets.CF_CONVERGE_SERVICE_TOKEN_SECRET }}
          environment: |
            BILLET_CLOUDFLARED_TOKEN_CONTROL_1=${{ secrets.BILLET_CLOUDFLARED_TOKEN_CONTROL_1 }}
            BILLET_WARP_CONNECTOR_TOKEN_NODE_1=${{ secrets.BILLET_WARP_CONNECTOR_TOKEN_NODE_1 }}
```

Replace `@main` with the release your fleet runs: these docs name `main` and each release's copy names its own tag, so the block you copy from a release's docs is already pinned. `reach` is how a hosted runner gets to your hosts. `cloudflare-warp` is Route D in [Reaching your hosts](reaching-hosts.md), and its Terraform module creates the service token and the one Gateway rule the runner needs. With `reach: none` the runner must already reach the hosts, which means a runner of your own on their network (Route A). The [action's README](https://github.com/billet-dev/billet/tree/main/actions/converge-fleet) lists every input, what each step does, and how to read a failed run.

**Never run either job on a runner billet manages.** A converge drains a node and restarts billet's services, which destroys the jobs on that host, the converge's own included, and GitHub does not requeue a job whose runner vanished. The action and the host role both refuse a `RUNNER_NAME` beginning `billet-`.

## Secrets

| Secret | Where it comes from |
|---|---|
| `BILLET_FLEET_SSH_KEY` | A key pair you generate for the converge. Its public half goes in the inventory under `billet_ssh_authorized_keys`, and the `ssh_access` role installs it. |
| `CF_CONVERGE_SERVICE_TOKEN_ID`, `CF_CONVERGE_SERVICE_TOKEN_SECRET` | The `converge-cloudflare-warp` module's outputs (Route D). |
| `BILLET_CLOUDFLARED_TOKEN_<HOST>`, `BILLET_WARP_CONNECTOR_TOKEN_<HOST>` | One per host that runs a connector, from the `converge-cloudflare` and `converge-cloudflare-warp` modules. `<HOST>` is the inventory hostname upper-cased, with every other character an underscore. They go through the `environment` input, never `extra-vars`, because `-e` lands on a command line. |
| `github-app-private-key` input | Only for a control plane's first converge, when the App key is not on the host yet. |

## The trust boundary

Both jobs read the same secrets and run the action as pinned, so the pull-request dry run is a view for the reviewer, not a security boundary: anyone who can push a branch in this repository can read what the dry run reads. Keep the repository's write access to the people you would let converge the fleet, and the `environment` with a required reviewer on the converge job is the approval. Forks receive no secrets. If a dry run on every pull request is too wide, scope the secrets to the `fleet` environment as well; each dry run then waits for the same approval.

## Upgrading billet

A release carries the binary, the collection and the action together, and the running fleet upgrades its own binary from the stable channel (`release.automatic`). What your repository pins is the collection, through the one `uses:` ref:

- An exact tag (`@vX.Y.Z`): Dependabot's `github-actions` ecosystem opens a pull request for each billet release, and that pull request's dry run shows exactly what the new roles would change on your live fleet. Merge it once every host reports that release (`billet rollout status`), because the role refuses to move a host's binary backwards.
- `@v0`: the next converge runs whatever the latest accepted release's roles are, with no pull request in between. That trades the dry run for zero upkeep; [Action versioning](../reference/action-versioning.md) says more.

## From an operator's machine

The same converge runs from a laptop with `billet fleet converge`:

```bash
billet fleet converge -inventory fleet/inventory.yml -known-hosts fleet/known_hosts -check
billet fleet converge -inventory fleet/inventory.yml -known-hosts fleet/known_hosts \
  -environment-file ~/fleet.env
```

It fetches the checkout of the installed billet's release into the user cache directory once, and runs the action's own steps from it, with the collection from the same checkout. So a laptop and CI converge with exactly one implementation, and your repository needs no second pin. It connects over your machine's own network and your SSH agent, or `-ssh-key`, and always releases the converge guard it took. A development build of billet must name `-ref vX.Y.Z`.

## Never an older inventory

A converge never applies an inventory older than the one a host last applied (#1651). On 2026-12-07 a deploy queued behind a newer one reached its converge hours later and put an older inventory back on a node a person had just converged by hand: it removed the node's backup block, disabled its backup timer and drained it to do so. A gate in your workflow cannot cover a laptop, a re-run or a second workflow, so each host holds the line:

- **The revision** is the inventory commit's committer time, in Unix seconds. The fleet playbook reads it on the controller, for each host, from the git checkout its inventory is in (`git log -1 --format=%ct`), so CI and a laptop are ordered by when their commits were made. Time alone would let a commit made today on a branch that lacks `main`'s latest change count as newer, so history decides too (#1667): where the host's record names the commit it was applied from, that commit must be in the history of the one this converge applies (`git merge-base --is-ancestor`, asked of the checkout on the controller). A branch that lacks it is refused however new it is, and so is a commit in that commit's own history, which is older whatever the times say (a commit made in the same second, or on a clock behind). A recorded commit the checkout does not hold (a clone made before it, or a shallow clone: `actions/checkout` fetches one commit unless told `fetch-depth: 0`, as the workflow above is) is could-not-tell and refused, naming the fetch that brings it. Set `billet_inventory_revision` (and `billet_inventory_commit`) to give it yourself. An inventory with changes no commit holds, or one git says is in no repository, names none. A checkout git cannot read (another account's, a broken repository, no git on the controller) is refused, since what it names cannot be told.
- **The judgement** comes right after the converge guard is taken, in every play, before any role changes the host, in a dry run too: `billet converge-guard inventory judge`. An equal or newer revision goes on once its history holds the commit the host recorded (above); a strictly older one is refused naming both revisions; a host whose record cannot be read is refused too.
- **The record** is written as each play's last task, once every role and handler has run, under the guard: `<upgrade root>/inventory.json` (`/var/lib/billet/upgrades` on Linux, `/usr/local/var/lib/billet/upgrades` on a Mac). `billet check` shows it, and `billet release inspect --json` reports it as `host.inventory`.
- **A host converged by hand from a commit that was then squashed or rebased into `main`** never finds that commit in `main`'s history, so the next converge from `main` is refused as lacking it. Once you know `main` holds that change, converge once, by hand, with `-e billet_inventory_allow_diverged=true`: it goes past the history judgement and keeps the time judgement, so an inventory older by time, or one history proves older, is still refused, and the commit recorded is `main`'s from then on. The same variable goes past a recorded commit the checkout cannot place. Never put it in a workflow's `extra-vars`: there it would turn the history judgement off for every converge, and a shallow checkout is fixed by `fetch-depth: 0`, not by an override.
- **To roll a host back on purpose**, converge the older checkout with `-e billet_inventory_allow_older=true`, which goes past both the time and the history judgements. The same variable gets past a record that cannot be read; or remove the file once you know why it could not be read.
- **No revision named** (a checkout with uncommitted changes, an inventory outside git) converges as before, says so, and records nothing. A host whose billet is too old to judge converges while it holds no record, and is refused, with the same way past, while it holds one: a host whose billet is rolled back below the judge needs the override on every converge until billet is upgraded again. Converging the same inventory again leaves the record as it is, and a controller's retirement holding the guard defers it.

A playbook of your own that runs the `host` role without the fleet playbook includes the two task files around its roles: `tasks_from: inventory-judge` right after `tasks_from: prepare-exclusion`, and `tasks_from: inventory-record` after its roles.

## The first converge

The converge key cannot install itself: `ssh_access` puts it on each host, and until then only the key you installed the machine with can log in. So converge once from a laptop that can reach the hosts, with that key loaded in your agent and the converge key's public half in the inventory:

```bash
billet fleet converge -inventory fleet/inventory.yml -known-hosts fleet/known_hosts
```

From then on CI converges with `BILLET_FLEET_SSH_KEY`. A control plane's first converge also needs its App key: pass `-github-app-key <file>`, or `github-app-private-key` in CI.
