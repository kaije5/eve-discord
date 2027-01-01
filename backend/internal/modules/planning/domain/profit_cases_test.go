package domain_test

import (
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// ---- contracts/cases/planning-profit/*.json --------------------------------------------------------
// Go-only: the Rust reference is retired, so no expected value here comes from a Rust run.

type signedJSON struct {
	State   string   `json:"state"`
	Amount  int64    `json:"amount"`
	Fresh   bool     `json:"fresh"`
	Reasons []string `json:"reasons"`
}

type saleCase struct {
	Name       string    `json:"name"`
	Basis      string    `json:"basis"`
	Quote      quoteJSON `json:"quote"`
	Units      uint64    `json:"units"`
	SalesTaxBP *uint64   `json:"sales_tax_bp"`
	BrokerBP   *uint64   `json:"broker_bp"`
	Haul       *haulJSON `json:"haul"`
	Expected   struct {
		Gross          figureJSON `json:"gross"`
		Fees           figureJSON `json:"fees"`
		Hauling        figureJSON `json:"hauling"`
		HaulingCounted bool       `json:"hauling_counted"`
		Net            signedJSON `json:"net"`
		BeforeFees     signedJSON `json:"before_fees"`
	} `json:"expected"`
}

type saleFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	SellBids   []struct {
		Name     string     `json:"name"`
		Quote    quoteJSON  `json:"quote"`
		Units    uint64     `json:"units"`
		Expected figureJSON `json:"expected"`
	} `json:"sell_bids"`
	Fee []struct {
		Name     string `json:"name"`
		Gross    int64  `json:"gross"`
		BP       uint64 `json:"bp"`
		Expected int64  `json:"expected"`
		Error    bool   `json:"error"`
	} `json:"fee"`
	Sell []saleCase `json:"sell"`
}

func loadSale(t *testing.T) saleFile {
	t.Helper()
	var f saleFile
	cases.Load(t, "cases/planning-profit/sale.json", &f)
	if f.Capability != "planning.profit.sale" || f.Version != 1 {
		t.Fatalf("unexpected case file %s v%d", f.Capability, f.Version)
	}
	return f
}

func optBP(v *uint64) money.Opt[uint64] {
	if v == nil {
		return money.Unknown[uint64]()
	}
	return money.Known(*v)
}

func amount(t failer, h int64) money.Amount {
	t.Helper()
	a, err := money.NewAmount(h)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return a
}

func signed(t testing.TB, s signedJSON) domain.Signed {
	t.Helper()
	switch s.State {
	case "complete":
		return domain.CompleteSigned(amount(t, s.Amount), s.Fresh, reasons(s.Reasons)...)
	case "partial":
		return domain.PartialSigned(amount(t, s.Amount), s.Fresh, reasons(s.Reasons)...)
	case "unknown":
		return domain.UnknownSigned(reasons(s.Reasons)...)
	}
	t.Fatalf("signed state %q", s.State)
	return domain.Signed{}
}

func wantSigned(t *testing.T, name string, got domain.Signed, want signedJSON) {
	t.Helper()
	if got.State().String() != want.State {
		t.Fatalf("%s: state %s, want %s", name, got.State(), want.State)
	}
	a, priced := got.Priced()
	c, complete := got.Amount()
	switch want.State {
	case "unknown":
		if priced || complete {
			t.Errorf("%s: an unknown figure shows an amount %s", name, a)
		}
	case "partial":
		if complete || !priced || a.Hundredths() != want.Amount {
			t.Errorf("%s: partial amount %s (%v, complete %v), want %d", name, a, priced, complete, want.Amount)
		}
	default:
		if !complete || c.Hundredths() != want.Amount {
			t.Errorf("%s: amount %s (%v), want %d", name, c, complete, want.Amount)
		}
	}
	if got.Fresh() != want.Fresh {
		t.Errorf("%s: fresh %v, want %v", name, got.Fresh(), want.Fresh)
	}
	gr := got.Reasons()
	if len(gr) != len(want.Reasons) {
		t.Fatalf("%s: reasons %v, want %v", name, gr, want.Reasons)
	}
	for i := range gr {
		if string(gr[i]) != want.Reasons[i] {
			t.Errorf("%s: reasons %v, want %v", name, gr, want.Reasons)
		}
	}
}

