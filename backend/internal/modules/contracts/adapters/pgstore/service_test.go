package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
)

func requestCourier() application.ManualRequest {
	return application.ManualRequest{Kind: "courier", Title: "  hand-off  ", StartLocationID: ptr(uint64(jita)),
		EndLocationID: ptr(uint64(amarr)), IskIn: "1000000.50", IskOut: "0", Collateral: "50000000",
		VolumeM3: ptr("5000.5"), ExpiresAt: ptr(at(5 * day))}
}

func requestExchange() application.ManualRequest {
	return application.ManualRequest{Kind: "item_exchange", Title: "private swap", StartLocationID: ptr(uint64(jita)),
		IskIn: "0", IskOut: "2000", Collateral: "0", ExpiresAt: ptr(at(5 * day)),
		Items: []application.ManualItemRequest{{Type: 34, Quantity: 100}, {Type: 35, Quantity: 10, Give: true}}}
}

func (w *world) rejects(r application.ManualRequest) error {
	w.t.Helper()
	_, err := w.service.AddManual(context.Background(), actorOf(wsA), r)
	return err
}

func isInvalid(err error) bool {
	var inv application.Invalid
	return errors.As(err, &inv)
}

func TestAManualCourierIsStoredSealedWithItsVolume(t *testing.T) {
	w := newWorld(t)
	v := w.add(requestCourier())
	if v.Title != "hand-off" || v.IskIn.Hundredths() != 100_000_050 || v.Collateral.Hundredths() != 5_000_000_000 {
		t.Fatalf("%+v", v)
	}
	if v.VolumeMicroM3 == nil || *v.VolumeMicroM3 != 5_000_500_000 {
		t.Fatalf("volume %v", v.VolumeMicroM3)
	}
	if v.ItemsState != "sealed" || v.Phase != "open" || v.Origin != "manual" || len(v.Items) != 0 || v.Appraisal != nil {
		t.Fatalf("%+v", v)
	}
	if v.Start == nil || v.Start.Label == nil || *v.Start.Label != "Jita IV - Moon 4" {
		t.Fatalf("start %+v", v.Start)
	}
}

