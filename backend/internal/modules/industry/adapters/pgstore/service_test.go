package pgstore_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
)

var bg = context.Background()

type input struct {
	Type id.Type
	Qty  uint64
	Held bool
}

func inputs(v industry.PlanView) []input {
	var out []input
	for _, i := range v.Inputs {
		out = append(out, input{i.Type, i.Quantity, i.ReservationHeld})
	}
	return out
}

func mustBlueprint(t *testing.T, r *rig, w string, b industry.NewBlueprint) industry.BlueprintView {
	t.Helper()
	bp, err := r.svc.AddBlueprint(bg, workspace(w), b)
	if err != nil {
		t.Fatal(err)
	}
	return bp
}

func mustPlan(t *testing.T, r *rig, w, blueprint string, runs uint64) industry.PlanView {
	t.Helper()
	v, err := r.svc.CreatePlan(bg, workspace(w), planFor(blueprint, runs))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestAPlanReservesExactInputsAndAnUnknownFeeStaysUnknown(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	plan := planFor(bp.ID, 3)
	plan.FacilityModifiersBP = []uint32{100} // 1% structure reduction
	view, err := r.svc.CreatePlan(bg, workspace(wsA), plan)
	if err != nil {
		t.Fatal(err)
	}
	// 100 × 3 × 0.99 = 297; 10 × 3 × 0.99 = 29.7 -> 30
	want := []input{{tritanium, 297, true}, {pyerite, 30, true}}
	if got := inputs(view); !reflect.DeepEqual(got, want) {
		t.Fatalf("inputs %v, want %v", got, want)
	}
	if view.InstallFee != nil {
		t.Fatal("an unknown fee is not zero")
	}
	if view.Status != industry.Reserved || view.ExpectedOutput != 3 || !reflect.DeepEqual(view.FacilityModifiersBP, []uint32{100}) {
		t.Fatalf("view %+v", view)
	}
	if r.stock.active(tritanium) != 297 || r.stock.active(pyerite) != 30 {
		t.Fatal("reservations differ from the plan")
	}
}

func TestAKnownFeeIsKeptInHundredths(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	plan := planFor(bp.ID, 1)
	fee, _ := money.ParsePrice("12345.67")
	plan.InstallFee = &fee
	view, err := r.svc.CreatePlan(bg, workspace(wsA), plan)
	if err != nil || view.InstallFee == nil || view.InstallFee.Hundredths() != 1_234_567 {
		t.Fatalf("%+v %v", view.InstallFee, err)
	}
}

func TestAShortfallListsEveryMissingInputAndReservesNothing(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 50, pyerite: 5}, true)
	bp := mustBlueprint(t, r, wsA, original())
	_, err := r.svc.CreatePlan(bg, workspace(wsA), planFor(bp.ID, 1))
	var sf *industry.ShortfallError
	if !errors.As(err, &sf) || !errors.Is(err, industry.ErrShortfall) {
		t.Fatalf("want a shortfall, got %v", err)
	}
	want := []industry.ShortfallLine{{Type: tritanium, Needed: 100, Available: 50}, {Type: pyerite, Needed: 10, Available: 5}}
	if !reflect.DeepEqual(sf.Lines, want) {
		t.Fatalf("lines %v", sf.Lines)
	}
	if len(r.stock.states()) != 0 {
		t.Fatal("nothing may be reserved")
	}
	ov, _ := r.svc.Overview(bg, workspace(wsA))
	if len(ov.Plans) != 0 || ov.Blueprints[0].CommittedRuns != 0 {
		t.Fatalf("left behind: %+v", ov)
	}
}

func TestOneBlueprintIsInOneLivePlanAtATime(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	mustPlan(t, r, wsA, bp.ID, 1)
	if _, err := r.svc.CreatePlan(bg, workspace(wsA), planFor(bp.ID, 1)); !errors.Is(err, industry.ErrConflict) {
		t.Fatalf("second plan: %v", err)
	}
	if r.stock.active(tritanium) != 100 {
		t.Fatal("the loser reserved nothing")
	}
}

