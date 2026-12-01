# Signing in with a sign-in GitHub App

Measured 2026-11-29 for a member and 2026-12-01 for people outside the organisation, except where a row says not yet. This record is where [ADR-036](../decisions/adr-036-sign-in.md)'s facts about GitHub are pinned to what GitHub answered.

## What was measured, and how

A throwaway program ran GitHub's web flow with PKCE against `billet-testbed-signin`, a GitHub App on the test organisation `billet-testbed`. The App holds Metadata read-only and no other permission, and is installed on all of the organisation's repositories. The program ran on 127.0.0.1:8443 with the App's callback at `http://127.0.0.1:8443/auth/github/callback`, and signed in the organisation's owner in a browser. It recorded each answer's status and the shape of its body, never a token, and never the login of the person measured.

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
| `GET /user/memberships/orgs/billet-testbed` | 403 "Resource not accessible by integration": a sign-in App with only metadata cannot read a membership, so who may see what is read from the installation's repositories, as ADR-036 decided. |
| A second authorisation after consent | No prompt: the browser came straight back to the callback with a code. |
| A refresh | 200 with a new access token and a new refresh token, both different. |
| The access token from before a refresh | 401 "Bad credentials": a refresh revokes the token it replaces, so billet keeps the refreshed token the moment it arrives. |
| The spent refresh token, used again | 200 with `{"error":"bad_refresh_token"}`. |
| Every read after the person revoked the App's authorisation | 401 "Bad credentials", for `/user` and `/user/installations` alike. |
| An authorisation after a revocation | A consent prompt again. |

## The web flow, for people outside the organisation

Measured 2026-12-01 with the same throwaway program, for a second GitHub account that is neither a member nor an outside collaborator of `billet-testbed`, and then for the same account as an outside collaborator with read on one private repository. After its reads the program revoked the authorisation it was given (`DELETE /applications/{client_id}/grant`, 204), and the collaborator was removed afterwards.

| Question | Answer |
|---|---|
| A person outside the organisation, the sign-in App private ("Only on this account") | GitHub's authorize page answers 404: the App does not exist for them, so nobody outside the account that owns a private sign-in App can begin to sign in, and billet never sees them. A deployment whose outside collaborators, or whose other served owners' members, must sign in makes its sign-in App public; a public App lets anyone authorise it, and billet refuses whoever sees no served repository. |
| The same person, the App public: the consent page | Shown, naming the App, its owner and the person. |
| The token exchange, and `GET /user` | 200, as for a member. |
| `GET /user/installations`, for a non-member | 200 with `total_count` 0 and no installations: a complete, empty list, which billet reads as nothing served and refuses (403). |
| `GET /user/installations`, for an outside collaborator on one private repository | 200 with the organisation's installation (`repository_selection: "all"`, metadata read) and `total_count` 1. |
| That installation's repositories, for the outside collaborator | 200 with exactly the one private repository they collaborate on, `total_count` 1: GitHub's intersection of the installation and the person's access, so billet's scope for them is that repository alone. |
| `GET /user/memberships/orgs/billet-testbed` | 403 for both, as for a member. |

## Not yet measured

| Question | Why not |
|---|---|
| The device flow | Enabled on the App; billet's sign-in does not use it yet. |
