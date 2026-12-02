-- Browser contexts: an application's saved browser state and its sealed versions
-- (migration 102, #1023).

-- name: InsertBrowserContext :exec
INSERT INTO browser_contexts
   (id, application_id, external_id, chosen, egress_pool, stealth, epoch, created_at, created_by)
VALUES (@id, @application_id, @external_id, @chosen, @egress_pool, @stealth, 0, @created_at,
        @created_by);

-- name: ReadBrowserContext :one
SELECT id, application_id, external_id, chosen, pinned, pinned_golden_id, pinned_chrome,
       egress_pool, stealth, ready_version, epoch, created_at, created_by, deleted_at,
       deleted_by
  FROM browser_contexts WHERE id = @id;

-- name: ReadBrowserContextByExternalID :one
-- An application's standing context of an external id: at most one, which the partial
-- unique index holds.
SELECT id, application_id, external_id, chosen, pinned, pinned_golden_id, pinned_chrome,
       egress_pool, stealth, ready_version, epoch, created_at, created_by, deleted_at,
       deleted_by
  FROM browser_contexts
 WHERE application_id = @application_id AND external_id = @external_id AND deleted_at = '';

-- name: CountStandingBrowserContextsOfApplication :one
-- The contexts an application keeps, which its contexts quota counts: every one not
-- deleted.
SELECT CAST(COUNT(*) AS BIGINT) FROM browser_contexts
 WHERE application_id = @application_id AND deleted_at = '';

-- name: SetBrowserContextReady :execrows
-- A context's READY version and the identity it pins, fenced on its epoch and on its
-- standing.
UPDATE browser_contexts
   SET ready_version = @ready_version, pinned = @pinned, pinned_golden_id = @pinned_golden_id,
       pinned_chrome = @pinned_chrome, epoch = epoch + 1
 WHERE id = @id AND epoch = @epoch AND deleted_at = '';

-- name: MarkBrowserContextDeleted :execrows
-- Records a context's deletion once, in the transaction that shreds its data key.
UPDATE browser_contexts
   SET deleted_at = @deleted_at, deleted_by = @deleted_by, epoch = epoch + 1
 WHERE id = @id AND deleted_at = '';

-- name: MarkApplicationBrowserContextsDeleted :execrows
-- Records the deletion of every standing context of a removed application, in the
-- transaction that removes it.
UPDATE browser_contexts
   SET deleted_at = @deleted_at, deleted_by = @deleted_by, epoch = epoch + 1
 WHERE application_id = @application_id AND deleted_at = '';

-- name: ShredApplicationBrowserContextDataKeys :execrows
-- Destroys the data key of every context an application ever kept, in one statement:
-- nothing sealed for any of them opens from this ledger again.
DELETE FROM sealing_data_keys
 WHERE domain = 'browser-contexts'
   AND owner IN (SELECT id FROM browser_contexts WHERE application_id = @application_id);

-- name: ListDeletedBrowserContexts :many
-- Deleted contexts with no version left, whose rows are removed.
SELECT c.id FROM browser_contexts c
 WHERE c.deleted_at <> ''
   AND NOT EXISTS (SELECT 1 FROM browser_context_versions v WHERE v.context_id = c.id)
 ORDER BY c.deleted_at, c.id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: RemoveDeletedBrowserContext :execrows
-- Removes a deleted context's row once no version of it is left.
DELETE FROM browser_contexts
 WHERE browser_contexts.id = @context_id AND browser_contexts.deleted_at <> ''
   AND NOT EXISTS (SELECT 1 FROM browser_context_versions v WHERE v.context_id = @context_id);

-- name: ListContextWriters :many
-- A context's open persisting sessions: its writer, of which there is at most one.
SELECT id, request, requested_at FROM browser_sessions
 WHERE context_id = @context_id AND persist = 1 AND state NOT IN ('released', 'failed')
 ORDER BY created_at, id;

-- name: InsertBrowserContextVersion :exec
INSERT INTO browser_context_versions
   (id, context_id, session_id, state, golden_id, chrome, identity, object_key, store, data_key_id,
    save_by, created_at)
VALUES (@id, @context_id, @session_id, @state, @golden_id, @chrome, @identity, @object_key, @store,
        @data_key_id, @save_by, @created_at);

-- name: ReadBrowserContextVersion :one
SELECT id, context_id, session_id, state, golden_id, chrome, identity, object_key, store, data_key_id,
       plain_size, plain_digest, sealed_size, reason, save_by, created_at, settled_at,
       blob_gone_at
  FROM browser_context_versions WHERE id = @id;

-- name: ReadBrowserContextVersionOfSession :one
-- The version a persisting session saves: one a session.
SELECT id, context_id, session_id, state, golden_id, chrome, identity, object_key, store, data_key_id,
       plain_size, plain_digest, sealed_size, reason, save_by, created_at, settled_at,
       blob_gone_at
  FROM browser_context_versions WHERE session_id = @session_id;

-- name: ReadNewestBrowserContextVersion :one
-- A context's newest version, whose state its status reads.
SELECT id, context_id, session_id, state, golden_id, chrome, identity, object_key, store, data_key_id,
       plain_size, plain_digest, sealed_size, reason, save_by, created_at, settled_at,
       blob_gone_at
  FROM browser_context_versions
 WHERE context_id = @context_id
 ORDER BY created_at DESC, id DESC
 LIMIT 1;

-- name: RecordBrowserContextVersionSaved :execrows
-- What a node's spool says of a saving version's plaintext, written once.
UPDATE browser_context_versions
   SET plain_size = @plain_size, plain_digest = @plain_digest
 WHERE id = @id AND state = 'saving' AND plain_digest = '';

-- name: SettleBrowserContextVersion :execrows
-- A saving version made ready or failed, once.
UPDATE browser_context_versions
   SET state = @state, sealed_size = @sealed_size, reason = @reason, settled_at = @settled_at
 WHERE id = @id AND state = 'saving';

-- name: FailSavingVersionOfSession :execrows
-- A persisting session's save still in flight when its compute was proved gone.
UPDATE browser_context_versions
   SET state = 'failed', reason = @reason, settled_at = @settled_at
 WHERE session_id = @session_id AND state = 'saving';

-- name: SupersedeBrowserContextVersion :execrows
-- A READY version of a context a newer one replaced: its own context's, or nothing.
UPDATE browser_context_versions
   SET state = 'superseded', settled_at = @settled_at
 WHERE id = @id AND context_id = @context_id AND state = 'ready';

-- name: ListBrowserContextBlobsToRemove :many
-- The versions kept in a store whose objects nothing needs: a superseded version no open session started
-- from, a version failed before failed_before, and every settled version of a deleted
-- context, none of them proved gone yet.
SELECT v.id, v.object_key, v.store FROM browser_context_versions v
  JOIN browser_contexts c ON c.id = v.context_id
 WHERE v.blob_gone_at = '' AND v.state <> 'saving' AND v.store = @store
   AND NOT EXISTS (SELECT 1 FROM browser_sessions s
                    WHERE s.from_version = v.id AND s.state NOT IN ('released', 'failed'))
   AND ((v.state = 'superseded')
     OR (v.state = 'failed' AND v.settled_at < @failed_before AND v.save_by < @failed_before)
     OR (c.deleted_at <> '' AND (v.state <> 'failed'
                                 OR (v.settled_at < @failed_before AND v.save_by < @failed_before))))
 ORDER BY v.created_at, v.id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: MarkBrowserContextBlobGone :execrows
-- A version's object proved gone, once.
UPDATE browser_context_versions
   SET blob_gone_at = @at
 WHERE id = @id AND blob_gone_at = '' AND state <> 'saving';

-- name: RemoveGoneBrowserContextVersions :execrows
-- Forgets the versions whose objects are proved gone and that nothing reads: superseded
-- ones, every one of a deleted context, and a failed one that is not its context's newest.
DELETE FROM browser_context_versions
 WHERE blob_gone_at <> ''
   AND (state = 'superseded'
     OR context_id IN (SELECT id FROM browser_contexts WHERE deleted_at <> '')
     OR (state = 'failed' AND id <> (SELECT n.id FROM browser_context_versions n
                                      WHERE n.context_id = browser_context_versions.context_id
                                      ORDER BY n.created_at DESC, n.id DESC LIMIT 1)));

-- name: EndBrowserSessionPersist :execrows
-- A persisting session told it is released without its save: it persists no more, so no
-- save of it begins later and its context has no writer.
UPDATE browser_sessions
   SET persist = 0
 WHERE id = @id AND persist = 1;
