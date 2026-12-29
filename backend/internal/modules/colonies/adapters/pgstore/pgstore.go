// Package pgstore is the PostgreSQL adapter of colonies. It owns the colonies_* tables. Every
// query is scoped to a workspace. The workspace row is locked (FOR NO KEY UPDATE) before a layout
// commit, a pickup insert or a purge, so those cannot interleave with one another; reads of the
// layouts use one REPEATABLE READ snapshot. Nothing here logs planets, pins, types or quantities,
// and no transaction spans a network call.
package pgstore

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var (
	lockWorkspace = pg.Static("colonies.workspace.lock",
		`SELECT 1::bigint FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE`)

	deleteCharacterLayouts = pg.Static("colonies.layouts.delete_character",
		`DELETE FROM colonies_layouts WHERE workspace_id = $1 AND character_id = $2`)
	insertLayout = pg.Static("colonies.layouts.insert",
		`INSERT INTO colonies_layouts (workspace_id, character_id, planet_id, planet_type,
solar_system_id, upgrade_level, last_update, observed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`)
	insertPin = pg.Static("colonies.pins.insert",
		`INSERT INTO colonies_pins (workspace_id, character_id, planet_id, pin_id, type_id, role,
schematic_id, product_type_id, cycle_secs, qty_per_cycle, heads, install_at, expiry_at,
contents_observed)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`)
	insertContent = pg.Static("colonies.contents.insert",
		`INSERT INTO colonies_pin_contents (workspace_id, character_id, planet_id, pin_id, type_id, amount)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (workspace_id, character_id, planet_id, pin_id, type_id)
DO UPDATE SET amount = colonies_pin_contents.amount + EXCLUDED.amount`)
	insertRoute = pg.Static("colonies.routes.insert",
		`INSERT INTO colonies_routes (workspace_id, character_id, planet_id, route_id, source_pin,
destination_pin, content_type, quantity)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`)
	upsertObservation = pg.Static("colonies.observations.upsert",
		`INSERT INTO colonies_observations (workspace_id, character_id, observed_at)
VALUES ($1, $2, $3)
ON CONFLICT (workspace_id, character_id) DO UPDATE SET observed_at = $3`)

	closeStaleReminders = pg.Static("colonies.reminders.close_stale",
		`UPDATE colonies_reminders r SET state = 'closed', closed_at = $3, claimed_until = NULL
WHERE r.workspace_id = $1 AND r.character_id = $2 AND r.state = 'pending'
AND NOT EXISTS (
SELECT 1 FROM colonies_pins p
WHERE p.workspace_id = r.workspace_id AND p.character_id = r.character_id
AND p.planet_id = r.planet_id AND p.pin_id = r.pin_id
AND p.expiry_at = r.expiry_at)`)
	reminderCandidates = pg.Static("colonies.reminders.candidates",
		`SELECT planet_id, pin_id, expiry_at FROM colonies_pins
WHERE workspace_id = $1 AND character_id = $2 AND role = 'extractor' AND expiry_at > $3
ORDER BY planet_id, pin_id`)
	insertReminder = pg.Static("colonies.reminders.insert",
		`INSERT INTO colonies_reminders (reminder_id, workspace_id, character_id, planet_id, pin_id,
expiry_at, lead_secs, state, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8)
ON CONFLICT (workspace_id, character_id, planet_id, pin_id, expiry_at, lead_secs) DO NOTHING`)

	readHeads = pg.Static("colonies.layouts.read",
		`SELECT character_id, planet_id, planet_type, solar_system_id, upgrade_level, last_update, observed_at
FROM colonies_layouts WHERE workspace_id = $1 ORDER BY character_id, planet_id`)
	readPins = pg.Static("colonies.pins.read",
		`SELECT character_id, planet_id, pin_id, type_id, role, schematic_id, product_type_id,
cycle_secs, qty_per_cycle, heads, install_at, expiry_at, contents_observed
FROM colonies_pins WHERE workspace_id = $1 ORDER BY pin_id`)
	readContents = pg.Static("colonies.contents.read",
		`SELECT character_id, planet_id, pin_id, type_id, amount
FROM colonies_pin_contents WHERE workspace_id = $1 ORDER BY type_id`)
	readRoutes = pg.Static("colonies.routes.read",
		`SELECT character_id, planet_id, route_id, source_pin, destination_pin, content_type, quantity
FROM colonies_routes WHERE workspace_id = $1 ORDER BY route_id`)

	insertPickup = pg.Static("colonies.pickups.insert",
		`INSERT INTO colonies_pickups (pickup_id, workspace_id, character_id, planet_id, type_id,
proposed_amount, proposed_basis, state, proposed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'proposed', $8)
RETURNING pickup_id, character_id, planet_id, type_id, proposed_amount, proposed_basis, state,
collected, confirm_key, proposed_at, confirmed_at`)
	confirmPickup = pg.Static("colonies.pickups.confirm",
		`UPDATE colonies_pickups
SET state = 'confirmed', collected = $3, confirm_key = $4, confirmed_at = $5
WHERE workspace_id = $1 AND pickup_id = $2 AND state = 'proposed'
RETURNING pickup_id, character_id, planet_id, type_id, proposed_amount, proposed_basis, state,
collected, confirm_key, proposed_at, confirmed_at`)
	pickupByID = pg.Static("colonies.pickups.by_id",
		`SELECT pickup_id, character_id, planet_id, type_id, proposed_amount, proposed_basis, state,
collected, confirm_key, proposed_at, confirmed_at
FROM colonies_pickups WHERE workspace_id = $1 AND pickup_id = $2`)
	listPickups = pg.Static("colonies.pickups.list",
		`SELECT pickup_id, character_id, planet_id, type_id, proposed_amount, proposed_basis, state,
collected, confirm_key, proposed_at, confirmed_at
FROM colonies_pickups WHERE workspace_id = $1 ORDER BY proposed_at, pickup_id`)

	deleteCharacterPickups = pg.Static("colonies.pickups.delete_character",
		`DELETE FROM colonies_pickups WHERE workspace_id = $1 AND character_id = $2`)
	deleteCharacterObservation = pg.Static("colonies.observations.delete_character",
		`DELETE FROM colonies_observations WHERE workspace_id = $1 AND character_id = $2`)
	deleteCharacterReminders = pg.Static("colonies.reminders.delete_character",
		`DELETE FROM colonies_reminders WHERE workspace_id = $1 AND character_id = $2`)

	eraseReminders = pg.Static("colonies.erase.reminders", `DELETE FROM colonies_reminders WHERE workspace_id = $1`)
	erasePickups   = pg.Static("colonies.erase.pickups", `DELETE FROM colonies_pickups WHERE workspace_id = $1`)
	eraseLayouts   = pg.Static("colonies.erase.layouts", `DELETE FROM colonies_layouts WHERE workspace_id = $1`)
	eraseObserved  = pg.Static("colonies.erase.observations", `DELETE FROM colonies_observations WHERE workspace_id = $1`)

	claimReminders = pg.Static("colonies.reminders.claim",
		`WITH due AS (
SELECT r.reminder_id FROM colonies_reminders r
WHERE r.state = 'pending'
AND (r.claimed_until IS NULL OR r.claimed_until <= $1)
AND r.expiry_at - r.lead_secs * 1000 <= $1
AND EXISTS (
SELECT 1 FROM colonies_pins p
WHERE p.workspace_id = r.workspace_id AND p.character_id = r.character_id
AND p.planet_id = r.planet_id AND p.pin_id = r.pin_id
AND p.expiry_at = r.expiry_at)
ORDER BY r.expiry_at, r.reminder_id LIMIT $3 FOR UPDATE SKIP LOCKED)
UPDATE colonies_reminders r SET claimed_until = $2
FROM due, colonies_layouts l
WHERE r.reminder_id = due.reminder_id
AND l.workspace_id = r.workspace_id AND l.character_id = r.character_id
AND l.planet_id = r.planet_id
RETURNING r.reminder_id, r.workspace_id, r.expiry_at, r.lead_secs, l.planet_type`)
	reminderStillCurrent = pg.Static("colonies.reminders.still_current",
		`SELECT 1::bigint FROM colonies_reminders r
WHERE r.reminder_id = $1 AND r.state = 'pending'
AND EXISTS (
SELECT 1 FROM colonies_pins x
WHERE x.workspace_id = r.workspace_id AND x.character_id = r.character_id
AND x.planet_id = r.planet_id AND x.pin_id = r.pin_id
AND x.expiry_at = r.expiry_at)`)
	closeReminder = pg.Static("colonies.reminders.close",
		`UPDATE colonies_reminders
SET state = CASE WHEN $2::boolean THEN 'sent' ELSE 'closed' END, closed_at = $3, claimed_until = NULL
WHERE reminder_id = $1 AND state = 'pending'`)
	releaseReminder = pg.Static("colonies.reminders.release",
		`UPDATE colonies_reminders SET claimed_until = NULL WHERE reminder_id = $1 AND state = 'pending'`)
)

