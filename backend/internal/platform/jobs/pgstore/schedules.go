package pgstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// ScheduleSpec is a schedule to store. A zero Interval runs once.
type ScheduleSpec struct {
	Key           string
	Queue         jobs.Queue
	JobType       string
	SchemaVersion uint16
	Payload       json.RawMessage
	Interval      time.Duration
	FirstRunAt    clock.Millis
}

var (
	upsertSchedule = pg.Static("jobs.schedules.upsert",
		`INSERT INTO scheduled_jobs
(schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8)
ON CONFLICT(schedule_key) DO UPDATE SET queue = excluded.queue, job_type = excluded.job_type,
schema_version = excluded.schema_version, payload = excluded.payload,
interval_ms = excluded.interval_ms, next_run_at = excluded.next_run_at, updated_at = excluded.updated_at`)
	insertScheduleIfAbsent = pg.Static("jobs.schedules.insert_if_absent",
		`INSERT INTO scheduled_jobs
(schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8) ON CONFLICT(schedule_key) DO NOTHING`)
	setScheduleEnabled = pg.Static("jobs.schedules.set_enabled",
		`UPDATE scheduled_jobs SET enabled = $1, updated_at = $2 WHERE schedule_key = $3`)
	removeSchedule = pg.Static("jobs.schedules.remove", `DELETE FROM scheduled_jobs WHERE schedule_key = $1`)
	dueSchedules   = pg.Static("jobs.schedules.due",
		`SELECT schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at
FROM scheduled_jobs WHERE enabled = 1 AND next_run_at <= $1 AND queue = ANY($2)
ORDER BY next_run_at, schedule_key COLLATE "C" LIMIT $3`)
	disableSchedule = pg.Static("jobs.schedules.disable", `UPDATE scheduled_jobs SET enabled = 0 WHERE schedule_key = $1`)
	getEnabled      = pg.Static("jobs.schedules.get_enabled",
		`SELECT schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at
FROM scheduled_jobs WHERE schedule_key = $1 AND enabled = 1 FOR UPDATE`)
	advanceSchedule = pg.Static("jobs.schedules.advance", `UPDATE scheduled_jobs SET next_run_at = $1 WHERE schedule_key = $2`)
	countEnabled    = pg.Static("jobs.schedules.count_enabled", `SELECT count(*) FROM scheduled_jobs WHERE enabled = 1`)
)

// SchedDB is what the schedule store needs; *pg.Pool satisfies it.
type SchedDB interface {
	DB
	InTx(ctx context.Context, opts pg.TxOptions, fn func(ctx context.Context, tx *pg.Tx) error) error
}

// Schedules is the persisted schedule table. Due times live in PostgreSQL, so a Redis loss cannot
// lose the schedule: one transaction enqueues the outbox row and advances the schedule.
type Schedules struct{ db SchedDB }

// NewSchedules returns the schedule store over db.
func NewSchedules(db SchedDB) *Schedules { return &Schedules{db: db} }

func (s *Schedules) write(ctx context.Context, st pg.Stmt, sp ScheduleSpec, now clock.Millis) (int64, error) {
	if len(sp.Payload) == 0 || sp.Payload[0] != '{' {
		return 0, ErrBadEnvelope
	}
	var interval any
	if sp.Interval > 0 {
		interval = sp.Interval.Milliseconds()
	}
	return s.db.Exec(ctx, st, sp.Key, sp.Queue.Suffix(), sp.JobType, int64(sp.SchemaVersion), string(sp.Payload), interval, int64(sp.FirstRunAt), int64(now))
}

// Upsert inserts or replaces a schedule's definition and next run. An existing row keeps its
// enabled flag.
func (s *Schedules) Upsert(ctx context.Context, sp ScheduleSpec, now clock.Millis) error {
	_, err := s.write(ctx, upsertSchedule, sp, now)
	return err
}

// InsertIfAbsent stores the schedule only when its key is free and reports whether it did; an
// existing row and its next run time are left alone.
func (s *Schedules) InsertIfAbsent(ctx context.Context, sp ScheduleSpec, now clock.Millis) (bool, error) {
	n, err := s.write(ctx, insertScheduleIfAbsent, sp, now)
	return n > 0, err
}

// SetEnabled switches a schedule on or off.
func (s *Schedules) SetEnabled(ctx context.Context, key string, enabled bool, now clock.Millis) error {
	v := int64(0)
	if enabled {
		v = 1
	}
	_, err := s.db.Exec(ctx, setScheduleEnabled, v, int64(now), key)
	return err
}

// Remove deletes a schedule.
func (s *Schedules) Remove(ctx context.Context, key string) error {
	_, err := s.db.Exec(ctx, removeSchedule, key)
	return err
}

