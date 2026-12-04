# homes-efs

Workspace owners' credential homes on EFS ([#1176](https://github.com/billet-dev/billet/issues/1176), [ADR-017](../../../../../docs/reference/decisions/adr-017-workspaces.md)): the place each owner's agent configuration lives across their workspaces. The root module composes it behind `enable_homes`; see [docs/deploying/efs-homes.md](../../../../../docs/deploying/efs-homes.md) for the whole setup.

## What it makes, and what it never does

| Resource | What it is |
|---|---|
| `aws_efs_file_system.homes` | One encrypted file system, elastic throughput, `prevent_destroy`. |
| `aws_efs_file_system_policy.homes` | billet's deny-only policy: no access without TLS, without an access point, as root, other than through a mount target, or through EFS's own endpoints. |
| `aws_efs_mount_target.homes`, `aws_security_group.homes`, `aws_vpc_security_group_ingress_rule.homes_nfs` | A mount target in each subnet named, admitting TCP 2049 from `client_cidrs` alone. |
| `aws_iam_role.client`, `aws_iam_role_policy.client` | The role every workspace's credential is minted from: it trusts the control plane's role alone, and may mount and write only through an access point. |
| `aws_iam_policy.control_plane`, `aws_iam_role_policy_attachment.control_plane` | A managed policy attached to the control plane's role, outside the inline policies it already carries: make, describe and tag access points, read the file system, its policy and its mount targets, and assume the client role. Nothing deletes. |
| `aws_backup_vault.homes`, `aws_backup_plan.homes`, `aws_backup_selection.homes`, `aws_iam_role.backup`, `aws_iam_role_policy.backup` | A daily recovery point kept `backup_retention_days` (35), taken by a role that may back up this file system into this vault, using their two keys; it may also tag a recovery point in the account, whose ARN names no vault, as AWS's own backup policy does. Off with `backup = false`. |

**The control plane makes every access point, never this module**: one per owner, forcing a uid the ledger allocates and rooting them at `/homes/<org id>/<user id>`, created 0700, at that owner's first workspace. Terraform makes the place they live and the policy that keeps them apart, and names no owner.

**Every policy is the generator's.** `policy/control-plane-homes-policy.json` and `policy/homes-client-policy.json` are `internal/awspolicy`'s, and `policy/deny-only-policy.json` is `internal/efshome`'s, committed and held byte for byte by `internal/tfpolicy`'s drift test (`UPDATE_TF_POLICY=1` regenerates them); the module substitutes the partition, region, account, file system and role into them. `billet init iam` prints the same grants from `billet.yaml`, with `--homes-client` for the client role's.

## Using it on its own

The root composes it behind `enable_homes`. A root of your own pins it to a release, as every billet module is pinned:

```hcl
module "homes" {
  source = "github.com/billet-dev/billet//terraform/modules/billet/modules/homes-efs?ref=v0.57.0"

  name                   = "acme-ci"
  vpc_id                 = "vpc-0123456789abcdef0"
  subnets                = { a = "subnet-0123456789abcdef0" }
  client_cidrs           = { vpc = "10.0.0.0/16" }
  control_plane_role_arn = "arn:aws:iam::123456789012:role/acme-ci-control-plane"
}

# THE NAMES billet init homes READS, from the root's own outputs.
output "homes_file_system_id" {
  value = module.homes.file_system_id
}

output "homes_region" {
  value = module.homes.region
}

output "homes_client_role_arn" {
  value = module.homes.client_role_arn
}

output "homes_mount_target_ips" {
  value = module.homes.mount_target_ips
}
```

The control plane's role is the only principal the client role trusts, and it carries the homes grant: every host carrying that role can mint any owner's home credential, so it is the controller's alone. On the co-located root it is the fleet's node role, so attach the fleet's instance profile to the controller alone.

## Reaching the mount targets

A workspace node carries each owner's NFS to a mount target through its own TLS tunnel, so it must reach a mount target's address on TCP 2049. A node in the VPC does. A node outside AWS reaches the VPC through the collection's `warp_connector` or `cloudflared_connector` role, whose traffic arrives with a source inside the VPC's range, which `client_cidrs` admits (measured over WARP on 2026-12-02); name a connector's own range in `client_cidrs` only if its traffic arrives from one.

## Outputs

`file_system_id`, `region` and `client_role_arn` are `server.workspaces.homes.efs`'s three required fields, which `billet init homes` prints from them; `mount_target_ips` are what a node's tunnel must reach.
