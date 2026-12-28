// Package money holds exact ISK arithmetic: integer hundredths, checked overflow, explicit
// rounding and no binary floating point anywhere on the path. A Price is never negative; an
// Amount is a signed ledger movement or result. Unknown is a separate state (Opt), never zero.
package money

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"math/bits"
	"strconv"
)

// Parse and arithmetic failures. Compare with errors.Is.
var (
	ErrEmpty      = errors.New("money: amount is empty")
	ErrNegative   = errors.New("money: amount is negative")
	ErrTooPrecise = errors.New("money: amount has more than two decimals")
	ErrOverflow   = errors.New("money: amount is too large")
	ErrInvalid    = errors.New("money: amount is not a plain decimal number")
)

// maxBrowserSafe is 2^53-1, the largest integer a browser reads exactly from a JSON number.
const maxBrowserSafe = 1<<53 - 1

// Rounding says what to do with a remainder. Each mode is defined for negative values too.
type Rounding uint8

const (
	// Floor rounds toward negative infinity.
	Floor Rounding = iota + 1
	// Ceil rounds toward positive infinity.
	Ceil
	// HalfUp rounds to nearest; an exact tie goes toward positive infinity (so -0.5 gives 0).
	HalfUp
	// TowardZero drops the remainder.
	TowardZero
)

func (r Rounding) String() string {
	switch r {
	case Floor:
		return "floor"
	case Ceil:
		return "ceil"
	case HalfUp:
		return "half-up"
	case TowardZero:
		return "toward-zero"
	}
	return "invalid"
}

// Price is a non-negative ISK amount in integer hundredths. The zero value is 0.00.
type Price struct{ h int64 }

// Amount is a signed ISK amount in integer hundredths. math.MinInt64 is not representable, so
// negation is always total.
type Amount struct{ h int64 }

// NewPrice validates hundredths.
func NewPrice(h int64) (Price, error) {
	if h < 0 {
		return Price{}, ErrNegative
	}
	return Price{h}, nil
}

// NewAmount validates hundredths.
func NewAmount(h int64) (Amount, error) {
	if h == math.MinInt64 {
		return Amount{}, ErrOverflow
	}
	return Amount{h}, nil
}

func (p Price) Hundredths() int64  { return p.h }
func (a Amount) Hundredths() int64 { return a.h }

// AsAmount widens a price. It cannot fail.
func (p Price) AsAmount() Amount { return Amount{p.h} }

// ToPrice narrows an amount; a negative amount is ErrNegative.
func (a Amount) ToPrice() (Price, error) { return NewPrice(a.h) }

