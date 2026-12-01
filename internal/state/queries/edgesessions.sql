-- The sessions the edge hands out (migration 87, ADR-036). Nothing here is a
-- credential: the token and the CSRF token are kept as their SHA-256.

-- name: CreateEdgeSession :exec
-- One session, written once a person's sign-in has been proved and what they may
-- see has been read, never before: nothing anonymous writes a row.
INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind, issuer, subject, subject_id,
                           display_name, created_at, expires_at, linked_id, linked_login, by_assertion)
VALUES (@session_id, @token_hash, @csrf_hash, @kind, @issuer, @subject, @subject_id,
        @display_name, @created_at, @expires_at, CAST(@linked_id AS BIGINT), @linked_login,
        CAST(@by_assertion AS BIGINT));

-- name: ReadEdgeSession :one
-- The session a token names. sql.ErrNoRows is a token no session was handed out
-- for, or one deleted past retention; either way nobody.
SELECT session_id, csrf_hash, kind, issuer, subject, subject_id, display_name, created_at,
       expires_at, ended_at, ended_reason, linked_id, linked_login, by_assertion, link_version
  FROM edge_sessions
 WHERE token_hash = @token_hash;

-- name: EdgeSessionStands :one
-- Whether a session by its id stands at @now as a GitHub sign-in of the person
-- @subject_id names: what a grant its approval led to is written beside, so an
-- approval outlives neither its session's end nor its expiry, whatever the process
-- that took it held in memory, and a grant acts only for the person who approved.
SELECT CAST(COUNT(*) AS BIGINT) FROM edge_sessions
 WHERE session_id = @session_id AND kind = 'github' AND subject_id = @subject_id AND ended_at = ''
   AND expires_at > CAST(@now AS TEXT);

-- name: EndEdgeSession :execrows
-- Ends one session, once: a session already ended keeps its first reason, and
-- the count says whether this call ended it.
UPDATE edge_sessions
   SET ended_at = CAST(@ended_at AS TEXT), ended_reason = CAST(@ended_reason AS TEXT),
       ended_by = CAST(@ended_by AS TEXT)
 WHERE session_id = @session_id AND ended_at = '';

-- name: EndEdgeSessionsOf :execrows
-- Ends every standing session of one subject of one issuer.
UPDATE edge_sessions
   SET ended_at = CAST(@ended_at AS TEXT), ended_reason = CAST(@ended_reason AS TEXT),
       ended_by = CAST(@ended_by AS TEXT)
 WHERE issuer = @issuer AND subject = @subject AND ended_at = '';

-- name: EndAllEdgeSessions :execrows
-- Ends every standing session.
UPDATE edge_sessions
   SET ended_at = CAST(@ended_at AS TEXT), ended_reason = CAST(@ended_reason AS TEXT),
       ended_by = CAST(@ended_by AS TEXT)
 WHERE ended_at = '';

-- name: ListEdgeSessions :many
-- The sessions still standing at @now (not ended, not expired), newest first,
-- bounded: what `billet sessions list` prints and revokes by.
SELECT session_id, kind, issuer, subject, subject_id, display_name, created_at, expires_at,
       linked_id, linked_login
  FROM edge_sessions
 WHERE ended_at = '' AND expires_at > CAST(@now AS TEXT)
 ORDER BY created_at DESC, session_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListEdgeSessionsEndedSince :many
-- The sessions ended after the cursor (@since, @after_id), oldest first, bounded:
-- the edge's watch, which ends whatever requests each authorised. Served by the
-- partial index. THE CURSOR CARRIES THE SESSION ID because one revocation of a
-- subject's or of every session stamps them all with one ended_at, and a page
-- cut inside that instant would otherwise read the same rows forever.
SELECT session_id, ended_at
  FROM edge_sessions
 WHERE ended_at <> '' AND ended_at >= CAST(@since AS TEXT)
   AND NOT (ended_at = CAST(@since AS TEXT) AND session_id <= CAST(@after_id AS TEXT))
 ORDER BY ended_at, session_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: DeleteEdgeSessionsBefore :execrows
-- Forgets sessions that expired, or ended, before @before: a row past its life
-- authorises nothing, and the retention keeps the table from growing with every
-- sign-in.
DELETE FROM edge_sessions
 WHERE expires_at < CAST(@before AS TEXT)
    OR (ended_at <> '' AND ended_at < CAST(@before AS TEXT));

-- name: ListEdgeSessionsWithPrefix :many
-- The standing sessions at @now whose id starts with @prefix, at most two: a
-- revoke by prefix needs to know whether the prefix names one session among
-- every session standing, not among the newest a list shows.
SELECT session_id
  FROM edge_sessions
 WHERE ended_at = '' AND expires_at > CAST(@now AS TEXT)
   AND substr(session_id, 1, length(CAST(@prefix AS TEXT))) = CAST(@prefix AS TEXT)
 ORDER BY session_id
 LIMIT 2;

-- name: ListStandingEdgeSessionIDs :many
-- The ids of the sessions standing at @now, after @after_id in id order, bounded:
-- the edge's reconciliation, which ends every grant it holds whose session no
-- longer stands, however late that session's end was committed or by whichever
-- clock it was stamped. Read on the primary key.
SELECT session_id
  FROM edge_sessions
 WHERE ended_at = '' AND expires_at > CAST(@now AS TEXT) AND session_id > CAST(@after_id AS TEXT)
 ORDER BY session_id
 LIMIT CAST(@max_rows AS BIGINT);
