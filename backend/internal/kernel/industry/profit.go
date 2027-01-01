package industry

import "github.com/kaije5/eve-discord/backend/internal/kernel/id"

// OwnedCandidate is one manufacturing blueprint a character owns, with the recipe it makes and the
// runs it can still build (L04, ADR 0047). It is a fact read from the last sync, not a plan: nothing
// is reserved and nothing is stored for it.
type OwnedCandidate struct {
	// Character owns the blueprint; ItemID is its item id as ESI reports it.
	Character id.Character
	ItemID    uint64

	BlueprintType id.Type
	ProductType   id.Type
	ProductPerRun uint64
	// BaseSeconds is the recipe's time for one run, before TE, skills and facility.
	BaseSeconds uint64
	// Materials are the base quantities per run, ordered by type id.
	Materials []Material

	Kind   BlueprintKind
	ME, TE uint8
	// RunsRemaining is set exactly for a copy. A copy with no runs left is never a candidate.
	RunsRemaining *uint64
	// CommittedRuns are the runs of live plans on this blueprint (pending, reserved or installed):
	// a copy can build RunsRemaining less CommittedRuns more.
	CommittedRuns uint64

	// Freshness is when the character's blueprint list was last synced.
	Freshness DataFreshness
}

// FeeRates are the sale fees of one character in basis points of one percent, from the
// character's skills.
type FeeRates struct {
	// SalesTaxBP follows Accounting.
	SalesTaxBP uint32
	// BrokerFeeBP follows Broker Relations. Standings are counted as zero, which never lowers the
	// fee: the station owner's faction and corporation are not known to industry, so this is the
	// highest broker fee the skills can give.
	BrokerFeeBP uint32
}

// CharacterFees are a character's fee rates or every reason they are unknown, with the freshness of
// the skills they come from. Rates are known only from skills that are not stale: an old skill list
// can name a level the character no longer has.
type CharacterFees struct {
	Rates     Known[FeeRates]
	Freshness DataFreshness
}
