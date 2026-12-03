-- migration 115: golden_application
--
-- A GOLDEN BUILT FROM ITS APPLICATION'S OWN STACK RECORDS WHAT IT WAS BUILT FROM (#518).
-- A repository declares its golden in .billet/golden.yaml: its Docker Compose files and
-- project, each service classed warm or checkout with its health check, its warm-up,
-- its start and its network. The control plane reads that file through the workspaces
-- App at a commit it pins when the build is asked for, holds it to goldenspec's rules,
-- and records it here, so the build's guest is handed exactly what was admitted and
-- every workspace started from the golden starts its checkout services as it said.
--
-- application is the declaration's canonical encoding (goldenspec.Spec.Encode), empty
-- for a golden that declares no application: one from before this migration, a
-- repository without the file, or a browser golden. application_commit is the commit
-- the file was read at, which the build clones, and application_digest the file's own
-- digest as read (goldenspec.FileDigest), which the guest compares with the file it
-- clones. All three are written once, when the golden is recorded, and never changed.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN application TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN application_commit TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN application_digest TEXT NOT NULL DEFAULT ''
-- +billet:end