// Store implements the application's Store and ReminderStore.
type Store struct {
	db  *pg.Pool
	ids application.IDs
}

var (
	_ application.Store         = (*Store)(nil)
	_ application.ReminderStore = (*Store)(nil)
)

// New returns the store. ids makes reminder identifiers.
func New(db *pg.Pool, ids application.IDs) *Store { return &Store{db: db, ids: ids} }

// unavailable classifies a storage failure. The text names no planet or good; the cause stays in
// the chain for logs.
func unavailable(err error) error {
	if err == nil || fault.IsCancellation(err) {
		return err
	}
	var f *fault.Error
	if errors.As(err, &f) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, "colonies storage failure", err)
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

func optU64(v *int64) (uint64, error) {
	if v == nil {
		return 0, nil
	}
	return u64(*v)
}

func (s *Store) locked(ctx context.Context, tx *pg.Tx, ws id.Workspace) (bool, error) {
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

// CommitLayouts implements application.Store. Repeating the call with the same layouts changes
// nothing but observed_at: the reminders already there are kept as they are.
func (s *Store) CommitLayouts(ctx context.Context, ws id.Workspace, ch id.Character, layouts []domain.Layout, observedAt, now clock.Millis) error {
	c, err := ch.ToDB()
	if err != nil {
		return unavailable(err)
	}
	err = s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		ok, err := s.locked(ctx, tx, ws)
		if err != nil {
			return err
		}
		if !ok {
			return colonies.ErrNotFound
		}
		if _, err := tx.Exec(ctx, deleteCharacterLayouts, ws.String(), c); err != nil {
			return err
		}
		for _, l := range layouts {
			if err := writeLayout(ctx, tx, ws, c, l, observedAt); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, upsertObservation, ws.String(), c, int64(observedAt)); err != nil {
			return err
		}
		return s.reconcileReminders(ctx, tx, ws, c, now)
	})
	if errors.Is(err, colonies.ErrNotFound) {
		return colonies.ErrNotFound
	}
	return unavailable(err)
}

