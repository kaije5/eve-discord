package domain_test

import (
	"strconv"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type lotIn struct {
	ID         string  `json:"id"`
	TypeID     uint32  `json:"type_id"`
	Quantity   uint64  `json:"quantity"`
	UnitCost   *string `json:"unit_cost"`
	Fees       string  `json:"fees"`
	AcquiredAt string  `json:"acquired_at"`
}

type saleIn struct {
	ID             string  `json:"id"`
	TypeID         uint32  `json:"type_id"`
	Quantity       uint64  `json:"quantity"`
	UnitPrice      string  `json:"unit_price"`
	Fees           *string `json:"fees"`
	JournalMismtch bool    `json:"journal_mismatch"`
	SoldAt         string  `json:"sold_at"`
}

type saleOut struct {
	ID              string  `json:"id"`
	Status          string  `json:"status"`
	Reason          *string `json:"reason"`
	Profit          *string `json:"profit"`
	Gross           string  `json:"gross"`
	Basis           string  `json:"basis"`
	UnknownQuantity uint64  `json:"unknown_quantity"`
}

type unsoldOut struct {
	LotID     string `json:"lot_id"`
	Remaining uint64 `json:"remaining"`
	Basis     string `json:"basis"`
	CostKnown bool   `json:"cost_known"`
}

type rowIn struct {
	ID          string  `json:"id"`
	Origin      string  `json:"origin"`
	CharacterID *string `json:"character_id"`
	SourceRef   *string `json:"source_ref"`
	JournalRef  *string `json:"journal_ref"`
	TypeID      uint32  `json:"type_id"`
	Quantity    uint64  `json:"quantity"`
	UnitCost    *string `json:"unit_cost"`
	UnitPrice   string  `json:"unit_price"`
	Fees        string  `json:"fees"`
	FeesManual  *string `json:"fees_manual"`
	AcquiredAt  string  `json:"acquired_at"`
}

type journalIn struct {
	CharacterID   string  `json:"character_id"`
	JournalID     string  `json:"journal_id"`
	Kind          string  `json:"kind"`
	Amount        string  `json:"amount"`
	ContextID     *string `json:"context_id"`
	ContextIDType *string `json:"context_id_type"`
}

type settlementFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Settle     []struct {
		Name            string      `json:"name"`
		Lots            []lotIn     `json:"lots"`
		Sales           []saleIn    `json:"sales"`
		SalesExpected   []saleOut   `json:"sales_expected"`
		Unsold          []unsoldOut `json:"unsold"`
		RealizedTotal   string      `json:"realized_total"`
		UnresolvedGross string      `json:"unresolved_gross"`
	} `json:"settle"`
	Reconcile []struct {
		Name    string      `json:"name"`
		Lots    []rowIn     `json:"lots"`
		Sales   []rowIn     `json:"sales"`
		Journal []journalIn `json:"journal"`
		LotsExp []struct {
			ID   string `json:"id"`
			Fees string `json:"fees"`
		} `json:"lots_expected"`
		SalesExp []struct {
			ID              string  `json:"id"`
			Fees            *string `json:"fees"`
			JournalMismatch bool    `json:"journal_mismatch"`
		} `json:"sales_expected"`
	} `json:"reconcile"`
}

