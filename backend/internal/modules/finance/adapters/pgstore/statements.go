package pgstore

import "github.com/kaije5/eve-discord/backend/internal/platform/pg"

// Every statement filters on the workspace; another workspace's id answers "not found". The
// tables are the finance_ tables of migration 0020, shared with the Rust backend.
var (
	lockWorkspace = pg.Static("finance.workspace.lock",
		`SELECT 1::bigint FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE`)

	countLots      = pg.Static("finance.lots.count", `SELECT COUNT(*) FROM finance_lots WHERE workspace_id = $1`)
	countSales     = pg.Static("finance.sales.count", `SELECT COUNT(*) FROM finance_sales WHERE workspace_id = $1`)
	countTransfers = pg.Static("finance.transfers.count", `SELECT COUNT(*) FROM finance_transfers WHERE workspace_id = $1`)

	insertManualLot = pg.Static("finance.lots.insert_manual",
		`INSERT INTO finance_lots (lot_id, workspace_id, origin, character_id, type_id, quantity,
unit_cost, fees, location_id, acquired_at, category, note, version, author, created_at, updated_at)
VALUES ($1, $2, 'manual', $3, $4, $5, $6, $7, $8, $9, $10, $11, 1, $12, $13, $13)`)
	insertManualSale = pg.Static("finance.sales.insert_manual",
		`INSERT INTO finance_sales (sale_id, workspace_id, origin, character_id, type_id, quantity,
unit_price, fees_manual, fees_author, fees_at, location_id, sold_at, category, note,
version, author, created_at, updated_at)
VALUES ($1, $2, 'manual', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 1, $14, $15, $15)`)
	insertTransfer = pg.Static("finance.transfers.insert",
		`INSERT INTO finance_transfers (transfer_id, workspace_id, kind, from_character,
to_character, type_id, quantity, amount, moved_at, note, author, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`)

	insertJournal = pg.Static("finance.journal.insert",
		`INSERT INTO finance_journal (workspace_id, character_id, journal_id, ref_type, amount,
context_id, context_id_type, entry_at, first_seen_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (workspace_id, character_id, journal_id) DO NOTHING`)

	knownWalletLot = pg.Static("finance.lots.known_wallet",
		`SELECT 1::bigint FROM finance_lots WHERE workspace_id = $1 AND character_id = $2 AND source_ref = $3`)
	knownWalletSale = pg.Static("finance.sales.known_wallet",
		`SELECT 1::bigint FROM finance_sales WHERE workspace_id = $1 AND character_id = $2 AND source_ref = $3`)

	lotCandidates = pg.Static("finance.lots.adopt_candidates",
		`SELECT lot_id, character_id, acquired_at FROM finance_lots
WHERE workspace_id = $1 AND origin = 'manual' AND type_id = $2 AND quantity = $3
AND unit_cost = $4 AND (character_id IS NULL OR character_id = $5)
AND abs(acquired_at - $6::bigint) <= $7::bigint
FOR UPDATE`)
	saleCandidates = pg.Static("finance.sales.adopt_candidates",
		`SELECT sale_id, character_id, sold_at FROM finance_sales
WHERE workspace_id = $1 AND origin = 'manual' AND type_id = $2 AND quantity = $3
AND unit_price = $4 AND (character_id IS NULL OR character_id = $5)
AND abs(sold_at - $6::bigint) <= $7::bigint
FOR UPDATE`)

	lotTwins = pg.Static("finance.lots.twins",
		`SELECT character_id, source_ref FROM finance_lots
WHERE workspace_id = $1 AND origin = 'wallet' AND type_id = $2 AND quantity = $3
AND unit_cost = $4 AND ($5::bigint IS NULL OR character_id = $5::bigint)
AND abs(acquired_at - $6::bigint) <= $7::bigint`)
	saleTwins = pg.Static("finance.sales.twins",
		`SELECT character_id, source_ref FROM finance_sales
WHERE workspace_id = $1 AND origin = 'wallet' AND type_id = $2 AND quantity = $3
AND unit_price = $4 AND ($5::bigint IS NULL OR character_id = $5::bigint)
AND abs(sold_at - $6::bigint) <= $7::bigint`)

	adoptLot = pg.Static("finance.lots.adopt",
		`UPDATE finance_lots
SET origin = 'wallet', adopted = 1, character_id = $1, source_ref = $2,
journal_ref = $3, location_id = $4, acquired_at = $5,
version = version + 1, updated_at = $6
WHERE workspace_id = $7 AND lot_id = $8`)
	adoptSale = pg.Static("finance.sales.adopt",
		`UPDATE finance_sales
SET origin = 'wallet', adopted = 1, character_id = $1, source_ref = $2,
journal_ref = $3, location_id = $4, sold_at = $5,
version = version + 1, updated_at = $6
WHERE workspace_id = $7 AND sale_id = $8`)

	insertWalletLot = pg.Static("finance.lots.insert_wallet",
		`INSERT INTO finance_lots (lot_id, workspace_id, origin, character_id, source_ref,
journal_ref, type_id, quantity, unit_cost, fees, location_id, acquired_at,
version, author, created_at, updated_at)
VALUES ($1, $2, 'wallet', $3, $4, $5, $6, $7, $8, 0, $9, $10, 1, 'wallet', $11, $11)`)
	insertWalletSale = pg.Static("finance.sales.insert_wallet",
		`INSERT INTO finance_sales (sale_id, workspace_id, origin, character_id, source_ref,
journal_ref, type_id, quantity, unit_price, location_id, sold_at,
version, author, created_at, updated_at)
VALUES ($1, $2, 'wallet', $3, $4, $5, $6, $7, $8, $9, $10, 1, 'wallet', $11, $11)`)

	upsertSource = pg.Static("finance.sources.upsert",
		`INSERT INTO finance_sources (workspace_id, character_id, committed_at, observed_at,
skipped_invalid, skipped_other)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (workspace_id, character_id) DO UPDATE
SET committed_at = EXCLUDED.committed_at, observed_at = EXCLUDED.observed_at,
skipped_invalid = EXCLUDED.skipped_invalid, skipped_other = EXCLUDED.skipped_other`)

	allLots = pg.Static("finance.lots.all",
		`SELECT lot_id, origin, adopted, character_id, source_ref, type_id, quantity, unit_cost,
fees, location_id, acquired_at, category, note, version, author
FROM finance_lots WHERE workspace_id = $1 ORDER BY acquired_at, lot_id`)
	allSales = pg.Static("finance.sales.all",
		`SELECT sale_id, origin, adopted, character_id, source_ref, journal_ref, type_id, quantity,
unit_price, fees_manual, fees_author, fees_at, location_id, sold_at, category, note,
version, author
FROM finance_sales WHERE workspace_id = $1 ORDER BY sold_at, sale_id`)
	allJournal = pg.Static("finance.journal.all",
		`SELECT character_id, journal_id, ref_type, amount, context_id, context_id_type, entry_at
FROM finance_journal WHERE workspace_id = $1 ORDER BY entry_at, journal_id`)
	allTransfers = pg.Static("finance.transfers.all",
		`SELECT transfer_id, kind, from_character, to_character, type_id, quantity, amount,
moved_at, note, author
FROM finance_transfers WHERE workspace_id = $1 ORDER BY moved_at, transfer_id`)
	allSources = pg.Static("finance.sources.all",
		`SELECT character_id, committed_at, observed_at, skipped_invalid, skipped_other
FROM finance_sources WHERE workspace_id = $1 ORDER BY character_id`)

	classifyLot = pg.Static("finance.lots.classify",
		`UPDATE finance_lots SET category = $1, version = version + 1, updated_at = $2
WHERE workspace_id = $3 AND lot_id = $4 AND version = $5`)
	classifySale = pg.Static("finance.sales.classify",
		`UPDATE finance_sales SET category = $1, version = version + 1, updated_at = $2
WHERE workspace_id = $3 AND sale_id = $4 AND version = $5`)
	lotExists = pg.Static("finance.lots.exists",
		`SELECT 1::bigint FROM finance_lots WHERE workspace_id = $1 AND lot_id = $2`)
	saleExists = pg.Static("finance.sales.exists",
		`SELECT 1::bigint FROM finance_sales WHERE workspace_id = $1 AND sale_id = $2`)
	setSaleFees = pg.Static("finance.sales.set_fees",
		`UPDATE finance_sales
SET fees_manual = $1, fees_author = $2, fees_at = $3, version = version + 1, updated_at = $3
WHERE workspace_id = $4 AND sale_id = $5 AND version = $6`)

	deleteManualLot = pg.Static("finance.lots.delete_manual",
		`DELETE FROM finance_lots WHERE workspace_id = $1 AND lot_id = $2 AND origin = 'manual'`)
	deleteManualSale = pg.Static("finance.sales.delete_manual",
		`DELETE FROM finance_sales WHERE workspace_id = $1 AND sale_id = $2 AND origin = 'manual'`)
	deleteTransfer = pg.Static("finance.transfers.delete",
		`DELETE FROM finance_transfers WHERE workspace_id = $1 AND transfer_id = $2`)

	purgeWalletLots = pg.Static("finance.lots.purge_wallet",
		`DELETE FROM finance_lots
WHERE workspace_id = $1 AND character_id = $2 AND origin = 'wallet' AND adopted = 0`)
	purgeWalletSales = pg.Static("finance.sales.purge_wallet",
		`DELETE FROM finance_sales
WHERE workspace_id = $1 AND character_id = $2 AND origin = 'wallet' AND adopted = 0`)
	revertAdoptedLots = pg.Static("finance.lots.revert_adopted",
		`UPDATE finance_lots
SET origin = 'manual', adopted = 0, character_id = NULL, source_ref = NULL,
journal_ref = NULL, version = version + 1
WHERE workspace_id = $1 AND character_id = $2 AND origin = 'wallet' AND adopted = 1`)
	revertAdoptedSales = pg.Static("finance.sales.revert_adopted",
		`UPDATE finance_sales
SET origin = 'manual', adopted = 0, character_id = NULL, source_ref = NULL,
journal_ref = NULL, version = version + 1
WHERE workspace_id = $1 AND character_id = $2 AND origin = 'wallet' AND adopted = 1`)
	purgeJournal = pg.Static("finance.journal.purge",
		`DELETE FROM finance_journal WHERE workspace_id = $1 AND character_id = $2`)
	purgeSource = pg.Static("finance.sources.purge",
		`DELETE FROM finance_sources WHERE workspace_id = $1 AND character_id = $2`)

	eraseLots      = pg.Static("finance.lots.erase", `DELETE FROM finance_lots WHERE workspace_id = $1`)
	eraseSales     = pg.Static("finance.sales.erase", `DELETE FROM finance_sales WHERE workspace_id = $1`)
	eraseJournal   = pg.Static("finance.journal.erase", `DELETE FROM finance_journal WHERE workspace_id = $1`)
	eraseTransfers = pg.Static("finance.transfers.erase", `DELETE FROM finance_transfers WHERE workspace_id = $1`)
	eraseSources   = pg.Static("finance.sources.erase", `DELETE FROM finance_sources WHERE workspace_id = $1`)
)
