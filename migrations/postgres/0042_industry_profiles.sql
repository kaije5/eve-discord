-- L01 (ADR 0038): the facility profile the pilot enters once, read off the in-game install
-- dialog. Percentages are basis points of one percent; modifier lists are comma-separated.

CREATE TABLE industry_facility_profiles (
    workspace_id          TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    name                  TEXT   NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
    system_id             BIGINT NOT NULL CHECK (system_id >= 0),
    facility_tax_bp       BIGINT NOT NULL CHECK (facility_tax_bp BETWEEN 0 AND 100000),
    job_cost_bonus_bp     BIGINT NOT NULL CHECK (job_cost_bonus_bp BETWEEN 0 AND 10000),
    surcharge_bp          BIGINT NOT NULL CHECK (surcharge_bp BETWEEN 0 AND 100000),
    material_modifiers_bp TEXT   NOT NULL,
    time_modifiers_bp     TEXT   NOT NULL,
    is_npc_station        BOOLEAN NOT NULL,
    PRIMARY KEY (workspace_id, name)
);
