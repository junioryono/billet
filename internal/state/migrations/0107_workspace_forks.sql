-- migration 107: workspace_forks
--
-- WHAT A NODE SAYS ABOUT FORKING A WORKSPACE (#1150): whether its backend takes a view of
-- a workspace's checkout and forks one from it (provider.WorkspaceForker), apart from
-- whether it suspends one (suspends_workspaces, migration 94), since a backend may fork
-- and not yet suspend. A view or a fork is placed only on a host that said it, and is
-- refused before a view or a compute is recorded for it otherwise. A backend that
-- suspends forks too, so every node that said it suspends is recorded as forking until
-- its next registration says again; zero, every other node, forks nothing.
-- +billet:statement
ALTER TABLE nodes ADD COLUMN forks_workspaces INTEGER NOT NULL DEFAULT 0 CHECK (forks_workspaces IN (0, 1))
-- +billet:end
-- +billet:statement
UPDATE nodes SET forks_workspaces = suspends_workspaces
-- +billet:end
