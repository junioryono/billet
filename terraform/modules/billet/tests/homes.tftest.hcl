# The EFS homes' plan tests (#1176, #1184), against the child directly. Same mocked
# provider as every other suite here: no credentials, nothing created.
#
# WHAT THESE ASSERT IS WHAT KEEPS ONE OWNER'S HOME FROM ANOTHER'S: the file system is
# encrypted and carries billet's deny-only policy over its own ARN, NFS reaches it from
# the named ranges alone and only once that policy is in place, the client role trusts
# the control plane's role alone and mounts only through an access point, and the
# control plane's grant deletes nothing.
#
# EVERY POLICY IS COMPARED WHOLE with the committed rendering, substituted here from the
# mock's values: internal/tfpolicy holds the rendering to its generator, and this holds
# the module to the rendering, so a policy written in HCL beside it, or one substitution
# dropped, fails.

mock_provider "aws" {
  mock_data "aws_caller_identity" {
    defaults = {
      account_id = "123456789012"
    }
  }

  mock_data "aws_partition" {
    defaults = {
      partition  = "aws"
      dns_suffix = "amazonaws.com"
    }
  }

  mock_data "aws_region" {
    defaults = {
      region = "us-west-2"
    }
  }

  # THE ROLE AS IAM HAS IT, under its path, as the caller names it.
  mock_data "aws_iam_role" {
    defaults = {
      arn = "arn:aws:iam::123456789012:role/platform/billet-test-node"
    }
  }
}

override_resource {
  target          = aws_efs_file_system.homes
  override_during = plan
  values = {
    id         = "fs-0123456789abcdef0"
    arn        = "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/fs-0123456789abcdef0"
    kms_key_id = "arn:aws:kms:us-west-2:123456789012:key/efs-default"
  }
}

override_data {
  target = data.aws_subnet.homes["a"]
  values = {
    availability_zone_id = "usw2-az1"
    vpc_id               = "vpc-0123456789abcdef0"
  }
}

override_data {
  target = data.aws_subnet.homes["b"]
  values = {
    availability_zone_id = "usw2-az2"
    vpc_id               = "vpc-0123456789abcdef0"
  }
}

override_resource {
  target          = aws_iam_role.client
  override_during = plan
  values = {
    # A PATH NO NAME WOULD COMPOSE, so the grant is seen to take the role's own ARN.
    arn = "arn:aws:iam::123456789012:role/svc/billet-test-homes-client"
  }
}

override_resource {
  target          = aws_iam_policy.control_plane
  override_during = plan
  values = {
    arn = "arn:aws:iam::123456789012:policy/billet-test-control-plane-homes"
  }
}

override_resource {
  target          = aws_security_group.homes
  override_during = plan
  values = {
    id = "sg-0homes0000000001"
  }
}

override_resource {
  target          = aws_backup_vault.homes
  override_during = plan
  values = {
    arn         = "arn:aws:backup:us-west-2:123456789012:backup-vault:billet-test-homes"
    kms_key_arn = "arn:aws:kms:us-west-2:123456789012:key/backup-default"
  }
}

variables {
  name                   = "billet-test"
  vpc_id                 = "vpc-0123456789abcdef0"
  subnets                = { a = "subnet-0aaa", b = "subnet-0bbb" }
  client_cidrs           = { vpc = "10.2.0.0/16", warp = "100.96.0.0/12" }
  control_plane_role_arn = "arn:aws:iam::123456789012:role/platform/billet-test-node"
}

run "the_file_system_is_encrypted_and_its_policy_is_billets_deny_only_one" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  assert {
    condition     = aws_efs_file_system.homes.encrypted
    error_message = "the homes file system must be encrypted at rest"
  }

  assert {
    condition = jsondecode(aws_efs_file_system_policy.homes.policy) == jsondecode(replace(
      file("./modules/homes-efs/policy/deny-only-policy.json"),
      "arn:aws:elasticfilesystem:us-west-2:000000000000:file-system/fs-00000000000000000",
    "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/fs-0123456789abcdef0"))
    error_message = "the file system's policy must be billet's deny-only rendering over its own ARN, whole"
  }

  assert {
    condition = alltrue([
      for s in jsondecode(aws_efs_file_system_policy.homes.policy).Statement : s.Effect == "Deny"
    ]) && length(jsondecode(aws_efs_file_system_policy.homes.policy).Statement) == 5
    error_message = "the file system's policy must be five denials and allow nothing"
  }
}

