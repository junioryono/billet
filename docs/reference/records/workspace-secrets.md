# Workspace secrets

What GitHub actually answered for the proof that decides who may declare a workspace secret at a scope ([ADR-039](../decisions/adr-039-workspace-secrets.md), #1008), measured on 2026-11-30 against api.github.com from the development Mac, on the test organisation `billet-testbed`.

## What proves an admin, through the workspaces App's permissions

A secret's writer can run code in every workspace that receives it, so a repository's or an organisation's secrets are declared only by someone the control plane proves is an admin there. The workspaces App holds `metadata: read`, `contents: write` and `pull_requests: write` and nothing more ([The workspaces App](workspaces-app.md)), and every proof reads with an installation token minted for `metadata: read` alone. `TestLiveWorkspaceSecretsAdminProof` (`internal/integration`) asked each read that could prove an admin, with such a token from the workspaces App (App 5995280) on `billet-testbed/ws-proof-a` (repository 1477659253), the organisation's owner standing for an admin and `octocat` for a stranger, and recorded every answer. The token held exactly `{"metadata":"read"}` and was revoked at the end (204).

| Request | Answer |
|---|---|
| `GET /repositories/1477659253/collaborators/<owner>/permission` | 200: `permission` `admin`, `role_name` `admin`, `user.id` the owner's (the id `GET /users/<owner>` answered) |
| the same for `octocat` | 200: `permission` `none`, `user.id` 583231 |
| `GET /orgs/billet-testbed/memberships/<owner>` | 403: `Resource not accessible by integration` |
| `GET /orgs/billet-testbed/members/<owner>` | 302, to `/organizations/345660645/public_members/<owner>` |
| `GET /orgs/billet-testbed/members?role=admin` | 200 with an empty list |
| `GET /orgs/billet-testbed` | 200 |

GitHub's documentation, read on 2026-11-30, says the same about the permissions: both membership endpoints ("Get organization membership for a user" and "Check organization membership for a user", [docs.github.com/en/rest/orgs/members](https://docs.github.com/en/rest/orgs/members?apiVersion=2022-11-28)) need the organisation's "Members" permission (read), which the workspaces App does not hold, and the check answers 302 when "the requester is not an organization member". The collaborator-permission endpoint ([docs.github.com/en/rest/collaborators/collaborators](https://docs.github.com/en/rest/collaborators/collaborators?apiVersion=2022-11-28#get-repository-permissions-for-a-user)) needs "Metadata" (read), and its `permission` field gives "the legacy base roles of admin, write, read, and none, where the maintain role is mapped to write and the triage role is mapped to read".

So:
- **A repository's admin is proved** by the collaborator-permission endpoint, read by the repository's id, its answer's `user.id` compared with the id of the user asked about (the probe asked by login and recorded that the answer names that user's id), and only `permission: admin` proves. `maintain` is answered as `write` and never proves.
- **An organisation's admin is not**, through anything the workspaces App holds. The membership read is refused, the member check redirects to the public-membership check, and the admin listing answers an empty list. That empty list is the answer most worth recording: read as a list, it says nobody is an admin, and billet takes it as could-not-tell, never as no. An organisation's secrets are refused until a proof exists; adding `members: read` to the workspaces App's exact set was weighed and not taken (#1008).

Not measured: a collaborator with `write` or `maintain` (no second account was to hand), and an organisation owner who is not also an admin of the repository by role. billet refuses anything but `admin`, so neither can widen what is proved.
