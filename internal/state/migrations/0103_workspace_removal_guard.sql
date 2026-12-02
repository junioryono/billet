-- migration 103: workspace_removal_guard
--
-- A REMOVAL ITS OWNER ASKED WITHOUT DISCARD IS CARRIED OUT ONLY ON A CLEAN CHECKOUT
-- (#1039, the review of #517 in #1062). The API reads what a workspace's checkout holds
-- before it records a removal, and refuses one that would lose work; but a write in the
-- guest between that read and the destroy would be lost all the same. So such a removal
-- is recorded as guarded: request_guarded is 1, and the controller carries it out only
-- by asking the node to stop the VMM once the guest, every write to its checkout held,
-- reports it saved. A removal with discard, an operator's and billet's own are not
-- guarded (0, the default, which every row from before this migration reads as).
-- request_guarded means something only beside request = 'destroy'.
--
-- removal_refusal is why the last guarded removal was refused when it was carried out,
-- a closed reason code (workspace.RemovalRefusal: unsaved, unread, not_running) and
-- NEVER WHAT THE GUEST SAID, which is its claim and is shown only when it is read. Empty
-- is none, and recording a removal empties it. It moves no epoch of its own.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN request_guarded INTEGER NOT NULL DEFAULT 0 CHECK (request_guarded IN (0,1))
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN removal_refusal TEXT NOT NULL DEFAULT ''
-- +billet:end
