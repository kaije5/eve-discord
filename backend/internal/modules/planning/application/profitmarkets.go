package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// HubPair is one question of a batch read: an item at a hub station.
type HubPair struct {
	Station uint64
	Type    id.Type
}

// BaselineWindowDays is the window of the regional baseline the outlier flag compares against.
const BaselineWindowDays uint32 = 7

// HubBaseline is the regional volume-weighted average behind one hub pair. Known is false when the
// market has no usable history or the hub is not an NPC station; Average is then never read.
type HubBaseline struct {
	Known   bool
	Average money.Price
}

// ProfitMarkets is what the profit finder uses of market data (ADR 0047). Ladders and Baselines are
// reads of what was collected and start no collection. Hold makes the holds of a holder exactly the
// markets of its hubs and types, whole and repeatable; Release removes them. Regions names the
// region of each hub that is an NPC station, so the finder can count distinct region-item markets
// against its cap; a hub that is absent has no region and no price.
type ProfitMarkets interface {
	Ladders(ctx context.Context, pairs []HubPair) (map[HubPair]market.DepthQuote, error)
	Baselines(ctx context.Context, pairs []HubPair, windowDays uint32) (map[HubPair]HubBaseline, error)
	Regions(ctx context.Context, hubs []uint64) (map[uint64]id.Region, error)
	Hold(ctx context.Context, holder string, hubs []uint64, types []id.Type) error
	Release(ctx context.Context, holder string) error
}