run "nfs_reaches_the_mount_targets_from_the_named_ranges_alone" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  assert {
    condition     = length(aws_efs_mount_target.homes) == 2 && aws_efs_mount_target.homes["a"].subnet_id == "subnet-0aaa" && aws_efs_mount_target.homes["b"].subnet_id == "subnet-0bbb"
    error_message = "a mount target must be made in each subnet named, by its key"
  }

  # EVERY TARGET BEHIND THE HOMES' OWN GROUP, AND EVERY NFS RULE IN IT.
  assert {
    condition = alltrue([
      for mt in aws_efs_mount_target.homes : mt.security_groups == toset(["sg-0homes0000000001"])
      ]) && alltrue([
      for r in aws_vpc_security_group_ingress_rule.homes_nfs : r.security_group_id == "sg-0homes0000000001"
    ])
    error_message = "every mount target must sit behind the homes' security group, and every NFS rule be in it"
  }

  assert {
    condition = alltrue([
      for r in aws_vpc_security_group_ingress_rule.homes_nfs :
      r.ip_protocol == "tcp" && r.from_port == 2049 && r.to_port == 2049
      ]) && toset([for r in aws_vpc_security_group_ingress_rule.homes_nfs : r.cidr_ipv4]) == toset([
      "10.2.0.0/16", "100.96.0.0/12"
    ])
    error_message = "the security group must admit TCP 2049 from client_cidrs and nothing else"
  }
}

run "the_whole_internet_is_never_a_client" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  variables {
    client_cidrs = { anywhere = "0.0.0.0/0" }
  }

  expect_failures = [var.client_cidrs]
}

run "the_client_role_trusts_the_control_plane_alone_and_mounts_through_an_access_point" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  # THE ROLE'S OWN ARN, ITS PATH INCLUDED: one composed from its name would name a
  # principal that does not exist.
  assert {
    condition = jsondecode(aws_iam_role.client.assume_role_policy) == {
      Version   = "2012-10-17"
      Statement = [{ Effect = "Allow", Action = "sts:AssumeRole", Principal = { AWS = "arn:aws:iam::123456789012:role/platform/billet-test-node" } }]
    }
    error_message = "the client role must trust the control plane's role, by its ARN, and nothing else"
  }

  assert {
    condition     = aws_iam_role.client.max_session_duration == 3600
    error_message = "a home credential lives an hour, and the role must not allow longer"
  }

  assert {
    condition = jsondecode(aws_iam_role_policy.client.policy) == jsondecode(replace(replace(replace(replace(
      file("./modules/homes-efs/policy/homes-client-policy.json"),
      "fs-TFFILESYSTEM", "fs-0123456789abcdef0"),
      "TFPARTITION", "aws"),
      "TFREGION", "us-west-2"),
    "TFACCOUNT", "123456789012"))
    error_message = "the client role's policy must be billet's rendering, whole"
  }
}

run "the_control_plane_makes_access_points_and_mints_and_deletes_nothing" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  assert {
    condition     = aws_iam_role_policy_attachment.control_plane.role == "billet-test-node" && aws_iam_role_policy_attachment.control_plane.policy_arn == "arn:aws:iam::123456789012:policy/billet-test-control-plane-homes"
    error_message = "the homes grant must be this module's policy, attached to the control plane's role by the name its ARN ends in"
  }

  # THE CLIENT ROLE BY ITS OWN RESOURCE'S ARN, replaced whole before the other sentinels.
  assert {
    condition = jsondecode(aws_iam_policy.control_plane.policy) == jsondecode(replace(replace(replace(replace(replace(
      file("./modules/homes-efs/policy/control-plane-homes-policy.json"),
      "arn:TFPARTITION:iam::TFACCOUNT:role/TFCLIENTROLE", "arn:aws:iam::123456789012:role/svc/billet-test-homes-client"),
      "fs-TFFILESYSTEM", "fs-0123456789abcdef0"),
      "TFPARTITION", "aws"),
      "TFREGION", "us-west-2"),
    "TFACCOUNT", "123456789012"))
    error_message = "the control plane's homes grant must be billet's rendering, whole"
  }

  assert {
    condition     = !strcontains(lower(aws_iam_policy.control_plane.policy), "delete") && !strcontains(aws_iam_policy.control_plane.policy, "TF")
    error_message = "the control plane's homes grant must delete nothing, and every sentinel must be substituted"
  }
}

