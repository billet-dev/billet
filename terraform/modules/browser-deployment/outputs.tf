output "host_instance_id" {
  description = "The host's instance, which an operator reaches through SSM Session Manager."
  value       = aws_instance.host.id
}

output "gateway_instance_id" {
  description = "The gateway's instance, where gateway_instance asks for one; null where the gateway is on the host."
  value       = var.gateway_instance ? aws_instance.gateway[0].id : null
}

output "host_address" {
  description = "The host's own public address: the egress address while the gateway is on the host, else its own Elastic IP, where its edge is."
  value       = local.host_public_ip
}

output "egress_address" {
  description = "The deployment's fixed egress address: the Elastic IP every session's traffic leaves from."
  value       = aws_eip.host.public_ip
}

output "gateway_address" {
  description = "The gateway's address, its instance's private IP (the host's, where it is on the host) and port, which node.lambda_microvm.gateway.address names."
  value       = "${local.gateway_ip}:${var.gateway_port}"
}

output "egress_connector_arn" {
  description = "node.lambda_microvm.egress_connector."
  value       = aws_lambdacore_network_connector.sessions.arn
}

output "build_role_arn" {
  description = "node.lambda_microvm.build.role."
  value       = aws_iam_role.build.arn
}

output "image_builder_role_arn" {
  description = "node.lambda_microvm.build.builder_role."
  value       = aws_iam_role.image_builder.arn
}

output "artifact_bucket" {
  description = "node.lambda_microvm.build.artifact_bucket."
  value       = aws_s3_bucket.artifacts.bucket
}

output "contexts_bucket" {
  description = "server.browsers.contexts.store.s3.bucket, its prefix contexts."
  value       = aws_s3_bucket.contexts.bucket
}

output "sealing_kms_key_arn" {
  description = "The KMS key the control plane's sealing key is made in."
  value       = aws_kms_key.sealing.arn
}

output "vpc_id" {
  description = "The sessions' VPC, the host's too."
  value       = aws_vpc.this.id
}

output "host_security_group_id" {
  description = "The host's security group, which admits the gateway's port from the sessions and the edge from edge_ingress_cidrs alone."
  value       = aws_security_group.host.id
}

output "state_volume_id" {
  description = "The host's state volume, attached as /dev/sdf (on a Nitro host /dev/disk/by-id/nvme-Amazon_Elastic_Block_Store_<this id without its dash>), which the host's converge formats only while it holds no filesystem and mounts at server.state_dir (/var/lib/billet/server); node.state_dir (/var/lib/billet/node) stays on the root disk."
  value       = aws_ebs_volume.state.id
}

output "region" {
  description = "The region every resource is in."
  value       = local.region
}

output "billet_version" {
  description = "The billet release this deployment is pinned to."
  value       = var.billet_version
}

# WHAT billet.yaml TAKES OF THIS, as a fragment an operator merges: the node's lambda_microvm block,
# the control plane's server.jobs and contexts store, and its release pinned. What the module cannot
# know (the node's name and budgets, the gateway's control socket and account, the linux/amd64
# billet's path) is left for the operator.
output "billet_config" {
  description = "billet.yaml's blocks this module's resources fill, to merge into the host's configuration: the node's lambda_microvm block, server.jobs false and the control plane's contexts store, and its release pinned to billet_version with automatic updates off."
  value = yamlencode({
    node = {
      provider = "lambda-microvm"
      lambda_microvm = {
        region           = local.region
        egress_connector = aws_lambdacore_network_connector.sessions.arn
        gateway          = local.node_gateway_partial
        build = {
          base_image      = var.microvm_base_image != "" ? var.microvm_base_image : "arn:aws:lambda:${local.region}:aws:microvm-image:al2023-1"
          role            = aws_iam_role.build.arn
          builder_role    = aws_iam_role.image_builder.arn
          artifact_bucket = aws_s3_bucket.artifacts.bucket
        }
      }
    }
    # PINNED, AND NEVER UPGRADED BY ITSELF: the version is the operator's pin, automatic updates
    # are off so the control plane starts no rollout and its upgrade timer does nothing, and no
    # channel is named.
    release = {
      version   = var.billet_version
      automatic = false
    }
    server = merge({
      jobs          = false
      deployment_id = local.deployment_id
      browsers = {
        contexts = {
          store = { s3 = { bucket = aws_s3_bucket.contexts.bucket, region = local.region, prefix = "contexts" } }
        }
      }
    }, local.server_idle_stop, jsondecode(local.ledger ? jsonencode({ identity_dir = "/var/lib/billet/server", state = local.ledger_state }) : "{}"))

    # WHERE billet-backup.timer'S ARCHIVES GO (#2237): this module's backups bucket, under its own key.
    backup = {
      s3 = {
        bucket     = aws_s3_bucket.backups.bucket
        region     = local.region
        prefix     = "backups"
        kms_key_id = aws_kms_key.backups.arn
      }
    }
  })
}

