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
      names = ["eu-west-1c", "eu-west-1a", "eu-west-1b"]
    }
  }

  # THE HOST'S TYPE IS SOLD IN b AND c ALONE, so the host's zone is b, the first that sells it
  # sorted, and the connector's second the first other standard zone, a.
  mock_data "aws_ec2_instance_type_offerings" {
    defaults = {
      locations = ["eu-west-1c", "eu-west-1b"]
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

# DISTINCT IDS FOR WHAT THE CONNECTOR AND THE HOST NAME, so an assertion can tell one from another.
override_resource {
  target          = aws_security_group.sessions
  override_during = plan
  values          = { id = "sg-0sessions" }
}

override_resource {
  target          = aws_security_group.host
  override_during = plan
  values          = { id = "sg-0host" }
}

override_resource {
  target          = aws_subnet.host
  override_during = plan
  values          = { id = "subnet-0host" }
}

override_resource {
  target          = aws_subnet.connector[0]
  override_during = plan
  values          = { id = "subnet-0connector0" }
}

override_resource {
  target          = aws_subnet.connector[1]
  override_during = plan
  values          = { id = "subnet-0connector1" }
}

# THE BACKUPS' KEY, THE HOST, ITS ADDRESS AND ITS VOLUME BY VALUES OF THEIR OWN, so the backups'
# grant and the converge's inventory can be told from the sealing key's and from unknowns.
override_resource {
  target          = aws_kms_key.backups
  override_during = plan
  values = {
    arn = "arn:aws:kms:eu-west-1:123456789012:key/99999999-8888-7777-6666-555555555555"
  }
}

override_resource {
  target          = aws_instance.host
  override_during = plan
  values          = { id = "i-0host", instance_state = "running" }
}

override_resource {
  target          = aws_eip.host
  override_during = plan
  values          = { public_ip = "198.51.100.7" }
}

override_resource {
  target          = aws_ebs_volume.state
  override_during = plan
  values          = { id = "vol-0state" }
}

# THE IDENTITY A NEW DEPLOYMENT IS GIVEN (#2367), fixed so a plan can read it.
mock_provider "random" {}

override_resource {
  target          = random_id.deployment
  override_during = plan
  values          = { hex = "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e" }
}

# THE IDENTITY FIXED AT THE FIRST APPLY, as its state would hold it: the one the module chose.
override_resource {
  target          = terraform_data.deployment_id
  override_during = plan
  values          = { output = "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e" }
}

variables {
  name           = "browsers-test"
  billet_version = "v0.79.0"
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
    condition = length(aws_vpc_security_group_ingress_rule.host_gateway) == 2 && alltrue([for i, r in aws_vpc_security_group_ingress_rule.host_gateway :
      r.from_port == 3128 && r.to_port == 3128 && r.ip_protocol == "tcp" && r.cidr_ipv4 == ["10.42.1.0/24", "10.42.2.0/24"][i]
    ])
    error_message = "the host admits something besides TCP to the gateway's port from the connector's subnets"
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.host_edge) == 0
    error_message = "the host's edge is open though no address was asked for"
  }

  assert {
    condition     = aws_subnet.host.map_public_ip_on_launch == false
    error_message = "the host's subnet gives an instance a public address of its own beside the Elastic IP"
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
      !strcontains(p, "000000000000") && !strcontains(p, "us-west-2") && length(regexall("TF[A-Z]+|tf[a-z]+bucket", p)) == 0 &&
    !strcontains(p, "decafbad")])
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

run "the_vpc_names_its_resolvers" {
  command = plan

  assert {
    condition     = aws_vpc_dhcp_options.this.domain_name_servers == tolist(["1.1.1.1", "8.8.8.8"])
    error_message = "the VPC's DHCP options name no public resolver, though the VPC answers no name"
  }
}

run "the_connector_carries_sessions_alone" {
  command = plan

  assert {
    condition     = aws_lambdacore_network_connector.sessions.configuration[0].vpc_egress_configuration[0].security_group_ids == toset(["sg-0sessions"])
    error_message = "the connector's interfaces carry a group besides the sessions'"
  }

  assert {
    condition     = aws_lambdacore_network_connector.sessions.configuration[0].vpc_egress_configuration[0].subnet_ids == toset(["subnet-0connector0", "subnet-0connector1"])
    error_message = "the connector is not in two subnets of its own, apart from the host's"
  }

  assert {
    condition     = length(aws_lambdacore_network_connector.sessions.configuration[0].vpc_egress_configuration[0].associated_compute_resource_types) == 1 && contains(aws_lambdacore_network_connector.sessions.configuration[0].vpc_egress_configuration[0].associated_compute_resource_types, "MicroVm")
    error_message = "the connector is for something besides MicroVMs"
  }
}

run "the_zones_are_standard_sorted_and_sell_the_host" {
  command = plan

  assert {
    condition     = aws_subnet.host.availability_zone == "eu-west-1b" && aws_subnet.connector[0].availability_zone == "eu-west-1b" && aws_subnet.connector[1].availability_zone == "eu-west-1a"
    error_message = "the host's zone is not the first sorted one that sells its type, or the connector's second not the next standard zone"
  }
}

run "trust_carries_no_unmeasured_condition" {
  command = plan

  assert {
    condition     = !strcontains(aws_iam_role.connector.assume_role_policy, "Condition") && !strcontains(aws_iam_role.build.assume_role_policy, "Condition")
    error_message = "a trust policy carries a condition no run measured Lambda sending"
  }
}

run "the_buckets_are_private" {
  command = plan

  assert {
    condition = alltrue([for b in [aws_s3_bucket_public_access_block.artifacts, aws_s3_bucket_public_access_block.contexts] :
    b.block_public_acls && b.block_public_policy && b.ignore_public_acls && b.restrict_public_buckets])
    error_message = "a bucket's public access is not blocked"
  }
}

run "billet_config_names_what_billet_reads" {
  command = plan

  assert {
    condition = (
      yamldecode(output.billet_config).node.lambda_microvm.egress_connector == "arn:aws:lambda:eu-west-1:123456789012:network-connector:browsers-test" &&
      yamldecode(output.billet_config).node.lambda_microvm.gateway.address == "10.42.0.10:3128" &&
      yamldecode(output.billet_config).node.lambda_microvm.build.builder_role == "arn:aws:iam::123456789012:role/browsers-test-image-builder" &&
      yamldecode(output.billet_config).node.lambda_microvm.build.role == "arn:aws:iam::123456789012:role/browsers-test-build" &&
      yamldecode(output.billet_config).node.lambda_microvm.build.artifact_bucket == "browsers-test-artifacts-123456789012" &&
      yamldecode(output.billet_config).node.lambda_microvm.build.base_image == "arn:aws:lambda:eu-west-1:aws:microvm-image:al2023-1" &&
      yamldecode(output.billet_config).server.jobs == false &&
      yamldecode(output.billet_config).release.version == "v0.79.0" &&
      yamldecode(output.billet_config).release.automatic == false &&
      !contains(keys(yamldecode(output.billet_config).release), "channel") &&
      yamldecode(output.billet_config).server.browsers.contexts.store.s3.prefix == "contexts"
    )
    error_message = "billet_config does not name what billet.yaml's keys take"
  }
}

run "the_edge_opens_only_where_asked" {
  command = plan

  variables {
    edge_ingress_cidrs = ["198.51.100.0/24"]
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.host_edge) == 1 && aws_vpc_security_group_ingress_rule.host_edge["198.51.100.0/24"].from_port == 443
    error_message = "the edge did not open to exactly the address asked for"
  }
}

# A NAME SPELLED WITH THE RENDERINGS' REGION KEEPS IT: the account and the region are replaced before
# any real value is put in, so a deployment named browsers-us-west-2 in eu-west-1 is not renamed.
run "a_name_with_the_placeholder_region_is_kept" {
  command = plan

  variables {
    name = "browsers-us-west-2"
  }

  assert {
    condition     = strcontains(aws_iam_role_policy.build.policy, "arn:aws:s3:::browsers-us-west-2-artifacts-123456789012/") && strcontains(aws_iam_role_policy.host_controller.policy, "arn:aws:s3:::browsers-us-west-2-contexts-123456789012/contexts/")
    error_message = "a deployment named with us-west-2 had its name rewritten in its grants"
  }
}

run "a_name_that_is_not_one_is_refused" {
  command = plan

  variables {
    name = "Browsers"
  }

  expect_failures = [var.name]
}

run "a_version_that_is_not_a_release_is_refused" {
  command = plan

  variables {
    billet_version = "stable"
  }

  expect_failures = [var.billet_version]
}

