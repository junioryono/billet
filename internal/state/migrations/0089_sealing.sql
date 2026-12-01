-- migration 89: sealing
--
-- SEALING (#1024): envelope encryption for what billet keeps at rest on behalf of
-- someone (workspace secrets, #1008; browser contexts, #1023). Each value is sealed
-- under a data key, and each data key is wrapped under a key-encryption key held
-- outside this ledger: a file under the control plane's identity directory, or a key
-- in a key-management service. So a copy of the ledger (an archive, a replica, a
-- dump) opens nothing on its own.
--
-- sealing_keys is the registry of those keys by id: it records that a key was made,
-- so a key the ledger names and no file holds is refused as absent, and never answered
-- by minting another (the failure an empty CA directory taught: a missing key read as
-- no key would seal under a fresh one and orphan everything sealed before). provider
-- is where the key is held (local, a file; aws-kms, a KMS key) and ref names it there
-- (a local key's id; a KMS key's ARN). fingerprint commits to a local key without
-- revealing it (an HMAC of the deployment and the id under the key itself), so a
-- damaged key file, or another key under the id, is refused before anything reports it
-- held or seals under it; a key a service holds has none, since nothing billet holds
-- could be compared with it. At most one key is current, which new data keys are
-- wrapped under; a rotation re-wraps every data key under a new one and the old is
-- previous until it is retired, which only a ledger that names it in no data key
-- permits.
--
-- sealing_data_keys is one data key for each owner within a domain (a workspace
-- secret's scope; a browser context), wrapped (base64) under the key its key_id
-- names and bound in the wrapping to the deployment, its own id, that key's id, its
-- domain and its owner, so a wrapped key moved to another row or another deployment
-- does not open. What a caller seals under it binds the same and more. Destroying a
-- data key (crypto-shredding) deletes its row: nothing sealed under it opens again
-- from this ledger.
--
-- sealing_events is the audit record: every key made, rotated or retired and every
-- data key shredded, written in the same transaction as what it records.
--
-- Every vocabulary (provider, state, domain, kind) is closed in Go rather than by a
-- CHECK, for the reason migration 35 gives. Ids are 32 hexadecimal digits drawn by the
-- writer.
--
-- NO FOREIGN KEYS AND NO VIEW, for the reason migration 86 gives: a PostgreSQL
-- restore from an archive taken before this migration drops these tables one DROP
-- TABLE ... RESTRICT each.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE sealing_keys (
    id TEXT PRIMARY KEY NOT NULL,
    provider TEXT NOT NULL,
    ref TEXT NOT NULL,
    fingerprint TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    created_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    retired_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX sealing_keys_current_idx ON sealing_keys(state)
    WHERE state = 'current'
-- +billet:end

-- +billet:statement
CREATE TABLE sealing_data_keys (
    id TEXT PRIMARY KEY NOT NULL,
    domain TEXT NOT NULL,
    owner TEXT NOT NULL,
    key_id TEXT NOT NULL,
    wrapped TEXT NOT NULL,
    created_at TEXT NOT NULL,
    rewrapped_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX sealing_data_keys_owner_idx ON sealing_data_keys(domain, owner)
-- +billet:end

-- +billet:statement
CREATE INDEX sealing_data_keys_key_idx ON sealing_data_keys(key_id)
-- +billet:end

-- +billet:statement
CREATE TABLE sealing_events (
    id TEXT PRIMARY KEY NOT NULL,
    at TEXT NOT NULL,
    kind TEXT NOT NULL,
    key_id TEXT NOT NULL DEFAULT '',
    domain TEXT NOT NULL DEFAULT '',
    owner TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX sealing_events_at_idx ON sealing_events(at)
-- +billet:end