func TestSimultaneousBuildsCannotPromiseTheLastStackTwice(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 150, pyerite: 100}, true)
	a := mustBlueprint(t, r, wsA, original())
	b := mustBlueprint(t, r, wsA, original())
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, bp := range []string{a.ID, b.ID} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = r.svc.CreatePlan(bg, workspace(wsA), planFor(bp, 1))
		}()
	}
	wg.Wait()
	won, short := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case errors.Is(err, industry.ErrShortfall):
			short++
		}
	}
	if won != 1 || short != 1 {
		t.Fatalf("outcomes %v", errs)
	}
	if r.stock.active(tritanium) != 100 || r.stock.active(pyerite) != 10 {
		t.Fatal("the loser must give back what it took")
	}
	if ov, _ := r.svc.Overview(bg, workspace(wsA)); len(ov.Plans) != 1 {
		t.Fatalf("plans %d", len(ov.Plans))
	}
}

func TestARaceLostAfterTheCheckGivesBackWhatWasTakenAndLeavesNoPlan(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	r.stock.set(func() { r.stock.loseRaceFor = pyerite })
	_, err := r.svc.CreatePlan(bg, workspace(wsA), planFor(bp.ID, 1))
	var sf *industry.ShortfallError
	if !errors.As(err, &sf) || sf.Lines[0].Type != pyerite {
		t.Fatalf("got %v", err)
	}
	if r.stock.active(tritanium) != 0 {
		t.Fatal("the first reservation was released")
	}
	if ov, _ := r.svc.Overview(bg, workspace(wsA)); len(ov.Plans) != 0 {
		t.Fatal("a failed creation leaves no history")
	}
	r.stock.set(func() { r.stock.loseRaceFor = 0 })
	if _, err := r.svc.CreatePlan(bg, workspace(wsA), planFor(bp.ID, 1)); err != nil {
		t.Fatal(err)
	}
}

func overviewBlueprint(t *testing.T, r *rig) industry.BlueprintView {
	t.Helper()
	ov, err := r.svc.Overview(bg, workspace(wsA))
	if err != nil {
		t.Fatal(err)
	}
	return ov.Blueprints[0]
}

func TestACopyCannotExceedItsRunsAndInstallSpendsThem(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 10_000, pyerite: 1000}, true)
	bp := mustBlueprint(t, r, wsA, copyWith(5))
	_, err := r.svc.CreatePlan(bg, workspace(wsA), planFor(bp.ID, 6))
	var inv *industry.InvalidError
	if !errors.As(err, &inv) || inv.Message != "This copy does not have that many runs left." {
		t.Fatalf("over the runs: %v", err)
	}
	plan := mustPlan(t, r, wsA, bp.ID, 3)
	if h := overviewBlueprint(t, r); *h.RunsRemaining != 5 || h.CommittedRuns != 3 {
		t.Fatalf("reserved runs are held against the copy: %+v", h)
	}
	if _, err := r.svc.Install(bg, workspace(wsA), plan.ID, plan.Version, r.plus(3600)); err != nil {
		t.Fatal(err)
	}
	if h := overviewBlueprint(t, r); *h.RunsRemaining != 2 || h.CommittedRuns != 3 {
		t.Fatalf("after install: %+v", h)
	}
	r.clk.Advance(3601 * time.Second)
	if _, err := r.svc.Deliver(bg, workspace(wsA), plan.ID, 3); err != nil {
		t.Fatal(err)
	}
	if h := overviewBlueprint(t, r); *h.RunsRemaining != 2 || h.CommittedRuns != 0 {
		t.Fatalf("after delivery: %+v", h)
	}
	if _, err := r.svc.CreatePlan(bg, workspace(wsA), planFor(bp.ID, 3)); err == nil {
		t.Fatal("three runs must be refused")
	}
	if _, err := r.svc.CreatePlan(bg, workspace(wsA), planFor(bp.ID, 2)); err != nil {
		t.Fatal(err)
	}
}

