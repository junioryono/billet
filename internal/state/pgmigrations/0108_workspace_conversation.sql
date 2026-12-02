-- migration 108: workspace_conversation
--
-- The twin of internal/state/migrations/0108_workspace_conversation.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN conversation text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN conversation_resumed bigint NOT NULL DEFAULT 0 CHECK (conversation_resumed IN (0,1));
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN checkout_branch text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN conversation_home text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN resume_home text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
CREATE INDEX workspaces_conversation_idx ON workspaces(owner_id, conversation);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspaces_open_conversation_idx ON workspaces(owner_id, conversation) WHERE conversation <> '' AND state NOT IN ('destroyed', 'failed');
-- +billet:end
