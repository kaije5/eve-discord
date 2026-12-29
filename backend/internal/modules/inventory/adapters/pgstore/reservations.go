package pgstore

import (
	"context"
	"math"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// The column list of a reservation row is written out in each statement: the SQL scanner accepts
// only literals, and the order is the one recordOf reads.

var (
	statesStock = pg.Static("inventory.states.stock",
		`SELECT s.character_id, g.root_location_id, g.type_id, SUM(g.eligible)::BIGINT, s.committed_at
FROM inventory_snapshots s JOIN inventory_groups g ON g.snapshot_id = s.snapshot_id
WHERE s.workspace_id = $1 AND s.is_current = 1 AND ($2::BIGINT IS NULL OR g.type_id = $2)
GROUP BY s.character_id, g.root_location_id, g.type_id, s.committed_at`)
	statesManual = pg.Static("inventory.states.manual",
		`SELECT location_id, type_id, quantity, updated_at FROM inventory_manual_stock
WHERE workspace_id = $1 AND ($2::BIGINT IS NULL OR type_id = $2)`)
	statesSnapshots = pg.Static("inventory.states.snapshot_times",
		`SELECT character_id, committed_at FROM inventory_snapshots WHERE workspace_id = $1 AND is_current = 1`)
	statesHeld = pg.Static("inventory.states.held",
		`SELECT source_character_id, location_id, type_id, quantity, state, updated_at FROM inventory_reservations
WHERE workspace_id = $1 AND ($2::BIGINT IS NULL OR type_id = $2) AND state IN ('active', 'consumed')`)
	statesFloors = pg.Static("inventory.states.floors",
		`SELECT type_id, quantity FROM inventory_floors WHERE workspace_id = $1 AND ($2::BIGINT IS NULL OR type_id = $2)`)

	reservationByKey = pg.Static("inventory.reservations.by_key",
		`SELECT reservation_id, source_character_id, location_id, type_id, quantity, state, request_digest, owner_ref, idempotency_key, created_at, updated_at FROM inventory_reservations WHERE workspace_id = $1 AND idempotency_key = $2`)
	reservationByID = pg.Static("inventory.reservations.by_id",
		`SELECT reservation_id, source_character_id, location_id, type_id, quantity, state, request_digest, owner_ref, idempotency_key, created_at, updated_at FROM inventory_reservations WHERE workspace_id = $1 AND reservation_id = $2`)
	insertReservation = pg.Static("inventory.reservations.insert",
		`INSERT INTO inventory_reservations (reservation_id, workspace_id, idempotency_key, request_digest, owner_ref, source_character_id, location_id, type_id, quantity, state, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11)`)
	setReservationState = pg.Static("inventory.reservations.set_state",
		`UPDATE inventory_reservations SET state = $1, updated_at = $2 WHERE workspace_id = $3 AND reservation_id = $4 AND state = 'active'`)
)

// loadStates reads the state of every group of the workspace, of one type when only is set, and the
// floors by type. It is the single place that decides what a group's stock, holds and observation
// time are, for both the reservation path and the overview.
func loadStates(ctx context.Context, q queryer, ws id.Workspace, only *id.Type) ([]domain.GroupState, map[id.Type]uint64, error) {
	var filter *int64
	if only != nil {
		v := int64(*only)
		filter = &v
	}
	w := ws.String()
	states := map[inventory.GroupKey]*domain.GroupState{}

	rows, err := q.Query(ctx, statesStock, w, filter)
	if err != nil {
		return nil, nil, err
	}
	err = collect(rows, func(r pg.Rows) error {
		var ch, loc, typ, eligible, at int64
		if err := r.Scan(&ch, &loc, &typ, &eligible, &at); err != nil {
			return err
		}
		c, err := id.CharacterFromDB(ch)
		if err != nil {
			return rangeError{"character id"}
		}
		l, err := fromDB(loc, "location id")
		if err != nil {
			return err
		}
		t, err := typeFromDB(typ)
		if err != nil {
			return err
		}
		e, err := fromDB(eligible, "quantity")
		if err != nil {
			return err
		}
		key := inventory.GroupKey{Source: inventory.CharacterSource(c), LocationID: l, TypeID: t}
		states[key] = &domain.GroupState{Key: key, Eligible: e, ObservedAt: clock.Millis(at)}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	rows, err = q.Query(ctx, statesManual, w, filter)
	if err != nil {
		return nil, nil, err
	}
	err = collect(rows, func(r pg.Rows) error {
		var loc, typ, qty, at int64
		if err := r.Scan(&loc, &typ, &qty, &at); err != nil {
			return err
		}
		l, err := fromDB(loc, "location id")
		if err != nil {
			return err
		}
		t, err := typeFromDB(typ)
		if err != nil {
			return err
		}
		e, err := fromDB(qty, "quantity")
		if err != nil {
			return err
		}
		key := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: l, TypeID: t}
		states[key] = &domain.GroupState{Key: key, Eligible: e, ObservedAt: clock.Millis(at)}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	// When each character's current snapshot was committed: the observation that decides whether a
	// group missing from it still has consumed units pending.
	snapshotAt := map[int64]clock.Millis{}
	rows, err = q.Query(ctx, statesSnapshots, w)
	if err != nil {
		return nil, nil, err
	}
	err = collect(rows, func(r pg.Rows) error {
		var ch, at int64
		if err := r.Scan(&ch, &at); err != nil {
			return err
		}
		snapshotAt[ch] = clock.Millis(at)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	rows, err = q.Query(ctx, statesHeld, w, filter)
	if err != nil {
		return nil, nil, err
	}
	err = collect(rows, func(r pg.Rows) error {
		var ch *int64
		var loc, typ, qty, at int64
		var state string
		if err := r.Scan(&ch, &loc, &typ, &qty, &state, &at); err != nil {
			return err
		}
		l, err := fromDB(loc, "location id")
		if err != nil {
			return err
		}
		t, err := typeFromDB(typ)
		if err != nil {
			return err
		}
		n, err := fromDB(qty, "quantity")
		if err != nil {
			return err
		}
		key := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: l, TypeID: t}
		// A group the latest observation does not contain holds no stock, so nothing consumed from
		// it can still be counted: it is observed as of its source's latest snapshot, and never
		// pending when the source has none.
		absent := clock.Millis(math.MaxInt64)
		if ch != nil {
			c, err := id.CharacterFromDB(*ch)
			if err != nil {
				return rangeError{"character id"}
			}
			key.Source = inventory.CharacterSource(c)
			if v, ok := snapshotAt[*ch]; ok {
				absent = v
			}
		}
		g := states[key]
		if g == nil {
			g = &domain.GroupState{Key: key, ObservedAt: absent}
			states[key] = g
		}
		if state == inventory.Active.String() {
			g.ActiveReserved = satAdd(g.ActiveReserved, n)
		} else if clock.Millis(at) >= g.ObservedAt {
			g.ConsumedPending = satAdd(g.ConsumedPending, n)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	floors := map[id.Type]uint64{}
	rows, err = q.Query(ctx, statesFloors, w, filter)
	if err != nil {
		return nil, nil, err
	}
	err = collect(rows, func(r pg.Rows) error {
		var typ, qty int64
		if err := r.Scan(&typ, &qty); err != nil {
			return err
		}
		t, err := typeFromDB(typ)
		if err != nil {
			return err
		}
		n, err := fromDB(qty, "quantity")
		if err != nil {
			return err
		}
		floors[t] = n
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	out := make([]domain.GroupState, 0, len(states))
	for _, g := range states {
		out = append(out, *g)
	}
	return out, floors, nil
}

func satAdd(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

type view struct {
	ctx context.Context
	q   queryer
	ws  id.Workspace
}

// Groups implements application.View.
func (v view) Groups(t id.Type) ([]domain.GroupState, uint64, error) {
	states, floors, err := loadStates(v.ctx, v.q, v.ws, &t)
	if err != nil {
		return nil, 0, err
	}
	return states, floors[t], nil
}

// Read implements application.Store: one read-only transaction, so stock, holds and floors come from
// one database state.
func (s *Store) Read(ctx context.Context, ws id.Workspace, fn func(application.View) error) error {
	return s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		return fn(view{ctx, tx, ws})
	})
}

// wtx is a serialised write of one workspace. A method that cannot report an error keeps the first
// one; Write returns it after the callback, which rolls the transaction back.
type wtx struct {
	view
	tx  *pg.Tx
	err error
}

func (t *wtx) fail(err error) {
	if t.err == nil {
		t.err = err
	}
}

func recordOf(r pg.Rows) (application.Record, error) {
	var (
		rid, state, digest, owner, key string
		ch                             *int64
		loc, typ, qty, created, upd    int64
	)
	if err := r.Scan(&rid, &ch, &loc, &typ, &qty, &state, &digest, &owner, &key, &created, &upd); err != nil {
		return application.Record{}, err
	}
	var rec application.Record
	var err error
	if rec.Reservation.ID, err = id.ParseReservation(rid); err != nil {
		return rec, rangeError{"reservation id"}
	}
	g := inventory.GroupKey{Source: inventory.ManualSource()}
	if ch != nil {
		c, err := id.CharacterFromDB(*ch)
		if err != nil {
			return rec, rangeError{"character id"}
		}
		g.Source = inventory.CharacterSource(c)
	}
	if g.LocationID, err = fromDB(loc, "location id"); err != nil {
		return rec, err
	}
	if g.TypeID, err = typeFromDB(typ); err != nil {
		return rec, err
	}
	if rec.Reservation.Quantity, err = fromDB(qty, "quantity"); err != nil {
		return rec, err
	}
	switch state {
	case "active":
		rec.Reservation.State = inventory.Active
	case "released":
		rec.Reservation.State = inventory.Released
	case "consumed":
		rec.Reservation.State = inventory.Consumed
	default:
		return rec, rangeError{"reservation state"}
	}
	rec.Reservation.Group = g
	rec.Key, rec.Digest, rec.OwnerRef = key, digest, owner
	rec.CreatedAt, rec.UpdatedAt = clock.Millis(created), clock.Millis(upd)
	return rec, nil
}

func (t *wtx) one(st pg.Stmt, arg string) (application.Record, bool) {
	if t.err != nil {
		return application.Record{}, false
	}
	rows, err := t.tx.Query(t.ctx, st, t.ws.String(), arg)
	if err != nil {
		t.fail(err)
		return application.Record{}, false
	}
	var rec application.Record
	found := false
	err = collect(rows, func(r pg.Rows) error {
		var err error
		rec, err = recordOf(r)
		found = err == nil
		return err
	})
	if err != nil {
		t.fail(err)
		return application.Record{}, false
	}
	return rec, found
}

// ByKey implements application.Tx.
func (t *wtx) ByKey(key string) (application.Record, bool) { return t.one(reservationByKey, key) }

// ByID implements application.Tx.
func (t *wtx) ByID(rid id.Reservation) (application.Record, bool) {
	return t.one(reservationByID, rid.String())
}

// Insert implements application.Tx.
func (t *wtx) Insert(r application.Record) {
	if t.err != nil {
		return
	}
	g := r.Reservation.Group
	var ch *int64
	if c, ok := g.Source.Character(); ok {
		v, err := c.ToDB()
		if err != nil {
			t.fail(rangeError{"character id"})
			return
		}
		ch = &v
	}
	loc, err := toDB(g.LocationID, "location id")
	if err != nil {
		t.fail(err)
		return
	}
	qty, err := toDB(r.Reservation.Quantity, "quantity")
	if err != nil {
		t.fail(err)
		return
	}
	_, err = t.tx.Exec(t.ctx, insertReservation, r.Reservation.ID.String(), t.ws.String(), r.Key, r.Digest, r.OwnerRef,
		ch, loc, int64(g.TypeID), qty, r.Reservation.State.String(), int64(r.CreatedAt))
	if err != nil {
		t.fail(err)
	}
}

// SetState implements application.Tx.
func (t *wtx) SetState(rid id.Reservation, state inventory.State, at clock.Millis) {
	if t.err != nil {
		return
	}
	if err := t.tx.ExecExpect(t.ctx, 1, setReservationState, state.String(), int64(at), t.ws.String(), rid.String()); err != nil {
		t.fail(err)
	}
}

// Write implements application.Store. The workspace row is locked before any stock is read: of two
// requests for the last units, the second waits here, then reads the stock with the first one's
// reservation in it. fn may run again after a deadlock or lock timeout; nothing outside the
// database happens inside it.
func (s *Store) Write(ctx context.Context, ws id.Workspace, fn func(application.Tx) error) error {
	return s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		ok, err := lock(ctx, tx, ws)
		if err != nil {
			return err
		}
		if !ok {
			return application.ErrWorkspaceGone
		}
		t := &wtx{view: view{ctx, tx, ws}, tx: tx}
		if err := fn(t); err != nil {
			return err
		}
		return t.err
	})
}
