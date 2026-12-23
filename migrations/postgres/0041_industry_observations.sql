-- L01 (ADR 0038): what ESI last reported for each character, replaced whole on every sync.
-- Every row belongs to a workspace and goes with it.

CREATE TABLE industry_character_blueprints (
    workspace_id  TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id  BIGINT NOT NULL CHECK (character_id >= 0),
    item_id       BIGINT NOT NULL CHECK (item_id >= 0),
    type_id       BIGINT NOT NULL CHECK (type_id >= 0),
    location_id   BIGINT NOT NULL CHECK (location_id >= 0),
    location_flag TEXT   NOT NULL CHECK (length(location_flag) <= 80),
    quantity      BIGINT NOT NULL,
    runs          BIGINT NOT NULL,
    me_level      SMALLINT NOT NULL CHECK (me_level BETWEEN 0 AND 10),
    te_level      SMALLINT NOT NULL CHECK (te_level BETWEEN 0 AND 20),
    PRIMARY KEY (workspace_id, character_id, item_id)
);

CREATE TABLE industry_character_jobs (
    workspace_id      TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id      BIGINT NOT NULL CHECK (character_id >= 0),
    job_id            BIGINT NOT NULL CHECK (job_id >= 0),
    activity_id       BIGINT NOT NULL CHECK (activity_id >= 0),
    blueprint_item_id BIGINT NOT NULL CHECK (blueprint_item_id >= 0),
    blueprint_type_id BIGINT NOT NULL CHECK (blueprint_type_id >= 0),
    product_type_id   BIGINT CHECK (product_type_id IS NULL OR product_type_id >= 0),
    runs              BIGINT NOT NULL CHECK (runs >= 0),
    facility_id       BIGINT NOT NULL CHECK (facility_id >= 0),
    status            TEXT   NOT NULL CHECK (length(status) <= 40),
    starts_at         BIGINT NOT NULL,
    ends_at           BIGINT NOT NULL,
    PRIMARY KEY (workspace_id, character_id, job_id)
);

CREATE INDEX industry_character_jobs_blueprint
    ON industry_character_jobs (workspace_id, character_id, blueprint_item_id);

CREATE TABLE industry_character_skills (
    workspace_id TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id BIGINT NOT NULL CHECK (character_id >= 0),
    skill_id     BIGINT NOT NULL CHECK (skill_id >= 0),
    level        SMALLINT NOT NULL CHECK (level BETWEEN 0 AND 5),
    PRIMARY KEY (workspace_id, character_id, skill_id)
);

CREATE TABLE industry_character_standings (
    workspace_id   TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id   BIGINT NOT NULL CHECK (character_id >= 0),
    from_id        BIGINT NOT NULL CHECK (from_id >= 0),
    from_type      TEXT   NOT NULL CHECK (length(from_type) <= 40),
    standing_milli BIGINT NOT NULL CHECK (standing_milli BETWEEN -10000 AND 10000),
    PRIMARY KEY (workspace_id, character_id, from_id)
);

-- One row per character and list: when ESI generated it, when we stored it, how many rows.
CREATE TABLE industry_observation_state (
    workspace_id TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id BIGINT NOT NULL CHECK (character_id >= 0),
    source       TEXT   NOT NULL CHECK (source IN ('blueprints', 'jobs', 'skills', 'standings')),
    observed_at  BIGINT,
    synced_at    BIGINT NOT NULL,
    row_count    BIGINT NOT NULL CHECK (row_count >= 0),
    PRIMARY KEY (workspace_id, character_id, source)
);
