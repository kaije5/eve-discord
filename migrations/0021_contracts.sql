-- Contracts (P04, ADR 0031): obligations a workspace owes or is owed, from ESI character
-- contracts (`origin = 'esi'`) and manual entries (`origin = 'manual'`). Every row carries
-- `workspace_id` and references `accounts_workspaces`, the platform's ownership root (ADR 0028),
-- with ON DELETE CASCADE: a write that races with account deletion fails inside its own
-- transaction, and deleting the workspace removes the rows. ISK is integer hundredths, volume
-- integer micro cubic metres, timestamps UTC milliseconds. ISK and item sides are stored from
-- the character's point of view. Sealed courier contents are never stored.

CREATE TABLE contracts_obligations (
    obligation_id     TEXT    PRIMARY KEY
        CHECK (length(obligation_id) = 32 AND obligation_id NOT GLOB '*[^0-9a-f]*'),
    workspace_id      TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    origin            TEXT    NOT NULL CHECK (origin IN ('esi', 'manual')),
    character_id      INTEGER CHECK (character_id IS NULL OR character_id >= 0),
    contract_id       INTEGER CHECK (contract_id IS NULL OR contract_id >= 0),
    kind              TEXT    NOT NULL CHECK (kind IN ('item_exchange', 'courier')),
    -- How the character relates to an ESI contract; NULL for manual entries.
    role              TEXT    CHECK (role IS NULL OR role IN ('issuer', 'assignee', 'acceptor')),
    status            TEXT    NOT NULL CHECK (status IN ('outstanding', 'in_progress', 'finished', 'closed')),
    title             TEXT    NOT NULL CHECK (length(title) <= 80),
    start_location_id INTEGER CHECK (start_location_id IS NULL OR start_location_id > 0),
    end_location_id   INTEGER CHECK (end_location_id IS NULL OR end_location_id > 0),
    isk_in            INTEGER NOT NULL CHECK (isk_in >= 0),
    isk_out           INTEGER NOT NULL CHECK (isk_out >= 0),
    collateral        INTEGER NOT NULL CHECK (collateral >= 0),
    volume_micro_m3   INTEGER CHECK (volume_micro_m3 IS NULL OR volume_micro_m3 >= 0),
    issued_at         INTEGER,
    expires_at        INTEGER,
    accepted_at       INTEGER,
    completed_at      INTEGER,
    days_to_complete  INTEGER CHECK (days_to_complete IS NULL OR days_to_complete >= 0),
    -- Derived on every write: an open contract's expiry, an accepted courier's acceptance plus days.
    deadline_at       INTEGER,
    -- 'none' manual courier, 'pending' not read yet, 'known', 'hidden' ESI would not say, 'sealed' courier.
    items_state       TEXT    NOT NULL CHECK (items_state IN ('none', 'pending', 'known', 'hidden', 'sealed')),
    -- A later sighting contradicted the stored acceptance or completion evidence.
    evidence_conflict INTEGER NOT NULL DEFAULT 0 CHECK (evidence_conflict IN (0, 1)),
    -- An open contract that dropped out of ESI's list.
    vanished          INTEGER NOT NULL DEFAULT 0 CHECK (vanished IN (0, 1)),
    version           INTEGER NOT NULL CHECK (version >= 1),
    author            TEXT    NOT NULL,
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    last_seen_at      INTEGER,
    CHECK ((origin = 'esi') = (character_id IS NOT NULL AND contract_id IS NOT NULL)),
    UNIQUE (workspace_id, character_id, contract_id)
);
CREATE INDEX ix_contracts_obligations_owner ON contracts_obligations (workspace_id, status);
CREATE INDEX ix_contracts_obligations_deadline
    ON contracts_obligations (deadline_at) WHERE status IN ('outstanding', 'in_progress');

CREATE TABLE contracts_items (
    obligation_id TEXT    NOT NULL REFERENCES contracts_obligations (obligation_id) ON DELETE CASCADE,
    line          INTEGER NOT NULL CHECK (line >= 0),
    type_id       INTEGER NOT NULL CHECK (type_id >= 0),
    quantity      INTEGER NOT NULL CHECK (quantity > 0),
    side          TEXT    NOT NULL CHECK (side IN ('give', 'receive')),
    kind          TEXT    NOT NULL CHECK (kind IN ('stack', 'singleton', 'blueprint_copy')),
    PRIMARY KEY (obligation_id, line)
) WITHOUT ROWID;

-- What ESI said about acceptance and completion, kept once. The first sighting wins.
CREATE TABLE contracts_evidence (
    obligation_id TEXT    NOT NULL REFERENCES contracts_obligations (obligation_id) ON DELETE CASCADE,
    kind          TEXT    NOT NULL CHECK (kind IN ('accepted', 'completed')),
    actor_id      INTEGER NOT NULL CHECK (actor_id >= 0),
    at            INTEGER NOT NULL,
    first_seen_at INTEGER NOT NULL,
    PRIMARY KEY (obligation_id, kind)
) WITHOUT ROWID;

-- The player's acknowledgement of a settled obligation, for the version they saw.
CREATE TABLE contracts_reviews (
    obligation_id        TEXT    PRIMARY KEY
        REFERENCES contracts_obligations (obligation_id) ON DELETE CASCADE,
    acknowledged_version INTEGER NOT NULL CHECK (acknowledged_version >= 1),
    acknowledged_at      INTEGER NOT NULL,
    author               TEXT    NOT NULL
);

-- One private reminder per obligation, deadline and threshold.
CREATE TABLE contracts_reminders (
    reminder_id    TEXT    PRIMARY KEY
        CHECK (length(reminder_id) = 32 AND reminder_id NOT GLOB '*[^0-9a-f]*'),
    workspace_id   TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    obligation_id  TEXT    NOT NULL REFERENCES contracts_obligations (obligation_id) ON DELETE CASCADE,
    deadline_at    INTEGER NOT NULL,
    threshold_secs INTEGER NOT NULL CHECK (threshold_secs > 0),
    state          TEXT    NOT NULL CHECK (state IN ('pending', 'sent', 'skipped')),
    created_at     INTEGER NOT NULL,
    resolved_at    INTEGER,
    UNIQUE (obligation_id, deadline_at, threshold_secs)
);
CREATE INDEX ix_contracts_reminders_pending ON contracts_reminders (state) WHERE state = 'pending';

-- The last complete import of each character's contract list.
CREATE TABLE contracts_sources (
    workspace_id    TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id    INTEGER NOT NULL CHECK (character_id >= 0),
    committed_at    INTEGER NOT NULL,
    observed_at     INTEGER,
    skipped_invalid INTEGER NOT NULL DEFAULT 0 CHECK (skipped_invalid >= 0),
    skipped_other   INTEGER NOT NULL DEFAULT 0 CHECK (skipped_other >= 0),
    PRIMARY KEY (workspace_id, character_id)
) WITHOUT ROWID;
