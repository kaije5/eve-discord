-- Accounts module (Phase 3): Discord users, their linked EVE characters, consent and delivery state.
-- Timestamps are UTC unix milliseconds. No OAuth token is stored (ADR 0012).

CREATE TABLE accounts_users (
    discord_user_id     INTEGER PRIMARY KEY,
    created_at          INTEGER NOT NULL,
    consent_at          INTEGER,
    delivery_state      TEXT    NOT NULL DEFAULT 'unknown'
        CHECK (delivery_state IN ('unknown', 'ok', 'needs_attention')),
    delivery_code       TEXT,
    delivery_checked_at INTEGER,
    last_test_at        INTEGER
);

CREATE TABLE accounts_characters (
    character_id    INTEGER PRIMARY KEY,
    discord_user_id INTEGER NOT NULL REFERENCES accounts_users (discord_user_id),
    character_name  TEXT    NOT NULL,
    is_primary      INTEGER NOT NULL CHECK (is_primary IN (0, 1)),
    linked_at       INTEGER NOT NULL
);
CREATE INDEX ix_accounts_characters_user ON accounts_characters (discord_user_id);
-- At most one primary character per user.
CREATE UNIQUE INDEX ux_accounts_characters_primary
    ON accounts_characters (discord_user_id) WHERE is_primary = 1;
