// Package pgstore is the PostgreSQL adapter of contracts. It owns the contracts_* tables. Every
// query is scoped to a workspace: another workspace's id answers "not found". The workspace row
// is locked (FOR NO KEY UPDATE) before a sync, a manual add, a purge or an erase, so those cannot
// interleave with one another or with a workspace deletion; reads use one REPEATABLE READ
// snapshot, so an obligation never comes back with the items or evidence of another version.
// Nothing here logs contract data, and no transaction spans a network call.
package pgstore

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

const (
	// pruneAfter: imported contracts in a closed or settled state are dropped this long after ESI
	// last listed them.
	pruneAfter = 60 * 86_400_000
	// reminderLease is how long a claimed reminder stays reserved for the runner that took it.
	reminderLease = 10 * 60_000
)

var (
	lockWorkspace = pg.Static("contracts.workspace.lock",
		`SELECT 1::bigint FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE`)

	loadStored = pg.Static("contracts.obligations.load_stored",
		`SELECT obligation_id, role, status, title, start_location_id, end_location_id, isk_in,
isk_out, collateral, volume_micro_m3, expires_at, accepted_at, completed_at,
days_to_complete, deadline_at, items_state, evidence_conflict, vanished
FROM contracts_obligations
WHERE workspace_id = $1 AND character_id = $2 AND contract_id = $3`)
	insertImported = pg.Static("contracts.obligations.insert_imported",
		`INSERT INTO contracts_obligations
(obligation_id, workspace_id, origin, character_id, contract_id, kind, role, status, title,
start_location_id, end_location_id, isk_in, isk_out, collateral, volume_micro_m3,
issued_at, expires_at, accepted_at, completed_at, days_to_complete, deadline_at,
items_state, version, author, created_at, updated_at, last_seen_at)
VALUES ($1, $2, 'esi', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, 1, 'esi',
$22, $23, $24)`)
	touchSeen = pg.Static("contracts.obligations.touch_seen",
		`UPDATE contracts_obligations SET last_seen_at = $1 WHERE obligation_id = $2`)
	updateImported = pg.Static("contracts.obligations.update_imported",
		`UPDATE contracts_obligations SET role = $1, status = $2, title = $3, start_location_id = $4,
end_location_id = $5, isk_in = $6, isk_out = $7, collateral = $8, volume_micro_m3 = $9,
expires_at = $10, accepted_at = $11, completed_at = $12, days_to_complete = $13,
deadline_at = $14, items_state = $15, evidence_conflict = $16, vanished = 0,
version = version + 1, updated_at = $17, last_seen_at = $18
WHERE obligation_id = $19`)
	deleteItems = pg.Static("contracts.items.delete", `DELETE FROM contracts_items WHERE obligation_id = $1`)
	insertItem  = pg.Static("contracts.items.insert",
		`INSERT INTO contracts_items (obligation_id, line, type_id, quantity, side, kind)
VALUES ($1, $2, $3, $4, $5, $6)`)
	insertEvidence = pg.Static("contracts.evidence.insert",
		`INSERT INTO contracts_evidence (obligation_id, kind, actor_id, at, first_seen_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (obligation_id, kind) DO NOTHING`)
	readEvidence = pg.Static("contracts.evidence.read_one",
		`SELECT actor_id, at FROM contracts_evidence WHERE obligation_id = $1 AND kind = $2`)
	markVanished = pg.Static("contracts.obligations.mark_vanished",
		`UPDATE contracts_obligations
SET vanished = 1, version = version + 1, updated_at = $1
WHERE workspace_id = $2 AND character_id = $3 AND origin = 'esi' AND vanished = 0
AND status IN ('outstanding', 'in_progress') AND last_seen_at < $4`)
	pruneImported = pg.Static("contracts.obligations.prune",
		`DELETE FROM contracts_obligations
WHERE workspace_id = $1 AND character_id = $2 AND origin = 'esi'
AND status IN ('finished', 'closed') AND last_seen_at < $3`)
	upsertSource = pg.Static("contracts.sources.upsert",
		`INSERT INTO contracts_sources
(workspace_id, character_id, committed_at, observed_at, skipped_invalid, skipped_other)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (workspace_id, character_id) DO UPDATE SET
committed_at = excluded.committed_at, observed_at = excluded.observed_at,
skipped_invalid = excluded.skipped_invalid, skipped_other = excluded.skipped_other`)

	itemStates = pg.Static("contracts.obligations.item_states",
		`SELECT contract_id, items_state FROM contracts_obligations
WHERE workspace_id = $1 AND character_id = $2 AND origin = 'esi'`)
	listObligations = pg.Static("contracts.obligations.list",
		`SELECT o.obligation_id, o.workspace_id, o.origin, o.character_id,
o.contract_id, o.kind, o.role, o.status, o.title, o.start_location_id, o.end_location_id,
o.isk_in, o.isk_out, o.collateral, o.volume_micro_m3, o.issued_at, o.expires_at,
o.accepted_at, o.completed_at, o.days_to_complete, o.deadline_at, o.items_state,
o.evidence_conflict, o.vanished, o.version, o.author, o.updated_at, o.last_seen_at,
r.acknowledged_version
FROM contracts_obligations o
LEFT JOIN contracts_reviews r ON r.obligation_id = o.obligation_id WHERE o.workspace_id = $1
ORDER BY o.deadline_at NULLS LAST, o.updated_at DESC, o.obligation_id COLLATE "C"`)
	getObligation = pg.Static("contracts.obligations.get",
		`SELECT o.obligation_id, o.workspace_id, o.origin, o.character_id,
o.contract_id, o.kind, o.role, o.status, o.title, o.start_location_id, o.end_location_id,
o.isk_in, o.isk_out, o.collateral, o.volume_micro_m3, o.issued_at, o.expires_at,
o.accepted_at, o.completed_at, o.days_to_complete, o.deadline_at, o.items_state,
o.evidence_conflict, o.vanished, o.version, o.author, o.updated_at, o.last_seen_at,
r.acknowledged_version
FROM contracts_obligations o
LEFT JOIN contracts_reviews r ON r.obligation_id = o.obligation_id WHERE o.workspace_id = $1 AND o.obligation_id = $2`)
	readItems = pg.Static("contracts.items.read",
		`SELECT i.obligation_id, i.type_id, i.quantity, i.side, i.kind
FROM contracts_items i JOIN contracts_obligations o ON o.obligation_id = i.obligation_id
WHERE o.workspace_id = $1 ORDER BY i.obligation_id COLLATE "C", i.line`)
	readAllEvidence = pg.Static("contracts.evidence.read",
		`SELECT e.obligation_id, e.kind, e.actor_id, e.at, e.first_seen_at
FROM contracts_evidence e JOIN contracts_obligations o ON o.obligation_id = e.obligation_id
WHERE o.workspace_id = $1 ORDER BY e.obligation_id COLLATE "C", e.kind COLLATE "C"`)
	readSources = pg.Static("contracts.sources.read",
		`SELECT character_id, committed_at, observed_at, skipped_invalid, skipped_other
FROM contracts_sources WHERE workspace_id = $1 ORDER BY character_id`)
	allWorkspaces = pg.Static("contracts.workspaces.list",
		`SELECT workspace_id FROM accounts_workspaces ORDER BY workspace_id`)

	countManual = pg.Static("contracts.manual.count",
		`SELECT COUNT(*) FROM contracts_obligations WHERE workspace_id = $1 AND origin = 'manual'`)
	insertManual = pg.Static("contracts.manual.insert",
		`INSERT INTO contracts_obligations
(obligation_id, workspace_id, origin, kind, status, title, start_location_id,
end_location_id, isk_in, isk_out, collateral, volume_micro_m3, expires_at,
deadline_at, items_state, version, author, created_at, updated_at)
VALUES ($1, $2, 'manual', $3, 'outstanding', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 1, $14, $15, $16)`)
	setManualStatus = pg.Static("contracts.manual.set_status",
		`UPDATE contracts_obligations
SET status = $1, deadline_at = CASE WHEN $2::boolean THEN expires_at ELSE NULL END,
version = version + 1, updated_at = $3
WHERE workspace_id = $4 AND obligation_id = $5 AND origin = 'manual' AND version = $6`)
	deleteManual = pg.Static("contracts.manual.delete",
		`DELETE FROM contracts_obligations
WHERE workspace_id = $1 AND obligation_id = $2 AND origin = 'manual' AND version = $3`)
	manualExists = pg.Static("contracts.manual.exists",
		`SELECT 1::bigint FROM contracts_obligations
WHERE workspace_id = $1 AND obligation_id = $2 AND origin = 'manual'`)
	lockForReview = pg.Static("contracts.review.lock",
		`SELECT version, status FROM contracts_obligations
WHERE workspace_id = $1 AND obligation_id = $2 FOR UPDATE`)
	upsertReview = pg.Static("contracts.review.upsert",
		`INSERT INTO contracts_reviews (obligation_id, acknowledged_version, acknowledged_at, author)
VALUES ($1, $2, $3, $4)
ON CONFLICT (obligation_id) DO UPDATE SET
acknowledged_version = excluded.acknowledged_version,
acknowledged_at = excluded.acknowledged_at, author = excluded.author`)

	enqueueReminders = pg.Static("contracts.reminders.enqueue",
		`INSERT INTO contracts_reminders
(reminder_id, workspace_id, obligation_id, deadline_at, threshold_secs, state, created_at)
SELECT replace(gen_random_uuid()::text, '-', ''), workspace_id, obligation_id, deadline_at,
CASE WHEN deadline_at - $1 <= 7200000 THEN 7200 ELSE 86400 END, 'pending', $1
FROM contracts_obligations
WHERE status IN ('outstanding', 'in_progress') AND vanished = 0
AND (role IS NULL OR role <> 'assignee')
AND deadline_at IS NOT NULL AND deadline_at > $1
AND deadline_at - $1 <= 86400000
ON CONFLICT (obligation_id, deadline_at, threshold_secs) DO NOTHING`)
	claimReminders = pg.Static("contracts.reminders.claim",
		`UPDATE contracts_reminders SET resolved_at = $1::bigint + $2::bigint
WHERE reminder_id IN (
SELECT reminder_id FROM contracts_reminders
WHERE state = 'pending' AND (resolved_at IS NULL OR resolved_at <= $1)
ORDER BY created_at, reminder_id COLLATE "C" LIMIT $3
FOR UPDATE SKIP LOCKED)
RETURNING reminder_id`)
	readClaimed = pg.Static("contracts.reminders.read_claimed",
		`SELECT r.reminder_id, r.workspace_id, r.deadline_at, r.threshold_secs, o.title,
CASE WHEN o.vanished = 0 AND (o.role IS NULL OR o.role <> 'assignee')
THEN o.deadline_at END, o.status
FROM contracts_reminders r
JOIN contracts_obligations o ON o.obligation_id = r.obligation_id
WHERE r.reminder_id = ANY($1)
ORDER BY r.created_at, r.reminder_id COLLATE "C"`)
	releaseReminder = pg.Static("contracts.reminders.release",
		`UPDATE contracts_reminders SET resolved_at = NULL WHERE reminder_id = $1 AND state = 'pending'`)
	resolveReminder = pg.Static("contracts.reminders.resolve",
		`UPDATE contracts_reminders SET state = CASE WHEN $1::boolean THEN 'sent' ELSE 'skipped' END,
resolved_at = $2
WHERE reminder_id = $3 AND state = 'pending'`)

	purgeObligations = pg.Static("contracts.purge.obligations",
		`DELETE FROM contracts_obligations WHERE workspace_id = $1 AND character_id = $2 AND origin = 'esi'`)
	purgeSource = pg.Static("contracts.purge.source",
		`DELETE FROM contracts_sources WHERE workspace_id = $1 AND character_id = $2`)
	eraseObligations = pg.Static("contracts.erase.obligations", `DELETE FROM contracts_obligations WHERE workspace_id = $1`)
	eraseReminders   = pg.Static("contracts.erase.reminders", `DELETE FROM contracts_reminders WHERE workspace_id = $1`)
	eraseSources     = pg.Static("contracts.erase.sources", `DELETE FROM contracts_sources WHERE workspace_id = $1`)
)

