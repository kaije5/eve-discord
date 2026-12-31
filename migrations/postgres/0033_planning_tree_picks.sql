-- L03: the pilot's override of which stock group supplies a node. It records the free units it was
-- made against, so a later refresh can drop it when the evidence changes (ADR 0046).

CREATE TABLE planning_tree_picks (
    tree_id             TEXT   NOT NULL REFERENCES planning_trees (tree_id) ON DELETE CASCADE,
    workspace_id        TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    node_type_id        BIGINT NOT NULL CHECK (node_type_id >= 0),
    source_kind         TEXT   NOT NULL CHECK (source_kind IN ('character', 'manual')),
    source_character_id BIGINT CHECK (source_character_id IS NULL OR source_character_id >= 0),
    location_id         BIGINT NOT NULL CHECK (location_id >= 0),
    free_units          BIGINT NOT NULL CHECK (free_units >= 0),
    created_at          BIGINT NOT NULL,
    -- One override per node of a tree.
    PRIMARY KEY (tree_id, node_type_id),
    CHECK ((source_kind = 'character') = (source_character_id IS NOT NULL))
);