func TestInstallingConsumesEachInputOnceAndARepeatIsAConflict(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, copyWith(5))
	plan := mustPlan(t, r, wsA, bp.ID, 2)
	end := r.plus(60)
	view, err := r.svc.Install(bg, workspace(wsA), plan.ID, plan.Version, end)
	if err != nil || view.Status != industry.Running {
		t.Fatalf("%+v %v", view, err)
	}
	for _, i := range view.Inputs {
		if i.ReservationHeld {
			t.Fatal("inputs must be consumed")
		}
	}
	for _, s := range r.stock.states() {
		if s.State != inventory.Consumed {
			t.Fatalf("state %v", s)
		}
	}
	if _, err := r.svc.Install(bg, workspace(wsA), plan.ID, plan.Version, end); !errors.Is(err, industry.ErrConflict) {
		t.Fatalf("repeat install: %v", err)
	}
	if h := overviewBlueprint(t, r); *h.RunsRemaining != 3 {
		t.Fatalf("the copy lost its runs once: %+v", h)
	}
}

func TestAFinishedJobIsNotDeliveredOutput(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	plan := mustPlan(t, r, wsA, bp.ID, 4)
	if _, err := r.svc.Install(bg, workspace(wsA), plan.ID, plan.Version, r.plus(3600)); err != nil {
		t.Fatal(err)
	}
	var inv *industry.InvalidError
	if _, err := r.svc.Deliver(bg, workspace(wsA), plan.ID, 4); !errors.As(err, &inv) {
		t.Fatalf("delivery before the end: %v", err)
	}
	r.clk.Advance(7200 * time.Second)
	ov, _ := r.svc.Overview(bg, workspace(wsA))
	if ov.Plans[0].Status != industry.Finished || ov.Plans[0].DeliveredOutput != nil {
		t.Fatalf("ready is not delivered: %+v", ov.Plans[0])
	}
	if ov.Blueprints[0].CommittedRuns != 4 {
		t.Fatal("the blueprint stays tied to the job until delivery")
	}
	for _, q := range []uint64{0, 5} {
		if _, err := r.svc.Deliver(bg, workspace(wsA), plan.ID, q); err == nil {
			t.Fatalf("quantity %d must be refused", q)
		}
	}
	done, err := r.svc.Deliver(bg, workspace(wsA), plan.ID, 4)
	if err != nil || done.Status != industry.Delivered || done.DeliveredOutput == nil || *done.DeliveredOutput != 4 {
		t.Fatalf("%+v %v", done, err)
	}
	if _, err := r.svc.Deliver(bg, workspace(wsA), plan.ID, 4); !errors.Is(err, industry.ErrConflict) {
		t.Fatalf("second delivery: %v", err)
	}
	if h := overviewBlueprint(t, r); h.CommittedRuns != 0 {
		t.Fatal("delivery frees the blueprint")
	}
}

func TestFreezingRefusesNewPlansAndFreesNothingInstalled(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	a := mustBlueprint(t, r, wsA, original())
	b := mustBlueprint(t, r, wsA, original())
	installed := mustPlan(t, r, wsA, a.ID, 1)
	if _, err := r.svc.Install(bg, workspace(wsA), installed.ID, installed.Version, r.plus(3600)); err != nil {
		t.Fatal(err)
	}
	held := mustPlan(t, r, wsA, b.ID, 1)
	before := r.stock.states()
	frozen := r.service(false)
	if _, err := frozen.CreatePlan(bg, workspace(wsA), planFor(b.ID, 2)); !errors.Is(err, industry.ErrFrozen) {
		t.Fatalf("frozen create: %v", err)
	}
	if n, err := frozen.Recover(bg); n != 0 || err != nil {
		t.Fatalf("recover %d %v", n, err)
	}
	if !reflect.DeepEqual(r.stock.states(), before) {
		t.Fatal("freezing released nothing")
	}
	consumed := 0
	for _, s := range before {
		if s.State == inventory.Consumed {
			consumed++
		}
	}
	if consumed != 2 {
		t.Fatalf("installed inputs stay consumed, got %d", consumed)
	}
	view, err := frozen.Install(bg, workspace(wsA), held.ID, held.Version, r.plus(7200))
	if err != nil || view.Status != industry.Running {
		t.Fatalf("existing plans keep working: %+v %v", view, err)
	}
	if ov, _ := frozen.Overview(bg, workspace(wsA)); ov.PlansEnabled {
		t.Fatal("overview must say plans are frozen")
	}
}