run "the_state_volume_is_kept_with_the_host" {
  command = plan

  assert {
    condition     = aws_ebs_volume.state.encrypted && aws_ebs_volume.state.availability_zone == aws_subnet.host.availability_zone && aws_ebs_volume.state.size == 20
    error_message = "the state volume is not encrypted, or not in the host's zone"
  }

  assert {
    condition     = aws_volume_attachment.state.stop_instance_before_detaching && aws_volume_attachment.state.device_name == "/dev/sdf"
    error_message = "the state volume can be detached from a running host"
  }
}

run "named_zones_are_used" {
  command = plan

  variables {
    availability_zones = ["eu-west-1c", "eu-west-1a"]
  }

  assert {
    condition     = aws_subnet.host.availability_zone == "eu-west-1c" && aws_subnet.connector[1].availability_zone == "eu-west-1a"
    error_message = "the zones named were not the ones used"
  }
}

run "a_host_zone_that_sells_no_host_is_refused" {
  command = plan

  variables {
    availability_zones = ["eu-west-1a", "eu-west-1b"]
  }

  expect_failures = [aws_instance.host]
}

run "a_zone_not_of_the_region_is_refused" {
  command = plan

  variables {
    availability_zones = ["eu-west-1b", "eu-west-1-wl1-dub-wlz-1"]
  }

  expect_failures = [aws_subnet.host]
}

run "one_zone_twice_is_refused" {
  command = plan

  variables {
    availability_zones = ["eu-west-1b", "eu-west-1b"]
  }

  expect_failures = [aws_subnet.host]
}

run "a_type_sold_nowhere_is_refused_in_words" {
  command = plan

  override_data {
    target = data.aws_ec2_instance_type_offerings.host
    values = { locations = [] }
  }

  expect_failures = [aws_instance.host]
}

run "an_edge_on_the_gateways_port_is_refused" {
  command = plan

  variables {
    edge_port = 3128
  }

  expect_failures = [var.edge_port]
}

run "an_edge_address_not_written_as_its_network_is_refused" {
  command = plan

  variables {
    edge_ingress_cidrs = ["198.51.100.5/24"]
  }

  expect_failures = [var.edge_ingress_cidrs]
}

run "a_name_spelling_a_placeholder_is_refused" {
  command = plan

  variables {
    name = "tfcontextsbucket"
  }

  expect_failures = [var.name]
}

# A NAMED ZONE THE REGION HAS, IMPAIRED NOW, IS NOT REFUSED: the subnets are judged against the
# region's standard zones in every state, not the zones available at this plan.
run "a_named_zone_impaired_now_is_not_refused" {
  command = plan

  override_data {
    target = data.aws_availability_zones.usable
    values = { names = ["eu-west-1b", "eu-west-1c"] }
  }

  variables {
    availability_zones = ["eu-west-1b", "eu-west-1a"]
  }

  assert {
    condition     = aws_subnet.host.availability_zone == "eu-west-1b" && aws_subnet.connector[1].availability_zone == "eu-west-1a"
    error_message = "a standard zone of the region not available now refused the plan"
  }
}

# EVERY EC2 DESCRIPTION IN EC2'S SET: CreateSecurityGroup refuses a description holding any other
# character (measured 2026-12-17, an apostrophe, 400 InvalidParameterValue), which no mocked plan
# sees, so the strings are held to the set here.
run "ec2_descriptions_are_in_ec2s_set" {
  command = plan

  # THE EDGE OPEN ON ITS OWN PORT, and a port added, so its rules exist to be held to the set too.
  variables {
    edge_ingress_cidrs = ["198.51.100.0/24", "203.0.113.0/24"]
    edge_port          = 8443
    egress_tcp_ports   = [7844]
  }

  assert {
    condition = alltrue([for d in concat(
      [aws_security_group.sessions.description, aws_security_group.host.description,
      aws_vpc_security_group_egress_rule.sessions_to_gateway.description, aws_vpc_security_group_egress_rule.host_out_ntp.description],
      [for r in aws_vpc_security_group_egress_rule.host_out_tcp : r.description],
      [for r in aws_vpc_security_group_egress_rule.host_out_dns : r.description],
      [for r in aws_vpc_security_group_egress_rule.host_out_edge : r.description],
      [for r in aws_vpc_security_group_ingress_rule.host_gateway : r.description],
      [for r in aws_vpc_security_group_ingress_rule.host_edge : r.description],
    ) : can(regex("^[a-zA-Z0-9. _:/()#,@+=&;{}!$*\\[\\]-]*$", d))])
    error_message = "a security group's or a rule's description holds a character EC2 refuses"
  }
}

# THE BACKUPS (#2237): billet-backup.timer's archives leave the host for a bucket of the module's own,
# versioned with its superseded objects expired, private, TLS alone, under a key of its own, which
# the control plane may put to and read from under backups/ and never delete from.
run "backups_are_kept_off_the_host_and_never_deleted_by_it" {
  command = plan

  # A RETENTION OTHER THAN THE CONTEXTS', so the backups' rule is seen to read its own.
  variables {
    backup_noncurrent_days = 45
  }

  assert {
    condition     = aws_s3_bucket_versioning.backups.versioning_configuration[0].status == "Enabled"
    error_message = "the backups bucket is not versioned, so an archive overwritten would be gone"
  }

  assert {
    condition = (
      length(aws_s3_bucket_lifecycle_configuration.backups.rule) == 2 &&
      aws_s3_bucket_lifecycle_configuration.backups.rule[0].status == "Enabled" &&
      aws_s3_bucket_lifecycle_configuration.backups.rule[0].noncurrent_version_expiration[0].noncurrent_days == 45 &&
      aws_s3_bucket_lifecycle_configuration.backups.rule[0].expiration[0].days == 90
    )
    error_message = "an archive is not expired after backup_retention_days (90 by default), or a superseded one after backup_noncurrent_days"
  }

  assert {
    condition = (
      aws_s3_bucket_lifecycle_configuration.backups.rule[1].id == "expired-delete-markers" &&
      aws_s3_bucket_lifecycle_configuration.backups.rule[1].status == "Enabled" &&
      aws_s3_bucket_lifecycle_configuration.backups.rule[1].expiration[0].expired_object_delete_marker == true
    )
    error_message = "the delete markers an archive's expiry leaves are never removed"
  }

  assert {
    condition = (
      one(aws_s3_bucket_server_side_encryption_configuration.backups.rule).apply_server_side_encryption_by_default[0].sse_algorithm == "aws:kms" &&
      one(aws_s3_bucket_server_side_encryption_configuration.backups.rule).apply_server_side_encryption_by_default[0].kms_master_key_id == "arn:aws:kms:eu-west-1:123456789012:key/99999999-8888-7777-6666-555555555555"
    )
    error_message = "the backups bucket is not encrypted under its own key"
  }

  assert {
    condition = (
      aws_s3_bucket_public_access_block.backups.block_public_acls && aws_s3_bucket_public_access_block.backups.block_public_policy &&
      aws_s3_bucket_public_access_block.backups.ignore_public_acls && aws_s3_bucket_public_access_block.backups.restrict_public_buckets &&
      one(jsondecode(aws_s3_bucket_policy.backups.policy).Statement).Effect == "Deny" &&
      one(jsondecode(aws_s3_bucket_policy.backups.policy).Statement).Principal == "*" &&
      one(jsondecode(aws_s3_bucket_policy.backups.policy).Statement).Action == "s3:*" &&
      toset(one(jsondecode(aws_s3_bucket_policy.backups.policy).Statement).Resource) == toset(["arn:aws:s3:::browsers-test-backups-123456789012", "arn:aws:s3:::browsers-test-backups-123456789012/*"]) &&
      one(jsondecode(aws_s3_bucket_policy.backups.policy).Statement).Condition.Bool["aws:SecureTransport"] == "false"
    )
    error_message = "the backups bucket is not private, or does not deny plain HTTP"
  }

  # THE GENERATOR'S STATEMENTS, BY THEIR IDS: the backups bucket's objects put and read alone, its
  # list, its key through S3, and the sealing key's statement still the sealing key's.
  assert {
    condition = (
      one([for st in jsondecode(aws_iam_role_policy.host_controller.policy).Statement : st if st.Sid == "BilletBackupObjects"]).Resource == ["arn:aws:s3:::browsers-test-backups-123456789012/backups/*"] &&
      toset(one([for st in jsondecode(aws_iam_role_policy.host_controller.policy).Statement : st if st.Sid == "BilletBackupObjects"]).Action) == toset(["s3:GetObject", "s3:PutObject"]) &&
      one([for st in jsondecode(aws_iam_role_policy.host_controller.policy).Statement : st if st.Sid == "BilletBackupList"]).Resource == ["arn:aws:s3:::browsers-test-backups-123456789012"] &&
      one([for st in jsondecode(aws_iam_role_policy.host_controller.policy).Statement : st if st.Sid == "BilletBackupKMSUse"]).Resource == ["arn:aws:kms:eu-west-1:123456789012:key/99999999-8888-7777-6666-555555555555"] &&
      one([for st in jsondecode(aws_iam_role_policy.host_controller.policy).Statement : st if st.Sid == "BilletSealingKeys"]).Resource == ["arn:aws:kms:eu-west-1:123456789012:key/11111111-2222-3333-4444-555555555555"]
    )
    error_message = "the control plane's grant is not this deployment's backups bucket and key, or the keys are swapped"
  }

  # EVERY S3 ACTION THE HOST'S ROLE IS ALLOWED, in both its policies, is one of these on one of its
  # own buckets: so no delete reaches the backups bucket, by name or by a wildcard.
  assert {
    condition = alltrue(flatten([for p in [aws_iam_role_policy.host_node.policy, aws_iam_role_policy.host_controller.policy] : [
      for st in jsondecode(p).Statement : [
        for a in flatten([st.Action]) : (
          !startswith(lower(a), "s3:") ||
          (contains(["s3:getobject", "s3:putobject", "s3:listbucket", "s3:getbucketversioning", "s3:getlifecycleconfiguration"], lower(a)) ||
          (lower(a) == "s3:deleteobject" && alltrue([for r in flatten([st.Resource]) : strcontains(r, "-contexts-")])))
        ) && !(startswith(lower(a), "s3:") && anytrue([for r in flatten([st.Resource]) : r == "*" || endswith(r, ":::*")]))
      ] if st.Effect == "Allow"
    ]]))
    error_message = "the host's role is allowed an S3 action beyond reading and putting its own buckets' objects, or a delete outside the contexts bucket"
  }

  assert {
    condition = (
      yamldecode(output.billet_config).backup.s3.bucket == "browsers-test-backups-123456789012" &&
      yamldecode(output.billet_config).backup.s3.region == "eu-west-1" &&
      yamldecode(output.billet_config).backup.s3.prefix == "backups" &&
      yamldecode(output.billet_config).backup.s3.kms_key_id == "arn:aws:kms:eu-west-1:123456789012:key/99999999-8888-7777-6666-555555555555"
    )
    error_message = "billet_config does not send the archives to the backups bucket under its key"
  }
}

