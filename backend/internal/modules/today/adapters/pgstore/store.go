// Package pgstore is the PostgreSQL adapter of Today's snoozes. It owns today_snoozes. Every
// query filters on the workspace. A put locks the workspace row, so the count against the limit and
// the write are one step for that workspace. Nothing here logs a key or an evidence string.
package pgstore

import (
	"context"
	"errors"
	"log/slog"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

const maxAttempts = 4

var (
	lockWorkspace = pg.Static("today.workspace.lock",
		`SELECT 1::bigint FROM accounts_workspaces WHERE workspace_id = $1 FOR UPDATE`)
	countSnoozes = pg.Static("today.snoozes.count",
		`SELECT count(*), COALESCE(bool_or(item_key = $2), FALSE) FROM today_snoozes WHERE workspace_id = $1`)
	upsertSnooze = pg.Static("today.snoozes.upsert",
		`INSERT INTO today_snoozes (workspace_id, item_key, evidence, snoozed_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (workspace_id, item_key)
DO UPDATE SET evidence = EXCLUDED.evidence, snoozed_at = EXCLUDED.snoozed_at`)
	listSnoozes = pg.Static("today.snoozes.list",
		`SELECT item_key, evidence FROM today_snoozes WHERE workspace_id = $1 ORDER BY item_key`)
	removeSnoozes = pg.Static("today.snoozes.remove",
		`DELETE FROM today_snoozes WHERE workspace_id = $1 AND item_key = ANY($2)`)
	eraseSnoozes = pg.Static("today.snoozes.erase",
		`DELETE FROM today_snoozes WHERE workspace_id = $1`)
)

// Store implements application.SnoozeStore and application.EraseStore.
type Store struct{ db *pg.Pool }

// New returns the store over the pool.
func New(db *pg.Pool) *Store { return &Store{db: db} }

var (
	_ application.SnoozeStore = (*Store)(nil)
	_ application.EraseStore  = (*Store)(nil)
)

// answer passes the module's own outcomes and cancellation through; anything else is "today is
// down", with the cause only in the log.
func answer(err error) error {
	switch {
	case err == nil, fault.IsCancellation(err), errors.Is(err, attention.ErrTooMany):
		return err
	}
	slog.Warn("today storage failure")
	return attention.ErrTodayDown
}

// List returns the actor's snoozes: item key to the evidence it was snoozed at.
func (s *Store) List(ctx context.Context, a actor.Actor) (map[string]string, error) {
	out := map[string]string{}
	rows, err := s.db.Query(ctx, listSnoozes, a.Workspace().String())
	if err != nil {
		return nil, answer(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, evidence string
		if err := rows.Scan(&key, &evidence); err != nil {
			return nil, answer(err)
		}
		out[key] = evidence
	}
	if err := rows.Err(); err != nil {
		return nil, answer(err)
	}
	return out, nil
}

// Put inserts or replaces a snooze. A new key past limit is attention.ErrTooMany.
func (s *Store) Put(ctx context.Context, a actor.Actor, key, evidence string, now clock.Millis, limit int) error {
	ws := a.Workspace().String()
	return answer(s.db.InTx(ctx, pg.TxOptions{MaxAttempts: maxAttempts}, func(ctx context.Context, tx *pg.Tx) error {
		var one int64
		if err := tx.QueryRow(ctx, lockWorkspace, ws).Scan(&one); err != nil {
			return err
		}
		var count int64
		var has bool
		if err := tx.QueryRow(ctx, countSnoozes, ws, key).Scan(&count, &has); err != nil {
			return err
		}
		if !has && count >= int64(limit) {
			return attention.ErrTooMany
		}
		_, err := tx.Exec(ctx, upsertSnooze, ws, key, evidence, int64(now))
		return err
	}))
}

// Delete removes the named snoozes and returns how many existed.
func (s *Store) Delete(ctx context.Context, a actor.Actor, keys []string) (int, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	n, err := s.db.Exec(ctx, removeSnoozes, a.Workspace().String(), keys)
	if err != nil {
		return 0, answer(err)
	}
	return int(n), nil
}

// EraseWorkspace removes every snooze of the workspace and returns how many. Idempotent.
func (s *Store) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	n, err := s.db.Exec(ctx, eraseSnoozes, ws.String())
	if err != nil {
		return 0, answer(err)
	}
	return uint64(n), nil
}
