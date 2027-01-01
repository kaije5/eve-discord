package application_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

// snapStore answers Snapshot per workspace, like the real store; anything else fails the test.
type snapStore struct {
	application.Store
	snaps map[id.Workspace]domain.Snapshot
	reads int
	err   error
}

func (s *snapStore) Snapshot(_ context.Context, ws id.Workspace) (domain.Snapshot, error) {
	s.reads++
	return s.snaps[ws], s.err
}

func manualLot(lotID string, typ uint32, qty uint64, unit *int64, at clock.Millis) domain.Lot {
	return domain.Lot{ID: lotID, Origin: domain.Manual, TypeID: typ, Quantity: qty, UnitCost: unit, AcquiredAt: at, Category: domain.Unclassified}
}

func manualSale(saleID string, typ uint32, qty uint64, unit int64, fees *int64, at clock.Millis) domain.Sale {
	return domain.Sale{ID: saleID, Origin: domain.Manual, TypeID: typ, Quantity: qty, UnitPrice: unit, FeesManual: fees, SoldAt: at, Category: domain.Unclassified}
}

func TestLastResolvedReturnsTheLatestRealizedSalePerTypeToTheHundredth(t *testing.T) {
	ws := actors.Workspace(t, strings.Repeat("a", 32))
	cost, fees10, fees0 := int64(1_00), int64(10), int64(0)
	store := &snapStore{snaps: map[id.Workspace]domain.Snapshot{ws: {
		Lots: []domain.Lot{manualLot("l1", 34, 10, &cost, 1*day), manualLot("l2", 35, 4, &cost, 1*day)},
		Sales: []domain.Sale{
			manualSale("s1", 34, 3, 2_50, &fees0, 2*day),  // older: profit 3*250-0-3*100 = 450
			manualSale("s2", 34, 5, 3_33, &fees10, 3*day), // latest: gross 1665, basis 500, fees 10, profit 1155
			manualSale("s3", 35, 4, 1_00, &fees0, 4*day),  // breaks even: a known zero is a result
		},
	}}}
	svc := application.NewService(store, clock.NewManual(now), false)

	got, err := svc.LastResolved(context.Background(), ws, []uint32{34, 35})
	if err != nil {
		t.Fatal(err)
	}
	want := map[uint32]application.ResolvedSale{
		34: {TypeID: 34, Quantity: 5, Gross: 16_65, Profit: 11_55, SoldAt: 3 * day},
		35: {TypeID: 35, Quantity: 4, Gross: 4_00, Profit: 0, SoldAt: 4 * day},
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for typ, w := range want {
		if got[typ] != w {
			t.Errorf("type %d: got %+v, want %+v", typ, got[typ], w)
		}
	}
}

func TestLastResolvedSkipsASaleWithoutAKnownProfitAndNeverReturnsZeroForIt(t *testing.T) {
	ws := actors.Workspace(t, strings.Repeat("a", 32))
	cost, fees0 := int64(1_00), int64(0)
	store := &snapStore{snaps: map[id.Workspace]domain.Snapshot{ws: {
		Lots: []domain.Lot{
			manualLot("l1", 34, 2, &cost, 1*day),
			manualLot("l2", 35, 2, nil, 1*day), // unknown cost
			manualLot("l3", 36, 2, &cost, 1*day),
		},
		Sales: []domain.Sale{
			manualSale("s1", 34, 1, 2_00, &fees0, 2*day), // realized
			manualSale("s2", 34, 1, 9_00, nil, 3*day),    // newer but fees unconfirmed: skipped, s1 stays
			manualSale("s3", 35, 1, 2_00, &fees0, 2*day), // basis unknown: nothing for 35
			manualSale("s4", 36, 1, 2_00, nil, 2*day),    // only an unresolved sale: nothing for 36
		},
	}}}
	svc := application.NewService(store, clock.NewManual(now), false)

	got, err := svc.LastResolved(context.Background(), ws, []uint32{34, 35, 36, 37})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("only type 34 has a resolved sale, got %+v", got)
	}
	if w := (application.ResolvedSale{TypeID: 34, Quantity: 1, Gross: 2_00, Profit: 1_00, SoldAt: 2 * day}); got[34] != w {
		t.Errorf("got %+v, want %+v", got[34], w)
	}
}