// Store implements the application's Store and ReminderStore.
type Store struct {
	db  *pg.Pool
	ids id.Generator
}

var (
	_ application.Store         = (*Store)(nil)
	_ application.ReminderStore = (*Store)(nil)
)

// New returns the store. ids makes obligation and reminder identifiers.
func New(db *pg.Pool, ids id.Generator) *Store { return &Store{db: db, ids: ids} }

// answer passes the failures the use cases expect through unchanged and classifies the rest as
// transient storage failures. The text names no contract; the cause stays in the chain for logs.
func answer(err error) error {
	var invalid application.Invalid
	switch {
	case err == nil, fault.IsCancellation(err):
		return err
	case errors.Is(err, application.ErrNotFound), errors.Is(err, application.ErrConflict), errors.As(err, &invalid):
		return err
	}
	var f *fault.Error
	if errors.As(err, &f) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, "contracts storage failure", err)
}

func i64(v uint64) (int64, error) {
	if v > 1<<63-1 {
		return 0, errors.New("value out of range")
	}
	return int64(v), nil
}

func u64(v int64) (uint64, error) {
	if v < 0 {
		return 0, errors.New("value out of range")
	}
	return uint64(v), nil
}

func optI64(v *uint64) (*int64, error) {
	if v == nil {
		return nil, nil
	}
	n, err := i64(*v)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func optU64(v *int64) (*uint64, error) {
	if v == nil {
		return nil, nil
	}
	n, err := u64(*v)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func optMs(v *clock.Millis) *int64 {
	if v == nil {
		return nil
	}
	n := int64(*v)
	return &n
}

func fromMs(v *int64) *clock.Millis {
	if v == nil {
		return nil
	}
	m := clock.Millis(*v)
	return &m
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func price(v int64) (money.Price, error) { return money.NewPrice(v) }

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalInt(stored *int64, want *int64) bool { return equalPtr(stored, want) }

// lock takes the workspace row so that writers of one workspace run one after the other, whether
// they sync, add entries, purge or erase. FOR NO KEY UPDATE does not block the foreign-key checks
// of inserts into child tables, but it does block a delete of the workspace, so a workspace
// erased meanwhile is seen as gone. It reports whether the workspace exists.
func lock(ctx context.Context, tx *pg.Tx, ws id.Workspace) (bool, error) {
	var one int64
	err := tx.QueryRow(ctx, lockWorkspace, ws.String()).Scan(&one)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, pg.ErrNoRows):
		return false, nil
	}
	return false, err
}

func deadlineOf(c application.Imported) *clock.Millis {
	return domain.DeadlineOf(c.Kind, c.Status, c.ExpiresAt, c.AcceptedAt, c.DaysToComplete)
}

// stored is the stored copy of an ESI contract: what decides whether a sighting changed anything.
type stored struct {
	obligationID                        string
	role, status, title                 string
	start, end                          *int64
	iskIn, iskOut, collateral           int64
	volume                              *int64
	expires                             *int64
	accepted, completed, days, deadline *int64
	itemsState                          string
	evidenceConflict, vanished          int64
}

func (s *Store) writeItems(ctx context.Context, tx *pg.Tx, obligationID string, items []application.NewItem) error {
	if _, err := tx.Exec(ctx, deleteItems, obligationID); err != nil {
		return err
	}
	for line, it := range items {
		if _, err := tx.Exec(ctx, insertItem, obligationID, int64(line), int64(it.Type), int64(it.Quantity), it.Side.String(), it.Kind.String()); err != nil {
			return err
		}
	}
	return nil
}

// recordEvidence records one piece of evidence. It returns true when a stored piece contradicts
// the sighting.
func recordEvidence(ctx context.Context, tx *pg.Tx, obligationID string, kind domain.EvidenceKind, actor uint64, at, now clock.Millis) (bool, error) {
	a, err := i64(actor)
	if err != nil {
		return false, err
	}
	n, err := tx.Exec(ctx, insertEvidence, obligationID, kind.String(), a, int64(at), int64(now))
	if err != nil {
		return false, err
	}
	if n == 1 {
		return false, nil
	}
	var storedActor, storedAt int64
	if err := tx.QueryRow(ctx, readEvidence, obligationID, kind.String()).Scan(&storedActor, &storedAt); err != nil {
		return false, err
	}
	return storedActor != a || storedAt != int64(at), nil
}

func recordAllEvidence(ctx context.Context, tx *pg.Tx, obligationID string, c application.Imported, now clock.Millis) (bool, error) {
	conflict := false
	if c.AcceptedAt != nil && c.AcceptorID != 0 {
		bad, err := recordEvidence(ctx, tx, obligationID, domain.Accepted, c.AcceptorID, *c.AcceptedAt, now)
		if err != nil {
			return false, err
		}
		conflict = conflict || bad
	}
	if c.CompletedAt != nil && c.AcceptorID != 0 {
		bad, err := recordEvidence(ctx, tx, obligationID, domain.Completed, c.AcceptorID, *c.CompletedAt, now)
		if err != nil {
			return false, err
		}
		conflict = conflict || bad
	}
	return conflict, nil
}

type importedColumns struct {
	start, end, volume  *int64
	accepted, completed *int64
	days, deadline      *int64
}

func columnsOf(c application.Imported) (importedColumns, error) {
	var out importedColumns
	var err error
	if out.start, err = optI64(c.StartLocationID); err != nil {
		return out, err
	}
	if out.end, err = optI64(c.EndLocationID); err != nil {
		return out, err
	}
	if out.volume, err = optI64(c.VolumeMicroM3); err != nil {
		return out, err
	}
	out.accepted, out.completed = optMs(c.AcceptedAt), optMs(c.CompletedAt)
	if c.DaysToComplete != nil {
		d := int64(*c.DaysToComplete)
		out.days = &d
	}
	out.deadline = optMs(deadlineOf(c))
	return out, nil
}

func (s *Store) insertImported(ctx context.Context, tx *pg.Tx, ws id.Workspace, character int64, c application.Imported, now clock.Millis) error {
	oid := s.ids.Hex()
	contract, err := i64(c.ContractID)
	if err != nil {
		return err
	}
	cols, err := columnsOf(c)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, insertImported, oid, ws.String(), character, contract, c.Kind.String(), c.Role.String(), c.Status.String(), c.Title,
		cols.start, cols.end, c.IskIn.Hundredths(), c.IskOut.Hundredths(), c.Collateral.Hundredths(), cols.volume,
		int64(c.IssuedAt), int64(c.ExpiresAt), cols.accepted, cols.completed, cols.days, cols.deadline,
		c.ItemsState.String(), int64(now), int64(now), int64(now)); err != nil {
		return err
	}
	if err := s.writeItems(ctx, tx, oid, c.Items); err != nil {
		return err
	}
	// A new row has no earlier evidence to contradict, so there is no conflict to flag.
	_, err = recordAllEvidence(ctx, tx, oid, c, now)
	return err
}