func i64(t *testing.T, s string) int64 {
	t.Helper()
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func optI64(t *testing.T, s *string) *int64 {
	if s == nil {
		return nil
	}
	v := i64(t, *s)
	return &v
}

func text(v *int64) *string {
	if v == nil {
		return nil
	}
	s := strconv.FormatInt(*v, 10)
	return &s
}

func eqText(a, b *string) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

func TestSettlementCasesMatchTheRustReference(t *testing.T) {
	var f settlementFile
	cases.Load(t, "cases/finance-settlement/settlement.json", &f)
	if len(f.Settle) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range f.Settle {
		t.Run(c.Name, func(t *testing.T) {
			var lots []domain.LotRow
			for _, l := range c.Lots {
				lots = append(lots, domain.LotRow{ID: l.ID, TypeID: l.TypeID, Quantity: l.Quantity, UnitCost: optI64(t, l.UnitCost),
					Fees: i64(t, l.Fees), AcquiredAt: i64(t, l.AcquiredAt)})
			}
			var sales []domain.SaleRow
			for _, s := range c.Sales {
				sales = append(sales, domain.SaleRow{ID: s.ID, TypeID: s.TypeID, Quantity: s.Quantity, UnitPrice: i64(t, s.UnitPrice),
					Fees: optI64(t, s.Fees), JournalMismatch: s.JournalMismtch, SoldAt: i64(t, s.SoldAt)})
			}
			got := domain.Settle(lots, sales)
			if len(got.Sales) != len(c.SalesExpected) {
				t.Fatalf("%d settled sales, want %d", len(got.Sales), len(c.SalesExpected))
			}
			for i, w := range c.SalesExpected {
				g := got.Sales[i]
				status, reason, profit := "realized", (*string)(nil), (*int64)(nil)
				if g.Realized {
					profit = &g.Profit
				} else {
					status = "unresolved"
					r := g.Reason.String()
					reason = &r
				}
				if g.ID != w.ID || status != w.Status || !eqText(reason, w.Reason) || !eqText(text(profit), w.Profit) ||
					strconv.FormatInt(g.Gross, 10) != w.Gross || strconv.FormatInt(g.Basis, 10) != w.Basis || g.UnknownQuantity != w.UnknownQuantity {
					t.Errorf("sale %d: got %+v, want %+v", i, g, w)
				}
			}
			if len(got.Unsold) != len(c.Unsold) {
				t.Fatalf("%d unsold lots, want %d: %+v", len(got.Unsold), len(c.Unsold), got.Unsold)
			}
			for i, w := range c.Unsold {
				g := got.Unsold[i]
				if g.LotID != w.LotID || g.Remaining != w.Remaining || strconv.FormatInt(g.Basis, 10) != w.Basis || g.CostKnown != w.CostKnown {
					t.Errorf("unsold %d: got %+v, want %+v", i, g, w)
				}
			}
			if strconv.FormatInt(got.RealizedTotal, 10) != c.RealizedTotal || strconv.FormatInt(got.UnresolvedGross, 10) != c.UnresolvedGross {
				t.Errorf("totals realized=%d unresolved=%d, want %s and %s", got.RealizedTotal, got.UnresolvedGross, c.RealizedTotal, c.UnresolvedGross)
			}
		})
	}
}

func TestReconciliationCasesMatchTheRustReference(t *testing.T) {
	var f settlementFile
	cases.Load(t, "cases/finance-settlement/settlement.json", &f)
	if len(f.Reconcile) == 0 {
		t.Fatal("no cases")
	}
	char := func(s *string) *id.Character {
		if s == nil {
			return nil
		}
		c := id.NewCharacter(uint64(i64(t, *s)))
		return &c
	}
	ref := func(s *string) *uint64 {
		if s == nil {
			return nil
		}
		v := uint64(i64(t, *s))
		return &v
	}
	for _, c := range f.Reconcile {
		t.Run(c.Name, func(t *testing.T) {
			var snap domain.Snapshot
			for _, l := range c.Lots {
				o, _ := domain.ParseOrigin(l.Origin)
				snap.Lots = append(snap.Lots, domain.Lot{ID: l.ID, Origin: o, Character: char(l.CharacterID), SourceRef: ref(l.SourceRef), TypeID: l.TypeID,
					Quantity: l.Quantity, UnitCost: optI64(t, l.UnitCost), Fees: i64(t, l.Fees), AcquiredAt: clock.Millis(i64(t, l.AcquiredAt))})
			}
			for _, s := range c.Sales {
				o, _ := domain.ParseOrigin(s.Origin)
				snap.Sales = append(snap.Sales, domain.Sale{ID: s.ID, Origin: o, Character: char(s.CharacterID), SourceRef: ref(s.SourceRef),
					JournalRef: ref(s.JournalRef), TypeID: s.TypeID, Quantity: s.Quantity, UnitPrice: i64(t, s.UnitPrice), FeesManual: optI64(t, s.FeesManual)})
			}
			for _, j := range c.Journal {
				k, ok := domain.ParseJournalKind(j.Kind)
				if !ok {
					t.Fatalf("kind %q", j.Kind)
				}
				snap.Journal = append(snap.Journal, domain.JournalRow{Character: *char(&j.CharacterID), JournalID: uint64(i64(t, j.JournalID)), Kind: k,
					Amount: i64(t, j.Amount), ContextID: ref(j.ContextID), ContextIDType: j.ContextIDType})
			}
			lots, sales := domain.Rows(snap)
			if len(lots) != len(c.LotsExp) || len(sales) != len(c.SalesExp) {
				t.Fatalf("%d lots and %d sales, want %d and %d", len(lots), len(sales), len(c.LotsExp), len(c.SalesExp))
			}
			for i, w := range c.LotsExp {
				if lots[i].ID != w.ID || strconv.FormatInt(lots[i].Fees, 10) != w.Fees {
					t.Errorf("lot %d: got %+v, want %+v", i, lots[i], w)
				}
			}
			for i, w := range c.SalesExp {
				if sales[i].ID != w.ID || !eqText(text(sales[i].Fees), w.Fees) || sales[i].JournalMismatch != w.JournalMismatch {
					t.Errorf("sale %d: got %+v, want %+v", i, sales[i], w)
				}
			}
		})
	}
}
