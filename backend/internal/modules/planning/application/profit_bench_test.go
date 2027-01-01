package application_test

import (
	"math/rand"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// ListTarget is the design's target: a p95 under one second for a fixture of 100 products and 3
// hubs (design 4.10). The benchmark measures the use case, its arithmetic and its port calls, over
// in-memory ports; the cost of the real adapters is measured where they live (market data: T4).
const listTarget = time.Second

// busyWorld is a pilot with 100 blueprints over a pool of 250 shared materials (real recipes have
// 5.5 distinct materials on average and share a mineral and component base: the T4 figures), three
// hubs and a book at each. regions says how many of the three hubs are in different regions.
func busyWorld(tb testing.TB, regions int) *world {
	tb.Helper()
	w := newWorld(tb)
	hubs := []uint64{jita, dodixi, amarr}
	w.markets.regions[dodixi], w.markets.regions[amarr] = regionJita, regionJita
	if regions == 3 {
		w.markets.regions[dodixi], w.markets.regions[amarr] = 10000032, 10000043
	}
	w.settings(func(s *application.ProfitSettings) { s.Hubs = hubs; s.ValuationHub = jita })
	rng := rand.New(rand.NewSource(47))
	const pool = 250
	for m := 0; m < pool; m++ {
		for _, h := range hubs {
			w.markets.set(h, id.Type(1_000+m), freshQuote(
				[]market.DepthLevel{lv(int64(100+m)*100, 500), lv(int64(110+m)*100, 5_000), lv(int64(130+m)*100, 50_000)},
				[]market.DepthLevel{lv(int64(90+m)*100, 800), lv(int64(80+m)*100, 8_000)}))
		}
		w.atHome(id.Type(1_000+m), uint64(rng.Intn(400)))
	}
	for i := 0; i < 100; i++ {
		var ms []domain.Material
		for len(ms) < 5+rng.Intn(5) {
			mt := id.Type(1_000 + rng.Intn(pool))
			if !slices.ContainsFunc(ms, func(x domain.Material) bool { return x.TypeID == mt }) {
				ms = append(ms, mat(mt, uint64(1+rng.Intn(500))))
			}
		}
		p := id.Type(50_000 + i)
		w.owned(p, id.Type(60_000+i), 1+uint64(rng.Intn(3)), ms...)
		for _, h := range hubs {
			w.markets.set(h, p, freshQuote(
				[]market.DepthLevel{lv(int64(900+i)*1000, 100)},
				[]market.DepthLevel{lv(int64(800+i)*1000, 300), lv(int64(700+i)*1000, 3_000), lv(int64(600+i)*1000, 30_000)}))
		}
	}
	return w
}

func BenchmarkProfitList100ProductsThreeHubs(b *testing.B) {
	w := busyWorld(b, 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := w.profit.List(bg, w.a, application.ProfitView{}); err != nil {
			b.Fatal(err)
		}
	}
}

// The p95 of the list stays under the design's target. The test states what it measured so the
// number can be copied into the design; it sleeps for nothing and uses no wall-clock in the list.
func TestTheListP95StaysUnderTheTarget(t *testing.T) {
	for name, regions := range map[string]int{"three hubs in one region": 1, "three hubs in three regions": 3} {
		t.Run(name, func(t *testing.T) {
			w := busyWorld(t, regions)
			const runs = 100
			var d []time.Duration
			var evaluated int
			for i := 0; i < runs; i++ {
				start := time.Now()
				l, err := w.profit.List(bg, w.a, application.ProfitView{})
				d = append(d, time.Since(start))
				if err != nil {
					t.Fatal(err)
				}
				evaluated = 0
				for _, r := range slices.Concat(l.Ranked, l.Unranked) {
					if r.Group != domain.GroupNotEvaluated {
						evaluated++
					}
				}
				if i == 0 && len(l.Ranked)+len(l.Unranked) != 100 {
					t.Fatalf("the fixture has 100 products, the list has %d", len(l.Ranked)+len(l.Unranked))
				}
			}
			sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
			p50, p95, worst := d[runs/2], d[runs*95/100], d[runs-1]
			t.Logf("%s: %d of 100 products evaluated; p50 %v p95 %v max %v over %d runs", name, evaluated, p50, p95, worst, runs)
			if p95 >= listTarget {
				t.Fatalf("p95 %v misses the target %v", p95, listTarget)
			}
		})
	}
}
