-- migration 97: workspace_token_refusal
--
-- WHY A RUNNING WORKSPACE HAS NO REPOSITORY TOKEN (#1001). A workspace's token is
-- minted through its target's workspaces App only once GitHub says, by the owner's
-- ids, that the owner may still write; when GitHub says they may not, the workspace
-- starts, or runs on, with no token, and its owner's push fails. token_refusal says
-- why, so the owner and an operator can see it rather than guess.
--
-- It holds a closed reason code (workspace.TokenRefusal: no_write_access,
-- not_covered, outside_target, ids_unrecorded) and NEVER A TOKEN: the ledger keeps
-- nobody's GitHub token, and the tokens themselves live in the controller's memory.
-- Empty is no refusal: a token was delivered, none was asked yet, or a row from
-- before this migration. It is written only when it changes, and moves no epoch.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN token_refusal TEXT NOT NULL DEFAULT ''
-- +billet:end
