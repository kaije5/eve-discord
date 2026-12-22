-- P07 industry (ADR 0034). Module tables carry the `industry_` prefix. Every row belongs to a
-- workspace and goes with it (ON DELETE CASCADE, as for inventory and logistics). ISK is stored
-- as integer hundredths; NULL means unknown, never zero.

CREATE TABLE industry_blueprints (
    blueprint_id        TEXT   PRIMARY KEY
        CHECK (length(blueprint_id) = 32 AND blueprint_id !~ '[^0-9a-f]'),
    workspace_id        TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    blueprint_type_id   BIGINT NOT NULL CHECK (blueprint_type_id >= 0),
    product_type_id     BIGINT NOT NULL CHECK (product_type_id >= 0),
    product_per_run     BIGINT NOT NULL CHECK (product_per_run >= 1),
    kind                TEXT   NOT NULL CHECK (kind IN ('original', 'copy')),
    runs_remaining      BIGINT CHECK (runs_remaining IS NULL OR runs_remaining >= 0),
    me_level            BIGINT NOT NULL CHECK (me_level BETWEEN 0 AND 10),
    te_level            BIGINT NOT NULL CHECK (te_level BETWEEN 0 AND 20),
    owner_character_id  BIGINT CHECK (owner_character_id IS NULL OR owner_character_id >= 0),
    recipe_version      TEXT   NOT NULL CHECK (length(recipe_version) BETWEEN 1 AND 80),
    created_at          BIGINT NOT NULL,
    updated_at          BIGINT NOT NULL,
    -- An original has no run count; a copy always has one.
    CHECK ((kind = 'copy') = (runs_remaining IS NOT NULL))
);

CREATE INDEX industry_blueprints_workspace ON industry_blueprints (workspace_id);

CREATE TABLE industry_recipe_materials (
    blueprint_id  TEXT   NOT NULL REFERENCES industry_blueprints (blueprint_id) ON DELETE CASCADE,
    workspace_id  TEXT   NOT NULL
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    type_id       BIGINT NOT NULL CHECK (type_id >= 0),
    base_quantity BIGINT NOT NULL CHECK (base_quantity >= 1),
    PRIMARY KEY (blueprint_id, type_id)
);

-- One row is one planned manufacturing job. `pending` is the short window in which the plan row
-- exists but its reservations are still being taken; recovery cancels a stale one.
CREATE TABLE industry_plans (
    plan_id             TEXT   PRIMARY KEY
        CHECK (length(plan_id) = 32 AND plan_id !~ '[^0-9a-f]'),
    workspace_id        TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    blueprint_id        TEXT   NOT NULL REFERENCES industry_blueprints (blueprint_id) ON DELETE CASCADE,
    name                TEXT   NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
    runs                BIGINT NOT NULL CHECK (runs >= 1),
    modifiers_bp        TEXT   NOT NULL,
    install_fee_hundredths BIGINT CHECK (install_fee_hundredths IS NULL OR install_fee_hundredths >= 0),
    source_kind         TEXT   NOT NULL CHECK (source_kind IN ('character', 'manual')),
    source_character_id BIGINT CHECK (source_character_id IS NULL OR source_character_id >= 0),
    location_id         BIGINT NOT NULL CHECK (location_id >= 0),
    state               TEXT   NOT NULL
        CHECK (state IN ('pending', 'reserved', 'installed', 'delivered', 'cancelled')),
    ends_at             BIGINT,
    delivered_quantity  BIGINT CHECK (delivered_quantity IS NULL OR delivered_quantity >= 0),
    version             BIGINT NOT NULL CHECK (version >= 1),
    created_at          BIGINT NOT NULL,
    updated_at          BIGINT NOT NULL,
    CHECK ((source_kind = 'character') = (source_character_id IS NOT NULL)),
    CHECK ((state = 'delivered') = (delivered_quantity IS NOT NULL)),
    CHECK (state <> 'installed' OR ends_at IS NOT NULL)
);

CREATE INDEX industry_plans_workspace ON industry_plans (workspace_id, created_at);

-- A blueprint sits in at most one live plan: two simultaneous builds cannot use the same item.
CREATE UNIQUE INDEX industry_plans_one_live_per_blueprint
    ON industry_plans (blueprint_id) WHERE state IN ('pending', 'reserved', 'installed');

CREATE TABLE industry_plan_inputs (
    plan_id        TEXT   NOT NULL REFERENCES industry_plans (plan_id) ON DELETE CASCADE,
    workspace_id   TEXT   NOT NULL
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    type_id        BIGINT NOT NULL CHECK (type_id >= 0),
    quantity       BIGINT NOT NULL CHECK (quantity >= 1),
    reservation_id TEXT   CHECK (reservation_id IS NULL
        OR (length(reservation_id) = 32 AND reservation_id !~ '[^0-9a-f]')),
    -- 1 once the reservation was consumed (plan installed) or released (plan cancelled). The
    -- plan state is the decision; this flag records that inventory has been told.
    settled        BIGINT NOT NULL DEFAULT 0 CHECK (settled IN (0, 1)),
    PRIMARY KEY (plan_id, type_id)
);