# AN OPERATOR WHO KEEPS EVERY ARCHIVE says so: null expires no current archive and leaves no rule
# for delete markers no expiry makes.
run "backups_kept_for_good_expire_none" {
  command = plan

  variables {
    backup_retention_days = null
  }

  assert {
    condition = (
      length(aws_s3_bucket_lifecycle_configuration.backups.rule) == 1 &&
      length(aws_s3_bucket_lifecycle_configuration.backups.rule[0].expiration) == 0 &&
      aws_s3_bucket_lifecycle_configuration.backups.rule[0].noncurrent_version_expiration[0].noncurrent_days == 30
    )
    error_message = "backup_retention_days = null still expires current archives"
  }
}

run "a_retention_under_thirty_days_is_refused" {
  command = plan

  variables {
    backup_retention_days = 29
  }

  expect_failures = [var.backup_retention_days]
}

run "a_fractional_backup_retention_is_refused" {
  command = plan

  variables {
    backup_retention_days = 30.5
  }

  expect_failures = [var.backup_retention_days]
}

run "a_fractional_retention_is_refused" {
  command = plan

  variables {
    backup_noncurrent_days = 1.5
  }

  expect_failures = [var.backup_noncurrent_days]
}

# THE CONVERGE'S INVENTORY (#2238) is this host's: the state volume mounted at server.state_dir and
# the node's state on the root disk, its gateway's addresses and deny the host's own, its backup the
# same block billet_config carries, and nothing else, so no field the host role does not take, and
# no secret, can ride along.
run "the_converge_inventory_is_this_hosts" {
  command = plan

  assert {
    condition = toset(keys(output.converge_inventory)) == toset([
      "ansible_connection", "ansible_aws_ssm_instance_id", "ansible_aws_ssm_region", "billet_version",
      "billet_firecracker_enabled", "billet_ceph_enabled", "billet_ledger_volume_id", "billet_gateway_config",
    "billet_gateway_host_addresses", "billet_config"])
    error_message = "the inventory carries a field the host role does not take, or lacks one"
  }

  assert {
    condition = (
      output.converge_inventory.ansible_connection == "amazon.aws.aws_ssm" &&
      output.converge_inventory.ansible_aws_ssm_instance_id == "i-0host" &&
      output.converge_inventory.ansible_aws_ssm_region == "eu-west-1" &&
      output.converge_inventory.billet_version == "v0.79.0" &&
      output.converge_inventory.billet_firecracker_enabled == false &&
      output.converge_inventory.billet_ceph_enabled == false &&
      output.converge_inventory.billet_ledger_volume_id == "vol-0state"
    )
    error_message = "the inventory does not name this host, its release or its state volume"
  }

  assert {
    condition = (
      output.converge_inventory.billet_gateway_config.listen == "10.42.0.10:3128" &&
      output.converge_inventory.billet_gateway_config.listen == output.converge_inventory.billet_config.node.lambda_microvm.gateway.address &&
      output.converge_inventory.billet_gateway_config.node_uid == 0 &&
      join(",", output.converge_inventory.billet_gateway_config.resolvers) == "1.1.1.1:53,8.8.8.8:53" &&
      join(",", output.converge_inventory.billet_gateway_config.deny) == "198.51.100.7/32" &&
      join(",", output.converge_inventory.billet_gateway_host_addresses) == "10.42.0.10/32,198.51.100.7/32"
    )
    error_message = "the inventory's gateway is not the node's, or does not deny this host's own addresses"
  }

  assert {
    condition = (
      output.converge_inventory.billet_config.server.state_dir == "/var/lib/billet/server" &&
      output.converge_inventory.billet_config.node.state_dir == "/var/lib/billet/node" &&
      output.converge_inventory.billet_config.node.lock_dir == "/run/billet/locks" &&
      output.converge_inventory.billet_config.release.automatic == false &&
      jsonencode(output.converge_inventory.billet_config.backup) == jsonencode(yamldecode(output.billet_config).backup) &&
      startswith(output.converge_inventory.billet_config.node.lambda_microvm.build.billet, "/opt/billet/") &&
      !contains(keys(output.converge_inventory.billet_config), "images")
    )
    error_message = "the inventory's billet.yaml is not the one the host role converges, or accepts a licence it was not given"
  }

  assert {
    condition     = !strcontains(jsonencode(output.converge_inventory), "arn:aws:kms:eu-west-1:123456789012:key/11111111-2222-3333-4444-555555555555")
    error_message = "the inventory carries the sealing key, which only billet sealing key init is given"
  }
}

run "an_inventory_without_session_manager_names_no_connection" {
  command = plan

  variables {
    session_manager = false
  }

  assert {
    condition     = length([for k in keys(output.converge_inventory) : k if startswith(k, "ansible_")]) == 0
    error_message = "the inventory names an SSM connection the module does not grant"
  }
}

run "an_accepted_licence_is_in_the_inventory" {
  command = plan

  variables {
    image_components_accepted = ["google-chrome"]
  }

  assert {
    condition     = join(",", output.converge_inventory.billet_config.images.accept) == "google-chrome"
    error_message = "a licence the operator accepted is not in the inventory's billet.yaml"
  }
}

# THE ROOT VOLUME CARRIES THE DEPLOYMENT'S TAGS, the caller's among them, as the instance and the
# state volume do: it holds the node's state and the local backup archives.
run "the_root_volume_carries_the_deployments_tags" {
  command = plan

  variables {
    tags = { team = "browsers" }
  }

  assert {
    condition = (
      aws_instance.host.root_block_device[0].tags["team"] == "browsers" &&
      aws_instance.host.root_block_device[0].tags["billet:deployment"] == var.name &&
      aws_instance.host.root_block_device[0].tags["Name"] == "${var.name}-root"
    )
    error_message = "the host's root volume does not carry the deployment's and the caller's tags"
  }

  assert {
    condition     = length(aws_instance.host.volume_tags == null ? {} : aws_instance.host.volume_tags) == 0
    error_message = "the host names volume_tags, which would fight the state volume's attachment over its tags"
  }
}

