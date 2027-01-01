package app

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kmarket "github.com/kaije5/eve-discord/backend/internal/kernel/market"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

// Compile-time proof that market data's reads fit the port planning declared for the profit finder
// (L04, ADR 0047).
var (
	_ planapp.ProfitMarkets = profitMarkets{}
	_ profitHubs            = (*HubMarkets)(nil)
)

// profitHubs is the part of HubMarkets the finder's adapter needs.
type profitHubs interface {
	Ladders(ctx context.Context, pairs []HubPair) (map[HubPair]kmarket.DepthQuote, error)
	Baselines(ctx context.Context, pairs []HubPair, windowDays uint32) (map[HubPair]HubBaseline, error)
	Region(ctx context.Context, station uint64) (id.Region, bool, error)
	Hold(ctx context.Context, holder string, hubs []uint64, types []id.Type) (Held, error)
	Release(ctx context.Context, holder string) error
}

// profitMarkets gives the profit finder market data's batch ladders, baselines, regions and the
// planning:profit holder in planning's own shapes, so planning never imports market data. It holds
// no rule: the holder key check and the one-market-per-region rule live in HubMarkets.
type profitMarkets struct{ h profitHubs }

func hubPairs(in []planapp.HubPair) []HubPair {
	out := make([]HubPair, len(in))
	for i, p := range in {
		out[i] = HubPair{Station: p.Station, Type: p.Type}
	}
	return out
}

func (m profitMarkets) Ladders(ctx context.Context, pairs []planapp.HubPair) (map[planapp.HubPair]kmarket.DepthQuote, error) {
	got, err := m.h.Ladders(ctx, hubPairs(pairs))
	if err != nil {
		return nil, err
	}
	out := make(map[planapp.HubPair]kmarket.DepthQuote, len(got))
	for p, q := range got {
		out[planapp.HubPair{Station: p.Station, Type: p.Type}] = q
	}
	return out, nil
}

// Baselines answers Known only for a region with a volume-weighted average; a market with no
// history and a hub that is not an NPC station are both unknown, and neither is ever zero.
func (m profitMarkets) Baselines(ctx context.Context, pairs []planapp.HubPair, windowDays uint32) (map[planapp.HubPair]planapp.HubBaseline, error) {
	got, err := m.h.Baselines(ctx, hubPairs(pairs), windowDays)
	if err != nil {
		return nil, err
	}
	out := make(map[planapp.HubPair]planapp.HubBaseline, len(got))
	for p, b := range got {
		k := planapp.HubPair{Station: p.Station, Type: p.Type}
		if b.State == BaselineKnown {
			out[k] = planapp.HubBaseline{Known: true, Average: b.Baseline.Average}
		} else {
			out[k] = planapp.HubBaseline{}
		}
	}
	return out, nil
}

func (m profitMarkets) Regions(ctx context.Context, hubs []uint64) (map[uint64]id.Region, error) {
	out := make(map[uint64]id.Region, len(hubs))
	for _, hub := range hubs {
		region, found, err := m.h.Region(ctx, hub)
		if err != nil {
			return nil, err
		}
		if found {
			out[hub] = region
		}
	}
	return out, nil
}

func (m profitMarkets) Hold(ctx context.Context, holder string, hubs []uint64, types []id.Type) error {
	_, err := m.h.Hold(ctx, holder, hubs, types)
	return err
}

func (m profitMarkets) Release(ctx context.Context, holder string) error {
	return m.h.Release(ctx, holder)
}
