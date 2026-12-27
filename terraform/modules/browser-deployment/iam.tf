data "aws_caller_identity" "this" {}

data "aws_region" "this" {}

data "aws_partition" "this" {}

# THE IDENTITY THE MODULE WOULD CHOOSE, kept in state whatever deployment_id says, so it is never
# chosen twice. An existing deployment names its own instead.
resource "random_id" "deployment" {
  byte_length = 16
}

# THE DEPLOYMENT'S IDENTITY, FIXED AT ITS FIRST APPLY: deployment_id where it was given, else the
# one chosen above, and never changed by a later input (ignore_changes), since billet refuses any
# identity but the one it first held. A deployment_id that differs from it is refused at the
# deployment_id output's precondition; dropping the input keeps it.
resource "terraform_data" "deployment_id" {
  input = var.deployment_id != null ? var.deployment_id : random_id.deployment.hex

  lifecycle {
    ignore_changes = [input]
  }
}

locals {
  account = data.aws_caller_identity.this.account_id

  # THE IDENTITY billet.yaml names (server.deployment_id) and the IAM is scoped to.
  deployment_id = terraform_data.deployment_id.output
  region        = data.aws_region.this.region

  # EVERY GRANT IS THE GENERATOR'S (internal/tfpolicy's TestTerraformBrowserDeploymentPolicyMatchesGenerator
  # holds each file to `billet init iam`'s output), read and its placeholders replaced: the account
  # and the region FIRST, while the document holds nothing but the generator's, then each whole ARN
  # by its form after those, and the bucket names, so a real value put in is never rewritten (a
  # deployment named with its region's spelling among them). THE DEPLOYMENT IDENTITY right after
  # the account and the region, which the MicroVM grants are scoped to by the owner tag's value
  # (#2367): after those, so neither can rewrite a real identity, and before any real ARN or bucket
  # name, which could spell the placeholder (a deployment named it).
  located = {
    for name in ["node", "image-builder", "build-role", "controller"] :
    name => replace(replace(replace(file("${path.module}/policy/${name}-policy.json"), "000000000000", local.account),
    "us-west-2", local.region), "decafbaddecafbaddecafbaddecafbad", local.deployment_id)
  }

  rendered = {
    for name, doc in local.located : name => replace(replace(replace(replace(replace(replace(replace(replace(doc,
      "arn:aws:lambda:${local.region}:${local.account}:network-connector:TFCONNECTOR", aws_lambdacore_network_connector.sessions.arn),
      "arn:aws:iam::${local.account}:role/TFIMAGEBUILDER", aws_iam_role.image_builder.arn),
      "arn:aws:iam::${local.account}:role/TFBUILDROLE", aws_iam_role.build.arn),
      "arn:aws:kms:${local.region}:${local.account}:key/TFSEALINGKEY", aws_kms_key.sealing.arn),
      "arn:aws:kms:${local.region}:${local.account}:key/TFBACKUPKEY", aws_kms_key.backups.arn),
      "tfartifactbucket", aws_s3_bucket.artifacts.bucket),
      "tfcontextsbucket", aws_s3_bucket.contexts.bucket),
    "tfbackupsbucket", aws_s3_bucket.backups.bucket)
  }
}


# THE HOST'S ROLE carries the node's grant and, since the beta shape puts the control plane on the
# same host, the control plane's: its browser contexts' bucket and its sealing key.
resource "aws_iam_role" "host" {
  name        = "${var.name}-host"
  description = "billet: the browser deployment's node, gateway and control plane"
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

resource "aws_iam_role_policy" "host_node" {
  name   = "node"
  role   = aws_iam_role.host.id
  policy = local.rendered["node"]

  # A LAMBDA MICROVM'S ARNS ARE THE aws PARTITION'S ALONE (awspolicy refuses any other), and these
  # grants name it, so the module plans in no other.
  lifecycle {
    precondition {
      condition     = data.aws_partition.this.partition == "aws"
      error_message = "a browser deployment runs Lambda MicroVMs, whose grants billet names in the aws partition alone."
    }
  }
}

resource "aws_iam_role_policy" "host_controller" {
  name   = "controller"
  role   = aws_iam_role.host.id
  policy = local.rendered["controller"]
}

resource "aws_iam_role_policy_attachment" "host_session_manager" {
  count = var.session_manager ? 1 : 0

  role       = aws_iam_role.host.name
  policy_arn = "arn:${data.aws_partition.this.partition}:iam::aws:policy/AmazonSSMManagedInstanceCore"
}

resource "aws_iam_instance_profile" "host" {
  name = "${var.name}-host"
  role = aws_iam_role.host.name

  tags = local.tags
}

# THE IMAGE BUILDER, which the node assumes to create a golden's image and nothing else, trusted by
# the host's role alone.
resource "aws_iam_role" "image_builder" {
  name        = "${var.name}-image-builder"
  description = "billet: creates a browser golden's MicroVM image, and runs nothing"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { AWS = aws_iam_role.host.arn }
    }]
  })

  tags = local.tags
}

resource "aws_iam_role_policy" "image_builder" {
  name   = "image-builder"
  role   = aws_iam_role.image_builder.id
  policy = local.rendered["image-builder"]
}

# THE BUILD ROLE Lambda builds a golden's image as: it reads the code artifacts, and writes its images'
# logs to the groups the node made for them (#2459).
resource "aws_iam_role" "build" {
  name        = "${var.name}-build"
  description = "billet: what Lambda builds a browser golden's image as"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.${data.aws_partition.this.dns_suffix}" }
    }]
  })

  tags = local.tags
}

resource "aws_iam_role_policy" "build" {
  name   = "build"
  role   = aws_iam_role.build.id
  policy = local.rendered["build-role"]
}