// parseMagnitude reads digits with an optional fraction of at most two digits.
func parseMagnitude(text string) (uint64, error) {
	if text == "" {
		return 0, ErrEmpty
	}
	whole, frac := text, ""
	for i := 0; i < len(text); i++ {
		if text[i] == '.' {
			whole, frac = text[:i], text[i+1:]
			break
		}
	}
	if whole == "" || !allDigits(whole) || !allDigits(frac) || text[len(text)-1] == '.' {
		return 0, ErrInvalid
	}
	if len(frac) > 2 {
		return 0, ErrTooPrecise
	}
	var w uint64
	for i := 0; i < len(whole); i++ {
		hi, lo := bits.Mul64(w, 10)
		lo, carry := bits.Add64(lo, uint64(whole[i]-'0'), 0)
		if hi != 0 || carry != 0 {
			return 0, ErrOverflow
		}
		w = lo
	}
	var f uint64
	for i := 0; i < len(frac); i++ {
		f = f*10 + uint64(frac[i]-'0')
	}
	if len(frac) == 1 {
		f *= 10
	}
	hi, lo := bits.Mul64(w, 100)
	lo, carry := bits.Add64(lo, f, 0)
	if hi != 0 || carry != 0 || lo > math.MaxInt64 {
		return 0, ErrOverflow
	}
	return lo, nil
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ParsePrice reads "180000", "180000.5" or "180000.50". No sign, exponent, space or separator.
func ParsePrice(text string) (Price, error) {
	if len(text) > 0 && text[0] == '-' {
		return Price{}, ErrNegative
	}
	m, err := parseMagnitude(text)
	if err != nil {
		return Price{}, err
	}
	return Price{int64(m)}, nil
}

// ParseAmount is ParsePrice with one optional leading minus sign.
func ParseAmount(text string) (Amount, error) {
	neg := len(text) > 0 && text[0] == '-'
	if neg {
		text = text[1:]
		if text == "" {
			return Amount{}, ErrInvalid
		}
	}
	m, err := parseMagnitude(text)
	if err != nil {
		return Amount{}, err
	}
	if neg {
		return Amount{-int64(m)}, nil
	}
	return Amount{int64(m)}, nil
}

func format(h int64) string {
	var m uint64
	sign := ""
	if h < 0 {
		sign, m = "-", uint64(-h)
	} else {
		m = uint64(h)
	}
	frac := strconv.FormatUint(m%100, 10)
	if len(frac) == 1 {
		frac = "0" + frac
	}
	return sign + strconv.FormatUint(m/100, 10) + "." + frac
}

func (p Price) String() string  { return format(p.h) }
func (a Amount) String() string { return format(a.h) }

// Add returns p+q or ErrOverflow.
func (p Price) Add(q Price) (Price, error) {
	s, carry := bits.Add64(uint64(p.h), uint64(q.h), 0)
	if carry != 0 || s > math.MaxInt64 {
		return Price{}, ErrOverflow
	}
	return Price{int64(s)}, nil
}

// Sub returns the signed difference. Two non-negative int64 values always differ within range.
func (p Price) Sub(q Price) Amount { return Amount{p.h - q.h} }

// Total is p times a quantity, exact or ErrOverflow.
func (p Price) Total(quantity uint64) (Price, error) {
	hi, lo := bits.Mul64(uint64(p.h), quantity)
	if hi != 0 || lo > math.MaxInt64 {
		return Price{}, ErrOverflow
	}
	return Price{int64(lo)}, nil
}

// Add returns a+b or ErrOverflow.
func (a Amount) Add(b Amount) (Amount, error) {
	s := a.h + b.h
	if (b.h > 0 && s < a.h) || (b.h < 0 && s > a.h) || s == math.MinInt64 {
		return Amount{}, ErrOverflow
	}
	return Amount{s}, nil
}

// Neg is total because MinInt64 is excluded.
func (a Amount) Neg() Amount { return Amount{-a.h} }

// Sub returns a-b or ErrOverflow.
func (a Amount) Sub(b Amount) (Amount, error) { return a.Add(b.Neg()) }

// mulDiv computes h*num/den with a 128-bit intermediate and the given rounding.
func mulDiv(h int64, num, den uint64, mode Rounding) (int64, error) {
	if den == 0 || mode < Floor || mode > TowardZero {
		return 0, ErrInvalid
	}
	neg := h < 0
	mag := uint64(h)
	if neg {
		mag = uint64(-h)
	}
	hi, lo := bits.Mul64(mag, num)
	if hi >= den {
		return 0, ErrOverflow
	}
	q, r := bits.Div64(hi, lo, den)
	up := false
	if r != 0 {
		switch mode {
		case Floor:
			up = neg
		case Ceil:
			up = !neg
		case HalfUp:
			rest := den - r
			up = r > rest || (r == rest && !neg)
		case TowardZero:
		}
	}
	if up {
		if q == math.MaxUint64 {
			return 0, ErrOverflow
		}
		q++
	}
	if q > math.MaxInt64 {
		return 0, ErrOverflow
	}
	if neg {
		return -int64(q), nil
	}
	return int64(q), nil
}

// MulDiv is p*num/den with explicit rounding. The product may exceed 64 bits; only the result
// must fit.
func (p Price) MulDiv(num, den uint64, mode Rounding) (Price, error) {
	h, err := mulDiv(p.h, num, den, mode)
	return Price{h}, err
}

// MulDiv is a*num/den with explicit rounding, defined for negative amounts.
func (a Amount) MulDiv(num, den uint64, mode Rounding) (Amount, error) {
	h, err := mulDiv(a.h, num, den, mode)
	return Amount{h}, err
}

// Split spreads a total over a number of units by cumulative floor, so any partition of the
// units into consecutive takes sums to exactly the total.
type Split struct {
	total Price
	of    uint64
}

func NewSplit(total Price, of uint64) Split { return Split{total, of} }

// Share is the part for units [before, before+take).
func (s Split) Share(before, take uint64) (Price, error) {
	end, carry := bits.Add64(before, take, 0)
	if s.of == 0 || carry != 0 || end > s.of {
		return Price{}, ErrInvalid
	}
	hi, err := s.total.MulDiv(end, s.of, Floor)
	if err != nil {
		return Price{}, err
	}
	lo, err := s.total.MulDiv(before, s.of, Floor)
	if err != nil {
		return Price{}, err
	}
	return Price{hi.h - lo.h}, nil
}

// Opt is a value that may be unknown. Unknown is never the zero value of T.
type Opt[T any] struct {
	v  T
	ok bool
}

func Known[T any](v T) Opt[T] { return Opt[T]{v, true} }
func Unknown[T any]() Opt[T]  { return Opt[T]{} }

func (o Opt[T]) Get() (T, bool) { return o.v, o.ok }

// Status of a sale's result.
type Status uint8

const (
	Realized Status = iota + 1
	UnresolvedBasis
	UnresolvedFees
)

// Result is a sale's outcome; Profit is meaningful only when Status is Realized.
type Result struct {
	Status Status
	Profit Amount
}

// Realize is gross - fees - basis. A missing basis or missing fee confirmation leaves the sale
// unresolved; confirmed zero fees are a known value.
func Realize(gross Price, basis, fees Opt[Price]) (Result, error) {
	b, ok := basis.Get()
	if !ok {
		return Result{Status: UnresolvedBasis}, nil
	}
	f, ok := fees.Get()
	if !ok {
		return Result{Status: UnresolvedFees}, nil
	}
	p, err := gross.AsAmount().Sub(f.AsAmount())
	if err != nil {
		return Result{}, err
	}
	p, err = p.Sub(b.AsAmount())
	if err != nil {
		return Result{}, err
	}
	return Result{Status: Realized, Profit: p}, nil
}

// Day is one complete UTC day of market history.
type Day struct {
	Average Price
	Volume  uint64
}

// WeightedAverage is the volume-weighted mean, rounded half up. Days without volume or with a
// zero average are ignored; no usable day gives ok=false, never a zero price.
func WeightedAverage(days []Day) (avg Price, ok bool, err error) {
	weighted, total := new(big.Int), new(big.Int)
	used := false
	for _, d := range days {
		if d.Volume == 0 || d.Average.h == 0 {
			continue
		}
		used = true
		vol := new(big.Int).SetUint64(d.Volume)
		weighted.Add(weighted, new(big.Int).Mul(big.NewInt(d.Average.h), vol))
		total.Add(total, vol)
	}
	if !used {
		return Price{}, false, nil
	}
	if !total.IsUint64() {
		return Price{}, false, ErrOverflow
	}
	// (2w + t) / 2t is round-half-up of w/t.
	num := new(big.Int).Lsh(weighted, 1)
	num.Add(num, total)
	q := num.Quo(num, new(big.Int).Lsh(total, 1))
	if !q.IsInt64() {
		return Price{}, false, ErrOverflow
	}
	return Price{q.Int64()}, true, nil
}

// MarshalJSON writes hundredths as a JSON string: the L02 browser wire, exact above 2^53.
func (p Price) MarshalJSON() ([]byte, error) {
	return []byte(`"` + strconv.FormatInt(p.h, 10) + `"`), nil
}

// MarshalJSON writes signed hundredths as a JSON string.
func (a Amount) MarshalJSON() ([]byte, error) {
	return []byte(`"` + strconv.FormatInt(a.h, 10) + `"`), nil
}

// hundredthsFromJSON accepts a JSON string of plain integer digits, or a JSON integer no larger
// than the browser-safe range. Floats, exponents, null, booleans and empty strings are errors.
func hundredthsFromJSON(raw []byte, signed bool) (int64, error) {
	if len(raw) == 0 {
		return 0, ErrEmpty
	}
	var text string
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &text); err != nil {
			return 0, ErrInvalid
		}
	} else {
		text = string(raw)
		if raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
			return 0, ErrInvalid
		}
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil || n > maxBrowserSafe || n < -maxBrowserSafe {
			return 0, ErrInvalid
		}
	}
	digits := text
	if len(digits) > 0 && digits[0] == '-' {
		if !signed {
			return 0, ErrNegative
		}
		digits = digits[1:]
	}
	if digits == "" || !allDigits(digits) {
		return 0, ErrInvalid
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n == math.MinInt64 {
		return 0, ErrOverflow
	}
	return n, nil
}

func (p *Price) UnmarshalJSON(raw []byte) error {
	h, err := hundredthsFromJSON(raw, false)
	if err != nil {
		return err
	}
	p.h = h
	return nil
}

func (a *Amount) UnmarshalJSON(raw []byte) error {
	h, err := hundredthsFromJSON(raw, true)
	if err != nil {
		return err
	}
	a.h = h
	return nil
}
