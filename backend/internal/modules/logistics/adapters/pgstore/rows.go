package pgstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// reader is what a pool and a transaction both do, so one read serves a snapshot and an update.
type reader interface {
	Query(ctx context.Context, st pg.Stmt, args ...any) (pg.Rows, error)
	QueryRow(ctx context.Context, st pg.Stmt, args ...any) pg.Row
}

// Statements are literals, with the column lists written out: the SQL scan accepts no
// concatenation, so a changed column shows in the statement manifest.
var (
	selectTrip = pg.Static("logistics.trips.get",
		`SELECT trip_id, name, origin_label, destination_label, out_gate_jumps,
out_wormholes, in_gate_jumps, in_wormholes, exit_label, exit_kind, exit_reported_at,
cancelled_at, version, updated_at FROM logistics_trips WHERE trip_id = $1 AND workspace_id = $2`)
	selectTripLocked = pg.Static("logistics.trips.lock",
		`SELECT trip_id, name, origin_label, destination_label, out_gate_jumps,
out_wormholes, in_gate_jumps, in_wormholes, exit_label, exit_kind, exit_reported_at,
cancelled_at, version, updated_at FROM logistics_trips WHERE trip_id = $1 AND workspace_id = $2 FOR UPDATE`)
	selectTrips = pg.Static("logistics.trips.list",
		`SELECT trip_id, name, origin_label, destination_label, out_gate_jumps,
out_wormholes, in_gate_jumps, in_wormholes, exit_label, exit_kind, exit_reported_at,
cancelled_at, version, updated_at FROM logistics_trips WHERE workspace_id = $1
ORDER BY updated_at DESC, trip_id`)
	selectHolds = pg.Static("logistics.holds.list",
		`SELECT hold_id, name, capacity_micro_m3, specialised FROM logistics_holds
WHERE trip_id = $1 AND workspace_id = $2 ORDER BY hold_id COLLATE "C"`)
	selectHoldTypes = pg.Static("logistics.holds.types",
		`SELECT t.hold_id, t.type_id FROM logistics_hold_types t
JOIN logistics_holds h ON h.hold_id = t.hold_id
WHERE h.trip_id = $1 AND h.workspace_id = $2 ORDER BY t.hold_id COLLATE "C", t.type_id`)
	selectLines = pg.Static("logistics.lines.of_trip",
		`SELECT line_id, trip_id, leg, hold_id, type_id, quantity,
unit_volume_micro_m3, source_kind, source_character_id, source_location_id, requirement_ref,
value_limit_hundredths, reservation_id, revision, collected, delivered, returned, lost FROM logistics_lines WHERE trip_id = $1 AND workspace_id = $2
ORDER BY created_at, line_id COLLATE "C"`)
	selectAllLines = pg.Static("logistics.lines.of_workspace",
		`SELECT line_id, trip_id, leg, hold_id, type_id, quantity,
unit_volume_micro_m3, source_kind, source_character_id, source_location_id, requirement_ref,
value_limit_hundredths, reservation_id, revision, collected, delivered, returned, lost FROM logistics_lines WHERE workspace_id = $1`)
	selectLineIn = pg.Static("logistics.lines.get_in_trip",
		`SELECT line_id, trip_id, leg, hold_id, type_id, quantity,
unit_volume_micro_m3, source_kind, source_character_id, source_location_id, requirement_ref,
value_limit_hundredths, reservation_id, revision, collected, delivered, returned, lost FROM logistics_lines
WHERE line_id = $1 AND trip_id = $2 AND workspace_id = $3`)
	selectLineOf = pg.Static("logistics.lines.get",
		`SELECT line_id, trip_id, leg, hold_id, type_id, quantity,
unit_volume_micro_m3, source_kind, source_character_id, source_location_id, requirement_ref,
value_limit_hundredths, reservation_id, revision, collected, delivered, returned, lost FROM logistics_lines WHERE line_id = $1 AND workspace_id = $2`)
	selectEvents = pg.Static("logistics.events.of_trip",
		`SELECT at, kind, type_id, quantity, total_after, channel FROM logistics_events
WHERE trip_id = $1 AND workspace_id = $2 ORDER BY event_id`)
)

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

func optU32(v *int64) (*uint32, error) {
	if v == nil {
		return nil, nil
	}
	if *v < 0 || *v > 1<<32-1 {
		return nil, errors.New("value out of range")
	}
	n := uint32(*v)
	return &n, nil
}

