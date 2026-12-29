package application

import (
	"context"
	"errors"
	"log/slog"
	"math/bits"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
)

// Author is who a change made through the web console is attributed to.
const Author = "web"

// Line is one stock line of the overview: counts by category and the availability numbers of the
// group, with names attached.
type Line struct {
	Key           inventory.GroupKey
	Class         domain.LocationClass
	LocationLabel *string
	HasAlias      bool
	TypeName      *string

	Eligible, Assembled, Fitted, Hold, NonTransferable, Unresolved uint64
	Reserved, Available, Deficit, Floor                            uint64

	// EligibleChange is nil when there is no previous snapshot to compare with.
	EligibleChange *int64
	// VolumeMicroM3 is the volume of the eligible units; nil when the volume is unknown or the
	// product does not fit 64 bits.
	VolumeMicroM3 *uint64
}

// ManualLine is a manual entry as shown.
type ManualLine struct {
	ID            string
	LocationID    uint64
	LocationLabel *string
	TypeID        id.Type
	TypeName      *string
	Quantity      uint64
	Author        string
	UpdatedAt     clock.Millis
	Version       uint64
}

// FloorLine is a floor as shown.
type FloorLine struct {
	TypeID   id.Type
	TypeName *string
	Quantity uint64
}

// SnapshotInfo is when a character's assets were last read.
type SnapshotInfo struct {
	Character      id.Character
	CommittedAt    clock.Millis
	ObservedAt     *clock.Millis
	SkippedInvalid uint32
}

// Overview is everything the stock page shows.
type Overview struct {
	Lines               []Line
	Snapshots           []SnapshotInfo
	Manual              []ManualLine
	Floors              []FloorLine
	ReservationsEnabled bool
}

// Console is the stock console behind the web API: the overview and the owner's manual edits. The
// workspace always comes from the actor, never from a request.
type Console struct {
	store               StockStore
	catalog             Catalog
	clock               clock.Clock
	reservationsEnabled bool
}

// NewConsole builds the console.
func NewConsole(store StockStore, catalog Catalog, c clock.Clock, reservationsEnabled bool) *Console {
	return &Console{store: store, catalog: catalog, clock: c, reservationsEnabled: reservationsEnabled}
}

// consoleUnavailable reads as the safe text and matches ErrUnavailable; the cause is for logs.
type consoleUnavailable struct{ cause error }

func (e *consoleUnavailable) Error() string        { return ErrUnavailable.Error() }
func (e *consoleUnavailable) Unwrap() error        { return e.cause }
func (e *consoleUnavailable) Is(target error) bool { return target == ErrUnavailable }

// fail maps a storage or catalog failure to what a caller may show. A request the caller can fix,
// a missing entry and a stale entry pass through; everything else is unavailable.
func fail(err error) error {
	var inv *domain.InvalidError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &inv), errors.Is(err, ErrNotFound), errors.Is(err, ErrConflict):
		return err
	case errors.Is(err, ErrWorkspaceGone):
		return ErrNotFound
	case fault.IsCancellation(err):
		return err
	}
	slog.Warn("stock storage failure", "error", err)
	return &consoleUnavailable{err}
}

type names struct {
	c        *Console
	items    map[id.Type]*string
	stations map[uint64]*string
	volumes  map[id.Type]*uint64
}

func newNames(c *Console) *names {
	return &names{c: c, items: map[id.Type]*string{}, stations: map[uint64]*string{}, volumes: map[id.Type]*uint64{}}
}

func (n *names) item(ctx context.Context, t id.Type) (*string, error) {
	if v, ok := n.items[t]; ok {
		return v, nil
	}
	name, found, err := n.c.catalog.ItemName(ctx, t)
	if err != nil {
		return nil, err
	}
	var p *string
	if found {
		p = &name
	}
	n.items[t] = p
	return p, nil
}

func (n *names) station(ctx context.Context, loc uint64) (*string, error) {
	if v, ok := n.stations[loc]; ok {
		return v, nil
	}
	name, found, err := n.c.catalog.StationName(ctx, loc)
	if err != nil {
		return nil, err
	}
	var p *string
	if found {
		p = &name
	}
	n.stations[loc] = p
	return p, nil
}

func (n *names) volume(ctx context.Context, t id.Type) (*uint64, error) {
	if v, ok := n.volumes[t]; ok {
		return v, nil
	}
	micro, known, err := n.c.catalog.Volume(ctx, t)
	if err != nil {
		return nil, err
	}
	var p *uint64
	if known {
		p = &micro
	}
	n.volumes[t] = p
	return p, nil
}

