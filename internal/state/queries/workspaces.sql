-- Workspaces, their compute leases, generations and views (migration 86, ADR-017).
--
-- Every state change is fenced on the row's epoch and bumps it, so a writer that
-- read an older row is refused rather than overwriting a decision it never saw;
-- internal/alloc reads the rows changed and answers ErrFenced on zero.

-- name: InsertWorkspace :exec
INSERT INTO workspaces
   (id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
    epoch, current_compute, forked_from, fork_view, branch, created_by, created_at, updated_at,
    owner_id, organisation_id, repository_id, network, ref, clone_state, conversation,
    conversation_resumed, resume_home)
VALUES (@id, @owner, @organisation, @repository, @name, @golden_id, @volume, @volume_holder,
        @state, 0, @current_compute, @forked_from, @fork_view, @branch, @created_by,
        @created_at, @updated_at, @owner_id, @organisation_id, @repository_id, @network, @ref,
        @clone_state, @conversation, @conversation_resumed, @resume_home);

-- name: ReadWorkspace :one
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal
  FROM workspaces WHERE id = @id;

-- name: ListWorkspaces :many
-- Every workspace, newest first, bounded: the open ones always, and the ended
-- ones only when asked.
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal
  FROM workspaces
 WHERE (CAST(@include_ended AS BIGINT) = 1 OR state NOT IN ('destroyed', 'failed'))
 ORDER BY created_at DESC, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListWorkspacesOfOwner :many
-- One person's workspaces by GitHub's id for them, newest first, bounded: what the
-- edge shows its owner (#517). A row from before the ids were recorded (migration
-- 88) has owner_id 0, which no person's id is, so it is the operator's alone.
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal
  FROM workspaces
 WHERE owner_id = @owner_id AND owner_id > 0
   AND (CAST(@include_ended AS BIGINT) = 1 OR state NOT IN ('destroyed', 'failed'))
 ORDER BY created_at DESC, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListOpenWorkspaces :many
-- Every open workspace, oldest first, unbounded: the controller's whole work set, which
-- no listing's bound may define.
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal
  FROM workspaces
 WHERE state NOT IN ('destroyed', 'failed')
 ORDER BY created_at, id;

-- name: CountOpenWorkspacesOfOwner :one
-- By the owner's and the organisation's ids, which the create proved: a login is
-- spelled as the request spelled it, and two spellings of one user are one owner. A
-- row from before the ids were recorded (migration 88) is counted by its logins,
-- folded as GitHub folds them, so an owner at the cap is not given another by an
-- upgrade or by spelling a login otherwise.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspaces
 WHERE state NOT IN ('destroyed', 'failed')
   AND ((organisation_id = @organisation_id AND owner_id = @owner_id)
     OR (owner_id = 0 AND LOWER(organisation) = LOWER(@organisation) AND LOWER(owner) = LOWER(@owner)));

-- name: SetWorkspaceState :execrows
-- Move a workspace, fenced on the epoch it was read at. The request is cleared or
-- kept by the caller, never by this statement's own judgement.
UPDATE workspaces
   SET state = @state, current_compute = @current_compute, volume_holder = @volume_holder,
       request = @request, recovery = @recovery, fork_view = @fork_view,
       updated_at = @updated_at, destroyed_at = @destroyed_at, epoch = epoch + 1
 WHERE id = @id AND epoch = @epoch;

