-- Grants (P02, ADR 0029): retained EVE permissions per workspace and character.
-- The refresh token is stored only as AES-256-GCM ciphertext (`refresh_ciphertext`, sealed with the
-- key named by `key_id`); access tokens are never stored. `generation` changes on every connect and
-- reauthorization, so work scheduled for an older generation does nothing. There is no foreign key
-- into the accounts tables: modules do not reference each other's tables, and the workspace eraser
-- and the character-removal listener delete these rows.

CREATE TABLE grants_grants (
    grant_id           TEXT    PRIMARY KEY
        CHECK (length(grant_id) = 32 AND grant_id NOT GLOB '*[^0-9a-f]*'),
    workspace_id       TEXT    NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id NOT GLOB '*[^0-9a-f]*'),
    character_id       INTEGER NOT NULL CHECK (character_id >= 0),
    -- The EVE SSO `owner` claim seen at consent; a different value later means a transfer.
    owner_hash         TEXT    NOT NULL,
    -- Sorted, space-joined EVE scopes: the union of the scopes of the enabled features.
    scopes             TEXT    NOT NULL,
    generation         INTEGER NOT NULL CHECK (generation >= 1),
    status             TEXT    NOT NULL CHECK (status IN ('active', 'needs_reauth')),
    refresh_ciphertext BLOB    NOT NULL,
    key_id             TEXT    NOT NULL,
    created_at         INTEGER NOT NULL,
    updated_at         INTEGER NOT NULL,
    UNIQUE (workspace_id, character_id)
);

CREATE INDEX ix_grants_grants_workspace ON grants_grants (workspace_id);
CREATE INDEX ix_grants_grants_key ON grants_grants (key_id);

CREATE TABLE grants_features (
    grant_id   TEXT    NOT NULL REFERENCES grants_grants (grant_id) ON DELETE CASCADE,
    feature    TEXT    NOT NULL,
    enabled_at INTEGER NOT NULL,
    PRIMARY KEY (grant_id, feature)
);

CREATE TABLE grants_sync_state (
    grant_id         TEXT    NOT NULL REFERENCES grants_grants (grant_id) ON DELETE CASCADE,
    source           TEXT    NOT NULL,
    last_complete_at INTEGER,
    last_attempt_at  INTEGER,
    next_eligible_at INTEGER,
    error_state      TEXT    NOT NULL DEFAULT 'ok'
        CHECK (error_state IN ('ok', 'stale', 'rate_limited', 'reauth_required', 'upstream_error')),
    failures         INTEGER NOT NULL DEFAULT 0,
    etag             TEXT,
    PRIMARY KEY (grant_id, source)
);