func optI64(v *uint32) *int64 {
	if v == nil {
		return nil
	}
	n := int64(*v)
	return &n
}

func typeOf(v int64) (id.Type, error) {
	if v < 0 || v > 1<<32-1 {
		return 0, errors.New("type id out of range")
	}
	return id.Type(uint32(v)), nil
}

func scanTrip(r pg.Row) (application.TripRow, error) {
	var (
		t                    application.TripRow
		outJ, outW, inJ, inW *int64
		label, kind          *string
		reported, cancelled  *int64
		version, updatedAt   int64
	)
	if err := r.Scan(&t.ID, &t.Name, &t.OriginLabel, &t.DestinationLabel, &outJ, &outW, &inJ, &inW,
		&label, &kind, &reported, &cancelled, &version, &updatedAt); err != nil {
		return t, err
	}
	var err error
	if t.Outbound.GateJumps, err = optU32(outJ); err != nil {
		return t, err
	}
	if t.Outbound.WormholeCrossings, err = optU32(outW); err != nil {
		return t, err
	}
	if t.Inbound.GateJumps, err = optU32(inJ); err != nil {
		return t, err
	}
	if t.Inbound.WormholeCrossings, err = optU32(inW); err != nil {
		return t, err
	}
	if label != nil && kind != nil && reported != nil {
		k := application.ExitKind(*kind)
		if k != application.ExitGate && k != application.ExitWormhole {
			return t, fmt.Errorf("exit kind %q", *kind)
		}
		t.Exit = &application.ExitRow{Label: *label, Kind: k, At: clock.Millis(*reported)}
	}
	if cancelled != nil {
		at := clock.Millis(*cancelled)
		t.CancelledAt = &at
	}
	if t.Version, err = u64(version); err != nil {
		return t, err
	}
	t.UpdatedAt = clock.Millis(updatedAt)
	return t, nil
}

func scanLine(r pg.Row) (application.LineRow, error) {
	var (
		l                                              application.LineRow
		leg                                            string
		typeID, quantity, unit                         int64
		kind                                           *string
		character, location, limit                     *int64
		reservation                                    *string
		revision, collected, delivered, returned, lost int64
	)
	if err := r.Scan(&l.ID, &l.TripID, &leg, &l.HoldID, &typeID, &quantity, &unit, &kind, &character,
		&location, &l.RequirementRef, &limit, &reservation, &revision, &collected, &delivered,
		&returned, &lost); err != nil {
		return l, err
	}
	var ok bool
	if l.Leg, ok = domain.ParseLeg(leg); !ok {
		return l, fmt.Errorf("leg %q", leg)
	}
	var err error
	if l.TypeID, err = typeOf(typeID); err != nil {
		return l, err
	}
	for _, f := range []struct {
		to   *uint64
		from int64
	}{{&l.Quantity, quantity}, {&l.UnitVolumeMicroM3, unit}, {&l.Revision, revision},
		{&l.Collected, collected}, {&l.Delivered, delivered}, {&l.Returned, returned}, {&l.Lost, lost}} {
		if *f.to, err = u64(f.from); err != nil {
			return l, err
		}
	}
	l.ValueLimitHundredths = limit
	if reservation != nil {
		l.ReservationID = *reservation
	}
	if kind != nil {
		if location == nil {
			return l, errors.New("line source without a location")
		}
		loc, err := u64(*location)
		if err != nil {
			return l, err
		}
		g := inventory.GroupKey{LocationID: loc, TypeID: l.TypeID}
		switch *kind {
		case "manual":
			g.Source = inventory.ManualSource()
		case "character":
			if character == nil {
				return l, errors.New("character source without a character")
			}
			c, err := id.CharacterFromDB(*character)
			if err != nil {
				return l, err
			}
			g.Source = inventory.CharacterSource(c)
		default:
			return l, fmt.Errorf("source kind %q", *kind)
		}
		l.Source = &g
	}
	return l, nil
}

func readTrip(ctx context.Context, r reader, ws id.Workspace, trip string, lock bool) (application.TripRow, error) {
	st := selectTrip
	if lock {
		st = selectTripLocked
	}
	t, err := scanTrip(r.QueryRow(ctx, st, trip, ws.String()))
	if errors.Is(err, pg.ErrNoRows) {
		return t, application.ErrNotFound
	}
	return t, err
}

