package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
)

// MaxResolvedTypes bounds one LastResolved call: the profit finder shows at most this many rows.
const MaxResolvedTypes = 150

// ResolvedSale is the latest sale of an item type whose result is known. Gross and Profit are
// integer ISK hundredths; a confirmed break-even sale has Profit 0, which is a result.
type ResolvedSale struct {
	TypeID   uint32
	Quantity uint64
	Gross    int64
	Profit   int64
	SoldAt   clock.Millis
}

// LastResolved answers, per requested item type, the latest sale with a realized result under the
// same first-in first-out settlement the console shows, whatever the sale's origin. A sale with no
// known profit (unknown cost basis, unreconciled fees, journal mismatch) is skipped and never read
// as zero; a type with no such sale is absent. It reads only the given workspace. More than
// MaxResolvedTypes types is an *InvalidError before storage is touched; a failed read is an error
// and never an empty answer.
func (s *Service) LastResolved(ctx context.Context, ws id.Workspace, types []uint32) (map[uint32]ResolvedSale, error) {
	if len(types) > MaxResolvedTypes {
		return nil, Invalid("too many item types in one request")
	}
	out := map[uint32]ResolvedSale{}
	if len(types) == 0 {
		return out, nil
	}
	snap, err := s.store.Snapshot(ctx, ws)
	if err != nil {
		return nil, err
	}
	wanted := make(map[uint32]struct{}, len(types))
	for _, t := range types {
		wanted[t] = struct{}{}
	}
	soldAt := make(map[string]clock.Millis, len(snap.Sales))
	for _, sale := range snap.Sales {
		soldAt[sale.ID] = sale.SoldAt
	}
	lots, sales := domain.Rows(snap)
	// Settle orders sales by time then record id, so the last realized one of a type is its latest.
	for _, sale := range domain.Settle(lots, sales).Sales {
		if _, ok := wanted[sale.TypeID]; !ok || !sale.Realized {
			continue
		}
		out[sale.TypeID] = ResolvedSale{TypeID: sale.TypeID, Quantity: sale.Quantity, Gross: sale.Gross, Profit: sale.Profit, SoldAt: soldAt[sale.ID]}
	}
	return out, nil
}
