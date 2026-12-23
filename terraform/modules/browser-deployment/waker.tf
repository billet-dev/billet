# SCALE TO ZERO (#2256): a deployment whose host stops when idle, the schedule that wakes it for its due
# work, and the function that wakes it for a client. For a development deployment alone: a session asked
# of a stopped host waits for it to boot, 27 to 38 s to its CDP (measured 2026-12-17).

locals {
  scale_to_zero = var.scale_to_zero ? 1 : 0

  # THE NAMES THE HOST'S GRANT AND ITS CONFIGURATION BOTH SAY: the schedules an idle stop writes are
  # <name>-<20 digits> in this module's own group.
  wake_group  = "${var.name}-wake"
  wake_prefix = var.name

  # THE IDLE STOP'S GRANT IS THE GENERATOR'S as every other is (iam.tf), its account and region
  # replaced first.
  idle_stop_policy = [for doc in [file("${path.module}/policy/idle-stop-policy.json")] :
    replace(replace(replace(replace(replace(replace(doc,
      "000000000000", local.account), "us-west-2", local.region),
      ":instance/TFHOST", ":instance/${aws_instance.host.id}"),
      ":schedule/TFWAKEGROUP/TFWAKEPREFIX-", ":schedule/${local.wake_group}/${local.wake_prefix}-"),
      ":role/TFWAKEROLE", ":role/${var.name}-wake"),
    ":TFWAKEQUEUE", ":${var.name}-wake-failed")
  ][0]

  # server.idle_stop, as the host's converge takes it, and nothing where the host never stops.
  server_idle_stop = {
    for k, v in {
      idle_stop = {
        after = var.scale_to_zero_after
        wake = {
          role        = one(aws_iam_role.wake[*].arn)
          group       = local.wake_group
          prefix      = local.wake_prefix
          dead_letter = one(aws_sqs_queue.wake_failed[*].arn)
        }
      }
    } : k => v if var.scale_to_zero
  }
}

resource "aws_iam_role_policy" "host_idle_stop" {
  count = local.scale_to_zero

  name   = "idle-stop"
  role   = aws_iam_role.host.id
  policy = local.idle_stop_policy
}

# THE GROUP IS THIS MODULE'S OWN: the wake role trusts Scheduler for this group alone, and a destroy
# takes the schedules left in it. Scheduler hands a role a group's ARN as its source, never one
# schedule's (AWS's EventBridge Scheduler user guide, read 2026-12-23).
resource "aws_scheduler_schedule_group" "wake" {
  count = local.scale_to_zero

  name = local.wake_group
  tags = local.tags
}

# WHERE A WAKE THAT KEPT FAILING LANDS, which the control plane reads once its host is up and says.
resource "aws_sqs_queue" "wake_failed" {
  count = local.scale_to_zero

  name                      = "${var.name}-wake-failed"
  message_retention_seconds = 1209600
  sqs_managed_sse_enabled   = true
  tags                      = local.tags
}

# THE WAKE'S ROLE STARTS ONE INSTANCE, assumed by Scheduler for this group's schedules alone.
resource "aws_iam_role" "wake" {
  count = local.scale_to_zero

  name        = "${var.name}-wake"
  description = "billet: starts the browser deployment's stopped host for its due work"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "scheduler.${data.aws_partition.this.dns_suffix}" }
      Condition = {
        StringEquals = {
          "aws:SourceAccount" = local.account
          "aws:SourceArn"     = "arn:${data.aws_partition.this.partition}:scheduler:${local.region}:${local.account}:schedule-group/${local.wake_group}"
        }
      }
    }]
  })

  tags = local.tags
}

resource "aws_iam_role_policy" "wake" {
  count = local.scale_to_zero

  name = "wake"
  role = aws_iam_role.wake[0].id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "StartTheHost"
        Effect   = "Allow"
        Action   = "ec2:StartInstances"
        Resource = "arn:${data.aws_partition.this.partition}:ec2:${local.region}:${local.account}:instance/${aws_instance.host.id}"
      },
      {
        Sid      = "SayWhatFailed"
        Effect   = "Allow"
        Action   = "sqs:SendMessage"
        Resource = aws_sqs_queue.wake_failed[0].arn
      },
    ]
  })
}

# THE WAKER: what a client asks before it connects, since a stopped host answers nothing. It starts
# this one host and can stop nothing.
data "archive_file" "waker" {
  count = local.scale_to_zero

  type        = "zip"
  source_file = "${path.module}/lambda/waker.py"
  # Under the root's .terraform, writable even where a git-sourced module's cache is not, and keyed so
  # that two deployments never share a path.
  output_path = "${path.root}/.terraform/billet-${local.account}-${local.region}-${var.name}-waker.zip"
}

