-- Workspace secrets (migration 89, #1008): the registry of the keys that wrap
-- them, each scope's wrapped data key, the declarations with their sealed values,
-- an owner's or an organisation's repositories, and the audit record. Nothing here
-- is a key: a value is sealed and a data key wrapped under a key held outside the
-- ledger, and no statement returns or writes one.

-- name: CurrentSecretKey :one
-- The key new data keys are wrapped under. sql.ErrNoRows is a ledger that has never
-- had one.
SELECT id, fingerprint, created_at
  FROM secret_keys
 WHERE state = 'current';

-- name: ListSecretKeys :many
-- Every key the ledger has named, oldest first: what a ring checks a key file
-- against, a backup carries and `billet workspaces secrets key status` compares with
-- the files.
SELECT id, fingerprint, state, created_by, created_at, retired_at
  FROM secret_keys
 ORDER BY created_at, id;

-- name: InsertSecretKey :exec
-- A key made and durably written outside the ledger, recorded only after its file
-- is durable, with the fingerprint that commits to it. At most one is current, which
-- the partial unique index holds.
INSERT INTO secret_keys (id, fingerprint, state, created_by, created_at)
VALUES (@id, @fingerprint, @state, @created_by, @created_at);

-- name: SetSecretKeyState :execrows
-- Moves one key from one state to another, once: the count says whether it was
-- still in @from_state.
UPDATE secret_keys
   SET state = CAST(@state AS TEXT), retired_at = CAST(@retired_at AS TEXT)
 WHERE id = @id AND state = CAST(@from_state AS TEXT);

-- name: CountDataKeysUnder :one
-- How many data keys a key wraps: a key that wraps any is not retired.
SELECT COUNT(*)
  FROM secret_data_keys
 WHERE key_id = @key_id;

-- name: ReadSecretDataKey :one
-- A scope's data key. sql.ErrNoRows is a scope no value has been sealed for yet.
SELECT id, key_id, wrapped, created_at, rewrapped_at
  FROM secret_data_keys
 WHERE scope_kind = @scope_kind AND scope_id = @scope_id;

-- name: InsertSecretDataKey :exec
-- A scope's first data key, wrapped under the current key. One a scope, which the
-- unique index holds.
INSERT INTO secret_data_keys (id, scope_kind, scope_id, key_id, wrapped, created_at)
VALUES (@id, @scope_kind, @scope_id, @key_id, @wrapped, @created_at);

-- name: ListSecretDataKeys :many
-- Every data key, for a rotation that re-wraps them all in one transaction.
SELECT id, scope_kind, scope_id, key_id, wrapped
  FROM secret_data_keys
 ORDER BY id;

-- name: RewrapSecretDataKey :execrows
-- Re-wraps one data key under another key, once: the count says whether it was
-- still wrapped under @from_key_id.
UPDATE secret_data_keys
   SET key_id = CAST(@to_key_id AS TEXT), wrapped = CAST(@wrapped AS TEXT),
       rewrapped_at = CAST(@rewrapped_at AS TEXT)
 WHERE id = @id AND key_id = CAST(@from_key_id AS TEXT);

-- name: InsertWorkspaceSecret :exec
-- One declaration, with no value yet.
INSERT INTO workspace_secrets (id, scope_kind, scope_id, scope_name, target_kind, name, confirmed, source,
                               source_id, reference, repository_policy, value_state, declared_by, declared_at,
                               updated_by, updated_at)
VALUES (@id, @scope_kind, @scope_id, @scope_name, @target_kind, @name, @confirmed, @source, @source_id,
        @reference, @repository_policy, 'unset', @declared_by, @declared_at, @declared_by, @declared_at);

-- name: ReadWorkspaceSecret :one
-- One declaration by its id, removed or not, without its value.
SELECT id, scope_kind, scope_id, scope_name, target_kind, name, confirmed, source, source_id, reference,
       repository_policy, version, data_key_id, value_state, stale_reason, value_at, declared_by, declared_at,
       updated_by, updated_at, removed_by, removed_at
  FROM workspace_secrets
 WHERE id = @id;

-- name: FindWorkspaceSecret :one
-- The standing declaration of one name at one scope. sql.ErrNoRows is none.
SELECT id
  FROM workspace_secrets
 WHERE scope_kind = @scope_kind AND scope_id = @scope_id AND target_kind = @target_kind AND name = @name
   AND removed_at = '';

-- name: ListWorkspaceSecrets :many
-- The standing declarations, by scope and name, without their values, bounded: what
-- `billet workspaces secrets ls` prints. An empty @scope_kind lists every scope.
SELECT id, scope_kind, scope_id, scope_name, target_kind, name, confirmed, source, source_id, reference,
       repository_policy, version, value_state, stale_reason, value_at, declared_by, declared_at, updated_by,
       updated_at
  FROM workspace_secrets
 WHERE removed_at = ''
   AND (CAST(@scope_kind AS TEXT) = '' OR (scope_kind = CAST(@scope_kind AS TEXT)
        AND scope_id = CAST(@scope_id AS TEXT)))
 ORDER BY scope_kind, scope_id, target_kind, name
 LIMIT CAST(@max_rows AS BIGINT);

-- name: SetWorkspaceSecretValue :execrows
-- Seals a new version of a standing declaration's value, once: the count says
-- whether it was still at @prior_version, so two writers cannot both seal the same
-- next version.
UPDATE workspace_secrets
   SET version = CAST(@version AS BIGINT), data_key_id = CAST(@data_key_id AS TEXT),
       sealed = CAST(@sealed AS TEXT), value_state = 'current', stale_reason = '',
       value_at = CAST(@value_at AS TEXT), updated_by = CAST(@updated_by AS TEXT),
       updated_at = CAST(@value_at AS TEXT)
 WHERE id = @id AND removed_at = '' AND version = CAST(@prior_version AS BIGINT);

-- name: RemoveWorkspaceSecret :execrows
-- Removes a declaration, once, and erases its sealed value from the ledger: removal
-- is an explicit act, never the absence of something it came from.
UPDATE workspace_secrets
   SET removed_at = CAST(@removed_at AS TEXT), removed_by = CAST(@removed_by AS TEXT), sealed = '',
       value_state = 'unset', updated_by = CAST(@removed_by AS TEXT), updated_at = CAST(@removed_at AS TEXT)
 WHERE id = @id AND removed_at = '';

-- name: SetWorkspaceSecretPolicy :execrows
-- Records an access change on a standing declaration.
UPDATE workspace_secrets
   SET repository_policy = CAST(@repository_policy AS TEXT), updated_by = CAST(@updated_by AS TEXT),
       updated_at = CAST(@updated_at AS TEXT)
 WHERE id = @id AND removed_at = '';

-- name: DeleteWorkspaceSecretRepositories :exec
-- Empties a declaration's repositories, before its new list is written.
DELETE FROM workspace_secret_repositories
 WHERE secret_id = @secret_id;

-- name: InsertWorkspaceSecretRepositories :exec
-- A declaration's repositories, in one statement for RecordJobDestinations' reason.
-- The caller packs them end to end (internal/alloc packSecretRepositories): each a
-- repository id zero-padded to 19 digits, then its owner/name space-padded to 140
-- characters, the longest GitHub names.
WITH RECURSIVE repos (rec, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 159), SUBSTR(CAST(@packed AS TEXT), 160)
    UNION ALL
    SELECT SUBSTR(rest, 1, 159), SUBSTR(rest, 160) FROM repos WHERE rest != ''
)
INSERT INTO workspace_secret_repositories (secret_id, repository_id, repository)
SELECT CAST(@secret_id AS TEXT), CAST(SUBSTR(rec, 1, 19) AS BIGINT), RTRIM(SUBSTR(rec, 20, 140))
  FROM repos
 WHERE rec != '';

