# THE ZONES ARE CHOSEN AS THE billet MODULE CHOOSES ITS OWN (its network.tf records each lesson as
# measured): standard zones alone, since a Local Zone's name sorts before a plain one's; the host's
# the first that sells its type, since a zone reporting available need not, and the connector's
# second any other; and sorted, so an answer in
# another order plans no replacement. Each subnet keeps the zone it was created in (ignore_changes),
# since moving the host's is a migration of its state volume, never an edit.
data "aws_ec2_instance_type_offerings" "host" {
  location_type = "availability-zone"

  filter {
    name   = "instance-type"
    values = [var.host_instance_type]
  }
}

# WHAT THE REGION'S STANDARD ZONES ARE, whatever state each is in now, so a named zone impaired
# during an incident does not refuse every plan; the pick above takes available zones alone.
data "aws_availability_zones" "standard" {
  all_availability_zones = true

  filter {
    name   = "zone-type"
    values = ["availability-zone"]
  }
}

data "aws_availability_zones" "usable" {
  state = "available"

  filter {
    name   = "zone-type"
    values = ["availability-zone"]
  }
}

locals {
  host_zones = sort(tolist(setintersection(
    toset(data.aws_ec2_instance_type_offerings.host.locations),
    toset(data.aws_availability_zones.usable.names),
  )))
  standard_zones = sort(data.aws_availability_zones.usable.names)
  region_zones   = data.aws_availability_zones.standard.names

  # EVERY INDEX IS GUARDED BY try(), since Terraform's && and || need not short-circuit: a type sold
  # nowhere is answered by the preconditions' words, never an invalid index.
  host_zone = try(local.host_zones[0], "")
  zones = (length(var.availability_zones) == 2 ? var.availability_zones :
  concat(local.host_zone == "" ? [] : [local.host_zone], [for z in local.standard_zones : z if z != local.host_zone]))

  # THREE /24s: the host's public subnet, then the connector's two.
  host_subnet_cidr      = cidrsubnet(var.vpc_cidr, 24 - tonumber(split("/", var.vpc_cidr)[1]), 0)
  connector_subnet_cidr = [for i in [1, 2] : cidrsubnet(var.vpc_cidr, 24 - tonumber(split("/", var.vpc_cidr)[1]), i)]

  # THE HOST'S ADDRESS AND THE GATEWAY'S ARE FIXED, so the sessions' one egress rule can name the
  # gateway before it exists, and a replaced host keeps its own. The gateway is on the host, .10,
  # unless gateway_instance gives it an instance of its own, at .11 (#2200): the host keeps .10,
  # since a host given another address is a host replaced.
  host_ip    = cidrhost(local.host_subnet_cidr, 10)
  gateway_ip = var.gateway_instance ? cidrhost(local.host_subnet_cidr, 11) : local.host_ip

  tags = merge(var.tags, { "billet:deployment" = var.name })
}

# THE VPC ANSWERS NO NAME. A security group does not govern the VPC's resolver, which answered a
# session behind a gateway-only group (measured), so the node refuses a connector whose VPC has DNS
# support on.
# No flow logs by default, a cost the beta shape does not want. The connector's subnets carry only
# sessions to the gateway, which logs why it refused a session's proxy request or tunnel, closes
# others (an unknown session, a malformed preamble, one past its bound) without a word, and keeps no
# log of what it admits; the host's subnet also carries
# its own traffic (AWS's APIs, SSM, its resolvers, the gateway's way out, an opened edge), which
# without flow logs is seen only on the host. An operator who wants them adds them to vpc_id.
#trivy:ignore:AVD-AWS-0178
resource "aws_vpc" "this" {
  cidr_block           = var.vpc_cidr
  enable_dns_support   = false
  enable_dns_hostnames = false

  tags = merge(local.tags, { Name = var.name })
}

# THE HOST'S RESOLVERS, FROM ITS FIRST BOOT: the VPC answers no name, so its DHCP options name
# public resolvers, which every instance in it is given before anything on it resolves one. This
# leaves the VPC's DNS support off, which the node proves. A change of resolvers replaces the set,
# and the new one is made and associated before the old is deleted: deleting it first puts the VPC
# on the default options, whose resolver the VPC does not answer.
resource "aws_vpc_dhcp_options" "this" {
  domain_name_servers = var.resolvers

  tags = merge(local.tags, { Name = var.name })

  lifecycle {
    create_before_destroy = true
  }
}

