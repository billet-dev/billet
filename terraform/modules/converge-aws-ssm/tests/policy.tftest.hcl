# Plan tests for the two policies that decide who reaches this deployment's hosts.
#
# WHY THESE EXIST. Both of this module's P0 defects were in rendered JSON that
# every other gate reads as an opaque string: a trust policy that admitted
# pull-request jobs, and a session grant on every managed node in the account.
# terraform validate, tflint and trivy all passed over both. A lint finding proves
# the gate ran; only an assertion on the rendered document proves what it says.

mock_provider "aws" {
  mock_data "aws_caller_identity" {
    defaults = {
      account_id = "123456789012"
    }
  }

  # THE POLICY INTERPOLATES THESE ARNS, so without known values the whole
  # rendered document is unknown at plan time and every assertion below is
  # unevaluable rather than false -- which reads as a passing test only if
  # nobody checks the summary.
  mock_resource "aws_s3_bucket" {
    defaults = {
      arn = "arn:aws:s3:::billet-converge-123456789012"
    }
  }

  mock_resource "aws_kms_key" {
    defaults = {
      arn = "arn:aws:kms:us-east-1:123456789012:key/00000000-0000-0000-0000-000000000000"
    }
  }
}

variables {
  name              = "billet-converge"
  github_repository = "an-org/an-infra-repo"

  # SUPPLIED SO THE DOCUMENT IS KNOWABLE AT PLAN TIME. Left empty the module
  # creates the provider, and its ARN is unknown until apply -- which makes the
  # whole rendered trust policy unknown and every assertion below unevaluable.
  github_oidc_provider_arn = "arn:aws:iam::123456789012:oidc-provider/token.actions.githubusercontent.com"
}

run "the_trust_policy_cannot_be_assumed_by_a_pull_request" {
  command = plan

  # A REF SUBJECT IS THE SHAPE A PR JOB CANNOT MINT. Its subject is either
  # ...:pull_request or, when it names one, ...:environment:NAME -- so trusting a
  # ref excludes both. An environment subject does NOT, which is what the second
  # version of this module got wrong.
  assert {
    condition     = strcontains(aws_iam_role.ci.assume_role_policy, "repo:an-org/an-infra-repo:ref:refs/heads/main")
    error_message = "the CI role does not trust an exact ref subject"
  }

  # StringLike ANYWHERE in this document is a wildcard subject, which is how the
  # first version admitted every PR job in the repository.
  assert {
    condition     = !strcontains(aws_iam_role.ci.assume_role_policy, "StringLike")
    error_message = "the trust policy matches a subject pattern rather than an exact subject; a wildcard admits pull-request jobs, and this role reads a bucket a GitHub App private key transits"
  }

  assert {
    condition     = !strcontains(aws_iam_role.ci.assume_role_policy, ":pull_request")
    error_message = "the trust policy names the pull_request subject"
  }
}

