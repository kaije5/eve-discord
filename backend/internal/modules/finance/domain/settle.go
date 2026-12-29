package domain

import (
	"math"
	"math/big"
	"sort"

	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// LotRow is one acquisition as settlement sees it. UnitCost nil: the cost is not known.
type LotRow struct {
	ID         string
	TypeID     uint32
	Quantity   uint64
	UnitCost   *int64
	Fees       int64 // paid on the whole lot
	AcquiredAt int64
}

// SaleRow is one sale. Fees is the reconciled total (journal rows or the pilot's figure); nil
// means nobody has confirmed the fees. JournalMismatch: the wallet journal row of this transaction
// disagrees with the transaction itself.
type SaleRow struct {
	ID              string
	TypeID          uint32
	Quantity        uint64
	UnitPrice       int64
	Fees            *int64
	JournalMismatch bool
	SoldAt          int64
}

// Reason why a sale has no realized result.
type Reason uint8

const (
	JournalMismatch Reason = iota + 1
	BasisUnknown
	FeesUnreconciled
)

func (r Reason) String() string {
	switch r {
	case JournalMismatch:
		return "journal_mismatch"
	case BasisUnknown:
		return "basis_unknown"
	case FeesUnreconciled:
		return "fees_unreconciled"
	}
	return "invalid"
}

// SettledSale is one sale with what is known about its result. Profit is meaningful only when
// Realized. Basis covers the units whose cost is known; UnknownQuantity units have none.
type SettledSale struct {
	ID              string
	TypeID          uint32
	Quantity        uint64
	Gross           int64
	Fees            *int64
	Basis           int64
	UnknownQuantity uint64
	Realized        bool
	Profit          int64
	Reason          Reason
}

// UnsoldLot is what a lot still carries. Basis is meaningful only when CostKnown.
type UnsoldLot struct {
	LotID     string
	TypeID    uint32
	Remaining uint64
	Basis     int64
	CostKnown bool
}

// Settlement is the result of matching sales against acquisitions.
type Settlement struct {
	Sales           []SettledSale
	Unsold          []UnsoldLot
	RealizedTotal   int64 // sum of the profit of realized sales
	UnresolvedGross int64 // proceeds of sales that are not realized
}

// clamp saturates like the L02 reference: a sum beyond the signed 64-bit range is the bound.
func clamp(v *big.Int) int64 {
	if v.IsInt64() {
		return v.Int64()
	}
	if v.Sign() < 0 {
		return math.MinInt64
	}
	return math.MaxInt64
}

func saturatingAdd(a, b int64) int64 {
	s := a + b
	if (s > a) == (b > 0) {
		return s
	}
	if b < 0 {
		return math.MinInt64
	}
	return math.MaxInt64
}

type open struct {
	row      LotRow
	consumed uint64
}

// feeShare is the part of the lot fees that belongs to units [before, before+take), by cumulative
// floor, so any partition of a lot into consecutive takes adds up to the whole.
func feeShare(row LotRow, before, take uint64) int64 {
	total, err := money.NewPrice(row.Fees)
	if err != nil {
		return 0 // a negative fee cannot be stored (CHECK fees >= 0)
	}
	p, err := money.NewSplit(total, row.Quantity).Share(before, take)
	if err != nil {
		return 0 // unreachable: before+take never passes the lot quantity
	}
	return p.Hundredths()
}

// Settle matches sales against acquisitions first-in first-out per item type, over the whole
// workspace, and decides which sales have a realized result. Nothing about the allocation is
// stored: calling it again on the stored rows is the only way a result exists.
func Settle(lots []LotRow, sales []SaleRow) Settlement {
	byType := map[uint32][]*open{}
	var types []uint32
	for _, l := range lots {
		if l.Quantity == 0 {
			continue
		}
		if _, ok := byType[l.TypeID]; !ok {
			types = append(types, l.TypeID)
		}
		byType[l.TypeID] = append(byType[l.TypeID], &open{row: l})
	}
	sort.Slice(types, func(i, j int) bool { return types[i] < types[j] })
	for _, list := range byType {
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].row.AcquiredAt != list[j].row.AcquiredAt {
				return list[i].row.AcquiredAt < list[j].row.AcquiredAt
			}
			return list[i].row.ID < list[j].row.ID
		})
	}
	ordered := append([]SaleRow(nil), sales...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].SoldAt != ordered[j].SoldAt {
			return ordered[i].SoldAt < ordered[j].SoldAt
		}
		return ordered[i].ID < ordered[j].ID
	})

	var out Settlement
	for _, sale := range ordered {
		need := sale.Quantity
		basis := new(big.Int)
		var unknown uint64
		for _, o := range byType[sale.TypeID] {
			if need == 0 {
				break
			}
			if o.row.AcquiredAt > sale.SoldAt {
				continue
			}
			take := min(need, o.row.Quantity-o.consumed)
			if take == 0 {
				continue
			}
			if o.row.UnitCost != nil {
				part := new(big.Int).Mul(big.NewInt(*o.row.UnitCost), new(big.Int).SetUint64(take))
				basis.Add(basis, part).Add(basis, big.NewInt(feeShare(o.row, o.consumed, take)))
			} else {
				unknown += take
			}
			o.consumed += take
			need -= take
		}
		unknown += need
		grossBig := new(big.Int).Mul(big.NewInt(sale.UnitPrice), new(big.Int).SetUint64(sale.Quantity))
		gross := clamp(grossBig)
		s := SettledSale{ID: sale.ID, TypeID: sale.TypeID, Quantity: sale.Quantity, Gross: gross, Fees: sale.Fees,
			Basis: clamp(basis), UnknownQuantity: unknown}
		switch {
		case sale.JournalMismatch:
			s.Reason = JournalMismatch
		case unknown > 0:
			s.Reason = BasisUnknown
		case sale.Fees == nil:
			s.Reason = FeesUnreconciled
		default:
			s.Realized = true
			profit := new(big.Int).Set(big.NewInt(gross))
			profit.Sub(profit, big.NewInt(*sale.Fees)).Sub(profit, basis)
			s.Profit = clamp(profit)
		}
		if s.Realized {
			out.RealizedTotal = saturatingAdd(out.RealizedTotal, s.Profit)
		} else {
			out.UnresolvedGross = saturatingAdd(out.UnresolvedGross, gross)
		}
		out.Sales = append(out.Sales, s)
	}
	for _, t := range types {
		for _, o := range byType[t] {
			remaining := o.row.Quantity - o.consumed
			if remaining == 0 {
				continue
			}
			basis := new(big.Int).Mul(big.NewInt(unitOrZero(o.row.UnitCost)), new(big.Int).SetUint64(remaining))
			basis.Add(basis, big.NewInt(feeShare(o.row, o.consumed, remaining)))
			out.Unsold = append(out.Unsold, UnsoldLot{LotID: o.row.ID, TypeID: o.row.TypeID, Remaining: remaining,
				Basis: clamp(basis), CostKnown: o.row.UnitCost != nil})
		}
	}
	return out
}

func unitOrZero(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

// equalsProduct reports amount == price*quantity exactly, whatever the width of the product.
func equalsProduct(amount, price int64, quantity uint64) bool {
	p := new(big.Int).Mul(big.NewInt(price), new(big.Int).SetUint64(quantity))
	return p.Cmp(big.NewInt(amount)) == 0
}