resource "aws_vpc_dhcp_options_association" "this" {
  vpc_id          = aws_vpc.this.id
  dhcp_options_id = aws_vpc_dhcp_options.this.id
}

resource "aws_internet_gateway" "this" {
  vpc_id = aws_vpc.this.id
  tags   = merge(local.tags, { Name = var.name })
}

resource "aws_subnet" "host" {
  vpc_id                  = aws_vpc.this.id
  cidr_block              = local.host_subnet_cidr
  availability_zone       = try(local.zones[0], null)
  map_public_ip_on_launch = false

  tags = merge(local.tags, { Name = "${var.name}-host" })

  lifecycle {
    ignore_changes = [availability_zone]

    # WHETHER THE HOST'S ZONE SELLS ITS TYPE is the instance's precondition, on the zone this subnet
    # kept; this one judges only the zones the module would create in.
    precondition {
      condition = (length(local.zones) >= 2 && try(local.zones[0], "") != try(local.zones[1], "") &&
      alltrue([for z in local.zones : contains(local.region_zones, z)]))
      error_message = "The connector needs subnets in two different standard zones of this region (${join(", ", sort(local.region_zones))}); these are: ${join(", ", local.zones)}."
    }
  }
}

resource "aws_route_table" "host" {
  vpc_id = aws_vpc.this.id
  tags   = merge(local.tags, { Name = "${var.name}-host" })
}

resource "aws_route" "host_internet" {
  route_table_id         = aws_route_table.host.id
  destination_cidr_block = "0.0.0.0/0"
  gateway_id             = aws_internet_gateway.this.id
}

resource "aws_route_table_association" "host" {
  subnet_id      = aws_subnet.host.id
  route_table_id = aws_route_table.host.id
}

# THE CONNECTOR'S SUBNETS, with no route out: a session's traffic reaches the gateway's address in
# the VPC and nothing else.
resource "aws_subnet" "connector" {
  count = 2

  vpc_id            = aws_vpc.this.id
  cidr_block        = local.connector_subnet_cidr[count.index]
  availability_zone = try(local.zones[count.index], null)

  tags = merge(local.tags, { Name = "${var.name}-connector-${count.index}" })

  lifecycle {
    ignore_changes = [availability_zone]
  }

  # THE OPERATOR'S GRANT OUTLIVES THE SUBNETS ON A DESTROY: the connector's interfaces outlive its
  # delete by about 40 s (measured), and whatever deletes them must still hold its grant while the
  # subnets' delete waits them out.
  depends_on = [aws_iam_role_policy.connector]
}

# THE SESSIONS' GROUP LETS OUT TCP TO THE GATEWAY ALONE. Declared with no rule, Terraform removes the
# default that lets everything out, and the one egress rule below is the whole of it: the node
# refuses a connector whose groups, taken together, allow anything else.
resource "aws_security_group" "sessions" {
  name                   = "${var.name}-sessions"
  description            = "billet browser sessions: TCP to the gateway alone"
  vpc_id                 = aws_vpc.this.id
  revoke_rules_on_delete = true

  tags = merge(local.tags, { Name = "${var.name}-sessions" })

  depends_on = [aws_iam_role_policy.connector]
}

resource "aws_vpc_security_group_egress_rule" "sessions_to_gateway" {
  security_group_id = aws_security_group.sessions.id
  description       = "the browser gateway"
  ip_protocol       = "tcp"
  from_port         = var.gateway_port
  to_port           = var.gateway_port
  cidr_ipv4         = "${local.gateway_ip}/32"
}