run "sessions_are_scoped_to_this_deployments_own_nodes" {
  # APPLY, NOT PLAN. A resource that has not been created has unknown computed
  # attributes at plan time whatever the mocks say, so the interpolated ARNs make
  # the rendered policy unknown -- and an unknown condition is an ERROR, not a
  # failure, which is a different thing to read in a summary. Nothing is created:
  # the provider is mocked.
  command = apply

  # EVERY STATEMENT MUST EARN ITS EXEMPTION, rather than the assertion selecting
  # the ones it expects to find.
  #
  # Two earlier versions of this were vacuous, each in a different way, and the
  # second is the one worth remembering. A strcontains for the tag condition
  # passed while StartSession was granted on every node in the account, because
  # the same condition appears on GetConnectionStatus. Decoding fixed that and
  # introduced a worse bug: the filter selected statements whose Resource
  # contained ":instance/" or ":managed-instance/", and `Resource = "*"` -- the
  # ACTUAL original defect -- contains neither. So it selected nothing,
  # alltrue([]) is true, and the assertion was blind to the broadest grant while
  # catching only narrower ones. My own mutation missed it because the mutant I
  # wrote kept the instance ARNs and removed the condition, which is a variant
  # nobody would ship rather than the defect that shipped.
  #
  # Inverted: COUNT the statements that grant a session-opening action without
  # the tag condition, and require zero. A wildcard action or resource now falls
  # INSIDE the selector instead of outside it.
  assert {
    condition = length([
      for st in jsondecode(aws_iam_role_policy.ci.policy).Statement : st
      if anytrue([for a in try(tolist(st.Action), [st.Action]) :
      a == "*" || a == "ssm:*" || a == "ssm:StartSession"])
      # The session-document grant is the one legitimate unconditioned
      # StartSession: a document is not a node.
      && length([for r in try(tolist(st.Resource), [st.Resource]) : r if strcontains(r, ":document/")]) == 0
      && try(st.Condition.StringEquals["ssm:resourceTag/sh.billet.converge"], null) == null
    ]) == 0
    error_message = "a statement grants a session-opening action without the activation's tag condition, so the CI role can open a session on any managed node in the account"
  }

  # ANTI-VACUITY. The assertion above is satisfied by a policy that grants
  # nothing at all, which is how the version before it passed. This one requires
  # the tag-scoped grant to actually exist.
  assert {
    condition = length([
      for st in jsondecode(aws_iam_role_policy.ci.policy).Statement : st
      if contains(try(tolist(st.Action), [st.Action]), "ssm:StartSession")
      && try(st.Condition.StringEquals["ssm:resourceTag/sh.billet.converge"], null) != null
    ]) == 1
    error_message = "no tag-scoped StartSession statement exists, so the check above passed over an empty set"
  }

  # The document Ansible actually uses. Granting AWS-StartSSHSession instead
  # denies every legitimate converge while looking deliberate.
  assert {
    condition     = strcontains(aws_iam_role_policy.ci.policy, "document/SSM-SessionManagerRunShell")
    error_message = "the policy does not grant the shell session document the amazon.aws.aws_ssm plugin opens"
  }

  # THE SHAPE MEASURED ON 2026-12-22 (#2417), whole: these three actions, on
  # sessions, where the tag Systems Manager puts on a session names the caller.
  # Scoped by the session's name instead, the role was refused its own sessions.
  assert {
    condition = jsonencode([
      for st in jsondecode(aws_iam_role_policy.ci.policy).Statement : {
        effect    = st.Effect
        actions   = sort(try(tolist(st.Action), [st.Action]))
        resource  = st.Resource
        condition = jsonencode(try(st.Condition, null))
      }
      if length(setintersection([for a in flatten([st.Action]) : lower(a)], ["ssm:terminatesession", "ssm:resumesession", "ssmmessages:opendatachannel"])) > 0
      ]) == jsonencode([{
        effect    = "Allow"
        actions   = ["ssm:ResumeSession", "ssm:TerminateSession", "ssmmessages:OpenDataChannel"]
        resource  = "arn:aws:ssm:*:*:session/*"
        condition = jsonencode({ StringEquals = { "ssm:resourceTag/aws:ssmmessages:session-id" = "$${aws:userid}" } })
    }])
    error_message = "the grant on sessions is not the one measured to end the caller's own and nobody else's"
  }

  # Nothing grants them by a pattern, which the assertion above would not count.
  assert {
    condition = length([
      for a in flatten([for st in jsondecode(aws_iam_role_policy.ci.policy).Statement : st.Action]) : a
      if length(regexall("[*?]", a)) > 0
    ]) == 0
    error_message = "a statement grants actions by a pattern, so the role may have authority over other callers' sessions"
  }

  # The version whose policy variables IAM expands: an older one matches the tag
  # to the text of the variable, and no session at all.
  assert {
    condition     = jsondecode(aws_iam_role_policy.ci.policy).Version == "2012-10-17"
    error_message = "the policy's version expands no policy variable"
  }

  # What the converge-fleet action finds its run's sessions by.
  assert {
    condition = jsonencode([
      for st in jsondecode(aws_iam_role_policy.ci.policy).Statement : [st.Effect, st.Resource, jsonencode(try(st.Condition, null))]
      if contains([for a in flatten([st.Action]) : lower(a)], "ssm:describesessions")
    ]) == jsonencode([["Allow", "*", "null"]])
    error_message = "the role cannot list sessions, so the action could never tell what its run left open"
  }
}

run "the_role_may_be_held_for_an_hour_unless_asked" {
  command = plan

  assert {
    condition     = aws_iam_role.ci.max_session_duration == 3600
    error_message = "the CI role's longest session is not IAM's hour by default"
  }
}

