package domain_test

import (
	"strconv"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// ---- contracts/cases/logistics-rules ----------------------------------------------------------

type lineJSON struct {
	Leg       string `json:"leg"`
	Quantity  uint64 `json:"quantity"`
	Allocated bool   `json:"allocated"`
	Collected uint64 `json:"collected"`
	Delivered uint64 `json:"delivered"`
	Returned  uint64 `json:"returned"`
	Lost      uint64 `json:"lost"`
}

type noteJSON struct {
	GateJumps         *uint32 `json:"gate_jumps"`
	WormholeCrossings *uint32 `json:"wormhole_crossings"`
}

type rulesFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Fit        []struct {
		Name       string  `json:"name"`
		Capacity   string  `json:"capacity"`
		Used       string  `json:"used"`
		UnitVolume string  `json:"unit_volume"`
		Expected   *string `json:"expected"`
	} `json:"fit"`
	HoldAccepts []struct {
		Name     string    `json:"name"`
		Accepted *[]uint32 `json:"accepted"`
		TypeID   uint32    `json:"type_id"`
		Expected bool      `json:"expected"`
	} `json:"hold_accepts"`
	ExitState []struct {
		Name       string `json:"name"`
		ReportedAt string `json:"reported_at"`
		Now        string `json:"now"`
		LimitSecs  int64  `json:"limit_secs"`
		Expected   string `json:"expected"`
	} `json:"exit_state"`
	NeedsFreshExit []struct {
		Name     string   `json:"name"`
		Outbound noteJSON `json:"outbound"`
		Inbound  noteJSON `json:"inbound"`
		Expected bool     `json:"expected"`
	} `json:"needs_fresh_exit"`
	TripPhase []struct {
		Name      string     `json:"name"`
		Cancelled bool       `json:"cancelled"`
		Lines     []lineJSON `json:"lines"`
		Expected  string     `json:"expected"`
	} `json:"trip_phase"`
	CustodyOpen []struct {
		Name     string     `json:"name"`
		Lines    []lineJSON `json:"lines"`
		Expected bool       `json:"expected"`
	} `json:"custody_open"`
}

func u64(t *testing.T, s string) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func states(t *testing.T, in []lineJSON) []domain.LineState {
	t.Helper()
	out := make([]domain.LineState, len(in))
	for i, l := range in {
		leg, ok := domain.ParseLeg(l.Leg)
		if !ok {
			t.Fatalf("leg %q", l.Leg)
		}
		out[i] = domain.LineState{Leg: leg, Quantity: l.Quantity, Allocated: l.Allocated,
			Collected: l.Collected, Delivered: l.Delivered, Returned: l.Returned, Lost: l.Lost}
	}
	return out
}

func note(n noteJSON) domain.RouteNote {
	return domain.RouteNote{GateJumps: n.GateJumps, WormholeCrossings: n.WormholeCrossings}
}

func loadRules(t *testing.T) rulesFile {
	t.Helper()
	var f rulesFile
	cases.Load(t, "cases/logistics-rules/rules.json", &f)
	if f.Capability != "logistics.rules" || f.Version != 1 {
		t.Fatalf("unexpected case file %s v%d", f.Capability, f.Version)
	}
	return f
}

func TestFitCases(t *testing.T) {
	for _, c := range loadRules(t).Fit {
		t.Run(c.Name, func(t *testing.T) {
			got, known := domain.Fit(u64(t, c.Capacity), u64(t, c.Used), u64(t, c.UnitVolume))
			switch {
			case c.Expected == nil && known:
				t.Fatalf("a zero volume is unknown, got %d", got)
			case c.Expected != nil && (!known || got != u64(t, *c.Expected)):
				t.Fatalf("got %d (known %v), want %s", got, known, *c.Expected)
			}
		})
	}
}

