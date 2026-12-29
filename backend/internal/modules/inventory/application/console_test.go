package application_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

const (
	wsID     = "cccccccccccccccccccccccccccccccc"
	jita     = 60003760
	keepstar = 1_030_000_000_001
	trit     = id.Type(34)
	pye      = id.Type(35)
)

type fakeStock struct {
	stock    application.Stock
	err      error
	added    []application.ManualEntry
	updated  []string
	deleted  []string
	aliases  map[uint64]string
	floors   map[id.Type]uint64
	writeErr error
}

func (f *fakeStock) Overview(context.Context, id.Workspace) (application.Stock, error) {
	return f.stock, f.err
}
func (f *fakeStock) AddManual(_ context.Context, _ id.Workspace, e application.ManualEntry) (application.ManualEntry, error) {
	if f.writeErr != nil {
		return application.ManualEntry{}, f.writeErr
	}
	e.ID, e.Version = "0123456789abcdef0123456789abcdef", 1
	f.added = append(f.added, e)
	return e, nil
}
func (f *fakeStock) UpdateManual(_ context.Context, _ id.Workspace, stockID string, q, v uint64, author string, now clock.Millis) (application.ManualEntry, error) {
	if f.writeErr != nil {
		return application.ManualEntry{}, f.writeErr
	}
	f.updated = append(f.updated, stockID)
	return application.ManualEntry{ID: stockID, LocationID: jita, TypeID: trit, Quantity: q, Author: author, UpdatedAt: now, Version: v + 1}, nil
}
func (f *fakeStock) DeleteManual(_ context.Context, _ id.Workspace, stockID string, _ uint64) error {
	f.deleted = append(f.deleted, stockID)
	return f.writeErr
}
func (f *fakeStock) SetAlias(_ context.Context, _ id.Workspace, loc uint64, alias string, _ clock.Millis) error {
	if f.aliases == nil {
		f.aliases = map[uint64]string{}
	}
	f.aliases[loc] = alias
	return f.writeErr
}
func (f *fakeStock) ClearAlias(_ context.Context, _ id.Workspace, loc uint64) error {
	delete(f.aliases, loc)
	return f.writeErr
}
func (f *fakeStock) SetFloor(_ context.Context, _ id.Workspace, t id.Type, q uint64, _ clock.Millis) error {
	if f.floors == nil {
		f.floors = map[id.Type]uint64{}
	}
	f.floors[t] = q
	return f.writeErr
}
func (f *fakeStock) Aliases(context.Context, id.Workspace) (map[uint64]string, error) {
	return f.aliases, nil
}

type fakeCatalog struct {
	items    map[id.Type]string
	stations map[uint64]string
	volumes  map[id.Type]uint64
	fail     error
	lookups  int
}

func (c *fakeCatalog) ItemName(_ context.Context, t id.Type) (string, bool, error) {
	c.lookups++
	n, ok := c.items[t]
	return n, ok, c.fail
}
func (c *fakeCatalog) StationName(_ context.Context, s uint64) (string, bool, error) {
	n, ok := c.stations[s]
	return n, ok, c.fail
}
func (c *fakeCatalog) Volume(_ context.Context, t id.Type) (uint64, bool, error) {
	v, ok := c.volumes[t]
	return v, ok, c.fail
}

func catalog() *fakeCatalog {
	return &fakeCatalog{items: map[id.Type]string{trit: "Tritanium", pye: "Pyerite"}, stations: map[uint64]string{jita: "Jita IV - Moon 4"},
		volumes: map[id.Type]uint64{trit: 10_000}}
}

func console(store *fakeStock, cat *fakeCatalog, enabled bool) *application.Console {
	return application.NewConsole(store, cat, clock.NewManual(5000), enabled)
}

func character(n uint64) id.Character { return id.NewCharacter(n) }

func group(loc uint64, kind domain.RootKind, t id.Type, eligible uint64) domain.StockGroup {
	return domain.StockGroup{RootLocationID: loc, RootKind: kind, TypeID: t, Eligible: eligible}
}

