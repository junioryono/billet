# Signing in with a sign-in GitHub App

Measured 2026-11-29, except where a row says not yet. This record is where [ADR-035](../decisions/adr-035-sign-in.md)'s facts about GitHub are pinned to what GitHub answered.

## What was measured, and how

A throwaway program ran GitHub's web flow with PKCE against `billet-testbed-signin`, a GitHub App on the test organisation `billet-testbed`. The App holds Metadata read-only and no other permission, and is installed on all of the organisation's repositories. The program ran on 127.0.0.1:8443 with the App's callback at `http://127.0.0.1:8443/auth/github/callback`, and signed in the organisation's owner in a browser. It recorded each answer's status and the shape of its body, never a token. The organisation has one member, so the half of the probe that needs an account outside it is not yet run.

## Creating the App

| Question | Answer |
|---|---|
| Can an App with no permissions at all see repositories? | No. Created with no permission, the App installed as `repository_selection: "selected"` with no repositories and no choice of them, so a person would see nothing through it. Metadata read-only must be chosen explicitly; then the installation is offered, and took, all repositories. |
| Does installing need a private key? | No. The settings page says a private key must be generated before installing, and the App installed without one. A sign-in App never holds a key. |
| Where is the client secret? | Under the App's Credentials, as client secrets; one is shown once, when generated. |

## The web flow, for a member

| Question | Answer |
|---|---|
| The token exchange | 200 with `access_token`, `refresh_token`, `expires_in` 28800 (8 hours), `refresh_token_expires_in` 15638400 (about 181 days), `token_type` bearer and an empty `scope`. |
| An exchange with the wrong PKCE verifier | 400 with `{"error":"invalid_grant"}`: the challenge is enforced. A refusal of a token request is not always a 200, so billet reads a 400 that names an error as a refusal. |
| `GET /user` | 200 with the person's `login` and `id`. |
| `GET /user/installations` | 200 with one installation, `billet-testbed`'s, with `permissions: {"metadata": "read"}` and a `total_count`. |
| `GET /user/installations/{id}/repositories` | 200 with all four of the organisation's repositories, three private and one public, and `total_count` 4. |
| `GET /user/memberships/orgs/billet-testbed` | 403 "Resource not accessible by integration": a sign-in App with only metadata cannot read a membership, so who may see what is read from the installation's repositories, as ADR-035 decided. |
| A second authorisation after consent | No prompt: the browser came straight back to the callback with a code. |
| A refresh | 200 with a new access token and a new refresh token, both different. |
| The access token from before a refresh | 401 "Bad credentials": a refresh revokes the token it replaces, so billet keeps the refreshed token the moment it arrives. |
| The spent refresh token, used again | 200 with `{"error":"bad_refresh_token"}`. |
| Every read after the person revoked the App's authorisation | 401 "Bad credentials", for `/user` and `/user/installations` alike. |
| An authorisation after a revocation | A consent prompt again. |

## Not yet measured

| Question | Why not |
|---|---|
| What `/user/installations` and its repositories answer a person outside the organisation | The test organisation has one member, and no account outside it was at hand. GitHub documents an empty list; billet refuses a person who sees no served repository, so an empty list and a missing installation both refuse the sign-in. |
| An outside collaborator on one repository | As above. |
| The device flow | Enabled on the App; billet's sign-in does not use it yet. |
