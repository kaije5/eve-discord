// Package domain holds the pure manufacturing rules of ADR 0034 and ADR 0038: material rounding,
// run limits, preview comparison, job status, estimated item value, install cost, job time and
// trading fees. No storage and no clock reads: callers pass the time in. All arithmetic is exact
// integer arithmetic (basis points, parts per billion, ISK hundredths); the cases in
// contracts/cases/industry-rules pin the rounding against the Rust reference.
package domain

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kind "github.com/kaije5/eve-discord/backend/internal/kernel/industry"
)

const (
	// MaxJobRuns is the most runs one job can take (the game's own cap on an original's runs per
	// job is higher, but a plan above this is almost certainly a typo).
	MaxJobRuns uint64 = 1_000_000
	// MaxModifiers is the most facility and rig reductions one plan can carry.
	MaxModifiers = 4
	// MaxBaseQuantity is the largest base quantity per run accepted for a recipe line.
	MaxBaseQuantity uint64 = 1_000_000_000
	// MaxInputQuantity is the most one input may need. Inventory refuses a reservation above this
	// (the largest stack it stores); industry cannot import that module, so the value is repeated.
	MaxInputQuantity uint64 = 2_147_483_647
)

// Rule errors. Match with errors.Is.
var (
	ErrZeroRuns              = errors.New("runs must be at least 1")
	ErrTooManyRuns           = fmt.Errorf("a job takes at most %d runs", MaxJobRuns)
	ErrRunsExceeded          = errors.New("not enough runs left on this copy")
	ErrBadMaterialEfficiency = errors.New("material efficiency is 0 to 10")
	ErrBadModifier           = errors.New("a facility reduction is 0 to 100 percent")
	ErrTooManyModifiers      = fmt.Errorf("at most %d facility reductions", MaxModifiers)
	ErrOutOfRange            = errors.New("quantity is out of range")
)

// RunsExceededError says how many runs a copy still has free. errors.Is(err, ErrRunsExceeded)
// matches it.
type RunsExceededError struct{ Available uint64 }

func (e *RunsExceededError) Error() string {
	return fmt.Sprintf("only %d runs left on this copy", e.Available)
}
func (e *RunsExceededError) Is(target error) bool { return target == ErrRunsExceeded }

const bp = 10_000

var (
	bigBP  = big.NewInt(bp)
	big100 = big.NewInt(100)
)

func u128(v uint64) *big.Int { return new(big.Int).SetUint64(v) }

// MaterialNeed is the materials one job needs for one recipe line:
// max(runs, ceil(round2(base × runs × (1 − ME) × Π(1 − modifier)))).
//
// ME and every modifier are whole basis points of one percent, so the product is an exact
// fraction. round2 rounds half up to two decimals before the ceiling, as the in-game client does
// with its own float; that rounding is an assumption the preview procedure checks.
func MaterialNeed(base, runs uint64, meLevel uint8, modifiersBP []uint32) (uint64, error) {
	if runs == 0 {
		return 0, ErrZeroRuns
	}
	if runs > MaxJobRuns {
		return 0, ErrTooManyRuns
	}
	if meLevel > 10 {
		return 0, ErrBadMaterialEfficiency
	}
	if len(modifiersBP) > MaxModifiers {
		return 0, ErrTooManyModifiers
	}
	for _, m := range modifiersBP {
		if m > bp {
			return 0, ErrBadModifier
		}
	}
	if base > MaxBaseQuantity {
		return 0, ErrOutOfRange
	}
	num := new(big.Int).Mul(u128(base), u128(runs))
	num.Mul(num, big.NewInt(int64(bp-uint64(meLevel)*100)))
	scale := big.NewInt(bp)
	for _, m := range modifiersBP {
		num.Mul(num, big.NewInt(int64(bp-uint64(m))))
		scale.Mul(scale, bigBP)
	}
	// hundredths = (num*100 + scale/2) / scale
	num.Mul(num, big100)
	num.Add(num, new(big.Int).Rsh(scale, 1))
	hundredths := num.Quo(num, scale)
	// whole = ceil(hundredths / 100)
	whole := new(big.Int).Add(hundredths, big.NewInt(99))
	whole.Quo(whole, big100)
	if r := u128(runs); whole.Cmp(r) < 0 {
		whole = r
	}
	if !whole.IsUint64() {
		return 0, ErrOutOfRange
	}
	return whole.Uint64(), nil
}

// ValidateRuns says whether requested runs fit: an original takes up to MaxJobRuns; a copy takes
// what is left after the runs other active plans already hold.
func ValidateRuns(k kind.BlueprintKind, runsRemaining *uint64, committed, requested uint64) error {
	if requested == 0 {
		return ErrZeroRuns
	}
	if requested > MaxJobRuns {
		return ErrTooManyRuns
	}
	switch k {
	case kind.Original:
		return nil
	case kind.Copy:
		if runsRemaining == nil {
			return ErrOutOfRange
		}
		available := uint64(0)
		if *runsRemaining > committed {
			available = *runsRemaining - committed
		}
		if requested > available {
			return &RunsExceededError{Available: available}
		}
		return nil
	}
	return ErrOutOfRange
}

// Need is one input quantity of a plan.
type Need struct {
	Type     id.Type
	Quantity uint64
}

// ComparePreview compares our quantities with what the pilot read from the in-game install
// dialog. Every line of ours comes first, in order, then the preview lines our plan does not use.
// A type listed twice in the preview is ambiguous: the first line is reported as a difference even
// when it equals ours.
func ComparePreview(ours []Need, preview []kind.PreviewLine) []kind.PreviewDiff {
	out := make([]kind.PreviewDiff, 0, len(ours)+len(preview))
	for _, n := range ours {
		var seen []uint64
		for _, l := range preview {
			if l.Type == n.Type {
				seen = append(seen, l.InGame)
			}
		}
		switch {
		case len(seen) == 0:
			out = append(out, kind.PreviewDiff{Kind: kind.DiffNotInPreview, Type: n.Type, Ours: n.Quantity})
		case len(seen) == 1 && seen[0] == n.Quantity:
			out = append(out, kind.PreviewDiff{Kind: kind.DiffMatch, Type: n.Type, Ours: n.Quantity})
		default:
			out = append(out, kind.PreviewDiff{Kind: kind.DiffDiffers, Type: n.Type, Ours: n.Quantity, InGame: seen[0]})
		}
	}
	for _, l := range preview {
		used := false
		for _, n := range ours {
			if n.Type == l.Type {
				used = true
				break
			}
		}
		if !used {
			out = append(out, kind.PreviewDiff{Kind: kind.DiffNotInPlan, Type: l.Type, InGame: l.InGame})
		}
	}
	return out
}

// Stored is a plan's stored lifecycle step, before the clock is applied.
type Stored uint8

const (
	StoredReserved Stored = iota + 1
	StoredInstalled
	StoredDelivered
	StoredCancelled
)

// JobStatus is what the pilot sees. An installed job whose end time passed is Finished, not
// delivered, and its output is not stock.
func JobStatus(s Stored, endsAt *clock.Millis, now clock.Millis) kind.JobStatus {
	switch s {
	case StoredReserved:
		return kind.Reserved
	case StoredDelivered:
		return kind.Delivered
	case StoredCancelled:
		return kind.Cancelled
	case StoredInstalled:
		if endsAt != nil && *endsAt <= now {
			return kind.Finished
		}
		return kind.Running
	}
	return kind.Running
}
