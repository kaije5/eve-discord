// Package application holds the finance use cases (ADR 0036): the console the web layer calls, the
// wallet sync a grant runs and the erasure hooks. It knows no SQL, ESI client or HTTP type; the
// ports it needs are declared here and implemented by the adapters.
package application

import (
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
)

// The outcomes a caller tells apart. Anything else is an infrastructure failure.
var (
	// ErrNotFound is a missing record or one of another workspace: the two look the same.
	ErrNotFound = errors.New("finance: not found")
	// ErrConflict means the record changed since the caller read it.
	ErrConflict = errors.New("finance: the entry changed")
	// ErrUnavailable is a storage failure the caller may retry later.
	ErrUnavailable = errors.New("finance: temporarily unavailable")
)

// InvalidError is a request the caller can fix. Message is one of the fixed, user-safe sentences.
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return e.Message }

// Invalid builds an InvalidError.
func Invalid(message string) *InvalidError { return &InvalidError{message} }

// Record names which record an edit refers to.
type Record uint8

const (
	LotRecord Record = iota + 1
	SaleRecord
	TransferRecord
)

// ParseRecord reads the plural path segment of the routes.
func ParseRecord(kind string) (Record, bool) {
	switch kind {
	case "lots":
		return LotRecord, true
	case "sales":
		return SaleRecord, true
	case "transfers":
		return TransferRecord, true
	}
	return 0, false
}

// LotRequest is a purchase as typed. ISK stays text until the service parses it.
type LotRequest struct {
	TypeID      uint32
	Quantity    uint64
	UnitCost    *string // nil or empty: unknown
	Fees        string
	CharacterID *uint64
	LocationID  *uint64
	AcquiredAt  *clock.Millis
	Category    string
	Note        string
}

// SaleRequest is a sale as typed.
type SaleRequest struct {
	TypeID      uint32
	Quantity    uint64
	UnitPrice   string
	Fees        *string // nil or empty: not entered yet, the sale stays unreconciled
	CharacterID *uint64
	LocationID  *uint64
	SoldAt      *clock.Millis
	Category    string
	Note        string
}

// TransferRequest is a move between the pilot's own characters; Kind is "isk" or "goods".
type TransferRequest struct {
	Kind          string
	FromCharacter uint64
	ToCharacter   uint64
	TypeID        *uint32
	Quantity      *uint64
	Amount        *string
	MovedAt       *clock.Millis
	Note          string
}

// NewLot is a validated purchase ready to store.
type NewLot struct {
	Workspace  id.Workspace
	Character  *id.Character
	TypeID     uint32
	Quantity   uint64
	UnitCost   *int64
	Fees       int64
	LocationID *uint64
	AcquiredAt clock.Millis
	Category   domain.Category
	Note       string
	Author     string
	Now        clock.Millis
}

// NewSale is a validated sale ready to store.
type NewSale struct {
	Workspace  id.Workspace
	Character  *id.Character
	TypeID     uint32
	Quantity   uint64
	UnitPrice  int64
	Fees       *int64
	LocationID *uint64
	SoldAt     clock.Millis
	Category   domain.Category
	Note       string
	Author     string
	Now        clock.Millis
}

// NewTransfer is a validated transfer ready to store.
type NewTransfer struct {
	Workspace     id.Workspace
	Kind          domain.TransferKind
	FromCharacter id.Character
	ToCharacter   id.Character
	TypeID        *uint32
	Quantity      *uint64
	Amount        *int64
	MovedAt       clock.Millis
	Note          string
	Author        string
	Now           clock.Millis
}

// WalletTransaction is one market transaction of the wallet.
type WalletTransaction struct {
	TransactionID uint64
	JournalRefID  uint64
	TypeID        uint32
	Quantity      uint64
	UnitPrice     int64
	IsBuy         bool
	LocationID    uint64
	Date          clock.Millis
}

// WalletJournal is one journal row finance keeps.
type WalletJournal struct {
	JournalID     uint64
	Kind          domain.JournalKind
	Amount        int64
	ContextID     *uint64
	ContextIDType *string
	Date          clock.Millis
}

// WalletCommit is a complete wallet read of one character, ready to publish.
type WalletCommit struct {
	Workspace      id.Workspace
	Character      id.Character
	Now            clock.Millis
	ObservedAt     *clock.Millis
	SkippedInvalid uint32
	SkippedOther   uint32
	Transactions   []WalletTransaction
	Journal        []WalletJournal
}

// CommitReport counts what a commit did.
type CommitReport struct {
	LotsNew    uint32
	SalesNew   uint32
	JournalNew uint32
	// Duplicates are rows already stored: counted once, not stored again.
	Duplicates uint32
	// Adopted are manual records a wallet row matched and took over.
	Adopted uint32
}

// SaleView is one sale and what is known about its result. Status is "realized" or "unresolved";
// an unresolved sale has a Reason; Profit exists only for a realized sale.
type SaleView struct {
	ID              string
	Origin          string
	TypeID          uint32
	Quantity        uint64
	UnitPrice       int64
	Gross           int64
	Fees            *int64
	Basis           int64
	UnknownQuantity uint64
	Status          string
	Reason          *string
	Profit          *int64
	Category        string
	CharacterID     *string
	SoldAt          clock.Millis
	Version         uint64
}

// LotView is one purchase. Fees are the fees settlement used.
type LotView struct {
	ID          string
	Origin      string
	TypeID      uint32
	Quantity    uint64
	Remaining   uint64
	UnitCost    *int64
	Fees        int64
	Category    string
	CharacterID *string
	AcquiredAt  clock.Millis
	Version     uint64
}

// TransferView is one transfer.
type TransferView struct {
	ID            string
	Kind          string
	FromCharacter string
	ToCharacter   string
	TypeID        *uint32
	Quantity      *uint64
	Amount        *int64
	MovedAt       clock.Millis
}

// WalletSourceView is the last wallet read of one character.
type WalletSourceView struct {
	CharacterID    string
	CommittedAt    clock.Millis
	ObservedAt     *clock.Millis
	SkippedInvalid uint32
	SkippedOther   uint32
}

// Overview is everything a workspace has with the settlement applied.
type Overview struct {
	Sales     []SaleView
	Lots      []LotView
	Transfers []TransferView
	Sources   []WalletSourceView
	// RealizedTotal is the profit of realized sales only. Transfers never count.
	RealizedTotal int64
	// UnresolvedGross is the proceeds of sales that have no realized result yet.
	UnresolvedGross int64
	UnresolvedSales uint32
	// UnsoldCost is the cost still carried by unsold units whose cost is known.
	UnsoldCost                int64
	UnsoldCostUnknownQuantity uint64
	ImportsEnabled            bool
}
