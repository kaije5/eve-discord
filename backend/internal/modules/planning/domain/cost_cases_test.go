package domain_test

import (
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// ---- contracts/cases/planning-tree/cost.json -------------------------------------------------------

type figureJSON struct {
	State    string   `json:"state"`
	Total    int64    `json:"total"`
	Unpriced uint64   `json:"unpriced"`
	Fresh    bool     `json:"fresh"`
	Reasons  []string `json:"reasons"`
}

type quoteJSON struct {
	State     string      `json:"state"`
	Freshness string      `json:"freshness"`
	Asks      [][2]uint64 `json:"asks"`
	Bids      [][2]uint64 `json:"bids"`
	Truncated bool        `json:"truncated"`
}

type haulJSON struct {
	UnitVolumeMicro uint64 `json:"unit_volume_micro"`
	VolumeKnown     bool   `json:"volume_known"`
	Rate            *int64 `json:"rate"`
}

type costFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Ladder     []struct {
		Name     string     `json:"name"`
		Quote    quoteJSON  `json:"quote"`
		Units    uint64     `json:"units"`
		Expected figureJSON `json:"expected"`
	} `json:"ladder"`
	Hauling []struct {
		Name            string `json:"name"`
		UnitVolumeMicro uint64 `json:"unit_volume_micro"`
		VolumeKnown     bool   `json:"volume_known"`
		Rate            *int64 `json:"rate"`
		Units           uint64 `json:"units"`
		Expected        struct {
			Counted bool  `json:"counted"`
			Total   int64 `json:"total"`
			Error   bool  `json:"error"`
		} `json:"expected"`
	} `json:"hauling"`
	ValueStock []struct {
		Name     string     `json:"name"`
		Quote    quoteJSON  `json:"quote"`
		Units    uint64     `json:"units"`
		Expected figureJSON `json:"expected"`
	} `json:"value_stock"`
	HubOffer []struct {
		Name     string    `json:"name"`
		Quote    quoteJSON `json:"quote"`
		Units    uint64    `json:"units"`
		Haul     haulJSON  `json:"haul"`
		Expected struct {
			Figure         figureJSON `json:"figure"`
			UnitsOffered   uint64     `json:"units_offered"`
			HaulingCounted bool       `json:"hauling_counted"`
		} `json:"expected"`
	} `json:"hub_offer"`
	Sum []struct {
		Name     string       `json:"name"`
		Parts    []figureJSON `json:"parts"`
		Expected figureJSON   `json:"expected"`
	} `json:"sum"`
	Compare []struct {
		Name  string     `json:"name"`
		Build figureJSON `json:"build"`
		Hubs  []struct {
			Hub uint64     `json:"hub"`
			Buy figureJSON `json:"buy"`
		} `json:"hubs"`
		Expected struct {
			Mark   string `json:"mark"`
			Hub    uint64 `json:"hub"`
			Blocks []struct {
				Side string `json:"side"`
				Hub  uint64 `json:"hub"`
				Why  string `json:"why"`
			} `json:"blocks"`
		} `json:"expected"`
	} `json:"compare"`
}

func loadCost(t *testing.T) costFile {
	t.Helper()
	var f costFile
	cases.Load(t, "cases/planning-tree/cost.json", &f)
	if f.Capability != "planning.tree.cost" || f.Version != 1 {
		t.Fatalf("unexpected case file %s v%d", f.Capability, f.Version)
	}
	return f
}

// failer is what the helpers need of a test: *testing.T and *rapid.T both fit.
type failer interface {
	Helper()
	Fatalf(format string, args ...any)
}

func price(t failer, h int64) money.Price {
	t.Helper()
	p, err := money.NewPrice(h)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return p
}

func reasons(rs []string) []domain.Reason {
	var out []domain.Reason
	for _, r := range rs {
		out = append(out, domain.Reason(r))
	}
	return out
}

func figure(t testing.TB, f figureJSON) domain.Figure {
	t.Helper()
	switch f.State {
	case "complete":
		return domain.CompleteFigure(price(t, f.Total), f.Fresh, reasons(f.Reasons)...)
	case "partial":
		return domain.PartialFigure(price(t, f.Total), f.Unpriced, f.Fresh, reasons(f.Reasons)...)
	case "unknown":
		return domain.UnknownFigure(reasons(f.Reasons)...)
	}
	t.Fatalf("figure state %q", f.State)
	return domain.Figure{}
}

func levels(t testing.TB, in [][2]uint64) []market.DepthLevel {
	var out []market.DepthLevel
	for _, l := range in {
		out = append(out, market.DepthLevel{Price: price(t, int64(l[0])), Volume: l[1]})
	}
	return out
}

func quote(t testing.TB, q quoteJSON) market.DepthQuote {
	states := map[string]market.DepthState{"quoted": market.Quoted, "not_collected": market.NotCollected, "unknown_location": market.UnknownLocation}
	kinds := map[string]market.FreshnessKind{"fresh": market.Fresh, "stale": market.Stale, "unavailable": market.Unavailable}
	out := market.DepthQuote{State: states[q.State], Freshness: market.Freshness{Kind: kinds[q.Freshness]},
		Asks: levels(t, q.Asks), Bids: levels(t, q.Bids), AsksTruncated: q.Truncated}
	if out.State == 0 || out.Freshness.Kind == 0 {
		t.Fatalf("quote %+v", q)
	}
	return out
}

