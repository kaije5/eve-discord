package domain

import (
	"errors"
	"math/bits"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// The pure rules of the L04 profit finder (design 4.1 to 4.7, ADR 0047): the sale side of a batch,
// its fees, profit and derived figures. Nothing here reads a clock, a store or a port; the
// application layer hands in quotes, rates and recipe facts and gets exact integer answers back.
// ISK is integer hundredths. Costs and fees round up, derived ratios round down, and an absent
// input is unknown, never zero.

// The reasons the finder adds to L03's set. Wire names.
const (
	ReasonNoJobTime        Reason = "no_job_time"
	ReasonNoFeeRate        Reason = "no_fee_rate"
	ReasonNoBids           Reason = "no_bids"
	ReasonBatchNotAbsorbed Reason = "batch_not_absorbed"
	ReasonNoBlueprintRuns  Reason = "no_blueprint_runs"
	ReasonOverLimit        Reason = "over_limit"
	// ReasonNoVolume: the product's volume is unknown or zero, so profit per m3 has no value.
	ReasonNoVolume Reason = "no_volume"
	// ReasonNoInvestment: nothing is invested, so a margin is not defined.
	ReasonNoInvestment Reason = "no_investment"
	// ReasonStaleSkills: the fee rates come from skills synced longer ago than their limit. The
	// fee stays exact but the result is not fresh, so the row is never ranked on it.
	ReasonStaleSkills Reason = "stale_skills"
)

// BasisPoints is the denominator of a rate in basis points.
const BasisPoints = 10_000

// The batch bounds of the finder's setting (design 4.1, 4.10).
const (
	MinBatchRuns = 1
	MaxBatchRuns = 1_000
)

var (
	// ErrNoBlueprintRuns: a blueprint copy has no runs left for a batch.
	ErrNoBlueprintRuns = errors.New("planning: the blueprint has no runs left")
	// ErrBatchRange: the requested batch runs are outside MinBatchRuns..MaxBatchRuns.
	ErrBatchRange = errors.New("planning: the batch runs are out of range")
)

// Signed is a result in integer hundredths that may be negative and may be unknown or only partly
// known, like Figure but for profit, net and the like. Fields are private so an unknown result
// cannot be read as zero: Amount answers only for a complete one.
type Signed struct {
	state   FigureState
	amount  money.Amount
	fresh   bool
	reasons []Reason
}

// CompleteSigned is an exact result; fresh says every price behind it is Fresh.
func CompleteSigned(a money.Amount, fresh bool, reasons ...Reason) Signed {
	return Signed{state: Complete, amount: a, fresh: fresh, reasons: dedupe(reasons)}
}

// PartialSigned is the result of the part that could be priced.
func PartialSigned(a money.Amount, fresh bool, reasons ...Reason) Signed {
	return Signed{state: Partial, amount: a, fresh: fresh, reasons: dedupe(reasons)}
}

// UnknownSigned has no amount and is never fresh.
func UnknownSigned(reasons ...Reason) Signed {
	return Signed{state: Unknown, reasons: dedupe(reasons)}
}

func (s Signed) State() FigureState { return s.state }

// Amount is the exact result; ok is false for a partial or unknown one.
func (s Signed) Amount() (money.Amount, bool) { return s.amount, s.state == Complete }

// Priced is the result of what was priced; ok is false only for an unknown result.
func (s Signed) Priced() (money.Amount, bool) {
	return s.amount, s.state == Complete || s.state == Partial
}

func (s Signed) Fresh() bool { return s.fresh }

func (s Signed) Reasons() []Reason { return append([]Reason(nil), s.reasons...) }

func sortedBids(ls []market.DepthLevel) bool {
	for _, l := range ls {
		if l.Price.Hundredths() == 0 {
			return false
		}
	}
	return sortedUsable(ls, false)
}

// SellBids is the proceeds of selling units into the bid ladder, highest price first. A ladder
// shorter than the units gives a partial figure with the units it could not absorb
// (batch_not_absorbed), never a price extrapolated at the last level. A quote with no usable bids
// is unknown (no_bids), never zero.
func SellBids(q market.DepthQuote, units uint64) Figure {
	if f, bad := quoteUnusable(q); bad {
		return f
	}
	stale := q.Freshness.Kind == market.Stale
	if units == 0 {
		return CompleteFigure(money.Price{}, !stale)
	}
	if !sortedBids(q.Bids) {
		return UnknownFigure(ReasonNoBids)
	}
	var sum money.Price
	left := units
	for _, l := range q.Bids {
		take := min(l.Volume, left)
		part, err := l.Price.Total(take)
		if err != nil {
			return UnknownFigure(ReasonTooLarge)
		}
		if sum, err = sum.Add(part); err != nil {
			return UnknownFigure(ReasonTooLarge)
		}
		if left -= take; left == 0 {
			break
		}
	}
	var rs []Reason
	if left > 0 {
		rs = append(rs, ReasonBatchNotAbsorbed)
	}
	if stale {
		rs = append(rs, ReasonPriceStale)
	}
	if left > 0 {
		return PartialFigure(sum, left, !stale, rs...)
	}
	return CompleteFigure(sum, !stale, rs...)
}

// listedGross is the gross of units offered at the lowest ask: the price the pilot would match,
// not undercut. A listing has no depth to run out of, so it is never partial.
func listedGross(q market.DepthQuote, units uint64) Figure {
	if f, bad := quoteUnusable(q); bad {
		return f
	}
	stale := q.Freshness.Kind == market.Stale
	if units == 0 {
		return CompleteFigure(money.Price{}, !stale)
	}
	var lowest *money.Price
	for i := range q.Asks {
		if q.Asks[i].Volume > 0 && (lowest == nil || q.Asks[i].Price.Hundredths() < lowest.Hundredths()) {
			lowest = &q.Asks[i].Price
		}
	}
	if lowest == nil || lowest.Hundredths() == 0 {
		return UnknownFigure(ReasonNoPrice)
	}
	total, err := lowest.Total(units)
	if err != nil {
		return UnknownFigure(ReasonTooLarge)
	}
	if stale {
		return CompleteFigure(total, false, ReasonPriceStale)
	}
	return CompleteFigure(total, true)
}

// FeeBP is the share bp/10,000 of gross, rounded up so a fee is never understated. A share that
// does not fit is ErrTooLarge.
func FeeBP(gross money.Price, bp uint64) (money.Price, error) {
	fee, err := gross.MulDiv(bp, BasisPoints, money.Ceil)
	if err != nil {
		return money.Price{}, ErrTooLarge
	}
	return fee, nil
}

// SaleBasis is how the batch is sold.
type SaleBasis string

const (
	// SaleInstant sells into the buy orders and pays sales tax (design decision D2 a).
	SaleInstant SaleBasis = "instant"
	// SaleListed lists at the lowest ask and pays sales tax and broker fee. Time to sell is unknown
	// and relisting fees are not counted.
	SaleListed SaleBasis = "listed"
)

func (b SaleBasis) Valid() bool { return b == SaleInstant || b == SaleListed }

// SaleInput is one batch sold at one hub. The rates are the owning character's, or unknown.
type SaleInput struct {
	Basis       SaleBasis
	Quote       market.DepthQuote
	Units       uint64
	SalesTaxBP  money.Opt[uint64]
	BrokerFeeBP money.Opt[uint64]
	// RatesStale says the rates come from skills older than their limit: the fees are still exact
	// but not fresh.
	RatesStale bool
	// Hauling carries the product out to the hub; it is counted only with a rate and a volume.
	Hauling Hauling
}

// Sale is the priced sale of one batch at one hub.
type Sale struct {
	Basis SaleBasis
	Gross Figure
	// Fees is sales tax, plus broker fee on the listed basis. It is unknown without the rates.
	Fees Figure
	// Hauling is the cost of carrying the absorbed units out; zero and not counted without a rate
	// or a volume.
	Hauling        Figure
	HaulingCounted bool
	// Net is gross - fees - hauling; it may be negative.
	Net Signed
	// BeforeFees is gross - hauling: shown, labelled, when only a fee rate is missing. It is never
	// ranked.
	BeforeFees Signed
}

// Sell prices a batch sale. Every part that cannot be known stays unknown with its reason; a
// missing rate is never replaced by a base rate.
func Sell(in SaleInput) Sale {
	out := Sale{Basis: in.Basis}
	switch in.Basis {
	case SaleInstant:
		out.Gross = SellBids(in.Quote, in.Units)
	case SaleListed:
		out.Gross = listedGross(in.Quote, in.Units)
	default:
		out.Gross = UnknownFigure(ReasonNoPrice)
	}

	sold := in.Units - min(in.Units, out.Gross.unpriced)
	cost, counted, err := in.Hauling.Cost(sold)
	switch {
	case err != nil:
		out.Hauling = UnknownFigure(ReasonTooLarge)
	case counted:
		out.Hauling, out.HaulingCounted = CompleteFigure(cost, true), true
	default:
		out.Hauling = CompleteFigure(money.Price{}, true)
	}

	out.Fees = fees(out.Gross, in)
	out.Net = signedResult(out.Gross, []Figure{out.Fees, out.Hauling}, out.Gross, out.Fees, out.Hauling)
	out.BeforeFees = signedResult(out.Gross, []Figure{out.Hauling}, out.Gross, out.Hauling)
	return out
}

func fees(gross Figure, in SaleInput) Figure {
	tax, taxOK := in.SalesTaxBP.Get()
	broker, brokerOK := in.BrokerFeeBP.Get()
	missing := !taxOK || (in.Basis == SaleListed && !brokerOK)
	if gross.state == Unknown || gross.state == 0 {
		rs := gross.Reasons()
		if missing {
			rs = append(rs, ReasonNoFeeRate)
		}
		return UnknownFigure(rs...)
	}
	if missing {
		return UnknownFigure(ReasonNoFeeRate)
	}
	f, err := FeeBP(gross.total, tax)
	if err == nil && in.Basis == SaleListed {
		var b money.Price
		if b, err = FeeBP(gross.total, broker); err == nil {
			f, err = f.Add(b)
		}
	}
	if err != nil {
		return UnknownFigure(ReasonTooLarge)
	}
	fresh, rs := gross.fresh, gross.reasons
	if in.RatesStale {
		fresh, rs = false, append(append([]Reason(nil), rs...), ReasonStaleSkills)
	}
	if gross.state == Partial {
		return PartialFigure(f, 0, fresh, rs...)
	}
	return CompleteFigure(f, fresh, rs...)
}

// signedResult is plus - minus over the parts: the state is the weakest of the parts, it is fresh
// only when every part is, and it carries every part's reasons in order.
func signedResult(plus Figure, minus []Figure, parts ...Figure) Signed {
	state, fresh := Complete, true
	var rs []Reason
	for _, p := range parts {
		rs = append(rs, p.reasons...)
		fresh = fresh && p.fresh
		switch p.state {
		case Unknown, 0:
			state = Unknown
		case Partial:
			if state == Complete {
				state = Partial
			}
		}
	}
	if state == Unknown {
		return UnknownSigned(rs...)
	}
	net := plus.total.AsAmount()
	for _, m := range minus {
		var err error
		if net, err = net.Sub(m.total.AsAmount()); err != nil {
			return UnknownSigned(ReasonTooLarge)
		}
	}
	if state == Partial {
		return PartialSigned(net, fresh, rs...)
	}
	return CompleteSigned(net, fresh, rs...)
}

// Profit is the net of the sale less the ISK invested. An unknown part makes it unknown, a partial
// part makes it partial, and it is fresh only when both parts are.
func Profit(net Signed, invested Figure) Signed {
	state, fresh := Complete, net.fresh && invested.fresh
	rs := append(net.Reasons(), invested.reasons...)
	for _, s := range []FigureState{net.state, invested.state} {
		switch s {
		case Unknown, 0:
			state = Unknown
		case Partial:
			if state == Complete {
				state = Partial
			}
		}
	}
	if state == Unknown {
		return UnknownSigned(rs...)
	}
	p, err := net.amount.Sub(invested.total.AsAmount())
	if err != nil {
		return UnknownSigned(ReasonTooLarge)
	}
	if state == Partial {
		return PartialSigned(p, fresh, rs...)
	}
	return CompleteSigned(p, fresh, rs...)
}

// Metric is a derived ratio that may be unknown, with the reason when it is.
type Metric struct {
	value  int64
	known  bool
	reason Reason
}

// Value is the ratio; ok is false when it is unknown.
func (m Metric) Value() (int64, bool) { return m.value, m.known }

// Reason says why an unknown metric is unknown.
func (m Metric) Reason() Reason { return m.reason }

// Figures are the derived figures of one batch with a known profit.
type Figures struct {
	Profit   money.Amount
	Invested money.Price
	// PerHour is profit * 3600 / job seconds, rounded down.
	PerHour Metric
	// MarginBP is profit * 10000 / invested, rounded down, in basis points.
	MarginBP Metric
	// PerM3 is profit * 1,000,000 / total product volume in millionths of a m3, rounded down.
	PerM3 Metric
}

func ratio(p money.Amount, num, den uint64) Metric {
	v, err := p.MulDiv(num, den, money.Floor)
	if err != nil {
		return Metric{reason: ReasonTooLarge}
	}
	return Metric{value: v.Hundredths(), known: true}
}

// ComputeFigures derives the batch figures with 128-bit intermediates. Rounding is toward negative
// infinity, so a loss is never understated. A missing or zero denominator is unknown with its
// reason; a result that does not fit is unknown with too_large.
func ComputeFigures(profit money.Amount, invested money.Price, jobSeconds, volumeMicro money.Opt[uint64]) Figures {
	f := Figures{Profit: profit, Invested: invested}
	if t, ok := jobSeconds.Get(); ok && t > 0 {
		f.PerHour = ratio(profit, 3600, t)
	} else {
		f.PerHour = Metric{reason: ReasonNoJobTime}
	}
	if c := invested.Hundredths(); c > 0 {
		f.MarginBP = ratio(profit, BasisPoints, uint64(c))
	} else {
		f.MarginBP = Metric{reason: ReasonNoInvestment}
	}
	if v, ok := volumeMicro.Get(); ok && v > 0 {
		f.PerM3 = ratio(profit, 1_000_000, v)
	} else {
		f.PerM3 = Metric{reason: ReasonNoVolume}
	}
	return f
}

// RealizedMarginBP is the realized margin of a finished sale, profit * 10000 / gross rounded down.
// A zero gross has no margin.
func RealizedMarginBP(gross money.Price, profit money.Amount) (int64, bool) {
	if gross.Hundredths() == 0 {
		return 0, false
	}
	m := ratio(profit, BasisPoints, uint64(gross.Hundredths()))
	return m.Value()
}

// AvailableRuns is the runs of a blueprint copy not committed to a live plan; it never goes below
// zero.
func AvailableRuns(runsLeft, committed uint64) uint64 {
	if committed >= runsLeft {
		return 0
	}
	return runsLeft - committed
}

// BatchRuns is the runs of one batch: the request, limited by the runs available on a copy. An
// original has no limit (available unknown). The request must lie in MinBatchRuns..MaxBatchRuns.
func BatchRuns(requested uint64, available money.Opt[uint64]) (uint64, error) {
	if requested < MinBatchRuns || requested > MaxBatchRuns {
		return 0, ErrBatchRange
	}
	if n, ok := available.Get(); ok {
		if n == 0 {
			return 0, ErrNoBlueprintRuns
		}
		return min(requested, n), nil
	}
	return requested, nil
}

// BatchUnits is the units a batch makes. A zero factor is malformed (ErrInvalidTree, as in a
// recipe); a count over MaxQuantity, or one that does not fit in 64 bits, is ErrTooLarge.
func BatchUnits(runs, perRun uint64) (uint64, error) {
	if runs == 0 || perRun == 0 {
		return 0, ErrInvalidTree
	}
	hi, lo := bits.Mul64(runs, perRun)
	if hi != 0 || lo > MaxQuantity {
		return 0, ErrTooLarge
	}
	return lo, nil
}

// TotalVolumeMicro is the volume of units in millionths of a cubic metre, exact or ErrTooLarge.
func TotalVolumeMicro(units, unitMicro uint64) (uint64, error) {
	if units > MaxQuantity {
		return 0, ErrTooLarge
	}
	hi, lo := bits.Mul64(units, unitMicro)
	if hi != 0 {
		return 0, ErrTooLarge
	}
	return lo, nil
}

// IsOutlier flags a price that differs from the region baseline by more than 50 %. It flags, it
// never gates ranking. Without a baseline it cannot flag.
func IsOutlier(average, baseline money.Price) bool {
	a, b := uint64(average.Hundredths()), uint64(baseline.Hundredths())
	if b == 0 {
		return false
	}
	d := a - b
	if b > a {
		d = b - a
	}
	return d*2 > b // d*2 fits in 64 bits: d <= MaxInt64
}