-- name: ListWorkspaceSecretRepositories :many
-- A declaration's repositories.
SELECT repository_id, repository
  FROM workspace_secret_repositories
 WHERE secret_id = @secret_id
 ORDER BY repository_id;

-- name: ResolveWorkspaceSecrets :many
-- Every standing value a workspace receives, without its ciphertext: an owner's on a
-- repository its list names, the repository's own, and an organisation's on all its
-- repositories or on one its list names. A declaration with no value yet competes for
-- nothing; a value in any other state competes for its name, and the caller refuses
-- one that is not current or stale rather than letting a wider value stand in.
--
-- ONE STATEMENT, THE WORKSPACE INCLUDED: the workspace's eligibility (in one of the
-- states that are open, its owner's ids recorded) and its scopes are read from its own
-- row here, so no termination committed between two statements can make a result that
-- held at no instant, and a state billet does not know is not open. The data key is a
-- LEFT JOIN: a value whose data key is missing or another scope's still competes for
-- its name, so a broken narrower value is refused rather than replaced by a wider one.
-- Which one wins a name is the caller's (workspacesecret.ScopeKind.Narrower), and only
-- the winners' ciphertexts are read, by ReadSealedWorkspaceSecrets. sealed_padding is
-- the base64 padding, so the caller counts each value's exact length.
SELECT s.id, s.scope_kind, s.scope_id, s.target_kind, s.name, s.confirmed, s.version, s.data_key_id,
       CAST(LENGTH(s.sealed) AS BIGINT) AS sealed_length,
       CAST(LENGTH(s.sealed) - LENGTH(RTRIM(s.sealed, '=')) AS BIGINT) AS sealed_padding,
       s.value_state, s.stale_reason, s.value_at,
       COALESCE(d.key_id, '') AS key_id, COALESCE(d.wrapped, '') AS wrapped
  FROM workspaces w
  JOIN workspace_secrets s ON s.removed_at = '' AND s.value_state <> 'unset'
  LEFT JOIN secret_data_keys d ON d.id = s.data_key_id AND d.scope_kind = s.scope_kind AND d.scope_id = s.scope_id
 WHERE w.id = @workspace_id
   AND w.state IN ('creating', 'running', 'suspending', 'suspended', 'resuming', 'destroying', 'needs_recovery')
   AND w.owner_id > 0 AND w.organisation_id > 0 AND w.repository_id > 0
   AND ((s.scope_kind = 'owner'
         AND s.scope_id = CAST(w.organisation_id AS TEXT) || ':' || CAST(w.owner_id AS TEXT)
         AND EXISTS (SELECT 1 FROM workspace_secret_repositories r
                      WHERE r.secret_id = s.id AND r.repository_id = w.repository_id))
     OR (s.scope_kind = 'repository' AND s.scope_id = CAST(w.repository_id AS TEXT))
     OR (s.scope_kind = 'organisation' AND s.scope_id = CAST(w.organisation_id AS TEXT)
         AND (s.repository_policy = 'all'
              OR EXISTS (SELECT 1 FROM workspace_secret_repositories r
                          WHERE r.secret_id = s.id AND r.repository_id = w.repository_id))))
 ORDER BY s.target_kind, s.name, s.scope_kind;

