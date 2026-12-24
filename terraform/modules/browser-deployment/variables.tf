# EVERY INPUT DESCRIBES THIS DEPLOYMENT ALONE (#2201). None names a key, a VPC, a role or a bucket:
# the module creates its own of each, so nothing it makes can be pointed at another billet
# deployment's resources, nor another's at its.

variable "name" {
  description = "The prefix every resource is named with, and the deployment's name in its tags."
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{1,30}[a-z0-9]$", var.name)) && !strcontains(var.name, "tfartifactbucket") && !strcontains(var.name, "tfcontextsbucket") && !strcontains(var.name, "tfbackupsbucket")
    error_message = "name is 3 to 32 lower-case letters, digits and hyphens, starting with a letter, and spells none of the grants' bucket placeholders."
  }
}

variable "deployment_id" {
  description = "The deployment identity, 32 lower-case hex characters: an existing deployment's own (`cat /var/lib/billet/server/deployment-id` on its host), so its IAM is scoped to the identity it already has. Leave it null for a new deployment and the module chooses one. billet adopts it at its first start and refuses to start beside another (server.deployment_id, #2367)."
  type        = string
  default     = null

  validation {
    condition     = var.deployment_id == null || can(regex("^[0-9a-f]{32}$", var.deployment_id))
    error_message = "deployment_id is 32 lower-case hex characters, the shape billet mints, or null for the module to choose one."
  }
}

variable "billet_version" {
  description = "The billet release this deployment runs, as its operator's repository pins it. The rendered billet.yaml pins it with automatic updates off, so the deployment moves only when this pin moves and the operator's own deploy applies it."
  type        = string

  validation {
    condition     = can(regex("^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$", var.billet_version))
    error_message = "billet_version is a release tag, vMAJOR.MINOR.PATCH, never a channel or a branch."
  }
}

variable "microvm_base_image" {
  description = "AWS's MicroVM base image a browser golden's image is built on. Empty takes AWS's al2023-1 in this region, the base every measurement built on."
  type        = string
  default     = ""

  validation {
    condition     = var.microvm_base_image == "" || can(regex("^arn:aws:lambda:[a-z0-9-]+:aws:microvm-image:[A-Za-z0-9._-]+$", var.microvm_base_image))
    error_message = "microvm_base_image is AWS's own MicroVM image ARN (arn:aws:lambda:<region>:aws:microvm-image:<name>), never an image of an account's."
  }
}

variable "vpc_cidr" {
  description = "The sessions' VPC's address range. Its DNS support is off: a session's MicroVM must resolve nothing but through the gateway."
  type        = string
  default     = "10.42.0.0/16"

  validation {
    condition     = can(cidrhost(var.vpc_cidr, 0)) && tonumber(split("/", var.vpc_cidr)[1]) <= 20
    error_message = "vpc_cidr is an IPv4 range of /20 or larger, which the module divides into three /24s."
  }
}

variable "availability_zones" {
  description = "Two availability zones for the connector's subnets; the host is in the first, which must sell host_instance_type. Empty takes the first standard zone that sells it, then the next standard zone. Judged at every plan, used only when the subnets are created: once applied they keep their zones, and moving the host is a migration of its state volume."
  type        = list(string)
  default     = []

  validation {
    condition     = length(var.availability_zones) == 0 || length(var.availability_zones) == 2
    error_message = "availability_zones names two zones, or none."
  }
}

variable "host_instance_type" {
  description = "The node and gateway's host, which in the beta shape runs the control plane too."
  type        = string
  default     = "t4g.small"
}

variable "host_architecture" {
  description = "The host's Ubuntu 24.04 image's architecture, matching host_instance_type's: arm64 for a Graviton type, amd64 otherwise."
  type        = string
  default     = "arm64"

  validation {
    condition     = contains(["arm64", "amd64"], var.host_architecture)
    error_message = "host_architecture is arm64 or amd64."
  }
}

variable "host_root_gib" {
  description = "The host's root volume, encrypted."
  type        = number
  default     = 30
}

variable "gateway_port" {
  description = "The port the browser gateway listens on, on the host's private address; the sessions' security group lets out TCP to it alone."
  type        = number
  default     = 3128

  validation {
    condition     = var.gateway_port >= 1024 && var.gateway_port <= 65535
    error_message = "gateway_port is an unprivileged port."
  }
}

