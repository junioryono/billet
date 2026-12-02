-- Browser sessions' live views (migration 102, #1022): the tokens an application mints
-- for one of its sessions and hands its end user, kept as hashes.

-- name: InsertBrowserLiveView :exec
-- One live view's token, as its hash.
INSERT INTO browser_live_views (view_id, session_id, application_id, key_id, mode, token_hash, created_at,
                                expires_at)
VALUES (@view_id, @session_id, @application_id, @key_id, @mode, @token_hash, @created_at, @expires_at);

-- name: CountStandingBrowserLiveViews :one
-- How many of one session's tokens may still open a view at @now (not revoked, not
-- expired), which bounds the tokens one session holds.
SELECT CAST(COUNT(*) AS BIGINT) FROM browser_live_views
 WHERE session_id = @session_id AND revoked_at = '' AND expires_at > CAST(@now AS TEXT);

-- name: DeleteEndedBrowserLiveViewsOfSession :execrows
-- Forgets one session's tokens that ended (revoked or expired) before @before: kept
-- until then so the edge's watch reads a revocation, and gone after so a session
-- minting often holds few rows.
DELETE FROM browser_live_views
 WHERE session_id = @session_id
   AND ((revoked_at <> '' AND revoked_at < CAST(@before AS TEXT)) OR expires_at < CAST(@before AS TEXT));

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
