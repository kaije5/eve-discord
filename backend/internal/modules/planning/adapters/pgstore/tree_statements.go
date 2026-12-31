package pgstore

import "github.com/kaije5/eve-discord/backend/internal/platform/pg"

var (
	lockTree = pg.Static("planning.trees.lock",
		`SELECT state, version FROM planning_trees WHERE workspace_id = $1 AND tree_id = $2 FOR UPDATE`)
	countActiveTrees = pg.Static("planning.trees.count_active",
		`SELECT count(*) FROM planning_trees WHERE workspace_id = $1 AND state = 'active'`)
	insertTree = pg.Static("planning.trees.insert",
		`INSERT INTO planning_trees (tree_id, workspace_id, root_type_id, units, source_kind, source_character_id,
location_id, state, version, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'active', 1, $8, $8)`)
	bumpTree = pg.Static("planning.trees.bump",
		`UPDATE planning_trees SET version = version + 1, updated_at = $2 WHERE tree_id = $1`)
	cancelTree = pg.Static("planning.trees.cancel",
		`UPDATE planning_trees SET state = 'cancelled' WHERE tree_id = $1`)
	insertTreeGoal = pg.Static("planning.tree_goals.insert",
		`INSERT INTO planning_tree_goals (tree_id, goal_id, workspace_id, node_type_id, depth, position)
VALUES ($1, $2, $3, $4, $5, (SELECT COALESCE(max(position), 0) + 1 FROM planning_tree_goals WHERE tree_id = $1))`)

	upsertPick = pg.Static("planning.tree_picks.upsert",
		`INSERT INTO planning_tree_picks (tree_id, workspace_id, node_type_id, source_kind, source_character_id, location_id, free_units, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (tree_id, node_type_id) DO UPDATE
SET source_kind = EXCLUDED.source_kind, source_character_id = EXCLUDED.source_character_id,
location_id = EXCLUDED.location_id, free_units = EXCLUDED.free_units, created_at = EXCLUDED.created_at`)
	deletePicks = pg.Static("planning.tree_picks.delete",
		`DELETE FROM planning_tree_picks WHERE tree_id = $1 AND workspace_id = $2 AND node_type_id = ANY($3)`)

	deleteTreeGoal = pg.Static("planning.tree_goals.delete",
		`DELETE FROM planning_tree_goals WHERE tree_id = $1 AND goal_id = $2 AND workspace_id = $3`)

	getSettings = pg.Static("planning.tree_settings.get",
		`SELECT hub_station_ids, valuation_hub, hauling_rate_hundredths, facility_profile FROM planning_tree_settings WHERE workspace_id = $1`)
	putSettings = pg.Static("planning.tree_settings.put",
		`INSERT INTO planning_tree_settings (workspace_id, hub_station_ids, valuation_hub, hauling_rate_hundredths, facility_profile, updated_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (workspace_id) DO UPDATE
SET hub_station_ids = EXCLUDED.hub_station_ids, valuation_hub = EXCLUDED.valuation_hub,
hauling_rate_hundredths = EXCLUDED.hauling_rate_hundredths, facility_profile = EXCLUDED.facility_profile,
updated_at = EXCLUDED.updated_at`)
	putDefaultSettings = pg.Static("planning.tree_settings.put_default",
		`INSERT INTO planning_tree_settings (workspace_id, hub_station_ids, valuation_hub, hauling_rate_hundredths, facility_profile, updated_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (workspace_id) DO NOTHING`)
	activeTreesAll = pg.Static("planning.trees.active_all",
		`SELECT workspace_id, tree_id FROM planning_trees WHERE state = 'active'
ORDER BY workspace_id COLLATE "C", created_at, tree_id COLLATE "C"`)

	listTrees = pg.Static("planning.trees.list",
		`SELECT t.tree_id, t.root_type_id, t.units, t.source_kind, t.source_character_id, t.location_id, t.state, t.version,
(SELECT count(*) FROM planning_tree_goals g WHERE g.tree_id = t.tree_id), t.created_at, t.updated_at
FROM planning_trees t WHERE t.workspace_id = $1 ORDER BY t.created_at DESC, t.tree_id COLLATE "C" DESC LIMIT $2`)

	snapTrees = pg.Static("planning.snapshot.trees",
		`SELECT tree_id, root_type_id, units, source_kind, source_character_id, location_id, state, version
FROM planning_trees WHERE workspace_id = $1 ORDER BY created_at, tree_id COLLATE "C"`)
	snapTreeGoals = pg.Static("planning.snapshot.tree_goals",
		`SELECT tree_id, goal_id, node_type_id, depth, position
FROM planning_tree_goals WHERE workspace_id = $1 ORDER BY tree_id COLLATE "C", position`)
	snapTreePicks = pg.Static("planning.snapshot.tree_picks",
		`SELECT tree_id, node_type_id, source_kind, source_character_id, location_id, free_units
FROM planning_tree_picks WHERE workspace_id = $1 ORDER BY tree_id COLLATE "C", node_type_id`)
)
