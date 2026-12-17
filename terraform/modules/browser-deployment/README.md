# terraform-aws-billet browser-deployment

The AWS infrastructure for a billet deployment that runs applications' browser sessions and nothing else (#2201): its sessions in Lambda MicroVMs ([ADR-057](../../../docs/reference/decisions/adr-057-managed-browser-backend.md)), its node and browser gateway on one host, and in the beta shape its control plane there too, with `server.jobs: false` ([Browser sessions on Lambda MicroVMs](../../../docs/deploying/aws-lambda-microvm.md)).

## It shares nothing with any other deployment

A browser-only deployment shares nothing with any other billet deployment: no host, ledger, sealing key, KMS key, network route, GitHub App, credential or operator access. So this module takes no input that could name another deployment's resources (a key, a VPC, a role, a bucket): it creates its own of each, and its grants scope by the owner tag's presence, which is sound because it is the one billet deployment in its account. Put each deployment (development, beta, production) in an account of its own.

## Usage

Pin the module to the billet release the deployment runs, the same version `billet_version` names (on main the source names `main`; a release's copy of this file names its tag):

```hcl
module "browsers" {
  source = "github.com/billet-dev/billet//terraform/modules/browser-deployment?ref=v0.81.0"

  name           = "browsers-prod"
  billet_version = "v0.80.0"
}
```

## What it creates

- **The sessions' VPC**, its DNS support and hostnames off, since a security group does not govern the VPC's resolver, and DHCP options naming public resolvers for the host: two private subnets in two zones for the connector, with no route out, and a public subnet with an internet gateway for the host. The zones are standard zones, the host's the first that sells its type, sorted, and kept once applied; name them in `availability_zones` where Lambda's connector does not support the default pick (unmeasured outside us-west-2).
- **The sessions' security group**, whose one rule lets out TCP to the gateway's address and port; the host's group, admitting the gateway's port from the connector's subnets, and the edge's only from `edge_ingress_cidrs`, which opens nothing by default (no SSH).
- **The egress connector** (`aws_lambdacore_network_connector`) over those subnets and that group, and its operator role, trusted by `lambda.amazonaws.com` (measured) and `network-connectors.lambda.amazonaws.com` (the provider's documentation), with no condition, until a run says which Lambda assumes it as.
- **Four principals.** Three hold what `billet init iam` prints for them, held equal to the generator by `internal/tfpolicy`'s `TestTerraformBrowserDeploymentPolicyMatchesGenerator`:
  - the host's role (the node's grant, and the control plane's for its contexts bucket and sealing key);
  - the image builder the node assumes;
  - the build role Lambda builds an image as.

  The fourth, the connector's operator, holds the EC2 interface actions written out in `connector.tf`, which the generator does not make.
- **Two buckets**, private, TLS-only and encrypted: the code artifacts a golden's image is built from, and the browser contexts' bucket, versioned with its superseded versions expired as `billet check`'s retention check asks.
- **A KMS key** for the control plane's sealing key.
- **The host**: an Ubuntu 24.04 instance at a fixed private address, IMDSv2 alone, its root encrypted, and its Elastic IP, the deployment's fixed egress address. An operator reaches it through SSM Session Manager (`session_manager`), never SSH.
- **The host's state volume**, encrypted and attached as `/dev/sdf`, kept when the host is replaced (a detach stops the host first, through its own shutdown; see [Replacing the host](#replacing-the-host)): billet's state directory, and in the beta shape its SQLite ledger and identity, on which every sealed context's keys depend. It carries no `prevent_destroy`, so a throwaway deployment is destroyed whole: see [Every plan is read by hand](#every-plan-is-read-by-hand) and [Backups](#backups).

## It upgrades only when its operator's pin moves

A deployment from this module never upgrades itself. `billet_version` is the release its operator's repository pins, and `billet_config` renders it as `release.version` with `release.automatic: false` and no channel, so its control plane starts no rollout (`internal/app`'s `TestAPinnedPlaneWithoutJobsStartsNoRolloutOfItsOwn`), its host's upgrade timer does nothing (`internal/ops/host`'s `TestAPinnedPlaneWithoutJobsHoldsItsUpgradeTimer`), and its image refresh leaves guest images to the operator. On a release without #2222, billet's package enables `billet-upgrade.timer` and `billet-images-refresh.timer` at every install and `billet local up` enables `billet-upgrade.timer` (on this host it leaves the image refresh alone), so the host's setup disables both after each (`systemctl disable --now billet-upgrade.timer billet-images-refresh.timer`). From the release that carries #2222, the package leaves both off and `local up` leaves the upgrade timer off under `automatic: false`, and `billet check` says so of the upgrade timer. An upgrade is the operator moving the pin and applying it: their own apply, or a converge through `converge-aws-ssm` under the account's deploy role.

## Reaching the edge

The control plane's edge (the applications' API, sign-in and live view) is closed by default: the host admits the gateway's port from the sessions' subnets and nothing else. Name the addresses that may reach it in `edge_ingress_cidrs` (on `edge_port`), or reach it through a tunnel or Session Manager's port forwarding. A gateway on the control plane's own host presents no egress probe ([Browser gateway](../../../docs/deploying/browser-gateway.md)), so `server.browsers.egress_probe` is not available in this shape.

## After the apply

