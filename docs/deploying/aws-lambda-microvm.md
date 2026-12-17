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
| The node's | the instance it runs on (`ec2.amazonaws.com`) | `billet init iam`: runs, reaches and ends only MicroVMs of this deployment's own `billet-*` images, reads any `billet-*` image, passes the deployment's connector (its versions too) and Lambda's ingress connector, reads the connector and its network, assumes the image builder, puts and reads the code artifacts under `billet-microvm-images/`, and deletes its goldens' images; it is denied Lambda's `INTERNET_EGRESS` connector, in every region |
| The image builder (`build.builder_role`) | the node's role, by its ARN alone | `billet init iam --image-builder-role`: creates and tags an image under this deployment's owner tag, passes `INTERNET_EGRESS` for the image's build, passes the build role to Lambda, and runs nothing |
| The build role (`build.role`) | `lambda.amazonaws.com` | `billet init iam --build-role`: reads the code artifacts and nothing else |
| The connector's operator | `lambda.amazonaws.com` | the network-interface actions above |

The node's grant takes `--account`, the account its images live in, and scopes everything by the deployment's id (`--deployment`, the state directory's by default), so mint the deployment's identity first; `--account-wide` scopes by the owner tag's presence instead, which is safe only for one deployment an account. And an S3 bucket for the code artifacts, which the node writes under `billet-microvm-images/` and never overwrites.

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

## 5. A golden, then a session

Build the browser golden as on any node: `billet workspaces goldens build --browser --image IMAGE --vcpu N --memory SIZE`, with an image `server.browsers.golden_images` names. On this backend `--image` is the golden's name in the ledger and selects nothing, and `--vcpu` and `--memory` count against the node's `max_vcpu` and `max_memory` without sizing a MicroVM: the node builds its image from its own `build` block, every session's MicroVM at a 1 GB baseline. It creates the image as the image builder, records the build before it asks anything, and publishes the golden once the image is built. Sessions then start from it as on any node.

A session's way out is proved at its start: the agent in its MicroVM proves the engine's account can reach its forwarder, and the node registers the session at the gateway only once the session's fork is proved and its forwarder holds its grant. What the session's guest says of itself is kept on its bridge's log stream, since a session's MicroVM writes nothing anywhere else a node can read; only billet's real test reads it yet (`lambdamicrovm.Provider.GuestLog`), and no command or API answers it.

## What was measured

The whole path ran against AWS on 2026-12-13 (`TestRealLambdaMicroVMRunsASessionHeldToItsHosts`, [the record](../reference/records/managed-browser-backends.md)): a golden built as the image builder, a session in a MicroVM loading its listed host through the gateway, an unlisted host refused there, and the session released on AWS's `TERMINATED`. Run it against your own account to accept a deployment: it skips without its environment and says what it needs, and it builds an image and runs MicroVMs, which costs money.
