# A sealing key held in AWS KMS

What billet's sealing (#1024, [ADR-039](../decisions/adr-039-sealing.md)) did with a key-encryption key held in AWS KMS, against a real key, on 2026-12-01: `TestLiveSealingKeyInKMS` in `internal/ops/host`, which drives billet's own `billet sealing key` commands, its backup and its restore.

## The account, the key and the role

- **The account:** a development AWS account, region us-west-2.
- **The key:** one symmetric key (`SYMMETRIC_DEFAULT`, `ENCRYPT_DECRYPT`), key id `7a8e4978-87c8-4c9f-bbc8-2761f348e1d2`. It was made for this run on 2026-12-01, and named and tagged for it.
- **The role:** one role, made for the run and deleted after it on 2026-12-01. Its only policy was the statement billet's own IAM generator renders for a sealing key in KMS (`awspolicy.Sealing`): `kms:Decrypt`, `kms:Encrypt` and `kms:GenerateDataKey` on that one key's ARN, and nothing else. The test ran with the role's credentials, assumed for the run and passed in the environment. No profile was named and no long-lived key was made.
- **The key's deletion:** scheduled on 2026-12-01 at the minimum waiting period, seven days, for 2026-12-08. Until then it can still be cancelled, so the run proves that KMS refuses a key while its deletion is pending, not that the key is destroyed. Its deletion becomes irreversible when that window closes.

Nothing else in the account was made or changed.

## What was measured

| Question | Answer (2026-12-01) |
|---|---|
| Does `billet sealing key init --kms` name the key only once it answers? | **Yes.** The key was probed (a data key asked for and opened again, two of the three granted operations) and then named current. |
| Does a value sealed under it open, and does `key status` say so? | **Yes**, and `key status` said the key answers from the host. |
| What does KMS answer an action the role is not granted? | `DescribeKey` was refused with **`AccessDeniedException`**: the grant is exactly the three operations billet calls. |
| How large an encryption context does KMS accept? | A data key bound to a **512-byte owner**, billet's longest, was accepted. An owner of 4096 bytes was accepted too; one of 8192 bytes was refused with **`ValidationException`**. |
| Does a rotation move every data key out of KMS to a key file, and back in? | **Yes**, and the value opened after each. One key allows only that: a rotation from one key in KMS to another needs a second key, which this run did not make. |
| Does a ledger whose current key is in KMS back up and restore? | **Yes.** Its archive carried no key, and the key file it had rotated out to travelled in a key archive of its own. |
| After the key's deletion was scheduled, does a backup taken before a shred open what the shred destroyed? | **No.** The backup, restored onto a fresh host, opened nothing. KMS refused the data key's unwrapping with **`KMSInvalidStateException`**, which billet reports as a key KMS will not use (`sealing.ErrKeyUnusable`). |

## What this does not show

- The client as it merged. The run measured the provider as it stood at commit `39e4bf681`; review after it added the client's ARN and partition rule, its refusal of a redirect, the reduction of what an answer or a credential source wrote to fixed words, and fresh storage for each attempt's answer. Each is tested against a fake that records what it is sent; none was measured against KMS again, because the role is deleted and the key is pending deletion. A re-measurement needs a new key.
- A rotation between two keys in KMS, which needs a second key.
- How long KMS took to answer, and its rate limits under many opens. billet asks KMS for every open (ADR-039), so a busy deployment's cost and latency are unmeasured.
- A key in another region than the controller's, or in another account.
- What CloudTrail recorded. AWS documents that it logs the encryption context in the clear (read 2026-12-01), which is why billet binds names and ids there and never a value.
