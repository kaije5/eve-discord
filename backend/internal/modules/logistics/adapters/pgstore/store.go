// Package pgstore is the PostgreSQL adapter of logistics. It owns the logistics_* tables. Every
// query is scoped to a workspace: another workspace's id answers "not found". Every change to a
// trip or to anything it owns takes the trip row lock first, so two requests for one trip run one
// after the other; counting a workspace's trips and adding one takes the workspace row lock.
// Reads use one REPEATABLE READ snapshot, so a trip never comes back with lines of another
// version. Nothing here logs cargo, places or exit text, and no transaction spans a network call.
package pgstore

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var (
	lockWorkspace = pg.Static("logistics.workspace.lock",
		`SELECT 1::bigint FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE`)
	countOpen = pg.Static("logistics.trips.count_open",
		`SELECT COUNT(*) FROM logistics_trips t WHERE t.workspace_id = $1 AND (
EXISTS (SELECT 1 FROM logistics_lines l WHERE l.trip_id = t.trip_id
        AND l.collected > l.delivered + l.returned + l.lost)
OR (t.cancelled_at IS NULL AND (
    NOT EXISTS (SELECT 1 FROM logistics_lines l WHERE l.trip_id = t.trip_id)
    OR EXISTS (SELECT 1 FROM logistics_lines l WHERE l.trip_id = t.trip_id
               AND l.collected < l.quantity)
))
)`)
	insertTrip = pg.Static("logistics.trips.insert",
		`INSERT INTO logistics_trips
(trip_id, workspace_id, name, origin_label, destination_label, version, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, 1, $6, $7)`)
	touchTrip = pg.Static("logistics.trips.touch",
		`UPDATE logistics_trips SET version = version + 1, updated_at = $1
WHERE trip_id = $2 AND workspace_id = $3`)
	updateHeader = pg.Static("logistics.trips.update_header",
		`UPDATE logistics_trips SET name = $1, origin_label = $2, destination_label = $3,
out_gate_jumps = $4, out_wormholes = $5, in_gate_jumps = $6, in_wormholes = $7
WHERE trip_id = $8 AND workspace_id = $9`)
	setExit = pg.Static("logistics.trips.set_exit",
		`UPDATE logistics_trips SET exit_label = $1, exit_kind = $2, exit_reported_at = $3
WHERE trip_id = $4 AND workspace_id = $5`)
	markCancelled = pg.Static("logistics.trips.mark_cancelled",
		`UPDATE logistics_trips SET cancelled_at = $1 WHERE trip_id = $2 AND workspace_id = $3`)

	insertHold = pg.Static("logistics.holds.insert",
		`INSERT INTO logistics_holds (hold_id, trip_id, workspace_id, name, capacity_micro_m3, specialised)
VALUES ($1, $2, $3, $4, $5, $6)`)
	insertHoldType = pg.Static("logistics.holds.insert_type",
		`INSERT INTO logistics_hold_types (hold_id, type_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`)
	deleteHold = pg.Static("logistics.holds.delete",
		`DELETE FROM logistics_holds WHERE hold_id = $1 AND trip_id = $2 AND workspace_id = $3`)
	countHolds = pg.Static("logistics.holds.count",
		`SELECT COUNT(*) FROM logistics_holds WHERE trip_id = $1`)

	insertLine = pg.Static("logistics.lines.insert",
		`INSERT INTO logistics_lines
(line_id, trip_id, workspace_id, leg, hold_id, type_id, quantity, unit_volume_micro_m3,
source_kind, source_character_id, source_location_id, requirement_ref, value_limit_hundredths,
created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`)
	deleteLine = pg.Static("logistics.lines.delete",
		`DELETE FROM logistics_lines WHERE line_id = $1 AND workspace_id = $2`)
	setReservation = pg.Static("logistics.lines.set_reservation",
		`UPDATE logistics_lines SET reservation_id = $1, revision = $2, updated_at = $3
WHERE line_id = $4 AND workspace_id = $5 AND reservation_id IS NULL AND collected = 0`)
	clearReservation = pg.Static("logistics.lines.clear_reservation",
		`UPDATE logistics_lines SET reservation_id = NULL WHERE workspace_id = $1 AND line_id = $2`)
	reservationSaved = pg.Static("logistics.lines.reservation_saved",
		`SELECT EXISTS (SELECT 1 FROM logistics_lines
WHERE workspace_id = $1 AND line_id = $2 AND reservation_id = $3)`)
	advanceRevision = pg.Static("logistics.lines.advance_revision",
		`UPDATE logistics_lines SET revision = GREATEST(revision, $1)
WHERE workspace_id = $2 AND line_id = $3 AND reservation_id IS NULL`)
	setCollected = pg.Static("logistics.lines.set_collected",
		`UPDATE logistics_lines SET collected = $1, updated_at = $2
WHERE line_id = $3 AND workspace_id = $4 AND collected = $5`)
	setDelivered = pg.Static("logistics.lines.set_delivered",
		`UPDATE logistics_lines SET delivered = $1, updated_at = $2
WHERE line_id = $3 AND workspace_id = $4 AND delivered = $5`)
	setReturned = pg.Static("logistics.lines.set_returned",
		`UPDATE logistics_lines SET returned = $1, updated_at = $2
WHERE line_id = $3 AND workspace_id = $4 AND returned = $5`)
	setLost = pg.Static("logistics.lines.set_lost",
		`UPDATE logistics_lines SET lost = $1, updated_at = $2
WHERE line_id = $3 AND workspace_id = $4 AND lost = $5`)

	insertEvent = pg.Static("logistics.events.insert",
		`INSERT INTO logistics_events
(workspace_id, trip_id, line_id, kind, type_id, quantity, total_after, channel, at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`)

	queueRelease = pg.Static("logistics.releases.queue",
		`INSERT INTO logistics_pending_releases (workspace_id, reservation_id)
VALUES ($1, $2) ON CONFLICT DO NOTHING`)
	pendingWorkspaces = pg.Static("logistics.releases.workspaces",
		`SELECT DISTINCT workspace_id FROM logistics_pending_releases ORDER BY workspace_id`)
	pendingOf = pg.Static("logistics.releases.of_workspace",
		`SELECT reservation_id FROM logistics_pending_releases WHERE workspace_id = $1
ORDER BY reservation_id`)
	donePending = pg.Static("logistics.releases.done",
		`DELETE FROM logistics_pending_releases WHERE workspace_id = $1 AND reservation_id = $2`)

	lockTripsForErase = pg.Static("logistics.erase.lock_trips",
		`SELECT trip_id FROM logistics_trips WHERE workspace_id = $1 ORDER BY trip_id FOR UPDATE`)
	eraseReleases = pg.Static("logistics.erase.pending_releases",
		`DELETE FROM logistics_pending_releases WHERE workspace_id = $1`)
	eraseEvents = pg.Static("logistics.erase.events",
		`DELETE FROM logistics_events WHERE workspace_id = $1`)
	eraseLines = pg.Static("logistics.erase.lines",
		`DELETE FROM logistics_lines WHERE workspace_id = $1`)
	eraseHolds = pg.Static("logistics.erase.holds",
		`DELETE FROM logistics_holds WHERE workspace_id = $1`)
	eraseTrips = pg.Static("logistics.erase.trips",
		`DELETE FROM logistics_trips WHERE workspace_id = $1`)

	lockTripsOfCharacter = pg.Static("logistics.character.lock_trips",
		`SELECT trip_id FROM logistics_trips
WHERE workspace_id = $1 AND trip_id IN (
    SELECT trip_id FROM logistics_lines
    WHERE workspace_id = $1 AND source_character_id = $2 AND collected = 0)
ORDER BY trip_id FOR UPDATE`)
	dropCharacterLines = pg.Static("logistics.character.drop_lines",
		`DELETE FROM logistics_lines
WHERE workspace_id = $1 AND source_character_id = $2 AND collected = 0`)
	bumpTripVersion = pg.Static("logistics.character.bump_trip",
		`UPDATE logistics_trips SET version = version + 1 WHERE trip_id = $1 AND workspace_id = $2`)
)

