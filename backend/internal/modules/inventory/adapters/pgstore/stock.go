package pgstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// The column list of a manual row is written out in each statement: the SQL scanner accepts only
// literals, and the order is the one manualFrom reads.

var (
	allGroups = pg.Static("inventory.overview.groups",
		`SELECT s.character_id, s.is_current, g.root_location_id, g.root_kind, g.type_id, g.eligible, g.assembled, g.fitted, g.hold, g.non_transferable, g.unresolved
FROM inventory_groups g JOIN inventory_snapshots s ON s.snapshot_id = g.snapshot_id
WHERE s.workspace_id = $1
ORDER BY s.character_id, g.root_location_id, g.root_kind, g.type_id`)
	allSnapshots = pg.Static("inventory.overview.snapshots",
		`SELECT character_id, observed_at, committed_at, skipped_invalid, is_current FROM inventory_snapshots WHERE workspace_id = $1 ORDER BY character_id`)
	listManual = pg.Static("inventory.manual.list",
		`SELECT stock_id, location_id, type_id, quantity, author, created_at, updated_at, version FROM inventory_manual_stock WHERE workspace_id = $1 ORDER BY location_id, type_id`)
	listAliases = pg.Static("inventory.aliases.list",
		`SELECT location_id, alias FROM inventory_aliases WHERE workspace_id = $1 ORDER BY location_id`)
	listFloors = pg.Static("inventory.floors.list",
		`SELECT type_id, quantity FROM inventory_floors WHERE workspace_id = $1 ORDER BY type_id`)

	insertManual = pg.Static("inventory.manual.insert",
		`INSERT INTO inventory_manual_stock (stock_id, workspace_id, location_id, type_id, quantity, author, created_at, updated_at, version)
VALUES ($1, $2, $3, $4, $5, $6, $7, $7, 1)`)
	updateManual = pg.Static("inventory.manual.update",
		`UPDATE inventory_manual_stock SET quantity = $1, author = $2, updated_at = $3, version = version + 1
WHERE stock_id = $4 AND workspace_id = $5 AND version = $6 RETURNING stock_id, location_id, type_id, quantity, author, created_at, updated_at, version`)
	deleteManual = pg.Static("inventory.manual.delete",
		`DELETE FROM inventory_manual_stock WHERE stock_id = $1 AND workspace_id = $2 AND version = $3`)
	manualExists = pg.Static("inventory.manual.exists",
		`SELECT 1::BIGINT FROM inventory_manual_stock WHERE stock_id = $1 AND workspace_id = $2`)

	upsertAlias = pg.Static("inventory.aliases.upsert",
		`INSERT INTO inventory_aliases (workspace_id, location_id, alias, updated_at) VALUES ($1, $2, $3, $4)
ON CONFLICT (workspace_id, location_id) DO UPDATE SET alias = excluded.alias, updated_at = excluded.updated_at`)
	deleteAlias = pg.Static("inventory.aliases.delete", `DELETE FROM inventory_aliases WHERE workspace_id = $1 AND location_id = $2`)
	upsertFloor = pg.Static("inventory.floors.upsert",
		`INSERT INTO inventory_floors (workspace_id, type_id, quantity, updated_at) VALUES ($1, $2, $3, $4)
ON CONFLICT (workspace_id, type_id) DO UPDATE SET quantity = excluded.quantity, updated_at = excluded.updated_at`)
	deleteFloor = pg.Static("inventory.floors.delete", `DELETE FROM inventory_floors WHERE workspace_id = $1 AND type_id = $2`)
)

const (
	uniqueViolation     = "23505"
	foreignKeyViolation = "23503"
)

// writeError maps a failed write: a workspace deleted while the request was in flight is not found,
// a second entry for the same place and item is a conflict.
func writeError(op string, err error) error {
	switch pg.Code(err) {
	case foreignKeyViolation:
		return application.ErrNotFound
	case uniqueViolation:
		return application.ErrConflict
	}
	return fmt.Errorf("inventory store: %s: %w", op, err)
}

