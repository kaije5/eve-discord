-- Inventory (P03, ADR 0030): stock per workspace. Every row carries `workspace_id` and references
-- `accounts_workspaces`, the platform's ownership root (ADR 0028), with ON DELETE CASCADE: a write
-- that races with account deletion fails inside its own transaction instead of leaving rows for a
-- workspace that is gone, and deleting the workspace removes them. The workspace eraser and the
-- character removal listener still delete rows on their own. There is no other foreign key into
-- another module's tables. Timestamps are UTC milliseconds.

-- One row per committed asset sync of a character. At most two are kept: the current one and the
-- previous one, so the page can show what changed. Only group aggregates are stored, not items.
CREATE TABLE inventory_snapshots (
    snapshot_id     INTEGER PRIMARY KEY AUTOINCREMENT,
    workspace_id    TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id    INTEGER NOT NULL CHECK (character_id >= 0),
    -- When ESI says the list was generated; NULL when it sent no `Last-Modified`.
    observed_at     INTEGER,
    committed_at    INTEGER NOT NULL,
    skipped_invalid INTEGER NOT NULL DEFAULT 0 CHECK (skipped_invalid >= 0),
    is_current      INTEGER NOT NULL CHECK (is_current IN (0, 1))
);
CREATE UNIQUE INDEX ux_inventory_snapshots_current
    ON inventory_snapshots (workspace_id, character_id) WHERE is_current = 1;
CREATE INDEX ix_inventory_snapshots_owner ON inventory_snapshots (workspace_id, character_id);

CREATE TABLE inventory_groups (
    snapshot_id      INTEGER NOT NULL REFERENCES inventory_snapshots (snapshot_id) ON DELETE CASCADE,
    root_location_id INTEGER NOT NULL CHECK (root_location_id >= 0),
    root_kind        TEXT    NOT NULL CHECK (root_kind IN ('station', 'solar_system', 'other', 'missing')),
    type_id          INTEGER NOT NULL CHECK (type_id >= 0),
    eligible         INTEGER NOT NULL CHECK (eligible >= 0),
    assembled        INTEGER NOT NULL CHECK (assembled >= 0),
    fitted           INTEGER NOT NULL CHECK (fitted >= 0),
    hold             INTEGER NOT NULL CHECK (hold >= 0),
    non_transferable INTEGER NOT NULL CHECK (non_transferable >= 0),
    unresolved       INTEGER NOT NULL CHECK (unresolved >= 0),
    PRIMARY KEY (snapshot_id, root_location_id, root_kind, type_id)
) WITHOUT ROWID;

-- Manual stock: one row per workspace, location and type. A correction bumps `version` and keeps
-- who and when. It never touches synced groups and is never merged with them.
CREATE TABLE inventory_manual_stock (
    stock_id     TEXT    PRIMARY KEY
        CHECK (length(stock_id) = 32 AND stock_id NOT GLOB '*[^0-9a-f]*'),
    workspace_id TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    location_id  INTEGER NOT NULL CHECK (location_id > 0),
    type_id      INTEGER NOT NULL CHECK (type_id >= 0),
    quantity     INTEGER NOT NULL CHECK (quantity >= 0),
    author       TEXT    NOT NULL,
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL,
    version      INTEGER NOT NULL CHECK (version >= 1),
    UNIQUE (workspace_id, location_id, type_id)
);

-- A private name for any location id, synced or manual. Survives resyncs.
CREATE TABLE inventory_aliases (
    workspace_id TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    location_id  INTEGER NOT NULL CHECK (location_id > 0),
    alias        TEXT    NOT NULL CHECK (length(alias) BETWEEN 1 AND 80),
    updated_at   INTEGER NOT NULL,
    PRIMARY KEY (workspace_id, location_id)
) WITHOUT ROWID;

-- Stock the owner keeps back, per type across the workspace.
CREATE TABLE inventory_floors (
    workspace_id TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    type_id      INTEGER NOT NULL CHECK (type_id >= 0),
    quantity     INTEGER NOT NULL CHECK (quantity > 0),
    updated_at   INTEGER NOT NULL,
    PRIMARY KEY (workspace_id, type_id)
) WITHOUT ROWID;

-- Holds on one group. `source_character_id` is NULL for manual stock. A replayed idempotency key
-- finds its row; `request_digest` tells a replay from a different request.
CREATE TABLE inventory_reservations (
    reservation_id      TEXT    PRIMARY KEY
        CHECK (length(reservation_id) = 32 AND reservation_id NOT GLOB '*[^0-9a-f]*'),
    workspace_id        TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    idempotency_key     TEXT    NOT NULL,
    request_digest      TEXT    NOT NULL,
    owner_ref           TEXT    NOT NULL,
    source_character_id INTEGER,
    location_id         INTEGER NOT NULL CHECK (location_id >= 0),
    type_id             INTEGER NOT NULL CHECK (type_id >= 0),
    quantity            INTEGER NOT NULL CHECK (quantity > 0),
    state               TEXT    NOT NULL CHECK (state IN ('active', 'released', 'consumed')),
    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL,
    UNIQUE (workspace_id, idempotency_key)
);
CREATE INDEX ix_inventory_reservations_group
    ON inventory_reservations (workspace_id, source_character_id, location_id, type_id)
    WHERE state = 'active';