const maxAttempts = 4

// Store implements application.Store.
type Store struct{ db *pg.Pool }

// New returns the store over the pool.
func New(db *pg.Pool) *Store { return &Store{db: db} }

var _ application.Store = (*Store)(nil)

func (s *Store) snapshot(ctx context.Context, fn func(ctx context.Context, tx *pg.Tx) error) error {
	return answer(s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: maxAttempts}, fn))
}

// Trip reads one trip with its holds, lines and history from one snapshot.
func (s *Store) Trip(ctx context.Context, ws id.Workspace, trip string) (application.Record, error) {
	var rec application.Record
	err := s.snapshot(ctx, func(ctx context.Context, tx *pg.Tx) (err error) {
		rec, err = readRecord(ctx, tx, ws, trip)
		return err
	})
	return rec, err
}

// Trips reads every trip of the workspace with all its lines from one snapshot.
func (s *Store) Trips(ctx context.Context, ws id.Workspace) ([]application.TripRow, []application.LineRow, error) {
	var (
		trips []application.TripRow
		lines []application.LineRow
	)
	err := s.snapshot(ctx, func(ctx context.Context, tx *pg.Tx) (err error) {
		if trips, err = readTrips(ctx, tx, ws); err != nil {
			return err
		}
		lines, err = readLines(ctx, tx, selectAllLines, ws.String())
		return err
	})
	return trips, lines, err
}