func TestBadManualInputIsRefusedWithASafeMessage(t *testing.T) {
	w := newWorld(t)
	cases := map[string]func(*application.ManualRequest){
		"empty title":            func(r *application.ManualRequest) { r.Title = "   " },
		"long title":             func(r *application.ManualRequest) { r.Title = strings.Repeat("x", 81) },
		"unknown kind":           func(r *application.ManualRequest) { r.Kind = "auction" },
		"courier without volume": func(r *application.ManualRequest) { r.VolumeM3 = nil },
		"zero volume":            func(r *application.ManualRequest) { r.VolumeM3 = ptr("0") },
		"seven decimals":         func(r *application.ManualRequest) { r.VolumeM3 = ptr("1.1234567") },
		"negative isk":           func(r *application.ManualRequest) { r.IskIn = "-5" },
		"garbage isk":            func(r *application.ManualRequest) { r.IskOut = "lots" },
		"garbage collateral":     func(r *application.ManualRequest) { r.Collateral = "x" },
		"courier with items": func(r *application.ManualRequest) {
			r.Items = []application.ManualItemRequest{{Type: 34, Quantity: 1, Give: true}}
		},
		"deadline in the past": func(r *application.ManualRequest) { r.ExpiresAt = ptr(at(-1)) },
		"zero location":        func(r *application.ManualRequest) { r.StartLocationID = ptr(uint64(0)) },
	}
	for name, change := range cases {
		r := requestCourier()
		change(&r)
		if err := w.rejects(r); !isInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	exchanges := map[string]func(*application.ManualRequest){
		"no items":      func(r *application.ManualRequest) { r.Items = nil },
		"unknown item":  func(r *application.ManualRequest) { r.Items[0].Type = 999_999 },
		"zero quantity": func(r *application.ManualRequest) { r.Items[0].Quantity = 0 },
		"no station":    func(r *application.ManualRequest) { r.StartLocationID = nil },
		"too many items": func(r *application.ManualRequest) {
			r.Items = make([]application.ManualItemRequest, 101)
			fill(r.Items)
		},
		"absurd quantity": func(r *application.ManualRequest) { r.Items[0].Quantity = 1 << 62 },
	}
	for name, change := range exchanges {
		r := requestExchange()
		change(&r)
		if err := w.rejects(r); !isInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(w.list()) != 0 {
		t.Fatal("a refused request stored something")
	}
}

func fill(items []application.ManualItemRequest) {
	for i := range items {
		items[i] = application.ManualItemRequest{Type: 34, Quantity: 1, Give: true}
	}
}

func TestTheNumberOfManualEntriesIsLimited(t *testing.T) {
	w := newWorld(t)
	for i := 0; i < 199; i++ {
		if _, err := w.store.InsertManual(context.Background(), workspace(wsA), manualCourier(), "t", now); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = w.service.AddManual(context.Background(), actorOf(wsA), requestCourier())
		}()
	}
	wg.Wait()
	failed := 0
	for _, err := range errs {
		if err != nil {
			failed++
			if !isInvalid(err) {
				t.Fatalf("%v", err)
			}
		}
	}
	if failed != 1 || len(w.list()) != 200 {
		t.Fatalf("%d failed, %d stored", failed, len(w.list()))
	}
	if _, err := w.service.AddManual(context.Background(), actorOf(wsB), requestCourier()); err != nil {
		t.Fatalf("another workspace is affected: %v", err)
	}
}

func TestItemsGivenUseAsksAndItemsReceivedUseBids(t *testing.T) {
	w := newWorld(t)
	w.depth.set(jita, 34, quote(500, 400, 1_000))
	w.depth.set(jita, 35, quote(900, 800, 1_000))
	v := w.add(requestExchange())
	a := w.find(v.ID).Appraisal
	if a == nil {
		t.Fatal("no appraisal")
	}
	// Receive 100 Tritanium at the bid 400; give 10 Pyerite at the ask 900; I pay 2 000.
	if a.ReceiveLiquidation.Hundredths() != 100*400 || a.GiveReplacement.Hundredths() != 10*900 {
		t.Fatalf("%+v", a)
	}
	if a.NetEstimate == nil || a.NetEstimate.Hundredths() != 100*400-10*900-200_000 || !a.Complete {
		t.Fatalf("%+v", a)
	}
	if len(a.Lines) != 2 || *a.Lines[0].TypeName != "Tritanium" || *a.Lines[1].TypeName != "Pyerite" {
		t.Fatalf("%+v", a.Lines)
	}
}

func TestMissingQuotesLeaveTheEstimateEmptyNotZero(t *testing.T) {
	w := newWorld(t)
	w.depth.set(jita, 34, quote(500, 400, 1_000))
	v := w.add(requestExchange())
	a := w.find(v.ID).Appraisal
	if a.Complete || a.NetEstimate != nil || a.Lines[1].Status != "not_collected" {
		t.Fatalf("%+v", a)
	}
}

func acceptorExchange() application.Imported {
	c := exchange(7)
	c.Role = domain.Acceptor
	c.Status = domain.InProgress
	c.IskIn, c.IskOut = isk(0), isk(300_000)
	c.Items = []application.NewItem{item(34, 100, domain.Receive), item(35, 5, domain.Give)}
	c.AcceptedAt = ptr(at(-1_000))
	c.AcceptorID = char
	return c
}

func TestTheSameGoodsAreValuedTheOtherWayForTheOtherParty(t *testing.T) {
	w := newWorld(t)
	w.depth.set(jita, 34, quote(500, 400, 1_000))
	w.depth.set(jita, 35, quote(900, 800, 1_000))
	issuer := exchange(7)
	issuer.Items = []application.NewItem{item(34, 100, domain.Give)}
	w.commit(commitOf(now, issuer))
	other := commitOf(now, exchange(8))
	other.Contracts[0].Role = domain.Acceptor
	other.Contracts[0].Items = []application.NewItem{item(34, 100, domain.Receive)}
	other.Character = id.NewCharacter(otherChar)
	w.commit(other)
	var gives, gets *application.ObligationView
	all := w.overview().Obligations
	for i := range all {
		switch *all[i].Role {
		case "issuer":
			gives = &all[i]
		case "acceptor":
			gets = &all[i]
		}
	}
	if gives.Appraisal.GiveReplacement.Hundredths() != 100*500 {
		t.Fatalf("%+v", gives.Appraisal)
	}
	if gets.Appraisal.ReceiveLiquidation.Hundredths() != 100*400 {
		t.Fatalf("%+v", gets.Appraisal)
	}
}

func TestPartialDepthIsLabelledAndNeverCompleted(t *testing.T) {
	w := newWorld(t)
	w.depth.set(jita, 34, quote(500, 400, 30))
	w.depth.set(jita, 35, quote(900, 800, 1_000))
	w.commit(commitOf(now, acceptorExchange()))
	a := w.overview().Obligations[0].Appraisal
	if a.Complete || a.NetEstimate != nil {
		t.Fatalf("%+v", a)
	}
	l := a.Lines[0]
	if l.Status != "partial" || l.PricedQuantity != 30 || l.Quantity != 100 || a.ReceiveLiquidation.Hundredths() != 30*400 {
		t.Fatalf("%+v", l)
	}
}

func TestSplitStacksShareTheSameMarketDepth(t *testing.T) {
	w := newWorld(t)
	w.depth.set(jita, 34, quote(500, 400, 30))
	c := acceptorExchange()
	c.Items = []application.NewItem{item(34, 20, domain.Receive), item(34, 20, domain.Receive)}
	w.commit(commitOf(now, c))
	a := w.overview().Obligations[0].Appraisal
	if a.NetEstimate != nil || a.ReceiveLiquidation.Hundredths() != 30*400 || len(a.Lines) != 1 {
		t.Fatalf("%+v", a)
	}
	if l := a.Lines[0]; l.Status != "partial" || l.PricedQuantity != 30 || l.Quantity != 40 {
		t.Fatalf("%+v", l)
	}
}

func TestHiddenItemsAndSealedCouriersAreNeverAppraised(t *testing.T) {
	w := newWorld(t)
	hidden := exchange(1)
	hidden.ItemsState = domain.ItemsHidden
	hidden.Items = nil
	w.commit(commitOf(now, hidden, courier(2)))
	for _, o := range w.overview().Obligations {
		want := map[uint64]string{1: "hidden", 2: "sealed"}[*o.ContractID]
		if o.Appraisal != nil || o.AppraisalNote != want {
			t.Errorf("contract %d: %+v", *o.ContractID, o)
		}
		if *o.ContractID == 2 && (o.VolumeMicroM3 == nil || *o.VolumeMicroM3 != 12_500_000_000 || len(o.Items) != 0) {
			t.Errorf("sealed courier %+v", o)
		}
	}
	if w.depth.count() != 0 {
		t.Fatalf("%d depth reads for nothing to price", w.depth.count())
	}
}

func TestAnOutstandingContractPastItsExpiryIsExpiredAndNotAppraised(t *testing.T) {
	w := newWorld(t)
	late := exchange(1)
	late.ExpiresAt = at(-day)
	w.commit(commitOf(now, late))
	v := w.overview().Obligations[0]
	if v.Phase != "expired" || v.Appraisal != nil || v.AppraisalNote != "not_open" {
		t.Fatalf("%+v", v)
	}
	// Time moves: the clock decides, not the stored status.
	fresh := w.add(requestExchange())
	if w.find(fresh.ID).Phase != "open" {
		t.Fatal("not open")
	}
	w.clk.Set(at(6 * day))
	if w.find(fresh.ID).Phase != "expired" {
		t.Fatal("not expired after its deadline")
	}
}

func TestOnlyAcceptedCouriersAndOpenManualOnesCommitVolume(t *testing.T) {
	w := newWorld(t)
	accepted := courier(1)
	accepted.Status = domain.InProgress
	accepted.Role = domain.Acceptor
	accepted.AcceptedAt = ptr(at(-1_000))
	accepted.AcceptorID = char
	// An offer not yet accepted commits nothing.
	w.commit(commitOf(now, accepted, courier(2)))
	w.add(requestCourier())
	if got := w.overview().CommittedVolumeMicroM3; got != 12_500_000_000+5_000_500_000 {
		t.Fatalf("%d", got)
	}
}

func (w *world) reconciliation() string {
	w.t.Helper()
	return w.overview().Obligations[0].Reconciliation
}

func settledExchange() application.Imported {
	done := acceptorExchange()
	done.Status = domain.Finished
	done.CompletedAt = ptr(at(-10_000))
	return done
}

func TestASettledContractWaitsForAnAssetRefreshThatPostdatesIt(t *testing.T) {
	w := newWorld(t)
	w.commit(commitOf(now, settledExchange()))
	if got := w.reconciliation(); got != "no_asset_data" {
		t.Fatal(got)
	}
	w.assets.set(char, at(-20_000))
	if got := w.reconciliation(); got != "awaiting_assets" {
		t.Fatal(got)
	}
	w.assets.set(char, at(-5_000))
	if got := w.reconciliation(); got != "needs_review" {
		t.Fatal(got)
	}
}

func TestAcknowledgingNeedsTheVersionThePlayerSawAndChangesNoStock(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	done := settledExchange()
	w.commit(commitOf(now, done))
	w.assets.set(char, now)
	v := w.overview().Obligations[0]
	if err := w.service.Acknowledge(ctx, actorOf(wsA), v.ID, v.Version+1); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("%v", err)
	}
	if err := w.service.Acknowledge(ctx, actorOf(wsA), v.ID, v.Version); err != nil {
		t.Fatal(err)
	}
	if got := w.find(v.ID).Reconciliation; got != "acknowledged" {
		t.Fatal(got)
	}
	// Doing it twice is harmless.
	if err := w.service.Acknowledge(ctx, actorOf(wsA), v.ID, v.Version); err != nil {
		t.Fatal(err)
	}
	// If ESI later changes the contract, the old acknowledgement no longer counts.
	done.Title = "changed"
	w.commit(commitOf(now+1, done))
	if got := w.find(v.ID).Reconciliation; got != "needs_review" {
		t.Fatal(got)
	}
	// Another workspace cannot acknowledge it, and an open contract needs no review.
	if err := w.service.Acknowledge(ctx, actorOf(wsB), v.ID, 1); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	open := w.add(requestCourier())
	if err := w.service.Acknowledge(ctx, actorOf(wsA), open.ID, open.Version); !isInvalid(err) {
		t.Fatalf("%v", err)
	}
}

