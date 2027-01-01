package application

// The maintenance of the grants module that does not belong to one request: re-sealing credentials
// after a key change (ADR 0029, ported from modules/grants/src/rotation.rs) and the periodic retry of
// the feature purges that removed grants still owe (purge.rs). It needs only the store, the vault and
// the purgers, so it runs with grants or imports switched off: a credential or an owed purge that
// exists must still be looked after.

import (
	"context"
	"errors"
	"log/slog"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// RotationBatch is how many credentials one run re-seals at most, so a run never holds the database
// for long.
const RotationBatch = 50

// RotationCursor is the place in the order of the grants (creation time, then id) a run has reached.
// The zero value is the start. A row that cannot be re-sealed is passed over, never retried within
// the run, so it cannot hold up the rows behind it.
type RotationCursor struct {
	CreatedAt clock.Millis
	Grant     string
}

// MaintenanceStore is what the maintenance reads and writes.
type MaintenanceStore interface {
	// CredentialsWithOtherKey reads up to limit credentials whose key id is not currentKeyID, in the
	// order of the grants, after the cursor.
	CredentialsWithOtherKey(ctx context.Context, currentKeyID string, after RotationCursor, limit int) ([]Credential, error)
	// ReplaceCiphertext writes sealed only while the grant still has generation gen and still holds
	// exactly the credential expected: a refresh stores a new token without changing the generation,
	// and the older token must never replace it. False means nothing was written.
	ReplaceCiphertext(ctx context.Context, g id.Grant, gen int64, expected, sealed Sealed, now clock.Millis) (bool, error)
	PendingPurges(ctx context.Context) ([]Purge, error)
	// PurgeOwed runs purge for what the character still owes, holding the lock that every consent and
	// removal of the workspace takes, so none of them lands between the check and the purge. Only the
	// features no grant covers any more are passed to purge; a purge that returns an error leaves the
	// row owed; one that succeeds clears it. A row that was cleared or superseded meanwhile is left.
	PurgeOwed(ctx context.Context, p Purge, purge func(ctx context.Context, features []string) error) error
	// HasOwedPurges is true while a removed grant still owes a purge.
	HasOwedPurges(ctx context.Context) (bool, error)
}

// RotationReport counts what one run did.
type RotationReport struct {
	// Rewritten were re-sealed with the current key.
	Rewritten int
	// Skipped changed while they were rewritten (disconnected, reconnected or refreshed) and were left.
	Skipped int
	// Unreadable could not be opened or sealed with the keys this process has.
	Unreadable int
}

// MaintenanceDeps are the ports of Maintenance.
type MaintenanceDeps struct {
	Store   MaintenanceStore
	Vault   Vault
	Purgers []Purger
	Clock   clock.Clock
	// Batch is RotationBatch unless set (tests).
	Batch int
}

// Maintenance re-seals credentials and retries owed purges.
type Maintenance struct{ d MaintenanceDeps }

// NewMaintenance builds the maintenance.
func NewMaintenance(d MaintenanceDeps) *Maintenance {
	if d.Batch <= 0 {
		d.Batch = RotationBatch
	}
	return &Maintenance{d: d}
}

// Run is one pass of the periodic job: the rotation and the purge sweep, each whatever the other
// did. The error is every failure that happened.
func (m *Maintenance) Run(ctx context.Context) (RotationReport, error) {
	report, rotErr := m.RotateKeys(ctx)
	sweepErr := m.SweepPurges(ctx)
	return report, errors.Join(rotErr, sweepErr)
}

// SweepPurges retries every purge a removed grant still owes. A purge that fails stays owed.
func (m *Maintenance) SweepPurges(ctx context.Context) error {
	return runPurges(ctx, m.d.Store, m.d.Purgers)
}

// NeedsSchedule is true while a purge is owed, which is what the periodic job has to look after when
// grants are switched off: nothing writes a credential then, and the reference creates no schedule.
func (m *Maintenance) NeedsSchedule(ctx context.Context) (bool, error) {
	return m.d.Store.HasOwedPurges(ctx)
}

// RotateKeys re-seals up to the batch of credentials that are not sealed with the current key. It
// never changes a grant: the generation, the status and the features stay as they are.
func (m *Maintenance) RotateKeys(ctx context.Context) (RotationReport, error) {
	var rep RotationReport
	current := m.d.Vault.CurrentKeyID()
	var cursor RotationCursor
	for rep.Rewritten < m.d.Batch {
		page, err := m.d.Store.CredentialsWithOtherKey(ctx, current, cursor, m.d.Batch)
		if err != nil {
			return rep, unavailable("credentials with another key", err)
		}
		if len(page) == 0 {
			break
		}
		for _, c := range page {
			cursor = RotationCursor{CreatedAt: c.Grant.CreatedAt, Grant: c.Grant.ID.String()}
			outcome, err := m.rotate(ctx, c)
			if err != nil {
				return rep, err
			}
			switch outcome {
			case rotated:
				rep.Rewritten++
			case skipped:
				rep.Skipped++
			case unreadable:
				rep.Unreadable++
			}
			if rep.Rewritten >= m.d.Batch {
				break
			}
		}
	}
	if rep != (RotationReport{}) {
		slog.Info("credential key rotation ran", "rewritten", rep.Rewritten, "skipped", rep.Skipped, "unreadable", rep.Unreadable)
	}
	return rep, nil
}

// UnknownKeyError says a stored credential was sealed with a key this process does not have. It
// carries the key's id only: the id is not secret, the credential and the grant never appear.
type UnknownKeyError struct{ KeyID string }

func (e *UnknownKeyError) Error() string {
	return "grants: a stored credential was sealed with key " + e.KeyID + ", which is not configured (set the previous encryption key)"
}

// VerifyKeys fails when any stored credential was sealed with a key that is neither the current nor
// the previous one, which is a configuration mistake best found at start rather than one request at
// a time. A credential the Rust backend sealed is passed over: the player connects again.
func (m *Maintenance) VerifyKeys(ctx context.Context) error {
	current := m.d.Vault.CurrentKeyID()
	var cursor RotationCursor
	for {
		page, err := m.d.Store.CredentialsWithOtherKey(ctx, current, cursor, m.d.Batch)
		if err != nil {
			return unavailable("credentials with another key", err)
		}
		if len(page) == 0 {
			return nil
		}
		for _, c := range page {
			cursor = RotationCursor{CreatedAt: c.Grant.CreatedAt, Grant: c.Grant.ID.String()}
			b := Binding{Grant: c.Grant.ID, Workspace: c.Grant.Workspace, Character: c.Grant.Character}
			if _, err := m.d.Vault.Open(c.Sealed, b); errors.Is(err, ErrUnknownKey) {
				return &UnknownKeyError{KeyID: c.Sealed.KeyID}
			}
		}
	}
}

type rotation int

const (
	rotated rotation = iota
	skipped
	unreadable
	passedOver
)

// rotate re-seals one credential. A credential the Rust backend sealed is not this process's to
// open and is left for the player to connect again; it is passed over without a count.
func (m *Maintenance) rotate(ctx context.Context, c Credential) (rotation, error) {
	b := Binding{Grant: c.Grant.ID, Workspace: c.Grant.Workspace, Character: c.Grant.Character}
	plain, err := m.d.Vault.Open(c.Sealed, b)
	switch {
	case errors.Is(err, ErrLegacyKey):
		return passedOver, nil
	case err != nil:
		slog.Warn("a stored credential cannot be opened, so it was not re-sealed")
		return unreadable, nil
	}
	sealed, err := m.d.Vault.Seal(plain, b)
	if err != nil {
		slog.Warn("re-sealing a credential failed")
		return unreadable, nil
	}
	written, err := m.d.Store.ReplaceCiphertext(ctx, c.Grant.ID, c.Grant.Generation, c.Sealed, sealed, m.d.Clock.Now())
	if err != nil {
		return 0, unavailable("replace ciphertext", err)
	}
	if !written {
		return skipped, nil
	}
	return rotated, nil
}

// errPurgeFailed marks a purger's failure inside the store's lock without carrying its text.
var errPurgeFailed = errors.New("a purger failed")

// runPurges works through the purges owed, one character at a time. Every purger is tried for each,
// so one that is down does not hold back the others; a row is cleared only when all of them
// succeeded. A failure is reported once, at the end.
func runPurges(ctx context.Context, store MaintenanceStore, purgers []Purger) error {
	pending, err := store.PendingPurges(ctx)
	if err != nil {
		return unavailable("pending purges", err)
	}
	failed := false
	for _, p := range pending {
		err := store.PurgeOwed(ctx, p, func(ctx context.Context, features []string) error {
			var failure error
			for _, pu := range purgers {
				if err := pu.Purge(ctx, p.Workspace, p.Character, features); err != nil {
					slog.Warn("feature purge failed", "purger", pu.Name())
					failure = errPurgeFailed
				}
			}
			return failure
		})
		switch {
		case err == nil:
		case errors.Is(err, errPurgeFailed):
			failed = true
		default:
			return unavailable("settle purge", err)
		}
	}
	if failed {
		return unavailable("purge", nil)
	}
	return nil
}