func TestSellBidsCases(t *testing.T) {
	for _, c := range loadSale(t).SellBids {
		t.Run(c.Name, func(t *testing.T) {
			wantFigure(t, domain.SellBids(quote(t, c.Quote), c.Units), c.Expected)
		})
	}
}

func TestFeeRoundsUp(t *testing.T) {
	for _, c := range loadSale(t).Fee {
		t.Run(c.Name, func(t *testing.T) {
			got, err := domain.FeeBP(price(t, c.Gross), c.BP)
			if c.Error {
				if !errors.Is(err, domain.ErrTooLarge) {
					t.Fatalf("got %v, want too large", err)
				}
				return
			}
			if err != nil || got.Hundredths() != c.Expected {
				t.Fatalf("got %s (%v), want %d", got, err, c.Expected)
			}
		})
	}
}

func TestSellCases(t *testing.T) {
	for _, c := range loadSale(t).Sell {
		t.Run(c.Name, func(t *testing.T) {
			in := domain.SaleInput{
				Basis: domain.SaleBasis(c.Basis), Quote: quote(t, c.Quote), Units: c.Units,
				SalesTaxBP: optBP(c.SalesTaxBP), BrokerFeeBP: optBP(c.BrokerBP),
			}
			if c.Haul != nil {
				in.Hauling = haul(t, *c.Haul)
			}
			got := domain.Sell(in)
			if string(got.Basis) != c.Basis {
				t.Errorf("basis %q, want %q", got.Basis, c.Basis)
			}
			wantFigure(t, got.Gross, c.Expected.Gross)
			wantFigure(t, got.Fees, c.Expected.Fees)
			wantFigure(t, got.Hauling, c.Expected.Hauling)
			if got.HaulingCounted != c.Expected.HaulingCounted {
				t.Errorf("hauling counted %v, want %v", got.HaulingCounted, c.Expected.HaulingCounted)
			}
			wantSigned(t, "net", got.Net, c.Expected.Net)
			wantSigned(t, "before fees", got.BeforeFees, c.Expected.BeforeFees)
		})
	}
}

// ---- figures.json ----------------------------------------------------------------------------------

type metricJSON struct {
	Known  bool   `json:"known"`
	Value  int64  `json:"value"`
	Reason string `json:"reason"`
}

type figuresFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Metrics    []struct {
		Name        string  `json:"name"`
		Profit      int64   `json:"profit"`
		Invested    int64   `json:"invested"`
		JobSeconds  *uint64 `json:"job_seconds"`
		VolumeMicro *uint64 `json:"volume_micro"`
		Expected    struct {
			PerHour  metricJSON `json:"per_hour"`
			MarginBP metricJSON `json:"margin_bp"`
			PerM3    metricJSON `json:"per_m3"`
		} `json:"expected"`
	} `json:"metrics"`
	AvailableRuns []struct {
		Name      string `json:"name"`
		RunsLeft  uint64 `json:"runs_left"`
		Committed uint64 `json:"committed"`
		Expected  uint64 `json:"expected"`
	} `json:"available_runs"`
	BatchRuns []struct {
		Name      string  `json:"name"`
		Requested uint64  `json:"requested"`
		Available *uint64 `json:"available"`
		Expected  uint64  `json:"expected"`
		Error     string  `json:"error"`
	} `json:"batch_runs"`
	BatchUnits []struct {
		Name     string `json:"name"`
		Runs     uint64 `json:"runs"`
		PerRun   uint64 `json:"per_run"`
		Expected uint64 `json:"expected"`
		Error    bool   `json:"error"`
	} `json:"batch_units"`
	TotalVolume []struct {
		Name      string `json:"name"`
		Units     uint64 `json:"units"`
		UnitMicro uint64 `json:"unit_micro"`
		Expected  uint64 `json:"expected"`
		Error     bool   `json:"error"`
	} `json:"total_volume"`
	RealizedMargin []struct {
		Name     string `json:"name"`
		Gross    int64  `json:"gross"`
		Profit   int64  `json:"profit"`
		Expected int64  `json:"expected"`
		Known    bool   `json:"known"`
	} `json:"realized_margin"`
	Outlier []struct {
		Name     string `json:"name"`
		Average  int64  `json:"average"`
		Baseline int64  `json:"baseline"`
		Expected bool   `json:"expected"`
	} `json:"outlier"`
}