# THE HOST LETS OUT WHAT IT NEEDS AND NO MORE: TCP 443 and 80 anywhere, DNS to its resolvers alone over
# UDP and TCP, NTP anywhere, each rule the host's group's; its own edge at its Elastic IP only where
# edge_port is not already let out.
run "the_host_lets_out_what_it_needs_alone" {
  command = plan

  assert {
    condition = length(aws_vpc_security_group_egress_rule.host_out_tcp) == 2 && alltrue([for k, r in aws_vpc_security_group_egress_rule.host_out_tcp :
      contains(["443", "80"], k) && r.ip_protocol == "tcp" && r.from_port == tonumber(k) && r.to_port == tonumber(k) && r.cidr_ipv4 == "0.0.0.0/0" && r.security_group_id == "sg-0host"
    ])
    error_message = "the host's group does not let out TCP 443 and 80 alone, each a port of its own"
  }

  assert {
    condition = length(aws_vpc_security_group_egress_rule.host_out_dns) == 4 && alltrue([for k, r in aws_vpc_security_group_egress_rule.host_out_dns :
      r.from_port == 53 && r.to_port == 53 && contains(["udp", "tcp"], r.ip_protocol) && contains(["1.1.1.1/32", "8.8.8.8/32"], r.cidr_ipv4) && k == "${r.ip_protocol}/${trimsuffix(r.cidr_ipv4, "/32")}" && r.security_group_id == "sg-0host"
    ])
    error_message = "the host's group's DNS is not UDP and TCP 53 to each resolver alone"
  }

  assert {
    condition     = aws_vpc_security_group_egress_rule.host_out_ntp.ip_protocol == "udp" && aws_vpc_security_group_egress_rule.host_out_ntp.from_port == 123 && aws_vpc_security_group_egress_rule.host_out_ntp.to_port == 123 && aws_vpc_security_group_egress_rule.host_out_ntp.cidr_ipv4 == "0.0.0.0/0" && aws_vpc_security_group_egress_rule.host_out_ntp.security_group_id == "sg-0host"
    error_message = "the host's group's NTP is not UDP 123 anywhere"
  }

  # THE EDGE ON 443, the default, is let out by the 443 rule already.
  assert {
    condition     = length(aws_vpc_security_group_egress_rule.host_out_edge) == 0
    error_message = "the host has a rule of its own to its edge on 443, which 443 anywhere already lets out"
  }
}

# A PORT ADDED, AND THE EDGE ON ONE OF ITS OWN: egress_tcp_ports' port is let out anywhere, and the
# edge's port to the host's Elastic IP alone.
run "an_added_port_and_the_edge_on_its_own_port" {
  command = plan

  variables {
    edge_port        = 8443
    egress_tcp_ports = [7844, 443]
  }

  assert {
    condition     = toset(keys(aws_vpc_security_group_egress_rule.host_out_tcp)) == toset(["443", "80", "7844"])
    error_message = "egress_tcp_ports' 7844 is not let out beside 443 and 80, once each"
  }

  assert {
    condition = alltrue([for r in [aws_vpc_security_group_egress_rule.host_out_tcp["7844"]] :
      r.ip_protocol == "tcp" && r.from_port == 7844 && r.to_port == 7844 && r.cidr_ipv4 == "0.0.0.0/0" && r.security_group_id == "sg-0host"
    ])
    error_message = "egress_tcp_ports' 7844 is not TCP 7844 anywhere from the host's group"
  }

  assert {
    condition = length(aws_vpc_security_group_egress_rule.host_out_edge) == 1 && alltrue([for r in aws_vpc_security_group_egress_rule.host_out_edge :
      r.ip_protocol == "tcp" && r.from_port == 8443 && r.to_port == 8443 && r.cidr_ipv4 == "198.51.100.7/32" && r.security_group_id == "sg-0host"
    ])
    error_message = "the edge on 8443 is not let out as TCP 8443 to the Elastic IP alone"
  }
}

# A GATEWAY OF ITS OWN REACHES AN EDGE ON ANOTHER PORT, at the host's own address alone, where it
# presents each session's egress probe; on 443 its rule anywhere already does.
run "a_gateway_of_its_own_reaches_an_edge_on_8443_at_the_host_alone" {
  command = plan

  variables {
    gateway_instance = true
    edge_port        = 8443
  }

  override_resource {
    target          = aws_security_group.gateway[0]
    override_during = plan
    values          = { id = "sg-0gateway" }
  }

  override_resource {
    target          = aws_eip.host_own[0]
    override_during = plan
    values          = { public_ip = "198.51.100.8" }
  }

  assert {
    condition = length(aws_vpc_security_group_egress_rule.gateway_out_edge) == 1 && alltrue([for r in aws_vpc_security_group_egress_rule.gateway_out_edge :
      r.ip_protocol == "tcp" && r.from_port == 8443 && r.to_port == 8443 && r.cidr_ipv4 == "198.51.100.8/32" && r.security_group_id == "sg-0gateway"
    ])
    error_message = "the gateway's instance is not let out to the edge on 8443 at the host's own address alone"
  }

  # IN EC2'S SET, as ec2_descriptions_are_in_ec2s_set holds every other: the rule exists only here.
  assert {
    condition     = alltrue([for r in aws_vpc_security_group_egress_rule.gateway_out_edge : can(regex("^[a-zA-Z0-9. _:/()#,@+=&;{}!$*\\[\\]-]*$", r.description))])
    error_message = "the gateway's edge rule's description holds a character EC2 refuses"
  }
}

run "a_gateway_of_its_own_needs_no_edge_rule_on_443" {
  command = plan

  variables {
    gateway_instance = true
  }

  assert {
    condition     = length(aws_vpc_security_group_egress_rule.gateway_out_edge) == 0
    error_message = "the edge on 443 has a rule of its own though the gateway's 443 is let out anywhere"
  }
}

# AN EDGE PORT egress_tcp_ports ALREADY LETS OUT anywhere has no rule of its own.
run "an_edge_port_already_let_out_has_no_rule_of_its_own" {
  command = plan

  variables {
    edge_port        = 8443
    egress_tcp_ports = [8443]
  }

  assert {
    condition     = length(aws_vpc_security_group_egress_rule.host_out_edge) == 0
    error_message = "the edge's port has a rule of its own though egress_tcp_ports lets it out anywhere"
  }
}

# A RESOLVER NAMED TWICE is one pair of rules, and the plan holds.
run "a_resolver_named_twice_is_one_pair_of_rules" {
  command = plan

  variables {
    resolvers = ["1.1.1.1", "1.1.1.1"]
  }

  assert {
    condition     = toset(keys(aws_vpc_security_group_egress_rule.host_out_dns)) == toset(["udp/1.1.1.1", "tcp/1.1.1.1"])
    error_message = "a resolver named twice is not one pair of DNS rules"
  }
}

# A PORT THAT IS NOT ONE IS REFUSED, each way of not being one alone.
run "port_zero_is_refused" {
  command = plan

  variables {
    egress_tcp_ports = [0]
  }

  expect_failures = [var.egress_tcp_ports]
}

run "a_port_past_65535_is_refused" {
  command = plan

  variables {
    egress_tcp_ports = [65536]
  }

  expect_failures = [var.egress_tcp_ports]
}

run "a_fractional_port_is_refused" {
  command = plan

  variables {
    egress_tcp_ports = [443.5]
  }

  expect_failures = [var.egress_tcp_ports]
}

# MORE RESOLVERS THAN A VPC'S DHCP OPTIONS NAME ARE REFUSED.
run "five_resolvers_are_refused" {
  command = plan

  variables {
    resolvers = ["1.1.1.1", "1.0.0.1", "8.8.8.8", "8.8.4.4", "9.9.9.9"]
  }

  expect_failures = [var.resolvers]
}

# THE GATEWAY ON THE HOST, the default: no instance of its own, the host at .10 admitting the
# sessions, the Elastic IP the host's.
run "the_gateway_is_on_the_host_by_default" {
  command = plan

  assert {
    condition = (length(aws_instance.gateway) == 0 && length(aws_security_group.gateway) == 0 && length(aws_eip.host_own) == 0 &&
      length(aws_iam_role.gateway) == 0 && length(aws_vpc_security_group_egress_rule.host_out_control) == 0 &&
    output.gateway_instance_id == null && output.gateway_converge_inventory == null)
    error_message = "a gateway instance, or something of one, is planned though gateway_instance is off"
  }

  assert {
    condition     = aws_instance.host.private_ip == "10.42.0.10" && aws_eip_association.host.instance_id == "i-0host" && output.host_address == "198.51.100.7"
    error_message = "the host is not the gateway at .10 holding the Elastic IP"
  }
}

