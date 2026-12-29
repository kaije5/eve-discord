package pgstore_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
)

const forge = id.Region(10_000_002)

// fakeDepth answers quotes from a table; an item with no entry is not collected.
type fakeDepth struct {
	mu     sync.Mutex
	quotes map[[2]uint64]market.DepthQuote
	calls  int
}

func (d *fakeDepth) set(location uint64, t uint32, q market.DepthQuote) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.quotes == nil {
		d.quotes = map[[2]uint64]market.DepthQuote{}
	}
	d.quotes[[2]uint64{location, uint64(t)}] = q
}

func (d *fakeDepth) Depth(_ context.Context, location uint64, t id.Type) (market.DepthQuote, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	if q, ok := d.quotes[[2]uint64{location, uint64(t)}]; ok {
		return q, nil
	}
	return market.NoPrices(market.NotCollected), nil
}

func (d *fakeDepth) count() int { d.mu.Lock(); defer d.mu.Unlock(); return d.calls }

// quote is a fresh quote with one ask and one bid level.
func quote(ask, bid int64, volume uint64) market.DepthQuote {
	return market.DepthQuote{State: market.Quoted, ObservedAt: ptr(at(-60_000)), Freshness: market.Freshness{Kind: market.Fresh},
		Asks: []market.DepthLevel{{Price: isk(ask), Volume: volume}}, Bids: []market.DepthLevel{{Price: isk(bid), Volume: volume}}}
}

type fakeAssets struct {
	mu     sync.Mutex
	latest map[uint64]clock.Millis
}

func (a *fakeAssets) set(ch uint64, when clock.Millis) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.latest == nil {
		a.latest = map[uint64]clock.Millis{}
	}
	a.latest[ch] = when
}

func (a *fakeAssets) Latest(_ context.Context, _ id.Workspace, ch id.Character) (clock.Millis, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	at, ok := a.latest[ch.Get()]
	return at, ok, nil
}

// fakeDemand records the holds of each prefix and can be made unavailable.
type fakeDemand struct {
	mu          sync.Mutex
	unavailable bool
	holds       map[string][]market.Hold
}

func (d *fakeDemand) ReplaceHolds(_ context.Context, prefix string, holds []market.Hold) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.unavailable {
		return nil, errors.New("demand unavailable")
	}
	if d.holds == nil {
		d.holds = map[string][]market.Hold{}
	}
	d.holds[prefix] = holds
	return nil, nil
}

func (d *fakeDemand) setUnavailable(v bool) { d.mu.Lock(); d.unavailable = v; d.mu.Unlock() }

func (d *fakeDemand) of(prefix string) ([]market.Hold, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h, ok := d.holds[prefix]
	return h, ok
}

// fakeCatalog knows Tritanium, Pyerite and the Jita station.
type fakeCatalog struct{}

func (fakeCatalog) ItemName(_ context.Context, t id.Type) (string, bool, error) {
	switch t {
	case 34:
		return "Tritanium", true, nil
	case 35:
		return "Pyerite", true, nil
	}
	return "", false, nil
}

func (fakeCatalog) Station(_ context.Context, s uint64) (string, id.Region, bool, error) {
	if s == jita {
		return "Jita IV - Moon 4", forge, true, nil
	}
	return "", 0, false, nil
}

// fakeStock answers availability from a table.
type fakeStock struct {
	mu    sync.Mutex
	table map[[3]uint64]uint64
	fail  error
}

func (s *fakeStock) set(ch, location uint64, t uint32, n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.table == nil {
		s.table = map[[3]uint64]uint64{}
	}
	s.table[[3]uint64{ch, location, uint64(t)}] = n
}

func (s *fakeStock) Available(_ context.Context, _ actor.Actor, g inventory.GroupKey) (inventory.Availability, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return inventory.Availability{}, s.fail
	}
	ch, ok := g.Source.Character()
	if !ok {
		return inventory.Availability{}, errors.New("not a character source")
	}
	n := s.table[[3]uint64{ch.Get(), g.LocationID, uint64(g.TypeID)}]
	return inventory.Availability{Eligible: n, Available: n}, nil
}

// world is the console on a real store with controlled fakes for what it consumes.
type world struct {
	*rig
	clk       *clock.Manual
	depth     *fakeDepth
	assets    *fakeAssets
	demand    *fakeDemand
	stock     *fakeStock
	publisher *application.DemandPublisher
	service   *application.Service
}

func newWorld(t *testing.T) *world {
	t.Helper()
	r := setup(t)
	w := &world{rig: r, clk: clock.NewManual(now), depth: &fakeDepth{}, assets: &fakeAssets{}, demand: &fakeDemand{}, stock: &fakeStock{}}
	w.publisher = application.NewDemandPublisher(r.store, w.demand, fakeCatalog{}, w.clk)
	w.service = application.NewService(application.Deps{Store: r.store, Clock: w.clk, Depth: w.depth, Catalog: fakeCatalog{},
		Assets: w.assets, Stock: w.stock, Publisher: w.publisher,
		Options: application.Options{Enabled: true, ImportsEnabled: true, RemindersEnabled: true}})
	return w
}

func actorOf(raw string) actor.Actor { return authority.Mint(workspace(raw)) }

func (w *world) overview() application.Overview {
	w.t.Helper()
	o, err := w.service.Overview(context.Background(), actorOf(wsA))
	if err != nil {
		w.t.Fatal(err)
	}
	return o
}

func (w *world) find(oid string) application.ObligationView {
	w.t.Helper()
	for _, o := range w.overview().Obligations {
		if o.ID == oid {
			return o
		}
	}
	w.t.Fatalf("obligation %s not in the overview", oid)
	return application.ObligationView{}
}

func (w *world) add(r application.ManualRequest) application.ObligationView {
	w.t.Helper()
	v, err := w.service.AddManual(context.Background(), actorOf(wsA), r)
	if err != nil {
		w.t.Fatal(err)
	}
	return v
}
