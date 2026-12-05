-- migration 124: browser context keep-alive
--
-- A CONTEXT KEPT SIGNED IN (#1032). An application asks billet to keep one of its browser
-- contexts alive: on a schedule, billet starts a short persisting session from the
-- context, probes whether its profile is still signed in to the application's site, saves
-- the refreshed profile only when the probe proved a sign-in, and on a proved sign-out
-- raises context.needs_sign_in once.
--
-- browser_keepalive_schedules is the schedule, one a context: whose it is (application_id),
-- how often it runs (every_s), the probe (probe_url and the two selectors), and when it
-- next runs (next_at, moved in the transaction that fires a slot or records a probe, so a
-- slot is fired once). attempts counts the runs since the last definite answer, which an
-- unknown's back-off grows from. paused_reason is a probe no asking again can change
-- (not_offered, invalid_selector): a paused schedule fires nothing until the application
-- sets it again. sign_in is the last answer (signed_in, signed_out, unknown; empty before
-- one), probed_at when, sign_out_version the READY version the sign-out was seen on (the
-- schedule waits for a newer one), and needs_sign_in_at when context.needs_sign_in was
-- raised for that sign-out, empty once a later probe proves a sign-in again. epoch fences
-- every write. A context's deletion and its application's removal delete the row.
--
-- browser_keepalive_runs is one firing of a slot: unique by context and slot, so a second
-- firing of one slot is refused whatever the check before it missed. A run that started a
-- session names it (session_id) and is what the deployment-wide window counts; a slot
-- skipped (its context held by a writer, with no READY version, or refused by a quota)
-- names none and its reason. answer and reason are the probe's, from closed sets.
--
-- browser_sessions gains keep_alive_run, the run a keep-alive session is for: such a
-- session is billet's, which its application may read and not drive, and saves only on a
-- proved sign-in.
--
-- The vocabularies are closed in Go, for the reason migration 35 gives. NO FOREIGN KEYS,
-- for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE browser_keepalive_schedules (
    context_id TEXT PRIMARY KEY NOT NULL,
    application_id TEXT NOT NULL,
    every_s INTEGER NOT NULL CHECK (every_s > 0),
    probe_url TEXT NOT NULL,
    probe_signed_in TEXT NOT NULL,
    probe_signed_out TEXT NOT NULL,
    next_at TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    paused_reason TEXT NOT NULL DEFAULT '',
    sign_in TEXT NOT NULL DEFAULT '',
    probed_at TEXT NOT NULL DEFAULT '',
    sign_out_version TEXT NOT NULL DEFAULT '',
    needs_sign_in_at TEXT NOT NULL DEFAULT '',
    epoch INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    settings TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    created_by TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX browser_keepalive_schedules_due_idx ON browser_keepalive_schedules(next_at)
    WHERE paused_reason = ''
-- +billet:end

-- +billet:statement
CREATE INDEX browser_keepalive_schedules_application_idx ON browser_keepalive_schedules(application_id)
-- +billet:end

-- +billet:statement
CREATE TABLE browser_keepalive_runs (
    id TEXT PRIMARY KEY NOT NULL,
    context_id TEXT NOT NULL,
    application_id TEXT NOT NULL,
    slot TEXT NOT NULL,
    settings TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    answer TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    ended_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX browser_keepalive_runs_slot_idx ON browser_keepalive_runs(context_id, slot)
-- +billet:end

-- +billet:statement
CREATE INDEX browser_keepalive_runs_started_idx ON browser_keepalive_runs(created_at)
    WHERE session_id <> ''
-- +billet:end

-- +billet:statement
CREATE INDEX browser_keepalive_runs_ended_idx ON browser_keepalive_runs(created_at)
    WHERE ended_at <> ''
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN keep_alive_run TEXT NOT NULL DEFAULT ''
-- +billet:end
