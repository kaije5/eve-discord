// Package domain holds the alert rules: thresholds, the evaluation state machine, cooldown and
// hysteresis (ADR 0010, docs/architecture/alert-engine.md). It is pure: no clock, storage or
// Discord. The caller passes the time and only fresh, complete data. All comparisons are exact
// rational arithmetic; no floating point touches a price or a percentage.
package domain

import (
	"errors"
	"math/big"
	"regexp"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// ErrInvalid means an alert rule or an input to one is not acceptable.
var ErrInvalid = errors.New("invalid alert configuration")

// Direction of a crossing.
type Direction uint8

const (
	Above Direction = iota + 1
	Below
)

func (d Direction) String() string {
	switch d {
	case Above:
		return "above"
	case Below:
		return "below"
	}
	return "invalid"
}

// MaxWindowDays is the longest averaging window the domain accepts; the service narrows it to the
// configured set.
const MaxWindowDays = 365

// maxPercentHundredths is the largest deviation threshold (10,000 %) in hundredths of a percent.
// A price cannot fall more than 100 % below the average, and a larger rise is a typing mistake.
const maxPercentHundredths = 10_000 * 100

var decimalRE = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?$`)

// Decimal is an exact non-negative decimal number.
type Decimal struct{ r *big.Rat }

// ParseDecimal reads plain decimal text: digits with an optional fraction, no sign, exponent,
// fraction slash or surrounding space.
func ParseDecimal(text string) (Decimal, error) {
	if !decimalRE.MatchString(text) {
		return Decimal{}, ErrInvalid
	}
	r, ok := new(big.Rat).SetString(text)
	if !ok {
		return Decimal{}, ErrInvalid
	}
	return Decimal{r}, nil
}

// Cmp compares two decimals.
func (d Decimal) Cmp(o Decimal) int { return d.rat().Cmp(o.rat()) }

func (d Decimal) rat() *big.Rat {
	if d.r == nil {
		return new(big.Rat)
	}
	return d.r
}

// String is the decimal text: an integer when whole, else the shortest exact fraction up to 18
// places, with "~" never used: a value that does not terminate is shown truncated by FloatString
// only through Deviation formatting in the caller.
func (d Decimal) String() string {
	r := d.rat()
	if r.IsInt() {
		return r.Num().String()
	}
	// Trim trailing zeros of a terminating expansion; a non-terminating value (a deviation) is
	// shown to 18 places.
	s := r.FloatString(18)
	for s[len(s)-1] == '0' {
		s = s[:len(s)-1]
	}
	return s
}

// Percent is a percentage with at most two decimals, held as hundredths of a percent.
type Percent struct{ h int64 }

// ParsePercent reads percentage text with at most two decimals.
func ParsePercent(text string) (Percent, error) {
	d, err := ParseDecimal(text)
	if err != nil {
		return Percent{}, err
	}
	scaled := new(big.Rat).Mul(d.rat(), big.NewRat(100, 1))
	if !scaled.IsInt() || !scaled.Num().IsInt64() {
		return Percent{}, ErrInvalid
	}
	return Percent{scaled.Num().Int64()}, nil
}

// PercentFromHundredths wraps a stored value.
func PercentFromHundredths(h int64) Percent { return Percent{h} }

// Hundredths is the percentage in hundredths of a percent.
func (p Percent) Hundredths() int64 { return p.h }

// String is the percentage as plain text with the decimals it needs.
func (p Percent) String() string {
	whole, frac := p.h/100, p.h%100
	switch {
	case frac == 0:
		return big.NewInt(whole).String()
	case frac%10 == 0:
		return big.NewInt(whole).String() + "." + string(rune('0'+frac/10))
	}
	return big.NewInt(whole).String() + "." + string(rune('0'+frac/10)) + string(rune('0'+frac%10))
}

// Threshold is what an alert waits for: a price, or a deviation from the regional average.
type Threshold struct {
	absolute  bool
	amount    money.Price
	percent   Percent
	direction Direction
	days      uint32
}

// AbsoluteThreshold: the price itself crosses amount.
func AbsoluteThreshold(amount money.Price, d Direction) (Threshold, error) {
	if amount.Hundredths() <= 0 || (d != Above && d != Below) {
		return Threshold{}, ErrInvalid
	}
	return Threshold{absolute: true, amount: amount, direction: d}, nil
}

// PercentageThreshold: the deviation from the days-day regional average crosses p percent.
func PercentageThreshold(p Percent, d Direction, days uint32) (Threshold, error) {
	switch {
	case d != Above && d != Below,
		p.h <= 0, p.h > maxPercentHundredths,
		d == Below && p.h > 100*100,
		days == 0, days > MaxWindowDays:
		return Threshold{}, ErrInvalid
	}
	return Threshold{percent: p, direction: d, days: days}, nil
}

func (t Threshold) Direction() Direction { return t.direction }

// IsAbsolute reports a price alert.
func (t Threshold) IsAbsolute() bool { return t.absolute }

// Amount is the price of an absolute threshold.
func (t Threshold) Amount() money.Price { return t.amount }

// Percent is the percentage of a percentage threshold.
func (t Threshold) Percent() Percent { return t.percent }

// WindowDays is the averaging window of a percentage threshold; ok is false for a price alert.
func (t Threshold) WindowDays() (days uint32, ok bool) { return t.days, !t.absolute }

// Deviation is (price - average) / average x 100, exact. ok is false when the average is not
// positive.
func Deviation(price, average money.Price) (Decimal, bool) {
	if average.Hundredths() <= 0 {
		return Decimal{}, false
	}
	return Decimal{deviation(price, average)}, true
}

func deviation(price, average money.Price) *big.Rat {
	diff := new(big.Rat).SetInt64(price.Hundredths())
	diff.Sub(diff, new(big.Rat).SetInt64(average.Hundredths()))
	diff.Mul(diff, big.NewRat(100, 1))
	return diff.Quo(diff, new(big.Rat).SetInt64(average.Hundredths()))
}

// Phase is where an alert stands relative to its condition.
type Phase uint8

const (
	// Unknown: no valid evaluation yet.
	Unknown Phase = iota + 1
	// Armed: the condition is not met; the next crossing triggers.
	Armed
	// Met: the condition is met and this crossing was handled (triggered or suppressed).
	Met
	// Waiting: the condition no longer holds but has not passed the hysteresis margin yet.
	Waiting
)

func (p Phase) String() string {
	switch p {
	case Unknown:
		return "unknown"
	case Armed:
		return "armed"
	case Met:
		return "met"
	case Waiting:
		return "waiting"
	}
	return "invalid"
}

// ParsePhase reads the stored name.
func ParsePhase(s string) (Phase, bool) {
	for _, p := range []Phase{Unknown, Armed, Met, Waiting} {
		if p.String() == s {
			return p, true
		}
	}
	return 0, false
}

// State is the persisted evaluation state of one alert.
type State struct {
	Phase       Phase
	LastTrigger *clock.Millis
	Completed   bool
}

// Evaluation is the result of one evaluation.
type Evaluation uint8

const (
	// Triggered: a crossing that produces a durable event and a notification.
	Triggered Evaluation = iota + 1
	// Suppressed: a crossing inside the cooldown, recorded and never notified.
	Suppressed
	Unchanged
	// Unavailable: price or baseline missing; the state is untouched.
	Unavailable
)

// Alert is one rule with its state. Hysteresis is a percentage of the threshold for price alerts
// and percentage points for deviation alerts.
type Alert struct {
	threshold  Threshold
	repeat     bool
	cooldownMs uint64
	hysteresis Decimal
	state      State
}

// NewAlert returns a new alert in phase Unknown.
func NewAlert(t Threshold, repeat bool, cooldownMs uint64, hysteresis Decimal) (*Alert, error) {
	return RestoreAlert(t, repeat, cooldownMs, hysteresis, State{Phase: Unknown})
}

// RestoreAlert rebuilds an alert from its stored rule and state.
func RestoreAlert(t Threshold, repeat bool, cooldownMs uint64, hysteresis Decimal, s State) (*Alert, error) {
	if hysteresis.Cmp(Decimal{big.NewRat(100, 1)}) > 0 || (t.direction != Above && t.direction != Below) {
		return nil, ErrInvalid
	}
	if s.Phase == 0 {
		s.Phase = Unknown
	}
	return &Alert{threshold: t, repeat: repeat, cooldownMs: cooldownMs, hysteresis: hysteresis, state: s}, nil
}

func (a *Alert) State() State {
	s := a.state
	if s.LastTrigger != nil {
		v := *s.LastTrigger
		s.LastTrigger = &v
	}
	return s
}

// measure is the value compared with the threshold, the threshold itself and the hysteresis
// margin, in one unit: hundredths of ISK for price alerts, percent for deviation alerts.
func (a *Alert) measure(price money.Price, baseline *money.Price) (value, target, margin *big.Rat, ok bool) {
	t := a.threshold
	if t.absolute {
		target = new(big.Rat).SetInt64(t.amount.Hundredths())
		margin = new(big.Rat).Mul(target, a.hysteresis.rat())
		margin.Quo(margin, big.NewRat(100, 1))
		return new(big.Rat).SetInt64(price.Hundredths()), target, margin, true
	}
	if baseline == nil || baseline.Hundredths() <= 0 {
		return nil, nil, nil, false
	}
	target = big.NewRat(t.percent.h, 100)
	if t.direction == Below {
		target.Neg(target)
	}
	return deviation(price, *baseline), target, new(big.Rat).Set(a.hysteresis.rat()), true
}

// Evaluate applies one fresh observation. A nil price is missing data, never zero.
func (a *Alert) Evaluate(price, baseline *money.Price, now clock.Millis) Evaluation {
	if a.state.Completed {
		return Unchanged
	}
	if price == nil || price.Hundredths() < 0 {
		return Unavailable
	}
	value, target, margin, ok := a.measure(*price, baseline)
	if !ok {
		return Unavailable
	}
	dir := a.threshold.direction
	met := value.Cmp(target) >= 0
	if dir == Below {
		met = value.Cmp(target) <= 0
	}
	if a.state.Phase == Met || a.state.Phase == Waiting {
		boundary := new(big.Rat).Sub(target, margin)
		cleared := value.Cmp(boundary) < 0
		if dir == Below {
			boundary = new(big.Rat).Add(target, margin)
			cleared = value.Cmp(boundary) > 0
		}
		switch {
		case met:
			a.state.Phase = Met
		case cleared:
			a.state.Phase = Armed
		default:
			a.state.Phase = Waiting
		}
		return Unchanged
	}
	if !met {
		a.state.Phase = Armed
		return Unchanged
	}
	a.state.Phase = Met
	cooldown := int64(min(a.cooldownMs, 1<<63-1))
	if last := a.state.LastTrigger; last != nil && satSub(int64(now), int64(*last)) < cooldown {
		return Suppressed
	}
	n := now
	a.state.LastTrigger = &n
	if !a.repeat {
		a.state.Completed = true
	}
	return Triggered
}

func satSub(a, b int64) int64 {
	d := a - b
	if (a >= 0) != (b >= 0) && (d >= 0) != (a >= 0) {
		if a >= 0 {
			return 1<<63 - 1
		}
		return -1 << 63
	}
	return d
}

// Rounded writes the value to at most places decimals, ties to the even digit, without trailing
// zeros ("12.5", "-3", never "-0"). A deviation is negative below the average.
func (d Decimal) Rounded(places int) string {
	r := d.rat()
	neg := r.Sign() < 0
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(places)), nil)
	num := new(big.Int).Mul(new(big.Int).Abs(r.Num()), scale)
	q, rem := new(big.Int).QuoRem(num, r.Denom(), new(big.Int))
	switch twice := rem.Lsh(rem, 1).Cmp(r.Denom()); {
	case twice > 0, twice == 0 && q.Bit(0) == 1:
		q.Add(q, big.NewInt(1))
	}
	if q.Sign() == 0 {
		return "0"
	}
	digits := q.String()
	for len(digits) <= places {
		digits = "0" + digits
	}
	whole, frac := digits[:len(digits)-places], strings.TrimRight(digits[len(digits)-places:], "0")
	out := whole
	if frac != "" {
		out += "." + frac
	}
	if neg {
		out = "-" + out
	}
	return out
}
