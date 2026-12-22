-- P06 colonies (ADR 0034). Observed layouts are replaced whole per character; reminders and
-- pickups are keyed independently of layouts so a replaced or purged layout never loses a
-- confirmed pickup. Every table references the workspace (ADR 0028) with ON DELETE CASCADE.

CREATE TABLE colonies_observations (
    workspace_id TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id BIGINT NOT NULL CHECK (character_id >= 0),
    observed_at  BIGINT NOT NULL,
    PRIMARY KEY (workspace_id, character_id)
);

CREATE TABLE colonies_layouts (
    workspace_id    TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id    BIGINT NOT NULL CHECK (character_id >= 0),
    planet_id       BIGINT NOT NULL CHECK (planet_id > 0),
    planet_type     TEXT   NOT NULL,
    solar_system_id BIGINT NOT NULL CHECK (solar_system_id >= 0),
    upgrade_level   BIGINT NOT NULL CHECK (upgrade_level BETWEEN 0 AND 5),
    last_update     BIGINT NOT NULL,
    observed_at     BIGINT NOT NULL,
    PRIMARY KEY (workspace_id, character_id, planet_id)
);

CREATE TABLE colonies_pins (
    workspace_id      TEXT   NOT NULL,
    character_id      BIGINT NOT NULL,
    planet_id         BIGINT NOT NULL,
    pin_id            BIGINT NOT NULL CHECK (pin_id >= 0),
    type_id           BIGINT NOT NULL CHECK (type_id >= 0),
    role              TEXT   NOT NULL CHECK (role IN ('extractor', 'factory', 'other')),
    schematic_id      BIGINT CHECK (schematic_id >= 0),
    product_type_id   BIGINT CHECK (product_type_id >= 0),
    cycle_secs        BIGINT CHECK (cycle_secs >= 0),
    qty_per_cycle     BIGINT CHECK (qty_per_cycle >= 0),
    heads             BIGINT CHECK (heads >= 0),
    install_at        BIGINT,
    expiry_at         BIGINT,
    contents_observed BIGINT NOT NULL CHECK (contents_observed IN (0, 1)),
    PRIMARY KEY (workspace_id, character_id, planet_id, pin_id),
    FOREIGN KEY (workspace_id, character_id, planet_id)
        REFERENCES colonies_layouts (workspace_id, character_id, planet_id) ON DELETE CASCADE
);

CREATE TABLE colonies_pin_contents (
    workspace_id TEXT   NOT NULL,
    character_id BIGINT NOT NULL,
    planet_id    BIGINT NOT NULL,
    pin_id       BIGINT NOT NULL,
    type_id      BIGINT NOT NULL CHECK (type_id >= 0),
    amount       BIGINT NOT NULL CHECK (amount >= 0),
    PRIMARY KEY (workspace_id, character_id, planet_id, pin_id, type_id),
    FOREIGN KEY (workspace_id, character_id, planet_id, pin_id)
        REFERENCES colonies_pins (workspace_id, character_id, planet_id, pin_id) ON DELETE CASCADE
);

CREATE TABLE colonies_routes (
    workspace_id    TEXT   NOT NULL,
    character_id    BIGINT NOT NULL,
    planet_id       BIGINT NOT NULL,
    route_id        BIGINT NOT NULL CHECK (route_id >= 0),
    source_pin      BIGINT NOT NULL CHECK (source_pin >= 0),
    destination_pin BIGINT NOT NULL CHECK (destination_pin >= 0),
    content_type    BIGINT NOT NULL CHECK (content_type >= 0),
    quantity        BIGINT NOT NULL CHECK (quantity >= 0),
    PRIMARY KEY (workspace_id, character_id, planet_id, route_id),
    FOREIGN KEY (workspace_id, character_id, planet_id)
        REFERENCES colonies_layouts (workspace_id, character_id, planet_id) ON DELETE CASCADE
);

CREATE TABLE colonies_reminders (
    reminder_id   TEXT   PRIMARY KEY
        CHECK (length(reminder_id) = 32 AND reminder_id !~ '[^0-9a-f]'),
    workspace_id  TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id  BIGINT NOT NULL CHECK (character_id >= 0),
    planet_id     BIGINT NOT NULL,
    pin_id        BIGINT NOT NULL,
    expiry_at     BIGINT NOT NULL,
    lead_secs     BIGINT NOT NULL CHECK (lead_secs > 0),
    state         TEXT   NOT NULL CHECK (state IN ('pending', 'sent', 'closed')),
    claimed_until BIGINT,
    created_at    BIGINT NOT NULL,
    closed_at     BIGINT,
    UNIQUE (workspace_id, character_id, planet_id, pin_id, expiry_at, lead_secs)
);

CREATE INDEX ix_colonies_reminders_pending ON colonies_reminders (expiry_at) WHERE state = 'pending';

CREATE TABLE colonies_pickups (
    pickup_id       TEXT   PRIMARY KEY
        CHECK (length(pickup_id) = 32 AND pickup_id !~ '[^0-9a-f]'),
    workspace_id    TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id    BIGINT NOT NULL CHECK (character_id >= 0),
    planet_id       BIGINT NOT NULL,
    type_id         BIGINT NOT NULL CHECK (type_id >= 0),
    proposed_amount BIGINT NOT NULL CHECK (proposed_amount > 0),
    proposed_basis  TEXT   NOT NULL CHECK (proposed_basis IN ('observed', 'assumed')),
    state           TEXT   NOT NULL CHECK (state IN ('proposed', 'confirmed')),
    collected       BIGINT CHECK (collected >= 0),
    confirm_key     TEXT   CHECK (length(confirm_key) BETWEEN 1 AND 128),
    proposed_at     BIGINT NOT NULL,
    confirmed_at    BIGINT,
    CHECK ((state = 'confirmed') = (collected IS NOT NULL AND confirmed_at IS NOT NULL AND confirm_key IS NOT NULL))
);

CREATE UNIQUE INDEX ux_colonies_pickups_key
    ON colonies_pickups (workspace_id, confirm_key) WHERE confirm_key IS NOT NULL;
CREATE INDEX ix_colonies_pickups_owner ON colonies_pickups (workspace_id, character_id);
