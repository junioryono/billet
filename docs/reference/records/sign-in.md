# Signing in with a sign-in GitHub App

Not yet measured. This record is where [ADR-035](../decisions/adr-035-sign-in.md)'s facts about GitHub are pinned to what GitHub answered, each with its date, before that record is accepted. Until a row below says measured, billet's sign-in is written to GitHub's documentation, and no rule here is one billet relies on as fact.

## What is measured, and how

A throwaway program runs GitHub's web flow with PKCE, and its device flow, against a sign-in App on the test organisation that holds only metadata and is installed on every repository, for two accounts: one a member of the organisation, one not. It records each answer's status and the shape of its body, never a token.

| Question | Answer | Measured |
|---|---|---|
| A member's `GET /user/installations` | to be measured | not yet |
| A member's `GET /user/installations/{id}/repositories`, a private and a public repository | to be measured | not yet |
| A non-member's same two reads | to be measured | not yet |
| An exchange with the wrong PKCE verifier | to be measured | not yet |
| A user token's `expires_in`, and its refresh token's | to be measured | not yet |
| A refresh: are both tokens rotated, and what does a spent refresh token answer | to be measured | not yet |
| A second authorisation after consent: is there a prompt | to be measured | not yet |
| A revoked user token's reads | to be measured | not yet |
