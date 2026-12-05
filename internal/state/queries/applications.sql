-- Applications, their keys and what was done to them (migration 98, #1025). Nothing
-- here is a credential: a key is kept as its SHA-256.

-- name: CreateApplication :exec
-- One application, registered by an operator.
INSERT INTO applications (application_id, name, owner_id, owner_login, owner_type, max_contexts,
                          max_concurrent_sessions, max_sessions_per_minute, created_at, created_by)
VALUES (@application_id, @name, @owner_id, @owner_login, @owner_type, @max_contexts,
        @max_concurrent_sessions, @max_sessions_per_minute, @created_at, @created_by);

-- name: ReadApplication :one
-- One application by its id, standing or removed.
SELECT application_id, name, owner_id, owner_login, owner_type, max_contexts, max_concurrent_sessions,
       max_sessions_per_minute, created_at, created_by, removed_at, removed_by, embed_origins, event_seq
  FROM applications
 WHERE application_id = @application_id;

-- name: ReadStandingApplicationNamed :one
-- The standing application a name names: at most one, which the partial unique
-- index holds.
SELECT application_id, name, owner_id, owner_login, owner_type, max_contexts, max_concurrent_sessions,
       max_sessions_per_minute, created_at, created_by, removed_at, removed_by, embed_origins, event_seq
  FROM applications
 WHERE name = @name AND removed_at = '';

-- name: ListApplications :many
-- A page of the applications, standing ones first and each set newest first, so no
-- number of removals hides one that stands: what `billet applications list` prints.
-- The page begins after the cursor (#1113), a row's place in that order: whether
-- it stands (0) or was removed (1), when it was made and its id. A first page
-- passes a standing of -1, before every row.
SELECT application_id, name, owner_id, owner_login, owner_type, max_contexts, max_concurrent_sessions,
       max_sessions_per_minute, created_at, created_by, removed_at, removed_by, embed_origins, event_seq
  FROM applications
 WHERE CASE WHEN removed_at = '' THEN 0 ELSE 1 END > CAST(@after_standing AS BIGINT)
    OR (CASE WHEN removed_at = '' THEN 0 ELSE 1 END = CAST(@after_standing AS BIGINT)
        AND (created_at < CAST(@after_created AS TEXT)
             OR (created_at = CAST(@after_created AS TEXT) AND application_id < CAST(@after_id AS TEXT))))
 ORDER BY CASE WHEN removed_at = '' THEN 0 ELSE 1 END, created_at DESC, application_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: SetApplicationQuotas :execrows
-- Sets a standing application's quotas; a removed one keeps what it had.
UPDATE applications
   SET max_contexts = CAST(@max_contexts AS BIGINT),
       max_concurrent_sessions = CAST(@max_concurrent_sessions AS BIGINT),
       max_sessions_per_minute = CAST(@max_sessions_per_minute AS BIGINT)
 WHERE application_id = @application_id AND removed_at = '';

-- name: SetApplicationEmbedOrigins :execrows
-- Sets a standing application's embed origins (#1026), space-separated and sorted; a
-- removed one keeps what it had, and frames nothing.
UPDATE applications
   SET embed_origins = CAST(@embed_origins AS TEXT)
 WHERE application_id = @application_id AND removed_at = '';

-- name: ReadBrowserSessionEmbedOrigins :many
-- The embed origins of the standing application a browser session is of, which the
-- session's viewer page names as its frame-ancestors: no row for a session that does not
-- exist or whose application was removed.
SELECT a.embed_origins
  FROM browser_sessions s
  JOIN applications a ON a.application_id = s.application_id
 WHERE s.id = @session_id AND a.removed_at = '';

-- name: RemoveApplication :execrows
-- Ends an application, once: an application already removed keeps its first end.
UPDATE applications
   SET removed_at = CAST(@removed_at AS TEXT), removed_by = CAST(@removed_by AS TEXT)
 WHERE application_id = @application_id AND removed_at = '';

-- name: CreateApplicationKey :exec
-- One key of an application, as its hash.
INSERT INTO application_keys (key_id, application_id, key_hash, display_prefix, label, scopes, created_at,
                              created_by, expires_at)
VALUES (@key_id, @application_id, @key_hash, @display_prefix, @label, @scopes, @created_at,
        @created_by, @expires_at);

-- name: CountStandingApplicationKeys :one
-- How many of one application's keys stand at @now (not revoked, not expired),
-- which bounds the keys one application holds.
SELECT CAST(COUNT(*) AS BIGINT) FROM application_keys
 WHERE application_id = @application_id AND revoked_at = ''
   AND (expires_at = '' OR expires_at > CAST(@now AS TEXT));

-- name: ReadApplicationKeyByHash :one
-- The key a hash names, with its application's name and whether it was removed:
-- what the edge reads at every request a key authenticates. sql.ErrNoRows is a key
-- never made, or one forgotten past retention; either way nobody.
SELECT k.key_id, k.application_id, k.display_prefix, k.label, k.scopes, k.created_at, k.created_by,
       k.expires_at, k.last_used_at, k.revoked_at, k.revoked_reason, k.revoked_by,
       a.name AS application_name, a.removed_at AS application_removed_at
  FROM application_keys k
  JOIN applications a ON a.application_id = k.application_id
 WHERE k.key_hash = @key_hash;

-- name: ReadApplicationKey :one
-- One key by its public id, as ReadApplicationKeyByHash reads it.
SELECT k.key_id, k.application_id, k.display_prefix, k.label, k.scopes, k.created_at, k.created_by,
       k.expires_at, k.last_used_at, k.revoked_at, k.revoked_reason, k.revoked_by,
       a.name AS application_name, a.removed_at AS application_removed_at
  FROM application_keys k
  JOIN applications a ON a.application_id = k.application_id
 WHERE k.key_id = @key_id;

-- name: ReadApplicationKeysByID :many
-- The keys of a batch of public ids, as ReadApplicationKey reads one, in one
-- statement whatever the batch's size (#1114): the watch's reconciliation of the
-- keys requests are using. The ids are packed end to end as ReadEdgeTokensByID's
-- are; an id that names no key answers no row.
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest != ''
)
SELECT k.key_id, k.application_id, k.display_prefix, k.label, k.scopes, k.created_at, k.created_by,
       k.expires_at, k.last_used_at, k.revoked_at, k.revoked_reason, k.revoked_by,
       a.name AS application_name, a.removed_at AS application_removed_at
  FROM application_keys k
  JOIN applications a ON a.application_id = k.application_id
 WHERE k.key_id IN (SELECT id FROM ids);

-- name: ListApplicationKeys :many
-- One application's keys, ended or not, those standing at @now first (not revoked,
-- not expired: at most twenty at once, so none hides behind the history of
-- rotations), then newest first, bounded.
SELECT k.key_id, k.application_id, k.display_prefix, k.label, k.scopes, k.created_at, k.created_by,
       k.expires_at, k.last_used_at, k.revoked_at, k.revoked_reason, k.revoked_by,
       a.name AS application_name, a.removed_at AS application_removed_at
  FROM application_keys k
  JOIN applications a ON a.application_id = k.application_id
 WHERE k.application_id = @application_id
 ORDER BY CASE WHEN k.revoked_at = '' AND (k.expires_at = '' OR k.expires_at > CAST(@now AS TEXT)) THEN 0 ELSE 1 END,
          k.created_at DESC, k.key_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListStandingApplicationKeysNamed :many
