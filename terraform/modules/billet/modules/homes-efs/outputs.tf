output "file_system_id" {
  description = "The homes file system, server.workspaces.homes.efs.file_system_id."
  value       = aws_efs_file_system.homes.id
}

output "region" {
  description = "The homes file system's region, server.workspaces.homes.efs.region."
  value       = data.aws_region.this.region
}

output "client_role_arn" {
  description = "The role every workspace's credential is minted from, server.workspaces.homes.efs.client_role_arn."
  value       = aws_iam_role.client.arn
}

output "security_group_id" {
  description = "The mount targets' security group, admitting NFS from client_cidrs alone."
  value       = aws_security_group.homes.id
}

output "mount_target_ips" {
  description = "Each mount target's address, which a workspace node's tunnel must reach on TCP 2049."
  value       = [for mt in aws_efs_mount_target.homes : mt.ip_address]
}
