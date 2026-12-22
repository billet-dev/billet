# THE CODE-ARTIFACT BUCKET a browser golden's MicroVM image is built from, which the node writes under
# billet-microvm-images/ and never overwrites, and the build role reads.
# No access logging: the artifacts bucket holds what the deployment's own images are built from,
# read and written by its roles alone through TLS; a logging bucket would be a third bucket to own.
# Not versioned: the node writes each artifact under a name of its own and never overwrites one, so
# a version could only ever be the first.
#trivy:ignore:AVD-AWS-0089
#trivy:ignore:AVD-AWS-0090
resource "aws_s3_bucket" "artifacts" {
  bucket        = "${var.name}-artifacts-${local.account}"
  force_destroy = var.force_destroy

  tags = local.tags
}

# THE BROWSER CONTEXTS' BUCKET, holding each context's sealed versions under contexts/: ciphertext
# alone, whose keys the ledger and this module's KMS key hold.
# No access logging: the contexts bucket holds ciphertext billet sealed, read and written by the
# host's role alone through TLS; a logging bucket would be a third bucket to own and expire.
#trivy:ignore:AVD-AWS-0089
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
# S3's own key on purpose: an artifact is what the deployment's own golden image is built from (the
# operator's linux/amd64 billet and the image's build files), nothing secret. The module grants it to
# the build role and the host's role, and its policy refuses plain HTTP; a KMS key would add a key
# policy as a second gate on reading it, which the account's one deployment does not need.
#trivy:ignore:AVD-AWS-0132
resource "aws_s3_bucket_server_side_encryption_configuration" "artifacts" {
  bucket = aws_s3_bucket.artifacts.id

  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

# S3's own key on purpose: a context is ciphertext already, sealed by billet before it is written
# (its keys wrapped under the sealing key made in this module's KMS key, `billet sealing key init
# --kms`), and a KMS key here would be one more grant the node needs for nothing.
#trivy:ignore:AVD-AWS-0132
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
# applications' contexts, secrets and webhooks. KMS holds it; billet records its id and ARN (a key in KMS has
# no fingerprint billet could take), and the host's role uses it through the three operations
# sealing asks.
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

# THE BACKUPS' BUCKET (#2237): `billet local backup`'s archives of the control plane, uploaded by
# billet-backup.timer through backup.s3. The state volume is kept with the host but is one volume,
# and the archives the timer writes locally are on the host's root disk, so this is the copy that
# survives the host and its volume together. billet never deletes an archive (internal/archivestore
# has no delete, and the host's role is granted none), so retention is the bucket's: versioned, an
# archive expired backup_retention_days after its upload (null keeps every one), and a superseded
# version, an expired archive's among them, removed backup_noncurrent_days after that.
#
# ITS OWN KEY, NOT S3'S: an archive carries the deployment's identity and its node-wire authority's
# key, so the bucket is encrypted under a key of the module's own, which the host's role uses only
# through S3 (the generator's kms:ViaService condition).
# No access logging: the backups bucket is written by the host's role alone through TLS; a logging
# bucket would be another bucket to own and expire.
#trivy:ignore:AVD-AWS-0089
resource "aws_s3_bucket" "backups" {
  bucket        = "${var.name}-backups-${local.account}"
  force_destroy = var.force_destroy

  tags = local.tags
}

resource "aws_s3_bucket_public_access_block" "backups" {
  bucket                  = aws_s3_bucket.backups.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "backups" {
  bucket = aws_s3_bucket.backups.id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_kms_key" "backups" {
  description             = "billet ${var.name}: backups"
  enable_key_rotation     = true
  deletion_window_in_days = var.sealing_key_deletion_days

  tags = local.tags
}

resource "aws_kms_alias" "backups" {
  name          = "alias/${var.name}-backups"
  target_key_id = aws_kms_key.backups.key_id
}

resource "aws_s3_bucket_server_side_encryption_configuration" "backups" {
  bucket = aws_s3_bucket.backups.id

  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm     = "aws:kms"
      kms_master_key_id = aws_kms_key.backups.arn
    }
    bucket_key_enabled = true
  }
}

resource "aws_s3_bucket_policy" "backups" {
  bucket = aws_s3_bucket.backups.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "DenyInsecureTransport"
      Effect    = "Deny"
      Principal = "*"
      Action    = "s3:*"
      Resource  = ["arn:${data.aws_partition.this.partition}:s3:::${aws_s3_bucket.backups.bucket}", "arn:${data.aws_partition.this.partition}:s3:::${aws_s3_bucket.backups.bucket}/*"]
      Condition = { Bool = { "aws:SecureTransport" = "false" } }
    }]
  })

  depends_on = [aws_s3_bucket_public_access_block.backups]
}

resource "aws_s3_bucket_versioning" "backups" {
  bucket = aws_s3_bucket.backups.id

  versioning_configuration {
    status = "Enabled"
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "backups" {
  bucket = aws_s3_bucket.backups.id

  rule {
    id     = "noncurrent-backups"
    status = "Enabled"

    filter {}

    # AN ARCHIVE EXPIRES BY ITS AGE, since billet deletes none and each is under a key of its own:
    # without this the current archives grow for as long as the deployment runs.
    dynamic "expiration" {
      for_each = var.backup_retention_days == null ? [] : [var.backup_retention_days]

      content {
        days = expiration.value
      }
    }

    noncurrent_version_expiration {
      noncurrent_days = var.backup_noncurrent_days
    }

    abort_incomplete_multipart_upload {
      days_after_initiation = 1
    }
  }

  # THE DELETE MARKER AN EXPIRY LEAVES goes once nothing is under it, which a rule with days cannot
  # ask in the same expiration.
  dynamic "rule" {
    for_each = var.backup_retention_days == null ? [] : ["expired-delete-markers"]

    content {
      id     = rule.value
      status = "Enabled"

      filter {}

      expiration {
        expired_object_delete_marker = true
      }
    }
  }

  depends_on = [aws_s3_bucket_versioning.backups]
}
