-- migration 121: application events
--
-- WHAT HAPPENED TO AN APPLICATION'S BROWSER SESSIONS AND CONTEXTS, TOLD TO IT (#1028).
-- An event is written in the transaction that made the change it tells, so it is told
-- exactly when the change committed and never otherwise, and its delivery is a row
-- beside it that a loop on the controller carries out afterwards: a destination that
-- hangs or refuses holds no transaction and no session.
--
-- applications.event_seq is each application's counter: an event takes the next one in
-- its own transaction, and the single writer orders those transactions, so an
-- application's events are numbered in the order they committed, which is the pull
-- stream's cursor (GET /api/v1/events?after=). IT LIVES ON THE APPLICATION'S ROW, which
-- is never deleted, never on the log: the log is pruned, and a counter read from what is
-- left of it would start again at 1 once a quiet week emptied it, and a receiver holding
-- a cursor would read nothing for as long as it took to catch up. One counter an
-- application, so a cursor says nothing of another's events.
--
-- application_event_log is the events, each rendered once, in the transaction that
-- records it, as the one body its webhook is sent and its pull stream answers (payload);
-- event_type is closed in Go (appevent.Type) rather than by a CHECK, for the reason
-- migration 35 gives, so a type added later needs no migration. Nothing a guest or a
-- site wrote is in a payload: its fields are ids, closed words and billet's own times.
-- The log is pruned a week after an event, never while its delivery is owed.
--
-- application_webhooks is an application's one webhook, which an operator sets: its
-- address and its signing secrets, each sealed (internal/sealing, the domain
-- application-webhooks, the application its owner) under data_key_id and bound to the
-- row's version, so a sealed value never opens for another application, another version
-- or as another field. An address is a credential, as an alert destination's is, and
-- the ledger never holds one in the clear. prior_until is how long a rotated-out secret
-- still signs beside the new one. Removing the webhook deletes the row and shreds its
-- data key.
--
-- application_webhook_deliveries is what each event's webhook is owed, one row an
-- event, written beside it only when its application had a webhook then: pending until
-- delivered, or failed after its attempts or at once on a refusal no try can change. It
-- keeps its event's type, so a delivery given up on still says what it was after the log
-- forgot its event. The partial indexes serve the loop's look for what is due and the
-- retention of what is settled, the third one application's counts by state and its recent
-- failures, which its show and the API's view of it read, and the fourth what is still owed
-- past its event's retention, which the retention gives up on.
--
-- browser_live_views.opened_at is when a live view's token first opened a view: its
-- live_view.opened event is told once a token, so a viewer that reconnects in a loop
-- writes no event past its first.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE applications ADD COLUMN event_seq INTEGER NOT NULL DEFAULT 0
-- +billet:end

-- +billet:statement
CREATE TABLE application_event_log (
    id TEXT PRIMARY KEY NOT NULL,
    application_id TEXT NOT NULL,
    seq INTEGER NOT NULL CHECK (seq > 0),
    event_type TEXT NOT NULL,
    at TEXT NOT NULL,
    payload TEXT NOT NULL
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX application_event_log_seq_idx ON application_event_log(application_id, seq)
-- +billet:end

-- +billet:statement
CREATE INDEX application_event_log_at_idx ON application_event_log(at)
-- +billet:end

-- +billet:statement
CREATE TABLE application_webhooks (
    application_id TEXT PRIMARY KEY NOT NULL,
    version INTEGER NOT NULL CHECK (version > 0),
    data_key_id TEXT NOT NULL,
    sealed_url TEXT NOT NULL,
    sealed_secret TEXT NOT NULL,
    sealed_prior_secret TEXT NOT NULL DEFAULT '',
    prior_until TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    created_by TEXT NOT NULL,
    changed_at TEXT NOT NULL,
    changed_by TEXT NOT NULL
) STRICT
-- +billet:end

-- +billet:statement
CREATE TABLE application_webhook_deliveries (
    event_id TEXT PRIMARY KEY NOT NULL,
    application_id TEXT NOT NULL,
    event_type TEXT NOT NULL,
    state TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_at TEXT NOT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    settled_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX application_webhook_deliveries_due_idx ON application_webhook_deliveries(application_id, next_at)
    WHERE state = 'pending'
-- +billet:end

-- +billet:statement
CREATE INDEX application_webhook_deliveries_settled_idx ON application_webhook_deliveries(settled_at)
    WHERE state <> 'pending'
-- +billet:end

-- +billet:statement
CREATE INDEX application_webhook_deliveries_of_idx ON application_webhook_deliveries(application_id, state, settled_at)
-- +billet:end

-- +billet:statement
CREATE INDEX application_webhook_deliveries_owed_idx ON application_webhook_deliveries(created_at)
    WHERE state = 'pending'
-- +billet:end

-- +billet:statement
ALTER TABLE browser_live_views ADD COLUMN opened_at TEXT NOT NULL DEFAULT ''
-- +billet:end