func writeLayout(ctx context.Context, tx *pg.Tx, ws id.Workspace, c int64, l domain.Layout, observedAt clock.Millis) error {
	planet, err := i64(l.PlanetID)
	if err != nil {
		return err
	}
	system, err := i64(l.SolarSystemID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, insertLayout, ws.String(), c, planet, l.PlanetType, system, int64(l.UpgradeLevel), int64(l.LastUpdate), int64(observedAt)); err != nil {
		return err
	}
	for _, p := range l.Pins {
		if err := writePin(ctx, tx, ws, c, planet, p); err != nil {
			return err
		}
	}
	for _, r := range l.Routes {
		route, err1 := i64(r.RouteID)
		src, err2 := i64(r.Source)
		dst, err3 := i64(r.Destination)
		qty, err4 := i64(r.Quantity)
		if err := errors.Join(err1, err2, err3, err4); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, insertRoute, ws.String(), c, planet, route, src, dst, int64(r.ContentType), qty); err != nil {
			return err
		}
	}
	return nil
}

func writePin(ctx context.Context, tx *pg.Tx, ws id.Workspace, c, planet int64, p domain.Pin) error {
	pinID, err := i64(p.PinID)
	if err != nil {
		return err
	}
	var schematic, product, cycle, qty, heads, install, expiry *int64
	role := "other"
	switch p.Role {
	case domain.RoleExtractor:
		role = "extractor"
		e := p.Extractor
		if e.Product != nil {
			v := int64(*e.Product)
			product = &v
		}
		cy, err1 := i64(e.CycleSecs)
		q, err2 := i64(e.QtyPerCycle)
		if err := errors.Join(err1, err2); err != nil {
			return err
		}
		h := int64(e.Heads)
		cycle, qty, heads = &cy, &q, &h
		if e.Install != nil {
			v := int64(*e.Install)
			install = &v
		}
		if e.Expiry != nil {
			v := int64(*e.Expiry)
			expiry = &v
		}
	case domain.RoleFactory:
		role = "factory"
		if p.Schematic != nil {
			v := int64(*p.Schematic)
			schematic = &v
		}
	}
	observed := int64(0)
	if p.Contents.Observed {
		observed = 1
	}
	if _, err := tx.Exec(ctx, insertPin, ws.String(), c, planet, pinID, int64(p.Type), role, schematic, product, cycle, qty, heads, install, expiry, observed); err != nil {
		return err
	}
	for _, st := range p.Contents.Stacks {
		amount, err := i64(st.Amount)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, insertContent, ws.String(), c, planet, pinID, int64(st.Type), amount); err != nil {
			return err
		}
	}
	return nil
}

