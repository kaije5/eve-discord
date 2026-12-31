package pgstore

import "github.com/kaije5/eve-discord/backend/internal/platform/pg"

// Statements are literals, with the column lists written out: the SQL scan accepts no
// concatenation, so a changed column shows in the statement manifest.
var (
	lockWorkspace = pg.Static("planning.workspace.lock",
		`SELECT 1::bigint FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE`)
	lockGoal = pg.Static("planning.goals.lock",
		`SELECT state, version FROM planning_goals WHERE workspace_id = $1 AND goal_id = $2 FOR UPDATE`)
	countActive = pg.Static("planning.goals.count_active",
		`SELECT count(*) FROM planning_goals WHERE workspace_id = $1 AND state = 'active'`)
	insertGoal = pg.Static("planning.goals.insert",
		`INSERT INTO planning_goals (goal_id, workspace_id, name, product_type_id, units,
source_kind, source_character_id, location_id, state, next_line_no, version, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'active', $9, 1, $10, $10)`)
	insertLine = pg.Static("planning.lines.insert",
		`INSERT INTO planning_lines (goal_id, workspace_id, line_no, type_id, quantity, policy, build_goal, revision, active)
VALUES ($1, $2, $3, $4, $5, $6, $7, 1, 1)`)
	// The child goal of a build line: it must exist in this workspace, be active and make the part.
	buildChild = pg.Static("planning.lines.build_child",
		`SELECT product_type_id, state FROM planning_goals WHERE workspace_id = $1 AND goal_id = $2`)
	cycleEdges = pg.Static("planning.cycle.edges",
		`SELECT g.product_type_id AS product, l.type_id AS input
FROM planning_goals g JOIN planning_lines l ON l.goal_id = g.goal_id
WHERE g.workspace_id = $1 AND g.state = 'active' AND l.active = 1 AND g.goal_id <> $2`)
	goalProduct = pg.Static("planning.goals.product",
		`SELECT product_type_id FROM planning_goals WHERE goal_id = $1`)
	linesForEdit = pg.Static("planning.lines.for_edit",
		`SELECT line_no, type_id, quantity, policy, build_goal, revision, active
FROM planning_lines WHERE goal_id = $1 ORDER BY line_no`)
	changeLine = pg.Static("planning.lines.change",
		`UPDATE planning_lines SET quantity = $3, policy = $4, build_goal = $5, revision = revision + 1
WHERE goal_id = $1 AND line_no = $2`)
	nextLineNo = pg.Static("planning.goals.next_line_no",
		`UPDATE planning_goals SET next_line_no = next_line_no + 1 WHERE goal_id = $1 RETURNING next_line_no - 1`)
	retireLine = pg.Static("planning.lines.retire",
		`UPDATE planning_lines SET active = 0 WHERE goal_id = $1 AND line_no = $2`)
	supersedeAll = pg.Static("planning.suggestions.supersede_all",
		`UPDATE planning_suggestions SET status = 'superseded', updated_at = $2
WHERE goal_id = $1 AND status = 'open'`)
	supersedeLines = pg.Static("planning.suggestions.supersede_lines",
		`UPDATE planning_suggestions SET status = 'superseded', updated_at = $3
WHERE goal_id = $1 AND status = 'open' AND line_no = ANY($2)`)
	updateHeader = pg.Static("planning.goals.update_header",
		`UPDATE planning_goals SET name = $2, units = $3 WHERE goal_id = $1`)
	bumpGoal = pg.Static("planning.goals.bump",
		`UPDATE planning_goals SET version = version + 1, updated_at = $2 WHERE goal_id = $1`)
	replanLine = pg.Static("planning.lines.replan",
		`UPDATE planning_lines SET policy = $3, build_goal = NULL, revision = revision + 1
WHERE goal_id = $1 AND line_no = $2 AND active = 1`)
	closeMissed = pg.Static("planning.suggestions.close_missed",
		`UPDATE planning_suggestions SET status = 'replanned', updated_at = $3
WHERE goal_id = $1 AND line_no = $2 AND status = 'missed'`)
	planTaken = pg.Static("planning.goals.plan_taken",
		`SELECT count(*) FROM planning_goals
WHERE workspace_id = $1 AND plan_id = $2 AND goal_id <> $3 AND state IN ('active', 'completed')`)
	setPlan = pg.Static("planning.goals.set_plan",
		`UPDATE planning_goals SET plan_id = $2 WHERE goal_id = $1`)
	cancelGoal = pg.Static("planning.goals.cancel",
		`UPDATE planning_goals SET state = 'cancelled' WHERE goal_id = $1`)

	// Creation order decides who claims stock first. The goals of one tree are created in the same
	// millisecond, leaves first, so the tree's own position breaks the tie before the id does.
	snapGoals = pg.Static("planning.snapshot.goals",
		`SELECT g.goal_id, g.name, g.product_type_id, g.units, g.source_kind, g.source_character_id, g.location_id,
g.state, g.plan_id, g.consumed_at, g.delivered_output, g.version
FROM planning_goals g LEFT JOIN planning_tree_goals tg ON tg.goal_id = g.goal_id
WHERE g.workspace_id = $1 ORDER BY g.created_at, COALESCE(tg.position, 0), g.goal_id COLLATE "C"`)
	snapLines = pg.Static("planning.snapshot.lines",
		`SELECT goal_id, line_no, type_id, quantity, policy, build_goal, revision, active
FROM planning_lines WHERE workspace_id = $1 ORDER BY goal_id COLLATE "C", line_no`)
	snapSuggestions = pg.Static("planning.snapshot.suggestions",
		`SELECT suggestion_id, goal_id, line_no, line_revision, kind, type_id, quantity, status,
due_at, committed_at, received_baseline
FROM planning_suggestions WHERE workspace_id = $1
ORDER BY goal_id COLLATE "C", line_no, line_revision, kind`)
	snapReceipts = pg.Static("planning.snapshot.receipts",
		`SELECT goal_id, line_no, source_kind, source_id, quantity
FROM planning_receipts WHERE workspace_id = $1
ORDER BY goal_id COLLATE "C", line_no, source_id COLLATE "C"`)
	snapExports = pg.Static("planning.snapshot.exports",
		`SELECT goal_id, sum(quantity)::BIGINT AS total FROM planning_exports
WHERE workspace_id = $1 GROUP BY goal_id`)

	upsertReceipt = pg.Static("planning.receipts.upsert",
		`INSERT INTO planning_receipts (workspace_id, goal_id, line_no, source_kind, source_id, quantity, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (workspace_id, source_kind, source_id) DO UPDATE
SET quantity = GREATEST(planning_receipts.quantity, EXCLUDED.quantity)
WHERE planning_receipts.goal_id = EXCLUDED.goal_id AND planning_receipts.quantity < EXCLUDED.quantity`)
	markConsumed = pg.Static("planning.goals.mark_consumed",
		`UPDATE planning_goals SET consumed_at = $2 WHERE goal_id = $1 AND consumed_at IS NULL`)
	setOutput = pg.Static("planning.goals.set_output",
		`UPDATE planning_goals SET delivered_output = $2
WHERE goal_id = $1 AND delivered_output IS DISTINCT FROM $2`)
	completeGoal = pg.Static("planning.goals.complete",
		`UPDATE planning_goals SET state = 'completed' WHERE goal_id = $1 AND state = 'active'`)
	clearPlan = pg.Static("planning.goals.clear_plan",
		`UPDATE planning_goals SET plan_id = NULL WHERE goal_id = $1 AND plan_id IS NOT NULL`)
	// Inserts a new suggestion, rewrites one still open or reopens one the planner itself
	// superseded (suggestions switched back on). A committed, fulfilled, missed or replanned row
	// is never rewritten.
	upsertSuggestion = pg.Static("planning.suggestions.upsert",
		`INSERT INTO planning_suggestions (suggestion_id, goal_id, workspace_id, line_no, line_revision,
kind, type_id, quantity, status, due_at, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'open', $9, $10, $10)
ON CONFLICT (goal_id, line_no, line_revision, kind) DO UPDATE
SET quantity = EXCLUDED.quantity, due_at = EXCLUDED.due_at, status = 'open', updated_at = EXCLUDED.updated_at
WHERE planning_suggestions.status IN ('open', 'superseded')
AND (planning_suggestions.status = 'superseded'
OR planning_suggestions.quantity <> EXCLUDED.quantity
OR planning_suggestions.due_at IS DISTINCT FROM EXCLUDED.due_at)`)
	changeStatus = pg.Static("planning.suggestions.change_status",
		`UPDATE planning_suggestions SET status = $3, updated_at = $4
WHERE suggestion_id = $1 AND goal_id = $5 AND status = $2`)

	commitSuggestion = pg.Static("planning.suggestions.commit",
		`UPDATE planning_suggestions SET status = 'committed', committed_at = $3, updated_at = $3,
received_baseline = COALESCE((
SELECT sum(r.quantity)::BIGINT FROM planning_receipts r
WHERE r.goal_id = planning_suggestions.goal_id AND r.line_no = planning_suggestions.line_no
AND r.source_kind = CASE planning_suggestions.kind WHEN 'pickup' THEN 'pickup' ELSE 'trip' END), 0)
WHERE suggestion_id = $2 AND workspace_id = $1 AND status = 'open'
RETURNING goal_id`)
	suggestionStatus = pg.Static("planning.suggestions.status_of",
		`SELECT goal_id, status FROM planning_suggestions WHERE suggestion_id = $2 AND workspace_id = $1`)

	lockForExport = pg.Static("planning.goals.lock_for_export",
		`SELECT units, delivered_output FROM planning_goals WHERE workspace_id = $1 AND goal_id = $2 FOR UPDATE`)
	exportOfKey = pg.Static("planning.exports.of_key",
		`SELECT quantity FROM planning_exports WHERE goal_id = $1 AND idempotency_key = $2`)
	exportTotal = pg.Static("planning.exports.total",
		`SELECT COALESCE(sum(quantity), 0)::BIGINT FROM planning_exports WHERE goal_id = $1`)
	insertExport = pg.Static("planning.exports.insert",
		`INSERT INTO planning_exports (goal_id, workspace_id, idempotency_key, quantity, created_at)
VALUES ($1, $2, $3, $4, $5)`)

	// Trees take their tree goals and picks with them; the goals themselves go with eraseGoals.
	eraseTrees = pg.Static("planning.erase.trees",
		`DELETE FROM planning_trees WHERE workspace_id = $1`)
	eraseTreeSettings = pg.Static("planning.erase.tree_settings",
		`DELETE FROM planning_tree_settings WHERE workspace_id = $1`)
	eraseGoals = pg.Static("planning.erase.goals",
		`DELETE FROM planning_goals WHERE workspace_id = $1`)
)
