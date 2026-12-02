# The EFS homes' plan tests (#1176, #1184), against the child directly. Same mocked
# provider as every other suite here: no credentials, nothing created.
#
# WHAT THESE ASSERT IS WHAT KEEPS ONE OWNER'S HOME FROM ANOTHER'S: the file system is
# encrypted and carries billet's deny-only policy over its own ARN, NFS reaches it from
# the named ranges alone, the client role trusts the control plane's role alone and mounts
# only through an access point, and the control plane's grant deletes nothing.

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
}

override_resource {
  target          = aws_efs_file_system.homes
  override_during = plan
  values = {
    id  = "fs-0123456789abcdef0"
    arn = "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/fs-0123456789abcdef0"
  }
}

variables {
  name                    = "billet-test"
  vpc_id                  = "vpc-0123456789abcdef0"
  subnet_ids              = ["subnet-0aaa", "subnet-0bbb"]
  client_cidrs            = ["10.2.0.0/16", "100.96.0.0/12"]
  control_plane_role_name = "billet-test-node"
}

run "the_file_system_is_encrypted_and_denies_what_billet_denies" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  assert {
    condition     = aws_efs_file_system.homes.encrypted
    error_message = "the homes file system must be encrypted at rest"
  }

  # EVERY STATEMENT DENIES, OVER THIS FILE SYSTEM ALONE: the committed policy's placeholder
  # ARN was replaced whole, and nothing allows.
  assert {
    condition = alltrue([
      for s in jsondecode(aws_efs_file_system_policy.homes.policy).Statement :
      s.Effect == "Deny" && s.Resource == "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/fs-0123456789abcdef0"
    ]) && length(jsondecode(aws_efs_file_system_policy.homes.policy).Statement) == 5
    error_message = "the file system's policy must be billet's five denials over its own ARN, and nothing else"
  }

  assert {
    condition     = !strcontains(aws_efs_file_system_policy.homes.policy, "000000000000")
    error_message = "the deny-only policy still names its placeholder file system"
  }
}

run "nfs_reaches_the_mount_targets_from_the_named_ranges_alone" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  assert {
    condition     = length(aws_efs_mount_target.homes) == 2
    error_message = "a mount target must be made in each subnet named"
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
    client_cidrs = ["0.0.0.0/0"]
  }

  expect_failures = [var.client_cidrs]
}

run "the_client_role_trusts_the_control_plane_alone_and_mounts_through_an_access_point" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  assert {
    condition     = jsondecode(aws_iam_role.client.assume_role_policy).Statement[0].Principal.AWS == "arn:aws:iam::123456789012:role/billet-test-node" && length(jsondecode(aws_iam_role.client.assume_role_policy).Statement) == 1
    error_message = "the client role must trust the control plane's role and nothing else"
  }

  assert {
    condition     = aws_iam_role.client.max_session_duration == 3600
    error_message = "a home credential lives an hour, and the role must not allow longer"
  }

  assert {
    condition     = jsondecode(aws_iam_role_policy.client.policy).Statement[0].Condition.StringLike["elasticfilesystem:AccessPointArn"] == "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/*" && jsondecode(aws_iam_role_policy.client.policy).Statement[0].Resource[0] == "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/fs-0123456789abcdef0"
    error_message = "the client role must mount this file system only through one of its account's access points"
  }
}

run "the_control_plane_makes_access_points_and_mints_and_deletes_nothing" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  assert {
    condition     = aws_iam_role_policy.control_plane.role == "billet-test-node"
    error_message = "the homes grant must be the control plane's role's"
  }

  assert {
    condition     = !strcontains(lower(aws_iam_role_policy.control_plane.policy), "delete") && !strcontains(aws_iam_role_policy.control_plane.policy, "TF")
    error_message = "the control plane's homes grant must delete nothing, and every sentinel must be substituted"
  }

  assert {
    condition     = contains(jsondecode(aws_iam_role_policy.control_plane.policy).Statement[1].Resource, "arn:aws:iam::123456789012:role/billet-test-homes-client")
    error_message = "the control plane must be able to assume the homes client role"
  }
}

run "backups_are_daily_and_can_be_turned_off" {
  command = plan

  module {
    source = "./modules/homes-efs"
  }

  assert {
    condition     = length(aws_backup_plan.homes) == 1 && alltrue([for r in aws_backup_plan.homes[0].rule : r.schedule == "cron(0 5 * * ? *)" && alltrue([for l in r.lifecycle : l.delete_after == 35])]) && length(aws_backup_plan.homes[0].rule) == 1
    error_message = "the homes must be backed up daily and kept 35 days by default"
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
    condition     = length(aws_backup_plan.homes) == 0 && length(aws_backup_vault.homes) == 0 && length(aws_backup_selection.homes) == 0 && length(aws_iam_role.backup) == 0
    error_message = "with backup off, no backup resource may be made"
  }
}