# A GATEWAY OF ITS OWN (#2200): an instance at .11 holding the Elastic IP, the sessions' one rule
# naming it, its group admitting them and the host's control channel alone, its role Session Manager
# alone; the host kept at .10, given an address of its own and the way to the control port, and
# rendered no gateway.
run "a_gateway_of_its_own" {
  command = plan

  variables {
    gateway_instance = true
    gateway_identity = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    gateway_nodes    = [{ name = "browsers-1", keys = ["fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"] }]
  }

  override_resource {
    target          = aws_instance.gateway[0]
    override_during = plan
    values          = { id = "i-0gateway" }
  }

  override_resource {
    target          = aws_security_group.gateway[0]
    override_during = plan
    values          = { id = "sg-0gateway" }
  }

  override_resource {
    target          = aws_eip.host_own[0]
    override_during = plan
    values          = { public_ip = "198.51.100.8" }
  }

  assert {
    condition = (aws_instance.gateway[0].private_ip == "10.42.0.11" && aws_instance.host.private_ip == "10.42.0.10" &&
      aws_instance.gateway[0].instance_type == "t4g.small" && aws_instance.gateway[0].iam_instance_profile == "browsers-test-gateway" &&
      toset(aws_instance.gateway[0].vpc_security_group_ids) == toset(["sg-0gateway"]) &&
      aws_iam_instance_profile.gateway[0].role == "browsers-test-gateway" && aws_iam_role.gateway[0].name == "browsers-test-gateway" &&
      aws_iam_role_policy_attachment.gateway_session_manager[0].role == "browsers-test-gateway" &&
    aws_instance.host.iam_instance_profile == "browsers-test-host")
    error_message = "the gateway is not at .11 under a profile of its own, or the host moved off .10"
  }

  assert {
    condition     = aws_vpc_security_group_egress_rule.sessions_to_gateway.cidr_ipv4 == "10.42.0.11/32"
    error_message = "the sessions' one egress rule does not name the gateway's instance"
  }

  assert {
    condition = (aws_eip_association.host.instance_id == "i-0gateway" && aws_eip_association.host_own[0].instance_id == "i-0host" &&
      aws_eip_association.host.allocation_id == aws_eip.host.id && aws_eip_association.host_own[0].allocation_id == aws_eip.host_own[0].id &&
    output.egress_address == "198.51.100.7" && output.host_address == "198.51.100.8")
    error_message = "the Elastic IP is not the gateway's, or the host has no address of its own"
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.host_gateway) == 0
    error_message = "the host still admits the sessions, though the gateway is not on it"
  }

  assert {
    condition = (aws_vpc_security_group_egress_rule.host_out_control[0].cidr_ipv4 == "10.42.0.11/32" &&
      aws_vpc_security_group_egress_rule.host_out_control[0].from_port == 7443 && aws_vpc_security_group_egress_rule.host_out_control[0].to_port == 7443 &&
      aws_vpc_security_group_egress_rule.host_out_control[0].ip_protocol == "tcp" &&
    aws_vpc_security_group_egress_rule.host_out_control[0].security_group_id == "sg-0host")
    error_message = "the host does not reach the gateway's control port at its address alone"
  }

  assert {
    condition = (length(aws_vpc_security_group_ingress_rule.gateway_sessions) == 2 && alltrue([for i, r in aws_vpc_security_group_ingress_rule.gateway_sessions :
      r.from_port == 3128 && r.to_port == 3128 && r.ip_protocol == "tcp" && r.cidr_ipv4 == ["10.42.1.0/24", "10.42.2.0/24"][i] && r.security_group_id == "sg-0gateway"
      ]) &&
      aws_vpc_security_group_ingress_rule.gateway_control[0].referenced_security_group_id == "sg-0host" &&
      aws_vpc_security_group_ingress_rule.gateway_control[0].from_port == 7443 && aws_vpc_security_group_ingress_rule.gateway_control[0].to_port == 7443 &&
      aws_vpc_security_group_ingress_rule.gateway_control[0].ip_protocol == "tcp" &&
    aws_vpc_security_group_ingress_rule.gateway_control[0].security_group_id == "sg-0gateway")
    error_message = "the gateway admits something besides the sessions on its port and the host on its control port"
  }

  assert {
    condition = (toset(keys(aws_vpc_security_group_egress_rule.gateway_out_tcp)) == toset(["443", "80"]) &&
      alltrue([for k, r in aws_vpc_security_group_egress_rule.gateway_out_tcp :
      r.ip_protocol == "tcp" && r.from_port == tonumber(k) && r.to_port == tonumber(k) && r.cidr_ipv4 == "0.0.0.0/0" && r.security_group_id == "sg-0gateway"]) &&
      toset(keys(aws_vpc_security_group_egress_rule.gateway_out_dns)) == toset(["udp/1.1.1.1", "tcp/1.1.1.1", "udp/8.8.8.8", "tcp/8.8.8.8"]) &&
      alltrue([for k, r in aws_vpc_security_group_egress_rule.gateway_out_dns :
      r.from_port == 53 && r.to_port == 53 && "${k}/32" == "${r.ip_protocol}/${r.cidr_ipv4}" && r.security_group_id == "sg-0gateway"]) &&
      aws_vpc_security_group_egress_rule.gateway_out_ntp[0].from_port == 123 && aws_vpc_security_group_egress_rule.gateway_out_ntp[0].to_port == 123 &&
      aws_vpc_security_group_egress_rule.gateway_out_ntp[0].ip_protocol == "udp" && aws_vpc_security_group_egress_rule.gateway_out_ntp[0].cidr_ipv4 == "0.0.0.0/0" &&
    aws_vpc_security_group_egress_rule.gateway_out_ntp[0].security_group_id == "sg-0gateway")
    error_message = "the gateway does not let out what the sites its sessions reach need"
  }

  assert {
    condition = (length(aws_iam_role_policy_attachment.gateway_session_manager) == 1 &&
      aws_iam_role_policy_attachment.gateway_session_manager[0].policy_arn == "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore" &&
    aws_instance.gateway[0].metadata_options[0].http_tokens == "required" && aws_instance.gateway[0].root_block_device[0].encrypted)
    error_message = "the gateway's instance is not Session Manager's alone, IMDSv2's and encrypted"
  }

  assert {
    condition = (length(output.converge_inventory.billet_gateway_config) == 0 && length(output.converge_inventory.billet_gateway_host_addresses) == 0 &&
      output.converge_inventory.billet_config.node.lambda_microvm.gateway.address == "10.42.0.11:3128" &&
      output.converge_inventory.billet_config.node.lambda_microvm.gateway.control.address == "10.42.0.11:7443" &&
      output.converge_inventory.billet_config.node.lambda_microvm.gateway.control.identity == "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" &&
    !contains(keys(output.converge_inventory.billet_config.node.lambda_microvm.gateway), "control_socket"))
    error_message = "the host's inventory renders a gateway, or its node does not reach the instance's control channel by the key it pins"
  }

  assert {
    condition = (output.gateway_converge_inventory.ansible_aws_ssm_instance_id == "i-0gateway" &&
      output.gateway_converge_inventory.billet_gateway_config.listen == "10.42.0.11:3128" &&
      output.gateway_converge_inventory.billet_gateway_config.control_listen == "10.42.0.11:7443" &&
      output.gateway_converge_inventory.billet_gateway_config.node_uid == 0 &&
      output.gateway_converge_inventory.billet_gateway_config.nodes[0].name == "browsers-1" &&
      output.gateway_converge_inventory.billet_gateway_config.nodes[0].keys[0] == "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210" &&
      join(",", output.gateway_converge_inventory.billet_gateway_config.public_addresses) == "198.51.100.7" &&
      join(",", output.gateway_converge_inventory.billet_gateway_config.deny) == "198.51.100.7/32,198.51.100.8/32" &&
    join(",", output.gateway_converge_inventory.billet_gateway_host_addresses) == "10.42.0.11/32,198.51.100.7/32")
    error_message = "the gateway's inventory is not its instance's, or does not deny the deployment's own addresses"
  }

  assert {
    condition = alltrue([for d in concat(
      [aws_security_group.gateway[0].description, aws_vpc_security_group_ingress_rule.gateway_control[0].description,
      aws_vpc_security_group_egress_rule.host_out_control[0].description, aws_vpc_security_group_egress_rule.gateway_out_ntp[0].description],
      [for r in aws_vpc_security_group_ingress_rule.gateway_sessions : r.description],
      [for r in aws_vpc_security_group_egress_rule.gateway_out_tcp : r.description],
      [for r in aws_vpc_security_group_egress_rule.gateway_out_dns : r.description],
    ) : can(regex("^[a-zA-Z0-9. _:/()#,@+=&;{}!$*\\[\\]-]*$", d))])
    error_message = "a gateway group's or rule's description holds a character EC2 refuses"
  }
}

