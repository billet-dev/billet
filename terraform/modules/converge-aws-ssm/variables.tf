variable "name" {
  description = "Name prefix for every resource this module creates."
  type        = string

  validation {
    # 47, NOT 50: this prefixes "-managed-instance" (17 characters), and IAM
    # refuses a role name over 64.
    condition     = can(regex("^[a-z0-9][a-z0-9-]{1,45}[a-z0-9]$", var.name))
    error_message = "name must be 3-47 lowercase alphanumerics or hyphens, not starting or ending with a hyphen: it prefixes an S3 bucket name and an IAM role name that appends -managed-instance."
  }
}

variable "github_repository" {
  description = "The owner/repo allowed to assume the CI role through GitHub's OIDC provider. A converge can install a GitHub App private key, so this must name one repository rather than an organisation-wide wildcard."
  type        = string

  validation {
    condition     = can(regex("^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$", var.github_repository))
    error_message = "github_repository must be exactly owner/repo. A wildcard would let any repository in the org assume a role that can read the transfer bucket."
  }
}

variable "github_branch" {
  description = "The branch a workflow must run on to assume the CI role. The trust policy matches the full subject repo:<repository>:ref:refs/heads/<this>, which a pull-request job CANNOT produce -- a PR job's subject is either repo:<repository>:pull_request or, if it declares an environment, repo:<repository>:environment:<name>. Neither is a ref subject."
  type        = string
  default     = "main"
}

variable "github_subject" {
  description = "Override the exact OIDC subject to trust. REQUIRED for repositories created after 2026-07-15 or opted into immutable subjects, whose subjects carry ids (repo:org@OWNER_ID/repo@REPO_ID:ref:refs/heads/main) and which the name-based default cannot authenticate. Also the way to trust an environment subject, having read the note on github_branch about what that does and does not exclude. Empty uses repo:<repository>:ref:refs/heads/<branch>. Matched with StringEquals either way; never a wildcard."
  type        = string
  default     = ""
}

variable "github_oidc_provider_arn" {
  description = "ARN of an existing GitHub OIDC provider in this account. Empty creates one; set it when the account already has a provider, because a second one for the same issuer is refused by IAM."
  type        = string
  default     = ""
}

variable "transfer_object_expiry_days" {
  description = "How long an object in the transfer bucket survives before lifecycle expiry. Ansible deletes its own objects at the end of a run; this bounds what an interrupted run leaves behind, and those objects can contain secrets from a task's arguments."
  type        = number
  default     = 1

  validation {
    condition     = var.transfer_object_expiry_days >= 1 && var.transfer_object_expiry_days <= 30
    error_message = "transfer_object_expiry_days must be between 1 and 30: these objects can carry a GitHub App private key, and keeping them longer than a debugging window has no upside."
  }
}

variable "max_session_duration" {
  description = "The longest a workflow may hold the CI role, in seconds (IAM's max_session_duration). The hour IAM gives is what aws-actions/configure-aws-credentials asks for by default; a converge that needs longer raises this and asks for it with role-duration-seconds. A run whose credentials expire stops part way and cannot release the guard it holds."
  type        = number
  default     = 3600

  validation {
    condition     = var.max_session_duration >= 3600 && var.max_session_duration <= 43200 && floor(var.max_session_duration) == var.max_session_duration
    error_message = "max_session_duration is whole seconds between 3600 (one hour) and 43200 (twelve), the range IAM takes."
  }
}

variable "tags" {
  description = "Tags applied to every resource that accepts them."
  type        = map(string)
  default     = {}
}

variable "hybrid_activation" {
  description = "Whether to make the SSM hybrid activation non-EC2 hosts register through, and its managed-instance role. True keeps what this module always made; false, for a deployment whose hosts are all EC2 instances, makes neither, since an unused activation is still a live enrolment credential (#2360). An EC2 host is reached by carrying the tag sh.billet.converge = name itself. The default may become false in a later release, announced in its notes."
  type        = bool
  default     = true
}

variable "readable_parameters" {
  description = "SSM parameters' ARNs the CI role may read with ssm:GetParameter, for values a converge resolves on its runner, such as the DSN a browser deployment's ledger names (#2359). Empty grants none."
  type        = list(string)
  default     = []

  validation {
    condition     = alltrue([for a in var.readable_parameters : can(regex("^arn:[^:]+:ssm:[^:]+:[0-9]{12}:parameter/.+$", a))])
    error_message = "readable_parameters holds SSM parameters' full ARNs (arn:PARTITION:ssm:REGION:ACCOUNT:parameter/NAME), never a wildcard."
  }

  validation {
    condition     = alltrue([for a in var.readable_parameters : !strcontains(a, "*") && !strcontains(a, "?") && !strcontains(a, "$${")])
    error_message = "readable_parameters names each parameter exactly: a wildcard (* or ?) would let a converge read every value it matches, and a policy variable ($${...}) one the role's caller chooses."
  }
}

