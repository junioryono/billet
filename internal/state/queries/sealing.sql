-- Sealing (migration 90, #1024): the registry of the keys that wrap data keys, each
-- owner's wrapped data key within its domain, and the audit record. Nothing here is a
-- key: a data key is wrapped under a key held outside the ledger, and no statement
-- returns or writes one in the clear.

-- name: CurrentSealingKey :one
-- The key new data keys are wrapped under. sql.ErrNoRows is a ledger that has never
-- had one.
SELECT id, provider, ref, fingerprint, created_at
  FROM sealing_keys
 WHERE state = 'current';

-- name: ListSealingKeys :many
-- Every key the ledger has named, oldest first: what a ring checks a key file
-- against, a backup carries and `billet sealing key status` compares with the files.
SELECT id, provider, ref, fingerprint, state, created_by, created_at, retired_at
  FROM sealing_keys
 ORDER BY created_at, id;

-- name: InsertSealingKey :exec
-- A key made and durably held outside the ledger, recorded only after it is, with
-- what commits to it. At most one is current, which the partial unique index holds.
INSERT INTO sealing_keys (id, provider, ref, fingerprint, state, created_by, created_at)
VALUES (@id, @provider, @ref, @fingerprint, @state, @created_by, @created_at);

-- name: SetSealingKeyState :execrows
-- Moves one key from one state to another, once: the count says whether it was
-- still in @from_state.
UPDATE sealing_keys
   SET state = CAST(@state AS TEXT), retired_at = CAST(@retired_at AS TEXT)
 WHERE id = @id AND state = CAST(@from_state AS TEXT);

-- name: CountDataKeysUnder :one
-- How many data keys a key wraps: a key that wraps any is not retired.
SELECT COUNT(*)
  FROM sealing_data_keys
 WHERE key_id = @key_id;

-- name: CountDataKeysByKey :many
-- How many data keys each key id wraps, every id a data key names, registered or not:
-- what a report or a backup judges which keys values wait on from, without reading a
-- wrapped data key.
SELECT key_id, CAST(COUNT(*) AS BIGINT) AS wraps
  FROM sealing_data_keys
 GROUP BY key_id
 ORDER BY key_id;

-- name: ReadSealingDataKey :one
-- An owner's data key within a domain. sql.ErrNoRows is an owner nothing has been
-- sealed for yet, or one whose data key was shredded.
SELECT id, key_id, wrapped, created_at, rewrapped_at
  FROM sealing_data_keys
 WHERE domain = @domain AND owner = @owner;

-- name: InsertSealingDataKey :exec
-- An owner's data key, wrapped under the current key. One an owner within a domain,
-- which the unique index holds.
INSERT INTO sealing_data_keys (id, domain, owner, key_id, wrapped, created_at)
VALUES (@id, @domain, @owner, @key_id, @wrapped, @created_at);

-- name: ListSealingDataKeys :many
-- Every data key, for a rotation that re-wraps them all in one transaction.
SELECT id, domain, owner, key_id, wrapped
  FROM sealing_data_keys
 ORDER BY id;

-- name: RewrapSealingDataKey :execrows
-- Re-wraps one data key under another key, once: the count says whether it was
-- still wrapped under @from_key_id.
UPDATE sealing_data_keys
   SET key_id = CAST(@to_key_id AS TEXT), wrapped = CAST(@wrapped AS TEXT),
       rewrapped_at = CAST(@rewrapped_at AS TEXT)
 WHERE id = @id AND key_id = CAST(@from_key_id AS TEXT);

-- name: ShredSealingDataKey :execrows
-- Destroys an owner's data key: nothing sealed under it opens from this ledger
-- again. The count says whether there was one.
DELETE FROM sealing_data_keys
 WHERE domain = @domain AND owner = @owner;

-- name: InsertSealingEvent :exec
-- One audit event, in the transaction of what it records.
INSERT INTO sealing_events (id, at, kind, key_id, domain, owner, actor, detail)
VALUES (@id, @at, @kind, @key_id, @domain, @owner, @actor, @detail);

-- name: ListSealingEvents :many
-- The audit record, newest first, bounded.
SELECT id, at, kind, key_id, domain, owner, actor, detail
  FROM sealing_events
 ORDER BY at DESC, id DESC
 LIMIT CAST(@max_rows AS BIGINT);
