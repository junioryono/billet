-- migration 102: browser contexts
--
-- AN APPLICATION'S SAVED BROWSER STATE (#1023): a context is owned by an application,
-- named by an external id the application chooses (unique among its standing contexts),
-- and holds versions of a browser profile, each sealed under the context's own data key
-- (sealing's browser-contexts domain, migration 90) and kept in an object store, never
-- in the ledger and never on a node.
--
-- browser_contexts is the context: whose it is (application_id, by id), its external id,
-- the identity a session's browser chooses (chosen, the chosen fields as one JSON
-- object), and the identity it is pinned to (pinned, the whole identity an engine
-- verified, with the golden it ran on and Chrome's build), which is empty until its first
-- version is READY and moves forward only with a READY version saved on a newer golden.
-- ready_version names the version a session starts from. egress_pool (#1027) and stealth
-- (#1033) are recorded, the second always 0 until stealth exists. A deletion is recorded
-- (deleted_at, deleted_by) in the transaction that shreds the context's data key, and the
-- row is removed once its versions' objects are proved gone, so an external id is free
-- again the moment its context is deleted: the unique index reads standing contexts only.
--
-- browser_context_versions is one save: the persisting session that wrote it (one save a
-- session), its state (saving, ready, failed, superseded), the golden and Chrome build it
-- was written on and the identity its engine verified, where its object is (object_key,
-- in the store named by store, which a later configuration naming another never reads or
-- sweeps it through) and the data key it is sealed under (data_key_id), what the node's
-- spool said of the plaintext (plain_size, plain_digest) and the sealed object's size,
-- why it failed, the bound on its save (save_by), and when its object was proved gone
-- (blob_gone_at), which only a store's proof of absence writes.
--
-- browser_sessions gains persist, a session that saves its context when it is released,
-- and from_version, the READY version it was started from, which keeps that version's
-- object while the session is open. A context's one writer is its open persisting
-- session itself, so no second record can disagree with it.
--
-- The vocabularies (state) are closed in Go, for the reason migration 35 gives. NO
-- FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE browser_contexts (
    id TEXT PRIMARY KEY NOT NULL,
    application_id TEXT NOT NULL,
    external_id TEXT NOT NULL,
    chosen TEXT NOT NULL,
    pinned TEXT NOT NULL DEFAULT '',
    pinned_golden_id TEXT NOT NULL DEFAULT '',
    pinned_chrome TEXT NOT NULL DEFAULT '',
    egress_pool TEXT NOT NULL DEFAULT '',
    stealth INTEGER NOT NULL DEFAULT 0 CHECK (stealth IN (0, 1)),
    ready_version TEXT NOT NULL DEFAULT '',
    epoch INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    created_at TEXT NOT NULL,
    created_by TEXT NOT NULL DEFAULT '',
    deleted_at TEXT NOT NULL DEFAULT '',
    deleted_by TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX browser_contexts_external_idx ON browser_contexts(application_id, external_id)
    WHERE deleted_at = ''
-- +billet:end

-- +billet:statement
CREATE INDEX browser_contexts_deleted_idx ON browser_contexts(deleted_at)
    WHERE deleted_at <> ''
-- +billet:end

-- +billet:statement
CREATE TABLE browser_context_versions (
    id TEXT PRIMARY KEY NOT NULL,
    context_id TEXT NOT NULL,
    session_id TEXT NOT NULL,
    state TEXT NOT NULL,
    golden_id TEXT NOT NULL,
    chrome TEXT NOT NULL DEFAULT '',
    identity TEXT NOT NULL DEFAULT '',
    object_key TEXT NOT NULL,
    store TEXT NOT NULL,
    data_key_id TEXT NOT NULL,
    plain_size INTEGER NOT NULL DEFAULT 0 CHECK (plain_size >= 0),
    plain_digest TEXT NOT NULL DEFAULT '',
    sealed_size INTEGER NOT NULL DEFAULT 0 CHECK (sealed_size >= 0),
    reason TEXT NOT NULL DEFAULT '',
    save_by TEXT NOT NULL,
    created_at TEXT NOT NULL,
    settled_at TEXT NOT NULL DEFAULT '',
    blob_gone_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX browser_context_versions_session_idx ON browser_context_versions(session_id)
-- +billet:end

-- +billet:statement
CREATE INDEX browser_context_versions_context_idx ON browser_context_versions(context_id, created_at)
-- +billet:end

-- +billet:statement
CREATE INDEX browser_context_versions_blob_idx ON browser_context_versions(state)
    WHERE blob_gone_at = ''
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN persist INTEGER NOT NULL DEFAULT 0 CHECK (persist IN (0, 1))
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN from_version TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
CREATE INDEX browser_sessions_context_idx ON browser_sessions(context_id)
    WHERE context_id <> '' AND state NOT IN ('released', 'failed')
-- +billet:end
