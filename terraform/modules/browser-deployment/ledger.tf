# THE CONTROL PLANE'S LEDGER IN POSTGRESQL (#2359), where `ledger` asks for it: the deployment's own
# RDS instance, made by state-rds-postgres, in subnets of its own in this module's VPC, reached from
# the host's group alone. Absent, the ledger is SQLite on the host's state volume, as before.
#
# THE DSN IS NEVER TERRAFORM'S. state-rds-postgres creates none, since a value Terraform writes is a
# password in its state; ledger.dsn_parameter names an SSM SecureString parameter its operator
# writes, holding a complete DSN for a login of their own (the RDS-managed master credential rotates
# on its own schedule, so a copy of it would go stale), and converge_inventory names it in a lookup
# its converge resolves.

locals {
  # THE TAG converge-aws-ssm'S SESSION POLICY REACHES, on the instances a converge opens a session on
  # and nothing else.
  converge_tag = var.converge_name == "" ? {} : { "sh.billet.converge" = var.converge_name }

  ledger = var.ledger != null

  # THE SERVER'S STATE: an identity directory and the ledger in PostgreSQL, whose DSN the environment
  # carries, or the SQLite ledger in its state directory. billet refuses state_dir beside state, so
  # the two are each other's, never both. Through JSON, since Terraform types a conditional's two
  # objects by their attributes.
  ledger_state = { backend = "postgres", postgres = { dsn_env = "BILLET_STATE_DSN" } }
  server_ledger = jsondecode(local.ledger ? jsonencode({
    identity_dir = "/var/lib/billet/server"
    state        = local.ledger_state
  }) : jsonencode({ state_dir = "/var/lib/billet/server" }))

  # THE INVENTORY'S LEDGER, and nothing of it without one, so a host variable never overrides what an
  # operator's own inventory says of the server's environment: the DSN as a lookup the converge
  # resolves on its runner through its own credentials (the parameter's name and region, never its
  # value), which the host role renders into server.env under no_log; the RDS certificate bundle the
  # DSN's sslrootcert names, which the host fetches; and the server's major, which the host's client
  # must be at least.
  ledger_inventory = jsondecode(local.ledger ? jsonencode({
    billet_server_environment = {
      BILLET_STATE_DSN = "{{ lookup('amazon.aws.ssm_parameter', '${try(var.ledger.dsn_parameter, "")}', region='${local.region}', decrypt=true, on_missing='error', on_denied='error') }}"
    }
    billet_state_ca_bundle_url     = one(module.ledger[*].ssl_bundle_url)
    billet_postgresql_client_major = local.ledger_major
  }) : "{}")

  # THE SERVER'S MAJOR VERSION, which the host role installs a client of at least: `pg_dump` refuses
  # to copy a newer server, and `billet local backup` carries the ledger as its copy.
  ledger_major = local.ledger ? split(".", var.ledger.engine_version)[0] : ""

  # THE LEDGER'S SUBNETS, after the host's and the connector's: two zones, as RDS asks even of one
  # instance, and no route out.
  ledger_subnet_cidr = [for i in [3, 4] : cidrsubnet(var.vpc_cidr, 24 - tonumber(split("/", var.vpc_cidr)[1]), i)]
}

resource "aws_subnet" "ledger" {
  count = local.ledger ? 2 : 0

  vpc_id            = aws_vpc.this.id
  cidr_block        = local.ledger_subnet_cidr[count.index]
  availability_zone = try(local.zones[count.index], null)

  tags = merge(local.tags, { Name = "${var.name}-ledger-${count.index}" })

  lifecycle {
    ignore_changes = [availability_zone]
  }
}

module "ledger" {
  count  = local.ledger ? 1 : 0
  source = "../billet/modules/state-rds-postgres"

  name                   = var.name
  vpc_id                 = aws_vpc.this.id
  subnet_ids             = aws_subnet.ledger[*].id
  client_security_groups = { host = aws_security_group.host.id }

  engine_version        = var.ledger.engine_version
  instance_class        = var.ledger.instance_class
  allocated_gib         = var.ledger.allocated_gib
  max_allocated_gib     = var.ledger.max_allocated_gib
  multi_az              = var.ledger.multi_az
  backup_retention_days = var.ledger.backup_retention_days
  deletion_protection   = var.ledger.deletion_protection

  tags = local.tags
}

# THE HOST REACHES ITS LEDGER AND NOTHING ELSE ON 5432: the ledger's own group, never an address.
resource "aws_vpc_security_group_egress_rule" "host_out_ledger" {
  count = local.ledger ? 1 : 0

  security_group_id            = aws_security_group.host.id
  description                  = "PostgreSQL to the deployment's ledger"
  ip_protocol                  = "tcp"
  from_port                    = 5432
  to_port                      = 5432
  referenced_security_group_id = module.ledger[0].security_group_id
}