func loadFigures(t *testing.T) figuresFile {
	t.Helper()
	var f figuresFile
	cases.Load(t, "cases/planning-profit/figures.json", &f)
	if f.Capability != "planning.profit.figures" || f.Version != 1 {
		t.Fatalf("unexpected case file %s v%d", f.Capability, f.Version)
	}
	return f
}

func optU(v *uint64) money.Opt[uint64] {
	if v == nil {
		return money.Unknown[uint64]()
	}
	return money.Known(*v)
}

func wantMetric(t *testing.T, name string, got domain.Metric, want metricJSON) {
	t.Helper()
	v, ok := got.Value()
	if ok != want.Known {
		t.Fatalf("%s: known %v (%d), want %v", name, ok, v, want.Known)
	}
	if ok && v != want.Value {
		t.Errorf("%s: %d, want %d", name, v, want.Value)
	}
	if !ok && string(got.Reason()) != want.Reason {
		t.Errorf("%s: reason %q, want %q", name, got.Reason(), want.Reason)
	}
}

func TestMetricCases(t *testing.T) {
	for _, c := range loadFigures(t).Metrics {
		t.Run(c.Name, func(t *testing.T) {
			got := domain.ComputeFigures(amount(t, c.Profit), price(t, c.Invested), optU(c.JobSeconds), optU(c.VolumeMicro))
			if got.Profit.Hundredths() != c.Profit || got.Invested.Hundredths() != c.Invested {
				t.Errorf("profit %s invested %s", got.Profit, got.Invested)
			}
			wantMetric(t, "per hour", got.PerHour, c.Expected.PerHour)
			wantMetric(t, "margin", got.MarginBP, c.Expected.MarginBP)
			wantMetric(t, "per m3", got.PerM3, c.Expected.PerM3)
		})
	}
}

func TestAvailableRunsNeverGoesBelowZero(t *testing.T) {
	for _, c := range loadFigures(t).AvailableRuns {
		t.Run(c.Name, func(t *testing.T) {
			if got := domain.AvailableRuns(c.RunsLeft, c.Committed); got != c.Expected {
				t.Fatalf("got %d, want %d", got, c.Expected)
			}
		})
	}
}

func TestBatchRunsCases(t *testing.T) {
	for _, c := range loadFigures(t).BatchRuns {
		t.Run(c.Name, func(t *testing.T) {
			got, err := domain.BatchRuns(c.Requested, optU(c.Available))
			switch c.Error {
			case "":
				if err != nil || got != c.Expected {
					t.Fatalf("got %d (%v), want %d", got, err, c.Expected)
				}
			case "no_blueprint_runs":
				if !errors.Is(err, domain.ErrNoBlueprintRuns) || got != 0 {
					t.Fatalf("got %d (%v)", got, err)
				}
			case "out_of_range":
				if !errors.Is(err, domain.ErrBatchRange) || got != 0 {
					t.Fatalf("got %d (%v)", got, err)
				}
			default:
				t.Fatalf("error kind %q", c.Error)
			}
		})
	}
}

func TestBatchUnitsNeverWrap(t *testing.T) {
	for _, c := range loadFigures(t).BatchUnits {
		t.Run(c.Name, func(t *testing.T) {
			got, err := domain.BatchUnits(c.Runs, c.PerRun)
			if c.Error {
				if err == nil || got != 0 {
					t.Fatalf("got %d (%v), want an error", got, err)
				}
				if c.PerRun != 0 && !errors.Is(err, domain.ErrTooLarge) {
					t.Fatalf("got %v, want too large", err)
				}
				return
			}
			if err != nil || got != c.Expected {
				t.Fatalf("got %d (%v), want %d", got, err, c.Expected)
			}
		})
	}
}