run "a_control_port_that_is_the_gateways_port_is_refused" {
  command = plan

  variables {
    gateway_instance     = true
    gateway_control_port = 3128
  }

  expect_failures = [var.gateway_control_port]
}

# THE HOST REACHES THE CONTROL PORT AT THE GATEWAY ALONE: a port let out everywhere, or to the
# host's own edge, is refused as the control port.
run "a_control_port_let_out_everywhere_is_refused" {
  command = plan

  variables {
    gateway_instance = true
    egress_tcp_ports = [7443]
  }

  expect_failures = [var.gateway_control_port]
}

run "a_control_port_that_is_the_edges_port_is_refused" {
  command = plan

  variables {
    gateway_instance = true
    edge_port        = 7443
  }

  expect_failures = [var.gateway_control_port]
}

# Without a gateway of its own, the same ports are the deployment's to let out.
run "a_port_7443_let_out_stays_where_no_instance_listens_on_it" {
  command = plan

  variables {
    egress_tcp_ports = [7443]
    edge_port        = 7443
  }
}

# A DEPLOYMENT WITHOUT A GATEWAY OF ITS OWN keeps any gateway port it had, its control port unused.
run "a_gateway_port_of_7443_stays_where_no_instance_listens_on_it" {
  command = plan

  variables {
    gateway_port = 7443
  }

  assert {
    condition     = length(aws_instance.gateway) == 0
    error_message = "a gateway instance is planned"
  }
}

# THE FIRST APPLY OF THE MOVE: the instance made, no identity or node yet, the node's control block
# naming none, which the host role refuses until the second apply names it.
run "the_first_apply_of_the_move_names_no_identity" {
  command = plan

  variables {
    gateway_instance = true
  }

  assert {
    condition = (output.converge_inventory.billet_config.node.lambda_microvm.gateway.control.identity == "" &&
    length(output.gateway_converge_inventory.billet_gateway_config.nodes) == 0)
    error_message = "the first apply names an identity or a node it cannot know"
  }
}

# AN amd64 HOST'S GATEWAY IS amd64 TOO, by default.
run "an_amd64_gateway_by_default" {
  command = plan

  variables {
    host_architecture  = "amd64"
    host_instance_type = "t3.small"
    gateway_instance   = true
  }

  override_data {
    target = data.aws_ec2_instance_type_offerings.gateway
    values = { locations = ["eu-west-1b", "eu-west-1c"] }
  }

  override_data {
    target = data.aws_ec2_instance_type_offerings.host
    values = { locations = ["eu-west-1b", "eu-west-1c"] }
  }

  assert {
    condition     = aws_instance.gateway[0].instance_type == "t3.small"
    error_message = "an amd64 host's gateway is not amd64's"
  }
}

run "a_node_name_in_capitals_is_refused" {
  command = plan

  variables {
    gateway_nodes = [{ name = "Browsers-1", keys = ["fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"] }]
  }

  expect_failures = [var.gateway_nodes]
}

run "a_node_named_twice_is_refused" {
  command = plan

  variables {
    gateway_nodes = [
      { name = "browsers-1", keys = ["fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"] },
      { name = "browsers-1", keys = ["0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"] },
    ]
  }

  expect_failures = [var.gateway_nodes]
}

run "a_key_named_twice_is_refused" {
  command = plan

  variables {
    gateway_nodes = [
      { name = "browsers-1", keys = ["fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"] },
      { name = "browsers-2", keys = ["fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"] },
    ]
  }

  expect_failures = [var.gateway_nodes]
}

run "an_identity_that_is_not_a_digest_is_refused" {
  command = plan

  variables {
    gateway_identity = "0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"
  }

  expect_failures = [var.gateway_identity]
}

run "a_node_key_that_is_not_a_digest_is_refused" {
  command = plan

  variables {
    gateway_nodes = [{ name = "browsers-1", keys = ["not-a-digest"] }]
  }

  expect_failures = [var.gateway_nodes]
}

# A LEDGER IN POSTGRESQL (#2359): the deployment's own RDS instance in subnets of its own, reached from
# the host's group alone on 5432; the server's identity directory and state block, never state_dir
# beside it; and the inventory naming the DSN's parameter in a lookup, never a DSN, with the bundle
# and the client's major.
run "a_ledger_in_postgresql_is_the_deployments_own" {
  command = plan

  variables {
    ledger = {
      engine_version = "18"
      dsn_parameter  = "/browsers-test/ledger-dsn"
    }
  }

  assert {
    condition     = length(aws_subnet.ledger) == 2 && length(module.ledger) == 1
    error_message = "a ledger was asked for and the deployment made no database of its own, or no subnets for it"
  }

  assert {
    condition = (
      aws_vpc_security_group_egress_rule.host_out_ledger[0].from_port == 5432 &&
      aws_vpc_security_group_egress_rule.host_out_ledger[0].cidr_ipv4 == null
    )
    error_message = "the host reaches its ledger by an address rather than by the ledger's own group"
  }

  # EC2 REFUSES A RULE DESCRIPTION outside its set (no apostrophe among it), at apply and
  # never at plan: #2359's run met it.
  assert {
    condition     = can(regex("^[a-zA-Z0-9. _:/()#,@+=&;{}!$$*\\[\\]-]{0,255}$", aws_vpc_security_group_egress_rule.host_out_ledger[0].description))
    error_message = "the ledger's egress rule carries a description EC2 refuses"
  }

  assert {
    condition = (
      output.converge_inventory.billet_config.server.identity_dir == "/var/lib/billet/server" &&
      output.converge_inventory.billet_config.server.state.backend == "postgres" &&
      output.converge_inventory.billet_config.server.state.postgres.dsn_env == "BILLET_STATE_DSN" &&
      !contains(keys(output.converge_inventory.billet_config.server), "state_dir") &&
      yamldecode(output.billet_config).server.state.backend == "postgres" &&
      yamldecode(output.billet_config).server.identity_dir == output.converge_inventory.billet_config.server.identity_dir &&
      jsonencode(yamldecode(output.billet_config).server.state) == jsonencode(output.converge_inventory.billet_config.server.state)
    )
    error_message = "the server's billet.yaml does not name its ledger in PostgreSQL, or names state_dir beside it, which billet refuses"
  }

  assert {
    condition = (
      output.converge_inventory.billet_server_environment.BILLET_STATE_DSN == "{{ lookup('amazon.aws.ssm_parameter', '/browsers-test/ledger-dsn', region='eu-west-1', decrypt=true, on_missing='error', on_denied='error') }}" &&
      !strcontains(jsonencode(output.converge_inventory), "postgres://") &&
      output.converge_inventory.billet_postgresql_client_major == "18"
    )
    error_message = "the inventory does not name the DSN's parameter in a lookup the converge resolves, carries a DSN, or does not name the client's major"
  }
}

# NO LEDGER, NOTHING OF ONE: the inventory carries no server environment that would override an
# operator's, and SQLite stays in its state directory.
run "without_a_ledger_the_inventory_names_none" {
  command = plan

  assert {
    condition = (
      length(aws_subnet.ledger) == 0 && length(module.ledger) == 0 &&
      !contains(keys(output.converge_inventory), "billet_server_environment") &&
      !contains(keys(output.converge_inventory), "billet_postgresql_client_major") &&
      output.converge_inventory.billet_config.server.state_dir == "/var/lib/billet/server"
    )
    error_message = "a deployment with no ledger made one, or its inventory names a server environment"
  }
}

# THE CONVERGE'S TAG ON THE INSTANCES A SESSION IS OPENED ON, and on nothing else.
run "the_converge_name_tags_the_instances_alone" {
  command = plan

  variables {
    converge_name    = "browsers-converge"
    gateway_instance = true
  }

  assert {
    condition = (
      aws_instance.host.tags["sh.billet.converge"] == "browsers-converge" &&
      aws_instance.gateway[0].tags["sh.billet.converge"] == "browsers-converge" &&
      !contains(keys(aws_ebs_volume.state.tags), "sh.billet.converge") &&
      !contains(keys(aws_vpc.this.tags), "sh.billet.converge")
    )
    error_message = "the converge's tag is not on the host, or is on more than the instances"
  }
}

run "no_converge_name_tags_nothing" {
  command = plan

  assert {
    condition     = !contains(keys(aws_instance.host.tags), "sh.billet.converge")
    error_message = "the host carries a converge's tag no converge_name asked for"
  }
}

