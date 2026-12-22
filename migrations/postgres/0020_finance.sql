-- P09 finance (ADR 0034). Manual records and an optional wallet import; ISK is integer hundredths.
-- Wallet rows are deduplicated by (workspace, character, source record). A manual row that a
-- wallet row later matches is adopted (adopted = 1) so it is never counted twice.

CREATE TABLE finance_lots (
    lot_id       TEXT    PRIMARY KEY
        CHECK (length(lot_id) = 32 AND lot_id !~ '[^0-9a-f]'),
    workspace_id TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    origin       TEXT    NOT NULL CHECK (origin IN ('manual', 'wallet')),
    adopted      BIGINT  NOT NULL DEFAULT 0 CHECK (adopted IN (0, 1)),
    character_id BIGINT  CHECK (character_id IS NULL OR character_id >= 0),
    source_ref   BIGINT  CHECK (source_ref IS NULL OR source_ref >= 0),
    journal_ref  BIGINT  CHECK (journal_ref IS NULL OR journal_ref >= 0),
    type_id      BIGINT  NOT NULL CHECK (type_id >= 0),
    quantity     BIGINT  NOT NULL CHECK (quantity > 0),
    unit_cost    BIGINT  CHECK (unit_cost IS NULL OR unit_cost >= 0),
    fees         BIGINT  NOT NULL DEFAULT 0 CHECK (fees >= 0),
    location_id  BIGINT  CHECK (location_id IS NULL OR location_id > 0),
    acquired_at  BIGINT  NOT NULL,
    category     TEXT    NOT NULL DEFAULT 'unclassified'
        CHECK (category IN ('unclassified', 'gas', 'pi', 'manufacturing', 'ratting', 'hauling', 'trading', 'other')),
    note         TEXT    NOT NULL DEFAULT '' CHECK (length(note) <= 80),
    version      BIGINT  NOT NULL CHECK (version >= 1),
    author       TEXT    NOT NULL,
    created_at   BIGINT  NOT NULL,
    updated_at   BIGINT  NOT NULL,
    CHECK ((origin = 'wallet') = (character_id IS NOT NULL AND source_ref IS NOT NULL)),
    UNIQUE (workspace_id, character_id, source_ref)
);

CREATE TABLE finance_sales (
    sale_id          TEXT    PRIMARY KEY
        CHECK (length(sale_id) = 32 AND sale_id !~ '[^0-9a-f]'),
    workspace_id     TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    origin           TEXT    NOT NULL CHECK (origin IN ('manual', 'wallet')),
    adopted          BIGINT  NOT NULL DEFAULT 0 CHECK (adopted IN (0, 1)),
    character_id     BIGINT  CHECK (character_id IS NULL OR character_id >= 0),
    source_ref       BIGINT  CHECK (source_ref IS NULL OR source_ref >= 0),
    journal_ref      BIGINT  CHECK (journal_ref IS NULL OR journal_ref >= 0),
    type_id          BIGINT  NOT NULL CHECK (type_id >= 0),
    quantity         BIGINT  NOT NULL CHECK (quantity > 0),
    unit_price       BIGINT  NOT NULL CHECK (unit_price >= 0),
    -- The pilot's own figure (author and time kept); never replaces journal fees.
    fees_manual      BIGINT  CHECK (fees_manual IS NULL OR fees_manual >= 0),
    fees_author      TEXT,
    fees_at          BIGINT,
    location_id      BIGINT  CHECK (location_id IS NULL OR location_id > 0),
    sold_at          BIGINT  NOT NULL,
    category         TEXT    NOT NULL DEFAULT 'unclassified'
        CHECK (category IN ('unclassified', 'gas', 'pi', 'manufacturing', 'ratting', 'hauling', 'trading', 'other')),
    note             TEXT    NOT NULL DEFAULT '' CHECK (length(note) <= 80),
    version          BIGINT  NOT NULL CHECK (version >= 1),
    author           TEXT    NOT NULL,
    created_at       BIGINT  NOT NULL,
    updated_at       BIGINT  NOT NULL,
    CHECK ((origin = 'wallet') = (character_id IS NOT NULL AND source_ref IS NOT NULL)),
    UNIQUE (workspace_id, character_id, source_ref)
);

-- Journal rows that matter to finance: the ISK of a market transaction and its fees.
CREATE TABLE finance_journal (
    workspace_id    TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id    BIGINT  NOT NULL CHECK (character_id >= 0),
    journal_id      BIGINT  NOT NULL CHECK (journal_id >= 0),
    ref_type        TEXT    NOT NULL CHECK (ref_type IN ('market_transaction', 'transaction_tax', 'brokers_fee')),
    amount          BIGINT  NOT NULL,
    context_id      BIGINT  CHECK (context_id IS NULL OR context_id >= 0),
    context_id_type TEXT,
    entry_at        BIGINT  NOT NULL,
    first_seen_at   BIGINT  NOT NULL,
    PRIMARY KEY (workspace_id, character_id, journal_id)
);

-- Moves between the pilot's own characters. Neither a sale nor a purchase: never income or cost.
CREATE TABLE finance_transfers (
    transfer_id    TEXT    PRIMARY KEY
        CHECK (length(transfer_id) = 32 AND transfer_id !~ '[^0-9a-f]'),
    workspace_id   TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    kind           TEXT    NOT NULL CHECK (kind IN ('isk', 'goods')),
    from_character BIGINT  NOT NULL CHECK (from_character >= 0),
    to_character   BIGINT  NOT NULL CHECK (to_character >= 0),
    type_id        BIGINT  CHECK (type_id IS NULL OR type_id >= 0),
    quantity       BIGINT  CHECK (quantity IS NULL OR quantity > 0),
    amount         BIGINT  CHECK (amount IS NULL OR amount >= 0),
    moved_at       BIGINT  NOT NULL,
    note           TEXT    NOT NULL DEFAULT '' CHECK (length(note) <= 80),
    author         TEXT    NOT NULL,
    created_at     BIGINT  NOT NULL,
    CHECK (from_character <> to_character),
    CHECK ((kind = 'isk' AND amount IS NOT NULL AND type_id IS NULL AND quantity IS NULL)
        OR (kind = 'goods' AND amount IS NULL AND type_id IS NOT NULL AND quantity IS NOT NULL))
);

CREATE TABLE finance_sources (
    workspace_id     TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id     BIGINT  NOT NULL CHECK (character_id >= 0),
    committed_at     BIGINT  NOT NULL,
    observed_at      BIGINT,
    skipped_invalid  BIGINT  NOT NULL DEFAULT 0 CHECK (skipped_invalid >= 0),
    skipped_other    BIGINT  NOT NULL DEFAULT 0 CHECK (skipped_other >= 0),
    PRIMARY KEY (workspace_id, character_id)
);

CREATE INDEX ix_finance_lots_owner ON finance_lots (workspace_id, type_id);
CREATE INDEX ix_finance_sales_owner ON finance_sales (workspace_id, type_id);
