// Package pgstore is the PostgreSQL adapter of inventory. It owns the inventory_* tables and reads no
// other module's table. Every statement names the workspace; nothing is readable or writable across
// workspaces. Writers of one workspace queue on its accounts row (ADR 0030, ADR 0033): the lock
// exists whether or not any reservation does, so it also covers the first reservation of a group.
package pgstore

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var (
	lockWorkspace = pg.Static("inventory.workspace.lock",
		`SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE`)

	deletePreviousSnapshot = pg.Static("inventory.snapshots.delete_previous",
		`DELETE FROM inventory_snapshots WHERE workspace_id = $1 AND character_id = $2 AND is_current = 0`)
	demoteCurrentSnapshot = pg.Static("inventory.snapshots.demote_current",
		`UPDATE inventory_snapshots SET is_current = 0 WHERE workspace_id = $1 AND character_id = $2 AND is_current = 1`)
	insertSnapshot = pg.Static("inventory.snapshots.insert",
		`INSERT INTO inventory_snapshots (workspace_id, character_id, observed_at, committed_at, skipped_invalid, is_current)
VALUES ($1, $2, $3, $4, $5, 1) RETURNING snapshot_id`)
	insertGroups = pg.Static("inventory.groups.insert",
		`INSERT INTO inventory_groups (snapshot_id, root_location_id, root_kind, type_id, eligible, assembled, fitted, hold, non_transferable, unresolved)
SELECT $1, t.loc, t.kind, t.typ, t.eligible, t.assembled, t.fitted, t.hold, t.non_transferable, t.unresolved
FROM unnest($2::BIGINT[], $3::TEXT[], $4::BIGINT[], $5::BIGINT[], $6::BIGINT[], $7::BIGINT[], $8::BIGINT[], $9::BIGINT[], $10::BIGINT[])
     AS t(loc, kind, typ, eligible, assembled, fitted, hold, non_transferable, unresolved)`)
	currentObservation = pg.Static("inventory.snapshots.current_observation",
		`SELECT observed_at, committed_at FROM inventory_snapshots WHERE workspace_id = $1 AND character_id = $2 AND is_current = 1`)
	deleteCharacterSnapshots = pg.Static("inventory.snapshots.delete_character",
		`DELETE FROM inventory_snapshots WHERE workspace_id = $1 AND character_id = $2`)
	deleteCharacterReservations = pg.Static("inventory.reservations.delete_character",
		`DELETE FROM inventory_reservations WHERE workspace_id = $1 AND source_character_id = $2`)

	eraseSnapshots    = pg.Static("inventory.erase.snapshots", `DELETE FROM inventory_snapshots WHERE workspace_id = $1`)
	eraseManual       = pg.Static("inventory.erase.manual", `DELETE FROM inventory_manual_stock WHERE workspace_id = $1`)
	eraseAliases      = pg.Static("inventory.erase.aliases", `DELETE FROM inventory_aliases WHERE workspace_id = $1`)
	eraseFloors       = pg.Static("inventory.erase.floors", `DELETE FROM inventory_floors WHERE workspace_id = $1`)
	eraseReservations = pg.Static("inventory.erase.reservations", `DELETE FROM inventory_reservations WHERE workspace_id = $1`)
)

// Store implements the reservation store, the stock console's store and the snapshot store.
type Store struct{ db *pg.Pool }

// New returns a store on the pool.
func New(db *pg.Pool) *Store { return &Store{db: db} }

var (
	_ application.Store         = (*Store)(nil)
	_ application.StockStore    = (*Store)(nil)
	_ application.SnapshotStore = (*Store)(nil)
)

// queryer is what a pool and a transaction have in common.
type queryer interface {
	Query(ctx context.Context, st pg.Stmt, args ...any) (pg.Rows, error)
	QueryRow(ctx context.Context, st pg.Stmt, args ...any) pg.Row
	Exec(ctx context.Context, st pg.Stmt, args ...any) (int64, error)
}

// rangeError is a stored value that does not fit its type; the cause is the column, never the value.
type rangeError struct{ what string }

func (e rangeError) Error() string { return "inventory store: " + e.what + " out of range" }

func toDB(v uint64, what string) (int64, error) {
	if v > math.MaxInt64 {
		return 0, rangeError{what}
	}
	return int64(v), nil
}

func fromDB(v int64, what string) (uint64, error) {
	if v < 0 {
		return 0, rangeError{what}
	}
	return uint64(v), nil
}

