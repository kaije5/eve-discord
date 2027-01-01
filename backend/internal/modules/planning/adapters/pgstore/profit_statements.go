package pgstore

import "github.com/kaije5/eve-discord/backend/internal/platform/pg"

// The profit finder's statements (L04, ADR 0047). Every one names the workspace.
var (
	getProfitSettings = pg.Static("planning.profit_settings.get",
		`SELECT objective, price_basis, batch_runs, hub_station_ids, valuation_hub, build_source_kind,
build_source_character_id, build_location_id, facility_profile, min_margin_bp, exposure_cap_hundredths, version, fee_character_id
FROM planning_profit_settings WHERE workspace_id = $1`)
	profitSettingsVersion = pg.Static("planning.profit_settings.version",
		`SELECT version FROM planning_profit_settings WHERE workspace_id = $1`)
	insertProfitSettings = pg.Static("planning.profit_settings.insert",
		`INSERT INTO planning_profit_settings (workspace_id, objective, price_basis, batch_runs, hub_station_ids, valuation_hub,
build_source_kind, build_source_character_id, build_location_id, facility_profile, min_margin_bp, exposure_cap_hundredths, version, updated_at, fee_character_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 1, $13, $14)`)
	updateProfitSettings = pg.Static("planning.profit_settings.update",
		`UPDATE planning_profit_settings SET objective = $2, price_basis = $3, batch_runs = $4, hub_station_ids = $5, valuation_hub = $6,
build_source_kind = $7, build_source_character_id = $8, build_location_id = $9, facility_profile = $10, min_margin_bp = $11,
exposure_cap_hundredths = $12, version = version + 1, updated_at = $13, fee_character_id = $14
WHERE workspace_id = $1 AND version = $15`)

	profitWorkspaces = pg.Static("planning.profit_settings.workspaces",
		`SELECT workspace_id FROM planning_profit_settings WHERE cardinality(hub_station_ids) > 0 ORDER BY workspace_id`)

	listProfitWatch = pg.Static("planning.profit_watch.list",
		`SELECT product_type_id, assumed_me, assumed_te, added_at FROM planning_profit_watch
WHERE workspace_id = $1 ORDER BY added_at, product_type_id`)
	countProfitWatch = pg.Static("planning.profit_watch.count",
		`SELECT count(*), count(*) FILTER (WHERE product_type_id = $2) FROM planning_profit_watch WHERE workspace_id = $1`)
	upsertProfitWatch = pg.Static("planning.profit_watch.upsert",
		`INSERT INTO planning_profit_watch (workspace_id, product_type_id, assumed_me, assumed_te, added_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (workspace_id, product_type_id) DO UPDATE SET assumed_me = EXCLUDED.assumed_me, assumed_te = EXCLUDED.assumed_te`)
	deleteProfitWatch = pg.Static("planning.profit_watch.delete",
		`DELETE FROM planning_profit_watch WHERE workspace_id = $1 AND product_type_id = $2`)

	listProfitHidden = pg.Static("planning.profit_hidden.list",
		`SELECT blueprint_type_id FROM planning_profit_hidden WHERE workspace_id = $1 ORDER BY blueprint_type_id`)
	countProfitHidden = pg.Static("planning.profit_hidden.count",
		`SELECT count(*), count(*) FILTER (WHERE blueprint_type_id = $2) FROM planning_profit_hidden WHERE workspace_id = $1`)
	insertProfitHidden = pg.Static("planning.profit_hidden.insert",
		`INSERT INTO planning_profit_hidden (workspace_id, blueprint_type_id, hidden_at) VALUES ($1, $2, $3)
ON CONFLICT (workspace_id, blueprint_type_id) DO NOTHING`)
	deleteProfitHidden = pg.Static("planning.profit_hidden.delete",
		`DELETE FROM planning_profit_hidden WHERE workspace_id = $1 AND blueprint_type_id = $2`)

	listProfitDismissals = pg.Static("planning.profit_dismissals.list",
		`SELECT product_type_id, fingerprint, figure, dismissed_at FROM planning_profit_dismissals
WHERE workspace_id = $1 ORDER BY product_type_id`)
	countProfitDismissals = pg.Static("planning.profit_dismissals.count",
		`SELECT count(*), count(*) FILTER (WHERE product_type_id = $2) FROM planning_profit_dismissals WHERE workspace_id = $1`)
	upsertProfitDismissal = pg.Static("planning.profit_dismissals.upsert",
		`INSERT INTO planning_profit_dismissals (workspace_id, product_type_id, fingerprint, figure, dismissed_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (workspace_id, product_type_id) DO UPDATE
SET fingerprint = EXCLUDED.fingerprint, figure = EXCLUDED.figure, dismissed_at = EXCLUDED.dismissed_at`)
	deleteProfitDismissal = pg.Static("planning.profit_dismissals.delete",
		`DELETE FROM planning_profit_dismissals WHERE workspace_id = $1 AND product_type_id = $2`)

	listProfitSeen = pg.Static("planning.profit_seen.list",
		`SELECT product_type_id, invested, gross, fees, profit, profit_per_hour, observed_at, seen_at FROM planning_profit_seen
WHERE workspace_id = $1 AND product_type_id = ANY($2) ORDER BY product_type_id`)
	countProfitSeen = pg.Static("planning.profit_seen.count",
		`SELECT count(*), count(*) FILTER (WHERE product_type_id = $2) FROM planning_profit_seen WHERE workspace_id = $1`)
	dropOldestProfitSeen = pg.Static("planning.profit_seen.drop_oldest",
		`DELETE FROM planning_profit_seen WHERE workspace_id = $1 AND product_type_id = (
SELECT product_type_id FROM planning_profit_seen WHERE workspace_id = $1 ORDER BY seen_at, product_type_id LIMIT 1)`)
	upsertProfitSeen = pg.Static("planning.profit_seen.upsert",
		`INSERT INTO planning_profit_seen (workspace_id, product_type_id, invested, gross, fees, profit, profit_per_hour, observed_at, seen_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (workspace_id, product_type_id) DO UPDATE
SET invested = EXCLUDED.invested, gross = EXCLUDED.gross, fees = EXCLUDED.fees, profit = EXCLUDED.profit,
profit_per_hour = EXCLUDED.profit_per_hour, observed_at = EXCLUDED.observed_at, seen_at = EXCLUDED.seen_at`)

	// Account deletion: the rows of a workspace, one statement per table.
	eraseProfitSettings = pg.Static("planning.erase.profit_settings",
		`DELETE FROM planning_profit_settings WHERE workspace_id = $1`)
	eraseProfitWatch = pg.Static("planning.erase.profit_watch",
		`DELETE FROM planning_profit_watch WHERE workspace_id = $1`)
	eraseProfitHidden = pg.Static("planning.erase.profit_hidden",
		`DELETE FROM planning_profit_hidden WHERE workspace_id = $1`)
	eraseProfitDismissals = pg.Static("planning.erase.profit_dismissals",
		`DELETE FROM planning_profit_dismissals WHERE workspace_id = $1`)
	eraseProfitSeen = pg.Static("planning.erase.profit_seen",
		`DELETE FROM planning_profit_seen WHERE workspace_id = $1`)
)

// eraseProfit lists the erase statements of the profit tables.
var eraseProfit = []pg.Stmt{eraseProfitSettings, eraseProfitWatch, eraseProfitHidden, eraseProfitDismissals, eraseProfitSeen}
