-- migration 93: edge_github_links
--
-- WHICH GITHUB ACCOUNT A PERSON AN ISSUER SIGNED IN HAS LINKED (#969, ADR-036).
-- An issuer the edge trusts (an identity-aware proxy's, or any OpenID Connect
-- issuer's) names a person by its own subject, while what a person may do with a
-- workspace is decided by a GitHub identity proved able to write the repository
-- (#512). A person signed in through an issuer that allows it proves their GitHub
-- account once, through the sign-in App, and this row records the pair.
--
-- WRITTEN ONLY AFTER GITHUB PROVED THE ID IN THE SAME FLOW. The edge writes a row
-- when the sign-in App's authorisation, begun from the very session it links,
-- comes back and GitHub names the person; nothing else writes one, and nothing
-- here is a credential: the GitHub token that proved it is discarded.
--
-- KEYED ON THE ISSUER'S SUBJECT, never an email: the subject is what an issuer
-- promises is one person, and an email can be given to somebody else. One GitHub
-- id is linked to at most one subject of an issuer, so two identities at one
-- issuer never act as one GitHub person. linked_session is the session that made
-- the link, kept for an operator reading it, and names no credential.
--
-- A SESSION CARRIES THE LINK IT WAS MADE WITH. linked_id and linked_login on
-- edge_sessions are the GitHub person a session counts as, zero and empty for
-- none, so a restart rebuilds what a session may be from its row. A link changed
-- or removed ends the sessions that carry the old one, in the same transaction.
-- The identity alone is linked: what a session may see stays its issuer's grant.
--
-- A SESSION SAYS WHETHER A PROXY'S ASSERTION MADE IT. by_assertion is 1 for a
-- session an issuer signed in from the token an identity-aware proxy put on the
-- request, which the edge then holds to such a token on every request. Kept on the
-- row so that a configuration that no longer names the issuer's assertion asks the
-- person to sign in again rather than release the session from the proxy; 0, the
-- default, is every other session.
--
-- A SESSION'S LINK HAS A VERSION. link_version counts the changes to a session's
-- link (a link made, or the same account under a new login), so the edge, holding
-- a grant built from one version, never replaces it from a row read before a
-- newer one: two reads of one session cannot otherwise be told apart in time.
--
-- A PERSON'S SESSIONS ARE FOUND BY THEIR SUBJECT, as two bounded ranges. A link,
-- an unlink and a sign-in from a proxy's assertion each count or end the standing
-- sessions of one subject of one issuer inside the ledger's single writer, and a
-- sign-in also counts those made in the last hour, so each reads a range of one
-- index (standing: ended_at empty, expires_at after now; recent: created_at after
-- an hour ago), never every session the person ever held, which retention keeps.
--
-- A SUBJECT AND AN ISSUER ARE AT MOST 255 CHARACTERS each, counted as length
-- counts them: OpenID Connect Core bounds a subject so, the verifier now refuses a
-- longer one, and the configuration a longer issuer. PostgreSQL bounds an index
-- entry at about a third of a page, which what the edge of v0.52.0 accepted
-- unbounded could pass. Sessions with either longer are deleted before the
-- indexes are made: none could be signed in again, a session is not state anyone
-- keeps, and otherwise the index would refuse to build and the ledger to open.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE edge_github_links (
    issuer TEXT NOT NULL,
    subject TEXT NOT NULL,
    github_id INTEGER NOT NULL CHECK (github_id > 0),
    github_login TEXT NOT NULL,
    linked_at TEXT NOT NULL,
    linked_session TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (issuer, subject)
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX edge_github_links_github_idx ON edge_github_links(issuer, github_id)
-- +billet:end

-- +billet:statement
ALTER TABLE edge_sessions ADD COLUMN linked_id INTEGER NOT NULL DEFAULT 0 CHECK (linked_id >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE edge_sessions ADD COLUMN linked_login TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE edge_sessions ADD COLUMN by_assertion INTEGER NOT NULL DEFAULT 0 CHECK (by_assertion IN (0, 1))
-- +billet:end

-- +billet:statement
ALTER TABLE edge_sessions ADD COLUMN link_version INTEGER NOT NULL DEFAULT 0 CHECK (link_version >= 0)
-- +billet:end

-- +billet:statement
DELETE FROM edge_sessions WHERE length(subject) > 255 OR length(issuer) > 255
-- +billet:end

-- +billet:statement
CREATE INDEX edge_sessions_subject_idx ON edge_sessions(issuer, subject, ended_at, expires_at)
-- +billet:end

-- +billet:statement
CREATE INDEX edge_sessions_subject_created_idx ON edge_sessions(issuer, subject, created_at)
-- +billet:end
