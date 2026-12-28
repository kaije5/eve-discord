package money_test

import (
	"errors"
	"math"
	"strconv"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type moneyFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	ParsePrice []struct {
		Text       string `json:"text"`
		Hundredths string `json:"hundredths"`
		Error      string `json:"error"`
	} `json:"parse_price"`
	LotFee []struct {
		Name     string   `json:"name"`
		UnitCost string   `json:"unit_cost"`
		LotFee   string   `json:"lot_fee"`
		Quantity uint64   `json:"quantity"`
		Takes    []uint64 `json:"takes"`
		Costs    []string `json:"costs"`
	} `json:"lot_fee_allocation"`
	Realized []struct {
		Name   string  `json:"name"`
		Sale   string  `json:"sale"`
		Basis  *string `json:"basis"`
		Fees   *string `json:"fees"`
		Status string  `json:"status"`
		Profit *string `json:"profit"`
	} `json:"realized"`
	Baseline []struct {
		Name string `json:"name"`
		Days []struct {
			Average string `json:"average"`
			Volume  uint64 `json:"volume"`
		} `json:"days"`
		Expected *string `json:"expected"`
	} `json:"weighted_baseline"`
	Install []struct {
		Name       string `json:"name"`
		EIV        string `json:"eiv_hundredths"`
		IndexPPB   uint64 `json:"cost_index_ppb"`
		BonusBP    uint64 `json:"job_cost_bonus_bp"`
		TaxBP      uint64 `json:"facility_tax_bp"`
		SurchargeP uint64 `json:"surcharge_bp"`
		Expected   string `json:"expected_hundredths"`
	} `json:"install_cost"`
}

func load(t *testing.T) *moneyFile {
	var f moneyFile
	cases.Load(t, "cases/money/isk.json", &f)
	return &f
}

func errCaseName(err error) string {
	for name, target := range map[string]error{"empty": money.ErrEmpty, "negative": money.ErrNegative, "too_precise": money.ErrTooPrecise, "overflow": money.ErrOverflow, "invalid": money.ErrInvalid} {
		if errors.Is(err, target) {
			return name
		}
	}
	return "unclassified"
}

// parseFunc lets the negative control run the same table through a wrong implementation.
func parseMismatches(logf func(string, ...any), f *moneyFile, parse func(string) (int64, string)) (mismatches int) {
	for _, c := range f.ParsePrice {
		h, e := parse(c.Text)
		if e != c.Error || (c.Error == "" && strconv.FormatInt(h, 10) != c.Hundredths) {
			mismatches++
			logf("parse(%q) = %d, %q; case wants %q %q", c.Text, h, e, c.Hundredths, c.Error)
		}
	}
	return mismatches
}

func TestSharedParsePriceCases(t *testing.T) {
	f := load(t)
	if len(f.ParsePrice) == 0 {
		t.Fatal("no cases")
	}
	got := parseMismatches(t.Logf, f, func(s string) (int64, string) {
		p, err := money.ParsePrice(s)
		if err != nil {
			return 0, errCaseName(err)
		}
		return p.Hundredths(), ""
	})
	if got != 0 {
		t.Fatalf("%d cases differ", got)
	}
}

// Negative control: the wrong answer, a float64 parser, must fail the same table. If this test
// ever passes with zero mismatches the table has stopped guarding exactness.
func TestNegativeControlFloatParserFailsTheSharedCases(t *testing.T) {
	f := load(t)
	mismatches := parseMismatches(func(string, ...any) {}, f, func(s string) (int64, string) {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, "invalid"
		}
		return int64(math.Round(v * 100)), ""
	})
	if mismatches < 5 {
		t.Fatalf("the float parser agreed with %d of %d cases: the control no longer proves anything", len(f.ParsePrice)-mismatches, len(f.ParsePrice))
	}
}

func TestSharedLotFeeCases(t *testing.T) {
	for _, c := range load(t).LotFee {
		t.Run(c.Name, func(t *testing.T) {
			unit, _ := money.ParsePrice(c.UnitCost)
			fee, _ := money.ParsePrice(c.LotFee)
			split := money.NewSplit(fee, c.Quantity)
			var used uint64
			for i, take := range c.Takes {
				share, err := split.Share(used, take)
				if err != nil {
					t.Fatal(err)
				}
				base, err := unit.Total(take)
				if err != nil {
					t.Fatal(err)
				}
				cost, err := base.Add(share)
				if err != nil || cost.String() != c.Costs[i] {
					t.Fatalf("take %d: %v %v want %s", i, cost, err, c.Costs[i])
				}
				used += take
			}
		})
	}
}

func TestSharedRealizedCases(t *testing.T) {
	opt := func(s *string) money.Opt[money.Price] {
		if s == nil {
			return money.Unknown[money.Price]()
		}
		p, err := money.ParsePrice(*s)
		if err != nil {
			t.Fatal(err)
		}
		return money.Known(p)
	}
	for _, c := range load(t).Realized {
		t.Run(c.Name, func(t *testing.T) {
			sale, _ := money.ParsePrice(c.Sale)
			r, err := money.Realize(sale, opt(c.Basis), opt(c.Fees))
			if err != nil {
				t.Fatal(err)
			}
			status := map[money.Status]string{money.Realized: "realized", money.UnresolvedBasis: "unresolved_basis", money.UnresolvedFees: "unresolved_fees"}[r.Status]
			if status != c.Status {
				t.Fatalf("status %s want %s", status, c.Status)
			}
			if c.Profit != nil && r.Profit.String() != *c.Profit {
				t.Fatalf("profit %s want %s", r.Profit, *c.Profit)
			}
		})
	}
}

func TestSharedBaselineCases(t *testing.T) {
	for _, c := range load(t).Baseline {
		t.Run(c.Name, func(t *testing.T) {
			var days []money.Day
			for _, d := range c.Days {
				p, _ := money.ParsePrice(d.Average)
				days = append(days, money.Day{Average: p, Volume: d.Volume})
			}
			avg, ok, err := money.WeightedAverage(days)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case !ok && c.Expected != nil:
				t.Fatalf("no baseline, want %s", *c.Expected)
			case ok && (c.Expected == nil || avg.String() != *c.Expected):
				t.Fatalf("baseline %s want %v", avg, c.Expected)
			}
		})
	}
}

// The rounding contract of the install-cost formula (G05 owns the module). The rate is an exact
// integer over 10^13 and the result rounds half up.
func TestSharedInstallCostRounding(t *testing.T) {
	for _, c := range load(t).Install {
		t.Run(c.Name, func(t *testing.T) {
			eiv, err := strconv.ParseInt(c.EIV, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			rate := c.IndexPPB*(10_000-c.BonusBP) + (c.TaxBP+c.SurchargeP)*1_000_000_000
			got, err := mp(eiv).MulDiv(rate, 10_000_000_000_000, money.HalfUp)
			if err != nil || strconv.FormatInt(got.Hundredths(), 10) != c.Expected {
				t.Fatalf("%v %v want %s", got, err, c.Expected)
			}
		})
	}
}
