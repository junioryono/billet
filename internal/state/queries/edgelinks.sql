-- The GitHub accounts people an issuer signed in have linked (ADR-036, the
-- migration edge_github_links). A row is written only after GitHub proved the id in the same flow,
-- and nothing here is a credential.

-- name: ReadEdgeGitHubLink :one
-- The GitHub account one subject of one issuer linked. sql.ErrNoRows is none.
SELECT github_id, github_login, linked_at, linked_session
  FROM edge_github_links
 WHERE issuer = @issuer AND subject = @subject;

-- name: ReadEdgeGitHubLinkSubject :one
-- The subject of an issuer a GitHub id is linked to. sql.ErrNoRows is none: one
-- GitHub id is linked to at most one subject of an issuer.
SELECT subject
  FROM edge_github_links
 WHERE issuer = @issuer AND github_id = CAST(@github_id AS BIGINT);

-- name: UpsertEdgeGitHubLink :exec
-- Links one subject of one issuer to a GitHub account, replacing the account it
-- linked before.
INSERT INTO edge_github_links (issuer, subject, github_id, github_login, linked_at, linked_session)
VALUES (@issuer, @subject, CAST(@github_id AS BIGINT), @github_login, @linked_at, @linked_session)
ON CONFLICT (issuer, subject) DO UPDATE
   SET github_id = excluded.github_id, github_login = excluded.github_login,
       linked_at = excluded.linked_at, linked_session = excluded.linked_session;

-- name: DeleteEdgeGitHubLink :execrows
-- Removes one subject's link.
DELETE FROM edge_github_links
 WHERE issuer = @issuer AND subject = @subject;

-- name: ListEdgeGitHubLinks :many
-- A page of the links, by issuer and subject, after a cursor (empty for the
-- first): what `billet sessions links` prints, page after page, so none is left
-- out.
SELECT issuer, subject, github_id, github_login, linked_at, linked_session
  FROM edge_github_links
 WHERE issuer > CAST(@after_issuer AS TEXT)
    OR (issuer = CAST(@after_issuer AS TEXT) AND subject > CAST(@after_subject AS TEXT))
 ORDER BY issuer, subject
 LIMIT CAST(@max_rows AS BIGINT);

-- name: SetEdgeSessionLink :execrows
-- Puts a link on the session that proved it, only while that session stands and
-- is the subject's, signed in by an issuer: zero rows is a session that ended,
-- expired, is another's or is a GitHub person's, and the link is not written.
UPDATE edge_sessions
   SET linked_id = CAST(@linked_id AS BIGINT), linked_login = CAST(@linked_login AS TEXT),
       link_version = link_version + 1
 WHERE session_id = @session_id AND issuer = @issuer AND subject = @subject AND kind = 'oidc'
   AND ended_at = '' AND expires_at > CAST(@now AS TEXT);

-- name: EndEdgeSessionsNotLinkedTo :execrows
-- Ends every standing session of one subject of one issuer but one that does not
-- carry the GitHub id now linked: a session made with the old link, or with none,
-- must not go on as somebody the subject no longer is. One already expired is not
-- standing, and is neither stamped nor counted.
UPDATE edge_sessions
   SET ended_at = CAST(@ended_at AS TEXT), ended_reason = CAST(@ended_reason AS TEXT),
       ended_by = CAST(@ended_by AS TEXT)
 WHERE issuer = @issuer AND subject = @subject AND ended_at = '' AND expires_at > CAST(@ended_at AS TEXT)
   AND session_id <> CAST(@except_session AS TEXT) AND linked_id <> CAST(@linked_id AS BIGINT);

-- name: RenameEdgeSessionsLinkedTo :execrows
-- Puts a re-proved account's current login on every standing session of the
-- subject that carries its id: GitHub logins can be renamed, the id cannot, and a
-- session must not go on naming the person by a login that is no longer theirs.
UPDATE edge_sessions
   SET linked_login = CAST(@linked_login AS TEXT), link_version = link_version + 1
 WHERE issuer = @issuer AND subject = @subject AND linked_id = CAST(@linked_id AS BIGINT)
   AND linked_login <> CAST(@linked_login AS TEXT) AND ended_at = '' AND expires_at > CAST(@now AS TEXT);

-- name: CountStandingAssertionSessionsOf :one
-- How many sessions a proxy's assertion made for one subject of one issuer still
-- stand: a sign-in from a proxy's token costs a request, so the ledger bounds what
-- one person's hold at once. A range of edge_sessions_subject_idx.
SELECT CAST(COUNT(*) AS BIGINT)
  FROM edge_sessions
 WHERE issuer = @issuer AND subject = @subject AND ended_at = '' AND expires_at > CAST(@now AS TEXT)
   AND by_assertion = 1;

-- name: CountRecentAssertionSessionsOf :one
-- How many sessions a proxy's assertion made for one subject of one issuer since a
-- time, standing or not: every row is kept past its end, so the ledger bounds how
-- many one person's sign-ins write. A range of edge_sessions_subject_created_idx.
SELECT CAST(COUNT(*) AS BIGINT)
  FROM edge_sessions
 WHERE issuer = @issuer AND subject = @subject AND created_at > CAST(@since AS TEXT) AND by_assertion = 1;

-- name: EndStandingEdgeSessionsOf :execrows
-- Ends every session of one subject of one issuer standing at @ended_at: an
-- unlink's, which counts what it ended. One already expired is left as it is.
UPDATE edge_sessions
   SET ended_at = CAST(@ended_at AS TEXT), ended_reason = CAST(@ended_reason AS TEXT),
       ended_by = CAST(@ended_by AS TEXT)
 WHERE issuer = @issuer AND subject = @subject AND ended_at = '' AND expires_at > CAST(@ended_at AS TEXT);

-- name: ReadStandingIssuerSession :one
-- When the session expires, by its id, while it stands at @now and is the
-- subject's, signed in by an issuer: sql.ErrNoRows is one that ended, expired, is
-- another's or a GitHub person's. A browser's link and unlink read it in the
-- transaction that writes, and judge the expiry again, last, by a later clock.
SELECT expires_at
  FROM edge_sessions
 WHERE session_id = @session_id AND issuer = @issuer AND subject = @subject AND kind = 'oidc'
   AND ended_at = '' AND expires_at > CAST(@now AS TEXT);
