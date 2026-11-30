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

Measured 2026-11-30 by `TestLiveWorkspacesApp` (`internal/integration`), from a Mac, against a workspaces App created through `billet github-app create --workspaces` on the organisation `billet-testbed` (App 5995280) and installed with "Only select repositories" on two private repositories, `ws-proof-a` (the token's) and `ws-proof-b` (the other). `billet check` verified the installation before the run: exactly `contents: write` and `pull_requests: write` with `metadata: read`.

| What was asked | What GitHub answered |
|---|---|
| The organisation's owner proved by id on `ws-proof-a` | proved: `admin` |
| `octocat`, a stranger, proved on `ws-proof-a` | refused, `ErrNoWriteAccess`: `permission: none` |
| A read-only collaborator | not measured: no second account was to hand |
| `POST /app/installations/{id}/access_tokens` with `repository_ids: [ws-proof-a]` and `contents`/`pull_requests: write` | 201, accepted by every check `Mint` makes: one token, `repository_selection: selected`, one `repositories` entry with the asked id and its `full_name`, an expiry an hour out, and `permissions` `contents: write`, `pull_requests: write` **and `metadata: read`**, which GitHub adds to what was asked |
| `git push` of a new branch to `ws-proof-a` through `billet guest repository-token` (git's credential helper, `useHttpPath`, the token read from a metadata service) | pushed |
| The same push through a helper that offers the token for any path | pushed (the control for the next row) |
| billet's helper asked for `ws-proof-b` | answered nothing |
| `git push` to `ws-proof-b` with the token, through the any-path helper | refused for authorization |
| `PUT /repos/billet-testbed/ws-proof-a/contents/…` on a disposable branch | 201 |
| `GET /repos/billet-testbed/ws-proof-b` with the token | 404 |
| The same `PUT` to `ws-proof-b`, on a disposable branch the owner made there | 404 |
| The same `PUT` to `ws-proof-b` with a control token minted for `ws-proof-b` | 201, so the refusal above is the first token's scope, not a rule on `ws-proof-b` |
| `DELETE /repos/billet-testbed/ws-proof-a/git/refs/heads/…` with the token | 204 |
| `GET /repos/billet-testbed/ws-proof-a` with the token after `DELETE /installation/token` | 401 |

So a token minted for one workspace's repository cannot push to or write any other repository of the same installation, GitHub answering the other repository as though it did not exist (404, not 403), and a user without write access is refused before any token is minted: #512's two claims, held by GitHub once billet asks as it does. GitHub adds `metadata: read` to a mint that does not ask for it, which `Mint` accepts and nothing else. Both repositories were left with `main` alone afterwards: every branch the run made was deleted, and both tokens were revoked.