- Format the state volume only while it holds no filesystem, since after a host replacement it holds the ledger, and mount it as billet's state directory; install billet. Both are the host's converge's, not Terraform's. A Nitro host names the volume `/dev/disk/by-id/nvme-Amazon_Elastic_Block_Store_<state_volume_id without its dash>`, not `/dev/sdf`.
- Write the gateway's `/etc/billet-gateway/gateway.yaml` (its `listen` the `gateway_address` output, `deny` naming the `egress_address`; [Browser gateway](../../../docs/deploying/browser-gateway.md)) and start it: `systemctl enable --now billet-gateway.socket billet-gateway.service`. `billet local up`'s preflight asks the gateway, so it comes first.
- Merge `billet_config` into the host's `billet.yaml`, and start billet (`billet local up`).
- Then make the control plane's sealing key in the module's KMS key, which billet refuses before the deployment is commissioned: `billet sealing key init --kms <sealing_kms_key_arn> --config /etc/billet/billet.yaml`, the ARN being the module's `sealing_kms_key_arn` output, which your root re-exports to read it with `terraform output`.

## Every plan is read by hand

Terraform's `prevent_destroy` cannot depend on a variable, so the module sets none: a development deployment must be destroyable whole. For a deployment whose ledger matters, the gate is the plan, read before every apply. Save it and refuse it if it deletes or replaces any volume, volume attachment, instance or KMS key of this module, whatever its name and wherever a `moved` block takes it (`MOD` is the module's address in your root, such as `module.browsers`, and the check refuses to run without it):

```bash
set -o pipefail
rm -f plan
terraform plan -out plan && terraform show -json plan | jq -e --arg mod "${MOD:?set MOD to the module's address, such as module.browsers}" '
  def protected: test("^(aws_ebs_volume|aws_volume_attachment|aws_instance|aws_kms_key)[.]");
  def ours: (.mode == "managed") and (
    (.module_address == $mod and (.type + "." | protected))
    or ((.previous_address // "") | startswith($mod + ".") and (ltrimstr($mod + ".") | protected)));
  def replaced: (.change.actions | index("delete")) or ((.change.actions | index("create")) and (.change.actions | index("forget")));
  [.resource_changes[] | select(ours)] as $ours
  | ($ours | length > 0) and ([$ours[] | select(replaced)] | length == 0)'
```

A non-zero exit is a plan to read again, never to apply: it deletes or replaces one of these, `MOD` names no module holding them (a typo, or a missing index), or the plan or its rendering failed, which `pipefail` and the removed old plan keep from passing as nothing. A plan that touches none of them passes, whatever it does elsewhere. A change to `billet_version` alone re-renders `billet_config` and replaces nothing.

## Backups

`billet-backup.timer` runs `billet local backup` daily into `/var/lib/billet/backups`. The package installs the timer disabled and `billet local up` enables it, saying so if it cannot; `billet check` says whether it is enabled and how old the newest archive directory is, which is advice: an interrupted backup leaves a directory without its manifest. Where the state volume is mounted at `/var/lib/billet`, the archives are on it, so losing the volume loses them too; where it is mounted at `server.state_dir` alone, they are on the root disk, which a host replacement deletes. Either way, copy the newest archive off the host before any replacement, and verify the copy on a host that holds no deployment with `billet local restore --config <copy>/config/billet.yaml --from <copy> --dry-run`, since a restore reads its configuration before it opens the archive. billet uploads each archive to S3 when `backup.s3` names a bucket, but the module makes no bucket for it and grants the host nothing there yet ([#2237](https://github.com/billet-dev/billet/issues/2237)). Until it does, copy the archive off the host yourself, or take snapshots of the volume (`state_volume_id`) by a policy of your own. The sealing key lives in KMS and outlives the volume; the ledger's data keys wrapped under it do not.

## Replacing the host

An apply that replaces the host, and a destroy, stop the host before the state volume is detached, so the ledger is never pulled from under a running billet. Before one:

1. Cordon the host, so no new session is placed on it: `billet drain --node <name>`. A drain never ends a browser session, and says which still run.
2. Have their applications release the sessions still running (`POST /api/v1/browser/sessions/<id>/release`), or let their timeouts end them. A session's grant pins the gateway's key, which lives under `/var/lib/billet-gateway`, off the state volume, so the new host's gateway has another and a session that outlives the replacement never reaches its sites again.
3. Apply. The provider waits for the stop on a bound of its own; a stop that outlasts it fails the apply, which is safe to run again once the host has stopped.
4. Once the new host's converge has mounted the kept volume and its node has registered again under the same name, place sessions on it again: `billet resume --node <name>`. The cordon is in the ledger, on that volume.

Never replace the state volume itself: a new one is empty, and the ledger, identity and every sealed context's keys are lost unless restored from a backup (`billet local backup` before, `billet local restore` after). Replacing the attachment alone leaves the host stopped: start it again.

## What it does not

Install or converge billet on the host (ADR-004 keeps that out of Terraform), mint the deployment's identity, make a PostgreSQL ledger (the beta shape's is SQLite on the state volume; a deployment with two controllers uses the `billet` module's `state-rds-postgres`), or make a golden's MicroVM images: the node makes those, and they are not this module's to destroy. Before a destroy, retire the deployment's browser goldens, or delete the `billet-*` MicroVM images the node made. The connector's network interfaces outlive its delete by about 40 s (measured); the subnets and the sessions' group are deleted after them, the operator's grant kept until then, which the provider's retries on the subnets' delete wait out (inferred, not measured).

## Outputs

`billet_config` is `node.provider: lambda-microvm` and the `node.lambda_microvm` block, `server.jobs: false`, the `server.browsers.contexts` block and the `release` block pinned to `billet_version`, to merge into the host's `billet.yaml`; the rest (the node's name and budgets, the gateway's socket and account, the `linux/amd64` billet's path) is the operator's. The other outputs name each resource.