-- name: SetWorkspaceTokenRefusal :execrows
-- Why a running workspace has no repository token (#1001), a closed reason code, or
-- empty once one is delivered. An observation, as an activity is: it moves no epoch,
-- so it never fences a decision a controller read the row for, and it is written only
-- when it changes.
UPDATE workspaces SET token_refusal = @token_refusal
 WHERE id = @id AND token_refusal <> @token_refusal;

-- name: SetWorkspaceSecretsRefusal :execrows
-- Why a running workspace holds none of its secrets (#1008), a closed reason code, or
-- empty once a set is applied. An observation, as the token's refusal is: it moves no
-- epoch, and it is written only when it changes.
UPDATE workspaces SET secrets_refusal = @secrets_refusal
 WHERE id = @id AND secrets_refusal <> @secrets_refusal;

-- name: SetWorkspaceHomePersistRefusal :execrows
-- Why a workspace's home persists none of its directories (#1339), a closed reason code,
-- or empty, no refusal recorded, never a link. An observation, as the secrets' refusal is:
-- it moves no epoch, and it is written only when it changes.
UPDATE workspaces SET home_persist_refusal = @home_persist_refusal
 WHERE id = @id AND home_persist_refusal <> @home_persist_refusal;

-- name: SetWorkspaceClone :execrows
-- What became of a workspace's clone (#1150): its state and a refusal's closed reason
-- code, as its guest said or its host showed. An observation, as a refusal is: it moves
-- no epoch, it is written only when it changes, and only over a clone still pending, so
-- an outcome once recorded is never rewritten by a later, staler answer.
UPDATE workspaces SET clone_state = @clone_state, clone_refusal = @clone_refusal
 WHERE id = @id AND clone_state = 'pending'
   AND (clone_state <> @clone_state OR clone_refusal <> @clone_refusal);

-- name: SetWorkspaceCheckoutBranch :execrows
-- The branch a workspace's guest said its checkout is on (#1037), or empty for none
-- claimed: THE GUEST'S CLAIM, which the caller held to the ref grammar. An observation,
-- as a refusal is: it moves no epoch, and it is written only when it changes.
UPDATE workspaces SET checkout_branch = @checkout_branch
 WHERE id = @id AND checkout_branch <> @checkout_branch;

-- name: SetWorkspaceConversationHome :execrows
-- A launch or fork of the workspace its node accepted carried its owner's home of a
-- backend beside its conversation (#1037), so its agent kept the conversation there. Set
-- once, never cleared or moved, and it moves no epoch.
UPDATE workspaces SET conversation_home = @conversation_home WHERE id = @id AND conversation_home = '';

-- name: ListOpenWorkspacesOfConversation :many
-- One person's open workspaces on a conversation, by the partial index migration 109
-- made: the ones that may still have an agent on it (#1037).
SELECT id, name, state FROM workspaces
 WHERE owner_id = @owner_id AND conversation = @conversation AND conversation <> ''
   AND state NOT IN ('destroyed', 'failed');

-- name: ListWorkspacesOfConversation :many
-- The newest of one person's workspaces that were started on a conversation, by GitHub's
-- id for them (#1037), or, with kept_only, the newest that proved it kept the
-- conversation in their home: whatever number of workspaces came before or after it.
-- Nobody's id is 0, so a row from before the ids were recorded is nobody's.
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal
  FROM workspaces
 WHERE owner_id = @owner_id AND owner_id > 0 AND conversation = @conversation AND conversation <> ''
   AND (CAST(@kept_only AS BIGINT) = 0 OR conversation_home <> '')
 ORDER BY created_at DESC, id
 LIMIT 1;

-- name: RequestWorkspace :execrows
-- Record an explicit request that names a workspace. Only an open workspace with no
-- other request outstanding takes one; the same request again is the same act. Whether
-- a destroy is guarded (#1039) is written with it, and a removal's last refusal is
-- forgotten when a removal is recorded again.
UPDATE workspaces
   SET request = @request, requested_by = @requested_by, requested_at = @requested_at,
       request_guarded = @request_guarded,
       removal_refusal = CASE WHEN @request = 'destroy' THEN '' ELSE removal_refusal END,
       updated_at = @requested_at, epoch = epoch + 1
 WHERE id = @id AND state NOT IN ('destroyed', 'failed')
   AND (request = '' OR request = @request);

-- name: SetWorkspaceRemovalRefusal :execrows
-- Why a guarded removal was refused when it was carried out (#1039), a closed reason
-- code. Written in the transaction that clears the request, whose own write moves the
-- epoch.
UPDATE workspaces SET removal_refusal = @removal_refusal
 WHERE id = @id AND removal_refusal <> @removal_refusal;

-- name: RecordWorkspaceActivity :execrows
-- When a workspace was last seen doing something. An observation, which decides no
-- transition, so it does not move the epoch.
UPDATE workspaces SET last_activity_at = @at
 WHERE id = @id AND state = 'running' AND last_activity_at < @at;

-- name: MarkWorkspaceIdleWarned :execrows
UPDATE workspaces SET idle_warned_at = @at
 WHERE id = @id AND idle_warned_at = '' AND state = 'running';

-- name: ClearWorkspaceIdleWarning :exec
-- Activity after a warning makes the next idle spell warn again.
UPDATE workspaces SET idle_warned_at = ''
 WHERE id = @id AND idle_warned_at != '' AND last_activity_at > idle_warned_at;

-- name: ListIdleWorkspaces :many
-- The running workspaces nothing has been seen to use since cutoff, and not yet
-- warned. A workspace never seen at all counts from when it was created.
SELECT id, owner, organisation, repository, name, last_activity_at, created_at
  FROM workspaces
 WHERE state = 'running' AND idle_warned_at = ''
   AND CASE WHEN last_activity_at = '' THEN created_at ELSE last_activity_at END < @cutoff
 ORDER BY id
 LIMIT 256;

-- name: InsertWorkspaceCompute :exec
INSERT INTO workspace_computes
   (id, kind, workspace_id, golden_id, generation_id, node, site, provider, store_id,
    vcpu, memory, phase, epoch, created_at)
VALUES (@id, @kind, @workspace_id, @golden_id, @generation_id, @node, @site, @provider,
        @store_id, @vcpu, @memory, @phase, 0, @created_at);

-- name: ReadWorkspaceCompute :one
SELECT id, kind, workspace_id, golden_id, generation_id, node, site, provider, store_id,
       vcpu, memory, phase, epoch, holder_incarnation, created_at, launched_at, stopping_at,
       gone_at, gone_proof, operator, detail
  FROM workspace_computes WHERE id = @id;

-- name: SetWorkspaceComputePhase :execrows
-- Move a compute lease, fenced on its epoch. Its charge ends exactly when phase
-- becomes gone or refused, which internal/alloc writes only with a proof.
UPDATE workspace_computes
   SET phase = @phase, holder_incarnation = @holder_incarnation, launched_at = @launched_at,
       stopping_at = @stopping_at, gone_at = @gone_at, gone_proof = @gone_proof,
       operator = @operator, detail = @detail, epoch = epoch + 1
 WHERE id = @id AND epoch = @epoch;

-- name: ListOpenWorkspaceComputes :many
-- Every compute lease still charged, oldest first.
SELECT id, kind, workspace_id, golden_id, generation_id, node, site, provider, store_id,
       vcpu, memory, phase, epoch, holder_incarnation, created_at, launched_at, stopping_at,
       gone_at, gone_proof, operator, detail
  FROM workspace_computes
 WHERE phase NOT IN ('gone', 'refused')
 ORDER BY created_at, id;

-- name: ListOpenWorkspaceComputeIDsOn :many
-- The compute leases still charged to one host, which its node must never sweep as
-- orphans or adopt as jobs.
SELECT id, kind, phase FROM workspace_computes
 WHERE node = @node AND phase NOT IN ('gone', 'refused')
 ORDER BY id;

-- name: ListWorkspaceComputesOf :many
-- Every compute lease a workspace has had, oldest first.
SELECT id, kind, workspace_id, golden_id, generation_id, node, site, provider, store_id,
       vcpu, memory, phase, epoch, holder_incarnation, created_at, launched_at, stopping_at,
       gone_at, gone_proof, operator, detail
  FROM workspace_computes
 WHERE workspace_id = @workspace_id
 ORDER BY created_at, id;

-- name: CountChargedComputesOfWorkspace :one
SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_computes
 WHERE workspace_id = @workspace_id AND phase NOT IN ('gone', 'refused');

-- name: InsertWorkspaceGeneration :exec
INSERT INTO workspace_generations (id, workspace_id, source_compute, node, store_id, state, created_at)
VALUES (@id, @workspace_id, @source_compute, @node, @store_id, 'writing', @created_at);

-- name: ReadWorkspaceGeneration :one
SELECT id, workspace_id, source_compute, node, store_id, fingerprint, record_digest,
       state_digest, memory_digest, system_snap, volume_snap, state, claimed_by, created_at,
       completed_at, claimed_at, detail
  FROM workspace_generations WHERE id = @id;

-- name: ListWorkspaceGenerations :many
SELECT id, workspace_id, source_compute, node, store_id, fingerprint, record_digest,
       state_digest, memory_digest, system_snap, volume_snap, state, claimed_by, created_at,
       completed_at, claimed_at, detail
  FROM workspace_generations
 WHERE workspace_id = @workspace_id
 ORDER BY created_at, id;

-- name: CompleteWorkspaceGeneration :execrows
-- A generation durably written, with what the suspend captured. Only from writing.
UPDATE workspace_generations
   SET fingerprint = @fingerprint, record_digest = @record_digest, state_digest = @state_digest,
       memory_digest = @memory_digest, system_snap = @system_snap, volume_snap = @volume_snap,
       state = 'complete', completed_at = @completed_at
 WHERE id = @id AND state = 'writing';

-- name: SetWorkspaceGenerationState :execrows
-- Move a generation from exactly the state it was read in.
UPDATE workspace_generations SET state = @to_state, detail = @detail
 WHERE id = @id AND state = @from_state;

-- name: ClaimWorkspaceGeneration :execrows
-- Take a generation for one resume, from eligible only. A claim is never undone,
-- and the unique index allows one per workspace, so a generation runs at most once.
UPDATE workspace_generations
   SET state = 'claimed', claimed_by = @claimed_by, claimed_at = @claimed_at
 WHERE id = @id AND state = 'eligible';

-- name: InvalidateWorkspaceGenerations :execrows
-- Make every generation of a workspace that could still be loaded unloadable: the
-- fence a fallback writes before it moves the volume.
UPDATE workspace_generations SET state = 'invalid', detail = @detail
 WHERE workspace_id = @workspace_id AND state IN ('writing', 'complete', 'eligible');

-- name: InsertWorkspaceView :exec
INSERT INTO workspace_views (id, workspace_id, compute_id, node, store_id, for_workspace, state, created_at)
VALUES (@id, @workspace_id, @compute_id, @node, @store_id, @for_workspace, 'taking', @created_at);

-- name: ReadWorkspaceView :one
SELECT id, workspace_id, compute_id, node, store_id, snap, for_workspace, state, created_at, released_at
  FROM workspace_views WHERE id = @id;

-- name: SetWorkspaceViewState :execrows
UPDATE workspace_views SET state = @to_state, snap = @snap, released_at = @released_at
 WHERE id = @id AND state = @from_state;

-- name: ListOpenWorkspaceViews :many
SELECT id, workspace_id, compute_id, node, store_id, snap, for_workspace, state, created_at, released_at
  FROM workspace_views
 WHERE state IN ('taking', 'ready')
 ORDER BY created_at, id;

-- name: ListWorkspaceNodes :many
-- The hosts a workspace or a golden build may be placed on: in contact, taking
-- work, and saying what they can do with workspaces.
SELECT name, provider, site, total_vcpu, total_memory, wire_version, architectures,
       runs_workspaces, builds_goldens, golden_store, suspends_workspaces, runs_browsers,
       forks_workspaces, own_address
  FROM nodes
 WHERE live = 1 AND drained = 0
 ORDER BY name;

-- name: RecordNodeWorkspaceCapability :exec
-- What a registration said it can do with workspaces, written in the registration's
-- own transaction, so a re-registration that says less is held to it at once.
UPDATE nodes
   SET runs_workspaces = @runs_workspaces, builds_goldens = @builds_goldens,
       golden_store = @golden_store, suspends_workspaces = @suspends_workspaces,
       forks_workspaces = @forks_workspaces, own_address = @own_address
 WHERE name = @name;

-- name: UpsertNodeFingerprint :exec
INSERT INTO node_fingerprints (node, image, fingerprint, node_epoch, observed_at)
VALUES (@node, @image, @fingerprint, @node_epoch, @observed_at)
ON CONFLICT (node, image) DO UPDATE SET
   fingerprint = excluded.fingerprint, node_epoch = excluded.node_epoch,
   observed_at = excluded.observed_at;

-- name: ListNodeFingerprintsFor :many
-- Every host's fingerprint for one image, as of the registration it was asked under.
-- A fingerprint from an earlier registration says nothing about the host now.
SELECT f.node, f.fingerprint
  FROM node_fingerprints f JOIN nodes n ON n.name = f.node AND n.epoch = f.node_epoch
 WHERE f.image = @image
 ORDER BY f.node;

-- name: ReadNodeDecommissionedAt :one
-- When an operator took one host out of the fleet, or '' while it is a member: the
-- one case an operator may assert a workspace compute there is gone.
SELECT decommissioned_at FROM nodes WHERE name = @name;

-- name: RecordWorkspaceDispatch :exec
-- That a start of a workspace's VMM was handed to a host, recorded once and never
-- cleared (migration 96): only its absence proves no checkout was ever claimed. A start
-- is handed over only at the store's wire, so it is store-checked; an earlier row,
-- unchecked, is kept.
INSERT INTO workspace_dispatches (workspace_id, first_at, store_checked)
VALUES (@workspace_id, @first_at, 1)
ON CONFLICT (workspace_id) DO NOTHING;

-- name: ReadWorkspaceDispatch :one
-- Whether a start of a workspace's VMM was ever handed to a host, and whether every
-- one was store-checked.
SELECT first_at, store_checked FROM workspace_dispatches WHERE workspace_id = @workspace_id;

-- name: InsertWorkspaceDestroyProof :exec
-- The proof a workspace's destroy was settled on, written in the transaction that ends
-- it.
INSERT INTO workspace_destroy_proofs (workspace_id, proof, lost_store, recorded_at)
VALUES (@workspace_id, @proof, @lost_store, @recorded_at);

-- name: ReadWorkspaceDestroyProof :one
-- What a destroyed workspace's storage was settled on.
SELECT proof, lost_store, recorded_at FROM workspace_destroy_proofs WHERE workspace_id = @workspace_id;

-- name: ListWorkspaceComputeStores :many
-- Every store a workspace's VMMs were placed on.
SELECT DISTINCT store_id FROM workspace_computes
 WHERE workspace_id = @workspace_id AND store_id <> ''
 ORDER BY store_id;

-- name: InsertLostWorkspaceStore :exec
-- An operator's acknowledgement that a store is gone for good.
INSERT INTO lost_workspace_stores (id, store_id, reason, acknowledged_by, acknowledged_at)
VALUES (@id, @store_id, @reason, @acknowledged_by, @acknowledged_at);

-- name: ReadOpenLostWorkspaceStore :one
-- A store's acknowledgement no registration has ended since.
SELECT id, store_id, reason, acknowledged_by, acknowledged_at FROM lost_workspace_stores
 WHERE store_id = @store_id AND ended_at = '';

-- name: EndLostWorkspaceStores :execrows
-- A registration naming a store ends its open acknowledgement, in the registration's own
-- transaction.
UPDATE lost_workspace_stores SET ended_at = @ended_at, ended_by = @ended_by
 WHERE store_id = @store_id AND ended_at = '';

-- name: CountStoreMembers :one
-- How many hosts not decommissioned, live or not, drained or not, are on a store: one
-- that says so, or one a workspace's VMM was ever placed on there that now says no store
-- at all (a failed probe of its store registers none). One that says another store
-- left this one.
SELECT CAST(COUNT(*) AS BIGINT) FROM nodes n
 WHERE n.decommissioned_at = ''
   AND (n.golden_store = @store_id
        OR (n.golden_store = ''
            AND EXISTS (SELECT 1 FROM workspace_computes c WHERE c.node = n.name AND c.store_id = @store_id)));

-- name: ListStoreHosts :many
-- The hosts in contact that say they are on a store, drained or not: any of them can
-- discard a checkout in it once every VMM that held it is proved gone.
SELECT name, wire_version FROM nodes
 WHERE live = 1 AND decommissioned_at = '' AND golden_store = @store_id
 ORDER BY name;

-- name: SetWorkspaceHomeUnsettled :execrows
-- Why the last stop of a VMM of a workspace did not settle its owner's home (#1316), or
-- empty when it did: what its node answered, in the closed set the caller held it to. An
-- observation: it moves no epoch.
UPDATE workspaces SET home_unsettled = @home_unsettled
WHERE id = @id AND home_unsettled <> @home_unsettled;
