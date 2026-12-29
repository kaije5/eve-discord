package domain

import (
	"errors"
	"math/big"
)

// Install-cost errors. Match with errors.Is.
var (
	ErrBadInput = errors.New("a percentage or index is out of range")
	ErrTooLarge = errors.New("the cost is too large to compute")
)

// CostInputs are the facility terms of an install cost.
type CostInputs struct {
	// CostIndexPPB is the system cost index in parts per billion.
	CostIndexPPB   uint64
	JobCostBonusBP uint32
	FacilityTaxBP  uint32
	SurchargeBP    uint32
}

const maxBP = 100_000

// PricedLine is one recipe line for the estimated item value: the base quantity per run and the
// adjusted price in ISK hundredths, nil when unknown.
type PricedLine struct {
	Base  uint64
	Price *uint64
}

var maxU128 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))

// EIV is the estimated item value, in ISK hundredths: the sum of adjusted price × base × runs. If
// any line has no price it returns nil and the index of every such line; an unknown value is
// never zero. A sum beyond 128 bits saturates instead of wrapping.
func EIV(lines []PricedLine, runs uint64) (*big.Int, []int) {
	var missing []int
	for i, l := range lines {
		if l.Price == nil {
			missing = append(missing, i)
		}
	}
	if len(missing) > 0 {
		return nil, missing
	}
	sum := new(big.Int)
	for _, l := range lines {
		t := new(big.Int).Mul(u128(*l.Price), u128(l.Base))
		t.Mul(t, u128(runs))
		if t.Cmp(maxU128) > 0 {
			t.Set(maxU128)
		}
		sum.Add(sum, t)
		if sum.Cmp(maxU128) > 0 {
			sum.Set(maxU128)
		}
	}
	return sum, nil
}

// InstallCost is the job install cost in ISK hundredths, half up:
// EIV × (index × (1 − bonus) + tax + surcharge). The rate is an integer over 10^13.
func InstallCost(eivHundredths *big.Int, in CostInputs) (uint64, error) {
	if in.JobCostBonusBP > 10_000 || in.FacilityTaxBP > maxBP || in.SurchargeBP > maxBP ||
		in.CostIndexPPB > 1_000_000_000 {
		return 0, ErrBadInput
	}
	if eivHundredths.Sign() < 0 || eivHundredths.Cmp(maxU128) > 0 {
		return 0, ErrTooLarge
	}
	denominator := new(big.Int).Exp(big.NewInt(10), big.NewInt(13), nil)
	index := new(big.Int).Mul(u128(in.CostIndexPPB), big.NewInt(int64(10_000-in.JobCostBonusBP)))
	flat := new(big.Int).Mul(big.NewInt(int64(in.FacilityTaxBP)+int64(in.SurchargeBP)), big.NewInt(1_000_000_000))
	rate := index.Add(index, flat)
	scaled := new(big.Int).Mul(eivHundredths, rate)
	// The Rust reference computes in u128 and refuses a product past it.
	if scaled.Cmp(maxU128) > 0 {
		return 0, ErrTooLarge
	}
	scaled.Add(scaled, new(big.Int).Rsh(denominator, 1))
	if scaled.Cmp(maxU128) > 0 {
		return 0, ErrTooLarge
	}
	scaled.Quo(scaled, denominator)
	if !scaled.IsUint64() {
		return 0, ErrTooLarge
	}
	return scaled.Uint64(), nil
}
