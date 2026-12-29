package application

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
)

// MaxHolds is how many markets one workspace may hold; more are simply not appraised.
const MaxHolds = 100

// demandWrite serializes reads and publications with erasure in this process. A repair that
// started before an account deletion must not recreate holds after the eraser released them.
var demandWrite sync.Mutex

// HoldPrefix is the prefix of every holder name of a workspace.
func HoldPrefix(ws id.Workspace) string { return "contracts:" + ws.String() + ":" }

// DemandPublisher declares the markets open item exchanges need, so market data collects them
// (ADR 0021). Holders are named contracts:<workspace>:<region>:<type>; the whole set of a
// workspace is replaced in one call, so a refresh after any change is idempotent.
type DemandPublisher struct {
	store   Store
	demand  Demand
	catalog Catalog
	clk     clock.Clock
}

// NewDemandPublisher returns the publisher.
func NewDemandPublisher(store Store, demand Demand, catalog Catalog, clk clock.Clock) *DemandPublisher {
	return &DemandPublisher{store: store, demand: demand, catalog: catalog, clk: clk}
}

// Refresh makes the holds of ws exactly the markets of its open item exchanges.
func (p *DemandPublisher) Refresh(ctx context.Context, ws id.Workspace) error {
	demandWrite.Lock()
	defer demandWrite.Unlock()
	now := p.clk.Now()
	obligations, err := p.store.List(ctx, ws)
	if err != nil {
		return err
	}
	regions := map[uint64]*id.Region{}
	wanted := map[market.Market]struct{}{}
	for _, o := range obligations {
		if !domain.PhaseOf(o.Status, o.DeadlineAt, now).Live() || o.ItemsState != domain.ItemsKnown || o.StartLocationID == nil {
			continue
		}
		start := *o.StartLocationID
		region, seen := regions[start]
		if !seen {
			_, r, found, err := p.catalog.Station(ctx, start)
			if err != nil {
				return err
			}
			if found {
				region = &r
			}
			regions[start] = region
		}
		if region == nil {
			continue
		}
		for _, it := range o.Items {
			if it.Kind == domain.Stack {
				wanted[market.Market{Region: *region, Type: it.Type}] = struct{}{}
			}
		}
	}
	markets := make([]market.Market, 0, len(wanted))
	for m := range wanted {
		markets = append(markets, m)
	}
	sort.Slice(markets, func(i, j int) bool {
		if markets[i].Region != markets[j].Region {
			return markets[i].Region < markets[j].Region
		}
		return markets[i].Type < markets[j].Type
	})
	if len(markets) > MaxHolds {
		markets = markets[:MaxHolds]
	}
	base := HoldPrefix(ws)
	holds := make([]market.Hold, 0, len(markets))
	for _, m := range markets {
		holds = append(holds, market.Hold{Holder: fmt.Sprintf("%s%d:%d", base, uint32(m.Region), uint32(m.Type)), Market: m})
	}
	_, err = p.demand.ReplaceHolds(ctx, base, holds)
	return err
}

// RepairAll rebuilds demand after failed publications and clock-driven expiry. It tries every
// workspace and returns the last failure.
func (p *DemandPublisher) RepairAll(ctx context.Context) error {
	all, err := p.store.WorkspaceIDs(ctx)
	if err != nil {
		return err
	}
	var last error
	for _, ws := range all {
		if err := p.Refresh(ctx, ws); err != nil {
			last = err
		}
	}
	return last
}

// ReleaseAll releases every hold of ws.
func (p *DemandPublisher) ReleaseAll(ctx context.Context, ws id.Workspace) error {
	demandWrite.Lock()
	defer demandWrite.Unlock()
	_, err := p.demand.ReplaceHolds(ctx, HoldPrefix(ws), nil)
	return err
}