func readTrips(ctx context.Context, r reader, ws id.Workspace) ([]application.TripRow, error) {
	rows, err := r.Query(ctx, selectTrips, ws.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []application.TripRow
	for rows.Next() {
		t, err := scanTrip(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func readLines(ctx context.Context, r reader, st pg.Stmt, args ...any) ([]application.LineRow, error) {
	rows, err := r.Query(ctx, st, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []application.LineRow
	for rows.Next() {
		l, err := scanLine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func readLine(ctx context.Context, r reader, st pg.Stmt, args ...any) (application.LineRow, error) {
	l, err := scanLine(r.QueryRow(ctx, st, args...))
	if errors.Is(err, pg.ErrNoRows) {
		return l, application.ErrNotFound
	}
	return l, err
}

func readHolds(ctx context.Context, r reader, ws id.Workspace, trip string) ([]application.HoldRow, error) {
	rows, err := r.Query(ctx, selectHolds, trip, ws.String())
	if err != nil {
		return nil, err
	}
	var out []application.HoldRow
	for rows.Next() {
		var (
			h                 application.HoldRow
			capacity, special int64
		)
		if err := rows.Scan(&h.ID, &h.Name, &capacity, &special); err != nil {
			rows.Close()
			return nil, err
		}
		if h.CapacityMicroM3, err = u64(capacity); err != nil {
			rows.Close()
			return nil, err
		}
		h.Specialised = special == 1
		out = append(out, h)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	types, err := r.Query(ctx, selectHoldTypes, trip, ws.String())
	if err != nil {
		return nil, err
	}
	defer types.Close()
	byHold := map[string][]id.Type{}
	for types.Next() {
		var (
			hold string
			t    int64
		)
		if err := types.Scan(&hold, &t); err != nil {
			return nil, err
		}
		ty, err := typeOf(t)
		if err != nil {
			return nil, err
		}
		byHold[hold] = append(byHold[hold], ty)
	}
	if err := types.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Specialised {
			out[i].Accepted = byHold[out[i].ID]
			if out[i].Accepted == nil {
				out[i].Accepted = []id.Type{}
			}
		}
	}
	return out, nil
}

func readEvents(ctx context.Context, r reader, ws id.Workspace, trip string) ([]application.CustodyEvent, error) {
	rows, err := r.Query(ctx, selectEvents, trip, ws.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []application.CustodyEvent
	for rows.Next() {
		var (
			e                      application.CustodyEvent
			at, t, quantity, total int64
			kind, channel          string
		)
		if err := rows.Scan(&at, &kind, &t, &quantity, &total, &channel); err != nil {
			return nil, err
		}
		e.At, e.Kind, e.Channel = clock.Millis(at), application.EventKind(kind), application.Channel(channel)
		if e.TypeID, err = typeOf(t); err != nil {
			return nil, err
		}
		if e.Quantity, err = u64(quantity); err != nil {
			return nil, err
		}
		if e.TotalAfter, err = u64(total); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func readRecord(ctx context.Context, r reader, ws id.Workspace, trip string) (application.Record, error) {
	var rec application.Record
	var err error
	if rec.Trip, err = readTrip(ctx, r, ws, trip, false); err != nil {
		return rec, err
	}
	if rec.Holds, err = readHolds(ctx, r, ws, trip); err != nil {
		return rec, err
	}
	if rec.Lines, err = readLines(ctx, r, selectLines, trip, ws.String()); err != nil {
		return rec, err
	}
	rec.Events, err = readEvents(ctx, r, ws, trip)
	return rec, err
}

// answer passes the module's own errors through and turns everything else into ErrUnavailable,
// keeping the cause for the log.
func answer(err error) error {
	var (
		invalid application.Invalid
		blocked application.Blocked
		fits    *application.DoesNotFit
		short   *application.Insufficient
	)
	switch {
	case err == nil, fault.IsCancellation(err):
		return err
	case errors.Is(err, application.ErrNotFound), errors.Is(err, application.ErrConflict),
		errors.Is(err, application.ErrPaused), errors.Is(err, application.ErrUnavailable),
		errors.As(err, &invalid), errors.As(err, &blocked), errors.As(err, &fits), errors.As(err, &short):
		return err
	}
	return application.Unavailable(err)
}
