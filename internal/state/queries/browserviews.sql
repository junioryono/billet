-- Browser sessions' live views (migration 105, #1022): the tokens an application mints
-- for one of its sessions and hands its end user, kept as hashes.

-- name: InsertBrowserLiveView :exec
-- One live view's token, as its hash.
INSERT INTO browser_live_views (view_id, session_id, application_id, key_id, mode, token_hash, created_at,
                                expires_at)
VALUES (@view_id, @session_id, @application_id, @key_id, @mode, @token_hash, @created_at, @expires_at);

-- name: CountStandingBrowserLiveViews :one
-- How many of one session's tokens may still open a view at @now: not revoked, not
-- expired, and minted by a key that stands (one revoked or expired opens nothing), which
-- bounds the tokens one session holds.
SELECT CAST(COUNT(*) AS BIGINT) FROM browser_live_views v
  JOIN application_keys k ON k.key_id = v.key_id
 WHERE v.session_id = @session_id AND v.revoked_at = '' AND v.expires_at > CAST(@now AS TEXT)
   AND k.revoked_at = '' AND (k.expires_at = '' OR k.expires_at > CAST(@now AS TEXT));

-- name: CountBrowserLiveViewsOfSession :one
-- Every token one session holds, whatever its state: the ceiling on its rows.
SELECT CAST(COUNT(*) AS BIGINT) FROM browser_live_views WHERE session_id = @session_id;

-- name: DeleteRevokedBrowserLiveViewsOfSession :execrows
-- Forgets one session's tokens revoked before @before: kept until then so the edge's
-- watch reads the revocation. A token that only expired is kept until its session ends,
-- since a view it opened may still be open, and only a revocation ends it.
DELETE FROM browser_live_views
 WHERE session_id = @session_id AND revoked_at <> '' AND revoked_at < CAST(@before AS TEXT);

-- name: DeleteBrowserLiveViewsOfSession :execrows
-- Forgets every token of a session that ended: none opens anything any more.
DELETE FROM browser_live_views WHERE session_id = @session_id;

-- name: ReadBrowserLiveViewByHash :one
-- The token a hash names: what the edge reads when a view is opened. sql.ErrNoRows is
-- a token never minted, or one forgotten; either way nothing.
SELECT view_id, session_id, application_id, key_id, mode, created_at, expires_at, revoked_at, revoked_by
  FROM browser_live_views
 WHERE token_hash = @token_hash;

-- name: ReadBrowserLiveView :one
-- One token by its public id.
SELECT view_id, session_id, application_id, key_id, mode, created_at, expires_at, revoked_at, revoked_by
  FROM browser_live_views
 WHERE view_id = @view_id;

-- name: RevokeBrowserLiveView :execrows
-- Revokes one token, once: the count says whether this call revoked it.
UPDATE browser_live_views
   SET revoked_at = CAST(@revoked_at AS TEXT), revoked_by = CAST(@revoked_by AS TEXT)
 WHERE view_id = @view_id AND revoked_at = '';

-- name: ListBrowserLiveViewsRevokedSince :many
-- The tokens revoked after the cursor (@since, @after_id), oldest first, bounded: the
-- edge's watch, which ends the views each opened, as ListApplicationKeysEndedSince.
SELECT view_id, revoked_at
  FROM browser_live_views
 WHERE revoked_at <> '' AND revoked_at >= CAST(@since AS TEXT)
   AND NOT (revoked_at = CAST(@since AS TEXT) AND view_id <= CAST(@after_id AS TEXT))
 ORDER BY revoked_at, view_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ReadBrowserLiveViewsByID :many
-- The tokens of a batch of public ids, as ReadBrowserLiveView reads one, in one
-- statement: the edge's reconciliation of the views open. The ids are packed end to end
-- as ReadApplicationKeysByID's are; an id that names no token answers no row.
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest != ''
)
SELECT view_id, session_id, application_id, key_id, mode, created_at, expires_at, revoked_at, revoked_by
  FROM browser_live_views
 WHERE view_id IN (SELECT id FROM ids);
