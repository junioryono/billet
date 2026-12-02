-- migration 104: EFS homes
--
-- The twin of internal/state/migrations/0104_efs_homes.sql; the reasoning is there.

-- +billet:statement
CREATE TABLE efs_home_owners (
    org_id bigint NOT NULL CHECK (org_id >= 0),
    user_id bigint NOT NULL CHECK (user_id >= 0),
    uid bigint NOT NULL CHECK (uid > 0),
    created_at text NOT NULL,
    PRIMARY KEY (org_id, user_id)
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX efs_home_owners_uid_idx ON efs_home_owners(uid);
-- +billet:end

-- +billet:statement
CREATE TABLE efs_home_access_points (
    file_system_id text NOT NULL,
    org_id bigint NOT NULL CHECK (org_id >= 0),
    user_id bigint NOT NULL CHECK (user_id >= 0),
    access_point_id text NOT NULL,
    access_point_arn text NOT NULL,
    proved_at text NOT NULL,
    PRIMARY KEY (file_system_id, org_id, user_id)
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX efs_home_access_points_id_idx ON efs_home_access_points(access_point_id);
-- +billet:end