func TestCancelReleasesAReservedPlanAndNeverAnInstalledOne(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	a := mustBlueprint(t, r, wsA, original())
	b := mustBlueprint(t, r, wsA, original())
	reserved := mustPlan(t, r, wsA, a.ID, 1)
	installed := mustPlan(t, r, wsA, b.ID, 1)
	if _, err := r.svc.Install(bg, workspace(wsA), installed.ID, installed.Version, r.plus(60)); err != nil {
		t.Fatal(err)
	}
	c, err := r.svc.Cancel(bg, workspace(wsA), reserved.ID)
	if err != nil || c.Status != industry.Cancelled || r.stock.active(tritanium) != 0 {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := r.svc.Cancel(bg, workspace(wsA), installed.ID); !errors.Is(err, industry.ErrConflict) {
		t.Fatalf("cancel installed: %v", err)
	}
	if c, err := r.svc.Cancel(bg, workspace(wsA), reserved.ID); err != nil || c.Status != industry.Cancelled {
		t.Fatalf("a repeat cancel is harmless: %+v %v", c, err)
	}
	mustPlan(t, r, wsA, a.ID, 1)
}

func TestAnInventoryOutageDuringInstallIsFinishedByRecover(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	plan := mustPlan(t, r, wsA, bp.ID, 1)
	r.stock.set(func() { r.stock.failSettle = true })
	view, err := r.svc.Install(bg, workspace(wsA), plan.ID, plan.Version, r.plus(60))
	if err != nil || view.Status != industry.Running {
		t.Fatalf("the decision is recorded: %+v %v", view, err)
	}
	if r.stock.active(tritanium) != 100 {
		t.Fatal("inventory was not told yet")
	}
	r.stock.set(func() { r.stock.failSettle = false })
	if n, err := r.svc.Recover(bg); n != 1 || err != nil {
		t.Fatalf("recover %d %v", n, err)
	}
	if r.stock.active(tritanium) != 0 {
		t.Fatal("recover must consume")
	}
	if n, _ := r.svc.Recover(bg); n != 0 {
		t.Fatal("nothing left to do")
	}
}

func TestAnAbandonedCreationIsCancelledAndItsStockReturned(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	// A crash after the plan row and one reservation, before MarkReserved.
	planID := "cccccccccccccccccccccccccccccccc"
	needs := []domain.Need{{Type: tritanium, Quantity: 100}, {Type: pyerite, Quantity: 10}}
	if err := r.store.InsertPending(bg, workspace(wsA), planID, planFor(bp.ID, 1), needs, start); err != nil {
		t.Fatal(err)
	}
	if _, err := r.stock.Reserve(bg, workspace(wsA), inventory.ReserveRequest{
		IdempotencyKey: "industry:" + planID + ":34", OwnerRef: "x", Group: group(tritanium), Quantity: 100}); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.svc.Recover(bg); n != 0 {
		t.Fatal("too fresh: left alone")
	}
	r.clk.Advance(601 * time.Second)
	if n, err := r.svc.Recover(bg); n != 1 || err != nil {
		t.Fatalf("recover %d %v", n, err)
	}
	if r.stock.active(tritanium) != 0 {
		t.Fatal("stock must be returned")
	}
	mustPlan(t, r, wsA, bp.ID, 1)
}

func TestADeliveredPlanWhoseInputsWereNeverConsumedIsFinishedByRecover(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	plan := mustPlan(t, r, wsA, bp.ID, 1)
	r.stock.set(func() { r.stock.failSettle = true })
	if _, err := r.svc.Install(bg, workspace(wsA), plan.ID, plan.Version, r.plus(60)); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(61 * time.Second)
	view, err := r.svc.Deliver(bg, workspace(wsA), plan.ID, 1)
	if err != nil || view.Status != industry.Delivered || r.stock.active(tritanium) != 100 {
		t.Fatalf("%+v %v", view, err)
	}
	r.stock.set(func() { r.stock.failSettle = false })
	if n, err := r.svc.Recover(bg); n != 1 || err != nil {
		t.Fatalf("recover %d %v", n, err)
	}
	if r.stock.active(tritanium) != 0 || r.stock.active(pyerite) != 0 {
		t.Fatal("both inputs must be consumed")
	}
}

func TestAReservationThatMayHaveCommittedKeepsThePlanForRecovery(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	r.stock.set(func() { r.stock.commitThenFailFor = pyerite })
	if _, err := r.svc.CreatePlan(bg, workspace(wsA), planFor(bp.ID, 1)); !errors.Is(err, industry.ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
	if r.stock.active(tritanium) != 0 || r.stock.active(pyerite) != 10 {
		t.Fatal("the known one is released, the unseen one still holds stock")
	}
	r.stock.set(func() { r.stock.commitThenFailFor = 0 })
	r.clk.Advance(601 * time.Second)
	if n, err := r.svc.Recover(bg); n != 1 || err != nil {
		t.Fatalf("recover %d %v", n, err)
	}
	if r.stock.active(pyerite) != 0 {
		t.Fatal("recover must release the unseen hold")
	}
	mustPlan(t, r, wsA, bp.ID, 1)
}

func TestRecoverDrainsMorePlansThanOneBatch(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 100_000, pyerite: 100_000}, true)
	r.stock.set(func() { r.stock.failSettle = true })
	for i := 0; i < 105; i++ {
		bp := mustBlueprint(t, r, wsA, original())
		plan := mustPlan(t, r, wsA, bp.ID, 1)
		if _, err := r.svc.Cancel(bg, workspace(wsA), plan.ID); err != nil {
			t.Fatal(err)
		}
	}
	if r.stock.active(tritanium) != 10_500 {
		t.Fatal("holds must remain while inventory is down")
	}
	r.stock.set(func() { r.stock.failSettle = false })
	if n, err := r.svc.Recover(bg); n != 105 || err != nil {
		t.Fatalf("recover %d %v", n, err)
	}
	if r.stock.active(tritanium) != 0 {
		t.Fatal("all holds must be released")
	}
	if n, _ := r.svc.Recover(bg); n != 0 {
		t.Fatal("nothing left")
	}
}