// reconcileReminders closes what no longer matches an extractor of the current layout (restarted,
// removed or replaced) and creates what is missing. An existing reminder is left alone.
func (s *Store) reconcileReminders(ctx context.Context, tx *pg.Tx, ws id.Workspace, c int64, now clock.Millis) error {
	if _, err := tx.Exec(ctx, closeStaleReminders, ws.String(), c, int64(now)); err != nil {
		return err
	}
	type cand struct{ planet, pin, expiry int64 }
	var cands []cand
	rows, err := tx.Query(ctx, reminderCandidates, ws.String(), c, int64(now))
	if err != nil {
		return err
	}
	for rows.Next() {
		var x cand
		if err := rows.Scan(&x.planet, &x.pin, &x.expiry); err != nil {
			rows.Close()
			return err
		}
		cands = append(cands, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, lead := range domain.ReminderLeads {
		for _, x := range cands {
			if _, err := tx.Exec(ctx, insertReminder, s.ids.Hex(), ws.String(), c, x.planet, x.pin, x.expiry, int64(lead/time.Second), int64(now)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Layouts implements application.Store: all four tables in one repeatable-read snapshot, so a
// sync that replaces a colony meanwhile is seen whole or not at all.
func (s *Store) Layouts(ctx context.Context, ws id.Workspace) ([]application.StoredLayout, error) {
	var out []application.StoredLayout
	err := s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true}, func(ctx context.Context, tx *pg.Tx) error {
		var err error
		out, err = readLayouts(ctx, tx, ws)
		return err
	})
	if err != nil {
		return nil, unavailable(err)
	}
	return out, nil
}

type layoutKey struct{ character, planet int64 }
type pinKey struct{ character, planet, pin int64 }

func readLayouts(ctx context.Context, tx *pg.Tx, ws id.Workspace) ([]application.StoredLayout, error) {
	byKey := map[layoutKey]*application.StoredLayout{}
	var order []layoutKey

	rows, err := tx.Query(ctx, readHeads, ws.String())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c, p, system, level, last, observed int64
		var ptype string
		if err := rows.Scan(&c, &p, &ptype, &system, &level, &last, &observed); err != nil {
			rows.Close()
			return nil, err
		}
		ch, err1 := id.CharacterFromDB(c)
		planet, err2 := u64(p)
		sys, err3 := u64(system)
		if err := errors.Join(err1, err2, err3); err != nil {
			rows.Close()
			return nil, err
		}
		k := layoutKey{c, p}
		byKey[k] = &application.StoredLayout{
			Layout: domain.Layout{Character: ch, PlanetID: planet, PlanetType: ptype, SolarSystemID: sys,
				UpgradeLevel: uint8(level), LastUpdate: clock.Millis(last)},
			ObservedAt: clock.Millis(observed),
		}
		order = append(order, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	stacks := map[pinKey][]domain.Stack{}
	rows, err = tx.Query(ctx, readContents, ws.String())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c, p, pin, t, amount int64
		if err := rows.Scan(&c, &p, &pin, &t, &amount); err != nil {
			rows.Close()
			return nil, err
		}
		a, err := u64(amount)
		if err != nil {
			rows.Close()
			return nil, err
		}
		k := pinKey{c, p, pin}
		stacks[k] = append(stacks[k], domain.Stack{Type: id.Type(t), Amount: a})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = tx.Query(ctx, readPins, ws.String())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c, p, pinID, t, observed int64
		var role string
		var schematic, product, cycle, qty, heads, install, expiry *int64
		if err := rows.Scan(&c, &p, &pinID, &t, &role, &schematic, &product, &cycle, &qty, &heads, &install, &expiry, &observed); err != nil {
			rows.Close()
			return nil, err
		}
		l := byKey[layoutKey{c, p}]
		if l == nil {
			continue
		}
		pid, err := u64(pinID)
		if err != nil {
			rows.Close()
			return nil, err
		}
		pin := domain.Pin{PinID: pid, Type: id.Type(t)}
		if observed == 1 {
			pin.Contents = domain.Contents{Observed: true, Stacks: stacks[pinKey{c, p, pinID}]}
		}
		switch role {
		case "extractor":
			pin.Role = domain.RoleExtractor
			cy, err1 := optU64(cycle)
			q, err2 := optU64(qty)
			if err := errors.Join(err1, err2); err != nil {
				rows.Close()
				return nil, err
			}
			e := domain.Extractor{CycleSecs: cy, QtyPerCycle: q}
			if heads != nil {
				e.Heads = uint32(*heads)
			}
			if product != nil {
				v := id.Type(*product)
				e.Product = &v
			}
			if install != nil {
				v := clock.Millis(*install)
				e.Install = &v
			}
			if expiry != nil {
				v := clock.Millis(*expiry)
				e.Expiry = &v
			}
			pin.Extractor = e
		case "factory":
			pin.Role = domain.RoleFactory
			if schematic != nil {
				v := uint32(*schematic)
				pin.Schematic = &v
			}
		}
		l.Layout.Pins = append(l.Layout.Pins, pin)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = tx.Query(ctx, readRoutes, ws.String())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c, p, route, src, dst, t, qty int64
		if err := rows.Scan(&c, &p, &route, &src, &dst, &t, &qty); err != nil {
			rows.Close()
			return nil, err
		}
		l := byKey[layoutKey{c, p}]
		if l == nil {
			continue
		}
		r, err1 := u64(route)
		a, err2 := u64(src)
		b, err3 := u64(dst)
		q, err4 := u64(qty)
		if err := errors.Join(err1, err2, err3, err4); err != nil {
			rows.Close()
			return nil, err
		}
		l.Layout.Routes = append(l.Layout.Routes, domain.Route{RouteID: r, Source: a, Destination: b, ContentType: id.Type(t), Quantity: q})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]application.StoredLayout, 0, len(order))
	for _, k := range order {
		l := *byKey[k]
		sort.SliceStable(l.Layout.Pins, func(i, j int) bool { return l.Layout.Pins[i].PinID < l.Layout.Pins[j].PinID })
		out = append(out, l)
	}
	return out, nil
}

type pickupRow struct {
	id                     string
	character, planet, typ int64
	amount                 int64
	basis, state           string
	collected              *int64
	key                    *string
	proposedAt             int64
	confirmedAt            *int64
}

func (r *pickupRow) scan(row pg.Row) error {
	return row.Scan(&r.id, &r.character, &r.planet, &r.typ, &r.amount, &r.basis, &r.state, &r.collected, &r.key, &r.proposedAt, &r.confirmedAt)
}

func (r pickupRow) pickup() (application.Pickup, error) {
	ch, err1 := id.CharacterFromDB(r.character)
	planet, err2 := u64(r.planet)
	amount, err3 := u64(r.amount)
	if err := errors.Join(err1, err2, err3); err != nil {
		return application.Pickup{}, err
	}
	p := application.Pickup{
		ID: r.id, Character: ch, PlanetID: planet, Type: id.Type(r.typ), Proposed: amount,
		Basis: colonies.BasisAssumed, State: application.Proposed, ProposedAt: clock.Millis(r.proposedAt),
	}
	if r.basis == "observed" {
		p.Basis = colonies.BasisObserved
	}
	if r.state == "confirmed" {
		p.State = application.Confirmed
	}
	if r.collected != nil {
		v, err := u64(*r.collected)
		if err != nil {
			return application.Pickup{}, err
		}
		p.Collected = &v
	}
	if r.key != nil {
		p.ConfirmKey = *r.key
	}
	if r.confirmedAt != nil {
		v := clock.Millis(*r.confirmedAt)
		p.ConfirmedAt = &v
	}
	return p, nil
}

// InsertPickup implements application.Store. The workspace row is locked first, as in
// CommitLayouts and the purges, so the colony check and the insert cannot interleave with a
// character removal or a sync.
func (s *Store) InsertPickup(ctx context.Context, ws id.Workspace, ch id.Character, planet uint64, p application.NewPickup, decide func(application.StoredLayout) (colonies.Basis, error)) (application.Pickup, error) {
	c, err := ch.ToDB()
	if err != nil {
		return application.Pickup{}, colonies.ErrNotFound
	}
	pl, err := i64(planet)
	if err != nil {
		return application.Pickup{}, colonies.ErrNotFound
	}
	amount, err := i64(p.Quantity)
	if err != nil {
		return application.Pickup{}, colonies.ErrInvalid
	}
	var out application.Pickup
	err = s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		ok, err := s.locked(ctx, tx, ws)
		if err != nil {
			return err
		}
		if !ok {
			return colonies.ErrNotFound
		}
		layouts, err := readLayouts(ctx, tx, ws)
		if err != nil {
			return err
		}
		var found *application.StoredLayout
		for i := range layouts {
			if layouts[i].Layout.Character == ch && layouts[i].Layout.PlanetID == planet {
				found = &layouts[i]
				break
			}
		}
		if found == nil {
			return colonies.ErrNotFound
		}
		basis, err := decide(*found)
		if err != nil {
			return err
		}
		b := "assumed"
		if basis == colonies.BasisObserved {
			b = "observed"
		}
		var row pickupRow
		if err := row.scan(tx.QueryRow(ctx, insertPickup, p.ID, ws.String(), c, pl, int64(p.Type), amount, b, int64(p.Now))); err != nil {
			return err
		}
		out, err = row.pickup()
		return err
	})
	switch {
	case errors.Is(err, colonies.ErrNotFound), errors.Is(err, colonies.ErrInvalid):
		return application.Pickup{}, err
	case err != nil:
		return application.Pickup{}, unavailable(err)
	}
	return out, nil
}

// ConfirmPickup implements application.Store. One conditional update decides which of several
// racing confirmations wins; the unique index on (workspace, confirm_key) refuses a key that
// already confirmed another pickup.
func (s *Store) ConfirmPickup(ctx context.Context, ws id.Workspace, pickup string, collected uint64, key string, now clock.Millis) (application.Pickup, bool, error) {
	amount, err := i64(collected)
	if err != nil {
		return application.Pickup{}, false, colonies.ErrInvalid
	}
	var row pickupRow
	err = row.scan(s.db.QueryRow(ctx, confirmPickup, ws.String(), pickup, amount, key, int64(now)))
	switch {
	case err == nil:
		p, perr := row.pickup()
		return p, true, unavailable(perr)
	case pg.Code(err) == "23505":
		return application.Pickup{}, false, colonies.ErrConflict
	case !errors.Is(err, pg.ErrNoRows):
		return application.Pickup{}, false, unavailable(err)
	}
	var existing pickupRow
	err = existing.scan(s.db.QueryRow(ctx, pickupByID, ws.String(), pickup))
	switch {
	case errors.Is(err, pg.ErrNoRows):
		return application.Pickup{}, false, colonies.ErrNotFound
	case err != nil:
		return application.Pickup{}, false, unavailable(err)
	}
	p, perr := existing.pickup()
	return p, false, unavailable(perr)
}

// Pickups implements application.Store.
func (s *Store) Pickups(ctx context.Context, ws id.Workspace) ([]application.Pickup, error) {
	rows, err := s.db.Query(ctx, listPickups, ws.String())
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	var out []application.Pickup
	for rows.Next() {
		var r pickupRow
		if err := r.scan(rows); err != nil {
			return nil, unavailable(err)
		}
		p, err := r.pickup()
		if err != nil {
			return nil, unavailable(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, unavailable(err)
	}
	return out, nil
}

// PurgeCharacter implements application.Store.
func (s *Store) PurgeCharacter(ctx context.Context, ws id.Workspace, ch id.Character) error {
	return s.purge(ctx, ws, ch, false)
}

// PurgeRemovedCharacter implements application.Store. It takes the workspace lock that
// InsertPickup takes: a proposal is either recorded before the removal and removed with it, or
// finds no colony and is refused.
func (s *Store) PurgeRemovedCharacter(ctx context.Context, ws id.Workspace, ch id.Character) error {
	return s.purge(ctx, ws, ch, true)
}

func (s *Store) purge(ctx context.Context, ws id.Workspace, ch id.Character, withPickups bool) error {
	c, err := ch.ToDB()
	if err != nil {
		return unavailable(err)
	}
	err = s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		ok, err := s.locked(ctx, tx, ws)
		if err != nil || !ok {
			return err
		}
		if withPickups {
			if _, err := tx.Exec(ctx, deleteCharacterPickups, ws.String(), c); err != nil {
				return err
			}
		}
		for _, st := range []pg.Stmt{deleteCharacterLayouts, deleteCharacterObservation, deleteCharacterReminders} {
			if _, err := tx.Exec(ctx, st, ws.String(), c); err != nil {
				return err
			}
		}
		return nil
	})
	return unavailable(err)
}

// EraseWorkspace implements application.Store. Layouts cascade to pins, contents and routes.
func (s *Store) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	var removed uint64
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		removed = 0
		for _, st := range []pg.Stmt{eraseReminders, erasePickups, eraseLayouts, eraseObserved} {
			n, err := tx.Exec(ctx, st, ws.String())
			if err != nil {
				return err
			}
			removed += uint64(n)
		}
		return nil
	})
	if err != nil {
		return 0, unavailable(err)
	}
	return removed, nil
}

