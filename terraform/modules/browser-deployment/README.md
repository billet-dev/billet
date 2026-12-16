# terraform-aws-billet browser-deployment

The AWS infrastructure for a billet deployment that runs applications' browser sessions and nothing else (#2201): its sessions in Lambda MicroVMs ([ADR-057](../../../docs/reference/decisions/adr-057-managed-browser-backend.md)), its node and browser gateway on one host, and in the beta shape its control plane there too, with `server.jobs: false` ([Browser sessions on Lambda MicroVMs](../../../docs/deploying/aws-lambda-microvm.md)).

## It shares nothing with any other deployment

A browser-only deployment shares nothing with any other billet deployment: no host, ledger, sealing key, KMS key, network route, GitHub App, credential or operator access. So this module takes no input that could name another deployment's resources (a key, a VPC, a role, a bucket): it creates its own of each, and its grants scope by the owner tag's presence, which is sound because it is the one billet deployment in its account. Put each deployment (development, beta, production) in an account of its own.

## What it creates

- **The sessions' VPC**, its DNS support and hostnames off, since a security group does not govern the VPC's resolver: two private subnets in two zones for the connector, with no route out, and a public subnet with an internet gateway for the host.
- **The sessions' security group**, whose one rule lets out TCP to the gateway's address and port; the host's group, admitting the gateway's port from the connector's subnets and nothing else (no SSH).
- **The egress connector** (`aws_lambdacore_network_connector`) over those subnets and that group, and its operator role.
- **Four principals**, each with what `billet init iam` prints for them, held equal to the generator by `internal/tfpolicy`'s `TestTerraformBrowserDeploymentPolicyMatchesGenerator`:
  - the host's role (the node's grant, and the control plane's for its contexts bucket and sealing key);
  - the image builder the node assumes;
  - the build role Lambda builds an image as;
  - the connector's operator.
- **Two buckets**, private, TLS-only and encrypted: the code artifacts a golden's image is built from, and the browser contexts' bucket, versioned with its superseded versions expired as `billet check`'s retention check asks.
- **A KMS key** for the control plane's sealing key.
- **The host**: an Ubuntu 24.04 instance at a fixed private address, IMDSv2 alone, its root encrypted, naming public resolvers since the VPC answers none, and its Elastic IP, the deployment's fixed egress address. An operator reaches it through SSM Session Manager (`session_manager`), never SSH.

## What it does not

Install or converge billet on the host (ADR-004 keeps that out of Terraform), mint the deployment's identity, or make a golden's MicroVM images: the node makes those, and they are not this module's to destroy. Before a destroy, retire the deployment's browser goldens, or delete the `billet-*` MicroVM images the node made. A destroy waits on the connector's network interfaces, which outlive its delete by about 40 s (measured).

## Outputs

`billet_config` is the `node.lambda_microvm` and `server.browsers.contexts` blocks these resources fill, to merge into the host's `billet.yaml`; the rest (the node's name and budgets, the gateway's socket and account, the `linux/amd64` billet's path) is the operator's. The other outputs name each resource.
