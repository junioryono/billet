-- migration 113: workspace home unsettled
--
-- WHAT A WORKSPACE'S OWNER'S HOME HOLDS OF ITS GUEST'S LAST WRITES, WHEN THAT IS
-- COULD-NOT-TELL (#1316). A workspace's VMM is stopped with no warning its guest sees, and
-- a CephFS home kept nothing of a coding agent's transcript once its VMM was killed
-- (measured 2026-12-03: 367511 bytes in the guest, 0 in the home). So before a stop, the
-- node asks the guest to end its agent and write the home back, and answers what became of
-- it. home_unsettled is why the last stop of a VMM of this workspace was not settled (one
-- of a closed set: agent, sync, no_agent, unanswered, too_old), and empty when it was, or
-- when nothing was asked. A resume of the conversation this workspace held is refused
-- while it is set, unless its owner accepts what may be missing. A workspace whose
-- conversation is kept in a home and that has no VMM that may run when this applies (no
-- compute launching, running or stopping: destroyed, failed, suspended, needing recovery,
-- destroying past its stop, or a resume only placed) had its last VMM stopped by a billet
-- that settled nothing, so it is too old; one whose VMM may still run is settled at its next
-- stop, which a proved settle clears. A resume whose launch answer was lost has its
-- resume_home and no conversation_home, its start never proved kept there: one with a VMM
-- since proved gone, one whose launch was asked (launched_at), is too old as well; one whose
-- start was refused, or never asked, is not.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN home_unsettled text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
UPDATE workspaces SET home_unsettled = 'too_old' WHERE (conversation_home <> '' OR (resume_home <> '' AND EXISTS (SELECT 1 FROM workspace_computes g WHERE g.workspace_id = workspaces.id AND g.phase = 'gone' AND g.launched_at <> ''))) AND NOT EXISTS (SELECT 1 FROM workspace_computes c WHERE c.workspace_id = workspaces.id AND c.phase IN ('launching', 'running', 'stopping'));
-- +billet:end
