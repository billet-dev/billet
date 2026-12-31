# billet converge fleet

Converge a billet fleet from GitHub Actions with one `uses:` line. The action reaches your hosts, proves each one answers, runs the collection's fleet playbook, and in converge mode runs it a second time and fails unless every host reports `changed=0`.

```yaml
- uses: actions/checkout@v6
  with:
    fetch-depth: 0                    # each host's recorded inventory is judged against this history
- uses: billet-dev/billet/actions/converge-fleet@v0.93.0
  with:
    mode: check                       # or converge
    inventory: fleet/inventory.yml
    known-hosts: fleet/known_hosts
    reach: cloudflare-warp            # or none
    ssh-private-key: ${{ secrets.BILLET_FLEET_SSH_KEY }}
    cloudflare-team-name: ${{ vars.CLOUDFLARE_TEAM_NAME }}
    cloudflare-service-token-id: ${{ secrets.CF_CONVERGE_SERVICE_TOKEN_ID }}
    cloudflare-service-token-secret: ${{ secrets.CF_CONVERGE_SERVICE_TOKEN_SECRET }}
    environment: |
      BILLET_CLOUDFLARED_TOKEN_CONTROL_1=${{ secrets.BILLET_CLOUDFLARED_TOKEN_CONTROL_1 }}
      BILLET_WARP_CONNECTOR_TOKEN_NODE_1=${{ secrets.BILLET_WARP_CONNECTOR_TOKEN_NODE_1 }}
```

