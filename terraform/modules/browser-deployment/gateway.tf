# THE GATEWAY ON AN INSTANCE OF ITS OWN (#2200, ADR-057's production shape), where gateway_instance
# asks for one: the deployment's one way out for its sessions, apart from the node that drives them,
# which reaches it over TLS at its control port. It holds the deployment's Elastic IP, its group
# admits the sessions' connector on the gateway's port and the host's group on the control port, and
# an operator reaches it through SSM Session Manager alone. Installing and converging billet on it is
# the browser_gateway role's (playbooks/browser_gateway.yml), never Terraform's (ADR-004).
resource "aws_security_group" "gateway" {
  count = var.gateway_instance ? 1 : 0

  name                   = "${var.name}-gateway"
  description            = "billet browser gateway: the sessions, and the control channel from the host"
  vpc_id                 = aws_vpc.this.id
  revoke_rules_on_delete = true

  tags = merge(local.tags, { Name = "${var.name}-gateway" })
}

resource "aws_vpc_security_group_ingress_rule" "gateway_sessions" {
  count = var.gateway_instance ? 2 : 0

  security_group_id = aws_security_group.gateway[0].id
  description       = "the browser gateway, from the sessions connector"
  ip_protocol       = "tcp"
  from_port         = var.gateway_port
  to_port           = var.gateway_port
  cidr_ipv4         = local.connector_subnet_cidr[count.index]
}

resource "aws_vpc_security_group_ingress_rule" "gateway_control" {
  count = var.gateway_instance ? 1 : 0

  security_group_id            = aws_security_group.gateway[0].id
  description                  = "the gateway control channel, from the host"
  ip_protocol                  = "tcp"
  from_port                    = var.gateway_control_port
  to_port                      = var.gateway_control_port
  referenced_security_group_id = aws_security_group.host.id
}

# WHAT THE GATEWAY REACHES: what the host reaches (network.tf), the sites its sessions reach among it,
# since their traffic leaves from here: TCP 443, 80 and egress_tcp_ports anywhere, DNS to the
# resolvers alone, and NTP.
#trivy:ignore:AVD-AWS-0104
resource "aws_vpc_security_group_egress_rule" "gateway_out_tcp" {
  for_each = var.gateway_instance ? toset([for p in local.host_out_tcp : tostring(p)]) : toset([])

  security_group_id = aws_security_group.gateway[0].id
  description       = "TCP ${each.value}: AWS APIs, SSM, and the sites sessions reach"
  ip_protocol       = "tcp"
  from_port         = tonumber(each.value)
  to_port           = tonumber(each.value)
  cidr_ipv4         = "0.0.0.0/0"
}

# AND THE HOST'S EDGE AT ITS OWN ELASTIC IP, where edge_port is not already let out everywhere: the
# gateway presents each session's egress probe there (ADR-062), as the host does its own.
resource "aws_vpc_security_group_egress_rule" "gateway_out_edge" {
  count = var.gateway_instance && !contains(local.host_out_tcp, var.edge_port) ? 1 : 0

  security_group_id = aws_security_group.gateway[0].id
  description       = "the control plane edge at the host Elastic IP"
  ip_protocol       = "tcp"
  from_port         = var.edge_port
  to_port           = var.edge_port
  cidr_ipv4         = "${local.host_public_ip}/32"
}

resource "aws_vpc_security_group_egress_rule" "gateway_out_dns" {
  for_each = var.gateway_instance ? { for pair in setproduct(toset(var.resolvers), ["udp", "tcp"]) : "${pair[1]}/${pair[0]}" => pair } : {}

  security_group_id = aws_security_group.gateway[0].id
  description       = "DNS to a resolver"
  ip_protocol       = each.value[1]
  from_port         = 53
  to_port           = 53
  cidr_ipv4         = "${each.value[0]}/32"
}

#trivy:ignore:AVD-AWS-0104
resource "aws_vpc_security_group_egress_rule" "gateway_out_ntp" {
  count = var.gateway_instance ? 1 : 0

  security_group_id = aws_security_group.gateway[0].id
  description       = "NTP"
  ip_protocol       = "udp"
  from_port         = 123
  to_port           = 123
  cidr_ipv4         = "0.0.0.0/0"
}

# AND THE HOST REACHES THE GATEWAY'S CONTROL CHANNEL, at its address alone.
resource "aws_vpc_security_group_egress_rule" "host_out_control" {
  count = var.gateway_instance ? 1 : 0

  security_group_id = aws_security_group.host.id
  description       = "the gateway control channel"
  ip_protocol       = "tcp"
  from_port         = var.gateway_control_port
  to_port           = var.gateway_control_port
  cidr_ipv4         = "${local.gateway_ip}/32"
}

# ITS ROLE GRANTS SESSION MANAGER AND NOTHING ELSE: the gateway resolves and dials for its sessions
# and calls none of AWS's APIs, so it holds none of the node's grants.
resource "aws_iam_role" "gateway" {
  count = var.gateway_instance ? 1 : 0

  name        = "${var.name}-gateway"
  description = "billet: the browser gateway, reached through Session Manager alone"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "ec2.${data.aws_partition.this.dns_suffix}" }
    }]
  })

  tags = local.tags
}

resource "aws_iam_role_policy_attachment" "gateway_session_manager" {
  count = var.gateway_instance && var.session_manager ? 1 : 0

  role       = aws_iam_role.gateway[0].name
  policy_arn = "arn:${data.aws_partition.this.partition}:iam::aws:policy/AmazonSSMManagedInstanceCore"
}

resource "aws_iam_instance_profile" "gateway" {
  count = var.gateway_instance ? 1 : 0

  name = "${var.name}-gateway"
  role = aws_iam_role.gateway[0].name

  tags = local.tags
}

# THE GATEWAY'S KEY IS MADE AT ITS FIRST START, on its root disk, and every session's grant pins it:
# an instance replaced makes a new one, which gateway_identity and the node's pin then name again.
resource "aws_instance" "gateway" {
  count = var.gateway_instance ? 1 : 0

  ami                    = data.aws_ssm_parameter.ubuntu.insecure_value
  instance_type          = local.gateway_type
  subnet_id              = aws_subnet.host.id
  private_ip             = local.gateway_ip
  vpc_security_group_ids = [aws_security_group.gateway[0].id]
  iam_instance_profile   = aws_iam_instance_profile.gateway[0].name

  metadata_options {
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
    http_endpoint               = "enabled"
  }

  root_block_device {
    volume_type           = "gp3"
    volume_size           = var.gateway_root_gib
    encrypted             = true
    delete_on_termination = true

    tags = merge(local.tags, { Name = "${var.name}-gateway-root" })
  }

  tags = merge(local.tags, local.converge_tag, { Name = "${var.name}-gateway" })

  depends_on = [aws_vpc_dhcp_options_association.this, aws_route.host_internet]

  lifecycle {
    ignore_changes = [ami]

    precondition {
      condition     = contains(local.gateway_zones, aws_subnet.host.availability_zone)
      error_message = "The host's subnet is in ${aws_subnet.host.availability_zone}, which does not offer ${local.gateway_type} for the gateway."
    }
  }
}

data "aws_ec2_instance_type_offerings" "gateway" {
  location_type = "availability-zone"

  filter {
    name   = "instance-type"
    values = [local.gateway_type]
  }
}

locals {
  # OF THE HOST'S ARCHITECTURE, whose Ubuntu image both instances boot.
  gateway_type  = coalesce(var.gateway_instance_type, var.host_architecture == "arm64" ? "t4g.small" : "t3.small")
  gateway_zones = data.aws_ec2_instance_type_offerings.gateway.locations
}
