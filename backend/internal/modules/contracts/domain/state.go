package domain

// Origin is where an obligation came from.
type Origin uint8

const (
	FromESI Origin = iota + 1
	FromManual
)

func (o Origin) String() string {
	switch o {
	case FromESI:
		return "esi"
	case FromManual:
		return "manual"
	}
	return "invalid"
}

// ParseOrigin reads the stored text.
func ParseOrigin(s string) (Origin, bool) {
	switch s {
	case "esi":
		return FromESI, true
	case "manual":
		return FromManual, true
	}
	return 0, false
}

// ItemsState is what is known about the items of an obligation.
type ItemsState uint8

const (
	// ItemsNone: a manual entry with nothing to list.
	ItemsNone ItemsState = iota + 1
	// ItemsPending: an exchange whose items have not been read yet.
	ItemsPending
	ItemsKnown
	// ItemsHidden: ESI would not say what the exchange contains.
	ItemsHidden
	// ItemsSealed: a courier. The contents are a sealed package, never listed and never stock.
	ItemsSealed
)

func (s ItemsState) String() string {
	switch s {
	case ItemsNone:
		return "none"
	case ItemsPending:
		return "pending"
	case ItemsKnown:
		return "known"
	case ItemsHidden:
		return "hidden"
	case ItemsSealed:
		return "sealed"
	}
	return "invalid"
}

// ParseItemsState reads the stored text.
func ParseItemsState(s string) (ItemsState, bool) {
	for _, v := range []ItemsState{ItemsNone, ItemsPending, ItemsKnown, ItemsHidden, ItemsSealed} {
		if v.String() == s {
			return v, true
		}
	}
	return 0, false
}

// EvidenceKind is the event a piece of evidence records.
type EvidenceKind uint8

const (
	Accepted EvidenceKind = iota + 1
	Completed
)

func (k EvidenceKind) String() string {
	switch k {
	case Accepted:
		return "accepted"
	case Completed:
		return "completed"
	}
	return "invalid"
}

// ParseEvidenceKind reads the stored text.
func ParseEvidenceKind(s string) (EvidenceKind, bool) {
	switch s {
	case "accepted":
		return Accepted, true
	case "completed":
		return Completed, true
	}
	return 0, false
}