-- name: ReadSealedWorkspaceSecrets :many
-- The ciphertexts of the values ResolveWorkspaceSecrets chose for one workspace, by
-- (id, version) records packed end to end (32 characters of id, then the version in
-- 20 digits), and only while that workspace is still open: a value changed or removed
-- since, or a workspace ended since, does not come back at all, so nothing larger than
-- what was chosen is ever read, and the caller reads a missing record as a resolution
-- to ask again. Each record is found by its offset, so the work is linear in their
-- number.
WITH RECURSIVE picks (n) AS (
    SELECT 0
    UNION ALL
    SELECT n + 1 FROM picks WHERE (n + 1) * 52 < LENGTH(CAST(@packed AS TEXT))
)
SELECT s.id, s.version, s.sealed
  FROM picks p
  JOIN workspace_secrets s ON s.id = SUBSTR(CAST(@packed AS TEXT), p.n * 52 + 1, 32)
   AND s.version = CAST(SUBSTR(CAST(@packed AS TEXT), p.n * 52 + 33, 20) AS BIGINT)
 WHERE s.removed_at = ''
   AND EXISTS (SELECT 1 FROM workspaces w
                WHERE w.id = @workspace_id
                  AND w.state IN ('creating', 'running', 'suspending', 'suspended', 'resuming', 'destroying',
                                  'needs_recovery'));

-- name: InsertWorkspaceSecretEvent :exec
-- One audit event, in the transaction of what it records. Names, never a value.
INSERT INTO workspace_secret_events (id, at, kind, scope_kind, scope_id, secret_id, target_kind, name, actor,
                                     workspace_id, compute_id, detail)
VALUES (@id, @at, @kind, @scope_kind, @scope_id, @secret_id, @target_kind, @name, @actor, @workspace_id,
        @compute_id, @detail);

-- name: ListWorkspaceSecretEvents :many
-- The audit record, newest first, bounded. An empty @scope_kind lists every scope.
SELECT id, at, kind, scope_kind, scope_id, secret_id, target_kind, name, actor, workspace_id, compute_id, detail
  FROM workspace_secret_events
 WHERE CAST(@scope_kind AS TEXT) = '' OR (scope_kind = CAST(@scope_kind AS TEXT)
       AND scope_id = CAST(@scope_id AS TEXT))
 ORDER BY at DESC, id DESC
 LIMIT CAST(@max_rows AS BIGINT);
