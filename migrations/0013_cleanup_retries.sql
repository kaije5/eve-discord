-- Cleanup that must survive a failed or interrupted attempt (P02 review).
--
-- `grants_pending_purges`: written in the same transaction that removes a grant, and cleared when
-- every source of the grant's features has purged the character. Workspace erasure, character
-- removal and a periodic sweep retry the rows that remain, so a failed purge is never forgotten
-- together with the grant row. `seq` orders rewrites so a newer row is not cleared by an older
-- attempt. A new consent for the same character drops the row: its first sync replaces the data.
CREATE TABLE grants_pending_purges (
    workspace_id TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*'),
    character_id INTEGER NOT NULL CHECK (character_id >= 0),
    -- Comma-joined feature ids the removed grant had enabled.
    features     TEXT    NOT NULL,
    seq          INTEGER NOT NULL,
    PRIMARY KEY (workspace_id, character_id)
);

-- `accounts_pending_removals`: written in the same transaction that takes a character out of a
-- workspace (logout, a sale through Discord or web sign-in) and cleared once every removal
-- listener has run. Retried at start-up and on later sign-ins and logouts.
CREATE TABLE accounts_pending_removals (
    workspace_id TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*'),
    character_id INTEGER NOT NULL CHECK (character_id >= 0),
    PRIMARY KEY (workspace_id, character_id)
);