func TestManualStatusChangesAreGuardedByVersionAndWorkspace(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	v := w.add(requestCourier())
	if err := w.service.SetManualStatus(ctx, actorOf(wsA), v.ID, application.ManualDone, 9); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("%v", err)
	}
	if err := w.service.SetManualStatus(ctx, actorOf(wsB), v.ID, application.ManualDone, 1); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if err := w.service.SetManualStatus(ctx, actorOf(wsA), v.ID, 0, 1); !isInvalid(err) {
		t.Fatalf("%v", err)
	}
	if err := w.service.SetManualStatus(ctx, actorOf(wsA), v.ID, application.ManualDone, 1); err != nil {
		t.Fatal(err)
	}
	after := w.find(v.ID)
	if after.Phase != "settled" || after.Version != 2 || after.DeadlineAt != nil {
		t.Fatalf("%+v", after)
	}
	// Reopening gives it its deadline back.
	if err := w.service.SetManualStatus(ctx, actorOf(wsA), v.ID, application.ManualOpen, 2); err != nil {
		t.Fatal(err)
	}
	if d := w.find(v.ID).DeadlineAt; d == nil || *d != at(5*day) {
		t.Fatalf("%v", d)
	}
	if err := w.service.DeleteManual(ctx, actorOf(wsA), v.ID, 1); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("%v", err)
	}
	if err := w.service.DeleteManual(ctx, actorOf(wsA), v.ID, 3); err != nil {
		t.Fatal(err)
	}
	if len(w.overview().Obligations) != 0 {
		t.Fatal("not deleted")
	}
}