func TestHoldAcceptsCases(t *testing.T) {
	for _, c := range loadRules(t).HoldAccepts {
		t.Run(c.Name, func(t *testing.T) {
			var list []id.Type
			if c.Accepted != nil {
				list = []id.Type{}
				for _, v := range *c.Accepted {
					list = append(list, id.Type(v))
				}
			}
			if got := domain.HoldAccepts(c.Accepted != nil, list, id.Type(c.TypeID)); got != c.Expected {
				t.Fatalf("got %v, want %v", got, c.Expected)
			}
		})
	}
}

func TestExitStateCases(t *testing.T) {
	for _, c := range loadRules(t).ExitState {
		t.Run(c.Name, func(t *testing.T) {
			at, now := clock.Millis(u64(t, c.ReportedAt)), clock.Millis(u64(t, c.Now))
			if got := domain.ExitStateAt(at, now, time.Duration(c.LimitSecs)*time.Second); string(got) != c.Expected {
				t.Fatalf("got %s, want %s", got, c.Expected)
			}
		})
	}
}

func TestNeedsFreshExitCases(t *testing.T) {
	for _, c := range loadRules(t).NeedsFreshExit {
		t.Run(c.Name, func(t *testing.T) {
			if got := domain.NeedsFreshExit(note(c.Outbound), note(c.Inbound)); got != c.Expected {
				t.Fatalf("got %v, want %v", got, c.Expected)
			}
		})
	}
}

func TestTripPhaseCases(t *testing.T) {
	for _, c := range loadRules(t).TripPhase {
		t.Run(c.Name, func(t *testing.T) {
			if got := domain.PhaseOf(c.Cancelled, states(t, c.Lines)); string(got) != c.Expected {
				t.Fatalf("got %s, want %s", got, c.Expected)
			}
		})
	}
}

func TestCustodyOpenCases(t *testing.T) {
	for _, c := range loadRules(t).CustodyOpen {
		t.Run(c.Name, func(t *testing.T) {
			if got := domain.CustodyOpen(states(t, c.Lines)); got != c.Expected {
				t.Fatalf("got %v, want %v", got, c.Expected)
			}
		})
	}
}

// ---- properties ----------------------------------------------------------------------------------

func TestFitNeverExceedsTheRemainingSpace(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		capacity := rapid.Uint64Range(0, 1_000_000).Draw(t, "capacity")
		used := rapid.Uint64Range(0, 2_000_000).Draw(t, "used")
		unit := rapid.Uint64Range(1, 10_000).Draw(t, "unit")
		n, known := domain.Fit(capacity, used, unit)
		if !known {
			t.Fatal("a non-zero volume is known")
		}
		left := uint64(0)
		if capacity > used {
			left = capacity - used
		}
		if n*unit > left || (n+1)*unit <= left {
			t.Fatalf("fit %d of unit %d in %d is not the largest whole number", n, unit, left)
		}
	})
}

// A line is never resolved beyond what was collected, so for lines that honour that invariant the
// phase and the custody flag cannot disagree: a reconciled trip holds no goods.
func TestAReconciledTripHoldsNoGoods(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 4).Draw(t, "lines")
		lines := make([]domain.LineState, n)
		for i := range lines {
			q := rapid.Uint64Range(1, 50).Draw(t, "quantity")
			c := rapid.Uint64Range(0, q).Draw(t, "collected")
			d := rapid.Uint64Range(0, c).Draw(t, "delivered")
			r := rapid.Uint64Range(0, c-d).Draw(t, "returned")
			l := rapid.Uint64Range(0, c-d-r).Draw(t, "lost")
			leg := domain.Outbound
			if rapid.Bool().Draw(t, "return leg") {
				leg = domain.Return
			}
			lines[i] = domain.LineState{Leg: leg, Quantity: q, Allocated: true, Collected: c, Delivered: d, Returned: r, Lost: l}
		}
		if domain.PhaseOf(false, lines) == domain.Reconciled && domain.CustodyOpen(lines) {
			t.Fatalf("reconciled with goods still in custody: %+v", lines)
		}
	})
}