func TestTotalVolumeNeverWraps(t *testing.T) {
	for _, c := range loadFigures(t).TotalVolume {
		t.Run(c.Name, func(t *testing.T) {
			got, err := domain.TotalVolumeMicro(c.Units, c.UnitMicro)
			if c.Error {
				if !errors.Is(err, domain.ErrTooLarge) || got != 0 {
					t.Fatalf("got %d (%v), want too large", got, err)
				}
				return
			}
			if err != nil || got != c.Expected {
				t.Fatalf("got %d (%v), want %d", got, err, c.Expected)
			}
		})
	}
}

func TestRealizedMarginRoundsDown(t *testing.T) {
	for _, c := range loadFigures(t).RealizedMargin {
		t.Run(c.Name, func(t *testing.T) {
			got, ok := domain.RealizedMarginBP(price(t, c.Gross), amount(t, c.Profit))
			if ok != c.Known || (ok && got != c.Expected) {
				t.Fatalf("got %d (%v), want %d (%v)", got, ok, c.Expected, c.Known)
			}
		})
	}
}

func TestOutlierFlag(t *testing.T) {
	for _, c := range loadFigures(t).Outlier {
		t.Run(c.Name, func(t *testing.T) {
			if got := domain.IsOutlier(price(t, c.Average), price(t, c.Baseline)); got != c.Expected {
				t.Fatalf("got %v, want %v", got, c.Expected)
			}
		})
	}
}

// ---- rank.json -------------------------------------------------------------------------------------

type rowJSON struct {
	Waiting     bool       `json:"waiting"`
	Profit      signedJSON `json:"profit"`
	Invested    int64      `json:"invested"`
	JobSeconds  *uint64    `json:"job_seconds"`
	VolumeMicro *uint64    `json:"volume_micro"`
}

type policyJSON struct {
	Objective   string `json:"objective"`
	MinMarginBP *int64 `json:"min_margin_bp"`
	ExposureCap *int64 `json:"exposure_cap"`
}

type rankFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Classify   []struct {
		Name     string     `json:"name"`
		Row      rowJSON    `json:"row"`
		Policy   policyJSON `json:"policy"`
		Expected struct {
			Group   string   `json:"group"`
			Reasons []string `json:"reasons"`
			Key     int64    `json:"key"`
		} `json:"expected"`
	} `json:"classify"`
	Order struct {
		Name   string     `json:"name"`
		Policy policyJSON `json:"policy"`
		Rows   []struct {
			Product uint32  `json:"product"`
			Row     rowJSON `json:"row"`
		} `json:"rows"`
		ExpectedRanked   []uint32 `json:"expected_ranked"`
		ExpectedUnranked []struct {
			Product uint32 `json:"product"`
			Group   string `json:"group"`
		} `json:"expected_unranked"`
	} `json:"order"`
	Dismissal []struct {
		Name      string `json:"name"`
		Dismissed struct {
			Fingerprint string `json:"fingerprint"`
			Known       bool   `json:"known"`
			Figure      int64  `json:"figure"`
		} `json:"dismissed"`
		Current struct {
			Fingerprint string `json:"fingerprint"`
			Ranked      bool   `json:"ranked"`
			Figure      int64  `json:"figure"`
		} `json:"current"`
		Ends bool `json:"ends"`
	} `json:"dismissal"`
}

func loadRank(t *testing.T) rankFile {
	t.Helper()
	var f rankFile
	cases.Load(t, "cases/planning-profit/rank.json", &f)
	if f.Capability != "planning.profit.rank" || f.Version != 1 {
		t.Fatalf("unexpected case file %s v%d", f.Capability, f.Version)
	}
	return f
}

func profitRow(t testing.TB, product uint32, r rowJSON) domain.Row {
	t.Helper()
	return domain.NewRow(id.Type(product), r.Waiting, signed(t, r.Profit), price(t, r.Invested), optU(r.JobSeconds), optU(r.VolumeMicro))
}

func profitPolicy(t testing.TB, p policyJSON) domain.RankPolicy {
	t.Helper()
	out := domain.RankPolicy{Objective: domain.Objective(p.Objective)}
	if p.MinMarginBP != nil {
		out.MinMarginBP = money.Known(*p.MinMarginBP)
	}
	if p.ExposureCap != nil {
		out.ExposureCap = money.Known(price(t, *p.ExposureCap))
	}
	return out
}

