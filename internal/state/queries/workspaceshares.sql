-- Workspace shares (migration 117, #1322): who a workspace is shared with and at what
-- role, and the audit record of each grant, change and revocation. A share grants
-- nothing on its own; the control plane proves its grantee again at every use.

-- name: ListWorkspaceShares :many
-- One workspace's shares, the writers share first, then by when they were granted.
SELECT workspace_id, grant_id, grantee_kind, grantee_id, grantee_login, role, granted_by_id, granted_by, granted_at,
       updated_at
  FROM workspace_shares
 WHERE workspace_id = @workspace_id
 ORDER BY grantee_kind DESC, granted_at, grantee_id;

-- name: ListSharesOfOpenWorkspaces :many
-- Every open workspace's shares, unbounded as the open workspaces are: what the edge's
-- bindings are held to.
SELECT s.workspace_id, s.grant_id, s.grantee_kind, s.grantee_id, s.grantee_login, s.role, s.granted_by_id, s.granted_by,
       s.granted_at, s.updated_at
  FROM workspace_shares s
  JOIN workspaces w ON w.id = s.workspace_id
 WHERE w.state NOT IN ('destroyed', 'failed')
 ORDER BY s.workspace_id, s.grantee_kind DESC, s.grantee_id;

-- name: ListWorkspacesSharedWith :many
-- The workspaces shared with one person by GitHub's id for them, newest first,
-- bounded: the open ones, and the ended ones when asked. The writers share names
-- nobody, so it lists nothing here.
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal
  FROM workspaces
 WHERE id IN (SELECT workspace_id FROM workspace_shares
               WHERE grantee_kind = 'person' AND grantee_id = @grantee_id AND grantee_id > 0)
   AND owner_id > 0 AND owner_id <> @grantee_id
   AND (CAST(@include_ended AS BIGINT) = 1 OR state NOT IN ('destroyed', 'failed'))
 ORDER BY created_at DESC, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ReadWorkspaceShare :one
-- One share of a workspace by whom it names. sql.ErrNoRows is none.
SELECT workspace_id, grant_id, grantee_kind, grantee_id, grantee_login, role, granted_by_id, granted_by, granted_at,
       updated_at
  FROM workspace_shares
 WHERE workspace_id = @workspace_id AND grantee_kind = @grantee_kind AND grantee_id = @grantee_id;

-- name: CountWorkspaceShares :one
-- How many shares one workspace holds, the writers share included.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_shares WHERE workspace_id = @workspace_id;

-- name: InsertWorkspaceShare :exec
-- A share made.
INSERT INTO workspace_shares (workspace_id, grant_id, grantee_kind, grantee_id, grantee_login, role,
                              granted_by_id, granted_by, granted_at, updated_at)
VALUES (@workspace_id, @grant_id, @grantee_kind, @grantee_id, @grantee_login, @role, @granted_by_id, @granted_by,
        @granted_at, @granted_at);

-- name: SetWorkspaceShareRole :execrows
-- A share's role changed, and the login it is shown by refreshed.
UPDATE workspace_shares
   SET role = @role, grantee_login = @grantee_login, updated_at = @updated_at
 WHERE workspace_id = @workspace_id AND grantee_kind = @grantee_kind AND grantee_id = @grantee_id;

-- name: DeleteWorkspaceShare :execrows
-- A share revoked.
DELETE FROM workspace_shares
 WHERE workspace_id = @workspace_id AND grantee_kind = @grantee_kind AND grantee_id = @grantee_id;

-- name: InsertWorkspaceShareEvent :exec
-- One audit event: a grant, a change of role or a revocation, and who made it.
INSERT INTO workspace_share_events (id, at, workspace_id, kind, grantee_kind, grantee_id, grantee_login, role,
                                    actor_id, actor)
VALUES (@id, @at, @workspace_id, @kind, @grantee_kind, @grantee_id, @grantee_login, @role, @actor_id, @actor);

-- name: ListWorkspaceShareEvents :many
-- One workspace's audit events, newest first, bounded.
SELECT id, at, workspace_id, kind, grantee_kind, grantee_id, grantee_login, role, actor_id, actor
  FROM workspace_share_events
 WHERE workspace_id = @workspace_id
 ORDER BY at DESC, id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: GitHubPersonKnown :one
-- Whether this control plane has known a GitHub person, by GitHub's id: a GitHub
-- sign-in's session or a token they approved, standing or ended and not yet forgotten,
-- or an issuer's subject linked to them. subject_id is the id as its decimal text.
SELECT EXISTS(SELECT 1 FROM edge_sessions es WHERE es.kind = 'github' AND es.subject_id = @subject_id
              UNION ALL
              SELECT 1 FROM edge_tokens et WHERE et.subject_id = @subject_id
              UNION ALL
              SELECT 1 FROM edge_github_links gl WHERE gl.github_id = @github_id);