func TestImportedObligationsCannotBeEditedOrDeletedByHand(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.commit(commitOf(now, courier(1)))
	v := w.overview().Obligations[0]
	if err := w.service.SetManualStatus(ctx, actorOf(wsA), v.ID, application.ManualDone, v.Version); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if err := w.service.DeleteManual(ctx, actorOf(wsA), v.ID, v.Version); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("%v", err)
	}
}

func TestRequestedItemsShowWhatStockCouldHandOver(t *testing.T) {
	w := newWorld(t)
	w.stock.set(char, jita, 35, 3)
	w.commit(commitOf(now, acceptorExchange()))
	v := w.overview().Obligations[0]
	if len(v.Stock) != 1 || v.Stock[0].Type != 35 || v.Stock[0].Needed != 5 || v.Stock[0].Available == nil || *v.Stock[0].Available != 3 {
		t.Fatalf("%+v", v.Stock)
	}
}

func TestAStockAnswerThatFailedIsUnknownNotZero(t *testing.T) {
	w := newWorld(t)
	w.stock.fail = errors.New("inventory down")
	w.commit(commitOf(now, acceptorExchange()))
	v := w.overview().Obligations[0]
	if len(v.Stock) != 1 || v.Stock[0].Available != nil {
		t.Fatalf("%+v", v.Stock)
	}
}

