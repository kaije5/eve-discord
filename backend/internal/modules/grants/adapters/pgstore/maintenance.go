package pgstore

// The store side of the grants maintenance (G06.7B): credentials of other keys, the guarded
// re-seal, and the purges owed by removed grants. Everything that decides about owed purges takes
// the workspace lock that Connect, Disconnect and DisconnectWorkspace take, so a consent or a
// removal never lands between a check and the purge it justifies.

import (
	"context"
	"errors"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// featuresInTx reads the features of a grant inside tx.
func featuresInTx(ctx context.Context, tx *pg.Tx, g id.Grant) ([]string, error) {
	rows, err := tx.Query(ctx, featuresOfGrant, g.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// reconcilePurge settles what a character owes against a grant that is being written. Features the
// new grant enables are no longer owed: its first sync replaces that data, and purging it later
// would erase what that sync wrote. Features the replaced grant had and the new one lacks become
// owed, because no sync will replace them. What was owed for other features stays. The row is
// rewritten, with a new number, only when its features change.
func reconcilePurge(ctx context.Context, tx *pg.Tx, ws id.Workspace, ch int64, dropped, enabled []string) error {
	var owed string
	var seq int64
	existing := true
	switch err := tx.QueryRow(ctx, owedRow, ws.String(), ch).Scan(&owed, &seq); {
	case err == nil:
	case errors.Is(err, pg.ErrNoRows):
		existing = false
	default:
		return err
	}
	have := map[string]bool{}
	for _, f := range enabled {
		have[f] = true
	}
	var want []string
	for _, f := range union(strings.Split(owed, ","), dropped) {
		if !have[f] {
			want = append(want, f)
		}
	}
	if existing && strings.Join(want, ",") == strings.Join(union(strings.Split(owed, ","), nil), ",") {
		return nil
	}
	if len(want) == 0 {
		if existing {
			_, err := tx.Exec(ctx, clearPurgeRow, ws.String(), ch)
			return err
		}
		return nil
	}
	var next int64
	if err := tx.QueryRow(ctx, nextPurgeSeq).Scan(&next); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, upsertPurge, ws.String(), ch, strings.Join(want, ","), next)
	return err
}

// OwePurge implements application.Store.
func (s *Store) OwePurge(ctx context.Context, ws id.Workspace, ch id.Character, features []string) error {
	c, err := ch.ToDB()
	if err != nil {
		return err
	}
	return wrap("owe purge", s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if err := tx.LockAll(ctx, workspaceKey(ws)); err != nil {
			return err
		}
		var owed string
		var seq int64
		switch err := tx.QueryRow(ctx, owedRow, ws.String(), c).Scan(&owed, &seq); {
		case err == nil:
		case errors.Is(err, pg.ErrNoRows):
			owed = ""
		default:
			return err
		}
		var next int64
		if err := tx.QueryRow(ctx, nextPurgeSeq).Scan(&next); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, upsertPurge, ws.String(), c, strings.Join(union(strings.Split(owed, ","), features), ","), next)
		return err
	}))
}

// PurgeOwed implements application.MaintenanceStore. The lock is the one Connect, Disconnect and
// DisconnectWorkspace take, so a consent for the character waits until the purge is done and a
// removal cannot add features between the check and the purge; the purge itself runs on other
// connections (the sources own their tables) while this transaction holds the lock.
func (s *Store) PurgeOwed(ctx context.Context, p application.Purge, purge func(ctx context.Context, features []string) error) error {
	c, err := p.Character.ToDB()
	if err != nil {
		return err
	}
	return wrap("purge owed", s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if err := tx.LockAll(ctx, workspaceKey(p.Workspace)); err != nil {
			return err
		}
		// What is owed now, not what was read: a reconnect may have settled it and a removal may
		// have added to it since.
		var owed string
		var seq int64
		if err := tx.QueryRow(ctx, owedRow, p.Workspace.String(), c).Scan(&owed, &seq); err != nil {
			if errors.Is(err, pg.ErrNoRows) {
				return nil
			}
			return err
		}
		rows, err := tx.Query(ctx, liveFeatures, p.Workspace.String(), c)
		if err != nil {
			return err
		}
		live := map[string]bool{}
		for rows.Next() {
			var f string
			if err := rows.Scan(&f); err != nil {
				rows.Close()
				return err
			}
			live[f] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var todo []string
		for _, f := range union(strings.Split(owed, ","), nil) {
			if !live[f] {
				todo = append(todo, f)
			}
		}
		if len(todo) > 0 {
			if err := purge(ctx, todo); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, settlePurge, p.Workspace.String(), c, seq)
		return err
	}))
}

// CredentialsWithOtherKey implements application.MaintenanceStore.
func (s *Store) CredentialsWithOtherKey(ctx context.Context, currentKeyID string, after application.RotationCursor, limit int) ([]application.Credential, error) {
	rows, err := s.db.Query(ctx, otherKeyRows, currentKeyID, int64(after.CreatedAt), after.Grant, int64(limit))
	if err != nil {
		return nil, wrap("credentials with another key", err)
	}
	rs, err := readRows(rows)
	if err != nil {
		return nil, wrap("credentials with another key", err)
	}
	out := make([]application.Credential, 0, len(rs))
	for _, r := range rs {
		out = append(out, application.Credential{Grant: r.grant, Sealed: r.seal})
	}
	return out, nil
}

// ReplaceCiphertext implements application.MaintenanceStore.
func (s *Store) ReplaceCiphertext(ctx context.Context, g id.Grant, gen int64, expected, sealed application.Sealed, now clock.Millis) (bool, error) {
	n, err := s.db.Exec(ctx, replaceCiphertext, sealed.Bytes, sealed.KeyID, int64(now), g.String(), gen, expected.Bytes, expected.KeyID)
	return n == 1, wrap("replace ciphertext", err)
}

// HasOwedPurges implements application.MaintenanceStore.
func (s *Store) HasOwedPurges(ctx context.Context) (bool, error) {
	var any bool
	if err := s.db.QueryRow(ctx, hasOwedPurges).Scan(&any); err != nil {
		return false, wrap("owed purges", err)
	}
	return any, nil
}
