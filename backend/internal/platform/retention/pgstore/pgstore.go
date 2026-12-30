// Package pgstore is the PostgreSQL adapter of platform retention: finished jobs (outbox and
// execution rows) and the week-old monitoring history. Every removal is bounded (batch rows per
// call), runs in one transaction and never touches work that is not final.
//
// The recovery rule after a Redis loss (jobs/pgstore Outbox.RecoverUnfinished) reads the same
// tables, so the two rules agree: an outbox row and the execution rows of its idempotency key are
// removed together, and only when the job is final. The preserve_job_success trigger moves every
// removed success key into job_completion_guards in the same transaction, including successes
// without an outbox row, so a late redelivery of a pruned success is still refused and the guard
// is never removed. Rows are selected FOR UPDATE SKIP LOCKED: two pruners, or a pruner and a
// recovery run, never wait for each other or remove the same row twice. Outbox rows are locked
// before their execution rows, the order every other writer uses.
package pgstore

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// A job is final when an execution row of its key is succeeded, dead_lettered, or failed for a
// reason other than Abandoned (a dead worker: the job is retried). The condition is spelled out in
// each statement because statements must be literals (internal/platform/sqlcheck).

// historyMs is how long monitoring history is kept: seven days.
const historyMs = 7 * 86_400_000

var (
	eligibleOutbox = pg.Static("retention.jobs.eligible_outbox",
		`SELECT o.id FROM outbox o WHERE o.status = 'published' AND o.published_at < $1
AND EXISTS (SELECT 1 FROM job_executions e WHERE e.idempotency_key = o.idempotency_key AND (e.status IN ('succeeded', 'dead_lettered') OR (e.status = 'failed' AND COALESCE(e.error_category, '') <> 'Abandoned')))
ORDER BY o.id LIMIT $2 FOR UPDATE OF o SKIP LOCKED`)
	removeExecutionsOfKeys = pg.Static("retention.jobs.remove_executions_of_outbox",
		`DELETE FROM job_executions WHERE idempotency_key IN
(SELECT idempotency_key FROM outbox WHERE id = ANY($1))`)
	removeOutboxRows = pg.Static("retention.jobs.remove_outbox", `DELETE FROM outbox WHERE id = ANY($1)`)
	removeOrphans    = pg.Static("retention.jobs.remove_orphan_executions",
		`DELETE FROM job_executions WHERE (job_id, attempt) IN (SELECT e.job_id, e.attempt
FROM job_executions e WHERE (e.status = 'skipped_duplicate' OR (e.status IN ('succeeded', 'dead_lettered') OR (e.status = 'failed' AND COALESCE(e.error_category, '') <> 'Abandoned')))
AND e.finished_at < $1
AND NOT EXISTS (SELECT 1 FROM outbox o WHERE o.idempotency_key = e.idempotency_key)
ORDER BY e.finished_at, e.job_id, e.attempt LIMIT $2 FOR UPDATE OF e SKIP LOCKED)`)

	removeBuckets = pg.Static("retention.monitoring.remove_buckets",
		`DELETE FROM monitoring_buckets WHERE bucket_start IN
(SELECT bucket_start FROM monitoring_buckets WHERE bucket_start < $1
ORDER BY bucket_start LIMIT $2 FOR UPDATE SKIP LOCKED)`)
	removeIncidents = pg.Static("retention.monitoring.remove_resolved_incidents",
		`DELETE FROM monitoring_incidents WHERE id IN
(SELECT id FROM monitoring_incidents WHERE resolved_at IS NOT NULL AND resolved_at < $1
ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED)`)
)

// Store prunes platform records.
type Store struct{ db *pg.Pool }

// New returns a store over db.
func New(db *pg.Pool) *Store { return &Store{db: db} }

// PruneJobs removes finished jobs older than cutoff: published outbox rows whose job is final,
// with all execution rows of their key, then (with what is left of the batch) final execution rows
// that have no outbox row, such as those of scheduled jobs. A row at exactly cutoff is kept. It
// returns how many outbox rows and orphan execution rows were removed.
func (s *Store) PruneJobs(ctx context.Context, cutoff clock.Millis, batch int) (int64, error) {
	var removed int64
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		removed = 0 // the body runs again after a retryable abort
		rows, err := tx.Query(ctx, eligibleOutbox, int64(cutoff), int64(batch))
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) > 0 {
			if _, err := tx.Exec(ctx, removeExecutionsOfKeys, ids); err != nil {
				return err
			}
			n, err := tx.Exec(ctx, removeOutboxRows, ids)
			if err != nil {
				return err
			}
			removed += n
		}
		if left := int64(batch) - int64(len(ids)); left > 0 {
			n, err := tx.Exec(ctx, removeOrphans, int64(cutoff), left)
			if err != nil {
				return err
			}
			removed += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// PruneMonitoring removes buckets that start before now minus seven days (their series rows go
// with them) and resolved incidents resolved before it, at most batch of each. Open incidents are
// never removed. A row exactly at the cutoff stays.
func (s *Store) PruneMonitoring(ctx context.Context, now clock.Millis, batch int) (buckets, incidents int64, err error) {
	cutoff := int64(now) - historyMs
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		var e error
		if buckets, e = tx.Exec(ctx, removeBuckets, cutoff, int64(batch)); e != nil {
			return e
		}
		incidents, e = tx.Exec(ctx, removeIncidents, cutoff, int64(batch))
		return e
	})
	if err != nil {
		return 0, 0, err
	}
	return buckets, incidents, nil
}
