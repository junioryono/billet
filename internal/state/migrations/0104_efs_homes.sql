-- migration 104: EFS homes
--
-- AN OWNER'S UID AND THEIR ACCESS POINT (#1176). A deployment that keeps its workspace
-- owners' credential homes on EFS gives each owner one access point on its file system,
-- which forces every NFS request through it to a uid that owner alone holds. Isolation
-- between owners rests on that ownership (AWS documents an access point's root as no
-- hard boundary against a client holding a file handle from elsewhere), so the uid is
-- allocated here, in one transaction, and never shared and never freed.
--
-- efs_home_owners is an owner's uid, by the owner's numeric GitHub ids (never a login,
-- which can be renamed and taken), allocated once from server.workspaces.homes.efs's
-- range and kept for the owner whatever file system their home is later on. uid is
-- UNIQUE, so two owners can never be given one; and a row is never deleted, so a uid
-- once given is never given again. Organisation 0 and user 0, which GitHub never
-- assigns, is billet's own check access point (#1184), whose uid is allocated and
-- recorded the same way, so no change to the range can ever give it to an owner.
--
-- efs_home_access_points is the owner's access point on one file system: written only
-- once the control plane has read it back from EFS and proved it is exactly the owner's
-- home (its forced uid and gid, its root, 0700), so a row names an access point billet
-- proved and never one it merely asked for.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE efs_home_owners (
    org_id INTEGER NOT NULL CHECK (org_id >= 0),
    user_id INTEGER NOT NULL CHECK (user_id >= 0),
    uid INTEGER NOT NULL CHECK (uid > 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (org_id, user_id)
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX efs_home_owners_uid_idx ON efs_home_owners(uid)
-- +billet:end

-- +billet:statement
CREATE TABLE efs_home_access_points (
    file_system_id TEXT NOT NULL,
    org_id INTEGER NOT NULL CHECK (org_id >= 0),
    user_id INTEGER NOT NULL CHECK (user_id >= 0),
    access_point_id TEXT NOT NULL,
    access_point_arn TEXT NOT NULL,
    proved_at TEXT NOT NULL,
    PRIMARY KEY (file_system_id, org_id, user_id)
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX efs_home_access_points_id_idx ON efs_home_access_points(access_point_id)
-- +billet:end
