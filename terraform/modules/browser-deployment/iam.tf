data "aws_caller_identity" "this" {}

data "aws_region" "this" {}

data "aws_partition" "this" {}

locals {
  account = data.aws_caller_identity.this.account_id
  region  = data.aws_region.region

  # EVERY GRANT IS THE GENERATOR'S (internal/tfpolicy's TestTerraformBrowserDeploymentPolicyMatchesGenerator
  # holds each file to `billet init iam`'s output), read and its placeholders replaced: each whole ARN
  # first, then the bucket names, then the account, then the region, so no replacement reaches into a
  # value another put in. Ownership is by the owner tag's presence, sound because this deployment is
  # the one billet deployment in its account.
  placeholders = {
    "arn:aws:lambda:us-west-2:000000000000:network-connector:TFCONNECTOR" = aws_lambdacore_network_connector.sessions.arn
    "arn:aws:iam::000000000000:role/TFIMAGEBUILDER"                       = aws_iam_role.image_builder.arn
    "arn:aws:iam::000000000000:role/TFBUILDROLE"                          = aws_iam_role.build.arn
    "arn:aws:kms:us-west-2:000000000000:key/TFSEALINGKEY"                 = aws_kms_key.sealing.arn
  }

  rendered = {
    for name in ["node", "image-builder", "build-role", "controller"] : name => replace(replace(
      replace(replace(
        replace(replace(replace(replace(
          file("${path.module}/policy/${name}-policy.json"),
          "arn:aws:lambda:us-west-2:000000000000:network-connector:TFCONNECTOR", local.placeholders["arn:aws:lambda:us-west-2:000000000000:network-connector:TFCONNECTOR"]),
          "arn:aws:iam::000000000000:role/TFIMAGEBUILDER", local.placeholders["arn:aws:iam::000000000000:role/TFIMAGEBUILDER"]),
          "arn:aws:iam::000000000000:role/TFBUILDROLE", local.placeholders["arn:aws:iam::000000000000:role/TFBUILDROLE"]),
        "arn:aws:kms:us-west-2:000000000000:key/TFSEALINGKEY", local.placeholders["arn:aws:kms:us-west-2:000000000000:key/TFSEALINGKEY"]),
        "tfartifactbucket", aws_s3_bucket.artifacts.bucket),
      "tfcontextsbucket", aws_s3_bucket.contexts.bucket),
      "000000000000", local.account),
    "us-west-2", local.region)
  }
}

# A LAMBDA MICROVM'S ARNS ARE THE aws PARTITION'S ALONE (awspolicy refuses any other), so the module
# runs in no other.
check "partition" {
  assert {
    condition     = data.aws_partition.this.partition == "aws"
    error_message = "a browser deployment runs Lambda MicroVMs, which billet's grants name in the aws partition alone."
  }
}

# THE HOST'S ROLE carries the node's grant and, since the beta shape puts the control plane on the
# same host, the control plane's: its browser contexts' bucket and its sealing key.
data "aws_iam_policy_document" "host_trust" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["ec2.${data.aws_partition.this.dns_suffix}"]
    }
  }
}

resource "aws_iam_role" "host" {
  name               = "${var.name}-host"
  description        = "billet: the browser deployment's node, gateway and control plane"
  assume_role_policy = data.aws_iam_policy_document.host_trust.json

  tags = local.tags
}

resource "aws_iam_role_policy" "host_node" {
  name   = "node"
  role   = aws_iam_role.host.id
  policy = local.rendered["node"]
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
data "aws_iam_policy_document" "image_builder_trust" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "AWS"
      identifiers = [aws_iam_role.host.arn]
    }
  }
}

resource "aws_iam_role" "image_builder" {
  name               = "${var.name}-image-builder"
  description        = "billet: creates a browser golden's MicroVM image, and runs nothing"
  assume_role_policy = data.aws_iam_policy_document.image_builder_trust.json

  tags = local.tags
}

resource "aws_iam_role_policy" "image_builder" {
  name   = "image-builder"
  role   = aws_iam_role.image_builder.id
  policy = local.rendered["image-builder"]
}

# THE BUILD ROLE Lambda builds a golden's image as: it reads the code artifacts and nothing else.
data "aws_iam_policy_document" "build_trust" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["lambda.${data.aws_partition.this.dns_suffix}"]
    }

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [local.account]
    }
  }
}

resource "aws_iam_role" "build" {
  name               = "${var.name}-build"
  description        = "billet: what Lambda builds a browser golden's image as"
  assume_role_policy = data.aws_iam_policy_document.build_trust.json

  tags = local.tags
}

resource "aws_iam_role_policy" "build" {
  name   = "build"
  role   = aws_iam_role.build.id
  policy = local.rendered["build-role"]
}
