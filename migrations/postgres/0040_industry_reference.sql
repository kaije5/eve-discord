-- L01 (ADR 0038): reference data shared by every workspace. The SDE recipe snapshot and CCP's
-- public cost data belong to nobody, so there is no workspace column and nothing cascades.
-- ISK is integer hundredths; NULL means unknown, never zero.

CREATE TABLE industry_sde_state (
    id            SMALLINT PRIMARY KEY CHECK (id = 1),
    release_id    TEXT   NOT NULL CHECK (length(release_id) BETWEEN 1 AND 80),
    table_version TEXT   NOT NULL CHECK (length(table_version) BETWEEN 1 AND 200),
    loaded_at     BIGINT NOT NULL
);

CREATE TABLE industry_sde_recipes (
    blueprint_type_id BIGINT PRIMARY KEY CHECK (blueprint_type_id >= 0),
    product_type_id   BIGINT NOT NULL CHECK (product_type_id >= 0),
    product_per_run   BIGINT NOT NULL CHECK (product_per_run >= 1),
    time_seconds      BIGINT NOT NULL CHECK (time_seconds >= 0)
);

CREATE TABLE industry_sde_recipe_materials (
    blueprint_type_id BIGINT NOT NULL REFERENCES industry_sde_recipes (blueprint_type_id) ON DELETE CASCADE,
    type_id           BIGINT NOT NULL CHECK (type_id >= 0),
    base_quantity     BIGINT NOT NULL CHECK (base_quantity >= 1),
    PRIMARY KEY (blueprint_type_id, type_id)
);

-- Manufacturing cost index per system, in parts per billion (3.57 % is 35,700,000).
CREATE TABLE industry_cost_indices (
    system_id         BIGINT PRIMARY KEY CHECK (system_id >= 0),
    manufacturing_ppb BIGINT NOT NULL CHECK (manufacturing_ppb BETWEEN 0 AND 1000000000)
);

-- CCP's adjusted price per type, in ISK hundredths. NULL: ESI listed the type without one.
CREATE TABLE industry_adjusted_prices (
    type_id             BIGINT PRIMARY KEY CHECK (type_id >= 0),
    adjusted_hundredths BIGINT CHECK (adjusted_hundredths IS NULL OR adjusted_hundredths >= 0)
);

CREATE TABLE industry_cost_state (
    id                  SMALLINT PRIMARY KEY CHECK (id = 1),
    indices_observed_at BIGINT,
    prices_observed_at  BIGINT,
    loaded_at           BIGINT NOT NULL
);