func TestWithoutInventoryNothingIsClaimedAboutStockOrAssets(t *testing.T) {
	r := setup(t)
	clk := newWorld(t).clk
	s := application.NewService(application.Deps{Store: r.store, Clock: clk, Depth: &fakeDepth{}, Catalog: fakeCatalog{},
		Options: application.Options{Enabled: true}})
	settled := settledExchange()
	settled.ContractID = 9
	r.commit(commitOf(now, acceptorExchange(), settled))
	o, err := s.Overview(context.Background(), actorOf(wsA))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range o.Obligations {
		switch *v.ContractID {
		case 9:
			if v.Reconciliation != "no_asset_data" {
				t.Fatalf("%+v", v)
			}
		case 7:
			if len(v.Stock) != 1 || v.Stock[0].Available != nil {
				t.Fatalf("%+v", v)
			}
		}
	}
}

func TestOpenItemExchangesHoldTheirMarketsAndClosingReleasesThem(t *testing.T) {
	w := newWorld(t)
	v := w.add(requestExchange())
	prefix := application.HoldPrefix(workspace(wsA))
	holds, ok := w.demand.of(prefix)
	if !ok || len(holds) != 2 {
		t.Fatalf("%+v", holds)
	}
	seen := map[id.Type]bool{}
	for _, h := range holds {
		if !strings.HasPrefix(h.Holder, prefix) || h.Market.Region != forge {
			t.Fatalf("%+v", h)
		}
		seen[h.Market.Type] = true
	}
	if !seen[34] || !seen[35] {
		t.Fatalf("%+v", holds)
	}
	if err := w.service.SetManualStatus(context.Background(), actorOf(wsA), v.ID, application.ManualCancelled, 1); err != nil {
		t.Fatal(err)
	}
	if holds, _ := w.demand.of(prefix); len(holds) != 0 {
		t.Fatalf("%+v", holds)
	}
}

func TestDeletingTheWorkspaceDataReleasesTheHolds(t *testing.T) {
	w := newWorld(t)
	w.add(requestExchange())
	eraser := application.NewEraser(w.store, w.publisher)
	removed, err := eraser.EraseWorkspace(context.Background(), workspace(wsA))
	if err != nil || removed < 1 {
		t.Fatalf("%d %v", removed, err)
	}
	if holds, ok := w.demand.of(application.HoldPrefix(workspace(wsA))); !ok || len(holds) != 0 {
		t.Fatalf("%+v", holds)
	}
	if removed, err := eraser.EraseWorkspace(context.Background(), workspace(wsA)); err != nil || removed != 0 {
		t.Fatalf("%d %v", removed, err)
	}
}

func TestAnotherWorkspaceSeesNoneOfIt(t *testing.T) {
	w := newWorld(t)
	w.add(requestExchange())
	w.commit(commitOf(now, courier(1)))
	o, err := w.service.Overview(context.Background(), actorOf(wsB))
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Obligations) != 0 || len(o.Sources) != 0 {
		t.Fatalf("%+v", o)
	}
}

