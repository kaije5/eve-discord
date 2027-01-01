package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// ladderReader is the one read of market data a quote book needs: the collected ask and bid
// ladder of a type at a hub station. HubPrices satisfies it.
type ladderReader interface {
	Ladder(ctx context.Context, station uint64, t id.Type) (market.DepthQuote, error)
}

// quoteBook reads ladders and unit volumes once per (hub, type) and prices units of a type at every
// hub of the settings. It is the memoizing reader the tree pricer and the profit finder share.
// It is for one call and one goroutine: it holds no lock and is dropped when the call ends.
type quoteBook struct {
	ctx     context.Context
	ladders ladderReader
	volumes Volumes // may be nil: hauling is then not counted
	hubs    []uint64
	rate    *int64
	quotes  map[[2]uint64]market.DepthQuote
	haul    map[id.Type]domain.Hauling
}

func newQuoteBook(ctx context.Context, ladders ladderReader, volumes Volumes, set HubSettings) *quoteBook {
	return &quoteBook{ctx: ctx, ladders: ladders, volumes: volumes, hubs: set.Hubs, rate: set.HaulingRate,
		quotes: map[[2]uint64]market.DepthQuote{}, haul: map[id.Type]domain.Hauling{}}
}

func (b *quoteBook) ladder(hub uint64, typ id.Type) (market.DepthQuote, error) {
	k := [2]uint64{hub, uint64(typ)}
	if q, ok := b.quotes[k]; ok {
		return q, nil
	}
	q, err := b.ladders.Ladder(b.ctx, hub, typ)
	if err != nil {
		return market.DepthQuote{}, treeFailure(err)
	}
	b.quotes[k] = q
	return q, nil
}

func (b *quoteBook) hauling(typ id.Type) (domain.Hauling, error) {
	if h, ok := b.haul[typ]; ok {
		return h, nil
	}
	h := domain.Hauling{}
	if b.rate != nil && b.volumes != nil {
		rate, err := money.NewPrice(*b.rate)
		if err == nil {
			h.Rate = money.Known(rate)
			micro, known, verr := b.volumes.Volume(b.ctx, typ)
			if verr != nil {
				return h, treeFailure(verr)
			}
			h.UnitVolumeMicro, h.VolumeKnown = micro, known
		}
	}
	b.haul[typ] = h
	return h, nil
}

// offers prices units of a type at every hub, in the order of the settings.
func (b *quoteBook) offers(typ id.Type, units uint64) ([]domain.HubOffer, error) {
	h, err := b.hauling(typ)
	if err != nil {
		return nil, err
	}
	out := make([]domain.HubOffer, 0, len(b.hubs))
	for _, hub := range b.hubs {
		q, err := b.ladder(hub, typ)
		if err != nil {
			return nil, err
		}
		out = append(out, domain.QuoteHub(hub, q, units, h))
	}
	return out, nil
}