func TestOverviewNamesPlacesAndItemsAndSumsVolume(t *testing.T) {
	store := &fakeStock{stock: application.Stock{
		Current:   []domain.CharacterGroup{{Character: character(1), Group: group(jita, domain.RootStation, trit, 10)}, {Character: character(1), Group: group(keepstar, domain.RootOther, pye, 4)}},
		Snapshots: []application.SnapshotMeta{{Character: character(1), CommittedAt: 1000}},
		Aliases:   map[uint64]string{keepstar: "Home keepstar"},
		States: []domain.GroupState{
			{Key: inventory.GroupKey{Source: inventory.CharacterSource(character(1)), LocationID: jita, TypeID: trit}, Eligible: 10, ObservedAt: 1000},
			{Key: inventory.GroupKey{Source: inventory.CharacterSource(character(1)), LocationID: keepstar, TypeID: pye}, Eligible: 4, ObservedAt: 1000},
		},
	}}
	ov, err := console(store, catalog(), true).Overview(context.Background(), actors.For(t, wsID))
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.Lines) != 2 {
		t.Fatalf("%d lines", len(ov.Lines))
	}
	j, k := ov.Lines[0], ov.Lines[1]
	if j.LocationLabel == nil || *j.LocationLabel != "Jita IV - Moon 4" || j.HasAlias || j.TypeName == nil || *j.TypeName != "Tritanium" {
		t.Errorf("jita line: %+v", j)
	}
	if j.VolumeMicroM3 == nil || *j.VolumeMicroM3 != 100_000 {
		t.Errorf("10 units of 10,000 micro m3 must be 100,000: %v", j.VolumeMicroM3)
	}
	if k.LocationLabel == nil || *k.LocationLabel != "Home keepstar" || !k.HasAlias || k.Class != domain.ClassOther {
		t.Errorf("structure line: %+v", k)
	}
	if k.VolumeMicroM3 != nil {
		t.Errorf("an unknown volume is null, never 0: %v", *k.VolumeMicroM3)
	}
	if !ov.ReservationsEnabled {
		t.Error("reservations are on")
	}
}

func TestAnOtherPlaceWithAStationNameIsAStation(t *testing.T) {
	store := &fakeStock{stock: application.Stock{
		Manual: []application.ManualEntry{{ID: "m", LocationID: jita, TypeID: trit, Quantity: 5, Author: "web", Version: 1}},
		States: []domain.GroupState{{Key: inventory.GroupKey{Source: inventory.ManualSource(), LocationID: jita, TypeID: trit}, Eligible: 5, ObservedAt: 1}},
	}}
	ov, err := console(store, catalog(), true).Overview(context.Background(), actors.For(t, wsID))
	if err != nil {
		t.Fatal(err)
	}
	if ov.Lines[0].Class != domain.ClassStation {
		t.Errorf("class %s", ov.Lines[0].Class)
	}
	if ov.Manual[0].LocationLabel == nil || *ov.Manual[0].LocationLabel != "Jita IV - Moon 4" {
		t.Errorf("manual label %v", ov.Manual[0].LocationLabel)
	}
}

func TestVolumeThatOverflowsIsUnknownNotWrong(t *testing.T) {
	cat := catalog()
	cat.volumes[trit] = math.MaxUint64 / 2
	store := &fakeStock{stock: application.Stock{
		Current: []domain.CharacterGroup{{Character: character(1), Group: group(jita, domain.RootStation, trit, 3)}},
		States:  []domain.GroupState{{Key: inventory.GroupKey{Source: inventory.CharacterSource(character(1)), LocationID: jita, TypeID: trit}, Eligible: 3}},
	}}
	ov, err := console(store, cat, true).Overview(context.Background(), actors.For(t, wsID))
	if err != nil {
		t.Fatal(err)
	}
	if ov.Lines[0].VolumeMicroM3 != nil {
		t.Fatalf("the product overflows 64 bits and must be null, got %d", *ov.Lines[0].VolumeMicroM3)
	}
}

