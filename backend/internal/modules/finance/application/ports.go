package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
)

// Store persists finance records. Every method is scoped to one workspace; another workspace's
// record answers ErrNotFound. A violated limit or an import that cannot be accepted is an
// *InvalidError. Wallet rows are deduplicated by (workspace, character, source record).
type Store interface {
	AddLot(ctx context.Context, l NewLot) (string, error)
	AddSale(ctx context.Context, s NewSale) (string, error)
	AddTransfer(ctx context.Context, t NewTransfer) (string, error)
	// CommitWallet publishes one complete wallet read in one transaction. It is idempotent: a row
	// already stored is counted as a duplicate. A manual record that exactly one wallet row matches
	// is adopted. A workspace that no longer exists is ErrNotFound and nothing is written.
	CommitWallet(ctx context.Context, c WalletCommit) (CommitReport, error)
	// Snapshot reads everything the workspace has in one transaction.
	Snapshot(ctx context.Context, ws id.Workspace) (domain.Snapshot, error)
	ClassifyLot(ctx context.Context, ws id.Workspace, recordID string, c domain.Category, expectedVersion uint64, now clock.Millis) error
	ClassifySale(ctx context.Context, ws id.Workspace, recordID string, c domain.Category, expectedVersion uint64, now clock.Millis) error
	SetSaleFees(ctx context.Context, ws id.Workspace, recordID string, fees int64, expectedVersion uint64, author string, now clock.Millis) error
	// Delete removes a manual record; an imported one is an *InvalidError.
	DeleteLot(ctx context.Context, ws id.Workspace, recordID string) error
	DeleteSale(ctx context.Context, ws id.Workspace, recordID string) error
	DeleteTransfer(ctx context.Context, ws id.Workspace, recordID string) error
	// PurgeCharacter removes what a character imported. A manual record the wallet had adopted
	// becomes manual again with its classification. Idempotent.
	PurgeCharacter(ctx context.Context, ws id.Workspace, ch id.Character) (uint64, error)
	// EraseWorkspace removes everything the workspace owns. Idempotent.
	EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error)
}

// JournalEntry is one wallet journal row as ESI reports it.
type JournalEntry struct {
	ID            uint64
	RefType       string
	Amount        int64
	ContextID     *uint64
	ContextIDType *string
	Date          clock.Millis
}

// JournalRead is a complete journal read: every page, one Last-Modified.
type JournalRead struct {
	Entries    []JournalEntry
	ObservedAt *clock.Millis
	// Expires is when ESI's cache of the journal ends (the first page's); nil when it did not say.
	Expires *clock.Millis
	// SkippedInvalid counts rows dropped for missing or malformed fields.
	SkippedInvalid uint32
}

// TransactionsRead is the recent market transactions of a character.
type TransactionsRead struct {
	Transactions []WalletTransaction
	ObservedAt   *clock.Millis
	// Expires is when ESI's cache of the list ends; nil when it did not say.
	Expires        *clock.Millis
	SkippedInvalid uint32
}

// WalletAPI is where the wallet comes from. A read is complete or it is an error; the access token
// never appears in an error.
type WalletAPI interface {
	Journal(ctx context.Context, ch id.Character, token secret.Secret) (JournalRead, error)
	Transactions(ctx context.Context, ch id.Character, token secret.Secret) (TransactionsRead, error)
}