run "backups_are_daily_and_kept_as_long_as_asked" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  # A NON-DEFAULT RETENTION, so the assertion proves the variable is wired.
  variables {
    backup_retention_days = 21
  }

  assert {
    condition = length(aws_backup_plan.homes) == 1 && length(aws_backup_plan.homes[0].rule) == 1 && alltrue([
      for r in aws_backup_plan.homes[0].rule : r.schedule == "cron(0 5 * * ? *)" && length(r.lifecycle) == 1 && alltrue([
        for l in r.lifecycle : l.delete_after == 21
      ])
    ])
    error_message = "the homes must be backed up daily, each recovery point kept backup_retention_days"
  }

  # ONE SELECTION, OF THIS FILE SYSTEM.
  assert {
    condition     = length(aws_backup_selection.homes) == 1 && aws_backup_selection.homes[0].resources == toset(["arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/fs-0123456789abcdef0"])
    error_message = "the plan must back up the homes file system and nothing else"
  }

  # THE BACKUP ROLE'S POLICY, WHOLE: the file system and the vault, and the grants AWS's
  # own policy keeps account-wide.
  assert {
    condition = jsondecode(aws_iam_role_policy.backup[0].policy) == {
      Version = "2012-10-17"
      Statement = [
        { Sid = "HomesFileSystem", Effect = "Allow", Action = ["elasticfilesystem:Backup", "elasticfilesystem:DescribeTags"], Resource = "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/fs-0123456789abcdef0" },
        { Sid = "HomesVault", Effect = "Allow", Action = ["backup:DescribeBackupVault", "backup:CopyIntoBackupVault"], Resource = "arn:aws:backup:us-west-2:123456789012:backup-vault:billet-test-homes" },
        { Sid = "HomesRecoveryPoints", Effect = "Allow", Action = ["backup:TagResource"], Resource = "arn:aws:backup:us-west-2:123456789012:recovery-point:*", Condition = { StringEquals = { "aws:PrincipalAccount" = "$${aws:ResourceAccount}" } } },
        { Sid = "ResourceDiscovery", Effect = "Allow", Action = ["tag:GetResources"], Resource = "*" },
        { Sid = "KMSDescribe", Effect = "Allow", Action = ["kms:DescribeKey"], Resource = ["arn:aws:kms:us-west-2:123456789012:key/efs-default", "arn:aws:kms:us-west-2:123456789012:key/backup-default"] },
        { Sid = "KMSGrantsForAWSResources", Effect = "Allow", Action = ["kms:CreateGrant"], Resource = ["arn:aws:kms:us-west-2:123456789012:key/efs-default", "arn:aws:kms:us-west-2:123456789012:key/backup-default"], Condition = { Bool = { "kms:GrantIsForAWSResource" = "true" } } },
      ]
    }
    error_message = "the backup role's policy must be the homes' file system, vault and their keys, and the recovery points' tag"
  }
}

run "no_backup_when_turned_off" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  variables {
    backup = false
  }

  assert {
    condition     = length(aws_backup_plan.homes) == 0 && length(aws_backup_vault.homes) == 0 && length(aws_backup_selection.homes) == 0 && length(aws_iam_role.backup) == 0 && length(aws_iam_role_policy.backup) == 0
    error_message = "with backup off, no backup resource may be made"
  }
}