-- The keys not yet revoked whose id starts with @prefix or whose listed prefix is
-- @prefix, at most two, for a revoke by either.
SELECT key_id
  FROM application_keys
 WHERE revoked_at = ''
   AND (substr(key_id, 1, length(CAST(@prefix AS TEXT))) = CAST(@prefix AS TEXT)
        OR display_prefix = CAST(@prefix AS TEXT))
 ORDER BY key_id
 LIMIT 2;

-- name: RevokeApplicationKey :execrows
-- Revokes one key, once: a key already revoked keeps its first reason, and the
-- count says whether this call revoked it.
UPDATE application_keys
   SET revoked_at = CAST(@revoked_at AS TEXT), revoked_reason = CAST(@revoked_reason AS TEXT),
       revoked_by = CAST(@revoked_by AS TEXT)
 WHERE key_id = @key_id AND revoked_at = '';

-- name: RevokeApplicationKeysOf :execrows
-- Revokes every key of one application not yet revoked.
UPDATE application_keys
   SET revoked_at = CAST(@revoked_at AS TEXT), revoked_reason = CAST(@revoked_reason AS TEXT),
       revoked_by = CAST(@revoked_by AS TEXT)
 WHERE application_id = @application_id AND revoked_at = '';

-- name: TouchApplicationKey :execrows
-- Records when a key was last used, only ever later and only on a key not
-- revoked: the edge writes it at most once a minute a key.
UPDATE application_keys
   SET last_used_at = CAST(@at AS TEXT)
 WHERE key_id = @key_id AND revoked_at = '' AND last_used_at < CAST(@at AS TEXT);

-- name: ListApplicationKeysEndedSince :many
-- The keys revoked after the cursor (@since, @after_id), oldest first, bounded: the
-- edge's watch, which ends whatever requests each authorised. The cursor carries
-- the id for the reason ListEdgeSessionsEndedSince gives.
SELECT key_id, revoked_at
  FROM application_keys
 WHERE revoked_at <> '' AND revoked_at >= CAST(@since AS TEXT)
   AND NOT (revoked_at = CAST(@since AS TEXT) AND key_id <= CAST(@after_id AS TEXT))
 ORDER BY revoked_at, key_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: DeleteApplicationKeysBefore :execrows
-- Forgets keys revoked, or expired, before @before.
DELETE FROM application_keys
 WHERE (revoked_at <> '' AND revoked_at < CAST(@before AS TEXT))
    OR (expires_at <> '' AND expires_at < CAST(@before AS TEXT));

-- name: CreateApplicationEvent :exec
-- One thing done to an application, in the transaction that did it.
INSERT INTO application_events (id, at, kind, application_id, key_id, actor, detail)
VALUES (@id, @at, @kind, @application_id, @key_id, @actor, @detail);

-- name: ApplicationKeyEventsSince :many
-- When each of one application's events of one kind that a key of its own did after
-- since and no later than until happened, newest first, bounded: a rate's window, read
-- in the transaction that would add to it. An operator's events name no key and are not
-- among them, and an event stamped after until (a clock since stepped back) counts
-- nothing. The window is the index's range (application_id, at), so a write reads the
-- minute's events and never the application's history.
SELECT at
  FROM application_events
 WHERE application_id = @application_id
   AND kind = @kind
   AND key_id <> ''
   AND at > CAST(@since AS TEXT)
   AND at <= CAST(@until AS TEXT)
 ORDER BY at DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListApplicationEvents :many
-- What was done to one application, newest first, bounded.
SELECT id, at, kind, application_id, key_id, actor, detail
  FROM application_events
 WHERE application_id = @application_id
 ORDER BY at DESC, id DESC
 LIMIT CAST(@max_rows AS BIGINT);