[Converging from CI](https://billet.readthedocs.io/en/latest/deploying/converging-from-ci.html) has the two-job workflow around this, the secrets, the trust boundary and the first converge.

## The one pin

GitHub checks out this whole repository at the ref in `uses:` to run the action, so the Ansible collection under `ansible_collections/` in that same checkout is the collection the converge runs. There is no Galaxy fetch of billet's collection, no `requirements.yml`, no wrapper script: the ref pins the action and the roles together. With an exact tag, Dependabot's `github-actions` ecosystem opens a pull request for every billet release, and that pull request's `check` job is a `--check --diff` against your live fleet showing exactly what the new roles would change. A `@v0` reference moves with every accepted release and opens no pull request: the next converge runs the new roles, which is the trade-off [Action versioning](https://billet.readthedocs.io/en/latest/reference/action-versioning.html) states, and on this action it is a trade-off about the roles as well as the action.

What the action installs on the runner: `ansible-core` at the version pinned in `ansible_collections/billet_dev/billet/tests/ansible-core-version` (into a venv, because Ubuntu 24.04's system Python is externally managed) and `ansible.posix` (the collection's one dependency), built from the commit that `collections.pins` beside it names. The commit is fetched from the collection's own repository on GitHub, with retries, and Ansible Galaxy is never asked, so its outages don't stop a converge. The runner needs `git`. CI installs the same two pins the same way.

## Inputs

| Input | What it is |
|---|---|
| `mode` | `check` runs `--check --diff`; `converge` runs the playbook and then the idempotence proof. Required. |
| `inventory` | The inventory file, relative to the repository. Required. |
| `playbook` | Default `billet_dev.billet.fleet`, the collection's playbook. |
| `known-hosts` | A committed file pinning every host's key. Required with `reach: cloudflare-warp`, because a hosted runner holds no pins; the action never runs `ssh-keyscan`. Lines are appended to the runner user's `known_hosts`, never replacing it. |
| `ssh-private-key` | The private half of the key `ssh_access` installs for the converge. Written 0600 under `RUNNER_TEMP` and exported as `ANSIBLE_PRIVATE_KEY_FILE`. |
| `reach` | `none` (the runner already reaches the hosts, Route A), `cloudflare-warp` (Route D: enrol as a WARP client with a service token), or `aws-ssm` (EC2 instances through AWS Systems Manager sessions under the caller's own role; [below](#reaching-ec2-instances-through-ssm)). |
| `aws-ssm-bucket`, `aws-ssm-kms-key` | With `reach: aws-ssm`: `converge-aws-ssm`'s transfer bucket and its key alias (its `transfer_bucket` and `transfer_bucket_kms_key` outputs), given together; leave both empty where the inventory names them. |
| `cloudflare-team-name`, `cloudflare-service-token-id`, `cloudflare-service-token-secret` | Route D's team and the two halves of the token the `converge-cloudflare-warp` module created. |
| `environment` | `NAME=value` lines exported into `ansible-playbook`'s environment and never its argv: the per-host connector tokens `BILLET_CLOUDFLARED_TOKEN_<HOST>` and `BILLET_WARP_CONNECTOR_TOKEN_<HOST>`, and anything else a role reads from the environment. |
| `github-app-private-key` | For a control plane's first converge only: written 0600, exported as `BILLET_GITHUB_PRIVATE_KEY_PATH`, deleted when the job ends. |
| `extra-vars` | A JSON object passed as `-e`; non-secret flags only, because `-e` lands in argv. |
| `limit` | An Ansible host pattern. |
| `prove-idempotent` | Default `true`. |

Outputs: `recap` (the recap rows of the last pass) and `billet-ref` (the ref this action ran from).

## What it does, in order

1. Names the converge guard after this run (`gha-<owner>-<repo>-<run id>-<attempt>`) unless `BILLET_CONVERGE_GUARD_HOLDER` is already set, and reports it as the `converge-guard-holder` output. The role holds every host under that name before it changes anything and never releases; step 6 is what releases it. Then refuses an unknown mode, an unknown reach, and a `RUNNER_NAME` beginning `billet-`, before anything is installed or enrolled: a converge drains the node and restarts billet's services, which destroys the jobs on that host, including a deploy job running on a runner billet manages, and GitHub does not requeue a job whose runner vanished. The host role refuses the same shape again before its transaction.
2. Installs the pinned `ansible-core` and `ansible.posix`.
3. With `reach: cloudflare-warp`, installs the WARP client from a signing key verified against the fingerprint the `warp_connector` role pins (the action and the role cannot trust two different keys), writes `mdm.xml` from stdin with `install -m 0600` so the secret never lands in argv or a world-readable file, restarts the daemon, connects, and waits for *Connected* with a bounded loop whose failure names the enrolment policy.
4. Lists the hosts the playbook will touch with `ansible-playbook --list-hosts` (the same inventory, `--limit` and extra variables the run uses) and refuses an empty set in both modes, because a playbook that matches no host exits 0 having converged nothing. Renders every listed host's `ansible_host`, port and SSH arguments through the `debug` module, which templates without opening a connection; refuses an inventory that turns host-key checking off or points it at another file, because those variables replace anything the action could set; and proves each address answers on its port with `nc`, because a device that enrolled and is then denied by Gateway looks identical to a connected one until the first SSH times out.
5. Runs the playbook. In converge mode, runs it again streamed through `tee`, reads only the recap rows, compares hostnames as literal strings and counters as integers, and fails unless every listed host has exactly one row with `changed`, `unreachable`, `failed`, `rescued` and `ignored` all zero.
6. Whatever happened, and before the credentials are shredded, releases the converge guard this run holds, over the same inventory and `--limit`. A check releases nothing, because the role takes no guard in check mode. A host held by another name is left alone and reported; a host holding nothing is not an error; a run that never reached a host releases nothing. A guard nobody releases stands until a person removes it, and every later converge and every rollout dispatch on that host refuses while it does.
7. With `reach: aws-ssm`, whatever happened, ends the SSM sessions this run left open on its hosts ([below](#the-runs-own-sessions)).
8. Whatever happened, removes the key files it wrote and, only when this run enrolled a WARP device, deletes that registration and its `mdm.xml`; with `reach: none` nothing WARP-related is touched. A client enrolled through `mdm.xml` is a managed deployment and **may not delete its own registration** — it answers `Operation not authorized in this context`, and removing `mdm.xml` and restarting `warp-svc` first does not lift that: it discards the client's local registration, so the delete has nothing left to ask about while the device entry survives untouched (measured 2026-09-19 on `ubuntu-24.04`). The step reports the device id at warning level and does not fail, because nothing the runner can do would change it and the runner holds nothing after the job; the device entry goes by the Zero Trust device inactivity policy, or by the dashboard or API sooner.

## Reaching EC2 instances through SSM

`reach: aws-ssm` converges hosts that no SSH reaches: EC2 instances such as a [browser deployment](../../terraform/modules/browser-deployment/README.md)'s host, each reached through an AWS Systems Manager session, every file a task sends carried through `converge-aws-ssm`'s transfer bucket ([#2359](https://github.com/billet-dev/billet/issues/2359)). The inventory names each host's `ansible_connection: amazon.aws.aws_ssm`, `ansible_aws_ssm_instance_id` and `ansible_aws_ssm_region` (the browser deployment's `converge_inventory` output does), and the job assumes `converge-aws-ssm`'s CI role before the action runs. The action asks for no AWS credential of its own.

```yaml
jobs:
  converge:
    runs-on: ubuntu-24.04                # or an arm64 runner: the plugin is installed for either
    permissions:
      id-token: write                    # the OIDC token the role is assumed with
      contents: read
    steps:
      - uses: actions/checkout@v6
        with:
          fetch-depth: 0
      - uses: aws-actions/configure-aws-credentials@v4
        with:
          role-to-assume: ${{ vars.CONVERGE_ROLE_ARN }}   # converge-aws-ssm's ci_role_arn
          aws-region: us-west-2
          # This run's own, so the action may end the sessions it leaves open.
          role-session-name: billet-converge-${{ github.run_id }}-${{ github.run_attempt }}
      - uses: billet-dev/billet/actions/converge-fleet@v0.93.0   # a release's copy names its tag
        with:
          mode: check                    # then converge, from the same ref
          inventory: browsers/inventory.yml
          reach: aws-ssm
          aws-ssm-bucket: ${{ vars.CONVERGE_TRANSFER_BUCKET }}
          aws-ssm-kms-key: ${{ vars.CONVERGE_TRANSFER_KMS_KEY }}
```

`converge-aws-ssm`'s CI role trusts one OIDC subject exactly: by default the branch its `github_branch` names (`repo:<owner>/<repo>:ref:refs/heads/<branch>`), so the job runs on that branch. A job that names a GitHub `environment:` presents `repo:<owner>/<repo>:environment:<name>` instead, and a repository created after 2026-07-15 presents ids rather than names; either trusts the role only through the module's `github_subject`. The role's session policy reaches only instances tagged `sh.billet.converge` with that module's `name` (the browser deployment's `converge_name`). A value a converge resolves on its runner, such as a PostgreSQL ledger's DSN by an `amazon.aws.ssm_parameter` lookup, is read with that role, so the role is given it (`readable_parameters`).

What `reach: aws-ssm` changes, and nothing else does:

- **It installs** `boto3` and `botocore` into the action's venv, the `amazon.aws` collection beside `ansible.posix`, and AWS's Session Manager plugin, `amazon.aws` built from the commit `collections.pins` names and the others at the version `aws-ssm.pins` names. The plugin's Debian package for the runner's architecture is fetched from its versioned path and kept only when gpg, in a keyring of this run's holding the signer key `session-manager-plugin.asc` (AWS's published Linux signer key, its fingerprint pinned), answers `VALIDSIG` with that fingerprint for the package's detached signature, and its sha256 is the pinned digest. It is unpacked with `dpkg-deb -x` under `RUNNER_TEMP`, never installed as root, and must answer the pinned version before its directory goes on the path.
- **It pins no host key**: SSH is never opened, and a `known-hosts` input is refused.
- **It proves each host by a session**: each listed host's rendered connection must be `amazon.aws.aws_ssm` with an instance id, a region, and a transfer bucket with `aws:kms` and its key, judged by name and never printed, and then one `ping` module over that connection, which opens a session and carries the module through the bucket, must answer `SUCCESS` from every host before the playbook runs.
- **It passes the bucket to every pass**: the `aws-ssm-bucket` and `aws-ssm-kms-key` inputs are written once to a file every Ansible call of the run names (`-e @…`), the guard's release included, so no pass reaches a host through another bucket.

### The run's own sessions

A session whose client was killed was still active three minutes later (measured 2026-12-22), so a cancelled run leaves its sessions open on the hosts until Session Manager's idle timeout. After the guard's release, whatever happened, the action lists the active sessions on the hosts it rendered and ends the ones opened under its role session name, **only when that name ends in this run's id and attempt** as `<run id>-<attempt>`, with no digit before them. Systems Manager tells one caller's sessions from another's by the role and the session name, so two jobs under one name can end each other's; under any other name, the credentials action's default `GitHubActions` included, the action ends none, and warns with that reason and how many are active. A workflow that runs several of these jobs in one run (a matrix) puts something of the job's in the name before the run's id, such as `billet-${{ matrix.site }}-${{ github.run_id }}-${{ github.run_attempt }}`.

Nothing in this step fails the job: a session it was refused, and a list it could not read, are warnings that say so. A role made by a `converge-aws-ssm` from before this step refuses the end with `AccessDeniedException`; apply the module at the action's release.

Everything else (the modes, the guard's hold and release, the idempotence proof, the cleanup) is the SSH path's, unchanged.

**A task's files and arguments cross the transfer bucket.** The plugin puts what each task sends to its host in the bucket and removes it when the task ends, SSE-KMS at rest under the bucket's key, so a credential a task carries, such as the rendering of `/etc/billet/server.env`, is in the bucket for the length of its task, and until the bucket's lifecycle expires it where a run was interrupted. Whoever may read the bucket and decrypt with its key may read it then.

## Reading a failed run

- *Refuse an unknown mode and a billet-managed runner*: the job is on a billet label. Move it to a hosted runner or one billet does not manage.
- *Install what an SSM session needs*: a pin could not be installed (pip, the fetch of `amazon.aws` from GitHub, or the plugin's download), or the plugin was not signed by the pinned key, did not match its pinned digest, or answered another version; the step says which, and nothing has touched a host.
- *Converge*, with `reach: aws-ssm`, before ansible-playbook: a host's rendered connection lacks what the SSM connection needs (the message names the variable), or a host answered no session: the role may not start one on it (its `sh.billet.converge` tag), its agent is not online in Systems Manager, the bucket or its key refused the role, or the plugin could not run.
- *Join the Zero Trust network*: the service token could not enrol (expired, or the module's enrolment policy is not attached to the WARP enrolment application), or the signing key did not match the pin.
- *Converge*, before ansible-playbook: no host matched the playbook; an inventory SSH option disables host-key checking; or an address did not answer, which with Route D is one of three things (the device did not enrol; the Gateway rule does not admit the destination for `non_identity@`, which Gateway's network log names; the device profile's split tunnel excludes it).
- *Converge*, inside ansible-playbook: `Permission denied (publickey)` means the converge key is not on that host yet (the first converge installs it from a laptop with the break-glass key); `REMOTE HOST IDENTIFICATION HAS CHANGED` means a host was reinstalled and its pin must be refreshed out of band; anything inside a billet role is the role refusing the inventory, and its message is specific.
- *Converge* or *Release*, `UNREACHABLE` partway through a run: the connection to that host was lost. Every step runs ssh with a keepalive every 15 seconds and gives up after more than four go unanswered, so a flow dropped between the runner and the host ends the task in about 75 seconds instead of holding the job until it is cancelled. The action sets `ANSIBLE_SSH_ARGS`, which replaces an `ssh_args` from `ansible.cfg` or the environment; an inventory that sets `ansible_ssh_args` replaces the action's and loses the keepalive. Put extra options, a proxy among them, in `ansible_ssh_common_args` instead.
- *The second pass*: a role is not idempotent; the output names the host and the counter.
- *Release the converge guard this run holds*: the hosts could not be reached to release what this run held, or another name holds the guard. The step names the holder; `billet converge-guard status` on the host says what holds it, and `billet converge-guard release --holder <name>` clears it.
- *End the SSM sessions this run left open*: never fails, and warns when it ended none because the role session name is not this run's, when AWS refused it, or when it could not tell ([above](#the-runs-own-sessions)).
- *Leave nothing behind*: something this run created is still there, and the message names it. A managed deployment's registration is the one thing that is reported without failing, because no client can remove it (above); everything else — a key file that would not go, an `mdm.xml` that stayed, a registration refused for any other reason — fails the job with the run's own device id, because those leave a credential or a device where the next job can find it.

## Running the same thing from a laptop

`billet fleet converge -inventory fleet/inventory.yml -known-hosts fleet/known_hosts [-check]` runs these same scripts, from the checkout of the installed billet's release, with the collection from that checkout. It carries the steps' environment between them as a runner does, reaches the hosts over the laptop's own network (`reach: none`), and always releases the guard it took. See `billet fleet converge -h` and [Converging from CI](https://billet.readthedocs.io/en/latest/deploying/converging-from-ci.html).

## What is not covered

- The render of each host's connection reads the inventory's variables. A play that sets `ansible_host`, `ansible_port` or the SSH arguments at play level is outside what the render and the probe can see; the collection's fleet playbook sets none, and a consumer's own play must not either.

## Measured

- 2026-09-21, a dry run against a fleet reached through WARP: the node finished the endpoint check within seconds and its sshd logged the runner closing the connection 48 seconds into the task, while the runner, with no ssh keepalive, went on waiting on that connection for 36 minutes until the job was cancelled. The release step then found the multiplexing master broken (`read from master failed: Broken pipe`). That is consistent with a flow lost in the WARP path, not a reproduction of one; the keepalive above bounds that case, and whether it recurs is to be read from the next runs.

- The whole-repository checkout behind `ANSIBLE_COLLECTIONS_PATH=$GITHUB_ACTION_PATH/../..` and the venv on Ubuntu 24.04's externally managed Python are to be measured on the first real run of this action from a consumer repository; the date goes here.
