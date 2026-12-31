package domain_test

import (
	"testing"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// ---- contracts/cases/planning-rules ------------------------------------------------------------

type lineJSON struct {
	LineNo         uint32 `json:"line_no"`
	TypeID         uint32 `json:"type_id"`
	Quantity       uint64 `json:"quantity"`
	Policy         string `json:"policy"`
	Received       uint64 `json:"received"`
	ReservedByPlan uint64 `json:"reserved_by_plan"`
	Blocked        bool   `json:"blocked"`
}

type wantJSON struct {
	LineNo          uint32 `json:"line_no"`
	NeededNow       uint64 `json:"needed_now"`
	ExpectedLocally uint64 `json:"expected_locally"`
	StillToBuy      uint64 `json:"still_to_buy"`
	ToBuild         uint64 `json:"to_build"`
	DueAt           *int64 `json:"due_at"`
}

type stockJSON struct {
	LocationID uint64 `json:"location_id"`
	TypeID     uint32 `json:"type_id"`
	Available  uint64 `json:"available"`
}

type forecastJSON struct {
	TypeID uint32 `json:"type_id"`
	Amount uint64 `json:"amount"`
	Until  *int64 `json:"until"`
}

type rulesFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Partition  []struct {
		Name     string         `json:"name"`
		Stock    []stockJSON    `json:"stock"`
		Forecast []forecastJSON `json:"forecast"`
		Goals    []struct {
			ID         string     `json:"id"`
			LocationID uint64     `json:"location_id"`
			Consumed   bool       `json:"consumed"`
			Lines      []lineJSON `json:"lines"`
			Expected   []wantJSON `json:"expected"`
		} `json:"goals"`
		StockAfter    []stockJSON `json:"stock_after"`
		ForecastAfter []struct {
			TypeID uint32 `json:"type_id"`
			Amount uint64 `json:"amount"`
		} `json:"forecast_after"`
	} `json:"partition"`
	CreatesCycle []struct {
		Name  string `json:"name"`
		Edges []struct {
			Product uint32   `json:"product"`
			Inputs  []uint32 `json:"inputs"`
		} `json:"edges"`
		Start    uint32 `json:"start"`
		Expected bool   `json:"expected"`
	} `json:"creates_cycle"`
	ExportLimit []struct {
		Name      string  `json:"name"`
		Delivered *uint64 `json:"delivered"`
		Units     uint64  `json:"units"`
		Exported  uint64  `json:"exported"`
		Expected  uint64  `json:"expected"`
	} `json:"export_limit"`
}

func loadRules(t *testing.T) rulesFile {
	t.Helper()
	var f rulesFile
	cases.Load(t, "cases/planning-rules/rules.json", &f)
	if f.Capability != "planning.rules" || f.Version != 1 {
		t.Fatalf("unexpected case file %s v%d", f.Capability, f.Version)
	}
	return f
}

// The cases use one character; the stock pool is keyed by location and type.
var character = inventory.CharacterSource(id.NewCharacter(1))

func key(location uint64, t uint32) inventory.GroupKey {
	return inventory.GroupKey{Source: character, LocationID: location, TypeID: id.Type(t)}
}

func millis(v *int64) *clock.Millis {
	if v == nil {
		return nil
	}
	m := clock.Millis(*v)
	return &m
}

func policy(t *testing.T, s string) domain.Policy {
	t.Helper()
	p, ok := domain.ParsePolicy(s)
	if !ok {
		t.Fatalf("policy %q", s)
	}
	return p
}