func TestReservationsFloorsAndDeficitsShowOnTheLine(t *testing.T) {
	g := inventory.GroupKey{Source: inventory.CharacterSource(character(1)), LocationID: jita, TypeID: trit}
	m := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: keepstar, TypeID: pye}
	store := &fakeStock{stock: application.Stock{
		Current:      []domain.CharacterGroup{{Character: character(1), Group: group(jita, domain.RootStation, trit, 10)}},
		Manual:       []application.ManualEntry{{ID: "m", LocationID: keepstar, TypeID: pye, Quantity: 4, Version: 1}},
		Floors:       []application.Floor{{TypeID: trit, Quantity: 3}},
		FloorsByType: map[id.Type]uint64{trit: 3},
		States: []domain.GroupState{{Key: g, Eligible: 10, ObservedAt: 1000, ActiveReserved: 2},
			{Key: m, Eligible: 4, ObservedAt: 1000, ActiveReserved: 6}},
	}}
	ov, err := console(store, catalog(), true).Overview(context.Background(), actors.For(t, wsID))
	if err != nil {
		t.Fatal(err)
	}
	var synced, manual *application.Line
	for i := range ov.Lines {
		switch ov.Lines[i].Key.Source.IsManual() {
		case false:
			synced = &ov.Lines[i]
		case true:
			manual = &ov.Lines[i]
		}
	}
	if synced.Reserved != 2 || synced.Floor != 3 || synced.Available != 5 || synced.Deficit != 0 {
		t.Errorf("synced line: %+v", synced)
	}
	// The floor of Tritanium is not taken from the Pyerite group.
	if manual.Reserved != 6 || manual.Available != 0 || manual.Deficit != 2 || manual.Floor != 0 {
		t.Errorf("manual line: %+v", manual)
	}
	if len(ov.Floors) != 1 || ov.Floors[0].Quantity != 3 || ov.Floors[0].TypeName == nil || *ov.Floors[0].TypeName != "Tritanium" {
		t.Errorf("floors: %+v", ov.Floors)
	}
}

func TestSnapshotsCarryTheirObservationTimeOrNull(t *testing.T) {
	obs := clock.Millis(900)
	store := &fakeStock{stock: application.Stock{Snapshots: []application.SnapshotMeta{
		{Character: character(1), CommittedAt: 1000, ObservedAt: &obs}, {Character: character(2), CommittedAt: 1001, SkippedInvalid: 2}}}}
	ov, err := console(store, catalog(), false).Overview(context.Background(), actors.For(t, wsID))
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.Snapshots) != 2 || ov.Snapshots[0].ObservedAt == nil || *ov.Snapshots[0].ObservedAt != 900 || ov.Snapshots[1].ObservedAt != nil || ov.Snapshots[1].SkippedInvalid != 2 {
		t.Errorf("snapshots: %+v", ov.Snapshots)
	}
	if ov.ReservationsEnabled {
		t.Error("reservations were switched off")
	}
}

func TestACatalogOutageIsUnavailableNotAPartialOverview(t *testing.T) {
	cat := catalog()
	cat.fail = errors.New("db down")
	store := &fakeStock{stock: application.Stock{Current: []domain.CharacterGroup{{Character: character(1), Group: group(jita, domain.RootStation, trit, 1)}},
		States: []domain.GroupState{{Key: inventory.GroupKey{Source: inventory.CharacterSource(character(1)), LocationID: jita, TypeID: trit}, Eligible: 1}}}}
	_, err := console(store, cat, true).Overview(context.Background(), actors.For(t, wsID))
	if !errors.Is(err, application.ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
}

func TestManualStockIsValidatedBeforeAnythingIsStored(t *testing.T) {
	store := &fakeStock{}
	c := console(store, catalog(), true)
	a := actors.For(t, wsID)
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"unknown item":         func() error { _, err := c.AddManual(ctx, a, jita, 999, 5); return err },
		"unknown station":      func() error { _, err := c.AddManual(ctx, a, 12345, trit, 5); return err },
		"no place":             func() error { _, err := c.AddManual(ctx, a, 0, trit, 5); return err },
		"zero quantity":        func() error { _, err := c.AddManual(ctx, a, jita, trit, 0); return err },
		"too large quantity":   func() error { _, err := c.AddManual(ctx, a, jita, trit, domain.MaxQuantity+1); return err },
		"update zero quantity": func() error { _, err := c.UpdateManual(ctx, a, "0123456789abcdef0123456789abcdef", 0, 1); return err },
	} {
		var inv *domain.InvalidError
		if err := call(); !errors.As(err, &inv) {
			t.Errorf("%s: want an invalid request, got %v", name, err)
		}
	}
	if len(store.added)+len(store.updated) != 0 {
		t.Fatalf("a refused request reached the store: %+v", store)
	}
	if _, err := c.AddManual(ctx, a, keepstar, trit, 5); err != nil {
		t.Fatalf("a structure id needs no catalog entry: %v", err)
	}
	line, err := c.AddManual(ctx, a, jita, pye, domain.MaxQuantity)
	if err != nil || line.Author != "web" || line.Quantity != domain.MaxQuantity {
		t.Fatalf("%+v %v", line, err)
	}
}