// updateImported applies a sighting to the stored copy. It reports whether anything material
// changed.
func (s *Store) updateImported(ctx context.Context, tx *pg.Tx, st stored, c application.Imported, now clock.Millis) (bool, error) {
	conflict, err := recordAllEvidence(ctx, tx, st.obligationID, c, now)
	if err != nil {
		return false, err
	}
	// Items are read once; a later run that did not read them leaves what is known.
	storedState, ok := domain.ParseItemsState(st.itemsState)
	if !ok {
		return false, errors.New("unknown items state")
	}
	state := c.ItemsState
	if (storedState == domain.ItemsKnown || storedState == domain.ItemsHidden) && c.ItemsState == domain.ItemsPending ||
		storedState == domain.ItemsKnown && c.ItemsState == domain.ItemsHidden {
		state = storedState
	}
	replaceItems := state == domain.ItemsKnown && storedState != domain.ItemsKnown
	cols, err := columnsOf(c)
	if err != nil {
		return false, err
	}
	expires := int64(c.ExpiresAt)
	newConflict := flag(st.evidenceConflict == 1 || conflict)
	changed := st.role != c.Role.String() || st.status != c.Status.String() || st.title != c.Title ||
		!equalInt(st.start, cols.start) || !equalInt(st.end, cols.end) ||
		st.iskIn != c.IskIn.Hundredths() || st.iskOut != c.IskOut.Hundredths() || st.collateral != c.Collateral.Hundredths() ||
		!equalInt(st.volume, cols.volume) || !equalInt(st.expires, &expires) ||
		!equalInt(st.accepted, cols.accepted) || !equalInt(st.completed, cols.completed) ||
		!equalInt(st.days, cols.days) || !equalInt(st.deadline, cols.deadline) ||
		state != storedState || newConflict != st.evidenceConflict || st.vanished == 1
	if !changed {
		_, err := tx.Exec(ctx, touchSeen, int64(now), st.obligationID)
		return false, err
	}
	if replaceItems {
		if err := s.writeItems(ctx, tx, st.obligationID, c.Items); err != nil {
			return false, err
		}
	}
	_, err = tx.Exec(ctx, updateImported, c.Role.String(), c.Status.String(), c.Title, cols.start, cols.end,
		c.IskIn.Hundredths(), c.IskOut.Hundredths(), c.Collateral.Hundredths(), cols.volume, expires, cols.accepted, cols.completed,
		cols.days, cols.deadline, state.String(), newConflict, int64(now), int64(now), st.obligationID)
	return true, err
}

