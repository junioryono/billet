-- migration 110: EFS home probes
--
-- EACH NODE'S LAST PROOF THAT ITS TUNNEL REACHES THE EFS HOMES (#1184). The controller
-- asks every node that attaches EFS homes to probe each mount target of the deployment's
-- file system through its own tunnel, under billet's check access point's mount-only
-- credential, and records what the node answered here, so `billet check`, which opens no
-- wire, can say which nodes reach the homes and which do not.
--
-- ONE ROW A NODE, its whole answer in it: the node process that answered (its
-- incarnation), the file system it was asked of, when the answer came, and each mount
-- target's outcome, packed by alloc in one column, so a probe is one statement and a node's
-- answer is never half written. A newer answer replaces it, and only the process the node
-- presents now may write one. A node never asked, never answering, or registered again
-- since, has no row, an old one or one of another process, which `billet check` reads as
-- could-not-tell, never as reached.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE efs_home_probes (
    node TEXT NOT NULL PRIMARY KEY,
    incarnation TEXT NOT NULL,
    file_system_id TEXT NOT NULL,
    outcomes TEXT NOT NULL,
    probed_at TEXT NOT NULL
) STRICT
-- +billet:end