func groupFrom(r pg.Rows) (domain.CharacterGroup, bool, error) {
	var ch, loc, typ, current int64
	var kind string
	var q [6]int64
	if err := r.Scan(&ch, &current, &loc, &kind, &typ, &q[0], &q[1], &q[2], &q[3], &q[4], &q[5]); err != nil {
		return domain.CharacterGroup{}, false, err
	}
	c, err := id.CharacterFromDB(ch)
	if err != nil {
		return domain.CharacterGroup{}, false, rangeError{"character id"}
	}
	k, ok := domain.ParseRootKind(kind)
	if !ok {
		return domain.CharacterGroup{}, false, rangeError{"root kind"}
	}
	g := domain.StockGroup{RootKind: k}
	if g.RootLocationID, err = fromDB(loc, "location id"); err != nil {
		return domain.CharacterGroup{}, false, err
	}
	if g.TypeID, err = typeFromDB(typ); err != nil {
		return domain.CharacterGroup{}, false, err
	}
	for i, dst := range []*uint64{&g.Eligible, &g.Assembled, &g.Fitted, &g.Hold, &g.NonTransferable, &g.Unresolved} {
		if *dst, err = fromDB(q[i], "quantity"); err != nil {
			return domain.CharacterGroup{}, false, err
		}
	}
	return domain.CharacterGroup{Character: c, Group: g}, current == 1, nil
}

func manualFrom(r interface{ Scan(...any) error }) (application.ManualEntry, error) {
	var e application.ManualEntry
	var loc, typ, qty, created, updated, version int64
	if err := r.Scan(&e.ID, &loc, &typ, &qty, &e.Author, &created, &updated, &version); err != nil {
		return e, err
	}
	var err error
	if e.LocationID, err = fromDB(loc, "location id"); err != nil {
		return e, err
	}
	if e.TypeID, err = typeFromDB(typ); err != nil {
		return e, err
	}
	if e.Quantity, err = fromDB(qty, "quantity"); err != nil {
		return e, err
	}
	if e.Version, err = fromDB(version, "version"); err != nil {
		return e, err
	}
	e.CreatedAt, e.UpdatedAt = clock.Millis(created), clock.Millis(updated)
	return e, nil
}

// Overview implements application.StockStore: one read-only transaction, so stock, holds, floors and
// names come from one database state and eligible and available never disagree.
func (s *Store) Overview(ctx context.Context, ws id.Workspace) (application.Stock, error) {
	var out application.Stock
	err := s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		out = application.Stock{HasPrevious: map[id.Character]bool{}, Aliases: map[uint64]string{}, FloorsByType: map[id.Type]uint64{}}
		w := ws.String()
		rows, err := tx.Query(ctx, allGroups, w)
		if err != nil {
			return err
		}
		if err := collect(rows, func(r pg.Rows) error {
			g, current, err := groupFrom(r)
			if current {
				out.Current = append(out.Current, g)
			} else {
				out.Previous = append(out.Previous, g)
			}
			return err
		}); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, allSnapshots, w)
		if err != nil {
			return err
		}
		if err := collect(rows, func(r pg.Rows) error {
			var ch, committed, skipped, current int64
			var observed *int64
			if err := r.Scan(&ch, &observed, &committed, &skipped, &current); err != nil {
				return err
			}
			c, err := id.CharacterFromDB(ch)
			if err != nil {
				return rangeError{"character id"}
			}
			if current == 0 {
				out.HasPrevious[c] = true
				return nil
			}
			n, err := fromDB(skipped, "skipped count")
			if err != nil || n > 1<<32-1 {
				return rangeError{"skipped count"}
			}
			out.Snapshots = append(out.Snapshots, application.SnapshotMeta{Character: c, ObservedAt: millisOf(observed), CommittedAt: clock.Millis(committed), SkippedInvalid: uint32(n)})
			return nil
		}); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, listManual, w)
		if err != nil {
			return err
		}
		if err := collect(rows, func(r pg.Rows) error {
			e, err := manualFrom(r)
			out.Manual = append(out.Manual, e)
			return err
		}); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, listAliases, w)
		if err != nil {
			return err
		}
		if err := collect(rows, func(r pg.Rows) error {
			var loc int64
			var alias string
			if err := r.Scan(&loc, &alias); err != nil {
				return err
			}
			l, err := fromDB(loc, "location id")
			out.Aliases[l] = alias
			return err
		}); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, listFloors, w)
		if err != nil {
			return err
		}
		if err := collect(rows, func(r pg.Rows) error {
			var typ, qty int64
			if err := r.Scan(&typ, &qty); err != nil {
				return err
			}
			t, err := typeFromDB(typ)
			if err != nil {
				return err
			}
			n, err := fromDB(qty, "quantity")
			out.Floors = append(out.Floors, application.Floor{TypeID: t, Quantity: n})
			out.FloorsByType[t] = n
			return err
		}); err != nil {
			return err
		}
		out.States, _, err = loadStates(ctx, tx, ws, nil)
		return err
	})
	if err != nil {
		return application.Stock{}, fmt.Errorf("inventory store: overview: %w", err)
	}
	return out, nil
}