func loadStoredRow(ctx context.Context, tx *pg.Tx, ws id.Workspace, character, contract int64) (*stored, error) {
	var st stored
	err := tx.QueryRow(ctx, loadStored, ws.String(), character, contract).Scan(&st.obligationID, &st.role, &st.status, &st.title,
		&st.start, &st.end, &st.iskIn, &st.iskOut, &st.collateral, &st.volume, &st.expires, &st.accepted, &st.completed,
		&st.days, &st.deadline, &st.itemsState, &st.evidenceConflict, &st.vanished)
	switch {
	case err == nil:
		return &st, nil
	case errors.Is(err, pg.ErrNoRows):
		return nil, nil
	}
	return nil, err
}

// CommitSync implements application.Store. A second sync of the same character waits at the
// workspace lock and then finds the rows the first one wrote, so a duplicate sync updates instead
// of colliding on the unique key.
func (s *Store) CommitSync(ctx context.Context, c application.SyncCommit) (application.CommitReport, error) {
	character, err := c.Character.ToDB()
	if err != nil {
		return application.CommitReport{}, answer(err)
	}
	var report application.CommitReport
	err = s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		report = application.CommitReport{}
		ok, err := lock(ctx, tx, c.Workspace)
		if err != nil {
			return err
		}
		if !ok {
			return application.ErrNotFound
		}
		for _, imp := range c.Contracts {
			contract, err := i64(imp.ContractID)
			if err != nil {
				return err
			}
			st, err := loadStoredRow(ctx, tx, c.Workspace, character, contract)
			if err != nil {
				return err
			}
			if st == nil {
				if err := s.insertImported(ctx, tx, c.Workspace, character, imp, c.Now); err != nil {
					return err
				}
				report.Inserted++
				continue
			}
			changed, err := s.updateImported(ctx, tx, *st, imp, c.Now)
			if err != nil {
				return err
			}
			if changed {
				report.Updated++
			} else {
				report.Unchanged++
			}
		}
		// Open contracts ESI no longer lists are flagged, never dropped.
		n, err := tx.Exec(ctx, markVanished, int64(c.Now), c.Workspace.String(), character, int64(c.Now))
		if err != nil {
			return err
		}
		report.Vanished = uint32(min(n, 1<<32-1))
		n, err = tx.Exec(ctx, pruneImported, c.Workspace.String(), character, int64(c.Now)-pruneAfter)
		if err != nil {
			return err
		}
		report.Pruned = uint32(min(n, 1<<32-1))
		_, err = tx.Exec(ctx, upsertSource, c.Workspace.String(), character, int64(c.Now), optMs(c.ObservedAt),
			int64(c.SkippedInvalid), int64(c.SkippedOther))
		return err
	})
	if err != nil {
		return application.CommitReport{}, answer(err)
	}
	return report, nil
}