// Line reads one line of the workspace.
func (s *Store) Line(ctx context.Context, ws id.Workspace, line string) (application.LineRow, error) {
	l, err := readLine(ctx, s.db, selectLineOf, line, ws.String())
	return l, answer(err)
}

// TripHeader reads one trip row without locking it.
func (s *Store) TripHeader(ctx context.Context, ws id.Workspace, trip string) (application.TripRow, error) {
	t, err := readTrip(ctx, s.db, ws, trip, false)
	return t, answer(err)
}

// AdvanceRevision moves a line without a reservation to at least revision.
func (s *Store) AdvanceRevision(ctx context.Context, ws id.Workspace, line string, revision uint64) error {
	n, err := i64(revision)
	if err != nil {
		return answer(err)
	}
	_, err = s.db.Exec(ctx, advanceRevision, n, ws.String(), line)
	return answer(err)
}

// Update runs fn in one transaction of the workspace.
func (s *Store) Update(ctx context.Context, ws id.Workspace, fn func(ctx context.Context, tx application.Tx) error) error {
	return answer(s.db.InTx(ctx, pg.TxOptions{MaxAttempts: maxAttempts}, func(ctx context.Context, tx *pg.Tx) error {
		return fn(ctx, &update{tx: tx, ws: ws})
	}))
}

// PendingWorkspaces lists the workspaces that have releases waiting.
func (s *Store) PendingWorkspaces(ctx context.Context) ([]id.Workspace, error) {
	rows, err := s.db.Query(ctx, pendingWorkspaces)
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
		ws, err := id.ParseWorkspace(raw)
		if err != nil {
			return nil, answer(err)
		}
		out = append(out, ws)
	}
	return out, answer(rows.Err())
}

// Pending lists a workspace's reservations that still have to be released.
func (s *Store) Pending(ctx context.Context, ws id.Workspace) ([]string, error) {
	rows, err := s.db.Query(ctx, pendingOf, ws.String())
	if err != nil {
		return nil, answer(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, answer(err)
		}
		out = append(out, r)
	}
	return out, answer(rows.Err())
}

// DonePending removes a release that happened.
func (s *Store) DonePending(ctx context.Context, ws id.Workspace, reservation string) error {
	_, err := s.db.Exec(ctx, donePending, ws.String(), reservation)
	return answer(err)
}

// EraseWorkspace removes every row of the workspace and returns how many it removed. It locks the
// trips first, in id order, so it waits for a running change and a later one finds nothing.
func (s *Store) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	var removed uint64
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: maxAttempts}, func(ctx context.Context, tx *pg.Tx) error {
		removed = 0
		rows, err := tx.Query(ctx, lockTripsForErase, ws.String())
		if err != nil {
			return err
		}
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, st := range []pg.Stmt{eraseReleases, eraseEvents, eraseLines, eraseHolds, eraseTrips} {
			n, err := tx.Exec(ctx, st, ws.String())
			if err != nil {
				return err
			}
			removed += uint64(n)
		}
		return nil
	})
	return removed, answer(err)
}

