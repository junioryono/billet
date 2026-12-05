# THE CONTROLLER'S GRANT FOR ITS SEALING KEYS HELD IN AWS KMS (#1024, #1060).
#
# billet seals what it keeps at rest on someone's behalf (workspace secrets, browser
# contexts) under data keys wrapped by a key-encryption key, and that key may be held in
# KMS (`billet sealing key init --kms`). The control plane then calls exactly three
# operations on exactly those keys, kms:GenerateDataKey, kms:Encrypt and kms:Decrypt, and
# never describes, disables or deletes one: that is an operator's act in AWS.
#
# BILLET'S OWN GENERATOR'S OUTPUT, the rendering `billet init iam --control-plane-sealing`
# prints, committed under policy/ and held to internal/awspolicy by internal/tfpolicy. Its
# one resource is a placeholder ARN, replaced quotes and all by the keys given here, so
# the grant names those keys and nothing else.
#
# THE KEYS ARE THE LEDGER'S. Name every key in KMS the ledger's registry names that
# values still wait on; `billet init iam --control-plane-sealing` reads them from the
# ledger and prints the same statement.
locals {
  sealing_placeholder = "\"arn:aws:kms:us-east-1:000000000000:key/TFSEALINGKEYS\""
  sealing_policy = replace(file("${path.module}/policy/sealing-policy.json"), local.sealing_placeholder,
  join(", ", [for arn in sort(var.sealing_kms_key_arns) : jsonencode(arn)]))

  # ON WHICHEVER ROLE THE CONTROLLER RUNS WITH, as the backup grant: this child's own, or
  # the role behind the profile it was given.
  sealing_role_name = var.create_instance_profile ? aws_iam_role.this[0].name : var.instance_profile_role_name
}

resource "aws_iam_role_policy" "sealing" {
  count = length(var.sealing_kms_key_arns) > 0 ? 1 : 0

  name   = "${var.name}-control-plane-sealing"
  role   = local.sealing_role_name
  policy = local.sealing_policy
}