// Claim implements application.ReminderStore. Only a reminder that still matches an extractor of
// the current layout is taken, and SKIP LOCKED lets two runs share the queue.
func (s *Store) Claim(ctx context.Context, now, until clock.Millis, limit int) ([]application.DueReminder, error) {
	var out []application.DueReminder
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		out = out[:0]
		rows, err := tx.Query(ctx, claimReminders, int64(now), int64(until), int64(limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rid, w, ptype string
			var expiry, lead int64
			if err := rows.Scan(&rid, &w, &expiry, &lead, &ptype); err != nil {
				return err
			}
			wid, err := id.ParseWorkspace(w)
			if err != nil {
				return err
			}
			secs, err := u64(lead)
			if err != nil {
				return err
			}
			out = append(out, application.DueReminder{ID: rid, Workspace: wid, Expiry: clock.Millis(expiry),
				Lead: time.Duration(secs) * time.Second, PlanetType: ptype})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, unavailable(err)
	}
	return out, nil
}

// StillCurrent implements application.ReminderStore.
func (s *Store) StillCurrent(ctx context.Context, reminder string) (bool, error) {
	var one int64
	err := s.db.QueryRow(ctx, reminderStillCurrent, reminder).Scan(&one)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, pg.ErrNoRows):
		return false, nil
	}
	return false, unavailable(err)
}

// Close implements application.ReminderStore.
func (s *Store) Close(ctx context.Context, reminder string, sent bool, now clock.Millis) error {
	_, err := s.db.Exec(ctx, closeReminder, reminder, sent, int64(now))
	return unavailable(err)
}

// Release implements application.ReminderStore.
func (s *Store) Release(ctx context.Context, reminder string) error {
	_, err := s.db.Exec(ctx, releaseReminder, reminder)
	return unavailable(err)
}
