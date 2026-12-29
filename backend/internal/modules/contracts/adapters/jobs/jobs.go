// Package jobs is the worker entry point of contracts: the handler of ContractsReminderTick
// (contracts/messages), one tick every five minutes from a schedule. A tick sends the deadline
// reminders that are due and repairs market demand, which must happen even with reminders off.
package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
)

const (
	// TickType is the job type of the periodic run.
	TickType = "ContractsReminderTick"
	// ScheduleKey names the schedule that fires the tick.
	ScheduleKey = "contracts-reminders"
	// Interval is how often a tick runs: reminder thresholds are hours, so a few minutes of
	// lateness does not matter.
	Interval = 5 * time.Minute
	timeout  = 120 * time.Second
)

// Runner is what the handler needs from the reminder use case.
type Runner interface {
	RunOnce(ctx context.Context) (application.ReminderReport, error)
}

// Repairer rebuilds market demand after failed publications and clock-driven expiry.
type Repairer interface {
	RepairAll(ctx context.Context) error
}

// strictEmpty accepts exactly one JSON object with no members.
func strictEmpty(raw []byte) bool {
	if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '{' {
		return false // null is not an object
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p struct{}
	if err := dec.Decode(&p); err != nil {
		return false
	}
	_, err := dec.Token()
	return errors.Is(err, io.EOF)
}

// Registration is the tick handler: one at a time, bounded by a timeout. With contracts or
// reminders switched off the runner does nothing, so old ticks are accepted and touch no data.
// repair may be nil. A failure of either part fails the job so it is retried; the other part still
// runs first.
func Registration(r Runner, repair Repairer, log *slog.Logger) jobs.Registration {
	return jobs.Registration{
		Type: TickType, Queue: jobs.Maintenance, Min: 1, Current: 1,
		Options: jobs.Options{Timeout: timeout, Concurrency: 1},
		Handler: func(ctx context.Context, jc jobs.JobContext, env job.Envelope) error {
			if !strictEmpty(env.Payload) {
				return fault.New(fault.Validation, "malformed "+TickType+" payload")
			}
			rep, runErr := r.RunOnce(ctx)
			var repairErr error
			if repair != nil {
				repairErr = repair.RepairAll(ctx)
			}
			if rep.Sent+rep.Skipped+rep.Deferred > 0 {
				log.Info("contract reminders handled", "correlation_id", jc.CorrelationID,
					"sent", rep.Sent, "skipped", rep.Skipped, "deferred", rep.Deferred)
			}
			if runErr != nil {
				return runErr
			}
			if repairErr != nil {
				if fault.IsCancellation(repairErr) {
					return repairErr
				}
				return fault.Wrap(fault.TransientInfra, "contracts market demand could not be repaired", repairErr)
			}
			return nil
		},
	}
}

// EnsureSchedule makes sure the periodic run is scheduled. Safe to run at every start: an existing
// schedule keeps its place and only its interval is brought back to the current one.
func EnsureSchedule(ctx context.Context, db jobstore.DB, now clock.Millis) error {
	spec := jobstore.ScheduleSpec{Key: ScheduleKey, Queue: jobs.Maintenance, JobType: TickType, SchemaVersion: 1,
		Payload: []byte(`{}`), Interval: Interval, FirstRunAt: now}
	added, err := jobstore.InsertScheduleIfAbsent(ctx, db, spec, now)
	if err != nil {
		return err
	}
	if !added {
		return jobstore.SetScheduleInterval(ctx, db, ScheduleKey, Interval, now)
	}
	return nil
}
