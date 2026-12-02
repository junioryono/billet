# Workspace owners' credential homes on EFS (#1176, #1184): one encrypted file system,
# its mount targets, billet's deny-only file-system policy, the client role every
# workspace's credential is minted from, and the control plane's grant to make each
# owner's access point and mint.
#
# THE CONTROL PLANE MAKES EVERY ACCESS POINT, never this module: one per owner, with a
# uid the ledger allocates, at that owner's first workspace. Terraform makes the place
# they live and the policy that keeps them apart, and nothing that names an owner.
#
# EVERY POLICY BUT AWS BACKUP'S ROLE'S IS THE GENERATOR'S, committed under policy/ and held equal to
# internal/awspolicy and internal/efshome by internal/tfpolicy's drift test, so what the
# module grants and what billet calls and checks cannot disagree.

data "aws_partition" "this" {}

data "aws_region" "this" {}

data "aws_caller_identity" "this" {}

locals {
  partition = data.aws_partition.this.partition
  region    = data.aws_region.this.region
  account   = data.aws_caller_identity.this.account_id

  tags = merge(var.tags, {
    "sh.billet.module" = "terraform-aws-billet"
    "Name"             = "${var.name}-homes"
  })

  client_role_name = "${var.name}-homes-client"

  # THE KEYS AWS BACKUP USES: the file system's and the vault's, as AWS reads them back,
  # whether a customer's or AWS's own.
  backup_keys = var.backup ? distinct([aws_efs_file_system.homes.kms_key_id, aws_backup_vault.homes[0].kms_key_arn]) : []

  # ONE ROLE, NAMED ONCE: the grant goes to the role the client role trusts, its name the
  # last segment of its ARN, past any path.
  control_plane_role_name = element(split("/", var.control_plane_role_arn), length(split("/", var.control_plane_role_arn)) - 1)

  # The file-system ARN's placeholder is replaced WHOLE, before the partition, region
  # and account sentinels are: the deny-only policy names no ARN but the file system's.
  deny_only_policy = replace(file("${path.module}/policy/deny-only-policy.json"),
    "arn:aws:elasticfilesystem:us-west-2:000000000000:file-system/fs-00000000000000000",
  aws_efs_file_system.homes.arn)

  client_policy = replace(replace(replace(replace(
    file("${path.module}/policy/homes-client-policy.json"),
    "fs-TFFILESYSTEM", aws_efs_file_system.homes.id),
    "TFPARTITION", local.partition),
    "TFREGION", local.region),
  "TFACCOUNT", local.account)

  # THE CLIENT ROLE BY THE ARN ITS OWN RESOURCE ANSWERS, replaced whole and first: a
  # grant composed from its name could land before that role is made, on whatever role
  # already had the name.
  control_plane_policy = replace(replace(replace(replace(replace(
    file("${path.module}/policy/control-plane-homes-policy.json"),
    "arn:TFPARTITION:iam::TFACCOUNT:role/TFCLIENTROLE", aws_iam_role.client.arn),
    "fs-TFFILESYSTEM", aws_efs_file_system.homes.id),
    "TFPARTITION", local.partition),
    "TFREGION", local.region),
  "TFACCOUNT", local.account)
}

resource "aws_efs_file_system" "homes" {
  creation_token   = "${var.name}-homes"
  encrypted        = true
  kms_key_id       = var.kms_key_arn != "" ? var.kms_key_arn : null
  performance_mode = "generalPurpose"
  throughput_mode  = "elastic"

  # OWNERS' HOMES OUTLIVE THE STACK. A `terraform destroy` that took them would remove
  # every owner's agent configuration and conversations; an operator who means it
  # removes this guard first.
  lifecycle {
    prevent_destroy = true
  }

  tags = local.tags
}

# DENIES ONLY: without TLS, without an access point, as root, not through a mount target,
# and through EFS's own endpoints. Access is the client role's, through one access point
# its credential's session policy names; a file system with no policy admits any client
# that reaches a mount target (read 2026-12-02), which billet check refuses.
resource "aws_efs_file_system_policy" "homes" {
  file_system_id = aws_efs_file_system.homes.id
  policy         = local.deny_only_policy

  # NEVER REMOVED UNDER A REACHABLE MOUNT TARGET: removing it is EFS's open default for
  # anything that reaches a mount target. A change to it is made in place; an operator
  # who means to remove it removes the mount targets first, then this guard.
  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_security_group" "homes" {
  name        = "${var.name}-homes"
  description = "NFS to the billet homes mount targets, from workspace node tunnels alone"
  vpc_id      = var.vpc_id
  tags        = local.tags
}

