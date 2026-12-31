-- L03 build planner (ADR 0046). A tree groups the goals of one build: the root product, how many
-- units, and where it is built. Planning owns 0030 to 0039; this is the first of the tree tables.
-- No price is stored here: a tree is re-priced on every read. Rows go with their workspace.

CREATE TABLE planning_trees (
    tree_id             TEXT   PRIMARY KEY
        CHECK (length(tree_id) = 32 AND tree_id !~ '[^0-9a-f]'),
    workspace_id        TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    root_type_id        BIGINT NOT NULL CHECK (root_type_id >= 0),
    units               BIGINT NOT NULL CHECK (units > 0),
    source_kind         TEXT   NOT NULL CHECK (source_kind IN ('character', 'manual')),
    source_character_id BIGINT CHECK (source_character_id IS NULL OR source_character_id >= 0),
    location_id         BIGINT NOT NULL CHECK (location_id >= 0),
    state               TEXT   NOT NULL CHECK (state IN ('active', 'cancelled')),
    version             BIGINT NOT NULL CHECK (version >= 1),
    created_at          BIGINT NOT NULL,
    updated_at          BIGINT NOT NULL,
    CHECK ((source_kind = 'character') = (source_character_id IS NOT NULL))
);
CREATE INDEX planning_trees_workspace ON planning_trees (workspace_id, created_at, tree_id);

-- The goals of a tree, one per node set to build. A goal belongs to at most one tree.
-- position is the creation order: leaves first, so a parent never claims stock a child needs.
CREATE TABLE planning_tree_goals (
    tree_id      TEXT   NOT NULL REFERENCES planning_trees (tree_id) ON DELETE CASCADE,
    goal_id      TEXT   NOT NULL UNIQUE REFERENCES planning_goals (goal_id) ON DELETE CASCADE,
    workspace_id TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    node_type_id BIGINT NOT NULL CHECK (node_type_id >= 0),
    depth        BIGINT NOT NULL CHECK (depth BETWEEN 0 AND 8),
    position     BIGINT NOT NULL CHECK (position >= 1),
    PRIMARY KEY (tree_id, goal_id),
    -- A part is built once per tree, and two goals never take the same place in the order.
    UNIQUE (tree_id, node_type_id),
    UNIQUE (tree_id, position)
);