variable "gateway_instance" {
  description = "Run the browser gateway on an instance of its own (#2200), which holds the deployment's Elastic IP, its nodes reaching it over TLS at gateway_control_port; the host keeps its address and is given an Elastic IP of its own. False, the default, runs it on the host beside the node. Turning it on is a move with steps of its own (README's A gateway of its own)."
  type        = bool
  default     = false
}

variable "gateway_instance_type" {
  description = "The gateway instance's type, of host_architecture: null, the default, is t4g.small for arm64 and t3.small for amd64."
  type        = string
  default     = null
}

variable "gateway_root_gib" {
  description = "The gateway instance's root disk, where its key is kept."
  type        = number
  default     = 20
}

variable "gateway_control_port" {
  description = "The port the gateway instance's control channel listens on for its nodes (control_listen), which its group admits from the host's alone."
  type        = number
  default     = 7443

  validation {
    condition     = var.gateway_control_port >= 1024 && var.gateway_control_port <= 65535 && (!var.gateway_instance || var.gateway_control_port != var.gateway_port)
    error_message = "gateway_control_port is an unprivileged port, other than gateway_port where gateway_instance runs both on one instance."
  }

  # THE HOST REACHES THE CONTROL PORT AT THE GATEWAY ALONE: a port it is let out to everywhere
  # (egress_tcp_ports), or to its own edge, would widen that grant past the gateway's /32.
  validation {
    condition     = !var.gateway_instance || (!contains(var.egress_tcp_ports, var.gateway_control_port) && var.gateway_control_port != var.edge_port)
    error_message = "gateway_control_port is neither one of egress_tcp_ports nor edge_port where gateway_instance runs: the host reaches it at the gateway alone."
  }
}

variable "gateway_identity" {
  description = "The gateway instance's identity, the SHA-256 of its key's public key in lower-case hex, as its journal says at its start (journalctl -u billet-gateway), which the node pins. Empty until the gateway has started once: the host's configuration then names no gateway the node could reach."
  type        = string
  default     = ""

  validation {
    condition     = var.gateway_identity == "" || can(regex("^[0-9a-f]{64}$", var.gateway_identity))
    error_message = "gateway_identity is 64 lower-case hex digits, or empty."
  }
}

variable "gateway_nodes" {
  description = "The nodes the gateway instance admits, each a name and the SHA-256 of one or two of its keys, as `billet node gateway-key` prints them. Empty admits nobody."
  type = list(object({
    name = string
    keys = list(string)
  }))
  default = []

  # THE GATEWAY'S OWN GRAMMAR (internal/config/gateway.go): a name of lower-case letters, digits,
  # dots, dashes and underscores, each name once, one or two keys each, each key once in the file.
  validation {
    condition = alltrue([for n in var.gateway_nodes : can(regex("^[a-z0-9][a-z0-9._-]{0,62}$", n.name)) &&
      length(n.keys) >= 1 && length(n.keys) <= 2 && alltrue([for k in n.keys : can(regex("^[0-9a-f]{64}$", k))])
      ]) && length(distinct([for n in var.gateway_nodes : n.name])) == length(var.gateway_nodes) && length(distinct(flatten([
        for n in var.gateway_nodes : n.keys
    ]))) == length(flatten([for n in var.gateway_nodes : n.keys]))
    error_message = "each of gateway_nodes is a name of lower-case letters, digits, dots, dashes and underscores, named once, with one or two keys of 64 lower-case hex digits, no key named twice."
  }
}

variable "resolvers" {
  description = "The public resolvers the VPC's DHCP options name, since the VPC answers no name: the host calls AWS's APIs by name, and the gateway resolves the sites sessions reach."
  type        = list(string)
  default     = ["1.1.1.1", "8.8.8.8"]

  validation {
    condition     = length(var.resolvers) > 0 && length(var.resolvers) <= 4 && alltrue([for r in var.resolvers : can(cidrhost("${r}/32", 0))])
    error_message = "resolvers are IPv4 addresses, one to four, the most a VPC's DHCP options name."
  }
}

variable "state_gib" {
  description = "The host's state volume, the control plane's state and ledger: encrypted, kept when the host is replaced, and attached as /dev/sdf, which a Nitro host names /dev/disk/by-id/nvme-Amazon_Elastic_Block_Store_<the volume id without its dash>. Formatting it (only while it holds no filesystem) and mounting it at server.state_dir (/var/lib/billet/server) is the host's converge's, not Terraform's; node.state_dir (/var/lib/billet/node) stays on the root disk."
  type        = number
  default     = 20
}