# WITH A CUSTOMER-MANAGED KEY, THE BACKUP ROLE'S KMS GRANTS NAME IT ALONE.
run "a_customer_key_narrows_the_backup_roles_kms" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  variables {
    kms_key_arn = "arn:aws:kms:us-west-2:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab"
  }

  assert {
    condition = length([
      for s in jsondecode(aws_iam_role_policy.backup[0].policy).Statement : s if startswith(s.Sid, "KMS")
      ]) == 2 && alltrue([
      for s in jsondecode(aws_iam_role_policy.backup[0].policy).Statement :
      s.Resource == ["arn:aws:kms:us-west-2:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab"] if startswith(s.Sid, "KMS")
    ])
    error_message = "with kms_key_arn, the backup role's KMS grants must name that key alone"
  }
}

# A CONTROL PLANE ROLE IN ANOTHER ACCOUNT IS REFUSED before the client role trusts it; the
# grant, which needs the client role, is never made.
run "a_control_plane_role_in_another_account_is_refused" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  # THE ACCOUNT CHECKS ALONE, as the root relies on them: no lookup by name.
  variables {
    control_plane_role_arn    = "arn:aws:iam::210987654321:role/billet-test-node"
    verify_control_plane_role = false
  }

  expect_failures = [aws_iam_role.client]
}

# TWO SUBNETS IN ONE ZONE ARE REFUSED BEFORE EITHER MOUNT TARGET IS MADE.
run "two_subnets_in_one_zone_are_refused" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  override_data {
    target = data.aws_subnet.homes["b"]
    values = {
      availability_zone_id = "usw2-az1"
      vpc_id               = "vpc-0123456789abcdef0"
    }
  }

  expect_failures = [aws_efs_mount_target.homes]
}

# A SUBNET IN ANOTHER VPC IS REFUSED BEFORE EITHER MOUNT TARGET IS MADE.
run "a_subnet_in_another_vpc_is_refused" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  override_data {
    target = data.aws_subnet.homes["b"]
    values = {
      availability_zone_id = "usw2-az2"
      vpc_id               = "vpc-0ffffffffffffffff"
    }
  }

  expect_failures = [aws_efs_mount_target.homes]
}

# A ROLE UNDER ANOTHER PATH THAN THE ONE NAMED IS REFUSED before the client role trusts it:
# its name would grant the role that exists, which is not the one named.
run "a_role_under_another_path_is_refused" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  variables {
    control_plane_role_arn = "arn:aws:iam::123456789012:role/old/billet-test-node"
  }

  expect_failures = [aws_iam_role.client]
}

# A RANGE WITH NO PREFIX, OR ANY /0, IS REFUSED BY ITS OWN MESSAGE.
run "a_range_with_no_prefix_is_refused" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  variables {
    client_cidrs = { host = "10.0.0.10" }
  }

  expect_failures = [var.client_cidrs]
}

run "any_slash_zero_is_refused" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  variables {
    client_cidrs = { everything = "192.0.2.1/0" }
  }

  expect_failures = [var.client_cidrs]
}

# TWO KEYS FOR ONE SUBNET, OR ONE RANGE TWICE, ARE REFUSED.
run "a_subnet_named_twice_is_refused" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  variables {
    subnets = { a = "subnet-0aaa", again = "subnet-0aaa" }
  }

  expect_failures = [var.subnets]
}

run "a_range_named_twice_is_refused" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  variables {
    client_cidrs = { vpc = "10.2.0.0/16", again = "10.2.0.0/16" }
  }

  expect_failures = [var.client_cidrs]
}

# AN IPV6-ONLY SUBNET IS REFUSED BEFORE EITHER MOUNT TARGET IS MADE: it takes no IPv4 one.
run "an_ipv6_only_subnet_is_refused" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  override_data {
    target = data.aws_subnet.homes["b"]
    values = {
      availability_zone_id = "usw2-az2"
      vpc_id               = "vpc-0123456789abcdef0"
      ipv6_native          = true
    }
  }

  expect_failures = [aws_efs_mount_target.homes]
}
