// Package jobs is the worker entry point of colonies: the handler of ColoniesReminderTick
// (contracts/messages), one tick every five minutes from a schedule.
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
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
)

const (
	// TickType is the job type of the periodic run.
	TickType = "ColoniesReminderTick"
	// ScheduleKey names the schedule that fires the tick.
	ScheduleKey = "colonies-reminders"
	// Interval is how often reminders are checked: leads are hours, so a few minutes of lateness
	// does not matter.
	Interval = 5 * time.Minute
	timeout  = 120 * time.Second
)

// Runner is what the handler needs from the reminder use case.
type Runner interface {
	RunOnce(ctx context.Context) (application.ReminderReport, error)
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

// Registration is the tick handler: one at a time, bounded by a timeout. With colonies or
// reminders switched off the runner does nothing, so old ticks are accepted and touch no data:
// stopping reminders never loses a confirmed pickup.
func Registration(r Runner, log *slog.Logger) jobs.Registration {
	return jobs.Registration{
		Type: TickType, Queue: jobs.Maintenance, Min: 1, Current: 1,
		Options: jobs.Options{Timeout: timeout, Concurrency: 1},
		Handler: func(ctx context.Context, jc jobs.JobContext, env job.Envelope) error {
			if !strictEmpty(env.Payload) {
				return fault.New(fault.Validation, "malformed "+TickType+" payload")
			}
			rep, err := r.RunOnce(ctx)
			if err != nil {
				return err
			}
			if rep.Sent+rep.Skipped+rep.Deferred > 0 {
				log.Info("colony reminders handled", "correlation_id", jc.CorrelationID,
					"sent", rep.Sent, "skipped", rep.Skipped, "deferred", rep.Deferred)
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
