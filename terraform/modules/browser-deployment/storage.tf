# THE CODE-ARTIFACT BUCKET a browser golden's MicroVM image is built from, which the node writes under
# billet-microvm-images/ and never overwrites, and the build role reads.
resource "aws_s3_bucket" "artifacts" {
  bucket        = "${var.name}-artifacts-${local.account}"
  force_destroy = var.force_destroy

  tags = local.tags
}

# THE BROWSER CONTEXTS' BUCKET, holding each context's sealed versions under contexts/: ciphertext
# alone, whose keys the ledger and this module's KMS key hold.
resource "aws_s3_bucket" "contexts" {
  bucket        = "${var.name}-contexts-${local.account}"
  force_destroy = var.force_destroy

  tags = local.tags
}

# EACH BUCKET'S SETTINGS WRITTEN OUT, never a for_each over the two: a scanner reads each resource
# beside its bucket, and one it cannot follow reads as a bucket left public.
resource "aws_s3_bucket_public_access_block" "artifacts" {
  bucket                  = aws_s3_bucket.artifacts.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_public_access_block" "contexts" {
  bucket                  = aws_s3_bucket.contexts.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "artifacts" {
  bucket = aws_s3_bucket.artifacts.id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_ownership_controls" "contexts" {
  bucket = aws_s3_bucket.contexts.id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

# S3'S OWN KEY: a context is sealed by billet before it is written, and an artifact is what the
# deployment's own image is built from, so a key of the module's own here would be one more grant
# the build role and the node need for nothing.
resource "aws_s3_bucket_server_side_encryption_configuration" "artifacts" {
  bucket = aws_s3_bucket.artifacts.id

  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "contexts" {
  bucket = aws_s3_bucket.contexts.id

  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

locals {
  tls_only = {
    for name, bucket in { artifacts = aws_s3_bucket.artifacts.bucket, contexts = aws_s3_bucket.contexts.bucket } :
    name => jsonencode({
      Version = "2012-10-17"
      Statement = [{
        Sid       = "DenyInsecureTransport"
        Effect    = "Deny"
        Principal = "*"
        Action    = "s3:*"
        Resource  = ["arn:${data.aws_partition.this.partition}:s3:::${bucket}", "arn:${data.aws_partition.this.partition}:s3:::${bucket}/*"]
        Condition = { Bool = { "aws:SecureTransport" = "false" } }
      }]
    })
  }
}

resource "aws_s3_bucket_policy" "artifacts" {
  bucket = aws_s3_bucket.artifacts.id
  policy = local.tls_only["artifacts"]

  depends_on = [aws_s3_bucket_public_access_block.artifacts]
}

resource "aws_s3_bucket_policy" "contexts" {
  bucket = aws_s3_bucket.contexts.id
  policy = local.tls_only["contexts"]

  depends_on = [aws_s3_bucket_public_access_block.contexts]
}

# THE CONTEXTS' VERSIONS KEPT AND THEN EXPIRED, as billet check's retention check reads: a version a
# context superseded or deleted stays recoverable for contexts_noncurrent_days, then goes.
resource "aws_s3_bucket_versioning" "contexts" {
  bucket = aws_s3_bucket.contexts.id

  versioning_configuration {
    status = "Enabled"
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "contexts" {
  bucket = aws_s3_bucket.contexts.id

  rule {
    id     = "noncurrent-contexts"
    status = "Enabled"

    filter {}

    noncurrent_version_expiration {
      noncurrent_days = var.contexts_noncurrent_days
    }

    abort_incomplete_multipart_upload {
      days_after_initiation = 1
    }
  }

  depends_on = [aws_s3_bucket_versioning.contexts]
}

# THE SEALING KEY, the control plane's key-encryption key for what it keeps at rest (#1024): its
# applications' contexts, secrets and webhooks. KMS holds it; billet keeps its id and fingerprint, and
# the host's role uses it through the three operations sealing asks.
resource "aws_kms_key" "sealing" {
  description             = "billet ${var.name}: sealing"
  enable_key_rotation     = true
  deletion_window_in_days = var.sealing_key_deletion_days

  tags = local.tags
}

resource "aws_kms_alias" "sealing" {
  name          = "alias/${var.name}-sealing"
  target_key_id = aws_kms_key.sealing.key_id
}
