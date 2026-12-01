-- migration 89: edge_github_links, for PostgreSQL
--
-- The twin of migrations/0089_edge_github_links.sql, which says why. Everything
-- between the markers below is PUBLISHED BYTES; the prose is not. Reformat one tab
-- and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE edge_github_links (
    issuer text NOT NULL,
    subject text NOT NULL,
    github_id bigint NOT NULL CHECK (github_id > 0),
    github_login text NOT NULL,
    linked_at text NOT NULL,
    linked_session text NOT NULL DEFAULT '',
    PRIMARY KEY (issuer, subject)
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX edge_github_links_github_idx ON edge_github_links(issuer, github_id);
-- +billet:end

-- +billet:statement
ALTER TABLE edge_sessions ADD COLUMN linked_id bigint NOT NULL DEFAULT 0 CHECK (linked_id >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE edge_sessions ADD COLUMN linked_login text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE edge_sessions ADD COLUMN by_assertion bigint NOT NULL DEFAULT 0 CHECK (by_assertion IN (0, 1));
-- +billet:end

-- +billet:statement
ALTER TABLE edge_sessions ADD COLUMN link_version bigint NOT NULL DEFAULT 0 CHECK (link_version >= 0);
-- +billet:end

-- +billet:statement
DELETE FROM edge_sessions WHERE length(subject) > 255 OR length(issuer) > 255;
-- +billet:end

-- +billet:statement
CREATE INDEX edge_sessions_subject_idx ON edge_sessions(issuer, subject, ended_at, expires_at);
-- +billet:end

-- +billet:statement
CREATE INDEX edge_sessions_subject_created_idx ON edge_sessions(issuer, subject, created_at);
-- +billet:end