func TestMalformedStockIDsAreNotFoundWithoutTouchingStorage(t *testing.T) {
	store := &fakeStock{}
	c := console(store, catalog(), true)
	a := actors.For(t, wsID)
	if _, err := c.UpdateManual(context.Background(), a, "../etc", 5, 1); !errors.Is(err, application.ErrNotFound) {
		t.Errorf("update: %v", err)
	}
	if err := c.DeleteManual(context.Background(), a, "ABC", 1); !errors.Is(err, application.ErrNotFound) {
		t.Errorf("delete: %v", err)
	}
	if len(store.updated)+len(store.deleted) != 0 {
		t.Fatal("storage was reached")
	}
}

func TestAnAliasIsTrimmedAndValidatedForTheOwner(t *testing.T) {
	store := &fakeStock{}
	c := console(store, catalog(), true)
	a := actors.For(t, wsID)
	if err := c.SetAlias(context.Background(), a, keepstar, "  Home keepstar "); err != nil || store.aliases[keepstar] != "Home keepstar" {
		t.Fatalf("%v %v", err, store.aliases)
	}
	var inv *domain.InvalidError
	if err := c.SetAlias(context.Background(), a, keepstar, "tab\there"); !errors.As(err, &inv) {
		t.Fatalf("got %v", err)
	}
	if err := c.SetAlias(context.Background(), a, 0, "x"); !errors.As(err, &inv) {
		t.Fatalf("place 0: %v", err)
	}
	if err := c.ClearAlias(context.Background(), a, keepstar); err != nil || len(store.aliases) != 0 {
		t.Fatalf("%v %v", err, store.aliases)
	}
}

func TestAFloorNeedsAKnownItemAndZeroClearsIt(t *testing.T) {
	store := &fakeStock{}
	c := console(store, catalog(), true)
	a := actors.For(t, wsID)
	var inv *domain.InvalidError
	if err := c.SetFloor(context.Background(), a, 999, 5); !errors.As(err, &inv) {
		t.Fatalf("unknown item: %v", err)
	}
	if err := c.SetFloor(context.Background(), a, trit, 5); err != nil || store.floors[trit] != 5 {
		t.Fatalf("%v %v", err, store.floors)
	}
	// Clearing needs no catalog entry: a floor on an item that left the data can still be removed.
	if err := c.SetFloor(context.Background(), a, 999, 0); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if err := c.SetFloor(context.Background(), a, trit, domain.MaxQuantity+1); !errors.As(err, &inv) {
		t.Fatalf("above the limit: %v", err)
	}
}

func TestStoreFailuresAreMappedAndNeverLeakTheCause(t *testing.T) {
	store := &fakeStock{writeErr: errors.New("pq: relation inventory_floors does not exist")}
	c := console(store, catalog(), true)
	err := c.SetFloor(context.Background(), actors.For(t, wsID), trit, 5)
	if !errors.Is(err, application.ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
	if err.Error() != application.ErrUnavailable.Error() {
		t.Fatalf("the cause leaked into the text: %q", err.Error())
	}
	store.writeErr = application.ErrConflict
	if _, err := c.UpdateManual(context.Background(), actors.For(t, wsID), "0123456789abcdef0123456789abcdef", 5, 1); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("conflict must pass through: %v", err)
	}
}
