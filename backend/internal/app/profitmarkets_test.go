package app

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kmarket "github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

type fakeProfitHubs struct {
	ladders   map[HubPair]kmarket.DepthQuote
	baselines map[HubPair]HubBaseline
	regions   map[uint64]id.Region
	held      Held
	holdErr   error
	gotHolder string
	gotHubs   []uint64
	released  string
	window    uint32
}

func (f *fakeProfitHubs) Ladders(_ context.Context, pairs []HubPair) (map[HubPair]kmarket.DepthQuote, error) {
	out := map[HubPair]kmarket.DepthQuote{}
	for _, p := range pairs {
		out[p] = f.ladders[p]
	}
	return out, nil
}

func (f *fakeProfitHubs) Baselines(_ context.Context, pairs []HubPair, days uint32) (map[HubPair]HubBaseline, error) {
	f.window = days
	out := map[HubPair]HubBaseline{}
	for _, p := range pairs {
		out[p] = f.baselines[p]
	}
	return out, nil
}

func (f *fakeProfitHubs) Region(_ context.Context, station uint64) (id.Region, bool, error) {
	r, ok := f.regions[station]
	return r, ok, nil
}

func (f *fakeProfitHubs) Hold(_ context.Context, holder string, hubs []uint64, _ []id.Type) (Held, error) {
	f.gotHolder, f.gotHubs = holder, hubs
	return f.held, f.holdErr
}

func (f *fakeProfitHubs) Release(_ context.Context, holder string) error {
	f.released = holder
	return nil
}

var _ planapp.ProfitMarkets = profitMarkets{}

func TestProfitMarketsMapsPairsAndQuotesBothWays(t *testing.T) {
	quote := kmarket.DepthQuote{State: kmarket.Quoted}
	f := &fakeProfitHubs{ladders: map[HubPair]kmarket.DepthQuote{{Station: 60003760, Type: 34}: quote}}
	got, err := profitMarkets{f}.Ladders(context.Background(), []planapp.HubPair{{Station: 60003760, Type: 34}, {Station: 60003760, Type: 35}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[planapp.HubPair{Station: 60003760, Type: 34}].State != kmarket.Quoted {
		t.Fatalf("ladders: %+v", got)
	}
}

func TestProfitMarketsBaselineIsKnownOnlyWhenTheRegionHasHistory(t *testing.T) {
	avg, _ := money.NewPrice(5_00)
	k := HubPair{Station: 1, Type: 34}
	f := &fakeProfitHubs{baselines: map[HubPair]HubBaseline{
		k:                      {State: BaselineKnown, Baseline: kmarket.Baseline{Average: avg}},
		{Station: 2, Type: 34}: {State: BaselineNoHistory},
		{Station: 3, Type: 34}: {State: BaselineUnknownLocation},
	}}
	got, err := profitMarkets{f}.Baselines(context.Background(),
		[]planapp.HubPair{{Station: 1, Type: 34}, {Station: 2, Type: 34}, {Station: 3, Type: 34}}, planapp.BaselineWindowDays)
	if err != nil {
		t.Fatal(err)
	}
	if b := got[planapp.HubPair{Station: 1, Type: 34}]; !b.Known || b.Average != avg {
		t.Errorf("known baseline: %+v", b)
	}
	for _, st := range []uint64{2, 3} {
		if b := got[planapp.HubPair{Station: st, Type: 34}]; b.Known || b.Average.Hundredths() != 0 {
			t.Errorf("station %d has no baseline and it is never zero-as-known: %+v", st, b)
		}
	}
	if f.window != planapp.BaselineWindowDays {
		t.Errorf("window %d", f.window)
	}
}

func TestProfitMarketsRegionsNameOnlyNPCStations(t *testing.T) {
	f := &fakeProfitHubs{regions: map[uint64]id.Region{60003760: 10000002}}
	got, err := profitMarkets{f}.Regions(context.Background(), []uint64{60003760, 1_000_000_000_001})
	if err != nil || len(got) != 1 || got[60003760] != 10000002 {
		t.Fatalf("regions: %v %v", got, err)
	}
}

func TestProfitMarketsHoldAndReleaseUseTheProfitHolderOnly(t *testing.T) {
	f := &fakeProfitHubs{}
	m := profitMarkets{f}
	holder := "planning:profit:0123456789abcdef0123456789abcdef"
	if err := m.Hold(context.Background(), holder, []uint64{60003760}, []id.Type{34}); err != nil || f.gotHolder != holder {
		t.Fatalf("hold: %v %q", err, f.gotHolder)
	}
	if err := m.Release(context.Background(), holder); err != nil || f.released != holder {
		t.Fatalf("release: %v %q", err, f.released)
	}
	f.holdErr = errors.New("market data is down")
	if err := m.Hold(context.Background(), holder, nil, nil); err == nil {
		t.Fatal("a failed hold is an error")
	}
}
