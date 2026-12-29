package domain_test

import (
	"math"
	"math/big"
	"sort"
	"testing"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
)

func genLots(t *rapid.T, typeID uint32, unknownCosts bool) []domain.LotRow {
	n := rapid.IntRange(0, 5).Draw(t, "lots")
	var out []domain.LotRow
	for i := 0; i < n; i++ {
		var unit *int64
		if !unknownCosts || rapid.IntRange(0, 5).Draw(t, "known") > 0 {
			v := rapid.Int64Range(0, 10_000).Draw(t, "unit")
			unit = &v
		}
		out = append(out, domain.LotRow{ID: string(rune('a' + i)), TypeID: typeID, Quantity: rapid.Uint64Range(1, 50).Draw(t, "qty"),
			UnitCost: unit, Fees: rapid.Int64Range(0, 5_000).Draw(t, "fees"), AcquiredAt: rapid.Int64Range(0, 20).Draw(t, "at")})
	}
	return out
}

func genSales(t *rapid.T, typeID uint32) []domain.SaleRow {
	n := rapid.IntRange(0, 6).Draw(t, "sales")
	var out []domain.SaleRow
	for i := 0; i < n; i++ {
		var fees *int64
		if rapid.Bool().Draw(t, "fees known") {
			v := rapid.Int64Range(0, 500).Draw(t, "fee")
			fees = &v
		}
		out = append(out, domain.SaleRow{ID: string(rune('p' + i)), TypeID: typeID, Quantity: rapid.Uint64Range(1, 80).Draw(t, "sold"),
			UnitPrice: rapid.Int64Range(0, 10_000).Draw(t, "price"), Fees: fees, SoldAt: rapid.Int64Range(0, 30).Draw(t, "when")})
	}
	return out
}

// Units are neither created nor lost, gross is conserved and a realized total is the sum of its
// parts (the property test of the Rust reference, with unknown costs and fees added).
func TestUnitsAndProceedsAreConserved(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		lots, sales := genLots(t, 34, false), genSales(t, 34)
		s := domain.Settle(lots, sales)
		var held, consumed, remaining uint64
		for _, l := range lots {
			held += l.Quantity
		}
		var gross, realizedGross, realized int64
		for i, sale := range s.Sales {
			consumed += sale.Quantity - sale.UnknownQuantity
			gross += sale.Gross
			if sale.Realized {
				realizedGross += sale.Gross
				realized += sale.Profit
			}
			if sale.Realized && (sale.UnknownQuantity != 0 || s.Sales[i].Fees == nil) {
				t.Fatalf("a realized sale with unknown units or unconfirmed fees: %+v", sale)
			}
		}
		for _, u := range s.Unsold {
			remaining += u.Remaining
		}
		if consumed+remaining != held {
			t.Fatalf("consumed %d + remaining %d != held %d", consumed, remaining, held)
		}
		if realizedGross+s.UnresolvedGross != gross {
			t.Fatalf("gross %d != realized %d + unresolved %d", gross, realizedGross, s.UnresolvedGross)
		}
		if realized != s.RealizedTotal {
			t.Fatalf("realized total %d != sum %d", s.RealizedTotal, realized)
		}
	})
}

// The lot fees spread by cumulative floor: however the sales split a lot, the cost taken plus the
// cost left is exactly what the lot cost. A single three-unit take costs what three one-unit takes do.
func TestSplitAndRecombinedCostsAddUp(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		qty := rapid.Uint64Range(1, 60).Draw(t, "qty")
		unit := rapid.Int64Range(0, 1_000_000_000).Draw(t, "unit")
		fees := rapid.Int64Range(0, 1_000_000).Draw(t, "fees")
		lot := domain.LotRow{ID: "l", TypeID: 34, Quantity: qty, UnitCost: &unit, Fees: fees, AcquiredAt: 1}
		var takes []uint64
		for left := qty; left > 0; {
			k := rapid.Uint64Range(1, left).Draw(t, "take")
			takes = append(takes, k)
			left -= k
		}
		zero := int64(0)
		var sales []domain.SaleRow
		for i, k := range takes {
			sales = append(sales, domain.SaleRow{ID: string(rune('a' + i)), TypeID: 34, Quantity: k, UnitPrice: 0, Fees: &zero, SoldAt: int64(10 + i)})
		}
		s := domain.Settle([]domain.LotRow{lot}, sales)
		var total int64
		for _, sale := range s.Sales {
			if !sale.Realized {
				t.Fatalf("unresolved: %+v", sale)
			}
			total += sale.Basis
		}
		want := unit*int64(qty) + fees
		if total != want || len(s.Unsold) != 0 {
			t.Fatalf("parts add to %d, want %d (takes %v)", total, want, takes)
		}
		// Parts differ from the average by less than one hundredth per take.
		for i, sale := range s.Sales {
			lo := unit * int64(takes[i])
			if sale.Basis < lo || sale.Basis > lo+fees {
				t.Fatalf("take %d costs %d, outside [%d, %d]", i, sale.Basis, lo, lo+fees)
			}
		}
	})
}

