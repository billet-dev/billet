# terraform-aws-billet browser-deployment

The AWS infrastructure for a billet deployment that runs applications' browser sessions and nothing else (#2201): its sessions in Lambda MicroVMs ([ADR-057](../../../docs/reference/decisions/adr-057-managed-browser-backend.md)), its node and browser gateway on one host, and in the beta shape its control plane there too, with `server.jobs: false` ([Browser sessions on Lambda MicroVMs](../../../docs/deploying/aws-lambda-microvm.md)).

## It shares nothing with any other deployment

A browser-only deployment shares nothing with any other billet deployment: no host, ledger, sealing key, KMS key, network route, GitHub App, credential or operator access. So this module takes no input that could name another deployment's resources (a key, a VPC, a role, a bucket): it creates its own of each, and its MicroVM grants are scoped to its own deployment identity by the owner tag's value ([#2367](https://github.com/billet-dev/billet/issues/2367)). Measured on 2026-12-21 against a role scoped to another deployment's identity: every action those grants scope (a MicroVM's run, read, port token and end; an image's create, tagging and delete) was refused for the other deployment and allowed for its own. Two deployments in one account still share what no tag can scope: listing MicroVMs and images, reading a `billet-*` image's metadata (each node reads every golden's owner tag to name it), passing Lambda's own connectors (the node's `HTTP_INGRESS` to a session, and the image builder's `INTERNET_EGRESS` to an image's build), and EC2's reads of subnets, VPC attributes and security groups. None of those runs, reaches, ends or deletes another deployment's compute. That holds between deployments with distinct identities whose grants are this release's, scoped by value; a deployment whose grants still scope by presence (an earlier release's, or `billet init iam --account-wide`) reaches any deployment's. Still, put each deployment (development, beta, production) in an account of its own.

## Its identity is chosen before billet starts

The deployment's identity (the 32 hex characters billet labels everything it makes with) is chosen by this module, kept in its state, and output as `deployment_id` ([#2367](https://github.com/billet-dev/billet/issues/2367)). Both renderings of `billet.yaml` name it as `server.deployment_id`, so billet adopts it at its first start, and refuses to start beside an identity directory holding another. A restore or a recovery refuses a backup of another deployment. Nothing is ever relabelled.

A deployment made by an earlier release of this module already has an identity, minted by billet at its first start. Before applying this release to it, pass that identity in, or the module chooses a new one and billet refuses to start:

```hcl
  deployment_id = "<the 32 characters of /var/lib/billet/server/deployment-id on its host>"
```

## Usage

Pin the module to the billet release the deployment runs, the same version `billet_version` names (on main the source names `main`; a release's copy of this file names its tag):

```hcl
module "browsers" {
  source = "github.com/billet-dev/billet//terraform/modules/browser-deployment?ref=v0.93.0"

  name           = "browsers-prod"
  billet_version = "v0.80.0"
}
```

## What it creates

- **The sessions' VPC**, its DNS support and hostnames off, since a security group does not govern the VPC's resolver, and DHCP options naming public resolvers for the host: two private subnets in two zones for the connector, with no route out, and a public subnet with an internet gateway for the host. The zones are standard zones, the host's the first that sells its type, sorted, and kept once applied; name them in `availability_zones` where Lambda's connector does not support the default pick (unmeasured outside us-west-2).
- **The sessions' security group**, whose one rule lets out TCP to the gateway's address and port; the host's group, admitting the gateway's port from the connector's subnets, and the edge's only from `edge_ingress_cidrs`, which opens nothing by default (no SSH). The host's group lets out only what the host and its sessions' sites need ([What the host reaches](#what-the-host-reaches)).
- **The egress connector** (`aws_lambdacore_network_connector`) over those subnets and that group, and its operator role, trusted by `lambda.amazonaws.com` (measured) and `network-connectors.lambda.amazonaws.com` (the provider's documentation), with no condition, until a run says which Lambda assumes it as.
- **Four principals.** Three hold what `billet init iam` prints for them, held equal to the generator by `internal/tfpolicy`'s `TestTerraformBrowserDeploymentPolicyMatchesGenerator`:
  - the host's role (the node's grant, and the control plane's for its contexts bucket, sealing key and backups bucket, where it may put and read archives and never delete one);
  - the image builder the node assumes;
  - the build role Lambda builds an image as.

  The fourth, the connector's operator, holds the EC2 interface actions written out in `connector.tf`, which the generator does not make.
- **Three buckets**, private, TLS-only and encrypted: the code artifacts a golden's image is built from; the browser contexts' bucket, versioned with its superseded versions expired as `billet check`'s retention check asks; and the backups' bucket, versioned, each archive expired after `backup_retention_days` and its expired or superseded versions after `backup_noncurrent_days`, under a key of its own ([Backups](#backups)).
- **Two KMS keys**: one for the control plane's sealing key, and one the backups bucket encrypts with.
- **The host**: an Ubuntu 24.04 instance at a fixed private address, IMDSv2 alone, its root encrypted, and its Elastic IP, the deployment's fixed egress address. An operator reaches it through SSM Session Manager (`session_manager`), never SSH.
- **The host's state volume**, encrypted and attached as `/dev/sdf`, kept when the host is replaced (a detach stops the host first, through its own shutdown; see [Replacing the host](#replacing-the-host)): billet's state directory, and in the beta shape its SQLite ledger and identity, on which every sealed context's keys depend. It carries no `prevent_destroy`, so a throwaway deployment is destroyed whole: see [Every plan is read by hand](#every-plan-is-read-by-hand) and [Backups](#backups).
- **With `scale_to_zero`, and only then**, what stops and wakes an idle development host: the host's grant to stop itself, a schedule group with the role that starts it and a queue for wakes that failed, and the waker, a Lambda function with a URL, a role and a log group of its own ([Scale to zero](#scale-to-zero-for-development-only)).

## It upgrades only when its operator's pin moves

A deployment from this module never upgrades itself. `billet_version` is the release its operator's repository pins, and `billet_config` renders it as `release.version` with `release.automatic: false` and no channel, so its control plane starts no rollout (`internal/app`'s `TestAPinnedPlaneWithoutJobsStartsNoRolloutOfItsOwn`), its host's upgrade timer does nothing (`internal/ops/host`'s `TestAPinnedPlaneWithoutJobsHoldsItsUpgradeTimer`), and its image refresh leaves guest images to the operator. On a release without #2222, billet's package enables `billet-upgrade.timer` and `billet-images-refresh.timer` at every install and `billet local up` enables `billet-upgrade.timer` (on this host it leaves the image refresh alone), so the host's setup disables both after each (`systemctl disable --now billet-upgrade.timer billet-images-refresh.timer`). From the release that carries #2222, the package leaves both off and `local up` leaves the upgrade timer off under `automatic: false`, and `billet check` says so of the upgrade timer. An upgrade is the operator moving the pin and applying it: their own apply, or a converge through `converge-aws-ssm` under the account's deploy role.

## Reaching the edge

The control plane's edge (the applications' API, sign-in and live view) is closed by default: the host admits the gateway's port from the sessions' subnets and nothing else. Name the addresses that may reach it in `edge_ingress_cidrs` (on `edge_port`), or reach it through a tunnel or Session Manager's port forwarding. A gateway on the control plane's own host presents no egress probe ([Browser gateway](../../../docs/deploying/browser-gateway.md)), so `server.browsers.egress_probe` is not available in this shape.

## What the host reaches

The host's security group lets out TCP 443 and 80 anywhere (AWS's APIs, SSM, the MicroVMs' endpoints, packages, and the sites sessions reach through the gateway), DNS over UDP and TCP to each of `resolvers` alone, NTP (UDP 123) anywhere, and, where `edge_port` is neither 443 nor 80, `edge_port` to its own Elastic IP. Nothing else leaves it, so a session cannot reach a site on any other port. Name each further TCP port in `egress_tcp_ports`: a site's port other than 443 or 80 that sessions must reach, or a tunnel's, such as cloudflared's 7844 (its `http2` transport; its QUIC transport uses UDP 7844, which this group does not let out, so run it with `--protocol http2`). A deployment applied before this rule set had one rule letting everything out, and one apply would delete it and add these with nothing ordering the two, so the host could be left a moment, or after an interrupted apply for good, with no DNS and no way to SSM. Move such a deployment in two saved plans, each checked before it is applied, so the old rule goes only once every new one stands.

First the new rules alone, with the old one kept. This plan touches none of the resources [the plan's gate](#every-plan-is-read-by-hand) holds, so that gate refuses it; this check passes only a plan that creates egress rules and changes nothing else:

```bash
set -o pipefail
rm -f plan
terraform plan -out plan \
  -target='module.<name>.aws_vpc_security_group_egress_rule.host_out_tcp' \
  -target='module.<name>.aws_vpc_security_group_egress_rule.host_out_dns' \
  -target='module.<name>.aws_vpc_security_group_egress_rule.host_out_ntp' \
  -target='module.<name>.aws_vpc_security_group_egress_rule.host_out_edge' \
  && terraform show -json plan | jq -e '
  [.resource_changes[] | select(.mode == "managed" and .change.actions != ["no-op"])] as $changed
  | ($changed | length > 0) and ($changed | all(.change.actions == ["create"] and .type == "aws_vpc_security_group_egress_rule"))' \
  && terraform apply plan
```

Check that the host still answers through Session Manager and resolves names. Then the whole plan, which deletes the old rule. With `MOD` the module's address, as for the plan's gate, this check passes only a plan whose one change to an egress rule is the module's old rule's delete, so every new rule is already in place (a first apply that made only some of them is refused here, and its plan made again):

```bash
set -o pipefail
rm -f plan
terraform plan -out plan && terraform show -json plan | jq -e --arg module "${MOD:?set MOD to the module's address, such as module.browsers}" '
  [.resource_changes[] | select(.mode == "managed" and .type == "aws_vpc_security_group_egress_rule" and .change.actions != ["no-op"])] as $rules
  | ($rules | length == 1) and ($rules[0].change.actions == ["delete"]) and ($rules[0].address == $module + ".aws_vpc_security_group_egress_rule.host_out")'
```

Then run the plan's gate's `terraform show -json plan | jq ...` pipeline on this same saved plan, not its `rm` and `terraform plan`, which would replace the plan just checked, and once both pass, `terraform apply plan`.

The DNS rules follow `resolvers`, which the VPC's DHCP options (four at most) and the gateway's `gateway.yaml` also name, and the host keeps the resolvers its last DHCP lease gave it until it renews. Replacing them in one apply takes away the way to the resolvers the host and the gateway are still using, so change them in three steps:

1. Apply `resolvers` naming the old ones and the new ones together, four at most, which makes and associates the new DHCP options before deleting the old.
2. Converge the gateway onto the new resolvers alone. While both sets are named, the `converge_inventory` output's `billet_gateway_config.resolvers` names both, so override it in the inventory with the new ones alone, each written `<address>:53` as the output writes them: the gateway spreads its queries across every resolver it names, and one it can no longer reach after step 3 would cost the queries sent there their five seconds. The host role refuses to change the gateway's configuration while sessions are open, since the change restarts the gateway; have their applications release them and drain the host first, or accept ending them (`billet_browser_upgrade_may_end_sessions`). To drain it, take the cordon with `billet drain --node <name> --json --config /etc/billet/billet.yaml`, noting its `cordoned_at` and whether it was `already` there (a cordon already there is another operator's: agree with them that it stands until step 3 is done, since one lifted meanwhile is taken again by the wait below as a cordon of yours that step 3 would leave), then wait with `billet drain --node <name> --wait --config /etc/billet/billet.yaml`. Check that the gateway, and the host once its lease renews, resolve through the new ones.
   With `gateway_instance`, the gateway's resolvers are the `gateway_converge_inventory` output's `billet_gateway_config.resolvers`, and `converge_inventory` names none: override that one, and converge the instance with the `browser_gateway` role, which restarts the gateway and refuses to while it holds a session unless `billet_browser_upgrade_may_end_sessions` says to end them: drain the node and release its sessions first, as above.
3. Apply `resolvers` naming the new ones alone, and drop the override. If step 2's cordon was yours (not `already` there), lift that one alone: `billet resume --node <name> --cordoned-at <cordoned_at> --config /etc/billet/billet.yaml`, which leaves a cordon someone else took since. The host role lifts no cordon it did not take, so the host takes no new session until you do.

## A gateway of its own

`gateway_instance = true` runs the browser gateway on an instance of its own (#2200, ADR-057's production shape), apart from the node, which reaches its control channel over TLS 1.3 at `gateway_control_port` ([Nodes on other hosts](../../../docs/deploying/browser-gateway.md#nodes-on-other-hosts)). The instance is at the host's subnet's `.11` and holds the deployment's Elastic IP, its fixed egress address, kept across the move; its group admits the sessions' connector on `gateway_port` and the host's group on `gateway_control_port`, and lets out what the host does; its role grants Session Manager alone. The host keeps `.10`, since a host given another address is a host replaced, and is given an Elastic IP of its own (the `host_address` output), its subnet having no NAT; its group stops admitting the sessions and lets out the gateway's control port at its address alone. The gateway's key is made at its first start, on its root disk, and every session's grant and the node pin it: a replaced gateway instance has a new one.

The `browser_gateway` role converges the instance (`playbooks/browser_gateway.yml`), from the `gateway_converge_inventory` output, and the `host` role the host, from `converge_inventory`, which then renders no gateway beside the node and names the instance's `control` with `gateway_identity`. Each converge takes the converge module's transfer bucket and its key merged over the output's inventory, as the host's does ([converge-aws-ssm](../converge-aws-ssm/README.md)). Each side's key is made on its own host, and the host's converge runs `billet check`, which proves the gateway admits its node, so the node's key is made and admitted before the host is converged onto the instance. The move takes three applies, each plan read as [the plan's gate](#every-plan-is-read-by-hand) says (none of them replaces the host, its volume or a key):

1. Release the sessions and cordon the node as [What the host reaches](#what-the-host-reaches)'s rotation does (`billet drain --node <name> --json`, noting its `cordoned_at`, then `--wait`): the move ends every session's connections.
2. The first apply gives the host its own address, by itself, so it is never without one: `terraform apply` with `gateway_instance = true` and `-target` naming `module.<name>.aws_eip.host`, `module.<name>.aws_eip.host_own` and `module.<name>.aws_eip_association.host_own`. Associating it takes the deployment's Elastic IP off the host as it goes on. Check the host still answers through Session Manager. If its edge is reached directly, its address is now the `host_address` output: point the edge's DNS, and anything else that names its address, there.
3. The second apply, with `gateway_instance = true` and `gateway_identity` and `gateway_nodes` empty, makes the instance and associates the Elastic IP with it. Converge the instance with the `browser_gateway` role from `gateway_converge_inventory`. Naming no node, its gateway admits nobody; its journal names its identity (`journalctl -u billet-gateway | grep identity`).
4. On the host, make the key its node will present and read its digest, from a copy of its `billet.yaml` whose `node.lambda_microvm.gateway` is the instance's (`address` the `gateway_address` output, `control` its address at `gateway_control_port` and `identity` the gateway's, in place of the colocated gateway's `control_socket` and `account`, which a remote gateway's block refuses), every other key as it is, `node.state_dir` among them, where the key is kept: `sudo billet node gateway-key --config <the copy>`. Remove the copy.
5. The third apply names `gateway_identity` that identity and `gateway_nodes` the node under a name of the gateway's grammar (at most 63 lower-case letters, digits, dots, dashes and underscores, beginning with a letter or digit; the node's own `node_name` in lower case where it fits, else a name of its own) with that digest. Converge the instance again: a reload, which admits the node.
6. On the host, take its own gateway away, which the `host` role refuses to leave beside a node whose gateway is elsewhere: `sudo systemctl disable --now billet-gateway.socket billet-gateway.service`, remove `/etc/systemd/system/billet-gateway.service`, `billet-gateway.socket` and `billet-gateway.service.d`, and `sudo systemctl daemon-reload`. Then converge the host from `converge_inventory`: its `billet check` proves the gateway's key, its admission of the node and its refusals.
7. Run `env -u BILLET_MAINTENANCE billet check --config /etc/billet/billet.yaml` on the host, as root, and go on only where it succeeds (`BILLET_MAINTENANCE` skips the gateway's proof), which a converge that also replaced billet skipped for its maintenance probe, and which proves the gateway admits the node; then lift the cordon you took (`billet resume --node <name> --cordoned-at <cordoned_at> --config /etc/billet/billet.yaml`).

## Scale to zero, for development only

`scale_to_zero = true` stops the host when the deployment is idle and starts it again when it is needed (#2256). It is for a development deployment and nothing else: a session asked of a stopped host waits for it to boot, 27 to 38 seconds to its browser (ten starts, measured on 2026-12-17), and a stopped host answers nothing at all, its edge included. It is off by default, and refused with `gateway_instance` and with `ledger`.

**What stops it.** billet itself, once nothing has happened for `scale_to_zero_after` (15 minutes) and nothing is due soon; it writes a schedule that starts the host again, backs the deployment up off the host, checks the schedule is still there, and only then stops its own instance; whatever of that fails, the host stays up. The host's role may stop that one instance and start none.

**What starts it.** Two things, each allowed to start that one instance and to stop none:

- The schedule, five minutes before the next due work (a keep-alive, a webhook's retry or an alert), or after a day at the latest. A wake that kept failing lands in a queue billet reads when its host is next up, and says.
- The waker, a Lambda function a client calls before it connects. `POST` to `waker_url` answers `200` with `{"state": "running"}` once EC2 says the host is running, or `202` with `starting` or `stopping` and a `Retry-After`; with `edge_url` set, the answer names the edge too. Running is EC2's word, not a promise the edge answers: the host may still be booting, or billet may be about to stop it. So a client that cannot connect to the edge calls the waker again, after a `200` too, every few seconds and for a bounded time. Any other answer, a `502` among them, is a failure to try again later.

**Who may call the waker.** By default a caller AWS has authenticated (`AWS_IAM`), whose own policy allows both actions below on `waker_function_arn`. Keep both conditions: a caller who may also invoke the function directly writes its own event, and could name anyone in the log.

```json
[
  {"Effect": "Allow", "Action": "lambda:InvokeFunctionUrl", "Resource": "<waker_function_arn>", "Condition": {"StringEquals": {"lambda:FunctionUrlAuthType": "AWS_IAM"}}},
  {"Effect": "Allow", "Action": "lambda:InvokeFunction", "Resource": "<waker_function_arn>", "Condition": {"Bool": {"lambda:InvokedViaFunctionUrl": "true"}}}
]
```

While the waker takes a token, both are also granted to everyone, through the URL alone. If you later take the tokens away from a waker whose first apply had one, the second grant stays behind, so a caller with the first action alone may then call it; a caller without the first is always refused. Give an IAM caller both.

For a client with no AWS credentials, use a waker token. A waker token can only start the host; an application's key is never one.

1. `billet init waker-token --out waker-token` makes a token of 256 random bits in a file only you can read, and prints its SHA-256. The token itself is printed nowhere.
2. Put the file's contents in your application's secret store, by the store's own way of taking a file, and delete the file. The application sends it as `Authorization: Bearer <token>`.
3. Put the SHA-256 in `waker_token_sha256s` and apply. Terraform, its state and the function hold only the hash.

To replace a token without an outage, make a second one, add its hash beside the first and apply, move the application to the new token, then remove the first hash and apply again. The function compares every hash in constant time.

**What is logged.** Each `POST` is one line in `waker_log_group`, kept 90 days: the caller's IAM ARN, or `token` and the first eight characters of its hash, never the token; the state it was answered; and whether it started the host, null where a failure left that unknown. A leaked token can keep the host awake and nothing more, and that shows there.

**Converging it.** A stopped host answers no converge: wake it first. While a converge holds the host, billet does not stop it.

**Turning it off, or destroying it.** The apply that sets `scale_to_zero = false` removes what wakes the host, so it is run with the host up and held up:

1. Wake the host, then run `billet drain --node <node_name> --json` on it. billet never stops a host an operator has cordoned. Go on only if it answers `"already": false`, and keep its `cordoned_at`. `"already": true` is somebody else's cordon, which may be an idle stop's own, already under way: wait for the host to stop or for that cordon to be lifted, wake the host, and run it again.
2. Apply with `scale_to_zero = false`. From here the host cannot stop itself. The plan warns if the host is stopped.
3. Converge the host, which takes `idle_stop` out of its `billet.yaml`, then `billet resume --node <node_name> --cordoned-at <cordoned_at>`, which lifts that cordon alone.

A host left stopped by another order has only its operator to start it (`aws ec2 start-instances`). A destroy needs none of this: it removes the host stopped or running.

**What it costs while stopped.** The host's disks and its Elastic IP, and the keys and stored objects as ever; nothing for the instance.

## After the apply

Every `billet` command in this README runs on the host. `billet local` reads `/etc/billet/billet.yaml` by default; every other command names it, `--config /etc/billet/billet.yaml`, where its text leaves it out, since without it a command reads the calling account's own `~/.config/billet/billet.yaml`.

- Converge the host with the collection's `host` role from a release that carries [#2238](https://github.com/billet-dev/billet/issues/2238), the first whose role converges a `lambda-microvm` node and its gateway: the `converge_inventory` output is its inventory, less the converge module's transfer bucket and the control plane's edge, which you merge over it. It formats the state volume only while it holds no filesystem, since after a host replacement it holds the ledger, and mounts it at `server.state_dir` (`/var/lib/billet/server`); `node.state_dir` (`/var/lib/billet/node`) stays on the root disk. It installs billet and the same release's `linux/amd64` billet for the image, and renders and starts the gateway. These are the converge's, not Terraform's. A Nitro host names the volume `/dev/disk/by-id/nvme-Amazon_Elastic_Block_Store_<state_volume_id without its dash>`, not `/dev/sdf`.
- Write the gateway's `/etc/billet-gateway/gateway.yaml` (its `listen` the `gateway_address` output, `deny` naming the `egress_address`; [Browser gateway](../../../docs/deploying/browser-gateway.md)) and start it: `systemctl enable --now billet-gateway.socket billet-gateway.service`. `billet local up`'s preflight asks the gateway, so it comes first.
- Merge `billet_config` into the host's `billet.yaml`, and start billet (`billet local up`).
- Then make the control plane's sealing key in the module's KMS key, which billet refuses before the deployment is commissioned: `billet sealing key init --kms <sealing_kms_key_arn> --config /etc/billet/billet.yaml`, the ARN being the module's `sealing_kms_key_arn` output, which your root re-exports to read it with `terraform output`.

## Every plan is read by hand

Terraform's `prevent_destroy` cannot depend on a variable, so the module sets none: a development deployment must be destroyable whole. For a deployment whose ledger matters, the gate is the plan, read before every apply. Save it and refuse it if it deletes, replaces or forgets any volume, volume attachment, instance or KMS key of this module, the identity it chose or was given (`random_id` and `terraform_data`), or the ledger's database where `ledger` makes one (`aws_db_instance` in its `module.ledger[0]`), at any index of the module's name and whatever the resource's name, or if a `moved` block takes one away from the module's name (to the root, or to another module), where nothing of the module's would hold it again. `MOD` is the module's address in your root as the deployment stands before the change, such as `module.browsers` or `module.browsers["blue"]`, and the check refuses to run without it. So a renamed index without a `moved` block is refused, whichever index `MOD` names, and one with a `moved` block to the new index passes:

```bash
set -o pipefail
rm -f plan
terraform plan -out plan && terraform show -json plan | jq -e --arg mod "${MOD:?set MOD to the module's address, such as module.browsers}" '
  def protected: "(aws_ebs_volume|aws_volume_attachment|aws_instance|aws_kms_key|aws_db_instance|random_id|terraform_data)";
  def key: "(\\[([0-9]+|\"([^\"\\\\]|\\\\.)*\")\\])?";
  def ledger: "([.]module[.]ledger\\[0\\])?";
  ($mod | sub(key + "$"; "")) as $base
  | def held($a): ($a | startswith($base)) and ($a | ltrimstr($base) | test("^" + key + ledger + "[.]" + protected + "[.]"));
  def replaced: (.change.actions | index("delete")) or (.change.actions | index("forget"));
  [.resource_changes[] | select(.mode == "managed")] as $managed
  | [$managed[] | select(((.module_address // "") as $m | $m == $mod or $m == $mod + ".module.ledger[0]")
      and (.type | test("^" + protected + "$"))
      or ((.previous_address // "") | startswith($mod + ".") and held(.)))] as $here
  | [$managed[] | select(held(.previous_address // "") or held(.address)) | .change.before.id // empty] as $ids
  | [$managed[] | select(held(.previous_address // "") or held(.address))
      | select(replaced or (held(.previous_address // "") and (held(.address) | not)))] as $lost
  | [$managed[] | select(replaced and ((.change.before.id // .change.importing.id // "") as $id | $ids | index([$id])))] as $same
  | ($here | length > 0) and ($lost | length == 0) and ($same | length == 0)'
```

A non-zero exit is a plan to read again, never to apply: it deletes, replaces or forgets one of these, moves one away from the module's name (to the root or to another module, whose next plan this gate would not read as the module's), `MOD` names no module holding them (a typo, or a missing index), or the plan or its rendering failed, which `pipefail` and the removed old plan keep from passing as nothing. A `moved` block that renames one inside the module, or moves it to another index of the module's name, passes. So does a plan that replaces an object elsewhere, unless it is one of these under another address (an `import` of the same instance, volume or key, which a change elsewhere would then replace): the gate refuses any delete or forget of an object whose id the plan shows for one of the module's. A plan that touches none of them passes, whatever it does elsewhere. A change to `billet_version` alone re-renders `billet_config` and replaces nothing.

## A ledger in PostgreSQL

The beta shape's ledger is SQLite on the state volume. `ledger` puts it in PostgreSQL instead (#2359): the deployment's own RDS instance, made by the `billet` module's `state-rds-postgres` in two subnets of its own with no route out, reached on 5432 from the host's group alone, never the gateway instance's, by that group and never an address. Its `engine_version` is the PostgreSQL major the instance runs; `deletion_protection` is on by default, and a destroy takes a final snapshot named `<name>-ledger-final`, which outlives the destroy until you delete it.

```hcl
module "browsers" {
  # ...
  ledger = {
    engine_version = "18"
    dsn_parameter  = "/browsers-prod/ledger-dsn"
  }
  converge_name = "browsers-prod-converge"
}
```

The DSN is never Terraform's, since a value Terraform writes is a password in its state. Make the deployment's own login once, as the RDS-managed master credential (`ledger_master_secret_arn`, which RDS rotates, so a copy of it goes stale), and write its complete DSN into the SecureString parameter `dsn_parameter` names, from a file rather than an argument: `postgres://<login>:<password>@<ledger_endpoint.endpoint>:5432/billet?sslmode=verify-full&sslrootcert=/etc/billet/rds-ca-bundle.pem`. The host role fetches that bundle from RDS's trust store on the converge's runner (`billet_state_ca_bundle_url`) and installs it there.

`converge_inventory` then carries, and only with a ledger:

- `billet_config.server` with `identity_dir: /var/lib/billet/server` and `state: {backend: postgres, postgres: {dsn_env: BILLET_STATE_DSN}}` in place of `state_dir`, which billet refuses beside a `state` block, in both the inventory's `billet_config` and the `billet_config` output. Where you merge the output into a `billet.yaml` that names `server.state_dir`, remove that key: the merge adds, and billet refuses the two together. The state volume is mounted at the identity directory, so the deployment's identity stays on it.
- `billet_server_environment`, whose `BILLET_STATE_DSN` is an `amazon.aws.ssm_parameter` lookup of the parameter by name, never its value. The converge resolves it once on its runner, through the converge's own credentials, and the role renders it into `/etc/billet/server.env` (0640 root:billet) under `no_log`. Give the converge's role the read: `readable_parameters = [module.browsers.ledger_dsn_parameter_arn]` on `converge-aws-ssm`. A parameter under the account's `aws/ssm` key needs nothing more; one under a key of yours needs `kms:Decrypt` on it beside that.
- `billet_state_ca_bundle_url`, RDS's bundle for the region.
- `billet_postgresql_client_major`, the server's major: the role installs `postgresql-client-<major>` from the PostgreSQL project's repository, its signing key verified against the pinned fingerprint, and refuses a converge whose `pg_dump` is older than the server, since `billet local backup` copies the ledger with it ([Backups](#backups)).

The host is its ledger's one controller (`server.controllers` absent), so the host role installs billet on it and moves its pin through the role's own transaction, as on SQLite ([#2366](https://github.com/billet-dev/billet/pull/2366)): the candidate probes the database through a handle that writes nothing and migrates when it claims, after the transaction commits. The role refuses that binary change unless `billet_server_environment` supplies `BILLET_STATE_DSN` with a value, which the inventory's lookup does.

The DSN crosses the converge's transfer bucket. The SSM connection plugin carries each task's files and arguments through `converge-aws-ssm`'s bucket, so `server.env`'s rendering sits there for the length of its task: SSE-KMS at rest under the bucket's key, removed by the plugin at the task's end, and expired after `transfer_object_expiry_days` where a run was interrupted. Anyone who can read that bucket and decrypt with its key can read the DSN while it is there.

### Reaching the host to converge it

`converge-aws-ssm`'s CI role opens a session only on an instance tagged `sh.billet.converge` with that module's `name`. Set `converge_name` to it, and the host (and the gateway's instance, with `gateway_instance`) carry that tag and nothing else of this module's does. Empty, the default, tags neither, and a converge through that module cannot reach them. Every host here is an EC2 instance, so `hybrid_activation = false` on `converge-aws-ssm` makes no SSM activation, which would otherwise be a live enrolment credential no host uses (#2360).

## Backups

`billet-backup.timer` runs `billet local backup` daily into `/var/lib/billet/backups`, which is on the host's root disk: the state volume is mounted at `server.state_dir` (`/var/lib/billet/server`) alone, so the ledger and the identity are on the volume and the archives are not, and a host replacement deletes them. So each archive is also uploaded: the `billet_config` output's `backup.s3` names this module's backups bucket (the `backups_bucket` output), under `backups/` and the module's backups key (`backup_kms_key_arn`), and the host's role may put and read archives there and never delete one. On the host, the packaged directory keeps the newest seven archives, and fewer when its disk is short ([Backup, restore and recover](../../../docs/operating/backup-restore-recover.md)). In the bucket each archive is under a key of its own and billet deletes none, so the bucket's lifecycle is the retention. An archive expires `backup_retention_days` after its upload (90 by default, 30 at least; `null` keeps every one, which grows for as long as the deployment runs), which makes it a superseded version, and a superseded version is removed `backup_noncurrent_days` later (30 by default), so an archive is gone for good about 120 days after its upload by default. Retention counts each object from its own upload, never from the newest archive: if the timer stops uploading, the archives already there still expire, so watch `billet check`'s word on the newest archive's age and the bucket's newest object. An archive uploaded across midnight UTC may lose its first objects a day before its last, so the oldest archive kept can be incomplete for a day; every newer one is whole. The floor of 30 days is the host's: it removes a local archive beyond its newest seven only once the bucket's manifest of it is proved, so the bucket expires only archives the host has long since pruned, and never one whose proof a prune is still reading. A deployment that leaves `backup.s3` out copies the newest archive off the host itself before any replacement. `billet check` says whether the timer is enabled and how old the newest archive directory is.

To restore onto a new host, whether the volume was lost or a fresh deployment takes its state over, nothing on the new host may make a deployment of its own first, since a restore refuses a commissioned one:

1. Make sure the old host can no longer start billet: for a planned move, drain it (`billet drain --node <name> --wait`), take a last backup (`billet local backup`), and stop and disable both of its services; otherwise it is stopped and its volume gone or detached.
2. Take the inventory again from the apply that made the new host and its blank volume (`converge_inventory` names the instance and the volume, which are new), keeping the buckets and keys the archive was written to, and converge the new host with it and `billet_server_prepare_only: true`. Where a fresh deployment's Terraform state takes the backup over, its `deployment_id` must be the archive's, set before its first apply, since the module fixes the identity then and refuses another later: read it off the archive's key in the backups bucket, `backups/<deployment id>/<archive>/`, before anything is rendered. The module would otherwise choose another, beside which the restore refuses the archive and billet refuses to start; and never start billet on the new host before then, or it adopts the wrong identity. Converge it so its `billet.yaml` names the same `backup.s3` and both of billet's services are installed and held, never started.
3. `billet local restore --from-backup latest --dry-run`, then `billet local restore --from-backup latest --old-controller-fenced`, on the new host.
4. Converge it again without `billet_server_prepare_only`.

The sealing key lives in KMS and outlives the host, and the ledger's data keys wrapped under it travel in the archive, so keep the module's sealing key and backups key (a destroy schedules both for deletion). [Backup, restore and recover](../../../docs/operating/backup-restore-recover.md) says what a restore proves and what it refuses.

## Replacing the host

An apply that replaces the host, and a destroy, stop the host before the state volume is detached, so the ledger is never pulled from under a running billet. Before one:

1. Cordon the host, so no new session is placed on it: `billet drain --node <name>`. A drain never ends a browser session, and says which still run.
2. Have their applications release the sessions still running (`POST /api/v1/browser/sessions/<id>/release`), or let their timeouts end them. A session's grant pins the gateway's key, which lives under `/var/lib/billet-gateway`, off the state volume, so the new host's gateway has another and a session that outlives the replacement never reaches its sites again.
3. Wait for the node to hold nothing: `billet drain --node <name> --wait`. A release is accepted before its session has saved its profile and its MicroVM is gone, and the records the node settles each one from are on the root disk the replacement deletes, so apply only once this exits 0; exit 3 names the compute still held, a golden's build among it.
4. Apply. The provider waits for the stop on a bound of its own; a stop that outlasts it fails the apply, which is safe to run again once the host has stopped.
5. Once the new host's converge has mounted the kept volume and its node has registered again under the same name, place sessions on it again: `billet resume --node <name> --config /etc/billet/billet.yaml`. The cordon is in the ledger, on that volume.

The node's own state under `node.state_dir` does not survive a replacement: its MicroVM runs' records and its acceptance record are on the root disk. Sessions are released before the replacement for that reason, and the new node registers afresh over loopback.

With `gateway_instance`, the key the node presents to its gateway is under `node.state_dir` too, so the new host's node has none the gateway admits, and its converge's `billet check` refuses until it does. Before step 5, on the new host, make its key as [A gateway of its own](#a-gateway-of-its-own)'s step 4 does, from a copy of the `billet_config` its inventory names (`sudo billet node gateway-key --config <the copy>`; billet is on the host once its converge has run); name its digest in `gateway_nodes` in place of the old one, apply, and converge the gateway instance (a reload, which admits it and forgets the old key); then converge the host again and run that section's step 7 check before resuming.

Never replace the state volume itself: a new one is empty, and the ledger, identity and every sealed context's keys are lost unless restored from a backup (`billet local backup` before, `billet local restore` after). Replacing the attachment alone leaves the host stopped: start it again.

## What it does not

Install or converge billet on the host (ADR-004 keeps that out of Terraform), change the deployment's identity once billet holds one (the module chooses it and keeps it, and a pinned `deployment_id` stays pinned across every later apply), make the PostgreSQL ledger's login or write its DSN ([A ledger in PostgreSQL](#a-ledger-in-postgresql); a deployment with two controllers uses the `billet` module's `state-rds-postgres` itself), or make a golden's MicroVM images: the node makes those, and they are not this module's to destroy. Before a destroy, retire the deployment's browser goldens, or delete the `billet-*` MicroVM images the node made. Then delete the CloudWatch log groups named `/aws/lambda-microvms/billet-*` that carry this deployment's `sh.billet.owner` tag: a failed build's is always left, and an image deleted by hand leaves its own. The connector's network interfaces outlive its delete by about 40 s (measured); the subnets and the sessions' group are deleted after them, the operator's grant kept until then, which the provider's retries on the subnets' delete wait out (inferred, not measured).

## Outputs

With `scale_to_zero`, `waker_url` is where a client wakes the host, `waker_function_arn` the function an `AWS_IAM` caller's policy names, and `waker_log_group` where each call is logged; all three are null without it.

`billet_config` is `node.provider: lambda-microvm` and the `node.lambda_microvm` block, `server.jobs: false`, the `server.browsers.contexts` block, the `backup` block and the `release` block pinned to `billet_version`, to merge into the host's `billet.yaml`; the rest (the node's name and budgets, the gateway's socket and account, the `linux/amd64` billet's path) is the operator's. `gateway_converge_inventory` is the `browser_gateway` role's inventory for the gateway's instance, null where the gateway is on the host ([A gateway of its own](#a-gateway-of-its-own)). `converge_inventory` is all of it for the host role: the connection by SSM (`ansible_connection`, `ansible_aws_ssm_instance_id`, `ansible_aws_ssm_region`, only where `session_manager` grants it), `billet_version`, the state volume, the gateway's configuration and this host's own addresses, and the whole `billet.yaml` the module can write, with the node's name and budgets from `node_name`, `max_vcpu` and `max_memory` and the licences `image_components_accepted` names. It holds no secret, since Terraform prints outputs; the converge module's transfer bucket and the control plane's edge are yours to merge over it. With a ledger, `ledger_endpoint`, `ledger_master_secret_arn` and `ledger_dsn_parameter_arn` say where it is, the credential its login is made with, and the parameter `converge-aws-ssm`'s `readable_parameters` names. The other outputs name each resource.