output "backups_bucket" {
  description = "backup.s3.bucket: the bucket billet-backup.timer uploads the control plane's archives to, under backups/, which `billet local restore --from-backup latest` reads."
  value       = aws_s3_bucket.backups.bucket
}

output "backup_kms_key_arn" {
  description = "backup.s3.kms_key_id: the key the backups bucket encrypts with."
  value       = aws_kms_key.backups.arn
}

# THE CONVERGE INVENTORY'S OPTIONAL PARTS, EACH BY A FILTER, never a conditional between an object
# and an empty one, whose types need not unify: the SSM connection only where session_manager grants
# it, and images.accept only where a licence is accepted.
locals {
  converge_connection = {
    for k, v in {
      ansible_connection          = "amazon.aws.aws_ssm"
      ansible_aws_ssm_instance_id = aws_instance.host.id
      ansible_aws_ssm_region      = local.region
    } : k => v if var.session_manager
  }

  converge_images = {
    for k, v in { images = { accept = var.image_components_accepted } } : k => v if length(var.image_components_accepted) > 0
  }
}

# EVERYTHING A CONVERGE OF THIS HOST TAKES (#2238), as the host role's inventory: the connection,
# the release, billet.yaml whole, the state volume (mounted at server.state_dir, the node's state on
# the root disk), and the gateway. NO SECRET: the
# sealing key's ARN is given to `billet sealing key init` and an application's keys to `billet
# applications`, never through here, and Terraform prints outputs in a plan. What it cannot know
# is the operator's to merge over it: the control plane's edge, and the converge module's transfer
# bucket (ansible_aws_ssm_bucket_name and its key).
output "converge_inventory" {
  description = "The host role's inventory for this host, without the converge module's transfer bucket and the control plane's edge, which the operator merges over it. Its SSM connection is named only where session_manager grants it. Holds no secret."
  value = merge(local.converge_connection, local.ledger_inventory, {
    billet_version             = var.billet_version
    billet_firecracker_enabled = false
    billet_ceph_enabled        = false
    billet_ledger_volume_id    = aws_ebs_volume.state.id

    # NOTHING OF A GATEWAY on a host whose gateway has an instance of its own: the host role renders
    # none beside a node whose gateway names control.
    billet_gateway_config = { for k, v in local.local_gateway_config : k => v if !var.gateway_instance }

    billet_gateway_host_addresses = [for a in ["${local.host_ip}/32", "${aws_eip.host.public_ip}/32"] : a if !var.gateway_instance]

    billet_config = merge(
      {
        release = { version = var.billet_version, automatic = false }

        server = merge(local.server_ledger, local.server_idle_stop, {
          listen        = "127.0.0.1:7717"
          max_vcpu      = var.max_vcpu
          max_memory    = var.max_memory
          jobs          = false
          deployment_id = local.deployment_id

          browsers = {
            golden_images = ["browsers"]

            contexts = {
              store = { s3 = { bucket = aws_s3_bucket.contexts.bucket, region = local.region, prefix = "contexts" } }
            }
          }
        })

        node = {
          name        = var.node_name
          server_addr = "127.0.0.1:7717"
          provider    = "lambda-microvm"
          state_dir   = "/var/lib/billet/node"
          lock_dir    = "/run/billet/locks"
          max_vcpu    = var.max_vcpu
          max_memory  = var.max_memory

          lambda_microvm = {
            region           = local.region
            egress_connector = aws_lambdacore_network_connector.sessions.arn

            gateway = local.node_gateway

            build = {
              base_image      = var.microvm_base_image != "" ? var.microvm_base_image : "arn:aws:lambda:${local.region}:aws:microvm-image:al2023-1"
              role            = aws_iam_role.build.arn
              builder_role    = aws_iam_role.image_builder.arn
              artifact_bucket = aws_s3_bucket.artifacts.bucket
              billet          = "/opt/billet/linux-amd64/billet"
            }
          }
        }

        backup = {
          s3 = { bucket = aws_s3_bucket.backups.bucket, region = local.region, prefix = "backups", kms_key_id = aws_kms_key.backups.arn }
        }
      },
      local.converge_images
    )
  })
}