func TestLastResolvedAnswersOnlyTheTypesAskedFor(t *testing.T) {
	ws := actors.Workspace(t, strings.Repeat("a", 32))
	cost, fees0 := int64(1_00), int64(0)
	store := &snapStore{snaps: map[id.Workspace]domain.Snapshot{ws: {
		Lots:  []domain.Lot{manualLot("l1", 34, 1, &cost, day), manualLot("l2", 35, 1, &cost, day)},
		Sales: []domain.Sale{manualSale("s1", 34, 1, 2_00, &fees0, 2*day), manualSale("s2", 35, 1, 2_00, &fees0, 2*day)},
	}}}
	got, err := application.NewService(store, clock.NewManual(now), false).LastResolved(context.Background(), ws, []uint32{35})
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := got[34]; leaked || len(got) != 1 {
		t.Fatalf("asked for 35 only, got %+v", got)
	}
}

func TestLastResolvedLetsAnotherWorkspaceSeeNothing(t *testing.T) {
	mine, other := actors.Workspace(t, strings.Repeat("a", 32)), actors.Workspace(t, strings.Repeat("b", 32))
	cost, fees0 := int64(1_00), int64(0)
	store := &snapStore{snaps: map[id.Workspace]domain.Snapshot{mine: {
		Lots:  []domain.Lot{manualLot("l1", 34, 1, &cost, day)},
		Sales: []domain.Sale{manualSale("s1", 34, 1, 2_00, &fees0, 2*day)},
	}}}
	got, err := application.NewService(store, clock.NewManual(now), false).LastResolved(context.Background(), other, []uint32{34})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("another workspace must see nothing, got %+v", got)
	}
}

func TestLastResolvedBoundsItsInputBeforeStorage(t *testing.T) {
	ws := actors.Workspace(t, strings.Repeat("a", 32))
	store := &snapStore{}
	svc := application.NewService(store, clock.NewManual(now), false)

	ok := make([]uint32, application.MaxResolvedTypes)
	for i := range ok {
		ok[i] = uint32(i + 1)
	}
	if _, err := svc.LastResolved(context.Background(), ws, ok); err != nil {
		t.Fatalf("%d types are allowed: %v", len(ok), err)
	}
	store.reads = 0
	_, err := svc.LastResolved(context.Background(), ws, append(ok, 9999))
	var inv *application.InvalidError
	if !errors.As(err, &inv) {
		t.Fatalf("one type over the bound is an *InvalidError, got %v", err)
	}
	if store.reads != 0 {
		t.Fatal("an oversized request reached storage")
	}
}

func TestLastResolvedWithNoTypesReadsNothing(t *testing.T) {
	ws := actors.Workspace(t, strings.Repeat("a", 32))
	store := &snapStore{}
	got, err := application.NewService(store, clock.NewManual(now), false).LastResolved(context.Background(), ws, nil)
	if err != nil || len(got) != 0 || store.reads != 0 {
		t.Fatalf("got %v, %v after %d reads", got, err, store.reads)
	}
}

func TestLastResolvedFailsOnAStoreErrorAndIsNeverEmpty(t *testing.T) {
	ws := actors.Workspace(t, strings.Repeat("a", 32))
	boom := errors.New("store down")
	got, err := application.NewService(&snapStore{err: boom}, clock.NewManual(now), false).LastResolved(context.Background(), ws, []uint32{34})
	if !errors.Is(err, boom) || got != nil {
		t.Fatalf("a failed read must be an error, got %v, %v", got, err)
	}
}

func TestLastResolvedBreaksASameMillisecondTieByRecordID(t *testing.T) {
	ws := actors.Workspace(t, strings.Repeat("a", 32))
	cost, fees0 := int64(1_00), int64(0)
	store := &snapStore{snaps: map[id.Workspace]domain.Snapshot{ws: {
		Lots: []domain.Lot{manualLot("l1", 34, 2, &cost, day)},
		Sales: []domain.Sale{
			manualSale("s-b", 34, 1, 5_00, &fees0, 2*day),
			manualSale("s-a", 34, 1, 3_00, &fees0, 2*day),
		},
	}}}
	got, err := application.NewService(store, clock.NewManual(now), false).LastResolved(context.Background(), ws, []uint32{34})
	if err != nil {
		t.Fatal(err)
	}
	if got[34].Gross != 5_00 {
		t.Fatalf("the later record id wins a tie, got %+v", got[34])
	}
}