// CountEnabled is the number of enabled schedules.
func (s *Schedules) CountEnabled(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.QueryRow(ctx, countEnabled).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

type scanner interface{ Scan(dest ...any) error }

func decodeSchedule(r scanner) (jobs.ScheduledJob, string, error) {
	var key, queue, jobType, payload string
	var schema, next int64
	var interval *int64
	if err := r.Scan(&key, &queue, &jobType, &schema, &payload, &interval, &next); err != nil {
		return jobs.ScheduledJob{}, "", err
	}
	q, ok := jobs.QueueBySuffix(queue)
	switch {
	case !ok:
		return jobs.ScheduledJob{}, key, errors.New("unknown queue in schedule row")
	case schema < 1 || schema > 0xFFFF:
		return jobs.ScheduledJob{}, key, errors.New("schema version out of range")
	case !json.Valid([]byte(payload)) || !bytes.HasPrefix([]byte(payload), []byte("{")):
		return jobs.ScheduledJob{}, key, errors.New("schedule payload is not a JSON object")
	}
	out := jobs.ScheduledJob{Key: key, Queue: q, JobType: jobType, SchemaVersion: uint16(schema), Payload: json.RawMessage(payload), NextRunAt: clock.Millis(next)}
	if interval != nil && *interval > 0 {
		out.Interval = time.Duration(*interval) * time.Millisecond
	}
	return out, key, nil
}

// Due returns enabled schedules due at now for the given queues, oldest first. The read takes no
// row locks: FireDue re-reads and locks each row. A schedule that can never decode is disabled so
// it is not logged and read again every tick.
func (s *Schedules) Due(ctx context.Context, now clock.Millis, limit int, queues []jobs.Queue) ([]jobs.ScheduledJob, error) {
	if len(queues) == 0 || limit < 1 {
		return nil, nil
	}
	names := make([]string, len(queues))
	for i, q := range queues {
		names[i] = q.Suffix()
	}
	rows, err := s.db.Query(ctx, dueSchedules, int64(now), names, int64(limit))
	if err != nil {
		return nil, err
	}
	var out []jobs.ScheduledJob
	var bad []string
	for rows.Next() {
		job, key, err := decodeSchedule(rows)
		if err != nil {
			if key == "" {
				rows.Close()
				return nil, err
			}
			bad = append(bad, key)
			continue
		}
		out = append(out, job)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, key := range bad {
		if _, err := s.db.Exec(ctx, disableSchedule, key); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func sameSchedule(a, b jobs.ScheduledJob) bool {
	return a.Key == b.Key && a.Queue == b.Queue && a.JobType == b.JobType && a.SchemaVersion == b.SchemaVersion &&
		bytes.Equal(a.Payload, b.Payload) && a.Interval == b.Interval && a.NextRunAt == b.NextRunAt
}

// FireDue fires the planned schedules in one transaction. Each is read again with a row lock; one
// that was changed, disabled or removed since planning is skipped, and one a concurrent scheduler
// fired meanwhile is seen advanced and skipped, so a due time fires once and a stale plan never
// fires old data or deletes a replacement. For the rest the job is enqueued and the schedule
// advanced (or removed, for a one-shot) together: if the enqueue fails the schedule does not move.
// plan must be pure; the transaction may run again.
func (s *Schedules) FireDue(ctx context.Context, now clock.Millis, planned []jobs.ScheduledJob, plan func(jobs.ScheduledJob) jobs.Fire) (int, error) {
	if len(planned) == 0 {
		return 0, nil
	}
	// Row locks in key order, so two schedulers with overlapping plans queue instead of deadlocking.
	ordered := append([]jobs.ScheduledJob(nil), planned...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Key < ordered[j].Key })
	fired := 0
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		fired = 0
		for _, p := range ordered {
			cur, key, err := decodeSchedule(tx.QueryRow(ctx, getEnabled, p.Key))
			if errors.Is(err, pg.ErrNoRows) || (err != nil && key != "") {
				continue // removed, disabled or damaged since planning
			}
			if err != nil {
				return fmt.Errorf("schedule %q: %w", p.Key, err)
			}
			if !sameSchedule(cur, p) {
				continue
			}
			f := plan(p)
			if _, err := Enqueue(ctx, tx, "ScheduledJobDue", p.Queue, f.Envelope, now, now); err != nil {
				return err
			}
			if p.Interval > 0 {
				_, err = tx.Exec(ctx, advanceSchedule, int64(f.Next), p.Key)
			} else {
				_, err = tx.Exec(ctx, removeSchedule, p.Key)
			}
			if err != nil {
				return err
			}
			fired++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return fired, nil
}
