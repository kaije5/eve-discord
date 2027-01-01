package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
)

// These tests drive the console through the real store, as the Rust service tests do.

const (
	now            = clock.Millis(1_000 * day)
	characterOne   = 2112625428
	characterTwo   = 2112625999
	reasonFees     = "fees_unreconciled"
	reasonBasis    = "basis_unknown"
	reasonMismatch = "journal_mismatch"
)

type console struct {
	rig
	svc *application.Service
	a   authority.Actor
	b   authority.Actor
}

func newConsole(t *testing.T, imports bool) console {
	r := setup(t)
	return console{
		rig: r,
		svc: application.NewService(r.store, clock.NewManual(now), imports),
		a:   authority.Mint(workspace(t, wsA)),
		b:   authority.Mint(workspace(t, wsB)),
	}
}

func ptr[T any](v T) *T { return &v }

func lotRequest(quantity uint64, cost *string) application.LotRequest {
	return application.LotRequest{TypeID: trit, Quantity: quantity, UnitCost: cost, Fees: "0",
		LocationID: ptr(uint64(jita)), AcquiredAt: ptr(now - 5*day), Category: "unclassified"}
}

func saleRequest(quantity uint64, price string, fees *string) application.SaleRequest {
	return application.SaleRequest{TypeID: trit, Quantity: quantity, UnitPrice: price, Fees: fees,
		LocationID: ptr(uint64(jita)), SoldAt: ptr(now - day), Category: "unclassified"}
}