func TestDemandRepairRetriesPublicationAndReleasesExpiredOrDeletedExchanges(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	prefix := application.HoldPrefix(workspace(wsA))
	r := requestExchange()
	r.ExpiresAt = ptr(at(day))
	w.demand.setUnavailable(true)
	w.add(r)
	if _, ok := w.demand.of(prefix); ok {
		t.Fatal("published while unavailable")
	}
	if err := w.publisher.RepairAll(ctx); err == nil {
		t.Fatal("a failed repair reported success")
	}
	w.demand.setUnavailable(false)
	if err := w.publisher.RepairAll(ctx); err != nil {
		t.Fatal(err)
	}
	if holds, _ := w.demand.of(prefix); len(holds) == 0 {
		t.Fatal("not repaired")
	}
	w.clk.Set(at(2 * day))
	if err := w.publisher.RepairAll(ctx); err != nil {
		t.Fatal(err)
	}
	if holds, _ := w.demand.of(prefix); len(holds) != 0 {
		t.Fatalf("expired exchange still held: %+v", holds)
	}
	r = requestExchange()
	r.ExpiresAt = nil
	created := w.add(r)
	if holds, _ := w.demand.of(prefix); len(holds) == 0 {
		t.Fatal("no holds for a new exchange")
	}
	var expired application.Obligation
	for _, o := range w.list() {
		if o.ID != created.ID {
			expired = o
		}
	}
	if err := w.service.DeleteManual(ctx, actorOf(wsA), expired.ID, expired.Version); err != nil {
		t.Fatal(err)
	}
	w.demand.setUnavailable(true)
	if err := w.service.DeleteManual(ctx, actorOf(wsA), created.ID, created.Version); err != nil {
		t.Fatalf("a demand failure undid the player's action: %v", err)
	}
	w.demand.setUnavailable(false)
	if err := w.publisher.RepairAll(ctx); err != nil {
		t.Fatal(err)
	}
	if holds, _ := w.demand.of(prefix); len(holds) != 0 {
		t.Fatalf("%+v", holds)
	}
}

func TestAMarketBeyondTheHoldLimitIsSimplyNotAppraised(t *testing.T) {
	w := newWorld(t)
	r := requestExchange()
	r.Items = nil
	for i := 0; i < 100; i++ {
		r.Items = append(r.Items, application.ManualItemRequest{Type: 34, Quantity: 1})
	}
	w.add(r)
	// One type in one region is one market however many lines name it.
	if holds, _ := w.demand.of(application.HoldPrefix(workspace(wsA))); len(holds) != 1 {
		t.Fatalf("%d holds", len(holds))
	}
}

func TestTheConsoleIsClosedWhenTheModuleIsOff(t *testing.T) {
	r := setup(t)
	s := application.NewService(application.Deps{Store: r.store, Clock: newWorld(t).clk, Depth: &fakeDepth{}, Catalog: fakeCatalog{}})
	ctx, a := context.Background(), actorOf(wsA)
	if _, err := s.Overview(ctx, a); !errors.Is(err, application.ErrDisabled) {
		t.Fatalf("%v", err)
	}
	if _, err := s.AddManual(ctx, a, requestCourier()); !errors.Is(err, application.ErrDisabled) {
		t.Fatalf("%v", err)
	}
	if err := s.SetManualStatus(ctx, a, "x", application.ManualDone, 1); !errors.Is(err, application.ErrDisabled) {
		t.Fatalf("%v", err)
	}
	if err := s.DeleteManual(ctx, a, "x", 1); !errors.Is(err, application.ErrDisabled) {
		t.Fatalf("%v", err)
	}
	if err := s.Acknowledge(ctx, a, "x", 1); !errors.Is(err, application.ErrDisabled) {
		t.Fatalf("%v", err)
	}
	if len(r.list()) != 0 {
		t.Fatal("a closed console stored something")
	}
}

func TestACancelledReadIsNotReportedAsUnavailable(t *testing.T) {
	w := newWorld(t)
	w.commit(commitOf(now, exchange(1)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := w.service.Overview(ctx, actorOf(wsA)); err == nil || errors.Is(err, application.ErrUnavailable) {
		t.Fatalf("%v", err)
	}
}