func TestAQuantityInventoryCannotHoldIsRefusedBeforeAnythingIsSaved(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 5_000_000_000, pyerite: 100}, true)
	big := original()
	big.Materials = []industry.Material{{Type: tritanium, Base: 1_000_000}}
	bp := mustBlueprint(t, r, wsA, big)
	var inv *industry.InvalidError
	if _, err := r.svc.CreatePlan(bg, workspace(wsA), planFor(bp.ID, 3000)); !errors.As(err, &inv) {
		t.Fatalf("got %v", err)
	}
	r.clk.Advance(601 * time.Second)
	if n, _ := r.svc.Recover(bg); n != 0 {
		t.Fatal("no pending plan was saved")
	}
}

func TestAnAbandonedPlanWithAnImpossibleQuantityDoesNotStopRecovery(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	for planID, qty := range map[string]uint64{"a": 3_000_000_000, "b": 100} {
		bp := mustBlueprint(t, r, wsA, original())
		pid := ""
		for i := 0; i < 32; i++ {
			pid += planID
		}
		if err := r.store.InsertPending(bg, workspace(wsA), pid, planFor(bp.ID, 1), []domain.Need{{Type: tritanium, Quantity: qty}}, start); err != nil {
			t.Fatal(err)
		}
	}
	r.clk.Advance(601 * time.Second)
	if n, err := r.svc.Recover(bg); n != 2 || err != nil {
		t.Fatalf("recover %d %v", n, err)
	}
	if n, _ := r.svc.Recover(bg); n != 0 {
		t.Fatal("nothing left")
	}
}