func TestClassifyGates(t *testing.T) {
	for _, c := range loadRank(t).Classify {
		t.Run(c.Name, func(t *testing.T) {
			got, err := domain.Classify(profitRow(t, 42, c.Row), profitPolicy(t, c.Policy))
			if err != nil {
				t.Fatal(err)
			}
			if string(got.Group) != c.Expected.Group || got.Key != c.Expected.Key || got.Product != 42 {
				t.Fatalf("group %q key %d product %d, want %q %d 42", got.Group, got.Key, got.Product, c.Expected.Group, c.Expected.Key)
			}
			if len(got.Reasons) != len(c.Expected.Reasons) {
				t.Fatalf("reasons %v, want %v", got.Reasons, c.Expected.Reasons)
			}
			for i, r := range got.Reasons {
				if string(r) != c.Expected.Reasons[i] {
					t.Errorf("reasons %v, want %v", got.Reasons, c.Expected.Reasons)
				}
			}
			if (got.Group == domain.GroupRanked) != got.Ranked() {
				t.Errorf("Ranked() disagrees with the group %q", got.Group)
			}
		})
	}
}

func TestAnUnknownObjectiveIsRefused(t *testing.T) {
	r := profitRow(t, 1, rowJSON{Profit: signedJSON{State: "complete", Amount: 1, Fresh: true}, Invested: 1})
	if _, err := domain.Classify(r, domain.RankPolicy{Objective: "profit"}); !errors.Is(err, domain.ErrInvalidObjective) {
		t.Fatalf("got %v", err)
	}
	if _, err := domain.RankRows([]domain.Row{r}, domain.RankPolicy{}); !errors.Is(err, domain.ErrInvalidObjective) {
		t.Fatalf("got %v", err)
	}
}

func TestTheOrderIsTotalAndNamesTheUnranked(t *testing.T) {
	f := loadRank(t).Order
	var rows []domain.Row
	for _, r := range f.Rows {
		rows = append(rows, profitRow(t, r.Product, r.Row))
	}
	got, err := domain.RankRows(rows, profitPolicy(t, f.Policy))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Ranked) != len(f.ExpectedRanked) {
		t.Fatalf("ranked %+v, want %v", got.Ranked, f.ExpectedRanked)
	}
	for i, p := range got.Ranked {
		if uint32(p.Product) != f.ExpectedRanked[i] {
			t.Errorf("rank %d is product %d, want %d", i+1, p.Product, f.ExpectedRanked[i])
		}
	}
	if len(got.Unranked) != len(f.ExpectedUnranked) {
		t.Fatalf("unranked %+v, want %+v", got.Unranked, f.ExpectedUnranked)
	}
	for i, w := range f.ExpectedUnranked {
		if u := got.Unranked[i]; uint32(u.Product) != w.Product || string(u.Group) != w.Group {
			t.Errorf("unranked %d: %d %s, want %d %s", i, u.Product, u.Group, w.Product, w.Group)
		}
	}
}

func TestDismissalEnds(t *testing.T) {
	for _, c := range loadRank(t).Dismissal {
		t.Run(c.Name, func(t *testing.T) {
			d := domain.Dismissal{Fingerprint: c.Dismissed.Fingerprint, Known: c.Dismissed.Known, Figure: c.Dismissed.Figure}
			cur := domain.Current{Fingerprint: c.Current.Fingerprint, Ranked: c.Current.Ranked, Figure: c.Current.Figure}
			if got := domain.DismissalEnds(d, cur); got != c.Ends {
				t.Fatalf("got %v, want %v", got, c.Ends)
			}
		})
	}
}

func TestQualityBadge(t *testing.T) {
	for _, c := range []struct {
		s    signedJSON
		want domain.Quality
	}{
		{signedJSON{State: "complete", Amount: 1, Fresh: true}, domain.QualityComplete},
		{signedJSON{State: "complete", Amount: 1, Reasons: []string{"price_stale"}}, domain.QualityStale},
		{signedJSON{State: "partial", Amount: 1, Fresh: true}, domain.QualityPartial},
		{signedJSON{State: "unknown"}, domain.QualityUnknown},
	} {
		if got := domain.QualityOf(signed(t, c.s)); got != c.want {
			t.Errorf("%+v: got %q, want %q", c.s, got, c.want)
		}
	}
}
