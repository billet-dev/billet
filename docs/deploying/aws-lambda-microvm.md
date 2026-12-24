# Browser sessions on Lambda MicroVMs

A deployment with no KVM host runs its applications' browser sessions in AWS Lambda MicroVMs ([ADR-057](../reference/decisions/adr-057-managed-browser-backend.md)): one MicroVM a session, started from a browser golden built as a Lambda MicroVM image, reached by its node through the MicroVM's endpoint, and leaving only through the deployment's [browser gateway](browser-gateway.md). The API, contexts, events and live view an application uses are the ones [Browser sessions](../operating/browsers.md) and [Applications](../operating/applications.md) describe, whichever backend runs a session. Nothing runs while no session does.

A node of this kind (`provider: lambda-microvm`) runs browser sessions and nothing else: no tier names it, since it runs no job.

**A session reaches nothing but the gateway**, its image built on Lambda's own egress or not: probed from a session's MicroVM on 2026-12-13, TCP to public addresses and DNS to public resolvers, AWS's and the VPC's got no answer, and the gateway's port did ([the record](../reference/records/managed-browser-backends.md)).

## The shapes, and what they cost

| | Beta, the smallest | Production |
|---|---|---|
| Control plane | on the one host | where it runs today |
| Node and gateway | on the one host, the gateway a unit of its own (below) | together on a small instance in the sessions' VPC, holding the Elastic IP, or the gateway on an instance of its own, its nodes reaching it over TLS ([Nodes on other hosts](browser-gateway.md#nodes-on-other-hosts)) |
| Host | one `t4g.small` with an Elastic IP: about $16 a month, before its root volume | the node's and gateway's small instance and its Elastic IP, beside what runs today |
| A session | at its MicroVM's 1 GB baseline while it runs, every session's: $0.0743 an hour, x86, before use above the baseline | the same |

Prices are us-west-2's on-demand prices, read 2026-12-05 ([the record](../reference/records/managed-browser-backends.md#cost)). 1 GB was the smallest baseline that loaded a script-heavy retail page in under ten seconds, where 0.5 GB took 14 to 18 s (measured); with no warm spare, the first session after an hour of nothing took 11.55 s to CDP and the next 5.77 s (measured at 2 GB). A run lives at most Lambda's eight hours, which a session's lifetime, start and save bounds are held within before it is placed on such a node, so `server.browsers`' `max_lifetime` belongs below its 24-hour default.

## Before you start

- **An AWS account and a region with Lambda MicroVMs.** Every measurement billet relies on was made in us-west-2.
- **Google Chrome accepted.** A golden's image installs Chrome only where `google-chrome` is accepted, by the node's own `images.accept` or its control plane's; billet publishes no image carrying it.
- **`server.browsers` on the control plane**, with `golden_images` naming the image a browser golden is recorded with ([the configuration reference](../reference/configuration.md)); a lambda-microvm node builds the MicroVM image itself, from its `node.lambda_microvm.build` block.

## Terraform