// ItemStates implements application.Store.
func (s *Store) ItemStates(ctx context.Context, ws id.Workspace, ch id.Character) (map[uint64]domain.ItemsState, error) {
	character, err := ch.ToDB()
	if err != nil {
		return nil, answer(err)
	}
	rows, err := s.db.Query(ctx, itemStates, ws.String(), character)
	if err != nil {
		return nil, answer(err)
	}
	defer rows.Close()
	out := map[uint64]domain.ItemsState{}
	for rows.Next() {
		var contract int64
		var state string
		if err := rows.Scan(&contract, &state); err != nil {
			return nil, answer(err)
		}
		n, err := u64(contract)
		st, ok := domain.ParseItemsState(state)
		if err != nil || !ok {
			return nil, answer(errors.New("unreadable obligation row"))
		}
		out[n] = st
	}
	return out, answer(rows.Err())
}

// row holds the columns of one obligation as stored.
type row struct {
	id, workspace, origin, kind, status, title, itemsState, author string
	role                                                           *string
	character, contract, start, end                                *int64
	iskIn, iskOut, collateral                                      int64
	volume, issued, expires, accepted, completed, days, deadline   *int64
	conflict, vanished, version, updated                           int64
	lastSeen, acknowledged                                         *int64
}

func scanRow(rows pg.Rows) (application.Obligation, error) {
	var r row
	if err := rows.Scan(&r.id, &r.workspace, &r.origin, &r.character, &r.contract, &r.kind, &r.role, &r.status, &r.title,
		&r.start, &r.end, &r.iskIn, &r.iskOut, &r.collateral, &r.volume, &r.issued, &r.expires, &r.accepted, &r.completed,
		&r.days, &r.deadline, &r.itemsState, &r.conflict, &r.vanished, &r.version, &r.author, &r.updated, &r.lastSeen,
		&r.acknowledged); err != nil {
		return application.Obligation{}, err
	}
	return r.toObligation()
}

