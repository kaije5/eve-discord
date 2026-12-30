package application

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/grantsync"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
)

const (
	// FinanceFeature is the grant feature that offers the wallet.
	FinanceFeature = "finance"
	// WalletScope is the one ESI scope the feature asks for.
	WalletScope = "esi-wallet.read_character_wallet.v1"
	walletName  = "wallet"
	// walletInterval: ESI caches the wallet for an hour; half an hour keeps new fee rows from
	// waiting long.
	walletInterval = 30 * time.Minute
)

// WalletSync is the grants runner's view of finance: the source "wallet" of the feature "finance".
// It reads a character's journal and market transactions with the access token the grants module
// supplies, keeps the rows finance needs and publishes them as one idempotent commit (ADR 0036).
// It is also the purger of what a character imported, which runs even when imports are off.
type WalletSync struct {
	api   WalletAPI
	store Store
	clock clock.Clock
}

// NewWalletSync builds the source.
func NewWalletSync(api WalletAPI, store Store, c clock.Clock) *WalletSync {
	return &WalletSync{api: api, store: store, clock: c}
}

// Name is the source name a grants.sync job carries.
func (*WalletSync) Name() string { return walletName }

// Feature is the grant feature that enables the source.
func (*WalletSync) Feature() string { return FinanceFeature }

// Scope is the ESI scope the feature asks for.
func (*WalletSync) Scope() string { return WalletScope }

// Interval is how often the grant schedules a run.
func (*WalletSync) Interval() time.Duration { return walletInterval }

// Sync reads the wallet of ch and publishes it into the workspace of the actor. Both reads finish
// before the single commit, so a refused token or a partial list stages nothing.
func (w *WalletSync) Sync(ctx context.Context, a actor.Actor, ch id.Character, token secret.Secret) (grantsync.Report, error) {
	journal, err := w.api.Journal(ctx, ch, token)
	if err != nil {
		return grantsync.Report{}, err
	}
	read, err := w.api.Transactions(ctx, ch, token)
	if err != nil {
		return grantsync.Report{}, err
	}
	now := w.clock.Now()
	commit := WalletCommit{Workspace: a.Workspace(), Character: ch, Now: now, ObservedAt: journal.ObservedAt,
		SkippedInvalid: journal.SkippedInvalid + read.SkippedInvalid, Transactions: read.Transactions}
	if commit.ObservedAt == nil {
		commit.ObservedAt = read.ObservedAt
	}
	for _, e := range journal.Entries {
		kind, ok := domain.ParseJournalKind(e.RefType)
		if !ok {
			commit.SkippedOther++
			continue
		}
		commit.Journal = append(commit.Journal, WalletJournal{JournalID: e.ID, Kind: kind, Amount: e.Amount, ContextID: e.ContextID,
			ContextIDType: e.ContextIDType, Date: e.Date})
	}
	if _, err := w.store.CommitWallet(ctx, commit); err != nil {
		var inv *InvalidError
		switch {
		case errors.Is(err, ErrNotFound):
			// The workspace is gone: retrying cannot help and must not recreate anything.
			return grantsync.Report{}, fault.New(fault.PermanentInfra, "finance: the workspace is gone")
		case errors.As(err, &inv):
			// Retrying cannot make room; surface the fixed sentence instead of looping.
			return grantsync.Report{}, fault.New(fault.PermanentInfra, "finance: "+inv.Message)
		}
		return grantsync.Report{}, fault.Wrap(fault.TransientInfra, "finance: the wallet could not be stored", err)
	}
	// The slower of the two caches decides when a run can bring anything new.
	return grantsync.Report{NextEligibleIn: grantsync.Until(grantsync.Later(journal.Expires, read.Expires), now)}, nil
}

// Purge removes what ch imported when its grant had the finance feature. Idempotent.
func (w *WalletSync) Purge(ctx context.Context, ws id.Workspace, ch id.Character, features []string) error {
	if !slices.Contains(features, FinanceFeature) {
		return nil
	}
	_, err := w.store.PurgeCharacter(ctx, ws, ch)
	return err
}

// Eraser removes a workspace's finance records at account deletion (ADR 0025) and a removed
// character's imported ones. It is registered even when the module is switched off.
type Eraser struct{ store Store }

// NewEraser builds the eraser.
func NewEraser(store Store) *Eraser { return &Eraser{store: store} }

// Module names the module in the erasure report.
func (*Eraser) Module() string { return "finance" }

// EraseWorkspace removes everything the workspace owns and returns the rows removed.
func (e *Eraser) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	return e.store.EraseWorkspace(ctx, ws)
}

// CharacterRemoved purges the character's imports; manual records stay.
func (e *Eraser) CharacterRemoved(ctx context.Context, ws id.Workspace, ch id.Character) error {
	_, err := e.store.PurgeCharacter(ctx, ws, ch)
	return err
}