func TestAnotherWorkspaceSeesNothingAndCannotTouchAPlan(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	plan := mustPlan(t, r, wsA, bp.ID, 1)
	other := workspace(wsB)
	if ov, _ := r.svc.Overview(bg, other); len(ov.Blueprints) != 0 || len(ov.Plans) != 0 {
		t.Fatal("another workspace must see nothing")
	}
	if _, err := r.svc.Cancel(bg, other, plan.ID); !errors.Is(err, industry.ErrNotFound) {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := r.svc.Install(bg, other, plan.ID, plan.Version, r.plus(60)); !errors.Is(err, industry.ErrNotFound) {
		t.Fatalf("install: %v", err)
	}
	if _, err := r.svc.CreatePlan(bg, other, planFor(bp.ID, 1)); !errors.Is(err, industry.ErrNotFound) {
		t.Fatalf("create: %v", err)
	}
	if _, err := r.svc.CheckPreview(bg, other, plan.ID, nil); !errors.Is(err, industry.ErrNotFound) {
		t.Fatalf("preview: %v", err)
	}
}

func TestThePreviewComparisonReportsEachDifference(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	bp := mustBlueprint(t, r, wsA, original())
	plan := mustPlan(t, r, wsA, bp.ID, 2)
	diff, err := r.svc.CheckPreview(bg, workspace(wsA), plan.ID, []industry.PreviewLine{{Type: tritanium, InGame: 200}, {Type: pyerite, InGame: 21}})
	if err != nil {
		t.Fatal(err)
	}
	want := []industry.PreviewDiff{
		{Kind: industry.DiffMatch, Type: tritanium, Ours: 200},
		{Kind: industry.DiffDiffers, Type: pyerite, Ours: 20, InGame: 21},
	}
	if !reflect.DeepEqual(diff, want) {
		t.Fatalf("diff %+v", diff)
	}
}

func TestBadBlueprintsAreRefused(t *testing.T) {
	r := newRig(t, nil, true)
	noRuns := copyWith(1)
	noRuns.RunsRemaining = nil
	origWithRuns := original()
	origWithRuns.RunsRemaining = ptr(uint64(3))
	noMaterials := original()
	noMaterials.Materials = nil
	dup := original()
	dup.Materials = append(dup.Materials, industry.Material{Type: tritanium, Base: 5})
	highME := original()
	highME.ME = 11
	for i, bad := range []industry.NewBlueprint{noRuns, origWithRuns, noMaterials, dup, highME} {
		var inv *industry.InvalidError
		if _, err := r.svc.AddBlueprint(bg, workspace(wsA), bad); !errors.As(err, &inv) {
			t.Fatalf("case %d: %v", i, err)
		}
	}
}

func TestAddBlueprintValidatesTheRecipeVersionAndPlanNames(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	b := original()
	b.RecipeVersion = "  "
	var inv *industry.InvalidError
	if _, err := r.svc.AddBlueprint(bg, workspace(wsA), b); !errors.As(err, &inv) || inv.Message != "Name the recipe version in 1 to 80 characters." {
		t.Fatalf("recipe version: %v", err)
	}
	bp := mustBlueprint(t, r, wsA, original())
	p := planFor(bp.ID, 1)
	p.Name = "two\nlines"
	if _, err := r.svc.CreatePlan(bg, workspace(wsA), p); !errors.As(err, &inv) || inv.Message != "Use 1 to 80 characters without line breaks." {
		t.Fatalf("plan name: %v", err)
	}
	// A blueprint in a workspace that does not exist.
	if _, err := r.svc.AddBlueprint(bg, workspace("cccccccccccccccccccccccccccccccc"), original()); !errors.Is(err, industry.ErrNotFound) {
		t.Fatalf("unknown workspace: %v", err)
	}
	_ = clock.Millis(0)
}
