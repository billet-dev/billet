output "host_instance_id" {
  description = "The host's instance, which an operator reaches through SSM Session Manager."
  value       = aws_instance.host.id
}

output "egress_address" {
  description = "The deployment's fixed egress address: the Elastic IP every session's traffic leaves from."
  value       = aws_eip.host.public_ip
}

output "gateway_address" {
  description = "The gateway's address, its host's private IP and port, which node.lambda_microvm.gateway.address names."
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
  description = "The host's state volume, attached as /dev/sdf (on a Nitro host /dev/disk/by-id/nvme-Amazon_Elastic_Block_Store_vol<this id without its dash>), which the host's converge formats only while it holds no filesystem and mounts as billet's state directory."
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
        gateway          = { address = "${local.gateway_ip}:${var.gateway_port}" }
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
    server = {
      jobs = false
      browsers = {
        contexts = {
          store = { s3 = { bucket = aws_s3_bucket.contexts.bucket, region = local.region, prefix = "contexts" } }
        }
      }
    }
  })
}