var errUnreadable = errors.New("unreadable obligation row")

func (r row) toObligation() (application.Obligation, error) {
	ws, err := id.ParseWorkspace(r.workspace)
	if err != nil {
		return application.Obligation{}, errUnreadable
	}
	origin, ok1 := domain.ParseOrigin(r.origin)
	kind, ok2 := domain.ParseKind(r.kind)
	status, ok3 := domain.ParseStatus(r.status)
	items, ok4 := domain.ParseItemsState(r.itemsState)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return application.Obligation{}, errUnreadable
	}
	o := application.Obligation{ID: r.id, Workspace: ws, Origin: origin, Kind: kind, Status: status, Title: r.title,
		ItemsState: items, EvidenceConflict: r.conflict == 1, Vanished: r.vanished == 1, Author: r.author,
		UpdatedAt: clock.Millis(r.updated), IssuedAt: fromMs(r.issued), ExpiresAt: fromMs(r.expires),
		AcceptedAt: fromMs(r.accepted), CompletedAt: fromMs(r.completed), DeadlineAt: fromMs(r.deadline), LastSeen: fromMs(r.lastSeen)}
	var errs []error
	if r.character != nil {
		c, err := id.CharacterFromDB(*r.character)
		errs = append(errs, err)
		o.Character = &c
	}
	if o.ContractID, err = optU64(r.contract); err != nil {
		errs = append(errs, err)
	}
	if r.role != nil {
		role, ok := domain.ParseRole(*r.role)
		if !ok {
			errs = append(errs, errUnreadable)
		}
		o.Role = &role
	}
	if o.StartLocationID, err = optU64(r.start); err != nil {
		errs = append(errs, err)
	}
	if o.EndLocationID, err = optU64(r.end); err != nil {
		errs = append(errs, err)
	}
	if o.VolumeMicroM3, err = optU64(r.volume); err != nil {
		errs = append(errs, err)
	}
	if r.days != nil {
		d := uint32(*r.days)
		o.DaysToComplete = &d
	}
	var e1, e2, e3, e4 error
	o.IskIn, e1 = price(r.iskIn)
	o.IskOut, e2 = price(r.iskOut)
	o.Collateral, e3 = price(r.collateral)
	o.Version, e4 = u64(r.version)
	errs = append(errs, e1, e2, e3, e4)
	if o.AcknowledgedVersion, err = optU64(r.acknowledged); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return application.Obligation{}, errUnreadable
	}
	return o, nil
}

func attachChildren(ctx context.Context, tx *pg.Tx, ws id.Workspace, obligations []application.Obligation) error {
	index := make(map[string]int, len(obligations))
	for i, o := range obligations {
		index[o.ID] = i
	}
	rows, err := tx.Query(ctx, readItems, ws.String())
	if err != nil {
		return err
	}
	for rows.Next() {
		var oid, side, kind string
		var typ, qty int64
		if err := rows.Scan(&oid, &typ, &qty, &side, &kind); err != nil {
			rows.Close()
			return err
		}
		at, ok := index[oid]
		sd, ok1 := domain.ParseSide(side)
		kd, ok2 := domain.ParseItemKind(kind)
		q, qerr := u64(qty)
		if !ok {
			continue
		}
		if !ok1 || !ok2 || qerr != nil || typ < 0 || typ > 1<<32-1 {
			rows.Close()
			return errUnreadable
		}
		obligations[at].Items = append(obligations[at].Items, application.NewItem{Type: id.Type(typ), Quantity: q, Side: sd, Kind: kd})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, readAllEvidence, ws.String())
	if err != nil {
		return err
	}
	for rows.Next() {
		var oid, kind string
		var actor, at, first int64
		if err := rows.Scan(&oid, &kind, &actor, &at, &first); err != nil {
			rows.Close()
			return err
		}
		slot, ok := index[oid]
		kd, ok1 := domain.ParseEvidenceKind(kind)
		a, aerr := u64(actor)
		if !ok {
			continue
		}
		if !ok1 || aerr != nil {
			rows.Close()
			return errUnreadable
		}
		obligations[slot].Evidence = append(obligations[slot].Evidence, application.Evidence{Kind: kd, Actor: a, At: clock.Millis(at), FirstSeenAt: clock.Millis(first)})
	}
	rows.Close()
	return rows.Err()
}

