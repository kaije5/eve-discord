-- Accounts (P01, ADR 0028): a workspace owns a player's private data. Characters belong to a
-- workspace; a Discord user is an optional attachment to exactly one workspace. Existing users
-- get one workspace each, created at their user row's creation time, holding their characters.
-- The two old tables are rebuilt (SQLite cannot change NOT NULL or foreign keys in place); every
-- row is copied before the old table is replaced.

CREATE TABLE accounts_workspaces (
    workspace_id TEXT    PRIMARY KEY
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*'),
    kind         TEXT    NOT NULL DEFAULT 'personal' CHECK (kind IN ('personal')),
    created_at   INTEGER NOT NULL
);

-- One random workspace id per existing user. randomblob is evaluated per row.
CREATE TEMP TABLE accounts_workspace_backfill AS
    SELECT discord_user_id, lower(hex(randomblob(16))) AS workspace_id, created_at
    FROM accounts_users;

INSERT INTO accounts_workspaces (workspace_id, kind, created_at)
    SELECT workspace_id, 'personal', created_at FROM accounts_workspace_backfill;

CREATE TABLE accounts_users_new (
    discord_user_id     INTEGER PRIMARY KEY,
    workspace_id        TEXT    NOT NULL UNIQUE REFERENCES accounts_workspaces (workspace_id),
    created_at          INTEGER NOT NULL,
    consent_at          INTEGER,
    delivery_state      TEXT    NOT NULL DEFAULT 'unknown'
        CHECK (delivery_state IN ('unknown', 'ok', 'needs_attention')),
    delivery_code       TEXT,
    delivery_checked_at INTEGER,
    last_test_at        INTEGER
);

INSERT INTO accounts_users_new (discord_user_id, workspace_id, created_at, consent_at,
        delivery_state, delivery_code, delivery_checked_at, last_test_at)
    SELECT u.discord_user_id, b.workspace_id, u.created_at, u.consent_at, u.delivery_state,
           u.delivery_code, u.delivery_checked_at, u.last_test_at
    FROM accounts_users u JOIN accounts_workspace_backfill b USING (discord_user_id);

-- owner_hash: the EVE SSO `owner` claim at link time; NULL for links made before it was kept.
CREATE TABLE accounts_characters_new (
    character_id   INTEGER PRIMARY KEY,
    workspace_id   TEXT    NOT NULL REFERENCES accounts_workspaces (workspace_id),
    character_name TEXT    NOT NULL,
    is_primary     INTEGER NOT NULL CHECK (is_primary IN (0, 1)),
    linked_at      INTEGER NOT NULL,
    owner_hash     TEXT
);

INSERT INTO accounts_characters_new (character_id, workspace_id, character_name, is_primary,
        linked_at)
    SELECT c.character_id, b.workspace_id, c.character_name, c.is_primary, c.linked_at
    FROM accounts_characters c JOIN accounts_workspace_backfill b USING (discord_user_id);

DROP TABLE accounts_characters;
DROP TABLE accounts_users;
DROP TABLE accounts_workspace_backfill;
ALTER TABLE accounts_users_new RENAME TO accounts_users;
ALTER TABLE accounts_characters_new RENAME TO accounts_characters;

CREATE INDEX ix_accounts_characters_workspace ON accounts_characters (workspace_id);
-- At most one primary character per workspace.
CREATE UNIQUE INDEX ux_accounts_characters_primary
    ON accounts_characters (workspace_id) WHERE is_primary = 1;
