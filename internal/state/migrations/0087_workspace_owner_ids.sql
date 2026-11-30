-- migration 87: workspace_owner_ids
--
-- WHO A WORKSPACE BELONGS TO, BY GITHUB'S IDS (#512). Migration 86 records a
-- workspace's owner and organisation as logins, which is how a request names them
-- and how a person reads them. A login can be renamed and then taken by someone
-- else, and every later proof that the owner may still write to the repository (a
-- fork, each renewal of the repository token) would then ask about the login's new
-- holder. So the create resolves both logins to GitHub's ids once, proves the owner
-- may write by id, and records the ids here; every later proof is by these.
--
-- owner_id is the owner's user id and organisation_id the repository owner's account
-- id. Zero is not recorded, which only a row from before this reads as, and a proof
-- refuses it: nothing is minted for a workspace whose owner billet cannot name by id.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN owner_id INTEGER NOT NULL DEFAULT 0 CHECK (owner_id >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN organisation_id INTEGER NOT NULL DEFAULT 0 CHECK (organisation_id >= 0)
-- +billet:end
