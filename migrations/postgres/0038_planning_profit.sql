-- L04 profit finder (ADR 0047). Only the pilot's own choices are stored: the settings, a watchlist
-- of products priced with an assumed blueprint, hidden blueprints, dismissed rows and the figures
-- last seen. No price is stored for ranking; the list is computed on every read. Planning owns
-- 0030 to 0039; this is the only migration L04 takes. Every row goes with its workspace.

-- One row per workspace, created by the first save. A workspace with no row reads the defaults
-- (objective profit per hour, instant sale, 10 runs, no hub) at version 0.
CREATE TABLE planning_profit_settings (
    workspace_id              TEXT   PRIMARY KEY
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    objective                 TEXT   NOT NULL
        CHECK (objective IN ('profit_per_hour', 'margin', 'profit_per_m3', 'batch_profit')),
    price_basis               TEXT   NOT NULL CHECK (price_basis IN ('instant', 'listed')),
    batch_runs                BIGINT NOT NULL CHECK (batch_runs BETWEEN 1 AND 1000),
    -- The sale hubs (at most 3) and the hub stock is valued at; none until the pilot sets one.
    hub_station_ids           BIGINT[] NOT NULL CHECK (cardinality(hub_station_ids) BETWEEN 0 AND 3),
    valuation_hub             BIGINT CHECK (valuation_hub >= 0),
    -- Where the batch is built and whose stock it uses; all three empty means no stock is used.
    build_source_kind         TEXT   CHECK (build_source_kind IN ('character', 'manual')),
    build_source_character_id BIGINT CHECK (build_source_character_id >= 0),
    build_location_id         BIGINT CHECK (build_location_id >= 0),
    facility_profile          TEXT   CHECK (facility_profile IS NULL OR length(facility_profile) BETWEEN 1 AND 80),
    min_margin_bp             BIGINT CHECK (min_margin_bp IS NULL OR min_margin_bp >= 0),
    exposure_cap_hundredths   BIGINT CHECK (exposure_cap_hundredths IS NULL OR exposure_cap_hundredths >= 0),
    version                   BIGINT NOT NULL CHECK (version >= 1),
    updated_at                BIGINT NOT NULL,
    -- Hubs and valuation hub go together, and the valuation hub is one of the hubs.
    CHECK ((cardinality(hub_station_ids) = 0) = (valuation_hub IS NULL)),
    CHECK (valuation_hub IS NULL OR valuation_hub = ANY (hub_station_ids)),
    -- A build place has a source and a location; a character source names its character.
    CHECK ((build_source_kind IS NULL) = (build_location_id IS NULL)),
    CHECK ((build_source_kind = 'character') = (build_source_character_id IS NOT NULL))
);

-- The watchlist (D1): a product priced with an assumed ME and TE for a blueprint the pilot does not
-- own. The count (50) is enforced by the store under the workspace lock.
CREATE TABLE planning_profit_watch (
    workspace_id    TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    product_type_id BIGINT NOT NULL CHECK (product_type_id >= 0),
    assumed_me      BIGINT NOT NULL CHECK (assumed_me BETWEEN 0 AND 10),
    -- Time efficiency comes in steps of 2.
    assumed_te      BIGINT NOT NULL CHECK (assumed_te BETWEEN 0 AND 20 AND assumed_te % 2 = 0),
    added_at        BIGINT NOT NULL,
    PRIMARY KEY (workspace_id, product_type_id)
);

-- Blueprints the pilot hid to free market budget (at most 500, enforced by the store).
CREATE TABLE planning_profit_hidden (
    workspace_id      TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    blueprint_type_id BIGINT NOT NULL CHECK (blueprint_type_id >= 0),
    hidden_at         BIGINT NOT NULL,
    PRIMARY KEY (workspace_id, blueprint_type_id)
);

-- A dismissed product returns when its fingerprint changes or its figure rises by half (at most 500,
-- enforced by the store). The figure is signed hundredths of ISK, null when there was none.
CREATE TABLE planning_profit_dismissals (
    workspace_id    TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    product_type_id BIGINT NOT NULL CHECK (product_type_id >= 0),
    fingerprint     TEXT   NOT NULL CHECK (length(fingerprint) BETWEEN 1 AND 200),
    figure          BIGINT,
    dismissed_at    BIGINT NOT NULL,
    PRIMARY KEY (workspace_id, product_type_id)
);

-- What the pilot last saw of a product, to show what changed (at most 150, kept by the store). These
-- are the pilot's own view history, not a price cache: nothing reads them to compute a ranking.
-- Every figure is signed hundredths of ISK and null when the row had none.
CREATE TABLE planning_profit_seen (
    workspace_id    TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    product_type_id BIGINT NOT NULL CHECK (product_type_id >= 0),
    invested        BIGINT,
    gross           BIGINT,
    fees            BIGINT,
    profit          BIGINT,
    profit_per_hour BIGINT,
    observed_at     BIGINT NOT NULL,
    seen_at         BIGINT NOT NULL,
    PRIMARY KEY (workspace_id, product_type_id)
);