`terraform/modules/browser-deployment` creates everything sections 1 to 3 describe in one account of the deployment's own, and the host of section 4, which an operator reaches through SSM Session Manager: its `billet_config` output is the `node.lambda_microvm` and `server.browsers.contexts` blocks its resources fill, and a `release` block pinned to its `billet_version` input with `automatic: false`, so the deployment upgrades only when its operator's pin moves ([its README](https://github.com/billet-dev/billet/tree/main/terraform/modules/browser-deployment)). It shares nothing with any other deployment: it takes no key, VPC, role or bucket of another's. The steps below say what it makes, for a deployment that builds them by hand.

## 1. The sessions' network

A session's MicroVM reaches a VPC through an egress connector, and the VPC must give it no way out but the gateway:

- **A VPC with DNS support turned off.** A security group does not govern the VPC's resolver, which answered names for a session behind a gateway-only group (measured), so the node refuses a connector whose VPC has DNS support on. Anything else in the VPC resolves through resolvers it names itself.
- **Subnets for the connector**, in the one VPC: the measurements used two, in different availability zones.
- **A security group for the sessions** whose only egress rule is TCP to the gateway's own address (a `/32`) and port: remove the default rule that lets everything out. The node refuses a connector whose groups, taken together, allow anything else, or name another group or a prefix list.
- **The gateway's host** in a public subnet with the deployment's Elastic IP, its group admitting the gateway's port from the sessions' subnets. The VPC answers no name, so the host's own resolver must name public resolvers (the node calls AWS's APIs by name), and so must the gateway's `resolvers`. [Configure the gateway](browser-gateway.md) there, denying it the host's own addresses.

## 2. The egress connector

Create a Lambda VPC egress connector over the subnets and the sessions' group, for MicroVMs, with an operator role Lambda assumes (trusting `lambda.amazonaws.com`) to make its network interfaces. The measurements' operator role (2026-12-12 and 13), whose connector made its interfaces and carried sessions, held `ec2:CreateNetworkInterface`, `DeleteNetworkInterface`, `DescribeNetworkInterfaces`, `DescribeSubnets`, `DescribeSecurityGroups`, `DescribeVpcs`, `AssignPrivateIpAddresses`, `UnassignPrivateIpAddresses`, `CreateTags` and `CreateNetworkInterfacePermission`; billet generates no grant for it. Its interfaces are type `lambda` and are listed by their ids alone, never by a filter on the VPC or the subnets, and go about 40 s after the connector is deleted (measured), so the subnets and the group are deleted after that.

**It is `PENDING` for a while after its create** (still so two minutes after, measured 2026-12-13). The node proves the connector when it registers (`ACTIVE`, its subnets in one VPC, the VPC's DNS off, the groups' egress the gateway's alone) and again before every session, so a node that registered while it was `PENDING` runs no session until it registers again, which it does after its next sweep finds the connector proved (every five minutes); restarting the node does it at once. Each run names the connector's version the node proved.

## 3. The roles and the artifact bucket

Four principals, each with exactly what `billet init iam` prints for the node's configuration ([the CLI reference](../reference/cli.md)):

| Role | Trusted by | Its grant |
|---|---|---|
| The node's | the instance it runs on (`ec2.amazonaws.com`) | `billet init iam`: runs, reaches and ends only MicroVMs of this deployment's own `billet-*` images, reads any `billet-*` image, passes the deployment's connector (its versions too) and Lambda's ingress connector, reads the connector and its network, assumes the image builder, puts and reads the code artifacts under `billet-microvm-images/`, deletes its goldens' images, and makes, reads and deletes those images' log groups; it is denied Lambda's `INTERNET_EGRESS` connector, in every region |
| The image builder (`build.builder_role`) | the node's role, by its ARN alone | `billet init iam --image-builder-role`: creates and tags an image under this deployment's owner tag, passes `INTERNET_EGRESS` for the image's build, passes the build role to Lambda, and runs nothing |
| The build role (`build.role`) | `lambda.amazonaws.com` | `billet init iam --build-role`: reads the code artifacts, writes its images' logs to log groups tagged as this deployment's, and nothing else |
| The connector's operator | `lambda.amazonaws.com` | the network-interface actions above |

The node's and the build role's grants take `--account`, the account the images live in, and scope everything by the deployment's id (`--deployment`, else the config's `server.deployment_id`, else the state directory's), so name or mint the deployment's identity first, as the browser deployment module does before billet first starts ([#2367](https://github.com/billet-dev/billet/issues/2367)); `--account-wide` scopes by the owner tag's presence instead, which is safe only for one deployment an account. And an S3 bucket for the code artifacts, which the node writes under `billet-microvm-images/` and never overwrites.

An image's build needs the internet, which a build through the deployment's connector does not have (a build naming it failed with no log, measured 2026-12-12), and the node's grant refuses Lambda's own egress: so the node assumes the image builder for the create alone. A session's run from an image built that way names the deployment's connector and is not asked to pass `INTERNET_EGRESS` (measured 2026-12-13).

## 4. The node

```yaml
node:
  name: browsers-1
  server_addr: 127.0.0.1:7717   # the control plane, on this host in the beta shape
  provider: lambda-microvm
  state_dir: /var/lib/billet/node
  max_vcpu: 16          # its share of the account's MicroVM quota
  max_memory: 32GiB
  lambda_microvm:
    region: us-west-2
    egress_connector: arn:aws:lambda:us-west-2:<account>:network-connector:<id>
    gateway:
      address: 10.0.1.5:3128     # this host's own private address
      control_socket: /run/billet-gateway/control.sock
      account: billet-gateway
    build:
      base_image: arn:aws:lambda:us-west-2:aws:microvm-image:al2023-1   # the base the measurements built on
      role: arn:aws:iam::<account>:role/<build role>
      builder_role: arn:aws:iam::<account>:role/<image builder>
      artifact_bucket: <bucket>
      billet: /opt/billet/linux-amd64/billet   # a linux/amd64 billet you put there
```

`gateway.address` is the gateway's own IP literal and port, which a session's forwarder dials; a node on the gateway's host reaches it by its control socket, and one on another host by `gateway.control` in place of `control_socket` and `account` ([Nodes on other hosts](browser-gateway.md#nodes-on-other-hosts)). `build.billet` is the `linux/amd64` billet of the same release, which the package does not install: fetch it from the release and put it where this names, whatever the node's own machine is (a `t4g` is arm64), since the image is x86_64. Every key is in [the configuration reference](../reference/configuration.md).

`billet check` on the node's host then proves what a session and a golden need, each on a `microvm` line: the `linux/amd64` billet, the gateway's answer on its control socket (or, for a gateway on another host, its answer at its control address under the key the node pins, with the refusals proved against the public addresses its own file names) and its own refusals (the metadata service, loopback, this host's addresses, billet's state, each proved unreached from inside its unit, and counted by whether the unit is what holds it), the connector by the provider's own proof, and the image builder assumed, nothing created. It fails while any of them is not proved, since a session needs each.

## Converging the host with Ansible

The collection's `host` role converges the module's host and moves it when its pin moves ([#2238](https://github.com/billet-dev/billet/issues/2238)): it installs the pinned billet and the same release's `linux/amd64` billet for the image, renders the gateway, mounts the state volume under both roles' state, and keeps the update timers off, since the module writes `release.automatic: false`. `terraform/modules/converge-aws-ssm` reaches it over SSM with no inbound port: give the module's host the tag `sh.billet.converge` with that module's `name` as its value, through this module's `tags` input, since the converge role may start a session only on an instance carrying it.

| Inventory variable | What it is |
|---|---|
| `ansible_aws_ssm_instance_id` | the module's `host_instance_id` output |
| `billet_version` | the module's `billet_version` input, so the image's billet and the host's are one release |
| `billet_config` | the module's `billet_config` output, which is YAML text (`terraform output -raw billet_config`, read with `from_yaml`), merged recursively (`combine(..., recursive=true)`) with this host's own parts (below) |
| `billet_firecracker_enabled`, `billet_ceph_enabled` | `false`: both default to true, for a Firecracker host, and a `lambda-microvm` node is refused beside either |
| `billet_ledger_volume_id` | the module's `state_volume_id` output: the role mounts it at `server.state_dir` (`/var/lib/billet/server`), fail closed, as on any control-plane host |
| `billet_gateway_config` | `gateway.yaml` as a mapping: `listen` the module's `gateway_address`, `state_dir: /var/lib/billet-gateway`, `control_socket: /run/billet-gateway/control.sock`, `node_uid: 0`, `resolvers`, and `deny` naming the deployment's own public addresses, this host's Elastic IP among them (the module's `egress_address`, as a prefix: `<egress_address>/32`) |
| `billet_gateway_host_addresses` | this host's own addresses as prefixes, a list (its private address and its Elastic IP, `<egress_address>/32`), which the role denies the gateway by IP in a drop-in |
| `billet_lambda_microvm_billet_src` | empty: the image's billet comes from the release `billet_version` names; set it to a local file only for a host converged from `billet_binary_src` |

This host's own parts of `billet_config`, which the module cannot know:

```yaml
server:
  listen: 127.0.0.1:7717
  state_dir: /var/lib/billet/server
  max_vcpu: 16
  max_memory: 32GiB
  jobs: false
  browsers:
    golden_images: [browsers]
node:
  name: browsers-1
  server_addr: 127.0.0.1:7717
  state_dir: /var/lib/billet/node
  lock_dir: /run/billet/locks
  max_vcpu: 16
  max_memory: 32GiB
  lambda_microvm:
    gateway:
      address: <gateway_address>
      control_socket: /run/billet-gateway/control.sock
      account: billet-gateway
    build:
      billet: /opt/billet/linux-amd64/billet
images:
  accept: [google-chrome]
```

To let applications keep their contexts signed in between sessions ([Keeping contexts signed in](../operating/browsers.md#keeping-contexts-signed-in)), add `keep_alive` under `server.browsers.contexts` as well. The recursive merge keeps the module's `store` beside it:

```yaml
server:
  browsers:
    contexts:
      keep_alive: {}
```

The role refuses a `lambda-microvm` node before it changes the host's configuration or any of billet's services (its preparation records the service account and the converge guard's hold first) when `node.lock_dir` is not `/run/billet/locks` (the node's unit makes root's home read-only and may write only that lock directory, and a node with none never starts), when the gateway's control socket or account is not the packaged one, when `build.billet` is not a clean path under `/opt/billet` (so it can never be the host's own billet), when `billet_gateway_config`'s `listen` is not the node's `gateway.address` or its `state_dir`, `node_uid` or `resolvers` are not the packaged gateway's, when the host's addresses are not a list of prefixes, or when there is no release or local file to take the image's billet from. The inventory holds no secret: the sealing key's KMS ARN and an application's keys are the operator's, given to `billet sealing key init` and `billet applications` after the first converge.

A converge whose pin has not moved changes nothing. One that moves it fetches the new release's `linux/amd64` billet, verified against its checksums, which only a golden built afterwards carries, and replaces billet on the host through the role's upgrade transaction, which drains the node. It restarts the gateway onto the new binary, which ends every session's connections through it; the node registers each session again at the gateway's next start. What a drain does to a running browser session has not been measured: treat a pin change as one that may cut running sessions, and move it when none is wanted.

`billet check` on this host runs as root, since the gateway admits only `node_uid` on its control socket.

**The node's own state stays on the root disk.** `node.state_dir` (`/var/lib/billet/node`) holds each MicroVM run's record, from which the node settles a run after it restarts, and its acceptance record. A reboot keeps it. A host replacement does not, which is why the module's replacement procedure has every session released first, and the new node registers afresh. An unplanned loss of the instance with sessions running leaves their MicroVMs to run until their own lifetime ends, and their capacity held in the ledger until the operator settles it, as for any compute on a host that is gone ([Draining and stopping](../operating/draining-and-stopping.md)). Mounting the state volume above both state directories, so the record survives the host as the ledger does, needs a scenario on real systemd before the role does it ([#2249](https://github.com/billet-dev/billet/issues/2249)).

## 5. A golden, then a session

Build the browser golden as on any node: `billet workspaces goldens build --browser --image IMAGE --vcpu N --memory SIZE`, with an image `server.browsers.golden_images` names. On this backend `--image` is the golden's name in the ledger and selects nothing, and `--vcpu` and `--memory` count against the node's `max_vcpu` and `max_memory` without sizing a MicroVM: the node builds its image from its own `build` block, every session's MicroVM at a 1 GB baseline. It creates the image as the image builder, records the build before it asks anything, and publishes the golden once the image is built. Sessions then start from it as on any node.

A session's way out is proved at its start: the agent in its MicroVM proves the engine's account can reach its forwarder, and the node registers the session at the gateway only once the session's fork is proved and its forwarder holds its grant. What the session's guest says of itself is kept on its bridge's log stream, since a session's MicroVM writes nothing anywhere else a node can read; only billet's real test reads it yet (`lambdamicrovm.Provider.GuestLog`), and no command or API answers it.

### When an image does not build

The golden fails, and any golden already published keeps serving. Since AWS writes each build's log to CloudWatch, billet keeps the end of it: `billet workspaces goldens show <golden>` prints its last lines (at most 8 KiB) as the build's own report, not billet's words, with control characters replaced. billet withholds all of it when it holds one of three shapes: a GitHub token's prefix (`ghp_`, `gho_`, `ghu_`, `ghs_`, `ghr_`, `github_pat_`), an AWS access key id (`AKIA` or `ASIA` and sixteen more), or either end of a PEM private key. That is a net, not a guarantee: any other secret a build prints is shown. The reason is usually in the last few lines: the Dockerfile step that failed, or the agent's `refused a hook` line with `hook=validate`.

The likeliest causes:

- **The build could not reach the internet**, from which it installs Amazon Linux's packages and Google's Chrome. The image builder must be allowed to pass `INTERNET_EGRESS`, and Google's and Amazon's repositories must have answered.
- **The build role could not read the code artifact**, because its policy names another bucket or the bucket's key refuses it.
- **Chrome did not start in the image's validation**, which starts it once.
- **The image's Chrome does not refuse passkey requests** ([Passkeys in a session](../operating/browsers.md#passkeys-in-a-session)). Each build installs Google's current stable Chrome, so this can begin with no change of yours. Keep the golden you have, and report it.

**When the golden says its build's log could not be read**, one of these is why:

- **The node's role or the build role holds a policy from before billet read these logs** ([#2459](https://github.com/billet-dev/billet/issues/2459)). Images still build without the new statements. Attach what `billet init iam` and `billet init iam --build-role` print now, or apply the browser deployment module, and build the golden again. The node logs `could not make a golden image's log group` when its own policy is the old one.
- **AWS ended the build before it wrote anything** (measured 2026-12-12, for one through a network connector). Look at the image version's state and its `CreateMicrovmImage` event in CloudTrail.
- **What it said was withheld**, because it held one of the credential shapes billet knows (named above). The log group still holds it.
- **The image was deleted**, not failed.

billet makes each image's log group itself, `/aws/lambda-microvms/<image>`, tagged with the deployment's `sh.billet.owner`, before it asks for the image, and has its lines expire after seven days. The build role can write only to a group with that tag and can make none. When billet deletes a golden's image it deletes the image's group too, trying once. A failed build's group is always left, so its reason is never lost with it: its lines expire, and the empty group stays until you delete it, as does the group of an image you deleted yourself.

## What was measured

The whole path ran against AWS on 2026-12-13 (`TestRealLambdaMicroVMRunsASessionHeldToItsHosts`, [the record](../reference/records/managed-browser-backends.md)): a golden built as the image builder, a session in a MicroVM loading its listed host through the gateway, an unlisted host refused there, and the session released on AWS's `TERMINATED`. Run it against your own account to accept a deployment: it skips without its environment and says what it needs, and it builds an image and runs MicroVMs, which costs money.