locals {
  # THE GATEWAY BESIDE THE NODE, on the host.
  local_gateway_config = {
    listen         = "${local.gateway_ip}:${var.gateway_port}"
    state_dir      = "/var/lib/billet-gateway"
    control_socket = "/run/billet-gateway/control.sock"
    node_uid       = 0
    resolvers      = [for r in var.resolvers : "${r}:53"]
    deny           = ["${aws_eip.host.public_ip}/32"]
  }

  # THE NODE'S GATEWAY: its socket beside it, or the instance's control channel and the key it pins.
  # EACH BY A FILTER, never a conditional between two objects, whose types need not unify.
  node_gateway = {
    for k, v in {
      address        = "${local.gateway_ip}:${var.gateway_port}"
      control        = { address = "${local.gateway_ip}:${var.gateway_control_port}", identity = var.gateway_identity }
      control_socket = "/run/billet-gateway/control.sock"
      account        = "billet-gateway"
    } : k => v if k == "address" || (var.gateway_instance ? k == "control" : k != "control")
  }

  # billet_config's fragment, where what the module cannot know (the socket and account beside the
  # node) is the operator's to add.
  node_gateway_partial = { for k, v in local.node_gateway : k => v if var.gateway_instance || k == "address" }

  gateway_converge_connection = {
    for k, v in {
      ansible_connection          = "amazon.aws.aws_ssm"
      ansible_aws_ssm_instance_id = var.gateway_instance ? aws_instance.gateway[0].id : ""
      ansible_aws_ssm_region      = local.region
    } : k => v if var.session_manager
  }
}

# EVERYTHING A CONVERGE OF THE GATEWAY'S INSTANCE TAKES (#2200), as the browser_gateway role's
# inventory: the connection, the release, and the gateway's file, its nodes those gateway_nodes
# names; null where the gateway is on the host. NO SECRET. What it cannot know is the operator's to
# merge over it: the converge module's transfer bucket, or a billet_binary_src in place of the release.
output "gateway_converge_inventory" {
  description = "The browser_gateway role's inventory for the gateway's instance, without the converge module's transfer bucket; null where the gateway is on the host. Holds no secret."
  value = var.gateway_instance ? merge(local.gateway_converge_connection, {
    billet_version = var.billet_version

    billet_gateway_config = {
      listen           = "${local.gateway_ip}:${var.gateway_port}"
      state_dir        = "/var/lib/billet-gateway"
      control_socket   = "/run/billet-gateway/control.sock"
      node_uid         = 0
      control_listen   = "${local.gateway_ip}:${var.gateway_control_port}"
      nodes            = var.gateway_nodes
      public_addresses = [aws_eip.host.public_ip]
      resolvers        = [for r in var.resolvers : "${r}:53"]
      # THE DEPLOYMENT'S OWN ADDRESSES: its egress address and the host's, where its edge is.
      deny = ["${aws_eip.host.public_ip}/32", "${local.host_public_ip}/32"]
    }

    billet_gateway_host_addresses = ["${local.gateway_ip}/32", "${aws_eip.host.public_ip}/32"]
  }) : null
}

output "ledger_dsn_parameter_arn" {
  description = "The ARN of the SSM parameter the ledger's DSN is read from, for converge-aws-ssm's readable_parameters; null without a ledger."
  value       = local.ledger ? "arn:${data.aws_partition.this.partition}:ssm:${local.region}:${local.account}:parameter${var.ledger.dsn_parameter}" : null
}

output "ledger_endpoint" {
  description = "The ledger's address and port, for the DSN its operator writes into the parameter; null without a ledger."
  value       = one(module.ledger[*].connection)
}

output "ledger_master_secret_arn" {
  description = "The ARN of the RDS-managed master credential, which RDS generates and rotates and Terraform never holds, for making the deployment's own login once; null without a ledger."
  value       = local.ledger ? module.ledger[0].master_secret_arn : null
}

output "deployment_id" {
  description = "The deployment identity billet.yaml names (server.deployment_id) and the MicroVM grants are scoped to: fixed at the first apply, from the deployment_id input or the one the module chose."
  value       = local.deployment_id

  precondition {
    condition     = var.deployment_id == null || var.deployment_id == local.deployment_id
    error_message = "deployment_id names another identity than the one this deployment was given at its first apply, which billet holds and will not change. Pass that one (the deployment_id output), or none."
  }
}

output "waker_url" {
  description = "Where a client POSTs to wake a stopped host before it connects to the edge; null without scale_to_zero."
  value       = one(aws_lambda_function_url.waker[*].function_url)
}

output "waker_function_arn" {
  description = "The waker's function, on which an AWS_IAM caller in this account needs lambda:InvokeFunctionUrl and lambda:InvokeFunction; null without scale_to_zero."
  value       = one(aws_lambda_function.waker[*].arn)
}

output "waker_log_group" {
  description = "The log group holding one line for each call to the waker: who called, and whether it started the host; null without scale_to_zero."
  value       = one(aws_cloudwatch_log_group.waker[*].name)
}
