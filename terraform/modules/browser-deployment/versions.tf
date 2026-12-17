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
  }
}