func typeFromDB(v int64) (id.Type, error) {
	if v < 0 || v > math.MaxUint32 {
		return 0, rangeError{"type id"}
	}
	return id.Type(v), nil
}

func millisOf(p *int64) *clock.Millis {
	if p == nil {
		return nil
	}
	m := clock.Millis(*p)
	return &m
}

// collect reads every row and closes the rows, so the next statement of a transaction may run.
func collect(rows pg.Rows, scan func(pg.Rows) error) error {
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// lock takes the workspace row; false when the workspace is gone.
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

// Commit implements application.SnapshotStore. The workspace row is locked first, so a sync and a
// reservation never interleave their reads and writes.
func (s *Store) Commit(ctx context.Context, c application.SnapshotCommit) error {
	ch, err := c.Character.ToDB()
	if err != nil {
		return rangeError{"character id"}
	}
	n := len(c.Groups)
	loc, kind, typ := make([]int64, n), make([]string, n), make([]int64, n)
	q := [6][]int64{}
	for i := range q {
		q[i] = make([]int64, n)
	}
	for i, g := range c.Groups {
		if loc[i], err = toDB(g.RootLocationID, "location id"); err != nil {
			return err
		}
		kind[i], typ[i] = g.RootKind.String(), int64(g.TypeID)
		for j, v := range []uint64{g.Eligible, g.Assembled, g.Fitted, g.Hold, g.NonTransferable, g.Unresolved} {
			if q[j][i], err = toDB(v, "quantity"); err != nil {
				return err
			}
		}
	}
	var observed *int64
	if c.ObservedAt != nil {
		v := int64(*c.ObservedAt)
		observed = &v
	}
	return s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		ok, err := lock(ctx, tx, c.Workspace)
		if err != nil {
			return err
		}
		if !ok {
			return application.ErrWorkspaceGone
		}
		ws := c.Workspace.String()
		if _, err := tx.Exec(ctx, deletePreviousSnapshot, ws, ch); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, demoteCurrentSnapshot, ws, ch); err != nil {
			return err
		}
		var snapshot int64
		if err := tx.QueryRow(ctx, insertSnapshot, ws, ch, observed, int64(c.Now), int64(c.SkippedInvalid)).Scan(&snapshot); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		_, err = tx.Exec(ctx, insertGroups, snapshot, loc, kind, typ, q[0], q[1], q[2], q[3], q[4], q[5])
		return err
	})
}

// LatestObservation implements application.SnapshotStore.
func (s *Store) LatestObservation(ctx context.Context, ws id.Workspace, ch id.Character) (clock.Millis, bool, error) {
	c, err := ch.ToDB()
	if err != nil {
		return 0, false, rangeError{"character id"}
	}
	var observed *int64
	var committed int64
	if err := s.db.QueryRow(ctx, currentObservation, ws.String(), c).Scan(&observed, &committed); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("inventory store: observation: %w", err)
	}
	// ESI's own generation time when it sent one, else when the list was committed.
	if observed != nil {
		return clock.Millis(*observed), true, nil
	}
	return clock.Millis(committed), true, nil
}

// PurgeCharacter implements application.SnapshotStore.
func (s *Store) PurgeCharacter(ctx context.Context, ws id.Workspace, ch id.Character) error {
	c, err := ch.ToDB()
	if err != nil {
		return rangeError{"character id"}
	}
	_, err = s.db.Exec(ctx, deleteCharacterSnapshots, ws.String(), c)
	return err
}

// RemoveCharacter implements application.SnapshotStore: one transaction, so the stock and the
// holds on it leave together.
func (s *Store) RemoveCharacter(ctx context.Context, ws id.Workspace, ch id.Character) error {
	c, err := ch.ToDB()
	if err != nil {
		return rangeError{"character id"}
	}
	return s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		if _, err := lock(ctx, tx, ws); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, deleteCharacterSnapshots, ws.String(), c); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, deleteCharacterReservations, ws.String(), c)
		return err
	})
}

// EraseWorkspace implements application.SnapshotStore. Idempotent.
func (s *Store) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	var removed uint64
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		removed = 0
		if _, err := lock(ctx, tx, ws); err != nil {
			return err
		}
		for _, st := range []pg.Stmt{eraseSnapshots, eraseManual, eraseAliases, eraseFloors, eraseReservations} {
			n, err := tx.Exec(ctx, st, ws.String())
			if err != nil {
				return err
			}
			removed += uint64(n)
		}
		return nil
	})
	return removed, err
}