func (c *Console) manualLine(ctx context.Context, n *names, e ManualEntry, aliases map[uint64]string) (ManualLine, error) {
	var label *string
	if a, ok := aliases[e.LocationID]; ok {
		label = &a
	} else {
		st, err := n.station(ctx, e.LocationID)
		if err != nil {
			return ManualLine{}, err
		}
		label = st
	}
	name, err := n.item(ctx, e.TypeID)
	if err != nil {
		return ManualLine{}, err
	}
	return ManualLine{ID: e.ID, LocationID: e.LocationID, LocationLabel: label, TypeID: e.TypeID, TypeName: name, Quantity: e.Quantity,
		Author: e.Author, UpdatedAt: e.UpdatedAt, Version: e.Version}, nil
}

// availability computes every group's numbers from one consistent read, type by type.
func availability(s Stock) map[inventory.GroupKey]inventory.Availability {
	byType := map[id.Type][]domain.GroupState{}
	for _, st := range s.States {
		byType[st.Key.TypeID] = append(byType[st.Key.TypeID], st)
	}
	out := map[inventory.GroupKey]inventory.Availability{}
	for t, states := range byType {
		for _, row := range domain.Compute(states, s.FloorsByType[t]) {
			out[row.Key] = row.Availability
		}
	}
	return out
}

// Overview reads the stock of the actor's workspace as one consistent view.
func (c *Console) Overview(ctx context.Context, a actor.Actor) (Overview, error) {
	if err := ctx.Err(); err != nil {
		return Overview{}, err
	}
	s, err := c.store.Overview(ctx, a.Workspace())
	if err != nil {
		return Overview{}, fail(err)
	}
	numbers := availability(s)
	in := domain.DraftInput{Current: s.Current, Previous: s.Previous, PreviousExists: s.HasPrevious}
	for _, m := range s.Manual {
		in.Manual = append(in.Manual, domain.ManualStock{LocationID: m.LocationID, TypeID: m.TypeID, Quantity: m.Quantity})
	}
	for k := range numbers {
		in.Reserved = append(in.Reserved, k)
	}
	n := newNames(c)
	out := Overview{ReservationsEnabled: c.reservationsEnabled}
	for _, d := range domain.BuildDrafts(in) {
		station, err := n.station(ctx, d.Key.LocationID)
		if err != nil {
			return Overview{}, fail(err)
		}
		alias, hasAlias := s.Aliases[d.Key.LocationID]
		class := d.Class
		if class == domain.ClassOther && station != nil {
			class = domain.ClassStation
		}
		label := station
		if hasAlias {
			label = &alias
		}
		vol, err := n.volume(ctx, d.Key.TypeID)
		if err != nil {
			return Overview{}, fail(err)
		}
		name, err := n.item(ctx, d.Key.TypeID)
		if err != nil {
			return Overview{}, fail(err)
		}
		g := d.Group
		line := Line{Key: d.Key, Class: class, LocationLabel: label, HasAlias: hasAlias, TypeName: name,
			Eligible: g.Eligible, Assembled: g.Assembled, Fitted: g.Fitted, Hold: g.Hold, NonTransferable: g.NonTransferable, Unresolved: g.Unresolved,
			Available: g.Eligible, EligibleChange: d.EligibleChange}
		if av, ok := numbers[d.Key]; ok {
			line.Reserved, line.Available, line.Deficit, line.Floor = av.Reserved, av.Available, av.Deficit, av.Floor
		}
		if vol != nil {
			if hi, lo := bits.Mul64(*vol, g.Eligible); hi == 0 {
				line.VolumeMicroM3 = &lo
			}
		}
		out.Lines = append(out.Lines, line)
	}
	for _, m := range s.Snapshots {
		out.Snapshots = append(out.Snapshots, SnapshotInfo{Character: m.Character, CommittedAt: m.CommittedAt, ObservedAt: m.ObservedAt, SkippedInvalid: m.SkippedInvalid})
	}
	for _, m := range s.Manual {
		line, err := c.manualLine(ctx, n, m, s.Aliases)
		if err != nil {
			return Overview{}, fail(err)
		}
		out.Manual = append(out.Manual, line)
	}
	for _, f := range s.Floors {
		name, err := n.item(ctx, f.TypeID)
		if err != nil {
			return Overview{}, fail(err)
		}
		out.Floors = append(out.Floors, FloorLine{TypeID: f.TypeID, TypeName: name, Quantity: f.Quantity})
	}
	return out, nil
}

