package pgstore

import (
	"context"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// The functions below change schedules through the caller's transaction, so a module can add or
// remove the schedules of a subscription in the same commit as its own rows. They take a DB, which
// both *pg.Pool and *pg.Tx satisfy.

var (
	setScheduleInterval = pg.Static("jobs.schedules.set_interval",
		`UPDATE scheduled_jobs SET interval_ms = $1, updated_at = $2 WHERE schedule_key = $3`)
	scheduleKeysWithPrefix = pg.Static("jobs.schedules.keys_with_prefix",
		`SELECT schedule_key FROM scheduled_jobs WHERE starts_with(schedule_key, $1) ORDER BY schedule_key COLLATE "C"`)
)

// InsertScheduleIfAbsent stores the schedule only when its key is free and reports whether it did.
func InsertScheduleIfAbsent(ctx context.Context, db DB, sp ScheduleSpec, now clock.Millis) (bool, error) {
	n, err := writeSchedule(ctx, db, insertScheduleIfAbsent, sp, now)
	return n > 0, err
}

// RemoveSchedule deletes a schedule; a missing key is not an error.
func RemoveSchedule(ctx context.Context, db DB, key string) error {
	_, err := db.Exec(ctx, removeSchedule, key)
	return err
}

// SetScheduleInterval changes how often a schedule runs and keeps its next run time.
func SetScheduleInterval(ctx context.Context, db DB, key string, interval time.Duration, now clock.Millis) error {
	_, err := db.Exec(ctx, setScheduleInterval, interval.Milliseconds(), int64(now), key)
	return err
}

// DisableSchedule switches a schedule off and keeps the row and its next run time, as the reference
// does for a grant that needs consent again; a missing key is not an error.
func DisableSchedule(ctx context.Context, db DB, key string) error {
	_, err := db.Exec(ctx, disableSchedule, key)
	return err
}

// AdvanceSchedule moves a schedule's next run time.
func AdvanceSchedule(ctx context.Context, db DB, key string, next clock.Millis) error {
	_, err := db.Exec(ctx, advanceSchedule, int64(next), key)
	return err
}

// ScheduleKeysWithPrefix lists the keys that start with prefix (compared literally), in byte order.
func ScheduleKeysWithPrefix(ctx context.Context, db DB, prefix string) ([]string, error) {
	rows, err := db.Query(ctx, scheduleKeysWithPrefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func writeSchedule(ctx context.Context, db DB, st pg.Stmt, sp ScheduleSpec, now clock.Millis) (int64, error) {
	if len(sp.Payload) == 0 || sp.Payload[0] != '{' {
		return 0, ErrBadEnvelope
	}
	var interval any
	if sp.Interval > 0 {
		interval = sp.Interval.Milliseconds()
	}
	return db.Exec(ctx, st, sp.Key, sp.Queue.Suffix(), sp.JobType, int64(sp.SchemaVersion), string(sp.Payload), interval, int64(sp.FirstRunAt), int64(now))
}
