-- migration 109: node upgrade claims
--
-- A HOST'S UPGRADE CLAIM, AS ITS NODE REPORTS IT (#1256). A host-upgrade transaction
-- whose rollback could not be proved keeps its claim under the host's upgrade root,
-- and the host refuses every later upgrade until a person resumes the transaction
-- there; only the host can see that. Its node reports what claims the root
-- (internal/upgradeclaim's words, as JSON), and a rollout shows it with the command
-- that clears it and refuses a retry the host would refuse.
--
-- upgrade_claim_epoch is the registration epoch the report was made under. A report
-- is written only while its epoch is the row's own, and a reader takes a claim whose
-- epoch is not the row's as not reported: a node that registered again has said
-- nothing about the claim until it reports, so a report a process before it made
-- refuses nothing. Empty and zero, the defaults, are a claim nobody reported, which
-- refuses nothing either.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN upgrade_claim TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN upgrade_claim_epoch INTEGER NOT NULL DEFAULT 0 CHECK (upgrade_claim_epoch >= 0)
-- +billet:end
