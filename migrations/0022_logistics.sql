-- Logistics (P05, ADR 0032): trips, holds, manifest lines and custody history per workspace.
-- Every table carries `workspace_id` and references `accounts_workspaces`, the platform's
-- ownership root (ADR 0028), with ON DELETE CASCADE, as inventory does (ADR 0030): a write that
-- races with account deletion fails inside its own transaction, and deleting the workspace removes
-- the rows even if no eraser runs. There is no other foreign key into another module's tables.
-- Timestamps are UTC milliseconds, volumes are integer micro cubic metres, ISK is integer
-- hundredths.

CREATE TABLE logistics_trips (
    trip_id           TEXT    PRIMARY KEY
        CHECK (length(trip_id) = 32 AND trip_id NOT GLOB '*[^0-9a-f]*'),
    workspace_id      TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    name              TEXT    NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
    origin_label      TEXT    NOT NULL CHECK (length(origin_label) BETWEEN 1 AND 80),
    destination_label TEXT    NOT NULL CHECK (length(destination_label) BETWEEN 1 AND 80),
    -- Jumps the pilot entered per leg; NULL is unknown, never zero.
    out_gate_jumps    INTEGER CHECK (out_gate_jumps IS NULL OR out_gate_jumps >= 0),
    out_wormholes     INTEGER CHECK (out_wormholes IS NULL OR out_wormholes >= 0),
    in_gate_jumps     INTEGER CHECK (in_gate_jumps IS NULL OR in_gate_jumps >= 0),
    in_wormholes      INTEGER CHECK (in_wormholes IS NULL OR in_wormholes >= 0),
    -- The pilot's manual exit report: all three or none.
    exit_label        TEXT    CHECK (exit_label IS NULL OR length(exit_label) BETWEEN 1 AND 80),
    exit_kind         TEXT    CHECK (exit_kind IS NULL OR exit_kind IN ('gate', 'wormhole')),
    exit_reported_at  INTEGER,
    cancelled_at      INTEGER,
    version           INTEGER NOT NULL CHECK (version >= 1),
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    CHECK ((exit_label IS NULL) = (exit_kind IS NULL)
       AND (exit_label IS NULL) = (exit_reported_at IS NULL))
);
CREATE INDEX ix_logistics_trips_owner ON logistics_trips (workspace_id, updated_at DESC);

-- A hold the pilot declared on a trip. A general hold has no rows in `logistics_hold_types`; a
-- specialised hold accepts exactly the types listed there.
CREATE TABLE logistics_holds (
    hold_id           TEXT    PRIMARY KEY
        CHECK (length(hold_id) = 32 AND hold_id NOT GLOB '*[^0-9a-f]*'),
    trip_id           TEXT    NOT NULL REFERENCES logistics_trips (trip_id) ON DELETE CASCADE,
    workspace_id      TEXT    NOT NULL
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    name              TEXT    NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
    capacity_micro_m3 INTEGER NOT NULL CHECK (capacity_micro_m3 > 0),
    specialised       INTEGER NOT NULL CHECK (specialised IN (0, 1))
);
CREATE INDEX ix_logistics_holds_trip ON logistics_holds (trip_id);

CREATE TABLE logistics_hold_types (
    hold_id TEXT    NOT NULL REFERENCES logistics_holds (hold_id) ON DELETE CASCADE,
    type_id INTEGER NOT NULL CHECK (type_id >= 0),
    PRIMARY KEY (hold_id, type_id)
) WITHOUT ROWID;

-- One manifest or shopping row. Outbound rows name the stock group they draw from and, once
-- allocated, carry the inventory reservation; return rows have neither. `revision` is part of the
-- reservation's idempotency key. The CHECKs keep every unit accounted for.
CREATE TABLE logistics_lines (
    line_id                 TEXT    PRIMARY KEY
        CHECK (length(line_id) = 32 AND line_id NOT GLOB '*[^0-9a-f]*'),
    trip_id                 TEXT    NOT NULL REFERENCES logistics_trips (trip_id) ON DELETE CASCADE,
    workspace_id            TEXT    NOT NULL
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    leg                     TEXT    NOT NULL CHECK (leg IN ('outbound', 'return')),
    hold_id                 TEXT    NOT NULL REFERENCES logistics_holds (hold_id),
    type_id                 INTEGER NOT NULL CHECK (type_id >= 0),
    quantity                INTEGER NOT NULL CHECK (quantity > 0),
    unit_volume_micro_m3    INTEGER NOT NULL CHECK (unit_volume_micro_m3 > 0),
    source_kind             TEXT    CHECK (source_kind IS NULL OR source_kind IN ('character', 'manual')),
    source_character_id     INTEGER,
    source_location_id      INTEGER,
    requirement_ref         TEXT    NOT NULL CHECK (length(requirement_ref) BETWEEN 1 AND 100),
    value_limit_hundredths  INTEGER CHECK (value_limit_hundredths IS NULL OR value_limit_hundredths >= 0),
    reservation_id          TEXT,
    revision                INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    collected               INTEGER NOT NULL DEFAULT 0,
    delivered               INTEGER NOT NULL DEFAULT 0,
    returned                INTEGER NOT NULL DEFAULT 0,
    lost                    INTEGER NOT NULL DEFAULT 0,
    created_at              INTEGER NOT NULL,
    updated_at              INTEGER NOT NULL,
    CHECK (collected >= 0 AND delivered >= 0 AND returned >= 0 AND lost >= 0),
    CHECK (collected <= quantity),
    CHECK (delivered + returned + lost <= collected),
    CHECK ((leg = 'outbound') = (source_kind IS NOT NULL)),
    CHECK ((source_kind = 'character') = (source_character_id IS NOT NULL)),
    CHECK ((source_kind IS NULL) = (source_location_id IS NULL))
);
CREATE INDEX ix_logistics_lines_trip ON logistics_lines (trip_id);
CREATE INDEX ix_logistics_lines_character
    ON logistics_lines (workspace_id, source_character_id) WHERE source_character_id IS NOT NULL;

-- The custody history. Rows outlive their line (a removed or purged line keeps its trail) and
-- are unique per line, kind and resulting total, so the same step can never be recorded twice.
CREATE TABLE logistics_events (
    event_id     INTEGER PRIMARY KEY AUTOINCREMENT,
    workspace_id TEXT    NOT NULL
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    trip_id      TEXT    NOT NULL REFERENCES logistics_trips (trip_id) ON DELETE CASCADE,
    line_id      TEXT    NOT NULL,
    kind         TEXT    NOT NULL
        CHECK (kind IN ('allocated', 'collected', 'delivered', 'returned', 'lost', 'released')),
    type_id      INTEGER NOT NULL,
    quantity     INTEGER NOT NULL CHECK (quantity > 0),
    total_after  INTEGER NOT NULL CHECK (total_after > 0),
    channel      TEXT    NOT NULL CHECK (channel IN ('web', 'discord')),
    at           INTEGER NOT NULL,
    UNIQUE (line_id, kind, total_after)
);
CREATE INDEX ix_logistics_events_trip ON logistics_events (trip_id, event_id);