func haul(t testing.TB, h haulJSON) domain.Hauling {
	out := domain.Hauling{UnitVolumeMicro: h.UnitVolumeMicro, VolumeKnown: h.VolumeKnown}
	if h.Rate != nil {
		out.Rate = money.Known(price(t, *h.Rate))
	}
	return out
}

func wantFigure(t *testing.T, got domain.Figure, want figureJSON) {
	t.Helper()
	if got.State().String() != want.State {
		t.Fatalf("state %s, want %s (%+v)", got.State(), want.State, got)
	}
	total, ok := got.Priced()
	switch want.State {
	case "unknown":
		if ok {
			t.Errorf("an unknown figure shows a total %s", total)
		}
		if _, ok := got.Total(); ok {
			t.Error("an unknown figure has a complete total")
		}
	case "partial":
		if _, ok := got.Total(); ok {
			t.Error("a partial figure has a complete total")
		}
		fallthrough
	default:
		if !ok || total.Hundredths() != want.Total {
			t.Errorf("total %v (%v), want %d", total, ok, want.Total)
		}
	}
	if want.State == "complete" {
		if c, ok := got.Total(); !ok || c.Hundredths() != want.Total {
			t.Errorf("complete total %v (%v), want %d", c, ok, want.Total)
		}
	}
	if got.Unpriced() != want.Unpriced || got.Fresh() != want.Fresh {
		t.Errorf("unpriced %d fresh %v, want %d %v", got.Unpriced(), got.Fresh(), want.Unpriced, want.Fresh)
	}
	gr := got.Reasons()
	if len(gr) != len(want.Reasons) {
		t.Fatalf("reasons %v, want %v", gr, want.Reasons)
	}
	for i := range gr {
		if string(gr[i]) != want.Reasons[i] {
			t.Errorf("reasons %v, want %v", gr, want.Reasons)
		}
	}
}

func TestLadderWalkCases(t *testing.T) {
	for _, c := range loadCost(t).Ladder {
		t.Run(c.Name, func(t *testing.T) {
			wantFigure(t, domain.PriceAsks(quote(t, c.Quote), c.Units), c.Expected)
		})
	}
}

func TestHaulingCases(t *testing.T) {
	for _, c := range loadCost(t).Hauling {
		t.Run(c.Name, func(t *testing.T) {
			total, counted, err := haul(t, haulJSON{c.UnitVolumeMicro, c.VolumeKnown, c.Rate}).Cost(c.Units)
			if c.Expected.Error {
				if !errors.Is(err, domain.ErrTooLarge) {
					t.Fatalf("got %v, want too large", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if counted != c.Expected.Counted || total.Hundredths() != c.Expected.Total {
				t.Fatalf("counted %v total %s, want %v %d", counted, total, c.Expected.Counted, c.Expected.Total)
			}
		})
	}
}

func TestStockValueCases(t *testing.T) {
	for _, c := range loadCost(t).ValueStock {
		t.Run(c.Name, func(t *testing.T) {
			wantFigure(t, domain.ValueStock(c.Units, quote(t, c.Quote)), c.Expected)
		})
	}
}

func TestHubOfferCases(t *testing.T) {
	for _, c := range loadCost(t).HubOffer {
		t.Run(c.Name, func(t *testing.T) {
			got := domain.QuoteHub(60003760, quote(t, c.Quote), c.Units, haul(t, c.Haul))
			wantFigure(t, got.Buy, c.Expected.Figure)
			if got.Hub != 60003760 || got.UnitsOffered != c.Expected.UnitsOffered || got.HaulingCounted != c.Expected.HaulingCounted {
				t.Errorf("hub %d offered %d hauling counted %v, want 60003760 %d %v", got.Hub, got.UnitsOffered, got.HaulingCounted,
					c.Expected.UnitsOffered, c.Expected.HaulingCounted)
			}
		})
	}
}

func TestSumCases(t *testing.T) {
	for _, c := range loadCost(t).Sum {
		t.Run(c.Name, func(t *testing.T) {
			var parts []domain.Figure
			for _, p := range c.Parts {
				parts = append(parts, figure(t, p))
			}
			wantFigure(t, domain.Sum(parts...), c.Expected)
		})
	}
}

func TestCheaperMarkerCases(t *testing.T) {
	for _, c := range loadCost(t).Compare {
		t.Run(c.Name, func(t *testing.T) {
			var hubs []domain.HubOffer
			for _, h := range c.Hubs {
				hubs = append(hubs, domain.HubOffer{Hub: h.Hub, Buy: figure(t, h.Buy)})
			}
			got := domain.Compare(figure(t, c.Build), hubs)
			if string(got.Mark) != c.Expected.Mark || got.Hub != c.Expected.Hub {
				t.Errorf("mark %q at %d, want %q at %d", got.Mark, got.Hub, c.Expected.Mark, c.Expected.Hub)
			}
			if len(got.Blocks) != len(c.Expected.Blocks) {
				t.Fatalf("blocks %+v, want %+v", got.Blocks, c.Expected.Blocks)
			}
			for i, w := range c.Expected.Blocks {
				if b := got.Blocks[i]; string(b.Side) != w.Side || b.Hub != w.Hub || string(b.Why) != w.Why {
					t.Errorf("block %d: %+v, want %+v", i, b, w)
				}
			}
		})
	}
}
