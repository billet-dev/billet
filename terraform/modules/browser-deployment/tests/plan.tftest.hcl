# Plan tests for what a browser-only deployment's isolation rests on (#2201): a VPC that answers no
# name, sessions that reach the gateway alone, a host no one reaches but through SSM, and grants that
# are the generator's with every placeholder replaced, in a region the renderings do not name.

mock_provider "aws" {
  mock_data "aws_caller_identity" {
    defaults = {
      account_id = "123456789012"
    }
  }

  mock_data "aws_region" {
    defaults = {
      region = "eu-west-1"
    }
  }

  mock_data "aws_partition" {
    defaults = {
      partition  = "aws"
      dns_suffix = "amazonaws.com"
    }
  }

  mock_data "aws_availability_zones" {
    defaults = {
      names = ["eu-west-1a", "eu-west-1b", "eu-west-1c"]
    }
  }

  mock_data "aws_ssm_parameter" {
    defaults = {
      insecure_value = "ami-0123456789abcdef0"
    }
  }

  # THE GRANTS INTERPOLATE THESE ARNS, so without known values the rendered documents are unknown at
  # plan time and every assertion on them unevaluable rather than false.
  mock_resource "aws_lambdacore_network_connector" {
    override_during = plan
    defaults = {
      arn = "arn:aws:lambda:eu-west-1:123456789012:network-connector:browsers-test"
    }
  }

  mock_resource "aws_kms_key" {
    override_during = plan
    defaults = {
      arn = "arn:aws:kms:eu-west-1:123456789012:key/11111111-2222-3333-4444-555555555555"
    }
  }
}

override_resource {
  target          = aws_iam_role.host
  override_during = plan
  values = {
    arn  = "arn:aws:iam::123456789012:role/browsers-test-host"
    name = "browsers-test-host"
  }
}

override_resource {
  target          = aws_iam_role.image_builder
  override_during = plan
  values = {
    arn = "arn:aws:iam::123456789012:role/browsers-test-image-builder"
  }
}

override_resource {
  target          = aws_iam_role.build
  override_during = plan
  values = {
    arn = "arn:aws:iam::123456789012:role/browsers-test-build"
  }
}

variables {
  name = "browsers-test"
}

run "the_vpc_answers_no_name" {
  command = plan

  assert {
    condition     = aws_vpc.this.enable_dns_support == false && aws_vpc.this.enable_dns_hostnames == false
    error_message = "the sessions' VPC answers names; the node refuses a connector whose VPC does"
  }
}

run "sessions_reach_the_gateway_alone" {
  command = plan

  assert {
    condition     = aws_vpc_security_group_egress_rule.sessions_to_gateway.cidr_ipv4 == "10.42.0.10/32"
    error_message = "the sessions' one egress rule is not to the gateway's address alone"
  }

  assert {
    condition     = aws_vpc_security_group_egress_rule.sessions_to_gateway.from_port == 3128 && aws_vpc_security_group_egress_rule.sessions_to_gateway.to_port == 3128 && aws_vpc_security_group_egress_rule.sessions_to_gateway.ip_protocol == "tcp"
    error_message = "the sessions' one egress rule is not TCP to the gateway's port alone"
  }

  assert {
    condition     = aws_instance.host.private_ip == "10.42.0.10"
    error_message = "the host is not at the address the sessions' rule names"
  }
}

run "the_host_is_reached_through_ssm_alone" {
  command = plan

  assert {
    condition     = alltrue([for r in aws_vpc_security_group_ingress_rule.host_gateway : r.from_port == 3128 && r.to_port == 3128])
    error_message = "the host admits something besides the gateway's port"
  }

  assert {
    condition     = length(aws_iam_role_policy_attachment.host_session_manager) == 1
    error_message = "the host's role cannot be reached through SSM Session Manager"
  }

  assert {
    condition     = aws_instance.host.metadata_options[0].http_tokens == "required"
    error_message = "the host's metadata service takes IMDSv1"
  }
}

run "every_grant_is_the_generators_with_its_placeholders_replaced" {
  command = plan

  assert {
    condition = alltrue([for p in [aws_iam_role_policy.host_node.policy, aws_iam_role_policy.host_controller.policy,
      aws_iam_role_policy.image_builder.policy, aws_iam_role_policy.build.policy] :
      !strcontains(p, "000000000000") && !strcontains(p, "us-west-2") && !strcontains(p, "TFCONNECTOR") &&
      !strcontains(p, "TFIMAGEBUILDER") && !strcontains(p, "TFBUILDROLE") && !strcontains(p, "TFSEALINGKEY") &&
    !strcontains(p, "tfartifactbucket") && !strcontains(p, "tfcontextsbucket")])
    error_message = "a grant still names a placeholder the module replaces"
  }

  assert {
    condition     = strcontains(aws_iam_role_policy.host_node.policy, "arn:aws:lambda:eu-west-1:123456789012:network-connector:browsers-test")
    error_message = "the node's grant does not pass this deployment's connector"
  }

  assert {
    condition     = strcontains(aws_iam_role_policy.host_node.policy, "arn:aws:lambda:eu-west-1:123456789012:microvm-image:billet-*")
    error_message = "the node's grant is not on this account's and region's billet images"
  }

  assert {
    condition     = strcontains(aws_iam_role_policy.host_node.policy, "arn:aws:iam::123456789012:role/browsers-test-image-builder")
    error_message = "the node's grant does not assume this deployment's image builder"
  }

  assert {
    condition     = strcontains(aws_iam_role_policy.host_controller.policy, "arn:aws:kms:eu-west-1:123456789012:key/11111111-2222-3333-4444-555555555555")
    error_message = "the control plane's grant is not on this deployment's sealing key"
  }

  assert {
    condition     = strcontains(aws_iam_role_policy.host_controller.policy, "arn:aws:s3:::browsers-test-contexts-123456789012/contexts/")
    error_message = "the control plane's grant is not on this deployment's contexts bucket"
  }

  assert {
    condition     = strcontains(aws_iam_role_policy.image_builder.policy, "arn:aws:iam::123456789012:role/browsers-test-build")
    error_message = "the image builder does not pass this deployment's build role"
  }
}

run "the_image_builder_is_trusted_by_the_host_alone" {
  command = plan

  assert {
    condition     = strcontains(aws_iam_role.image_builder.assume_role_policy, "arn:aws:iam::123456789012:role/browsers-test-host") && !strcontains(aws_iam_role.image_builder.assume_role_policy, "Service")
    error_message = "the image builder trusts something besides the host's role"
  }
}

run "contexts_are_versioned_and_expire" {
  command = plan

  assert {
    condition     = aws_s3_bucket_versioning.contexts.versioning_configuration[0].status == "Enabled"
    error_message = "the contexts bucket is not versioned, which billet check's retention check asks"
  }

  assert {
    condition     = aws_s3_bucket_lifecycle_configuration.contexts.rule[0].noncurrent_version_expiration[0].noncurrent_days == 30
    error_message = "a context's superseded version is not expired"
  }
}

run "the_host_names_its_resolvers" {
  command = plan

  assert {
    condition     = strcontains(aws_instance.host.user_data, "DNS=1.1.1.1 8.8.8.8")
    error_message = "the host names no resolver, though the VPC answers none"
  }
}

run "a_name_that_is_not_one_is_refused" {
  command = plan

  variables {
    name = "Browsers"
  }

  expect_failures = [var.name]
}
