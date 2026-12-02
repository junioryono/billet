-- migration 101: browser sessions
--
-- APPLICATION BROWSER SESSIONS (#1022): an application's run of a browser, a fork of a
-- browser golden in a network namespace of its own, started from nothing kept (#1023's
-- contexts are the seam, context_id, empty until they exist) and destroyed after each
-- run. Its VMM is a workspace compute of kind browser_session (migration 86 closes the
-- kinds in Go), so every capacity sum and every count of what holds a host already
-- reads it, and its charge ends only on a compute's proof.
--
-- browser_sessions is the session: whose it is (application_id, by the application's
-- id, never its name, and key_id, the key that started it, which PR3's edge holds a
-- stream to), the golden it runs and its compute, where in its life it is, and the one
-- request that ends it. A session is never resumed, so its states run one way:
-- starting, running, releasing, then released or failed. request is `release`, which
-- only an application, a timeout or the application's removal records, with why
-- (release_reason) and by whom; a timeout records the request and destroys nothing,
-- and the compute's proof is what ends the session.
--
-- asked is the identity the session's start sends its engine, as one JSON object, and
-- learn whether the engine learns the guest's own fields: written once at create, and
-- sent byte for byte by every start of it, since a node answers a start asked again
-- only when it asks what the first did. identity is what the engine verified, a
-- learned one's guest fields the guest's report. start_by bounds the start: a session
-- not running by then is released as failed_start, so a node that answers a start
-- neither way never holds its compute forever, whatever controller is serving.
-- deadline is its absolute end and idle_timeout_s its idle one, measured from
-- last_activity_at.
--
-- goldens gains kind, empty for a repository's golden and `browser` for one a browser
-- session is restored from, which a workspace never is and a session is only from.
-- nodes gains runs_browsers, what a registration at the browser sessions' wire said.
--
-- The vocabularies (state, request, release_reason, kind) are closed in Go rather than
-- by a CHECK, for the reason migration 35 gives. NO FOREIGN KEYS, for the reason
-- migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE browser_sessions (
    id TEXT PRIMARY KEY NOT NULL,
    application_id TEXT NOT NULL,
    key_id TEXT NOT NULL DEFAULT '',
    context_id TEXT NOT NULL DEFAULT '',
    interactive INTEGER NOT NULL DEFAULT 0 CHECK (interactive IN (0, 1)),
    golden_id TEXT NOT NULL,
    state TEXT NOT NULL,
    epoch INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    compute_id TEXT NOT NULL DEFAULT '',
    asked TEXT NOT NULL,
    learn INTEGER NOT NULL DEFAULT 0 CHECK (learn IN (0, 1)),
    identity TEXT NOT NULL DEFAULT '',
    launch TEXT NOT NULL DEFAULT '',
    product TEXT NOT NULL DEFAULT '',
    idle_timeout_s INTEGER NOT NULL CHECK (idle_timeout_s > 0),
    deadline TEXT NOT NULL,
    start_by TEXT NOT NULL,
    last_activity_at TEXT NOT NULL,
    request TEXT NOT NULL DEFAULT '',
    release_reason TEXT NOT NULL DEFAULT '',
    requested_by TEXT NOT NULL DEFAULT '',
    requested_at TEXT NOT NULL DEFAULT '',
    restore_ms INTEGER NOT NULL DEFAULT 0 CHECK (restore_ms >= 0),
    start_ms INTEGER NOT NULL DEFAULT 0 CHECK (start_ms >= 0),
    created_at TEXT NOT NULL,
    started_at TEXT NOT NULL DEFAULT '',
    ended_at TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX browser_sessions_application_idx ON browser_sessions(application_id, created_at)
-- +billet:end

-- +billet:statement
CREATE INDEX browser_sessions_open_idx ON browser_sessions(state)
    WHERE state NOT IN ('released', 'failed')
-- +billet:end

-- +billet:statement
CREATE INDEX browser_sessions_compute_idx ON browser_sessions(compute_id)
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN kind TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN runs_browsers INTEGER NOT NULL DEFAULT 0 CHECK (runs_browsers IN (0, 1))
-- +billet:end