// AddManual implements application.StockStore.
func (s *Store) AddManual(ctx context.Context, ws id.Workspace, e application.ManualEntry) (application.ManualEntry, error) {
	loc, err := toDB(e.LocationID, "location id")
	if err != nil {
		return application.ManualEntry{}, err
	}
	qty, err := toDB(e.Quantity, "quantity")
	if err != nil {
		return application.ManualEntry{}, err
	}
	e.ID, e.Version = id.Random{}.Hex(), 1
	if _, err := s.db.Exec(ctx, insertManual, e.ID, ws.String(), loc, int64(e.TypeID), qty, e.Author, int64(e.CreatedAt)); err != nil {
		return application.ManualEntry{}, writeError("add manual", err)
	}
	e.UpdatedAt = e.CreatedAt
	return e, nil
}

// missingOrStale says why a guarded write matched no row.
func (s *Store) missingOrStale(ctx context.Context, ws id.Workspace, stockID string) error {
	var one int64
	err := s.db.QueryRow(ctx, manualExists, stockID, ws.String()).Scan(&one)
	switch {
	case err == nil:
		return application.ErrConflict
	case errors.Is(err, pg.ErrNoRows):
		return application.ErrNotFound
	}
	return fmt.Errorf("inventory store: manual entry: %w", err)
}

// UpdateManual implements application.StockStore.
func (s *Store) UpdateManual(ctx context.Context, ws id.Workspace, stockID string, quantity, expectedVersion uint64, author string, now clock.Millis) (application.ManualEntry, error) {
	qty, err := toDB(quantity, "quantity")
	if err != nil {
		return application.ManualEntry{}, err
	}
	ver, err := toDB(expectedVersion, "version")
	if err != nil {
		// No row can have a version this large.
		return application.ManualEntry{}, s.missingOrStale(ctx, ws, stockID)
	}
	e, err := manualFrom(s.db.QueryRow(ctx, updateManual, qty, author, int64(now), stockID, ws.String(), ver))
	switch {
	case err == nil:
		return e, nil
	case errors.Is(err, pg.ErrNoRows):
		return application.ManualEntry{}, s.missingOrStale(ctx, ws, stockID)
	}
	return application.ManualEntry{}, writeError("update manual", err)
}

// DeleteManual implements application.StockStore.
func (s *Store) DeleteManual(ctx context.Context, ws id.Workspace, stockID string, expectedVersion uint64) error {
	ver, err := toDB(expectedVersion, "version")
	if err != nil {
		return s.missingOrStale(ctx, ws, stockID)
	}
	n, err := s.db.Exec(ctx, deleteManual, stockID, ws.String(), ver)
	if err != nil {
		return writeError("delete manual", err)
	}
	if n == 1 {
		return nil
	}
	return s.missingOrStale(ctx, ws, stockID)
}

// SetAlias implements application.StockStore.
func (s *Store) SetAlias(ctx context.Context, ws id.Workspace, location uint64, alias string, now clock.Millis) error {
	loc, err := toDB(location, "location id")
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, upsertAlias, ws.String(), loc, alias, int64(now)); err != nil {
		return writeError("set alias", err)
	}
	return nil
}

// ClearAlias implements application.StockStore. Idempotent.
func (s *Store) ClearAlias(ctx context.Context, ws id.Workspace, location uint64) error {
	loc, err := toDB(location, "location id")
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, deleteAlias, ws.String(), loc); err != nil {
		return writeError("clear alias", err)
	}
	return nil
}

// SetFloor implements application.StockStore; zero clears.
func (s *Store) SetFloor(ctx context.Context, ws id.Workspace, t id.Type, quantity uint64, now clock.Millis) error {
	if quantity == 0 {
		if _, err := s.db.Exec(ctx, deleteFloor, ws.String(), int64(t)); err != nil {
			return writeError("clear floor", err)
		}
		return nil
	}
	qty, err := toDB(quantity, "quantity")
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, upsertFloor, ws.String(), int64(t), qty, int64(now)); err != nil {
		return writeError("set floor", err)
	}
	return nil
}

// Aliases implements application.StockStore.
func (s *Store) Aliases(ctx context.Context, ws id.Workspace) (map[uint64]string, error) {
	out := map[uint64]string{}
	rows, err := s.db.Query(ctx, listAliases, ws.String())
	if err != nil {
		return nil, fmt.Errorf("inventory store: aliases: %w", err)
	}
	err = collect(rows, func(r pg.Rows) error {
		var loc int64
		var alias string
		if err := r.Scan(&loc, &alias); err != nil {
			return err
		}
		l, err := fromDB(loc, "location id")
		out[l] = alias
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("inventory store: aliases: %w", err)
	}
	return out, nil
}
