-- migration 106: workspace_clone
--
-- A NEW WORKSPACE'S CHECKOUT IS A CLONE OF ITS REPOSITORY (#1150). A create names the
-- ref its owner asked for (ref, empty for the repository's default branch), which the
-- workspace's first VMM carries to its guest, and the guest clones the repository into
-- the checkout before anything of the owner's runs. What became of that clone is the
-- guest's word, read back by the controller and recorded here, so the owner and an
-- operator can see a refused clone rather than find an empty checkout.
--
-- clone_state is '' (no clone asked: a fork, which copies its source's checkout, or a
-- row from before this migration), 'pending' (asked, and not yet said to have ended, or
-- the guest could not be asked), 'cloned' or 'refused'; clone_refusal is a refused
-- clone's closed reason code (workspace.CloneRefusal) and NEVER ANYTHING GIT OR THE
-- GUEST WROTE. Both are observations: written only when they change, and they move no
-- epoch, so they never fence a decision a controller read the row for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN ref TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN clone_state TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN clone_refusal TEXT NOT NULL DEFAULT ''
-- +billet:end
