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
  private_ip             = local.gateway_ip
  vpc_security_group_ids = [aws_security_group.host.id]
  iam_instance_profile   = aws_iam_instance_profile.host.name

  metadata_options {
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
    http_endpoint               = "enabled"
  }

  root_block_device {
    volume_type           = "gp3"
    volume_size           = var.host_root_gib
    encrypted             = true
    delete_on_termination = true
  }

  # THE VPC ANSWERS NO NAME, so the host names its resolvers itself before anything on it resolves
  # one: SSM's agent, the node calling AWS's APIs, the gateway resolving the sites sessions reach.
  user_data = <<-EOT
    #cloud-config
    write_files:
      - path: /etc/systemd/resolved.conf.d/billet.conf
        permissions: "0644"
        content: |
          [Resolve]
          DNS=${join(" ", var.resolvers)}
          Domains=~.
    runcmd:
      - [systemctl, restart, systemd-resolved]
      - [snap, restart, amazon-ssm-agent]
  EOT

  # A NEWER UBUNTU IMAGE REPLACES NO RUNNING HOST: the operator replaces it, drained, when they choose.
  lifecycle {
    ignore_changes = [ami, user_data]
  }

  tags = merge(local.tags, { Name = "${var.name}-host" })
}

# THE DEPLOYMENT'S FIXED EGRESS ADDRESS: every session's traffic leaves through the gateway, from this.
resource "aws_eip" "host" {
  domain = "vpc"

  tags = merge(local.tags, { Name = var.name })
}

resource "aws_eip_association" "host" {
  allocation_id = aws_eip.host.id
  instance_id   = aws_instance.host.id
}
