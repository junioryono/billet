-- The tokens the edge's authorisation server mints (migration 92, #517). Nothing
-- here is a credential: the access and refresh tokens are kept as their SHA-256.

-- name: CreateEdgeToken :exec
-- One grant, written when a client first exchanges what a signed-in person
-- approved, never before: nothing anonymous writes a row.
INSERT INTO edge_tokens (token_id, access_hash, access_expires_at, refresh_hash, client_id, client_name,
                         redirect_origin, grant_type, resource, scope, subject, subject_id,
                         display_name, created_at, expires_at)
VALUES (@token_id, @access_hash, @access_expires_at, @refresh_hash, @client_id, @client_name,
        @redirect_origin, @grant_type, @resource, @scope, @subject, @subject_id,
        @display_name, @created_at, @expires_at);

-- name: ReadEdgeTokenByAccess :one
-- The grant an access token names. sql.ErrNoRows is a token never minted, one a
-- rotation replaced, or one forgotten past retention; either way nobody.
SELECT token_id, access_expires_at, client_id, client_name, redirect_origin, grant_type, resource,
       scope, subject, subject_id, display_name, created_at, expires_at, ended_at, ended_reason
  FROM edge_tokens
 WHERE access_hash = @access_hash;

-- name: ReadEdgeTokenByRefresh :one
-- The grant whose current refresh token a hash is.
SELECT token_id, access_expires_at, client_id, client_name, redirect_origin, grant_type, resource,
       scope, subject, subject_id, display_name, created_at, expires_at, ended_at, ended_reason
  FROM edge_tokens
 WHERE refresh_hash = @refresh_hash;

-- name: ReadRetiredEdgeToken :one
-- The grant a refresh token a rotation replaced belonged to: one presented again
-- ends that grant, however many rotations ago it was replaced.
SELECT token_id FROM edge_token_retired WHERE refresh_hash = @refresh_hash;

-- name: RetireEdgeToken :exec
-- Keeps a replaced refresh token's hash against its grant, in the transaction that
-- replaced it.
INSERT INTO edge_token_retired (refresh_hash, token_id) VALUES (@refresh_hash, @token_id);

-- name: CountRetiredEdgeTokensOf :one
-- How many refresh tokens one grant's rotations have replaced, which bounds what
-- one grant's refreshes write.
SELECT CAST(COUNT(*) AS BIGINT) FROM edge_token_retired WHERE token_id = @token_id;

-- name: CountStandingEdgeTokensOf :one
-- How many grants one person holds standing at @now, which bounds what one
-- signed-in person's approvals write.
SELECT CAST(COUNT(*) AS BIGINT) FROM edge_tokens
 WHERE subject_id = @subject_id AND ended_at = '' AND expires_at > CAST(@now AS TEXT);

-- name: ReadEdgeToken :one
-- One grant by its public id, what the watch asks of a token a request is using.
SELECT token_id, access_expires_at, client_id, client_name, redirect_origin, grant_type, resource,
       scope, subject, subject_id, display_name, created_at, expires_at, ended_at, ended_reason
  FROM edge_tokens
 WHERE token_id = @token_id;

-- name: ReadEdgeTokensByID :many
-- The grants of a batch of public ids, in one statement whatever the batch's size
-- (#1114): the watch's reconciliation of the tokens requests are using. The caller
-- packs the ids end to end (internal/alloc packEdgeIDs: each 32 characters), and
-- the recursive list cuts one off the front at each step, as RetireJobDetail's
-- does; an id that names no grant answers no row.
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest != ''
)
SELECT token_id, access_expires_at, client_id, client_name, redirect_origin, grant_type, resource,
       scope, subject, subject_id, display_name, created_at, expires_at, ended_at, ended_reason
  FROM edge_tokens
 WHERE token_id IN (SELECT id FROM ids);

