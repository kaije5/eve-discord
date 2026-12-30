package monitoring

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
)

// SnapshotState is when a market's current snapshot was observed and last confirmed.
type SnapshotState struct{ ObservedAt, FetchedAt clock.Millis }

// DemandedMarket is a market somebody holds demand for, with the state of its collected inputs.
// Identifiers of holders never appear: only aggregate facts about the market.
type DemandedMarket struct {
	Market      market.Market
	DemandSince clock.Millis
	// Snapshot is nil while no snapshot has been stored.
	Snapshot *SnapshotState
	// Baselines maps a window in days to the revision (computed_at) of its stored baseline.
	Baselines map[uint32]clock.Millis
}

// HolderCount is how many holders of one prefix hold a market.
type HolderCount struct {
	Market market.Market
	Count  uint64
}

// MarketInputs reads the demanded markets and their input state. Market data implements it; the
// evaluation stage's evidence reads it without depending on the module.
type MarketInputs interface {
	Demanded(ctx context.Context) ([]DemandedMarket, error)
}

// DemandAudit counts the holds a holder prefix has per market, so the evaluation stage can tell
// an active alert that lost its demand.
type DemandAudit interface {
	HolderCounts(ctx context.Context, prefix string) ([]HolderCount, error)
}
