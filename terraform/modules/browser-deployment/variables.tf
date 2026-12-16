# EVERY INPUT DESCRIBES THIS DEPLOYMENT ALONE (#2201). None names a key, a VPC, a role or a bucket:
# the module creates its own of each, so nothing it makes can be pointed at another billet
# deployment's resources, nor another's at its.

variable "name" {
  description = "The prefix every resource is named with, and the deployment's name in its tags."
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{1,30}[a-z0-9]$", var.name))
    error_message = "name is 3 to 32 lower-case letters, digits and hyphens, starting with a letter."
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
  description = "Two availability zones for the connector's subnets; the host is in the first. Empty takes the region's first two."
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

variable "resolvers" {
  description = "The public resolvers the host names, since the VPC answers no name: the node calls AWS's APIs by name, and the gateway resolves the sites sessions reach."
  type        = list(string)
  default     = ["1.1.1.1", "8.8.8.8"]

  validation {
    condition     = length(var.resolvers) > 0 && alltrue([for r in var.resolvers : can(cidrhost("${r}/32", 0))])
    error_message = "resolvers are IPv4 addresses, at least one."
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
