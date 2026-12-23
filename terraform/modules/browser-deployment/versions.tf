terraform {
  # Matches the consumer floor the rest of this repository's modules declare.
  required_version = ">= 1.9"

  required_providers {
    aws = {
      source = "hashicorp/aws"
      # 6.61 is the first release with aws_lambdacore_network_connector, the egress connector
      # a session's MicroVM leaves through.
      version = ">= 6.61"
    }
    # THE WAKER'S CODE (#2256), zipped from the module's source at plan time, for scale_to_zero.
    archive = {
      source  = "hashicorp/archive"
      version = ">= 2.0"
    }
    # THE DEPLOYMENT'S IDENTITY (#2367): 16 random bytes chosen once and kept in state, so the
    # IAM can name the owner tag's value before billet first starts.
    random = {
      source  = "hashicorp/random"
      version = ">= 3.6"
    }
  }
}