# THE DEPLOYMENT'S IDENTITY (#2367): fixed at the first apply, from deployment_id or the one the module
# chose, and named by both of billet.yaml's renderings, which billet adopts at its first start and the
# grants are scoped to.
run "a_new_deployment_names_the_identity_the_module_chose" {
  command = plan

  assert {
    condition     = terraform_data.deployment_id.input == random_id.deployment.hex
    error_message = "a deployment given no identity is not given the one the module chose"
  }

  assert {
    condition = (
      output.deployment_id == "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e" &&
      yamldecode(output.billet_config).server.deployment_id == output.deployment_id &&
      output.converge_inventory.billet_config.server.deployment_id == output.deployment_id
    )
    error_message = "billet.yaml's renderings do not name the deployment's identity"
  }
}

run "an_existing_deployment_keeps_its_identity" {
  command = plan

  variables {
    deployment_id = "0123456789abcdef0123456789abcdef"
  }

  override_resource {
    target          = terraform_data.deployment_id
    override_during = plan
    values          = { output = "0123456789abcdef0123456789abcdef" }
  }

  assert {
    condition = (
      terraform_data.deployment_id.input == "0123456789abcdef0123456789abcdef" &&
      output.deployment_id == "0123456789abcdef0123456789abcdef" &&
      yamldecode(output.billet_config).server.deployment_id == "0123456789abcdef0123456789abcdef" &&
      output.converge_inventory.billet_config.server.deployment_id == "0123456789abcdef0123456789abcdef"
    )
    error_message = "a deployment's own identity was replaced, or not named in billet.yaml"
  }

  # THE IDENTITY THE MODULE WOULD CHOOSE OUTLIVES A PIN, kept in state rather than counted by it.
  assert {
    condition     = random_id.deployment.byte_length == 16
    error_message = "pinning the identity takes away the one the module would choose"
  }
}

# THE IDENTITY OUTLIVES ITS INPUT: a deployment pinned to its own identity at its first apply keeps it
# when the pin is dropped, rather than taking the one the module would have chosen.
run "an_identity_outlives_its_dropped_pin" {
  command = plan

  override_resource {
    target          = terraform_data.deployment_id
    override_during = plan
    values          = { output = "0123456789abcdef0123456789abcdef" }
  }

  assert {
    condition = (
      output.deployment_id == "0123456789abcdef0123456789abcdef" &&
      yamldecode(output.billet_config).server.deployment_id == "0123456789abcdef0123456789abcdef"
    )
    error_message = "dropping the pin renders the identity the module would have chosen, not the one the deployment has"
  }
}

# A PIN NAMING ANOTHER IDENTITY THAN THE ONE FIXED is refused, never rendered.
run "a_pin_naming_another_identity_is_refused" {
  command = plan

  variables {
    deployment_id = "0123456789abcdef0123456789abcdef"
  }

  expect_failures = [output.deployment_id]
}

run "an_identity_billet_would_not_mint_is_refused" {
  command = plan

  variables {
    deployment_id = "0123456789ABCDEF0123456789abcdef"
  }

  expect_failures = [var.deployment_id]
}

# THE MICROVM GRANTS ARE THIS DEPLOYMENT'S BY THE OWNER TAG'S VALUE (#2367), measured honoured by every
# action they scope, each statement's condition naming the identity the deployment HAS (fixed here
# apart from the one the module would choose, so naming the chosen one fails), and its code
# artifacts under that identity's prefix alone.
run "the_microvm_grants_name_the_deployments_identity" {
  command = plan

  override_resource {
    target          = terraform_data.deployment_id
    override_during = plan
    values          = { output = "0123456789abcdef0123456789abcdef" }
  }

  assert {
    condition = (
      [for st in jsondecode(aws_iam_role_policy.host_node.policy).Statement : st.Condition if st.Sid == "BilletMicroVMRun"][0] ==
      { StringEquals = { "aws:ResourceTag/sh.billet.owner" = "0123456789abcdef0123456789abcdef" } } &&
      [for st in jsondecode(aws_iam_role_policy.host_node.policy).Statement : st.Condition if st.Sid == "BilletMicroVMImageDelete"][0] ==
      { StringEquals = { "aws:ResourceTag/sh.billet.owner" = "0123456789abcdef0123456789abcdef" } }
    )
    error_message = "the node's MicroVM run and image delete are not scoped to the deployment's identity by value"
  }

  assert {
    condition = (
      [for st in jsondecode(aws_iam_role_policy.host_node.policy).Statement : st.Resource if st.Sid == "BilletMicroVMArtifacts"][0] ==
      ["arn:aws:s3:::browsers-test-artifacts-123456789012/billet-microvm-images/0123456789abcdef0123456789abcdef/billet-*"]
    )
    error_message = "the node's code artifacts are not under its own identity's prefix"
  }

  assert {
    condition = (
      [for st in jsondecode(aws_iam_role_policy.image_builder.policy).Statement : st.Condition.StringEquals if st.Sid == "BilletMicroVMImageCreate"][0] ==
      { "aws:RequestTag/sh.billet.owner" = "0123456789abcdef0123456789abcdef" } &&
      [for st in jsondecode(aws_iam_role_policy.image_builder.policy).Statement : st.Condition.StringEquals if st.Sid == "BilletMicroVMImageTagOwn"][0] ==
      { "aws:RequestTag/sh.billet.owner" = "0123456789abcdef0123456789abcdef", "aws:ResourceTag/sh.billet.owner" = "0123456789abcdef0123456789abcdef" } &&
      length([for st in jsondecode(aws_iam_role_policy.image_builder.policy).Statement : st if st.Sid == "BilletMicroVMImageTag"]) == 0
    )
    error_message = "the builder's create and tagging are not scoped to the deployment's identity by value, or it may tag an untagged image"
  }
}

# A DEPLOYMENT NAMED THE OWNER PLACEHOLDER keeps its own names in its grants: the identity is put in
# before any real name is, so it never rewrites one.
run "a_name_spelling_the_owner_placeholder_is_kept" {
  command = plan

  variables {
    name = "decafbaddecafbaddecafbaddecafbad"
  }

  assert {
    condition = (
      [for st in jsondecode(aws_iam_role_policy.host_node.policy).Statement : st.Resource if st.Sid == "BilletMicroVMArtifacts"][0] ==
      ["arn:aws:s3:::decafbaddecafbaddecafbaddecafbad-artifacts-123456789012/billet-microvm-images/5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e/billet-*"]
    )
    error_message = "a deployment named the owner placeholder had its bucket's name rewritten in its grant"
  }
}

# SCALE TO ZERO (#2256): nothing of it unless asked for.
run "a_deployment_stops_nothing_by_default" {
  command = plan

  assert {
    condition     = length(aws_iam_role_policy.host_idle_stop) == 0 && length(aws_lambda_function.waker) == 0 && length(aws_lambda_function_url.waker) == 0 && length(aws_iam_role.wake) == 0 && length(aws_iam_role.waker) == 0 && length(aws_sqs_queue.wake_failed) == 0 && length(aws_scheduler_schedule_group.wake) == 0
    error_message = "a deployment that did not ask for scale_to_zero is given some of it"
  }

  assert {
    condition     = !contains(keys(output.converge_inventory.billet_config.server), "idle_stop") && output.waker_url == null
    error_message = "a deployment that did not ask for scale_to_zero is configured to stop its host"
  }
}

