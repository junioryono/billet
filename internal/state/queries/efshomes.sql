-- EFS homes (migration 103, #1176): an owner's uid, allocated once and never freed, and
-- the access point on one file system the control plane proved is that owner's home.

-- name: ReadEFSHomeOwner :one
-- An owner's uid. sql.ErrNoRows is an owner given none yet.
SELECT uid
  FROM efs_home_owners
 WHERE org_id = @org_id AND user_id = @user_id;

-- name: ListEFSHomeUIDsInRange :many
-- Every uid given in a range, lowest first: a new owner's is the lowest neither given
-- nor forced by an access point EFS holds. Read inside the write that inserts it, so two
-- owners are never given one.
SELECT uid
  FROM efs_home_owners
 WHERE uid >= CAST(@first AS BIGINT) AND uid <= CAST(@last AS BIGINT)
 ORDER BY uid;

-- name: ReadEFSHomeUIDOwner :one
-- Whose a uid is. sql.ErrNoRows is nobody's.
SELECT org_id, user_id
  FROM efs_home_owners
 WHERE uid = @uid;

-- name: InsertEFSHomeOwner :exec
-- Gives an owner their uid.
INSERT INTO efs_home_owners (org_id, user_id, uid, created_at)
VALUES (@org_id, @user_id, @uid, @created_at);

-- name: ReadEFSHomeAccessPoint :one
-- The access point proved as an owner's home on one file system. sql.ErrNoRows is none
-- proved yet.
SELECT access_point_id, access_point_arn, proved_at
  FROM efs_home_access_points
 WHERE file_system_id = @file_system_id AND org_id = @org_id AND user_id = @user_id;

-- name: UpsertEFSHomeAccessPoint :exec
-- Records the access point proved as an owner's home on one file system, replacing one
-- recorded before (a home whose access point was removed outside billet and made again).
INSERT INTO efs_home_access_points (file_system_id, org_id, user_id, access_point_id, access_point_arn, proved_at)
VALUES (@file_system_id, @org_id, @user_id, @access_point_id, @access_point_arn, @proved_at)
ON CONFLICT (file_system_id, org_id, user_id)
DO UPDATE SET access_point_id = excluded.access_point_id, access_point_arn = excluded.access_point_arn,
              proved_at = excluded.proved_at;
