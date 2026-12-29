package domain

import "math/big"

const (
	teBPPerLevel       = 200
	industryBPPerLevel = 400
	advancedBPPerLevel = 300
	maxBaseSeconds     = 10_000_000_000
)

// JobSeconds is the job time in seconds: base × (1 − TE) × (1 − Industry) × (1 − Advanced
// Industry) × Π(1 − facility), half up, at least one second. TE is 0 to 20, each skill 0 to 5.
func JobSeconds(base uint64, teLevel uint8, facilityBP []uint32, industry, advancedIndustry uint8) (uint64, error) {
	if teLevel > 20 || industry > 5 || advancedIndustry > 5 || base > maxBaseSeconds {
		return 0, ErrOutOfRange
	}
	if len(facilityBP) > MaxModifiers {
		return 0, ErrTooManyModifiers
	}
	for _, m := range facilityBP {
		if m > bp {
			return 0, ErrBadModifier
		}
	}
	num := u128(base)
	num.Mul(num, big.NewInt(int64(bp-uint64(teLevel)*teBPPerLevel)))
	num.Mul(num, big.NewInt(int64(bp-uint64(industry)*industryBPPerLevel)))
	num.Mul(num, big.NewInt(int64(bp-uint64(advancedIndustry)*advancedBPPerLevel)))
	scale := big.NewInt(bp * bp * bp)
	for _, m := range facilityBP {
		num.Mul(num, big.NewInt(int64(bp-uint64(m))))
		scale.Mul(scale, bigBP)
	}
	num.Add(num, new(big.Int).Rsh(scale, 1))
	secs := num.Quo(num, scale)
	if secs.Sign() == 0 {
		return 1, nil
	}
	if !secs.IsUint64() {
		return 0, ErrOutOfRange
	}
	return secs.Uint64(), nil
}

// Slots is the manufacturing jobs a character can run at once: one plus Mass Production plus
// Advanced Mass Production.
func Slots(massProduction, advancedMassProduction uint8) uint32 {
	return 1 + uint32(massProduction) + uint32(advancedMassProduction)
}
