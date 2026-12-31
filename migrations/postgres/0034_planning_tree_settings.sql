-- L03: per workspace market settings of the build planner: the hubs prices are compared at (at most
-- eight), the hub owned inputs are valued at, and an optional hauling rate in hundredths of ISK per
-- cubic metre. No rate means hauling is not counted (ADR 0046).

CREATE TABLE planning_tree_settings (
    workspace_id           TEXT   PRIMARY KEY
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    hub_station_ids        BIGINT[] NOT NULL CHECK (cardinality(hub_station_ids) BETWEEN 1 AND 8),
    valuation_hub          BIGINT NOT NULL CHECK (valuation_hub >= 0),
    hauling_rate_hundredths BIGINT CHECK (hauling_rate_hundredths IS NULL OR hauling_rate_hundredths >= 0),
    updated_at             BIGINT NOT NULL,
    -- The valuation hub is one of the hubs.
    CHECK (valuation_hub = ANY (hub_station_ids))
);
