-- migration 108: workspace_conversation
--
-- A WORKSPACE'S AGENT IS STARTED ON A CONVERSATION BILLET CHOSE (#1037). Every create
-- records a conversation: a lower-case UUID billet made, which the workspace's agent
-- begins under that id, or, for `billet ws new --resume`, the id of a conversation one of
-- its owner's removed workspaces held, which the agent resumes (conversation_resumed). It
-- is what billet asked the agent to do, never a proof the agent did it: the conversation
-- itself is in the owner's home, which billet never reads. A row from before this
-- migration holds none ('').
--
-- checkout_branch is the branch the workspace's guest last said its checkout was on, read
-- when its removal asks what the checkout holds: THE GUEST'S CLAIM, held to the ref
-- grammar, shown labelled as the guest's, and used only as the default ref of a create
-- that resumes the workspace's conversation, which its owner may override. Empty is no
-- branch claimed (detached, never read, or a read that failed).
--
-- conversation_home is the owner's home that a launch or fork of the workspace, accepted
-- by its node, carried beside the conversation, so its agent kept the conversation there
-- rather than on the workspace's own disk: `cephfs`, or `efs:<region>/<file system>`.
-- PERMISSION FROM PROOF for a later create to resume it, and only while the deployment's
-- homes are that home still. Empty is never proved. resume_home is the home a create that
-- resumes a conversation needs, the one its source proved: its start goes ahead only
-- while the deployment gives that home, whenever it comes.
--
-- ONE OPEN WORKSPACE OF AN OWNER HOLDS A CONVERSATION. Two live agents on one
-- conversation in one home would write one transcript from two places, so an open row
-- (anything but destroyed or failed, the two states whose every compute is proved gone)
-- holds its conversation against every other of its owner's: the index refuses the
-- second, however two creates race. Keyed by the owner's GitHub id, so nobody can hold
-- another person's conversation from them by naming its id. A second, plain index finds
-- every workspace of an owner's that held a conversation, open or not.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN conversation TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN conversation_resumed INTEGER NOT NULL DEFAULT 0 CHECK (conversation_resumed IN (0,1))
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN checkout_branch TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN conversation_home TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN resume_home TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
CREATE INDEX workspaces_conversation_idx ON workspaces(owner_id, conversation)
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspaces_open_conversation_idx ON workspaces(owner_id, conversation) WHERE conversation <> '' AND state NOT IN ('destroyed', 'failed')
-- +billet:end
