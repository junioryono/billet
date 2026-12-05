-- migration 121: application events
--
-- The twin of internal/state/migrations/0121_application_events.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE applications ADD COLUMN event_seq bigint NOT NULL DEFAULT 0;
-- +billet:end

-- +billet:statement
CREATE TABLE application_event_log (
    id text PRIMARY KEY NOT NULL,
    application_id text NOT NULL,
    seq bigint NOT NULL CHECK (seq > 0),
    event_type text NOT NULL,
    at text NOT NULL,
    payload text NOT NULL
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX application_event_log_seq_idx ON application_event_log(application_id, seq);
-- +billet:end

-- +billet:statement
CREATE INDEX application_event_log_at_idx ON application_event_log(at);
-- +billet:end

-- +billet:statement
CREATE TABLE application_webhooks (
    application_id text PRIMARY KEY NOT NULL,
    version bigint NOT NULL CHECK (version > 0),
    data_key_id text NOT NULL,
    sealed_url text NOT NULL,
    sealed_secret text NOT NULL,
    sealed_prior_secret text NOT NULL DEFAULT '',
    prior_until text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    created_by text NOT NULL,
    changed_at text NOT NULL,
    changed_by text NOT NULL
);
-- +billet:end

-- +billet:statement
CREATE TABLE application_webhook_deliveries (
    event_id text PRIMARY KEY NOT NULL,
    application_id text NOT NULL,
    event_type text NOT NULL,
    state text NOT NULL,
    attempts bigint NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_at text NOT NULL,
    last_error text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    settled_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX application_webhook_deliveries_due_idx ON application_webhook_deliveries(application_id, next_at)
    WHERE state = 'pending';
-- +billet:end

-- +billet:statement
CREATE INDEX application_webhook_deliveries_settled_idx ON application_webhook_deliveries(settled_at)
    WHERE state <> 'pending';
-- +billet:end

-- +billet:statement
CREATE INDEX application_webhook_deliveries_of_idx ON application_webhook_deliveries(application_id, state, settled_at);
-- +billet:end

-- +billet:statement
CREATE INDEX application_webhook_deliveries_owed_idx ON application_webhook_deliveries(created_at)
    WHERE state = 'pending';
-- +billet:end

-- +billet:statement
ALTER TABLE browser_live_views ADD COLUMN opened_at text NOT NULL DEFAULT '';
-- +billet:end
