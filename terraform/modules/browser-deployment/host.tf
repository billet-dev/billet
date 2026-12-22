# THE HOST: the lambda-microvm node and its browser gateway, and in the beta shape the control plane,
# on one instance in the sessions' VPC. Installing and converging billet on it is not Terraform's
# (ADR-004): this makes the machine, its address, its role and its resolvers, and nothing of billet's.
data "aws_ssm_parameter" "ubuntu" {
  name = "/aws/service/canonical/ubuntu/server/24.04/stable/current/${var.host_architecture}/hvm/ebs-gp3/ami-id"
}

resource "aws_instance" "host" {
  ami                    = data.aws_ssm_parameter.ubuntu.insecure_value
  instance_type          = var.host_instance_type
  subnet_id              = aws_subnet.host.id
  private_ip             = local.host_ip
  vpc_security_group_ids = [aws_security_group.host.id]
  iam_instance_profile   = aws_iam_instance_profile.host.name

  metadata_options {
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
    http_endpoint               = "enabled"
  }

  # THE ROOT CARRIES THE DEPLOYMENT'S TAGS: it holds the node's state and the local backup archives,
  # so whoever reads the account by tag sees it is this deployment's. Its own tags, never
  # volume_tags, which would fight the state volume's attachment over that volume's tags.
  root_block_device {
    volume_type           = "gp3"
    volume_size           = var.host_root_gib
    encrypted             = true
    delete_on_termination = true

    tags = merge(local.tags, { Name = "${var.name}-root" })
  }

  tags = merge(local.tags, local.converge_tag, { Name = "${var.name}-host" })

  depends_on = [aws_vpc_dhcp_options_association.this, aws_route.host_internet]

  lifecycle {
    # A NEWER UBUNTU IMAGE REPLACES NO RUNNING HOST: the operator replaces it, drained, when they
    # choose.
    ignore_changes = [ami]

    # THE ZONE THE SUBNET KEPT must sell the host's type, not only the zone the module would pick
    # now: a type changed after the first apply is refused at the plan, not by RunInstances.
    precondition {
      condition = contains(local.host_zones, aws_subnet.host.availability_zone)
      error_message = (length(local.host_zones) == 0 ? "No standard zone in this region offers ${var.host_instance_type}." :
      "The host's subnet is in ${aws_subnet.host.availability_zone}, which does not offer ${var.host_instance_type}. Zones that do: ${join(", ", local.host_zones)}.")
    }
  }
}

# THE HOST'S STATE, kept when the host is replaced: billet's state directory and, in the beta shape,
# its ledger and identity, which every sealed context's keys depend on. Not delete_on_termination and
# not the root, so replacing the host is a reattachment, never a loss. No prevent_destroy, so a
# throwaway deployment can be destroyed whole; a destroy of a real one loses its ledger, which its
# backups (`billet local backup`) are for. Encrypted under EBS's own key, as the root is: what
# billet seals on it is sealed under the module's KMS key already, and a key of its own would be
# one more grant the host needs to boot.
#trivy:ignore:AVD-AWS-0027
resource "aws_ebs_volume" "state" {
  availability_zone = aws_subnet.host.availability_zone
  size              = var.state_gib
  type              = "gp3"
  encrypted         = true

  tags = merge(local.tags, { Name = "${var.name}-state" })

  lifecycle {
    ignore_changes = [availability_zone]
  }
}

# A DETACH STOPS THE HOST FIRST: a replacement or a destroy detaches the volume before the instance
# goes, and a detach under a mounted ledger either sticks busy or pulls the disk from under SQLite's
# writes. The stop is the host's own shutdown, which waits on billet's units, and the provider waits
# for it on a fixed bound of its own, which no timeout here changes: a stop that outlasts it fails
# the apply, which is safe to run again once the host has stopped. So the host is cordoned and its
# sessions released before any apply that replaces it or its volume, and before a destroy (the
# README's steps). Replacing the attachment alone leaves the host stopped, to be started again.
resource "aws_volume_attachment" "state" {
  device_name                    = "/dev/sdf"
  volume_id                      = aws_ebs_volume.state.id
  instance_id                    = aws_instance.host.id
  stop_instance_before_detaching = true
}

# THE DEPLOYMENT'S FIXED EGRESS ADDRESS: every session's traffic leaves through the gateway, from this.
# On the host while the gateway is, and the gateway instance's once it has one (#2200), keeping its
# address across the move: its name is the host's for what it was.
resource "aws_eip" "host" {
  domain = "vpc"

  tags = merge(local.tags, { Name = var.name })

  depends_on = [aws_internet_gateway.this]
}

resource "aws_eip_association" "host" {
  allocation_id = aws_eip.host.id
  instance_id   = var.gateway_instance ? aws_instance.gateway[0].id : aws_instance.host.id

  # THE HOST HAS ITS OWN ADDRESS BEFORE THIS ONE MOVES to the gateway: the README's move associates
  # it first, by itself, which takes this one off the host as it goes on.
  depends_on = [aws_route.host_internet, aws_eip_association.host_own]
}

# THE HOST'S OWN ADDRESS, where the gateway holds the deployment's: its subnet gives no public
# address and has no NAT, so without one it would reach neither AWS's APIs nor SSM (#2200).
resource "aws_eip" "host_own" {
  count  = var.gateway_instance ? 1 : 0
  domain = "vpc"

  tags = merge(local.tags, { Name = "${var.name}-host" })

  depends_on = [aws_internet_gateway.this]
}

resource "aws_eip_association" "host_own" {
  count         = var.gateway_instance ? 1 : 0
  allocation_id = aws_eip.host_own[0].id
  instance_id   = aws_instance.host.id

  depends_on = [aws_route.host_internet]
}

locals {
  # THE HOST'S PUBLIC ADDRESS: the deployment's egress address while it is the gateway, else its own.
  host_public_ip = var.gateway_instance ? aws_eip.host_own[0].public_ip : aws_eip.host.public_ip
}