func TestPartitionCases(t *testing.T) {
	for _, c := range loadRules(t).Partition {
		t.Run(c.Name, func(t *testing.T) {
			pools := domain.NewPools()
			for _, s := range c.Stock {
				pools.Stock[key(s.LocationID, s.TypeID)] = s.Available
			}
			for _, f := range c.Forecast {
				pools.Forecast[id.Type(f.TypeID)] = &domain.Forecast{Amount: f.Amount, Until: millis(f.Until)}
			}
			for _, g := range c.Goals {
				in := domain.GoalInput{ID: g.ID, Source: character, LocationID: g.LocationID, Consumed: g.Consumed}
				for _, l := range g.Lines {
					in.Lines = append(in.Lines, domain.LineInput{LineNo: l.LineNo, TypeID: id.Type(l.TypeID), Quantity: l.Quantity,
						Policy: policy(t, l.Policy), Received: l.Received, ReservedByPlan: l.ReservedByPlan, Blocked: l.Blocked})
				}
				got := domain.Partition(pools, in)
				if len(got) != len(g.Expected) {
					t.Fatalf("goal %s: %d positions, want %d", g.ID, len(got), len(g.Expected))
				}
				for i, w := range g.Expected {
					p := got[i]
					if p.LineNo != w.LineNo || p.NeededNow != w.NeededNow || p.ExpectedLocally != w.ExpectedLocally || p.StillToBuy != w.StillToBuy || p.ToBuild != w.ToBuild {
						t.Errorf("goal %s line %d: got %+v, want %+v", g.ID, w.LineNo, p, w)
					}
					if (p.DueAt == nil) != (w.DueAt == nil) || (p.DueAt != nil && int64(*p.DueAt) != *w.DueAt) {
						t.Errorf("goal %s line %d: due %v, want %v", g.ID, w.LineNo, p.DueAt, w.DueAt)
					}
				}
			}
			for _, s := range c.StockAfter {
				if got := pools.Stock[key(s.LocationID, s.TypeID)]; got != s.Available {
					t.Errorf("stock after: %d of type %d at %d, want %d", got, s.TypeID, s.LocationID, s.Available)
				}
			}
			for _, f := range c.ForecastAfter {
				if got := pools.Forecast[id.Type(f.TypeID)].Amount; got != f.Amount {
					t.Errorf("forecast after: %d of type %d, want %d", got, f.TypeID, f.Amount)
				}
			}
		})
	}
}

func TestCreatesCycleCases(t *testing.T) {
	for _, c := range loadRules(t).CreatesCycle {
		t.Run(c.Name, func(t *testing.T) {
			edges := map[id.Type][]id.Type{}
			for _, e := range c.Edges {
				for _, in := range e.Inputs {
					edges[id.Type(e.Product)] = append(edges[id.Type(e.Product)], id.Type(in))
				}
			}
			if got := domain.CreatesCycle(edges, id.Type(c.Start)); got != c.Expected {
				t.Fatalf("got %v, want %v", got, c.Expected)
			}
		})
	}
}

func TestExportLimitCases(t *testing.T) {
	for _, c := range loadRules(t).ExportLimit {
		t.Run(c.Name, func(t *testing.T) {
			if got := domain.ExportLimit(c.Delivered, c.Units, c.Exported); got != c.Expected {
				t.Fatalf("got %d, want %d", got, c.Expected)
			}
		})
	}
}

// ---- properties ----------------------------------------------------------------------------------

func TestTheThreeAmountsAlwaysAddUpToTheNeed(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		need := rapid.Uint64Range(1, 10_000).Draw(t, "need")
		stock := rapid.Uint64Range(0, 10_000).Draw(t, "stock")
		forecast := rapid.Uint64Range(0, 10_000).Draw(t, "forecast")
		pol := domain.Buy
		if rapid.Bool().Draw(t, "wait") {
			pol = domain.Wait
		}
		pools := domain.NewPools()
		pools.Stock[key(7, 10)] = stock
		pools.Forecast[10] = &domain.Forecast{Amount: forecast}
		out := domain.Partition(pools, domain.GoalInput{ID: "g", Source: character, LocationID: 7, Lines: []domain.LineInput{{
			LineNo: 1, TypeID: 10, Quantity: need, Policy: pol,
			Received:       rapid.Uint64Range(0, 10_000).Draw(t, "received"),
			ReservedByPlan: rapid.Uint64Range(0, 10_000).Draw(t, "reserved"),
			Blocked:        rapid.Bool().Draw(t, "blocked")}}})
		p := out[0]
		if p.NeededNow+p.ExpectedLocally+p.StillToBuy != need {
			t.Fatalf("%+v does not add up to %d", p, need)
		}
		if pools.Stock[key(7, 10)] > stock || pools.Forecast[10].Amount > forecast {
			t.Fatalf("a pool grew: stock %d, forecast %d", pools.Stock[key(7, 10)], pools.Forecast[10].Amount)
		}
	})
}

