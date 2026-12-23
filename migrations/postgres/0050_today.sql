-- L02 Today page (ADR 0038). A snooze is the pilot's own decision: it hides one item while the
-- evidence the item rests on stays equal. Owned by a workspace and removed with it.
CREATE TABLE today_snoozes (
    workspace_id TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    item_key     TEXT   NOT NULL CHECK (length(item_key) BETWEEN 1 AND 200),
    evidence     TEXT   NOT NULL CHECK (length(evidence) <= 200),
    snoozed_at   BIGINT NOT NULL,
    PRIMARY KEY (workspace_id, item_key)
);
