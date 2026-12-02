variable "name" {
  description = "Prefix for every named resource this module creates."
  type        = string

  validation {
    # THE ROOT'S EXACT RULE: this child is an exported entry point of its own.
    condition     = can(regex("^[a-z][a-z0-9-]{1,30}$", var.name))
    error_message = "name must be 2-31 lowercase letters, digits or hyphens starting with a letter."
  }
}

variable "vpc_id" {
  description = "The VPC the homes' mount targets and their security group live in. This child never creates a network."
  type        = string
}

variable "subnets" {
  description = "One subnet in each Availability Zone the homes are mounted from, keyed by a name of your choosing (a zone's, say): a mount target is made in each, and a node's tunnel tries them in turn. Keyed so a subnet this apply creates, whose id is unknown at plan, can be named, and so reordering them replaces nothing."
  type        = map(string)

  validation {
    condition     = length(var.subnets) > 0 && length(distinct(values(var.subnets))) == length(var.subnets)
    error_message = "subnets must name at least one subnet, each once: EFS takes one mount target a zone."
  }
}

variable "client_cidrs" {
  description = "Where a workspace node's tunnel reaches the mount targets from, the only sources the security group admits NFS (TCP 2049) from, keyed by a name of your choosing: the VPC's own range, and a WARP or cloudflared connector's when nodes outside AWS arrive through one. Never 0.0.0.0/0."
  type        = map(string)

  validation {
    condition = length(var.client_cidrs) > 0 && length(distinct(values(var.client_cidrs))) == length(var.client_cidrs) && alltrue([
      for c in values(var.client_cidrs) : try(cidrnetmask(c), "0.0.0.0") != "0.0.0.0"
    ])
    error_message = "client_cidrs must name at least one IPv4 CIDR, each once, and never a /0."
  }
}

variable "control_plane_role_arn" {
  description = "The ARN of the role the control plane runs as, path included: the client role trusts it alone, and the homes grant is attached to it, by the name its ARN ends in. On the co-located topology it is the fleet's node role, and every host carrying that role's instance profile can mint any owner's home credential, so attach that profile to the controller alone."
  type        = string

  validation {
    condition     = can(regex("^arn:[a-z-]+:iam::[0-9]{12}:role/", var.control_plane_role_arn))
    error_message = "control_plane_role_arn must be an IAM role's ARN."
  }
}

variable "verify_control_plane_role" {
  description = "Look the control plane's role up by its name and require its ARN to be control_plane_role_arn exactly, path included, before any IAM is written. A root that passes a role it makes in the same apply, whose ARN is that role's own, turns it off: the lookup would find nothing at plan."
  type        = bool
  default     = true
}

variable "kms_key_arn" {
  description = "A customer-managed KMS key to encrypt the file system with; empty uses EFS's own key. Either way the file system is encrypted at rest."
  type        = string
  default     = ""
}

variable "backup" {
  description = "Back the homes up with AWS Backup, a daily recovery point kept for backup_retention_days."
  type        = bool
  default     = true
}

variable "backup_retention_days" {
  description = "How many days each daily recovery point of the homes is kept."
  type        = number
  default     = 35

  validation {
    condition     = var.backup_retention_days >= 1
    error_message = "backup_retention_days must be at least 1."
  }
}

variable "tags" {
  description = "Tags added to every resource this module creates."
  type        = map(string)
  default     = {}
}