resource "aws_vpc_security_group_ingress_rule" "homes_nfs" {
  for_each = var.client_cidrs

  security_group_id = aws_security_group.homes.id
  description       = "NFS from a workspace node tunnel"
  ip_protocol       = "tcp"
  from_port         = 2049
  to_port           = 2049
  cidr_ipv4         = each.value
  tags              = local.tags
}

# BY THE CALLER'S KEY, NOT BY SUBNET ID: a subnet the same apply creates has no id at
# plan, and reordering keys replaces nothing. AND ONLY ONCE THE POLICY IS IN PLACE: a
# file system with no policy admits any client that reaches a mount target, so nothing is
# reachable before billet's denials are; a destroy removes the targets first, for the
# same reason.
resource "aws_efs_mount_target" "homes" {
  for_each = var.subnets

  file_system_id  = aws_efs_file_system.homes.id
  subnet_id       = each.value
  security_groups = [aws_security_group.homes.id]

  depends_on = [aws_efs_file_system_policy.homes]

  # ONE A ZONE, AS EFS TAKES THEM: two subnets in one zone would make one target and
  # fail the other, checked before either is made.
  lifecycle {
    precondition {
      condition     = length(distinct([for s in data.aws_subnet.homes : s.availability_zone_id])) == length(var.subnets)
      error_message = "subnets must each be in a zone of their own: EFS takes one mount target a zone."
    }

    precondition {
      condition     = alltrue([for s in data.aws_subnet.homes : s.vpc_id == var.vpc_id])
      error_message = "subnets must each be in vpc_id, where the homes' security group is."
    }

    # IPV4 TARGETS ONLY, which billet's tunnel dials: an IPv6-only subnet takes none.
    precondition {
      condition     = alltrue([for s in data.aws_subnet.homes : !s.ipv6_native])
      error_message = "subnets must each carry IPv4: an IPv6-only subnet takes no IPv4 mount target."
    }
  }
}

data "aws_subnet" "homes" {
  for_each = var.subnets

  id = each.value
}

# THE ROLE AS IAM HAS IT, when the caller named one that exists already.
data "aws_iam_role" "control_plane" {
  count = var.verify_control_plane_role ? 1 : 0

  name = local.control_plane_role_name
}

# THE CLIENT ROLE, TRUSTING THE CONTROL PLANE'S ROLE ALONE: every workspace's credential
# is minted from it under a session policy naming one owner's access point, so its own
# wider grant (every access point of the file system) never leaves the control plane.
resource "aws_iam_role" "client" {
  name                 = local.client_role_name
  max_session_duration = 3600
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { AWS = var.control_plane_role_arn }
    }]
  })
  tags = local.tags

  # NEVER TRUSTING ANOTHER ACCOUNT'S ROLE, OR A ROLE OTHER THAN THE ONE GRANTED, checked
  # here and not only where the grant is attached: an ARN known only at apply would
  # otherwise reach this trust first.
  lifecycle {
    precondition {
      condition     = split(":", var.control_plane_role_arn)[4] == local.account
      error_message = "control_plane_role_arn must be a role in this account."
    }

    precondition {
      condition     = !var.verify_control_plane_role || try(data.aws_iam_role.control_plane[0].arn, "") == var.control_plane_role_arn
      error_message = "control_plane_role_arn must be the ARN of the role its name names, path included."
    }
  }
}

resource "aws_iam_role_policy" "client" {
  name   = "${var.name}-homes-client"
  role   = aws_iam_role.client.id
  policy = local.client_policy
}

# A MANAGED POLICY, NOT AN INLINE ONE: the control plane's role on the co-located root
# carries the fleet's inline policies already, and IAM bounds a role's inline policies
# together at 10,240 characters, which a full root with this grant inline can pass.
resource "aws_iam_policy" "control_plane" {
  name   = "${var.name}-control-plane-homes"
  policy = local.control_plane_policy
  tags   = local.tags
}

