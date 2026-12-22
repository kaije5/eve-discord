-- P08 planner (ADR 0037). Goals, their requirement lines, suggestions and receipts. Nothing here
-- is stock: forecasts and suggestions are plans, and goods enter inventory only through
-- inventory. Every table is owned by a workspace and removed with it.

CREATE TABLE planning_goals (
    goal_id             TEXT   PRIMARY KEY
        CHECK (length(goal_id) = 32 AND goal_id !~ '[^0-9a-f]'),
    workspace_id        TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    name                TEXT   NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
    product_type_id     BIGINT NOT NULL CHECK (product_type_id >= 0),
    units               BIGINT NOT NULL CHECK (units > 0),
    source_kind         TEXT   NOT NULL CHECK (source_kind IN ('character', 'manual')),
    source_character_id BIGINT CHECK (source_character_id IS NULL OR source_character_id >= 0),
    location_id         BIGINT NOT NULL CHECK (location_id >= 0),
    state               TEXT   NOT NULL CHECK (state IN ('active', 'completed', 'cancelled')),
    plan_id             TEXT,
    consumed_at         BIGINT,
    delivered_output    BIGINT CHECK (delivered_output IS NULL OR delivered_output >= 0),
    next_line_no        BIGINT NOT NULL CHECK (next_line_no >= 1),
    version             BIGINT NOT NULL CHECK (version >= 1),
    created_at          BIGINT NOT NULL,
    updated_at          BIGINT NOT NULL,
    CHECK ((source_kind = 'character') = (source_character_id IS NOT NULL))
);
CREATE INDEX planning_goals_workspace ON planning_goals (workspace_id, created_at, goal_id);

CREATE TABLE planning_lines (
    goal_id      TEXT   NOT NULL REFERENCES planning_goals (goal_id) ON DELETE CASCADE,
    workspace_id TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    line_no      BIGINT NOT NULL CHECK (line_no >= 1),
    type_id      BIGINT NOT NULL CHECK (type_id >= 0),
    quantity     BIGINT NOT NULL CHECK (quantity > 0),
    policy       TEXT   NOT NULL CHECK (policy IN ('wait', 'buy')),
    revision     BIGINT NOT NULL CHECK (revision >= 1),
    active       BIGINT NOT NULL CHECK (active IN (0, 1)),
    PRIMARY KEY (goal_id, line_no)
);
-- One live line per type in a goal; a retired line keeps its number and history.
CREATE UNIQUE INDEX planning_lines_live_type ON planning_lines (goal_id, type_id) WHERE active = 1;

CREATE TABLE planning_suggestions (
    suggestion_id TEXT   PRIMARY KEY
        CHECK (length(suggestion_id) = 32 AND suggestion_id !~ '[^0-9a-f]'),
    goal_id       TEXT   NOT NULL REFERENCES planning_goals (goal_id) ON DELETE CASCADE,
    workspace_id  TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    line_no       BIGINT NOT NULL,
    line_revision BIGINT NOT NULL CHECK (line_revision >= 1),
    kind          TEXT   NOT NULL CHECK (kind IN ('pickup', 'shopping')),
    type_id       BIGINT NOT NULL CHECK (type_id >= 0),
    quantity      BIGINT NOT NULL CHECK (quantity > 0),
    status        TEXT   NOT NULL
        CHECK (status IN ('open', 'committed', 'superseded', 'fulfilled', 'missed', 'replanned')),
    due_at        BIGINT,
    committed_at  BIGINT,
    created_at    BIGINT NOT NULL,
    updated_at    BIGINT NOT NULL,
    FOREIGN KEY (goal_id, line_no) REFERENCES planning_lines (goal_id, line_no) ON DELETE CASCADE,
    -- Replaying a sync can never add a second pickup or shopping line for one revision.
    UNIQUE (goal_id, line_no, line_revision, kind)
);

CREATE TABLE planning_receipts (
    workspace_id TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    goal_id      TEXT   NOT NULL REFERENCES planning_goals (goal_id) ON DELETE CASCADE,
    line_no      BIGINT NOT NULL,
    source_kind  TEXT   NOT NULL CHECK (source_kind IN ('pickup', 'trip')),
    source_id    TEXT   NOT NULL CHECK (length(source_id) BETWEEN 1 AND 64),
    quantity     BIGINT NOT NULL CHECK (quantity > 0),
    created_at   BIGINT NOT NULL,
    -- One external record is attributed to at most one requirement, ever.
    PRIMARY KEY (workspace_id, source_kind, source_id),
    FOREIGN KEY (goal_id, line_no) REFERENCES planning_lines (goal_id, line_no) ON DELETE CASCADE
);

CREATE TABLE planning_exports (
    goal_id         TEXT   NOT NULL REFERENCES planning_goals (goal_id) ON DELETE CASCADE,
    workspace_id    TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    idempotency_key TEXT   NOT NULL CHECK (length(idempotency_key) BETWEEN 1 AND 64),
    quantity        BIGINT NOT NULL CHECK (quantity > 0),
    created_at      BIGINT NOT NULL,
    PRIMARY KEY (goal_id, idempotency_key)
);