// A replay of the same stored rows, in any order, settles to the same result: nothing is kept
// between calls and the rows carry the whole order.
func TestResultsDoNotDependOnInputOrderOrReplay(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		lots, sales := genLots(t, 34, true), genSales(t, 34)
		want := domain.Settle(lots, sales)
		if again := domain.Settle(lots, sales); !equalSettlements(want, again) {
			t.Fatal("a replay changed the result")
		}
		sort.Slice(lots, func(i, j int) bool { return lots[i].ID > lots[j].ID })
		sort.Slice(sales, func(i, j int) bool { return sales[i].ID > sales[j].ID })
		if got := domain.Settle(lots, sales); !equalSettlements(want, got) {
			t.Fatal("the input order changed the result")
		}
	})
}

func equalSettlements(a, b domain.Settlement) bool {
	if len(a.Sales) != len(b.Sales) || len(a.Unsold) != len(b.Unsold) || a.RealizedTotal != b.RealizedTotal || a.UnresolvedGross != b.UnresolvedGross {
		return false
	}
	for i := range a.Sales {
		x, y := a.Sales[i], b.Sales[i]
		if x.ID != y.ID || x.Gross != y.Gross || x.Basis != y.Basis || x.UnknownQuantity != y.UnknownQuantity || x.Realized != y.Realized || x.Profit != y.Profit || x.Reason != y.Reason {
			return false
		}
	}
	for i := range a.Unsold {
		if a.Unsold[i] != b.Unsold[i] {
			return false
		}
	}
	return true
}

// Items of different types never supply each other.
func TestAnotherTypeNeverSuppliesASale(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		lots, sales := genLots(t, 35, true), genSales(t, 34)
		for _, s := range domain.Settle(lots, sales).Sales {
			if s.UnknownQuantity != s.Quantity || s.Realized || s.Basis != 0 {
				t.Fatalf("a sale used the basis of another type: %+v", s)
			}
		}
	})
}

// Products and sums beyond the signed 64-bit range saturate like the reference and never wrap.
func TestIntermediatesWiderThanTheStorageDoNotWrap(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		unit := rapid.Int64Range(math.MaxInt64/2+1, math.MaxInt64).Draw(t, "unit")
		qty := rapid.Uint64Range(2, 1_000_000).Draw(t, "qty")
		zero := int64(0)
		lot := domain.LotRow{ID: "l", TypeID: 34, Quantity: qty, UnitCost: &unit, Fees: 0, AcquiredAt: 1}
		sale := domain.SaleRow{ID: "s", TypeID: 34, Quantity: qty, UnitPrice: unit, Fees: &zero, SoldAt: 2}
		s := domain.Settle([]domain.LotRow{lot}, []domain.SaleRow{sale}).Sales[0]
		// The reference subtracts the exact basis from the saturated gross, then saturates again.
		exact := new(big.Int).Mul(big.NewInt(unit), new(big.Int).SetUint64(qty))
		want := new(big.Int).Sub(big.NewInt(math.MaxInt64), exact)
		if !want.IsInt64() {
			want = big.NewInt(math.MinInt64)
		}
		if s.Gross != math.MaxInt64 || s.Basis != math.MaxInt64 || !s.Realized || s.Profit != want.Int64() {
			t.Fatalf("gross %d basis %d profit %d (want %d) realized %v", s.Gross, s.Basis, s.Profit, want.Int64(), s.Realized)
		}
	})
}