func (c *Console) checkItem(ctx context.Context, t id.Type) error {
	_, found, err := c.catalog.ItemName(ctx, t)
	if err != nil {
		return fail(err)
	}
	if !found {
		return &domain.InvalidError{Message: "choose an item from the list"}
	}
	return nil
}

func (c *Console) checkLocation(ctx context.Context, loc uint64) error {
	if err := domain.CheckLocation(loc); err != nil {
		return err
	}
	if loc >= domain.FirstStructureID {
		return nil
	}
	_, found, err := c.catalog.StationName(ctx, loc)
	if err != nil {
		return fail(err)
	}
	if !found {
		return &domain.InvalidError{Message: "choose a station, or enter the id of a structure"}
	}
	return nil
}

func (c *Console) lineOf(ctx context.Context, a actor.Actor, e ManualEntry) (ManualLine, error) {
	aliases, err := c.store.Aliases(ctx, a.Workspace())
	if err != nil {
		return ManualLine{}, fail(err)
	}
	line, err := c.manualLine(ctx, newNames(c), e, aliases)
	return line, fail(err)
}

// AddManual enters stock by hand: one entry per place and item. A second entry for the same place
// and item is ErrConflict.
func (c *Console) AddManual(ctx context.Context, a actor.Actor, location uint64, t id.Type, quantity uint64) (ManualLine, error) {
	if err := domain.CheckQuantity(quantity); err != nil {
		return ManualLine{}, err
	}
	if err := c.checkItem(ctx, t); err != nil {
		return ManualLine{}, err
	}
	if err := c.checkLocation(ctx, location); err != nil {
		return ManualLine{}, err
	}
	now := c.clock.Now()
	e, err := c.store.AddManual(ctx, a.Workspace(), ManualEntry{LocationID: location, TypeID: t, Quantity: quantity, Author: Author, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		return ManualLine{}, fail(err)
	}
	return c.lineOf(ctx, a, e)
}

// UpdateManual sets a new quantity when expectedVersion is still current: ErrNotFound for a missing
// entry or one of another workspace, ErrConflict for a stale version.
func (c *Console) UpdateManual(ctx context.Context, a actor.Actor, stockID string, quantity, expectedVersion uint64) (ManualLine, error) {
	if !domain.WellFormedStockID(stockID) {
		return ManualLine{}, ErrNotFound
	}
	if err := domain.CheckQuantity(quantity); err != nil {
		return ManualLine{}, err
	}
	e, err := c.store.UpdateManual(ctx, a.Workspace(), stockID, quantity, expectedVersion, Author, c.clock.Now())
	if err != nil {
		return ManualLine{}, fail(err)
	}
	return c.lineOf(ctx, a, e)
}

// DeleteManual removes an entry under the same version guard as an update.
func (c *Console) DeleteManual(ctx context.Context, a actor.Actor, stockID string, expectedVersion uint64) error {
	if !domain.WellFormedStockID(stockID) {
		return ErrNotFound
	}
	return fail(c.store.DeleteManual(ctx, a.Workspace(), stockID, expectedVersion))
}

// SetAlias names a place privately; it replaces an earlier name.
func (c *Console) SetAlias(ctx context.Context, a actor.Actor, location uint64, alias string) error {
	clean, err := domain.CleanAlias(alias)
	if err != nil {
		return err
	}
	if location == 0 {
		return &domain.InvalidError{Message: "a name has 1 to 80 characters and no line breaks or tabs"}
	}
	return fail(c.store.SetAlias(ctx, a.Workspace(), location, clean, c.clock.Now()))
}

// ClearAlias removes a place's name; clearing a missing one is fine.
func (c *Console) ClearAlias(ctx context.Context, a actor.Actor, location uint64) error {
	return fail(c.store.ClearAlias(ctx, a.Workspace(), location))
}

// SetFloor keeps a quantity of an item back from reservations; zero clears it. Setting needs a known
// item, clearing does not, so a floor on an item that left the static data can still be removed.
func (c *Console) SetFloor(ctx context.Context, a actor.Actor, t id.Type, quantity uint64) error {
	if err := domain.CheckFloor(quantity); err != nil {
		return err
	}
	if quantity > 0 {
		if err := c.checkItem(ctx, t); err != nil {
			return err
		}
	}
	return fail(c.store.SetFloor(ctx, a.Workspace(), t, quantity, c.clock.Now()))
}