# THE HOST'S GROUP admits the gateway's port from the connector's subnets, and the edge's only from
# edge_ingress_cidrs, empty by default: no SSH, since an operator reaches the host through SSM
# Session Manager. It lets out what the host and the sites its sessions reach need, and no more:
# TCP 443 and 80 anywhere (AWS's APIs, SSM, packages, and the sites), DNS to its resolvers alone, NTP,
# its own edge at its Elastic IP, and the TCP ports egress_tcp_ports adds.
resource "aws_security_group" "host" {
  name                   = "${var.name}-host"
  description            = "billet browser host: the gateway port from the sessions"
  vpc_id                 = aws_vpc.this.id
  revoke_rules_on_delete = true

  tags = merge(local.tags, { Name = "${var.name}-host" })
}

resource "aws_vpc_security_group_ingress_rule" "host_gateway" {
  count = var.gateway_instance ? 0 : 2

  security_group_id = aws_security_group.host.id
  description       = "the browser gateway, from the sessions connector"
  ip_protocol       = "tcp"
  from_port         = var.gateway_port
  to_port           = var.gateway_port
  cidr_ipv4         = local.connector_subnet_cidr[count.index]
}

# THE EDGE, OPEN ONLY WHERE ASKED: the control plane's applications' API and live view, from the
# addresses edge_ingress_cidrs names. Empty, the default, opens nothing: the edge is reached through
# a tunnel or Session Manager's port forwarding instead.
resource "aws_vpc_security_group_ingress_rule" "host_edge" {
  for_each = toset(var.edge_ingress_cidrs)

  security_group_id = aws_security_group.host.id
  description       = "the control plane edge"
  ip_protocol       = "tcp"
  from_port         = var.edge_port
  to_port           = var.edge_port
  cidr_ipv4         = each.value
}

locals {
  # THE TCP PORTS THE HOST REACHES ANYWHERE: 443 and 80 always, and what egress_tcp_ports adds.
  host_out_tcp = distinct(concat([443, 80], var.egress_tcp_ports))
}

# TCP 443 AND 80 ANYWHERE: AWS's APIs, SSM, the Lambda MicroVMs' endpoints, packages, and the sites
# sessions reach through the gateway; and each port egress_tcp_ports adds.
#trivy:ignore:AVD-AWS-0104
resource "aws_vpc_security_group_egress_rule" "host_out_tcp" {
  for_each = toset([for p in local.host_out_tcp : tostring(p)])

  security_group_id = aws_security_group.host.id
  description       = "TCP ${each.value}: AWS APIs, SSM, and the sites sessions reach through the gateway"
  ip_protocol       = "tcp"
  from_port         = tonumber(each.value)
  to_port           = tonumber(each.value)
  cidr_ipv4         = "0.0.0.0/0"
}

# DNS TO THE RESOLVERS ALONE, over UDP and TCP: the VPC answers no name, so the host and the gateway
# resolve through the resolvers the DHCP options name, and nothing else.
resource "aws_vpc_security_group_egress_rule" "host_out_dns" {
  # A SET, so a resolver named twice is one pair of rules, never two of one key.
  for_each = { for pair in setproduct(toset(var.resolvers), ["udp", "tcp"]) : "${pair[1]}/${pair[0]}" => pair }

  security_group_id = aws_security_group.host.id
  description       = "DNS to a resolver"
  ip_protocol       = each.value[1]
  from_port         = 53
  to_port           = 53
  cidr_ipv4         = "${each.value[0]}/32"
}

# NTP ANYWHERE: the host's clock, which every signed request and certificate check reads.
#trivy:ignore:AVD-AWS-0104
resource "aws_vpc_security_group_egress_rule" "host_out_ntp" {
  security_group_id = aws_security_group.host.id
  description       = "NTP"
  ip_protocol       = "udp"
  from_port         = 123
  to_port           = 123
  cidr_ipv4         = "0.0.0.0/0"
}

# THE HOST'S OWN EDGE AT ITS ELASTIC IP, where edge_port is not already let out everywhere.
resource "aws_vpc_security_group_egress_rule" "host_out_edge" {
  count = contains(local.host_out_tcp, var.edge_port) ? 0 : 1

  security_group_id = aws_security_group.host.id
  description       = "the control plane edge at the Elastic IP"
  ip_protocol       = "tcp"
  from_port         = var.edge_port
  to_port           = var.edge_port
  cidr_ipv4         = "${local.host_public_ip}/32"
}
