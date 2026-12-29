// Package domain holds the rules of finance (ADR 0036) that need no storage: the records, the
// reconciliation of wallet journal rows with their transactions and the first-in first-out
// settlement. It knows no PostgreSQL, ESI, HTTP or Discord. Every ISK amount is integer hundredths.
package domain

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Origin is where a record came from. A wallet record carries the source record id.
type Origin string

const (
	Manual Origin = "manual"
	Wallet Origin = "wallet"
)

// ParseOrigin reads the stored token.
func ParseOrigin(s string) (Origin, bool) {
	switch o := Origin(s); o {
	case Manual, Wallet:
		return o, true
	}
	return "", false
}

// Category is what the pilot says an activity was; Unclassified is the honest default.
type Category string

const (
	Unclassified  Category = "unclassified"
	Gas           Category = "gas"
	PI            Category = "pi"
	Manufacturing Category = "manufacturing"
	Ratting       Category = "ratting"
	Hauling       Category = "hauling"
	Trading       Category = "trading"
	Other         Category = "other"
)

// ParseCategory reads a category token.
func ParseCategory(s string) (Category, bool) {
	switch c := Category(s); c {
	case Unclassified, Gas, PI, Manufacturing, Ratting, Hauling, Trading, Other:
		return c, true
	}
	return "", false
}

// JournalKind is a journal row kind finance keeps: the ISK of a market transaction and its two fees.
type JournalKind string

const (
	MarketTransaction JournalKind = "market_transaction"
	TransactionTax    JournalKind = "transaction_tax"
	BrokersFee        JournalKind = "brokers_fee"
)

// ParseJournalKind reads an ESI ref_type; false for every kind finance does not keep.
func ParseJournalKind(s string) (JournalKind, bool) {
	switch k := JournalKind(s); k {
	case MarketTransaction, TransactionTax, BrokersFee:
		return k, true
	}
	return "", false
}

// TransferKind is what moved between two of the pilot's own characters.
type TransferKind string

const (
	ISK   TransferKind = "isk"
	Goods TransferKind = "goods"
)

// ParseTransferKind reads a transfer kind token.
func ParseTransferKind(s string) (TransferKind, bool) {
	switch k := TransferKind(s); k {
	case ISK, Goods:
		return k, true
	}
	return "", false
}

// Lot is one acquisition. UnitCost nil means the pilot does not know what was paid.
type Lot struct {
	ID         string
	Origin     Origin
	Adopted    bool
	Character  *id.Character
	SourceRef  *uint64
	TypeID     uint32
	Quantity   uint64
	UnitCost   *int64
	Fees       int64 // fees stored on the record itself
	LocationID *uint64
	AcquiredAt clock.Millis
	Category   Category
	Note       string
	Version    uint64
	Author     string
}

// Sale is one sale. FeesManual is the pilot's own figure, kept beside journal data.
type Sale struct {
	ID         string
	Origin     Origin
	Adopted    bool
	Character  *id.Character
	SourceRef  *uint64
	JournalRef *uint64
	TypeID     uint32
	Quantity   uint64
	UnitPrice  int64
	FeesManual *int64
	FeesAuthor *string
	FeesAt     *clock.Millis
	LocationID *uint64
	SoldAt     clock.Millis
	Category   Category
	Note       string
	Version    uint64
	Author     string
}

// Transfer is a move between two of the pilot's own characters: neither income nor cost.
type Transfer struct {
	ID            string
	Kind          TransferKind
	FromCharacter id.Character
	ToCharacter   id.Character
	TypeID        *uint32
	Quantity      *uint64
	Amount        *int64
	MovedAt       clock.Millis
	Note          string
	Author        string
}

// JournalRow is a stored wallet journal row.
type JournalRow struct {
	Character     id.Character
	JournalID     uint64
	Kind          JournalKind
	Amount        int64
	ContextID     *uint64
	ContextIDType *string
	EntryAt       clock.Millis
}

// SourceInfo records the last wallet read of one character.
type SourceInfo struct {
	Character      id.Character
	CommittedAt    clock.Millis
	ObservedAt     *clock.Millis
	SkippedInvalid uint32
	SkippedOther   uint32
}

// Snapshot is everything a workspace has, read in one transaction.
type Snapshot struct {
	Lots      []Lot
	Sales     []Sale
	Journal   []JournalRow
	Transfers []Transfer
	Sources   []SourceInfo
}