func (s *Store) list(ctx context.Context, ws id.Workspace, afterObligations func()) ([]application.Obligation, error) {
	var out []application.Obligation
	err := s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true}, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		rows, err := tx.Query(ctx, listObligations, ws.String())
		if err != nil {
			return err
		}
		for rows.Next() {
			o, err := scanRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if afterObligations != nil {
			afterObligations()
		}
		return attachChildren(ctx, tx, ws, out)
	})
	if err != nil {
		return nil, answer(err)
	}
	return out, nil
}

// List implements application.Store: the obligations, their items and their evidence in one
// repeatable-read snapshot.
func (s *Store) List(ctx context.Context, ws id.Workspace) ([]application.Obligation, error) {
	return s.list(ctx, ws, nil)
}

// Get implements application.Store.
func (s *Store) Get(ctx context.Context, ws id.Workspace, obligation string) (*application.Obligation, error) {
	var out *application.Obligation
	err := s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true}, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		rows, err := tx.Query(ctx, getObligation, ws.String(), obligation)
		if err != nil {
			return err
		}
		var one []application.Obligation
		for rows.Next() {
			o, err := scanRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			one = append(one, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(one) == 0 {
			return err
		}
		if err := attachChildren(ctx, tx, ws, one); err != nil {
			return err
		}
		out = &one[0]
		return nil
	})
	if err != nil {
		return nil, answer(err)
	}
	return out, nil
}

// Sources implements application.Store.
func (s *Store) Sources(ctx context.Context, ws id.Workspace) ([]application.SourceInfo, error) {
	rows, err := s.db.Query(ctx, readSources, ws.String())
	if err != nil {
		return nil, answer(err)
	}
	defer rows.Close()
	var out []application.SourceInfo
	for rows.Next() {
		var c, committed, invalid, other int64
		var observed *int64
		if err := rows.Scan(&c, &committed, &observed, &invalid, &other); err != nil {
			return nil, answer(err)
		}
		ch, err := id.CharacterFromDB(c)
		if err != nil || invalid < 0 || other < 0 {
			return nil, answer(errUnreadable)
		}
		out = append(out, application.SourceInfo{Character: ch, CommittedAt: clock.Millis(committed), ObservedAt: fromMs(observed),
			SkippedInvalid: uint32(invalid), SkippedOther: uint32(other)})
	}
	return out, answer(rows.Err())
}

// WorkspaceIDs implements application.Store.
func (s *Store) WorkspaceIDs(ctx context.Context) ([]id.Workspace, error) {
	rows, err := s.db.Query(ctx, allWorkspaces)
	if err != nil {
		return nil, answer(err)
	}
	defer rows.Close()
	var out []id.Workspace
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, answer(err)
		}
		w, err := id.ParseWorkspace(raw)
		if err != nil {
			return nil, answer(errUnreadable)
		}
		out = append(out, w)
	}
	return out, answer(rows.Err())
}

// InsertManual implements application.Store. The count is read under the workspace lock, so two
// adds at the limit cannot both succeed.
func (s *Store) InsertManual(ctx context.Context, ws id.Workspace, m application.NewManual, author string, now clock.Millis) (string, error) {
	oid := s.ids.Hex()
	state := domain.ItemsKnown
	switch {
	case m.Kind == domain.Courier:
		state = domain.ItemsSealed
	case len(m.Items) == 0:
		state = domain.ItemsNone
	}
	start, err1 := optI64(m.StartLocationID)
	end, err2 := optI64(m.EndLocationID)
	volume, err3 := optI64(m.VolumeMicroM3)
	if err := errors.Join(err1, err2, err3); err != nil {
		return "", answer(err)
	}
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		ok, err := lock(ctx, tx, ws)
		if err != nil {
			return err
		}
		if !ok {
			return application.ErrNotFound
		}
		var count int64
		if err := tx.QueryRow(ctx, countManual, ws.String()).Scan(&count); err != nil {
			return err
		}
		if count >= application.MaxManual {
			return application.Invalid("You have reached the limit of manual entries. Delete some first.")
		}
		if _, err := tx.Exec(ctx, insertManual, oid, ws.String(), m.Kind.String(), m.Title, start, end, m.IskIn.Hundredths(),
			m.IskOut.Hundredths(), m.Collateral.Hundredths(), volume, optMs(m.ExpiresAt), optMs(m.ExpiresAt), state.String(),
			author, int64(now), int64(now)); err != nil {
			return err
		}
		return s.writeItems(ctx, tx, oid, m.Items)
	})
	if err != nil {
		return "", answer(err)
	}
	return oid, nil
}

// guardResult is nil when exactly one manual row changed; otherwise it tells a stale version
// from a missing (or foreign) row.
func (s *Store) guardResult(ctx context.Context, ws id.Workspace, obligation string, changed int64) error {
	if changed == 1 {
		return nil
	}
	var one int64
	err := s.db.QueryRow(ctx, manualExists, ws.String(), obligation).Scan(&one)
	switch {
	case err == nil:
		return application.ErrConflict
	case errors.Is(err, pg.ErrNoRows):
		return application.ErrNotFound
	}
	return answer(err)
}

