# Attaching over SSH as the user who triggered a job

What GitHub answered to the reads [ADR-035](../decisions/adr-035-ssh-attach.md) decides who may attach from, and what the SSH library did with the shapes the gateway relies on.

## GitHub's record of a run attempt, a permission and a key page

Measured on 2026-11-30 against the test organization's private jobs repository, through billet's own client for the test App (`TestLiveSSHAttachReads`), whose installation holds exactly billet's runner permissions: `actions: read`, `metadata: read` and `organization_self_hosted_runners: write`. The run was a `workflow_dispatch` the organization's owner started.

- **The attempt's record** (`GET /repos/{o}/{r}/actions/runs/{id}/attempts/1`) was read with `actions: read`, and carried `triggering_actor` with a login, an id and `type: User`, `event`, `repository.full_name` and `head_repository.full_name`, the same repository for a run that is not a fork's.
- **A job's record** (`GET /repos/{o}/{r}/actions/jobs/{id}`) was read with `actions: read` and carried `run_id`, `run_attempt` and `runner_name`, the run and attempt it ran in and the billet runner it ran on (measured the same day for a completed `workflow_dispatch` run).
- **An attempt the run does not have** (`/attempts/99`) was answered 404, which billet reads as an error, never as another attempt's record.
- **A collaborator's permission** (`GET /repos/{o}/{r}/collaborators/{login}/permission`) was read with `metadata: read` alone: the owner's was `admin`. An account with no access to the private repository (`octocat`) was answered 200 with `permission: none` and an empty `role_name`, not 404, so billet reads a 404 as the repository unseen, could-not-tell, and never as no access. Read with the owner's own token the same day, the same two answers.
- **An account's key page** (`https://github.com/<login>.keys`) served one key a line as `type base64` with no comment, an empty 200 for an account that lists none, and a 404 for a login GitHub does not know (`no-such-user-billet-probe-zz9`); a login in another case (`OctoCat`) was answered as the account's own.

## The SSH library

`golang.org/x/crypto` v0.57.0, read and exercised by `internal/sshattach`'s tests on 2026-11-30:

- A key the client offers is passed to `PublicKeyCallback` before the client proves it holds it, and what that returns is cached by the library per key; the `Permissions` a handshake ends with are those of the key the client signed with, and `VerifiedPublicKeyCallback` runs only after the signature verified.
- A signature that does not verify ends the connection rather than letting the client try another key, so a client cannot stage "offered one key, proved another" through it; the gateway's own check that the permissions name the proved key is tested by calling the callback directly.
- Go's client never offers a key it will not sign with in one attempt, and a signer that fails ends its `publickey` method, which it does not try twice.