run "a_longer_converge_may_hold_the_role_longer" {
  command = plan

  variables {
    max_session_duration = 7200
  }

  assert {
    condition     = aws_iam_role.ci.max_session_duration == 7200
    error_message = "max_session_duration does not reach the CI role"
  }
}

run "a_session_shorter_than_iam_takes_is_refused" {
  command = plan

  variables {
    max_session_duration = 1800
  }

  expect_failures = [var.max_session_duration]
}

run "the_transfer_bucket_does_not_retain_a_deleted_key" {
  command = apply

  # SUSPENDED, NOT ENABLED. Ansible deletes its transfer objects; with versioning
  # enabled that delete leaves a non-current version, so a GitHub App private key
  # would persist in history behind a listing that looks empty.
  assert {
    condition     = aws_s3_bucket_versioning.transfer.versioning_configuration[0].status == "Suspended"
    error_message = "bucket versioning is not Suspended, so Ansible's own cleanup would leave a recoverable copy of anything that transited it"
  }

  assert {
    condition     = aws_s3_bucket_public_access_block.transfer.block_public_policy && aws_s3_bucket_public_access_block.transfer.restrict_public_buckets
    error_message = "the transfer bucket is not fully closed to public access"
  }
}

# NO ACTIVATION WHERE NO HOST USES ONE (#2360): neither the activation nor its
# managed-instance role, and both outputs null, so no enrolment credential is in
# the state for an EC2-only deployment.
run "no_activation_is_made_where_none_is_asked" {
  command = apply

  variables {
    hybrid_activation = false
  }

  assert {
    condition = (
      length(aws_ssm_activation.hosts) == 0 &&
      length(aws_iam_role.managed_instance) == 0 &&
      output.activation_id == null &&
      output.activation_code == null
    )
    error_message = "an EC2-only deployment was given an activation, its role, or an activation code in its outputs"
  }
}

run "the_activation_stays_by_default" {
  command = apply

  assert {
    condition     = length(aws_ssm_activation.hosts) == 1 && length(aws_iam_role.managed_instance) == 1
    error_message = "a deployment that did not opt out lost its activation"
  }
}

# THE PARAMETERS A CONVERGE RESOLVES (#2359), read one by one and nothing else; none
# by default.
run "the_ci_role_reads_the_parameters_named_alone" {
  command = apply

  variables {
    readable_parameters = ["arn:aws:ssm:us-west-2:123456789012:parameter/browsers/ledger-dsn"]
  }

  assert {
    condition = length([
      for st in jsondecode(aws_iam_role_policy.ci.policy).Statement : st
      if contains(try(tolist(st.Action), [st.Action]), "ssm:GetParameter")
      && jsonencode(st.Resource) == jsonencode(["arn:aws:ssm:us-west-2:123456789012:parameter/browsers/ledger-dsn"])
    ]) == 1
    error_message = "the CI role does not read exactly the parameters named"
  }

  assert {
    condition = length([
      for st in jsondecode(aws_iam_role_policy.ci.policy).Statement : st
      if anytrue([for a in try(tolist(st.Action), [st.Action]) : startswith(a, "ssm:GetParameter") && a != "ssm:GetParameter"])
    ]) == 0
    error_message = "the CI role reads parameters by path or in bulk"
  }
}

run "the_ci_role_reads_no_parameter_by_default" {
  command = apply

  assert {
    condition = length([
      for st in jsondecode(aws_iam_role_policy.ci.policy).Statement : st
      if anytrue([for a in try(tolist(st.Action), [st.Action]) : startswith(a, "ssm:GetParameter")])
    ]) == 0
    error_message = "the CI role reads a parameter it was not given"
  }
}

run "a_single_character_wildcard_parameter_is_refused" {
  command = plan

  variables {
    readable_parameters = ["arn:aws:ssm:us-west-2:123456789012:parameter/browsers/ledger-???"]
  }

  expect_failures = [var.readable_parameters]
}

run "a_policy_variable_parameter_is_refused" {
  command = plan

  variables {
    readable_parameters = ["arn:aws:ssm:us-west-2:123456789012:parameter/$${aws:username}/dsn"]
  }

  expect_failures = [var.readable_parameters]
}

run "a_wildcard_parameter_is_refused" {
  command = plan

  variables {
    readable_parameters = ["arn:aws:ssm:us-west-2:123456789012:parameter/browsers/*"]
  }

  expect_failures = [var.readable_parameters]
}