resource "aws_iam_role_policy_attachment" "control_plane" {
  role       = local.control_plane_role_name
  policy_arn = aws_iam_policy.control_plane.arn

  # THE ROLE IS IN THIS ACCOUNT AND IS THE ONE ITS ARN NAMES, so the name its ARN ends in
  # names it: a role's name is unique in its account whatever its path, and one in another
  # account, or under another path, would grant a namesake here, or nothing.
  lifecycle {
    precondition {
      condition     = split(":", var.control_plane_role_arn)[4] == local.account
      error_message = "control_plane_role_arn must be a role in this account."
    }

    precondition {
      condition     = !var.verify_control_plane_role || try(data.aws_iam_role.control_plane[0].arn, "") == var.control_plane_role_arn
      error_message = "control_plane_role_arn must be the ARN of the role its name names, path included."
    }
  }
}

# A DAILY RECOVERY POINT OF EVERY OWNER'S HOME, kept backup_retention_days: an agent's
# configuration and conversations are an owner's own work.
resource "aws_backup_vault" "homes" {
  count = var.backup ? 1 : 0

  name        = "${var.name}-homes"
  kms_key_arn = var.kms_key_arn != "" ? var.kms_key_arn : null
  tags        = local.tags
}

resource "aws_backup_plan" "homes" {
  count = var.backup ? 1 : 0

  name = "${var.name}-homes"

  rule {
    rule_name         = "daily"
    target_vault_name = aws_backup_vault.homes[0].name
    schedule          = "cron(0 5 * * ? *)"

    lifecycle {
      delete_after = var.backup_retention_days
    }
  }

  tags = local.tags
}

resource "aws_iam_role" "backup" {
  count = var.backup ? 1 : 0

  name = "${var.name}-homes-backup"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "backup.${data.aws_partition.this.dns_suffix}" }
    }]
  })
  tags = local.tags
}

# WHAT AWS BACKUP NEEDS FOR THIS FILE SYSTEM AND THIS VAULT: the EFS part of AWS's
# AWSBackupServiceRolePolicyForBackup (version 30, read 2026-12-02), scoped to the homes,
# rather than that managed policy itself, which reaches every file system, snapshot and
# database in the account. ONE GRANT STAYS ACCOUNT-WIDE, as AWS's own is: tagging a
# recovery point, whose ARN names no vault. The KMS grants name the file system's key and
# the vault's, as AWS reads them back.
resource "aws_iam_role_policy" "backup" {
  count = var.backup ? 1 : 0

  name = "${var.name}-homes-backup"
  role = aws_iam_role.backup[0].id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "HomesFileSystem"
        Effect   = "Allow"
        Action   = ["elasticfilesystem:Backup", "elasticfilesystem:DescribeTags"]
        Resource = aws_efs_file_system.homes.arn
      },
      {
        Sid      = "HomesVault"
        Effect   = "Allow"
        Action   = ["backup:DescribeBackupVault", "backup:CopyIntoBackupVault"]
        Resource = aws_backup_vault.homes[0].arn
      },
      {
        Sid       = "HomesRecoveryPoints"
        Effect    = "Allow"
        Action    = ["backup:TagResource"]
        Resource  = "arn:${local.partition}:backup:${local.region}:${local.account}:recovery-point:*"
        Condition = { StringEquals = { "aws:PrincipalAccount" = "$${aws:ResourceAccount}" } }
      },
      {
        Sid      = "ResourceDiscovery"
        Effect   = "Allow"
        Action   = ["tag:GetResources"]
        Resource = "*"
      },
      {
        Sid      = "KMSDescribe"
        Effect   = "Allow"
        Action   = ["kms:DescribeKey"]
        Resource = local.backup_keys
      },
      {
        Sid       = "KMSGrantsForAWSResources"
        Effect    = "Allow"
        Action    = ["kms:CreateGrant"]
        Resource  = local.backup_keys
        Condition = { Bool = { "kms:GrantIsForAWSResource" = "true" } }
      },
    ]
  })
}

resource "aws_backup_selection" "homes" {
  count = var.backup ? 1 : 0

  # ONLY ONCE THE ROLE MAY SELECT AND BACK UP: AWS Backup refuses a selection whose role
  # lacks its permissions, and the provider retries in the slot the policy needs.
  depends_on = [aws_iam_role_policy.backup]

  name         = "${var.name}-homes"
  plan_id      = aws_backup_plan.homes[0].id
  iam_role_arn = aws_iam_role.backup[0].arn
  resources    = [aws_efs_file_system.homes.arn]
}