-- name: RotateEdgeToken :execrows
-- Replaces both tokens of a standing grant, fenced on the refresh token the
-- rotation was asked with: two rotations racing on one refresh token rotate once,
-- and the loser reads zero rows.
UPDATE edge_tokens
   SET access_hash = CAST(@access_hash AS TEXT), access_expires_at = CAST(@access_expires_at AS TEXT),
       refresh_hash = CAST(@refresh_hash AS TEXT)
 WHERE token_id = @token_id AND refresh_hash = CAST(@presented AS TEXT) AND ended_at = ''
   AND expires_at > CAST(@now AS TEXT);

-- name: EndEdgeToken :execrows
-- Ends one grant, once: a grant already ended keeps its first reason, and the
-- count says whether this call ended it.
UPDATE edge_tokens
   SET ended_at = CAST(@ended_at AS TEXT), ended_reason = CAST(@ended_reason AS TEXT),
       ended_by = CAST(@ended_by AS TEXT)
 WHERE token_id = @token_id AND ended_at = '';

-- name: EndEdgeTokensOfSubject :execrows
-- Ends every standing grant of one person, by their login as a session records it.
UPDATE edge_tokens
   SET ended_at = CAST(@ended_at AS TEXT), ended_reason = CAST(@ended_reason AS TEXT),
       ended_by = CAST(@ended_by AS TEXT)
 WHERE subject = @subject AND ended_at = '';

-- name: EndEdgeTokensOfSubjectID :execrows
-- Ends every standing grant of one person made by @made_by, by GitHub's id for
-- them: what ending a person's access asks, since a login can be renamed and
-- taken. A grant made after it was proved by a later answer, which this end does
-- not undo.
UPDATE edge_tokens
   SET ended_at = CAST(@ended_at AS TEXT), ended_reason = CAST(@ended_reason AS TEXT),
       ended_by = CAST(@ended_by AS TEXT)
 WHERE subject_id = @subject_id AND ended_at = '' AND created_at <= CAST(@made_by AS TEXT);

-- name: EndAllEdgeTokens :execrows
-- Ends every standing grant.
UPDATE edge_tokens
   SET ended_at = CAST(@ended_at AS TEXT), ended_reason = CAST(@ended_reason AS TEXT),
       ended_by = CAST(@ended_by AS TEXT)
 WHERE ended_at = '';

-- name: ListEdgeTokens :many
-- The grants standing at @now (not ended, not expired), newest first, bounded:
-- what `billet sessions list` prints beside the sessions.
SELECT token_id, client_id, client_name, redirect_origin, grant_type, resource, scope, subject,
       subject_id, display_name, created_at, expires_at
  FROM edge_tokens
 WHERE ended_at = '' AND expires_at > CAST(@now AS TEXT)
 ORDER BY created_at DESC, token_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListEdgeTokensEndedSince :many
-- The grants ended after the cursor (@since, @after_id), oldest first, bounded:
-- the edge's watch, which ends whatever requests each authorised. The cursor
-- carries the id for the reason ListEdgeSessionsEndedSince gives.
SELECT token_id, ended_at
  FROM edge_tokens
 WHERE ended_at <> '' AND ended_at >= CAST(@since AS TEXT)
   AND NOT (ended_at = CAST(@since AS TEXT) AND token_id <= CAST(@after_id AS TEXT))
 ORDER BY ended_at, token_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: DeleteEdgeTokensBefore :execrows
-- Forgets grants that expired, or ended, before @before.
DELETE FROM edge_tokens
 WHERE expires_at < CAST(@before AS TEXT)
    OR (ended_at <> '' AND ended_at < CAST(@before AS TEXT));

-- name: DeleteRetiredEdgeTokensOfNoGrant :execrows
-- Forgets the retired refresh tokens of grants already forgotten.
DELETE FROM edge_token_retired
 WHERE token_id NOT IN (SELECT token_id FROM edge_tokens);

-- name: ListEdgeTokensWithPrefix :many
-- The standing grants at @now whose id starts with @prefix, at most two, for a
-- revoke by prefix.
SELECT token_id
  FROM edge_tokens
 WHERE ended_at = '' AND expires_at > CAST(@now AS TEXT)
   AND substr(token_id, 1, length(CAST(@prefix AS TEXT))) = CAST(@prefix AS TEXT)
 ORDER BY token_id
 LIMIT 2;