// CharacterRemoved drops the character's uncollected outbound lines and keeps collected goods.
func (s *Store) CharacterRemoved(ctx context.Context, ws id.Workspace, ch id.Character) error {
	character, err := ch.ToDB()
	if err != nil {
		return answer(err)
	}
	return answer(s.db.InTx(ctx, pg.TxOptions{MaxAttempts: maxAttempts}, func(ctx context.Context, tx *pg.Tx) error {
		rows, err := tx.Query(ctx, lockTripsOfCharacter, ws.String(), character)
		if err != nil {
			return err
		}
		var trips []string
		for rows.Next() {
			var t string
			if err := rows.Scan(&t); err != nil {
				rows.Close()
				return err
			}
			trips = append(trips, t)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, dropCharacterLines, ws.String(), character); err != nil {
			return err
		}
		for _, t := range trips {
			if _, err := tx.Exec(ctx, bumpTripVersion, t, ws.String()); err != nil {
				return err
			}
		}
		return nil
	}))
}

// update is one workspace's transaction.
type update struct {
	tx *pg.Tx
	ws id.Workspace
}

var _ application.Tx = (*update)(nil)

func (u *update) LockWorkspace(ctx context.Context) (bool, error) {
	var one int64
	err := u.tx.QueryRow(ctx, lockWorkspace, u.ws.String()).Scan(&one)
	if errors.Is(err, pg.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (u *update) CountOpenTrips(ctx context.Context) (uint64, error) {
	var n int64
	if err := u.tx.QueryRow(ctx, countOpen, u.ws.String()).Scan(&n); err != nil {
		return 0, err
	}
	return u64(n)
}

func (u *update) InsertTrip(ctx context.Context, tripID, name, origin, destination string, now clock.Millis) error {
	return u.tx.ExecExpect(ctx, 1, insertTrip, tripID, u.ws.String(), name, origin, destination, int64(now), int64(now))
}

func (u *update) Bump(ctx context.Context, trip string, version uint64, now clock.Millis) (application.TripRow, error) {
	t, err := u.LockTrip(ctx, trip)
	if err != nil {
		return t, err
	}
	if t.Version != version {
		return t, application.ErrConflict
	}
	if t.CancelledAt != nil {
		return t, application.Blocked("This trip is cancelled.")
	}
	return t, u.Touch(ctx, trip, now)
}

func (u *update) LockTrip(ctx context.Context, trip string) (application.TripRow, error) {
	return readTrip(ctx, u.tx, u.ws, trip, true)
}

func (u *update) Touch(ctx context.Context, trip string, now clock.Millis) error {
	_, err := u.tx.Exec(ctx, touchTrip, int64(now), trip, u.ws.String())
	return err
}

func (u *update) UpdateHeader(ctx context.Context, trip string, e application.TripEdit) error {
	_, err := u.tx.Exec(ctx, updateHeader, e.Name, e.OriginLabel, e.DestinationLabel,
		optI64(e.Outbound.GateJumps), optI64(e.Outbound.WormholeCrossings),
		optI64(e.Inbound.GateJumps), optI64(e.Inbound.WormholeCrossings), trip, u.ws.String())
	return err
}

func (u *update) SetExit(ctx context.Context, trip, label string, kind application.ExitKind, now clock.Millis) error {
	_, err := u.tx.Exec(ctx, setExit, label, string(kind), int64(now), trip, u.ws.String())
	return err
}

func (u *update) MarkCancelled(ctx context.Context, trip string, now clock.Millis) error {
	_, err := u.tx.Exec(ctx, markCancelled, int64(now), trip, u.ws.String())
	return err
}

func (u *update) CountHolds(ctx context.Context, trip string) (uint64, error) {
	var n int64
	if err := u.tx.QueryRow(ctx, countHolds, trip).Scan(&n); err != nil {
		return 0, err
	}
	return u64(n)
}

func (u *update) InsertHold(ctx context.Context, trip string, h application.HoldRow) error {
	capacity, err := i64(h.CapacityMicroM3)
	if err != nil {
		return err
	}
	special := int64(0)
	if h.Specialised {
		special = 1
	}
	if err := u.tx.ExecExpect(ctx, 1, insertHold, h.ID, trip, u.ws.String(), h.Name, capacity, special); err != nil {
		return err
	}
	if !h.Specialised {
		return nil
	}
	for _, t := range h.Accepted {
		if _, err := u.tx.Exec(ctx, insertHoldType, h.ID, int64(t)); err != nil {
			return err
		}
	}
	return nil
}

func (u *update) DeleteHold(ctx context.Context, trip, hold string) (bool, error) {
	n, err := u.tx.Exec(ctx, deleteHold, hold, trip, u.ws.String())
	return n == 1, err
}

func (u *update) Holds(ctx context.Context, trip string) ([]application.HoldRow, error) {
	return readHolds(ctx, u.tx, u.ws, trip)
}

func (u *update) Lines(ctx context.Context, trip string) ([]application.LineRow, error) {
	return readLines(ctx, u.tx, selectLines, trip, u.ws.String())
}

func (u *update) LineIn(ctx context.Context, trip, line string) (application.LineRow, error) {
	return readLine(ctx, u.tx, selectLineIn, line, trip, u.ws.String())
}

func (u *update) LineOf(ctx context.Context, line string) (application.LineRow, error) {
	return readLine(ctx, u.tx, selectLineOf, line, u.ws.String())
}

func (u *update) InsertLine(ctx context.Context, l application.NewLineRow, now clock.Millis) error {
	var (
		kind            *string
		character, site *int64
	)
	if l.Source != nil {
		loc, err := i64(l.Source.LocationID)
		if err != nil {
			return err
		}
		site = &loc
		if c, ok := l.Source.Source.Character(); ok {
			db, err := c.ToDB()
			if err != nil {
				return err
			}
			k := "character"
			kind, character = &k, &db
		} else {
			k := "manual"
			kind = &k
		}
	}
	quantity, err := i64(l.Quantity)
	if err != nil {
		return err
	}
	unit, err := i64(l.UnitVolumeMicroM3)
	if err != nil {
		return err
	}
	return u.tx.ExecExpect(ctx, 1, insertLine, l.ID, l.TripID, u.ws.String(), string(l.Leg), l.HoldID,
		int64(l.TypeID), quantity, unit, kind, character, site, l.RequirementRef, l.ValueLimitHundredths,
		int64(now), int64(now))
}

func (u *update) DeleteLine(ctx context.Context, line string) error {
	_, err := u.tx.Exec(ctx, deleteLine, line, u.ws.String())
	return err
}

func (u *update) SetReservation(ctx context.Context, line, reservation string, revision uint64, now clock.Millis) (bool, error) {
	rev, err := i64(revision)
	if err != nil {
		return false, err
	}
	n, err := u.tx.Exec(ctx, setReservation, reservation, rev, int64(now), line, u.ws.String())
	return n == 1, err
}

func (u *update) ClearReservation(ctx context.Context, line string) error {
	_, err := u.tx.Exec(ctx, clearReservation, u.ws.String(), line)
	return err
}

func (u *update) ReservationSaved(ctx context.Context, line, reservation string) (bool, error) {
	var saved bool
	err := u.tx.QueryRow(ctx, reservationSaved, u.ws.String(), line, reservation).Scan(&saved)
	return saved, err
}

func (u *update) AdvanceRevision(ctx context.Context, line string, revision uint64) error {
	rev, err := i64(revision)
	if err != nil {
		return err
	}
	_, err = u.tx.Exec(ctx, advanceRevision, rev, u.ws.String(), line)
	return err
}

func (u *update) SetCounter(ctx context.Context, line string, c application.Counter, expected, target uint64, now clock.Millis) (bool, error) {
	var st pg.Stmt
	switch c {
	case application.Collected:
		st = setCollected
	case application.Delivered:
		st = setDelivered
	case application.Returned:
		st = setReturned
	case application.Lost:
		st = setLost
	default:
		return false, errors.New("unknown counter")
	}
	to, err := i64(target)
	if err != nil {
		return false, err
	}
	from, err := i64(expected)
	if err != nil {
		return false, err
	}
	n, err := u.tx.Exec(ctx, st, to, int64(now), line, u.ws.String(), from)
	return n == 1, err
}

func (u *update) InsertEvent(ctx context.Context, trip, line string, kind application.EventKind, t id.Type, quantity, totalAfter uint64, ch application.Channel, at clock.Millis) error {
	q, err := i64(quantity)
	if err != nil {
		return err
	}
	total, err := i64(totalAfter)
	if err != nil {
		return err
	}
	return u.tx.ExecExpect(ctx, 1, insertEvent, u.ws.String(), trip, line, string(kind), int64(t), q, total, string(ch), int64(at))
}

func (u *update) QueueRelease(ctx context.Context, reservation string) error {
	_, err := u.tx.Exec(ctx, queueRelease, u.ws.String(), reservation)
	return err
}

func (u *update) Record(ctx context.Context, trip string) (application.Record, error) {
	return readRecord(ctx, u.tx, u.ws, trip)
}