func (c console) lot(t *testing.T, q uint64, cost *string) string {
	t.Helper()
	got, err := c.svc.AddLot(context.Background(), c.a, lotRequest(q, cost))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (c console) sale(t *testing.T, q uint64, price string, fees *string) string {
	t.Helper()
	got, err := c.svc.AddSale(context.Background(), c.a, saleRequest(q, price, fees))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (c console) overview(t *testing.T) application.Overview {
	t.Helper()
	o, err := c.svc.Overview(context.Background(), c.a)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func (c console) commit(t *testing.T, transactions []application.WalletTransaction, journal []application.WalletJournal) application.CommitReport {
	t.Helper()
	observed := now - 5_000
	got, err := c.store.CommitWallet(context.Background(), application.WalletCommit{
		Workspace: workspace(t, wsA), Character: id.NewCharacter(characterOne), Now: now, ObservedAt: &observed,
		Transactions: transactions, Journal: journal})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func transaction(txID, journalRef uint64, buy bool, at clock.Millis) application.WalletTransaction {
	return application.WalletTransaction{TransactionID: txID, JournalRefID: journalRef, TypeID: trit, Quantity: 40,
		UnitPrice: 800, IsBuy: buy, LocationID: jita, Date: at}
}

func journalRow(journalID uint64, kind domain.JournalKind, amount int64, context uint64) application.WalletJournal {
	typ := "market_transaction_id"
	return application.WalletJournal{JournalID: journalID, Kind: kind, Amount: amount, ContextID: &context,
		ContextIDType: &typ, Date: now - day}
}

func reasonOf(s application.SaleView) string {
	if s.Reason == nil {
		return ""
	}
	return *s.Reason
}

func wantInt(t *testing.T, label string, got *int64, want int64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %d", label, got, want)
	}
}

func isInvalid(err error) bool {
	var invalid *application.InvalidError
	return errors.As(err, &invalid)
}

func TestManualRecordsAloneGiveARealizedResultWithNoWallet(t *testing.T) {
	c := newConsole(t, false)
	c.lot(t, 100, ptr("5"))
	c.sale(t, 100, "8", ptr("24"))
	o := c.overview(t)
	if o.ImportsEnabled || len(o.Sources) != 0 {
		t.Errorf("imports = %v, sources = %d", o.ImportsEnabled, len(o.Sources))
	}
	// 100 * 8 = 800 gross, 24 fees, 500 basis.
	if o.Sales[0].Status != "realized" {
		t.Errorf("status = %s", o.Sales[0].Status)
	}
	wantInt(t, "profit", o.Sales[0].Profit, 27_600)
	if o.RealizedTotal != 27_600 || o.UnresolvedSales != 0 {
		t.Errorf("total = %d, unresolved = %d", o.RealizedTotal, o.UnresolvedSales)
	}
}

func TestAPartialSaleLeavesTheRestOfThePurchaseUnsold(t *testing.T) {
	c := newConsole(t, false)
	c.lot(t, 100, ptr("5"))
	c.sale(t, 40, "8", ptr("0"))
	o := c.overview(t)
	if o.RealizedTotal != 40*300 || o.Lots[0].Remaining != 60 || o.UnsoldCost != 60*500 {
		t.Errorf("total = %d, remaining = %d, unsold = %d", o.RealizedTotal, o.Lots[0].Remaining, o.UnsoldCost)
	}
}

func TestASaleWithoutFeesIsUnresolvedUntilThePilotEntersThem(t *testing.T) {
	c := newConsole(t, false)
	ctx := context.Background()
	c.lot(t, 100, ptr("5"))
	c.sale(t, 40, "8", nil)
	o := c.overview(t)
	if o.Sales[0].Status != "unresolved" || reasonOf(o.Sales[0]) != reasonFees {
		t.Errorf("status = %s, reason = %q", o.Sales[0].Status, reasonOf(o.Sales[0]))
	}
	if o.RealizedTotal != 0 || o.UnresolvedGross != 32_000 || o.UnresolvedSales != 1 {
		t.Errorf("total = %d, gross = %d, count = %d", o.RealizedTotal, o.UnresolvedGross, o.UnresolvedSales)
	}
	if err := c.svc.SetSaleFees(ctx, c.a, o.Sales[0].ID, "3.20", o.Sales[0].Version); err != nil {
		t.Fatal(err)
	}
	wantInt(t, "profit", c.overview(t).Sales[0].Profit, 32_000-320-20_000)
}

func TestAnUnknownCostBasisIsNeverShownAsProfit(t *testing.T) {
	c := newConsole(t, false)
	c.lot(t, 100, nil)
	c.sale(t, 100, "8", ptr("0"))
	c.sale(t, 10, "8", ptr("0"))
	o := c.overview(t)
	for _, s := range o.Sales {
		if reasonOf(s) != reasonBasis || s.Profit != nil {
			t.Errorf("sale %s: reason = %q, profit = %v", s.ID, reasonOf(s), s.Profit)
		}
	}
	if o.RealizedTotal != 0 || o.UnresolvedGross != 110*800 {
		t.Errorf("total = %d, gross = %d", o.RealizedTotal, o.UnresolvedGross)
	}
}

func TestTransfersBetweenOwnCharactersAreNeitherIncomeNorCost(t *testing.T) {
	c := newConsole(t, false)
	ctx := context.Background()
	c.lot(t, 100, ptr("5"))
	c.sale(t, 40, "8", ptr("0"))
	before := c.overview(t)
	isk := application.TransferRequest{Kind: "isk", FromCharacter: characterOne, ToCharacter: characterTwo, Amount: ptr("1000000")}
	if _, err := c.svc.AddTransfer(ctx, c.a, isk); err != nil {
		t.Fatal(err)
	}
	goods := application.TransferRequest{Kind: "goods", FromCharacter: characterOne, ToCharacter: characterTwo,
		TypeID: ptr(uint32(trit)), Quantity: ptr(uint64(60))}
	if _, err := c.svc.AddTransfer(ctx, c.a, goods); err != nil {
		t.Fatal(err)
	}
	after := c.overview(t)
	if len(after.Transfers) != 2 {
		t.Errorf("transfers = %d, want 2", len(after.Transfers))
	}
	if after.RealizedTotal != before.RealizedTotal || after.UnsoldCost != before.UnsoldCost || len(after.Sales) != len(before.Sales) ||
		after.Sales[0].Profit == nil || *after.Sales[0].Profit != *before.Sales[0].Profit {
		t.Errorf("a transfer changed the result: before %+v, after %+v", before, after)
	}
	same := isk
	same.ToCharacter = characterOne
	if _, err := c.svc.AddTransfer(ctx, c.a, same); !isInvalid(err) {
		t.Errorf("a transfer to itself: %v", err)
	}
	bare := application.TransferRequest{Kind: "goods", FromCharacter: characterOne, ToCharacter: characterTwo}
	if _, err := c.svc.AddTransfer(ctx, c.a, bare); !isInvalid(err) {
		t.Errorf("goods without a type: %v", err)
	}
}

func TestOneActualSaleIsReconciledWithItsFeesBeforeAResultIsShown(t *testing.T) {
	c := newConsole(t, true)
	c.lot(t, 100, ptr("5"))
	tx := transaction(777, 5, false, now-day)
	// The wallet reports the transaction; its journal has not shown the tax yet.
	c.commit(t, []application.WalletTransaction{tx}, []application.WalletJournal{
		journalRow(5, domain.MarketTransaction, 32_000, 777)})
	o := c.overview(t)
	if reasonOf(o.Sales[0]) != reasonFees || o.RealizedTotal != 0 || o.UnresolvedGross != 32_000 {
		t.Errorf("reason = %q, total = %d, gross = %d", reasonOf(o.Sales[0]), o.RealizedTotal, o.UnresolvedGross)
	}
	// The journal catches up: transaction tax and broker fee. The same wallet read twice.
	for range 2 {
		c.commit(t, []application.WalletTransaction{tx}, []application.WalletJournal{
			journalRow(5, domain.MarketTransaction, 32_000, 777),
			journalRow(7, domain.TransactionTax, -800, 777),
			journalRow(8, domain.BrokersFee, -200, 777),
		})
	}
	o = c.overview(t)
	if len(o.Sales) != 1 || len(o.Sources) != 1 || o.RealizedTotal != 11_000 {
		t.Fatalf("sales = %d, sources = %d, total = %d", len(o.Sales), len(o.Sources), o.RealizedTotal)
	}
	wantInt(t, "fees", o.Sales[0].Fees, 1_000)
	// Proceeds once (320.00), fees once (10.00), basis 40 * 5.00.
	wantInt(t, "profit", o.Sales[0].Profit, 32_000-1_000-20_000)
}

func TestAJournalThatDisagreesKeepsTheSaleUnresolved(t *testing.T) {
	c := newConsole(t, true)
	c.lot(t, 100, ptr("5"))
	c.commit(t, []application.WalletTransaction{transaction(777, 5, false, now-day)}, []application.WalletJournal{
		journalRow(5, domain.MarketTransaction, 31_000, 777),
		journalRow(7, domain.TransactionTax, -800, 777),
	})
	o := c.overview(t)
	if reasonOf(o.Sales[0]) != reasonMismatch || o.RealizedTotal != 0 {
		t.Errorf("reason = %q, total = %d", reasonOf(o.Sales[0]), o.RealizedTotal)
	}
}

func TestRevokedWalletConsentRemovesTheImportAndKeepsManualRecords(t *testing.T) {
	c := newConsole(t, true)
	c.lot(t, 100, ptr("5"))
	c.sale(t, 10, "9", ptr("0"))
	c.commit(t, []application.WalletTransaction{transaction(777, 5, false, now-day), transaction(778, 6, true, now-day)},
		[]application.WalletJournal{journalRow(7, domain.TransactionTax, -800, 777)})
	if n := len(c.overview(t).Sales); n != 2 {
		t.Fatalf("sales before the purge = %d, want 2", n)
	}
	if _, err := c.store.PurgeCharacter(context.Background(), workspace(t, wsA), id.NewCharacter(characterOne)); err != nil {
		t.Fatal(err)
	}
	o := c.overview(t)
	if len(o.Sources) != 0 || len(o.Sales) != 1 || len(o.Lots) != 1 || o.Sales[0].Origin != "manual" {
		t.Fatalf("after the purge: sources = %d, sales = %d, lots = %d", len(o.Sources), len(o.Sales), len(o.Lots))
	}
	wantInt(t, "profit", o.Sales[0].Profit, 10*400)
}

func TestBadInputIsRefusedWithAFixedMessageAndNothingIsStored(t *testing.T) {
	c := newConsole(t, false)
	ctx := context.Background()
	for name, mod := range map[string]func(*application.LotRequest){
		"zero quantity":     func(r *application.LotRequest) { r.Quantity = 0 },
		"negative cost":     func(r *application.LotRequest) { r.UnitCost = ptr("-5") },
		"exponent":          func(r *application.LotRequest) { r.UnitCost = ptr("1e3") },
		"huge quantity":     func(r *application.LotRequest) { r.Quantity = 2_000_000_000_000 },
		"unknown activity":  func(r *application.LotRequest) { r.Category = "piracy" },
		"far future":        func(r *application.LotRequest) { r.AcquiredAt = ptr(now + 30*day) },
		"overlong note":     func(r *application.LotRequest) { r.Note = strings.Repeat("x", 81) },
		"cost times amount": func(r *application.LotRequest) { r.Quantity = 1_000_000_000_000; r.UnitCost = ptr("90000000000000") },
	} {
		r := lotRequest(1, ptr("5"))
		mod(&r)
		if _, err := c.svc.AddLot(ctx, c.a, r); !isInvalid(err) {
			t.Errorf("%s: err = %v, want an invalid request", name, err)
		}
	}
	if _, err := c.svc.AddSale(ctx, c.a, saleRequest(1_000_000_000_000, "90000000000000", nil)); !isInvalid(err) {
		t.Errorf("huge sale: err = %v", err)
	}
	if o := c.overview(t); len(o.Sales) != 0 || len(o.Lots) != 0 {
		t.Errorf("refused requests were stored: %d sales, %d lots", len(o.Sales), len(o.Lots))
	}
}

func TestAnotherWorkspaceCannotReadEditOrDelete(t *testing.T) {
	c := newConsole(t, false)
	ctx := context.Background()
	recordID := c.sale(t, 1, "8", nil)
	lotID := c.lot(t, 1, ptr("5"))
	o, err := c.svc.Overview(ctx, c.b)
	if err != nil || len(o.Sales) != 0 || len(o.Lots) != 0 {
		t.Errorf("the other workspace sees %d sales, %d lots (err %v)", len(o.Sales), len(o.Lots), err)
	}
	for name, err := range map[string]error{
		"classify sale": c.svc.Classify(ctx, c.b, application.SaleRecord, recordID, "gas", 1),
		"classify lot":  c.svc.Classify(ctx, c.b, application.LotRecord, lotID, "gas", 1),
		"delete sale":   c.svc.Delete(ctx, c.b, application.SaleRecord, recordID),
		"delete lot":    c.svc.Delete(ctx, c.b, application.LotRecord, lotID),
		"set fees":      c.svc.SetSaleFees(ctx, c.b, recordID, "1", 1),
		"delete other":  c.svc.Delete(ctx, c.b, application.TransferRecord, recordID),
	} {
		if !errors.Is(err, application.ErrNotFound) {
			t.Errorf("%s: err = %v, want not found", name, err)
		}
	}
	if len(c.overview(t).Sales) != 1 {
		t.Error("the owner lost the sale")
	}
}

func TestThePilotClassifiesAnActivityAndAStaleEditIsRefused(t *testing.T) {
	c := newConsole(t, false)
	ctx := context.Background()
	recordID := c.sale(t, 1, "8", nil)
	lotID := c.lot(t, 1, ptr("5"))
	if err := c.svc.Classify(ctx, c.a, application.SaleRecord, recordID, "gas", 1); err != nil {
		t.Fatal(err)
	}
	if err := c.svc.Classify(ctx, c.a, application.SaleRecord, recordID, "pi", 1); !errors.Is(err, application.ErrConflict) {
		t.Errorf("a stale sale edit: %v", err)
	}
	if err := c.svc.Classify(ctx, c.a, application.SaleRecord, recordID, "nonsense", 2); !isInvalid(err) {
		t.Errorf("an unknown activity: %v", err)
	}
	if err := c.svc.SetSaleFees(ctx, c.a, recordID, "1", 1); !errors.Is(err, application.ErrConflict) {
		t.Errorf("stale fees: %v", err)
	}
	if err := c.svc.Classify(ctx, c.a, application.LotRecord, lotID, "hauling", 1); err != nil {
		t.Fatal(err)
	}
	if err := c.svc.Classify(ctx, c.a, application.LotRecord, lotID, "pi", 1); !errors.Is(err, application.ErrConflict) {
		t.Errorf("a stale lot edit: %v", err)
	}
	o := c.overview(t)
	if o.Sales[0].Category != "gas" || o.Lots[0].Category != "hauling" {
		t.Errorf("categories = %s, %s", o.Sales[0].Category, o.Lots[0].Category)
	}
}

func TestThePurchaseRowShowsTheFeesThatSettlementUsed(t *testing.T) {
	c := newConsole(t, true)
	// An imported purchase: stored fees are 0, the journal carries a 3.00 broker fee.
	c.commit(t, []application.WalletTransaction{transaction(900, 5, true, now-3*day)},
		[]application.WalletJournal{journalRow(6, domain.BrokersFee, -300, 900)})
	if fees := c.overview(t).Lots[0].Fees; fees != 300 {
		t.Fatalf("purchase fees = %d, want 300", fees)
	}
	// Sell it all with known fees; the realized result carries the same 3.00 in its basis.
	c.sale(t, 40, "8", ptr("0"))
	if basis := c.overview(t).Sales[0].Basis; basis != 40*800+300 {
		t.Errorf("basis = %d, want %d", basis, 40*800+300)
	}
}

func TestAnAdoptedPurchaseKeepsThePilotsFeesWithoutABrokerRow(t *testing.T) {
	c := newConsole(t, true)
	r := lotRequest(40, ptr("8"))
	r.Fees = "2.50"
	r.AcquiredAt = ptr(now - 3*day)
	if _, err := c.svc.AddLot(context.Background(), c.a, r); err != nil {
		t.Fatal(err)
	}
	c.commit(t, []application.WalletTransaction{transaction(900, 5, true, now-3*day)},
		[]application.WalletJournal{journalRow(5, domain.MarketTransaction, -32_000, 900)})
	o := c.overview(t)
	if len(o.Lots) != 1 || o.Lots[0].Fees != 250 {
		t.Errorf("lots = %d, fees = %v", len(o.Lots), o.Lots)
	}
}

func TestManualRecordsRoundTripWithoutAnyWallet(t *testing.T) {
	c := newConsole(t, false)
	ctx := context.Background()
	lotID := c.lot(t, 10, ptr("5"))
	saleID := c.sale(t, 10, "8", ptr("1"))
	transferID, err := c.svc.AddTransfer(ctx, c.a, application.TransferRequest{Kind: "isk",
		FromCharacter: characterOne, ToCharacter: characterTwo, Amount: ptr("12.34")})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := c.store.Snapshot(ctx, workspace(t, wsA))
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Lots) != 1 || len(snap.Sales) != 1 || len(snap.Transfers) != 1 || len(snap.Journal) != 0 || len(snap.Sources) != 0 {
		t.Fatalf("snapshot = %+v", snap)
	}
	l, s, tr := snap.Lots[0], snap.Sales[0], snap.Transfers[0]
	if l.ID != lotID || l.Origin != domain.Manual || l.Version != 1 || l.Author != "web" || l.UnitCost == nil || *l.UnitCost != 500 {
		t.Errorf("lot = %+v", l)
	}
	if s.ID != saleID || s.FeesManual == nil || *s.FeesManual != 100 || s.FeesAuthor == nil || *s.FeesAuthor != "web" ||
		s.FeesAt == nil || *s.FeesAt != now {
		t.Errorf("sale = %+v", s)
	}
	if tr.ID != transferID || tr.Kind != domain.ISK || tr.Amount == nil || *tr.Amount != 1234 || tr.TypeID != nil || tr.Quantity != nil {
		t.Errorf("transfer = %+v", tr)
	}
	for name, del := range map[string]func() error{
		"lot":      func() error { return c.svc.Delete(ctx, c.a, application.LotRecord, lotID) },
		"sale":     func() error { return c.svc.Delete(ctx, c.a, application.SaleRecord, saleID) },
		"transfer": func() error { return c.svc.Delete(ctx, c.a, application.TransferRecord, transferID) },
	} {
		if err := del(); err != nil {
			t.Errorf("delete %s: %v", name, err)
		}
		if err := del(); !errors.Is(err, application.ErrNotFound) {
			t.Errorf("delete %s again: %v, want not found", name, err)
		}
	}
}

func TestAnImportedRecordCannotBeDeletedByHand(t *testing.T) {
	c := newConsole(t, true)
	ctx := context.Background()
	c.commit(t, []application.WalletTransaction{transaction(777, 5, false, now-day), transaction(778, 6, true, now-2*day)}, nil)
	o := c.overview(t)
	err := c.svc.Delete(ctx, c.a, application.SaleRecord, o.Sales[0].ID)
	if !isInvalid(err) || err.Error() != "imported records cannot be deleted; disconnect the wallet instead" {
		t.Errorf("deleting an imported sale: %v", err)
	}
	err = c.svc.Delete(ctx, c.a, application.LotRecord, o.Lots[0].ID)
	if !isInvalid(err) || err.Error() != "imported records cannot be deleted; disconnect the wallet instead" {
		t.Errorf("deleting an imported lot: %v", err)
	}
	if o := c.overview(t); len(o.Sales) != 1 || len(o.Lots) != 1 {
		t.Errorf("an imported record was removed: %d sales, %d lots", len(o.Sales), len(o.Lots))
	}
}

// A workspace holds at most 5000 records of each kind; the sixth thousandth is refused.
func TestEachKindOfManualRecordIsCapped(t *testing.T) {
	c := newConsole(t, false)
	ctx := context.Background()
	c.exec(`INSERT INTO finance_lots (lot_id, workspace_id, origin, type_id, quantity, unit_cost, version, author,
acquired_at, created_at, updated_at)
SELECT lpad(to_hex(n), 32, '0'), $1, 'manual', 34, 1, 1, 1, 'pilot', 0, 0, 0 FROM generate_series(1, 5000) AS n`, wsA)
	c.exec(`INSERT INTO finance_sales (sale_id, workspace_id, origin, type_id, quantity, unit_price, version, author,
sold_at, created_at, updated_at)
SELECT lpad(to_hex(n), 32, '0'), $1, 'manual', 34, 1, 1, 1, 'pilot', 0, 0, 0 FROM generate_series(1, 5000) AS n`, wsA)
	c.exec(`INSERT INTO finance_transfers (transfer_id, workspace_id, kind, from_character, to_character, amount,
moved_at, author, created_at)
SELECT lpad(to_hex(n), 32, '0'), $1, 'isk', 1, 2, 1, 0, 'pilot', 0 FROM generate_series(1, 5000) AS n`, wsA)
	_, lotErr := c.svc.AddLot(ctx, c.a, lotRequest(1, ptr("5")))
	_, saleErr := c.svc.AddSale(ctx, c.a, saleRequest(1, "8", nil))
	_, transferErr := c.svc.AddTransfer(ctx, c.a, application.TransferRequest{Kind: "isk", FromCharacter: 1, ToCharacter: 2, Amount: ptr("1")})
	for want, err := range map[string]error{
		"too many purchases are recorded": lotErr,
		"too many sales are recorded":     saleErr,
		"too many transfers are recorded": transferErr,
	} {
		if !isInvalid(err) || err.Error() != want {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
	// Another workspace is not limited by this one.
	if _, err := c.svc.AddLot(ctx, c.b, lotRequest(1, ptr("5"))); err != nil {
		t.Errorf("the other workspace: %v", err)
	}
}

// Deleting an account removes every finance row of that workspace and leaves the other untouched.
func TestErasingOneWorkspaceTouchesNoRowOfTheOther(t *testing.T) {
	c := newConsole(t, true)
	ctx := context.Background()
	for _, who := range []authority.Actor{c.a, c.b} {
		if _, err := c.svc.AddLot(ctx, who, lotRequest(10, ptr("5"))); err != nil {
			t.Fatal(err)
		}
		if _, err := c.svc.AddSale(ctx, who, saleRequest(5, "8", ptr("0"))); err != nil {
			t.Fatal(err)
		}
		if _, err := c.svc.AddTransfer(ctx, who, application.TransferRequest{Kind: "isk", FromCharacter: characterOne,
			ToCharacter: characterTwo, Amount: ptr("1")}); err != nil {
			t.Fatal(err)
		}
	}
	for _, w := range []string{wsA, wsB} {
		observed := now - 5_000
		_, err := c.store.CommitWallet(ctx, application.WalletCommit{Workspace: workspace(t, w), Character: id.NewCharacter(characterOne),
			Now: now, ObservedAt: &observed, Transactions: []application.WalletTransaction{transaction(1, 2, true, now-9*day)},
			Journal: []application.WalletJournal{journalRow(3, domain.BrokersFee, -5, 1)}})
		if err != nil {
			t.Fatal(err)
		}
	}
	counts := func(w string) [5]int {
		var out [5]int
		for i, table := range []string{"finance_lots", "finance_sales", "finance_journal", "finance_transfers", "finance_sources"} {
			if err := c.conn.QueryRow(ctx, `SELECT COUNT(*) FROM `+table+` WHERE workspace_id = $1`, w).Scan(&out[i]); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	untouched := counts(wsB)
	if untouched == [5]int{} {
		t.Fatal("the other workspace has no rows to protect")
	}
	removed, err := c.store.EraseWorkspace(ctx, workspace(t, wsA))
	if err != nil {
		t.Fatal(err)
	}
	if want := counts(wsA); want != [5]int{} {
		t.Errorf("rows left after the erase: %v", want)
	}
	if removed == 0 {
		t.Error("the erase reported nothing removed")
	}
	if got := counts(wsB); got != untouched {
		t.Errorf("the other workspace changed: %v, was %v", got, untouched)
	}
	if again, err := c.store.EraseWorkspace(ctx, workspace(t, wsA)); err != nil || again != 0 {
		t.Errorf("a repeated erase removed %d (err %v), want 0", again, err)
	}
}

// The adoption window is a day on either side, inclusive.
func TestAdoptionWindowIsADayOnEitherSideInclusive(t *testing.T) {
	for name, tc := range map[string]struct {
		offset  clock.Millis
		adopted uint32
	}{
		"20 hours earlier": {-20 * 3_600_000, 1},
		"20 hours later":   {20 * 3_600_000, 1},
		"exactly a day":    {-day, 1},
		"a day and 1 ms":   {-day - 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			c := newConsole(t, true)
			r := saleRequest(40, "8", ptr("0"))
			r.SoldAt = ptr(now - 3*day + tc.offset)
			if _, err := c.svc.AddSale(context.Background(), c.a, r); err != nil {
				t.Fatal(err)
			}
			got := c.commit(t, []application.WalletTransaction{transaction(777, 5, false, now-3*day)}, nil)
			if got.Adopted != tc.adopted || got.SalesNew != 1-tc.adopted {
				t.Errorf("report = %+v, want %d adopted", got, tc.adopted)
			}
		})
	}
}

func TestLastResolvedThroughTheRealStoreIsPerWorkspaceAndSkipsUnknownProfit(t *testing.T) {
	c := newConsole(t, false)
	c.lot(t, 100, ptr("5"))
	c.sale(t, 60, "8", ptr("24")) // 480 gross - 24 fees - 300 basis = 156 ISK: realized
	c.sale(t, 10, "9", nil)       // newer in insertion order but fees unconfirmed: no result
	ws := workspace(t, wsA)

	got, err := c.svc.LastResolved(context.Background(), ws, []uint32{trit, 35})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := got[trit]
	if !ok || len(got) != 1 {
		t.Fatalf("only %d has a resolved sale: %+v", trit, got)
	}
	if s.Quantity != 60 || s.Gross != 48_000 || s.Profit != 15_600 {
		t.Errorf("got %+v, want 60 units, gross 48000, profit 15600 hundredths", s)
	}

	other, err := c.svc.LastResolved(context.Background(), workspace(t, wsB), []uint32{trit})
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("another workspace sees nothing, got %+v", other)
	}
}
