# THE CONNECTOR'S OPERATOR, the role Lambda assumes to make the connector's network interfaces in the
# connector's subnets. The measurements' operator (2026-12-12 and 13), whose connector made its
# interfaces and carried sessions, held these actions and was trusted by lambda.amazonaws.com; the
# provider's documentation names network-connectors.lambda.amazonaws.com. Both are trusted, until a
# run says which Lambda assumes it as (#2201).
data "aws_iam_policy_document" "connector_trust" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com", "network-connectors.lambda.amazonaws.com"]
    }

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [data.aws_caller_identity.this.account_id]
    }
  }
}

resource "aws_iam_role" "connector" {
  name               = "${var.name}-connector"
  description        = "billet: makes the browser sessions' egress connector's network interfaces"
  assume_role_policy = data.aws_iam_policy_document.connector_trust.json

  tags = local.tags
}

data "aws_iam_policy_document" "connector" {
  statement {
    sid = "ConnectorInterfaces"
    actions = [
      "ec2:CreateNetworkInterface",
      "ec2:DeleteNetworkInterface",
      "ec2:DescribeNetworkInterfaces",
      "ec2:DescribeSubnets",
      "ec2:DescribeSecurityGroups",
      "ec2:DescribeVpcs",
      "ec2:AssignPrivateIpAddresses",
      "ec2:UnassignPrivateIpAddresses",
      "ec2:CreateTags",
      "ec2:CreateNetworkInterfacePermission",
    ]
    # ON NO NARROWER RESOURCE: the interfaces are made by Lambda in this deployment's subnets, which
    # only this deployment's connector names.
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "connector" {
  name   = "connector"
  role   = aws_iam_role.connector.id
  policy = data.aws_iam_policy_document.connector.json
}

# THE SESSIONS' EGRESS CONNECTOR. The node proves it at every registration and session start: ACTIVE,
# its subnets in one VPC, the VPC answering no name, its groups letting out TCP to the gateway alone.
# Its interfaces outlive its delete by about 40 s (measured), which a destroy waits out on the
# subnets and the group.
resource "aws_lambdacore_network_connector" "sessions" {
  name          = var.name
  operator_role = aws_iam_role.connector.arn

  configuration {
    vpc_egress_configuration {
      associated_compute_resource_types = ["MicroVm"]
      network_protocol                  = "IPv4"
      subnet_ids                        = aws_subnet.connector[*].id
      security_group_ids                = [aws_security_group.sessions.id]
    }
  }

  depends_on = [aws_iam_role_policy.connector, aws_vpc_security_group_egress_rule.sessions_to_gateway]
}
