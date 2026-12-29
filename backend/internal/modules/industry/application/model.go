// Package application holds the industry use cases: the plan console, the fill-in-from-EVE
// service, the ESI and SDE feeds, erasure and the Today attention source. It knows nothing about
// PostgreSQL, ESI or HTTP types; adapters implement the ports in ports.go.
package application

import (
	"unicode"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// Phase is the stored lifecycle step of a plan. Pending exists only while reservations are taken.
type Phase uint8

const (
	Pending Phase = iota + 1
	Reserved
	Installed
	Delivered
	Cancelled
)

// String is the stored text.
func (p Phase) String() string {
	switch p {
	case Pending:
		return "pending"
	case Reserved:
		return "reserved"
	case Installed:
		return "installed"
	case Delivered:
		return "delivered"
	case Cancelled:
		return "cancelled"
	}
	return "invalid"
}

// ParsePhase reads a stored phase.
func ParsePhase(s string) (Phase, bool) {
	for _, p := range []Phase{Pending, Reserved, Installed, Delivered, Cancelled} {
		if p.String() == s {
			return p, true
		}
	}
	return 0, false
}

// BlueprintRow is a stored blueprint with its committed runs.
type BlueprintRow = industry.BlueprintView

// InputRow is one stored input of a plan.
type InputRow struct {
	Type     id.Type
	Quantity uint64
	// Reservation is the stored reservation id, "" when none was made yet.
	Reservation string
	Settled     bool
}

// PlanRow is a stored plan with its blueprint's product fields.
type PlanRow struct {
	ID            string
	Workspace     id.Workspace
	BlueprintID   string
	Name          string
	Runs          uint64
	ModifiersBP   []uint32
	InstallFee    *money.Price
	Source        inventory.Source
	LocationID    uint64
	Phase         Phase
	EndsAt        *clock.Millis
	Delivered     *uint64
	Version       uint64
	ProductType   id.Type
	ProductPerRun uint64
	Inputs        []InputRow
}

// Held is one made reservation of a plan.
type Held struct {
	Type        id.Type
	Reservation id.Reservation
}

// PlanRef names a plan that needs work.
type PlanRef struct {
	Workspace id.Workspace
	PlanID    string
}

// Settings are the behaviour switches of one deployment.
type Settings struct {
	// PlansEnabled false refuses new plans. Installing, delivering, cancelling and reading still
	// work and nothing already reserved or installed is released.
	PlansEnabled bool
}

const maxText = 80

// clean trims text and checks 1 to 80 characters without control characters.
func clean(text, message string) (string, error) {
	t := trimSpace(text)
	n := utf8.RuneCountInString(t)
	if n < 1 || n > maxText {
		return "", industry.Invalid(message)
	}
	for _, r := range t {
		if unicode.IsControl(r) {
			return "", industry.Invalid(message)
		}
	}
	return t, nil
}

func trimSpace(s string) string {
	// Rust's str::trim trims Unicode White_Space; unicode.IsSpace is the same set.
	start, end := 0, len(s)
	for start < end {
		r, w := utf8.DecodeRuneInString(s[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		start += w
	}
	for end > start {
		r, w := utf8.DecodeLastRuneInString(s[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		end -= w
	}
	return s[start:end]
}
