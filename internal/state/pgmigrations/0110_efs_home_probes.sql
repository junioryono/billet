-- migration 110: EFS home probes
--
-- The twin of internal/state/migrations/0110_efs_home_probes.sql; the reasoning is there.

-- +billet:statement
CREATE TABLE efs_home_probes (
    node text NOT NULL PRIMARY KEY,
    incarnation text NOT NULL,
    file_system_id text NOT NULL,
    outcomes text NOT NULL,
    probed_at text NOT NULL
);
-- +billet:end