resource "aws_iam_role" "waker" {
  count = local.scale_to_zero

  name        = "${var.name}-waker"
  description = "billet: the function that wakes the browser deployment's stopped host for a client"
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

resource "aws_iam_role_policy" "waker" {
  count = local.scale_to_zero

  name = "waker"
  role = aws_iam_role.waker[0].id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        # DescribeInstances takes no resource.
        Sid      = "ReadTheHostsState"
        Effect   = "Allow"
        Action   = "ec2:DescribeInstances"
        Resource = "*"
      },
      {
        Sid      = "StartTheHost"
        Effect   = "Allow"
        Action   = "ec2:StartInstances"
        Resource = "arn:${data.aws_partition.this.partition}:ec2:${local.region}:${local.account}:instance/${aws_instance.host.id}"
      },
      {
        Sid      = "Logs"
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "${aws_cloudwatch_log_group.waker[0].arn}:*"
      },
    ]
  })
}

# EVERY CALL IS ONE LINE HERE: who called, and whether it started the host. Under CloudWatch's own
# encryption: a line holds a caller's name and a state, never a token, and a key of its own would cost
# more a month than the stopped deployment's function.
#trivy:ignore:AVD-AWS-0017
resource "aws_cloudwatch_log_group" "waker" {
  count = local.scale_to_zero

  name              = "/aws/lambda/${var.name}-waker"
  retention_in_days = 90
  tags              = local.tags
}

# No X-Ray tracing: two EC2 calls and one line in the log say all there is, and tracing would need a
# grant of its own.
#trivy:ignore:AVD-AWS-0066
resource "aws_lambda_function" "waker" {
  count = local.scale_to_zero

  function_name    = "${var.name}-waker"
  role             = aws_iam_role.waker[0].arn
  runtime          = "python3.13"
  handler          = "waker.handler"
  filename         = data.archive_file.waker[0].output_path
  source_code_hash = data.archive_file.waker[0].output_base64sha256
  # LONGER THAN ITS THREE CALLS TO EC2 CAN TAKE (waker.py bounds each to 8 s), so a call EC2 never answered
  # is still logged.
  timeout = 30
  tags    = local.tags

  environment {
    variables = {
      for k, v in {
        BILLET_INSTANCE_ID = aws_instance.host.id
        BILLET_EDGE_URL    = var.edge_url
        # HASHES ALONE, never a token: these are in this module's state and the function's configuration.
        BILLET_WAKER_TOKEN_SHA256S = join(",", var.waker_token_sha256s)
      } : k => v if v != ""
    }
  }

  # A FUNCTION WHOSE ROLE CANNOT YET LOG would leave its first calls unrecorded.
  depends_on = [aws_cloudwatch_log_group.waker, aws_iam_role_policy.waker]
}

# WITH A TOKEN THE URL IS PUBLIC and the function refuses whoever holds none; without one AWS_IAM is
# Lambda's to hold.
resource "aws_lambda_function_url" "waker" {
  count = local.scale_to_zero

  function_name      = aws_lambda_function.waker[0].function_name
  authorization_type = length(var.waker_token_sha256s) > 0 ? "NONE" : "AWS_IAM"
}

# THE TWO GRANTS A PUBLIC URL NEEDS, written out: the provider adds its own only when it makes a URL
# public at its creation (v6.75.0, read 2026-12-23), so a first token given to a waker already applied
# for AWS_IAM would leave every caller answered 403. NAMED THROUGH THE URL, so they are written after the
# provider's own: its two take no lock, and Lambda can lose one of two writes to a policy at once.
resource "aws_lambda_permission" "waker_public_url" {
  count = var.scale_to_zero && length(var.waker_token_sha256s) > 0 ? 1 : 0

  statement_id           = "BilletWakerUrl"
  action                 = "lambda:InvokeFunctionUrl"
  function_name          = aws_lambda_function_url.waker[0].function_name
  principal              = "*"
  function_url_auth_type = "NONE"
}

# THROUGH THE URL ALONE, never the function invoked beside it.
resource "aws_lambda_permission" "waker_public_invoke" {
  count = var.scale_to_zero && length(var.waker_token_sha256s) > 0 ? 1 : 0

  statement_id             = "BilletWakerInvoke"
  action                   = "lambda:InvokeFunction"
  function_name            = aws_lambda_function_url.waker[0].function_name
  principal                = "*"
  invoked_via_function_url = true
}

# A HOST LEFT STOPPED WITH NOTHING TO WAKE IT is said at every plan and apply, and stops neither: turning
# scale_to_zero off under a stopped host does this.
check "the_host_can_be_woken" {
  assert {
    condition     = var.scale_to_zero || !contains(["stopping", "stopped"], aws_instance.host.instance_state)
    error_message = "The host is stopped, and without scale_to_zero nothing will start it. Start it with `aws ec2 start-instances --instance-ids ${aws_instance.host.id}`; the README's \"Turning it off\" is the order that avoids this."
  }
}
