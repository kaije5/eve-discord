-- Committed trip changes and failed allocation attempts can retry stock release independently.
CREATE TABLE logistics_pending_releases (
    workspace_id TEXT NOT NULL REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    reservation_id TEXT NOT NULL,
    PRIMARY KEY (workspace_id, reservation_id)
);