// However many goals compete, they never take more from a pool than it held.
func TestCompetingGoalsNeverTakeMoreThanThePoolHeld(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		stock := rapid.Uint64Range(0, 500).Draw(t, "stock")
		forecast := rapid.Uint64Range(0, 500).Draw(t, "forecast")
		pools := domain.NewPools()
		pools.Stock[key(7, 10)] = stock
		pools.Forecast[10] = &domain.Forecast{Amount: forecast}
		var fromStock, fromForecast uint64
		for i := 0; i < rapid.IntRange(1, 5).Draw(t, "goals"); i++ {
			need := rapid.Uint64Range(1, 300).Draw(t, "need")
			out := domain.Partition(pools, domain.GoalInput{ID: "g", Source: character, LocationID: 7,
				Lines: []domain.LineInput{{LineNo: 1, TypeID: 10, Quantity: need, Policy: domain.Wait}}})
			fromStock += out[0].NeededNow
			fromForecast += out[0].ExpectedLocally
		}
		if fromStock > stock || fromForecast > forecast {
			t.Fatalf("took %d of %d stock and %d of %d forecast", fromStock, stock, fromForecast, forecast)
		}
	})
}

func TestParsePolicyKnowsExactlyTheThreeWireNames(t *testing.T) {
	for s, want := range map[string]domain.Policy{"wait": domain.Wait, "buy": domain.Buy, "build": domain.Build} {
		if got, ok := domain.ParsePolicy(s); !ok || got != want {
			t.Errorf("ParsePolicy(%q) = %q, %v", s, got, ok)
		}
	}
	for _, s := range []string{"", "Build", "sell", "build ", "wait,buy"} {
		if got, ok := domain.ParsePolicy(s); ok {
			t.Errorf("ParsePolicy(%q) accepted as %q", s, got)
		}
	}
}

// The four amounts add up to the need for every policy, and only a build line has a ToBuild.
func TestTheFourAmountsAlwaysAddUpToTheNeedForEveryPolicy(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		need := rapid.Uint64Range(1, 10_000).Draw(t, "need")
		stock := rapid.Uint64Range(0, 10_000).Draw(t, "stock")
		pol := rapid.SampledFrom([]domain.Policy{domain.Wait, domain.Buy, domain.Build}).Draw(t, "policy")
		pools := domain.NewPools()
		pools.Stock[key(7, 10)] = stock
		pools.Forecast[10] = &domain.Forecast{Amount: rapid.Uint64Range(0, 10_000).Draw(t, "forecast")}
		p := domain.Partition(pools, domain.GoalInput{ID: "g", Source: character, LocationID: 7, Lines: []domain.LineInput{{
			LineNo: 1, TypeID: 10, Quantity: need, Policy: pol,
			Received:       rapid.Uint64Range(0, 10_000).Draw(t, "received"),
			ReservedByPlan: rapid.Uint64Range(0, 10_000).Draw(t, "reserved"),
			Blocked:        rapid.Bool().Draw(t, "blocked")}}})[0]
		if p.NeededNow+p.ExpectedLocally+p.StillToBuy+p.ToBuild != need {
			t.Fatalf("%s: %+v does not add up to %d", pol, p, need)
		}
		if pol != domain.Build && p.ToBuild != 0 {
			t.Fatalf("%s: ToBuild %d", pol, p.ToBuild)
		}
		if pol == domain.Build && (p.ExpectedLocally != 0 || p.StillToBuy != 0) {
			t.Fatalf("a build line used a forecast or a purchase: %+v", p)
		}
	})
}