variable "edge_port" {
  description = "The port the control plane's edge listens on, opened only to edge_ingress_cidrs."
  type        = number
  default     = 443

  validation {
    condition     = var.edge_port != var.gateway_port
    error_message = "edge_port is the gateway's port, which only the sessions' subnets may reach."
  }
}

variable "egress_tcp_ports" {
  description = "TCP ports the host may reach anywhere besides 443 and 80, which it always may: a site's port other than those that a session must reach, or a tunnel's (cloudflared's 7844). Empty, the default, lets out nothing more."
  type        = list(number)
  default     = []

  validation {
    condition     = alltrue([for p in var.egress_tcp_ports : p == floor(p) && p >= 1 && p <= 65535])
    error_message = "egress_tcp_ports are TCP ports, whole numbers from 1 to 65535."
  }
}

variable "edge_ingress_cidrs" {
  description = "The addresses that may reach the edge directly. Empty, the default, opens nothing: reach it through a tunnel or Session Manager's port forwarding."
  type        = list(string)
  default     = []

  validation {
    condition     = alltrue([for c in var.edge_ingress_cidrs : can(cidrnetmask(c)) && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "edge_ingress_cidrs are IPv4 CIDRs, each written as its network address (198.51.100.0/24, not 198.51.100.5/24)."
  }
}

variable "session_manager" {
  description = "Whether the host's role carries AmazonSSMManagedInstanceCore, so an operator reaches it through SSM Session Manager. The module opens no SSH: no inbound rule but the gateway's port from the sessions' subnets."
  type        = bool
  default     = true
}

variable "contexts_noncurrent_days" {
  description = "How long a browser context's superseded object is kept before its expiry, which billet check's retention check reads."
  type        = number
  default     = 30
}

variable "backup_retention_days" {
  description = "How long an archive in the backups bucket is kept, counted from its upload, before it expires and becomes a superseded version, which backup_noncurrent_days then keeps. Null keeps every archive, which grows without bound, since billet deletes none."
  type        = number
  default     = 90
  validation {
    # A CONDITIONAL, never `||`: Terraform 1.9's HCL evaluates both sides of `||`, and floor(null) fails.
    # THIRTY DAYS OR MORE, well past the host's newest seven: the host removes a local archive only on
    # the bucket's manifest of it, so the bucket never expires one the host may still be pruning by.
    condition     = var.backup_retention_days == null ? true : (var.backup_retention_days >= 30 && floor(var.backup_retention_days) == var.backup_retention_days)
    error_message = "backup_retention_days is a whole number of days, thirty or more, or null to keep every archive."
  }
}

variable "backup_noncurrent_days" {
  description = "How long an object version the backups bucket superseded is kept before its expiry: an archive that backup_retention_days expired, or one an upload replaced."
  type        = number
  default     = 30
  validation {
    condition     = var.backup_noncurrent_days >= 1 && floor(var.backup_noncurrent_days) == var.backup_noncurrent_days
    error_message = "backup_noncurrent_days is a whole number of days, one or more."
  }
}

variable "node_name" {
  description = "The node's name, which converge_inventory's billet_config gives it."
  type        = string
  default     = "browsers-1"
}

variable "max_vcpu" {
  description = "The node's and the control plane's vCPU budget in converge_inventory's billet_config: the node's share of the account's MicroVM quota."
  type        = number
  default     = 16
}

variable "max_memory" {
  description = "The node's and the control plane's memory budget in converge_inventory's billet_config, as billet writes a size (32GiB)."
  type        = string
  default     = "32GiB"
}

variable "image_components_accepted" {
  description = "The licensed image components this deployment accepts (images.accept in converge_inventory's billet_config), such as google-chrome, whose image a browser golden installs. Empty accepts none: accepting a component's licence is the operator's decision."
  type        = list(string)
  default     = []
}

variable "sealing_key_deletion_days" {
  description = "The sealing key's deletion window: a key scheduled for deletion is recoverable for this long."
  type        = number
  default     = 30

  validation {
    condition     = var.sealing_key_deletion_days >= 7 && var.sealing_key_deletion_days <= 30
    error_message = "sealing_key_deletion_days is 7 to 30, as KMS takes."
  }
}

variable "force_destroy" {
  description = "Whether a destroy empties the buckets first. Off for a real deployment, whose contexts are its applications'; a throwaway run turns it on."
  type        = bool
  default     = false
}

variable "tags" {
  description = "Tags every resource carries, beside billet's own."
  type        = map(string)
  default     = {}
}

variable "ledger" {
  description = "The control plane's ledger in PostgreSQL (#2359): the deployment's own RDS instance, made by state-rds-postgres in this module's VPC, and the SSM SecureString parameter its operator writes a complete DSN into (a login of their own, never the RDS-managed master credential, which rotates). Absent, the ledger is SQLite on the host's state volume. engine_version is the PostgreSQL major (or major.minor) the instance runs, of which the host role installs a client at least as new."
  type = object({
    engine_version        = string
    dsn_parameter         = string
    instance_class        = optional(string, "db.t4g.micro")
    allocated_gib         = optional(number, 20)
    max_allocated_gib     = optional(number, 100)
    multi_az              = optional(bool, false)
    backup_retention_days = optional(number, 7)
    deletion_protection   = optional(bool, true)
  })
  default = null

  validation {
    condition     = var.ledger == null || can(regex("^[0-9]{2}(\\.[0-9]+)?$", var.ledger.engine_version))
    error_message = "ledger.engine_version is a PostgreSQL major, or major.minor, such as 18 or 18.1."
  }

  validation {
    # A PARAMETER'S NAME, never its value: a DSN here would be a password in this module's state.
    condition     = var.ledger == null || can(regex("^/[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$", var.ledger.dsn_parameter))
    error_message = "ledger.dsn_parameter is an SSM parameter's full name, such as /browsers/ledger-dsn: the parameter holding the DSN, never the DSN."
  }
}

variable "converge_name" {
  description = "converge-aws-ssm's name, which the host (and the gateway's instance) carry as the tag sh.billet.converge, the one the converge role's session policy reaches: empty tags neither, and a converge through that module then cannot open a session on them."
  type        = string
  default     = ""
}


variable "scale_to_zero" {
  description = "Stop the host when the deployment is idle and start it again for its due work or a client's call to the waker (#2256). For a development deployment only: a session asked of a stopped host waits for it to boot. Refused with gateway_instance, whose gateway would run on alone, and with ledger, whose database would."
  type        = bool
  default     = false

  validation {
    condition     = !var.scale_to_zero || !var.gateway_instance
    error_message = "scale_to_zero stops one host that is the whole deployment; a gateway on an instance of its own would run on, and billet refuses to stop beside one."
  }

  validation {
    condition     = !var.scale_to_zero || var.ledger == null
    error_message = "scale_to_zero needs the ledger on the host's own volume; billet stops no host whose ledger is in PostgreSQL."
  }
}

variable "scale_to_zero_after" {
  description = "How long nothing must have happened (no request, no session, no build) before the host stops, as billet writes a duration: 5m to 24h. A host stays up at least 15 minutes once it has started."
  type        = string
  default     = "15m"

  validation {
    # billet.yaml's own bounds, asked here so that no apply makes a deployment whose billet refuses to start.
    condition = can(regex("^([1-9][0-9]*h)?([1-9][0-9]*m)?$", var.scale_to_zero_after)) && try(
      tonumber(try(regex("^([0-9]+)h", var.scale_to_zero_after)[0], "0")) * 60 + tonumber(try(regex("([0-9]+)m$", var.scale_to_zero_after)[0], "0")) >= 5 &&
      tonumber(try(regex("^([0-9]+)h", var.scale_to_zero_after)[0], "0")) * 60 + tonumber(try(regex("([0-9]+)m$", var.scale_to_zero_after)[0], "0")) <= 1440,
    false)
    error_message = "scale_to_zero_after is a duration in hours and minutes from 5m to 24h, such as 15m or 1h30m."
  }
}

variable "waker_token_sha256s" {
  description = "The SHA-256 of each waker token a client may call the waker with, as `billet init waker-token` prints it: one, or two while a token is being replaced. Never a token: this is kept in the state. Empty, the waker takes AWS_IAM callers only."
  type        = list(string)
  default     = []

  validation {
    condition     = length(var.waker_token_sha256s) <= 2 && alltrue([for h in var.waker_token_sha256s : can(regex("^[0-9a-f]{64}$", h))])
    error_message = "waker_token_sha256s is at most two SHA-256 digests, each 64 lower-case hex characters, as `billet init waker-token` prints them."
  }
}

variable "edge_url" {
  description = "The deployment's edge (server.edge's public URL), which the waker names beside the host's state so a client is told where to connect. Empty names none."
  type        = string
  default     = ""

  validation {
    condition     = var.edge_url == "" || can(regex("^https://[a-z0-9.-]+(:[0-9]+)?$", var.edge_url))
    error_message = "edge_url is an https origin, such as https://browsers.example.com, with no path."
  }
}
