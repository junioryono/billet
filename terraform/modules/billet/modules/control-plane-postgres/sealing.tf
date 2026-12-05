# THE CONTROLLER'S GRANT FOR ITS SEALING KEYS HELD IN AWS KMS (#1024, #1060).
#
# billet seals what it keeps at rest on someone's behalf (workspace secrets, browser
# contexts) under data keys wrapped by a key-encryption key, and that key may be held in
# KMS (`billet sealing key init --kms`). The control plane then calls exactly three
# operations on exactly those keys, kms:GenerateDataKey, kms:Encrypt and kms:Decrypt, and
# never describes, disables or deletes one: that is an operator's act in AWS.
#
# BILLET'S OWN GENERATOR'S OUTPUT, byte-for-byte the rendering the SQLite profile commits
# and `billet init iam --control-plane-sealing` prints, held to internal/awspolicy by
# internal/tfpolicy. Its one resource is a placeholder ARN, replaced quotes and all by the
# keys given here, so the grant names those keys and nothing else.
#
# A KEY IN KMS IS WHAT A STANDBY NEEDS NO IMPORT FOR: every controller of an active/passive
# pair uses it with its own role, so each controller's role carries this grant.
locals {
  sealing_placeholder = "\"arn:aws:kms:us-east-1:000000000000:key/TFSEALINGKEYS\""
  sealing_policy = replace(file("${path.module}/policy/sealing-policy.json"), local.sealing_placeholder,
  join(", ", [for arn in sort(var.sealing_kms_key_arns) : jsonencode(arn)]))
}

# ON THIS CHILD'S OWN ROLE, as its backup and state-secret grants: a controller given a
# supplied profile is refused the keys by the variable's validation rather than left
# without a grant it believes it has.
resource "aws_iam_role_policy" "sealing" {
  count = length(var.sealing_kms_key_arns) > 0 && var.create_instance_profile ? 1 : 0

  name   = "${var.name}-control-plane-sealing"
  role   = aws_iam_role.this[0].id
  policy = local.sealing_policy
}
