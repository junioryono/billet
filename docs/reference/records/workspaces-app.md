# The workspaces App

What GitHub actually did for the facts a target's workspaces App and its repository tokens rest on ([ADR-017](../decisions/adr-017-workspaces.md), #512), measured on 2026-11-30 against api.github.com from the development Mac, on the test organisation `billet-testbed`.

## The proof's reads, with `metadata: read` alone

Measured with the organisation's runner App (`billet-testbed-ci`), installed on every repository, through an installation token minted with `permissions: {metadata: read}` and nothing else, before the workspaces App existed, so the workspaces App's permission set was fixed on what these needed.

| Request | Answer |
|---|---|
| `POST /app/installations/{id}/access_tokens` with `{"permissions":{"metadata":"read"}}` | 201; `permissions` `{"metadata":"read"}`, `repository_selection` `all`, no `repositories` listed |
| `GET /user/{id}` for the organisation's owner, and for `octocat` (583231) | 200, each with its login and id |
| `GET /user/{id}` for an id no account has | 404 |
| `GET /users/{login}` | 200, with the id and `type` `User` |
| `GET /repos/billet-testbed/jobs` (private) | 200: `id`, `full_name`, `owner.id` (the organisation's), `owner.type` `Organization`, `archived` `false`, `private` `true` |
| `GET /repos/BILLET-TESTBED/JOBS` | 200, `full_name` in its canonical spelling, `billet-testbed/jobs` |
| `GET /repos/billet-testbed/<no such repository>` | 404 |
| `GET /repos/billet-testbed/jobs/collaborators/<the owner>/permission` | 200: `permission` `admin`, `role_name` `admin`, `user.id` the owner's, `user.permissions.push` `true` |
| the same for `octocat`, who has no access to the private repository | 200, not 404: `permission` `none`, `role_name` `""`, `user.id` 583231, every `user.permissions` flag `false` |
| the same for a login no account has | 404, `"<login> is not a user"` |
| `DELETE /installation/token` with the token itself | 204; the same token then answers 401, and a second `DELETE` answers 401 |
| `GET /repositories/1428039985` (the same repository, by id) | 200, `full_name` and `owner.id` as by name |
| `GET /repositories/1428039985/collaborators/<the owner>/permission` | 200, `permission` `admin`, the owner's `user.id` |
| the same for `octocat` | 200, `permission` `none`, `user.id` 583231 |
| `GET /repositories/<an id no repository has>/collaborators/<the owner>/permission` | 404 |

So `metadata: read` is enough for every read the proof makes, by name or by id, and the workspaces App's set is `metadata: read`, `contents: write` and `pull_requests: write`, nothing more. A stranger is answered with `permission: none`, not a 404, which billet refuses like any answer but `admin` and `write`. A revocation answered 401 is a token already ended.

## A workspace token's mint and scope

Not measured yet. `Mint` refuses any answer that is not exactly one document carrying one token, `repository_selection: selected`, exactly one `repositories` entry with the asked id and its `full_name`, `contents: write` and `pull_requests: write` (with or without `metadata: read`) and an expiry within the hour, so if GitHub's answer to a `repository_ids` mint differs from that shape, every mint fails closed rather than handing anything out. `TestLiveWorkspacesApp` (`internal/integration`, gated on `BILLET_LIVE_WORKSPACES_APP_*`) measures it against a real workspaces App and two repositories of one installation: whether `Mint` accepted a real answer and the permissions that answer named (with or without `metadata: read`), a push and a file write to the token's own repository, the same refused on the other repository while a control token minted for the other writes there, a read-only collaborator and a stranger refused, and a revoked token answering 401. Its results go here, with the date, when it has run.
