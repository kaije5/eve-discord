package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	finapp "github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	findomain "github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

type snapshotStore struct {
	finapp.Store
	snap findomain.Snapshot
	err  error
}

func (s snapshotStore) Snapshot(context.Context, id.Workspace) (findomain.Snapshot, error) {
	return s.snap, s.err
}

func realizedOver(store snapshotStore) planapp.Realized {
	return financeRealized{finapp.NewService(store, clock.NewManual(1_000), false)}
}

func TestPlanningReadsFinancesLastResolvedSaleInItsOwnShape(t *testing.T) {
	ws := actors.Workspace(t, strings.Repeat("a", 32))
	cost, fees := int64(1_00), int64(25)
	loss := int64(9_000_00)
	got, err := realizedOver(snapshotStore{snap: findomain.Snapshot{
		Lots: []findomain.Lot{
			{ID: "l1", Origin: findomain.Manual, TypeID: 34, Quantity: 4, UnitCost: &cost, AcquiredAt: 10},
			{ID: "l2", Origin: findomain.Manual, TypeID: 35, Quantity: 1, UnitCost: &loss, AcquiredAt: 10},
		},
		Sales: []findomain.Sale{
			{ID: "s1", Origin: findomain.Manual, TypeID: 34, Quantity: 4, UnitPrice: 2_50, FeesManual: &fees, SoldAt: 20},
			{ID: "s2", Origin: findomain.Manual, TypeID: 35, Quantity: 1, UnitPrice: 1_00, FeesManual: &fees, SoldAt: 30},
		},
	}}).LastResolved(context.Background(), ws, []id.Type{34, 35, 36})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("type 36 has no sale and must be absent: %+v", got)
	}
	a := got[34]
	if a.Type != 34 || a.Units != 4 || a.Gross.Hundredths() != 10_00 || a.Profit.Hundredths() != 5_75 || a.SoldAt != 20 {
		t.Errorf("type 34: %+v", a)
	}
	// A loss stays a loss: the sign is kept, the number is not clamped to zero.
	if b := got[35]; b.Profit.Hundredths() != 1_00-25-9_000_00 || b.Profit.Hundredths() >= 0 {
		t.Errorf("type 35 should carry its loss: %+v", b)
	}
}

func TestPlanningDoesNotReadAFailedFinanceReadAsNoSales(t *testing.T) {
	ws := actors.Workspace(t, strings.Repeat("a", 32))
	boom := errors.New("finance down")
	got, err := realizedOver(snapshotStore{err: boom}).LastResolved(context.Background(), ws, []id.Type{34})
	if !errors.Is(err, boom) || got != nil {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestPlanningAsksFinanceForAtMostTheBoundAndRefusesMoreWithoutAnEmptyAnswer(t *testing.T) {
	ws := actors.Workspace(t, strings.Repeat("a", 32))
	types := make([]id.Type, finapp.MaxResolvedTypes+1)
	for i := range types {
		types[i] = id.Type(i + 1)
	}
	got, err := realizedOver(snapshotStore{}).LastResolved(context.Background(), ws, types)
	var inv *finapp.InvalidError
	if !errors.As(err, &inv) || got != nil {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestTheTwoModulesAgreeOnTheBound(t *testing.T) {
	if planapp.MaxRealizedTypes != finapp.MaxResolvedTypes {
		t.Fatalf("planning asks for %d, finance allows %d", planapp.MaxRealizedTypes, finapp.MaxResolvedTypes)
	}
}