run "scale_to_zero_stops_one_host_and_wakes_it" {
  command = plan

  variables {
    scale_to_zero       = true
    edge_url            = "https://browsers.example.com"
    waker_token_sha256s = ["1111111111111111111111111111111111111111111111111111111111111111", "2222222222222222222222222222222222222222222222222222222222222222"]
  }

  override_resource {
    target          = aws_sqs_queue.wake_failed
    override_during = plan
    values          = { arn = "arn:aws:sqs:eu-west-1:123456789012:browsers-test-wake-failed" }
  }

  override_resource {
    target          = aws_iam_role.wake
    override_during = plan
    values          = { arn = "arn:aws:iam::123456789012:role/browsers-test-wake" }
  }

  override_resource {
    target          = aws_cloudwatch_log_group.waker
    override_during = plan
    values          = { arn = "arn:aws:logs:eu-west-1:123456789012:log-group:/aws/lambda/browsers-test-waker" }
  }

  assert {
    condition = { for s in jsondecode(aws_iam_role_policy.host_idle_stop[0].policy).Statement : s.Sid => s.Resource } == {
      BilletIdleStopHost         = ["arn:aws:ec2:eu-west-1:123456789012:instance/i-0host"]
      BilletIdleStopWake         = ["arn:aws:scheduler:eu-west-1:123456789012:schedule/browsers-test-wake/browsers-test-????????????????????"]
      BilletIdleStopPassWakeRole = ["arn:aws:iam::123456789012:role/browsers-test-wake"]
      BilletIdleStopFailedWakes  = ["arn:aws:sqs:eu-west-1:123456789012:browsers-test-wake-failed"]
    }
    error_message = "the host's idle-stop grant is not on its own instance, schedules, wake role and queue"
  }

  assert {
    condition     = !strcontains(aws_iam_role_policy.host_idle_stop[0].policy, "StartInstances")
    error_message = "the host may start an instance"
  }

  assert {
    condition = { for s in jsondecode(aws_iam_role_policy.wake[0].policy).Statement : s.Action => s.Resource } == {
      "ec2:StartInstances" = "arn:aws:ec2:eu-west-1:123456789012:instance/i-0host"
      "sqs:SendMessage"    = "arn:aws:sqs:eu-west-1:123456789012:browsers-test-wake-failed"
    }
    error_message = "the wake's role does more than start the host and say what failed"
  }

  assert {
    condition = jsondecode(aws_iam_role.wake[0].assume_role_policy).Statement[0].Principal.Service == "scheduler.amazonaws.com" && jsondecode(aws_iam_role.wake[0].assume_role_policy).Statement[0].Condition.StringEquals == {
      "aws:SourceAccount" = "123456789012"
      "aws:SourceArn"     = "arn:aws:scheduler:eu-west-1:123456789012:schedule-group/browsers-test-wake"
    }
    error_message = "the wake's role trusts something besides this deployment's own schedules"
  }

  assert {
    condition = { for s in jsondecode(aws_iam_role_policy.waker[0].policy).Statement : s.Sid => s } == {
      ReadTheHostsState = { Sid = "ReadTheHostsState", Effect = "Allow", Action = "ec2:DescribeInstances", Resource = "*" }
      StartTheHost      = { Sid = "StartTheHost", Effect = "Allow", Action = "ec2:StartInstances", Resource = "arn:aws:ec2:eu-west-1:123456789012:instance/i-0host" }
      Logs              = { Sid = "Logs", Effect = "Allow", Action = ["logs:CreateLogStream", "logs:PutLogEvents"], Resource = "arn:aws:logs:eu-west-1:123456789012:log-group:/aws/lambda/browsers-test-waker:*" }
    }
    error_message = "the waker does more than read and start the host, and log"
  }

  assert {
    condition = aws_lambda_function.waker[0].environment[0].variables == tomap({
      BILLET_INSTANCE_ID         = "i-0host"
      BILLET_EDGE_URL            = "https://browsers.example.com"
      BILLET_WAKER_TOKEN_SHA256S = "1111111111111111111111111111111111111111111111111111111111111111,2222222222222222222222222222222222222222222222222222222222222222"
    })
    error_message = "the waker is not given this host, its edge and both tokens' hashes"
  }

  assert {
    condition = (aws_lambda_function_url.waker[0].authorization_type == "NONE"
      && aws_lambda_permission.waker_public_url[0].action == "lambda:InvokeFunctionUrl" && aws_lambda_permission.waker_public_url[0].principal == "*" && aws_lambda_permission.waker_public_url[0].function_url_auth_type == "NONE"
    && aws_lambda_permission.waker_public_invoke[0].action == "lambda:InvokeFunction" && aws_lambda_permission.waker_public_invoke[0].principal == "*" && aws_lambda_permission.waker_public_invoke[0].invoked_via_function_url == true)
    error_message = "a waker with tokens is not reachable, through its URL alone, by a client with no AWS credentials"
  }

  assert {
    condition = output.converge_inventory.billet_config.server.idle_stop == {
      after = "15m"
      wake = {
        role        = "arn:aws:iam::123456789012:role/browsers-test-wake"
        group       = "browsers-test-wake"
        prefix      = "browsers-test"
        dead_letter = "arn:aws:sqs:eu-west-1:123456789012:browsers-test-wake-failed"
      }
    }
    error_message = "the host is not configured to stop when idle and be woken by this module's schedules"
  }

  assert {
    condition     = yamldecode(output.billet_config).server.idle_stop == output.converge_inventory.billet_config.server.idle_stop
    error_message = "billet_config does not say what the converge's inventory says of the idle stop"
  }
}

# WITHOUT A TOKEN THE URL IS NEVER PUBLIC.
run "a_waker_with_no_token_takes_iam_callers_alone" {
  command = plan

  variables {
    scale_to_zero = true
  }

  assert {
    condition     = aws_lambda_function_url.waker[0].authorization_type == "AWS_IAM" && !contains(keys(aws_lambda_function.waker[0].environment[0].variables), "BILLET_WAKER_TOKEN_SHA256S")
    error_message = "a waker given no token is open to anyone"
  }

  assert {
    condition     = length(aws_lambda_permission.waker_public_url) == 0 && length(aws_lambda_permission.waker_public_invoke) == 0
    error_message = "a waker given no token grants everyone its invocation"
  }
}

run "scale_to_zero_is_refused_beside_a_gateway_of_its_own" {
  command = plan

  variables {
    scale_to_zero         = true
    gateway_instance      = true
    gateway_instance_type = "t4g.nano"
  }

  expect_failures = [var.scale_to_zero]
}

run "scale_to_zero_is_refused_with_a_postgresql_ledger" {
  command = plan

  variables {
    scale_to_zero = true
    ledger        = { engine_version = "18", dsn_parameter = "/browsers/ledger-dsn" }
  }

  expect_failures = [var.scale_to_zero]
}

run "a_waker_token_is_never_taken_for_its_hash" {
  command = plan

  variables {
    scale_to_zero       = true
    waker_token_sha256s = ["q8Zr1n0wP2vXk9fJt3LmYb7cHs5dGa4eUi6oTzRxWQE"]
  }

  expect_failures = [var.waker_token_sha256s]
}

run "at_most_two_waker_tokens" {
  command = plan

  variables {
    scale_to_zero = true
    waker_token_sha256s = ["1111111111111111111111111111111111111111111111111111111111111111",
    "2222222222222222222222222222222222222222222222222222222222222222", "3333333333333333333333333333333333333333333333333333333333333333"]
  }

  expect_failures = [var.waker_token_sha256s]
}

run "no_idle_window_under_five_minutes" {
  command = plan

  variables {
    scale_to_zero       = true
    scale_to_zero_after = "4m"
  }

  expect_failures = [var.scale_to_zero_after]
}

run "no_idle_window_over_a_day" {
  command = plan

  variables {
    scale_to_zero       = true
    scale_to_zero_after = "24h1m"
  }

  expect_failures = [var.scale_to_zero_after]
}

run "no_idle_window_of_a_day_and_an_hour" {
  command = plan

  variables {
    scale_to_zero       = true
    scale_to_zero_after = "25h"
  }

  expect_failures = [var.scale_to_zero_after]
}

run "an_idle_window_of_five_minutes" {
  command = plan

  variables {
    scale_to_zero       = true
    scale_to_zero_after = "5m"
  }

  assert {
    condition     = output.converge_inventory.billet_config.server.idle_stop.after == "5m"
    error_message = "the idle window asked for does not reach billet.yaml"
  }
}

run "an_idle_window_of_a_day" {
  command = plan

  variables {
    scale_to_zero       = true
    scale_to_zero_after = "24h"
  }

  assert {
    condition     = output.converge_inventory.billet_config.server.idle_stop.after == "24h"
    error_message = "the idle window asked for does not reach billet.yaml"
  }
}

run "an_idle_window_of_hours_and_minutes" {
  command = plan

  variables {
    scale_to_zero       = true
    scale_to_zero_after = "1h30m"
  }

  assert {
    condition     = output.converge_inventory.billet_config.server.idle_stop.after == "1h30m"
    error_message = "the idle window asked for does not reach billet.yaml"
  }
}

run "turning_it_off_under_a_stopped_host_is_said" {
  command = plan

  variables {
    scale_to_zero = false
  }

  override_resource {
    target          = aws_instance.host
    override_during = plan
    values          = { id = "i-0host", instance_state = "stopped" }
  }

  expect_failures = [check.the_host_can_be_woken]
}

run "a_stopped_host_that_can_be_woken_is_no_warning" {
  command = plan

  variables {
    scale_to_zero = true
  }

  override_resource {
    target          = aws_instance.host
    override_during = plan
    values          = { id = "i-0host", instance_state = "stopped" }
  }
}
