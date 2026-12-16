data "aws_availability_zones" "available" {
  state = "available"
}

locals {
  zones = length(var.availability_zones) == 2 ? var.availability_zones : slice(data.aws_availability_zones.available.names, 0, 2)

  # THREE /24s: the host's public subnet, then the connector's two.
  host_subnet_cidr      = cidrsubnet(var.vpc_cidr, 24 - tonumber(split("/", var.vpc_cidr)[1]), 0)
  connector_subnet_cidr = [for i in [1, 2] : cidrsubnet(var.vpc_cidr, 24 - tonumber(split("/", var.vpc_cidr)[1]), i)]

  # THE GATEWAY'S ADDRESS IS FIXED, so the sessions' one egress rule can name it before the host
  # exists, and a replaced host keeps it.
  gateway_ip = cidrhost(local.host_subnet_cidr, 10)

  tags = merge(var.tags, { "billet:deployment" = var.name })
}

# THE VPC ANSWERS NO NAME. A security group does not govern the VPC's resolver, which answered a
# session behind a gateway-only group (measured), so the node refuses a connector whose VPC has DNS
# support on.
resource "aws_vpc" "this" {
  cidr_block           = var.vpc_cidr
  enable_dns_support   = false
  enable_dns_hostnames = false

  tags = merge(local.tags, { Name = var.name })
}

resource "aws_internet_gateway" "this" {
  vpc_id = aws_vpc.this.id
  tags   = merge(local.tags, { Name = var.name })
}

resource "aws_subnet" "host" {
  vpc_id                  = aws_vpc.this.id
  cidr_block              = local.host_subnet_cidr
  availability_zone       = local.zones[0]
  map_public_ip_on_launch = false

  tags = merge(local.tags, { Name = "${var.name}-host" })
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
  availability_zone = local.zones[count.index]

  tags = merge(local.tags, { Name = "${var.name}-connector-${count.index}" })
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
}

resource "aws_vpc_security_group_egress_rule" "sessions_to_gateway" {
  security_group_id = aws_security_group.sessions.id
  description       = "the browser gateway"
  ip_protocol       = "tcp"
  from_port         = var.gateway_port
  to_port           = var.gateway_port
  cidr_ipv4         = "${local.gateway_ip}/32"
}

# THE HOST'S GROUP admits the gateway's port from the connector's subnets and nothing else: no SSH,
# since an operator reaches the host through SSM Session Manager. It lets everything out, for AWS's
# APIs, SSM, its resolvers and the sites sessions reach through the gateway.
resource "aws_security_group" "host" {
  name                   = "${var.name}-host"
  description            = "billet browser host: the gateway's port from the sessions"
  vpc_id                 = aws_vpc.this.id
  revoke_rules_on_delete = true

  tags = merge(local.tags, { Name = "${var.name}-host" })
}

resource "aws_vpc_security_group_ingress_rule" "host_gateway" {
  count = 2

  security_group_id = aws_security_group.host.id
  description       = "the browser gateway, from the sessions' connector"
  ip_protocol       = "tcp"
  from_port         = var.gateway_port
  to_port           = var.gateway_port
  cidr_ipv4         = local.connector_subnet_cidr[count.index]
}

resource "aws_vpc_security_group_egress_rule" "host_out" {
  security_group_id = aws_security_group.host.id
  description       = "AWS's APIs, SSM, the resolvers, and the sites sessions reach through the gateway"
  ip_protocol       = "-1"
  cidr_ipv4         = "0.0.0.0/0"
}