// SetManualStatus implements application.Store.
func (s *Store) SetManualStatus(ctx context.Context, ws id.Workspace, obligation string, status domain.Status, expectedVersion uint64, now clock.Millis) error {
	version, err := i64(expectedVersion)
	if err != nil {
		return application.ErrConflict
	}
	n, err := s.db.Exec(ctx, setManualStatus, status.String(), status.Open(), int64(now), ws.String(), obligation, version)
	if err != nil {
		return answer(err)
	}
	return s.guardResult(ctx, ws, obligation, n)
}

// DeleteManual implements application.Store.
func (s *Store) DeleteManual(ctx context.Context, ws id.Workspace, obligation string, expectedVersion uint64) error {
	version, err := i64(expectedVersion)
	if err != nil {
		return application.ErrConflict
	}
	n, err := s.db.Exec(ctx, deleteManual, ws.String(), obligation, version)
	if err != nil {
		return answer(err)
	}
	return s.guardResult(ctx, ws, obligation, n)
}

// Acknowledge implements application.Store. The row is locked, so an acknowledgement that
// arrives while a sync changes the obligation sees the new version and loses.
func (s *Store) Acknowledge(ctx context.Context, ws id.Workspace, obligation string, expectedVersion uint64, author string, now clock.Millis) error {
	version, err := i64(expectedVersion)
	if err != nil {
		return application.ErrConflict
	}
	err = s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		var stored int64
		var status string
		switch err := tx.QueryRow(ctx, lockForReview, ws.String(), obligation).Scan(&stored, &status); {
		case errors.Is(err, pg.ErrNoRows):
			return application.ErrNotFound
		case err != nil:
			return err
		}
		if stored != version {
			return application.ErrConflict
		}
		if status != domain.Finished.String() {
			return application.Invalid("Only a settled contract needs review.")
		}
		_, err := tx.Exec(ctx, upsertReview, obligation, version, int64(now), author)
		return err
	})
	return answer(err)
}

// Enqueue implements application.ReminderStore.
func (s *Store) Enqueue(ctx context.Context, now clock.Millis) (uint64, error) {
	n, err := s.db.Exec(ctx, enqueueReminders, int64(now))
	if err != nil {
		return 0, answer(err)
	}
	return uint64(n), nil
}

// Claim implements application.ReminderStore. A claim is a lease: while a reminder is pending,
// resolved_at holds the time the lease ends (it is otherwise empty until the reminder closes), so
// two runners never take the same reminder and a runner that dies releases it by timeout. SKIP
// LOCKED lets runners claiming at the same moment each take different rows.
func (s *Store) Claim(ctx context.Context, limit int, now clock.Millis) ([]application.PendingReminder, error) {
	var out []application.PendingReminder
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		rows, err := tx.Query(ctx, claimReminders, int64(now), int64(reminderLease), int64(limit))
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var rid string
			if err := rows.Scan(&rid); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, rid)
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(ids) == 0 {
			return err
		}
		rows, err = tx.Query(ctx, readClaimed, ids)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rid, workspace, title, status string
			var deadline, threshold int64
			var current *int64
			if err := rows.Scan(&rid, &workspace, &deadline, &threshold, &title, &current, &status); err != nil {
				return err
			}
			ws, err := id.ParseWorkspace(workspace)
			st, ok := domain.ParseStatus(status)
			if err != nil || !ok || threshold <= 0 || threshold > 1<<32-1 {
				return errUnreadable
			}
			out = append(out, application.PendingReminder{ID: rid, Workspace: ws, Title: title, Deadline: clock.Millis(deadline),
				Threshold: uint32(threshold), CurrentDeadline: fromMs(current), Status: st})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, answer(err)
	}
	return out, nil
}

// Release implements application.ReminderStore.
func (s *Store) Release(ctx context.Context, reminder string) error {
	_, err := s.db.Exec(ctx, releaseReminder, reminder)
	return answer(err)
}

// Resolve implements application.ReminderStore.
func (s *Store) Resolve(ctx context.Context, reminder string, sent bool, now clock.Millis) error {
	_, err := s.db.Exec(ctx, resolveReminder, sent, int64(now), reminder)
	return answer(err)
}

// PurgeCharacter implements application.Store.
func (s *Store) PurgeCharacter(ctx context.Context, ws id.Workspace, ch id.Character) (uint64, error) {
	character, err := ch.ToDB()
	if err != nil {
		return 0, answer(err)
	}
	var removed int64
	err = s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		if _, err := lock(ctx, tx, ws); err != nil {
			return err
		}
		var err error
		if removed, err = tx.Exec(ctx, purgeObligations, ws.String(), character); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, purgeSource, ws.String(), character)
		return err
	})
	if err != nil {
		return 0, answer(err)
	}
	return uint64(removed), nil
}

// EraseWorkspace implements application.Store. Idempotent.
func (s *Store) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	var total int64
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		total = 0
		if _, err := lock(ctx, tx, ws); err != nil {
			return err
		}
		for _, st := range []pg.Stmt{eraseObligations, eraseReminders, eraseSources} {
			n, err := tx.Exec(ctx, st, ws.String())
			if err != nil {
				return err
			}
			total += n
		}
		return nil
	})
	if err != nil {
		return 0, answer(err)
	}
	return uint64(total), nil
}
